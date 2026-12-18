package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/ai-novel/studio/ent/characterstateversion"
	"github.com/ai-novel/studio/ent/relationship"
	"github.com/ai-novel/studio/ent/worldstateversion"
	databaseinfra "github.com/ai-novel/studio/internal/infrastructure/database"
)

func postJSON(t *testing.T, server *Server, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	server.router.ServeHTTP(rec, req)
	return rec
}

func TestCodexCreateCharacterWritesManualStateVersionPostgres(t *testing.T) {
	client, ctx := openCodexTestClient(t)
	novelRow := createCodexTestNovel(t, ctx, client, 1, 2)
	server := newServer(&generationTestEngine{}, client)

	rec := postJSON(t, server,
		fmt.Sprintf("/api/v1/novels/%d/characters", novelRow.ID),
		`{"name":"周敏","gender":"女","age":30,"personality":"说话语速快","current_status":"在药庐帮忙"}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create status=%d body=%s", rec.Code, rec.Body.String())
	}
	var created struct {
		Item codexCharacterView `json:"item"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}
	if created.Item.Name != "周敏" || created.Item.Personality != "说话语速快" || created.Item.CurrentStatus != "在药庐帮忙" {
		t.Fatalf("created = %#v", created.Item)
	}
	// 状态版本落在最新章节（第2章），下一章投影可读到。
	versions, err := client.CharacterStateVersion.Query().
		Where(characterstateversion.CharacterID(atoi(t, created.Item.ID))).
		All(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(versions) != 1 || versions[0].ChapterIndex != 2 || versions[0].CurrentStatus != "在药庐帮忙" || versions[0].GenerationID != codexManualEditGenerationID {
		t.Fatalf("state versions = %#v", versions)
	}
	repo := databaseinfra.NewCharacterRepository(client)
	projected, err := repo.ListCharactersBeforeChapter(ctx, strconv.Itoa(novelRow.ID), 3)
	if err != nil {
		t.Fatal(err)
	}
	if len(projected) != 1 || projected[0].CurrentStatus != "在药庐帮忙" {
		t.Fatalf("projected = %#v", projected)
	}

	// 重名应 409。
	dup := postJSON(t, server,
		fmt.Sprintf("/api/v1/novels/%d/characters", novelRow.ID),
		`{"name":"周敏"}`)
	if dup.Code != http.StatusConflict {
		t.Fatalf("duplicate status=%d body=%s", dup.Code, dup.Body.String())
	}
}

func TestCodexCreateCharacterWithoutChaptersKeepsMainTablePostgres(t *testing.T) {
	client, ctx := openCodexTestClient(t)
	novelRow := createCodexTestNovel(t, ctx, client)
	server := newServer(&generationTestEngine{}, client)

	rec := postJSON(t, server,
		fmt.Sprintf("/api/v1/novels/%d/characters", novelRow.ID),
		`{"name":"林云","current_status":"刚入门"}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create status=%d body=%s", rec.Code, rec.Body.String())
	}
	var created struct {
		Item codexCharacterView `json:"item"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}
	if created.Item.CurrentStatus != "刚入门" {
		t.Fatalf("created = %#v", created.Item)
	}
}

func TestCodexCreateWorldSettingWritesManualStateVersionPostgres(t *testing.T) {
	client, ctx := openCodexTestClient(t)
	novelRow := createCodexTestNovel(t, ctx, client, 1)
	server := newServer(&generationTestEngine{}, client)

	rec := postJSON(t, server,
		fmt.Sprintf("/api/v1/novels/%d/world-settings", novelRow.ID),
		`{"name":"青阳镇","category":"地理","description":"群山脚下的镇子","current_state":"已被封锁"}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create status=%d body=%s", rec.Code, rec.Body.String())
	}
	var created struct {
		Item codexWorldView `json:"item"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}
	if created.Item.Name != "青阳镇" || created.Item.Category != "地理" || created.Item.CurrentState != "已被封锁" {
		t.Fatalf("created = %#v", created.Item)
	}
	versions, err := client.WorldStateVersion.Query().
		Where(worldstateversion.WorldSettingID(atoi(t, created.Item.ID))).
		All(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(versions) != 1 || versions[0].ChapterIndex != 1 || versions[0].CurrentState != "已被封锁" {
		t.Fatalf("world versions = %#v", versions)
	}
	repo := databaseinfra.NewWorldRepository(client)
	projected, err := repo.ListWorldSettingsBeforeChapter(ctx, strconv.Itoa(novelRow.ID), 2)
	if err != nil {
		t.Fatal(err)
	}
	if len(projected) != 1 || projected[0].CurrentState != "已被封锁" {
		t.Fatalf("projected = %#v", projected)
	}
}

func TestCodexCreateRelationshipWritesVersionAndCachePostgres(t *testing.T) {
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
	server := newServer(&generationTestEngine{}, client)

	rec := postJSON(t, server,
		fmt.Sprintf("/api/v1/novels/%d/relationships", novelRow.ID),
		fmt.Sprintf(`{"source_character_id":%d,"target_character_id":%d,"relation_type":"盟友","description":"共同守山"}`, source.ID, target.ID))
	if rec.Code != http.StatusCreated {
		t.Fatalf("create status=%d body=%s", rec.Code, rec.Body.String())
	}
	var created struct {
		Item codexRelationshipView `json:"item"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}
	if created.Item.SourceName != "林云" || created.Item.TargetName != "苏青" || created.Item.RelationType != "盟友" || created.Item.Description != "共同守山" {
		t.Fatalf("created = %#v", created.Item)
	}
	cached, err := client.Relationship.Query().Where(relationship.NovelID(novelKey)).All(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(cached) != 1 || !cached[0].StateVersioned || cached[0].Description != "共同守山" {
		t.Fatalf("cached = %#v", cached)
	}
	repo := databaseinfra.NewCharacterRepository(client)
	projected, err := repo.ListRelationshipsBeforeChapter(ctx, novelKey, 2)
	if err != nil {
		t.Fatal(err)
	}
	if len(projected) != 1 || projected[0].Description != "共同守山" {
		t.Fatalf("projected = %#v", projected)
	}

	// 同一关系再次创建应 409。
	dup := postJSON(t, server,
		fmt.Sprintf("/api/v1/novels/%d/relationships", novelRow.ID),
		fmt.Sprintf(`{"source_character_id":%d,"target_character_id":%d,"relation_type":"盟友"}`, source.ID, target.ID))
	if dup.Code != http.StatusConflict {
		t.Fatalf("duplicate status=%d body=%s", dup.Code, dup.Body.String())
	}
	// 不存在的角色应 404。
	missing := postJSON(t, server,
		fmt.Sprintf("/api/v1/novels/%d/relationships", novelRow.ID),
		fmt.Sprintf(`{"source_character_id":%d,"target_character_id":999999,"relation_type":"盟友"}`, source.ID))
	if missing.Code != http.StatusNotFound {
		t.Fatalf("missing character status=%d body=%s", missing.Code, missing.Body.String())
	}
}

func atoi(t *testing.T, value string) int {
	t.Helper()
	parsed, err := strconv.Atoi(value)
	if err != nil {
		t.Fatalf("atoi(%q): %v", value, err)
	}
	return parsed
}
