package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"
)

func main() {
	if err := run(os.Args[1:]); err != nil {
		if errors.Is(err, errUsage) {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(2)
		}
		fmt.Fprintf(os.Stderr, "eval-novel: %v\n", err)
		os.Exit(1)
	}
}

// run 解析参数并执行一次评测：生成 N 章 -> 抓正文 -> LLM 打分 -> 写 JSON 基线。
func run(args []string) error {
	opts, err := parseOptions(args)
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	ctx, cancel := context.WithTimeout(ctx, opts.timeout())
	defer cancel()

	client := newAPIClient(opts.baseURL)
	novelID, err := client.createNovel(ctx, opts)
	if err != nil {
		return fmt.Errorf("create novel: %w", err)
	}
	defer func() {
		if opts.keepNovel {
			fmt.Printf("kept novel id=%s\n", novelID)
			return
		}
		cleanupCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if delErr := client.deleteNovel(cleanupCtx, novelID); delErr != nil {
			fmt.Fprintf(os.Stderr, "warning: cleanup novel %s failed: %v\n", novelID, delErr)
		}
	}()

	if err := client.setNovelIdea(ctx, novelID, opts.idea, opts.outline, opts.stylePrompt); err != nil {
		return fmt.Errorf("set novel idea: %w", err)
	}
	if strings.TrimSpace(opts.outline) == "" {
		fmt.Fprintln(os.Stderr, "[eval] generating and saving full outline...")
		outline, err := client.generateAndSaveOutline(ctx, novelID, opts.idea)
		if err != nil {
			return fmt.Errorf("generate outline: %w", err)
		}
		fmt.Fprintf(os.Stderr, "[eval] outline saved (%d chars)\n", len([]rune(outline)))
	}

	chapters, err := generateChapters(ctx, client, novelID, opts, os.Stderr)
	if err != nil {
		return err
	}
	if len(chapters) == 0 {
		return errors.New("no chapters were generated")
	}

	judge := newLLMJudge(opts)
	scores, err := judge.score(ctx, opts.idea, chapters)
	if err != nil {
		return fmt.Errorf("judge chapters: %w", err)
	}

	report := evalReport{
		GeneratedAt:  time.Now().UTC().Format(time.RFC3339),
		Label:        opts.label,
		Idea:         opts.idea,
		Chapters:     len(chapters),
		ChapterStats: summarizeChapters(chapters),
		Scores:       scores,
		TotalScore:   scores.Total(),
	}
	if strings.TrimSpace(opts.baseline) != "" {
		baseline, err := loadReport(opts.baseline)
		if err != nil {
			return fmt.Errorf("load baseline: %w", err)
		}
		fmt.Fprint(os.Stderr, compareReports(baseline, report))
	}
	return writeReport(opts.out, report)
}

// generateChapters 逐章生成并抓取正文。每章独立一次 SSE 请求，串行执行以保持记忆派生顺序。
func generateChapters(
	ctx context.Context,
	client *apiClient,
	novelID string,
	opts evalOptions,
	stderr *os.File,
) ([]string, error) {
	chapters := make([]string, 0, opts.chapters)
	for index := 1; index <= opts.chapters; index++ {
		fmt.Fprintf(stderr, "[eval] generating chapter %d/%d...\n", index, opts.chapters)
		terminal, err := client.generateChapter(ctx, novelID, index)
		if err != nil {
			return chapters, fmt.Errorf("generate chapter %d: %w", index, err)
		}
		if terminal.Status != "success" {
			return chapters, fmt.Errorf("generate chapter %d: status=%s message=%s", index, terminal.Status, terminal.Message)
		}
		if terminal.ReviewWarning != "" {
			fmt.Fprintf(stderr, "[eval] chapter %d warning: %s\n", index, terminal.ReviewWarning)
		}
		content, err := client.fetchChapterContent(ctx, novelID, index)
		if err != nil {
			return chapters, fmt.Errorf("fetch chapter %d: %w", index, err)
		}
		if strings.TrimSpace(content) == "" {
			return chapters, fmt.Errorf("chapter %d has empty content", index)
		}
		chapters = append(chapters, content)
		fmt.Fprintf(stderr, "[eval] chapter %d: %d chars\n", index, len([]rune(content)))
	}
	return chapters, nil
}

// summarizeChapters 计算每章字数，便于报告里核对长度是否落在目标区间。
func summarizeChapters(chapters []string) []int {
	counts := make([]int, len(chapters))
	for index, chapter := range chapters {
		counts[index] = len([]rune(strings.TrimSpace(chapter)))
	}
	return counts
}
