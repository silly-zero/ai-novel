package agents

import (
	"context"
	"fmt"
	"strings"
)

// DirectorAgent 是主编/导演智能体，负责拆解大纲，生成场景卡
type DirectorAgent struct {
	llm LLMService
}

func NewDirectorAgent(llm LLMService) *DirectorAgent {
	return &DirectorAgent{llm: llm}
}

func (d *DirectorAgent) Role() AgentRole {
	return RoleDirector
}

func (d *DirectorAgent) Run(ctx context.Context, state *GenerationState) (*GenerationState, error) {
	if state.SceneCard != "" {
		return state, nil
	}

	systemPrompt := promptText(directorBasePrompt)
	if state.EventChapterCount > 0 {
		systemPrompt += fmt.Sprintf(promptText(directorEventBatchPrompt), state.EventChapterCount)
	}

	userPrompt := fmt.Sprintf("【本章大纲】\n%s\n\n%s\n\n%s\n", state.Outline, mainlineBeatPrompt(state.MainlineBeat), continuityPrompt(state.PreviousContinuity))
	if state.EditorNotes != "" {
		userPrompt += fmt.Sprintf("\n【作者指令（人工干预）】\n%s\n", state.EditorNotes)
	}
	if tail := strings.TrimSpace(state.PreviousChapterTail); tail != "" {
		userPrompt += fmt.Sprintf("\n【上一章结尾原文｜故事事实】\n%s\n", tail)
	}
	userPrompt += "\n请输出场景卡："

	sceneCard, err := d.llm.Generate(ctx, systemPrompt, userPrompt)
	if err != nil {
		return state, fmt.Errorf("director agent failed: %w", err)
	}

	state.SceneCard = sceneCard
	return state, nil
}
