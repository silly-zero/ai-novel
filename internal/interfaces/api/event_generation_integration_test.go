package api

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/ai-novel/studio/ent"
	"github.com/ai-novel/studio/ent/chapter"
	"github.com/ai-novel/studio/ent/memoryentry"
	"github.com/ai-novel/studio/ent/novel"
	"github.com/ai-novel/studio/internal/domain/agents"
	_ "github.com/lib/pq"
)

func openEventTestClient(t *testing.T) (*ent.Client, context.Context) {
	t.Helper()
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
	return client, ctx
}

func createEventTestNovel(t *testing.T, ctx context.Context, client *ent.Client) *ent.Novel {
	t.Helper()
	row, err := client.Novel.Create().
		SetTitle(fmt.Sprintf("event-test-%d", time.Now().UnixNano())).
		SetOutline("第1章：主角出发\n第2章：主角遇险\n第3章：主角脱险").
		Save(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cleanupCtx := context.Background()
		if _, err := client.Chapter.Delete().Where(chapter.HasNovelWith(novel.ID(row.ID))).Exec(cleanupCtx); err != nil {
			t.Errorf("cleanup event chapters: %v", err)
		}
		if err := client.Novel.DeleteOneID(row.ID).Exec(cleanupCtx); err != nil {
			t.Errorf("cleanup event novel: %v", err)
		}
	})
	return row
}

func eventGenerateRequest(novelID int, startOrder int, chapterCount int) GenerateChapterRequest {
	persist := true
	index := startOrder
	count := chapterCount
	return GenerateChapterRequest{
		NovelID:           &novelID,
		ChapterIndex:      &index,
		EventChapterCount: &count,
		Persist:           &persist,
		Idea:              "主角在末日城市求生",
	}
}

func eventRequest(ctx context.Context) *http.Request {
	request := httptest.NewRequest(http.MethodPost, "/api/v1/novel/generate-event", strings.NewReader(`{}`)).WithContext(ctx)
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Accept", "text/event-stream")
	return request
}

func newFlushRecorder() *httptest.ResponseRecorder {
	return httptest.NewRecorder()
}

// segmentContent 为连续批次各段生成互不相同的正文：回退检测会比较上一段结尾与当前段开头，
// 若各段内容完全相同会被判定为“重写上一段”。用不同汉字区分每段，同时保持足够长度。
func segmentContent(segmentIndex int) string {
	runes := []rune("甲乙丙丁戊己庚辛壬癸")
	r := runes[(segmentIndex-1+len(runes))%len(runes)]
	return strings.Repeat(string(r), 2500)
}

func chapterCountInDB(t *testing.T, ctx context.Context, client *ent.Client, novelID int) int {
	t.Helper()
	count, err := client.Chapter.Query().Where(chapter.HasNovelWith(novel.ID(novelID))).Count(ctx)
	if err != nil {
		t.Fatal(err)
	}
	return count
}

func TestHandleGenerateEventPersistsWholeBatch(t *testing.T) {
	client, ctx := openEventTestClient(t)
	novelRow := createEventTestNovel(t, ctx, client)

	engine := &generationTestEngine{
		segment: func(_ context.Context, state *agents.GenerationState) (*agents.GenerationState, error) {
			state.Draft = segmentContent(state.EventSegmentIndex)
			return state, nil
		},
	}
	server := newServer(engine, client)

	recorder := newFlushRecorder()
	server.HandleGenerateEvent(recorder, eventRequest(ctx), eventGenerateRequest(novelRow.ID, 1, 2))

	body := recorder.Body.String()
	if count := strings.Count(body, "event: terminal"); count != 1 {
		t.Fatalf("terminal count = %d, want 1; body=%s", count, body)
	}
	if !strings.Contains(body, `"status":"success"`) || !strings.Contains(body, `"persisted":true`) {
		t.Fatalf("terminal missing success/persisted: %s", body)
	}
	if !strings.Contains(body, `"chapter_ids":["`) {
		t.Fatalf("terminal missing chapter_ids: %s", body)
	}
	if got := chapterCountInDB(t, ctx, client, novelRow.ID); got != 2 {
		t.Fatalf("persisted chapters = %d, want 2", got)
	}
	// 批次上下文整批共享：context_detail 只在第一段发一次。
	if count := strings.Count(body, "event: context_detail"); count != 1 {
		t.Fatalf("context_detail count = %d, want 1 (first segment only); body=%s", count, body)
	}
}

// longSplitDraft 构造一篇会被自动拆成 2 章的连续正文（含自然句读边界）。
func longSplitDraft(prefix string) string {
	var builder strings.Builder
	builder.WriteString(prefix + "。\n\n")
	sentence := "这是一段正文内容用来测试拆章逻辑是否正常工作并且分布在自然句读处。"
	for len([]rune(builder.String())) < 6000 {
		builder.WriteString(sentence)
		builder.WriteString("。\n\n")
	}
	return builder.String()
}

func TestHandleGenerateEventSplitsOversizedSegmentIntoChapters(t *testing.T) {
	client, ctx := openEventTestClient(t)
	novelRow := createEventTestNovel(t, ctx, client)

	engine := &generationTestEngine{
		segment: func(_ context.Context, state *agents.GenerationState) (*agents.GenerationState, error) {
			// 单段被截断续写后超过单章上限：应拆成多章保存，而不是失败或重写。
			state.Draft = longSplitDraft(segmentContent(state.EventSegmentIndex))
			return state, nil
		},
	}
	server := newServer(engine, client)

	recorder := newFlushRecorder()
	server.HandleGenerateEvent(recorder, eventRequest(ctx), eventGenerateRequest(novelRow.ID, 1, 2))

	body := recorder.Body.String()
	if !strings.Contains(body, `"status":"success"`) || !strings.Contains(body, `"persisted":true`) {
		t.Fatalf("oversized segment should still succeed: %s", body)
	}
	if got := chapterCountInDB(t, ctx, client, novelRow.ID); got != 2 {
		t.Fatalf("persisted chapters = %d, want 2 (first segment split into 2)", got)
	}
	// 第一段拆成 2 章后已达到批次窗口，不应再为第二段调用模型。
	if calls := strings.Count(body, "event: context_meta"); calls != 1 {
		t.Fatalf("context_meta count = %d, want 1 (batch window satisfied by split)", calls)
	}
}

func TestHandleGenerateEventKeepsCompletedChaptersOnPartialFailure(t *testing.T) {
	client, ctx := openEventTestClient(t)
	novelRow := createEventTestNovel(t, ctx, client)

	calls := 0
	engine := &generationTestEngine{
		segment: func(_ context.Context, state *agents.GenerationState) (*agents.GenerationState, error) {
			calls++
			if calls == 2 {
				// 第二段失败：模拟截断后重试仍不达标。
				return state, &workflowStageTestError{}
			}
			state.Draft = validGeneratedContent()
			return state, nil
		},
	}
	server := newServer(engine, client)

	recorder := newFlushRecorder()
	server.HandleGenerateEvent(recorder, eventRequest(ctx), eventGenerateRequest(novelRow.ID, 1, 3))

	body := recorder.Body.String()
	if count := strings.Count(body, "event: terminal"); count != 1 {
		t.Fatalf("terminal count = %d, want 1; body=%s", count, body)
	}
	// 部分成功：error 终态但 persisted=true，且只保存第一段。
	if !strings.Contains(body, `"status":"error"`) || !strings.Contains(body, `"persisted":true`) {
		t.Fatalf("terminal missing partial-success markers: %s", body)
	}
	if !strings.Contains(body, "已保存前 1 章") {
		t.Fatalf("terminal missing partial message: %s", body)
	}
	if got := chapterCountInDB(t, ctx, client, novelRow.ID); got != 1 {
		t.Fatalf("persisted chapters = %d, want 1 (only completed segment)", got)
	}
}

func TestHandleGenerateEventSavesNothingWhenFirstSegmentFails(t *testing.T) {
	client, ctx := openEventTestClient(t)
	novelRow := createEventTestNovel(t, ctx, client)

	engine := &generationTestEngine{
		segment: func(_ context.Context, state *agents.GenerationState) (*agents.GenerationState, error) {
			return state, &workflowStageTestError{}
		},
	}
	server := newServer(engine, client)

	recorder := newFlushRecorder()
	server.HandleGenerateEvent(recorder, eventRequest(ctx), eventGenerateRequest(novelRow.ID, 1, 2))

	body := recorder.Body.String()
	if !strings.Contains(body, `"status":"error"`) {
		t.Fatalf("terminal missing error status: %s", body)
	}
	if strings.Contains(body, `"persisted":true`) {
		t.Fatalf("terminal must not claim persisted: %s", body)
	}
	if !strings.Contains(body, "第 1 章生成失败") {
		t.Fatalf("terminal missing failing chapter index: %s", body)
	}
	if got := chapterCountInDB(t, ctx, client, novelRow.ID); got != 0 {
		t.Fatalf("persisted chapters = %d, want 0", got)
	}
}

func TestHandleGenerateEventFallsBackWhenBatchContextPreparationFails(t *testing.T) {
	client, ctx := openEventTestClient(t)
	novelRow := createEventTestNovel(t, ctx, client)

	var preparedContext string
	engine := &generationTestEngine{
		prepare: func(context.Context, *agents.GenerationState) (*agents.GenerationState, error) {
			return nil, fmt.Errorf("librarian unavailable")
		},
		segment: func(_ context.Context, state *agents.GenerationState) (*agents.GenerationState, error) {
			preparedContext = state.Context
			state.Draft = segmentContent(state.EventSegmentIndex)
			return state, nil
		},
	}
	server := newServer(engine, client)

	recorder := newFlushRecorder()
	server.HandleGenerateEvent(recorder, eventRequest(ctx), eventGenerateRequest(novelRow.ID, 1, 2))

	body := recorder.Body.String()
	// 检索失败不应阻断生成：整批仍然成功落库。
	if !strings.Contains(body, `"status":"success"`) || !strings.Contains(body, `"persisted":true`) {
		t.Fatalf("batch should succeed despite context failure: %s", body)
	}
	if got := chapterCountInDB(t, ctx, client, novelRow.ID); got != 2 {
		t.Fatalf("persisted chapters = %d, want 2", got)
	}
	// 应回退到内置提示，而不是空上下文或报错文本。
	if !strings.Contains(preparedContext, "保持人物位置、动作和因果连续") {
		t.Fatalf("context did not fall back to built-in prompt: %q", preparedContext)
	}
}

func TestHandleGenerateEventCancelledRunPersistsNothing(t *testing.T) {
	client, ctx := openEventTestClient(t)
	novelRow := createEventTestNovel(t, ctx, client)

	started := make(chan struct{})
	engine := &generationTestEngine{
		segment: func(runCtx context.Context, state *agents.GenerationState) (*agents.GenerationState, error) {
			close(started)
			<-runCtx.Done()
			return state, runCtx.Err()
		},
	}
	server := newServer(engine, client)

	runCtx, cancel := context.WithCancel(ctx)
	recorder := newFlushRecorder()
	done := make(chan struct{})
	go func() {
		defer close(done)
		server.HandleGenerateEvent(recorder, eventRequest(runCtx), eventGenerateRequest(novelRow.ID, 1, 2))
	}()
	<-started
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("handler did not return after cancellation")
	}

	if got := chapterCountInDB(t, ctx, client, novelRow.ID); got != 0 {
		t.Fatalf("cancelled run persisted %d chapters, want 0", got)
	}
	// 连接已断，不应再写终态。
	if strings.Contains(recorder.Body.String(), "event: terminal") {
		t.Fatalf("cancelled connection received terminal event: %s", recorder.Body.String())
	}
}

// workflowStageTestError 模拟 Writer 阶段失败，用于触发批次中途失败路径。
type workflowStageTestError struct{}

func (e *workflowStageTestError) Error() string { return "writer stage failed" }

func TestUpdateChapterMemoryMetadataFiltersInDatabase(t *testing.T) {
	client, ctx := openEventTestClient(t)
	novelRow := createEventTestNovel(t, ctx, client)
	novelID := fmt.Sprintf("%d", novelRow.ID)

	mk := func(chapterID, content string) {
		if _, err := client.MemoryEntry.Create().
			SetNovelID(novelID).
			SetContent(content).
			SetEmbedding([]float32{1, 0}).
			SetMetadata(map[string]any{"chapter_id": chapterID, "chapter_status": "Draft"}).
			Save(ctx); err != nil {
			t.Fatal(err)
		}
	}
	mk("11", "target-a")
	mk("11", "target-b")
	mk("12", "other")

	if err := updateChapterMemoryMetadata(ctx, client, novelRow.ID, 11, func(metadata map[string]any) {
		metadata["chapter_status"] = "Stale"
	}); err != nil {
		t.Fatal(err)
	}

	rows, err := client.MemoryEntry.Query().Where(memoryentry.NovelID(novelID)).All(ctx)
	if err != nil {
		t.Fatal(err)
	}
	status := make(map[string]any, len(rows))
	for _, row := range rows {
		status[row.Content] = row.Metadata["chapter_status"]
	}
	if status["target-a"] != "Stale" || status["target-b"] != "Stale" {
		t.Fatalf("target entries not updated: %#v", status)
	}
	if status["other"] != "Draft" {
		t.Fatalf("non-target entry modified: %#v", status)
	}
}
