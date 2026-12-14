/*
 *------------------------------------------------------------------------------
 * P3-H (2026-10-16) 统一可观测性聚合.
 *
 * 客观依据: handlers.go DebugMetrics 注释明确"全维度指标
 *   (PreRouter + Chat + Alerts + SmartTips + Sessions)".
 *   各维度数据源:
 *     - PreRouter:   chat.GlobalPreRouterMetrics().Snapshot()
 *     - Chat:        chat.ChatGlobal().Snapshot()
 *     - Alerts:      alertH.GetStats 实时查 DAO     (api/alerts.go)
 *     - SmartTips:   tipsH 内部 tipsStore atomic   (api/tips_api.go)
 *     - Sessions:    chatSessionH.GetSessionStats   (api/session_api.go)
 *
 * 设计: 聚合 = 一次性调用各数据源 Snapshot/Stats, 拼装成单一 JSON.
 *   性能: 全 atomic + 单次 DAO 查询, < 5ms.
 *   端点: GET /api/v1/debug/metrics
 *------------------------------------------------------------------------------
 */

package api

import (
	"net/http"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/rivision/rivision_hub/hub_app/internal/chat"
)

// MetricsSnapshot 是 /api/v1/debug/metrics 返回的统一结构.
//
// 字段命名 = 各维度 Snapshot 字段直接嵌套, 前端 / 监控系统可按维度解析.
type MetricsSnapshot struct {
	GeneratedAt time.Time                     `json:"generated_at"`
	UptimeSec   int64                         `json:"uptime_sec"`
	PreRouter   chat.PreRouterMetricsSnapshot `json:"pre_router"`
	Chat        chat.ChatMetricsSnapshot      `json:"chat"`
	Alerts      AlertsSnapshot                `json:"alerts"`
	SmartTips   SmartTipsSnapshot             `json:"smart_tips"`
	Sessions    SessionsSnapshot              `json:"sessions"`
}

// AlertsSnapshot = 告警维度 (从 alertDAO 实时聚合).
type AlertsSnapshot struct {
	Total        int64            `json:"total"`
	Open         int64            `json:"open"`
	Acknowledged int64            `json:"acknowledged"`
	Resolved     int64            `json:"resolved"`
	ByLevel      map[string]int64 `json:"by_level"` // critical/high/medium/low
}

// SmartTipsSnapshot = 智能提示维度 (tipsStore atomic).
type SmartTipsSnapshot struct {
	Pushed      int64 `json:"pushed"`
	Read        int64 `json:"read"`
	Acted       int64 `json:"acted"`
	Dismissed   int64 `json:"dismissed"`
	Evicted     int64 `json:"evicted"`
	CurrentSize int   `json:"current_size"`
	UnreadCount int   `json:"unread_count"`
}

// SessionsSnapshot = 会话维度 (从 chatSessionH 实时聚合).
type SessionsSnapshot struct {
	Total         int64   `json:"total"`
	ActiveToday   int64   `json:"active_today"`
	TotalMessages int64   `json:"total_messages"`
	AvgPerSession float64 `json:"avg_messages_per_session"`
}

// MetricsProvider 聚合各维度数据源.
//
//	TipsStore 必填 (SmartTips 维度从 store 拿 atomic + 内存 size)
//	其余 4 个维度的 fn 注入为可选, nil 时该字段返回零值, 端点不报错.
//	原因: server.go 构造时 ChatSession/AlertDAO 可能尚未初始化 (e.g. 数据库连接失败),
//	      nil 容忍保证 debug 端点始终可用.
type MetricsProvider struct {
	StartedAt      time.Time
	TipsStore      *tipsStore
	AlertStatsFn   func() AlertsSnapshot
	SessionStatsFn func() SessionsSnapshot
}

// NewMetricsProvider 构造聚合器.
func NewMetricsProvider(tipsStore *tipsStore) *MetricsProvider {
	return &MetricsProvider{
		StartedAt: time.Now(),
		TipsStore: tipsStore,
	}
}

// SetAlertStatsFn 由 server.go 注入 alertDAO 实时聚合.
func (p *MetricsProvider) SetAlertStatsFn(fn func() AlertsSnapshot) {
	p.AlertStatsFn = fn
}

// SetSessionStatsFn 由 server.go 注入 chatSessionH 实时聚合.
func (p *MetricsProvider) SetSessionStatsFn(fn func() SessionsSnapshot) {
	p.SessionStatsFn = fn
}

// Snapshot 一次性聚合 5 维度快照.
func (p *MetricsProvider) Snapshot() MetricsSnapshot {
	snap := MetricsSnapshot{
		GeneratedAt: time.Now(),
		UptimeSec:   int64(time.Since(p.StartedAt).Seconds()),
	}

	// PreRouter: chat 包全局单例 Snapshot (zero-alloc)
	snap.PreRouter = chat.GlobalPreRouterMetrics().Snapshot()

	// Chat: chat 包全局单例 Snapshot
	snap.Chat = chat.ChatGlobal().Snapshot()

	// Alerts: 实时 DAO 聚合 (nil-safe)
	if p.AlertStatsFn != nil {
		snap.Alerts = p.AlertStatsFn()
	}

	// SmartTips: tipsStore atomic + 内存 size (零分配 atomic 读 + 一次 RLock)
	if p.TipsStore != nil {
		p.TipsStore.mu.RLock()
		unread := 0
		for _, t := range p.TipsStore.tips {
			if t.Status == "unread" {
				unread++
			}
		}
		size := len(p.TipsStore.tips)
		p.TipsStore.mu.RUnlock()
		snap.SmartTips = SmartTipsSnapshot{
			Pushed:      p.TipsStore.pushedTotal.Load(),
			Read:        p.TipsStore.readTotal.Load(),
			Acted:       p.TipsStore.actedTotal.Load(),
			Dismissed:   p.TipsStore.dismissedTotal.Load(),
			Evicted:     p.TipsStore.evictedTotal.Load(),
			CurrentSize: size,
			UnreadCount: unread,
		}
	}

	// Sessions: nil-safe
	if p.SessionStatsFn != nil {
		snap.Sessions = p.SessionStatsFn()
	}

	return snap
}

// DebugMetrics GET /api/v1/debug/metrics
//
// ★ P3-H (2026-10-16) 统一可观测性:
//
//	聚合 PreRouter + Chat + Alerts + SmartTips + Sessions 5 维度.
//	性能: 全 atomic + 单次 DAO 查询, < 5ms.
//	用途: 开发调试 / 健康探查 / 替代 Prometheus (单机部署无需引入 Prom server).
func (p *MetricsProvider) DebugMetrics(c *gin.Context) {
	c.JSON(http.StatusOK, p.Snapshot())
}

// DebugPreRouterMetrics GET /api/v1/debug/pre_router_metrics
//
// ★ P3-H (2026-10-16) PreRouter 维度专属端点.
//
//	用途: 单独监控 PreRouter (用户感知最强的组件), 不读 DAO, 全 atomic, < 1ms.
func (p *MetricsProvider) DebugPreRouterMetrics(c *gin.Context) {
	c.JSON(http.StatusOK, chat.GlobalPreRouterMetrics().Snapshot())
}
