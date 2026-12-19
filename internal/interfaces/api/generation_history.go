package api

import (
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"time"

	"entgo.io/ent/dialect/sql"
	"github.com/ai-novel/studio/ent/generationrecord"
	"github.com/go-chi/chi/v5"
)

type generationHistoryView struct {
	ID               string    `json:"id"`
	GenerationID     string    `json:"generation_id"`
	Kind             string    `json:"kind"`
	Status           string    `json:"status"`
	Message          string    `json:"message,omitempty"`
	ErrorCode        string    `json:"error_code,omitempty"`
	PromptTokens     int       `json:"prompt_tokens"`
	CompletionTokens int       `json:"completion_tokens"`
	TotalTokens      int       `json:"total_tokens"`
	CreatedAt        time.Time `json:"created_at"`
}

// HandleListGenerationHistory 返回小说最近的生成/改写记录（新→旧），供工作台展示失败原因与用量。
func (s *Server) HandleListGenerationHistory(w http.ResponseWriter, r *http.Request) {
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
	limit := 20
	if raw := strings.TrimSpace(r.URL.Query().Get("limit")); raw != "" {
		if parsed, convErr := strconv.Atoi(raw); convErr == nil && parsed > 0 && parsed <= 100 {
			limit = parsed
		}
	}
	rows, err := s.db.GenerationRecord.Query().
		Where(generationrecord.NovelID(strconv.Itoa(novelID))).
		Order(
			generationrecord.ByCreatedAt(sql.OrderDesc()),
			generationrecord.ByID(sql.OrderDesc()),
		).
		Limit(limit).
		All(r.Context())
	if err != nil {
		http.Error(w, "failed to load generation history", http.StatusInternalServerError)
		return
	}
	items := make([]generationHistoryView, 0, len(rows))
	for _, row := range rows {
		items = append(items, generationHistoryView{
			ID:               strconv.Itoa(row.ID),
			GenerationID:     row.GenerationID,
			Kind:             row.Kind,
			Status:           row.Status,
			Message:          row.Message,
			ErrorCode:        row.ErrorCode,
			PromptTokens:     row.PromptTokens,
			CompletionTokens: row.CompletionTokens,
			TotalTokens:      row.TotalTokens,
			CreatedAt:        row.CreatedAt,
		})
	}
	_ = json.NewEncoder(w).Encode(map[string]any{"items": items})
}
