package api

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/ai-novel/studio/internal/domain/agents"
	modeldomain "github.com/ai-novel/studio/internal/domain/model"
)

// generationSession 封装一次流式生成请求的公共前置流程：
// 生成 ID、请求级超时与用量记录、小说级互斥（generationGuard）、全局模型并发容量（modelCapacity）、
// SSE 写超时解除、SSE writer 初始化与 start 事件。
// 单章生成与连续批次生成共用它，避免两份入口的准入/生命周期逻辑再次漂移。
//
// 生命周期约定：
//   - admit 成功后，lease 与 capacity 由 session 持有；
//   - 调用方若自行接管后台 goroutine（单章路径），在交接前调用 detach()，
//     之后由调用方负责 release；
//   - 否则 session 通过 release() 释放（连续批次路径）。
type generationSession struct {
	server       *Server
	generationID string
	novelID      int
	ctx          context.Context
	cancel       context.CancelCauseFunc
	cancelTimer  context.CancelFunc
	usage        *modeldomain.UsageRecorder
	sse          *generationSSEWriter

	leaseHeld    bool
	capacityHeld bool
}

type generationSessionOptions struct {
	// startMessage 为 start 事件里的 message 文案。
	startMessage string
}

// admitGeneration 执行准入并初始化 SSE。失败时已写出 HTTP 错误并返回 nil。
// 返回的 session 必须被 close()（或 detach() 交接给后台 goroutine）。
func (s *Server) admitGeneration(
	w http.ResponseWriter,
	r *http.Request,
	novelID int,
	opts generationSessionOptions,
) *generationSession {
	generationID, err := agents.NewGenerationID()
	if err != nil {
		http.Error(w, "failed to create generation id", http.StatusInternalServerError)
		return nil
	}
	deadlineCtx, deadlineCancel := context.WithTimeout(r.Context(), s.config.GenerationTimeout)
	usageRecorder := &modeldomain.UsageRecorder{}
	deadlineCtx = modeldomain.WithUsageRecorder(deadlineCtx, usageRecorder)
	generationCtx, cancelGeneration := context.WithCancelCause(deadlineCtx)
	session := &generationSession{
		server:       s,
		generationID: generationID,
		novelID:      novelID,
		ctx:          generationCtx,
		cancel:       cancelGeneration,
		cancelTimer:  deadlineCancel,
		usage:        usageRecorder,
	}
	if !s.generationGuard.acquire(novelID, generationID, generationCtx, cancelGeneration) {
		session.cleanupContext()
		http.Error(w, "该小说正在生成，请等待当前任务完成后再试", http.StatusConflict)
		return nil
	}
	session.leaseHeld = true
	if !s.modelCapacity.tryAcquire() {
		session.close()
		w.Header().Set("Retry-After", "1")
		http.Error(w, "模型正在处理其他任务，请稍后再试", http.StatusTooManyRequests)
		return nil
	}
	session.capacityHeld = true

	if err := http.NewResponseController(w).SetWriteDeadline(time.Time{}); err != nil && !errors.Is(err, http.ErrNotSupported) {
		logGenerationDiagnostic(generationID, "admission", "error", "write_deadline_clear_failed", nil)
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache, no-store")
	w.Header().Set("Connection", "keep-alive")
	if _, ok := w.(http.Flusher); !ok {
		session.close()
		http.Error(w, "Streaming unsupported!", http.StatusInternalServerError)
		return nil
	}
	session.sse = newGenerationSSEWriter(w, http.NewResponseController(w))
	if err := session.sse.send("start", map[string]string{
		"generation_id": generationID,
		"message":       opts.startMessage,
	}); err != nil {
		session.cancelGeneration(err)
		session.close()
		return nil
	}
	return session
}

func (session *generationSession) cancelGeneration(cause error) {
	if session == nil || session.cancel == nil {
		return
	}
	session.cancel(cause)
}

func (session *generationSession) cleanupContext() {
	if session == nil {
		return
	}
	if session.cancel != nil {
		session.cancel(context.Canceled)
	}
	if session.cancelTimer != nil {
		session.cancelTimer()
	}
}

// detach 把 lease 与 capacity 的所有权交给调用方（用于把生成放到后台 goroutine 的路径）。
// 调用方此后负责调用 server.releaseGenerationAdmission。
func (session *generationSession) detach() {
	if session == nil {
		return
	}
	session.leaseHeld = false
	session.capacityHeld = false
}

// release 释放 session 持有的 lease 与 capacity（幂等）。
func (session *generationSession) release() {
	if session == nil {
		return
	}
	if session.leaseHeld {
		session.server.generationGuard.release(session.novelID, session.generationID)
		session.leaseHeld = false
	}
	if session.capacityHeld {
		session.server.modelCapacity.release()
		session.capacityHeld = false
	}
}

// close 释放准入资源并清理请求级上下文（用于处理器返回前的 defer）。
func (session *generationSession) close() {
	if session == nil {
		return
	}
	session.release()
	session.cleanupContext()
}

func (s *Server) releaseGenerationAdmission(novelID int, generationID string) {
	s.generationGuard.release(novelID, generationID)
	s.modelCapacity.release()
}
