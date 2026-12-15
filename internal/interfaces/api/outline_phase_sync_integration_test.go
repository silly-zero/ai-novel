package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/ai-novel/studio/ent"
	"github.com/ai-novel/studio/ent/novel"
	"github.com/ai-novel/studio/ent/outlinephase"
	_ "github.com/lib/pq"
)

func openOutlineSyncTestClient(t *testing.T) (*ent.Client, context.Context) {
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

func TestPatchOutlinePhaseSyncsNovelOutlinePostgres(t *testing.T) {
	client, ctx := openOutlineSyncTestClient(t)
	novelRow, err := client.Novel.Create().
		SetTitle(fmt.Sprintf("outline-sync-%d", time.Now().UnixNano())).
		SetOutline("阶段1｜开局\n阶段目标：旧目标\n事件链：\n1. 旧事件一\n2. 旧事件二\n因果牵引：旧牵引\n阶段终点：旧终点").
		Save(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cleanupCtx := context.Background()
		_, _ = client.OutlinePhase.Delete().Where(outlinephase.HasNovelWith(novel.ID(novelRow.ID))).Exec(cleanupCtx)
		_ = client.Novel.DeleteOneID(novelRow.ID).Exec(cleanupCtx)
	})
	// 触发阶段从 legacy outline 导入。
	phases, err := ensureOutlinePhases(ctx, client, novelRow)
	if err != nil || len(phases) != 1 {
		t.Fatalf("ensureOutlinePhases phases=%d err=%v", len(phases), err)
	}
	server := newServer(&generationTestEngine{}, client)
	body := `{"base_version":1,"goal":"新目标","events":["新事件一","新事件二"],"causal_hook":"新牵引","end_state":"新终点"}`
	request := httptest.NewRequest(
		http.MethodPatch,
		fmt.Sprintf("/api/v1/novels/%d/outline/phases/%s", novelRow.ID, phases[0].PhaseKey),
		strings.NewReader(body),
	)
	request.Header.Set("Content-Type", "application/json")
	recorder := httptest.NewRecorder()

	server.router.ServeHTTP(recorder, request)
	if recorder.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", recorder.Code, recorder.Body.String())
	}
	var response struct {
		Item    outlinePhaseView `json:"item"`
		Outline string           `json:"outline"`
	}
	if err := json.Unmarshal(recorder.Body.Bytes(), &response); err != nil {
		t.Fatal(err)
	}
	if response.Item.Goal != "新目标" || response.Item.CausalHook != "新牵引" {
		t.Fatalf("item = %#v", response.Item)
	}
	if !strings.Contains(response.Outline, "阶段目标：新目标") || !strings.Contains(response.Outline, "1. 新事件一") {
		t.Fatalf("response outline = %q", response.Outline)
	}

	updated, err := client.Novel.Get(ctx, novelRow.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(updated.Outline, "阶段目标：新目标") ||
		!strings.Contains(updated.Outline, "因果牵引：新牵引") ||
		strings.Contains(updated.Outline, "旧目标") {
		t.Fatalf("novel.outline not synced from phases: %q", updated.Outline)
	}
}

func TestCreateOutlinePhaseSyncsNovelOutlinePostgres(t *testing.T) {
	client, ctx := openOutlineSyncTestClient(t)
	novelRow, err := client.Novel.Create().
		SetTitle(fmt.Sprintf("outline-create-sync-%d", time.Now().UnixNano())).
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
	body := `{"phase_key":"replan-phase-2","ordinal":2,"title":"新阶段","goal":"目标二","events":["事件甲","事件乙"],"causal_hook":"牵引二","end_state":"终点二"}`
	request := httptest.NewRequest(
		http.MethodPost,
		fmt.Sprintf("/api/v1/novels/%d/outline/phases", novelRow.ID),
		strings.NewReader(body),
	)
	request.Header.Set("Content-Type", "application/json")
	recorder := httptest.NewRecorder()

	server.router.ServeHTTP(recorder, request)
	if recorder.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", recorder.Code, recorder.Body.String())
	}
	updated, err := client.Novel.Get(ctx, novelRow.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(updated.Outline, "阶段2｜新阶段") || !strings.Contains(updated.Outline, "阶段目标：目标二") {
		t.Fatalf("novel.outline missing created phase: %q", updated.Outline)
	}
	if !strings.Contains(updated.Outline, "阶段1｜开局") {
		t.Fatalf("novel.outline lost existing phase: %q", updated.Outline)
	}
}

func TestPatchOutlinePhaseRejectedWhileGeneratingPostgres(t *testing.T) {
	client, ctx := openOutlineSyncTestClient(t)
	novelRow, err := client.Novel.Create().
		SetTitle(fmt.Sprintf("outline-sync-busy-%d", time.Now().UnixNano())).
		SetOutline("阶段1｜开局\n阶段目标：旧目标\n事件链：\n1. 旧事件一\n2. 旧事件二\n因果牵引：旧牵引\n阶段终点：旧终点").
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
	// 模拟该小说正在生成：占用生成互斥。
	if !server.generationGuard.acquireMutation(novelRow.ID) {
		t.Fatal("failed to acquire mutation guard")
	}
	defer server.generationGuard.releaseMutation(novelRow.ID)

	body := `{"base_version":1,"goal":"新目标"}`
	request := httptest.NewRequest(
		http.MethodPatch,
		fmt.Sprintf("/api/v1/novels/%d/outline/phases/%s", novelRow.ID, phases[0].PhaseKey),
		strings.NewReader(body),
	)
	request.Header.Set("Content-Type", "application/json")
	recorder := httptest.NewRecorder()

	server.router.ServeHTTP(recorder, request)
	if recorder.Code != http.StatusConflict {
		t.Fatalf("status=%d body=%s, want 409 while generating", recorder.Code, recorder.Body.String())
	}
}
