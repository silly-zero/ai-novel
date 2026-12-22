package agents

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
)

// 记忆事实类型：把原来“一句话章节摘要”拆成多条可检索的结构化事实，
// 让长篇小说能按类型召回人物状态变化、新设定、伏笔和关系变化，而不只靠一句概括。
const (
	MemoryTypePlotSummary  = "plot_summary" // 本章主线进展概括（保留兼容）
	MemoryTypeEvent        = "event"        // 重要剧情事件
	MemoryTypeCharacter    = "character"    // 角色状态/身份变化
	MemoryTypeRelationship = "relationship" // 角色关系变化
	MemoryTypeWorld        = "world"        // 世界观/地点/道具/势力设定
	MemoryTypeForeshadow   = "foreshadow"   // 伏笔/悬念
)

// MemoryFact 是单条结构化记忆事实。
type MemoryFact struct {
	Type    string `json:"type"`
	Content string `json:"content"`
	// Evidence 必须逐字来自章节正文，用于防幻觉校验。
	Evidence string `json:"evidence"`
}

// ForeshadowCandidate 是记忆抽取时提供给模型判断是否被本章回收的未回收伏笔。
type ForeshadowCandidate struct {
	ID      string
	Content string
}

// ResolvedForeshadow 是模型判断已在正文中被回收的伏笔：Index 为 1-based 候选编号，
// Evidence 必须逐字来自章节正文，用于防幻觉校验。
type ResolvedForeshadow struct {
	Index    int    `json:"index"`
	Evidence string `json:"evidence"`
}

// UnmarshalJSON 容忍模型只给编号（字符串或数字）而缺少 evidence：这类声明会在校验阶段因缺少证据被丢弃，
// 避免单个格式偏差导致整次记忆抽取失败降级。
func (r *ResolvedForeshadow) UnmarshalJSON(data []byte) error {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil
	}
	if trimmed[0] == '{' {
		var wire map[string]json.RawMessage
		if err := json.Unmarshal(trimmed, &wire); err != nil {
			return err
		}
		r.Index = parseFlexibleInt(wire["index"])
		if raw, ok := wire["evidence"]; ok {
			var evidence string
			if err := json.Unmarshal(raw, &evidence); err == nil {
				r.Evidence = evidence
			}
		}
		return nil
	}
	r.Index = parseFlexibleInt(trimmed)
	return nil
}

func parseFlexibleInt(raw json.RawMessage) int {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return 0
	}
	var number int
	if err := json.Unmarshal(trimmed, &number); err == nil {
		return number
	}
	var text string
	if err := json.Unmarshal(trimmed, &text); err == nil {
		if parsed, err := strconv.Atoi(strings.TrimSpace(text)); err == nil {
			return parsed
		}
	}
	return 0
}

// ChapterMemoryExtraction 是记忆抽取的结构化输出。
type ChapterMemoryExtraction struct {
	Summary             string               `json:"summary"`
	Facts               []MemoryFact         `json:"facts"`
	ResolvedForeshadows []ResolvedForeshadow `json:"resolved_foreshadows,omitempty"`
}

const (
	maxMemoryFacts         = 12
	maxMemorySummaryRunes  = 300
	maxMemoryFactRunes     = 200
	maxMemoryFactEvidence  = 300
	allowedMemoryFactTypes = "event、character、relationship、world、foreshadow"
)

func decodeChapterMemoryExtraction(candidate []byte) (ChapterMemoryExtraction, error) {
	trimmed := bytes.TrimSpace(candidate)
	if len(trimmed) == 0 {
		return ChapterMemoryExtraction{}, fmt.Errorf("memory extraction response is empty")
	}
	if bytes.Equal(trimmed, []byte("null")) {
		return ChapterMemoryExtraction{}, fmt.Errorf("memory extraction must not be null")
	}
	var extraction ChapterMemoryExtraction
	if err := json.Unmarshal(trimmed, &extraction); err != nil {
		return ChapterMemoryExtraction{}, err
	}
	if extraction.Facts == nil {
		return ChapterMemoryExtraction{}, fmt.Errorf("memory facts must be an array")
	}
	return extraction, nil
}

func validateChapterMemoryExtraction(extraction *ChapterMemoryExtraction) error {
	extraction.Summary = strings.TrimSpace(extraction.Summary)
	if extraction.Summary == "" {
		return fmt.Errorf("summary must not be blank")
	}
	if len([]rune(extraction.Summary)) > maxMemorySummaryRunes {
		return fmt.Errorf("summary exceeds %d characters", maxMemorySummaryRunes)
	}
	if len(extraction.Facts) > maxMemoryFacts {
		return fmt.Errorf("facts must contain at most %d items", maxMemoryFacts)
	}
	for index := range extraction.Facts {
		fact := &extraction.Facts[index]
		fact.Type = strings.TrimSpace(fact.Type)
		fact.Content = strings.TrimSpace(fact.Content)
		fact.Evidence = strings.TrimSpace(fact.Evidence)
		switch fact.Type {
		case MemoryTypeEvent, MemoryTypeCharacter, MemoryTypeRelationship, MemoryTypeWorld, MemoryTypeForeshadow:
		default:
			return fmt.Errorf("facts[%d].type must be one of %s", index, allowedMemoryFactTypes)
		}
		if fact.Content == "" {
			return fmt.Errorf("facts[%d].content must not be blank", index)
		}
		if len([]rune(fact.Content)) > maxMemoryFactRunes {
			return fmt.Errorf("facts[%d].content exceeds %d characters", index, maxMemoryFactRunes)
		}
		if fact.Evidence == "" {
			return fmt.Errorf("facts[%d].evidence must not be blank", index)
		}
		if len([]rune(fact.Evidence)) > maxMemoryFactEvidence {
			return fmt.Errorf("facts[%d].evidence exceeds %d characters", index, maxMemoryFactEvidence)
		}
	}
	return nil
}

// validateChapterMemoryExtractionForDraft 校验每条事实的 evidence 都能在正文中溯源（容忍标点/空白差异）。
// 伏笔回收声明属于附加信息：编号越界、缺少逐字证据的条目会被静默丢弃，而不是让整次抽取失败降级。
func validateChapterMemoryExtractionForDraft(
	draft string,
	candidates []ForeshadowCandidate,
) func(*ChapterMemoryExtraction) error {
	return func(extraction *ChapterMemoryExtraction) error {
		if err := validateChapterMemoryExtraction(extraction); err != nil {
			return err
		}
		for index, fact := range extraction.Facts {
			if !strings.Contains(draft, fact.Evidence) && !normalizedContains(draft, fact.Evidence) {
				return fmt.Errorf("facts[%d].evidence must be an exact draft substring", index)
			}
		}
		extraction.ResolvedForeshadows = filterResolvedForeshadows(extraction.ResolvedForeshadows, candidates, draft)
		return nil
	}
}

// filterResolvedForeshadows 只保留编号合法且证据可追溯到正文的伏笔回收声明，按候选顺序去重。
func filterResolvedForeshadows(
	claims []ResolvedForeshadow,
	candidates []ForeshadowCandidate,
	draft string,
) []ResolvedForeshadow {
	if len(claims) == 0 || len(candidates) == 0 {
		return nil
	}
	seen := make(map[int]struct{}, len(claims))
	filtered := make([]ResolvedForeshadow, 0, len(claims))
	for _, claim := range claims {
		if claim.Index < 1 || claim.Index > len(candidates) {
			continue
		}
		if _, exists := seen[claim.Index]; exists {
			continue
		}
		evidence := strings.TrimSpace(claim.Evidence)
		if evidence == "" || len([]rune(evidence)) > maxMemoryFactEvidence {
			continue
		}
		if !strings.Contains(draft, evidence) && !normalizedContains(draft, evidence) {
			continue
		}
		seen[claim.Index] = struct{}{}
		filtered = append(filtered, ResolvedForeshadow{Index: claim.Index, Evidence: evidence})
	}
	if len(filtered) == 0 {
		return nil
	}
	sort.SliceStable(filtered, func(i, j int) bool { return filtered[i].Index < filtered[j].Index })
	return filtered
}

// MemoryStructuredError 标记记忆结构化抽取在格式/校验层面失败（重试后仍无效），
// 与底层模型/网络错误区分，便于调用方决定是否降级为简单摘要。
type MemoryStructuredError struct {
	cause error
}

func (e *MemoryStructuredError) Error() string {
	return "memory structured extraction failed: " + e.cause.Error()
}

func (e *MemoryStructuredError) Unwrap() error { return e.cause }

// ChapterMemoryExtractor 从章节正文抽取结构化记忆事实。
type ChapterMemoryExtractor struct {
	llm LLMService
}

func NewChapterMemoryExtractor(llm LLMService) *ChapterMemoryExtractor {
	return &ChapterMemoryExtractor{llm: llm}
}

// Extract 返回章节摘要与多条事实。结构化输出失败时返回 *MemoryStructuredError，由调用方决定是否降级。
func (e *ChapterMemoryExtractor) Extract(ctx context.Context, draft string) (ChapterMemoryExtraction, error) {
	return e.ExtractWithForeshadows(ctx, draft, nil)
}

// ExtractWithForeshadows 与 Extract 相同，但额外把当前未回收伏笔作为候选提供给模型，
// 让模型判断本章是否回收了其中某些伏笔。返回的 ResolvedForeshadows 已过滤为编号合法且证据可溯源。
func (e *ChapterMemoryExtractor) ExtractWithForeshadows(
	ctx context.Context,
	draft string,
	foreshadowCandidates []ForeshadowCandidate,
) (ChapterMemoryExtraction, error) {
	if e == nil || e.llm == nil {
		return ChapterMemoryExtraction{}, fmt.Errorf("memory extractor is not configured")
	}
	if strings.TrimSpace(draft) == "" {
		return ChapterMemoryExtraction{}, fmt.Errorf("memory extractor requires a non-empty draft")
	}
	systemPrompt := promptText(memoryExtractorPrompt)
	userPrompt := fmt.Sprintf("【本章正文】\n%s", draft)
	if len(foreshadowCandidates) > 0 {
		userPrompt += "\n\n【待回收伏笔】\n"
		for index, candidate := range foreshadowCandidates {
			userPrompt += fmt.Sprintf("%d. %s\n", index+1, strings.TrimSpace(candidate.Content))
		}
	} else {
		userPrompt += "\n\n【待回收伏笔】\n（无）"
	}
	userPrompt += "\n\n请抽取本章记忆："

	extraction, err := generateStructuredObjectResponse(
		ctx,
		e.llm,
		"memory",
		systemPrompt,
		userPrompt,
		decodeChapterMemoryExtraction,
		validateChapterMemoryExtractionForDraft(draft, foreshadowCandidates),
	)
	if err != nil {
		if isMemoryStructuredFailure(err) {
			return ChapterMemoryExtraction{}, &MemoryStructuredError{cause: err}
		}
		return ChapterMemoryExtraction{}, err
	}
	return extraction, nil
}

func isMemoryStructuredFailure(err error) bool {
	var structuredErr *structuredResponseError
	if errors.As(err, &structuredErr) {
		return true
	}
	return false
}

// FallbackSummary 使用旧式一句话摘要 prompt 调用模型，用于结构化抽取失败时降级。
func (e *ChapterMemoryExtractor) FallbackSummary(ctx context.Context, systemPrompt, userPrompt string) (string, error) {
	if e == nil || e.llm == nil {
		return "", fmt.Errorf("memory extractor is not configured")
	}
	return e.llm.Generate(ctx, systemPrompt, userPrompt)
}
