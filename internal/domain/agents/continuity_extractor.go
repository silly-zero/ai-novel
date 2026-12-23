package agents

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
)

type ContinuityExtractor struct {
	llm LLMService
}

const (
	maxContinuityTextRunes = 500
	maxContinuityOpenLoops = 3
)

func NewContinuityExtractor(llm LLMService) *ContinuityExtractor {
	return &ContinuityExtractor{llm: llm}
}

func (e *ContinuityExtractor) Extract(ctx context.Context, state *GenerationState) (*GenerationState, error) {
	if e == nil || e.llm == nil {
		return nil, fmt.Errorf("continuity extractor is not configured")
	}
	if state == nil || strings.TrimSpace(state.Draft) == "" {
		return nil, fmt.Errorf("continuity extractor requires a non-empty draft")
	}
	systemPrompt := promptText(continuityExtractorPrompt)
	userPrompt := fmt.Sprintf("%s\n\n【本章大纲】\n%s\n\n【场景卡】\n%s\n\n【最终正文】\n%s",
		continuityPrompt(state.PreviousContinuity), state.Outline, state.SceneCard, state.Draft)
	packet, err := generateStructuredObjectResponse(
		ctx, e.llm, "continuity extractor", systemPrompt, userPrompt,
		decodeContinuityPacket,
		func(packet *ContinuityPacket) error {
			return ValidateContinuityPacketAgainstDraft(packet, state.Draft)
		},
	)
	if err != nil {
		if isContinuityStructuredFailure(err) {
			state.ContinuityExtractionFailed = true
			return state, nil
		}
		return state, fmt.Errorf("extract chapter continuity: %w", err)
	}
	state.Continuity = packet
	state.ContinuityExtractionFailed = false
	return state, nil
}

// DeriveBatchContinuity 在没有结构化接力包时，从正文结尾确定性地截取一段接力文本。
// 取结尾不超过 maxContinuityTextRunes 的连续原文（约若干完整句子），而不是只取最后一句：
// 最后一句常常只是收尾动作，缺少“谁在什么处境、正要做什么”，模型据此续写容易接不上现场。
func DeriveBatchContinuity(draft string) ContinuityPacket {
	draft = strings.TrimSpace(draft)
	if draft == "" {
		return ContinuityPacket{}
	}
	runes := []rune(draft)
	end := len(runes)
	start := 0
	// 只有正文超过窗口上限、需要截取时才做起点对齐与兜底；
	// 正文本身就在窗口内时整段返回，不改变原有行为。
	if end > maxContinuityTextRunes {
		start = end - maxContinuityTextRunes
		// 窗口起点落在句子中间时，向后对齐到下一个句子起点，避免接力文本从半句开始。
		for index := start; index < end-1; index++ {
			if strings.ContainsRune("。！？.!?；;\n", runes[index]) {
				start = index + 1
				break
			}
		}
		// 对齐后剩余片段过短（例如只剩末尾几个字），说明这个窗口里几乎没有完整句子，
		// 退回到取最后一个完整句子，保证接力文本有足够语义。
		if end-start < minContinuityHandoffRunes {
			start = lastContinuitySentenceStart(runes)
		}
	}
	handoff := strings.TrimSpace(string(runes[start:end]))
	if handoff == "" {
		return ContinuityPacket{}
	}
	return ContinuityPacket{
		LastBeat:   handoff,
		OpenLoops:  []string{},
		NextAction: handoff,
	}
}

// minContinuityHandoffRunes 是兜底接力文本的最小长度；低于它时退回取最后一个完整句子。
const minContinuityHandoffRunes = 20

// lastContinuitySentenceStart 返回正文最后一个完整句子（以句末标点结尾的片段）的起点。
// 找不到完整句子时返回 0，让调用方保留整段文本。
func lastContinuitySentenceStart(runes []rune) int {
	end := len(runes)
	if end == 0 {
		return 0
	}
	lastBoundary := -1
	for index := end - 1; index >= 0; index-- {
		if strings.ContainsRune("。！？.!?；;", runes[index]) {
			lastBoundary = index
			break
		}
	}
	if lastBoundary < 0 {
		return 0
	}
	start := lastBoundary + 1
	for index := lastBoundary - 1; index >= 0; index-- {
		if strings.ContainsRune("。！？.!?；;", runes[index]) {
			start = index + 1
			break
		}
	}
	return start
}
func isContinuityStructuredFailure(err error) bool {
	var structuredErr *structuredResponseError
	return errors.As(err, &structuredErr)
}

func decodeContinuityPacket(candidate []byte) (ContinuityPacket, error) {
	object, err := continuityObject(candidate)
	if err != nil {
		return ContinuityPacket{}, err
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(object, &fields); err != nil {
		return ContinuityPacket{}, err
	}
	lastBeat, err := continuityStringField(fields, "last_beat", "lastBeat")
	if err != nil {
		return ContinuityPacket{}, err
	}
	nextAction, err := continuityStringField(fields, "next_action", "nextAction")
	if err != nil {
		return ContinuityPacket{}, err
	}
	openLoops, err := continuityStringArrayField(fields, "open_loops", "openLoops")
	if err != nil {
		return ContinuityPacket{}, err
	}
	title, err := continuityStringField(fields, "title")
	if err != nil {
		return ContinuityPacket{}, err
	}
	if lastBeat == "" && nextAction == "" && openLoops == nil {
		return ContinuityPacket{}, fmt.Errorf("continuity packet has no supported fields")
	}
	return ContinuityPacket{LastBeat: lastBeat, OpenLoops: openLoops, NextAction: nextAction, Title: title}, nil
}

func continuityObject(candidate []byte) ([]byte, error) {
	trimmed := bytes.TrimSpace(candidate)
	if len(trimmed) == 0 {
		return nil, fmt.Errorf("continuity packet must be a JSON object")
	}
	if trimmed[0] == '[' {
		var items []json.RawMessage
		if err := json.Unmarshal(trimmed, &items); err != nil {
			return nil, err
		}
		if len(items) != 1 || len(bytes.TrimSpace(items[0])) == 0 || bytes.TrimSpace(items[0])[0] != '{' {
			return nil, fmt.Errorf("continuity packet array must contain exactly one object")
		}
		trimmed = bytes.TrimSpace(items[0])
	}
	return continuityPacketObject(trimmed, true)
}

func continuityPacketObject(candidate []byte, allowEnvelope bool) ([]byte, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(candidate, &fields); err != nil {
		return nil, err
	}
	if fields == nil {
		return nil, fmt.Errorf("continuity packet must be a JSON object")
	}
	for _, envelope := range []string{"continuity", "packet", "data"} {
		if value, ok := fields[envelope]; ok {
			if !allowEnvelope || len(fields) != 1 || len(bytes.TrimSpace(value)) == 0 || bytes.TrimSpace(value)[0] != '{' {
				return nil, fmt.Errorf("continuity %s envelope must contain only one object", envelope)
			}
			return continuityPacketObject(bytes.TrimSpace(value), false)
		}
	}
	return bytes.TrimSpace(candidate), nil
}

func continuityStringField(fields map[string]json.RawMessage, names ...string) (string, error) {
	var value string
	found := false
	for _, name := range names {
		raw, ok := fields[name]
		if !ok {
			continue
		}
		if found {
			return "", fmt.Errorf("continuity packet contains duplicate field aliases")
		}
		if err := json.Unmarshal(raw, &value); err != nil {
			return "", err
		}
		found = true
	}
	if !found {
		return "", nil
	}
	return value, nil
}

func continuityStringArrayField(fields map[string]json.RawMessage, names ...string) ([]string, error) {
	var value []string
	found := false
	for _, name := range names {
		raw, ok := fields[name]
		if !ok {
			continue
		}
		if found {
			return nil, fmt.Errorf("continuity packet contains duplicate field aliases")
		}
		if err := json.Unmarshal(raw, &value); err != nil {
			return nil, err
		}
		found = true
	}
	if !found {
		return nil, nil
	}
	return value, nil
}

func ValidateContinuityPacket(packet *ContinuityPacket) error {
	if packet == nil {
		return fmt.Errorf("continuity packet is nil")
	}
	packet.LastBeat = strings.TrimSpace(packet.LastBeat)
	packet.NextAction = strings.TrimSpace(packet.NextAction)
	if packet.LastBeat == "" {
		return fmt.Errorf("last_beat is required")
	}
	if packet.NextAction == "" {
		return fmt.Errorf("next_action is required")
	}
	if err := validateContinuityText("last_beat", packet.LastBeat); err != nil {
		return err
	}
	if err := validateContinuityText("next_action", packet.NextAction); err != nil {
		return err
	}
	loops := make([]string, 0, len(packet.OpenLoops))
	seen := make(map[string]struct{}, len(packet.OpenLoops))
	for _, loop := range packet.OpenLoops {
		loop = strings.TrimSpace(loop)
		if loop == "" {
			continue
		}
		if err := validateContinuityText("open_loops", loop); err != nil {
			return err
		}
		if _, exists := seen[loop]; exists {
			return fmt.Errorf("open_loops must not contain duplicate items")
		}
		seen[loop] = struct{}{}
		loops = append(loops, loop)
	}
	if len(loops) > maxContinuityOpenLoops {
		return fmt.Errorf("open_loops must contain at most %d items", maxContinuityOpenLoops)
	}
	packet.OpenLoops = loops
	packet.Title = normalizeChapterTitle(packet.Title)
	return nil
}

const maxChapterTitleRunes = 24

// normalizeChapterTitle 规整模型给出的章节短标题：去掉“第N章”前缀、书名号/引号与结尾标点，
// 超过上限时截断；结果为空表示不采用该标题（章节沿用默认“第N章”）。
func normalizeChapterTitle(value string) string {
	title := strings.TrimSpace(value)
	title = strings.Trim(title, "《》\"'“”‘’「」『』【】[]()（） ")
	title = strings.TrimSpace(chapterTitlePrefixPattern.ReplaceAllString(title, ""))
	title = strings.Trim(title, "《》\"'“”‘’「」『』【】[]()（） ")
	title = strings.TrimRight(title, "。！？!?.，,；;：:、")
	title = strings.TrimSpace(title)
	if title == "" {
		return ""
	}
	runes := []rune(title)
	if len(runes) > maxChapterTitleRunes {
		title = strings.TrimSpace(string(runes[:maxChapterTitleRunes]))
	}
	return title
}

var chapterTitlePrefixPattern = regexp.MustCompile(`^第\s*[0-9０-９零〇一二三四五六七八九十百两]+\s*章\s*[：:、.．\-—]?\s*`)

func ValidateContinuityPacketAgainstDraft(packet *ContinuityPacket, draft string) error {
	if strings.TrimSpace(draft) == "" {
		return fmt.Errorf("draft is required for continuity evidence validation")
	}
	if err := ValidateContinuityPacket(packet); err != nil {
		return err
	}
	if !strings.Contains(draft, packet.LastBeat) {
		return fmt.Errorf("last_beat must be an exact draft substring")
	}
	if !strings.Contains(draft, packet.NextAction) {
		return fmt.Errorf("next_action must be an exact draft substring")
	}
	for _, loop := range packet.OpenLoops {
		if !strings.Contains(draft, loop) {
			return fmt.Errorf("open_loops item must be an exact draft substring")
		}
	}
	return nil
}

func validateContinuityText(name, value string) error {
	if len([]rune(value)) > maxContinuityTextRunes {
		return fmt.Errorf("%s exceeds %d characters", name, maxContinuityTextRunes)
	}
	return nil
}
