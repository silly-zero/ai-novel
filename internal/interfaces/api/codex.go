package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"entgo.io/ent/dialect/sql"
	"github.com/ai-novel/studio/ent"
	"github.com/ai-novel/studio/ent/chapter"
	"github.com/ai-novel/studio/ent/character"
	"github.com/ai-novel/studio/ent/characterstateversion"
	"github.com/ai-novel/studio/ent/memoryentry"
	"github.com/ai-novel/studio/ent/novel"
	"github.com/ai-novel/studio/ent/relationship"
	"github.com/ai-novel/studio/ent/relationshipstateversion"
	"github.com/ai-novel/studio/ent/worldsetting"
	"github.com/ai-novel/studio/ent/worldstateversion"
	databaseinfra "github.com/ai-novel/studio/internal/infrastructure/database"
	"github.com/go-chi/chi/v5"
)

// 设定集（codex）API：让用户查看并修正自动维护的角色卡、世界观、关系与记忆。
//
// 角色/世界观的静态档案直接落在主表；current_status / current_state 走状态版本投影
// （librarian 用 ListXBeforeChapter 只认状态版本表），因此手工修改当前状态必须写入一条
// 位于「最新章节」的状态版本，下一章生成时投影（chapter_index < 下一章序号）才能读到。
// 关系同理：手工修改写成一条 upsert/remove 版本后重建关系缓存。

const (
	maxCodexCharacterTextRunes  = 2000
	maxCodexCharacterStateRunes = 1000
	maxCodexWorldDescription    = 2000
	maxCodexWorldStateRunes     = 1000
	maxCodexRelationshipDesc    = 1000
	codexManualEditGenerationID = "manual-edit"
)

var errCodexDuplicateName = errors.New("codex duplicate name")

type codexCharacterView struct {
	ID            string   `json:"id"`
	Name          string   `json:"name"`
	Gender        string   `json:"gender"`
	Age           int      `json:"age"`
	Appearance    string   `json:"appearance"`
	Personality   string   `json:"personality"`
	Background    string   `json:"background"`
	CurrentStatus string   `json:"current_status"`
	Aliases       []string `json:"aliases,omitempty"`
	UpdatedAt     string   `json:"updated_at"`
}

type codexRelationshipView struct {
	ID           string `json:"id"`
	SourceID     string `json:"source_id"`
	SourceName   string `json:"source_name"`
	TargetID     string `json:"target_id"`
	TargetName   string `json:"target_name"`
	RelationType string `json:"relation_type"`
	Description  string `json:"description"`
}

type codexWorldView struct {
	ID           string `json:"id"`
	Category     string `json:"category"`
	Name         string `json:"name"`
	Description  string `json:"description"`
	CurrentState string `json:"current_state"`
	UpdatedAt    string `json:"updated_at"`
}

type codexMemoryView struct {
	ID               string `json:"id"`
	Content          string `json:"content"`
	Type             string `json:"type,omitempty"`
	ChapterIndex     int    `json:"chapter_index,omitempty"`
	ChapterID        string `json:"chapter_id,omitempty"`
	ChapterStatus    string `json:"chapter_status,omitempty"`
	ForeshadowStatus string `json:"foreshadow_status,omitempty"`
	CreatedAt        string `json:"created_at"`
}

func codexCharacterViewFromRow(row *ent.Character) codexCharacterView {
	return codexCharacterView{
		ID:            strconv.Itoa(row.ID),
		Name:          row.Name,
		Gender:        row.Gender,
		Age:           row.Age,
		Appearance:    row.Appearance,
		Personality:   row.Personality,
		Background:    row.Background,
		CurrentStatus: row.CurrentStatus,
		Aliases:       append([]string(nil), row.Aliases...),
		UpdatedAt:     row.UpdatedAt.Format(time.RFC3339),
	}
}

func codexWorldViewFromRow(row *ent.WorldSetting) codexWorldView {
	return codexWorldView{
		ID:           strconv.Itoa(row.ID),
		Category:     row.Category,
		Name:         row.Name,
		Description:  row.Description,
		CurrentState: row.CurrentState,
		UpdatedAt:    row.UpdatedAt.Format(time.RFC3339),
	}
}

func (s *Server) HandleGetCodex(w http.ResponseWriter, r *http.Request) {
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
	if _, err := s.db.Novel.Get(r.Context(), novelID); err != nil {
		if ent.IsNotFound(err) {
			http.Error(w, "novel not found", http.StatusNotFound)
			return
		}
		http.Error(w, "failed to load novel", http.StatusInternalServerError)
		return
	}
	novelKey := strconv.Itoa(novelID)

	characters, err := s.db.Character.Query().
		Where(character.NovelID(novelKey)).
		Order(character.ByName(), character.ByID()).
		All(r.Context())
	if err != nil {
		http.Error(w, "failed to load characters", http.StatusInternalServerError)
		return
	}
	characterViews := make([]codexCharacterView, 0, len(characters))
	for _, row := range characters {
		characterViews = append(characterViews, codexCharacterViewFromRow(row))
	}

	relationships, err := s.db.Relationship.Query().
		Where(relationship.NovelID(novelKey)).
		WithCharacter().
		WithTargetCharacter().
		All(r.Context())
	if err != nil {
		http.Error(w, "failed to load relationships", http.StatusInternalServerError)
		return
	}
	relationshipViews := make([]codexRelationshipView, 0, len(relationships))
	for _, row := range relationships {
		view := codexRelationshipView{
			ID:           strconv.Itoa(row.ID),
			RelationType: row.RelationType,
			Description:  row.Description,
		}
		if row.Edges.Character != nil {
			view.SourceID = strconv.Itoa(row.Edges.Character.ID)
			view.SourceName = row.Edges.Character.Name
		}
		if row.Edges.TargetCharacter != nil {
			view.TargetID = strconv.Itoa(row.Edges.TargetCharacter.ID)
			view.TargetName = row.Edges.TargetCharacter.Name
		}
		relationshipViews = append(relationshipViews, view)
	}

	settings, err := s.db.WorldSetting.Query().
		Where(worldsetting.NovelID(novelKey)).
		Order(worldsetting.ByName(), worldsetting.ByID()).
		All(r.Context())
	if err != nil {
		http.Error(w, "failed to load world settings", http.StatusInternalServerError)
		return
	}
	worldViews := make([]codexWorldView, 0, len(settings))
	for _, row := range settings {
		worldViews = append(worldViews, codexWorldViewFromRow(row))
	}

	memories, err := s.db.MemoryEntry.Query().
		Where(memoryentry.NovelID(novelKey)).
		Order(memoryentry.ByCreatedAt(sql.OrderDesc()), memoryentry.ByID(sql.OrderDesc())).
		All(r.Context())
	if err != nil {
		http.Error(w, "failed to load memories", http.StatusInternalServerError)
		return
	}
	memoryViews := make([]codexMemoryView, 0, len(memories))
	for _, row := range memories {
		view := codexMemoryView{
			ID:        strconv.Itoa(row.ID),
			Content:   row.Content,
			CreatedAt: row.CreatedAt.Format(time.RFC3339),
		}
		if metadata := row.Metadata; metadata != nil {
			if value, ok := metadata["type"].(string); ok {
				view.Type = value
			}
			if value, ok := metadata["chapter_index"].(float64); ok {
				view.ChapterIndex = int(value)
			}
			if value, ok := metadata["chapter_id"].(string); ok {
				view.ChapterID = value
			}
			if value, ok := metadata["chapter_status"].(string); ok {
				view.ChapterStatus = value
			}
			if value, ok := metadata["foreshadow_status"].(string); ok {
				view.ForeshadowStatus = value
			}
		}
		memoryViews = append(memoryViews, view)
	}

	_ = json.NewEncoder(w).Encode(map[string]any{
		"characters":     characterViews,
		"relationships":  relationshipViews,
		"world_settings": worldViews,
		"memories":       memoryViews,
	})
}

// latestNovelChapter 返回小说中序号最大的章节；没有章节时返回 ent.IsNotFound 错误。
func latestNovelChapter(ctx context.Context, client *ent.Client, novelID int) (*ent.Chapter, error) {
	return client.Chapter.Query().
		Where(chapter.HasNovelWith(novel.ID(novelID))).
		Order(ent.Desc(chapter.FieldOrder), ent.Desc(chapter.FieldID)).
		First(ctx)
}

type patchCodexCharacterRequest struct {
	Name          *string `json:"name,omitempty"`
	Gender        *string `json:"gender,omitempty"`
	Age           *int    `json:"age,omitempty"`
	Appearance    *string `json:"appearance,omitempty"`
	Personality   *string `json:"personality,omitempty"`
	Background    *string `json:"background,omitempty"`
	CurrentStatus *string `json:"current_status,omitempty"`
}

func validateCodexCharacterPatch(req *patchCodexCharacterRequest) error {
	if req.Name != nil && strings.TrimSpace(*req.Name) == "" {
		return errors.New("name must not be blank")
	}
	if req.Age != nil && *req.Age < 0 {
		return errors.New("age must not be negative")
	}
	for field, value := range map[string]*string{
		"name":           req.Name,
		"gender":         req.Gender,
		"appearance":     req.Appearance,
		"personality":    req.Personality,
		"background":     req.Background,
		"current_status": req.CurrentStatus,
	} {
		if value == nil {
			continue
		}
		limit := maxCodexCharacterTextRunes
		if field == "current_status" {
			limit = maxCodexCharacterStateRunes
		}
		if len([]rune(strings.TrimSpace(*value))) > limit {
			return fmt.Errorf("%s exceeds %d characters", field, limit)
		}
	}
	return nil
}

func (s *Server) HandlePatchCodexCharacter(w http.ResponseWriter, r *http.Request) {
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
	characterID, err := parseIntParam(chi.URLParam(r, "character_id"))
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	var req patchCodexCharacterRequest
	if err := decodeStrictJSONObjectWithLimit(w, r, &req, []string{
		"name", "gender", "age", "appearance", "personality", "background", "current_status",
	}, 1<<20); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if req.Name == nil && req.Gender == nil && req.Age == nil && req.Appearance == nil &&
		req.Personality == nil && req.Background == nil && req.CurrentStatus == nil {
		http.Error(w, "character patch is empty", http.StatusBadRequest)
		return
	}
	if err := validateCodexCharacterPatch(&req); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if !s.generationGuard.acquireMutation(novelID) {
		http.Error(w, "该小说正在生成或修改，请稍后再编辑设定", http.StatusConflict)
		return
	}
	defer s.generationGuard.releaseMutation(novelID)

	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	defer cancel()
	updated, err := s.applyCodexCharacterPatch(ctx, novelID, characterID, &req)
	if err != nil {
		if errors.Is(err, errCodexDuplicateName) {
			http.Error(w, "character name already exists", http.StatusConflict)
			return
		}
		if ent.IsNotFound(err) {
			http.Error(w, "character not found", http.StatusNotFound)
			return
		}
		http.Error(w, "failed to update character", http.StatusInternalServerError)
		return
	}
	_ = json.NewEncoder(w).Encode(map[string]any{"item": codexCharacterViewFromRow(updated)})
}

func (s *Server) applyCodexCharacterPatch(
	ctx context.Context,
	novelID, characterID int,
	req *patchCodexCharacterRequest,
) (*ent.Character, error) {
	tx, err := s.db.Tx(ctx)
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
	if err := lockGenerationNovel(ctx, txClient, novelID); err != nil {
		return nil, err
	}
	row, err := txClient.Character.Query().Where(
		character.ID(characterID),
		character.NovelID(strconv.Itoa(novelID)),
	).Only(ctx)
	if err != nil {
		return nil, err
	}
	upd := txClient.Character.UpdateOneID(row.ID)
	if req.Name != nil {
		newName := strings.TrimSpace(*req.Name)
		if newName != row.Name {
			// librarian 按名称索引角色，重名会被投影丢弃，因此禁止重命名到已有名称。
			conflict, conflictErr := txClient.Character.Query().Where(
				character.NovelID(strconv.Itoa(novelID)),
				character.Name(newName),
				character.IDNEQ(row.ID),
			).Exist(ctx)
			if conflictErr != nil {
				return nil, conflictErr
			}
			if conflict {
				return nil, errCodexDuplicateName
			}
		}
		upd.SetName(newName)
	}
	if req.Gender != nil {
		upd.SetGender(strings.TrimSpace(*req.Gender))
	}
	if req.Age != nil {
		upd.SetAge(*req.Age)
	}
	if req.Appearance != nil {
		upd.SetAppearance(strings.TrimSpace(*req.Appearance))
	}
	if req.Personality != nil {
		upd.SetPersonality(strings.TrimSpace(*req.Personality))
	}
	if req.Background != nil {
		upd.SetBackground(strings.TrimSpace(*req.Background))
	}
	if req.CurrentStatus != nil {
		status := strings.TrimSpace(*req.CurrentStatus)
		if err := writeManualCharacterStatus(ctx, txClient, novelID, row.ID, status); err != nil {
			return nil, err
		}
		upd.SetCurrentStatus(status)
	}
	updated, err := upd.Save(ctx)
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	committed = true
	return updated, nil
}

// writeManualCharacterStatus 把手工编辑的当前状态写成位于「最新章节」的状态版本。
// librarian 投影条件是 chapter_index < 当前章，因此版本落在最新章序号上，
// 下一章生成时即可读到；该章已有版本时更新（唯一索引 character_id + chapter_id）。
func writeManualCharacterStatus(
	ctx context.Context,
	client *ent.Client,
	novelID, characterID int,
	status string,
) error {
	latestChapter, err := latestNovelChapter(ctx, client, novelID)
	if ent.IsNotFound(err) {
		// 还没有章节：投影不会读取任何状态版本，只能写主表。
		return client.Character.UpdateOneID(characterID).SetCurrentStatus(status).Exec(ctx)
	}
	if err != nil {
		return err
	}
	existing, err := client.CharacterStateVersion.Query().Where(
		characterstateversion.CharacterID(characterID),
		characterstateversion.ChapterID(latestChapter.ID),
	).Only(ctx)
	if err == nil {
		return client.CharacterStateVersion.UpdateOneID(existing.ID).
			SetCurrentStatus(status).
			SetValid(true).
			SetGenerationID(codexManualEditGenerationID).
			Exec(ctx)
	}
	if !ent.IsNotFound(err) {
		return err
	}
	_, err = client.CharacterStateVersion.Create().
		SetCharacterID(characterID).
		SetChapterID(latestChapter.ID).
		SetChapterIndex(latestChapter.Order).
		SetGenerationID(codexManualEditGenerationID).
		SetCurrentStatus(status).
		Save(ctx)
	return err
}

type patchCodexWorldRequest struct {
	Category     *string `json:"category,omitempty"`
	Name         *string `json:"name,omitempty"`
	Description  *string `json:"description,omitempty"`
	CurrentState *string `json:"current_state,omitempty"`
}

func validateCodexWorldPatch(req *patchCodexWorldRequest) error {
	if req.Name != nil && strings.TrimSpace(*req.Name) == "" {
		return errors.New("name must not be blank")
	}
	if req.Category != nil && strings.TrimSpace(*req.Category) == "" {
		return errors.New("category must not be blank")
	}
	if req.Description != nil && len([]rune(*req.Description)) > maxCodexWorldDescription {
		return errors.New("description is too long")
	}
	if req.CurrentState != nil && len([]rune(*req.CurrentState)) > maxCodexWorldStateRunes {
		return errors.New("current_state is too long")
	}
	return nil
}

func (s *Server) HandlePatchCodexWorldSetting(w http.ResponseWriter, r *http.Request) {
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
	settingID, err := parseIntParam(chi.URLParam(r, "setting_id"))
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	var req patchCodexWorldRequest
	if err := decodeStrictJSONObjectWithLimit(w, r, &req, []string{
		"category", "name", "description", "current_state",
	}, 1<<20); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if req.Category == nil && req.Name == nil && req.Description == nil && req.CurrentState == nil {
		http.Error(w, "world setting patch is empty", http.StatusBadRequest)
		return
	}
	if err := validateCodexWorldPatch(&req); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if !s.generationGuard.acquireMutation(novelID) {
		http.Error(w, "该小说正在生成或修改，请稍后再编辑设定", http.StatusConflict)
		return
	}
	defer s.generationGuard.releaseMutation(novelID)

	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	defer cancel()
	updated, err := s.applyCodexWorldPatch(ctx, novelID, settingID, &req)
	if err != nil {
		if errors.Is(err, errCodexDuplicateName) {
			http.Error(w, "world setting name already exists", http.StatusConflict)
			return
		}
		if ent.IsNotFound(err) {
			http.Error(w, "world setting not found", http.StatusNotFound)
			return
		}
		http.Error(w, "failed to update world setting", http.StatusInternalServerError)
		return
	}
	_ = json.NewEncoder(w).Encode(map[string]any{"item": codexWorldViewFromRow(updated)})
}

func (s *Server) applyCodexWorldPatch(
	ctx context.Context,
	novelID, settingID int,
	req *patchCodexWorldRequest,
) (*ent.WorldSetting, error) {
	tx, err := s.db.Tx(ctx)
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
	if err := lockGenerationNovel(ctx, txClient, novelID); err != nil {
		return nil, err
	}
	row, err := txClient.WorldSetting.Query().Where(
		worldsetting.ID(settingID),
		worldsetting.NovelID(strconv.Itoa(novelID)),
	).Only(ctx)
	if err != nil {
		return nil, err
	}
	upd := txClient.WorldSetting.UpdateOneID(row.ID)
	if req.Category != nil {
		upd.SetCategory(strings.TrimSpace(*req.Category))
	}
	if req.Name != nil {
		newName := strings.TrimSpace(*req.Name)
		if newName != row.Name {
			conflict, conflictErr := txClient.WorldSetting.Query().Where(
				worldsetting.NovelID(strconv.Itoa(novelID)),
				worldsetting.Name(newName),
				worldsetting.IDNEQ(row.ID),
			).Exist(ctx)
			if conflictErr != nil {
				return nil, conflictErr
			}
			if conflict {
				return nil, errCodexDuplicateName
			}
		}
		upd.SetName(newName)
	}
	if req.Description != nil {
		upd.SetDescription(strings.TrimSpace(*req.Description))
	}
	if req.CurrentState != nil {
		state := strings.TrimSpace(*req.CurrentState)
		if err := writeManualWorldState(ctx, txClient, novelID, row.ID, state); err != nil {
			return nil, err
		}
		upd.SetCurrentState(state)
	}
	updated, err := upd.Save(ctx)
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	committed = true
	return updated, nil
}

func writeManualWorldState(
	ctx context.Context,
	client *ent.Client,
	novelID, settingID int,
	state string,
) error {
	latestChapter, err := latestNovelChapter(ctx, client, novelID)
	if ent.IsNotFound(err) {
		return client.WorldSetting.UpdateOneID(settingID).SetCurrentState(state).Exec(ctx)
	}
	if err != nil {
		return err
	}
	existing, err := client.WorldStateVersion.Query().Where(
		worldstateversion.WorldSettingID(settingID),
		worldstateversion.ChapterID(latestChapter.ID),
	).Only(ctx)
	if err == nil {
		return client.WorldStateVersion.UpdateOneID(existing.ID).
			SetCurrentState(state).
			SetValid(true).
			SetGenerationID(codexManualEditGenerationID).
			Exec(ctx)
	}
	if !ent.IsNotFound(err) {
		return err
	}
	_, err = client.WorldStateVersion.Create().
		SetWorldSettingID(settingID).
		SetChapterID(latestChapter.ID).
		SetChapterIndex(latestChapter.Order).
		SetGenerationID(codexManualEditGenerationID).
		SetCurrentState(state).
		Save(ctx)
	return err
}

type patchCodexRelationshipRequest struct {
	Description *string `json:"description,omitempty"`
}

func (s *Server) HandlePatchCodexRelationship(w http.ResponseWriter, r *http.Request) {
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
	relationshipID, err := parseIntParam(chi.URLParam(r, "relationship_id"))
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	var req patchCodexRelationshipRequest
	if err := decodeStrictJSONObjectWithLimit(w, r, &req, []string{"description"}, 1<<20); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if req.Description == nil {
		http.Error(w, "relationship patch is empty", http.StatusBadRequest)
		return
	}
	description := strings.TrimSpace(*req.Description)
	if len([]rune(description)) > maxCodexRelationshipDesc {
		http.Error(w, "description is too long", http.StatusBadRequest)
		return
	}
	if !s.generationGuard.acquireMutation(novelID) {
		http.Error(w, "该小说正在生成或修改，请稍后再编辑设定", http.StatusConflict)
		return
	}
	defer s.generationGuard.releaseMutation(novelID)

	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	defer cancel()
	row, err := s.applyCodexRelationshipDescription(ctx, novelID, relationshipID, description)
	if err != nil {
		if ent.IsNotFound(err) {
			http.Error(w, "relationship not found", http.StatusNotFound)
			return
		}
		http.Error(w, "failed to update relationship", http.StatusInternalServerError)
		return
	}
	_ = json.NewEncoder(w).Encode(map[string]any{"item": codexRelationshipViewFromRow(row)})
}

func codexRelationshipViewFromRow(row *ent.Relationship) codexRelationshipView {
	view := codexRelationshipView{
		ID:           strconv.Itoa(row.ID),
		RelationType: row.RelationType,
		Description:  row.Description,
	}
	if row.Edges.Character != nil {
		view.SourceID = strconv.Itoa(row.Edges.Character.ID)
		view.SourceName = row.Edges.Character.Name
	}
	if row.Edges.TargetCharacter != nil {
		view.TargetID = strconv.Itoa(row.Edges.TargetCharacter.ID)
		view.TargetName = row.Edges.TargetCharacter.Name
	}
	return view
}

// upsertManualRelationshipState 把手工修改写成最新章节上的一条关系状态版本，
// 并重建关系缓存，使 librarian 的 ListRelationshipsBeforeChapter 投影读到。
func upsertManualRelationshipState(
	ctx context.Context,
	client *ent.Client,
	novelID int,
	row *ent.Relationship,
	description string,
	active bool,
) error {
	latestChapter, err := latestNovelChapter(ctx, client, novelID)
	if ent.IsNotFound(err) {
		// 没有章节：没有投影边界可写，只能直接改缓存表。
		if active {
			return client.Relationship.UpdateOneID(row.ID).SetDescription(description).Exec(ctx)
		}
		return client.Relationship.DeleteOneID(row.ID).Exec(ctx)
	}
	if err != nil {
		return err
	}
	if row.Edges.Character == nil || row.Edges.TargetCharacter == nil {
		return errors.New("relationship is missing character edges")
	}
	sourceID := row.Edges.Character.ID
	targetID := row.Edges.TargetCharacter.ID
	// 重建缓存只清理 state_versioned=true 的行；先标记，避免遗留旧缓存造成重复关系。
	if !row.StateVersioned {
		if err := client.Relationship.UpdateOneID(row.ID).SetStateVersioned(true).Exec(ctx); err != nil {
			return err
		}
	}
	operation := relationshipstateversion.OperationUpsert
	if !active {
		operation = relationshipstateversion.OperationRemove
	}
	existing, err := client.RelationshipStateVersion.Query().Where(
		relationshipstateversion.SourceCharacterID(sourceID),
		relationshipstateversion.TargetCharacterID(targetID),
		relationshipstateversion.RelationType(row.RelationType),
		relationshipstateversion.ChapterID(latestChapter.ID),
	).Only(ctx)
	if err == nil {
		if _, err := client.RelationshipStateVersion.UpdateOneID(existing.ID).
			SetDescription(description).
			SetActive(active).
			SetOperation(operation).
			SetValid(true).
			SetGenerationID(codexManualEditGenerationID).
			Save(ctx); err != nil {
			return err
		}
	} else if ent.IsNotFound(err) {
		if _, err := client.RelationshipStateVersion.Create().
			SetChapterID(latestChapter.ID).
			SetSourceCharacterID(sourceID).
			SetTargetCharacterID(targetID).
			SetChapterIndex(latestChapter.Order).
			SetGenerationID(codexManualEditGenerationID).
			SetRelationType(row.RelationType).
			SetDescription(description).
			SetActive(active).
			SetOperation(operation).
			Save(ctx); err != nil {
			return err
		}
	} else {
		return err
	}
	return databaseinfra.RebuildRelationshipCache(ctx, client, strconv.Itoa(novelID), sourceID, targetID, row.RelationType)
}

func (s *Server) applyCodexRelationshipDescription(
	ctx context.Context,
	novelID, relationshipID int,
	description string,
) (*ent.Relationship, error) {
	tx, err := s.db.Tx(ctx)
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
	if err := lockGenerationNovel(ctx, txClient, novelID); err != nil {
		return nil, err
	}
	row, err := txClient.Relationship.Query().Where(
		relationship.ID(relationshipID),
		relationship.NovelID(strconv.Itoa(novelID)),
	).WithCharacter().WithTargetCharacter().Only(ctx)
	if err != nil {
		return nil, err
	}
	if err := upsertManualRelationshipState(ctx, txClient, novelID, row, description, true); err != nil {
		return nil, err
	}
	// 重建缓存会换新 ID，因此按关系键重新查询。
	updated, err := txClient.Relationship.Query().Where(
		relationship.NovelID(strconv.Itoa(novelID)),
		relationship.RelationType(row.RelationType),
		relationship.HasCharacterWith(character.ID(row.Edges.Character.ID)),
		relationship.HasTargetCharacterWith(character.ID(row.Edges.TargetCharacter.ID)),
	).WithCharacter().WithTargetCharacter().Only(ctx)
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	committed = true
	return updated, nil
}

func (s *Server) HandleDeleteCodexRelationship(w http.ResponseWriter, r *http.Request) {
	if s.db == nil {
		http.Error(w, "database not configured", http.StatusInternalServerError)
		return
	}
	novelID, err := parseIntParam(chi.URLParam(r, "id"))
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	relationshipID, err := parseIntParam(chi.URLParam(r, "relationship_id"))
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if !s.generationGuard.acquireMutation(novelID) {
		http.Error(w, "该小说正在生成或修改，请稍后再编辑设定", http.StatusConflict)
		return
	}
	defer s.generationGuard.releaseMutation(novelID)

	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	defer cancel()
	if err := s.applyCodexRelationshipDelete(ctx, novelID, relationshipID); err != nil {
		if ent.IsNotFound(err) {
			http.Error(w, "relationship not found", http.StatusNotFound)
			return
		}
		http.Error(w, "failed to delete relationship", http.StatusInternalServerError)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) applyCodexRelationshipDelete(ctx context.Context, novelID, relationshipID int) error {
	tx, err := s.db.Tx(ctx)
	if err != nil {
		return err
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
		}
	}()
	txClient := tx.Client()
	if err := lockGenerationNovel(ctx, txClient, novelID); err != nil {
		return err
	}
	row, err := txClient.Relationship.Query().Where(
		relationship.ID(relationshipID),
		relationship.NovelID(strconv.Itoa(novelID)),
	).WithCharacter().WithTargetCharacter().Only(ctx)
	if err != nil {
		return err
	}
	if err := upsertManualRelationshipState(ctx, txClient, novelID, row, row.Description, false); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	committed = true
	return nil
}

type patchCodexMemoryRequest struct {
	ForeshadowStatus *string `json:"foreshadow_status,omitempty"`
}

// HandlePatchCodexMemory 允许手动标记伏笔为“已回收”或重新打开。
// 只支持 foreshadow 类型记忆：其它记忆没有回收状态语义。
func (s *Server) HandlePatchCodexMemory(w http.ResponseWriter, r *http.Request) {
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
	memoryID, err := parseIntParam(chi.URLParam(r, "memory_id"))
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	var req patchCodexMemoryRequest
	if err := decodeStrictJSONObjectWithLimit(w, r, &req, []string{"foreshadow_status"}, 1<<20); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if req.ForeshadowStatus == nil {
		http.Error(w, "memory patch is empty", http.StatusBadRequest)
		return
	}
	status := strings.TrimSpace(*req.ForeshadowStatus)
	if status != "open" && status != "resolved" {
		http.Error(w, "foreshadow_status must be open or resolved", http.StatusBadRequest)
		return
	}
	if !s.generationGuard.acquireMutation(novelID) {
		http.Error(w, "该小说正在生成或修改，请稍后再编辑设定", http.StatusConflict)
		return
	}
	defer s.generationGuard.releaseMutation(novelID)

	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	defer cancel()
	row, err := s.db.MemoryEntry.Query().Where(
		memoryentry.ID(memoryID),
		memoryentry.NovelID(strconv.Itoa(novelID)),
	).Only(ctx)
	if err != nil {
		if ent.IsNotFound(err) {
			http.Error(w, "memory not found", http.StatusNotFound)
			return
		}
		http.Error(w, "failed to load memory", http.StatusInternalServerError)
		return
	}
	if memoryType, _ := row.Metadata["type"].(string); memoryType != "foreshadow" {
		http.Error(w, "only foreshadow memories support foreshadow_status", http.StatusBadRequest)
		return
	}
	metadata := make(map[string]any, len(row.Metadata)+1)
	for key, value := range row.Metadata {
		metadata[key] = value
	}
	metadata["foreshadow_status"] = status
	updated, err := s.db.MemoryEntry.UpdateOneID(row.ID).SetMetadata(metadata).Save(ctx)
	if err != nil {
		http.Error(w, "failed to update memory", http.StatusInternalServerError)
		return
	}
	view := codexMemoryView{
		ID:               strconv.Itoa(updated.ID),
		Content:          updated.Content,
		ForeshadowStatus: status,
		CreatedAt:        updated.CreatedAt.Format(time.RFC3339),
	}
	if value, ok := updated.Metadata["type"].(string); ok {
		view.Type = value
	}
	_ = json.NewEncoder(w).Encode(map[string]any{"item": view})
}

func (s *Server) HandleDeleteCodexMemory(w http.ResponseWriter, r *http.Request) {
	if s.db == nil {
		http.Error(w, "database not configured", http.StatusInternalServerError)
		return
	}
	novelID, err := parseIntParam(chi.URLParam(r, "id"))
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	memoryID, err := parseIntParam(chi.URLParam(r, "memory_id"))
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if !s.generationGuard.acquireMutation(novelID) {
		http.Error(w, "该小说正在生成或修改，请稍后再编辑设定", http.StatusConflict)
		return
	}
	defer s.generationGuard.releaseMutation(novelID)

	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	defer cancel()
	affected, err := s.db.MemoryEntry.Delete().Where(
		memoryentry.ID(memoryID),
		memoryentry.NovelID(strconv.Itoa(novelID)),
	).Exec(ctx)
	if err != nil {
		http.Error(w, "failed to delete memory", http.StatusInternalServerError)
		return
	}
	if affected == 0 {
		http.Error(w, "memory not found", http.StatusNotFound)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
