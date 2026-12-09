package agents

import (
	"context"
)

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
