package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func newSessionTestServer(capacity int) *Server {
	cfg := defaultServerConfig()
	cfg.MaxConcurrentGenerations = capacity
	return newServerWithConfig(nil, nil, cfg)
}

func TestAdmitGenerationSendsStartAndHoldsAdmissionUntilClose(t *testing.T) {
	server := newSessionTestServer(1)
	recorder := httptest.NewRecorder()
	session := server.admitGeneration(recorder, httptest.NewRequest(http.MethodPost, "/", nil), 7, generationSessionOptions{startMessage: "开始"})
	if session == nil {
		t.Fatalf("admitGeneration returned nil, body=%s", recorder.Body.String())
	}
	if !strings.Contains(recorder.Body.String(), "event: start") || !strings.Contains(recorder.Body.String(), session.generationID) {
		t.Fatalf("start event missing from body: %s", recorder.Body.String())
	}
	// 准入期间同一小说与全局容量都处于占用状态。
	if server.generationGuard.acquire(7, "other", context.Background(), func(error) {}) {
		t.Fatal("guard admitted a second generation for the same novel")
	}
	if server.modelCapacity.tryAcquire() {
		t.Fatal("capacity admitted a second generation while session holds the only slot")
	}
	session.close()
	// close 释放后，同一小说可以再次准入。
	if !server.generationGuard.acquire(7, "other", context.Background(), func(error) {}) {
		t.Fatal("guard did not release after session close")
	}
	server.generationGuard.release(7, "other")
	if !server.modelCapacity.tryAcquire() {
		t.Fatal("capacity did not release after session close")
	}
	server.modelCapacity.release()
}

func TestAdmitGenerationRejectsConcurrentNovelWithoutHoldingCapacity(t *testing.T) {
	server := newSessionTestServer(1)
	first := server.admitGeneration(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, "/", nil), 7, generationSessionOptions{startMessage: "开始"})
	if first == nil {
		t.Fatal("first admission failed")
	}
	defer first.close()

	recorder := httptest.NewRecorder()
	second := server.admitGeneration(recorder, httptest.NewRequest(http.MethodPost, "/", nil), 7, generationSessionOptions{startMessage: "开始"})
	if second != nil {
		t.Fatal("second admission for same novel succeeded")
	}
	if recorder.Code != http.StatusConflict {
		t.Fatalf("status = %d, want 409", recorder.Code)
	}
	// 冲突的准入不应泄漏容量：容量仍只被第一个 session 占用。
	if server.modelCapacity.tryAcquire() {
		t.Fatal("rejected admission leaked a capacity slot")
	}
}

func TestAdmitGenerationReleasesLeaseWhenCapacityExhausted(t *testing.T) {
	server := newSessionTestServer(1)
	// 占用唯一容量槽（模拟另一本小说正在生成）。
	if !server.modelCapacity.tryAcquire() {
		t.Fatal("failed to seed capacity")
	}
	recorder := httptest.NewRecorder()
	session := server.admitGeneration(recorder, httptest.NewRequest(http.MethodPost, "/", nil), 7, generationSessionOptions{startMessage: "开始"})
	if session != nil {
		t.Fatal("admission succeeded while capacity exhausted")
	}
	if recorder.Code != http.StatusTooManyRequests {
		t.Fatalf("status = %d, want 429", recorder.Code)
	}
	// 小说级 lease 必须已释放，否则该小说会永久卡在“正在生成”。
	if !server.generationGuard.acquire(7, "after", context.Background(), func(error) {}) {
		t.Fatal("lease leaked after capacity rejection")
	}
	server.generationGuard.release(7, "after")
	server.modelCapacity.release()
}

func TestSessionDetachLeavesReleaseToCaller(t *testing.T) {
	server := newSessionTestServer(1)
	session := server.admitGeneration(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, "/", nil), 7, generationSessionOptions{startMessage: "开始"})
	if session == nil {
		t.Fatal("admission failed")
	}
	session.detach()
	session.close() // close 不应再释放已交接的 lease/capacity
	if server.generationGuard.acquire(7, "other", context.Background(), func(error) {}) {
		t.Fatal("detached session still held the lease")
	}
	if server.modelCapacity.tryAcquire() {
		t.Fatal("detached session still held the capacity slot")
	}
	server.releaseGenerationAdmission(7, session.generationID)
	if !server.generationGuard.acquire(7, "other", context.Background(), func(error) {}) {
		t.Fatal("lease not released by caller")
	}
	server.generationGuard.release(7, "other")
	// releaseGenerationAdmission 已释放容量槽，此时应能再次获取。
	if !server.modelCapacity.tryAcquire() {
		t.Fatal("capacity not released by caller")
	}
	server.modelCapacity.release()
}
