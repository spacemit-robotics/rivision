/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    agenttest.go
 * @Brief     :    Shared test helpers for Agent unit tests.
 *                  Provides event collection, sequence assertion, and
 *                  payload extraction utilities used across all 17 Agent tests.
 * @History   :
 *    2026-10-13 Initial: P0 test infrastructure for all 17 Agents
 *------------------------------------------------------------------------------
 */

// Package agenttest provides shared test helpers for Agent unit tests.
//
// 目标:
//   - 统一事件消费 + 序列断言 (替代 17 个测试文件重复 boilerplate)
//   - 提供 Mock 工厂 (AlertDAO / CameraDAO / LLM / WorkerRegistry)
//   - 提供 Fixture 数据 (sample events, alerts, cameras)
//
// 设计原则:
//   - 不依赖具体实现 (避免循环依赖)
//   - timeout-based 同步消费, 防止 goroutine 死锁导致测试 hang
//   - 所有断言失败时 t.Helper() + 详细错误信息
package agenttest

import (
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/rivision/rivision_hub/hub_app/internal/agent"
)

// =============================================================================
// Event Collection
// =============================================================================

// CollectEvents 同步消费 channel 直到 close 或 timeout.
//
// 用法:
//
//	events, err := myAgent.Run(ctx, args, session)
//	if err != nil { t.Fatal(err) }
//	got := agenttest.CollectEvents(t, events, 2*time.Second)
//
// 设计: timeout 防止 Run 内部 goroutine 死锁 (ctx 未取消 / channel 未 close).
// 推荐 timeout >= 预期最大执行时间.
func CollectEvents(t *testing.T, ch <-chan *agent.AgentEvent, timeout time.Duration) []*agent.AgentEvent {
	t.Helper()
	if timeout <= 0 {
		timeout = 3 * time.Second
	}
	var events []*agent.AgentEvent
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	for {
		select {
		case ev, ok := <-ch:
			if !ok {
				return events
			}
			events = append(events, ev)
		case <-timer.C:
			t.Fatalf("CollectEvents: timeout after %v, got %d events: %s",
				timeout, len(events), eventTypeList(events))
		}
	}
}

// eventTypeList 用于错误信息
func eventTypeList(events []*agent.AgentEvent) string {
	out := make([]string, len(events))
	for i, e := range events {
		out[i] = e.Type
	}
	return formatList(out)
}

func formatList(s []string) string {
	if len(s) == 0 {
		return "[]"
	}
	s2 := make([]string, len(s))
	for i, v := range s {
		s2[i] = `"` + v + `"`
	}
	return "[" + joinComma(s2) + "]"
}

func joinComma(s []string) string {
	if len(s) == 0 {
		return ""
	}
	out := s[0]
	for _, v := range s[1:] {
		out += ", " + v
	}
	return out
}

// =============================================================================
// Sequence Assertions
// =============================================================================

// AssertEventSequence 断言事件类型序列完全匹配 expected.
//
// 用法:
//
//	agenttest.AssertEventSequence(t, got,
//	    "agent_start", "progress:20", "data:search_results",
//	    "text_delta", "progress:100", "agent_end",
//	)
//
// 支持简写 (仅类型) 和完整写法 (类型:细节), 匹配时仅校验类型部分.
// 长度不一致或任一位置类型不匹配都会 fail.
func AssertEventSequence(t *testing.T, events []*agent.AgentEvent, expected ...string) {
	t.Helper()
	if len(events) != len(expected) {
		t.Fatalf("event count mismatch:\n  got:  %d %s\n  want: %d %s",
			len(events), eventTypeList(events), len(expected), formatList(expected))
	}
	for i, e := range events {
		gotType := e.Type
		wantType := splitType(expected[i])
		if gotType != wantType {
			t.Errorf("event[%d] type mismatch: got %q, want %q\n  full sequence: %s",
				i, gotType, wantType, eventTypeList(events))
		}
	}
}

// AssertEventPrefix 断言事件序列以 expected 为前缀 (允许后续事件).
//
// 用法: 验证 agent 必发 start → end, 中间内容不固定.
func AssertEventPrefix(t *testing.T, events []*agent.AgentEvent, expected ...string) {
	t.Helper()
	if len(events) < len(expected) {
		t.Fatalf("event count < prefix length: got %d, want prefix len %d\n  got:  %s\n  prefix: %s",
			len(events), len(expected), eventTypeList(events), formatList(expected))
	}
	for i, want := range expected {
		gotType := events[i].Type
		wantType := splitType(want)
		if gotType != wantType {
			t.Errorf("event[%d] type mismatch: got %q, want %q", i, gotType, wantType)
		}
	}
}

// AssertEventContains 断言事件序列中至少出现一次 eventType.
func AssertEventContains(t *testing.T, events []*agent.AgentEvent, eventType string) {
	t.Helper()
	for _, e := range events {
		if e.Type == eventType {
			return
		}
	}
	t.Errorf("event type %q not found in sequence: %s", eventType, eventTypeList(events))
}

// AssertNoEvent 断言事件序列中**不**应出现 eventType.
//
// 用法: 验证错误路径下没有 data 事件.
func AssertNoEvent(t *testing.T, events []*agent.AgentEvent, eventType string) {
	t.Helper()
	for _, e := range events {
		if e.Type == eventType {
			t.Errorf("unexpected event type %q at index; full sequence: %s",
				eventType, eventTypeList(events))
			return
		}
	}
}

// splitType 解析 "type:detail" 格式, 返回 "type"
func splitType(s string) string {
	for i := 0; i < len(s); i++ {
		if s[i] == ':' {
			return s[:i]
		}
	}
	return s
}

// =============================================================================
// Payload Extraction
// =============================================================================

// FindDataPayload 提取 EventData 中指定 dataType 的 payload.
//
// Agent 发 data 事件通常这样:
//
//	events <- agent.NewDataEvent(name, "search_results", map[string]any{...})
//
// 所以 payload 结构是 {type: "search_results", data: {...}},
// 本函数返回 data 字段.
func FindDataPayload(t *testing.T, events []*agent.AgentEvent, dataType string) any {
	t.Helper()
	for _, e := range events {
		if e.Type != agent.EventData {
			continue
		}
		if typ, ok := e.Payload["type"].(string); ok && typ == dataType {
			return e.Payload["data"]
		}
	}
	t.Fatalf("data event with type=%q not found; events: %s", dataType, eventTypeList(events))
	return nil
}

// FindActionPayload 提取 EventAction 的 payload (label, type, action_type, payload).
func FindActionPayload(t *testing.T, events []*agent.AgentEvent, label string) map[string]any {
	t.Helper()
	for _, e := range events {
		if e.Type != agent.EventAction {
			continue
		}
		if e.Payload["label"] == label {
			return e.Payload
		}
	}
	t.Fatalf("action event with label=%q not found; events: %s", label, eventTypeList(events))
	return nil
}

// FindTextDelta 返回所有 text_delta 累积的文本.
//
// Agent 可能发多个 text_delta, 前端会拼接显示. 测试中通常需要看完整内容.
func FindTextDelta(t *testing.T, events []*agent.AgentEvent) string {
	t.Helper()
	var sb string
	for _, e := range events {
		if e.Type == agent.EventTextDelta {
			if s, ok := e.Payload["text"].(string); ok {
				sb += s
			}
		}
	}
	return sb
}

// FindErrorEvent 查找第一个 error 事件, 返回其 error 字符串.
//
// 匹配 EventAgentError 和 EventError 两种.
func FindErrorEvent(t *testing.T, events []*agent.AgentEvent) string {
	t.Helper()
	for _, e := range events {
		if e.Type == agent.EventAgentError || e.Type == agent.EventError {
			if errStr, ok := e.Payload["error"].(string); ok {
				return errStr
			}
		}
	}
	t.Fatalf("no error event found; events: %s", eventTypeList(events))
	return ""
}

// =============================================================================
// Structural Assertions
// =============================================================================

// AssertMapHasKeys 断言 map 包含所有 keys.
func AssertMapHasKeys(t *testing.T, m map[string]any, keys ...string) {
	t.Helper()
	for _, k := range keys {
		if _, ok := m[k]; !ok {
			keys2 := make([]string, 0, len(m))
			for k2 := range m {
				keys2 = append(keys2, k2)
			}
			t.Errorf("map missing key %q; actual keys: %v", k, keys2)
		}
	}
}

// AssertEqual 通用 equal 断言 (使用 reflect.DeepEqual).
func AssertEqual(t *testing.T, got, want any) {
	t.Helper()
	if !reflect.DeepEqual(got, want) {
		t.Errorf("not equal:\n  got:  %v (%T)\n  want: %v (%T)", got, got, want, want)
	}
}

// AssertTrue 断言 cond 为 true, 否则 fail 带 msg.
func AssertTrue(t *testing.T, cond bool, msg string) {
	t.Helper()
	if !cond {
		t.Error(msg)
	}
}

// AssertStringContains 断言 s 包含 substr.
func AssertStringContains(t *testing.T, s, substr string) {
	t.Helper()
	if !containsString(s, substr) {
		t.Errorf("string %q does not contain %q", s, substr)
	}
}

func containsString(s, substr string) bool {
	if len(substr) == 0 {
		return true
	}
	for i := 0; i+len(substr) <= len(s); i++ {
		if s[i:i+len(substr)] == substr {
			return true
		}
	}
	return false
}

// =============================================================================
// Session Helpers
// =============================================================================

// NewTestSession 构造一个标准测试 session.
//
// 默认 CameraIDs 为空, TimeRange 为过去 1 小时.
func NewTestSession(id, userID string) *agent.Session {
	now := time.Now().Unix()
	return &agent.Session{
		ID:        id,
		UserID:    userID,
		CameraIDs: nil,
		TimeRange: &agent.TimeRange{Start: now - 3600, End: now},
		Metadata:  make(map[string]any),
		StartedAt: time.Now().UTC(),
	}
}

// NewEmptySession 不带 TimeRange (用于测试默认行为).
func NewEmptySession(id, userID string) *agent.Session {
	return &agent.Session{
		ID:        id,
		UserID:    userID,
		Metadata:  make(map[string]any),
		StartedAt: time.Now().UTC(),
	}
}

// =============================================================================
// Async Safety Helper
// =============================================================================

// RunConcurrent 并发执行 fn 多次, 等待全部完成, 用于 race condition 测试.
func RunConcurrent(t *testing.T, n int, fn func(i int)) {
	t.Helper()
	var wg sync.WaitGroup
	wg.Add(n)
	for i := 0; i < n; i++ {
		go func(idx int) {
			defer wg.Done()
			fn(idx)
		}(i)
	}
	wg.Wait()
}
