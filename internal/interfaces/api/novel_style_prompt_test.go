package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/ai-novel/studio/internal/domain/agents"
)

func TestMergeNovelStylePrompt(t *testing.T) {
	if got := mergeNovelStylePrompt("", "备注"); got != "备注" {
		t.Fatalf("empty style = %q", got)
	}
	if got := mergeNovelStylePrompt("冷峻克制", ""); got != "【全书文风设定】冷峻克制" {
		t.Fatalf("style only = %q", got)
	}
	if got := mergeNovelStylePrompt("冷峻克制", "本章加快节奏"); got != "【全书文风设定】冷峻克制\n本章加快节奏" {
		t.Fatalf("both = %q", got)
	}
	if got := mergeNovelStylePrompt("  ", "  "); got != "" {
		t.Fatalf("blank = %q", got)
	}
}

func TestNovelStylePromptUpdateAndGenerateMergesIntoEditorNotesPostgres(t *testing.T) {
	client, ctx := openOutlineSyncTestClient(t)
	novelRow, err := client.Novel.Create().
		SetTitle(fmt.Sprintf("style-%d", 0)).
		SetIdea("一个少年踏入修仙界").
		SetOutline("第1章：少年入门").
		Save(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cleanupCtx := context.Background()
		_ = client.Novel.DeleteOneID(novelRow.ID).Exec(cleanupCtx)
	})
	server := newServer(&generationTestEngine{}, client)

	// 通过 PUT 更新 style_prompt。
	putReq := httptest.NewRequest(
		http.MethodPut,
		fmt.Sprintf("/api/v1/novels/%d", novelRow.ID),
		strings.NewReader(`{"style_prompt":"第三人称，冷峻克制，少心理描写"}`),
	)
	putReq.Header.Set("Content-Type", "application/json")
	putRec := httptest.NewRecorder()
	server.router.ServeHTTP(putRec, putReq)
	if putRec.Code != http.StatusOK {
		t.Fatalf("put status=%d body=%s", putRec.Code, putRec.Body.String())
	}
	var putResp struct {
		Item NovelDetail `json:"item"`
	}
	if err := json.Unmarshal(putRec.Body.Bytes(), &putResp); err != nil {
		t.Fatal(err)
	}
	if putResp.Item.StylePrompt != "第三人称，冷峻克制，少心理描写" {
		t.Fatalf("style prompt = %q", putResp.Item.StylePrompt)
	}

	// 生成时风格设定应拼进 EditorNotes（在用户备注之前）。
	var captured *agents.GenerationState
	engine := &generationTestEngine{
		prepare: func(_ context.Context, state *agents.GenerationState) (*agents.GenerationState, error) {
			captured = state
			state.IsApproved = true
			return state, nil
		},
		run: func(_ context.Context, state *agents.GenerationState) (*agents.GenerationState, error) {
			state.Draft = validGeneratedContent()
			state.IsApproved = true
			return state, nil
		},
	}
	server = newServer(engine, client)
	genReq := httptest.NewRequest(
		http.MethodPost,
		"/api/v1/novel/generate",
		strings.NewReader(fmt.Sprintf(`{"novel_id":%d,"chapter_index":1,"persist":false,"editor_notes":"本章加快节奏"}`, novelRow.ID)),
	)
	genReq.Header.Set("Content-Type", "application/json")
	genRec := httptest.NewRecorder()
	server.router.ServeHTTP(genRec, genReq)
	if captured == nil {
		t.Fatalf("prepare not called: %s", genRec.Body.String())
	}
	want := "【全书文风设定】第三人称，冷峻克制，少心理描写\n本章加快节奏"
	if captured.EditorNotes != want {
		t.Fatalf("editor notes = %q, want %q", captured.EditorNotes, want)
	}
}
