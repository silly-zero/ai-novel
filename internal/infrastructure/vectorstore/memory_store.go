package vectorstore

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"math/big"
	"sort"
	"strings"
	"sync"

	"github.com/ai-novel/studio/internal/domain/memory"
)

// MemoryVectorStore 是一个基于内存的简单向量存储实现，用于开发和演示
type MemoryVectorStore struct {
	mu      sync.RWMutex
	entries []*memory.MemoryEntry
}

func NewMemoryVectorStore() *MemoryVectorStore {
	return &MemoryVectorStore{entries: make([]*memory.MemoryEntry, 0)}
}

func (s *MemoryVectorStore) Add(ctx context.Context, entries []*memory.MemoryEntry) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := validateEntries(entries); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, entry := range entries {
		replaced := false
		if entry.DedupeKey != "" {
			for index, existing := range s.entries {
				if existing != nil && existing.DedupeKey == entry.DedupeKey {
					s.entries[index] = entry
					replaced = true
					break
				}
			}
		}
		if !replaced {
			s.entries = append(s.entries, entry)
		}
	}
	return nil
}

func (s *MemoryVectorStore) Search(
	ctx context.Context,
	novelID string,
	queryVector []float32,
	options memory.SearchOptions,
) ([]memory.SearchResult, error) {
	if err := validateSearch(queryVector, options); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	s.mu.RLock()
	defer s.mu.RUnlock()

	// entries 按写入顺序（旧→新）排列；eligible 收集该小说当前章之前的所有合法记忆。
	eligible := make([]*memory.MemoryEntry, 0, len(s.entries))
	for index := len(s.entries) - 1; index >= 0; index-- {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		entry := s.entries[index]
		if entry != nil && entry.NovelID == novelID && memoryEntryWithinChapterBoundary(entry, options) {
			eligible = append(eligible, entry)
		}
	}
	candidates := make([]*memory.MemoryEntry, 0, options.CandidateLimit)
	for _, index := range selectCandidateWindow(len(eligible), options) {
		candidates = append(candidates, eligible[index])
	}
	return rankCandidates(ctx, queryVector, candidates, options)
}

// ListForeshadows 返回当前章之前写入的伏笔记忆（与 EntVectorStore 行为一致：按章节从旧到新）。
func (s *MemoryVectorStore) ListForeshadows(
	ctx context.Context,
	novelID string,
	beforeChapterIndex int,
) ([]memory.ForeshadowEntry, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	entries := make([]memory.ForeshadowEntry, 0)
	for _, entry := range s.entries {
		if entry == nil || entry.NovelID != novelID || entry.Metadata == nil {
			continue
		}
		if kind, _ := entry.Metadata["type"].(string); kind != "foreshadow" {
			continue
		}
		if beforeChapterIndex > 0 && !memoryEntryWithinChapterBoundary(entry, memory.SearchOptions{BeforeChapterIndex: beforeChapterIndex}) {
			continue
		}
		chapterIndex := 0
		if value, ok := memoryChapterIndex(entry.Metadata["chapter_index"]); ok {
			chapterIndex = value
		}
		status := memory.ForeshadowStatusOpen
		if value, ok := entry.Metadata["foreshadow_status"].(string); ok && strings.TrimSpace(value) != "" {
			status = strings.TrimSpace(value)
		}
		entries = append(entries, memory.ForeshadowEntry{
			ID:           entry.ID,
			Content:      entry.Content,
			ChapterIndex: chapterIndex,
			Status:       status,
		})
	}
	sort.SliceStable(entries, func(i, j int) bool {
		if entries[i].ChapterIndex != entries[j].ChapterIndex {
			return entries[i].ChapterIndex < entries[j].ChapterIndex
		}
		return entries[i].ID < entries[j].ID
	})
	return entries, nil
}

// ResolveForeshadows 把已被正文回收的伏笔标记为 resolved。
func (s *MemoryVectorStore) ResolveForeshadows(
	ctx context.Context,
	novelID string,
	resolutions []memory.ForeshadowResolution,
) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	resolutionByID := make(map[string]memory.ForeshadowResolution, len(resolutions))
	for _, resolution := range resolutions {
		resolutionByID[strings.TrimSpace(resolution.ID)] = resolution
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, entry := range s.entries {
		if entry == nil || entry.NovelID != novelID {
			continue
		}
		resolution, ok := resolutionByID[entry.ID]
		if !ok {
			continue
		}
		if entry.Metadata == nil {
			entry.Metadata = map[string]any{}
		}
		if status, _ := entry.Metadata["foreshadow_status"].(string); strings.TrimSpace(status) == memory.ForeshadowStatusResolved {
			continue
		}
		entry.Metadata["foreshadow_status"] = memory.ForeshadowStatusResolved
		if resolution.ResolvedChapter > 0 {
			entry.Metadata["foreshadow_resolved_chapter"] = resolution.ResolvedChapter
		}
		if chapterID := strings.TrimSpace(resolution.ChapterID); chapterID != "" {
			entry.Metadata["foreshadow_resolved_chapter_id"] = chapterID
		}
	}
	return nil
}

// selectCandidateWindow 从按新→旧排序的合法记忆（长度 total）中选出候选窗口下标。
// RecentCandidateLimit<=0 或候选总量不超过上限时，直接取最新 CandidateLimit 条（保持旧行为）。
// 否则保留最新 RecentCandidateLimit 条，再从更早的记忆中等距抽样填满剩余名额，
// 让长篇小说早期章节的记忆也有机会进入相似度排序。
func selectCandidateWindow(total int, options memory.SearchOptions) []int {
	limit := options.CandidateLimit
	if limit <= 0 || total <= limit {
		indices := make([]int, total)
		for i := range indices {
			indices[i] = i
		}
		return indices
	}
	recent := options.RecentCandidateLimit
	if recent <= 0 || recent >= limit {
		indices := make([]int, limit)
		for i := range indices {
			indices[i] = i
		}
		return indices
	}
	if recent > total {
		recent = total
	}
	indices := make([]int, 0, limit)
	for i := 0; i < recent; i++ {
		indices = append(indices, i)
	}
	olderCount := total - recent
	remaining := limit - recent
	if remaining <= 0 || olderCount <= 0 {
		return indices
	}
	if olderCount <= remaining {
		for i := recent; i < total; i++ {
			indices = append(indices, i)
		}
		return indices
	}
	// 等距抽样：把 older 切成 remaining 段，取每段中点，保证覆盖到最早期记忆。
	for i := 0; i < remaining; i++ {
		index := recent + (i*olderCount+olderCount/2)/remaining
		if index >= total {
			index = total - 1
		}
		indices = append(indices, index)
	}
	return indices
}

// selectCandidateIDs 与 selectCandidateWindow 等价，作用于有序 ID 切片。
func selectCandidateIDs(orderedIDs []int, options memory.SearchOptions) []int {
	indices := selectCandidateWindow(len(orderedIDs), options)
	result := make([]int, 0, len(indices))
	for _, index := range indices {
		result = append(result, orderedIDs[index])
	}
	return result
}

func memoryEntryWithinChapterBoundary(entry *memory.MemoryEntry, options memory.SearchOptions) bool {
	if options.BeforeChapterIndex <= 0 {
		return true
	}
	if entry == nil || entry.Metadata == nil {
		return false
	}
	status, ok := entry.Metadata["chapter_status"].(string)
	if !ok || (status != "Draft" && status != "Published") {
		return false
	}
	chapterIndex, ok := memoryChapterIndex(entry.Metadata["chapter_index"])
	return ok && chapterIndex < options.BeforeChapterIndex
}

func memoryChapterIndex(value any) (int, bool) {
	maxInt := int(^uint(0) >> 1)
	const maxExactJSONInteger int64 = 1<<53 - 1
	maxChapterIndex := int64(maxInt)
	if maxChapterIndex > maxExactJSONInteger {
		maxChapterIndex = maxExactJSONInteger
	}
	switch value := value.(type) {
	case int:
		return value, value > 0 && int64(value) <= maxChapterIndex
	case int8:
		return int(value), value > 0
	case int16:
		return int(value), value > 0
	case int32:
		return int(value), value > 0 && int64(value) <= maxChapterIndex
	case int64:
		return int(value), value > 0 && value <= maxChapterIndex
	case uint:
		return int(value), value > 0 && uint64(value) <= uint64(maxChapterIndex)
	case uint8:
		return int(value), value > 0
	case uint16:
		return int(value), value > 0
	case uint32:
		return int(value), value > 0 && uint64(value) <= uint64(maxChapterIndex)
	case uint64:
		return int(value), value > 0 && value <= uint64(maxChapterIndex)
	case float32:
		index := int(value)
		return index, value > 0 && float64(value) <= float64(maxChapterIndex) && float32(index) == value
	case float64:
		index := int(value)
		return index, value > 0 && value <= float64(maxChapterIndex) && float64(index) == value
	case json.Number:
		if _, err := json.Marshal(value); err != nil {
			return 0, false
		}
		parsed, ok := new(big.Rat).SetString(value.String())
		if !ok || !parsed.IsInt() || parsed.Sign() <= 0 || !parsed.Num().IsInt64() {
			return 0, false
		}
		index := parsed.Num().Int64()
		return int(index), index <= maxChapterIndex
	default:
		return 0, false
	}
}

func validateEntries(entries []*memory.MemoryEntry) error {
	if len(entries) == 0 {
		return errors.New("memory entries must not be empty")
	}
	dimension := 0
	for index, entry := range entries {
		if entry == nil {
			return fmt.Errorf("memory entry %d is nil", index)
		}
		if err := validateVector(entry.Embedding); err != nil {
			return fmt.Errorf("memory entry %d embedding: %w", index, err)
		}
		if dimension == 0 {
			dimension = len(entry.Embedding)
		} else if len(entry.Embedding) != dimension {
			return fmt.Errorf("memory entry %d embedding dimension %d does not match batch dimension %d", index, len(entry.Embedding), dimension)
		}
	}
	return nil
}

func validateSearch(queryVector []float32, options memory.SearchOptions) error {
	if err := validateVector(queryVector); err != nil {
		return fmt.Errorf("query vector: %w", err)
	}
	if options.CandidateLimit <= 0 {
		return errors.New("candidate limit must be greater than zero")
	}
	if options.ResultLimit <= 0 {
		return errors.New("result limit must be greater than zero")
	}
	if options.CandidateLimit < options.ResultLimit {
		return errors.New("candidate limit must be greater than or equal to result limit")
	}
	if math.IsNaN(float64(options.MinSimilarity)) || math.IsInf(float64(options.MinSimilarity), 0) ||
		options.MinSimilarity < 0 || options.MinSimilarity > 1 {
		return errors.New("minimum similarity must be between zero and one")
	}
	return nil
}

func validateVector(vector []float32) error {
	if len(vector) == 0 {
		return errors.New("vector must not be empty")
	}
	var norm float64
	for _, value := range vector {
		converted := float64(value)
		if math.IsNaN(converted) || math.IsInf(converted, 0) {
			return errors.New("vector must contain only finite values")
		}
		norm += converted * converted
	}
	if norm == 0 {
		return errors.New("vector norm must be greater than zero")
	}
	return nil
}

func rankCandidates(
	ctx context.Context,
	queryVector []float32,
	candidates []*memory.MemoryEntry,
	options memory.SearchOptions,
) ([]memory.SearchResult, error) {
	results := make([]memory.SearchResult, 0, min(len(candidates), options.ResultLimit))
	for _, entry := range candidates {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if entry == nil || len(entry.Embedding) != len(queryVector) || validateVector(entry.Embedding) != nil {
			continue
		}
		score := cosineSimilarity(queryVector, entry.Embedding)
		if math.IsNaN(float64(score)) || math.IsInf(float64(score), 0) || score < options.MinSimilarity {
			continue
		}
		results = append(results, memory.SearchResult{Entry: entry, Score: score})
	}

	sort.SliceStable(results, func(i, j int) bool {
		if results[i].Score != results[j].Score {
			return results[i].Score > results[j].Score
		}
		return results[i].Entry.ID < results[j].Entry.ID
	})
	if len(results) > options.ResultLimit {
		results = results[:options.ResultLimit]
	}
	return results, nil
}

func cosineSimilarity(v1, v2 []float32) float32 {
	var dotProduct, norm1, norm2 float64
	for i := range v1 {
		dotProduct += float64(v1[i]) * float64(v2[i])
		norm1 += float64(v1[i]) * float64(v1[i])
		norm2 += float64(v2[i]) * float64(v2[i])
	}
	return float32(dotProduct / (math.Sqrt(norm1) * math.Sqrt(norm2)))
}
