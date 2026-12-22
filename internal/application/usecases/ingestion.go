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

	// 读取本章之前仍未回收的伏笔，交给记忆抽取模型判断本章是否回收了其中某些。
	// 存储不支持伏笔台账时跳过，不阻断记忆写入。
	openForeshadows := uc.listOpenForeshadows(ctx, e)
	candidates := make([]agents.ForeshadowCandidate, 0, len(openForeshadows))
	for _, entry := range openForeshadows {
		candidates = append(candidates, agents.ForeshadowCandidate{ID: entry.ID, Content: entry.Content})
	}

	extraction, err := uc.extractor.ExtractWithForeshadows(ctx, e.Content, candidates)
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

	// 先写入本章新记忆，再标记被本章回收的伏笔，避免标记失败时本章记忆完全缺失。
	entries, err := uc.buildEntries(ctx, e, extraction)
	if err != nil {
		return err
	}
	if err := uc.vStore.Add(ctx, entries); err != nil {
		return fmt.Errorf("failed to add memory entries: %w", err)
	}
	if resolveErr := uc.resolveForeshadows(ctx, e, openForeshadows, extraction.ResolvedForeshadows); resolveErr != nil {
		// 记忆已写入成功；伏笔回收标记失败只降级记录，不把本次派生判为失败。
		log.Printf(
			"[Ingestion] 伏笔回收标记失败: generation_id=%s novel_id=%s chapter_id=%s err=%v",
			e.GenerationID,
			e.NovelID,
			e.ChapterID,
			resolveErr,
		)
		if degradedReason == "" {
			degradedReason = "foreshadow resolution update failed"
		}
	}

	log.Printf(
		"[Ingestion] 章节记忆处理完成: generation_id=%s novel_id=%s chapter_id=%s summary=1 facts=%d resolved_foreshadows=%d",
		e.GenerationID,
		e.NovelID,
		e.ChapterID,
		len(extraction.Facts),
		len(extraction.ResolvedForeshadows),
	)
	if degradedReason != "" {
		return &novel.DerivedDegradedError{Reason: degradedReason}
	}
	return nil
}

// listOpenForeshadows 返回本章之前仍未回收的伏笔；存储不支持伏笔台账时返回 nil。
// 读取失败同样返回 nil：记忆抽取本身不依赖伏笔台账，不能因此阻断派生。
func (uc *IngestionUseCase) listOpenForeshadows(
	ctx context.Context,
	e events.ChapterGeneratedEvent,
) []memory.ForeshadowEntry {
	store, ok := uc.vStore.(memory.ForeshadowStore)
	if !ok {
		return nil
	}
	if e.ChapterIndex <= 0 {
		// 没有章节边界无法区分“本章之前”与后续章节的伏笔，跳过回收检测以免误标。
		return nil
	}
	entries, err := store.ListForeshadows(ctx, e.NovelID, e.ChapterIndex)
	if err != nil {
		log.Printf(
			"[Ingestion] 读取未回收伏笔失败，跳过伏笔回收检测: generation_id=%s novel_id=%s chapter_id=%s err=%v",
			e.GenerationID,
			e.NovelID,
			e.ChapterID,
			err,
		)
		return nil
	}
	open := make([]memory.ForeshadowEntry, 0, len(entries))
	for _, entry := range entries {
		if entry.Status == memory.ForeshadowStatusResolved {
			continue
		}
		if strings.TrimSpace(entry.Content) == "" || strings.TrimSpace(entry.ID) == "" {
			continue
		}
		open = append(open, entry)
	}
	// 伏笔台账过长时只把最早的若干条交给模型判断：编号越多模型越容易错配，
	// 且最早埋下的伏笔也最需要提醒（与 Librarian 注入优先级一致：优先最早，保留少量最新）。
	if len(open) > maxForeshadowCandidates {
		newestCount := maxForeshadowCandidates / 4
		oldestCount := maxForeshadowCandidates - newestCount
		selected := make([]memory.ForeshadowEntry, 0, maxForeshadowCandidates)
		selected = append(selected, open[:oldestCount]...)
		selected = append(selected, open[len(open)-newestCount:]...)
		open = selected
	}
	return open
}

// maxForeshadowCandidates 是单次记忆抽取交给模型判断回收的伏笔条数上限。
const maxForeshadowCandidates = 24

// resolveForeshadows 把模型判定已在正文中回收的伏笔标记为 resolved。
func (uc *IngestionUseCase) resolveForeshadows(
	ctx context.Context,
	e events.ChapterGeneratedEvent,
	open []memory.ForeshadowEntry,
	resolved []agents.ResolvedForeshadow,
) error {
	if len(resolved) == 0 {
		return nil
	}
	resolver, ok := uc.vStore.(memory.ForeshadowResolver)
	if !ok {
		return nil
	}
	resolutions := make([]memory.ForeshadowResolution, 0, len(resolved))
	for _, claim := range resolved {
		if claim.Index < 1 || claim.Index > len(open) {
			continue
		}
		chapterIndex := e.ChapterIndex
		if chapterIndex <= 0 {
			chapterIndex = open[claim.Index-1].ChapterIndex + 1
		}
		resolutions = append(resolutions, memory.ForeshadowResolution{
			ID:              open[claim.Index-1].ID,
			ResolvedChapter: chapterIndex,
			ChapterID:       strings.TrimSpace(e.ChapterID),
		})
	}
	if len(resolutions) == 0 {
		return nil
	}
	return resolver.ResolveForeshadows(ctx, e.NovelID, resolutions)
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
