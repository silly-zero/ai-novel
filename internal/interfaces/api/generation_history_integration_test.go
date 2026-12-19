package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/ai-novel/studio/ent/generationrecord"
	"github.com/ai-novel/studio/internal/domain/agents"
	modeldomain "github.com/ai-novel/studio/internal/domain/model"
)

func TestGenerateRecordsGenerationHistoryPostgres(t *testing.T) {
	client, ctx := openOutlineSyncTestClient(t)
	novelRow, err := client.Novel.Create().
		SetTitle("history-test").
		SetIdea("少年修仙").
		SetOutline("第1章：少年入门").
		Save(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cleanupCtx := context.Background()
		_, _ = client.GenerationRecord.Delete().Where(generationrecord.NovelID(strconv.Itoa(novelRow.ID))).Exec(cleanupCtx)
		_ = client.Novel.DeleteOneID(novelRow.ID).Exec(cleanupCtx)
	})
	engine := &generationTestEngine{
		prepare: func(ctx context.Context, state *agents.GenerationState) (*agents.GenerationState, error) {
			modeldomain.ReportUsage(ctx, modeldomain.TokenUsage{PromptTokens: 10, CompletionTokens: 5, TotalTokens: 15})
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
	rows, err := client.GenerationRecord.Query().Where(generationrecord.NovelID(strconv.Itoa(novelRow.ID))).All(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 2 {
		t.Fatalf("history rows = %d, want 2", len(rows))
	}
	for _, row := range rows {
		if row.Status != "success" || row.Kind != "chapter" || row.TotalTokens != 15 || row.PromptTokens != 10 || row.CompletionTokens != 5 {
			t.Fatalf("history row = %#v", row)
		}
	}

	// 历史接口按新→旧返回。
	rec := httptest.NewRecorder()
	server.router.ServeHTTP(rec, httptest.NewRequest(
		http.MethodGet,
		"/api/v1/novels/"+strconv.Itoa(novelRow.ID)+"/generation-history?limit=1",
		nil,
	))
	if rec.Code != http.StatusOK {
		t.Fatalf("history status=%d body=%s", rec.Code, rec.Body.String())
	}
	var response struct {
		Items []generationHistoryView `json:"items"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &response); err != nil {
		t.Fatal(err)
	}
	if len(response.Items) != 1 || response.Items[0].Status != "success" || response.Items[0].TotalTokens != 15 {
		t.Fatalf("history response = %#v", response.Items)
	}
}

func TestGenerationHistoryRecordsErrorTerminalPostgres(t *testing.T) {
	client, ctx := openOutlineSyncTestClient(t)
	novelRow, err := client.Novel.Create().
		SetTitle("history-error-test").
		SetIdea("少年修仙").
		SetOutline("第1章：少年入门").
		Save(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cleanupCtx := context.Background()
		_, _ = client.GenerationRecord.Delete().Where(generationrecord.NovelID(strconv.Itoa(novelRow.ID))).Exec(cleanupCtx)
		_ = client.Novel.DeleteOneID(novelRow.ID).Exec(cleanupCtx)
	})
	engine := &generationTestEngine{
		prepare: func(ctx context.Context, state *agents.GenerationState) (*agents.GenerationState, error) {
			return state, nil
		},
		run: func(ctx context.Context, state *agents.GenerationState) (*agents.GenerationState, error) {
			return state, context.DeadlineExceeded
		},
	}
	server := newServer(engine, client)
	req := httptest.NewRequest(
		http.MethodPost,
		"/api/v1/novel/generate",
		strings.NewReader(`{"novel_id":`+strconv.Itoa(novelRow.ID)+`,"chapter_index":1,"persist":false}`),
	)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	server.router.ServeHTTP(rec, req)
	if !strings.Contains(rec.Body.String(), `"status":"error"`) {
		t.Fatalf("expected error terminal: %s", rec.Body.String())
	}
	rows, err := client.GenerationRecord.Query().Where(generationrecord.NovelID(strconv.Itoa(novelRow.ID))).All(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 || rows[0].Status != "error" || rows[0].ErrorCode == "" {
		t.Fatalf("history rows = %#v", rows)
	}
}
