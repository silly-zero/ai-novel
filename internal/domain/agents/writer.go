package agents

import (
	"context"
	"errors"
	"fmt"
	"strings"
)

// WriterAgent 是负责文本撰写的主笔智能体
type WriterAgent struct {
	llm LLMService
}

// NewWriterAgent 构造函数
func NewWriterAgent(llm LLMService) *WriterAgent {
	return &WriterAgent{llm: llm}
}

func (w *WriterAgent) Role() AgentRole {
	return RoleWriter
}

func (w *WriterAgent) Run(ctx context.Context, state *GenerationState) (*GenerationState, error) {
	// 1. 构建 System Prompt：赋予 Writer 角色设定和文风要求
	systemPrompt := promptText(writerBasePrompt)

	if state.EventChapterCount > 0 {
		segmentIndex := state.EventSegmentIndex
		if segmentIndex <= 0 {
			segmentIndex = 1
		}
		systemPrompt += "\n" + fmt.Sprintf(promptText(writerEventBatchPrompt), segmentIndex, state.EventChapterCount)
	}

	userPrompt := generationContextPrompt(state)
	// 连续批次不走 Reviewer，冻结账本约束（角色/关系/世界观一致性）必须在写入侧提示，
	// 否则检索到的约束没有任何环节会消费。
	if canon := canonConstraintsPrompt(state.CanonConstraints); canon != "" {
		userPrompt += "\n\n" + canon
	}
	if state.Continuation {
		// 续写模式：把已写好的正文作为开头，只要求接着往下写，不重复已有内容。
		userPrompt += fmt.Sprintf("\n\n【已写正文（续写起点）】\n%s\n\n请从上述正文的最后一个字之后直接继续往下写：不要重复、改写或重新概括已写内容，不要输出任何分隔标记，接着把当前场景推进到自然收束：", state.Draft)
	} else if state.Critique != "" {
		// 定向修补：上一版草稿已满足大部分契约与审查要求，整章重写会破坏已通过内容并浪费 token。
		// 要求保留已满足部分，只针对未通过项修改，同时仍输出完整正文以便直接替换。
		userPrompt += fmt.Sprintf("\n\n【前一版草稿】\n%s\n\n【审查员的修改意见】\n%s", state.Draft, state.Critique)
		if failed := failedReviewItemsPrompt(state); failed != "" {
			userPrompt += "\n\n【未通过的审查项】\n" + failed
		}
		userPrompt += "\n\n请按以下方式修改：保留上一版草稿中已经满足要求的情节、人物状态与行文，只针对上述未通过项做定向补写或调整，使本章达到全部要求；仍请输出修改后的完整本章正文（不要只输出改动片段），不要输出解释或标记："
	} else {
		userPrompt += "\n\n请开始撰写本章正文："
	}

	// 3. 调用大模型进行流式文本生成；续写模式下已写正文保留在 fullDraft 中，新 token 追加在后面。
	var fullDraft strings.Builder
	if state.Continuation {
		fullDraft.WriteString(state.Draft)
	}
	err := w.llm.StreamGenerate(ctx, systemPrompt, userPrompt, func(content string) error {
		fullDraft.WriteString(content)

		if state.StreamSink != nil {
			if err := state.StreamSink(ctx, GenerationStreamEvent{
				Type:  GenerationStreamEventToken,
				Token: content,
			}); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		// 截断不算致命错误：保留已流出的部分草稿并打标，交给上层决定续写还是保存；
		// 其它失败保持原草稿不变。
		if errors.Is(err, ErrModelOutputTruncated) {
			state.Draft = fullDraft.String()
			state.OutputTruncated = true
			state.Continuation = false
			state.Critique = ""
			return state, nil
		}
		if ctxErr := ctx.Err(); ctxErr != nil {
			return state, fmt.Errorf("writer agent stream canceled: %w", ctxErr)
		}
		return state, fmt.Errorf("writer agent stream failed: %w", err)
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		return state, fmt.Errorf("writer agent stream canceled: %w", ctxErr)
	}

	// 4. 更新状态机中的 Draft 字段
	state.Draft = fullDraft.String()
	state.OutputTruncated = false
	state.Continuation = false
	state.ContractAssessment = ChapterContractAssessment{}
	state.ContinuityAssessment = ContinuityAssessment{}
	state.CanonAssessment = nil
	state.MainlineAssessment = MainlineAssessment{}
	state.IsApproved = false

	// 清理上一轮的 Critique，表示 Writer 已经做出了修改响应
	state.Critique = ""

	return state, nil
}

// failedReviewItemsPrompt 把上一轮审查中未通过的契约/主线/账本/连续性项整理成定向修补清单。
// 已通过项不需要重写，避免整章重写破坏已满足内容；没有结构化评估信息时返回空串，由 Critique 兜底。
func failedReviewItemsPrompt(state *GenerationState) string {
	if state == nil {
		return ""
	}
	lines := make([]string, 0, 8)
	appendItem := func(kind, requirement, reason string) {
		requirement = strings.TrimSpace(requirement)
		if requirement == "" {
			return
		}
		line := fmt.Sprintf("- [%s] %s", kind, requirement)
		if reason = strings.TrimSpace(reason); reason != "" {
			line += "；审查说明：" + reason
		}
		lines = append(lines, line)
	}
	contract := state.ChapterContract
	assessment := state.ContractAssessment
	if !contract.IsEmpty() {
		if !assessment.Goal.Satisfied {
			appendItem("章节目标", contract.Goal, assessment.Goal.Evidence)
		}
		for index, item := range assessment.MustHappen {
			if index < len(contract.MustHappen) && !item.Satisfied {
				appendItem("必须发生", contract.MustHappen[index], item.Evidence)
			}
		}
		for index, item := range assessment.MustNotHappen {
			if index < len(contract.MustNotHappen) && !item.Satisfied {
				appendItem("禁止发生（正文出现了）", contract.MustNotHappen[index], item.Evidence)
			}
		}
		if !assessment.EndState.Satisfied {
			appendItem("章尾状态", contract.EndState, assessment.EndState.Evidence)
		}
	}
	if mainlineEventBeatIsValid(state.MainlineBeat) {
		if !state.MainlineAssessment.CurrentEvent.Satisfied {
			appendItem("主线事件", state.MainlineBeat.CurrentEvent, state.MainlineAssessment.CurrentEvent.Evidence)
		}
		if next := state.MainlineAssessment.NextEvent; next != nil && !next.Satisfied && strings.TrimSpace(state.MainlineBeat.NextEvent) != "" {
			appendItem("不得提前完成", state.MainlineBeat.NextEvent, next.Evidence)
		}
	}
	for _, item := range state.CanonAssessment {
		if item.Satisfied {
			continue
		}
		index := item.ConstraintIndex - 1
		if index < 0 || index >= len(state.CanonConstraints) {
			continue
		}
		appendItem("账本约束", state.CanonConstraints[index].Statement, item.Evidence)
	}
	if head := state.ContinuityAssessment.ChapterHead; head != nil && !head.Satisfied {
		appendItem("章首承接上一章", state.PreviousContinuity.NextAction, head.Evidence)
	}
	if tail := state.ContinuityAssessment.ChapterTail; !tail.Satisfied {
		appendItem("章尾因果连接", "章尾需保留与当前情节的自然因果连接", tail.Evidence)
	}
	return strings.Join(lines, "\n")
}
