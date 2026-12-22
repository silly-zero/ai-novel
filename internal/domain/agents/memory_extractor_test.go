package agents

import (
	"context"
	"errors"
	"strings"
	"testing"
)

func TestChapterMemoryExtractorParsesAndValidates(t *testing.T) {
	llm := &queuedStructuredLLM{responses: []string{
		`{"summary":"主角得到戒指","facts":[{"type":"event","content":"捡到戒指","evidence":"捡到一枚戒指"}]}`,
	}}
	extractor := NewChapterMemoryExtractor(llm)

	extraction, err := extractor.Extract(context.Background(), "他在山洞里捡到一枚戒指，戒指上刻着古老的符文。")
	if err != nil {
		t.Fatalf("Extract returned error: %v", err)
	}
	if extraction.Summary != "主角得到戒指" || len(extraction.Facts) != 1 {
		t.Fatalf("extraction = %#v", extraction)
	}
	if extraction.Facts[0].Type != MemoryTypeEvent || extraction.Facts[0].Evidence != "捡到一枚戒指" {
		t.Fatalf("fact = %#v", extraction.Facts[0])
	}
}

func TestChapterMemoryExtractorRepairsInvalidEvidence(t *testing.T) {
	// 首次 evidence 不在正文中，触发修复重试；第二次返回合法 evidence。
	llm := &queuedStructuredLLM{responses: []string{
		`{"summary":"摘要","facts":[{"type":"event","content":"事件","evidence":"编造的原文"}]}`,
		`{"summary":"摘要","facts":[{"type":"event","content":"事件","evidence":"捡到一枚戒指"}]}`,
	}}
	extractor := NewChapterMemoryExtractor(llm)

	extraction, err := extractor.Extract(context.Background(), "他在山洞里捡到一枚戒指。")
	if err != nil {
		t.Fatalf("Extract returned error: %v", err)
	}
	if llm.calls != 2 {
		t.Fatalf("calls = %d, want 2 (initial + repair)", llm.calls)
	}
	if len(extraction.Facts) != 1 || extraction.Facts[0].Evidence != "捡到一枚戒指" {
		t.Fatalf("extraction = %#v", extraction)
	}
}

func TestChapterMemoryExtractorWrapsStructuredFailure(t *testing.T) {
	llm := &queuedStructuredLLM{responses: []string{
		`{"summary":"摘要","facts":[{"type":"unknown","content":"事件","evidence":"捡到一枚戒指"}]}`,
		`{"summary":"摘要","facts":[{"type":"unknown","content":"事件","evidence":"捡到一枚戒指"}]}`,
	}}
	extractor := NewChapterMemoryExtractor(llm)

	_, err := extractor.Extract(context.Background(), "他在山洞里捡到一枚戒指。")
	var structuredErr *MemoryStructuredError
	if !errors.As(err, &structuredErr) {
		t.Fatalf("error = %v, want MemoryStructuredError", err)
	}
}

func TestChapterMemoryExtractorRejectsOverlongFacts(t *testing.T) {
	longContent := strings.Repeat("字", maxMemoryFactRunes+1)
	llm := &queuedStructuredLLM{responses: []string{
		`{"summary":"摘要","facts":[{"type":"event","content":"` + longContent + `","evidence":"捡到一枚戒指"}]}`,
		`{"summary":"摘要","facts":[{"type":"event","content":"` + longContent + `","evidence":"捡到一枚戒指"}]}`,
	}}
	extractor := NewChapterMemoryExtractor(llm)

	_, err := extractor.Extract(context.Background(), "他在山洞里捡到一枚戒指。")
	var structuredErr *MemoryStructuredError
	if !errors.As(err, &structuredErr) {
		t.Fatalf("error = %v, want MemoryStructuredError", err)
	}
}

func TestChapterMemoryExtractorResolvesForeshadowsWithEvidence(t *testing.T) {
	draft := "他在山洞里捡到一枚戒指，戒指上刻着古老的符文。老人说，那枚戒指本是师父的遗物。"
	llm := &queuedStructuredLLM{responses: []string{
		`{"summary":"主角得到戒指","facts":[{"type":"event","content":"捡到戒指","evidence":"捡到一枚戒指"}],"resolved_foreshadows":[{"index":1,"evidence":"那枚戒指本是师父的遗物"}]}`,
	}}
	extractor := NewChapterMemoryExtractor(llm)
	candidates := []ForeshadowCandidate{{ID: "11", Content: "戒指来历不明"}}

	extraction, err := extractor.ExtractWithForeshadows(context.Background(), draft, candidates)
	if err != nil {
		t.Fatalf("ExtractWithForeshadows returned error: %v", err)
	}
	if len(extraction.ResolvedForeshadows) != 1 || extraction.ResolvedForeshadows[0].Index != 1 {
		t.Fatalf("resolved = %#v, want one resolution for index 1", extraction.ResolvedForeshadows)
	}
	if !strings.Contains(llm.users[0], "【待回收伏笔】") || !strings.Contains(llm.users[0], "1. 戒指来历不明") {
		t.Fatalf("prompt missing foreshadow candidates: %s", llm.users[0])
	}
}

func TestChapterMemoryExtractorDropsUnsupportedForeshadowClaims(t *testing.T) {
	draft := "他在山洞里捡到一枚戒指。"
	llm := &queuedStructuredLLM{responses: []string{
		// index 越界、evidence 不在正文中、evidence 为空、只给编号：都应被静默丢弃，而不是触发修复或失败。
		`{"summary":"摘要","facts":[],"resolved_foreshadows":[{"index":5,"evidence":"捡到一枚戒指"},{"index":1,"evidence":"编造的原文"},{"index":1,"evidence":""},{"index":1},1]}`,
	}}
	extractor := NewChapterMemoryExtractor(llm)
	candidates := []ForeshadowCandidate{{ID: "11", Content: "戒指来历不明"}}

	extraction, err := extractor.ExtractWithForeshadows(context.Background(), draft, candidates)
	if err != nil {
		t.Fatalf("ExtractWithForeshadows returned error: %v", err)
	}
	if llm.calls != 1 {
		t.Fatalf("calls = %d, want 1 (unsupported claims must not trigger repair)", llm.calls)
	}
	if len(extraction.ResolvedForeshadows) != 0 {
		t.Fatalf("resolved = %#v, want none after filtering", extraction.ResolvedForeshadows)
	}
}

func TestChapterMemoryExtractorWithoutCandidatesIgnoresResolutions(t *testing.T) {
	draft := "他在山洞里捡到一枚戒指。"
	llm := &queuedStructuredLLM{responses: []string{
		`{"summary":"摘要","facts":[],"resolved_foreshadows":[{"index":1,"evidence":"捡到一枚戒指"}]}`,
	}}
	extractor := NewChapterMemoryExtractor(llm)

	extraction, err := extractor.Extract(context.Background(), draft)
	if err != nil {
		t.Fatalf("Extract returned error: %v", err)
	}
	if len(extraction.ResolvedForeshadows) != 0 {
		t.Fatalf("resolved = %#v, want none without candidates", extraction.ResolvedForeshadows)
	}
	if !strings.Contains(llm.users[0], "【待回收伏笔】\n（无）") {
		t.Fatalf("prompt missing empty foreshadow section: %s", llm.users[0])
	}
}
