package main

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/ai-novel/studio/internal/infrastructure/config"
	"github.com/ai-novel/studio/internal/infrastructure/llm"
)

// evalScores 是评测的 4 个维度得分（各 0-10）。
type evalScores struct {
	Continuity           float64 `json:"continuity"`
	CharacterConsistency float64 `json:"character_consistency"`
	PlotProgression      float64 `json:"plot_progression"`
	Prose                float64 `json:"prose"`
	Summary              string  `json:"summary,omitempty"`
}

func (s evalScores) Total() float64 {
	return (s.Continuity + s.CharacterConsistency + s.PlotProgression + s.Prose) / 4
}

// evalReport 是一次评测的完整结果，可写入 JSON 文件作为基线。
type evalReport struct {
	GeneratedAt  string     `json:"generated_at"`
	Label        string     `json:"label,omitempty"`
	Idea         string     `json:"idea"`
	Chapters     int        `json:"chapters"`
	ChapterStats []int      `json:"chapter_word_counts"`
	Scores       evalScores `json:"scores"`
	TotalScore   float64    `json:"total_score"`
}

const judgeSystemPrompt = `你是一位严格的小说编辑。请阅读给定的多章小说正文，从以下 4 个维度各打 0-10 分（可为小数）：
- continuity（连贯性）：章节之间情节、时间线、人物位置与动作是否自然衔接，有无重演/回退/断层。
- character_consistency（人物一致性）：人物性格、能力、状态是否前后一致，有无 OOC 或凭空变化。
- plot_progression（剧情推进）：每章是否实际推进了情节，有无注水、原地打转或提前透支后续冲突。
- prose（文笔）：描写是否生动克制、对话是否有辨识度，有无套话堆砌、AI 腔、总结升华式结尾。
请只返回合法 JSON，不要 Markdown 或解释：
{"continuity":8.0,"character_consistency":8.0,"plot_progression":8.0,"prose":7.5,"summary":"一句话总评"}`

type llmJudge struct {
	options evalOptions
}

func newLLMJudge(opts evalOptions) *llmJudge {
	return &llmJudge{options: opts}
}

// score 把各章正文拼成一次请求交给模型打分。
// 用 llm.OpenAIAdapter 复用项目已有的模型调用与错误处理；配置优先取命令行参数，否则读 configs。
func (j *llmJudge) score(ctx context.Context, idea string, chapters []string) (evalScores, error) {
	chatConfig, err := judgeChatConfig(j.options)
	if err != nil {
		return evalScores{}, err
	}
	adapter, err := llm.NewOpenAIAdapter(ctx, chatConfig)
	if err != nil {
		return evalScores{}, fmt.Errorf("init judge adapter: %w", err)
	}
	var builder strings.Builder
	fmt.Fprintf(&builder, "【小说想法】\n%s\n\n", idea)
	for index, chapter := range chapters {
		fmt.Fprintf(&builder, "【第%d章正文】\n%s\n\n", index+1, strings.TrimSpace(chapter))
	}
	builder.WriteString("请按要求返回评分 JSON：")
	response, err := adapter.Generate(ctx, judgeSystemPrompt, builder.String())
	if err != nil {
		return evalScores{}, fmt.Errorf("judge request: %w", err)
	}
	return parseJudgeResponse(response)
}

func parseJudgeResponse(response string) (evalScores, error) {
	for _, candidate := range extractJSONObjectCandidates(response) {
		var raw map[string]json.RawMessage
		if err := json.Unmarshal([]byte(candidate), &raw); err != nil {
			continue
		}
		// 四个维度必须全部给出，缺字段不能默认成 0 分混过去。
		fields := []string{"continuity", "character_consistency", "plot_progression", "prose"}
		complete := true
		for _, field := range fields {
			if _, ok := raw[field]; !ok {
				complete = false
				break
			}
		}
		if !complete {
			continue
		}
		var scores evalScores
		if err := json.Unmarshal([]byte(candidate), &scores); err != nil {
			continue
		}
		if !validScore(scores.Continuity) || !validScore(scores.CharacterConsistency) ||
			!validScore(scores.PlotProgression) || !validScore(scores.Prose) {
			continue
		}
		return scores, nil
	}
	return evalScores{}, fmt.Errorf("judge response has no valid score JSON")
}

func validScore(value float64) bool {
	return value >= 0 && value <= 10
}

// extractJSONObjectCandidates 从模型回复里提取候选 JSON 对象（整体、以及最外层花括号片段）。
func extractJSONObjectCandidates(response string) []string {
	trimmed := strings.TrimSpace(response)
	candidates := make([]string, 0, 2)
	add := func(value string) {
		value = strings.TrimSpace(value)
		if value == "" {
			return
		}
		candidates = append(candidates, value)
	}
	add(trimmed)
	if start := strings.Index(trimmed, "{"); start >= 0 {
		if end := strings.LastIndex(trimmed, "}"); end > start {
			add(trimmed[start : end+1])
		}
	}
	return candidates
}

// judgeChatConfig 解析评测模型配置：命令行参数优先，缺省回落到 configs/config.yaml 的 llm.chat。
func judgeChatConfig(opts evalOptions) (llm.ChatConfig, error) {
	apiKey := strings.TrimSpace(opts.judgeAPIKey)
	baseURL := strings.TrimSpace(opts.judgeBaseURL)
	model := strings.TrimSpace(opts.judgeModel)
	timeout := opts.judgeTimeout
	if apiKey == "" || baseURL == "" || model == "" {
		cfg, err := config.LoadConfig("configs")
		if err != nil {
			return llm.ChatConfig{}, fmt.Errorf("load configs (or pass -judge-* flags): %w", err)
		}
		if apiKey == "" {
			apiKey = cfg.LLM.Chat.APIKey
		}
		if baseURL == "" {
			baseURL = cfg.LLM.Chat.BaseURL
		}
		if model == "" {
			model = cfg.LLM.Chat.Model
		}
		if timeout <= 0 {
			timeout = cfg.LLM.Chat.Timeout
		}
	}
	if apiKey == "" || baseURL == "" || model == "" {
		return llm.ChatConfig{}, fmt.Errorf("judge config incomplete: need api key, base url and model")
	}
	if timeout <= 0 {
		timeout = 5 * time.Minute
	}
	return llm.ChatConfig{
		APIKey:          apiKey,
		BaseURL:         baseURL,
		Model:           model,
		MaxTokens:       2048,
		Timeout:         timeout,
		ReasoningEffort: "low",
	}, nil
}
