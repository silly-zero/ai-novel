package agents

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode"

	domain "github.com/ai-novel/studio/internal/domain/novel"
)

const (
	maxWorldDescriptionRunes = 2000
	maxWorldStateRunes       = 1000

	// worldExtractSegmentRunes 是世界观抽取时单次送入模型的正文长度上限。
	// 非推理模型在整章长输入下容易“偷懒”直接返回空数组 []，按段抽取能稳定召回。
	worldExtractSegmentRunes = 1800
	// worldExtractMaxSegments 是单章最多拆分的抽取段数，避免超长章无限切分。
	worldExtractMaxSegments = 6
)

// worldDiagnosticHook 记录每段世界观抽取耗时，便于观察派生进度（默认关闭，生产在 server 启动时接入）。
var worldDiagnosticHook func(string)

// normalizeEvidenceText 去掉空白与标点，用于容错比对证据是否出自正文。
func normalizeEvidenceText(value string) string {
	var builder strings.Builder
	builder.Grow(len(value))
	for _, r := range value {
		if unicode.IsSpace(r) || unicode.IsPunct(r) || unicode.IsSymbol(r) {
			continue
		}
		builder.WriteRune(r)
	}
	return builder.String()
}

// normalizedContains 判断 evidence 去空白标点后是否出现在 draft 中。
func normalizedContains(draft, evidence string) bool {
	normalizedEvidence := normalizeEvidenceText(evidence)
	if normalizedEvidence == "" {
		return false
	}
	return strings.Contains(normalizeEvidenceText(draft), normalizedEvidence)
}

func isWorldStructuredFailure(err error) bool {
	var structuredErr *structuredResponseError
	return errors.As(err, &structuredErr)
}

func validateWorldSettingUpdates(updates *[]WorldSettingUpdate) error {
	if *updates == nil {
		return fmt.Errorf("world setting array must not be null")
	}
	for index := range *updates {
		update := &(*updates)[index]
		update.Category = strings.TrimSpace(update.Category)
		update.Name = strings.TrimSpace(update.Name)
		update.Description = strings.TrimSpace(update.Description)
		update.CurrentState = strings.TrimSpace(update.CurrentState)
		if update.Category == "" {
			return fmt.Errorf("world_settings[%d].category must not be blank", index)
		}
		if update.Name == "" {
			return fmt.Errorf("world_settings[%d].name must not be blank", index)
		}
		if update.CurrentState == "" {
			return fmt.Errorf("world_settings[%d].current_state must not be blank", index)
		}
		if len([]rune(update.Description)) > maxWorldDescriptionRunes {
			return fmt.Errorf("world_settings[%d].description exceeds %d characters", index, maxWorldDescriptionRunes)
		}
		if len([]rune(update.CurrentState)) > maxWorldStateRunes {
			return fmt.Errorf("world_settings[%d].current_state exceeds %d characters", index, maxWorldStateRunes)
		}
	}
	return nil
}

func validateWorldSettingUpdatesForExisting(
	existingSettings []*domain.WorldSetting,
) func(*[]WorldSettingUpdate) error {
	existingDescriptions := make(map[string]string, len(existingSettings))
	for _, setting := range existingSettings {
		existingDescriptions[strings.TrimSpace(setting.Name)] = strings.TrimSpace(setting.Description)
	}
	return func(updates *[]WorldSettingUpdate) error {
		if err := validateWorldSettingUpdates(updates); err != nil {
			return err
		}
		for index, update := range *updates {
			description, exists := existingDescriptions[update.Name]
			if (!exists || description == "") && update.Description == "" {
				return fmt.Errorf("world_settings[%d].description must not be blank for a new or incomplete setting", index)
			}
		}
		return nil
	}
}

func validateWorldSettingUpdatesForDraft(
	existingSettings []*domain.WorldSetting,
	draft string,
	evidenceSources ...string,
) func(*[]WorldSettingUpdate) error {
	existingByName := make(map[string]*domain.WorldSetting, len(existingSettings))
	for _, setting := range existingSettings {
		existingByName[strings.TrimSpace(setting.Name)] = setting
	}
	containsEvidence := func(evidence string) bool {
		if strings.Contains(draft, evidence) {
			return true
		}
		for _, source := range evidenceSources {
			if strings.Contains(source, evidence) {
				return true
			}
		}
		// 容错：允许标点/空白差异（模型常轻微改写引号、标点），去掉空白与标点后仍要求在正文中找到依据。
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
	return func(updates *[]WorldSettingUpdate) error {
		if err := validateWorldSettingUpdatesForExisting(existingSettings)(updates); err != nil {
			return err
		}
		for index := range *updates {
			update := &(*updates)[index]
			if err := checkEvidence(fmt.Sprintf("world_settings[%d].identity_evidence", index), update.IdentityEvidence, true); err != nil {
				return err
			}
			existing := existingByName[update.Name]
			staticRequired := (existing == nil && (update.Category != "" || update.Description != "")) ||
				(existing != nil && strings.TrimSpace(existing.Category) == "" && update.Category != "") ||
				(existing != nil && strings.TrimSpace(existing.Description) == "" && update.Description != "")
			if err := checkEvidence(fmt.Sprintf("world_settings[%d].static_evidence", index), update.StaticEvidence, staticRequired); err != nil {
				return err
			}
			if err := checkEvidence(fmt.Sprintf("world_settings[%d].state_evidence", index), update.StateEvidence, true); err != nil {
				return err
			}
		}
		return nil
	}
}

type WorldAgent struct {
	llm  LLMService
	repo domain.WorldRepository
}

func NewWorldAgent(llm LLMService, repo domain.WorldRepository) *WorldAgent {
	return &WorldAgent{
		llm:  llm,
		repo: repo,
	}
}

func (a *WorldAgent) Role() AgentRole {
	return "World"
}

// WorldSettingUpdate 结构化输出
type WorldSettingUpdate struct {
	Category         string `json:"category"`
	Name             string `json:"name"`
	Description      string `json:"description"`
	CurrentState     string `json:"current_state"`
	IdentityEvidence string `json:"identity_evidence"`
	StaticEvidence   string `json:"static_evidence"`
	StateEvidence    string `json:"state_evidence"`
}

// worldSystemPrompt 刻意保持简洁：不强调“必须空数组 / 没证据直接省略”，
// 这类强自我否定指令会让非推理模型过度保守、直接返回 []。硬约束（字段、逐字证据、JSON 形状）保留。
const worldSystemPrompt = `你是小说世界状态分析师。请从给定的【本段正文】片段中，提取明确出现的世界观信息（地理、武学、势力、宝物、规则）。
要求：
1. 只记录片段中确实出现、且能从片段找到原文依据的设定及其当前状态。
2. 每段通常能提取 1-5 条世界观信息（新的设定、或已有设定的状态变化）；仅在片段确实完全没有可提取的世界观内容时才返回空数组 []。
3. evidence 字段必须逐字复制片段中的连续原文，不得改写或概括。
4. description 是设定的静态基线（是什么）；已有设定不要改写 description，若无新静态信息可留空。
5. current_state 是片段结束时的动态状态（在哪、归谁、开放/封闭、损毁/生效）。
6. 新设定必须填写 description 和 current_state；state_evidence 必填。
7. 只输出合法 JSON 数组，不要输出 Markdown 代码围栏或解释：
[
  {
    "category": "分类(地理/武学/势力/宝物/规则)",
    "name": "设定名称",
    "description": "静态说明，已有设定无新增则留空",
    "current_state": "片段结束时的动态状态",
    "identity_evidence": "片段中该设定名称的原文",
    "static_evidence": "支持category/description的原文，无则留空",
    "state_evidence": "支持当前状态的原文"
  }
]`

func (a *WorldAgent) Run(ctx context.Context, state *GenerationState) (*GenerationState, error) {
	ref := domain.ChapterStateRef{
		NovelID:      state.NovelID,
		ChapterID:    state.ChapterID,
		ChapterIndex: state.ChapterIndex,
		GenerationID: state.GenerationID,
	}
	ref.Normalize()
	if err := ref.Validate(); err != nil {
		return state, fmt.Errorf("world chapter state: %w", err)
	}
	// 1. 获取当前章节之前的设定 (用于参考)
	existingSettings, err := a.repo.ListWorldSettingsBeforeChapter(ctx, ref.NovelID, ref.ChapterIndex)
	if err != nil {
		return state, fmt.Errorf("list existing world settings: %w", err)
	}

	segments := splitExtractionSegments(state.Draft, worldExtractSegmentRunes, worldExtractMaxSegments)
	updates, extractErr := a.extractUpdates(ctx, segments, existingSettings, state.Draft)

	// 抽取失败时不清空已有世界观状态：仅在无错误时才写回（可能是空更新）。
	if extractErr != nil {
		if isWorldStructuredFailure(extractErr) {
			// 结构化输出仍然无效：视为无新增，保留原状，不阻断派生流程，但标记降级以便观察。
			state.DerivedDegradedReason = "world structured extraction failed after repair"
			return state, nil
		}
		return state, extractErr
	}

	settings := make([]*domain.WorldSetting, 0, len(updates))
	for _, update := range updates {
		settings = append(settings, &domain.WorldSetting{
			Category:     update.Category,
			Name:         update.Name,
			Description:  update.Description,
			CurrentState: update.CurrentState,
		})
	}
	if _, err := a.repo.ReplaceChapterWorldSettings(ctx, ref, settings); err != nil {
		return state, fmt.Errorf("replace chapter world states: %w", err)
	}
	return state, nil
}

// extractUpdates 按段抽取世界观更新并合并。
// 单段失败只记录为错误并继续其它段；只要有一段落成功，就返回合并结果（错误的段被忽略，避免整章失败）。
func (a *WorldAgent) extractUpdates(
	ctx context.Context,
	segments []string,
	existingSettings []*domain.WorldSetting,
	draft string,
) ([]WorldSettingUpdate, error) {
	var builder strings.Builder
	builder.WriteString("【现有世界观账本】\n")
	for _, s := range existingSettings {
		fmt.Fprintf(&builder, "- [%s] %s: 静态说明:%s; 当前状态:%s\n", s.Category, s.Name, s.Description, s.CurrentState)
	}
	settingContext := builder.String()

	results := make([][]WorldSettingUpdate, 0, len(segments))
	var firstErr error
	// 逐字证据校验是防幻觉保障：模型必须从正文原文复制 evidence。保留该校验。
	validator := validateWorldSettingUpdatesForDraft(existingSettings, draft)
	diagnostic := worldDiagnosticHook
	for index, segment := range segments {
		started := time.Now()
		if diagnostic != nil {
			diagnostic(fmt.Sprintf("world segment %d/%d start runes=%d", index+1, len(segments), len([]rune(segment))))
		}
		updates, err := a.extractSegmentUpdates(ctx, settingContext, segment, validator)
		if diagnostic != nil {
			diagnostic(fmt.Sprintf("world segment %d/%d runes=%d elapsed=%s err=%v n=%d", index+1, len(segments), len([]rune(segment)), time.Since(started), err, len(updates)))
		}
		if err != nil {
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		results = append(results, updates)
	}
	if len(results) == 0 {
		// 所有分段都失败：返回首个错误，由上层决定（结构化错误视为无更新）。
		if firstErr == nil {
			firstErr = errors.New("world extraction produced no segments")
		}
		return nil, firstErr
	}
	return mergeWorldUpdates(results), nil
}

// extractSegmentUpdates 对单段正文抽取世界观更新，使用自由 JSON + 校验/修复流程。
// 采用逐段抽取 + 精简 prompt，避免非推理模型在整章长输入下“偷懒”直接返回 []。
// 若底层模型支持原生 HTTP 文本生成（JSONTextGenerator），优先使用以规避网关块读取挂起。
func (a *WorldAgent) extractSegmentUpdates(
	ctx context.Context,
	settingContext string,
	segment string,
	validator func(*[]WorldSettingUpdate) error,
) ([]WorldSettingUpdate, error) {
	userPrompt := fmt.Sprintf("%s\n\n【本段正文】\n%s\n\n请输出本段世界观更新JSON数组：", settingContext, segment)
	if generator, ok := a.llm.(JSONTextGenerator); ok {
		return generateStructuredResponseWith(
			ctx,
			func(gctx context.Context, systemPrompt, prompt string) (string, error) {
				return generator.GenerateJSONText(gctx, systemPrompt, prompt)
			},
			"world",
			worldSystemPrompt,
			userPrompt,
			decodeWorldUpdates,
			validator,
		)
	}
	return generateStructuredResponse(
		ctx,
		a.llm,
		"world",
		worldSystemPrompt,
		userPrompt,
		decodeWorldUpdates,
		validator,
	)
}

// decodeWorldUpdates 解析世界观更新数组。
// 兼容两种形态：模型直接返回顶层数组 []，或（部分网关 json 对象模式）包裹为 {"items":[...]}。
func decodeWorldUpdates(candidate []byte) ([]WorldSettingUpdate, error) {
	trimmed := bytes.TrimSpace(candidate)
	if len(trimmed) > 0 && trimmed[0] == '{' {
		var envelope struct {
			Items []WorldSettingUpdate `json:"items"`
		}
		if err := json.Unmarshal(trimmed, &envelope); err == nil {
			if envelope.Items == nil {
				envelope.Items = []WorldSettingUpdate{}
			}
			return envelope.Items, nil
		}
	}
	return decodeJSON[[]WorldSettingUpdate](candidate)
}

func mergeWorldUpdates(results [][]WorldSettingUpdate) []WorldSettingUpdate {
	merged := make([]WorldSettingUpdate, 0)
	indexByName := make(map[string]int, len(results)*2)
	for _, updates := range results {
		for _, update := range updates {
			name := strings.TrimSpace(update.Name)
			if name == "" {
				continue
			}
			if position, exists := indexByName[name]; exists {
				// 同一设定在后段出现时，以更靠后的状态为准并补全缺失字段。
				current := &merged[position]
				current.CurrentState = update.CurrentState
				if update.StateEvidence != "" {
					current.StateEvidence = update.StateEvidence
				}
				if current.Description == "" {
					current.Description = update.Description
				}
				if current.StaticEvidence == "" {
					current.StaticEvidence = update.StaticEvidence
				}
				continue
			}
			indexByName[name] = len(merged)
			merged = append(merged, update)
		}
	}
	return merged
}

// splitExtractionSegments 在段落边界把正文切成每段不超过 maxRunes 的若干片段。
// 段落超长时退化为按 rune 硬切。最多返回 maxSegments 段，超出部分并入最后一段以保留完整证据来源。
func splitExtractionSegments(draft string, maxRunes, maxSegments int) []string {
	text := strings.TrimSpace(draft)
	if text == "" {
		return nil
	}
	if maxRunes <= 0 {
		return []string{text}
	}
	runes := []rune(text)
	if len(runes) <= maxRunes {
		return []string{text}
	}

	paragraphs := strings.Split(text, "\n")
	segments := make([]string, 0, maxSegments)
	var current strings.Builder
	currentLen := 0
	flush := func() {
		if currentLen > 0 {
			segments = append(segments, strings.TrimSpace(current.String()))
			current.Reset()
			currentLen = 0
		}
	}
	for _, paragraph := range paragraphs {
		paragraph = strings.TrimRight(paragraph, "\r")
		if paragraph == "" {
			continue
		}
		runes := []rune(paragraph)
		for len(runes) > maxRunes {
			flush()
			segments = append(segments, string(runes[:maxRunes]))
			runes = runes[maxRunes:]
		}
		blockLen := len(runes)
		if blockLen == 0 {
			continue
		}
		if currentLen > 0 && currentLen+blockLen+1 > maxRunes {
			flush()
		}
		if currentLen > 0 {
			current.WriteString("\n")
			currentLen++
		}
		current.WriteString(string(runes))
		currentLen += blockLen
	}
	flush()

	if len(segments) == 0 {
		return []string{text}
	}
	if maxSegments > 0 && len(segments) > maxSegments {
		head := append([]string{}, segments[:maxSegments-1]...)
		tail := strings.Join(segments[maxSegments-1:], "\n")
		head = append(head, tail)
		segments = head
	}
	return segments
}

// SetWorldDiagnosticHook 设置世界观抽取的分段诊断回调（nil 关闭）。
func SetWorldDiagnosticHook(hook func(string)) { worldDiagnosticHook = hook }
