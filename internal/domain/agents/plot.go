package agents

import (
	"context"
	"fmt"
	"strings"
)

// PlotAgent 是编剧智能体，负责从 Idea 生成详细大纲
type PlotAgent struct {
	llm LLMService
}

func NewPlotAgent(llm LLMService) *PlotAgent {
	return &PlotAgent{llm: llm}
}

func (p *PlotAgent) Role() AgentRole {
	return RolePlot
}

func (p *PlotAgent) Run(ctx context.Context, state *GenerationState) (*GenerationState, error) {
	// 1. 如果已经有大纲了，就不重复生成
	if state.Outline != "" {
		return state, nil
	}

	if state.FullOutline == "" && state.Idea == "" {
		return state, fmt.Errorf("plot agent requires full outline or idea but both are empty")
	}

	systemPrompt := promptText(plotBasePrompt)
	if state.EventChapterCount > 0 {
		systemPrompt += fmt.Sprintf(promptText(plotEventBatchPrompt), state.EventChapterCount)
	}

	idea := state.Idea
	if idea == "" {
		idea = "（未提供）"
	}
	fullOutline := state.FullOutline
	if fullOutline == "" {
		fullOutline = "（未提供）"
	}

	userPrompt := fmt.Sprintf("【小说想法】\n%s\n\n【全书大纲】\n%s\n\n【当前章节序号】\n第%d章\n\n%s\n\n%s",
		idea, fullOutline, state.ChapterIndex, mainlineBeatPrompt(state.MainlineBeat), continuityPrompt(state.PreviousContinuity))
	if tail := strings.TrimSpace(state.PreviousChapterTail); tail != "" {
		userPrompt += fmt.Sprintf("\n\n【上一章结尾原文｜故事事实】\n%s", tail)
	}
	userPrompt += "\n\n请输出本章剧情契约："

	contract, err := generateStructuredObjectResponse(
		ctx,
		p.llm,
		"plot",
		systemPrompt,
		userPrompt,
		decodeChapterContract,
		validateChapterContract,
	)
	if err != nil {
		return state, fmt.Errorf("plot agent failed to generate chapter contract: %w", err)
	}

	state.ChapterContract = contract
	state.Outline = formatChapterContract(contract)
	return state, nil
}
