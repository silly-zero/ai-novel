package workflows

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ai-novel/studio/internal/domain/agents"
	"github.com/ai-novel/studio/internal/domain/events"
)

type workflowEventBusFake struct {
	publish func(context.Context, events.Event) error
}

func (b *workflowEventBusFake) Publish(ctx context.Context, event events.Event) error {
	return b.publish(ctx, event)
}

func (b *workflowEventBusFake) Subscribe(string, events.Handler) string { return "" }
func (b *workflowEventBusFake) Unsubscribe(string, string)              {}

type workflowLLMFake struct {
	streamCalls          int
	reviewCalls          int
	plotCalls            int
	directorCalls        int
	passOn               int
	reviewProtocolFailOn int
	draft                string
	drafts               []string
	truncatedCalls       map[int]bool
}

func (f *workflowLLMFake) Generate(_ context.Context, systemPrompt, _ string) (string, error) {
	if strings.Contains(systemPrompt, "资深网文编剧") {
		f.plotCalls++
		return `{"chapter_goal":"完成调查","must_happen":["找到线索"],"must_not_happen":["揭晓真相"],"end_state":"决定继续追查"}`, nil
	}
	if strings.Contains(systemPrompt, "资深小说主编") {
		f.directorCalls++
		return "场景卡", nil
	}
	if strings.Contains(systemPrompt, "审查员") {
		isRepair := strings.Contains(systemPrompt, "修复上一次输出")
		if !isRepair {
			f.reviewCalls++
		}
		if f.reviewProtocolFailOn > 0 && f.reviewCalls >= f.reviewProtocolFailOn {
			return "not json CANARY_RESPONSE", nil
		}
		passed := f.passOn > 0 && f.reviewCalls >= f.passOn
		if passed {
			return `{"passed":true,"continuity_assessment":{"chapter_head":null,"chapter_tail":{"satisfied":true,"evidence":"文"}},"contract_assessment":{"goal":{"satisfied":true,"evidence":"主角完成了调查目标。"},"must_happen":[{"satisfied":true,"evidence":"主角找到了关键线索。"}],"must_not_happen":[{"satisfied":true,"evidence":"正文未揭晓真相"}],"end_state":{"satisfied":true,"evidence":"他决定继续追查。"}},"critique":""}`, nil
		}
		return `{"passed":true,"continuity_assessment":{"chapter_head":null,"chapter_tail":{"satisfied":true,"evidence":"文"}},"contract_assessment":{"goal":{"satisfied":true,"evidence":"主角完成了调查目标。"},"must_happen":[{"satisfied":false,"evidence":"正文没有找到线索"}],"must_not_happen":[{"satisfied":true,"evidence":"正文未揭晓真相"}],"end_state":{"satisfied":true,"evidence":"他决定继续追查。"}},"critique":""}`, nil
	}
	return "unused", nil
}

func (f *workflowLLMFake) StreamGenerate(
	_ context.Context,
	_, _ string,
	onChunk func(string) error,
) error {
	f.streamCalls++
	draft := f.draft
	if len(f.drafts) > 0 {
		index := f.streamCalls - 1
		if index >= len(f.drafts) {
			index = len(f.drafts) - 1
		}
		draft = f.drafts[index]
	}
	if draft == "" {
		core := "主角完成了调查目标。主角找到了关键线索。他决定继续追查。"
		draft = core + strings.Repeat("文", 2500-len([]rune(core)))
	}
	if f.truncatedCalls != nil && f.truncatedCalls[f.streamCalls] {
		_ = onChunk(draft)
		return agents.ErrModelOutputTruncated
	}
	return onChunk(draft)
}

func newReviewerLoopEngine(t *testing.T, llm *workflowLLMFake) *WorkflowEngine {
	t.Helper()
	engine, err := NewWorkflowEngine(
		agents.NewArchitectAgent(llm),
		agents.NewPlotAgent(llm),
		agents.NewDirectorAgent(llm),
		agents.NewLibrarianAgent(nil, nil, nil, nil, nil, agents.LibrarianConfig{}),
		agents.NewWriterAgent(llm),
		agents.NewReviewerAgent(llm),
		nil,
	)
	if err != nil {
		t.Fatal(err)
	}
	return engine
}

func TestRunContinuousSegmentAllowsSlightlyLongDraft(t *testing.T) {
	llm := &workflowLLMFake{draft: strings.Repeat("文", 4001)}
	engine := newReviewerLoopEngine(t, llm)
	state := &agents.GenerationState{
		EventChapterCount: 3,
		EventSegmentIndex: 1,
		ChapterIndex:      1,
		Outline:           "连续情节",
		SceneCard:         "场景卡",
		Context:           "背景",
	}

	finalState, err := engine.RunContinuousSegment(context.Background(), state)
	if err != nil {
		t.Fatalf("RunContinuousSegment returned error: %v", err)
	}
	if finalState != state || len([]rune(finalState.Draft)) != 4001 {
		t.Fatalf("final state = %#v", finalState)
	}
}

func TestRunContinuousSegmentRejectsBlockingDraftIssue(t *testing.T) {
	llm := &workflowLLMFake{draft: strings.Repeat("文", 4000) + "【场景卡】"}
	engine := newReviewerLoopEngine(t, llm)
	state := &agents.GenerationState{
		EventChapterCount: 3,
		EventSegmentIndex: 1,
	}

	finalState, err := engine.RunContinuousSegment(context.Background(), state)
	if err == nil || !strings.Contains(err.Error(), "content failed validation") {
		t.Fatalf("RunContinuousSegment error = %v, want validation error", err)
	}
	var coder interface{ SafeDiagnosticCode() string }
	if !errors.As(err, &coder) || coder.SafeDiagnosticCode() != "prompt_label_leak" {
		t.Fatalf("error = %#v, want prompt_label_leak diagnostic code", err)
	}
	if finalState == nil || finalState.Draft == "" {
		t.Fatalf("final state = %#v", finalState)
	}
	if llm.streamCalls != 1 {
		t.Fatalf("streamCalls = %d, want no retry for non-length issue", llm.streamCalls)
	}
}

func TestRunContinuousSegmentRetriesTruncatedDraftOnce(t *testing.T) {
	llm := &workflowLLMFake{drafts: []string{
		strings.Repeat("文", 300),
		strings.Repeat("文", 1200),
	}}
	engine := newReviewerLoopEngine(t, llm)
	state := &agents.GenerationState{
		EventChapterCount: 3,
		EventSegmentIndex: 2,
	}

	finalState, err := engine.RunContinuousSegment(context.Background(), state)
	if err != nil {
		t.Fatalf("RunContinuousSegment returned error: %v", err)
	}
	if finalState == nil || len([]rune(finalState.Draft)) != 1200 {
		t.Fatalf("final state = %#v", finalState)
	}
	if llm.streamCalls != 2 {
		t.Fatalf("streamCalls = %d, want one retry", llm.streamCalls)
	}
}

func TestRunContinuousSegmentReportsContentTooShortAfterRetry(t *testing.T) {
	llm := &workflowLLMFake{drafts: []string{
		strings.Repeat("文", 300),
		strings.Repeat("文", 400),
	}}
	engine := newReviewerLoopEngine(t, llm)
	state := &agents.GenerationState{
		EventChapterCount: 3,
		EventSegmentIndex: 2,
	}

	_, err := engine.RunContinuousSegment(context.Background(), state)
	var coder interface{ SafeDiagnosticCode() string }
	if err == nil || !errors.As(err, &coder) || coder.SafeDiagnosticCode() != "content_too_short" {
		t.Fatalf("error = %#v, want content_too_short diagnostic code", err)
	}
	if llm.streamCalls != 2 {
		t.Fatalf("streamCalls = %d, want exactly one retry", llm.streamCalls)
	}
}

func TestRunContinuousSegmentContinuesTruncatedOutput(t *testing.T) {
	llm := &workflowLLMFake{
		drafts:         []string{strings.Repeat("文", 3000), strings.Repeat("甲", 2600)},
		truncatedCalls: map[int]bool{1: true},
	}
	engine := newReviewerLoopEngine(t, llm)
	state := &agents.GenerationState{
		EventChapterCount: 3,
		EventSegmentIndex: 2,
	}

	finalState, err := engine.RunContinuousSegment(context.Background(), state)
	if err != nil {
		t.Fatalf("RunContinuousSegment returned error: %v", err)
	}
	// 截断后保留已写正文，把续写内容追加在后面，而不是整段重写。
	if finalState == nil || len([]rune(finalState.Draft)) != 5600 {
		t.Fatalf("final draft runes = %d, want 5600 (3000 kept + 2600 continued)", len([]rune(finalState.Draft)))
	}
	if !strings.HasPrefix(finalState.Draft, strings.Repeat("文", 3000)) {
		t.Fatal("continued draft lost the already-written prefix")
	}
	if llm.streamCalls != 2 {
		t.Fatalf("streamCalls = %d, want one continuation after truncation", llm.streamCalls)
	}
}

func TestRunContinuousSegmentFailsWhenTruncatedDraftUnusable(t *testing.T) {
	llm := &workflowLLMFake{
		drafts:         []string{strings.Repeat("文", 300), strings.Repeat("文", 300)},
		truncatedCalls: map[int]bool{1: true, 2: true},
	}
	engine := newReviewerLoopEngine(t, llm)
	state := &agents.GenerationState{
		EventChapterCount: 3,
		EventSegmentIndex: 2,
	}

	_, err := engine.RunContinuousSegment(context.Background(), state)
	var coder interface{ SafeDiagnosticCode() string }
	if err == nil || !errors.As(err, &coder) || coder.SafeDiagnosticCode() != "content_too_short" {
		t.Fatalf("error = %#v, want content_too_short diagnostic code", err)
	}
	// 初次生成 + 两次续写（上限）+ 一次补写重写。
	if llm.streamCalls != 4 {
		t.Fatalf("streamCalls = %d, want 4 (initial + 2 continuations + 1 rewrite)", llm.streamCalls)
	}
}

func TestRunChapterGenerationSoftApprovesReviewerProtocolFailure(t *testing.T) {
	llm := &workflowLLMFake{reviewProtocolFailOn: 1}
	engine := newReviewerLoopEngine(t, llm)
	state := &agents.GenerationState{
		FullOutline:  "人工大纲：主角调查身世",
		ChapterIndex: 1,
	}
	finalState, err := engine.RunChapterGeneration(context.Background(), state)
	if err != nil {
		t.Fatalf("RunChapterGeneration returned error: %v", err)
	}
	if finalState == nil || !finalState.IsApproved || finalState.RetryCount != 0 {
		t.Fatalf("final state = %#v, want soft-approved without retries", finalState)
	}
}

func TestRunChapterGenerationContinuesTruncatedDraftBeforeReview(t *testing.T) {
	llm := &workflowLLMFake{
		drafts:         []string{strings.Repeat("文", 3000), strings.Repeat("甲", 2600)},
		truncatedCalls: map[int]bool{1: true},
		passOn:         1,
	}
	engine := newReviewerLoopEngine(t, llm)
	state := &agents.GenerationState{
		FullOutline:  "第1章：主角出发",
		ChapterIndex: 1,
	}

	finalState, err := engine.RunChapterGeneration(context.Background(), state)
	if err != nil {
		t.Fatalf("RunChapterGeneration returned error: %v", err)
	}
	if finalState == nil || !finalState.IsApproved {
		t.Fatalf("final state = %#v, want approved after truncation continuation", finalState)
	}
	// 截断后保留已写正文并续写，最终草稿是两段拼接（超长由保存阶段自动拆章）。
	if len([]rune(finalState.Draft)) != 5600 {
		t.Fatalf("draft runes = %d, want 5600 (3000 kept + 2600 continued)", len([]rune(finalState.Draft)))
	}
	if llm.streamCalls != 2 {
		t.Fatalf("streamCalls = %d, want exactly one truncation continuation", llm.streamCalls)
	}
	// 截断续写走的是 writer 分支，不占用 Reviewer 的 3 次重试预算。
	if finalState.RetryCount != 0 {
		t.Fatalf("RetryCount = %d, want 0 (truncation continuation is separate)", finalState.RetryCount)
	}
	if llm.reviewCalls != 1 {
		t.Fatalf("reviewCalls = %d, want 1 (review after continuation)", llm.reviewCalls)
	}
}

func TestRunChapterGenerationReviewerRunsAfterContinuationLimit(t *testing.T) {
	llm := &workflowLLMFake{
		drafts:         []string{strings.Repeat("文", 3000)},
		truncatedCalls: map[int]bool{1: true, 2: true, 3: true},
		passOn:         1,
	}
	engine := newReviewerLoopEngine(t, llm)
	state := &agents.GenerationState{
		FullOutline:  "第1章：主角出发",
		ChapterIndex: 1,
	}

	if _, err := engine.RunChapterGeneration(context.Background(), state); err != nil {
		t.Fatalf("RunChapterGeneration returned error: %v", err)
	}
	// 续写最多 maxTruncationContinuations 次；达到上限后仍截断也交给 Reviewer，不再无限续写。
	if llm.streamCalls != 1+maxTruncationContinuations {
		t.Fatalf("streamCalls = %d, want %d (initial + continuation limit)", llm.streamCalls, 1+maxTruncationContinuations)
	}
}

func TestRunChapterGenerationStopsAtInvalidStructuredOutline(t *testing.T) {
	llm := &workflowLLMFake{}
	engine := newReviewerLoopEngine(t, llm)
	outline := "第2章：不应出现在错误消息中的秘密事件"
	state := &agents.GenerationState{
		FullOutline:  outline,
		ChapterIndex: 1,
	}

	finalState, err := engine.RunChapterGeneration(context.Background(), state)
	var stageErr *WorkflowStageError
	if !errors.As(err, &stageErr) || stageErr.Stage != WorkflowStageArchitect {
		t.Fatalf("error = %v, want architect stage", err)
	}
	var diagnosticCoder interface{ SafeDiagnosticCode() string }
	if !errors.As(err, &diagnosticCoder) || diagnosticCoder.SafeDiagnosticCode() != "current_chapter_missing" {
		t.Fatalf("error did not preserve Architect issue code: %v", err)
	}
	if !strings.Contains(err.Error(), "workflow stage failed") {
		t.Fatalf("unexpected safe error = %q", err.Error())
	}
	if strings.Contains(err.Error(), outline) || strings.Contains(err.Error(), "current_chapter_missing") {
		t.Fatalf("error leaked outline: %v", err)
	}
	if finalState != nil {
		t.Fatalf("final state = %#v, want nil", finalState)
	}
	if llm.plotCalls != 0 || llm.directorCalls != 0 || llm.streamCalls != 0 || llm.reviewCalls != 0 {
		t.Fatalf("downstream calls = plot %d director %d writer %d reviewer %d", llm.plotCalls, llm.directorCalls, llm.streamCalls, llm.reviewCalls)
	}
}

func TestRunChapterGenerationKeepsNonstandardManualOutlineCompatible(t *testing.T) {
	llm := &workflowLLMFake{passOn: 1}
	engine := newReviewerLoopEngine(t, llm)
	state := &agents.GenerationState{
		FullOutline:  "人工大纲：主角调查身世",
		ChapterIndex: 1,
	}

	finalState, err := engine.RunChapterGeneration(context.Background(), state)
	if err != nil {
		t.Fatal(err)
	}
	if finalState == nil || !finalState.IsApproved || finalState.MainlineBeat != (agents.MainlineEventBeat{}) {
		t.Fatalf("final state = %#v", finalState)
	}
	if llm.plotCalls != 1 || llm.directorCalls != 1 || llm.streamCalls != 1 || llm.reviewCalls != 1 {
		t.Fatalf("calls = plot %d director %d writer %d reviewer %d", llm.plotCalls, llm.directorCalls, llm.streamCalls, llm.reviewCalls)
	}
}

func TestPreparedContextIsReusedByChapterGeneration(t *testing.T) {
	llm := &workflowLLMFake{passOn: 1}
	engine := newReviewerLoopEngine(t, llm)
	state := &agents.GenerationState{
		FullOutline:  "人工大纲：主角调查身世",
		ChapterIndex: 1,
	}

	prepared, err := engine.PrepareContext(context.Background(), state)
	if err != nil {
		t.Fatal(err)
	}
	if !prepared.ContextPrepared {
		t.Fatal("prepared context was not marked ready")
	}
	prepared.Context = "本次已冻结的背景"

	finalState, err := engine.RunChapterGeneration(context.Background(), prepared)
	if err != nil {
		t.Fatal(err)
	}
	if finalState.Context != "本次已冻结的背景" || !finalState.ContextPrepared {
		t.Fatalf("final context state = %#v", finalState)
	}
	if llm.plotCalls != 1 || llm.directorCalls != 1 {
		t.Fatalf("context agents reran: plot=%d director=%d", llm.plotCalls, llm.directorCalls)
	}
}

func TestDirectChapterGenerationStillPreparesContext(t *testing.T) {
	llm := &workflowLLMFake{passOn: 1}
	engine := newReviewerLoopEngine(t, llm)
	state := &agents.GenerationState{
		FullOutline:  "人工大纲：主角调查身世",
		ChapterIndex: 1,
		Context:      "外部旧背景",
	}

	finalState, err := engine.RunChapterGeneration(context.Background(), state)
	if err != nil {
		t.Fatal(err)
	}
	if !finalState.ContextPrepared || finalState.Context != "（暂无背景资料，请根据大纲自由发挥）" {
		t.Fatalf("final context state = %#v", finalState)
	}
}

func TestFailedContextPreparationDoesNotSetReadyMarker(t *testing.T) {
	llm := &workflowLLMFake{}
	engine := newReviewerLoopEngine(t, llm)
	state := &agents.GenerationState{
		FullOutline: "人工大纲：主角调查身世",
	}

	if _, err := engine.PrepareContext(context.Background(), state); err == nil {
		t.Fatal("PrepareContext() error = nil")
	}
	if state.ContextPrepared {
		t.Fatal("failed preparation marked context ready")
	}
}

func assertReviewRetryLimit(t *testing.T, err error) {
	t.Helper()
	if !errors.Is(err, ErrReviewRetryLimit) {
		t.Fatalf("error = %v, want review retry limit", err)
	}
	var stageErr *WorkflowStageError
	if !errors.As(err, &stageErr) || stageErr.Stage != WorkflowStageReviewer {
		t.Fatalf("error = %v, want reviewer stage", err)
	}
	if err.Error() != "workflow stage failed" {
		t.Fatalf("unsafe retry-limit error = %q", err.Error())
	}
}

func TestReviewRetryLimitErrorKeepsSafeAreaPrivate(t *testing.T) {
	err := NewWorkflowStageError(
		WorkflowStageReviewer,
		&reviewRetryLimitError{reviewArea: "contract_goal"},
	)
	if !errors.Is(err, ErrReviewRetryLimit) {
		t.Fatalf("error = %v, want review retry limit", err)
	}
	var areaCoder interface{ SafeReviewArea() string }
	if !errors.As(err, &areaCoder) {
		t.Fatalf("error = %#v, missing safe review area", err)
	}
	if areaCoder.SafeReviewArea() != "contract_goal" {
		t.Fatalf("area = %q, want contract_goal", areaCoder.SafeReviewArea())
	}
	if err.Error() != "workflow stage failed" || strings.Contains(err.Error(), "contract_goal") {
		t.Fatalf("unsafe error = %q", err.Error())
	}
}

func TestWorkflowStageErrorDoesNotRenderCause(t *testing.T) {
	cause := errors.New("CANARY_PROMPT CANARY_DRAFT CANARY_RESPONSE CANARY_EVIDENCE")
	err := NewWorkflowStageError(WorkflowStageWriter, cause)
	if err.Error() != "workflow stage failed" {
		t.Fatalf("Error() = %q", err.Error())
	}
	if !errors.Is(err, cause) {
		t.Fatal("stage error did not preserve cause chain")
	}
	if strings.Contains(err.Error(), "CANARY") {
		t.Fatalf("stage error leaked cause: %s", err)
	}
}

func TestRunChapterGenerationStopsAfterThreeRewrites(t *testing.T) {
	llm := &workflowLLMFake{}
	engine := newReviewerLoopEngine(t, llm)
	var retries []int
	state := &agents.GenerationState{
		ChapterIndex:    1,
		ExistingOutline: "大纲",
		Outline:         "本章大纲",
		ChapterContract: agents.ChapterContract{
			Goal:          "完成调查",
			MustHappen:    []string{"找到线索"},
			MustNotHappen: []string{"揭晓真相"},
			EndState:      "决定继续追查",
		},
		SceneCard: "场景卡",
		Context:   "背景",
		StreamSink: func(_ context.Context, event agents.GenerationStreamEvent) error {
			if event.Type == agents.GenerationStreamEventRetry {
				retries = append(retries, event.RetryCount)
			}
			return nil
		},
	}

	finalState, err := engine.RunChapterGeneration(context.Background(), state)
	assertReviewRetryLimit(t, err)
	if strings.Contains(err.Error(), "正文没有找到线索") {
		t.Fatalf("retry-limit error leaked critique: %v", err)
	}
	if finalState == nil || finalState.RetryCount != 3 || finalState.IsApproved || !finalState.SaveEligible {
		t.Fatalf("final state = %#v", finalState)
	}
	var areaCoder interface{ SafeReviewArea() string }
	if !errors.As(err, &areaCoder) || areaCoder.SafeReviewArea() != "contract_must_happen" {
		t.Fatalf("error = %#v", err)
	}
	if llm.streamCalls != 4 || llm.reviewCalls != 4 {
		t.Fatalf("writer calls = %d, reviewer calls = %d, want 4 each", llm.streamCalls, llm.reviewCalls)
	}
	if len(retries) != 3 || retries[0] != 1 || retries[1] != 2 || retries[2] != 3 {
		t.Fatalf("retry events = %v, want [1 2 3]", retries)
	}
}

func TestRunChapterGenerationRetriesDeterministicFailuresWithoutReviewerLLM(t *testing.T) {
	llm := &workflowLLMFake{draft: strings.Repeat("文", 2500) + "【场景卡】"}
	engine := newReviewerLoopEngine(t, llm)
	var retries []int
	state := &agents.GenerationState{
		ChapterIndex:    1,
		ExistingOutline: "大纲",
		Outline:         "本章大纲",
		SceneCard:       "场景卡",
		Context:         "背景",
		StreamSink: func(_ context.Context, event agents.GenerationStreamEvent) error {
			if event.Type == agents.GenerationStreamEventRetry {
				retries = append(retries, event.RetryCount)
			}
			return nil
		},
	}

	finalState, err := engine.RunChapterGeneration(context.Background(), state)
	assertReviewRetryLimit(t, err)
	if strings.Contains(err.Error(), "内部提示标签") {
		t.Fatalf("retry-limit error leaked deterministic critique: %v", err)
	}
	if finalState == nil || finalState.RetryCount != 3 || finalState.IsApproved || finalState.SaveEligible {
		t.Fatalf("final state = %#v", finalState)
	}
	if llm.streamCalls != 4 || llm.reviewCalls != 0 {
		t.Fatalf("writer calls = %d, reviewer calls = %d, want 4 and 0", llm.streamCalls, llm.reviewCalls)
	}
	if len(retries) != 3 || retries[0] != 1 || retries[1] != 2 || retries[2] != 3 {
		t.Fatalf("retry events = %v, want [1 2 3]", retries)
	}
	if !strings.Contains(finalState.Critique, "内部提示标签") {
		t.Fatalf("critique = %q", finalState.Critique)
	}
}

func TestRunChapterGenerationDistinguishesReviewerProtocolFailure(t *testing.T) {
	llm := &workflowLLMFake{reviewProtocolFailOn: 3}
	engine := newReviewerLoopEngine(t, llm)
	var retries []int
	state := &agents.GenerationState{
		ChapterIndex:    1,
		ExistingOutline: "大纲",
		Outline:         "本章大纲",
		ChapterContract: agents.ChapterContract{
			Goal:          "完成调查",
			MustHappen:    []string{"找到线索"},
			MustNotHappen: []string{"揭晓真相"},
			EndState:      "决定继续追查",
		},
		SceneCard: "场景卡",
		Context:   "背景",
		StreamSink: func(_ context.Context, event agents.GenerationStreamEvent) error {
			if event.Type == agents.GenerationStreamEventRetry {
				retries = append(retries, event.RetryCount)
			}
			return nil
		},
	}

	finalState, err := engine.RunChapterGeneration(context.Background(), state)

	if err != nil || finalState == nil || !finalState.IsApproved || finalState.RetryCount != 2 {
		t.Fatalf("finalState=%#v err=%v", finalState, err)
	}
	if finalState.ReviewFailureArea != "" || finalState.Critique != "" {
		t.Fatalf("review state=%#v", finalState)
	}
	if !slices.Equal(retries, []int{1, 2}) ||
		llm.streamCalls != 3 || llm.reviewCalls != 3 {
		t.Fatalf("retries=%v writer=%d reviewer=%d", retries, llm.streamCalls, llm.reviewCalls)
	}
	if finalState.Draft == "" {
		t.Fatal("final draft is empty")
	}
}

func TestRunChapterGenerationStopsRewritingAfterApproval(t *testing.T) {
	llm := &workflowLLMFake{passOn: 2}
	engine := newReviewerLoopEngine(t, llm)
	var retries int
	state := &agents.GenerationState{
		ChapterIndex:    1,
		ExistingOutline: "大纲",
		Outline:         "本章大纲",
		ChapterContract: agents.ChapterContract{
			Goal:          "完成调查",
			MustHappen:    []string{"找到线索"},
			MustNotHappen: []string{"揭晓真相"},
			EndState:      "决定继续追查",
		},
		SceneCard: "场景卡",
		Context:   "背景",
		StreamSink: func(_ context.Context, event agents.GenerationStreamEvent) error {
			if event.Type == agents.GenerationStreamEventRetry {
				retries++
			}
			return nil
		},
	}

	finalState, err := engine.RunChapterGeneration(context.Background(), state)
	if err != nil {
		t.Fatal(err)
	}
	if !finalState.IsApproved || finalState.RetryCount != 1 || retries != 1 {
		t.Fatalf("final state = %#v, retry events = %d", finalState, retries)
	}
	if llm.streamCalls != 2 || llm.reviewCalls != 2 {
		t.Fatalf("writer calls = %d, reviewer calls = %d, want 2 each", llm.streamCalls, llm.reviewCalls)
	}
}

func TestPublishChapterGeneratedUsesCallerContext(t *testing.T) {
	publishCtx, cancelPublish := context.WithTimeout(context.Background(), time.Second)
	defer cancelPublish()

	bus := &workflowEventBusFake{
		publish: func(ctx context.Context, event events.Event) error {
			deadline, ok := ctx.Deadline()
			if !ok || time.Until(deadline) <= 0 {
				t.Fatal("publish context has no active deadline")
			}
			generated, ok := event.(events.ChapterGeneratedEvent)
			if !ok {
				t.Fatalf("event type = %T", event)
			}
			if generated.GenerationID != "generation-1" ||
				generated.NovelID != "7" ||
				generated.ChapterID != "11" || generated.ChapterIndex != 4 ||
				generated.Content != "正文" {
				t.Fatalf("event = %#v", generated)
			}
			return nil
		},
	}
	engine := &WorkflowEngine{eventBus: bus}

	if err := engine.PublishChapterGenerated(publishCtx, &agents.GenerationState{
		GenerationID: "generation-1",
		NovelID:      "7",
		ChapterID:    "11",
		ChapterIndex: 4,
		Draft:        "正文",
	}); err != nil {
		t.Fatalf("PublishChapterGenerated returned error: %v", err)
	}
}

func TestPublishChapterGeneratedPropagatesCallerCancellation(t *testing.T) {
	publishCtx, cancelPublish := context.WithCancel(context.Background())
	cancelPublish()

	bus := &workflowEventBusFake{
		publish: func(ctx context.Context, _ events.Event) error {
			return ctx.Err()
		},
	}
	engine := &WorkflowEngine{eventBus: bus}

	if err := engine.PublishChapterGenerated(publishCtx, &agents.GenerationState{}); !errors.Is(err, context.Canceled) {
		t.Fatalf("PublishChapterGenerated error = %v, want context canceled", err)
	}
}
