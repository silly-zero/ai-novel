package llm

import (
	"context"
	"fmt"
	"time"

	"github.com/cloudwego/eino-ext/components/embedding/openai"
	"github.com/cloudwego/eino/components/embedding"
)

// OpenAIEmbedder 将 Eino 的 Embedding 组件适配为领域层的 memory.Embedder
type OpenAIEmbedder struct {
	embedder    embedding.Embedder
	retryPolicy retryPolicy
	batchSize   int
}

// defaultEmbeddingBatchSize 是单次 embedding 请求的最大文本条数。
// 部分 OpenAI 兼容服务对批量大小有硬上限（如 DashScope text-embedding-v3 为 10 条），
// 超出直接返回 400 且不可重试；记忆抽取单章最多产出 1 条摘要 + 12 条事实（13 条），
// 因此必须在适配层按批拆分，不能把全部文本一次性送进模型。
const defaultEmbeddingBatchSize = 10

type EmbeddingConfig struct {
	APIKey  string
	BaseURL string
	Model   string
	Timeout time.Duration
	// BatchSize 是单次 embedding 请求的最大文本条数；<=0 时使用 defaultEmbeddingBatchSize。
	BatchSize int
}

func NewOpenAIEmbedder(
	ctx context.Context,
	config EmbeddingConfig,
) (*OpenAIEmbedder, error) {
	emb, err := openai.NewEmbedder(ctx, &openai.EmbeddingConfig{
		APIKey:  config.APIKey,
		BaseURL: config.BaseURL,
		Model:   config.Model,
		Timeout: config.Timeout,
	})
	if err != nil {
		return nil, fmt.Errorf("failed to init eino openai embedding component: %w", err)
	}
	batchSize := config.BatchSize
	if batchSize <= 0 {
		batchSize = defaultEmbeddingBatchSize
	}

	return &OpenAIEmbedder{
		embedder:    emb,
		retryPolicy: defaultRetryPolicy(),
		batchSize:   batchSize,
	}, nil
}

// EmbedText 实现 memory.Embedder 接口
func (e *OpenAIEmbedder) EmbedText(ctx context.Context, text string) ([]float32, error) {
	// 2. 调用 Eino 的 EmbedStrings 方法 (注意：Eino 返回的是 [][]float64)
	vectors, err := withRetry(ctx, e.retryPolicy, func() ([][]float64, error) {
		vectors, err := e.embedder.EmbedStrings(ctx, []string{text})
		return vectors, normalizeProviderError("embedding text", ctx, err)
	})
	if err != nil {
		return nil, err
	}

	if len(vectors) == 0 {
		return nil, fmt.Errorf("openai returned empty vectors")
	}

	// 3. 转换为 []float32
	res := make([]float32, len(vectors[0]))
	for i, v := range vectors[0] {
		res[i] = float32(v)
	}

	return res, nil
}

// EmbedBatch 批量转换向量。
// 按 batchSize 拆成多次请求：部分 OpenAI 兼容服务对单次批量条数有硬上限，超限直接返回 400。
// 返回结果与输入顺序一一对应；任一子批失败即整体失败（不返回残缺向量）。
func (e *OpenAIEmbedder) EmbedBatch(ctx context.Context, texts []string) ([][]float32, error) {
	if len(texts) == 0 {
		return nil, fmt.Errorf("embedding texts must not be empty")
	}
	batchSize := e.batchSize
	if batchSize <= 0 {
		batchSize = defaultEmbeddingBatchSize
	}
	res := make([][]float32, 0, len(texts))
	for start := 0; start < len(texts); start += batchSize {
		end := start + batchSize
		if end > len(texts) {
			end = len(texts)
		}
		chunk := texts[start:end]
		vectors, err := withRetry(ctx, e.retryPolicy, func() ([][]float64, error) {
			vectors, err := e.embedder.EmbedStrings(ctx, chunk)
			return vectors, normalizeProviderError("embedding batch", ctx, err)
		})
		if err != nil {
			return nil, err
		}
		if len(vectors) != len(chunk) {
			return nil, fmt.Errorf("embedding batch returned %d vectors for %d texts", len(vectors), len(chunk))
		}
		for _, vec := range vectors {
			converted := make([]float32, len(vec))
			for i, v := range vec {
				converted[i] = float32(v)
			}
			res = append(res, converted)
		}
	}
	return res, nil
}
