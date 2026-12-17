package usecases

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"log"
	"strings"
	"time"

	"github.com/ai-novel/studio/internal/domain/agents"
	"github.com/ai-novel/studio/internal/domain/events"
	"github.com/ai-novel/studio/internal/domain/memory"
	"github.com/ai-novel/studio/internal/domain/novel"
)

// IngestionUseCase 负责处理记忆注入逻辑
type IngestionUseCase struct {
	extractor *agents.ChapterMemoryExtractor
	embedder  memory.Embedder
	vStore    memory.VectorStore
}

func NewIngestionUseCase(llm agents.LLMService, emb memory.Embedder, vs memory.VectorStore) *IngestionUseCase {
	return &IngestionUseCase{
		extractor: agents.NewChapterMemoryExtractor(llm),
		embedder:  emb,
		vStore:    vs,
	}
}

// HandleChapterGenerated 订阅并处理章节生成事件
func (uc *IngestionUseCase) HandleChapterGenerated(ctx context.Context, event events.Event) error {
	e, ok := event.(events.ChapterGeneratedEvent)
	if !ok {
		return nil
	}

	log.Printf(
		"[Ingestion] 开始处理章节记忆: generation_id=%s novel_id=%s chapter_id=%s",
		e.GenerationID,
		e.NovelID,
		e.ChapterID,
	)

	extraction, err := uc.extractor.Extract(ctx, e.Content)
	degradedReason := ""
	if err != nil {
		var structuredErr *agents.MemoryStructuredError
		if errors.As(err, &structuredErr) {
			// 结构化抽取失败：降级为旧式一句话摘要，避免整章记忆完全缺失。
			log.Printf(
				"[Ingestion] 结构化记忆抽取失败，降级为简单摘要: generation_id=%s novel_id=%s chapter_id=%s",
				e.GenerationID,
				e.NovelID,
				e.ChapterID,
			)
			summary, summaryErr := uc.fallbackSummary(ctx, e.Content)
			if summaryErr != nil {
				return fmt.Errorf("failed to extract summary: %w", summaryErr)
			}
			extraction = agents.ChapterMemoryExtraction{Summary: summary, Facts: nil}
			degradedReason = "memory structured extraction failed; fell back to simple summary"
		} else {
			return fmt.Errorf("failed to extract memory: %w", err)
		}
	}

	entries, err := uc.buildEntries(ctx, e, extraction)
	if err != nil {
		return err
	}
	if err := uc.vStore.Add(ctx, entries); err != nil {
		return fmt.Errorf("failed to add memory entries: %w", err)
	}

	log.Printf(
		"[Ingestion] 章节记忆处理完成: generation_id=%s novel_id=%s chapter_id=%s summary=1 facts=%d",
		e.GenerationID,
		e.NovelID,
		e.ChapterID,
		len(extraction.Facts),
	)
	if degradedReason != "" {
		return &novel.DerivedDegradedError{Reason: degradedReason}
	}
	return nil
}

// buildEntries 把摘要和每条事实分别向量化并组装成记忆条目。
// 摘要条目保留 type=plot_summary（兼容既有检索与展示）；事实条目携带各自的 type 便于按类召回。
func (uc *IngestionUseCase) buildEntries(
	ctx context.Context,
	e events.ChapterGeneratedEvent,
	extraction agents.ChapterMemoryExtraction,
) ([]*memory.MemoryEntry, error) {
	texts := make([]string, 0, 1+len(extraction.Facts))
	texts = append(texts, extraction.Summary)
	for _, fact := range extraction.Facts {
		texts = append(texts, fact.Content)
	}
	vectors, err := uc.embedder.EmbedBatch(ctx, texts)
	if err != nil {
		return nil, fmt.Errorf("failed to embed memories: %w", err)
	}
	if len(vectors) != len(texts) {
		return nil, fmt.Errorf("embedding count mismatch: got %d for %d texts", len(vectors), len(texts))
	}

	baseMetadata := func(kind string, factIndex int) map[string]interface{} {
		metadata := map[string]interface{}{
			"generation_id":  e.GenerationID,
			"chapter_id":     e.ChapterID,
			"chapter_index":  e.ChapterIndex,
			"chapter_status": "Draft",
			"type":           kind,
		}
		if factIndex >= 0 {
			metadata["fact_index"] = factIndex
		}
		return metadata
	}

	entries := make([]*memory.MemoryEntry, 0, len(texts))
	entries = append(entries, &memory.MemoryEntry{
		ID:        fmt.Sprintf("mem_%d_summary", time.Now().UnixNano()),
		DedupeKey: memoryDedupeKey(e, "plot_summary", -1),
		NovelID:   e.NovelID,
		Content:   extraction.Summary,
		Embedding: vectors[0],
		Metadata:  baseMetadata(agents.MemoryTypePlotSummary, -1),
	})
	for index, fact := range extraction.Facts {
		entries = append(entries, &memory.MemoryEntry{
			ID:        fmt.Sprintf("mem_%d_fact_%d", time.Now().UnixNano(), index),
			DedupeKey: memoryDedupeKey(e, fact.Type, index),
			NovelID:   e.NovelID,
			Content:   fact.Content,
			Embedding: vectors[index+1],
			Metadata:  baseMetadata(fact.Type, index),
		})
	}
	return entries, nil
}

func memoryDedupeKey(e events.ChapterGeneratedEvent, kind string, factIndex int) string {
	source := fmt.Sprintf("%s:%s:%s:%s", e.NovelID, e.ChapterID, e.GenerationID, kind)
	if factIndex >= 0 {
		source += fmt.Sprintf(":%d", factIndex)
	}
	return fmt.Sprintf("%x", sha256.Sum256([]byte(source)))
}

func (uc *IngestionUseCase) fallbackSummary(ctx context.Context, content string) (string, error) {
	systemPrompt := "你是一位专业的小说编辑。请从提供的章节正文中，提取出对后续剧情有影响的关键信息（包括但不限于：新出现的角色、重要道具、伏笔、角色关系变动、核心剧情进展）。请用简练的一句话概括。"
	userPrompt := fmt.Sprintf("正文内容：\n%s\n\n请提取关键信息：", content)
	summary, err := uc.extractor.FallbackSummary(ctx, systemPrompt, userPrompt)
	if err != nil {
		return "", err
	}
	summary = strings.TrimSpace(summary)
	if summary == "" {
		return "", errors.New("empty fallback summary")
	}
	return summary, nil
}
