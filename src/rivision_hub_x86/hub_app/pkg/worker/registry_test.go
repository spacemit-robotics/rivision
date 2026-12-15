package worker

import (
	"context"
	"testing"
	"time"
)

func TestRegistry_Register(t *testing.T) {
	cfg := Config{
		MaxWorkers:        10,
		HeartbeatInterval: time.Second,
		HeartbeatTimeout:  3 * time.Second,
	}
	registry := NewRegistry(cfg)
	defer registry.Close()

	req := &RegisterRequest{
		ID:           "worker-001",
		Name:         "Test Worker",
		IP:           "192.168.1.100",
		Port:         9181,
		Capabilities: []string{"yolo", "vlm"},
		MaxChannels:  8,
		Models:       []string{"yolov8n"},
		NPUTops:      12,
	}

	err := registry.Register(req)
	if err != nil {
		t.Fatalf("Register failed: %v", err)
	}

	worker, err := registry.GetWorker("worker-001")
	if err != nil {
		t.Fatalf("GetWorker failed: %v", err)
	}

	if worker.ID != "worker-001" {
		t.Errorf("Expected worker ID 'worker-001', got '%s'", worker.ID)
	}
	if worker.Name != "Test Worker" {
		t.Errorf("Expected worker name 'Test Worker', got '%s'", worker.Name)
	}
	if worker.Status != StatusOnline {
		t.Errorf("Expected status 'online', got '%s'", worker.Status)
	}
}

func TestRegistry_Heartbeat(t *testing.T) {
	cfg := Config{
		MaxWorkers:        10,
		HeartbeatInterval: time.Second,
		HeartbeatTimeout:  3 * time.Second,
	}
	registry := NewRegistry(cfg)
	defer registry.Close()

	// Register worker first
	req := &RegisterRequest{
		ID:   "worker-001",
		Name: "Test Worker",
		IP:   "192.168.1.100",
		Port: 9181,
	}
	registry.Register(req)

	// Send heartbeat
	heartbeatReq := &HeartbeatRequest{
		NodeID: "worker-001",
		Status: StatusOnline,
		Metrics: &WorkerMetrics{
			CPUPercent:    45.5,
			MemoryPercent: 62.3,
			NPUPercent:    78.0,
			ActiveStreams: 6,
		},
	}

	err := registry.Heartbeat(heartbeatReq)
	if err != nil {
		t.Fatalf("Heartbeat failed: %v", err)
	}

	worker, _ := registry.GetWorker("worker-001")
	if worker.Status != StatusOnline {
		t.Errorf("Expected status 'online', got '%s'", worker.Status)
	}
}

func TestRegistry_Heartbeat_WorkerNotFound(t *testing.T) {
	cfg := Config{
		MaxWorkers:        10,
		HeartbeatInterval: time.Second,
		HeartbeatTimeout:  3 * time.Second,
	}
	registry := NewRegistry(cfg)
	defer registry.Close()

	heartbeatReq := &HeartbeatRequest{
		NodeID: "nonexistent",
	}

	err := registry.Heartbeat(heartbeatReq)
	if err != ErrWorkerNotFound {
		t.Errorf("Expected ErrWorkerNotFound, got %v", err)
	}
}

func TestRegistry_Unregister(t *testing.T) {
	cfg := Config{
		MaxWorkers:        10,
		HeartbeatInterval: time.Second,
		HeartbeatTimeout:  3 * time.Second,
	}
	registry := NewRegistry(cfg)
	defer registry.Close()

	// Register worker
	req := &RegisterRequest{
		ID:   "worker-001",
		Name: "Test Worker",
		IP:   "192.168.1.100",
		Port: 9181,
	}
	registry.Register(req)

	// Unregister
	err := registry.Unregister("worker-001")
	if err != nil {
		t.Fatalf("Unregister failed: %v", err)
	}

	// Verify worker is gone
	_, err = registry.GetWorker("worker-001")
	if err != ErrWorkerNotFound {
		t.Errorf("Expected ErrWorkerNotFound, got %v", err)
	}
}

func TestRegistry_ListWorkers(t *testing.T) {
	cfg := Config{
		MaxWorkers:        10,
		HeartbeatInterval: time.Second,
		HeartbeatTimeout:  3 * time.Second,
	}
	registry := NewRegistry(cfg)
	defer registry.Close()

	// Register multiple workers with DIFFERENT IPs (P0 FIX 2026-08-17: same
	// IP+Port registrations are now deduplicated by Registry.Register,
	// which is the desired behavior — see TestRegister_EvictsStaleSameIP).
	for i := 1; i <= 3; i++ {
		req := &RegisterRequest{
			ID:   "worker-00" + string(rune('0'+i)),
			Name: "Test Worker",
			IP:   "192.168.1." + string(rune('0'+i)), // 192.168.1.1 / .2 / .3
			Port: 9181,
		}
		registry.Register(req)
	}

	workers := registry.ListWorkers()
	if len(workers) != 3 {
		t.Errorf("Expected 3 workers, got %d", len(workers))
	}
}

func TestRegistry_SelectLeastLoaded(t *testing.T) {
	cfg := Config{
		MaxWorkers:        10,
		HeartbeatInterval: time.Second,
		HeartbeatTimeout:  3 * time.Second,
	}
	registry := NewRegistry(cfg)
	defer registry.Close()

	// Register workers with different loads
	req1 := &RegisterRequest{ID: "worker-001", Name: "W1", MaxChannels: 8}
	req2 := &RegisterRequest{ID: "worker-002", Name: "W2", MaxChannels: 8}
	registry.Register(req1)
	registry.Register(req2)

	// Assign a stream to worker-001
	registry.AssignStream("worker-001", &StreamAssignment{
		ID:       "stream-1",
		CameraID: "cam-001",
	})

	// Select least loaded should return worker-002
	worker, err := registry.SelectLeastLoaded()
	if err != nil {
		t.Fatalf("SelectLeastLoaded failed: %v", err)
	}

	if worker.ID != "worker-002" {
		t.Errorf("Expected worker-002, got %s", worker.ID)
	}
}

func TestRegistry_SelectLeastLoaded_NoWorkers(t *testing.T) {
	cfg := Config{
		MaxWorkers:        10,
		HeartbeatInterval: time.Second,
		HeartbeatTimeout:  3 * time.Second,
	}
	registry := NewRegistry(cfg)
	defer registry.Close()

	_, err := registry.SelectLeastLoaded()
	if err != ErrNoWorkersAvailable {
		t.Errorf("Expected ErrNoWorkersAvailable, got %v", err)
	}
}

func TestRegistry_AssignStream(t *testing.T) {
	cfg := Config{
		MaxWorkers:        10,
		HeartbeatInterval: time.Second,
		HeartbeatTimeout:  3 * time.Second,
	}
	registry := NewRegistry(cfg)
	defer registry.Close()

	// Register worker
	req := &RegisterRequest{
		ID:          "worker-001",
		Name:        "Test Worker",
		MaxChannels: 8,
	}
	registry.Register(req)

	// Assign stream
	assignment := &StreamAssignment{
		ID:       "stream-001",
		CameraID: "cam-001",
		RTSPURL:  "rtsp://localhost:8554/cam-001",
	}

	err := registry.AssignStream("worker-001", assignment)
	if err != nil {
		t.Fatalf("AssignStream failed: %v", err)
	}

	// Verify assignment
	result, err := registry.GetAssignment("stream-001")
	if err != nil {
		t.Fatalf("GetAssignment failed: %v", err)
	}

	if result.WorkerID != "worker-001" {
		t.Errorf("Expected worker-001, got %s", result.WorkerID)
	}
	if result.Status != StreamStatusStarting {
		t.Errorf("Expected status 'starting', got '%s'", result.Status)
	}

	// Verify worker channel count
	worker, _ := registry.GetWorker("worker-001")
	if worker.CurrentChannels != 1 {
		t.Errorf("Expected 1 current channel, got %d", worker.CurrentChannels)
	}
}

func TestRegistry_ReleaseStream(t *testing.T) {
	cfg := Config{
		MaxWorkers:        10,
		HeartbeatInterval: time.Second,
		HeartbeatTimeout:  3 * time.Second,
	}
	registry := NewRegistry(cfg)
	defer registry.Close()

	// Register worker and assign stream
	req := &RegisterRequest{
		ID:          "worker-001",
		Name:        "Test Worker",
		MaxChannels: 8,
	}
	registry.Register(req)

	registry.AssignStream("worker-001", &StreamAssignment{
		ID:       "stream-001",
		CameraID: "cam-001",
	})

	// Release stream
	err := registry.ReleaseStream("stream-001")
	if err != nil {
		t.Fatalf("ReleaseStream failed: %v", err)
	}

	// Verify stream is gone
	_, err = registry.GetAssignment("stream-001")
	if err != ErrStreamNotFound {
		t.Errorf("Expected ErrStreamNotFound, got %v", err)
	}

	// Verify worker channel count
	worker, _ := registry.GetWorker("worker-001")
	if worker.CurrentChannels != 0 {
		t.Errorf("Expected 0 current channels, got %d", worker.CurrentChannels)
	}
}

func TestRegistry_Cleanup(t *testing.T) {
	cfg := Config{
		MaxWorkers:        10,
		HeartbeatInterval: 100 * time.Millisecond,
		HeartbeatTimeout:  200 * time.Millisecond,
	}
	registry := NewRegistry(cfg)
	ctx, cancel := context.WithCancel(context.Background())
	registry.StartCleanup(ctx)
	defer cancel()

	// Register worker
	req := &RegisterRequest{
		ID:   "worker-001",
		Name: "Test Worker",
		IP:   "192.168.1.100",
		Port: 9181,
	}
	registry.Register(req)

	// Wait for cleanup interval
	time.Sleep(300 * time.Millisecond)

	// Verify worker is marked offline
	worker, _ := registry.GetWorker("worker-001")
	if worker.Status != StatusOffline {
		t.Errorf("Expected status 'offline', got '%s'", worker.Status)
	}
}
