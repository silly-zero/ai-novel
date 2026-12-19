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

	"github.com/ai-novel/studio/ent"
	"github.com/ai-novel/studio/ent/novel"
	"github.com/ai-novel/studio/ent/outlinephase"
)

func createReorderTestNovel(t *testing.T, ctx context.Context, client *ent.Client) (*ent.Novel, func()) {
	t.Helper()
	novelRow, err := client.Novel.Create().
		SetTitle(fmt.Sprintf("outline-reorder-%d", time.Now().UnixNano())).
		SetOutline("阶段1｜开局\n阶段目标：目标一\n事件链：\n1. 事件一\n2. 事件二\n因果牵引：牵引一\n阶段终点：终点一\n\n阶段2｜发展\n阶段目标：目标二\n事件链：\n1. 事件三\n2. 事件四\n因果牵引：牵引二\n阶段终点：终点二").
		Save(ctx)
	if err != nil {
		t.Fatal(err)
	}
	cleanup := func() {
		cleanupCtx := context.Background()
		_, _ = client.OutlinePhase.Delete().Where(outlinephase.HasNovelWith(novel.ID(novelRow.ID))).Exec(cleanupCtx)
		_ = client.Novel.DeleteOneID(novelRow.ID).Exec(cleanupCtx)
	}
	return novelRow, cleanup
}

func TestReorderOutlinePhaseSwapsOrdinalsAndSyncsOutlinePostgres(t *testing.T) {
	client, ctx := openOutlineSyncTestClient(t)
	novelRow, cleanup := createReorderTestNovel(t, ctx, client)
	t.Cleanup(cleanup)
	phases, err := ensureOutlinePhases(ctx, client, novelRow)
	if err != nil || len(phases) != 2 {
		t.Fatalf("ensureOutlinePhases phases=%d err=%v", len(phases), err)
	}
	server := newServer(&generationTestEngine{}, client)

	// 把第 2 阶段上移。
	req := httptest.NewRequest(
		http.MethodPost,
		fmt.Sprintf("/api/v1/novels/%d/outline/phases/%s/reorder", novelRow.ID, phases[1].PhaseKey),
		strings.NewReader(`{"direction":"up"}`),
	)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	server.router.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("reorder status=%d body=%s", rec.Code, rec.Body.String())
	}
	var response struct {
		Phases  []outlinePhaseView `json:"phases"`
		Outline string             `json:"outline"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &response); err != nil {
		t.Fatal(err)
	}
	if len(response.Phases) != 2 || response.Phases[0].Title != "发展" || response.Phases[1].Title != "开局" {
		t.Fatalf("phases after reorder = %#v", response.Phases)
	}
	if response.Phases[0].Ordinal != 1 || response.Phases[1].Ordinal != 2 {
		t.Fatalf("ordinals not contiguous: %#v", response.Phases)
	}
	if !strings.HasPrefix(response.Outline, "阶段1｜发展") || !strings.Contains(response.Outline, "阶段2｜开局") {
		t.Fatalf("outline not synced: %q", response.Outline)
	}
	updated, err := client.Novel.Get(ctx, novelRow.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(updated.Outline, "阶段1｜发展") {
		t.Fatalf("novel.outline not synced: %q", updated.Outline)
	}

	// 已到顶部再上移应 409。
	againReq := httptest.NewRequest(
		http.MethodPost,
		fmt.Sprintf("/api/v1/novels/%d/outline/phases/%s/reorder", novelRow.ID, phases[1].PhaseKey),
		strings.NewReader(`{"direction":"up"}`),
	)
	againReq.Header.Set("Content-Type", "application/json")
	againRec := httptest.NewRecorder()
	server.router.ServeHTTP(againRec, againReq)
	if againRec.Code != http.StatusConflict {
		t.Fatalf("edge reorder status=%d body=%s, want 409", againRec.Code, againRec.Body.String())
	}
}

func TestReorderOutlinePhaseRejectsFrozenAndBadDirectionPostgres(t *testing.T) {
	client, ctx := openOutlineSyncTestClient(t)
	novelRow, cleanup := createReorderTestNovel(t, ctx, client)
	t.Cleanup(cleanup)
	phases, err := ensureOutlinePhases(ctx, client, novelRow)
	if err != nil || len(phases) != 2 {
		t.Fatalf("ensureOutlinePhases phases=%d err=%v", len(phases), err)
	}
	server := newServer(&generationTestEngine{}, client)

	bad := httptest.NewRequest(
		http.MethodPost,
		fmt.Sprintf("/api/v1/novels/%d/outline/phases/%s/reorder", novelRow.ID, phases[1].PhaseKey),
		strings.NewReader(`{"direction":"left"}`),
	)
	bad.Header.Set("Content-Type", "application/json")
	badRec := httptest.NewRecorder()
	server.router.ServeHTTP(badRec, bad)
	if badRec.Code != http.StatusBadRequest {
		t.Fatalf("bad direction status=%d, want 400", badRec.Code)
	}

	if err := client.OutlinePhase.UpdateOneID(phases[0].ID).SetStatus("frozen").Exec(ctx); err != nil {
		t.Fatal(err)
	}
	frozen := httptest.NewRequest(
		http.MethodPost,
		fmt.Sprintf("/api/v1/novels/%d/outline/phases/%s/reorder", novelRow.ID, phases[1].PhaseKey),
		strings.NewReader(`{"direction":"up"}`),
	)
	frozen.Header.Set("Content-Type", "application/json")
	frozenRec := httptest.NewRecorder()
	server.router.ServeHTTP(frozenRec, frozen)
	if frozenRec.Code != http.StatusConflict {
		t.Fatalf("frozen reorder status=%d body=%s, want 409", frozenRec.Code, frozenRec.Body.String())
	}
}
