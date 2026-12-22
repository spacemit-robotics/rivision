/*
 *------------------------------------------------------------------------------
 * P3-H (2026-10-16) Chat 维度指标收集器.
 *
 * 客观依据: handlers.go DebugMetrics 注释明确"全维度指标 (PreRouter + Chat + Alerts + SmartTips + Sessions)".
 *   pre_router_metrics.go 已有 PreRouter 维度 (chat 包内部全局单例).
 *   本文件 = chat 包内部 Chat 维度计数器 (路由命中/消息计数/agent 调用/error).
 *   api/metrics.go 会聚合调用这两个 Snapshot.
 *
 * 设计: atomic, 无锁, 全局单例, 同 pre_router_metrics.go 模式.
 * 暴露: ChatGlobal() 返回 *ChatMetrics; Snapshot() 返回可序列化快照.
 *------------------------------------------------------------------------------
 */

package chat

import (
	"sync"
	"sync/atomic"
)

// ChatMetrics 是 Chat 路由 + Agent 调用 维度的计数器.
//
// 关键指标:
//   - requestsTotal:  /agent/chat 总请求数
//   - streamSuccess:  流式正常结束数
//   - streamErrors:   流式异常数 (LLM/parser/internal)
//   - agentCalls:     实际调 agent (plugin) 的次数 (排除 chitchat/fallthrough)
//   - messagesIn:     用户消息累计 (按 session 维度)
//   - messagesOut:    AI 回复累计
//   - avgLatencyMs*10: 平均延迟 * 10 存 uint64 (避免浮点 atomic)
type ChatMetrics struct {
	requestsTotal atomic.Int64
	streamSuccess atomic.Int64
	streamErrors  atomic.Int64
	agentCalls    atomic.Int64
	messagesIn    atomic.Int64
	messagesOut   atomic.Int64
	latencySumX10 atomic.Uint64 // sum(ms) * 10
	latencyCount  atomic.Int64
}

var (
	globalChatMetrics     *ChatMetrics
	globalChatMetricsOnce sync.Once
)

// ChatGlobal 返回 Chat 维度指标单例.
func ChatGlobal() *ChatMetrics {
	globalChatMetricsOnce.Do(func() {
		globalChatMetrics = &ChatMetrics{}
	})
	return globalChatMetrics
}

// RecordRequest 记录 /agent/chat 请求到达.
func (m *ChatMetrics) RecordRequest() {
	m.requestsTotal.Add(1)
}

// RecordStreamSuccess 记录流式完成.
func (m *ChatMetrics) RecordStreamSuccess(latencyMs int64) {
	m.streamSuccess.Add(1)
	if latencyMs > 0 {
		m.latencySumX10.Add(uint64(latencyMs) * 10)
		m.latencyCount.Add(1)
	}
}

// RecordStreamError 记录流式异常.
func (m *ChatMetrics) RecordStreamError() {
	m.streamErrors.Add(1)
}

// RecordAgentCall 记录实际调 agent.
func (m *ChatMetrics) RecordAgentCall() {
	m.agentCalls.Add(1)
}

// RecordMessageIn 记录用户消息 +1.
func (m *ChatMetrics) RecordMessageIn() {
	m.messagesIn.Add(1)
}

// RecordMessageOut 记录 AI 回复 +1.
func (m *ChatMetrics) RecordMessageOut() {
	m.messagesOut.Add(1)
}

// ChatMetricsSnapshot 序列化快照.
type ChatMetricsSnapshot struct {
	RequestsTotal int64   `json:"requests_total"`
	StreamSuccess int64   `json:"stream_success"`
	StreamErrors  int64   `json:"stream_errors"`
	AgentCalls    int64   `json:"agent_calls"`
	MessagesIn    int64   `json:"messages_in"`
	MessagesOut   int64   `json:"messages_out"`
	AvgLatencyMs  float64 `json:"avg_latency_ms"`
	SuccessRate   float64 `json:"success_rate"`
	ErrorRate     float64 `json:"error_rate"`
}

// Snapshot 返回 Chat 维度的快照 + 衍生指标.
func (m *ChatMetrics) Snapshot() ChatMetricsSnapshot {
	total := m.requestsTotal.Load()
	success := m.streamSuccess.Load()
	errs := m.streamErrors.Load()
	snap := ChatMetricsSnapshot{
		RequestsTotal: total,
		StreamSuccess: success,
		StreamErrors:  errs,
		AgentCalls:    m.agentCalls.Load(),
		MessagesIn:    m.messagesIn.Load(),
		MessagesOut:   m.messagesOut.Load(),
	}
	if cnt := m.latencyCount.Load(); cnt > 0 {
		snap.AvgLatencyMs = float64(m.latencySumX10.Load()) / 10.0 / float64(cnt)
	}
	if total > 0 {
		snap.SuccessRate = float64(success) / float64(total)
		snap.ErrorRate = float64(errs) / float64(total)
	}
	return snap
}
