package api

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/ai-novel/studio/internal/domain/agents"
)

func TestHandleReviseChapterStreamsTokensAndTerminalText(t *testing.T) {
	client, ctx := openCodexTestClient(t)
	createCodexTestNovel(t, ctx, client, 1)
	chapterRow, err := client.Chapter.Query().First(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var captured agents.RevisionRequest
	engine := &generationTestEngine{
		revise: func(_ context.Context, req agents.RevisionRequest, onChunk func(string) error) error {
			captured = req
			for _, token := range []string{"改写", "后的", "文本"} {
				if err := onChunk(token); err != nil {
					return err
				}
			}
			return nil
		},
	}
	server := newServer(engine, client)

	body := `{"context_before":"前文内容","selection":"选中片段","context_after":"后文内容","instruction":"更紧凑"}`
	req := httptest.NewRequest(http.MethodPost, "/api/v1/chapters/"+strconv.Itoa(chapterRow.ID)+"/revise", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "text/event-stream")
	rec := httptest.NewRecorder()
	server.router.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	response := rec.Body.String()
	if count := strings.Count(response, "event: token"); count != 3 {
		t.Fatalf("token events = %d, want 3; body=%s", count, response)
	}
	if !strings.Contains(response, "event: terminal") || !strings.Contains(response, `"text":"改写后的文本"`) {
		t.Fatalf("terminal missing text: %s", response)
	}
	if !strings.Contains(response, `"status":"success"`) {
		t.Fatalf("terminal status wrong: %s", response)
	}
	if captured.ContextBefore != "前文内容" || captured.Selection != "选中片段" || captured.ContextAfter != "后文内容" || captured.Instruction != "更紧凑" {
		t.Fatalf("captured request = %#v", captured)
	}
}

func TestHandleReviseChapterRejectsEmptySelectionAndInstruction(t *testing.T) {
	client, ctx := openCodexTestClient(t)
	createCodexTestNovel(t, ctx, client, 1)
	chapterRow, err := client.Chapter.Query().First(ctx)
	if err != nil {
		t.Fatal(err)
	}
	server := newServer(&generationTestEngine{}, client)
	req := httptest.NewRequest(http.MethodPost, "/api/v1/chapters/"+strconv.Itoa(chapterRow.ID)+"/revise", strings.NewReader(`{"context_before":"前文"}`))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	server.router.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
}

func TestHandleReviseChapterReturnsErrorTerminalOnEngineFailure(t *testing.T) {
	client, ctx := openCodexTestClient(t)
	createCodexTestNovel(t, ctx, client, 1)
	chapterRow, err := client.Chapter.Query().First(ctx)
	if err != nil {
		t.Fatal(err)
	}
	engine := &generationTestEngine{
		revise: func(context.Context, agents.RevisionRequest, func(string) error) error {
			return errors.New("provider down")
		},
	}
	server := newServer(engine, client)
	req := httptest.NewRequest(http.MethodPost, "/api/v1/chapters/"+strconv.Itoa(chapterRow.ID)+"/revise", strings.NewReader(`{"selection":"片段","instruction":"润色"}`))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	server.router.ServeHTTP(rec, req)
	response := rec.Body.String()
	if !strings.Contains(response, `"status":"error"`) || !strings.Contains(response, "改写失败") {
		t.Fatalf("expected error terminal: %s", response)
	}
}
