package vectorstore

import (
	"context"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/ai-novel/studio/ent"
	"github.com/ai-novel/studio/ent/memoryentry"
	"github.com/ai-novel/studio/internal/domain/memory"
	_ "github.com/lib/pq"
)

func TestEntVectorStoreListForeshadowsFiltersByChapterAndStatus(t *testing.T) {
	dsn := os.Getenv("AI_NOVEL_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("AI_NOVEL_TEST_POSTGRES_DSN is not set")
	}
	client, err := ent.Open("postgres", dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Close() })
	ctx := context.Background()
	if err := client.Schema.Create(ctx); err != nil {
		t.Fatal(err)
	}
	novelID := fmt.Sprintf("foreshadow-test-%d", time.Now().UnixNano())
	t.Cleanup(func() {
		_, _ = client.MemoryEntry.Delete().Where(memoryentry.NovelID(novelID)).Exec(context.Background())
	})
	seed := func(content string, metadata map[string]any) {
		if _, err := client.MemoryEntry.Create().
			SetNovelID(novelID).
			SetContent(content).
			SetEmbedding([]float32{1}).
			SetMetadata(metadata).
			Save(ctx); err != nil {
			t.Fatal(err)
		}
	}
	seed("第2章埋下的伏笔", map[string]any{"type": "foreshadow", "chapter_index": float64(2), "chapter_status": "Draft", "chapter_id": "12"})
	seed("第5章埋下的伏笔", map[string]any{"type": "foreshadow", "chapter_index": float64(5), "chapter_status": "Published", "chapter_id": "15"})
	seed("第6章埋下的伏笔", map[string]any{"type": "foreshadow", "chapter_index": float64(6), "chapter_status": "Draft", "chapter_id": "16"})
	seed("已回收的伏笔", map[string]any{"type": "foreshadow", "chapter_index": float64(3), "chapter_status": "Draft", "foreshadow_status": "resolved"})
	seed("非伏笔记忆", map[string]any{"type": "event", "chapter_index": float64(1), "chapter_status": "Draft"})

	store := NewEntVectorStore(client)
	entries, err := store.ListForeshadows(ctx, novelID, 6)
	if err != nil {
		t.Fatalf("ListForeshadows returned error: %v", err)
	}
	if len(entries) != 3 {
		t.Fatalf("entries = %#v, want 3 (chapter < 6 foreshadows)", entries)
	}
	statusByContent := map[string]string{}
	for _, entry := range entries {
		statusByContent[entry.Content] = entry.Status
	}
	if statusByContent["第2章埋下的伏笔"] != memory.ForeshadowStatusOpen {
		t.Fatalf("default status = %q, want open", statusByContent["第2章埋下的伏笔"])
	}
	if statusByContent["已回收的伏笔"] != memory.ForeshadowStatusResolved {
		t.Fatalf("resolved status = %q", statusByContent["已回收的伏笔"])
	}
	if _, ok := statusByContent["第6章埋下的伏笔"]; ok {
		t.Fatal("foreshadow from chapter 6 leaked into chapter 6 boundary")
	}
}
