package model

import (
	"context"
	"sync"
)

// TokenUsage 是一次或累计的模型 token 用量。
type TokenUsage struct {
	PromptTokens     int `json:"prompt_tokens"`
	CompletionTokens int `json:"completion_tokens"`
	TotalTokens      int `json:"total_tokens"`
}

// UsageRecorder 汇总一次生成请求内的全部模型调用用量，由请求级 ctx 携带。
type UsageRecorder struct {
	mu    sync.Mutex
	usage TokenUsage
}

// Add 累加一次模型调用的用量；调用方可能并发，内部做同步保护。
func (r *UsageRecorder) Add(usage TokenUsage) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.usage.PromptTokens += usage.PromptTokens
	r.usage.CompletionTokens += usage.CompletionTokens
	r.usage.TotalTokens += usage.TotalTokens
}

// Snapshot 返回当前累计用量。
func (r *UsageRecorder) Snapshot() TokenUsage {
	if r == nil {
		return TokenUsage{}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.usage
}

type usageRecorderContextKey struct{}

// WithUsageRecorder 把用量记录器挂到 ctx 上；下游 LLM 适配器通过 ReportUsage 上报。
func WithUsageRecorder(ctx context.Context, recorder *UsageRecorder) context.Context {
	if recorder == nil {
		return ctx
	}
	return context.WithValue(ctx, usageRecorderContextKey{}, recorder)
}

// UsageRecorderFromContext 取出 ctx 上的用量记录器，没有则返回 nil。
func UsageRecorderFromContext(ctx context.Context) *UsageRecorder {
	if ctx == nil {
		return nil
	}
	recorder, _ := ctx.Value(usageRecorderContextKey{}).(*UsageRecorder)
	return recorder
}

// ReportUsage 由 LLM 适配器调用：把一次模型调用的用量累加到 ctx 上的记录器（若有）。
func ReportUsage(ctx context.Context, usage TokenUsage) {
	if recorder := UsageRecorderFromContext(ctx); recorder != nil {
		recorder.Add(usage)
	}
}
