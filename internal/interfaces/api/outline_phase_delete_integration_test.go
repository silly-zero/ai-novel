package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/ai-novel/studio/ent/novel"
	"github.com/ai-novel/studio/ent/outlinephase"
)

func TestDeleteOutlinePhaseSyncsNovelOutlinePostgres(t *testing.T) {
	client, ctx := openOutlineSyncTestClient(t)
	novelRow, err := client.Novel.Create().
		SetTitle(fmt.Sprintf("outline-delete-%d", time.Now().UnixNano())).
		SetOutline("阶段1｜开局\n阶段目标：目标一\n事件链：\n1. 事件一\n2. 事件二\n因果牵引：牵引一\n阶段终点：终点一").
		Save(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cleanupCtx := context.Background()
		_, _ = client.OutlinePhase.Delete().Where(outlinephase.HasNovelWith(novel.ID(novelRow.ID))).Exec(cleanupCtx)
		_ = client.Novel.DeleteOneID(novelRow.ID).Exec(cleanupCtx)
	})
	if _, err := ensureOutlinePhases(ctx, client, novelRow); err != nil {
		t.Fatal(err)
	}
	server := newServer(&generationTestEngine{}, client)
	// 追加一个阶段再删除它，验证 novel.outline 回写。
	createReq := httptest.NewRequest(
		http.MethodPost,
		fmt.Sprintf("/api/v1/novels/%d/outline/phases", novelRow.ID),
		strings.NewReader(`{"phase_key":"replan-phase-2","ordinal":2,"title":"新阶段","goal":"目标二","events":["事件甲","事件乙"],"causal_hook":"牵引二","end_state":"终点二"}`),
	)
	createReq.Header.Set("Content-Type", "application/json")
	createRec := httptest.NewRecorder()
	server.router.ServeHTTP(createRec, createReq)
	if createRec.Code != http.StatusOK {
		t.Fatalf("create status=%d body=%s", createRec.Code, createRec.Body.String())
	}

	delReq := httptest.NewRequest(
		http.MethodDelete,
		fmt.Sprintf("/api/v1/novels/%d/outline/phases/replan-phase-2", novelRow.ID),
		nil,
	)
	delRec := httptest.NewRecorder()
	server.router.ServeHTTP(delRec, delReq)
	if delRec.Code != http.StatusOK {
		t.Fatalf("delete status=%d body=%s", delRec.Code, delRec.Body.String())
	}
	var response struct {
		Outline string `json:"outline"`
	}
	if err := json.Unmarshal(delRec.Body.Bytes(), &response); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(response.Outline, "新阶段") || !strings.Contains(response.Outline, "阶段1｜开局") {
		t.Fatalf("response outline = %q", response.Outline)
	}
	updated, err := client.Novel.Get(ctx, novelRow.ID)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(updated.Outline, "新阶段") || !strings.Contains(updated.Outline, "阶段1｜开局") {
		t.Fatalf("novel.outline not synced after delete: %q", updated.Outline)
	}
	// 再次删除应 404。
	againRec := httptest.NewRecorder()
	server.router.ServeHTTP(againRec, httptest.NewRequest(
		http.MethodDelete,
		fmt.Sprintf("/api/v1/novels/%d/outline/phases/replan-phase-2", novelRow.ID),
		nil,
	))
	if againRec.Code != http.StatusNotFound {
		t.Fatalf("second delete status=%d", againRec.Code)
	}
}

func TestDeleteFrozenOutlinePhaseRejectedPostgres(t *testing.T) {
	client, ctx := openOutlineSyncTestClient(t)
	novelRow, err := client.Novel.Create().
		SetTitle(fmt.Sprintf("outline-delete-frozen-%d", time.Now().UnixNano())).
		SetOutline("阶段1｜开局\n阶段目标：目标一\n事件链：\n1. 事件一\n2. 事件二\n因果牵引：牵引一\n阶段终点：终点一").
		Save(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cleanupCtx := context.Background()
		_, _ = client.OutlinePhase.Delete().Where(outlinephase.HasNovelWith(novel.ID(novelRow.ID))).Exec(cleanupCtx)
		_ = client.Novel.DeleteOneID(novelRow.ID).Exec(cleanupCtx)
	})
	phases, err := ensureOutlinePhases(ctx, client, novelRow)
	if err != nil || len(phases) != 1 {
		t.Fatalf("ensureOutlinePhases phases=%d err=%v", len(phases), err)
	}
	if err := client.OutlinePhase.UpdateOneID(phases[0].ID).SetStatus("frozen").Exec(ctx); err != nil {
		t.Fatal(err)
	}
	server := newServer(&generationTestEngine{}, client)
	rec := httptest.NewRecorder()
	server.router.ServeHTTP(rec, httptest.NewRequest(
		http.MethodDelete,
		fmt.Sprintf("/api/v1/novels/%d/outline/phases/%s", novelRow.ID, phases[0].PhaseKey),
		nil,
	))
	if rec.Code != http.StatusConflict {
		t.Fatalf("frozen delete status=%d body=%s, want 409", rec.Code, rec.Body.String())
	}
}

func TestDeleteOutlinePhaseRejectedWhileGeneratingPostgres(t *testing.T) {
	client, ctx := openOutlineSyncTestClient(t)
	novelRow, err := client.Novel.Create().
		SetTitle(fmt.Sprintf("outline-delete-busy-%d", time.Now().UnixNano())).
		SetOutline("阶段1｜开局\n阶段目标：目标一\n事件链：\n1. 事件一\n2. 事件二\n因果牵引：牵引一\n阶段终点：终点一").
		Save(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cleanupCtx := context.Background()
		_, _ = client.OutlinePhase.Delete().Where(outlinephase.HasNovelWith(novel.ID(novelRow.ID))).Exec(cleanupCtx)
		_ = client.Novel.DeleteOneID(novelRow.ID).Exec(cleanupCtx)
	})
	phases, err := ensureOutlinePhases(ctx, client, novelRow)
	if err != nil || len(phases) != 1 {
		t.Fatalf("ensureOutlinePhases phases=%d err=%v", len(phases), err)
	}
	server := newServer(&generationTestEngine{}, client)
	if !server.generationGuard.acquireMutation(novelRow.ID) {
		t.Fatal("failed to acquire mutation guard")
	}
	defer server.generationGuard.releaseMutation(novelRow.ID)
	rec := httptest.NewRecorder()
	server.router.ServeHTTP(rec, httptest.NewRequest(
		http.MethodDelete,
		fmt.Sprintf("/api/v1/novels/%d/outline/phases/%s", novelRow.ID, phases[0].PhaseKey),
		nil,
	))
	if rec.Code != http.StatusConflict {
		t.Fatalf("busy delete status=%d body=%s, want 409", rec.Code, rec.Body.String())
	}
}
