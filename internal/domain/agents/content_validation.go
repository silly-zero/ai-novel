package agents

import (
	"fmt"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"
)

const (
	minGeneratedContentRunes  = 2500
	maxGeneratedContentRunes  = 5000
	minBatchContentRunes      = 1000
	minRepeatedParagraphRunes = 100
)

var (
	generatedContentPromptLabels = []string{
		"【场景卡】",
		"【背景资料】",
		"【本章契约】",
		"【主线事件节拍】",
		"【上一章接力状态】",
	}
	generatedContentParagraphBoundary = regexp.MustCompile(`(?:\r\n|\n|\r)[\p{Zs}\t]*(?:\r\n|\n|\r)`)
)

// 连续写作回退检测参数：上一段结尾与当前段开头若大段重合，说明模型没有承接现场、
// 而是重写了已经发生过的内容（时间线回退）。阈值只依赖文本本身，不依赖具体小说题材。
const (
	restartProbeRunes         = 1200 // 参与比对的上一段结尾 / 当前段开头长度
	restartOpeningWindowRunes = 200  // 当前段开头滑动窗口长度
	restartOpeningMatchRatio  = 0.5  // 当前段开头有多少比例的窗口出现在上一段结尾中
	restartMinSharedWindows   = 2    // 至少命中多少个窗口才判定为回退，避免单句偶然重复
)

type GeneratedContentIssue struct {
	Code    string
	Message string
}

func ValidateGeneratedContent(content string) []GeneratedContentIssue {
	issues := make([]GeneratedContentIssue, 0, 5)
	wordCount := len([]rune(strings.TrimSpace(content)))
	if wordCount < minGeneratedContentRunes {
		issues = append(issues, GeneratedContentIssue{
			Code:    "content_too_short",
			Message: fmt.Sprintf("字数不达标：当前约 %d 字。请补写细节并推进剧情，使正文达到 2500–5000 字。", wordCount),
		})
	} else if wordCount > maxGeneratedContentRunes {
		issues = append(issues, GeneratedContentIssue{
			Code:    "content_too_long",
			Message: fmt.Sprintf("字数超标：当前约 %d 字。请删减明显冗余表达，使正文控制在 2500–5000 字；不要为了字数删去关键剧情。", wordCount),
		})
	}

	if !utf8.ValidString(content) {
		issues = append(issues, GeneratedContentIssue{
			Code:    "invalid_utf8",
			Message: "正文包含无效字符编码，请重新生成有效的 UTF-8 文本。",
		})
	}

	if containsDisallowedControlCharacter(content) {
		issues = append(issues, GeneratedContentIssue{
			Code:    "control_character",
			Message: "正文包含异常控制字符，请删除后重新生成。",
		})
	}

	if containsGeneratedContentPromptLabel(content) {
		issues = append(issues, GeneratedContentIssue{
			Code:    "prompt_label_leak",
			Message: "正文泄漏了内部提示标签，请删除提示内容，只保留小说正文。",
		})
	}

	if containsAdjacentRepeatedLongParagraphs(content) {
		issues = append(issues, GeneratedContentIssue{
			Code:    "adjacent_repeated_paragraph",
			Message: "正文包含紧邻的长段落重复，请删除重复段落并补齐叙事。",
		})
	}

	return issues
}

func ValidateGeneratedContentForState(state *GenerationState) []GeneratedContentIssue {
	if state == nil || state.EventChapterCount == 0 {
		if state == nil {
			return []GeneratedContentIssue{{Code: "content_too_short", Message: "正文为空。"}}
		}
		return ValidateGeneratedContent(state.Draft)
	}
	issues := validateGeneratedContentSafety(state.Draft)
	wordCount := len([]rune(strings.TrimSpace(state.Draft)))
	minimum := minGeneratedContentRunes
	maximum := maxGeneratedContentRunes
	if state.EventSegmentIndex == 0 {
		minimum *= state.EventChapterCount
		maximum *= state.EventChapterCount
	}
	if wordCount < minimum {
		issues = append([]GeneratedContentIssue{{
			Code:    "content_too_short",
			Message: fmt.Sprintf("连续情节字数不达标：当前约 %d 字。请补写到 %d–%d 字。", wordCount, minimum, maximum),
		}}, issues...)
	} else if wordCount > maximum {
		issues = append([]GeneratedContentIssue{{
			Code:    "content_too_long",
			Message: fmt.Sprintf("连续情节字数超标：当前约 %d 字。请删减到 %d–%d 字。", wordCount, minimum, maximum),
		}}, issues...)
	}
	return issues
}

func validateGeneratedContentSafety(content string) []GeneratedContentIssue {
	issues := make([]GeneratedContentIssue, 0, 4)
	if !utf8.ValidString(content) {
		issues = append(issues, GeneratedContentIssue{Code: "invalid_utf8", Message: "正文包含无效字符编码，请重新生成有效的 UTF-8 文本。"})
	}
	if containsDisallowedControlCharacter(content) {
		issues = append(issues, GeneratedContentIssue{Code: "control_character", Message: "正文包含异常控制字符，请删除后重新生成。"})
	}
	if containsGeneratedContentPromptLabel(content) {
		issues = append(issues, GeneratedContentIssue{Code: "prompt_label_leak", Message: "正文泄漏了内部提示标签，请删除提示内容，只保留小说正文。"})
	}
	if containsAdjacentRepeatedLongParagraphs(content) {
		issues = append(issues, GeneratedContentIssue{Code: "adjacent_repeated_paragraph", Message: "正文包含紧邻的长段落重复，请删除重复段落并补齐叙事。"})
	}
	return issues
}

func HasBlockingGeneratedContentIssuesForBatch(content string) bool {
	return len(ValidateGeneratedContentForBatch(content)) > 0
}

// ValidateGeneratedContentForBatch 返回连续批次单段草稿的全部阻断问题。
// 安全问题优先返回，便于诊断日志直接给出可行动的原因；长度不足放在最后。
func ValidateGeneratedContentForBatch(content string) []GeneratedContentIssue {
	issues := validateGeneratedContentSafety(content)
	wordCount := len([]rune(strings.TrimSpace(content)))
	if wordCount < minBatchContentRunes {
		issues = append(issues, GeneratedContentIssue{
			Code:    "content_too_short",
			Message: fmt.Sprintf("连续情节字数不达标：当前约 %d 字。请补写到至少 %d 字。", wordCount, minBatchContentRunes),
		})
	}
	return issues
}

// HasContinuousRestartSignals 判断当前段是否在重写上一段已经写过的内容（时间线回退）。
// 它只比较两段文本的结尾与开头是否大段重合，不依赖任何题材关键词：
// 真正的续写应当从上一段最后现场继续，开头不该复述上一段结尾。
// previousTail 为空时不做判定（首段没有可比较的对象）。
func HasContinuousRestartSignals(previousTail, content string) bool {
	previous := normalizeRestartText(previousTail)
	current := normalizeRestartText(content)
	if len(previous) == 0 || len(current) == 0 {
		return false
	}
	previousRunes := []rune(previous)
	if len(previousRunes) > restartProbeRunes {
		previousRunes = previousRunes[len(previousRunes)-restartProbeRunes:]
	}
	currentRunes := []rune(current)
	if len(currentRunes) > restartProbeRunes {
		currentRunes = currentRunes[:restartProbeRunes]
	}
	window := restartOpeningWindowRunes
	if len(currentRunes) < window {
		window = len(currentRunes)
	}
	if window < 20 {
		return false
	}
	// 上一段结尾用步长 1 建窗口集合，避免对齐误差漏判；当前段开头按四分之一窗口采样。
	previousSet := make(map[string]struct{}, len(previousRunes))
	for start := 0; start+window <= len(previousRunes); start++ {
		previousSet[string(previousRunes[start:start+window])] = struct{}{}
	}
	step := window / 4
	if step < 1 {
		step = 1
	}
	totalWindows := 0
	matchedWindows := 0
	for start := 0; start+window <= len(currentRunes); start += step {
		totalWindows++
		if _, ok := previousSet[string(currentRunes[start:start+window])]; ok {
			matchedWindows++
		}
	}
	if totalWindows == 0 {
		return false
	}
	return matchedWindows >= restartMinSharedWindows &&
		float64(matchedWindows)/float64(totalWindows) >= restartOpeningMatchRatio
}

// normalizeRestartText 去掉空白与标点，避免排版差异影响重合判定。
func normalizeRestartText(value string) string {
	return normalizeEvidenceText(strings.TrimSpace(value))
}

// nonLengthBlockingIssues 过滤掉“字数超标”问题：超长由自动拆章处理，不触发删减重写；
// 字数不足、重复、编码等其它问题仍照常阻断。
func nonLengthBlockingIssues(issues []GeneratedContentIssue) []GeneratedContentIssue {
	filtered := make([]GeneratedContentIssue, 0, len(issues))
	for _, issue := range issues {
		if issue.Code == "content_too_long" {
			continue
		}
		filtered = append(filtered, issue)
	}
	return filtered
}

func HasBlockingGeneratedContentIssues(content string) bool {
	for _, issue := range ValidateGeneratedContent(content) {
		switch issue.Code {
		case "content_too_long":
			continue
		default:
			return true
		}
	}
	return false
}

func containsDisallowedControlCharacter(content string) bool {
	for _, character := range content {
		if unicode.IsControl(character) && character != '\n' && character != '\r' && character != '\t' {
			return true
		}
	}
	return false
}

func containsGeneratedContentPromptLabel(content string) bool {
	for _, label := range generatedContentPromptLabels {
		if strings.Contains(content, label) {
			return true
		}
	}
	return false
}

func containsAdjacentRepeatedLongParagraphs(content string) bool {
	paragraphs := generatedContentParagraphBoundary.Split(content, -1)
	previous := ""
	for _, paragraph := range paragraphs {
		paragraph = strings.TrimSpace(paragraph)
		if paragraph == "" {
			continue
		}
		if paragraph == previous && len([]rune(paragraph)) >= minRepeatedParagraphRunes {
			return true
		}
		previous = paragraph
	}
	return false
}
