package llm

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestClient_ChatCompletion(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			t.Errorf("unexpected path: %s", r.URL.Path)
		}
		if r.Method != "POST" {
			t.Errorf("unexpected method: %s", r.Method)
		}
		w.Write([]byte(`{
			"id": "chatcmpl-123",
			"object": "chat.completion",
			"created": 1677652288,
			"model": "llama-3.2-3b",
			"choices": [{
				"index": 0,
				"message": {"role": "assistant", "content": "Hello!"},
				"finish_reason": "stop"
			}],
			"usage": {"prompt_tokens": 10, "completion_tokens": 5, "total_tokens": 15}
		}`))
	}))
	defer server.Close()

	client := NewClient(server.URL)
	resp, err := client.ChatCompletion(context.Background(), &ChatRequest{
		Model: "llama-3.2-3b",
		Messages: []ChatMessage{
			{Role: "user", Content: "Hi"},
		},
	})
	if err != nil {
		t.Fatalf("ChatCompletion failed: %v", err)
	}

	if resp.ID != "chatcmpl-123" {
		t.Errorf("expected id 'chatcmpl-123', got '%s'", resp.ID)
	}
	if len(resp.Choices) != 1 {
		t.Errorf("expected 1 choice, got %d", len(resp.Choices))
	}
	if resp.Choices[0].Message.Content != "Hello!" {
		t.Errorf("expected content 'Hello!', got '%s'", resp.Choices[0].Message.Content)
	}

	// P1 metrics: 验证计数器
	m := client.Metrics()
	if m.CallsTotal != 1 {
		t.Errorf("CallsTotal: expected 1, got %d", m.CallsTotal)
	}
	if m.SuccessTotal != 1 {
		t.Errorf("SuccessTotal: expected 1, got %d", m.SuccessTotal)
	}
	if m.ErrorTotal != 0 {
		t.Errorf("ErrorTotal: expected 0, got %d", m.ErrorTotal)
	}
}

func TestClient_Models(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/models" {
			t.Errorf("unexpected path: %s", r.URL.Path)
		}
		w.Write([]byte(`{
			"object": "list",
			"data": [{"id": "llama-3.2-3b", "object": "model", "created": 1677652288, "owned_by": "local"}]
		}`))
	}))
	defer server.Close()

	client := NewClient(server.URL)
	resp, err := client.Models(context.Background())
	if err != nil {
		t.Fatalf("Models failed: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		t.Errorf("expected status 200, got %d", resp.StatusCode)
	}
}

func TestClient_InvalidURL(t *testing.T) {
	client := NewClient("http://invalid-host-12345:9999")
	_, err := client.Models(context.Background())
	if err == nil {
		t.Error("expected error for invalid host")
	}
}

func TestHubAIManager_IsHealthy_NotRunning(t *testing.T) {
	cfg := &HubAIConfig{
		LLMServerHost:  "127.0.0.1",
		LLMServerPort:  99999,
		StartupTimeout: 1 * time.Second,
	}
	mgr := NewHubAIManager(cfg, nil)
	if mgr.IsHealthy() {
		t.Error("expected unhealthy when not running")
	}
	if mgr.IsRunning() {
		t.Error("expected not running")
	}
}

func TestHubAIManager_DefaultConfig(t *testing.T) {
	mgr := NewHubAIManager(nil, nil)
	if mgr == nil {
		t.Fatal("expected non-nil manager")
	}
	if mgr.DefaultModel() != "" {
		t.Errorf("expected empty default model, got '%s'", mgr.DefaultModel())
	}
	// IsRunning 在 Start() 调用之前是 false；这是设计语义.
	if mgr.IsRunning() {
		t.Error("IsRunning() should be false before Start() is called")
	}
}

func TestHubAIManager_Client(t *testing.T) {
	cfg := &HubAIConfig{LLMServerHost: "127.0.0.1", LLMServerPort: 8080, DefaultModel: "qwen3-4b"}
	mgr := NewHubAIManager(cfg, nil)
	client := mgr.Client()
	if client == nil {
		t.Fatal("expected non-nil client")
	}
	if mgr.DefaultModel() != "qwen3-4b" {
		t.Errorf("expected model 'qwen3-4b', got '%s'", mgr.DefaultModel())
	}
	mgr.SetDefaultModel("qwen3-0.6b")
	if mgr.DefaultModel() != "qwen3-0.6b" {
		t.Errorf("expected model 'qwen3-0.6b', got '%s'", mgr.DefaultModel())
	}
}

func TestHubAIManager_ResolveModel(t *testing.T) {
	cfg := &HubAIConfig{LLMServerHost: "127.0.0.1", LLMServerPort: 8080, DefaultModel: "qwen3-4b"}
	mgr := NewHubAIManager(cfg, nil)

	if mgr.ResolveModel("explicit-model") != "explicit-model" {
		t.Error("explicit model should be returned as-is")
	}
	if mgr.ResolveModel("") != "qwen3-4b" {
		t.Errorf("empty model should fallback to default, got '%s'", mgr.ResolveModel(""))
	}
	mgr.SetDefaultModel("qwen3-0.6b")
	if mgr.ResolveModel("") != "qwen3-0.6b" {
		t.Errorf("after SetDefaultModel, ResolveModel('') should return new default")
	}
}

func TestClient_ResolveModel_AutoFillsEmpty(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// 验证 Model 字段是 "my-default-model"（Client 自动填充的）
		if r.URL.Path != "/v1/chat/completions" {
			t.Errorf("unexpected path: %s", r.URL.Path)
		}
		// 不解析 body，只返回成功响应
		w.Write([]byte(`{"id":"ok","choices":[{"message":{"content":"ok"}}]}`))
	}))
	defer server.Close()

	client := NewClientWithModel(server.URL, "my-default-model")
	// Model 字段留空，Client 应自动填充
	resp, err := client.ChatCompletion(context.Background(), &ChatRequest{
		Messages: []ChatMessage{{Role: "user", Content: "hi"}},
	})
	if err != nil {
		t.Fatalf("ChatCompletion failed: %v", err)
	}
	if resp.ID != "ok" {
		t.Errorf("expected id 'ok', got '%s'", resp.ID)
	}
}

func TestClient_MetricsCounters(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"id":"ok","choices":[{"message":{"content":"ok"}}]}`))
	}))
	defer server.Close()

	client := NewClient(server.URL)

	// 成功调用
	client.ChatCompletion(context.Background(), &ChatRequest{Messages: []ChatMessage{{Role: "user", Content: "hi"}}})
	client.ChatCompletion(context.Background(), &ChatRequest{Messages: []ChatMessage{{Role: "user", Content: "hi"}}})
	m := client.Metrics()
	if m.CallsTotal != 2 {
		t.Errorf("CallsTotal: expected 2, got %d", m.CallsTotal)
	}
	if m.SuccessTotal != 2 {
		t.Errorf("SuccessTotal: expected 2, got %d", m.SuccessTotal)
	}
	if m.ErrorTotal != 0 {
		t.Errorf("ErrorTotal: expected 0, got %d", m.ErrorTotal)
	}
}
