package usecases

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ai-novel/studio/internal/domain/events"
	"github.com/ai-novel/studio/internal/domain/novel"
)

type orchestratorRepoFake struct {
	mu                  sync.Mutex
	tasks               map[string]novel.DerivedTask
	claims              int
	claimTimes          map[string]time.Time
	leaseEnds           map[string]time.Time
	initializeErr       error
	onInitialize        func()
	reconcileContextErr error
	reconcileDeadline   time.Time
	completeContextErrs []error
	completeDeadlines   []time.Time
	completions         []bool
	lastErrors          []string
	completeErr         error
	completeBlocks      bool
	completeStarted     chan struct{}
	cancelOnComplete    context.CancelFunc
	reconcileErr        error
	status              novel.DerivedStatus
}

func (r *orchestratorRepoFake) Initialize(context.Context, int, string, novel.DerivedTaskStatus) error {
	if r.initializeErr != nil {
		return r.initializeErr
	}
	r.mu.Lock()
	if r.tasks == nil {
		r.tasks = make(map[string]novel.DerivedTask)
	}
	for _, key := range novel.DerivedHandlerKeys {
		if _, ok := r.tasks[key]; !ok {
			r.tasks[key] = novel.DerivedTask{ID: len(r.tasks) + 1, ChapterID: 1, GenerationID: "g", HandlerKey: key, Status: novel.DerivedTaskPending}
		}
	}
	onInitialize := r.onInitialize
	r.mu.Unlock()
	if onInitialize != nil {
		onInitialize()
	}
	return nil
}
func (r *orchestratorRepoFake) Claim(ctx context.Context, _ int, _ string, key, token string, now, leaseUntil time.Time) (*novel.DerivedTask, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	task := r.tasks[key]
	if task.Status == novel.DerivedTaskReady {
		return nil, nil
	}
	if r.claimTimes == nil {
		r.claimTimes = make(map[string]time.Time)
		r.leaseEnds = make(map[string]time.Time)
	}
	r.claimTimes[key] = now
	r.leaseEnds[key] = leaseUntil
	task.Status = novel.DerivedTaskRunning
	task.LeaseToken = token
	r.tasks[key] = task
	r.claims++
	return &task, nil
}
func (r *orchestratorRepoFake) Complete(ctx context.Context, taskID, _ int, _, _ string, _ time.Time, success bool, lastError string) error {
	r.mu.Lock()
	r.completeContextErrs = append(r.completeContextErrs, ctx.Err())
	deadline, _ := ctx.Deadline()
	r.completeDeadlines = append(r.completeDeadlines, deadline)
	r.completions = append(r.completions, success)
	r.lastErrors = append(r.lastErrors, lastError)
	completeStarted := r.completeStarted
	cancelOnComplete := r.cancelOnComplete
	completeBlocks := r.completeBlocks
	completeErr := r.completeErr
	r.mu.Unlock()
	if completeStarted != nil {
		select {
		case completeStarted <- struct{}{}:
		default:
		}
	}
	if cancelOnComplete != nil {
		cancelOnComplete()
	}
	if completeBlocks {
		<-ctx.Done()
		return ctx.Err()
	}
	if completeErr != nil {
		return completeErr
	}
	r.mu.Lock()
	for key, task := range r.tasks {
		if task.ID == taskID {
			if success {
				task.Status = novel.DerivedTaskReady
			} else {
				task.Status = novel.DerivedTaskFailed
			}
			r.tasks[key] = task
		}
	}
	r.mu.Unlock()
	return nil
}
func (r *orchestratorRepoFake) Reconcile(ctx context.Context, _ int, _ string) (novel.DerivedStatus, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.reconcileContextErr = ctx.Err()
	r.reconcileDeadline, _ = ctx.Deadline()
	return r.status, r.reconcileErr
}
func (r *orchestratorRepoFake) List(context.Context, int, string) ([]novel.DerivedTask, error) {
	return nil, nil
}

func TestDerivedOrchestratorRetriesOnlyUnreadyTasks(t *testing.T) {
	repo := &orchestratorRepoFake{tasks: map[string]novel.DerivedTask{
		novel.DerivedHandlerMemory:    {ID: 1, HandlerKey: novel.DerivedHandlerMemory, GenerationID: "g", Status: novel.DerivedTaskReady},
		novel.DerivedHandlerCharacter: {ID: 2, HandlerKey: novel.DerivedHandlerCharacter, GenerationID: "g", Status: novel.DerivedTaskFailed},
		novel.DerivedHandlerWorld:     {ID: 3, HandlerKey: novel.DerivedHandlerWorld, GenerationID: "g", Status: novel.DerivedTaskReady},
	}, status: novel.DerivedStatusReady}
	calls := make(map[string]int)
	var callsMu sync.Mutex
	orchestrator := NewDerivedOrchestrator(repo, DerivedOrchestratorConfig{HandlerTimeout: time.Minute, SettlementTimeout: time.Second})
	for _, key := range novel.DerivedHandlerKeys {
		key := key
		if err := orchestrator.Register(key, func(context.Context, events.ChapterGeneratedEvent) error {
			callsMu.Lock()
			calls[key]++
			callsMu.Unlock()
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	err := orchestrator.RetryCurrent(context.Background(), events.ChapterGeneratedEvent{ChapterID: "1", GenerationID: "g"})
	if err != nil {
		t.Fatal(err)
	}
	if calls[novel.DerivedHandlerMemory] != 0 || calls[novel.DerivedHandlerWorld] != 0 || calls[novel.DerivedHandlerCharacter] != 1 {
		t.Fatalf("calls=%#v", calls)
	}
}

func TestDerivedOrchestratorPreservesCancellationCauseFromInitialize(t *testing.T) {
	cause := errors.New("shutdown requested")
	ctx, cancel := context.WithCancelCause(context.Background())
	cancel(cause)
	repo := &orchestratorRepoFake{initializeErr: context.Canceled}
	orchestrator := NewDerivedOrchestrator(repo, DerivedOrchestratorConfig{})
	for _, key := range novel.DerivedHandlerKeys {
		if err := orchestrator.Register(key, func(context.Context, events.ChapterGeneratedEvent) error { return nil }); err != nil {
			t.Fatal(err)
		}
	}
	err := orchestrator.RunCurrent(ctx, events.ChapterGeneratedEvent{ChapterID: "1", GenerationID: "g"})
	if !errors.Is(err, context.Canceled) || !errors.Is(err, cause) {
		t.Fatalf("error = %v", err)
	}
}

func TestDerivedOrchestratorRejectsInvalidChapterID(t *testing.T) {
	repo := &orchestratorRepoFake{}
	orchestrator := NewDerivedOrchestrator(repo, DerivedOrchestratorConfig{HandlerTimeout: time.Minute, SettlementTimeout: time.Second})
	for _, key := range novel.DerivedHandlerKeys {
		if err := orchestrator.Register(key, func(context.Context, events.ChapterGeneratedEvent) error { return nil }); err != nil {
			t.Fatal(err)
		}
	}
	for _, chapterID := range []string{"", "0", "-1", "12x"} {
		err := orchestrator.RunCurrent(context.Background(), events.ChapterGeneratedEvent{ChapterID: chapterID, GenerationID: "g"})
		if err == nil {
			t.Fatalf("chapter %q was accepted", chapterID)
		}
	}
	if repo.tasks != nil {
		t.Fatalf("invalid event initialized tasks: %#v", repo.tasks)
	}
}

func TestDerivedOrchestratorRecordsHandlerPanicAndContinues(t *testing.T) {
	repo := &orchestratorRepoFake{status: novel.DerivedStatusFailed}
	orchestrator := NewDerivedOrchestrator(repo, DerivedOrchestratorConfig{HandlerTimeout: time.Minute, SettlementTimeout: time.Second})
	calls := make(map[string]int)
	var callsMu sync.Mutex
	for _, key := range novel.DerivedHandlerKeys {
		key := key
		if err := orchestrator.Register(key, func(context.Context, events.ChapterGeneratedEvent) error {
			callsMu.Lock()
			calls[key]++
			callsMu.Unlock()
			if key == novel.DerivedHandlerCharacter {
				panic("broken handler")
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	err := orchestrator.RunCurrent(context.Background(), events.ChapterGeneratedEvent{ChapterID: "1", GenerationID: "g"})
	if err == nil || !strings.Contains(err.Error(), "panic: broken handler") {
		t.Fatalf("error = %v", err)
	}
	callsMu.Lock()
	defer callsMu.Unlock()
	for _, key := range novel.DerivedHandlerKeys {
		if calls[key] != 1 {
			t.Fatalf("calls[%s] = %d", key, calls[key])
		}
	}
	if task := repo.tasks[novel.DerivedHandlerCharacter]; task.Status != novel.DerivedTaskFailed {
		t.Fatalf("character task = %#v", task)
	}
}

func TestDerivedOrchestratorStartsEachLeaseAtClaimTime(t *testing.T) {
	handlerTimeout := 100 * time.Millisecond
	settlementTimeout := 25 * time.Millisecond
	repo := &orchestratorRepoFake{status: novel.DerivedStatusReady}
	orchestrator := NewDerivedOrchestrator(repo, DerivedOrchestratorConfig{HandlerTimeout: handlerTimeout, SettlementTimeout: settlementTimeout})
	for _, key := range novel.DerivedHandlerKeys {
		key := key
		if err := orchestrator.Register(key, func(context.Context, events.ChapterGeneratedEvent) error {
			if key == novel.DerivedHandlerMemory {
				time.Sleep(20 * time.Millisecond)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	if err := orchestrator.RunCurrent(context.Background(), events.ChapterGeneratedEvent{ChapterID: "1", GenerationID: "g"}); err != nil {
		t.Fatal(err)
	}
	repo.mu.Lock()
	defer repo.mu.Unlock()
	// 三个处理器并行 claim；每个任务的租约都必须从各自 claim 时刻起算，而不是共享同一截止时间。
	if len(repo.claimTimes) != len(novel.DerivedHandlerKeys) {
		t.Fatalf("claim times = %#v", repo.claimTimes)
	}
	for _, key := range novel.DerivedHandlerKeys {
		got := repo.leaseEnds[key].Sub(repo.claimTimes[key])
		want := handlerTimeout + settlementTimeout
		if got < want-10*time.Millisecond || got > want+10*time.Millisecond {
			t.Fatalf("lease %s = %s, want about %s", key, got, want)
		}
	}
}

func TestDerivedOrchestratorSettlesDeadlineWithFreshContext(t *testing.T) {
	repo := &orchestratorRepoFake{status: novel.DerivedStatusFailed}
	orchestrator := NewDerivedOrchestrator(repo, DerivedOrchestratorConfig{
		HandlerTimeout:    20 * time.Millisecond,
		SettlementTimeout: 100 * time.Millisecond,
	})
	for _, key := range novel.DerivedHandlerKeys {
		key := key
		if err := orchestrator.Register(key, func(ctx context.Context, _ events.ChapterGeneratedEvent) error {
			if key != novel.DerivedHandlerMemory {
				return nil
			}
			<-ctx.Done()
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	err := orchestrator.RunCurrent(context.Background(), events.ChapterGeneratedEvent{ChapterID: "1", GenerationID: "g"})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("error = %v", err)
	}
	repo.mu.Lock()
	defer repo.mu.Unlock()
	if len(repo.completions) != len(novel.DerivedHandlerKeys) {
		t.Fatalf("completions = %#v", repo.completions)
	}
	// 只有 memory 处理器超时失败，其余两个应成功；complete 必须发生在 handler 超时之后。
	failedCount := 0
	for index, success := range repo.completions {
		if repo.completeContextErrs[index] != nil || repo.completeDeadlines[index].IsZero() {
			t.Fatalf("complete context error=%v deadline=%v", repo.completeContextErrs[index], repo.completeDeadlines[index])
		}
		if !success {
			failedCount++
			if !strings.Contains(repo.lastErrors[index], context.DeadlineExceeded.Error()) {
				t.Fatalf("last error = %q", repo.lastErrors[index])
			}
		}
	}
	if failedCount != 1 {
		t.Fatalf("failed completions = %d, want 1 (memory timeout)", failedCount)
	}
	if repo.reconcileContextErr != nil || repo.reconcileDeadline.IsZero() {
		t.Fatalf("reconcile context error=%v deadline=%v", repo.reconcileContextErr, repo.reconcileDeadline)
	}
}

func TestDerivedOrchestratorStopsClaimingAfterCallerCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	// 在 Initialize 完成后立刻取消，三个处理器都还没有 claim，因此不应产生任何 claim。
	repo := &orchestratorRepoFake{status: novel.DerivedStatusFailed, onInitialize: cancel}
	orchestrator := NewDerivedOrchestrator(repo, DerivedOrchestratorConfig{
		HandlerTimeout:    time.Second,
		SettlementTimeout: time.Second,
	})
	for _, key := range novel.DerivedHandlerKeys {
		if err := orchestrator.Register(key, func(context.Context, events.ChapterGeneratedEvent) error { return nil }); err != nil {
			t.Fatal(err)
		}
	}
	err := orchestrator.RunCurrent(ctx, events.ChapterGeneratedEvent{ChapterID: "1", GenerationID: "g"})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("error = %v", err)
	}
	repo.mu.Lock()
	defer repo.mu.Unlock()
	if repo.claims != 0 {
		t.Fatalf("claims = %d, want 0 after caller cancellation", repo.claims)
	}
	if len(repo.completions) != 0 {
		t.Fatalf("completions = %#v, want none", repo.completions)
	}
	if repo.reconcileContextErr != nil {
		t.Fatalf("reconcile context error = %v", repo.reconcileContextErr)
	}
}

func TestDerivedOrchestratorReturnsCancellationFromFinalSettlement(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	repo := &orchestratorRepoFake{
		status:           novel.DerivedStatusReady,
		cancelOnComplete: cancel,
	}
	orchestrator := NewDerivedOrchestrator(repo, DerivedOrchestratorConfig{
		HandlerTimeout:    time.Second,
		SettlementTimeout: time.Second,
	})
	for _, key := range novel.DerivedHandlerKeys {
		if err := orchestrator.Register(key, func(context.Context, events.ChapterGeneratedEvent) error { return nil }); err != nil {
			t.Fatal(err)
		}
	}
	err := orchestrator.RunCurrent(ctx, events.ChapterGeneratedEvent{ChapterID: "1", GenerationID: "g"})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("error = %v", err)
	}
	if repo.completeContextErrs[0] != nil || repo.reconcileContextErr != nil {
		t.Fatalf("settlement contexts: complete=%v reconcile=%v", repo.completeContextErrs[0], repo.reconcileContextErr)
	}
}

func TestDerivedOrchestratorPreservesCancellationWithFinalHandlerError(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	handlerErr := errors.New("handler stopped")
	repo := &orchestratorRepoFake{status: novel.DerivedStatusFailed}
	orchestrator := NewDerivedOrchestrator(repo, DerivedOrchestratorConfig{
		HandlerTimeout:    time.Second,
		SettlementTimeout: time.Second,
	})
	for _, key := range novel.DerivedHandlerKeys {
		key := key
		if err := orchestrator.Register(key, func(context.Context, events.ChapterGeneratedEvent) error {
			if key == novel.DerivedHandlerWorld {
				cancel()
				return handlerErr
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	err := orchestrator.RunCurrent(ctx, events.ChapterGeneratedEvent{ChapterID: "1", GenerationID: "g"})
	if !errors.Is(err, context.Canceled) || !errors.Is(err, handlerErr) {
		t.Fatalf("error = %v", err)
	}
}

func TestDerivedOrchestratorReconcilesAfterCompleteFailure(t *testing.T) {
	completeErr := errors.New("complete failed")
	reconcileErr := errors.New("reconcile failed")
	repo := &orchestratorRepoFake{
		completeErr:  completeErr,
		reconcileErr: reconcileErr,
	}
	orchestrator := NewDerivedOrchestrator(repo, DerivedOrchestratorConfig{
		HandlerTimeout:    time.Second,
		SettlementTimeout: time.Second,
	})
	handlerErr := errors.New("handler failed")
	for _, key := range novel.DerivedHandlerKeys {
		if err := orchestrator.Register(key, func(context.Context, events.ChapterGeneratedEvent) error { return handlerErr }); err != nil {
			t.Fatal(err)
		}
	}
	err := orchestrator.RunCurrent(context.Background(), events.ChapterGeneratedEvent{ChapterID: "1", GenerationID: "g"})
	for _, want := range []error{handlerErr, completeErr, reconcileErr} {
		if !errors.Is(err, want) {
			t.Fatalf("error %v does not contain %v", err, want)
		}
	}
	if repo.reconcileContextErr != nil {
		t.Fatalf("reconcile context error = %v", repo.reconcileContextErr)
	}
}

func TestDerivedOrchestratorBoundsSettlement(t *testing.T) {
	repo := &orchestratorRepoFake{completeBlocks: true}
	orchestrator := NewDerivedOrchestrator(repo, DerivedOrchestratorConfig{
		HandlerTimeout:    time.Second,
		SettlementTimeout: 20 * time.Millisecond,
	})
	for _, key := range novel.DerivedHandlerKeys {
		if err := orchestrator.Register(key, func(context.Context, events.ChapterGeneratedEvent) error { return nil }); err != nil {
			t.Fatal(err)
		}
	}
	started := time.Now()
	err := orchestrator.RunCurrent(context.Background(), events.ChapterGeneratedEvent{ChapterID: "1", GenerationID: "g"})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("error = %v", err)
	}
	if elapsed := time.Since(started); elapsed > 250*time.Millisecond {
		t.Fatalf("settlement took %s", elapsed)
	}
}

func TestDerivedOrchestratorRecordsHandlerFailure(t *testing.T) {
	repo := &orchestratorRepoFake{status: novel.DerivedStatusFailed}
	orchestrator := NewDerivedOrchestrator(repo, DerivedOrchestratorConfig{HandlerTimeout: time.Minute, SettlementTimeout: time.Second})
	for _, key := range novel.DerivedHandlerKeys {
		if err := orchestrator.Register(key, func(context.Context, events.ChapterGeneratedEvent) error { return errors.New("failed") }); err != nil {
			t.Fatal(err)
		}
	}
	if err := orchestrator.RunCurrent(context.Background(), events.ChapterGeneratedEvent{ChapterID: "1", GenerationID: "g"}); err == nil {
		t.Fatal("failure was swallowed")
	}
}

func TestDerivedOrchestratorRunsHandlersConcurrently(t *testing.T) {
	repo := &orchestratorRepoFake{status: novel.DerivedStatusReady}
	orchestrator := NewDerivedOrchestrator(repo, DerivedOrchestratorConfig{
		HandlerTimeout:    2 * time.Second,
		SettlementTimeout: time.Second,
	})
	// 每个 handler 必须等另外两个也进入后才能继续；串行执行会在此超时失败。
	started := make(chan struct{}, len(novel.DerivedHandlerKeys))
	release := make(chan struct{})
	for _, key := range novel.DerivedHandlerKeys {
		key := key
		if err := orchestrator.Register(key, func(context.Context, events.ChapterGeneratedEvent) error {
			started <- struct{}{}
			if len(started) == len(novel.DerivedHandlerKeys) {
				close(release)
			}
			select {
			case <-release:
				return nil
			case <-time.After(time.Second):
				return errors.New(key + " waited for peers that never started concurrently")
			}
		}); err != nil {
			t.Fatal(err)
		}
	}
	if err := orchestrator.RunCurrent(context.Background(), events.ChapterGeneratedEvent{ChapterID: "1", GenerationID: "g"}); err != nil {
		t.Fatalf("handlers did not run concurrently: %v", err)
	}
}

func TestDerivedOrchestratorTreatsDegradedAsCompletedWithReason(t *testing.T) {
	repo := &orchestratorRepoFake{status: novel.DerivedStatusReady}
	orchestrator := NewDerivedOrchestrator(repo, DerivedOrchestratorConfig{HandlerTimeout: time.Minute, SettlementTimeout: time.Second})
	for _, key := range novel.DerivedHandlerKeys {
		key := key
		if err := orchestrator.Register(key, func(context.Context, events.ChapterGeneratedEvent) error {
			if key == novel.DerivedHandlerCharacter {
				return &novel.DerivedDegradedError{Reason: "character structured extraction failed"}
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	if err := orchestrator.RunCurrent(context.Background(), events.ChapterGeneratedEvent{ChapterID: "1", GenerationID: "g"}); err != nil {
		t.Fatalf("degraded run returned error: %v", err)
	}
	if len(repo.completions) != len(novel.DerivedHandlerKeys) {
		t.Fatalf("completions = %d", len(repo.completions))
	}
	for index, success := range repo.completions {
		if !success {
			t.Fatalf("completion %d = false, degraded handler must still complete", index)
		}
	}
	foundReason := false
	for _, lastError := range repo.lastErrors {
		if strings.Contains(lastError, "character structured extraction failed") {
			foundReason = true
		}
	}
	if !foundReason {
		t.Fatalf("degraded reason was not recorded in lastErrors: %#v", repo.lastErrors)
	}
}
