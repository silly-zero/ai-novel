package agents

import (
	"context"

	modeldomain "github.com/ai-novel/studio/internal/domain/model"
)

// ErrModelOutputTruncated 表示模型因 max_tokens 等原因提前结束输出（finish_reason=length）。
// 调用方通常应将其视为“可续写/可重试”，而不是正常完成。
var ErrModelOutputTruncated = modeldomain.ErrOutputTruncated

type JSONObjectGenerator interface {
	GenerateJSONObject(
		ctx context.Context,
		systemPrompt string,
		userPrompt string,
	) (string, error)
}

// JSONTextGenerator 通过原生 HTTP 发起非流式对话，返回模型文本（不强制 response_format）。
// 派生抽取优先使用它：部分 OpenAI 兼容网关在 eino/go-openai 的流式解码路径上会偶发挂起。
type JSONTextGenerator interface {
	GenerateJSONText(
		ctx context.Context,
		systemPrompt string,
		userPrompt string,
	) (string, error)
}

// LLMService 定义了 Agent 依赖的语言模型服务接口 (依赖倒置，实现在 infrastructure)
type LLMService interface {
	Generate(ctx context.Context, systemPrompt, userPrompt string) (string, error)
	// StreamGenerate 流式生成文本；onChunk 返回错误时立即终止生成。
	StreamGenerate(ctx context.Context, systemPrompt, userPrompt string, onChunk func(string) error) error
}
