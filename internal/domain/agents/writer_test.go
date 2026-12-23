package agents

import (
	"context"
	"errors"
	"strings"
	"testing"
)

type writerTestLLM struct {
	chunks       []string
	streamErr    error
	afterStream  func()
	systemPrompt string
	userPrompt   string
}

func (f *writerTestLLM) Generate(context.Context, string, string) (string, error) {
	return "", nil
}

func (f *writerTestLLM) StreamGenerate(ctx context.Context, systemPrompt, userPrompt string, onChunk func(string) error) error {
	f.systemPrompt = systemPrompt
	f.userPrompt = userPrompt
	for _, chunk := range f.chunks {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := onChunk(chunk); err != nil {
			return err
		}
	}
	if f.afterStream != nil {
		f.afterStream()
	}
	return f.streamErr
}

func TestWriterRunInjectsCompleteGenerationContext(t *testing.T) {
	llm := &writerTestLLM{chunks: []string{"新正文"}}
	state := &GenerationState{
		Idea:         "调查身世",
		FullOutline:  "全书主线：追查血书",
		ChapterIndex: 4,
		Outline:      "本章进入密室",
		ChapterContract: ChapterContract{
			Goal:          "确认密门线索",
			MustHappen:    []string{"找到密门"},
			MustNotHappen: []string{"揭晓反派"},
			EndState:      "决定进入密门",
		},
		MainlineBeat: MainlineEventBeat{
			ChapterIndex: 4,
			CurrentEvent: "找到密门",
			NextEvent:    "进入祭坛",
		},
		PreviousContinuity: ContinuityPacket{
			LastBeat:   "主角发现血书。",
			OpenLoops:  []string{"血书来源"},
			NextAction: "主角检查血书。",
		},
		SceneCard:     "密室场景",
		Context:       "林云当前状态：受伤",
		ManualContext: "血书由作者指定为残页",
		EditorNotes:   "保持克制叙事",
	}

	if _, err := NewWriterAgent(llm).Run(context.Background(), state); err != nil {
		t.Fatal(err)
	}
	for _, section := range []string{
		"【小说想法】\n调查身世",
		"【全书大纲】\n全书主线：追查血书",
		"【当前章节序号】\n第4章",
		"【本章大纲】\n本章进入密室",
		"【场景卡】\n密室场景",
		"【背景资料】\n林云当前状态：受伤",
	} {
		if !strings.Contains(llm.userPrompt, section) {
			t.Fatalf("writer prompt missing section %q: %s", section, llm.userPrompt)
		}
	}
	for _, value := range []string{
		"确认密门线索", "找到密门", "揭晓反派", "决定进入密门",
		"进入祭坛", "主角发现血书。", "血书来源", "主角检查血书。",
		"血书由作者指定为残页", "保持克制叙事",
	} {
		if !strings.Contains(llm.userPrompt, value) {
			t.Fatalf("writer prompt missing %q: %s", value, llm.userPrompt)
		}
	}
}

func TestGenerationContextPromptMarksBlankValuesMissing(t *testing.T) {
	prompt := generationContextPrompt(&GenerationState{
		Idea:          " \n ",
		FullOutline:   "\t",
		Outline:       " ",
		SceneCard:     "\n",
		Context:       " ",
		ManualContext: " \n ",
		EditorNotes:   "\t",
		ChapterIndex:  1,
	})
	for _, section := range []string{
		"【小说想法】\n（未提供）",
		"【全书大纲】\n（未提供）",
		"【本章大纲】\n（未提供）",
		"【场景卡】\n（未提供）",
		"【背景资料】\n（未提供）",
	} {
		if !strings.Contains(prompt, section) {
			t.Fatalf("prompt missing %q: %s", section, prompt)
		}
	}
	if strings.Contains(prompt, "【人工补充资料】") || strings.Contains(prompt, "【作者指令（人工干预）】") {
		t.Fatalf("prompt contains blank optional sections: %s", prompt)
	}
}

func TestWriterRunInjectsCanonConstraints(t *testing.T) {
	llm := &writerTestLLM{chunks: []string{"正文"}}
	state := &GenerationState{
		SceneCard: "场景",
		Context:   "背景",
		CanonConstraints: []CanonConstraint{
			{Kind: "character", Subject: "苏醒", Statement: "右眼有疤"},
		},
	}
	if _, err := NewWriterAgent(llm).Run(context.Background(), state); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"【冻结账本约束】", "苏醒", "右眼有疤"} {
		if !strings.Contains(llm.userPrompt, want) {
			t.Fatalf("writer prompt missing %q: %s", want, llm.userPrompt)
		}
	}
}

func TestGenerationContextPromptInjectsMainlineBeatOnlyOnce(t *testing.T) {
	prompt := generationContextPrompt(&GenerationState{
		ChapterIndex: 4,
		MainlineBeat: MainlineEventBeat{
			ChapterIndex: 4,
			CurrentEvent: "主角找到血书",
		},
	})
	if count := strings.Count(prompt, "【当前章节主线锚点"); count != 1 {
		t.Fatalf("mainline beat appears %d times, want exactly 1: %s", count, prompt)
	}
}

func TestWriterRunDeliversTokensInOrder(t *testing.T) {
	var tokens []string
	writer := NewWriterAgent(&writerTestLLM{chunks: []string{"第一段", "第二段", "第三段"}})
	state := &GenerationState{
		SceneCard: "场景",
		Context:   "背景",
		StreamSink: func(_ context.Context, event GenerationStreamEvent) error {
			if event.Type != GenerationStreamEventToken {
				t.Fatalf("event type = %q, want %q", event.Type, GenerationStreamEventToken)
			}
			tokens = append(tokens, event.Token)
			return nil
		},
	}

	if _, err := writer.Run(context.Background(), state); err != nil {
		t.Fatalf("Run() error = %v", err)
	}
	if got := strings.Join(tokens, ""); got != "第一段第二段第三段" {
		t.Fatalf("delivered tokens = %q, want complete ordered draft", got)
	}
}

func TestWriterRunInjectsPreviousContinuityOnRewrite(t *testing.T) {
	llm := &writerTestLLM{chunks: []string{"新正文"}}
	writer := NewWriterAgent(llm)
	state := &GenerationState{
		SceneCard: "场景",
		Context:   "背景",
		Draft:     "旧草稿",
		Critique:  "承接上一章",
		PreviousContinuity: ContinuityPacket{
			LastBeat:   "主角推开密门。",
			OpenLoops:  []string{"密门后是谁", "警报是否触发"},
			NextAction: "主角立即进入密门。",
		},
	}

	if _, err := writer.Run(context.Background(), state); err != nil {
		t.Fatal(err)
	}
	for _, value := range []string{"主角推开密门。", "密门后是谁", "警报是否触发", "主角立即进入密门。", "承接上一章"} {
		if !strings.Contains(llm.userPrompt, value) {
			t.Fatalf("writer prompt missing %q: %s", value, llm.userPrompt)
		}
	}
	if !strings.Contains(llm.systemPrompt, "开头必须承接") {
		t.Fatalf("writer system prompt missing continuity rule: %s", llm.systemPrompt)
	}
}
func TestWriterRunInjectsChapterContractOnRewrite(t *testing.T) {
	llm := &writerTestLLM{chunks: []string{"新正文"}}
	state := &GenerationState{
		SceneCard:       "场景",
		Context:         "背景",
		ChapterContract: validChapterContract(),
		Draft:           "旧正文",
		Critique:        "补齐血书情节",
	}

	if _, err := NewWriterAgent(llm).Run(context.Background(), state); err != nil {
		t.Fatal(err)
	}
	for _, value := range []string{
		"主角确认密门与身世有关",
		"主角进入密门",
		"主角发现旧王朝血书",
		"揭晓最终反派身份",
		"主角决定追踪血书指向的地下祭坛",
		"旧正文",
		"补齐血书情节",
	} {
		if !strings.Contains(llm.userPrompt, value) {
			t.Fatalf("writer prompt missing %q: %s", value, llm.userPrompt)
		}
	}
	for _, rule := range []string{
		"达到 ChapterGoal（本章阶段性推进节点）",
		"不能只被提及或计划",
		"ChapterGoal 不能只被提及或计划，应该出现能够证明本章推进已发生的具体动作、发现、决定或状态变化。",
		"逐条呈现全部 MustHappen",
		"不得执行 MustNotHappen",
		"章尾处于 EndState",
		"保持当前情节的因果连续性",
	} {
		if !strings.Contains(llm.systemPrompt, rule) {
			t.Fatalf("writer system prompt missing %q: %s", rule, llm.systemPrompt)
		}
	}
}

func TestWriterRunInjectsMainlineBeat(t *testing.T) {
	llm := &writerTestLLM{chunks: []string{"新正文"}}
	state := &GenerationState{
		SceneCard: "场景",
		Context:   "背景",
		MainlineBeat: MainlineEventBeat{
			ChapterIndex: 4,
			CurrentEvent: "主角找到血书",
			NextEvent:    "主角前往地下祭坛",
		},
	}

	if _, err := NewWriterAgent(llm).Run(context.Background(), state); err != nil {
		t.Fatal(err)
	}
	for _, value := range []string{"第4章", "主角找到血书", "主角前往地下祭坛"} {
		if !strings.Contains(llm.userPrompt, value) {
			t.Fatalf("writer prompt missing %q: %s", value, llm.userPrompt)
		}
	}
	for _, rule := range []string{"实际呈现本章事件", "不得在本章提前完成"} {
		if !strings.Contains(llm.systemPrompt, rule) {
			t.Fatalf("writer system prompt missing %q: %s", rule, llm.systemPrompt)
		}
	}
}

func TestWriterRunReturnsSinkErrorWithoutReplacingDraft(t *testing.T) {
	sinkErr := errors.New("stream consumer stopped")
	writer := NewWriterAgent(&writerTestLLM{chunks: []string{"第一段", "第二段", "第三段"}})
	state := &GenerationState{
		SceneCard: "场景",
		Context:   "背景",
		Draft:     "旧草稿",
		Critique:  "修改意见",
		CanonAssessment: []CanonConsistencyAssessment{{
			ConstraintIndex: 1,
			Satisfied:       true,
			Evidence:        "旧账本评估",
		}},
		MainlineAssessment: MainlineAssessment{
			CurrentEvent: ContractRequirementAssessment{
				Satisfied: true,
				Evidence:  "旧主线评估",
			},
		},
		IsApproved: true,
		StreamSink: func(_ context.Context, event GenerationStreamEvent) error {
			if event.Token == "第二段" {
				return sinkErr
			}
			return nil
		},
	}

	got, err := writer.Run(context.Background(), state)
	if !errors.Is(err, sinkErr) {
		t.Fatalf("Run() error = %v, want wrapped %v", err, sinkErr)
	}
	if got.Draft != "旧草稿" {
		t.Fatalf("Draft = %q, want original draft", got.Draft)
	}
	if got.Critique != "修改意见" {
		t.Fatalf("Critique = %q, want original critique", got.Critique)
	}
	if len(got.CanonAssessment) != 1 || got.CanonAssessment[0].Evidence != "旧账本评估" ||
		got.MainlineAssessment.CurrentEvent.Evidence != "旧主线评估" || !got.IsApproved {
		t.Fatalf("review state changed on sink failure: canon = %#v, mainline = %#v, approved = %v", got.CanonAssessment, got.MainlineAssessment, got.IsApproved)
	}
}

func TestWriterRunCompletesStream(t *testing.T) {
	llm := &writerTestLLM{chunks: []string{"第一段", "第二段"}}
	writer := NewWriterAgent(llm)
	state := &GenerationState{
		SceneCard: "场景",
		Context:   "背景",
		Draft:     "旧草稿",
		Critique:  "修改意见",
		ContractAssessment: ChapterContractAssessment{
			Goal: ContractRequirementAssessment{
				Satisfied: true,
				Evidence:  "旧草稿依据",
			},
		},
		ContinuityAssessment: ContinuityAssessment{
			ChapterTail: ContractRequirementAssessment{
				Satisfied: true,
				Evidence:  "旧章尾依据",
			},
		},
		CanonAssessment: []CanonConsistencyAssessment{{
			Satisfied: true,
			Evidence:  "旧账本评估",
		}},
		MainlineAssessment: MainlineAssessment{
			CurrentEvent: ContractRequirementAssessment{
				Satisfied: true,
				Evidence:  "旧主线评估",
			},
		},
		IsApproved: true,
	}

	got, err := writer.Run(context.Background(), state)
	if err != nil {
		t.Fatalf("Run() error = %v", err)
	}
	if got.Draft != "第一段第二段" {
		t.Fatalf("Draft = %q, want %q", got.Draft, "第一段第二段")
	}
	if got.Critique != "" {
		t.Fatalf("Critique = %q, want empty", got.Critique)
	}
	if got.ContractAssessment.Goal != (ContractRequirementAssessment{}) ||
		len(got.ContractAssessment.MustHappen) != 0 ||
		len(got.ContractAssessment.MustNotHappen) != 0 ||
		got.ContractAssessment.EndState != (ContractRequirementAssessment{}) {
		t.Fatalf("ContractAssessment = %#v, want empty", got.ContractAssessment)
	}
	if got.ContinuityAssessment.ChapterHead != nil ||
		got.ContinuityAssessment.ChapterTail != (ContractRequirementAssessment{}) {
		t.Fatalf("ContinuityAssessment = %#v, want empty", got.ContinuityAssessment)
	}
	if len(got.CanonAssessment) != 0 {
		t.Fatalf("CanonAssessment = %#v, want empty", got.CanonAssessment)
	}
	if !got.MainlineAssessment.IsEmpty() {
		t.Fatalf("MainlineAssessment = %#v, want empty", got.MainlineAssessment)
	}
	if got.IsApproved {
		t.Fatal("IsApproved = true, want false for unreviewed draft")
	}
}

func TestWriterRunReturnsStreamErrorWithoutReplacingDraft(t *testing.T) {
	streamErr := errors.New("connection reset")
	llm := &writerTestLLM{
		chunks:    []string{"不完整正文"},
		streamErr: streamErr,
	}
	writer := NewWriterAgent(llm)
	state := &GenerationState{
		SceneCard: "场景",
		Context:   "背景",
		Draft:     "旧草稿",
		Critique:  "修改意见",
		ContractAssessment: ChapterContractAssessment{
			Goal: ContractRequirementAssessment{
				Satisfied: true,
				Evidence:  "旧草稿依据",
			},
		},
		ContinuityAssessment: ContinuityAssessment{
			ChapterTail: ContractRequirementAssessment{
				Satisfied: true,
				Evidence:  "旧章尾依据",
			},
		},
		CanonAssessment: []CanonConsistencyAssessment{{
			Satisfied: true,
			Evidence:  "旧账本评估",
		}},
		MainlineAssessment: MainlineAssessment{
			CurrentEvent: ContractRequirementAssessment{
				Satisfied: true,
				Evidence:  "旧主线评估",
			},
		},
		IsApproved: true,
	}
	originalAssessment := state.ContractAssessment
	originalContinuity := state.ContinuityAssessment
	originalCanon := append([]CanonConsistencyAssessment(nil), state.CanonAssessment...)
	originalMainline := state.MainlineAssessment

	got, err := writer.Run(context.Background(), state)
	if !errors.Is(err, streamErr) {
		t.Fatalf("Run() error = %v, want wrapped %v", err, streamErr)
	}
	if !strings.Contains(err.Error(), "writer agent stream failed") {
		t.Fatalf("Run() error = %q, want stream failure context", err)
	}
	if got.Draft != "旧草稿" {
		t.Fatalf("Draft = %q, want original draft", got.Draft)
	}
	if got.Critique != "修改意见" {
		t.Fatalf("Critique = %q, want original critique", got.Critique)
	}
	if got.ContractAssessment.Goal != originalAssessment.Goal ||
		got.ContinuityAssessment.ChapterTail != originalContinuity.ChapterTail ||
		len(got.CanonAssessment) != len(originalCanon) ||
		got.CanonAssessment[0] != originalCanon[0] ||
		got.MainlineAssessment != originalMainline ||
		!got.IsApproved {
		t.Fatalf("review state changed on stream failure: contract = %#v, continuity = %#v, canon = %#v, approved = %v", got.ContractAssessment, got.ContinuityAssessment, got.CanonAssessment, got.IsApproved)
	}
}

func TestWriterRunKeepsTruncatedDraftWithoutFailing(t *testing.T) {
	llm := &writerTestLLM{
		chunks:    []string{"写到一半"},
		streamErr: ErrModelOutputTruncated,
	}
	writer := NewWriterAgent(llm)
	state := &GenerationState{
		SceneCard: "场景",
		Context:   "背景",
		Draft:     "旧草稿",
		Critique:  "修改意见",
	}

	got, err := writer.Run(context.Background(), state)
	if err != nil {
		t.Fatalf("Run() error = %v, want nil for truncation", err)
	}
	if got.Draft != "写到一半" {
		t.Fatalf("Draft = %q, want partial truncated draft", got.Draft)
	}
	if !got.OutputTruncated {
		t.Fatal("OutputTruncated = false, want true")
	}
	if got.Critique != "" {
		t.Fatalf("Critique = %q, want cleared after writer ran", got.Critique)
	}
}

func TestWriterRunReturnsCanceledContextWithoutReplacingDraft(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	writer := NewWriterAgent(&writerTestLLM{chunks: []string{"不会生成"}})
	state := &GenerationState{
		SceneCard: "场景",
		Context:   "背景",
		Draft:     "旧草稿",
	}

	got, err := writer.Run(ctx, state)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Run() error = %v, want context canceled", err)
	}
	if !strings.Contains(err.Error(), "writer agent stream canceled") {
		t.Fatalf("Run() error = %q, want cancellation context", err)
	}
	if got.Draft != "旧草稿" {
		t.Fatalf("Draft = %q, want original draft", got.Draft)
	}
}

func TestWriterRunChecksContextAfterSuccessfulStream(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	writer := NewWriterAgent(&writerTestLLM{
		chunks:      []string{"未提交正文"},
		afterStream: cancel,
	})
	state := &GenerationState{
		SceneCard: "场景",
		Context:   "背景",
		Draft:     "旧草稿",
		Critique:  "修改意见",
	}

	got, err := writer.Run(ctx, state)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Run() error = %v, want context canceled", err)
	}
	if got.Draft != "旧草稿" {
		t.Fatalf("Draft = %q, want original draft", got.Draft)
	}
	if got.Critique != "修改意见" {
		t.Fatalf("Critique = %q, want original critique", got.Critique)
	}
}

func TestGenerationOutlinePromptTrimsToCurrentAndAdjacentPhases(t *testing.T) {
	outline := `阶段1｜开局
参考章节：1-3
阶段目标：目标一
事件链：
1. 事件一
2. 事件二
因果牵引：牵引一
阶段终点：终点一

阶段2｜调查
参考章节：4-6
阶段目标：目标二
事件链：
1. 事件三
2. 事件四
因果牵引：牵引二
阶段终点：终点二

阶段3｜反转
参考章节：7-9
阶段目标：目标三
事件链：
1. 事件五
2. 事件六
因果牵引：牵引三
阶段终点：终点三

阶段4｜收束
参考章节：10-12
阶段目标：目标四
事件链：
1. 事件七
2. 事件八
因果牵引：牵引四
阶段终点：终点四`

	// 第 5 章属于阶段 2：只保留阶段 1-3，阶段 4 被省略。
	got := generationOutlinePrompt(outline, 5)
	for _, want := range []string{"阶段1｜开局", "阶段2｜调查", "阶段3｜反转", "事件四", "当前阶段及相邻阶段"} {
		if !strings.Contains(got, want) {
			t.Fatalf("trimmed outline missing %q: %s", want, got)
		}
	}
	if strings.Contains(got, "阶段4｜收束") {
		t.Fatalf("trimmed outline kept far phase: %s", got)
	}

	// 非阶段式大纲保持原样。
	plain := "第1章：主角出发\n第2章：主角抵达"
	if got := generationOutlinePrompt(plain, 1); got != plain {
		t.Fatalf("plain outline = %q, want unchanged", got)
	}

	// 找不到当前章所属阶段时保留全文。
	if got := generationOutlinePrompt(outline, 99); got != outline {
		t.Fatalf("outline without matching phase = %q, want full outline", got)
	}
}

func TestGenerationContextPromptUsesTrimmedOutline(t *testing.T) {
	outline := `阶段1｜开局
参考章节：1-3
阶段目标：目标一
事件链：
1. 事件一
2. 事件二
因果牵引：牵引一
阶段终点：终点一

阶段2｜调查
参考章节：4-6
阶段目标：目标二
事件链：
1. 事件三
2. 事件四
因果牵引：牵引二
阶段终点：终点二

阶段3｜反转
参考章节：7-9
阶段目标：目标三
事件链：
1. 事件五
2. 事件六
因果牵引：牵引三
阶段终点：终点三

阶段4｜收束
参考章节：10-12
阶段目标：目标四
事件链：
1. 事件七
2. 事件八
因果牵引：牵引四
阶段终点：终点四`

	prompt := generationContextPrompt(&GenerationState{
		ChapterIndex: 5,
		FullOutline:  outline,
	})
	if strings.Contains(prompt, "阶段4｜收束") {
		t.Fatalf("writer prompt kept far phase: %s", prompt)
	}
	if !strings.Contains(prompt, "阶段2｜调查") {
		t.Fatalf("writer prompt missing current phase: %s", prompt)
	}
}

func TestWriterRunInjectsFailedReviewItemsOnRewrite(t *testing.T) {
	llm := &writerTestLLM{chunks: []string{"新正文"}}
	state := &GenerationState{
		SceneCard: "场景",
		Context:   "背景",
		Draft:     "旧正文",
		Critique:  "补齐血书情节",
		ChapterContract: ChapterContract{
			Goal:          "确认密门线索",
			MustHappen:    []string{"找到密门", "拿到血书"},
			MustNotHappen: []string{"揭晓反派"},
			EndState:      "决定进入密门",
		},
		ContractAssessment: ChapterContractAssessment{
			Goal:          ContractRequirementAssessment{Satisfied: true, Evidence: "旧正文"},
			MustHappen:    []ContractRequirementAssessment{{Satisfied: true}, {Satisfied: false, Evidence: "正文没有找到血书"}},
			MustNotHappen: []ContractRequirementAssessment{{Satisfied: true}},
			EndState:      ContractRequirementAssessment{Satisfied: true},
		},
		MainlineBeat: MainlineEventBeat{ChapterIndex: 4, CurrentEvent: "找到血书", NextEvent: "进入祭坛"},
		MainlineAssessment: MainlineAssessment{
			CurrentEvent: ContractRequirementAssessment{Satisfied: false, Evidence: "正文未找到血书"},
			NextEvent:    &ContractRequirementAssessment{Satisfied: true},
		},
		CanonConstraints: []CanonConstraint{{Kind: "character_static", Subject: "林云", Statement: "角色林云的静态档案：性别:男"}},
		CanonAssessment:  []CanonConsistencyAssessment{{ConstraintIndex: 1, Satisfied: false, Evidence: "林云自称女子"}},
	}

	if _, err := NewWriterAgent(llm).Run(context.Background(), state); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"【未通过的审查项】",
		"[必须发生] 拿到血书",
		"[主线事件] 找到血书",
		"[账本约束] 角色林云的静态档案：性别:男",
		"保留上一版草稿中已经满足要求",
		"完整本章正文",
	} {
		if !strings.Contains(llm.userPrompt, want) {
			t.Fatalf("writer prompt missing %q: %s", want, llm.userPrompt)
		}
	}
	// 已通过项不应出现在未通过清单里。
	if strings.Contains(llm.userPrompt, "[必须发生] 找到密门") || strings.Contains(llm.userPrompt, "[禁止发生") {
		t.Fatalf("passed items leaked into failed list: %s", llm.userPrompt)
	}
}

func TestWriterSystemPromptIncludesAntiAIClichéAndReferencePriorityRules(t *testing.T) {
	llm := &writerTestLLM{chunks: []string{"新正文"}}
	state := &GenerationState{SceneCard: "场景", Context: "背景"}
	if _, err := NewWriterAgent(llm).Run(context.Background(), state); err != nil {
		t.Fatal(err)
	}
	for _, rule := range []string{
		"不要把字段名、括号格式或整段资料原样写进正文",
		"以本章契约和主线事件节拍为准",
		"避免模板化 AI 腔",
		"不要用排比堆砌辞藻",
		"不要在章尾做总结、升华或点题",
	} {
		if !strings.Contains(llm.systemPrompt, rule) {
			t.Fatalf("writer system prompt missing %q: %s", rule, llm.systemPrompt)
		}
	}
}
