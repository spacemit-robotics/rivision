/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    registry_release_retry_test.go
 * @Brief     :    流释放失败后必须转入后台重试, 直到 worker 确认删除.
 *------------------------------------------------------------------------------
 */

package worker

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

// newTestRegistry 构造一个已注册 worker 的 Registry (worker 指向 srv).
func newReleaseTestRegistry(t *testing.T, srv *httptest.Server) *Registry {
	t.Helper()
	r := NewRegistry(Config{MaxWorkers: 4})
	t.Cleanup(r.Close)
	r.mu.Lock()
	r.workers["w-1"] = &Worker{
		ID:        "w-1",
		Endpoints: WorkerEndpoints{APIBase: srv.URL},
	}
	r.mu.Unlock()
	return r
}

// TestRequestStreamReleaseQueuesRetryOnFailure: 首次失败必须入队,
// 且后台重试成功后 registry 侧的分配被释放.
func TestRequestStreamReleaseQueuesRetryOnFailure(t *testing.T) {
	var hits int32

	// 前两次请求失败 (模拟 worker 正在自愈), 之后成功.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if atomic.AddInt32(&hits, 1) <= 2 {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	r := newReleaseTestRegistry(t, srv)
	r.mu.Lock()
	r.streams["cam-1"] = &StreamAssignment{ID: "cam-1", WorkerID: "w-1"}
	r.mu.Unlock()

	if err := r.RequestStreamRelease(context.Background(), "w-1", "cam-1"); err == nil {
		t.Fatal("expected the first attempt to fail")
	}

	// 后台重试: 退避 5s + 10s, 留足余量.
	deadline := time.Now().Add(40 * time.Second)
	for {
		r.mu.RLock()
		_, stillAssigned := r.streams["cam-1"]
		r.mu.RUnlock()
		if !stillAssigned {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("release was not retried successfully (worker hits=%d)", atomic.LoadInt32(&hits))
		}
		time.Sleep(200 * time.Millisecond)
	}
}

// TestRequestStreamReleaseNoRetryOnSuccess: 成功时不应重试.
func TestRequestStreamReleaseNoRetryOnSuccess(t *testing.T) {
	var hits int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&hits, 1)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	r := newReleaseTestRegistry(t, srv)

	if err := r.RequestStreamRelease(context.Background(), "w-1", "cam-1"); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	time.Sleep(500 * time.Millisecond)
	if got := atomic.LoadInt32(&hits); got != 1 {
		t.Fatalf("want exactly 1 request, got %d", got)
	}
}

// TestRetryAbandonsWhenStreamReassigned: 流被重新分配后必须停止重试,
// 否则重试会把刚重建的新流删掉.
func TestRetryAbandonsWhenStreamReassigned(t *testing.T) {
	var hits int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&hits, 1)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()

	r := newReleaseTestRegistry(t, srv)
	// 已存在**更新的**分配 ⇒ 视为重建.
	r.mu.Lock()
	r.streams["cam-1"] = &StreamAssignment{ID: "cam-1", WorkerID: "w-1", AssignedAt: time.Now().Add(time.Minute)}
	r.mu.Unlock()

	r.enqueueReleaseRetry(releaseRetryTask{
		workerID: "w-1", streamID: "cam-1", attempt: 1, requestedAt: time.Now(),
	})

	// 退避 5s 后应放弃, 不再发起请求.
	time.Sleep(8 * time.Second)
	if got := atomic.LoadInt32(&hits); got != 0 {
		t.Fatalf("retry should have been abandoned, but worker got %d requests", got)
	}
}
