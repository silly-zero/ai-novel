package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/ai-novel/studio/ent"
	"github.com/ai-novel/studio/ent/novel"
	"github.com/ai-novel/studio/ent/outlinephase"
	"github.com/ai-novel/studio/internal/domain/agents"
	"github.com/go-chi/chi/v5"
)

var (
	outlinePhaseHeaderPattern    = regexp.MustCompile(`^阶段\s*([0-9０-９]+)\s*[｜|:]\s*(.*)$`)
	outlinePhaseEventPattern     = regexp.MustCompile(`^[0-9０-９]+[.、)]\s*(.+)$`)
	outlinePhaseReferencePattern = regexp.MustCompile(`^参考章节\s*[：:]\s*([0-9０-９]+)\s*[-—至]\s*([0-9０-９]+)\s*$`)
)

type outlinePhaseDocument struct {
	Phases          []outlinePhaseView `json:"phases"`
	Legacy          string             `json:"legacy,omitempty"`
	LegacyIsCurrent bool               `json:"legacy_is_current"`
	LegacyUnparsed  bool               `json:"legacy_unparsed"`
}

type outlinePhaseView struct {
	ID           string   `json:"id"`
	Ordinal      int      `json:"ordinal"`
	Title        string   `json:"title"`
	Goal         string   `json:"goal"`
	Events       []string `json:"events"`
	CausalHook   string   `json:"causal_hook"`
	EndState     string   `json:"end_state"`
	Status       string   `json:"status"`
	ChapterStart int      `json:"chapter_start,omitempty"`
	ChapterEnd   int      `json:"chapter_end,omitempty"`
	Version      int      `json:"version"`
}

func importOutlinePhases(outline string) []outlinePhaseView {
	lines := strings.Split(strings.ReplaceAll(outline, "\r\n", "\n"), "\n")
	phases := make([]outlinePhaseView, 0)
	var current *outlinePhaseView
	seenOrdinals := make(map[int]struct{})
	for _, rawLine := range lines {
		line := strings.TrimSpace(rawLine)
		if matches := outlinePhaseHeaderPattern.FindStringSubmatch(line); len(matches) == 3 {
			ordinal, err := strconv.Atoi(normalizeOutlineDigitsForAPI(matches[1]))
			if err != nil || ordinal <= 0 {
				return nil
			}
			if _, exists := seenOrdinals[ordinal]; exists {
				return nil
			}
			seenOrdinals[ordinal] = struct{}{}
			phases = append(phases, outlinePhaseView{ID: fmt.Sprintf("legacy-phase-%d", ordinal), Ordinal: ordinal, Status: "planned", Version: 1, Events: []string{}, Title: strings.TrimSpace(matches[2])})
			current = &phases[len(phases)-1]
			continue
		}
		if current == nil || line == "" {
			continue
		}
		if matches := outlinePhaseReferencePattern.FindStringSubmatch(line); len(matches) == 3 {
			start, startErr := strconv.Atoi(normalizeOutlineDigitsForAPI(matches[1]))
			end, endErr := strconv.Atoi(normalizeOutlineDigitsForAPI(matches[2]))
			if startErr != nil || endErr != nil || start <= 0 || end < start {
				return nil
			}
			current.ChapterStart, current.ChapterEnd = start, end
			continue
		}
		for _, prefix := range []string{"阶段目标：", "阶段目标:", "因果牵引：", "因果牵引:", "阶段终点：", "阶段终点:"} {
			if !strings.HasPrefix(line, prefix) {
				continue
			}
			value := strings.TrimSpace(strings.TrimPrefix(line, prefix))
			switch {
			case strings.HasPrefix(prefix, "阶段目标"):
				current.Goal = value
			case strings.HasPrefix(prefix, "因果牵引"):
				current.CausalHook = value
			default:
				current.EndState = value
			}
			line = ""
			break
		}
		if line == "" {
			continue
		}
		if matches := outlinePhaseEventPattern.FindStringSubmatch(line); len(matches) == 2 {
			current.Events = append(current.Events, strings.TrimSpace(matches[1]))
		}
	}
	return phases
}

func normalizeOutlineDigitsForAPI(value string) string {
	var builder strings.Builder
	for _, char := range value {
		if char >= '０' && char <= '９' {
			builder.WriteRune('0' + (char - '０'))
		} else {
			builder.WriteRune(char)
		}
	}
	return builder.String()
}

func outlinePhaseViewFromRow(row *ent.OutlinePhase) outlinePhaseView {
	return outlinePhaseView{ID: row.PhaseKey, Ordinal: row.Ordinal, Title: row.Title, Goal: row.Goal, Events: append([]string(nil), row.Events...), CausalHook: row.CausalHook, EndState: row.EndState, Status: row.Status, ChapterStart: row.ChapterStart, ChapterEnd: row.ChapterEnd, Version: row.Version}
}

func outlinePhaseViewsFromRows(rows []*ent.OutlinePhase) []outlinePhaseView {
	views := make([]outlinePhaseView, 0, len(rows))
	for _, row := range rows {
		views = append(views, outlinePhaseViewFromRow(row))
	}
	return views
}

func outlinePhaseViewFromAgent(phase agents.OutlinePhase, ordinal int) outlinePhaseView {
	id := strings.TrimSpace(phase.ID)
	if id == "" {
		id = fmt.Sprintf("replan-phase-%d", ordinal)
	}
	return outlinePhaseView{ID: id, Ordinal: ordinal, Title: strings.TrimSpace(phase.Title), Goal: strings.TrimSpace(phase.Goal), Events: append([]string(nil), phase.Events...), CausalHook: strings.TrimSpace(phase.CausalHook), EndState: strings.TrimSpace(phase.EndState), Status: "planned", Version: 1}
}

func outlinePhaseViewsFromAgent(plan agents.OutlinePlan) []outlinePhaseView {
	views := make([]outlinePhaseView, 0, len(plan.Phases))
	for index, phase := range plan.Phases {
		views = append(views, outlinePhaseViewFromAgent(phase, index+1))
	}
	return views
}

func ensureOutlinePhases(ctx context.Context, client *ent.Client, novelRow *ent.Novel) ([]*ent.OutlinePhase, error) {
	if novelRow == nil {
		return nil, fmt.Errorf("novel is required")
	}
	tx, err := client.Tx(ctx)
	if err != nil {
		return nil, err
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
		}
	}()
	txClient := tx.Client()
	if err := lockGenerationNovel(ctx, txClient, novelRow.ID); err != nil {
		return nil, err
	}
	rows, err := txClient.OutlinePhase.Query().Where(outlinephase.HasNovelWith(novel.ID(novelRow.ID))).Order(outlinephase.ByOrdinal()).All(ctx)
	if err != nil {
		return nil, err
	}
	if len(rows) > 0 || strings.TrimSpace(novelRow.Outline) == "" {
		if err := tx.Commit(); err != nil {
			return nil, err
		}
		committed = true
		return rows, nil
	}
	views := importOutlinePhases(novelRow.Outline)
	if len(views) == 0 {
		if err := tx.Commit(); err != nil {
			return nil, err
		}
		committed = true
		return rows, nil
	}
	created := make([]*ent.OutlinePhase, 0, len(views))
	for _, phase := range views {
		row, createErr := txClient.OutlinePhase.Create().SetNovelID(novelRow.ID).SetPhaseKey(phase.ID).SetOrdinal(phase.Ordinal).SetTitle(phase.Title).SetGoal(phase.Goal).SetEvents(phase.Events).SetCausalHook(phase.CausalHook).SetEndState(phase.EndState).SetStatus(phase.Status).SetVersion(phase.Version).SetNillableChapterStart(nonZeroIntPointer(phase.ChapterStart)).SetNillableChapterEnd(nonZeroIntPointer(phase.ChapterEnd)).Save(ctx)
		if createErr != nil {
			return nil, createErr
		}
		created = append(created, row)
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	committed = true
	return created, nil
}

func nonZeroIntPointer(value int) *int {
	if value <= 0 {
		return nil
	}
	return &value
}

// HandleDeleteOutlinePhase 删除一个阶段并回写 novel.outline。
// 只允许删除非冻结阶段；删除后其余阶段序号保持原样（不重排），由用户按需修改。
func (s *Server) HandleDeleteOutlinePhase(w http.ResponseWriter, r *http.Request) {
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
	if !s.generationGuard.acquireMutation(novelID) {
		http.Error(w, "该小说正在生成或修改，请稍后再删除阶段", http.StatusConflict)
		return
	}
	defer s.generationGuard.releaseMutation(novelID)
	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	defer cancel()
	tx, err := s.db.Tx(ctx)
	if err != nil {
		http.Error(w, "failed to delete outline phase", http.StatusInternalServerError)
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
	if row.Status == "frozen" {
		http.Error(w, "frozen outline phase cannot be deleted", http.StatusConflict)
		return
	}
	if err := txClient.OutlinePhase.DeleteOneID(row.ID).Exec(ctx); err != nil {
		http.Error(w, "failed to delete outline phase", http.StatusInternalServerError)
		return
	}
	renderedOutline, err := syncNovelOutlineFromPhases(ctx, txClient, novelID)
	if err != nil {
		http.Error(w, "failed to sync novel outline", http.StatusInternalServerError)
		return
	}
	if err := tx.Commit(); err != nil {
		http.Error(w, "failed to commit outline phase delete", http.StatusInternalServerError)
		return
	}
	committed = true
	_ = json.NewEncoder(w).Encode(map[string]any{"outline": renderedOutline})
}

func (s *Server) HandleGetOutline(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	if s.db == nil {
		http.Error(w, "database not configured", http.StatusInternalServerError)
		return
	}
	id, err := parseIntParam(chi.URLParam(r, "id"))
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	defer cancel()
	novelRow, err := s.db.Novel.Get(ctx, id)
	if ent.IsNotFound(err) {
		http.Error(w, "novel not found", http.StatusNotFound)
		return
	}
	if err != nil {
		http.Error(w, "failed to load novel", http.StatusInternalServerError)
		return
	}
	rows, err := ensureOutlinePhases(ctx, s.db, novelRow)
	if err != nil {
		http.Error(w, "failed to load outline phases", http.StatusInternalServerError)
		return
	}
	legacyUnparsed := len(rows) == 0 && strings.TrimSpace(novelRow.Outline) != ""
	_ = json.NewEncoder(w).Encode(outlinePhaseDocument{Phases: outlinePhaseViewsFromRows(rows), Legacy: novelRow.Outline, LegacyIsCurrent: len(rows) == 0, LegacyUnparsed: legacyUnparsed})
}
