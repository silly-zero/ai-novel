package agents

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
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

// ChapterMemoryExtraction 是记忆抽取的结构化输出。
type ChapterMemoryExtraction struct {
	Summary string       `json:"summary"`
	Facts   []MemoryFact `json:"facts"`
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
func validateChapterMemoryExtractionForDraft(draft string) func(*ChapterMemoryExtraction) error {
	return func(extraction *ChapterMemoryExtraction) error {
		if err := validateChapterMemoryExtraction(extraction); err != nil {
			return err
		}
		for index, fact := range extraction.Facts {
			if !strings.Contains(draft, fact.Evidence) && !normalizedContains(draft, fact.Evidence) {
				return fmt.Errorf("facts[%d].evidence must be an exact draft substring", index)
			}
		}
		return nil
	}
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
	if e == nil || e.llm == nil {
		return ChapterMemoryExtraction{}, fmt.Errorf("memory extractor is not configured")
	}
	if strings.TrimSpace(draft) == "" {
		return ChapterMemoryExtraction{}, fmt.Errorf("memory extractor requires a non-empty draft")
	}
	systemPrompt := `你是一位专业的小说编辑。请从提供的章节正文中抽取对后续剧情有影响的结构化记忆。
要求：
1. summary：用一句话（不超过300字）概括本章核心剧情进展。
2. facts：抽取 0-12 条关键事实，每条包含 type、content、evidence：
   - type 只能是 event（重要剧情事件）、character（角色身份/状态变化）、relationship（角色关系变化）、world（地点/势力/道具/规则等世界观设定）、foreshadow（伏笔或未解悬念）之一。
   - content：简洁陈述该事实，不超过200字。
   - evidence：必须逐字复制自【本章正文】中支持该事实的一段连续原文，不超过300字；不得改写、概括或编造。
3. 只抽取正文中有明确依据的事实；没有则输出空数组。
只返回合法 JSON，不要输出 Markdown 或解释：
{"summary":"...","facts":[{"type":"event","content":"...","evidence":"..."}]}`
	userPrompt := fmt.Sprintf("【本章正文】\n%s\n\n请抽取本章记忆：", draft)

	extraction, err := generateStructuredObjectResponse(
		ctx,
		e.llm,
		"memory",
		systemPrompt,
		userPrompt,
		decodeChapterMemoryExtraction,
		validateChapterMemoryExtractionForDraft(draft),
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
