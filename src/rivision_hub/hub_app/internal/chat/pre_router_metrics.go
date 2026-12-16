/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    pre_router_metrics.go
 * @Brief     :    PreRouter 内存指标收集器 (P2 改进项).
 *                  记录: rule hit / LLM hit / fallthrough / context overflow
 *                  原因: PreRouter 是用户感知最强的组件, 必须可观测.
 *                  后续可对接 Prometheus (用 Counter/Gauge 包装即可).
 *
 *                  关键指标:
 *                    - PreRouterRuleHit: 规则层命中次数
 *                    - PreRouterLLMHit: LLM 兜底层命中次数
 *                    - PreRouterFallthrough: 无命中 (走 ChatRouter 软路径)
 *                    - PreRouterUserMention: @mention 跳过次数
 *                    - PreRouterContextOverflow: history 超限后 rebuild 的次数
 *                    - PreRouterConfidenceDistribution: confidence 分布 (sum/count, 后续可计算平均)
 *------------------------------------------------------------------------------
 */

package chat

import (
	"sync"
	"sync/atomic"
)

// PreRouterMetrics 是 PreRouter + ChatRouter 的关键计数器.
// 用 atomic 实现, 无锁, 高并发安全.
//
// 用法: 在 PreRouter.Route() 和 router.runChat() 关键点 increment.
//
//	通过 /api/v1/debug/pre_router_metrics (admin 接口) 暴露.
type PreRouterMetrics struct {
	ruleHit        atomic.Int64
	llmHit         atomic.Int64
	fellthrough    atomic.Int64
	userMention    atomic.Int64
	chitchatNoCall atomic.Int64

	// context overflow 恢复 (buildMessagesMinimal 调用次数)
	contextOverflowDetected atomic.Int64
	contextOverflowRetryOK  atomic.Int64
	contextOverflowRetryFai atomic.Int64

	// ★ P1 FIX (2026-10-21, budget_guard):
	//   主动预算降级 (applyBudgetGuard).
	//   - budgetGuardSoftPath: 切到软路径次数 (fallthrough 路径超预算)
	//   - budgetGuardRejected: 拒绝调用次数 (forceAgent 模式超预算, 异常)
	budgetGuardSoftPath atomic.Int64
	budgetGuardRejected atomic.Int64

	// confidence 分布 (用于未来计算 p50/p90)
	confidenceSum   atomic.Uint64 // sum * 1000, 避免浮点 atomic
	confidenceCount atomic.Int64

	// SSE intent 事件发出次数
	intentEventsEmitted atomic.Int64
}

var (
	globalPreRouterMetrics     *PreRouterMetrics
	globalPreRouterMetricsOnce sync.Once
)

// GlobalPreRouterMetrics 返回全局单例.
func GlobalPreRouterMetrics() *PreRouterMetrics {
	globalPreRouterMetricsOnce.Do(func() {
		globalPreRouterMetrics = &PreRouterMetrics{}
	})
	return globalPreRouterMetrics
}

// RecordRuleHit 记录规则层命中.
func (m *PreRouterMetrics) RecordRuleHit(confidence float64) {
	m.ruleHit.Add(1)
	if confidence > 0 {
		m.confidenceSum.Add(uint64(confidence * 1000))
		m.confidenceCount.Add(1)
	}
}

// RecordLLMHit 记录 LLM 兜底层命中.
func (m *PreRouterMetrics) RecordLLMHit(confidence float64) {
	m.llmHit.Add(1)
	if confidence > 0 {
		m.confidenceSum.Add(uint64(confidence * 1000))
		m.confidenceCount.Add(1)
	}
}

// RecordFallthrough 记录无命中 (走 ChatRouter 软路径).
func (m *PreRouterMetrics) RecordFallthrough() {
	m.fellthrough.Add(1)
}

// RecordUserMention 记录 @mention 跳过.
func (m *PreRouterMetrics) RecordUserMention() {
	m.userMention.Add(1)
}

// RecordChitchat 记录 chitchat 识别 (不调 agent).
func (m *PreRouterMetrics) RecordChitchat() {
	m.chitchatNoCall.Add(1)
}

// RecordContextOverflow 记录 context overflow 检测到.
func (m *PreRouterMetrics) RecordContextOverflow() {
	m.contextOverflowDetected.Add(1)
}

// RecordContextOverflowRetryOK 记录 overflow 重试成功.
func (m *PreRouterMetrics) RecordContextOverflowRetryOK() {
	m.contextOverflowRetryOK.Add(1)
}

// RecordContextOverflowRetryFail 记录 overflow 重试仍失败.
func (m *PreRouterMetrics) RecordContextOverflowRetryFail() {
	m.contextOverflowRetryFai.Add(1)
}

// RecordBudgetGuardSoftPath 记录主动预算降级到软路径 (P1).
func (m *PreRouterMetrics) RecordBudgetGuardSoftPath() {
	m.budgetGuardSoftPath.Add(1)
}

// RecordBudgetGuardRejected 记录主动预算拒绝 (P1).
func (m *PreRouterMetrics) RecordBudgetGuardRejected() {
	m.budgetGuardRejected.Add(1)
}

// RecordIntentEventEmitted 记录 SSE intent 事件发出.
func (m *PreRouterMetrics) RecordIntentEventEmitted() {
	m.intentEventsEmitted.Add(1)
}

// Snapshot 是指标快照, 用于序列化到 JSON.
type PreRouterMetricsSnapshot struct {
	RuleHits                 int64   `json:"rule_hits"`
	LLMHits                  int64   `json:"llm_hits"`
	Fallthroughs             int64   `json:"fallthroughs"`
	UserMentions             int64   `json:"user_mentions"`
	ChitchatNoCalls          int64   `json:"chitchat_no_calls"`
	TotalRequests            int64   `json:"total_requests"`
	ContextOverflowDetected  int64   `json:"context_overflow_detected"`
	ContextOverflowRetryOK   int64   `json:"context_overflow_retry_ok"`
	ContextOverflowRetryFail int64   `json:"context_overflow_retry_fail"`
	BudgetGuardSoftPath      int64   `json:"budget_guard_soft_path"` // P1: 主动降级到软路径次数
	BudgetGuardRejected      int64   `json:"budget_guard_rejected"`  // P1: 主动拒绝次数
	IntentEventsEmitted      int64   `json:"intent_events_emitted"`
	AvgConfidence            float64 `json:"avg_confidence"`
	RuleHitRate              float64 `json:"rule_hit_rate"`
	LLMHitRate               float64 `json:"llm_hit_rate"`
	FallthroughRate          float64 `json:"fallthrough_rate"`
}

// Snapshot 返回当前所有计数器的快照 + 衍生指标 (命中率等).
func (m *PreRouterMetrics) Snapshot() PreRouterMetricsSnapshot {
	total := m.ruleHit.Load() + m.llmHit.Load() + m.fellthrough.Load() + m.userMention.Load() + m.chitchatNoCall.Load()
	snap := PreRouterMetricsSnapshot{
		RuleHits:                 m.ruleHit.Load(),
		LLMHits:                  m.llmHit.Load(),
		Fallthroughs:             m.fellthrough.Load(),
		UserMentions:             m.userMention.Load(),
		ChitchatNoCalls:          m.chitchatNoCall.Load(),
		TotalRequests:            total,
		ContextOverflowDetected:  m.contextOverflowDetected.Load(),
		ContextOverflowRetryOK:   m.contextOverflowRetryOK.Load(),
		ContextOverflowRetryFail: m.contextOverflowRetryFai.Load(),
		BudgetGuardSoftPath:      m.budgetGuardSoftPath.Load(),
		BudgetGuardRejected:      m.budgetGuardRejected.Load(),
		IntentEventsEmitted:      m.intentEventsEmitted.Load(),
	}
	if confCount := m.confidenceCount.Load(); confCount > 0 {
		snap.AvgConfidence = float64(m.confidenceSum.Load()) / 1000.0 / float64(confCount)
	}
	if total > 0 {
		snap.RuleHitRate = float64(snap.RuleHits) / float64(total)
		snap.LLMHitRate = float64(snap.LLMHits) / float64(total)
		snap.FallthroughRate = float64(snap.Fallthroughs) / float64(total)
	}
	return snap
}

// Reset 清空所有计数器 (测试用).
func (m *PreRouterMetrics) Reset() {
	m.ruleHit.Store(0)
	m.llmHit.Store(0)
	m.fellthrough.Store(0)
	m.userMention.Store(0)
	m.chitchatNoCall.Store(0)
	m.contextOverflowDetected.Store(0)
	m.contextOverflowRetryOK.Store(0)
	m.contextOverflowRetryFai.Store(0)
	m.confidenceSum.Store(0)
	m.confidenceCount.Store(0)
	m.intentEventsEmitted.Store(0)
}
