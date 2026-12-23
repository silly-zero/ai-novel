package vectorstore

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"
	"testing"

	"entgo.io/ent/dialect"
	"entgo.io/ent/dialect/sql"

	"github.com/ai-novel/studio/internal/domain/memory"
)

func TestMemoryVectorStoreAddDeduplicatesOnlyByNonEmptyKey(t *testing.T) {
	store := NewMemoryVectorStore()
	entries := []*memory.MemoryEntry{
		{DedupeKey: "same", NovelID: "novel", Content: "old", Metadata: map[string]any{"chapter_id": "1"}, Embedding: []float32{1}},
		{DedupeKey: "other", NovelID: "novel", Content: "other", Metadata: map[string]any{"chapter_id": "2"}, Embedding: []float32{1}},
	}
	if err := store.Add(context.Background(), entries); err != nil {
		t.Fatal(err)
	}
	if err := store.Add(context.Background(), []*memory.MemoryEntry{
		{DedupeKey: "same", NovelID: "changed", Content: "new", Metadata: map[string]any{"chapter_id": "changed"}, Embedding: []float32{1}},
		{DedupeKey: "different", NovelID: "novel", Content: "different", Metadata: map[string]any{"chapter_id": "2"}, Embedding: []float32{1}},
		{NovelID: "novel", Content: "unkeyed-a", Embedding: []float32{1}},
		{NovelID: "novel", Content: "unkeyed-b", Embedding: []float32{1}},
	}); err != nil {
		t.Fatal(err)
	}
	if len(store.entries) != 5 || store.entries[0].Content != "new" {
		t.Fatalf("entries = %#v", store.entries)
	}
}

func TestChapterBoundaryPredicateBuildsSafePostgresExpression(t *testing.T) {
	query, args := sql.Dialect(dialect.Postgres).
		Select("*").
		From(sql.Table("memory_entries")).
		Where(chapterBoundaryPredicate("metadata", 4)).
		Query()
	for _, fragment := range []string{
		"CASE WHEN jsonb_typeof(metadata->'chapter_index') = 'number'",
		"::numeric ELSE NULL END",
		"BETWEEN 1 AND 9007199254740991",
		"= trunc(",
		"< $1",
	} {
		if !strings.Contains(query, fragment) {
			t.Fatalf("query missing %q: %s", fragment, query)
		}
	}
	if len(args) != 1 || args[0] != 4 {
		t.Fatalf("args = %#v, want [4]", args)
	}
}

func TestMemoryVectorStoreSearchFiltersChapterBoundaryBeforeCandidateLimit(t *testing.T) {
	store := NewMemoryVectorStore()
	entries := []*memory.MemoryEntry{
		{ID: "eligible", NovelID: "novel", Metadata: map[string]any{"chapter_index": 2, "chapter_status": "Draft"}, Embedding: []float32{1, 0}},
		{ID: "missing", NovelID: "novel", Metadata: map[string]any{}, Embedding: []float32{1, 0}},
		{ID: "invalid", NovelID: "novel", Metadata: map[string]any{"chapter_index": "3"}, Embedding: []float32{1, 0}},
		{ID: "current", NovelID: "novel", Metadata: map[string]any{"chapter_index": 4, "chapter_status": "Draft"}, Embedding: []float32{1, 0}},
		{ID: "future", NovelID: "novel", Metadata: map[string]any{"chapter_index": float64(5), "chapter_status": "Draft"}, Embedding: []float32{1, 0}},
	}
	if err := store.Add(context.Background(), entries); err != nil {
		t.Fatal(err)
	}

	results, err := store.Search(context.Background(), "novel", []float32{1, 0}, memory.SearchOptions{
		CandidateLimit:     1,
		ResultLimit:        1,
		MinSimilarity:      0,
		BeforeChapterIndex: 4,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(results) != 1 || results[0].Entry.ID != "eligible" {
		t.Fatalf("results = %#v, want eligible prior chapter", results)
	}
}

func TestMemoryVectorStoreSearchExcludesAllMemoriesBeforeFirstChapter(t *testing.T) {
	store := NewMemoryVectorStore()
	if err := store.Add(context.Background(), []*memory.MemoryEntry{
		{ID: "chapter-1", NovelID: "novel", Metadata: map[string]any{"chapter_index": 1, "chapter_status": "Draft"}, Embedding: []float32{1, 0}},
	}); err != nil {
		t.Fatal(err)
	}

	results, err := store.Search(context.Background(), "novel", []float32{1, 0}, memory.SearchOptions{
		CandidateLimit:     1,
		ResultLimit:        1,
		MinSimilarity:      0,
		BeforeChapterIndex: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(results) != 0 {
		t.Fatalf("results = %#v, want none before first chapter", results)
	}
}

func TestMemoryChapterIndexAcceptsSupportedIntegerRepresentations(t *testing.T) {
	for _, value := range []any{
		int(2),
		int64(2),
		uint64(2),
		float32(2),
		float64(2),
		json.Number("2"),
		json.Number("2.0"),
		json.Number("2e0"),
	} {
		if index, ok := memoryChapterIndex(value); !ok || index != 2 {
			t.Fatalf("memoryChapterIndex(%#v) = (%d, %v), want (2, true)", value, index, ok)
		}
	}
}

func TestMemoryChapterIndexRejectsOverflowAndInexactValues(t *testing.T) {
	values := []any{
		uint64(^uint64(0)),
		uint64(1 << 53),
		int64(1 << 53),
		float64(1 << 53),
		float64(1.5),
		float32(1.5),
		json.Number("1.5"),
		json.Number("2.0000000000000001"),
		json.Number("9007199254740990.5"),
		json.Number("9007199254740992"),
		json.Number("2/1"),
		json.Number("0x2"),
		json.Number("+2"),
		int64(-1),
		"2",
		nil,
	}
	if ^uint(0)>>63 == 1 {
		largeInt := int64(1 << 53)
		values = append(values, int(largeInt))
	}
	for _, value := range values {
		if index, ok := memoryChapterIndex(value); ok {
			t.Fatalf("memoryChapterIndex(%#v) = (%d, true), want invalid", value, index)
		}
	}
}

func TestMemoryVectorStoreSearchLeavesChapterFilteringDisabledByDefault(t *testing.T) {
	store := NewMemoryVectorStore()
	if err := store.Add(context.Background(), []*memory.MemoryEntry{
		{ID: "legacy", NovelID: "novel", Embedding: []float32{1, 0}},
	}); err != nil {
		t.Fatal(err)
	}

	results, err := store.Search(context.Background(), "novel", []float32{1, 0}, memory.SearchOptions{
		CandidateLimit: 1,
		ResultLimit:    1,
		MinSimilarity:  0,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(results) != 1 || results[0].Entry.ID != "legacy" {
		t.Fatalf("results = %#v, want legacy entry in unbounded search", results)
	}
}

func TestMemoryVectorStoreSearchAppliesLatestCandidateWindowAndLimits(t *testing.T) {
	store := NewMemoryVectorStore()
	entries := []*memory.MemoryEntry{
		{ID: "old-best", NovelID: "novel-1", Content: "old", Embedding: []float32{1, 0}},
		{ID: "other", NovelID: "novel-2", Content: "other", Embedding: []float32{1, 0}},
		{ID: "new-low", NovelID: "novel-1", Content: "low", Embedding: []float32{0.6, 0.8}},
		{ID: "new-best", NovelID: "novel-1", Content: "best", Embedding: []float32{0.8, 0.6}},
	}
	if err := store.Add(context.Background(), entries); err != nil {
		t.Fatal(err)
	}

	results, err := store.Search(context.Background(), "novel-1", []float32{1, 0}, memory.SearchOptions{
		CandidateLimit: 2,
		ResultLimit:    1,
		MinSimilarity:  0.5,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(results) != 1 || results[0].Entry.ID != "new-best" {
		t.Fatalf("results = %#v, want only new-best", results)
	}
}

func TestMemoryVectorStoreSearchFiltersLowSimilarityAndMalformedStoredVectors(t *testing.T) {
	store := NewMemoryVectorStore()
	store.entries = []*memory.MemoryEntry{
		{ID: "low", NovelID: "novel", Embedding: []float32{0, 1}},
		{ID: "wrong-dimension", NovelID: "novel", Embedding: []float32{1}},
		{ID: "zero", NovelID: "novel", Embedding: []float32{0, 0}},
		{ID: "nan", NovelID: "novel", Embedding: []float32{float32(math.NaN()), 1}},
		{ID: "valid", NovelID: "novel", Embedding: []float32{1, 0}},
	}

	results, err := store.Search(context.Background(), "novel", []float32{1, 0}, memory.SearchOptions{
		CandidateLimit: 5,
		ResultLimit:    5,
		MinSimilarity:  0.75,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(results) != 1 || results[0].Entry.ID != "valid" {
		t.Fatalf("results = %#v, want only valid", results)
	}
}

func TestMemoryVectorStoreSearchUsesDeterministicTieOrder(t *testing.T) {
	store := NewMemoryVectorStore()
	if err := store.Add(context.Background(), []*memory.MemoryEntry{
		{ID: "b", NovelID: "novel", Embedding: []float32{1, 0}},
		{ID: "a", NovelID: "novel", Embedding: []float32{1, 0}},
		{ID: "c", NovelID: "novel", Embedding: []float32{1, 0}},
	}); err != nil {
		t.Fatal(err)
	}
	options := memory.SearchOptions{CandidateLimit: 3, ResultLimit: 3, MinSimilarity: 0}

	for attempt := 0; attempt < 5; attempt++ {
		results, err := store.Search(context.Background(), "novel", []float32{1, 0}, options)
		if err != nil {
			t.Fatal(err)
		}
		if len(results) != 3 || results[0].Entry.ID != "a" || results[1].Entry.ID != "b" || results[2].Entry.ID != "c" {
			t.Fatalf("attempt %d results = %#v", attempt, results)
		}
	}
}

func TestMemoryVectorStoreRejectsInvalidSearch(t *testing.T) {
	validOptions := memory.SearchOptions{CandidateLimit: 2, ResultLimit: 1, MinSimilarity: 0.5}
	tests := []struct {
		name    string
		vector  []float32
		options memory.SearchOptions
	}{
		{name: "empty query", options: validOptions},
		{name: "zero query", vector: []float32{0, 0}, options: validOptions},
		{name: "nan query", vector: []float32{float32(math.NaN()), 1}, options: validOptions},
		{name: "infinite query", vector: []float32{float32(math.Inf(1)), 1}, options: validOptions},
		{name: "zero candidates", vector: []float32{1}, options: memory.SearchOptions{ResultLimit: 1}},
		{name: "zero results", vector: []float32{1}, options: memory.SearchOptions{CandidateLimit: 1}},
		{name: "results exceed candidates", vector: []float32{1}, options: memory.SearchOptions{CandidateLimit: 1, ResultLimit: 2}},
		{name: "invalid threshold", vector: []float32{1}, options: memory.SearchOptions{CandidateLimit: 1, ResultLimit: 1, MinSimilarity: 1.1}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if _, err := NewMemoryVectorStore().Search(context.Background(), "novel", test.vector, test.options); err == nil {
				t.Fatal("Search returned nil error")
			}
		})
	}
}

func TestMemoryVectorStoreAddRejectsInvalidBatchAtomically(t *testing.T) {
	store := NewMemoryVectorStore()
	if err := store.Add(context.Background(), []*memory.MemoryEntry{
		{ID: "existing", NovelID: "novel", Embedding: []float32{1, 0}},
	}); err != nil {
		t.Fatal(err)
	}

	tests := []struct {
		name    string
		entries []*memory.MemoryEntry
	}{
		{name: "empty", entries: nil},
		{name: "nil entry", entries: []*memory.MemoryEntry{nil}},
		{name: "zero vector", entries: []*memory.MemoryEntry{{Embedding: []float32{0, 0}}}},
		{name: "invalid vector", entries: []*memory.MemoryEntry{{Embedding: []float32{float32(math.Inf(1))}}}},
		{name: "mixed dimensions", entries: []*memory.MemoryEntry{{Embedding: []float32{1}}, {Embedding: []float32{1, 0}}}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if err := store.Add(context.Background(), test.entries); err == nil {
				t.Fatal("Add returned nil error")
			}
			if len(store.entries) != 1 || store.entries[0].ID != "existing" {
				t.Fatalf("entries changed after rejected batch: %#v", store.entries)
			}
		})
	}
}

func TestMemoryVectorStoreHonorsCancelledContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	store := NewMemoryVectorStore()
	options := memory.SearchOptions{CandidateLimit: 1, ResultLimit: 1, MinSimilarity: 0}
	if _, err := store.Search(ctx, "novel", []float32{1}, options); !errors.Is(err, context.Canceled) {
		t.Fatalf("Search error = %v, want context.Canceled", err)
	}
	if err := store.Add(ctx, []*memory.MemoryEntry{{Embedding: []float32{1}}}); !errors.Is(err, context.Canceled) {
		t.Fatalf("Add error = %v, want context.Canceled", err)
	}
}

func TestSelectCandidateWindowSamplesOlderMemories(t *testing.T) {
	// 20 条合法记忆（新→旧），候选上限 6，保留最新 3 条，其余 3 个名额从更早记忆中抽样。
	eligible := make([]*memory.MemoryEntry, 0, 20)
	for i := 0; i < 20; i++ {
		eligible = append(eligible, &memory.MemoryEntry{ID: fmt.Sprintf("m%02d", i)})
	}
	options := memory.SearchOptions{CandidateLimit: 6, RecentCandidateLimit: 3, ResultLimit: 1, MinSimilarity: 0}
	indices := selectCandidateWindow(len(eligible), options)
	if len(indices) != 6 {
		t.Fatalf("window size = %d, want 6", len(indices))
	}
	for i, want := range []int{0, 1, 2} {
		if indices[i] != want {
			t.Fatalf("recent window indices = %v, want first three to be [0 1 2]", indices[:3])
		}
	}
	// 必须抽到更早期（下标 >= 3）的记忆，且最早期区间也要有覆盖。
	maxIndex := -1
	for _, index := range indices[3:] {
		if index < 3 {
			t.Fatalf("sampled index %d overlaps recent window", index)
		}
		if index > maxIndex {
			maxIndex = index
		}
	}
	if maxIndex < 10 {
		t.Fatalf("sampling did not cover older memories: indices = %v", indices)
	}
}

func TestSelectCandidateWindowKeepsLegacyBehaviorWithoutRecentLimit(t *testing.T) {
	options := memory.SearchOptions{CandidateLimit: 3, ResultLimit: 1, MinSimilarity: 0}
	indices := selectCandidateWindow(10, options)
	if len(indices) != 3 || indices[0] != 0 || indices[1] != 1 || indices[2] != 2 {
		t.Fatalf("indices = %v, want [0 1 2]", indices)
	}
}

func TestMemoryVectorStoreSearchReachesEarlyMemoryWithRecentWindow(t *testing.T) {
	store := NewMemoryVectorStore()
	entries := make([]*memory.MemoryEntry, 0, 12)
	for i := 0; i < 12; i++ {
		entries = append(entries, &memory.MemoryEntry{
			ID:        fmt.Sprintf("chapter-%02d", i+1),
			NovelID:   "novel",
			Content:   fmt.Sprintf("记忆%d", i+1),
			Metadata:  map[string]any{"chapter_index": i + 1, "chapter_status": "Draft"},
			Embedding: []float32{1, 0},
		})
	}
	if err := store.Add(context.Background(), entries); err != nil {
		t.Fatal(err)
	}
	// 候选上限 4，只保留最新 2 条（第11、12章）+ 从更早记忆抽样 2 条；
	// 抽样应覆盖到近期窗口之外的早期章节（第8章、第3章），而不是只取最新的4章。
	results, err := store.Search(context.Background(), "novel", []float32{1, 0}, memory.SearchOptions{
		CandidateLimit:       4,
		RecentCandidateLimit: 2,
		ResultLimit:          4,
		MinSimilarity:        0,
		BeforeChapterIndex:   13,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(results) != 4 {
		t.Fatalf("result count = %d, want 4", len(results))
	}
	foundEarly := false
	for _, result := range results {
		if chapterIndex, ok := memoryChapterIndex(result.Entry.Metadata["chapter_index"]); ok && chapterIndex <= 8 {
			foundEarly = true
		}
	}
	if !foundEarly {
		t.Fatalf("results did not include early memory: %#v", results)
	}
}

func TestMemoryVectorStoreForeshadowListAndResolve(t *testing.T) {
	store := NewMemoryVectorStore()
	ctx := context.Background()
	entries := []*memory.MemoryEntry{
		{ID: "1", NovelID: "novel", Content: "第2章伏笔", Embedding: []float32{1}, Metadata: map[string]any{"type": "foreshadow", "chapter_index": 2, "chapter_status": "Draft"}},
		{ID: "2", NovelID: "novel", Content: "第5章伏笔", Embedding: []float32{1}, Metadata: map[string]any{"type": "foreshadow", "chapter_index": 5, "chapter_status": "Draft", "foreshadow_status": "resolved"}},
		{ID: "3", NovelID: "novel", Content: "第6章伏笔", Embedding: []float32{1}, Metadata: map[string]any{"type": "foreshadow", "chapter_index": 6, "chapter_status": "Draft"}},
		{ID: "4", NovelID: "novel", Content: "非伏笔", Embedding: []float32{1}, Metadata: map[string]any{"type": "event", "chapter_index": 1, "chapter_status": "Draft"}},
	}
	if err := store.Add(ctx, entries); err != nil {
		t.Fatal(err)
	}
	foreshadows, err := store.ListForeshadows(ctx, "novel", 6)
	if err != nil {
		t.Fatal(err)
	}
	if len(foreshadows) != 2 {
		t.Fatalf("foreshadows = %#v, want 2 (chapter < 6)", foreshadows)
	}
	if foreshadows[0].ID != "1" || foreshadows[0].Status != memory.ForeshadowStatusOpen {
		t.Fatalf("foreshadow[0] = %#v", foreshadows[0])
	}
	if foreshadows[1].ID != "2" || foreshadows[1].Status != memory.ForeshadowStatusResolved {
		t.Fatalf("foreshadow[1] = %#v", foreshadows[1])
	}

	if err := store.ResolveForeshadows(ctx, "novel", []memory.ForeshadowResolution{{ID: "1", ResolvedChapter: 6}}); err != nil {
		t.Fatal(err)
	}
	resolved, err := store.ListForeshadows(ctx, "novel", 7)
	if err != nil {
		t.Fatal(err)
	}
	statusByID := map[string]string{}
	for _, entry := range resolved {
		statusByID[entry.ID] = entry.Status
	}
	if statusByID["1"] != memory.ForeshadowStatusResolved {
		t.Fatalf("foreshadow 1 status = %q, want resolved", statusByID["1"])
	}
	if statusByID["3"] != memory.ForeshadowStatusOpen {
		t.Fatalf("foreshadow 3 status = %q, want open", statusByID["3"])
	}
}

func TestMemoryVectorStoreSearchByKeywordsRanksByHitCountAndBoundary(t *testing.T) {
	store := NewMemoryVectorStore()
	entries := []*memory.MemoryEntry{
		{ID: "old-both", NovelID: "novel", Content: "林云在青云山得到血书", Metadata: map[string]any{"chapter_index": 1, "chapter_status": "Draft"}, Embedding: []float32{1}},
		{ID: "old-one", NovelID: "novel", Content: "林云独自下山", Metadata: map[string]any{"chapter_index": 2, "chapter_status": "Draft"}, Embedding: []float32{1}},
		{ID: "current", NovelID: "novel", Content: "林云青云山", Metadata: map[string]any{"chapter_index": 4, "chapter_status": "Draft"}, Embedding: []float32{1}},
		{ID: "future", NovelID: "novel", Content: "林云青云山", Metadata: map[string]any{"chapter_index": 5, "chapter_status": "Draft"}, Embedding: []float32{1}},
		{ID: "stale", NovelID: "novel", Content: "林云青云山", Metadata: map[string]any{"chapter_index": 1, "chapter_status": "Stale"}, Embedding: []float32{1}},
		{ID: "other-novel", NovelID: "other", Content: "林云青云山", Metadata: map[string]any{"chapter_index": 1, "chapter_status": "Draft"}, Embedding: []float32{1}},
		{ID: "none", NovelID: "novel", Content: "无关内容", Metadata: map[string]any{"chapter_index": 1, "chapter_status": "Draft"}, Embedding: []float32{1}},
	}
	if err := store.Add(context.Background(), entries); err != nil {
		t.Fatal(err)
	}
	results, err := store.SearchByKeywords(context.Background(), "novel", []string{"林云", "青云山", "林"}, 4, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(results) != 2 {
		t.Fatalf("results = %#v, want 2 hits", results)
	}
	if results[0].Entry.ID != "old-both" || results[0].Score != 2 {
		t.Fatalf("first = %#v, want old-both score 2", results[0])
	}
	if results[1].Entry.ID != "old-one" || results[1].Score != 1 {
		t.Fatalf("second = %#v, want old-one score 1", results[1])
	}
	// limit 生效。
	limited, err := store.SearchByKeywords(context.Background(), "novel", []string{"林云"}, 4, 1)
	if err != nil || len(limited) != 1 {
		t.Fatalf("limited = %#v, err = %v", limited, err)
	}
	// 单字关键词被忽略。
	if got, err := store.SearchByKeywords(context.Background(), "novel", []string{"林"}, 4, 10); err != nil || len(got) != 0 {
		t.Fatalf("single-rune keywords = %#v, err = %v", got, err)
	}
}
