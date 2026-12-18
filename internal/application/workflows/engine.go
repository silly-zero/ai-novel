package workflows

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/ai-novel/studio/internal/domain/agents"
	"github.com/ai-novel/studio/internal/domain/events"
	"github.com/cloudwego/eino/compose"
)

type WorkflowStage string

const (
	WorkflowStageArchitect WorkflowStage = "architect"
	WorkflowStagePlot      WorkflowStage = "plot"
	WorkflowStageDirector  WorkflowStage = "director"
	WorkflowStageLibrarian WorkflowStage = "librarian"
	WorkflowStageWriter    WorkflowStage = "writer"
	WorkflowStageReviewer  WorkflowStage = "reviewer"
)

var ErrReviewRetryLimit = errors.New("review retry limit reached")

// maxTruncationContinuations 限制单章/单段因长度上限触发的续写次数，避免无限续写。
const maxTruncationContinuations = 2

// batchContentValidationError 携带连续批次草稿的具体校验问题码，
// 供诊断日志直接输出 issue_code，而不是笼统的 generation_failed。
type batchContentValidationError struct {
	code string
}

func (e *batchContentValidationError) Error() string {
	return "continuous segment content failed validation"
}

func (e *batchContentValidationError) SafeDiagnosticCode() string {
	return e.code
}

// batchRetryableContentIssues 返回不可重试的安全问题码；
// 仅剩 content_too_short 时视为模型截断，可自动补写一次。
func batchRetryableContentIssues(issues []agents.GeneratedContentIssue) (blockingCode string, retryable bool) {
	retryable = len(issues) > 0
	for _, issue := range issues {
		if issue.Code != "content_too_short" {
			return issue.Code, false
		}
	}
	return "", retryable
}

type reviewRetryLimitError struct {
	reviewArea string
}

func (e *reviewRetryLimitError) Error() string {
	return "review retry limit reached"
}

func (e *reviewRetryLimitError) Is(target error) bool {
	return target == ErrReviewRetryLimit
}

func (e *reviewRetryLimitError) SafeReviewArea() string {
	return e.reviewArea
}

type WorkflowStageError struct {
	Stage WorkflowStage
	cause error
}

func NewWorkflowStageError(stage WorkflowStage, cause error) *WorkflowStageError {
	return &WorkflowStageError{Stage: stage, cause: cause}
}

func (e *WorkflowStageError) Error() string {
	return "workflow stage failed"
}

func (e *WorkflowStageError) Unwrap() error {
	return e.cause
}

func runWorkflowStage(
	ctx context.Context,
	state *agents.GenerationState,
	stage WorkflowStage,
	run func(context.Context, *agents.GenerationState) (*agents.GenerationState, error),
) (*agents.GenerationState, error) {
	// 仅在本章生成主循环（writer/reviewer）阶段上报进度；上下文准备阶段在主循环启动前同步执行，
	// 此时投递流事件会因无人消费而阻塞。
	if stage == WorkflowStageWriter || stage == WorkflowStageReviewer {
		if state.StreamSink != nil {
			if err := state.StreamSink(ctx, agents.GenerationStreamEvent{
				Type:  agents.GenerationStreamEventStage,
				Stage: string(stage),
			}); err != nil {
				return state, NewWorkflowStageError(stage, err)
			}
		}
	}
	result, err := run(ctx, state)
	if err != nil {
		return result, NewWorkflowStageError(stage, err)
	}
	return result, nil
}

// WorkflowEngine 是基于 eino 框架的状态机引擎，用于控制 Agent 之间的流转
type derivedProcessor interface {
	RunCurrent(context.Context, events.ChapterGeneratedEvent) error
}

type WorkflowEngine struct {
	graph        compose.Runnable[*agents.GenerationState, *agents.GenerationState]
	contextGraph compose.Runnable[*agents.GenerationState, *agents.GenerationState]
	architect    *agents.ArchitectAgent
	eventBus     events.Bus
	derived      derivedProcessor
	continuity   *agents.ContinuityExtractor
	writer       *agents.WriterAgent
}

// NewWorkflowEngine 初始化一个新引擎，编排多个 Agent
func NewWorkflowEngine(
	architect *agents.ArchitectAgent,
	plot *agents.PlotAgent,
	director *agents.DirectorAgent,
	librarian *agents.LibrarianAgent,
	writer *agents.WriterAgent,
	reviewer *agents.ReviewerAgent,
	eventBus events.Bus,
	continuity ...*agents.ContinuityExtractor,
) (*WorkflowEngine, error) {

	// 1. 初始化 Eino Graph，输入和输出都是 GenerationState 的指针
	g := compose.NewGraph[*agents.GenerationState, *agents.GenerationState]()

	// 2. 将 Agent 注册为 Graph 中的 Lambda Node
	_ = g.AddLambdaNode("architect", compose.InvokableLambda(func(ctx context.Context, s *agents.GenerationState) (*agents.GenerationState, error) {
		return runWorkflowStage(ctx, s, WorkflowStageArchitect, architect.Run)
	}))
	_ = g.AddLambdaNode("plot", compose.InvokableLambda(func(ctx context.Context, s *agents.GenerationState) (*agents.GenerationState, error) {
		return runWorkflowStage(ctx, s, WorkflowStagePlot, plot.Run)
	}))
	_ = g.AddLambdaNode("director", compose.InvokableLambda(func(ctx context.Context, s *agents.GenerationState) (*agents.GenerationState, error) {
		return runWorkflowStage(ctx, s, WorkflowStageDirector, director.Run)
	}))
	_ = g.AddLambdaNode("librarian", compose.InvokableLambda(func(ctx context.Context, s *agents.GenerationState) (*agents.GenerationState, error) {
		if s.ContextPrepared {
			return s, nil
		}
		prepared, err := runWorkflowStage(
			ctx,
			s,
			WorkflowStageLibrarian,
			librarian.Run,
		)
		if err != nil {
			return prepared, err
		}
		prepared.ContextPrepared = true
		return prepared, nil
	}))
	_ = g.AddLambdaNode("writer", compose.InvokableLambda(func(ctx context.Context, s *agents.GenerationState) (*agents.GenerationState, error) {
		return runWorkflowStage(ctx, s, WorkflowStageWriter, writer.Run)
	}))
	_ = g.AddLambdaNode("reviewer", compose.InvokableLambda(func(ctx context.Context, s *agents.GenerationState) (*agents.GenerationState, error) {
		return runWorkflowStage(ctx, s, WorkflowStageReviewer, reviewer.Run)
	}))

	// 3. 定义图的边 (Edges) - 正常顺序流转
	_ = g.AddEdge(compose.START, "architect")
	_ = g.AddEdge("architect", "plot")
	_ = g.AddEdge("plot", "director")
	_ = g.AddEdge("director", "librarian")
	_ = g.AddEdge("librarian", "writer")

	// writer 之后先处理“输出被截断”：保留已写好的正文，从截断处续写，
	// 而不是整章重写，避免浪费已生成内容并再次触发同样的长度上限。
	_ = g.AddBranch("writer", compose.NewGraphBranch(func(ctx context.Context, state *agents.GenerationState) (string, error) {
		if !state.OutputTruncated || state.Continuations >= maxTruncationContinuations {
			return "reviewer", nil
		}
		state.Continuations++
		state.Continuation = true
		if state.StreamSink != nil {
			// 续写不发送 retry 事件：retry 会让前端清空已流出的正文，
			// 而续写模式正是要保留已写内容、只在后面追加。
			if err := state.StreamSink(ctx, agents.GenerationStreamEvent{
				Type:  agents.GenerationStreamEventStage,
				Stage: agents.GenerationStageContinuation,
			}); err != nil {
				return "", fmt.Errorf("deliver truncation continuation: %w", err)
			}
		}
		return "writer", nil
	}, map[string]bool{
		"writer":   true,
		"reviewer": true,
	}))

	// 4. 定义条件分支 (Branch) - Actor-Critic 审查闭环
	// Reviewer 节点执行完毕后，进入此分支判断
	_ = g.AddBranch("reviewer", compose.NewGraphBranch(func(ctx context.Context, state *agents.GenerationState) (string, error) {
		// 如果通过审查，或者重试次数已经达到上限 (3次)，则结束
		if state.IsApproved || state.RetryCount >= 3 {
			return compose.END, nil
		}

		// 没通过审查，增加重试次数，打回给 writer 重新写
		state.RetryCount++
		if state.StreamSink != nil {
			if err := state.StreamSink(ctx, agents.GenerationStreamEvent{
				Type:       agents.GenerationStreamEventRetry,
				RetryCount: state.RetryCount,
				Critique:   state.Critique,
			}); err != nil {
				return "", fmt.Errorf("deliver chapter retry: %w", err)
			}
		}
		return "writer", nil
	}, map[string]bool{
		compose.END: true,
		"writer":    true,
	}))

	// 5. 编译 Graph
	runnable, err := g.Compile(context.Background())
	if err != nil {
		return nil, fmt.Errorf("failed to compile eino graph: %w", err)
	}

	// 构建仅用于生成上下文的精简图：architect -> plot -> director -> librarian
	gCtx := compose.NewGraph[*agents.GenerationState, *agents.GenerationState]()
	_ = gCtx.AddLambdaNode("architect", compose.InvokableLambda(func(ctx context.Context, s *agents.GenerationState) (*agents.GenerationState, error) {
		return runWorkflowStage(ctx, s, WorkflowStageArchitect, architect.Run)
	}))
	_ = gCtx.AddLambdaNode("plot", compose.InvokableLambda(func(ctx context.Context, s *agents.GenerationState) (*agents.GenerationState, error) {
		return runWorkflowStage(ctx, s, WorkflowStagePlot, plot.Run)
	}))
	_ = gCtx.AddLambdaNode("director", compose.InvokableLambda(func(ctx context.Context, s *agents.GenerationState) (*agents.GenerationState, error) {
		return runWorkflowStage(ctx, s, WorkflowStageDirector, director.Run)
	}))
	_ = gCtx.AddLambdaNode("librarian", compose.InvokableLambda(func(ctx context.Context, s *agents.GenerationState) (*agents.GenerationState, error) {
		prepared, err := runWorkflowStage(
			ctx,
			s,
			WorkflowStageLibrarian,
			librarian.Run,
		)
		if err != nil {
			return prepared, err
		}
		prepared.ContextPrepared = true
		return prepared, nil
	}))
	_ = gCtx.AddEdge(compose.START, "architect")
	_ = gCtx.AddEdge("architect", "plot")
	_ = gCtx.AddEdge("plot", "director")
	_ = gCtx.AddEdge("director", "librarian")
	_ = gCtx.AddEdge("librarian", compose.END)
	ctxRunnable, err := gCtx.Compile(context.Background())
	if err != nil {
		return nil, fmt.Errorf("failed to compile context graph: %w", err)
	}

	continuityExtractor := (*agents.ContinuityExtractor)(nil)
	if len(continuity) > 0 {
		continuityExtractor = continuity[0]
	}
	return &WorkflowEngine{
		graph:        runnable,
		contextGraph: ctxRunnable,
		architect:    architect,
		eventBus:     eventBus,
		continuity:   continuityExtractor,
		writer:       writer,
	}, nil
}

func hasBlockingGeneratedContentIssuesForState(state *agents.GenerationState) bool {
	for _, issue := range agents.ValidateGeneratedContentForState(state) {
		if issue.Code != "content_too_long" {
			return true
		}
	}
	return false
}

func (e *WorkflowEngine) RunChapterGeneration(ctx context.Context, state *agents.GenerationState) (*agents.GenerationState, error) {
	// 调用 Eino 编译好的 Runnable
	finalState, err := e.graph.Invoke(ctx, state)
	if err != nil {
		return nil, fmt.Errorf("workflow execution failed: %w", err)
	}

	if !finalState.IsApproved {
		if finalState.RetryCount >= 3 && strings.TrimSpace(finalState.Draft) != "" &&
			!hasBlockingGeneratedContentIssuesForState(finalState) {
			finalState.SaveEligible = true
		}
		return finalState, NewWorkflowStageError(
			WorkflowStageReviewer,
			&reviewRetryLimitError{reviewArea: finalState.ReviewFailureArea},
		)
	}

	return finalState, nil
}

func (e *WorkflowEngine) RunContinuousSegment(ctx context.Context, state *agents.GenerationState) (*agents.GenerationState, error) {
	if state == nil {
		return nil, errors.New("continuous segment state is nil")
	}
	if e.writer == nil {
		return nil, errors.New("continuous segment writer is not initialized")
	}
	writerState, runErr := runWorkflowStage(ctx, state, WorkflowStageWriter, e.writer.Run)
	if runErr != nil {
		return nil, fmt.Errorf("continuous segment generation failed: %w", runErr)
	}
	if writerState == nil || strings.TrimSpace(writerState.Draft) == "" {
		return writerState, errors.New("continuous segment draft is empty")
	}
	truncated := writerState.OutputTruncated
	// 被长度上限截断：保留已写正文，从截断处续写（而不是重写整段）。
	// 续写后的内容会超长，持久化阶段会按自然边界自动拆成多章。
	for truncated && writerState.Continuations < maxTruncationContinuations {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return writerState, ctxErr
		}
		writerState.Continuations++
		writerState.Continuation = true
		if writerState.StreamSink != nil {
			if err := writerState.StreamSink(ctx, agents.GenerationStreamEvent{
				Type:  agents.GenerationStreamEventStage,
				Stage: agents.GenerationStageContinuation,
			}); err != nil {
				return writerState, err
			}
		}
		continued, continueErr := runWorkflowStage(ctx, writerState, WorkflowStageWriter, e.writer.Run)
		if continueErr != nil {
			return nil, fmt.Errorf("continuous segment generation failed: %w", continueErr)
		}
		if continued == nil || strings.TrimSpace(continued.Draft) == "" {
			break
		}
		writerState = continued
		truncated = writerState.OutputTruncated
	}

	issues := agents.ValidateGeneratedContentForBatch(writerState.Draft)
	if len(issues) == 0 {
		// 没有阻断问题：即使续写次数用尽仍被截断，也保留已写内容（超长会在持久化阶段自动拆章）。
		return writerState, nil
	}
	code, retryable := batchRetryableContentIssues(issues)
	if !retryable {
		// 安全问题（标签泄漏、重复段落等）不重试，直接失败。
		return writerState, &batchContentValidationError{code: code}
	}
	blockingCode := code
	if ctxErr := ctx.Err(); ctxErr != nil {
		return writerState, ctxErr
	}

	// 仅字数不足（非截断）时自动重写一次：避免整批因一段过短而作废。
	if writerState.StreamSink != nil {
		if err := writerState.StreamSink(ctx, agents.GenerationStreamEvent{
			Type:       agents.GenerationStreamEventRetry,
			RetryCount: 1,
			Critique:   "上一版草稿疑似被截断，正在重写完整段落",
		}); err != nil {
			return writerState, err
		}
	}
	retryState := *writerState
	retryState.OutputTruncated = false
	retryState.Continuation = false
	retryState.Critique = fmt.Sprintf(
		"上一版草稿只有约 %d 字，疑似在生成中途被截断。请重新撰写完整本章正文：保持已写情节走向，确保场景完整、推进充分，并写到自然段落结尾。",
		len([]rune(strings.TrimSpace(writerState.Draft))),
	)
	retriedState, retryErr := runWorkflowStage(ctx, &retryState, WorkflowStageWriter, e.writer.Run)
	if retryErr != nil {
		return nil, fmt.Errorf("continuous segment generation failed: %w", retryErr)
	}
	if retriedState != nil && strings.TrimSpace(retriedState.Draft) != "" {
		retriedIssues := agents.ValidateGeneratedContentForBatch(retriedState.Draft)
		if len(retriedIssues) == 0 {
			// 重写后内容通过校验；即使仍被截断（结尾略欠完整），也优先保住整批。
			return retriedState, nil
		}
		if code, retryable := batchRetryableContentIssues(retriedIssues); retryable {
			if code != "" {
				blockingCode = code
			}
		} else {
			blockingCode = retriedIssues[0].Code
		}
		writerState = retriedState
	}
	if blockingCode == "" {
		blockingCode = "content_too_short"
	}
	return writerState, &batchContentValidationError{code: blockingCode}
}

// RunRevision 流式执行章节局部改写/续写（不经过 Reviewer 闭环，直接透传 token）。
func (e *WorkflowEngine) RunRevision(ctx context.Context, req agents.RevisionRequest, onChunk func(string) error) error {
	if e == nil || e.writer == nil {
		return errors.New("writer agent is not initialized")
	}
	return e.writer.RunRevision(ctx, req, onChunk)
}

func (e *WorkflowEngine) PrepareOutline(ctx context.Context, state *agents.GenerationState) (*agents.GenerationState, error) {
	if e.architect == nil {
		return nil, errors.New("architect agent is not initialized")
	}
	return runWorkflowStage(ctx, state, WorkflowStageArchitect, e.architect.Run)
}

func (e *WorkflowEngine) SetDerivedProcessor(processor derivedProcessor) {
	e.derived = processor
}

func (e *WorkflowEngine) PublishChapterGenerated(
	ctx context.Context,
	state *agents.GenerationState,
) error {
	if state == nil {
		return nil
	}
	event := events.ChapterGeneratedEvent{
		GenerationID: state.GenerationID,
		NovelID:      state.NovelID,
		ChapterID:    state.ChapterID,
		ChapterIndex: state.ChapterIndex,
		Content:      state.Draft,
		Timestamp:    time.Now(),
	}
	if e.derived != nil {
		return e.derived.RunCurrent(ctx, event)
	}
	if e.eventBus == nil {
		return nil
	}
	return e.eventBus.Publish(ctx, event)
}

func (e *WorkflowEngine) ExtractContinuity(ctx context.Context, state *agents.GenerationState) (*agents.GenerationState, error) {
	if e.continuity == nil {
		return nil, fmt.Errorf("continuity extractor is not initialized")
	}
	return e.continuity.Extract(ctx, state)
}

func (e *WorkflowEngine) PrepareContext(ctx context.Context, state *agents.GenerationState) (*agents.GenerationState, error) {
	if e.contextGraph == nil {
		return nil, fmt.Errorf("context graph is not initialized")
	}
	res, err := e.contextGraph.Invoke(ctx, state)
	if err != nil {
		return nil, fmt.Errorf("context preparation failed: %w", err)
	}
	return res, nil
}
