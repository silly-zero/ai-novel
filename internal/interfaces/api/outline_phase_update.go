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

type patchOutlinePhaseRequest struct {
	BaseVersion  int       `json:"base_version"`
	Title        *string   `json:"title,omitempty"`
	Goal         *string   `json:"goal,omitempty"`
	Events       *[]string `json:"events,omitempty"`
	CausalHook   *string   `json:"causal_hook,omitempty"`
	EndState     *string   `json:"end_state,omitempty"`
	Status       *string   `json:"status,omitempty"`
	ChapterStart *int      `json:"chapter_start,omitempty"`
	ChapterEnd   *int      `json:"chapter_end,omitempty"`
}

var outlinePhasePatchFields = []string{
	"base_version", "title", "goal", "events", "causal_hook", "end_state", "status", "chapter_start", "chapter_end",
}

func (s *Server) HandlePatchOutlinePhase(w http.ResponseWriter, r *http.Request) {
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
	phaseKey := strings.TrimSpace(chi.URLParam(r, "phase_id"))
	if phaseKey == "" || len([]rune(phaseKey)) > 100 {
		http.Error(w, "invalid phase id", http.StatusBadRequest)
		return
	}
	// 阶段保存会回写 novel.outline 并刷新 novel.updated_at，与生成共享同一小说互斥，
	// 避免生成中途改大纲导致 CAS 冲突或生成读到半更新的大纲。
	if !s.generationGuard.acquireMutation(novelID) {
		http.Error(w, "该小说正在生成或修改，请稍后再保存阶段", http.StatusConflict)
		return
	}
	defer s.generationGuard.releaseMutation(novelID)
	var req patchOutlinePhaseRequest
	if err := decodeStrictJSONObjectWithLimit(w, r, &req, outlinePhasePatchFields, 1<<20); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if req.BaseVersion <= 0 {
		http.Error(w, "base_version must be positive", http.StatusBadRequest)
		return
	}
	if req.Title == nil && req.Goal == nil && req.Events == nil && req.CausalHook == nil && req.EndState == nil && req.Status == nil && req.ChapterStart == nil && req.ChapterEnd == nil {
		http.Error(w, "phase patch is empty", http.StatusBadRequest)
		return
	}
	if (req.Title != nil && strings.TrimSpace(*req.Title) == "") ||
		(req.Goal != nil && strings.TrimSpace(*req.Goal) == "") ||
		(req.CausalHook != nil && strings.TrimSpace(*req.CausalHook) == "") ||
		(req.EndState != nil && strings.TrimSpace(*req.EndState) == "") {
		http.Error(w, "phase text fields must not be empty", http.StatusBadRequest)
		return
	}
	if (req.Title != nil && len([]rune(strings.TrimSpace(*req.Title))) > 80) ||
		(req.Goal != nil && len([]rune(strings.TrimSpace(*req.Goal))) > 300) ||
		(req.CausalHook != nil && len([]rune(strings.TrimSpace(*req.CausalHook))) > 300) ||
		(req.EndState != nil && len([]rune(strings.TrimSpace(*req.EndState))) > 300) {
		http.Error(w, "phase text field is too long", http.StatusBadRequest)
		return
	}
	if req.Status != nil && *req.Status != "planned" && *req.Status != "in_progress" && *req.Status != "frozen" {
		http.Error(w, "invalid outline phase status", http.StatusBadRequest)
		return
	}
	if req.ChapterStart != nil && *req.ChapterStart <= 0 || req.ChapterEnd != nil && *req.ChapterEnd <= 0 {
		http.Error(w, "chapter range must be positive", http.StatusBadRequest)
		return
	}
	if (req.ChapterStart == nil) != (req.ChapterEnd == nil) {
		http.Error(w, "chapter range must include both endpoints", http.StatusBadRequest)
		return
	}
	if req.Events != nil {
		if len(*req.Events) < 2 || len(*req.Events) > 6 {
			http.Error(w, "phase events count is invalid", http.StatusBadRequest)
			return
		}
		for _, event := range *req.Events {
			if len([]rune(strings.TrimSpace(event))) == 0 || len([]rune(event)) > 300 {
				http.Error(w, "phase event is invalid", http.StatusBadRequest)
				return
			}
		}
	}

	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	defer cancel()
	tx, err := s.db.Tx(ctx)
	if err != nil {
		http.Error(w, "failed to update outline phase", http.StatusInternalServerError)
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
	row, err := txClient.OutlinePhase.Query().Where(
		outlinephase.PhaseKeyEQ(phaseKey),
		outlinephase.HasNovelWith(novel.ID(novelID)),
	).Only(ctx)
	if ent.IsNotFound(err) {
		http.Error(w, "outline phase not found", http.StatusNotFound)
		return
	}
	if err != nil {
		http.Error(w, "failed to load outline phase", http.StatusInternalServerError)
		return
	}
	if row.Version != req.BaseVersion {
		http.Error(w, "outline phase version conflict", http.StatusConflict)
		return
	}
	if row.Status == "frozen" {
		http.Error(w, "frozen outline phase cannot be edited", http.StatusConflict)
		return
	}
	newChapterStart, newChapterEnd := row.ChapterStart, row.ChapterEnd
	if req.ChapterStart != nil {
		newChapterStart = *req.ChapterStart
	}
	if req.ChapterEnd != nil {
		newChapterEnd = *req.ChapterEnd
	}
	if newChapterStart > 0 && newChapterEnd > 0 && newChapterEnd < newChapterStart {
		http.Error(w, "chapter range is invalid", http.StatusBadRequest)
		return
	}
	otherPhases, err := txClient.OutlinePhase.Query().Where(
		outlinephase.HasNovelWith(novel.ID(novelID)),
		outlinephase.IDNEQ(row.ID),
	).All(ctx)
	if err != nil {
		http.Error(w, "failed to inspect outline phase ranges", http.StatusInternalServerError)
		return
	}
	if newChapterStart > 0 && newChapterEnd > 0 {
		for _, other := range otherPhases {
			if other.ChapterStart > 0 && other.ChapterEnd > 0 && newChapterStart <= other.ChapterEnd && other.ChapterStart <= newChapterEnd {
				http.Error(w, "outline phase chapter ranges overlap", http.StatusConflict)
				return
			}
		}
	}
	upd := txClient.OutlinePhase.UpdateOneID(row.ID).
		Where(outlinephase.VersionEQ(req.BaseVersion)).
		SetVersion(req.BaseVersion + 1)
	if req.Title != nil {
		upd.SetTitle(strings.TrimSpace(*req.Title))
	}
	if req.Goal != nil {
		upd.SetGoal(strings.TrimSpace(*req.Goal))
	}
	if req.Events != nil {
		values := make([]string, 0, len(*req.Events))
		for _, value := range *req.Events {
			if value = strings.TrimSpace(value); value != "" {
				values = append(values, value)
			}
		}
		upd.SetEvents(values)
	}
	if req.CausalHook != nil {
		upd.SetCausalHook(strings.TrimSpace(*req.CausalHook))
	}
	if req.EndState != nil {
		upd.SetEndState(strings.TrimSpace(*req.EndState))
	}
	if req.Status != nil {
		upd.SetStatus(*req.Status)
	}
	if req.ChapterStart != nil {
		upd.SetChapterStart(*req.ChapterStart)
	}
	if req.ChapterEnd != nil {
		upd.SetChapterEnd(*req.ChapterEnd)
	}
	updated, err := upd.Save(ctx)
	if ent.IsNotFound(err) {
		http.Error(w, "outline phase version conflict", http.StatusConflict)
		return
	}
	if err != nil {
		http.Error(w, "failed to update outline phase", http.StatusInternalServerError)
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
	_ = json.NewEncoder(w).Encode(map[string]any{"item": outlinePhaseViewFromRow(updated), "outline": renderedOutline})
}
