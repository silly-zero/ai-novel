package vectorstore

import (
	"context"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/ai-novel/studio/ent"
	"github.com/ai-novel/studio/ent/memoryentry"
	_ "github.com/lib/pq"
)

func TestEntVectorStoreListChapterSummariesOrdersAndDedupes(t *testing.T) {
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
	novelID := fmt.Sprintf("summary-test-%d", time.Now().UnixNano())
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
	// 乱序写入，验证按章节序号排序。
	seed("第2章摘要", map[string]any{"type": "plot_summary", "chapter_index": float64(2), "chapter_status": "Draft", "chapter_id": "12"})
	seed("第1章旧摘要", map[string]any{"type": "plot_summary", "chapter_index": float64(1), "chapter_status": "Draft", "chapter_id": "11"})
	seed("第1章新摘要", map[string]any{"type": "plot_summary", "chapter_index": float64(1), "chapter_status": "Draft", "chapter_id": "11"})
	seed("第3章摘要", map[string]any{"type": "plot_summary", "chapter_index": float64(3), "chapter_status": "Draft", "chapter_id": "13"})
	seed("第2章事件", map[string]any{"type": "event", "chapter_index": float64(2), "chapter_status": "Draft", "chapter_id": "12"})

	store := NewEntVectorStore(client)
	summaries, err := store.ListChapterSummaries(ctx, novelID, 3)
	if err != nil {
		t.Fatalf("ListChapterSummaries returned error: %v", err)
	}
	if len(summaries) != 2 {
		t.Fatalf("summaries = %#v, want 2 (chapters 1 and 2)", summaries)
	}
	if summaries[0].ChapterIndex != 1 || summaries[1].ChapterIndex != 2 {
		t.Fatalf("summaries not ordered by chapter: %#v", summaries)
	}
	// 同一章重复摘要只保留最新一条（后写入的覆盖先写入的）。
	if summaries[0].Content != "第1章新摘要" {
		t.Fatalf("chapter 1 summary = %q, want latest", summaries[0].Content)
	}
}
