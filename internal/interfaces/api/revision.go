package api

import (
	"context"
	"errors"
	"net/http"
	"strings"

	"github.com/ai-novel/studio/ent"
	"github.com/ai-novel/studio/ent/chapter"
	"github.com/ai-novel/studio/internal/domain/agents"
	"github.com/go-chi/chi/v5"
)

// 章节局部改写/续写：选中一段文字让模型润色/扩写/缩写，或把光标处当作续写起点。
// 走 SSE 流式返回替换文本，不经过 Reviewer 闭环、不自动落库，由用户在编辑页确认后再保存。

type revisionEngine interface {
	RunRevision(context.Context, agents.RevisionRequest, func(string) error) error
}

type ReviseChapterRequest struct {
	ContextBefore string `json:"context_before,omitempty"`
	Selection     string `json:"selection,omitempty"`
	ContextAfter  string `json:"context_after,omitempty"`
	Instruction   string `json:"instruction,omitempty"`
}

func (s *Server) HandleReviseChapter(w http.ResponseWriter, r *http.Request) {
	if s.db == nil || s.engine == nil {
		http.Error(w, "server not configured", http.StatusInternalServerError)
		return
	}
	revision, ok := s.engine.(revisionEngine)
	if !ok {
		http.Error(w, "revision is not supported by the configured engine", http.StatusInternalServerError)
		return
	}
	chapterID, err := parseIntParam(chi.URLParam(r, "id"))
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	var req ReviseChapterRequest
	if err := decodeStrictJSONObjectWithLimit(w, r, &req, []string{
		"context_before", "selection", "context_after", "instruction",
	}, 1<<20); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	revisionReq := agents.RevisionRequest{
		ContextBefore: req.ContextBefore,
		Selection:     req.Selection,
		ContextAfter:  req.ContextAfter,
		Instruction:   req.Instruction,
	}
	if err := agents.ValidateRevisionRequest(&revisionReq); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	row, err := s.db.Chapter.Query().Where(chapter.ID(chapterID)).WithNovel().Only(r.Context())
	if err != nil {
		if ent.IsNotFound(err) {
			http.Error(w, "chapter not found", http.StatusNotFound)
			return
		}
		http.Error(w, "failed to load chapter", http.StatusInternalServerError)
		return
	}
	novelRow, err := row.Edges.NovelOrErr()
	if err != nil {
		http.Error(w, "failed to load chapter novel", http.StatusInternalServerError)
		return
	}
	novelID := novelRow.ID

	session := s.admitGeneration(w, r, novelID, generationSessionOptions{startMessage: "正在生成修改文本…"})
	if session == nil {
		return
	}
	defer session.close()
	generationID := session.generationID
	generationCtx := session.ctx
	sse := session.sse
	usageRecorder := session.usage

	tokens := make(chan string)
	errChan := make(chan error, 1)
	go func() {
		err := revision.RunRevision(generationCtx, revisionReq, func(content string) error {
			select {
			case tokens <- content:
				return nil
			case <-generationCtx.Done():
				return generationCtx.Err()
			}
		})
		close(tokens)
		errChan <- err
	}()

	var builder strings.Builder
	protocolFailed := false
	for token := range tokens {
		builder.WriteString(token)
		if protocolFailed {
			continue
		}
		if sendErr := sse.send("token", map[string]string{"token": token}); sendErr != nil {
			protocolFailed = true
			session.cancelGeneration(sendErr)
		}
	}
	runErr := <-errChan
	result := generationResult{
		GenerationID: generationID,
		Usage:        usageSnapshot(usageRecorder),
	}
	switch {
	case runErr == nil:
		result.Status = generationStatusSuccess
		result.Text = builder.String()
	case errors.Is(runErr, context.Canceled) || errors.Is(runErr, errGenerationCancelled):
		result.Status = generationStatusCancelled
		result.Message = "改写已取消"
		result.ErrorCode = "generation_cancelled"
	case errors.Is(runErr, context.DeadlineExceeded):
		result.Status = generationStatusError
		result.Message = "改写超时，请稍后重试"
		result.ErrorCode = "generation_timeout"
	default:
		result.Status = generationStatusError
		result.Message = "改写失败，请重试"
		result.ErrorCode = "generation_failed"
	}
	if protocolFailed {
		result = generationResult{
			GenerationID: generationID,
			Status:       generationStatusError,
			Message:      "生成连接协议异常",
			ErrorCode:    "generation_protocol_error",
			Usage:        usageSnapshot(usageRecorder),
		}
	}
	s.recordNovelUsage(s.lifecycleCtx, novelID, result.Usage)
	s.recordGenerationHistory(s.lifecycleCtx, novelID, "revision", result)
	_ = sse.terminal(result)
}
