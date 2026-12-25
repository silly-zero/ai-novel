package agents

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	domain "github.com/ai-novel/studio/internal/domain/novel"
)

const (
	maxCharacterTextRunes  = 2000
	maxCharacterStateRunes = 1000
	maxCharacterAliases    = 8
	maxCharacterAliasRunes = 30
)

// normalizeCharacterAliases 去空白、去重、去空项并保持顺序。
func normalizeCharacterAliases(aliases []string) []string {
	if len(aliases) == 0 {
		return nil
	}
	result := make([]string, 0, len(aliases))
	seen := make(map[string]struct{}, len(aliases))
	for _, alias := range aliases {
		alias = strings.TrimSpace(alias)
		if alias == "" {
			continue
		}
		if _, exists := seen[alias]; exists {
			continue
		}
		seen[alias] = struct{}{}
		result = append(result, alias)
	}
	return result
}

func isCharacterStructuredFailure(err error) bool {
	var structuredErr *structuredResponseError
	return errors.As(err, &structuredErr)
}

func decodeCharacterExtraction(candidate []byte) (CharacterExtraction, error) {
	trimmed := bytes.TrimSpace(candidate)
	if len(trimmed) == 0 {
		return CharacterExtraction{}, fmt.Errorf("response is empty")
	}
	if bytes.Equal(trimmed, []byte("null")) {
		return CharacterExtraction{}, fmt.Errorf("character extraction must not be null")
	}
	if trimmed[0] == '[' {
		var updates []CharacterUpdate
		if err := json.Unmarshal(trimmed, &updates); err != nil {
			return CharacterExtraction{}, err
		}
		if updates == nil {
			return CharacterExtraction{}, fmt.Errorf("character array must not be null")
		}
		return CharacterExtraction{Characters: updates}, nil
	}

	var raw map[string]json.RawMessage
	if err := json.Unmarshal(trimmed, &raw); err != nil {
		return CharacterExtraction{}, err
	}
	charactersJSON, hasCharacters := raw["characters"]
	relationshipsJSON, hasRelationships := raw["relationships"]
	if !hasCharacters && !hasRelationships {
		return CharacterExtraction{}, fmt.Errorf("characters or relationships is required")
	}

	var extracted CharacterExtraction
	if hasCharacters {
		if bytes.Equal(bytes.TrimSpace(charactersJSON), []byte("null")) {
			return CharacterExtraction{}, fmt.Errorf("characters must be an array")
		}
		if err := json.Unmarshal(charactersJSON, &extracted.Characters); err != nil {
			return CharacterExtraction{}, fmt.Errorf("characters must be an array: %w", err)
		}
	}
	if hasRelationships {
		if bytes.Equal(bytes.TrimSpace(relationshipsJSON), []byte("null")) {
			return CharacterExtraction{}, fmt.Errorf("relationships must be an array")
		}
		if err := json.Unmarshal(relationshipsJSON, &extracted.Relationships); err != nil {
			return CharacterExtraction{}, fmt.Errorf("relationships must be an array: %w", err)
		}
	}
	return extracted, nil
}

func validateCharacterExtraction(extracted *CharacterExtraction) error {
	for index := range extracted.Characters {
		character := &extracted.Characters[index]
		character.Name = strings.TrimSpace(character.Name)
		character.Gender = strings.TrimSpace(character.Gender)
		character.Appearance = strings.TrimSpace(character.Appearance)
		character.Personality = strings.TrimSpace(character.Personality)
		character.Background = strings.TrimSpace(character.Background)
		character.CurrentStatus = strings.TrimSpace(character.CurrentStatus)
		if character.Name == "" {
			return fmt.Errorf("characters[%d].name must not be blank", index)
		}
		character.Aliases = normalizeCharacterAliases(character.Aliases)
		if len(character.Aliases) > maxCharacterAliases {
			return fmt.Errorf("characters[%d].aliases must contain at most %d items", index, maxCharacterAliases)
		}
		for aliasIndex, alias := range character.Aliases {
			if len([]rune(alias)) > maxCharacterAliasRunes {
				return fmt.Errorf("characters[%d].aliases[%d] exceeds %d characters", index, aliasIndex, maxCharacterAliasRunes)
			}
		}
		if character.CurrentStatus == "" {
			return fmt.Errorf("characters[%d].current_status must not be blank", index)
		}
		for fieldName, value := range map[string]string{
			"gender":         character.Gender,
			"appearance":     character.Appearance,
			"personality":    character.Personality,
			"background":     character.Background,
			"current_status": character.CurrentStatus,
		} {
			limit := maxCharacterTextRunes
			if fieldName == "current_status" {
				limit = maxCharacterStateRunes
			}
			if len([]rune(value)) > limit {
				return fmt.Errorf("characters[%d].%s exceeds %d characters", index, fieldName, limit)
			}
		}
	}
	for index := range extracted.Relationships {
		relation := &extracted.Relationships[index]
		relation.Source = strings.TrimSpace(relation.Source)
		relation.Target = strings.TrimSpace(relation.Target)
		relation.RelationType = strings.TrimSpace(relation.RelationType)
		relation.Description = strings.TrimSpace(relation.Description)
		if relation.Operation == "" {
			relation.Operation = domain.RelationshipOperationUpsert
		}
		if relation.Operation != domain.RelationshipOperationUpsert && relation.Operation != domain.RelationshipOperationRemove {
			return fmt.Errorf("relationships[%d].operation must be upsert or remove", index)
		}
		if relation.Source == "" {
			return fmt.Errorf("relationships[%d].source must not be blank", index)
		}
		if relation.Target == "" {
			return fmt.Errorf("relationships[%d].target must not be blank", index)
		}
		if relation.RelationType == "" {
			return fmt.Errorf("relationships[%d].relation_type must not be blank", index)
		}
	}
	return nil
}

type CharacterAgent struct {
	llm  LLMService
	repo domain.CharacterRepository
}

func NewCharacterAgent(llm LLMService, repo domain.CharacterRepository) *CharacterAgent {
	return &CharacterAgent{
		llm:  llm,
		repo: repo,
	}
}

func (a *CharacterAgent) Role() AgentRole {
	return RoleCharacter
}

// CharacterUpdate 结构化输出
type CharacterUpdate struct {
	Name             string   `json:"name"`
	Gender           string   `json:"gender"`
	Age              int      `json:"age"`
	Appearance       string   `json:"appearance"`
	Personality      string   `json:"personality"`
	Background       string   `json:"background"`
	CurrentStatus    string   `json:"current_status"`
	Aliases          []string `json:"aliases"`
	IdentityEvidence string   `json:"identity_evidence"`
	StaticEvidence   string   `json:"static_evidence"`
	StateEvidence    string   `json:"state_evidence"`
}

type RelationshipUpdate struct {
	Source       string                       `json:"source"`
	Target       string                       `json:"target"`
	RelationType string                       `json:"relation_type"`
	Description  string                       `json:"description"`
	Operation    domain.RelationshipOperation `json:"operation"`
	Evidence     string                       `json:"evidence"`
}

type CharacterExtraction struct {
	Characters    []CharacterUpdate    `json:"characters"`
	Relationships []RelationshipUpdate `json:"relationships"`
}

func validateCharacterExtractionForDraft(
	extracted *CharacterExtraction,
	existing []*domain.Character,
	draft string,
	evidenceSources ...string,
) error {
	if err := validateCharacterExtraction(extracted); err != nil {
		return err
	}
	containsEvidence := func(evidence string) bool {
		evidence = strings.TrimSpace(evidence)
		if evidence == "" {
			return false
		}
		if strings.Contains(draft, evidence) {
			return true
		}
		for _, source := range evidenceSources {
			if strings.Contains(source, evidence) {
				return true
			}
		}
		// 容错：允许标点/空白差异，仍要求正文可溯源。
		if normalizedContains(draft, evidence) {
			return true
		}
		for _, source := range evidenceSources {
			if normalizedContains(source, evidence) {
				return true
			}
		}
		return false
	}
	checkEvidence := func(field, evidence string, required bool) error {
		evidence = strings.TrimSpace(evidence)
		if evidence == "" {
			if required {
				return fmt.Errorf("%s must not be blank", field)
			}
			return nil
		}
		if len([]rune(evidence)) > maxLedgerEvidenceRunes {
			return fmt.Errorf("%s exceeds %d characters", field, maxLedgerEvidenceRunes)
		}
		if !containsEvidence(evidence) {
			return fmt.Errorf("%s must be an exact draft substring", field)
		}
		return nil
	}
	existingByName := make(map[string]*domain.Character, len(existing))
	for _, character := range existing {
		existingByName[strings.TrimSpace(character.Name)] = character
	}
	for index := range extracted.Characters {
		update := &extracted.Characters[index]
		if err := checkEvidence(fmt.Sprintf("characters[%d].identity_evidence", index), update.IdentityEvidence, true); err != nil {
			return err
		}
		existingCharacter := existingByName[update.Name]
		hasStaticUpdate := update.Gender != "" || update.Age != 0 || update.Appearance != "" || update.Personality != "" || update.Background != ""
		staticRequired := (existingCharacter == nil && hasStaticUpdate) ||
			(existingCharacter != nil && strings.TrimSpace(existingCharacter.Gender) == "" && update.Gender != "") ||
			(existingCharacter != nil && existingCharacter.Age == 0 && update.Age != 0) ||
			(existingCharacter != nil && strings.TrimSpace(existingCharacter.Appearance) == "" && update.Appearance != "") ||
			(existingCharacter != nil && strings.TrimSpace(existingCharacter.Personality) == "" && update.Personality != "") ||
			(existingCharacter != nil && strings.TrimSpace(existingCharacter.Background) == "" && update.Background != "")
		if staticRequired {
			// 静态字段缺少可溯源证据时，丢弃静态字段而不是让整段抽取失败：
			// 角色仍保留 current_status（有 state_evidence 校验），避免人物记忆整段丢失。
			// 实测模型常给新角色填静态字段却漏写 static_evidence，因此这里做容错降级。
			if err := checkEvidence(fmt.Sprintf("characters[%d].static_evidence", index), update.StaticEvidence, true); err != nil {
				update.Gender = ""
				update.Age = 0
				update.Appearance = ""
				update.Personality = ""
				update.Background = ""
				update.StaticEvidence = ""
			}
		} else if strings.TrimSpace(update.StaticEvidence) != "" {
			// 静态字段不是必填时，若模型仍给了证据，校验其可溯源；不可溯源就忽略该证据（静态字段本身不依赖它）。
			if err := checkEvidence(fmt.Sprintf("characters[%d].static_evidence", index), update.StaticEvidence, false); err != nil {
				update.StaticEvidence = ""
			}
		}
		if err := checkEvidence(fmt.Sprintf("characters[%d].state_evidence", index), update.StateEvidence, true); err != nil {
			return err
		}
	}
	for index := range extracted.Relationships {
		if err := checkEvidence(fmt.Sprintf("relationships[%d].evidence", index), extracted.Relationships[index].Evidence, true); err != nil {
			return err
		}
	}
	return nil
}

func (a *CharacterAgent) Run(ctx context.Context, state *GenerationState) (*GenerationState, error) {
	ref := domain.ChapterStateRef{
		NovelID:      state.NovelID,
		ChapterID:    state.ChapterID,
		ChapterIndex: state.ChapterIndex,
		GenerationID: state.GenerationID,
	}
	ref.Normalize()
	if err := ref.Validate(); err != nil {
		return state, fmt.Errorf("character chapter state: %w", err)
	}
	// 1. 获取当前章节之前的所有角色档案 (用于提供给 LLM 参考)
	existingChars, err := a.repo.ListCharactersBeforeChapter(ctx, ref.NovelID, ref.ChapterIndex)
	if err != nil {
		return state, fmt.Errorf("list existing characters: %w", err)
	}
	existingRelationships, err := a.repo.ListRelationshipsBeforeChapter(ctx, ref.NovelID, ref.ChapterIndex)
	if err != nil {
		return state, fmt.Errorf("list existing relationships: %w", err)
	}
	var charContext strings.Builder
	charContext.WriteString("【现有角色账本】\n")
	for _, c := range existingChars {
		fmt.Fprintf(&charContext,
			"- %s: 静态档案(性别:%s, 年龄:%d, 外貌:%s, 性格:%s, 背景:%s); 当前状态:%s\n",
			c.Name, c.Gender, c.Age, c.Appearance, c.Personality, c.Background, c.CurrentStatus,
		)
	}
	charContext.WriteString("\n【当前章之前的角色关系】\n")
	for _, relationship := range existingRelationships {
		if relationship == nil || relationship.SourceCharacter == nil || relationship.TargetCharacter == nil {
			continue
		}
		fmt.Fprintf(
			&charContext,
			"- %s --(%s)--> %s：%s\n",
			relationship.SourceCharacter.Name,
			relationship.RelationType,
			relationship.TargetCharacter.Name,
			relationship.Description,
		)
	}

	systemPrompt := promptText(characterExtractPrompt)

	// 按段抽取并合并：避免整章长输入下非推理模型遗漏或改写证据，单段失败不拖垮整章。
	segments := splitExtractionSegments(state.Draft, worldExtractSegmentRunes, worldExtractMaxSegments)
	if len(segments) == 0 {
		// 正文为空时仍执行一次抽取（保持“空章也走一次分析”的既有行为）。
		segments = []string{""}
	}
	var merged CharacterExtraction
	var firstErr error
	extractedAny := false
	diagnostic := worldDiagnosticHook
	// 段间并发：各段抽取互不依赖，结果按段序回收后再合并，保证后段状态覆盖前段的语义不变。
	extractedBySegment := make([]CharacterExtraction, len(segments))
	errsBySegment := make([]error, len(segments))
	var wg sync.WaitGroup
	for index, segment := range segments {
		index, segment := index, segment
		wg.Add(1)
		go func() {
			defer wg.Done()
			userPrompt := fmt.Sprintf("%s\n\n【本章正文片段】\n%s\n\n请分析并输出该片段的角色账本更新结果：", charContext.String(), segment)
			started := time.Now()
			extracted, extractErr := generateStructuredObjectResponse(
				ctx,
				a.llm,
				"character",
				systemPrompt,
				userPrompt,
				decodeCharacterExtraction,
				func(extracted *CharacterExtraction) error {
					return validateCharacterExtractionForDraft(extracted, existingChars, state.Draft, segment)
				},
			)
			if diagnostic != nil {
				diagnostic(fmt.Sprintf("character segment %d/%d runes=%d elapsed=%s err=%v", index+1, len(segments), len([]rune(segment)), time.Since(started), extractErr))
			}
			extractedBySegment[index] = extracted
			errsBySegment[index] = extractErr
		}()
	}
	wg.Wait()
	for index := range segments {
		if errsBySegment[index] != nil {
			if firstErr == nil {
				firstErr = errsBySegment[index]
			}
			continue
		}
		merged = mergeCharacterExtraction(merged, extractedBySegment[index])
		extractedAny = true
	}
	if !extractedAny {
		if isCharacterStructuredFailure(firstErr) {
			state.DerivedDegradedReason = "character structured extraction failed after repair"
			return state, nil
		}
		if firstErr != nil {
			return state, firstErr
		}
		return state, nil
	}
	extracted := merged

	extractedNames := make(map[string]struct{}, len(extracted.Characters))
	for _, update := range extracted.Characters {
		extractedNames[update.Name] = struct{}{}
	}
	existingRelationshipCharacters := make(map[string]*domain.Character)
	for _, rel := range extracted.Relationships {
		for _, name := range []string{rel.Source, rel.Target} {
			if _, exists := extractedNames[name]; exists {
				continue
			}
			if existingRelationshipCharacters[name] != nil {
				continue
			}
			character, err := a.repo.FindByName(ctx, ref.NovelID, name)
			if err != nil {
				return state, fmt.Errorf("resolve relationship character %q: %w", name, err)
			}
			existingRelationshipCharacters[name] = character
		}
	}

	characterSnapshots := make([]*domain.Character, 0, len(extracted.Characters))
	for _, update := range extracted.Characters {
		characterSnapshots = append(characterSnapshots, &domain.Character{
			Name:          update.Name,
			Gender:        update.Gender,
			Age:           update.Age,
			Appearance:    update.Appearance,
			Personality:   update.Personality,
			Background:    update.Background,
			CurrentStatus: update.CurrentStatus,
			Aliases:       update.Aliases,
		})
	}
	canonicalCharacters, err := a.repo.ReplaceChapterCharacters(ctx, ref, characterSnapshots)
	if err != nil {
		return state, fmt.Errorf("replace chapter character states: %w", err)
	}
	nameToChar := make(map[string]*domain.Character, len(canonicalCharacters))
	for _, character := range canonicalCharacters {
		nameToChar[character.Name] = character
	}

	relationshipChanges := make([]domain.RelationshipChange, 0, len(extracted.Relationships))
	for _, rel := range extracted.Relationships {
		sourceChar := nameToChar[rel.Source]
		if sourceChar == nil {
			sourceChar = existingRelationshipCharacters[rel.Source]
		}

		targetChar := nameToChar[rel.Target]
		if targetChar == nil {
			targetChar = existingRelationshipCharacters[rel.Target]
		}
		if sourceChar == nil || targetChar == nil {
			return state, fmt.Errorf("relationship %q -> %q has unresolved endpoint", rel.Source, rel.Target)
		}
		relationshipChanges = append(relationshipChanges, domain.RelationshipChange{
			SourceCharacter: sourceChar,
			TargetCharacter: targetChar,
			RelationType:    rel.RelationType,
			Description:     rel.Description,
			Operation:       rel.Operation,
		})
	}
	if _, err := a.repo.ReplaceChapterRelationships(ctx, ref, relationshipChanges); err != nil {
		return state, fmt.Errorf("replace chapter relationships: %w", err)
	}
	return state, nil
}

// mergeCharacterExtraction 合并多段抽取结果：角色按 name 去重（后段状态覆盖、缺失静态字段补全），
// 关系按 source+target+type+operation 去重。
func mergeCharacterExtraction(merged, next CharacterExtraction) CharacterExtraction {
	characterIndex := make(map[string]int, len(merged.Characters)+len(next.Characters))
	for i, c := range merged.Characters {
		characterIndex[strings.TrimSpace(c.Name)] = i
	}
	for _, c := range next.Characters {
		name := strings.TrimSpace(c.Name)
		if name == "" {
			continue
		}
		if pos, ok := characterIndex[name]; ok {
			existing := &merged.Characters[pos]
			if c.CurrentStatus != "" {
				existing.CurrentStatus = c.CurrentStatus
				existing.StateEvidence = c.StateEvidence
			}
			if len(c.Aliases) > 0 {
				combined := append(append([]string(nil), existing.Aliases...), c.Aliases...)
				existing.Aliases = normalizeCharacterAliases(combined)
			}
			if existing.Gender == "" {
				existing.Gender = c.Gender
			}
			if existing.Age == 0 {
				existing.Age = c.Age
			}
			if existing.Appearance == "" {
				existing.Appearance = c.Appearance
			}
			if existing.Personality == "" {
				existing.Personality = c.Personality
			}
			if existing.Background == "" {
				existing.Background = c.Background
			}
			continue
		}
		characterIndex[name] = len(merged.Characters)
		merged.Characters = append(merged.Characters, c)
	}
	relationshipIndex := make(map[string]int, len(merged.Relationships)+len(next.Relationships))
	for i, r := range merged.Relationships {
		relationshipIndex[relationshipKey(r)] = i
	}
	for _, r := range next.Relationships {
		key := relationshipKey(r)
		// 仓库按 (source,target,relation_type) 唯一，忽略 operation；同键以后段为准（覆盖前段）。
		if pos, ok := relationshipIndex[key]; ok {
			merged.Relationships[pos] = r
			continue
		}
		relationshipIndex[key] = len(merged.Relationships)
		merged.Relationships = append(merged.Relationships, r)
	}
	return merged
}

// relationshipKey 与仓库去重键一致：source + target + relation_type（忽略 operation）。
func relationshipKey(r RelationshipUpdate) string {
	return strings.TrimSpace(r.Source) + "\x00" + strings.TrimSpace(r.Target) + "\x00" + strings.TrimSpace(r.RelationType)
}
