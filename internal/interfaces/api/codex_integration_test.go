package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ai-novel/studio/ent"
	"github.com/ai-novel/studio/ent/chapter"
	"github.com/ai-novel/studio/ent/character"
	"github.com/ai-novel/studio/ent/characterstateversion"
	"github.com/ai-novel/studio/ent/memoryentry"
	"github.com/ai-novel/studio/ent/novel"
	"github.com/ai-novel/studio/ent/relationship"
	"github.com/ai-novel/studio/ent/relationshipstateversion"
	"github.com/ai-novel/studio/ent/worldsetting"
	"github.com/ai-novel/studio/ent/worldstateversion"
	databaseinfra "github.com/ai-novel/studio/internal/infrastructure/database"
	_ "github.com/lib/pq"
)

func openCodexTestClient(t *testing.T) (*ent.Client, context.Context) {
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

func createCodexTestNovel(t *testing.T, ctx context.Context, client *ent.Client, chapterOrders ...int) *ent.Novel {
	t.Helper()
	novelRow, err := client.Novel.Create().SetTitle(fmt.Sprintf("codex-%d", time.Now().UnixNano())).Save(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cleanupCtx := context.Background()
		novelKey := strconv.Itoa(novelRow.ID)
		chapterIDs, _ := client.Chapter.Query().Where(chapter.HasNovelWith(novel.ID(novelRow.ID))).IDs(cleanupCtx)
		if len(chapterIDs) > 0 {
			_, _ = client.CharacterStateVersion.Delete().Where(characterstateversion.ChapterIDIn(chapterIDs...)).Exec(cleanupCtx)
			_, _ = client.WorldStateVersion.Delete().Where(worldstateversion.ChapterIDIn(chapterIDs...)).Exec(cleanupCtx)
			_, _ = client.RelationshipStateVersion.Delete().Where(relationshipstateversion.ChapterIDIn(chapterIDs...)).Exec(cleanupCtx)
		}
		_, _ = client.Relationship.Delete().Where(relationship.NovelID(novelKey)).Exec(cleanupCtx)
		_, _ = client.Character.Delete().Where(character.NovelID(novelKey)).Exec(cleanupCtx)
		_, _ = client.WorldSetting.Delete().Where(worldsetting.NovelID(novelKey)).Exec(cleanupCtx)
		_, _ = client.MemoryEntry.Delete().Where(memoryentry.NovelID(novelKey)).Exec(cleanupCtx)
		_, _ = client.Chapter.Delete().Where(chapter.HasNovelWith(novel.ID(novelRow.ID))).Exec(cleanupCtx)
		_ = client.Novel.DeleteOneID(novelRow.ID).Exec(cleanupCtx)
	})
	for _, order := range chapterOrders {
		if _, err := client.Chapter.Create().
			SetNovel(novelRow).
			SetTitle(fmt.Sprintf("第%d章", order)).
			SetContent("正文").
			SetWordCount(2).
			SetOrder(order).
			SetStatus("Draft").
			Save(ctx); err != nil {
			t.Fatal(err)
		}
	}
	return novelRow
}

func TestCodexGetAndManualCharacterStatusProjectsPostgres(t *testing.T) {
	client, ctx := openCodexTestClient(t)
	novelRow := createCodexTestNovel(t, ctx, client, 1, 2)
	novelKey := strconv.Itoa(novelRow.ID)

	charRow, err := client.Character.Create().
		SetNovelID(novelKey).
		SetName("林云").
		SetGender("男").
		SetPersonality("谨慎").
		Save(ctx)
	if err != nil {
		t.Fatal(err)
	}
	server := newServer(&generationTestEngine{}, client)

	// GET codex 返回角色。
	getRec := httptest.NewRecorder()
	server.router.ServeHTTP(getRec, httptest.NewRequest(http.MethodGet, fmt.Sprintf("/api/v1/novels/%d/codex", novelRow.ID), nil))
	if getRec.Code != http.StatusOK {
		t.Fatalf("codex status=%d body=%s", getRec.Code, getRec.Body.String())
	}
	var codex struct {
		Characters []codexCharacterView `json:"characters"`
	}
	if err := json.Unmarshal(getRec.Body.Bytes(), &codex); err != nil {
		t.Fatal(err)
	}
	if len(codex.Characters) != 1 || codex.Characters[0].Name != "林云" {
		t.Fatalf("codex characters = %#v", codex.Characters)
	}

	// PATCH 手工修改当前状态。
	patchBody := `{"current_status":"第二章末尾：林云独自守在药庐"}`
	patchReq := httptest.NewRequest(
		http.MethodPatch,
		fmt.Sprintf("/api/v1/novels/%d/characters/%d", novelRow.ID, charRow.ID),
		strings.NewReader(patchBody),
	)
	patchReq.Header.Set("Content-Type", "application/json")
	patchRec := httptest.NewRecorder()
	server.router.ServeHTTP(patchRec, patchReq)
	if patchRec.Code != http.StatusOK {
		t.Fatalf("patch status=%d body=%s", patchRec.Code, patchRec.Body.String())
	}
	var patched struct {
		Item codexCharacterView `json:"item"`
	}
	if err := json.Unmarshal(patchRec.Body.Bytes(), &patched); err != nil {
		t.Fatal(err)
	}
	if patched.Item.CurrentStatus != "第二章末尾：林云独自守在药庐" || patched.Item.Personality != "谨慎" {
		t.Fatalf("patched item = %#v", patched.Item)
	}

	// 状态版本落在最新章节（第2章），下一章（第3章）生成时 librarian 投影应读到。
	versions, err := client.CharacterStateVersion.Query().Where(characterstateversion.CharacterID(charRow.ID)).All(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(versions) != 1 || versions[0].ChapterIndex != 2 || versions[0].CurrentStatus != "第二章末尾：林云独自守在药庐" {
		t.Fatalf("state versions = %#v", versions)
	}

	// 模拟 librarian 的投影：第3章生成前，ListCharactersBeforeChapter(novelID, 3)。
	repo := databaseinfra.NewCharacterRepository(client)
	projected, err := repo.ListCharactersBeforeChapter(ctx, novelKey, 3)
	if err != nil {
		t.Fatal(err)
	}
	if len(projected) != 1 || projected[0].CurrentStatus != "第二章末尾：林云独自守在药庐" {
		t.Fatalf("projected characters = %#v", projected)
	}
}

func TestCodexManualStatusUpdatesExistingChapterVersionPostgres(t *testing.T) {
	client, ctx := openCodexTestClient(t)
	novelRow := createCodexTestNovel(t, ctx, client, 1, 2)
	novelKey := strconv.Itoa(novelRow.ID)
	charRow, err := client.Character.Create().SetNovelID(novelKey).SetName("苏青").Save(ctx)
	if err != nil {
		t.Fatal(err)
	}
	chapters, err := client.Chapter.Query().Where(chapter.HasNovelWith(novel.ID(novelRow.ID))).Order(ent.Asc(chapter.FieldOrder)).All(ctx)
	if err != nil || len(chapters) != 2 {
		t.Fatalf("chapters=%d err=%v", len(chapters), err)
	}
	// 自动派生已在第2章写了一条状态版本。
	if _, err := client.CharacterStateVersion.Create().
		SetCharacterID(charRow.ID).
		SetChapterID(chapters[1].ID).
		SetChapterIndex(2).
		SetGenerationID("gen-auto").
		SetCurrentStatus("自动派生状态").
		Save(ctx); err != nil {
		t.Fatal(err)
	}
	server := newServer(&generationTestEngine{}, client)
	patchReq := httptest.NewRequest(
		http.MethodPatch,
		fmt.Sprintf("/api/v1/novels/%d/characters/%d", novelRow.ID, charRow.ID),
		strings.NewReader(`{"current_status":"人工修正状态"}`),
	)
	patchReq.Header.Set("Content-Type", "application/json")
	patchRec := httptest.NewRecorder()
	server.router.ServeHTTP(patchRec, patchReq)
	if patchRec.Code != http.StatusOK {
		t.Fatalf("patch status=%d body=%s", patchRec.Code, patchRec.Body.String())
	}
	versions, err := client.CharacterStateVersion.Query().Where(characterstateversion.CharacterID(charRow.ID)).All(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(versions) != 1 || versions[0].CurrentStatus != "人工修正状态" || versions[0].GenerationID != codexManualEditGenerationID {
		t.Fatalf("state versions = %#v", versions)
	}
}

func TestCodexManualWorldStateAndMemoryDeletePostgres(t *testing.T) {
	client, ctx := openCodexTestClient(t)
	novelRow := createCodexTestNovel(t, ctx, client, 1)
	novelKey := strconv.Itoa(novelRow.ID)
	worldRow, err := client.WorldSetting.Create().
		SetNovelID(novelKey).
		SetCategory("地理").
		SetName("青云山").
		SetDescription("宗门所在").
		Save(ctx)
	if err != nil {
		t.Fatal(err)
	}
	memRow, err := client.MemoryEntry.Create().
		SetNovelID(novelKey).
		SetContent("第一章摘要").
		SetEmbedding([]float32{0.1, 0.2}).
		SetMetadata(map[string]any{"chapter_index": float64(1), "chapter_status": "Draft", "chapter_id": "1", "type": "plot_summary"}).
		Save(ctx)
	if err != nil {
		t.Fatal(err)
	}
	server := newServer(&generationTestEngine{}, client)

	patchReq := httptest.NewRequest(
		http.MethodPatch,
		fmt.Sprintf("/api/v1/novels/%d/world-settings/%d", novelRow.ID, worldRow.ID),
		strings.NewReader(`{"current_state":"青云山已被攻破"}`),
	)
	patchReq.Header.Set("Content-Type", "application/json")
	patchRec := httptest.NewRecorder()
	server.router.ServeHTTP(patchRec, patchReq)
	if patchRec.Code != http.StatusOK {
		t.Fatalf("patch world status=%d body=%s", patchRec.Code, patchRec.Body.String())
	}
	worldVersions, err := client.WorldStateVersion.Query().Where(worldstateversion.WorldSettingID(worldRow.ID)).All(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(worldVersions) != 1 || worldVersions[0].CurrentState != "青云山已被攻破" || worldVersions[0].ChapterIndex != 1 {
		t.Fatalf("world versions = %#v", worldVersions)
	}

	deleteReq := httptest.NewRequest(
		http.MethodDelete,
		fmt.Sprintf("/api/v1/novels/%d/memories/%d", novelRow.ID, memRow.ID),
		nil,
	)
	deleteRec := httptest.NewRecorder()
	server.router.ServeHTTP(deleteRec, deleteReq)
	if deleteRec.Code != http.StatusNoContent {
		t.Fatalf("delete memory status=%d body=%s", deleteRec.Code, deleteRec.Body.String())
	}
	if exists, err := client.MemoryEntry.Query().Where(memoryentry.ID(memRow.ID)).Exist(ctx); err != nil || exists {
		t.Fatalf("memory still exists=%v err=%v", exists, err)
	}
	// 再次删除应 404。
	againRec := httptest.NewRecorder()
	server.router.ServeHTTP(againRec, httptest.NewRequest(
		http.MethodDelete,
		fmt.Sprintf("/api/v1/novels/%d/memories/%d", novelRow.ID, memRow.ID),
		nil,
	))
	if againRec.Code != http.StatusNotFound {
		t.Fatalf("second delete status=%d", againRec.Code)
	}
}

func TestCodexRelationshipEditAndDeletePostgres(t *testing.T) {
	client, ctx := openCodexTestClient(t)
	novelRow := createCodexTestNovel(t, ctx, client, 1)
	novelKey := strconv.Itoa(novelRow.ID)
	source, err := client.Character.Create().SetNovelID(novelKey).SetName("林云").Save(ctx)
	if err != nil {
		t.Fatal(err)
	}
	target, err := client.Character.Create().SetNovelID(novelKey).SetName("苏青").Save(ctx)
	if err != nil {
		t.Fatal(err)
	}
	relRow, err := client.Relationship.Create().
		SetNovelID(novelKey).
		SetRelationType("盟友").
		SetDescription("旧描述").
		SetCharacter(source).
		SetTargetCharacter(target).
		Save(ctx)
	if err != nil {
		t.Fatal(err)
	}
	server := newServer(&generationTestEngine{}, client)

	patchReq := httptest.NewRequest(
		http.MethodPatch,
		fmt.Sprintf("/api/v1/novels/%d/relationships/%d", novelRow.ID, relRow.ID),
		strings.NewReader(`{"description":"新描述：共同守山"}`),
	)
	patchReq.Header.Set("Content-Type", "application/json")
	patchRec := httptest.NewRecorder()
	server.router.ServeHTTP(patchRec, patchReq)
	if patchRec.Code != http.StatusOK {
		t.Fatalf("patch relationship status=%d body=%s", patchRec.Code, patchRec.Body.String())
	}
	var patched struct {
		Item codexRelationshipView `json:"item"`
	}
	if err := json.Unmarshal(patchRec.Body.Bytes(), &patched); err != nil {
		t.Fatal(err)
	}
	if patched.Item.Description != "新描述：共同守山" {
		t.Fatalf("patched relationship = %#v", patched.Item)
	}
	// 缓存表只剩一条，且描述已更新。
	cached, err := client.Relationship.Query().Where(relationship.NovelID(novelKey)).All(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(cached) != 1 || cached[0].Description != "新描述：共同守山" || !cached[0].StateVersioned {
		t.Fatalf("cached relationships = %#v", cached)
	}

	deleteReq := httptest.NewRequest(
		http.MethodDelete,
		fmt.Sprintf("/api/v1/novels/%d/relationships/%s", novelRow.ID, patched.Item.ID),
		nil,
	)
	deleteReq.Header.Set("Content-Type", "application/json")
	deleteRec := httptest.NewRecorder()
	server.router.ServeHTTP(deleteRec, deleteReq)
	if deleteRec.Code != http.StatusNoContent {
		t.Fatalf("delete relationship status=%d body=%s", deleteRec.Code, deleteRec.Body.String())
	}
	if exists, err := client.Relationship.Query().Where(relationship.NovelID(novelKey)).Exist(ctx); err != nil || exists {
		t.Fatalf("relationship cache still exists=%v err=%v", exists, err)
	}
	// 投影也应看不到已删除关系（下一章生成前）。
	rows, err := client.RelationshipStateVersion.Query().Where(
		relationshipstateversion.SourceCharacterID(source.ID),
		relationshipstateversion.TargetCharacterID(target.ID),
	).All(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 || rows[0].Active || rows[0].Operation != relationshipstateversion.OperationRemove {
		t.Fatalf("relationship versions = %#v", rows)
	}
}

func TestCodexPatchRejectedWhileGeneratingPostgres(t *testing.T) {
	client, ctx := openCodexTestClient(t)
	novelRow := createCodexTestNovel(t, ctx, client, 1)
	charRow, err := client.Character.Create().SetNovelID(strconv.Itoa(novelRow.ID)).SetName("林云").Save(ctx)
	if err != nil {
		t.Fatal(err)
	}
	server := newServer(&generationTestEngine{}, client)
	if !server.generationGuard.acquireMutation(novelRow.ID) {
		t.Fatal("failed to acquire mutation guard")
	}
	defer server.generationGuard.releaseMutation(novelRow.ID)
	req := httptest.NewRequest(
		http.MethodPatch,
		fmt.Sprintf("/api/v1/novels/%d/characters/%d", novelRow.ID, charRow.ID),
		strings.NewReader(`{"current_status":"不应写入"}`),
	)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	server.router.ServeHTTP(rec, req)
	if rec.Code != http.StatusConflict {
		t.Fatalf("status=%d body=%s, want 409", rec.Code, rec.Body.String())
	}
}

func TestChapterListOmitsContentWhileDetailIncludesItPostgres(t *testing.T) {
	client, ctx := openCodexTestClient(t)
	novelRow := createCodexTestNovel(t, ctx, client, 1, 2)
	chapterRow, err := client.Chapter.Query().
		Where(chapter.HasNovelWith(novel.ID(novelRow.ID)), chapter.OrderEQ(1)).
		Only(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := client.Chapter.UpdateOneID(chapterRow.ID).SetContent("第一章完整正文内容").Exec(ctx); err != nil {
		t.Fatal(err)
	}
	server := newServer(&generationTestEngine{}, client)

	// 列表接口不返回正文。
	listRec := httptest.NewRecorder()
	server.router.ServeHTTP(listRec, httptest.NewRequest(
		http.MethodGet,
		fmt.Sprintf("/api/v1/novels/%d/chapters", novelRow.ID),
		nil,
	))
	if listRec.Code != http.StatusOK {
		t.Fatalf("list status=%d body=%s", listRec.Code, listRec.Body.String())
	}
	if strings.Contains(listRec.Body.String(), "第一章完整正文内容") {
		t.Fatalf("chapter list leaked content: %s", listRec.Body.String())
	}
	// 小说详情接口的 chapters 同样不带正文。
	novelRec := httptest.NewRecorder()
	server.router.ServeHTTP(novelRec, httptest.NewRequest(
		http.MethodGet,
		fmt.Sprintf("/api/v1/novels/%d", novelRow.ID),
		nil,
	))
	if novelRec.Code != http.StatusOK {
		t.Fatalf("novel status=%d body=%s", novelRec.Code, novelRec.Body.String())
	}
	if strings.Contains(novelRec.Body.String(), "第一章完整正文内容") {
		t.Fatalf("novel detail leaked chapter content: %s", novelRec.Body.String())
	}
	// 单章详情接口返回正文。
	chapterRec := httptest.NewRecorder()
	server.router.ServeHTTP(chapterRec, httptest.NewRequest(
		http.MethodGet,
		fmt.Sprintf("/api/v1/chapters/%d", chapterRow.ID),
		nil,
	))
	if chapterRec.Code != http.StatusOK {
		t.Fatalf("chapter status=%d body=%s", chapterRec.Code, chapterRec.Body.String())
	}
	if !strings.Contains(chapterRec.Body.String(), "第一章完整正文内容") {
		t.Fatalf("chapter detail missing content: %s", chapterRec.Body.String())
	}
}

func TestExportNovelReturnsOrderedChaptersPostgres(t *testing.T) {
	client, ctx := openCodexTestClient(t)
	novelRow := createCodexTestNovel(t, ctx, client, 1, 2)
	if err := client.Novel.UpdateOneID(novelRow.ID).SetTitle("导出的书").Exec(ctx); err != nil {
		t.Fatal(err)
	}
	if err := client.Chapter.Update().
		Where(chapter.HasNovelWith(novel.ID(novelRow.ID)), chapter.OrderEQ(1)).
		SetTitle("第一章 起").SetContent("甲章节正文").Exec(ctx); err != nil {
		t.Fatal(err)
	}
	if err := client.Chapter.Update().
		Where(chapter.HasNovelWith(novel.ID(novelRow.ID)), chapter.OrderEQ(2)).
		SetTitle("第二章 承").SetContent("乙章节正文").Exec(ctx); err != nil {
		t.Fatal(err)
	}
	server := newServer(&generationTestEngine{}, client)

	rec := httptest.NewRecorder()
	server.router.ServeHTTP(rec, httptest.NewRequest(
		http.MethodGet,
		fmt.Sprintf("/api/v1/novels/%d/export?format=md", novelRow.ID),
		nil,
	))
	if rec.Code != http.StatusOK {
		t.Fatalf("export status=%d body=%s", rec.Code, rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/markdown") {
		t.Fatalf("Content-Type = %q", ct)
	}
	if cd := rec.Header().Get("Content-Disposition"); !strings.Contains(cd, "attachment") || !strings.Contains(cd, ".md") {
		t.Fatalf("Content-Disposition = %q", cd)
	}
	body := rec.Body.String()
	firstIdx := strings.Index(body, "甲章节正文")
	secondIdx := strings.Index(body, "乙章节正文")
	if firstIdx < 0 || secondIdx < 0 || firstIdx > secondIdx {
		t.Fatalf("export order wrong: %q", body)
	}

	// 不支持的格式应 400。
	badRec := httptest.NewRecorder()
	server.router.ServeHTTP(badRec, httptest.NewRequest(
		http.MethodGet,
		fmt.Sprintf("/api/v1/novels/%d/export?format=pdf", novelRow.ID),
		nil,
	))
	if badRec.Code != http.StatusBadRequest {
		t.Fatalf("bad format status=%d", badRec.Code)
	}
}
