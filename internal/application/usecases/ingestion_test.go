package usecases

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/ai-novel/studio/internal/domain/events"
	"github.com/ai-novel/studio/internal/domain/memory"
	"github.com/ai-novel/studio/internal/domain/novel"
)

type ingestionLLMFake struct {
	response string
}

func (f ingestionLLMFake) Generate(context.Context, string, string) (string, error) {
	if f.response != "" {
		return f.response, nil
	}
	return "章节摘要", nil
}

func (f ingestionLLMFake) StreamGenerate(
	context.Context,
	string,
	string,
	func(string) error,
) error {
	return nil
}

type ingestionEmbedderFake struct {
	inputs [][]string
}

func (f *ingestionEmbedderFake) EmbedText(context.Context, string) ([]float32, error) {
	return []float32{1}, nil
}

func (f *ingestionEmbedderFake) EmbedBatch(
	_ context.Context,
	texts []string,
) ([][]float32, error) {
	f.inputs = append(f.inputs, append([]string(nil), texts...))
	vectors := make([][]float32, len(texts))
	for index := range vectors {
		vectors[index] = []float32{float32(index + 1)}
	}
	return vectors, nil
}

type ingestionVectorStoreFake struct {
	entries []*memory.MemoryEntry
}

func (s *ingestionVectorStoreFake) Add(
	_ context.Context,
	entries []*memory.MemoryEntry,
) error {
	s.entries = append(s.entries, entries...)
	return nil
}

func (s *ingestionVectorStoreFake) Search(
	context.Context,
	string,
	[]float32,
	memory.SearchOptions,
) ([]memory.SearchResult, error) {
	return nil, nil
}

func TestHandleChapterGeneratedStoresStructuredMemories(t *testing.T) {
	store := &ingestionVectorStoreFake{}
	embedder := &ingestionEmbedderFake{}
	llm := ingestionLLMFake{
		response: `{"summary":"主角得到戒指","facts":[{"type":"event","content":"主角捡到戒指","evidence":"戒指"},{"type":"foreshadow","content":"戒指来历不明","evidence":"来历"}]}`,
	}
	useCase := NewIngestionUseCase(llm, embedder, store)

	err := useCase.HandleChapterGenerated(
		context.Background(),
		events.ChapterGeneratedEvent{
			GenerationID: "generation-1",
			NovelID:      "7",
			ChapterID:    "11",
			ChapterIndex: 4,
			Content:      "主角捡到戒指，戒指来历不明。",
		},
	)
	if err != nil {
		t.Fatalf("HandleChapterGenerated returned error: %v", err)
	}
	if len(embedder.inputs) != 1 || len(embedder.inputs[0]) != 3 {
		t.Fatalf("embed inputs = %#v, want one batch of 3 texts", embedder.inputs)
	}
	if len(store.entries) != 3 {
		t.Fatalf("stored entries = %d, want 3 (summary + 2 facts)", len(store.entries))
	}
	summary := store.entries[0]
	if summary.Metadata["type"] != "plot_summary" || summary.Content != "主角得到戒指" {
		t.Fatalf("summary entry = %#v", summary)
	}
	if summary.Metadata["generation_id"] != "generation-1" ||
		summary.Metadata["chapter_id"] != "11" || summary.Metadata["chapter_index"] != 4 ||
		summary.Metadata["chapter_status"] != "Draft" {
		t.Fatalf("summary metadata = %#v", summary.Metadata)
	}
	event := store.entries[1]
	if event.Metadata["type"] != "event" || event.Content != "主角捡到戒指" || event.Metadata["fact_index"] != 0 {
		t.Fatalf("event entry = %#v", event)
	}
	foreshadow := store.entries[2]
	if foreshadow.Metadata["type"] != "foreshadow" || foreshadow.Metadata["fact_index"] != 1 {
		t.Fatalf("foreshadow entry = %#v", foreshadow)
	}
	seen := map[string]bool{}
	for _, entry := range store.entries {
		if len(entry.DedupeKey) != 64 || strings.ContainsRune(entry.DedupeKey, '\x00') {
			t.Fatalf("DedupeKey = %q", entry.DedupeKey)
		}
		if seen[entry.DedupeKey] {
			t.Fatalf("duplicate DedupeKey %q", entry.DedupeKey)
		}
		seen[entry.DedupeKey] = true
	}
}

func TestHandleChapterGeneratedFallsBackToSimpleSummary(t *testing.T) {
	store := &ingestionVectorStoreFake{}
	embedder := &ingestionEmbedderFake{}
	// 结构化输出无法通过校验（evidence 不在正文中），重试后仍失败 -> 降级为简单摘要。
	llm := ingestionLLMFake{
		response: `{"summary":"摘要","facts":[{"type":"event","content":"事件","evidence":"不存在的原文"}]}`,
	}
	useCase := NewIngestionUseCase(llm, embedder, store)

	err := useCase.HandleChapterGenerated(
		context.Background(),
		events.ChapterGeneratedEvent{
			GenerationID: "generation-2",
			NovelID:      "7",
			ChapterID:    "11",
			ChapterIndex: 4,
			Content:      "正文内容",
		},
	)
	// 降级成功会返回 DerivedDegradedError：任务仍算完成，但保留降级原因供观察。
	if _, degraded := novel.IsDegraded(err); !degraded {
		t.Fatalf("HandleChapterGenerated error = %v, want DerivedDegradedError", err)
	}
	if len(store.entries) != 1 {
		t.Fatalf("stored entries = %d, want 1 fallback summary", len(store.entries))
	}
	if store.entries[0].Metadata["type"] != "plot_summary" {
		t.Fatalf("fallback metadata = %#v", store.entries[0].Metadata)
	}
}

type ingestionForeshadowStoreFake struct {
	ingestionVectorStoreFake
	foreshadows []memory.ForeshadowEntry
	listCalls   []struct {
		novelID string
		before  int
	}
	resolved     []memory.ForeshadowResolution
	resolveCalls int
	resolveErr   error
}

func (s *ingestionForeshadowStoreFake) ListForeshadows(_ context.Context, novelID string, beforeChapterIndex int) ([]memory.ForeshadowEntry, error) {
	s.listCalls = append(s.listCalls, struct {
		novelID string
		before  int
	}{novelID: novelID, before: beforeChapterIndex})
	return s.foreshadows, nil
}

func (s *ingestionForeshadowStoreFake) ResolveForeshadows(_ context.Context, _ string, resolutions []memory.ForeshadowResolution) error {
	s.resolveCalls++
	if s.resolveErr != nil {
		return s.resolveErr
	}
	s.resolved = append(s.resolved, resolutions...)
	return nil
}

func TestHandleChapterGeneratedMarksResolvedForeshadows(t *testing.T) {
	store := &ingestionForeshadowStoreFake{
		foreshadows: []memory.ForeshadowEntry{
			{ID: "11", Content: "戒指来历不明", ChapterIndex: 2, Status: memory.ForeshadowStatusOpen},
			{ID: "12", Content: "已回收的伏笔", ChapterIndex: 3, Status: memory.ForeshadowStatusResolved},
			{ID: "13", Content: "师父的旧伤", ChapterIndex: 3, Status: ""},
		},
	}
	embedder := &ingestionEmbedderFake{}
	llm := ingestionLLMFake{
		response: `{"summary":"主角得知戒指来历","facts":[{"type":"event","content":"得知戒指来历","evidence":"师父的遗物"}],"resolved_foreshadows":[{"index":1,"evidence":"师父的遗物"},{"index":2,"evidence":"师父的遗物"}]}`,
	}
	useCase := NewIngestionUseCase(llm, embedder, store)

	err := useCase.HandleChapterGenerated(
		context.Background(),
		events.ChapterGeneratedEvent{
			GenerationID: "generation-3",
			NovelID:      "7",
			ChapterID:    "14",
			ChapterIndex: 5,
			Content:      "老人说，那枚戒指本是师父的遗物。",
		},
	)
	if err != nil {
		t.Fatalf("HandleChapterGenerated returned error: %v", err)
	}
	// 已 resolved 的伏笔不进入候选列表，因此候选只有 11 和 13；index=2 对应 13。
	if len(store.listCalls) != 1 || store.listCalls[0].before != 5 || store.listCalls[0].novelID != "7" {
		t.Fatalf("list calls = %#v", store.listCalls)
	}
	if store.resolveCalls != 1 || len(store.resolved) != 2 {
		t.Fatalf("resolved = %#v (calls=%d), want 2 resolutions", store.resolved, store.resolveCalls)
	}
	if store.resolved[0].ID != "11" || store.resolved[0].ResolvedChapter != 5 || store.resolved[0].ChapterID != "14" {
		t.Fatalf("resolved[0] = %#v, want ID 11 at chapter 5 (chapter id 14)", store.resolved[0])
	}
	if store.resolved[1].ID != "13" || store.resolved[1].ResolvedChapter != 5 || store.resolved[1].ChapterID != "14" {
		t.Fatalf("resolved[1] = %#v, want ID 13 at chapter 5 (chapter id 14)", store.resolved[1])
	}
}

func TestHandleChapterGeneratedCapsForeshadowCandidatesToOldestAndNewest(t *testing.T) {
	store := &ingestionForeshadowStoreFake{}
	for index := 0; index < maxForeshadowCandidates+6; index++ {
		store.foreshadows = append(store.foreshadows, memory.ForeshadowEntry{
			ID:           fmt.Sprintf("%d", index+1),
			Content:      fmt.Sprintf("伏笔%d", index+1),
			ChapterIndex: index + 1,
			Status:       memory.ForeshadowStatusOpen,
		})
	}
	embedder := &ingestionEmbedderFake{}
	llm := ingestionLLMFake{response: `{"summary":"摘要","facts":[]}`}
	useCase := NewIngestionUseCase(llm, embedder, store)

	if err := useCase.HandleChapterGenerated(
		context.Background(),
		events.ChapterGeneratedEvent{GenerationID: "g", NovelID: "7", ChapterID: "14", ChapterIndex: 40, Content: "正文"},
	); err != nil {
		t.Fatalf("HandleChapterGenerated returned error: %v", err)
	}
	open := useCase.listOpenForeshadows(context.Background(), events.ChapterGeneratedEvent{NovelID: "7", ChapterIndex: 40})
	if len(open) != maxForeshadowCandidates {
		t.Fatalf("candidates = %d, want %d", len(open), maxForeshadowCandidates)
	}
	if open[0].ID != "1" || open[len(open)-1].ID != fmt.Sprintf("%d", maxForeshadowCandidates+6) {
		t.Fatalf("candidates should keep oldest and newest: first=%s last=%s", open[0].ID, open[len(open)-1].ID)
	}
}

func TestHandleChapterGeneratedForeshadowResolveFailureDegrades(t *testing.T) {
	store := &ingestionForeshadowStoreFake{
		foreshadows: []memory.ForeshadowEntry{
			{ID: "11", Content: "戒指来历不明", ChapterIndex: 2, Status: memory.ForeshadowStatusOpen},
		},
		resolveErr: errors.New("write failed"),
	}
	embedder := &ingestionEmbedderFake{}
	llm := ingestionLLMFake{
		response: `{"summary":"主角得知戒指来历","facts":[],"resolved_foreshadows":[{"index":1,"evidence":"师父的遗物"}]}`,
	}
	useCase := NewIngestionUseCase(llm, embedder, store)

	err := useCase.HandleChapterGenerated(
		context.Background(),
		events.ChapterGeneratedEvent{
			GenerationID: "generation-4",
			NovelID:      "7",
			ChapterID:    "14",
			ChapterIndex: 5,
			Content:      "老人说，那枚戒指本是师父的遗物。",
		},
	)
	if _, degraded := novel.IsDegraded(err); !degraded {
		t.Fatalf("HandleChapterGenerated error = %v, want DerivedDegradedError", err)
	}
	if len(store.entries) != 1 {
		t.Fatalf("stored entries = %d, want summary written despite resolve failure", len(store.entries))
	}
}

func TestHandleChapterGeneratedSkipsForeshadowLookupWithoutChapterIndex(t *testing.T) {
	store := &ingestionForeshadowStoreFake{
		foreshadows: []memory.ForeshadowEntry{
			{ID: "11", Content: "戒指来历不明", ChapterIndex: 2, Status: memory.ForeshadowStatusOpen},
		},
	}
	embedder := &ingestionEmbedderFake{}
	llm := ingestionLLMFake{
		response: `{"summary":"摘要","facts":[],"resolved_foreshadows":[{"index":1,"evidence":"戒指"}]}`,
	}
	useCase := NewIngestionUseCase(llm, embedder, store)

	if err := useCase.HandleChapterGenerated(
		context.Background(),
		events.ChapterGeneratedEvent{
			GenerationID: "generation-5",
			NovelID:      "7",
			ChapterID:    "14",
			Content:      "主角捡到戒指。",
		},
	); err != nil {
		t.Fatalf("HandleChapterGenerated returned error: %v", err)
	}
	if len(store.listCalls) != 0 || store.resolveCalls != 0 {
		t.Fatalf("foreshadow lookup should be skipped without chapter index: list=%#v resolve=%d", store.listCalls, store.resolveCalls)
	}
}
