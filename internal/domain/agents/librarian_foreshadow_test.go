package agents

import (
	"context"
	"strings"
	"testing"

	"github.com/ai-novel/studio/internal/domain/memory"
)

type foreshadowVectorStoreFake struct {
	librarianVectorStoreFake
	foreshadows     []memory.ForeshadowEntry
	foreshadowErr   error
	foreshadowCalls []struct {
		novelID string
		before  int
	}
}

func (f *foreshadowVectorStoreFake) ListForeshadows(_ context.Context, novelID string, beforeChapterIndex int) ([]memory.ForeshadowEntry, error) {
	f.foreshadowCalls = append(f.foreshadowCalls, struct {
		novelID string
		before  int
	}{novelID: novelID, before: beforeChapterIndex})
	if f.foreshadowErr != nil {
		return nil, f.foreshadowErr
	}
	return f.foreshadows, nil
}

func TestLibrarianInjectsOpenForeshadowsDeterministically(t *testing.T) {
	store := &foreshadowVectorStoreFake{
		librarianVectorStoreFake: librarianVectorStoreFake{results: [][]memory.SearchResult{{}}},
		foreshadows: []memory.ForeshadowEntry{
			{ID: "1", Content: "戒指上的古老符文尚未解读", ChapterIndex: 2, Status: memory.ForeshadowStatusOpen},
			{ID: "2", Content: "师父的旧伤与当年的背叛有关", ChapterIndex: 3, Status: memory.ForeshadowStatusResolved},
			{ID: "3", Content: "黑衣人的真实身份", ChapterIndex: 5, Status: ""},
		},
	}
	agent := NewLibrarianAgent(
		librarianLLMFake{response: `{"character_names":[],"world_settings":[],"search_queries":[]}`},
		&librarianEmbedderFake{vectors: [][]float32{{1, 0}}},
		store,
		nil,
		nil,
		librarianTestConfig(),
	)
	state := &GenerationState{NovelID: "7", ChapterIndex: 6}
	result, err := agent.Run(context.Background(), state)
	if err != nil {
		t.Fatalf("Run returned error: %v", err)
	}
	if len(store.foreshadowCalls) != 1 || store.foreshadowCalls[0].before != 6 || store.foreshadowCalls[0].novelID != "7" {
		t.Fatalf("foreshadow calls = %#v", store.foreshadowCalls)
	}
	if !strings.Contains(result.Context, "【未回收伏笔台账】") {
		t.Fatalf("context missing foreshadow section: %s", result.Context)
	}
	if !strings.Contains(result.Context, "[第2章埋设] 戒指上的古老符文尚未解读") {
		t.Fatalf("context missing open foreshadow: %s", result.Context)
	}
	if !strings.Contains(result.Context, "[第5章埋设] 黑衣人的真实身份") {
		t.Fatalf("context missing status-default open foreshadow: %s", result.Context)
	}
	if strings.Contains(result.Context, "师父的旧伤") {
		t.Fatalf("resolved foreshadow should not be injected: %s", result.Context)
	}
}

func TestLibrarianForeshadowInjectionCapsOldestEntries(t *testing.T) {
	store := &foreshadowVectorStoreFake{
		librarianVectorStoreFake: librarianVectorStoreFake{results: [][]memory.SearchResult{{}}},
	}
	for index := 0; index < maxInjectedForeshadows+3; index++ {
		store.foreshadows = append(store.foreshadows, memory.ForeshadowEntry{
			ID:           "x",
			Content:      "伏笔线索",
			ChapterIndex: index + 1,
			Status:       memory.ForeshadowStatusOpen,
		})
	}
	agent := NewLibrarianAgent(
		librarianLLMFake{response: `{"character_names":[],"world_settings":[],"search_queries":[]}`},
		&librarianEmbedderFake{vectors: [][]float32{{1, 0}}},
		store,
		nil,
		nil,
		librarianTestConfig(),
	)
	result, err := agent.Run(context.Background(), &GenerationState{NovelID: "7", ChapterIndex: 20})
	if err != nil {
		t.Fatalf("Run returned error: %v", err)
	}
	if got := strings.Count(result.Context, "伏笔线索"); got != maxInjectedForeshadows {
		t.Fatalf("injected foreshadows = %d, want %d", got, maxInjectedForeshadows)
	}
	// 超过上限时保留最新的（章节序号最大的）伏笔。
	if !strings.Contains(result.Context, "[第15章埋设] 伏笔线索") {
		t.Fatalf("latest foreshadow missing: %s", result.Context)
	}
	if strings.Contains(result.Context, "[第1章埋设] 伏笔线索") {
		t.Fatalf("oldest foreshadow should be dropped: %s", result.Context)
	}
}
