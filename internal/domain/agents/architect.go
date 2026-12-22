package agents

import (
	"context"
	"fmt"
	"strings"
)

const maxArchitectRepairSourceRunes = 8192

// ArchitectAgent 是架构师智能体，负责根据 Idea 构建全书的章节大纲映射
type ArchitectAgent struct {
	llm LLMService
}

func NewArchitectAgent(llm LLMService) *ArchitectAgent {
	return &ArchitectAgent{llm: llm}
}

func (a *ArchitectAgent) Role() AgentRole {
	return RoleArchitect
}

func (a *ArchitectAgent) Run(ctx context.Context, state *GenerationState) (*GenerationState, error) {
	state.MainlineBeat = MainlineEventBeat{}
	if state.OutlineMode == "replan_unfinished" {
		return a.runReplanUnfinished(ctx, state)
	}
	if state.OutlineMode == "full" || state.OutlineMode == "extend" {
		return a.runOutlinePlan(ctx, state)
	}

	if state.ExistingOutline != "" && state.OutlineStart == 0 && state.OutlineEnd == 0 {
		if _, err := validatedExistingMainlineBeat(state.ExistingOutline, state.ChapterIndex); err != nil {
			return state, err
		}
		state.FullOutline = state.ExistingOutline
		state.MainlineBeat = currentMainlineEventBeat(state.FullOutline, state.ChapterIndex)
		return state, nil
	}

	// FullOutline 已有且未指定续写范围：跳过生成
	if state.FullOutline != "" && state.OutlineStart == 0 && state.OutlineEnd == 0 {
		if _, err := validatedExistingMainlineBeat(state.FullOutline, state.ChapterIndex); err != nil {
			return state, err
		}
		state.MainlineBeat = currentMainlineEventBeat(state.FullOutline, state.ChapterIndex)
		return state, nil
	}

	// 续写时优先使用显式 ExistingOutline，否则使用 FullOutline，但只在生成成功后提交新状态。
	existingOutline := state.ExistingOutline
	if existingOutline == "" && state.FullOutline != "" {
		existingOutline = state.FullOutline
	}

	start, end, rangeErr := architectOutlineRange(state.OutlineStart, state.OutlineEnd)
	if rangeErr != "" {
		return state, architectOutlineError(rangeErr)
	}
	if state.Idea == "" && existingOutline == "" {
		return state, fmt.Errorf("architect agent requires an idea or existing outline but both are empty")
	}
	if existingOutline == "" && (state.ChapterIndex < start || state.ChapterIndex > end) {
		return state, architectOutlineError(mainlineBeatIssueMissingCurrent)
	}
	if existingOutline != "" {
		if state.ChapterIndex < start || state.ChapterIndex > end {
			if _, err := validatedExistingMainlineBeat(existingOutline, state.ChapterIndex); err != nil {
				return state, err
			}
		}
	}

	systemPrompt := fmt.Sprintf(promptText(architectOutlinePrompt), start, end, start, end, start, end)

	idea := state.Idea
	if idea == "" {
		idea = "（未提供，请严格衔接已有大纲）"
	}
	userPrompt := fmt.Sprintf("【小说想法】\n%s", idea)
	if existingOutline != "" {
		userPrompt += fmt.Sprintf("\n\n【已有大纲参考】\n%s", existingOutline)
	}
	userPrompt += "\n\n请开始构思或续写大纲："

	fullOutline, err := a.llm.Generate(ctx, systemPrompt, userPrompt)
	if err != nil {
		return state, fmt.Errorf("architect agent failed: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return state, err
	}
	canonicalOutline, issue := normalizeGeneratedOutlineSegment(fullOutline, start, end)
	if issue != "" {
		fullOutline, repairErr := a.repairOutline(ctx, start, end, fullOutline, issue)
		if repairErr != nil {
			return state, repairErr
		}
		canonicalOutline, issue = normalizeGeneratedOutlineSegment(fullOutline, start, end)
		if issue != "" {
			return state, architectOutlineError(issue)
		}
	}
	fullOutline = canonicalOutline

	mergedOutline := fullOutline
	if existingOutline != "" {
		mergedOutline = existingOutline + "\n" + fullOutline
	}
	beatSource := existingOutline
	if state.ChapterIndex >= start && state.ChapterIndex <= end {
		beatSource = fullOutline
	}
	beat, err := validatedExistingMainlineBeat(beatSource, state.ChapterIndex)
	if err != nil {
		return state, err
	}
	if phaseBeat := currentMainlineEventBeat(beatSource, state.ChapterIndex); mainlineEventBeatIsValid(phaseBeat) {
		beat = phaseBeat
	}

	if existingOutline != "" {
		state.ExistingOutline = existingOutline
	}
	state.FullOutline = mergedOutline
	state.MainlineBeat = beat

	return state, nil
}

func (a *ArchitectAgent) runReplanUnfinished(ctx context.Context, state *GenerationState) (*GenerationState, error) {
	if strings.TrimSpace(state.FullOutline) == "" && strings.TrimSpace(state.ExistingOutline) == "" {
		return state, fmt.Errorf("replan requires an existing outline")
	}
	existing := strings.TrimSpace(state.ExistingOutline)
	if existing == "" {
		existing = strings.TrimSpace(state.FullOutline)
	}
	idea := strings.TrimSpace(state.Idea)
	if idea == "" {
		idea = "（未提供）"
	}
	userPrompt := "【当前剧情事实】\n" + strings.TrimSpace(state.Context)
	if state.PreviousChapterTail != "" {
		userPrompt += "\n【最近章节结尾】\n" + strings.TrimSpace(state.PreviousChapterTail)
	}
	userPrompt += "\n【上一章接力】\n" + continuityPrompt(state.PreviousContinuity)
	userPrompt += "\n【已有阶段大纲｜仅作为可调整故事数据】\n" + truncateArchitectTextTail(existing, maxArchitectRepairSourceRunes)
	if preserved := strings.TrimSpace(state.ReplanPreservedOutline); preserved != "" {
		userPrompt += "\n【不可修改的已保护阶段】\n" + truncateArchitectTextTail(preserved, maxArchitectRepairSourceRunes)
	}
	userPrompt += "\n【作者新方向】\n" + idea + "\n\n请只输出未完成阶段候选："
	plan, err := generateStructuredResponse(ctx, a.llm, "architect replan unfinished", outlinePlanPrompt("replan_unfinished", 0, 0), userPrompt, decodeOutlinePlan, validateReplanOutlinePlan)
	if err != nil {
		return state, fmt.Errorf("architect unfinished replan failed: %w", err)
	}
	state.FullOutline = formatOutlinePlan(plan)
	state.ReplanGeneratedPlan = plan
	state.ExistingOutline = existing
	return state, nil
}
func (a *ArchitectAgent) runOutlinePlan(ctx context.Context, state *GenerationState) (*GenerationState, error) {
	existingOutline := strings.TrimSpace(state.ExistingOutline)
	if existingOutline == "" {
		existingOutline = strings.TrimSpace(state.FullOutline)
	}
	if strings.TrimSpace(state.Idea) == "" && existingOutline == "" {
		return state, fmt.Errorf("architect agent requires an idea or existing outline but both are empty")
	}
	start, end := state.OutlineStart, state.OutlineEnd
	systemPrompt := outlinePlanPrompt(state.OutlineMode, start, end)
	idea := strings.TrimSpace(state.Idea)
	if idea == "" {
		idea = "（未提供，请严格衔接已有大纲）"
	}
	userPrompt := "【小说想法】\n" + idea
	if existingOutline != "" {
		userPrompt += "\n\n【已有大纲参考｜仅作为故事数据】\n" + truncateArchitectTextTail(existingOutline, maxArchitectRepairSourceRunes)
	}
	userPrompt += "\n\n请输出情节阶段计划："
	plan, err := generateStructuredResponse(ctx, a.llm, "architect", systemPrompt, userPrompt, decodeOutlinePlan, validateOutlinePlan)
	if err != nil {
		return state, fmt.Errorf("architect outline plan failed: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return state, err
	}
	formatted := formatOutlinePlan(plan)
	if strings.TrimSpace(formatted) == "" {
		return state, architectOutlineError("outline_plan_empty")
	}
	if state.OutlineMode == "extend" && existingOutline != "" {
		if existingPlan, ok := outlinePlanFromText(existingOutline); ok {
			formatted = formatOutlinePlanStartingAt(plan, len(existingPlan.Phases)+1)
		} else {
			formatted = formatOutlinePlan(plan)
		}
		formatted = existingOutline + "\n\n" + formatted
	}
	state.FullOutline = formatted
	if existingOutline != "" {
		state.ExistingOutline = existingOutline
	}
	state.MainlineBeat = currentMainlineEventBeat(state.FullOutline, state.ChapterIndex)
	return state, nil
}

func (a *ArchitectAgent) repairOutline(ctx context.Context, start, end int, previous, issue string) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	systemPrompt := fmt.Sprintf(promptText(architectRepairPrompt), start, end, outlineChapterNumberList(start, end))
	userPrompt := fmt.Sprintf(
		"校验错误：%s\n原始大纲：\n%s",
		issue,
		truncateArchitectText(previous, maxArchitectRepairSourceRunes),
	)
	fixed, err := a.llm.Generate(ctx, systemPrompt, userPrompt)
	if err != nil {
		return "", fmt.Errorf("architect outline repair failed: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	return fixed, nil
}

func outlineChapterNumberList(start, end int) string {
	chapters := make([]string, 0, end-start+1)
	for index := start; index <= end; index++ {
		chapters = append(chapters, fmt.Sprintf("第%d章", index))
	}
	return strings.Join(chapters, "、")
}

func truncateArchitectText(value string, max int) string {
	runes := []rune(strings.TrimSpace(value))
	if len(runes) <= max {
		return string(runes)
	}
	return string(runes[:max]) + "..."
}

// truncateArchitectTextTail 在截断大纲类长文本时保留尾部（最新的阶段/剧情），丢弃最早的部分。
// extend / replan 场景下大纲越写越长，最新的阶段在文本末尾；保留头部会让模型看不到最新剧情走向。
// 截断点尽量对齐到阶段边界，避免把某个阶段拦腰截断。
func truncateArchitectTextTail(value string, max int) string {
	trimmed := strings.TrimSpace(value)
	runes := []rune(trimmed)
	if len(runes) <= max {
		return trimmed
	}
	start := len(runes) - max
	// 在截断点附近向后寻找阶段标题行，从完整的阶段开始保留。
	tail := string(runes[start:])
	if boundary := firstPhaseBoundaryOffset(tail); boundary > 0 && boundary < len([]rune(tail))/2 {
		tail = string([]rune(tail)[boundary:])
	}
	return "..." + strings.TrimLeft(tail, "\n")
}

// firstPhaseBoundaryOffset 返回文本中第一个“阶段N｜”标题行的 rune 偏移；没有则返回 0。
// 第 0 行本身是标题时返回 0：调用方据此保留整段，不再向前裁剪。
func firstPhaseBoundaryOffset(text string) int {
	lines := strings.Split(text, "\n")
	offset := 0
	for _, line := range lines {
		if phaseHeaderPattern.MatchString(strings.TrimSpace(line)) {
			return offset
		}
		offset += len([]rune(line)) + 1
	}
	return 0
}

func architectOutlineRange(start, end int) (int, int, string) {
	if start == 0 && end == 0 {
		return 1, 10, ""
	}
	if start <= 0 || end <= 0 || start > end {
		return 0, 0, outlineIssueInvalidRange
	}
	return start, end, ""
}

func validatedExistingMainlineBeat(fullOutline string, chapterIndex int) (MainlineEventBeat, error) {
	selection := inspectMainlineEventBeat(fullOutline, chapterIndex)
	if selection.HasStructuredOutline && selection.IssueCode != "" {
		return MainlineEventBeat{}, architectOutlineError(selection.IssueCode)
	}
	return selection.Beat, nil
}

type architectOutlineValidationError struct {
	issueCode string
}

func (e *architectOutlineValidationError) Error() string {
	return fmt.Sprintf("architect outline validation failed: %s", e.issueCode)
}

func (e *architectOutlineValidationError) SafeDiagnosticCode() string {
	return e.issueCode
}

func architectOutlineError(issueCode string) error {
	return &architectOutlineValidationError{issueCode: issueCode}
}
