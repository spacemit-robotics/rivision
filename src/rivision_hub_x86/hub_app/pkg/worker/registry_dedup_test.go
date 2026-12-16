/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    registry_dedup_test.go
 * @Brief     :    P0 FIX (2026-08-17) 回归测试:
 *                   - Step 2: IP+Port 去重 (evictStaleWorkerByIP)
 *                   - Step 3: 24h ghost evict (cleanup)
 *                   - Step 4: SQLite 持久化 + hydrate
 *------------------------------------------------------------------------------
 */

package worker

import (
	"context"
	"log/slog"
	"sync"
	"testing"
	"time"
)

func newTestRegistry(t *testing.T) *Registry {
	t.Helper()
	r := NewRegistryWithDeps(Config{
		HeartbeatInterval: 100 * time.Millisecond,
		HeartbeatTimeout:  200 * time.Millisecond,
	}, slog.New(slog.NewTextHandler(testWriter{t}, nil)), nil)
	// 调小 ghost TTL 方便测试
	r.SetGhostOfflineTTL(300 * time.Millisecond)
	return r
}

type testWriter struct{ t *testing.T }

func (w testWriter) Write(p []byte) (int, error) {
	w.t.Log(string(p))
	return len(p), nil
}

func mkReq(id, ip string, port int) *RegisterRequest {
	return &RegisterRequest{
		ID:   id,
		Name: "Edge Node A",
		IP:   ip,
		Port: port,
	}
}

// ---------------------------------------------------------------
// Step 2: IP+Port 去重
// ---------------------------------------------------------------

// TestRegister_EvictsStaleSameIP 验证同一 IP+Port 但不同 NodeID 的注册会
// 触发"驱逐旧 + 迁移流分配 + 插入新条目"的完整路径。
func TestRegister_EvictsStaleSameIP(t *testing.T) {
	r := newTestRegistry(t)

	// 1) 旧 worker 用 worker-001 注册（IP=10.5.90.180, port=8800）
	if err := r.Register(mkReq("worker-001", "10.5.90.180", 8800)); err != nil {
		t.Fatalf("first register failed: %v", err)
	}

	// 2) 给旧 worker 分配一个流（模拟它在跑摄像头）
	r.streams["stream-001"] = &StreamAssignment{
		ID:       "stream-001",
		CameraID: "cam-001",
		WorkerID: "worker-001",
		Status:   StreamStatusRunning,
	}
	r.detectionIndex["det-001"] = "worker-001"

	// 3) 同一 IP+Port 但不同 NodeID 重新注册（模拟 worker 重启后用指纹 ID）
	if err := r.Register(mkReq("w-mac-001122334455", "10.5.90.180", 8800)); err != nil {
		t.Fatalf("second register failed: %v", err)
	}

	// 4) 验证：旧条目已驱逐，新条目已存在
	r.mu.RLock()
	defer r.mu.RUnlock()

	if _, exists := r.workers["worker-001"]; exists {
		t.Errorf("stale worker-001 should have been evicted")
	}
	if _, exists := r.workers["w-mac-001122334455"]; !exists {
		t.Errorf("new worker w-mac-001122334455 should exist")
	}
	// 5) 流分配和检测索引都已迁移到新 ID
	if r.streams["stream-001"].WorkerID != "w-mac-001122334455" {
		t.Errorf("stream WorkerID not migrated: got %q", r.streams["stream-001"].WorkerID)
	}
	if r.detectionIndex["det-001"] != "w-mac-001122334455" {
		t.Errorf("detection index not migrated: got %q", r.detectionIndex["det-001"])
	}
}

// TestRegister_EvictsStaleSameIP_DeletesFromPersistence 验证 evict 时持久化层
// 也同步删除旧条目，避免 Hub 重启后幽灵从 SQLite 复活 (2026-08-17 fix)。
func TestRegister_EvictsStaleSameIP_DeletesFromPersistence(t *testing.T) {
	store := NewInMemoryPersistentStore(slog.New(slog.NewTextHandler(testWriter{t}, nil)))

	r := NewRegistryWithDeps(Config{
		HeartbeatInterval: time.Second,
		HeartbeatTimeout:  3 * time.Second,
	}, slog.New(slog.NewTextHandler(testWriter{t}, nil)), store)

	// 1) 旧 ID 注册（会自动持久化）
	if err := r.Register(mkReq("ghost-id", "10.5.90.180", 8800)); err != nil {
		t.Fatalf("first register failed: %v", err)
	}

	// 等待异步 persist 完成
	waitFor(t, time.Second, func() bool {
		loaded, _ := store.LoadAll(context.Background())
		return len(loaded) == 1 && loaded[0].ID == "ghost-id"
	})

	// 2) 同 IP+Port 重新注册（触发 evict + defer persist delete）
	if err := r.Register(mkReq("w-mac-newid", "10.5.90.180", 8800)); err != nil {
		t.Fatalf("second register failed: %v", err)
	}

	// 等待异步 persist delete 完成
	waitFor(t, time.Second, func() bool {
		loaded, _ := store.LoadAll(context.Background())
		for _, w := range loaded {
			if w.ID == "ghost-id" {
				return false
			}
		}
		return true
	})

	loaded, err := store.LoadAll(context.Background())
	if err != nil {
		t.Fatalf("load failed: %v", err)
	}
	for _, w := range loaded {
		if w.ID == "ghost-id" {
			t.Errorf("ghost-id should have been deleted from persistent store after IP-dedup evict")
		}
	}
	// 新 ID 应保留
	found := false
	for _, w := range loaded {
		if w.ID == "w-mac-newid" {
			found = true
		}
	}
	if !found {
		t.Errorf("w-mac-newid should remain in persistent store")
	}
}

func waitFor(t *testing.T, timeout time.Duration, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Log("waitFor timed out")
}

// TestRegister_DifferentIPNoEvict 验证不同 IP 的注册不会误删其他 worker。
func TestRegister_DifferentIPNoEvict(t *testing.T) {
	r := newTestRegistry(t)

	_ = r.Register(mkReq("worker-A", "10.5.90.10", 8800))
	_ = r.Register(mkReq("worker-B", "10.5.90.20", 8800))

	r.mu.RLock()
	defer r.mu.RUnlock()
	if len(r.workers) != 2 {
		t.Errorf("expected 2 workers, got %d", len(r.workers))
	}
}

// ---------------------------------------------------------------
// Step 3: 24h ghost 清理
// ---------------------------------------------------------------

// TestCleanup_EvictsGhostOffline24h 验证离线超过 ghostOfflineTTL 的条目
// 会被 cleanup 自动驱逐。
func TestCleanup_EvictsGhostOffline24h(t *testing.T) {
	r := newTestRegistry(t)

	// 手动塞一个 1 小时前 offline 的 worker，绕过正常 cleanup 等待
	r.mu.Lock()
	r.workers["ghost-001"] = &Worker{
		ID:       "ghost-001",
		IP:       "10.0.0.1",
		Port:     8800,
		Status:   StatusOffline,
		LastSeen: time.Now().Add(-1 * time.Hour),
	}
	r.mu.Unlock()

	r.cleanup()

	r.mu.RLock()
	defer r.mu.RUnlock()
	if _, exists := r.workers["ghost-001"]; exists {
		t.Errorf("ghost worker not evicted after TTL")
	}
}

// TestCleanup_KeepsRecentOffline 验证刚刚 offline 的 worker 仍保留。
func TestCleanup_KeepsRecentOffline(t *testing.T) {
	r := newTestRegistry(t)
	// ghostOfflineTTL = 300ms, 短窗口内不算 ghost
	r.mu.Lock()
	r.workers["recent-001"] = &Worker{
		ID:       "recent-001",
		IP:       "10.0.0.2",
		Port:     8800,
		Status:   StatusOffline,
		LastSeen: time.Now().Add(-50 * time.Millisecond), // 远小于 300ms TTL
	}
	r.mu.Unlock()

	r.cleanup()

	r.mu.RLock()
	defer r.mu.RUnlock()
	if _, exists := r.workers["recent-001"]; !exists {
		t.Errorf("recent offline worker should be preserved")
	}
}

// ---------------------------------------------------------------
// Step 4: 持久化 + Hydrate
// ---------------------------------------------------------------

// TestPersistent_InMemoryAndHydrate 验证 InMemoryPersistentStore 与
// Hydrate 全链路工作：保存 → 删除 → 启动时 LoadAll。
func TestPersistent_InMemoryAndHydrate(t *testing.T) {
	store := NewInMemoryPersistentStore(slog.New(slog.NewTextHandler(testWriter{t}, nil)))

	w := &Worker{
		ID:           "worker-persist-001",
		Name:         "Edge Node A",
		IP:           "10.5.90.180",
		Port:         8800,
		Status:       StatusOnline,
		Capabilities: []string{"yolo", "vlm"},
		Models:       []string{"yolov8n"},
		MaxChannels:  16,
		LastSeen:     time.Now(),
		RegisteredAt: time.Now().Add(-1 * time.Hour),
		Endpoints: WorkerEndpoints{
			APIBase: "http://10.5.90.180:9181",
			Stream:  "rtsp://10.5.90.180:18554",
		},
	}

	// 1) Save
	if err := store.SaveWorker(context.Background(), w); err != nil {
		t.Fatalf("save failed: %v", err)
	}

	// 2) Load
	loaded, err := store.LoadAll(context.Background())
	if err != nil {
		t.Fatalf("load failed: %v", err)
	}
	if len(loaded) != 1 {
		t.Fatalf("expected 1 worker, got %d", len(loaded))
	}
	if loaded[0].ID != w.ID {
		t.Errorf("loaded id mismatch: %q vs %q", loaded[0].ID, w.ID)
	}

	// 3) 用持久化 store 启 Registry，触发 hydrate
	r := NewRegistryWithDeps(Config{
		HeartbeatInterval: time.Second,
		HeartbeatTimeout:  3 * time.Second,
	}, slog.New(slog.NewTextHandler(testWriter{t}, nil)), store)

	// 等 hydrate goroutine 完成（最多 1s）
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		r.mu.RLock()
		n := len(r.workers)
		r.mu.RUnlock()
		if n == 1 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}

	r.mu.RLock()
	defer r.mu.RUnlock()
	if _, exists := r.workers["worker-persist-001"]; !exists {
		t.Errorf("hydrate did not restore worker")
	}
	// Hydrate 时强制 offline（防幻影在线）
	if r.workers["worker-persist-001"].Status != StatusOffline {
		t.Errorf("expected hydrated status=offline, got %q", r.workers["worker-persist-001"].Status)
	}
}

// TestPersistent_ConcurrentSafe 验证并发 Save 不出错（best-effort）。
func TestPersistent_ConcurrentSafe(t *testing.T) {
	store := NewInMemoryPersistentStore(nil)

	var wg sync.WaitGroup
	for i := 0; i < 50; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			w := &Worker{
				ID:   "w-001",
				Name: "Concurrent",
				IP:   "10.5.90.180",
				Port: 8800,
			}
			_ = store.SaveWorker(context.Background(), w)
		}(i)
	}
	wg.Wait()
}
