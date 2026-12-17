package novel

import (
	"context"
	"errors"
	"time"
)

const (
	DerivedHandlerMemory    = "memory"
	DerivedHandlerCharacter = "character"
	DerivedHandlerWorld     = "world"
)

var DerivedHandlerKeys = []string{
	DerivedHandlerMemory,
	DerivedHandlerCharacter,
	DerivedHandlerWorld,
}

type DerivedTaskStatus string

const (
	DerivedTaskPending DerivedTaskStatus = "Pending"
	DerivedTaskRunning DerivedTaskStatus = "Running"
	DerivedTaskReady   DerivedTaskStatus = "Ready"
	DerivedTaskFailed  DerivedTaskStatus = "Failed"
)

type DerivedTask struct {
	ID           int
	ChapterID    int
	GenerationID string
	HandlerKey   string
	Status       DerivedTaskStatus
	Attempts     int
	LeaseToken   string
	LeaseUntil   *time.Time
	LastError    string
}

// DerivedDegradedError 表示派生处理“完成了但降级”：模型结构化抽取重试后仍失败，
// 处理器保留原有账本/记忆不更新，任务仍视为完成（不阻断流程），
// 但降级原因应写入任务 last_error 供日志与设定集界面可见，避免静默丢失。
type DerivedDegradedError struct {
	Reason string
}

func (e *DerivedDegradedError) Error() string {
	if e == nil || e.Reason == "" {
		return "derived handler degraded"
	}
	return "degraded: " + e.Reason
}

// IsDegraded 判断错误是否表示“完成但降级”。
func IsDegraded(err error) (*DerivedDegradedError, bool) {
	if err == nil {
		return nil, false
	}
	var degraded *DerivedDegradedError
	if errors.As(err, &degraded) {
		return degraded, true
	}
	return nil, false
}

type DerivedTaskRepository interface {
	Initialize(ctx context.Context, chapterID int, generationID string, initialStatus DerivedTaskStatus) error
	Claim(ctx context.Context, chapterID int, generationID, handlerKey, leaseToken string, now, leaseUntil time.Time) (*DerivedTask, error)
	Complete(ctx context.Context, taskID, chapterID int, generationID, leaseToken string, now time.Time, success bool, lastError string) error
	Reconcile(ctx context.Context, chapterID int, generationID string) (DerivedStatus, error)
	List(ctx context.Context, chapterID int, generationID string) ([]DerivedTask, error)
}
