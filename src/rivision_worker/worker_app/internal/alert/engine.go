/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    engine.go
 * @Package   :    alert
 * @Brief     :    告警引擎，基于规则匹配检测结果并触发告警
 * @Component :    Alert System
 *
 *------------------------------------------------------------------------------
 */
package alert

import (
	"context"
	"fmt"
	"math/rand"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/rivision/rivision_worker/worker_app/internal/node"
	"github.com/rivision/rivision_worker/worker_app/internal/rule"
	"github.com/rivision/rivision_worker/worker_app/internal/store/sqlite"
	"github.com/rivision/rivision_worker/worker_app/internal/stream"
	"github.com/rivision/rivision_worker/worker_app/pkg/logger"
)

// Engine 告警引擎 (v3: 事件转发器)
//
// v2 职责: 规则匹配、检测结果处理、告警生成
// v3 职责: 接收 vision-taskd alarm.event/alarm.enriched，转发到 Hub
type Engine struct {
	mu      sync.RWMutex
	nodeMgr *node.Manager
	dbStore *sqlite.Store
	hubURL  string

	// 告警记录 (alarm_id 去重)
	alarms map[string]*AlarmRecord

	// ★ ADDED 2026-09-17 (日志优化):
	//   同 CameraID + RuleID 在 suppressWindow 内只上报一次.
	//   解决 vision-taskd 对每帧生成新 alarm_id, 导致同摄像头/同规则 5 秒刷一条告警的问题.
	//   key = CameraID + "|" + RuleID, value = 上次上报时间.
	suppressCache map[string]time.Time

	// 重试队列
	retryQueue chan *AlarmRecord

	stopCh chan struct{}
}

// AlarmRecord 告警记录
type AlarmRecord struct {
	AlarmID       string
	TaskID        string // vision-taskd 内部任务标识
	CameraID      string // Hub 配置的真实摄像头编号，从 streams map 查询
	RuleID        string
	RuleName      string
	Level         string
	OccurredAt    time.Time
	ReceivedAt    time.Time
	ProcessedAt   time.Time
	Status        AlarmStatus
	VLMStatus     string
	VLMDesc       string
	CleanSnapshot string
	RetryCount    int
	// ★ P1 FIX (2026-10-12, bug #search-car-zero-results-from-alarm):
	//   union trigger alarm.event 触发时, payload.Detections 包含真实 class_name.
	//   用于写 detection 表时正确设置 ClassName, 让 search 按 class 召回.
	ClassNames []string
	// ★ P1.5 FIX (2026-10-12, bug #search-title-always-union-trigger):
	//   透传 (class_id, class_name) 对, 用于 engine 写真实 class_id → class_zh_name,
	//   让 search title 不再全是 "Union触发器 (Hub规则驱动)".
	DetectionClasses []stream.AlarmDetectionClass
}

// AlarmStatus 告警状态
type AlarmStatus string

const (
	AlarmStatusPending  AlarmStatus = "pending"
	AlarmStatusEnriched AlarmStatus = "enriched"
	AlarmStatusSent     AlarmStatus = "sent"
	AlarmStatusFailed   AlarmStatus = "failed"
	AlarmStatusRetrying AlarmStatus = "retrying"
	// ★ ADDED 2026-09-07 (bug #blank-alert-cards):
	//   VLM 队列过载 (dropped) / 推理失败 (failed) / 富化超时 时进入此状态.
	//   此时不上报 Hub, 仅本地缓存, 用户看不到空白告警卡片.
	AlarmStatusDiscarded AlarmStatus = "discarded"
)

// enrichWaitTimeout alarm.event → alarm.enriched 的最大等待时间.
// 超过此时长视为 dropped, 丢弃不上报 Hub.
//
// ★ 2026-10-26 修正: 30s → 110s (见 docs/design/episode-threshold-backtest-20261026.md)
//
//	问题: vision-taskd 侧 VLM timeout_ms = 120000 (120 秒, 见实际下发 task spec),
//	      而 worker 侧 30 秒就放弃 —— 比上游早 4 倍, 属于自我放大了丢弃率.
//	      实测: 970 条告警/小时中, 327 条有描述 (34%), 640 条 message 为空 (66%),
//	            其中相当部分并非 VLM 失败, 而是 worker 过早放弃.
//	修正: 对齐到 110 秒 (略小于上游 120s, 留 10s 传输/解析余量).
//	注意: 这是"止血"而非"根治". 根治需降低告警产生速率 (CooldownMs 修正)
//	      或引入降级描述 (degraded 状态), 使 VLM 未及时返回时不至于丢失事件.
//
// 可用 RIVISION_ENRICH_WAIT_SEC 覆盖 (现场按 VLM 负载调优).
const enrichWaitTimeoutDefault = 110 * time.Second

// enrichWaitTimeout 运行时生效值, 由 init 从环境变量解析.
var enrichWaitTimeout = enrichTimeoutFromEnv()

func enrichTimeoutFromEnv() time.Duration {
	if v := os.Getenv("RIVISION_ENRICH_WAIT_SEC"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			return time.Duration(n) * time.Second
		}
	}
	return enrichWaitTimeoutDefault
}

// enrichSweepInterval 定期扫描等待富化的告警的间隔.
const enrichSweepInterval = 5 * time.Second

// suppressWindow 同 CameraID+RuleID 的告警抑制窗口.
//
// ★ ADDED 2026-09-17 (日志优化):
//   在窗口期内同摄像头同规则的告警不重复上报 Hub, 仅本地缓存最新一帧.
//   默认 5 分钟 — 既能反映持续异常, 又避免 5 秒一条刷屏.
//   注: 与 vision-taskd 给的 alarm_id 幂等键 (30s) 是不同维度,
//       alarm_id 防 vision-taskd 重发, suppressWindow 防每帧新告警.
const suppressWindow = 5 * time.Minute

// suppressCacheMaxEntries suppressCache 上限, 超过后清理老条目.
const suppressCacheMaxEntries = 5000

// 重试配置
const (
	maxRetries     = 3
	retryBaseDelay = 1 * time.Second
)

// jitterDelay 在 baseDelay 基础上加 [-25%, +25%] 随机抖动.
// 协议 §10: "建议 200ms、500ms、1s、2s、5s 退避并加入随机抖动"，
// 多个告警同时失败时避免同时入队再次碰撞.
func jitterDelay(baseDelay time.Duration) time.Duration {
	jitter := time.Duration(rand.Int63n(int64(baseDelay)/2+1)) - time.Duration(int64(baseDelay)/4)
	return baseDelay + jitter
}

// NewEngine 创建告警引擎
func NewEngine(hubURL string, dbStore *sqlite.Store, nodeMgr *node.Manager) *Engine {
	e := &Engine{
		hubURL:        hubURL,
		dbStore:       dbStore,
		nodeMgr:       nodeMgr,
		alarms:        make(map[string]*AlarmRecord),
		suppressCache: make(map[string]time.Time),
		retryQueue:    make(chan *AlarmRecord, 1000),
		stopCh:        make(chan struct{}),
	}
	return e
}

// RegisterCallback 注册告警回调 (由 main 调用)
func (e *Engine) RegisterCallback(streamMgr *stream.Manager) {
	streamMgr.RegisterAlarmCallback(func(notification *stream.AlarmNotification) {
		e.HandleAlarmNotification(notification)
	})
}

// Start 启动告警引擎
func (e *Engine) Start(ctx context.Context) {
	// 启动重试处理协程
	go e.retryLoop()
	// 启动清理协程
	go e.cleanupLoop()
	// ★ ADDED 2026-09-07 (bug #blank-alert-cards):
	// 启动超时扫描协程, 处理 alarm.event 等待富化超时的情况.
	go e.enrichTimeoutLoop()
}

// HandleAlarmNotification 处理告警通知 (异步发送到 Hub)
//
// ★ P2-FIX (2026-09-07, bug #blank-alert-cards):
//   历史问题: alarm.event 到达后立即上报 Hub, 但此时 VLM 描述为空.
//   后续 alarm.enriched 到达时:
//
//   - vlm_status="completed": Hub upsert 写入 message, 前端卡片更新为有描述
//   - vlm_status="dropped" / "failed": message 永远为空, 前端卡片始终空白
//
//   用户体验: 告警列表中 65% 的卡片没有 VLM 描述, 看起来像系统故障.
//
//   新策略: alarm.event 到达时只本地缓存, 等待 alarm.enriched.
//
//   - vlm_status="completed" → 上报 Hub (首次也是唯一一次)
//   - vlm_status="dropped" / "failed" → 丢弃, 不上报 Hub
//   - 30 秒超时未富化 → 视为 dropped, 丢弃
func (e *Engine) HandleAlarmNotification(n *stream.AlarmNotification) {
	// 1. 在锁内完成数据更新和去重检查
	e.mu.Lock()

	// 检查是否已处理过
	record, exists := e.alarms[n.AlarmID]
	if exists && record.ProcessedAt.UnixMilli() >= n.OccurredAtMs {
		// 已处理过，可能是富化更新或迟到补发
		if n.IsEnriched {
			// ★ P2-FIX (2026-09-07, bug #blank-alert-cards):
			//   富化事件到达. 此时需要重新评估是否上报 Hub:
			//   - vlm_status="completed": 首次上报 Hub (record 从未上报过)
			//   - vlm_status="dropped"/"failed": 丢弃, 不上报
			e.updateRecord(record, n)
			e.persistAlarm(record)

			if record.Status == AlarmStatusDiscarded {
				// VLM 失败或丢弃: 不上报 Hub, 仅保留本地.
				e.mu.Unlock()
				return
			}

			// VLM 完成: 首次上报 Hub (record.Status == AlarmStatusEnriched)
			if record.Status != AlarmStatusEnriched {
				// 仍然处于 Pending (queued/未知 vlm_status) 或 Discarded → 不上报 Hub.
				// Pending 状态会由 enrichTimeoutLoop 处理 (30 秒超时).
				e.mu.Unlock()
				return
			}
			recordCopy := e.copyRecord(record)
			e.mu.Unlock()
			e.sendToHubAsync(recordCopy)
		} else {
			// ★ FIX (2026-09-07, bug #vlm-desc-overwritten):
			//   alarm.event 迟到补发（OccurredAtMs 相同/之前，已被 enriched）：
			//   更新 snapshot 供本地/Qdrant 使用，但不重新上报 Hub。
			//   原因：enriched 阶段已有完整 VLM 描述，重新上报会用空 message
			//   覆盖 Hub 数据库，破坏已成功的富化结果。
			e.updateRecord(record, n)
			e.persistAlarm(record)
			e.mu.Unlock()
		}
		return
	}

	// 创建新记录
	if record == nil {
		record = &AlarmRecord{
			AlarmID:    n.AlarmID,
			TaskID:     n.TaskID,
			CameraID:   n.CameraID,
			RuleID:     n.Rule.RuleID,
			RuleName:   n.Rule.Name,
			Level:      n.Rule.Level,
			OccurredAt: time.UnixMilli(n.OccurredAtMs),
			ReceivedAt: time.Now(),
			// alarm.event 首次到达, 状态暂时保持 Pending.
			// 后续 alarm.enriched 到达时由 updateRecord 转换为
			// AlarmStatusEnriched (上报 Hub) 或 AlarmStatusDiscarded (丢弃).
			Status: AlarmStatusPending,
		}
		e.alarms[n.AlarmID] = record
	}

	e.updateRecord(record, n)

	// 持久化到数据库 (本地 SQLite 缓存, 不上报 Hub)
	e.persistAlarm(record)

	// ★ P2-FIX (2026-09-07, bug #blank-alert-cards):
	//   alarm.enriched 首次到达: 根据 VLMStatus 决定上报还是丢弃.
	if n.IsEnriched {
		if record.Status != AlarmStatusEnriched {
			// Discarded (VLM 失败/丢弃) 或 Pending (queued/未知状态) → 不上报 Hub.
			// Pending 状态由 enrichTimeoutLoop 在 30 秒超时后处理.
			e.mu.Unlock()
			return
		}
		// VLM 成功: 首次上报 Hub.
		recordCopy := e.copyRecord(record)
		e.mu.Unlock()
		e.sendToHubAsync(recordCopy)
		return
	}

	// alarm.event 首次到达: 标记为等待富化, 不上报 Hub.
	// 注意: 这里不等也不重复. updateRecord 已经把 status 设为 AlarmStatusPending,
	// 后续 alarm.enriched 到来时进入上面的 enriched 分支.
	e.mu.Unlock()
}

// copyRecord 复制告警记录 (用于异步发送)
func (e *Engine) copyRecord(r *AlarmRecord) *AlarmRecord {
	return &AlarmRecord{
		AlarmID:       r.AlarmID,
		TaskID:        r.TaskID,
		CameraID:      r.CameraID,
		RuleID:        r.RuleID,
		RuleName:      r.RuleName,
		Level:         r.Level,
		OccurredAt:    r.OccurredAt,
		ReceivedAt:    r.ReceivedAt,
		ProcessedAt:   r.ProcessedAt,
		Status:        r.Status,
		VLMStatus:     r.VLMStatus,
		VLMDesc:       r.VLMDesc,
		CleanSnapshot: r.CleanSnapshot,
		RetryCount:    r.RetryCount,
		// ★ P1.5 FIX (2026-10-12, bug #search-title-always-union-trigger):
		//   必须深拷贝 ClassNames 和 DetectionClasses, 不然 sendToHub → buildAlertReport
		//   → alertTitleFromRecord 拿不到真实检出类, 走 fallback 返回 record.RuleName.
		ClassNames:        append([]string(nil), r.ClassNames...),
		DetectionClasses:  append([]stream.AlarmDetectionClass(nil), r.DetectionClasses...),
	}
}

// sendToHubAsync 异步发送到 Hub
//
// ★ ADDED 2026-09-17 (日志优化):
//   抑制逻辑前置到此处, 3 个调用点共享, 避免每个调用方重复判断.
//   同 CameraID+RuleID 在 suppressWindow 内不再上报 Hub, 但本地仍保留最新一帧
//   (callers 已 persistAlarm 过). 抑制命中时打印 Debug 日志便于排障.
func (e *Engine) sendToHubAsync(record *AlarmRecord) {
	key := record.CameraID + "|" + record.RuleID

	e.mu.Lock()
	if record.CameraID != "" && record.RuleID != "" {
		if t, ok := e.suppressCache[key]; ok && time.Since(t) < suppressWindow {
			e.mu.Unlock()
			logger.Debug().
				Str("alarm_id", record.AlarmID).
				Str("camera_id", record.CameraID).
				Str("rule_id", record.RuleID).
				Dur("since_last", time.Since(t)).
				Msg("alert suppressed by CameraID+RuleID window")
			return
		}
		e.suppressCache[key] = time.Now()

		// 防止 cache 无限增长: 超过上限清理老条目
		if len(e.suppressCache) > suppressCacheMaxEntries {
			cutoff := time.Now().Add(-suppressWindow)
			for k, v := range e.suppressCache {
				if v.Before(cutoff) {
					delete(e.suppressCache, k)
				}
			}
		}
	}
	e.mu.Unlock()

	go func() {
		e.sendToHub(record)
	}()
}

// ★ P2-FIX (2026-09-07, bug #blank-alert-cards):
	//   alarm.enriched 到达时根据 vlm_status 转换状态:
//   - "completed": 上报 Hub
//   - "dropped" / "failed": 进入 discarded 状态, 不上报 Hub
//   详见 HandleAlarmNotification 注释.
func (e *Engine) updateRecord(record *AlarmRecord, n *stream.AlarmNotification) {
	// ★ P1 FIX: 透传 union trigger alarm.event 中的真实 class_names.
	if len(n.ClassNames) > 0 {
		record.ClassNames = n.ClassNames
	}
	// ★ P1.5 FIX: 透传 (class_id, class_name) 对, 用于写真实 class_zh_name.
	if len(n.DetectionClasses) > 0 {
		record.DetectionClasses = n.DetectionClasses
	}
	if n.IsEnriched {
		record.VLMStatus = n.VLMStatus
		if n.VLMDescription != "" {
			record.VLMDesc = n.VLMDescription
		}
		record.ProcessedAt = time.UnixMilli(n.EnrichedAtMs)

		// ★ P0-FIX (2026-10-22, bug #alarm-thumbnail-empty-title-alarm):
		//   现象: alarm.event 丢失 (事件流断连 / worker 重启 / 服务重启) 后,
		//   只有 alarm.enriched 到达 → 上报给 Hub 的告警 thumbnail 为空,
		//   且 title 退化为字面量 "alarm".
		//   根因: record.CleanSnapshot 此前只在下面的 else 分支 (非 enriched) 赋值,
		//   enriched 分支从不写 → snapshot 引用被丢弃.
		//   注意: OnAlarmEnriched 已经解析好 payload.Evidence.CleanSnapshot
		//   (stream/manager.go), 但 engine 这里从未使用, 属于"解析了却没用".
		//   协议允许 alarm.enriched 携带完整 evidence, 故此处以非空值补齐.
		//   用 "非空才覆盖" 而非直接赋值: 避免 enriched 事件不带 evidence 时
		//   把已由 alarm.event 写入的正确 snapshot 冲掉.
		if n.CleanSnapshot != "" {
			record.CleanSnapshot = n.CleanSnapshot
		}

		// ★ P2-FIX: 根据 vlm_status 决定最终状态.
		// vision-taskd 协议: status ∈ {"completed", "dropped", "failed", "queued"}.
		// 只有 completed 才有 VLM 描述, 其他均视为丢弃.
		switch n.VLMStatus {
		case "completed":
			if n.VLMDescription != "" {
				record.Status = AlarmStatusEnriched
			} else {
				// completed 但 description 为空: 异常状态, 视为丢弃.
				// 防御性编程, 防止 vision-taskd 协议变更.
				record.Status = AlarmStatusDiscarded
			}
		case "dropped", "failed":
			// VLM 队列溢出 / 推理失败: 不上报 Hub.
			record.Status = AlarmStatusDiscarded
		default:
			// ★ P2-FIX (2026-09-07, bug #blank-alert-cards):
			//   queued / pending / 未知状态: 不上报 Hub, 等下一次 enriched 到达.
			//   这一状态会由 enrichTimeoutLoop 处理 (30 秒超时后丢Discarded).
			record.Status = AlarmStatusPending
		}
	} else {
		// alarm.event 补发：若 record 已是 enriched 状态，不覆盖任何富化相关字段。
		// 仅更新 snapshot，避免遗漏最新帧。
		if record.Status != AlarmStatusEnriched {
			record.ProcessedAt = time.Now()
		}
		record.CleanSnapshot = n.CleanSnapshot
	}
}

// sendToHub 发送到 Hub (带重试)
func (e *Engine) sendToHub(record *AlarmRecord) {
	if e.nodeMgr == nil {
		logger.Warn().Msg("nodeMgr is nil, cannot send alert to Hub")
		return
	}

	report := e.buildAlertReport(record)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	if err := e.nodeMgr.ReportAlert(ctx, report); err != nil {
		logger.Warn().
			Err(err).
			Str("alarm_id", record.AlarmID).
			Int("retry_count", record.RetryCount).
			Msg("failed to send alert to Hub, will retry")

		// 所有状态修改在 e.mu 下完成，避免数据竞争
		e.mu.Lock()
		record.Status = AlarmStatusRetrying
		record.RetryCount++
		currentRetry := record.RetryCount
		e.mu.Unlock()

		// 检查是否超过最大重试次数
		if currentRetry >= maxRetries {
			e.mu.Lock()
			record.Status = AlarmStatusFailed
			e.mu.Unlock()
			logger.Error().
				Str("alarm_id", record.AlarmID).
				Int("max_retries", maxRetries).
				Msg("alert send failed after max retries")
			return
		}

		// 协议 §10: 指数退避 + 随机抖动
		rawDelay := retryBaseDelay * time.Duration(1<<(currentRetry-1))
		delay := jitterDelay(rawDelay)
		select {
		case e.retryQueue <- record:
			logger.Info().
				Str("alarm_id", record.AlarmID).
				Int("retry", currentRetry).
				Dur("delay", delay).
				Msg("alert queued for retry")
		default:
			e.mu.Lock()
			record.Status = AlarmStatusFailed
			e.mu.Unlock()
			logger.Error().
				Str("alarm_id", record.AlarmID).
				Msg("retry queue full, alert send failed")
		}
	} else {
		e.mu.Lock()
		record.Status = AlarmStatusSent
		e.mu.Unlock()
		logger.Info().
			Str("alarm_id", record.AlarmID).
			Msg("alert sent to Hub successfully")
	}
}

// buildAlertReport 构建告警上报请求
func (e *Engine) buildAlertReport(record *AlarmRecord) *node.AlertReport {
	nodeID := ""
	if e.nodeMgr != nil {
		nodeID = e.nodeMgr.GetNodeID()
	}

	report := &node.AlertReport{
		NodeID:    nodeID,
		StreamID:  record.TaskID,
		CameraID:  record.CameraID, // 从 AlarmRecord.CameraID 取值，替代原 TaskID
		Type:      "alarm",
		Level:     record.Level,
		// ★ P1.5 FIX: title 用真实检出类 (中文), 替代 "Union触发器 (Hub规则驱动)".
		Title:     e.alertTitleFromRecord(record),
		Message:   record.VLMDesc,
		AlarmID:   record.AlarmID, // Hub upsert key
		RuleID:    record.RuleID,
		Thumbnail: record.CleanSnapshot,
		Timestamp: record.OccurredAt.Unix(),
		Metadata: map[string]interface{}{
			"vlm_status": record.VLMStatus,
		},
	}

	return report
}

// retryLoop 重试处理循环
func (e *Engine) retryLoop() {
	for {
		select {
		case <-e.stopCh:
			return
		case record := <-e.retryQueue:
			e.processRetry(record)
		}
	}
}

// processRetry 处理重试
func (e *Engine) processRetry(record *AlarmRecord) {
	// 协议 §10: 指数退避 + 随机抖动
	rawDelay := retryBaseDelay * time.Duration(1<<(record.RetryCount-1))
	delay := jitterDelay(rawDelay)
	time.Sleep(delay)

	report := e.buildAlertReport(record)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	if err := e.nodeMgr.ReportAlert(ctx, report); err != nil {
		logger.Warn().
			Err(err).
			Str("alarm_id", record.AlarmID).
			Int("retry", record.RetryCount).
			Msg("retry failed, will requeue")

		e.mu.Lock()
		record.RetryCount++
		currentRetry := record.RetryCount
		e.mu.Unlock()

		if currentRetry >= maxRetries {
			e.mu.Lock()
			record.Status = AlarmStatusFailed
			e.mu.Unlock()
			logger.Error().
				Str("alarm_id", record.AlarmID).
				Int("max_retries", maxRetries).
				Msg("alert send failed after max retries")
			return
		}

		// 再次入队等待重试
		rawDelay = retryBaseDelay * time.Duration(1<<(currentRetry-1))
		delay = jitterDelay(rawDelay)
		select {
		case e.retryQueue <- record:
			logger.Info().
				Str("alarm_id", record.AlarmID).
				Int("retry", currentRetry).
				Dur("delay", delay).
				Msg("alert queued for retry")
		default:
			e.mu.Lock()
			record.Status = AlarmStatusFailed
			e.mu.Unlock()
			logger.Error().
				Str("alarm_id", record.AlarmID).
				Msg("retry queue full, alert send failed")
		}
	} else {
		e.mu.Lock()
		record.Status = AlarmStatusSent
		e.mu.Unlock()

		// 更新数据库
		e.persistAlarm(record)

		logger.Info().
			Str("alarm_id", record.AlarmID).
			Int("total_retries", record.RetryCount).
			Msg("alert sent successfully after retry")
	}
}

// persistAlarm 持久化告警到数据库
//
// P0 FIX (2026-09-03, bug #search-no-alarm-results):
//   alarm 事件原本只写 alerts 表, 导致搜索(/api/v1/search/query)查 detections 表时拿不到数据
// humanReadableClassTitle 从 record.DetectionClasses 推导面向用户的告警标题.
//
//   - 0/1 个 class: 返回唯一的中文类名 (如 "汽车") 或回退 record.RuleName
//   - 多个 class: 用 " / " 拼接 (如 "人 / 汽车 / 卡车")
//   - 空: 回退 record.RuleName
//
// 用途: 替代 "Union触发器 (Hub规则驱动)" 作为 alerts.title / 推送 Hub 的 Title,
//       让 search UI 显示真实检出类, 而不是 vision-taskd 内部 trigger 名称.
func (record *AlarmRecord) humanReadableClassTitle() string {
	if len(record.DetectionClasses) == 0 {
		return record.RuleName
	}
	seen := make(map[string]struct{}, len(record.DetectionClasses))
	parts := make([]string, 0, len(record.DetectionClasses))
	for _, dc := range record.DetectionClasses {
		zh := rule.ZhClassName(dc.ClassID, dc.ClassName)
		if zh == "" {
			continue
		}
		if _, ok := seen[zh]; ok {
			continue
		}
		seen[zh] = struct{}{}
		parts = append(parts, zh)
	}
	if len(parts) == 0 {
		return record.RuleName
	}
	return strings.Join(parts, " / ")
}

// humanReadableClassTitle 调用点: alerts.title / 推送 Hub 的 Title.
//
// P1.5 FIX (2026-10-12, bug #search-title-always-union-trigger):
//   旧代码 alerts.title = record.RuleName = "Union触发器 (Hub规则驱动)",
//   search UI 标题永远显示同一句话. 改为真实检出类 (中文).
func (e *Engine) alertTitleFromRecord(record *AlarmRecord) string {
	return record.humanReadableClassTitle()
}

//   修复: 同时写入 detections 表, 这样 SQL 搜索和向量搜索都能召回告警.
func (e *Engine) persistAlarm(record *AlarmRecord) {
	if e.dbStore == nil {
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	alert := &sqlite.Alert{
		ID:           record.AlarmID,
		RuleID:       record.RuleID,
		CameraID:     record.TaskID,
		Level:        record.Level,
		// ★ P1.5 FIX: title 用真实检出类 (中文), 替代 "Union触发器 (Hub规则驱动)".
		Title:        e.alertTitleFromRecord(record),
		Message:      record.VLMDesc,
		ThumbnailURL: record.CleanSnapshot,
	}

	// FIX (2026-09-02, bug #alerts-unique-constraint):
	//   alarm.event → 第一次写入
	//   alarm.enriched → updateRecord 二次 persistAlarm
	//   用 UpsertAlert (INSERT ... ON CONFLICT DO UPDATE) 保证 idempotent,
	//   且 enriched 路径的 message(VLM 描述) / title 能覆盖首次写入的不完整字段.
	if err := e.dbStore.UpsertAlert(ctx, alert); err != nil {
		logger.Warn().
			Err(err).
			Str("alarm_id", record.AlarmID).
			Msg("failed to persist alarm to database")
	}

	// P1 FIX (2026-10-12, bug #search-car-zero-results-from-alarm):
	//   union trigger alarm.event.payload.Detections 包含真实 class_names.
	//   每个 class_name 单独写入一条 detection 记录, 让 search 按 class 精确召回.
	//   若 ClassNames 为空 (向后兼容), 回退到旧行为: 单条 ClassName="alarm".
	//   ID 加 class_name 后缀保证唯一性, 重复 persistAlarm 走 INSERT OR REPLACE.
	//
	// ★ P0-FIX (2026-10-22, bug #alarm-thumbnail-empty-title-alarm):
	//   原实现在此处直接写回 record.ClassNames / record.DetectionClasses.
	//   record 是 e.alarms map 中持有的共享指针, 写回等于把 fallback 值
	//   污染进共享状态, 造成两个后果:
	//     1. title 退化: 后续 copyRecord → buildAlertReport → alertTitleFromRecord
	//        读到被污染的 DetectionClasses ([{ClassID:-1,ClassName:"alarm"}]),
	//        ZhClassName(-1,"alarm") 回退 → title 变成字面量 "alarm";
	//     2. 真实类名永久丢失: 迟到到达的 alarm.event 再也补不回真实类名.
	//   改为使用局部副本承载 fallback, 不再写回共享 record.
	classNames := record.ClassNames
	detectionClasses := record.DetectionClasses
	if len(classNames) == 0 {
		classNames = []string{"alarm"}
	}
	if len(detectionClasses) == 0 {
		// ★ P1.5 FIX 兼容路径: 如果没有透传 class_id, 用 className 自身作为 zh_name 后备.
		detectionClasses = make([]stream.AlarmDetectionClass, 0, len(classNames))
		for _, cn := range classNames {
			detectionClasses = append(detectionClasses,
				stream.AlarmDetectionClass{ClassID: -1, ClassName: cn})
		}
	}
	// ★ P1.5 FIX (2026-10-12, bug #search-title-always-union-trigger):
	//   旧的 description 全部填 rule.name ("Union触发器 (Hub规则驱动)"),
	//   导致 search 召回的 title 永远是同一句话. 改为 "[中文类名] VLM描述" 风格,
	//   搜 "汽车" 看到 "汽车: ...", 搜 "行人" 看到 "行人: ...".
	zhClassName := func(classID int, fallback string) string {
		if classID < 0 {
			return fallback
		}
		return rule.ZhClassName(classID, fallback)
	}
	for _, dc := range detectionClasses {
		zhName := zhClassName(dc.ClassID, dc.ClassName)
		// ★ P1.5 FIX (2026-10-12, bug #search-title-always-union-trigger):
		//   永远不直接用 rule.name 作为 description (会一直显示 "Union触发器 (Hub规则驱动)").
		//   策略:
		//     - VLM 富化成功: description = "[zhName] {VLM描述}"  (前加类名让 search 召回时能区分)
		//     - VLM 未到/失败: description = "[zhName] [level] 检测告警" (不再用 rule.name)
		var desc string
		if record.VLMDesc != "" {
			desc = fmt.Sprintf("%s: %s", zhName, record.VLMDesc)
		} else {
			desc = fmt.Sprintf("%s: [%s] 检测告警", zhName, record.Level)
		}
		detection := &sqlite.Detection{
			ID:           record.AlarmID + "-" + dc.ClassName,
			CameraID:     record.CameraID,
			StreamID:     record.TaskID,
			Timestamp:    record.OccurredAt.Unix(),
			ClassID:      dc.ClassID,
			ClassName:    dc.ClassName,
			ClassZhName:  zhName,
			Description:  desc,
			ThumbnailURL: record.CleanSnapshot,
			// ★ P0 FIX (2026-10-27, bug #heatmap-no-bbox): 告警路径也要带 bbox.
			//   之前这条路径只写类名, 于是 detections 表中告警行 bbox 恒为 0,
			//   而检测行也被漏写 (见 stream/manager.go OnDetection) ——
			//   两条路径都补齐后, 热力图才有真实空间数据可用.
			BBoxX1: clamp01(dc.BBoxX1),
			BBoxY1: clamp01(dc.BBoxY1),
			BBoxX2: clamp01(dc.BBoxX2),
			BBoxY2: clamp01(dc.BBoxY2),
		}
		if err := e.dbStore.InsertDetection(ctx, detection); err != nil {
			logger.Warn().
				Err(err).
				Str("alarm_id", record.AlarmID).
				Str("class_name", dc.ClassName).
				Msg("failed to persist alarm detection to database")
		}
	}
}

// clamp01 把归一化 bbox 坐标夹到 [0,1].
//
// ★ 为什么要夹: 边缘目标的像素框可能略超出帧边界, 归一化后 >1.
//	下游 HeatmapBuilder 按 [0,1] 划分 8x8 网格, 越界值会算出网格外索引.
//	夹紧比丢弃安全 —— 保留"该位置有目标"这一信息.
func clamp01(v float64) float64 {
	if v < 0 {
		return 0
	}
	if v > 1 {
		return 1
	}
	return v
}

// cleanupLoop 定期清理旧告警
func (e *Engine) cleanupLoop() {
	ticker := time.NewTicker(1 * time.Hour)
	defer ticker.Stop()

	for {
		select {
		case <-e.stopCh:
			return
		case <-ticker.C:
			e.mu.Lock()
			cutoff := time.Now().Add(-24 * time.Hour)
			cleaned := 0
			for id, record := range e.alarms {
				// ★ P2-FIX (2026-09-07, bug #blank-alert-cards):
				//   Discarded 状态 (VLM 失败/超时) 的告警也清理掉, 避免 alarms map 无限增长.
				if record.ReceivedAt.Before(cutoff) && (record.Status == AlarmStatusSent || record.Status == AlarmStatusDiscarded) {
					delete(e.alarms, id)
					cleaned++
				}
			}
			e.mu.Unlock()

			if cleaned > 0 {
				logger.Info().Int("cleaned", cleaned).Msg("old alarms cleaned up")
			}
		}
	}
}

// enrichTimeoutLoop 定期扫描等待富化的告警, 超过 enrichWaitTimeout 仍未富化则丢弃.
//
// ★ ADDED 2026-09-07 (bug #blank-alert-cards):
//   alarm.event 首次到达时不上报 Hub. 如果 30 秒内 alarm.enriched 没有到达
//   (vision-taskd 重启、网络分区等异常情况), 视为 dropped, 丢弃.
//   避免 Pending 状态的告警在 alarms map 中无限堆积.
func (e *Engine) enrichTimeoutLoop() {
	ticker := time.NewTicker(enrichSweepInterval)
	defer ticker.Stop()

	for {
		select {
		case <-e.stopCh:
			return
		case <-ticker.C:
			e.sweepEnrichTimeout()
		}
	}
}

// sweepEnrichTimeout 单次扫描: 找出 Pending 状态超过 enrichWaitTimeout 的告警, 标记 Discarded.
func (e *Engine) sweepEnrichTimeout() {
	cutoff := time.Now().Add(-enrichWaitTimeout)
	var discarded []string

	e.mu.Lock()
	for id, record := range e.alarms {
		if record.Status == AlarmStatusPending && record.ReceivedAt.Before(cutoff) {
			record.Status = AlarmStatusDiscarded
			discarded = append(discarded, id)
		}
	}
	e.mu.Unlock()

	for _, id := range discarded {
		logger.Debug().
			Str("alarm_id", id).
			Dur("wait_timeout", enrichWaitTimeout).
			Msg("alarm discarded due to enrich timeout")
	}
}

// Stop 停止告警引擎
func (e *Engine) Stop() {
	close(e.stopCh)
}

// HandleList 列出告警
func (e *Engine) HandleList(c *gin.Context) {
	e.mu.RLock()
	records := make([]*AlarmRecord, 0, len(e.alarms))
	for _, r := range e.alarms {
		records = append(records, r)
	}
	e.mu.RUnlock()

	c.JSON(200, gin.H{"alarms": records})
}

// HandleGet 获取告警
func (e *Engine) HandleGet(c *gin.Context) {
	id := c.Param("id")
	e.mu.RLock()
	record, exists := e.alarms[id]
	e.mu.RUnlock()

	if !exists {
		c.JSON(404, gin.H{"error": "alarm not found"})
		return
	}

	c.JSON(200, record)
}

// GetAlertsByStatus 按状态获取告警
func (e *Engine) GetAlertsByStatus(status AlarmStatus) []*AlarmRecord {
	e.mu.RLock()
	defer e.mu.RUnlock()

	var result []*AlarmRecord
	for _, r := range e.alarms {
		if r.Status == status {
			result = append(result, r)
		}
	}
	return result
}

// GetFailedAlerts 获取所有失败的告警
func (e *Engine) GetFailedAlerts() []*AlarmRecord {
	return e.GetAlertsByStatus(AlarmStatusFailed)
}

// RetryFailedAlerts 重试所有失败的告警
//
// ★ P2-FIX (2026-09-07, bug #blank-alert-cards):
//   只重试真正失败 (Failed) 的告警, 跳过 Discarded 状态.
//   Discarded 表示 VLM 队列失败/超时, 重试无意义.
func (e *Engine) RetryFailedAlerts() int {
	e.mu.RLock()
	var failed []*AlarmRecord
	for _, r := range e.alarms {
		// 只重试失败状态, 跳过 Discarded/Pending 等
		if r.Status == AlarmStatusFailed {
			failed = append(failed, r)
		}
	}
	e.mu.RUnlock()

	count := 0
	for _, record := range failed {
		e.mu.Lock()
		recordCopy := e.copyRecord(record)
		record.RetryCount = 0
		e.mu.Unlock()

		// 异步重试
		e.sendToHubAsync(recordCopy)
		count++
	}

	return count
}
