package usecases

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/ai-novel/studio/internal/domain/agents"
	"github.com/ai-novel/studio/internal/domain/events"
	"github.com/ai-novel/studio/internal/domain/novel"
)

type DerivedHandler func(context.Context, events.ChapterGeneratedEvent) error

type DerivedOrchestratorConfig struct {
	HandlerTimeout    time.Duration
	SettlementTimeout time.Duration
}

type DerivedOrchestrator struct {
	repo              novel.DerivedTaskRepository
	handlers          map[string]DerivedHandler
	handlerTimeout    time.Duration
	settlementTimeout time.Duration
}

func NewDerivedOrchestrator(repo novel.DerivedTaskRepository, cfg DerivedOrchestratorConfig) *DerivedOrchestrator {
	if cfg.HandlerTimeout <= 0 {
		cfg.HandlerTimeout = time.Minute
	}
	if cfg.SettlementTimeout <= 0 {
		cfg.SettlementTimeout = 5 * time.Second
	}
	return &DerivedOrchestrator{
		repo:              repo,
		handlers:          make(map[string]DerivedHandler),
		handlerTimeout:    cfg.HandlerTimeout,
		settlementTimeout: cfg.SettlementTimeout,
	}
}

func (o *DerivedOrchestrator) Register(key string, handler DerivedHandler) error {
	if !containsDerivedHandler(key) || handler == nil {
		return fmt.Errorf("invalid derived handler %q", key)
	}
	if _, exists := o.handlers[key]; exists {
		return fmt.Errorf("derived handler %q already registered", key)
	}
	o.handlers[key] = handler
	return nil
}

func (o *DerivedOrchestrator) RunCurrent(ctx context.Context, event events.ChapterGeneratedEvent) error {
	return o.run(ctx, event)
}

func (o *DerivedOrchestrator) RetryCurrent(ctx context.Context, event events.ChapterGeneratedEvent) error {
	return o.run(ctx, event)
}

func (o *DerivedOrchestrator) run(ctx context.Context, event events.ChapterGeneratedEvent) error {
	if o.repo == nil {
		return errors.New("derived task repository is not configured")
	}
	chapterID, err := derivedChapterID(event.ChapterID)
	if err != nil {
		return err
	}
	if strings.TrimSpace(event.GenerationID) == "" {
		return errors.New("derived event generation is required")
	}
	if len(o.handlers) != len(novel.DerivedHandlerKeys) {
		return errors.New("derived handlers are incomplete")
	}
	if err := o.repo.Initialize(ctx, chapterID, event.GenerationID, novel.DerivedTaskPending); err != nil {
		if callerErr := context.Cause(ctx); callerErr != nil && !errors.Is(err, callerErr) {
			return errors.Join(err, callerErr)
		}
		return err
	}

	// 三个派生处理器彼此不依赖，并行执行；每个处理器独立 claim / run / complete，
	// 一个失败或 panic 不影响另外两个。
	var (
		mu   sync.Mutex
		errs []error
		wg   sync.WaitGroup
	)
	for _, key := range novel.DerivedHandlerKeys {
		key := key
		if ctxErr := context.Cause(ctx); ctxErr != nil {
			mu.Lock()
			errs = append(errs, ctxErr)
			mu.Unlock()
			continue
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			if runErr := o.runHandler(ctx, chapterID, event, key); runErr != nil {
				mu.Lock()
				errs = append(errs, runErr)
				mu.Unlock()
			}
		}()
	}
	wg.Wait()

	settlementCtx, cancelSettlement := o.settlementContext(ctx)
	_, reconcileErr := o.repo.Reconcile(settlementCtx, chapterID, event.GenerationID)
	cancelSettlement()
	if reconcileErr != nil {
		errs = append(errs, fmt.Errorf("reconcile derived tasks: %w", reconcileErr))
	}
	result := errors.Join(errs...)
	if callerErr := context.Cause(ctx); callerErr != nil && !errors.Is(result, callerErr) {
		result = errors.Join(result, callerErr)
	}
	return result
}

// runHandler 处理单个派生任务：claim → 执行 handler → 用独立结算上下文 complete。
func (o *DerivedOrchestrator) runHandler(
	ctx context.Context,
	chapterID int,
	event events.ChapterGeneratedEvent,
	key string,
) error {
	handlerCtx, cancelHandler := context.WithTimeout(ctx, o.handlerTimeout)
	defer cancelHandler()
	leaseToken, tokenErr := agents.NewGenerationID()
	if tokenErr != nil {
		return fmt.Errorf("create lease token %s: %w", key, tokenErr)
	}
	now := time.Now()
	handlerDeadline, _ := handlerCtx.Deadline()
	task, claimErr := o.repo.Claim(handlerCtx, chapterID, event.GenerationID, key, leaseToken, now, handlerDeadline.Add(o.settlementTimeout))
	if claimErr != nil {
		return fmt.Errorf("claim %s: %w", key, claimErr)
	}
	if task == nil {
		return nil
	}
	handlerErr := runDerivedHandler(handlerCtx, o.handlers[key], event)
	if handlerErr == nil {
		handlerErr = context.Cause(handlerCtx)
	}
	// 降级：处理器完成但结果不可信（如结构化抽取重试后仍失败），不阻断流程，
	// 任务按完成结算但保留降级原因，便于日志/设定集界面观察。
	degradedErr, degraded := novel.IsDegraded(handlerErr)
	if degraded {
		handlerErr = nil
	}
	cancelHandler()
	settlementCtx, cancelSettlement := o.settlementContext(ctx)
	lastError := errorString(handlerErr)
	if degraded {
		lastError = degradedErr.Error()
	}
	completeErr := o.repo.Complete(settlementCtx, task.ID, chapterID, event.GenerationID, task.LeaseToken, time.Now(), handlerErr == nil, lastError)
	cancelSettlement()
	var errs []error
	if handlerErr != nil {
		errs = append(errs, fmt.Errorf("derived handler %s: %w", key, handlerErr))
	}
	if completeErr != nil {
		errs = append(errs, fmt.Errorf("complete %s: %w", key, completeErr))
	}
	return errors.Join(errs...)
}

func (o *DerivedOrchestrator) settlementContext(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), o.settlementTimeout)
}

func containsDerivedHandler(key string) bool {
	for _, item := range novel.DerivedHandlerKeys {
		if item == key {
			return true
		}
	}
	return false
}

func derivedChapterID(value string) (int, error) {
	id, err := strconv.Atoi(strings.TrimSpace(value))
	if err != nil || id <= 0 {
		return 0, fmt.Errorf("invalid derived event chapter %q", value)
	}
	return id, nil
}

func runDerivedHandler(ctx context.Context, handler DerivedHandler, event events.ChapterGeneratedEvent) (err error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			err = fmt.Errorf("panic: %v", recovered)
		}
	}()
	return handler(ctx, event)
}

func errorString(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}
