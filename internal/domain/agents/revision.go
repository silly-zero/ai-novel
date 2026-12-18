package agents

import (
	"context"
	"fmt"
	"strings"
)

// RevisionRequest 描述一次章节局部改写请求：选中片段改写，或光标处续写。
// 文本由调用方切分好（前文/选中片段/后文），避免前后端字符偏移口径不一致。
type RevisionRequest struct {
	ContextBefore string // 选区之前的正文（可能为空）
	Selection     string // 选中的正文；为空表示在光标处续写
	ContextAfter  string // 选区之后的正文（可能为空）
	Instruction   string // 用户指令，如“润色”“扩写”“更紧凑”
}

const (
	maxRevisionContextRunes   = 8000
	maxRevisionSelectionRunes = 20000
	maxRevisionInstruction    = 500
	revisionSystemPrompt      = `你是一位专业的小说修订助手。根据【前文】【选中片段】【后文】和【修改指令】，只输出用于替换选中片段的新文本。
要求：
- 只输出替换后的正文本身，不要解释、不要复述指令、不要输出标题或分隔标记。
- 保持人物、世界观与前文后文的衔接一致；不要改动选区之外的剧情。
- 如果【选中片段】为空，表示在光标处继续往下写：直接从光标位置续写新的正文，自然推进当前场景，不要重复前文。`
)

// ValidateRevisionRequest 校验并规整修订请求。
func ValidateRevisionRequest(req *RevisionRequest) error {
	req.ContextBefore = strings.TrimSpace(req.ContextBefore)
	req.Selection = strings.TrimSpace(req.Selection)
	req.ContextAfter = strings.TrimSpace(req.ContextAfter)
	req.Instruction = strings.TrimSpace(req.Instruction)
	if len([]rune(req.ContextBefore)) > maxRevisionContextRunes {
		return fmt.Errorf("context_before exceeds %d characters", maxRevisionContextRunes)
	}
	if len([]rune(req.ContextAfter)) > maxRevisionContextRunes {
		return fmt.Errorf("context_after exceeds %d characters", maxRevisionContextRunes)
	}
	if len([]rune(req.Selection)) > maxRevisionSelectionRunes {
		return fmt.Errorf("selection exceeds %d characters", maxRevisionSelectionRunes)
	}
	if len([]rune(req.Instruction)) > maxRevisionInstruction {
		return fmt.Errorf("instruction exceeds %d characters", maxRevisionInstruction)
	}
	if req.Selection == "" && req.Instruction == "" {
		return fmt.Errorf("continuation requires an instruction or selection")
	}
	return nil
}

// RunRevision 以流式方式生成替换文本；返回值写入 onChunk。
func (w *WriterAgent) RunRevision(ctx context.Context, req RevisionRequest, onChunk func(string) error) error {
	if w == nil || w.llm == nil {
		return fmt.Errorf("writer agent is not configured")
	}
	if onChunk == nil {
		return fmt.Errorf("revision callback is nil")
	}
	if err := ValidateRevisionRequest(&req); err != nil {
		return err
	}
	var builder strings.Builder
	builder.WriteString("【前文】\n")
	if req.ContextBefore == "" {
		builder.WriteString("（无，当前为章节开头）\n")
	} else {
		builder.WriteString(req.ContextBefore + "\n")
	}
	builder.WriteString("\n【选中片段】\n")
	if req.Selection == "" {
		builder.WriteString("（空，请在光标处续写）\n")
	} else {
		builder.WriteString(req.Selection + "\n")
	}
	builder.WriteString("\n【后文】\n")
	if req.ContextAfter == "" {
		builder.WriteString("（无，当前为章节结尾）\n")
	} else {
		builder.WriteString(req.ContextAfter + "\n")
	}
	instruction := req.Instruction
	if instruction == "" {
		instruction = "润色并保持原意"
	}
	builder.WriteString("\n【修改指令】\n" + instruction + "\n\n请输出替换文本：")

	err := w.llm.StreamGenerate(ctx, revisionSystemPrompt, builder.String(), func(content string) error {
		return onChunk(content)
	})
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return fmt.Errorf("revision stream canceled: %w", ctxErr)
		}
		return fmt.Errorf("revision stream failed: %w", err)
	}
	return nil
}
