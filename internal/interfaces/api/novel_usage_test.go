package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/ai-novel/studio/internal/domain/agents"
	modeldomain "github.com/ai-novel/studio/internal/domain/model"
)

func TestGenerateAccumulatesNovelTokenUsagePostgres(t *testing.T) {
	client, ctx := openOutlineSyncTestClient(t)
	novelRow, err := client.Novel.Create().
		SetTitle("usage-test").
		SetIdea("少年修仙").
		SetOutline("第1章：少年入门").
		Save(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cleanupCtx := context.Background()
		_ = client.Novel.DeleteOneID(novelRow.ID).Exec(cleanupCtx)
	})

	engine := &generationTestEngine{
		prepare: func(ctx context.Context, state *agents.GenerationState) (*agents.GenerationState, error) {
			modeldomain.ReportUsage(ctx, modeldomain.TokenUsage{PromptTokens: 100, CompletionTokens: 50, TotalTokens: 150})
			state.IsApproved = true
			return state, nil
		},
		run: func(ctx context.Context, state *agents.GenerationState) (*agents.GenerationState, error) {
			state.Draft = validGeneratedContent()
			state.IsApproved = true
			return state, nil
		},
	}
	server := newServer(engine, client)
	for i := 0; i < 2; i++ {
		req := httptest.NewRequest(
			http.MethodPost,
			"/api/v1/novel/generate",
			strings.NewReader(`{"novel_id":`+strconv.Itoa(novelRow.ID)+`,"chapter_index":1,"persist":false}`),
		)
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		server.router.ServeHTTP(rec, req)
		if !strings.Contains(rec.Body.String(), `"status":"success"`) {
			t.Fatalf("generate %d failed: %s", i, rec.Body.String())
		}
	}
	updated, err := client.Novel.Get(ctx, novelRow.ID)
	if err != nil {
		t.Fatal(err)
	}
	// 每次生成上报 prompt=100, completion=50, total=150，两次应累加为 200/100/300。
	if updated.TotalPromptTokens != 200 || updated.TotalCompletionTokens != 100 || updated.TotalTokens != 300 {
		t.Fatalf("novel usage = prompt %d completion %d total %d, want 200/100/300",
			updated.TotalPromptTokens, updated.TotalCompletionTokens, updated.TotalTokens)
	}

	// GET novel 返回累计用量。
	getRec := httptest.NewRecorder()
	server.router.ServeHTTP(getRec, httptest.NewRequest(http.MethodGet, "/api/v1/novels/"+strconv.Itoa(novelRow.ID), nil))
	if getRec.Code != http.StatusOK {
		t.Fatalf("get novel status=%d body=%s", getRec.Code, getRec.Body.String())
	}
	var detail struct {
		Item NovelDetail `json:"item"`
	}
	if err := json.Unmarshal(getRec.Body.Bytes(), &detail); err != nil {
		t.Fatal(err)
	}
	if detail.Item.TotalTokens != 300 || detail.Item.TotalPromptTokens != 200 || detail.Item.TotalCompletionTokens != 100 {
		t.Fatalf("detail usage = %#v", detail.Item)
	}
}
