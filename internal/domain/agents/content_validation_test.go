package agents

import (
	"strings"
	"testing"
)

func TestHasBlockingGeneratedContentIssuesForBatchAllowsShortNaturalSegment(t *testing.T) {
	if HasBlockingGeneratedContentIssuesForBatch(strings.Repeat("文", 1000)) {
		t.Fatal("expected a short continuous segment to be allowed")
	}
	if !HasBlockingGeneratedContentIssuesForBatch(strings.Repeat("文", 999)) {
		t.Fatal("expected an abnormally short continuous segment to be blocked")
	}
}

func TestValidateGeneratedContentForBatchReportsConcreteIssues(t *testing.T) {
	issues := ValidateGeneratedContentForBatch(strings.Repeat("文", 300))
	if len(issues) != 1 || issues[0].Code != "content_too_short" {
		t.Fatalf("issues = %#v, want only content_too_short", issues)
	}

	issues = ValidateGeneratedContentForBatch(strings.Repeat("文", 300) + "【场景卡】")
	if len(issues) != 2 || issues[0].Code != "prompt_label_leak" || issues[1].Code != "content_too_short" {
		t.Fatalf("issues = %#v, want safety issue before length issue", issues)
	}

	if issues := ValidateGeneratedContentForBatch(strings.Repeat("文", 1000)); len(issues) != 0 {
		t.Fatalf("issues = %#v, want none", issues)
	}
}

func TestHasBlockingGeneratedContentIssuesIgnoresOnlyExcessLength(t *testing.T) {
	if HasBlockingGeneratedContentIssues(strings.Repeat("文", 4001)) {
		t.Fatal("excess-length-only issue was treated as blocking")
	}
	if !HasBlockingGeneratedContentIssues(strings.Repeat("文", 2499)) {
		t.Fatal("short content was not treated as blocking")
	}
	if !HasBlockingGeneratedContentIssues(strings.Repeat("文", 2500) + "【场景卡】") {
		t.Fatal("prompt label was not treated as blocking")
	}
}

func TestValidateGeneratedContentWordCountBoundaries(t *testing.T) {
	tests := []struct {
		name      string
		content   string
		issueCode string
	}{
		{name: "minimum", content: strings.Repeat("文", minGeneratedContentRunes)},
		{name: "maximum", content: strings.Repeat("文", maxGeneratedContentRunes)},
		{name: "trimmed minimum", content: " \n\t" + strings.Repeat("文", minGeneratedContentRunes) + "\r\n "},
		{name: "too short", content: strings.Repeat("文", minGeneratedContentRunes-1), issueCode: "content_too_short"},
		{name: "too long", content: strings.Repeat("文", maxGeneratedContentRunes+1), issueCode: "content_too_long"},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			issues := ValidateGeneratedContent(test.content)
			if test.issueCode == "" {
				if len(issues) != 0 {
					t.Fatalf("issues = %#v, want none", issues)
				}
				return
			}
			if len(issues) != 1 || issues[0].Code != test.issueCode {
				t.Fatalf("issues = %#v, want only %q", issues, test.issueCode)
			}
		})
	}
}

func TestValidateGeneratedContentRejectsInvalidEncodingAndControlCharacters(t *testing.T) {
	validBody := strings.Repeat("文", minGeneratedContentRunes)
	tests := []struct {
		name      string
		content   string
		issueCode string
	}{
		{name: "invalid utf8", content: validBody + string([]byte{0xff}), issueCode: "invalid_utf8"},
		{name: "nul", content: validBody + "\x00", issueCode: "control_character"},
		{name: "escape", content: validBody + "\x1b", issueCode: "control_character"},
		{name: "allowed whitespace", content: strings.Repeat("文", 1000) + "\n\r\t" + strings.Repeat("文", minGeneratedContentRunes-1000)},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			issues := ValidateGeneratedContent(test.content)
			if test.issueCode == "" {
				if len(issues) != 0 {
					t.Fatalf("issues = %#v, want none", issues)
				}
				return
			}
			if !hasGeneratedContentIssue(issues, test.issueCode) {
				t.Fatalf("issues = %#v, want %q", issues, test.issueCode)
			}
		})
	}
}

func TestValidateGeneratedContentRejectsExactPromptLabels(t *testing.T) {
	body := strings.Repeat("文", minGeneratedContentRunes)
	for _, label := range generatedContentPromptLabels {
		t.Run(label, func(t *testing.T) {
			issues := ValidateGeneratedContent(body + label)
			if !hasGeneratedContentIssue(issues, "prompt_label_leak") {
				t.Fatalf("issues = %#v, want prompt label leak", issues)
			}
		})
	}

	for _, allowed := range []string{
		"场景卡",
		"【场景卡片】",
		"## 场景卡",
		"小说人物提到了背景资料和本章契约。",
	} {
		issues := ValidateGeneratedContent(body + allowed)
		if hasGeneratedContentIssue(issues, "prompt_label_leak") {
			t.Fatalf("content suffix %q caused prompt leak: %#v", allowed, issues)
		}
	}
}

func TestValidateGeneratedContentRejectsOnlyAdjacentExactLongParagraphs(t *testing.T) {
	body := strings.Repeat("正文", 1250)
	paragraph := strings.Repeat("重复", minRepeatedParagraphRunes/2)
	tests := []struct {
		name     string
		content  string
		rejected bool
	}{
		{name: "adjacent long paragraphs", content: body + "\n\n" + paragraph + "\n\n" + paragraph, rejected: true},
		{name: "unicode whitespace blank line", content: body + "\n\n" + paragraph + "\n 　\n" + paragraph, rejected: true},
		{name: "crlf blank line", content: body + "\r\n\r\n" + paragraph + "\r\n\t\r\n" + paragraph, rejected: true},
		{name: "short paragraphs", content: body + "\n\n短句\n\n短句"},
		{name: "nonadjacent paragraphs", content: body + "\n\n" + paragraph + "\n\n中间段落\n\n" + paragraph},
		{name: "near duplicate", content: body + "\n\n" + paragraph + "\n\n" + paragraph + "不同"},
		{name: "different internal whitespace", content: body + "\n\n" + paragraph + "\n\n" + paragraph[:30] + " " + paragraph[30:]},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			issues := ValidateGeneratedContent(test.content)
			got := hasGeneratedContentIssue(issues, "adjacent_repeated_paragraph")
			if got != test.rejected {
				t.Fatalf("repeated paragraph issue = %v, want %v; issues = %#v", got, test.rejected, issues)
			}
		})
	}
}

func TestValidateGeneratedContentIssuesAreStableAndBounded(t *testing.T) {
	content := strings.Repeat("文", maxGeneratedContentRunes+1) + string([]byte{0xff}) + "\x00\x01【场景卡】【本章契约】"
	issues := ValidateGeneratedContent(content)
	wantCodes := []string{"content_too_long", "invalid_utf8", "control_character", "prompt_label_leak"}
	if len(issues) != len(wantCodes) {
		t.Fatalf("issues = %#v, want %d", issues, len(wantCodes))
	}
	for index, code := range wantCodes {
		if issues[index].Code != code {
			t.Fatalf("issues[%d].Code = %q, want %q", index, issues[index].Code, code)
		}
		if issues[index].Message == "" || strings.Contains(issues[index].Message, "\x00") || strings.Contains(issues[index].Message, "【场景卡】") {
			t.Fatalf("unsafe issue message = %q", issues[index].Message)
		}
	}
}

func TestHasContinuousRestartSignalsDetectsRepeatedOpening(t *testing.T) {
	previous := strings.Repeat("林云推开石门，停在密室入口，火把照亮墙上的古老符文。", 20)
	previousRunes := []rune(previous)
	// 当前段开头逐字重复上一段结尾：说明模型没有承接现场而是重写已发生内容。
	restart := string(previousRunes[len(previousRunes)-300:]) + "随后他才发现石门后面还有一条暗道。"
	if !HasContinuousRestartSignals(previous, restart) {
		t.Fatal("repeated opening from previous tail was not detected as a restart")
	}
	// 正常续写：开头承接但表述不同。
	continuation := "火把的光摇曳了一下，林云没有立刻迈步，而是先侧耳听密室深处的动静。"
	if HasContinuousRestartSignals(previous, continuation) {
		t.Fatal("ordinary continuation was treated as a restart")
	}
	// 单句偶然重复不应判定为回退。
	singleEcho := "他想起林云推开石门时的犹豫，然后继续向前走。"
	if HasContinuousRestartSignals(previous, singleEcho) {
		t.Fatal("a single echoed sentence was treated as a restart")
	}
	// 没有上一段（首段）时不判定。
	if HasContinuousRestartSignals("", previous) {
		t.Fatal("empty previous tail should never be treated as a restart")
	}
}
func hasGeneratedContentIssue(issues []GeneratedContentIssue, code string) bool {
	for _, issue := range issues {
		if issue.Code == code {
			return true
		}
	}
	return false
}

func TestFindCrossChapterRepeatsDetectsNearDuplicateChapter(t *testing.T) {
	// 历史章节：一段 3000 字的正文。
	base := "林云推开石门，火光映出墙上的古老符文。他低声念出咒文，石门缓缓开启，露出通往地下的阶梯。"
	previous := strings.Repeat(base, 40)
	draft := previous // 新草稿几乎逐字复写上一章

	matches := FindCrossChapterRepeats(draft, []string{previous})
	if len(matches) != 1 {
		t.Fatalf("matches = %#v, want 1", matches)
	}
	if matches[0].ChapterIndex != 1 || matches[0].Ratio < crossChapterRepeatRatio {
		t.Fatalf("match = %#v, want chapter 1 with high ratio", matches[0])
	}
	critique := CrossChapterRepeatCritique(matches)
	if !strings.Contains(critique, "第1章") || !strings.Contains(critique, "重复") {
		t.Fatalf("critique = %q", critique)
	}
}

func TestFindCrossChapterRepeatsIgnoresDistinctChapter(t *testing.T) {
	previous := strings.Repeat("苏青在山门外等候，雪落满肩。", 60)
	draft := strings.Repeat("林云踏上通往祭坛的石阶，两侧火把依次燃起，祭坛中央悬浮着一枚黑色令牌。", 60)

	if matches := FindCrossChapterRepeats(draft, []string{previous}); len(matches) != 0 {
		t.Fatalf("matches = %#v, want none for distinct content", matches)
	}
	if critique := CrossChapterRepeatCritique(nil); critique != "" {
		t.Fatalf("critique = %q, want empty", critique)
	}
}

func TestFindCrossChapterRepeatsSkipsShortDraftOrEmptyHistory(t *testing.T) {
	if matches := FindCrossChapterRepeats("太短了", []string{strings.Repeat("正文。", 2000)}); matches != nil {
		t.Fatalf("short draft matches = %#v, want nil", matches)
	}
	draft := strings.Repeat("林云推开石门，火光映出墙上的古老符文。", 60)
	if matches := FindCrossChapterRepeats(draft, nil); matches != nil {
		t.Fatalf("empty history matches = %#v, want nil", matches)
	}
}

func TestFindCrossChapterRepeatsReportsMostSimilarChaptersInOrder(t *testing.T) {
	shared := strings.Repeat("林云推开石门，火光映出墙上的古老符文。", 60)
	chapter1 := shared + strings.Repeat("无关内容甲。", 200)
	chapter2 := strings.Repeat("另一段完全不同的叙述，讲的是苏青在山门外等候。", 80)
	draft := shared + strings.Repeat("新的一段独有的推进内容，讲述祭坛上的黑色令牌。", 40)

	matches := FindCrossChapterRepeats(draft, []string{chapter1, chapter2})
	if len(matches) == 0 || matches[0].ChapterIndex != 1 {
		t.Fatalf("matches = %#v, want chapter 1 first", matches)
	}
	for _, match := range matches {
		if match.ChapterIndex == 2 {
			t.Fatalf("distinct chapter 2 reported as repeat: %#v", matches)
		}
	}
}
