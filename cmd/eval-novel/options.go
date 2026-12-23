package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"strings"
	"time"
)

// errUsage 表示命令行参数错误（退出码 2，区别于运行失败）。
var errUsage = errors.New("usage error")

type evalOptions struct {
	baseURL         string
	title           string
	idea            string
	outline         string
	stylePrompt     string
	chapters        int
	label           string
	out             string
	baseline        string
	keepNovel       bool
	generateTimeout time.Duration
	judgeModel      string
	judgeAPIKey     string
	judgeBaseURL    string
	judgeTimeout    time.Duration
}

func (o evalOptions) timeout() time.Duration {
	if o.generateTimeout <= 0 {
		return 3 * time.Hour
	}
	// 每章生成 + 打分都算在内，整体预算按章节数放大，再加 30 分钟余量。
	return time.Duration(o.chapters+1)*o.generateTimeout + 30*time.Minute
}

const defaultEvalIdea = "一个被逐出师门的少年剑修，在边城靠替人押镖维生，一次押镖途中发现镖箱里装的是当年陷害他的宗门信物。"

func parseOptions(args []string) (evalOptions, error) {
	flags := flag.NewFlagSet("eval-novel", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	opts := evalOptions{}
	flags.StringVar(&opts.baseURL, "base-url", "http://127.0.0.1:8081", "backend base URL")
	flags.StringVar(&opts.title, "title", "eval-novel", "temporary novel title")
	flags.StringVar(&opts.idea, "idea", defaultEvalIdea, "novel idea (one-sentence premise)")
	flags.StringVar(&opts.outline, "outline", "", "optional full outline text")
	flags.StringVar(&opts.stylePrompt, "style", "", "optional style prompt")
	flags.IntVar(&opts.chapters, "chapters", 3, "number of chapters to generate")
	flags.StringVar(&opts.label, "label", "", "label for this run (e.g. prompt-v2)")
	flags.StringVar(&opts.out, "out", "", "output report path (default: stdout)")
	flags.StringVar(&opts.baseline, "baseline", "", "previous report JSON to compare against")
	flags.BoolVar(&opts.keepNovel, "keep-novel", false, "do not delete the temporary novel after the run")
	flags.DurationVar(&opts.generateTimeout, "generate-timeout", 10*time.Minute, "per-chapter generation timeout")
	flags.StringVar(&opts.judgeModel, "judge-model", "", "judge model (default: llm.chat.model from configs)")
	flags.StringVar(&opts.judgeAPIKey, "judge-api-key", "", "judge API key (default: llm.chat.api_key from configs)")
	flags.StringVar(&opts.judgeBaseURL, "judge-base-url", "", "judge base URL (default: llm.chat.base_url from configs)")
	flags.DurationVar(&opts.judgeTimeout, "judge-timeout", 5*time.Minute, "judge request timeout")
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return opts, fmt.Errorf("%w: %s", errUsage, usageText())
		}
		return opts, fmt.Errorf("%w: %v\n%s", errUsage, err, usageText())
	}
	if flags.NArg() > 0 {
		return opts, fmt.Errorf("%w: unexpected arguments: %s\n%s", errUsage, strings.Join(flags.Args(), " "), usageText())
	}
	if opts.chapters < 1 || opts.chapters > 20 {
		return opts, fmt.Errorf("%w: chapters must be between 1 and 20", errUsage)
	}
	if strings.TrimSpace(opts.baseURL) == "" {
		return opts, fmt.Errorf("%w: base-url is required", errUsage)
	}
	if strings.TrimSpace(opts.idea) == "" {
		return opts, fmt.Errorf("%w: idea is required", errUsage)
	}
	opts.baseURL = strings.TrimRight(strings.TrimSpace(opts.baseURL), "/")
	return opts, nil
}

func usageText() string {
	return `usage: go run ./cmd/eval-novel [flags]

Generates N chapters through the local backend API, then asks an LLM judge to
score the result on continuity, character consistency, plot progression and prose.
Prints (or writes) a JSON report that can be diffed against a previous baseline.

flags:
  -base-url string        backend base URL (default http://127.0.0.1:8081)
  -idea string            novel idea / premise
  -chapters int           number of chapters to generate (default 3)
  -label string           label for this run
  -out string             output report path (default stdout)
  -baseline string        previous report JSON to compare against
  -keep-novel             keep the temporary novel after the run
  -generate-timeout dur   per-chapter generation timeout (default 10m)
  -judge-model string     judge model (default llm.chat.model from configs)
  -judge-api-key string   judge API key (default llm.chat.api_key from configs)
  -judge-base-url string  judge base URL (default llm.chat.base_url from configs)
  -judge-timeout dur      judge request timeout (default 5m)`
}
