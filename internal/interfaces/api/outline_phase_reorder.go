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

// 阶段重排：把某个阶段上移/下移一位，按 ordinal 顺序重写全部阶段的 ordinal 与版本。
// ordinal 上有 (novel, ordinal) 唯一索引，因此重排时必须先把所有 ordinal 挪到临时区间再写回，
// 否则两两交换会触发唯一约束冲突。

type reorderOutlinePhaseRequest struct {
	Direction string `json:"direction"` // up | down
}

func (s *Server) HandleReorderOutlinePhase(w http.ResponseWriter, r *http.Request) {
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
	var req reorderOutlinePhaseRequest
	if err := decodeStrictJSONObjectWithLimit(w, r, &req, []string{"direction"}, 1<<20); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if req.Direction != "up" && req.Direction != "down" {
		http.Error(w, "direction must be up or down", http.StatusBadRequest)
		return
	}
	if !s.generationGuard.acquireMutation(novelID) {
		http.Error(w, "该小说正在生成或修改，请稍后再调整阶段顺序", http.StatusConflict)
		return
	}
	defer s.generationGuard.releaseMutation(novelID)

	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	defer cancel()
	tx, err := s.db.Tx(ctx)
	if err != nil {
		http.Error(w, "failed to reorder outline phase", http.StatusInternalServerError)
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
	rows, err := txClient.OutlinePhase.Query().
		Where(outlinephase.HasNovelWith(novel.ID(novelID))).
		Order(outlinephase.ByOrdinal()).
		All(ctx)
	if err != nil {
		http.Error(w, "failed to load outline phases", http.StatusInternalServerError)
		return
	}
	currentIndex := -1
	for index, row := range rows {
		if row.PhaseKey == phaseKey {
			currentIndex = index
			break
		}
	}
	if currentIndex < 0 {
		http.Error(w, "outline phase not found", http.StatusNotFound)
		return
	}
	targetIndex := currentIndex - 1
	if req.Direction == "down" {
		targetIndex = currentIndex + 1
	}
	if targetIndex < 0 || targetIndex >= len(rows) {
		http.Error(w, "outline phase is already at the edge", http.StatusConflict)
		return
	}
	if rows[currentIndex].Status == "frozen" || rows[targetIndex].Status == "frozen" {
		http.Error(w, "frozen outline phase cannot be reordered", http.StatusConflict)
		return
	}
	rows[currentIndex], rows[targetIndex] = rows[targetIndex], rows[currentIndex]

	// 先把全部 ordinal 挪到远离现有值的大偏移区间，避免唯一约束冲突。
	const ordinalShift = 100000
	for index, row := range rows {
		if _, err := txClient.OutlinePhase.UpdateOneID(row.ID).
			SetOrdinal(ordinalShift + index + 1).
			Save(ctx); err != nil {
			http.Error(w, "failed to reorder outline phase", http.StatusInternalServerError)
			return
		}
	}
	for index, row := range rows {
		if _, err := txClient.OutlinePhase.UpdateOneID(row.ID).
			SetOrdinal(index + 1).
			SetVersion(row.Version + 1).
			Save(ctx); err != nil {
			http.Error(w, "failed to reorder outline phase", http.StatusInternalServerError)
			return
		}
	}
	renderedOutline, err := syncNovelOutlineFromPhases(ctx, txClient, novelID)
	if err != nil {
		http.Error(w, "failed to sync novel outline", http.StatusInternalServerError)
		return
	}
	updatedRows, err := txClient.OutlinePhase.Query().
		Where(outlinephase.HasNovelWith(novel.ID(novelID))).
		Order(outlinephase.ByOrdinal()).
		All(ctx)
	if err != nil {
		http.Error(w, "failed to reload outline phases", http.StatusInternalServerError)
		return
	}
	if err := tx.Commit(); err != nil {
		http.Error(w, "failed to commit outline phase reorder", http.StatusInternalServerError)
		return
	}
	committed = true
	_ = json.NewEncoder(w).Encode(map[string]any{
		"phases":  outlinePhaseViewsFromRows(updatedRows),
		"outline": renderedOutline,
	})
}
