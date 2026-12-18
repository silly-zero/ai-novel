package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"entgo.io/ent/dialect/sql"
	"github.com/ai-novel/studio/ent"
	"github.com/ai-novel/studio/ent/character"
	"github.com/ai-novel/studio/ent/relationship"
	"github.com/ai-novel/studio/ent/relationshipstateversion"
	"github.com/ai-novel/studio/ent/worldsetting"
	databaseinfra "github.com/ai-novel/studio/internal/infrastructure/database"
	"github.com/go-chi/chi/v5"
)

// 设定集手动新增：模型漏抽角色/世界观/关系时，用户可以手工补录。
// 与 PATCH 一样，当前状态/关系通过最新章节上的状态版本写入，保证下一次生成能投影读到。

const codexDefaultWorldCategory = "其他"

type createCodexCharacterRequest struct {
	Name          *string `json:"name,omitempty"`
	Gender        *string `json:"gender,omitempty"`
	Age           *int    `json:"age,omitempty"`
	Appearance    *string `json:"appearance,omitempty"`
	Personality   *string `json:"personality,omitempty"`
	Background    *string `json:"background,omitempty"`
	CurrentStatus *string `json:"current_status,omitempty"`
}

func (s *Server) HandleCreateCodexCharacter(w http.ResponseWriter, r *http.Request) {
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
	var req createCodexCharacterRequest
	if err := decodeStrictJSONObjectWithLimit(w, r, &req, []string{
		"name", "gender", "age", "appearance", "personality", "background", "current_status",
	}, 1<<20); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if req.Name == nil || strings.TrimSpace(*req.Name) == "" {
		http.Error(w, "name must not be blank", http.StatusBadRequest)
		return
	}
	patchView := patchCodexCharacterRequest{
		Name:          req.Name,
		Gender:        req.Gender,
		Age:           req.Age,
		Appearance:    req.Appearance,
		Personality:   req.Personality,
		Background:    req.Background,
		CurrentStatus: req.CurrentStatus,
	}
	if err := validateCodexCharacterPatch(&patchView); err != nil {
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
	created, err := s.applyCodexCharacterCreate(ctx, novelID, &req)
	if err != nil {
		if errors.Is(err, errCodexDuplicateName) {
			http.Error(w, "character name already exists", http.StatusConflict)
			return
		}
		if ent.IsNotFound(err) {
			http.Error(w, "novel not found", http.StatusNotFound)
			return
		}
		http.Error(w, "failed to create character", http.StatusInternalServerError)
		return
	}
	w.WriteHeader(http.StatusCreated)
	_ = json.NewEncoder(w).Encode(map[string]any{"item": codexCharacterViewFromRow(created)})
}

func (s *Server) applyCodexCharacterCreate(
	ctx context.Context,
	novelID int,
	req *createCodexCharacterRequest,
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
	name := strings.TrimSpace(*req.Name)
	conflict, err := txClient.Character.Query().Where(
		character.NovelID(strconv.Itoa(novelID)),
		character.Name(name),
	).Exist(ctx)
	if err != nil {
		return nil, err
	}
	if conflict {
		return nil, errCodexDuplicateName
	}
	create := txClient.Character.Create().
		SetNovelID(strconv.Itoa(novelID)).
		SetName(name)
	if req.Gender != nil {
		create.SetGender(strings.TrimSpace(*req.Gender))
	}
	if req.Age != nil {
		create.SetAge(*req.Age)
	}
	if req.Appearance != nil {
		create.SetAppearance(strings.TrimSpace(*req.Appearance))
	}
	if req.Personality != nil {
		create.SetPersonality(strings.TrimSpace(*req.Personality))
	}
	if req.Background != nil {
		create.SetBackground(strings.TrimSpace(*req.Background))
	}
	status := ""
	if req.CurrentStatus != nil {
		status = strings.TrimSpace(*req.CurrentStatus)
		create.SetCurrentStatus(status)
	}
	row, err := create.Save(ctx)
	if err != nil {
		return nil, err
	}
	if status != "" {
		if err := writeManualCharacterStatus(ctx, txClient, novelID, row.ID, status); err != nil {
			return nil, err
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	committed = true
	return row, nil
}

type createCodexWorldRequest struct {
	Category     *string `json:"category,omitempty"`
	Name         *string `json:"name,omitempty"`
	Description  *string `json:"description,omitempty"`
	CurrentState *string `json:"current_state,omitempty"`
}

func (s *Server) HandleCreateCodexWorldSetting(w http.ResponseWriter, r *http.Request) {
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
	var req createCodexWorldRequest
	if err := decodeStrictJSONObjectWithLimit(w, r, &req, []string{
		"category", "name", "description", "current_state",
	}, 1<<20); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if req.Name == nil || strings.TrimSpace(*req.Name) == "" {
		http.Error(w, "name must not be blank", http.StatusBadRequest)
		return
	}
	patchView := patchCodexWorldRequest{
		Category:     req.Category,
		Name:         req.Name,
		Description:  req.Description,
		CurrentState: req.CurrentState,
	}
	if err := validateCodexWorldPatch(&patchView); err != nil {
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
	created, err := s.applyCodexWorldCreate(ctx, novelID, &req)
	if err != nil {
		if errors.Is(err, errCodexDuplicateName) {
			http.Error(w, "world setting name already exists", http.StatusConflict)
			return
		}
		if ent.IsNotFound(err) {
			http.Error(w, "novel not found", http.StatusNotFound)
			return
		}
		http.Error(w, "failed to create world setting", http.StatusInternalServerError)
		return
	}
	w.WriteHeader(http.StatusCreated)
	_ = json.NewEncoder(w).Encode(map[string]any{"item": codexWorldViewFromRow(created)})
}

func (s *Server) applyCodexWorldCreate(
	ctx context.Context,
	novelID int,
	req *createCodexWorldRequest,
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
	name := strings.TrimSpace(*req.Name)
	conflict, err := txClient.WorldSetting.Query().Where(
		worldsetting.NovelID(strconv.Itoa(novelID)),
		worldsetting.Name(name),
	).Exist(ctx)
	if err != nil {
		return nil, err
	}
	if conflict {
		return nil, errCodexDuplicateName
	}
	category := codexDefaultWorldCategory
	if req.Category != nil && strings.TrimSpace(*req.Category) != "" {
		category = strings.TrimSpace(*req.Category)
	}
	create := txClient.WorldSetting.Create().
		SetNovelID(strconv.Itoa(novelID)).
		SetCategory(category).
		SetName(name)
	if req.Description != nil {
		create.SetDescription(strings.TrimSpace(*req.Description))
	}
	state := ""
	if req.CurrentState != nil {
		state = strings.TrimSpace(*req.CurrentState)
		create.SetCurrentState(state)
	}
	row, err := create.Save(ctx)
	if err != nil {
		return nil, err
	}
	if state != "" {
		if err := writeManualWorldState(ctx, txClient, novelID, row.ID, state); err != nil {
			return nil, err
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	committed = true
	return row, nil
}

type createCodexRelationshipRequest struct {
	SourceCharacterID *int    `json:"source_character_id,omitempty"`
	TargetCharacterID *int    `json:"target_character_id,omitempty"`
	RelationType      *string `json:"relation_type,omitempty"`
	Description       *string `json:"description,omitempty"`
}

func (s *Server) HandleCreateCodexRelationship(w http.ResponseWriter, r *http.Request) {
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
	var req createCodexRelationshipRequest
	if err := decodeStrictJSONObjectWithLimit(w, r, &req, []string{
		"source_character_id", "target_character_id", "relation_type", "description",
	}, 1<<20); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if req.SourceCharacterID == nil || *req.SourceCharacterID <= 0 ||
		req.TargetCharacterID == nil || *req.TargetCharacterID <= 0 {
		http.Error(w, "source_character_id and target_character_id must be positive integers", http.StatusBadRequest)
		return
	}
	if *req.SourceCharacterID == *req.TargetCharacterID {
		http.Error(w, "source and target character must be different", http.StatusBadRequest)
		return
	}
	if req.RelationType == nil || strings.TrimSpace(*req.RelationType) == "" {
		http.Error(w, "relation_type must not be blank", http.StatusBadRequest)
		return
	}
	relationType := strings.TrimSpace(*req.RelationType)
	if len([]rune(relationType)) > maxCodexRelationshipTypeRunes {
		http.Error(w, "relation_type is too long", http.StatusBadRequest)
		return
	}
	description := ""
	if req.Description != nil {
		description = strings.TrimSpace(*req.Description)
	}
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
	created, err := s.applyCodexRelationshipCreate(ctx, novelID, *req.SourceCharacterID, *req.TargetCharacterID, relationType, description)
	if err != nil {
		switch {
		case errors.Is(err, errCodexRelationshipExists):
			http.Error(w, "relationship already exists", http.StatusConflict)
		case errors.Is(err, errCodexCharacterNotFound):
			http.Error(w, "character not found", http.StatusNotFound)
		case ent.IsNotFound(err):
			http.Error(w, "novel not found", http.StatusNotFound)
		default:
			http.Error(w, "failed to create relationship", http.StatusInternalServerError)
		}
		return
	}
	w.WriteHeader(http.StatusCreated)
	_ = json.NewEncoder(w).Encode(map[string]any{"item": codexRelationshipViewFromRow(created)})
}

const maxCodexRelationshipTypeRunes = 100

var (
	errCodexRelationshipExists = errors.New("codex relationship already exists")
	errCodexCharacterNotFound  = errors.New("codex character not found")
)

func (s *Server) applyCodexRelationshipCreate(
	ctx context.Context,
	novelID, sourceID, targetID int,
	relationType, description string,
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
	novelKey := strconv.Itoa(novelID)
	source, err := txClient.Character.Query().Where(character.ID(sourceID), character.NovelID(novelKey)).Only(ctx)
	if ent.IsNotFound(err) {
		return nil, errCodexCharacterNotFound
	}
	if err != nil {
		return nil, err
	}
	target, err := txClient.Character.Query().Where(character.ID(targetID), character.NovelID(novelKey)).Only(ctx)
	if ent.IsNotFound(err) {
		return nil, errCodexCharacterNotFound
	}
	if err != nil {
		return nil, err
	}

	// 已存在相同 (source, target, relation_type) 的关系时拒绝，避免重复行。
	exists, err := txClient.Relationship.Query().Where(
		relationship.NovelID(novelKey),
		relationship.RelationType(relationType),
		relationship.HasCharacterWith(character.ID(sourceID)),
		relationship.HasTargetCharacterWith(character.ID(targetID)),
	).Exist(ctx)
	if err != nil {
		return nil, err
	}
	if exists {
		return nil, errCodexRelationshipExists
	}
	// 已删除但保留历史版本的关系：同一键上存在有效版本时同样视为重复。
	latestChapter, latestErr := latestNovelChapter(ctx, txClient, novelID)
	if latestErr == nil {
		activeVersion, versionErr := txClient.RelationshipStateVersion.Query().Where(
			relationshipstateversion.SourceCharacterID(sourceID),
			relationshipstateversion.TargetCharacterID(targetID),
			relationshipstateversion.RelationType(relationType),
			relationshipstateversion.ChapterIndexLTE(latestChapter.Order),
			relationshipstateversion.Valid(true),
		).Order(
			relationshipstateversion.ByChapterIndex(sql.OrderDesc()),
			relationshipstateversion.ByID(sql.OrderDesc()),
		).First(ctx)
		if versionErr == nil && activeVersion.Active {
			return nil, errCodexRelationshipExists
		}
		if versionErr != nil && !ent.IsNotFound(versionErr) {
			return nil, versionErr
		}
	} else if !ent.IsNotFound(latestErr) {
		return nil, latestErr
	}

	if latestErr != nil && ent.IsNotFound(latestErr) {
		// 还没有章节：没有投影边界可写，直接创建缓存行（与 upsertManualRelationshipState 的无章节分支一致）。
		row, createErr := txClient.Relationship.Create().
			SetNovelID(novelKey).
			SetRelationType(relationType).
			SetDescription(description).
			SetCharacterID(sourceID).
			SetTargetCharacterID(targetID).
			Save(ctx)
		if createErr != nil {
			return nil, createErr
		}
		if err := tx.Commit(); err != nil {
			return nil, err
		}
		committed = true
		row.Edges.Character = source
		row.Edges.TargetCharacter = target
		return row, nil
	}

	// 写入最新章节上的一条 upsert 状态版本，再重建关系缓存，使 librarian 投影能读到。
	if _, err := txClient.RelationshipStateVersion.Create().
		SetChapterID(latestChapter.ID).
		SetSourceCharacterID(sourceID).
		SetTargetCharacterID(targetID).
		SetChapterIndex(latestChapter.Order).
		SetGenerationID(codexManualEditGenerationID).
		SetRelationType(relationType).
		SetDescription(description).
		SetActive(true).
		SetOperation(relationshipstateversion.OperationUpsert).
		Save(ctx); err != nil {
		return nil, err
	}
	if err := databaseinfra.RebuildRelationshipCache(ctx, txClient, novelKey, sourceID, targetID, relationType); err != nil {
		return nil, err
	}
	// 重建缓存会换新 ID，按关系键重新查询。
	updated, err := txClient.Relationship.Query().Where(
		relationship.NovelID(novelKey),
		relationship.RelationType(relationType),
		relationship.HasCharacterWith(character.ID(sourceID)),
		relationship.HasTargetCharacterWith(character.ID(targetID)),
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
