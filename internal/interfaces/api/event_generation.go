package api

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/ai-novel/studio/internal/application/workflows"
	"github.com/ai-novel/studio/internal/domain/agents"
	modeldomain "github.com/ai-novel/studio/internal/domain/model"
)

type continuousSegmentEngine interface {
	RunContinuousSegment(context.Context, *agents.GenerationState) (*agents.GenerationState, error)
}

func (s *Server) HandleGenerateEvent(w http.ResponseWriter, r *http.Request, request GenerateChapterRequest) {
	if s.engine == nil || s.db == nil || s.chapterStore == nil {
		http.Error(w, "event generation requires configured server", http.StatusInternalServerError)
		return
	}
	if request.EventChapterCount == nil || request.ChapterID != nil || !*request.Persist {
		http.Error(w, "event generation requires persist and cannot target one existing chapter", http.StatusBadRequest)
		return
	}
	chapterCount := *request.EventChapterCount
	novelID := *request.NovelID
	startOrder := *request.ChapterIndex
	generationID, err := agents.NewGenerationID()
	if err != nil {
		http.Error(w, "failed to create generation id", http.StatusInternalServerError)
		return
	}
	generationBase, deadlineCancel := context.WithTimeout(r.Context(), s.config.GenerationTimeout)
	defer deadlineCancel()
	usageRecorder := &modeldomain.UsageRecorder{}
	generationBase = modeldomain.WithUsageRecorder(generationBase, usageRecorder)
	generationCtx, cancel := context.WithCancelCause(generationBase)
	defer cancel(context.Canceled)
	if !s.generationGuard.acquire(novelID, generationID, generationCtx, cancel) {
		http.Error(w, "该小说正在生成，请等待当前任务完成后再试", http.StatusConflict)
		return
	}
	defer s.generationGuard.release(novelID, generationID)
	if !s.modelCapacity.tryAcquire() {
		w.Header().Set("Retry-After", "1")
		http.Error(w, "模型正在处理其他任务，请稍后再试", http.StatusTooManyRequests)
		return
	}
	defer s.modelCapacity.release()
	if err := http.NewResponseController(w).SetWriteDeadline(time.Time{}); err != nil && !errors.Is(err, http.ErrNotSupported) {
		http.Error(w, "stream setup failed", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache, no-store")
	w.Header().Set("Connection", "keep-alive")
	if _, ok := w.(http.Flusher); !ok {
		http.Error(w, "Streaming unsupported!", http.StatusInternalServerError)
		return
	}
	sse := newGenerationSSEWriter(w, http.NewResponseController(w))
	if err := sse.send("start", map[string]string{"generation_id": generationID, "message": "连续情节生成已开始"}); err != nil {
		return
	}

	loadCtx, loadCancel := context.WithTimeout(generationCtx, 5*time.Second)
	novelRow, err := s.db.Novel.Get(loadCtx, novelID)
	loadCancel()
	if err != nil {
		sendGenerationError(sse, generationID, err)
		return
	}
	outline := strings.TrimSpace(request.Outline)
	if outline == "" {
		outline = strings.TrimSpace(novelRow.Outline)
	}
	idea := strings.TrimSpace(request.Idea)
	if idea == "" {
		idea = strings.TrimSpace(novelRow.Idea)
	}
	if outline == "" && idea == "" {
		sendGenerationError(sse, generationID, errors.New("missing outline and idea"))
		return
	}

	targets := make([]*generationChapterTarget, chapterCount)
	for index := range targets {
		prepareCtx, prepareCancel := context.WithTimeout(generationCtx, 10*time.Second)
		preparedTarget, prepareErr := s.chapterStore.Prepare(prepareCtx, novelID, 0, startOrder+index)
		prepareCancel()
		if prepareErr != nil {
			// 连续新增章节时，后续章的前一章尚未落库（要等本批次写完才保存），
			// Prepare 会因“缺上一章”失败。此时构造占位 target，连续性在段循环中由上一段草稿派生。
			if index > 0 && errors.Is(prepareErr, errGenerationPreviousChapterMissing) {
				targets[index] = &generationChapterTarget{
					NovelID:        novelID,
					Order:          startOrder + index,
					NovelUpdatedAt: novelRow.UpdatedAt,
					isNew:          true,
				}
				continue
			}
			sendGenerationError(sse, generationID, prepareErr)
			return
		}
		targets[index] = preparedTarget
	}

	streamChan := make(chan agents.GenerationStreamEvent)
	previousContinuity := targets[0].PreviousContinuity
	previousChapterTail := targets[0].PreviousChapterTail
	chapters := make([]string, 0, chapterCount)
	// partialErr 记录批次中途失败的原因：已完成的章节仍会落库，避免整批作废。
	var partialErr error
	failedChapterIndex := 0

	// 批次上下文准备：复用单章路径的导演与图书管理员，为整批检索角色卡、世界观与记忆。
	// 失败时回退到内置提示，绝不因为检索失败阻断生成。
	batchSceneCard := "围绕同一情节连续推进当前段；从上一段结尾现场直接开始，不重新介绍已出现的人物、地点或能力。"
	batchContext := "使用小说大纲、上一段结尾和既有正文事实，保持人物位置、动作和因果连续。"
	var batchCanon []agents.CanonConstraint
	if err := sse.send("stage", map[string]string{"stage": "context_preparation"}); err != nil {
		return
	}
	prepCtx, prepCancel := context.WithTimeout(generationCtx, 90*time.Second)
	preparedBatch, batchPrepErr := prepareBatchContext(
		prepCtx,
		s.engine,
		generationID,
		novelID,
		idea,
		outline,
		request.EditorNotes,
		request.ManualContext,
		chapterCount,
		targets[0],
	)
	prepCancel()
	if batchPrepErr != nil {
		if generationCtx.Err() == nil {
			logGenerationDiagnostic(generationID, "context_preparation", "error", "context_preparation_failed", batchPrepErr)
		}
	} else if preparedBatch != nil {
		if value := strings.TrimSpace(preparedBatch.Context); value != "" {
			batchContext = value
		}
		if value := strings.TrimSpace(preparedBatch.SceneCard); value != "" {
			batchSceneCard = value
		}
		batchCanon = preparedBatch.CanonConstraints
	}

	var preparedBase *agents.GenerationState
	for index := range targets {
		segmentState := &agents.GenerationState{
			GenerationID:        generationID,
			NovelID:             strconv.Itoa(novelID),
			ChapterID:           strconv.Itoa(targets[index].ID),
			ChapterIndex:        targets[index].Order,
			Idea:                idea,
			FullOutline:         outline,
			ExistingOutline:     outline,
			Outline:             outline,
			EditorNotes:         continuousSegmentNotes(request.EditorNotes, index, chapterCount),
			ManualContext:       request.ManualContext,
			PreviousContinuity:  previousContinuity,
			PreviousChapterTail: previousChapterTail,
			MainlineBeat:        agents.CurrentMainlineEventBeat(outline, targets[index].Order),
			EventChapterCount:   chapterCount,
			EventSegmentIndex:   index + 1,
			StreamSink:          nil,
		}
		if preparedBase == nil {
			preparedBase = segmentState
			preparedBase.Outline = outline
			preparedBase.SceneCard = batchSceneCard
			preparedBase.Context = batchContext
			preparedBase.CanonConstraints = batchCanon
		} else {
			base := *preparedBase
			preparedBase = &base
			preparedBase.GenerationID = generationID
			preparedBase.NovelID = strconv.Itoa(novelID)
			preparedBase.ChapterID = strconv.Itoa(targets[index].ID)
			preparedBase.ChapterIndex = targets[index].Order
			preparedBase.EditorNotes = segmentState.EditorNotes
			preparedBase.ManualContext = request.ManualContext
			preparedBase.PreviousContinuity = previousContinuity
			preparedBase.PreviousChapterTail = previousChapterTail
			preparedBase.MainlineBeat = agents.CurrentMainlineEventBeat(outline, targets[index].Order)
			preparedBase.EventChapterCount = chapterCount
			preparedBase.EventSegmentIndex = index + 1
			preparedBase.SceneCard = batchSceneCard
			preparedBase.Context = batchContext
			preparedBase.CanonConstraints = batchCanon
			preparedBase.Draft = ""
			preparedBase.Critique = ""
			preparedBase.RetryCount = 0
			preparedBase.SaveEligible = false
			preparedBase.IsApproved = false
			preparedBase.Continuity = agents.ContinuityPacket{}
			preparedBase.ContinuityExtractionFailed = false
		}
		prepared := preparedBase
		prepared.GenerationID = generationID
		prepared.StreamSink = func(ctx context.Context, event agents.GenerationStreamEvent) error {
			select {
			case streamChan <- event:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		prepared.PreviousContinuity = previousContinuity
		prepared.PreviousChapterTail = previousChapterTail
		prepared.MainlineBeat = agents.CurrentMainlineEventBeat(outline, prepared.ChapterIndex)
		prepared.EventChapterCount = chapterCount
		prepared.EventSegmentIndex = index + 1
		if err := sse.send("context_meta", map[string]any{
			"chapter_index": prepared.ChapterIndex,
			"chapter_count": chapterCount,
			"segment":       index + 1,
			"context_stats": map[string]int{
				"context_lines":    1 + strings.Count(prepared.Context, "\n"),
				"scene_card_lines": 1 + strings.Count(prepared.SceneCard, "\n"),
			},
		}); err != nil {
			return
		}
		// 批次上下文整批共享：只在第一段发送正文，避免后续段重复传输。
		if index == 0 {
			if err := sse.send("context_detail", generationContextDetail(prepared)); err != nil {
				return
			}
		}

		segmentResultChan := make(chan struct {
			state *agents.GenerationState
			err   error
		}, 1)
		go func() {
			state, err := s.engine.(continuousSegmentEngine).RunContinuousSegment(generationCtx, prepared)
			segmentResultChan <- struct {
				state *agents.GenerationState
				err   error
			}{state: state, err: err}
		}()
		var finalState *agents.GenerationState
		var runErr error
		segmentDone := false
		for !segmentDone {
			select {
			case event := <-streamChan:
				if event.Type == agents.GenerationStreamEventToken {
					if err := sse.send("token", map[string]string{"token": event.Token}); err != nil {
						cancel(err)
						return
					}
				} else if event.Type == agents.GenerationStreamEventRetry {
					if err := sse.send("retry", map[string]any{"retry_count": event.RetryCount, "critique": event.Critique}); err != nil {
						cancel(err)
						return
					}
				} else if event.Type == agents.GenerationStreamEventStage {
					if err := sse.send("stage", map[string]string{"stage": event.Stage}); err != nil {
						cancel(err)
						return
					}
				}
			case result := <-segmentResultChan:
				finalState = result.state
				runErr = result.err
				segmentDone = true
			case <-generationCtx.Done():
				return
			}
		}
		canUseDraft := runErr == nil || (finalState != nil && finalState.SaveEligible && errors.Is(runErr, workflows.ErrReviewRetryLimit))
		if !canUseDraft || finalState == nil || strings.TrimSpace(finalState.Draft) == "" {
			if runErr == nil {
				runErr = errors.New("continuous segment generated no usable draft")
			}
			logGenerationDiagnostic(generationID, "chapter_generation", "error", publicErrorCode(runErr), runErr)
			partialErr = runErr
			failedChapterIndex = prepared.ChapterIndex
			break
		}
		chapters = append(chapters, strings.TrimSpace(finalState.Draft))
		if !previousContinuity.IsEmpty() && agents.HasContinuousRestartSignals(chapters[len(chapters)-1]) {
			// 回退时间线的那一章不可用：丢弃后再结束批次，只保留此前的章节。
			chapters = chapters[:len(chapters)-1]
			partialErr = errors.New("continuous segment restarted an earlier timeline")
			failedChapterIndex = prepared.ChapterIndex
			break
		}
		previousContinuity = agents.DeriveBatchContinuity(chapters[len(chapters)-1])
		previousChapterTail = lastRunes(chapters[len(chapters)-1], maxPreviousChapterTailRunes)
	}

	// 批次中途失败时，若已有完成章节则只保存这些章节，并以部分成功的终态告知前端。
	if partialErr != nil && len(chapters) == 0 {
		_ = sse.terminal(generationResult{
			GenerationID: generationID,
			Status:       generationStatusError,
			Message:      fmt.Sprintf("第 %d 章生成失败，请重试", failedChapterIndex),
			ErrorCode:    publicErrorCode(partialErr),
			Usage:        usageSnapshot(usageRecorder),
		})
		return
	}

	finalChapters := chapters
	savedTargets := targets[:len(chapters)]
	store, ok := s.chapterStore.(eventGenerationChapterStore)
	if !ok {
		sendGenerationError(sse, generationID, errors.New("event persistence is not configured"))
		return
	}
	// 部分保存时 generationCtx 可能已超时/取消，改用独立上下文，确保已完成章节能落库。
	saveCtx := generationCtx
	saveCancel := func() {}
	if partialErr != nil {
		saveCtx, saveCancel = context.WithTimeout(s.lifecycleCtx, 30*time.Second)
	}
	chapterIDs, saveErr := store.SaveEvent(saveCtx, savedTargets, generationID, finalChapters)
	saveCancel()
	if saveErr != nil {
		if partialErr != nil {
			_ = sse.terminal(generationResult{
				GenerationID: generationID,
				Status:       generationStatusError,
				Message:      fmt.Sprintf("第 %d 章生成失败，已完成章节也未能保存", failedChapterIndex),
				ErrorCode:    publicErrorCode(partialErr),
				Usage:        usageSnapshot(usageRecorder),
			})
			return
		}
		sendGenerationError(sse, generationID, saveErr)
		return
	}
	ids := make([]string, len(chapterIDs))
	// 派生处理使用独立预算，不与正文生成共享 GenerationTimeout 的剩余时间。
	derivedCtx, cancelDerived := context.WithTimeout(s.lifecycleCtx, s.config.derivedTimeout())
	defer cancelDerived()
	for index, chapterID := range chapterIDs {
		ids[index] = strconv.Itoa(chapterID)
		chapterState := &agents.GenerationState{
			GenerationID:               generationID,
			NovelID:                    strconv.Itoa(novelID),
			ChapterID:                  ids[index],
			ChapterIndex:               savedTargets[index].Order,
			Draft:                      finalChapters[index],
			ContinuityExtractionFailed: true,
		}
		// 派生始终走独立上下文，不受批次中途失败时 generationCtx 失效影响。
		publishCtx := derivedCtx
		publishCancel := func() {}
		if partialErr != nil {
			publishCtx, publishCancel = context.WithTimeout(s.lifecycleCtx, 30*time.Second)
		}
		publishErr := s.engine.PublishChapterGenerated(publishCtx, chapterState)
		publishCancel()
		statusCtx, statusCancel := context.WithTimeout(s.lifecycleCtx, 10*time.Second)
		derivedErr := s.finalizeDerivedAfterPublish(statusCtx, chapterID, generationID, publishErr)
		statusCancel()
		if derivedErr != nil {
			logGenerationDiagnostic(generationID, "derived_processing", "error", "derived_processing_failed", derivedErr)
		}
	}
	if partialErr != nil {
		// 已保存部分章节，但批次未完成：用 error 终态 + chapter_ids 让前端保留正文并提示续写。
		if err := sse.terminal(generationResult{
			GenerationID: generationID,
			Status:       generationStatusError,
			Message:      fmt.Sprintf("第 %d 章生成失败，已保存前 %d 章；可重试继续后续章节", failedChapterIndex, len(ids)),
			ErrorCode:    publicErrorCode(partialErr),
			ChapterID:    ids[0],
			ChapterIDs:   ids,
			Persisted:    true,
			Usage:        usageSnapshot(usageRecorder),
		}); err != nil {
			logGenerationDiagnostic(generationID, "terminal_delivery", "error", "terminal_delivery_failed", nil)
		}
		return
	}
	if err := sse.terminal(generationResult{
		GenerationID: generationID,
		Status:       generationStatusSuccess,
		Message:      fmt.Sprintf("连续写作批次已生成%d章；情节可在后续批次继续", len(ids)),
		ChapterID:    ids[0],
		ChapterIDs:   ids,
		Persisted:    true,
		Usage:        usageSnapshot(usageRecorder),
	}); err != nil {
		logGenerationDiagnostic(generationID, "terminal_delivery", "error", "terminal_delivery_failed", nil)
	}
}

// prepareBatchContext 为连续批次准备一次共享上下文：复用单章路径的
// architect → plot → director → librarian 流程，产出场景卡、背景资料与冻结账本约束。
// 只调用一次，整批复用；失败由调用方回退到内置提示。
func prepareBatchContext(
	ctx context.Context,
	engine generationEngine,
	generationID string,
	novelID int,
	idea string,
	outline string,
	editorNotes string,
	manualContext string,
	chapterCount int,
	target *generationChapterTarget,
) (*agents.GenerationState, error) {
	if engine == nil || target == nil {
		return nil, errors.New("batch context preparation requires engine and target")
	}
	state := &agents.GenerationState{
		GenerationID:        generationID,
		NovelID:             strconv.Itoa(novelID),
		ChapterID:           strconv.Itoa(target.ID),
		ChapterIndex:        target.Order,
		Idea:                idea,
		FullOutline:         outline,
		ExistingOutline:     outline,
		Outline:             outline,
		EditorNotes:         continuousSegmentNotes(editorNotes, 0, chapterCount),
		ManualContext:       manualContext,
		PreviousContinuity:  target.PreviousContinuity,
		PreviousChapterTail: target.PreviousChapterTail,
		EventChapterCount:   chapterCount,
		EventSegmentIndex:   1,
	}
	return engine.PrepareContext(ctx, state)
}

func continuousSegmentNotes(notes string, index, count int) string {
	instructions := fmt.Sprintf("连续写作批次第%d/%d段：承接上一段最后的动作、对话、人物位置和冲突现场，继续同一故事事件。这里的%d章只是本批次预计写作窗口，不代表事件必须结束；不要重新介绍人物、地点、能力或入口过程。本段在自然转折处结束，可以停在动作、信息变化、冲突升级或悬念节点；不要为了窗口结束压缩过渡、强行解决宏观事件或添加无关任务。", index+1, count, count)
	if value := strings.TrimSpace(notes); value != "" {
		return instructions + "\n" + value
	}
	return instructions
}

func lastRunes(value string, limit int) string {
	runes := []rune(strings.TrimSpace(value))
	if len(runes) > limit {
		runes = runes[len(runes)-limit:]
	}
	return string(runes)
}

func sendGenerationError(sse *generationSSEWriter, generationID string, err error) {
	_ = sse.terminal(generationResult{GenerationID: generationID, Status: generationStatusError, Message: "生成失败，请重试", ErrorCode: publicErrorCode(err)})
}

func publicErrorCode(err error) string {
	if errors.Is(err, context.Canceled) {
		return "generation_cancelled"
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return "generation_timeout"
	}
	if errors.Is(err, errGenerationChapterChanged) {
		return "chapter_changed"
	}
	if errors.Is(err, errGenerationEarlierChapterStale) || errors.Is(err, errGenerationPreviousChapterMissing) {
		return "generation_failed"
	}
	return "generation_failed"
}
