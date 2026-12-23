package vectorstore

import (
	"context"
	"fmt"
	"sort"
	"strconv"
	"strings"

	"entgo.io/ent/dialect/sql"
	"github.com/ai-novel/studio/ent"
	"github.com/ai-novel/studio/ent/memoryentry"
	"github.com/ai-novel/studio/ent/predicate"
	"github.com/ai-novel/studio/internal/domain/memory"
)

// EntVectorStore 实现了 memory.VectorStore 接口，使用 PostgreSQL 存储
type EntVectorStore struct {
	client *ent.Client
}

func NewEntVectorStore(client *ent.Client) *EntVectorStore {
	return &EntVectorStore{client: client}
}

func chapterBoundaryPredicate(metadataColumn string, beforeChapterIndex int) *sql.Predicate {
	value := fmt.Sprintf(
		"CASE WHEN jsonb_typeof(%s->'chapter_index') = 'number' AND %s->>'chapter_status' IN ('Draft', 'Published') THEN (%s->>'chapter_index')::numeric ELSE NULL END",
		metadataColumn,
		metadataColumn,
		metadataColumn,
	)
	return sql.P(func(builder *sql.Builder) {
		builder.WriteString(fmt.Sprintf(
			"%s BETWEEN 1 AND 9007199254740991 AND %s = trunc(%s) AND %s < ",
			value,
			value,
			value,
			value,
		)).Arg(beforeChapterIndex)
	})
}

// memoryChapterIDPredicate 在库内按 JSONB metadata.chapter_id 过滤。
func memoryChapterIDPredicate(metadataColumn, chapterID string) *sql.Predicate {
	return sql.P(func(builder *sql.Builder) {
		builder.WriteString(fmt.Sprintf("%s->>'chapter_id' = ", metadataColumn)).Arg(chapterID)
	})
}

func (s *EntVectorStore) Add(ctx context.Context, entries []*memory.MemoryEntry) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := validateEntries(entries); err != nil {
		return err
	}
	tx, err := s.client.Tx(ctx)
	if err != nil {
		return fmt.Errorf("start memory transaction: %w", err)
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
		}
	}()
	client := tx.Client()
	for _, entry := range entries {
		create := client.MemoryEntry.Create().
			SetNovelID(entry.NovelID).
			SetContent(entry.Content).
			SetMetadata(entry.Metadata).
			SetEmbedding(entry.Embedding)
		if entry.DedupeKey != "" {
			if err := create.SetDedupeKey(entry.DedupeKey).
				OnConflictColumns(memoryentry.FieldDedupeKey).
				UpdateNewValues().
				Exec(ctx); err != nil {
				return fmt.Errorf("upsert memory entry: %w", err)
			}
			continue
		}
		if _, err := create.Save(ctx); err != nil {
			return fmt.Errorf("create memory entry: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit memory entries: %w", err)
	}
	committed = true
	return nil
}

func (s *EntVectorStore) MarkChapterStale(ctx context.Context, novelID, chapterID string) error {
	// 在库内按 JSONB 过滤，避免把整本小说的记忆条目读进内存再筛。
	rows, err := s.client.MemoryEntry.Query().Where(
		memoryentry.NovelID(novelID),
		predicate.MemoryEntry(func(selector *sql.Selector) {
			selector.Where(memoryChapterIDPredicate(selector.C(memoryentry.FieldMetadata), chapterID))
		}),
	).All(ctx)
	if err != nil {
		return fmt.Errorf("query chapter memories: %w", err)
	}
	for _, row := range rows {
		metadata := make(map[string]any, len(row.Metadata)+1)
		for key, value := range row.Metadata {
			metadata[key] = value
		}
		metadata["chapter_status"] = "Stale"
		if err := s.client.MemoryEntry.UpdateOneID(row.ID).SetMetadata(metadata).Exec(ctx); err != nil {
			return fmt.Errorf("mark chapter memory stale: %w", err)
		}
	}
	return nil
}

// ListForeshadows 返回当前章之前写入的伏笔记忆（不按相似度过滤，按章节从旧到新）。
// 用于把“还没回收的伏笔”确定性地注入上下文，避免只靠向量检索漏掉早期伏笔。
func (s *EntVectorStore) ListForeshadows(
	ctx context.Context,
	novelID string,
	beforeChapterIndex int,
) ([]memory.ForeshadowEntry, error) {
	query := s.client.MemoryEntry.Query().
		Where(
			memoryentry.NovelID(novelID),
			predicate.MemoryEntry(func(selector *sql.Selector) {
				selector.Where(sql.P(func(builder *sql.Builder) {
					builder.WriteString(fmt.Sprintf("%s->>'type' = ", selector.C(memoryentry.FieldMetadata))).Arg("foreshadow")
				}))
			}),
		).
		Order(
			memoryentry.ByCreatedAt(sql.OrderAsc()),
			memoryentry.ByID(sql.OrderAsc()),
		)
	rows, err := query.All(ctx)
	if err != nil {
		return nil, fmt.Errorf("query foreshadow memories: %w", err)
	}
	entries := make([]memory.ForeshadowEntry, 0, len(rows))
	for _, row := range rows {
		entry := &memory.MemoryEntry{Metadata: row.Metadata}
		if beforeChapterIndex > 0 && !memoryEntryWithinChapterBoundary(entry, memory.SearchOptions{BeforeChapterIndex: beforeChapterIndex}) {
			continue
		}
		chapterIndex := 0
		if value, ok := memoryChapterIndex(row.Metadata["chapter_index"]); ok {
			chapterIndex = value
		}
		status := memory.ForeshadowStatusOpen
		if value, ok := row.Metadata["foreshadow_status"].(string); ok && strings.TrimSpace(value) != "" {
			status = strings.TrimSpace(value)
		}
		entries = append(entries, memory.ForeshadowEntry{
			ID:           fmt.Sprintf("%d", row.ID),
			Content:      row.Content,
			ChapterIndex: chapterIndex,
			Status:       status,
		})
	}
	return entries, nil
}

// ResolveForeshadows 把已被正文回收的伏笔标记为 resolved，并记录回收章节。
// 已 resolved 的条目不会重复写入；不存在的 ID 静默忽略，避免重试派生时因条目已被删除而失败。
func (s *EntVectorStore) ResolveForeshadows(
	ctx context.Context,
	novelID string,
	resolutions []memory.ForeshadowResolution,
) error {
	if len(resolutions) == 0 {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	ids := make([]int, 0, len(resolutions))
	resolutionByID := make(map[int]memory.ForeshadowResolution, len(resolutions))
	for _, resolution := range resolutions {
		id, err := strconv.Atoi(strings.TrimSpace(resolution.ID))
		if err != nil || id <= 0 {
			continue
		}
		if _, exists := resolutionByID[id]; exists {
			continue
		}
		ids = append(ids, id)
		resolutionByID[id] = resolution
	}
	if len(ids) == 0 {
		return nil
	}
	rows, err := s.client.MemoryEntry.Query().
		Where(
			memoryentry.NovelID(novelID),
			memoryentry.IDIn(ids...),
		).
		All(ctx)
	if err != nil {
		return fmt.Errorf("query foreshadow memories for resolution: %w", err)
	}
	for _, row := range rows {
		metadata := make(map[string]any, len(row.Metadata)+3)
		for key, value := range row.Metadata {
			metadata[key] = value
		}
		if status, _ := metadata["foreshadow_status"].(string); strings.TrimSpace(status) == memory.ForeshadowStatusResolved {
			continue
		}
		metadata["foreshadow_status"] = memory.ForeshadowStatusResolved
		resolution := resolutionByID[row.ID]
		if resolution.ResolvedChapter > 0 {
			metadata["foreshadow_resolved_chapter"] = resolution.ResolvedChapter
		}
		if chapterID := strings.TrimSpace(resolution.ChapterID); chapterID != "" {
			metadata["foreshadow_resolved_chapter_id"] = chapterID
		}
		if err := s.client.MemoryEntry.UpdateOneID(row.ID).SetMetadata(metadata).Exec(ctx); err != nil {
			return fmt.Errorf("resolve foreshadow memory: %w", err)
		}
	}
	return nil
}

// ListChapterSummaries 返回当前章之前、按章节序号从旧到新排列的 plot_summary 摘要。
// 同一章可能有重复摘要（重生成/重试产生），只保留章节序号最大的那条（即该章最新的摘要）。
func (s *EntVectorStore) ListChapterSummaries(
	ctx context.Context,
	novelID string,
	beforeChapterIndex int,
) ([]memory.ChapterSummary, error) {
	rows, err := s.client.MemoryEntry.Query().
		Where(
			memoryentry.NovelID(novelID),
			predicate.MemoryEntry(func(selector *sql.Selector) {
				selector.Where(sql.P(func(builder *sql.Builder) {
					builder.WriteString(fmt.Sprintf("%s->>'type' = ", selector.C(memoryentry.FieldMetadata))).Arg("plot_summary")
				}))
			}),
		).
		Order(
			memoryentry.ByCreatedAt(sql.OrderAsc()),
			memoryentry.ByID(sql.OrderAsc()),
		).
		All(ctx)
	if err != nil {
		return nil, fmt.Errorf("query chapter summaries: %w", err)
	}
	latestByChapter := make(map[int]memory.ChapterSummary)
	order := make([]int, 0, len(rows))
	for _, row := range rows {
		entry := &memory.MemoryEntry{Metadata: row.Metadata}
		if beforeChapterIndex > 0 && !memoryEntryWithinChapterBoundary(entry, memory.SearchOptions{BeforeChapterIndex: beforeChapterIndex}) {
			continue
		}
		chapterIndex, ok := memoryChapterIndex(row.Metadata["chapter_index"])
		if !ok || chapterIndex <= 0 {
			continue
		}
		content := strings.TrimSpace(row.Content)
		if content == "" {
			continue
		}
		if _, exists := latestByChapter[chapterIndex]; !exists {
			order = append(order, chapterIndex)
		}
		latestByChapter[chapterIndex] = memory.ChapterSummary{ChapterIndex: chapterIndex, Content: content}
	}
	sort.Ints(order)
	summaries := make([]memory.ChapterSummary, 0, len(order))
	for _, chapterIndex := range order {
		summaries = append(summaries, latestByChapter[chapterIndex])
	}
	return summaries, nil
}

func (s *EntVectorStore) Search(
	ctx context.Context,
	novelID string,
	queryVector []float32,
	options memory.SearchOptions,
) ([]memory.SearchResult, error) {
	if err := validateSearch(queryVector, options); err != nil {
		return nil, err
	}
	// 先只取候选 ID 与排序（不加载 embedding），选出候选窗口后再按 ID 取完整记录，
	// 避免为长篇小说把全部向量读进内存。
	orderedIDs, err := s.candidateIDs(ctx, novelID, options)
	if err != nil {
		return nil, err
	}
	windowIDs := selectCandidateIDs(orderedIDs, options)
	if len(windowIDs) == 0 {
		return rankCandidates(ctx, queryVector, nil, options)
	}
	rows, err := s.client.MemoryEntry.Query().
		Where(memoryentry.IDIn(windowIDs...)).
		All(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to load memory entries: %w", err)
	}
	byID := make(map[int]*memory.MemoryEntry, len(rows))
	for _, row := range rows {
		byID[row.ID] = &memory.MemoryEntry{
			ID:        fmt.Sprintf("%d", row.ID),
			DedupeKey: row.DedupeKey,
			NovelID:   row.NovelID,
			Content:   row.Content,
			Metadata:  row.Metadata,
			Embedding: row.Embedding,
		}
	}
	candidates := make([]*memory.MemoryEntry, 0, len(windowIDs))
	for _, id := range windowIDs {
		if entry := byID[id]; entry != nil {
			candidates = append(candidates, entry)
		}
	}
	return rankCandidates(ctx, queryVector, candidates, options)
}

// candidateIDs 返回该小说当前章之前、按新→旧排序的合法记忆 ID。
// 复用与内存实现相同的章节边界判定，保证两者行为一致。
func (s *EntVectorStore) candidateIDs(
	ctx context.Context,
	novelID string,
	options memory.SearchOptions,
) ([]int, error) {
	query := s.client.MemoryEntry.Query().
		Where(memoryentry.NovelID(novelID)).
		Order(
			memoryentry.ByCreatedAt(sql.OrderDesc()),
			memoryentry.ByID(sql.OrderDesc()),
		)
	if options.BeforeChapterIndex > 0 {
		query.Where(predicate.MemoryEntry(func(selector *sql.Selector) {
			selector.Where(chapterBoundaryPredicate(
				selector.C(memoryentry.FieldMetadata),
				options.BeforeChapterIndex,
			))
		}))
	}
	rows, err := query.Select(memoryentry.FieldID, memoryentry.FieldMetadata).All(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to query memory candidates: %w", err)
	}
	ids := make([]int, 0, len(rows))
	for _, row := range rows {
		entry := &memory.MemoryEntry{Metadata: row.Metadata}
		if !memoryEntryWithinChapterBoundary(entry, options) {
			continue
		}
		ids = append(ids, row.ID)
	}
	return ids, nil
}

// SearchByKeywords 按关键词在当前章之前的记忆正文中做确定性命中（不依赖向量相似度）。
// 命中数按关键词数量计分：命中越多分越高；同分时新记忆优先（与向量检索排序一致）。
// 只在库内按 ILIKE 预筛，再按章节边界过滤与关键词计数；同分排序依赖查询的 新→旧 顺序，
// 用 sort.SliceStable 保留该顺序，避免把全部正文读进内存后乱序。
func (s *EntVectorStore) SearchByKeywords(
	ctx context.Context,
	novelID string,
	keywords []string,
	beforeChapterIndex int,
	limit int,
) ([]memory.SearchResult, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	keywords = normalizeKeywordQueries(keywords)
	if len(keywords) == 0 || limit <= 0 {
		return nil, nil
	}
	predicates := make([]predicate.MemoryEntry, 0, len(keywords))
	for _, keyword := range keywords {
		predicates = append(predicates, memoryentry.ContentContainsFold(keyword))
	}
	query := s.client.MemoryEntry.Query().
		Where(
			memoryentry.NovelID(novelID),
			memoryentry.Or(predicates...),
		).
		Order(
			memoryentry.ByCreatedAt(sql.OrderDesc()),
			memoryentry.ByID(sql.OrderDesc()),
		)
	if beforeChapterIndex > 0 {
		query.Where(predicate.MemoryEntry(func(selector *sql.Selector) {
			selector.Where(chapterBoundaryPredicate(
				selector.C(memoryentry.FieldMetadata),
				beforeChapterIndex,
			))
		}))
	}
	rows, err := query.All(ctx)
	if err != nil {
		return nil, fmt.Errorf("query keyword memories: %w", err)
	}
	results := make([]memory.SearchResult, 0, len(rows))
	for _, row := range rows {
		entry := &memory.MemoryEntry{Metadata: row.Metadata}
		if !memoryEntryWithinChapterBoundary(entry, memory.SearchOptions{BeforeChapterIndex: beforeChapterIndex}) {
			continue
		}
		score := keywordHitScore(row.Content, keywords)
		if score <= 0 {
			continue
		}
		results = append(results, memory.SearchResult{
			Entry: &memory.MemoryEntry{
				ID:        fmt.Sprintf("%d", row.ID),
				DedupeKey: row.DedupeKey,
				NovelID:   row.NovelID,
				Content:   row.Content,
				Metadata:  row.Metadata,
				Embedding: row.Embedding,
			},
			Score: score,
		})
	}
	// 同分时保留查询返回的 新→旧 顺序（sort.SliceStable）。
	sort.SliceStable(results, func(i, j int) bool {
		return results[i].Score > results[j].Score
	})
	if len(results) > limit {
		results = results[:limit]
	}
	return results, nil
}
