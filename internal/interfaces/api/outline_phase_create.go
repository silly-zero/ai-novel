package api

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"time"

	"github.com/ai-novel/studio/ent"
	"github.com/ai-novel/studio/ent/novel"
	"github.com/ai-novel/studio/ent/outlinephase"
	"github.com/go-chi/chi/v5"
)

type createOutlinePhaseRequest struct {
	PhaseKey     string   `json:"phase_key"`
	Ordinal      int      `json:"ordinal"`
	Title        string   `json:"title"`
	Goal         string   `json:"goal"`
	Events       []string `json:"events"`
	CausalHook   string   `json:"causal_hook"`
	EndState     string   `json:"end_state"`
	ChapterStart *int     `json:"chapter_start,omitempty"`
	ChapterEnd   *int     `json:"chapter_end,omitempty"`
}

var createOutlinePhaseFields = []string{"phase_key", "ordinal", "title", "goal", "events", "causal_hook", "end_state", "chapter_start", "chapter_end"}

func (s *Server) HandleCreateOutlinePhase(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	if s.db == nil {
		http.Error(w, "database not configured", http.StatusInternalServerError)
		return
	}
	novelID, err := parseIntParam(chi.URLParam(r, "id"))
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	// 阶段保存会回写 novel.outline 并刷新 novel.updated_at，与生成共享同一小说互斥。
	if !s.generationGuard.acquireMutation(novelID) {
		http.Error(w, "该小说正在生成或修改，请稍后再保存阶段", http.StatusConflict)
		return
	}
	defer s.generationGuard.releaseMutation(novelID)
	var req createOutlinePhaseRequest
	if err := decodeStrictJSONObjectWithLimit(w, r, &req, createOutlinePhaseFields, 1<<20); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	req.PhaseKey = strings.TrimSpace(req.PhaseKey)
	req.Title = strings.TrimSpace(req.Title)
	req.Goal = strings.TrimSpace(req.Goal)
	req.CausalHook = strings.TrimSpace(req.CausalHook)
	req.EndState = strings.TrimSpace(req.EndState)
	if req.PhaseKey == "" || req.Ordinal <= 0 || req.Title == "" || req.Goal == "" || req.CausalHook == "" || req.EndState == "" {
		http.Error(w, "phase fields are invalid", http.StatusBadRequest)
		return
	}
	if len(req.Events) < 2 || len(req.Events) > 6 {
		http.Error(w, "phase events count is invalid", http.StatusBadRequest)
		return
	}
	for index := range req.Events {
		req.Events[index] = strings.TrimSpace(req.Events[index])
		if req.Events[index] == "" || len([]rune(req.Events[index])) > 300 {
			http.Error(w, "phase event is invalid", http.StatusBadRequest)
			return
		}
	}
	if len([]rune(req.Title)) > 80 || len([]rune(req.Goal)) > 300 || len([]rune(req.CausalHook)) > 300 || len([]rune(req.EndState)) > 300 {
		http.Error(w, "phase field is too long", http.StatusBadRequest)
		return
	}
	if (req.ChapterStart == nil) != (req.ChapterEnd == nil) || req.ChapterStart != nil && (*req.ChapterStart <= 0 || *req.ChapterEnd < *req.ChapterStart) {
		http.Error(w, "chapter range is invalid", http.StatusBadRequest)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	defer cancel()
	tx, err := s.db.Tx(ctx)
	if err != nil {
		http.Error(w, "failed to create outline phase", http.StatusInternalServerError)
		return
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
		}
	}()
	txClient := tx.Client()
	if err := lockGenerationNovel(ctx, txClient, novelID); err != nil {
		if ent.IsNotFound(err) {
			http.Error(w, "novel not found", http.StatusNotFound)
		} else {
			http.Error(w, "failed to lock novel", http.StatusInternalServerError)
		}
		return
	}
	if exists, err := txClient.OutlinePhase.Query().Where(outlinephase.HasNovelWith(novel.ID(novelID)), outlinephase.Or(outlinephase.PhaseKeyEQ(req.PhaseKey), outlinephase.OrdinalEQ(req.Ordinal))).Exist(ctx); err != nil {
		http.Error(w, "failed to inspect outline phases", http.StatusInternalServerError)
		return
	} else if exists {
		http.Error(w, "outline phase already exists", http.StatusConflict)
		return
	}
	row, err := txClient.OutlinePhase.Create().SetNovelID(novelID).SetPhaseKey(req.PhaseKey).SetOrdinal(req.Ordinal).SetTitle(req.Title).SetGoal(req.Goal).SetEvents(req.Events).SetCausalHook(req.CausalHook).SetEndState(req.EndState).SetStatus("planned").SetVersion(1).SetNillableChapterStart(req.ChapterStart).SetNillableChapterEnd(req.ChapterEnd).Save(ctx)
	if err != nil {
		http.Error(w, "failed to create outline phase", http.StatusInternalServerError)
		return
	}
	renderedOutline, err := syncNovelOutlineFromPhases(ctx, txClient, novelID)
	if err != nil {
		http.Error(w, "failed to sync novel outline", http.StatusInternalServerError)
		return
	}
	if err := tx.Commit(); err != nil {
		http.Error(w, "failed to commit outline phase", http.StatusInternalServerError)
		return
	}
	committed = true
	_ = json.NewEncoder(w).Encode(map[string]any{"item": outlinePhaseViewFromRow(row), "outline": renderedOutline})
}
