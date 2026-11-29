package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/ai-novel/studio/ent"
	"github.com/ai-novel/studio/ent/novel"
	"github.com/ai-novel/studio/ent/outlinephase"
	"github.com/go-chi/chi/v5"
)

type legacyNovelUpdateRequest struct {
	Idea    *string `json:"idea,omitempty"`
	Outline *string `json:"outline,omitempty"`
}

func (s *Server) handleLegacyNovelUpdate(w http.ResponseWriter, r *http.Request, id int, req legacyNovelUpdateRequest) {
	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	defer cancel()
	tx, err := s.db.Tx(ctx)
	if err != nil {
		http.Error(w, "failed to update novel", http.StatusInternalServerError)
		return
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
		}
	}()
	txClient := tx.Client()
	if err := lockGenerationNovel(ctx, txClient, id); err != nil {
		if ent.IsNotFound(err) {
			http.Error(w, "novel not found", http.StatusNotFound)
		} else {
			http.Error(w, "failed to lock novel", http.StatusInternalServerError)
		}
		return
	}
	if req.Outline != nil {
		hasPhases, phaseErr := txClient.OutlinePhase.Query().Where(outlinephase.HasNovelWith(novel.ID(id))).Exist(ctx)
		if phaseErr != nil {
			http.Error(w, "failed to inspect outline phases", http.StatusInternalServerError)
			return
		}
		if hasPhases {
			http.Error(w, "use phase outline API when outline phases exist", http.StatusConflict)
			return
		}
	}
	upd := txClient.Novel.UpdateOneID(id)
	if req.Idea != nil {
		upd.SetIdea(strings.TrimSpace(*req.Idea))
	}
	if req.Outline != nil {
		upd.SetOutline(strings.TrimSpace(*req.Outline))
	}
	row, saveErr := upd.Save(ctx)
	if ent.IsNotFound(saveErr) {
		http.Error(w, "novel not found", http.StatusNotFound)
		return
	}
	if saveErr != nil {
		http.Error(w, "failed to update novel", http.StatusInternalServerError)
		return
	}
	if err := tx.Commit(); err != nil {
		http.Error(w, "failed to commit novel", http.StatusInternalServerError)
		return
	}
	committed = true
	item := NovelDetail{ID: fmt.Sprintf("%d", row.ID), Title: row.Title, Description: row.Description, Idea: row.Idea, Outline: row.Outline, Status: row.Status, Tags: row.Tags, CreatedAt: row.CreatedAt, UpdatedAt: row.UpdatedAt}
	_ = json.NewEncoder(w).Encode(map[string]any{"item": item})
}

func (s *Server) HandleUpdateNovel(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	if s.db == nil {
		http.Error(w, "database not configured", http.StatusInternalServerError)
		return
	}
	id, parseErr := parseIntParam(chi.URLParam(r, "id"))
	if parseErr != nil {
		http.Error(w, parseErr.Error(), http.StatusBadRequest)
		return
	}
	var req legacyNovelUpdateRequest
	if err := decodeStrictJSONObjectWithLimit(w, r, &req, []string{"idea", "outline"}, 5<<20); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	s.handleLegacyNovelUpdate(w, r, id, req)
}
