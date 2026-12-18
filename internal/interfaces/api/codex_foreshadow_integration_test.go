package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/ai-novel/studio/ent/memoryentry"
)

func TestCodexPatchMemoryForeshadowStatusPostgres(t *testing.T) {
	client, ctx := openCodexTestClient(t)
	novelRow := createCodexTestNovel(t, ctx, client, 1)
	novelKey := strconv.Itoa(novelRow.ID)
	foreshadow, err := client.MemoryEntry.Create().
		SetNovelID(novelKey).
		SetContent("戒指上的符文").
		SetEmbedding([]float32{0.1}).
		SetMetadata(map[string]any{"type": "foreshadow", "chapter_index": float64(1), "chapter_status": "Draft", "chapter_id": "1"}).
		Save(ctx)
	if err != nil {
		t.Fatal(err)
	}
	other, err := client.MemoryEntry.Create().
		SetNovelID(novelKey).
		SetContent("普通事件").
		SetEmbedding([]float32{0.1}).
		SetMetadata(map[string]any{"type": "event", "chapter_index": float64(1)}).
		Save(ctx)
	if err != nil {
		t.Fatal(err)
	}
	server := newServer(&generationTestEngine{}, client)

	// GET codex 返回 foreshadow_status。
	getRec := httptest.NewRecorder()
	server.router.ServeHTTP(getRec, httptest.NewRequest(http.MethodGet, fmt.Sprintf("/api/v1/novels/%d/codex", novelRow.ID), nil))
	if getRec.Code != http.StatusOK {
		t.Fatalf("codex status=%d body=%s", getRec.Code, getRec.Body.String())
	}

	patch := func(id int, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPatch, fmt.Sprintf("/api/v1/novels/%d/memories/%d", novelRow.ID, id), strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		server.router.ServeHTTP(rec, req)
		return rec
	}
	rec := patch(foreshadow.ID, `{"foreshadow_status":"resolved"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("patch status=%d body=%s", rec.Code, rec.Body.String())
	}
	var patched struct {
		Item codexMemoryView `json:"item"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &patched); err != nil {
		t.Fatal(err)
	}
	if patched.Item.ForeshadowStatus != "resolved" || patched.Item.Type != "foreshadow" {
		t.Fatalf("patched = %#v", patched.Item)
	}
	row, err := client.MemoryEntry.Get(ctx, foreshadow.ID)
	if err != nil {
		t.Fatal(err)
	}
	if row.Metadata["foreshadow_status"] != "resolved" {
		t.Fatalf("metadata = %#v", row.Metadata)
	}

	// 非伏笔记忆不允许设置回收状态。
	if bad := patch(other.ID, `{"foreshadow_status":"resolved"}`); bad.Code != http.StatusBadRequest {
		t.Fatalf("non-foreshadow status=%d body=%s", bad.Code, bad.Body.String())
	}
	// 非法状态值应 400。
	if bad := patch(foreshadow.ID, `{"foreshadow_status":"done"}`); bad.Code != http.StatusBadRequest {
		t.Fatalf("invalid status=%d body=%s", bad.Code, bad.Body.String())
	}
	// 不存在的记忆应 404。
	if missing := patch(999999, `{"foreshadow_status":"open"}`); missing.Code != http.StatusNotFound {
		t.Fatalf("missing memory status=%d body=%s", missing.Code, missing.Body.String())
	}
	_ = memoryentry.ID
}
