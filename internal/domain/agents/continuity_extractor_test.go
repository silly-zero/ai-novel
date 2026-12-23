package agents

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"
)

type continuityExtractorLLM struct {
	responses []string
	calls     int
	user      string
	err       error
}

func (f *continuityExtractorLLM) Generate(_ context.Context, _, user string) (string, error) {
	f.calls++
	f.user = user
	if f.err != nil {
		return "", f.err
	}
	index := f.calls - 1
	if index >= len(f.responses) {
		index = len(f.responses) - 1
	}
	return f.responses[index], nil
}

func (*continuityExtractorLLM) StreamGenerate(context.Context, string, string, func(string) error) error {
	return nil
}

func TestValidateContinuityPacketRejectsNil(t *testing.T) {
	if err := ValidateContinuityPacket(nil); err == nil || err.Error() != "continuity packet is nil" {
		t.Fatalf("error = %v", err)
	}
}

func TestValidateContinuityPacketNormalizesValidPacket(t *testing.T) {
	packet := ContinuityPacket{
		LastBeat:   "  结尾动作  ",
		OpenLoops:  []string{"  悬念一  ", "", "悬念二"},
		NextAction: "  下一步动作  ",
	}
	if err := ValidateContinuityPacket(&packet); err != nil {
		t.Fatal(err)
	}
	if packet.LastBeat != "结尾动作" || packet.NextAction != "下一步动作" ||
		!reflect.DeepEqual(packet.OpenLoops, []string{"悬念一", "悬念二"}) {
		t.Fatalf("packet = %#v", packet)
	}
}

func TestValidateContinuityPacketIgnoresBlankLoopsBeforeCounting(t *testing.T) {
	packet := ContinuityPacket{
		LastBeat:   "结尾动作",
		OpenLoops:  []string{"一", "二", "三", "  "},
		NextAction: "下一步动作",
	}
	if err := ValidateContinuityPacket(&packet); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(packet.OpenLoops, []string{"一", "二", "三"}) {
		t.Fatalf("packet = %#v", packet)
	}
}

func TestValidateContinuityPacketAllowsEmptyOpenLoops(t *testing.T) {
	packet := ContinuityPacket{LastBeat: "结尾动作", NextAction: "下一步动作"}
	if err := ValidateContinuityPacket(&packet); err != nil {
		t.Fatal(err)
	}
}

func TestValidateContinuityPacketRejectsInvalidFields(t *testing.T) {
	tests := []struct {
		name   string
		packet ContinuityPacket
		want   string
	}{
		{name: "missing last beat", packet: ContinuityPacket{NextAction: "下一步"}, want: "last_beat is required"},
		{name: "missing next action", packet: ContinuityPacket{LastBeat: "结尾"}, want: "next_action is required"},
		{name: "long last beat", packet: ContinuityPacket{LastBeat: strings.Repeat("字", maxContinuityTextRunes+1), NextAction: "下一步"}, want: "last_beat exceeds"},
		{name: "long next action", packet: ContinuityPacket{LastBeat: "结尾", NextAction: strings.Repeat("字", maxContinuityTextRunes+1)}, want: "next_action exceeds"},
		{name: "long loop", packet: ContinuityPacket{LastBeat: "结尾", OpenLoops: []string{strings.Repeat("字", maxContinuityTextRunes+1)}, NextAction: "下一步"}, want: "open_loops exceeds"},
		{name: "too many loops", packet: ContinuityPacket{LastBeat: "结尾", OpenLoops: []string{"一", "二", "三", "四"}, NextAction: "下一步"}, want: "at most 3"},
		{name: "duplicate loops", packet: ContinuityPacket{LastBeat: "结尾", OpenLoops: []string{"悬念", " 悬念 "}, NextAction: "下一步"}, want: "duplicate"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if err := ValidateContinuityPacket(&test.packet); err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("error = %v, want %q", err, test.want)
			}
		})
	}
}

func TestDecodeContinuityPacketAcceptsBoundedWrappersAndAliases(t *testing.T) {
	valid := `{"last_beat":"结尾动作","open_loops":["悬念"],"next_action":"下一步"}`
	for _, candidate := range []string{
		valid,
		`[` + valid + `]`,
		`{"continuity":` + valid + `}`,
		`{"packet":` + valid + `}`,
		`{"data":` + valid + `}`,
		`{"lastBeat":"结尾动作","openLoops":["悬念"],"nextAction":"下一步"}`,
	} {
		packet, err := decodeContinuityPacket([]byte(candidate))
		if err != nil || packet.LastBeat != "结尾动作" || packet.NextAction != "下一步" || len(packet.OpenLoops) != 1 {
			t.Fatalf("candidate=%s packet=%#v err=%v", candidate, packet, err)
		}
	}
}

func TestDecodeContinuityPacketRejectsAmbiguousOrInvalidWrappers(t *testing.T) {
	valid := `{"last_beat":"结尾动作","open_loops":[],"next_action":"下一步"}`
	for _, candidate := range []string{
		`[]`,
		`[` + valid + `,` + valid + `]`,
		`{"continuity":` + valid + `,"packet":` + valid + `}`,
		`{"continuity":{"packet":` + valid + `}}`,
		`{"last_beat":"结尾动作","lastBeat":"结尾动作","open_loops":[],"next_action":"下一步"}`,
		`{"last_beat":"结尾动作","open_loops":"悬念","next_action":"下一步"}`,
		`{"last_beat":"结尾动作","open_loops":[],"next_action":{"text":"下一步"}}`,
		`{"data":` + "\"" + valid + "\"" + `}`,
	} {
		if _, err := decodeContinuityPacket([]byte(candidate)); err == nil {
			t.Fatalf("candidate=%s was accepted", candidate)
		}
	}
}

func TestValidateContinuityPacketAgainstDraftStillRequiresExactEvidence(t *testing.T) {
	packet, err := decodeContinuityPacket([]byte(`{"lastBeat":"主角推开密门。","openLoops":["门后是谁。"],"nextAction":"主角跨入密门。"}`))
	if err != nil {
		t.Fatal(err)
	}
	if err := ValidateContinuityPacketAgainstDraft(&packet, "主角推开密门。门后是谁。主角跨入密门。"); err != nil {
		t.Fatal(err)
	}
	packet.NextAction = "主角跨入密门！"
	if err := ValidateContinuityPacketAgainstDraft(&packet, "主角推开密门。门后是谁。主角跨入密门。"); err == nil {
		t.Fatal("non-exact evidence was accepted")
	}
}

func TestValidateContinuityPacketRejectsOversizedWrappedValues(t *testing.T) {
	candidate := `{"data":{"lastBeat":"` + strings.Repeat("字", maxContinuityTextRunes+1) + `","openLoops":[],"nextAction":"下一步"}}`
	packet, err := decodeContinuityPacket([]byte(candidate))
	if err != nil {
		t.Fatal(err)
	}
	if err := ValidateContinuityPacket(&packet); err == nil || !strings.Contains(err.Error(), "last_beat exceeds") {
		t.Fatalf("validation error = %v", err)
	}
}

func TestValidateContinuityPacketRejectsUnknownGenericFields(t *testing.T) {
	for _, candidate := range []string{
		`{"beat":"结尾动作","loops":[],"action":"下一步"}`,
		`{"continuity":{"beat":"结尾动作","loops":[],"action":"下一步"}}`,
	} {
		if _, err := decodeContinuityPacket([]byte(candidate)); err == nil {
			t.Fatalf("candidate=%s was accepted", candidate)
		}
	}
}

func TestContinuityExtractorExtractsFinalDraftPacket(t *testing.T) {
	llm := &continuityExtractorLLM{responses: []string{`{"last_beat":" 主角推开密门。 ","open_loops":[" 门后是谁 ",""],"next_action":" 主角跨入密门。 "}`}}
	state := &GenerationState{
		Draft:     "主角推开密门。门后是谁。主角跨入密门。",
		Outline:   "本章大纲",
		SceneCard: "场景卡",
		PreviousContinuity: ContinuityPacket{
			NextAction: "检查密门",
		},
	}

	got, err := NewContinuityExtractor(llm).Extract(context.Background(), state)
	if err != nil {
		t.Fatal(err)
	}
	if got.Continuity.LastBeat != "主角推开密门。" || got.Continuity.NextAction != "主角跨入密门。" || len(got.Continuity.OpenLoops) != 1 || got.ContinuityExtractionFailed {
		t.Fatalf("continuity = %#v, extraction_failed = %v", got.Continuity, got.ContinuityExtractionFailed)
	}
	if !strings.Contains(llm.user, "最终正文") || !strings.Contains(llm.user, "检查密门") {
		t.Fatalf("extractor prompt = %s", llm.user)
	}
}

func TestContinuityExtractorRepairsInvalidPacketOnce(t *testing.T) {
	llm := &continuityExtractorLLM{responses: []string{
		`{"last_beat":"","open_loops":[],"next_action":""}`,
		`{"last_beat":"结尾动作","open_loops":[],"next_action":"下一步动作"}`,
	}}

	if _, err := NewContinuityExtractor(llm).Extract(context.Background(), &GenerationState{Draft: "结尾动作。下一步动作"}); err != nil {
		t.Fatal(err)
	}
	if llm.calls != 2 {
		t.Fatalf("calls = %d, want 2", llm.calls)
	}
}

func TestValidateContinuityPacketAgainstDraftRejectsUnsupportedEvidence(t *testing.T) {
	draft := "主角推开密门。门后是谁。主角跨入密门。"
	base := ContinuityPacket{
		LastBeat:   "主角推开密门。",
		OpenLoops:  []string{"门后是谁。"},
		NextAction: "主角跨入密门。",
	}
	for _, test := range []struct {
		name   string
		packet ContinuityPacket
		want   string
	}{
		{name: "last beat", packet: ContinuityPacket{LastBeat: "不存在的结尾", OpenLoops: base.OpenLoops, NextAction: base.NextAction}, want: "last_beat"},
		{name: "next action", packet: ContinuityPacket{LastBeat: base.LastBeat, OpenLoops: base.OpenLoops, NextAction: "不存在的动作"}, want: "next_action"},
		{name: "open loop", packet: ContinuityPacket{LastBeat: base.LastBeat, OpenLoops: []string{"不存在的悬念"}, NextAction: base.NextAction}, want: "open_loops"},
	} {
		t.Run(test.name, func(t *testing.T) {
			if err := ValidateContinuityPacketAgainstDraft(&test.packet, draft); err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("error = %v, want %q", err, test.want)
			}
		})
	}
}

func TestValidateContinuityPacketAgainstDraftAllowsExactEvidence(t *testing.T) {
	packet := ContinuityPacket{
		LastBeat:   "主角推开密门。",
		OpenLoops:  []string{"门后是谁。"},
		NextAction: "主角跨入密门。",
	}
	if err := ValidateContinuityPacketAgainstDraft(&packet, "主角推开密门。门后是谁。主角跨入密门。"); err != nil {
		t.Fatal(err)
	}
}

func TestContinuityExtractorRepairsUnsupportedEvidenceOnce(t *testing.T) {
	llm := &continuityExtractorLLM{responses: []string{
		`{"last_beat":"不存在的结尾","open_loops":[],"next_action":"不存在的动作"}`,
		`{"last_beat":"主角推开密门。","open_loops":["门后是谁。"],"next_action":"主角跨入密门。"}`,
	}}
	state := &GenerationState{Draft: "主角推开密门。门后是谁。主角跨入密门。"}
	got, err := NewContinuityExtractor(llm).Extract(context.Background(), state)
	if err != nil || llm.calls != 2 {
		t.Fatalf("state = %#v, err = %v, calls = %d", got, err, llm.calls)
	}
	if got.Continuity.LastBeat != "主角推开密门。" {
		t.Fatalf("continuity = %#v", got.Continuity)
	}
}

func TestContinuityExtractorInvalidEvidencePreservesPacketAndDowngrades(t *testing.T) {
	llm := &continuityExtractorLLM{responses: []string{
		`{"last_beat":"不存在的结尾","open_loops":[],"next_action":"不存在的动作"}`,
		`{"last_beat":"仍不存在","open_loops":[],"next_action":"仍不存在"}`,
	}}
	state := &GenerationState{
		Draft:      "正文",
		Continuity: ContinuityPacket{LastBeat: "旧结尾", NextAction: "旧动作"},
	}
	got, err := NewContinuityExtractor(llm).Extract(context.Background(), state)
	if err != nil || llm.calls != 2 {
		t.Fatalf("state = %#v, err = %v, calls = %d", got, err, llm.calls)
	}
	if got.Continuity.LastBeat != "旧结尾" || got.Continuity.NextAction != "旧动作" || !got.ContinuityExtractionFailed {
		t.Fatalf("continuity = %#v, extraction_failed = %v", got.Continuity, got.ContinuityExtractionFailed)
	}
}

func TestContinuityExtractorDoesNotReplacePacketOnFailure(t *testing.T) {
	providerErr := errors.New("provider failed")
	state := &GenerationState{
		Draft:      "正文",
		Continuity: ContinuityPacket{LastBeat: "旧结尾", NextAction: "旧动作"},
	}
	got, err := NewContinuityExtractor(&continuityExtractorLLM{err: providerErr}).Extract(context.Background(), state)
	if !errors.Is(err, providerErr) {
		t.Fatalf("error = %v", err)
	}
	if got.ContinuityExtractionFailed {
		t.Fatal("provider failure was marked as extraction failure")
	}
	if got.Continuity.LastBeat != "旧结尾" || got.Continuity.NextAction != "旧动作" {
		t.Fatalf("continuity changed: %#v", got.Continuity)
	}
}

func TestContinuityExtractorDecodesAndNormalizesTitle(t *testing.T) {
	llm := &continuityExtractorLLM{responses: []string{`{"last_beat":"主角推开密门。","open_loops":[],"next_action":"主角跨入密门。","title":"《第3章 密门之后！》"}`}}
	got, err := NewContinuityExtractor(llm).Extract(context.Background(), &GenerationState{Draft: "主角推开密门。主角跨入密门。"})
	if err != nil {
		t.Fatal(err)
	}
	if got.Continuity.Title != "密门之后" {
		t.Fatalf("title = %q, want 密门之后", got.Continuity.Title)
	}
}

func TestNormalizeChapterTitleStripsDecorationsAndCapsLength(t *testing.T) {
	for _, test := range []struct {
		input string
		want  string
	}{
		{input: "  密门之后  ", want: "密门之后"},
		{input: "第十二章：血书现世。", want: "血书现世"},
		{input: "第 7 章 - 破局", want: "破局"},
		{input: "「祭坛之下」", want: "祭坛之下"},
		{input: "第3章", want: ""},
		{input: "   ", want: ""},
		{input: strings.Repeat("字", maxChapterTitleRunes+10), want: strings.Repeat("字", maxChapterTitleRunes)},
	} {
		if got := normalizeChapterTitle(test.input); got != test.want {
			t.Fatalf("normalizeChapterTitle(%q) = %q, want %q", test.input, got, test.want)
		}
	}
}

func TestContinuityPacketTitleDoesNotAffectIsEmpty(t *testing.T) {
	packet := ContinuityPacket{Title: "仅标题"}
	if !packet.IsEmpty() {
		t.Fatal("packet with only Title must still be considered empty")
	}
}

func TestDeriveBatchContinuityTakesTrailingSentenceRun(t *testing.T) {
	draft := "第一段。第二段。第三段。最后一句停在门口。"
	packet := DeriveBatchContinuity(draft)
	if packet.LastBeat != draft || packet.NextAction != draft {
		t.Fatalf("short draft handoff = %#v", packet)
	}
	if len(packet.OpenLoops) != 0 {
		t.Fatalf("open loops = %#v", packet.OpenLoops)
	}
}

func TestDeriveBatchContinuityKeepsWholeSentencesAtTail(t *testing.T) {
	sentence := "他握紧刀柄站在门前，听见门后传来脚步声。"
	draft := strings.Repeat(sentence, 40)
	packet := DeriveBatchContinuity(draft)
	if packet.LastBeat == "" || len([]rune(packet.LastBeat)) > maxContinuityTextRunes {
		t.Fatalf("handoff length = %d", len([]rune(packet.LastBeat)))
	}
	if !strings.HasSuffix(draft, packet.LastBeat) {
		t.Fatalf("handoff is not a draft suffix")
	}
	if !strings.HasPrefix(packet.LastBeat, "他握紧刀柄") {
		t.Fatalf("handoff starts mid-sentence: %q", packet.LastBeat[:30])
	}
	if err := ValidateContinuityPacketAgainstDraft(&packet, draft); err != nil {
		t.Fatalf("derived packet rejected: %v", err)
	}
}

func TestDeriveBatchContinuityEmptyDraft(t *testing.T) {
	if packet := DeriveBatchContinuity("  "); packet.LastBeat != "" || packet.NextAction != "" {
		t.Fatalf("empty draft packet = %#v", packet)
	}
}

func TestDeriveBatchContinuityFallsBackWhenAlignedWindowIsTooShort(t *testing.T) {
	// 窗口起点落在长句中，对齐后只剩 1 个 rune（太短），应退回取包含该句在内的完整句子。
	long := strings.Repeat("字", maxContinuityTextRunes-2)
	draft := "前一句。" + long + "。x"
	packet := DeriveBatchContinuity(draft)
	if len([]rune(packet.LastBeat)) <= minContinuityHandoffRunes {
		t.Fatalf("handoff too short: %q", packet.LastBeat)
	}
	if !strings.HasSuffix(draft, packet.LastBeat) || !strings.HasPrefix(packet.LastBeat, "字") {
		t.Fatalf("handoff = %q", packet.LastBeat[:30])
	}
	if err := ValidateContinuityPacketAgainstDraft(&packet, draft); err != nil {
		t.Fatalf("derived packet rejected: %v", err)
	}
}

func TestLastContinuitySentenceStart(t *testing.T) {
	runes := []rune("第一句。第二句！")
	if got := lastContinuitySentenceStart(runes); got != 4 {
		t.Fatalf("start = %d, want 4", got)
	}
	if got := lastContinuitySentenceStart([]rune("没有句号")); got != 0 {
		t.Fatalf("start = %d, want 0", got)
	}
	if got := lastContinuitySentenceStart(nil); got != 0 {
		t.Fatalf("start = %d, want 0", got)
	}
}
