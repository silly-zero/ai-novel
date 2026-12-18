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
		userPrompt += fmt.Sprintf("\n\n【前一版草稿】\n%s\n\n【审查员的修改意见】\n%s\n\n请根据以上意见，重新撰写本章正文：", state.Draft, state.Critique)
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
