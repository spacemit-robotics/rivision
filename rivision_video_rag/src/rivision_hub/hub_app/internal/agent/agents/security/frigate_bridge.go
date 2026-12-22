/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    frigate_bridge.go
 * @Brief     :    frigate_bridge Agent - integrates with Frigate NVR.
 *                  Part of Week 17-18 ToC Home scenario (spec.md §17.3).
 *                  Receives Frigate detections, intelligent filtering, daily reports.
 * @History   :
 *    2026-10-12 Initial: Phase 3 ToC Home Agent
 *------------------------------------------------------------------------------
 */

package security

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/rivision/rivision_hub/hub_app/internal/agent"
	"github.com/rivision/rivision_hub/hub_app/internal/agent/agentcommon"
	"github.com/rivision/rivision_hub/hub_app/internal/search"
)

// FrigateBridgeAgent implements the frigate_bridge Agent.
type FrigateBridgeAgent struct {
	agentcommon.BaseAgent
	searchEngine *search.Engine
	logger       *slog.Logger
	// Configuration
	frigateURL string
	apiKey     string
}

// frigateValidActions P0 FIX (2026-11-05): 用于 agentcommon.EmitUnknownActionError
//
//	与 schema enum 保持一致.
var frigateValidActions = []string{
	"recent_events", "daily_summary", "alert_check", "camera_status", "subscribe",
}

// NewFrigateBridgeAgent creates a new FrigateBridgeAgent.
func NewFrigateBridgeAgent(searchEngine *search.Engine, frigateURL, apiKey string) *FrigateBridgeAgent {
	return &FrigateBridgeAgent{
		BaseAgent:    *agentcommon.NewBaseAgent(),
		searchEngine: searchEngine,
		logger:       slog.Default(),
		frigateURL:   frigateURL,
		apiKey:       apiKey,
	}
}

// Name returns the Agent name.
func (a *FrigateBridgeAgent) Name() string {
	return "frigate_bridge"
}

// Description returns the Agent description for LLM decision-making.
func (a *FrigateBridgeAgent) Description() string {
	return `与 Frigate NVR 集成: 接收 Frigate 检测告警(person/car/animal/...),
    智能去重和上下文理解, 生成家庭安全日报,
    主动推送重要告警(快递员/陌生人/异常活动).
    当用户问"今天门口有什么"、"家里安全吗"、"查看 Frigate 事件"时使用.`
}

// Parameters returns the JSON Schema for agent parameters.
func (a *FrigateBridgeAgent) Parameters() json.RawMessage {
	return json.RawMessage(`{
        "type": "object",
        "properties": {
            "action": {
                "type": "string",
                "enum": ["recent_events", "daily_summary", "alert_check", "camera_status", "subscribe"],
                "description": "操作类型: recent_events=最近事件, daily_summary=日报, alert_check=告警检查, camera_status=摄像头状态, subscribe=订阅事件"
            },
            "camera_name": {
                "type": "string",
                "description": "摄像头名称或 zone (如 front_door, backyard)"
            },
            "object_type": {
                "type": "string",
                "enum": ["person", "car", "dog", "cat", "bird", "vehicle", "all"],
                "description": "检测对象类型"
            },
            "time_range": {
                "type": "object",
                "properties": {
                    "start": {"type": "integer"},
                    "end": {"type": "integer"}
                }
            },
            "threshold": {
                "type": "number",
                "description": "置信度阈值 (0-1)"
            }
        },
        "required": ["action"]
    }`)
}

// Run executes the frigate bridge agent.
func (a *FrigateBridgeAgent) Run(ctx context.Context, args map[string]any,
	session *agent.Session) (<-chan *agent.AgentEvent, error) {
	events := make(chan *agent.AgentEvent, 50)

	go func() {
		defer close(events)

		// Extract arguments
		action := agentcommon.GetString(args, "action", "recent_events")
		cameraName := agentcommon.GetString(args, "camera_name", "")
		objectType := agentcommon.GetString(args, "object_type", "all")
		threshold := agentcommon.GetFloat64(args, "threshold", 0.7)

		// Get time range
		timeStart, timeEnd := agentcommon.ParseTimeRange(args)

		// Agent start event
		a.EmitAgentStart(events, a.Name(), args)

		// Dispatch based on action
		switch action {
		case "recent_events":
			a.handleRecentEvents(ctx, events, cameraName, objectType, timeStart, timeEnd, threshold)
		case "daily_summary":
			a.handleDailySummary(ctx, events, cameraName)
		case "alert_check":
			a.handleAlertCheck(ctx, events, cameraName)
		case "camera_status":
			a.handleCameraStatus(ctx, events, cameraName)
		case "subscribe":
			a.handleSubscribe(ctx, events, cameraName, objectType)
		default:
			agentcommon.EmitUnknownActionError(events, a.Name(), action, frigateValidActions)
		}

		// Agent end
		a.EmitAgentEnd(events, a.Name())
	}()

	return events, nil
}

// handleRecentEvents handles recent events query.
func (a *FrigateBridgeAgent) handleRecentEvents(ctx context.Context, events chan<- *agent.AgentEvent,
	cameraName, objectType string, timeStart, timeEnd int64, threshold float64) {

	a.EmitProgress(events, a.Name(), 20, "正在获取 Frigate 事件...")

	// Default time range: last hour
	now := time.Now().Unix()
	if timeStart == 0 {
		timeStart = now - 3600
	}
	if timeEnd == 0 {
		timeEnd = now
	}

	// Build search query based on object type
	query := a.buildFrigateQuery(objectType, cameraName)

	// Search for events
	var frigateEvents []map[string]any
	if a.searchEngine != nil {
		resp, err := a.searchEngine.Search(ctx, &search.FederatedSearchRequest{
			Query:     query,
			TimeStart: timeStart,
			TimeEnd:   timeEnd,
			Limit:     100,
		})
		if err == nil {
			for _, r := range resp.Results {
				// Filter by threshold
				if float64(r.Score) < threshold {
					continue
				}
				frigateEvents = append(frigateEvents, a.convertToFrigateEvent(r))
			}
		}
	}

	// Intelligent filtering - remove duplicates
	filteredEvents := a.filterDuplicates(frigateEvents)

	// Apply context understanding
	enrichedEvents := a.applyContextUnderstanding(filteredEvents)

	a.EmitProgress(events, a.Name(), 60, "分析事件上下文...")

	// Build result
	result := map[string]any{
		"camera_name":    cameraName,
		"object_type":    objectType,
		"total_count":    len(enrichedEvents),
		"time_start":     timeStart,
		"time_end":       timeEnd,
		"time_range_str": fmt.Sprintf("%s 至 %s", agentcommon.FormatTimestamp(timeStart), agentcommon.FormatTimestamp(timeEnd)),
		"events":         enrichedEvents,
	}

	// Send data event
	a.EmitData(events, a.Name(), "frigate_events", result)

	// Send text summary
	text := a.formatEventsSummary(result)
	a.EmitText(events, a.Name(), text)

	// Send action button
	a.EmitAction(events, a.Name(), "查看摄像头", "open_frigate_camera", map[string]any{
		"camera_name": cameraName,
	})

	a.EmitProgress(events, a.Name(), 100, "获取完成")
}

// handleDailySummary handles daily summary generation.
func (a *FrigateBridgeAgent) handleDailySummary(ctx context.Context, events chan<- *agent.AgentEvent, cameraName string) {
	a.EmitProgress(events, a.Name(), 20, "正在生成 Frigate 日报...")

	// Calculate time range for today
	now := time.Now()
	today := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, now.Location())
	timeStart := today.Unix()
	timeEnd := now.Unix()

	// Collect today's events
	var todayEvents []map[string]any
	if a.searchEngine != nil {
		query := "person car dog cat animal vehicle"
		if cameraName != "" {
			query = cameraName + " " + query
		}

		resp, err := a.searchEngine.Search(ctx, &search.FederatedSearchRequest{
			Query:     query,
			TimeStart: timeStart,
			TimeEnd:   timeEnd,
			Limit:     500,
		})
		if err == nil {
			for _, r := range resp.Results {
				todayEvents = append(todayEvents, a.convertToFrigateEvent(r))
			}
		}
	}

	// Analyze events by type
	eventStats := a.analyzeEventStats(todayEvents)

	// Identify important visitors
	importantEvents := a.identifyImportantEvents(todayEvents)

	// Build daily report
	report := map[string]any{
		"date":             today.Format("2006-01-02"),
		"date_str":         today.Format("2006年1月2日 星期一"),
		"camera_name":      cameraName,
		"total_events":     len(todayEvents),
		"event_stats":      eventStats,
		"important_events": importantEvents,
		"summary":          a.generateDailySummary(eventStats, importantEvents),
		"security_level":   a.calculateSecurityLevel(todayEvents),
	}

	a.EmitProgress(events, a.Name(), 60, "整理报告...")

	// Send data event
	a.EmitData(events, a.Name(), "frigate_daily_report", report)

	// Send text report
	text := a.formatDailyReport(report)
	a.EmitText(events, a.Name(), text)

	// Send action button
	a.EmitAction(events, a.Name(), "查看详情", "view_full_report", map[string]any{
		"date":   today.Format("2006-01-02"),
		"source": "frigate",
	})

	a.EmitProgress(events, a.Name(), 100, "日报生成完成")
}

// handleAlertCheck handles alert check for important events.
func (a *FrigateBridgeAgent) handleAlertCheck(ctx context.Context, events chan<- *agent.AgentEvent, cameraName string) {
	a.EmitProgress(events, a.Name(), 20, "正在检查告警...")

	// Check last 30 minutes
	now := time.Now().Unix()
	timeStart := now - 1800 // 30 minutes

	// Search for alerts
	var alerts []map[string]any
	if a.searchEngine != nil {
		query := "陌生人 stranger unknown alert"
		if cameraName != "" {
			query = cameraName + " " + query
		}

		resp, err := a.searchEngine.Search(ctx, &search.FederatedSearchRequest{
			Query:     query,
			TimeStart: timeStart,
			TimeEnd:   now,
			Limit:     20,
		})
		if err == nil {
			for _, r := range resp.Results {
				alerts = append(alerts, map[string]any{
					"id":          r.ID,
					"timestamp":   r.Timestamp,
					"time_str":    agentcommon.FormatTimestamp(r.Timestamp),
					"camera_name": r.CameraName,
					"description": r.Description,
					"confidence":  r.Score,
					"type":        "alert",
				})
			}
		}
	}

	// Identify critical alerts
	var criticalAlerts []map[string]any
	for _, alert := range alerts {
		conf, _ := alert["confidence"].(float64)
		if conf > 0.8 {
			criticalAlerts = append(criticalAlerts, alert)
		}
	}

	a.EmitProgress(events, a.Name(), 60, "分析告警级别...")

	// Build result
	result := map[string]any{
		"checked_at":      now,
		"checked_at_str":  agentcommon.FormatTimestamp(now),
		"camera_name":     cameraName,
		"total_alerts":    len(alerts),
		"critical_count":  len(criticalAlerts),
		"alerts":          alerts,
		"has_critical":    len(criticalAlerts) > 0,
		"security_status": a.getSecurityStatus(len(criticalAlerts)),
	}

	// Send data event
	a.EmitData(events, a.Name(), "frigate_alert_check", result)

	// Send text summary
	text := a.formatAlertCheck(result)
	a.EmitText(events, a.Name(), text)

	// Send action buttons if critical alerts
	if len(criticalAlerts) > 0 {
		a.EmitAction(events, a.Name(), "查看告警", "view_alerts", map[string]any{
			"camera_name": cameraName,
		})
		a.EmitAction(events, a.Name(), "推送通知", "send_notification", map[string]any{
			"type":  "critical_alert",
			"count": len(criticalAlerts),
		})
	}

	a.EmitProgress(events, a.Name(), 100, "检查完成")
}

// handleCameraStatus handles camera status query.
//
// ★ S10 (2026-10-28, bug #frigate-fake-status) 修复记录:
//
//	修复前: 恒定报告 status="online", fps=30, resolution="1920x1080",
//	        recording=true, last_motion=5分钟前, frigate_version="1.0".
//	        只有 today_events 来自真实检索.
//
//	危害: 用户问"摄像头 cam-3 现在正常吗", 得到的"🟢 在线 / 1920x1080@30FPS /
//	      正在录制"全部与事实无关 —— 摄像头可能早已离线、或根本不存在.
//	      安防场景下这是最危险的一类错误: 让人误以为监控在正常工作.
//
//	修复: 无 Frigate 客户端时明确报告 unavailable, 只保留可由本系统
//	      (检索引擎) 证实的字段, 其余一律标注"未知".
func (a *FrigateBridgeAgent) handleCameraStatus(ctx context.Context, events chan<- *agent.AgentEvent, cameraName string) {
	a.EmitProgress(events, a.Name(), 20, "正在获取摄像头状态...")

	// 本系统**能够**证实的事实: 今日检测事件数 (来自检索引擎).
	todayEvents := 0
	var todayEventsKnown bool
	if a.searchEngine != nil && cameraName != "" {
		now := time.Now()
		today := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, now.Location())
		resp, err := a.searchEngine.Search(ctx, &search.FederatedSearchRequest{
			Query:     cameraName,
			TimeStart: today.Unix(),
			TimeEnd:   now.Unix(),
			Limit:     1,
		})
		if err == nil {
			todayEvents = resp.Total
			todayEventsKnown = true
		}
	}

	if !a.frigateAvailable() {
		// 无 Frigate 客户端: 不编造在线状态/分辨率/帧率/录制状态.
		status := map[string]any{
			"camera_name":        cameraName,
			"status":             "unavailable",
			"data_available":     false,
			"reason":             "未配置 Frigate 服务地址 (FRIGATE_URL), 无法获取设备实时状态",
			"today_events":       todayEvents,
			"today_events_known": todayEventsKnown,
		}
		a.EmitData(events, a.Name(), "frigate_camera_status", status)

		text := fmt.Sprintf("📹 摄像头 %s — 实时状态不可用\n\n", cameraName)
		text += "⚠️ 当前未配置 Frigate 服务, 无法获取设备侧的在线状态、分辨率、帧率与录制状态.\n"
		text += "为避免误导, 这些字段不显示推测值.\n\n"
		if todayEventsKnown {
			text += fmt.Sprintf("📊 今日检测事件: %d —— 此项来自本系统检索, 可信\n", todayEvents)
		} else {
			text += "📊 今日检测事件: 不可用 (检索引擎未就绪)\n"
		}
		a.EmitText(events, a.Name(), text)
		a.EmitProgress(events, a.Name(), 100, "获取完成")
		return
	}

	// 有 Frigate 客户端时才报告设备状态.
	// 注意: 当前尚无真实 HTTP 调用实现, 故此处仍标记 data_available=false;
	//       接入 Frigate API 后改为真实探测结果.
	status := map[string]any{
		"camera_name":        cameraName,
		"status":             "unknown",
		"data_available":     false,
		"reason":             "Frigate 客户端已配置但探测接口尚未实现",
		"today_events":       todayEvents,
		"today_events_known": todayEventsKnown,
	}

	// Send data event
	a.EmitData(events, a.Name(), "frigate_camera_status", status)

	// Send text
	text := a.formatCameraStatus(status)
	a.EmitText(events, a.Name(), text)

	a.EmitProgress(events, a.Name(), 100, "获取完成")
}

// handleSubscribe handles event subscription.
//
// ★ S10 (2026-10-28, bug #frigate-fake-subscribe) 修复记录:
//
//	修复前: 无条件返回 subscribed=true, notification_types=["push","email"],
//	        "✅ 事件订阅成功！...您将收到通知".
//	        但代码库中**没有任何订阅持久化** (无 subscriptions 表, 无订阅管理器),
//	        也没有任何推送/邮件通道会因此被触发.
//
//	危害: 用户以为已配置好告警订阅, 于是不再人工盯屏 —— 而告警永远不会到达.
//	      这与"跌倒检测告警丢失"属同一类安全风险.
//
//	修复: 明确告知订阅能力尚未接入, subscribed=false, 不承诺任何通知.
func (a *FrigateBridgeAgent) handleSubscribe(ctx context.Context, events chan<- *agent.AgentEvent, cameraName, objectType string) {
	a.EmitProgress(events, a.Name(), 20, "正在订阅事件...")

	subscription := map[string]any{
		"subscribed":     false,
		"camera_name":    cameraName,
		"object_type":    objectType,
		"data_available": false,
		"reason":         "事件订阅能力尚未接入: 无订阅持久化与推送通道",
	}

	// Send data event
	a.EmitData(events, a.Name(), "frigate_subscription", subscription)

	// Send text —— 绝不承诺"将收到通知"
	text := "⚠️ 事件订阅尚未接入\n\n"
	text += fmt.Sprintf("摄像头: %s\n", cameraName)
	text += fmt.Sprintf("检测对象: %s\n", objectType)
	text += "\n当前版本没有订阅持久化与推送通道, 因此**本次订阅未生效**,\n"
	text += "系统不会因这次请求向你发送任何通知.\n\n"
	text += "为避免你误以为告警已配置而放松值守, 这里不返回成功.\n\n"
	text += "需要的能力:\n"
	text += "  • 订阅规则持久化 (subscriptions 表)\n"
	text += "  • 事件触发后的推送/邮件通道\n\n"
	text += "在此之前, 你可以用「查询今日事件」或「告警检查」主动查看, \n"
	text += "或让我设置一条告警规则 (alert 类能力) 由系统评估."

	a.EmitText(events, a.Name(), text)

	a.EmitProgress(events, a.Name(), 100, "订阅未生效")
}

// =============================================================================
// Helper Functions
// =============================================================================

// buildFrigateQuery builds search query from object type and camera.
// frigateAvailable reports whether a real Frigate endpoint is configured.
//
// ★ S10 (2026-10-28): frigateURL 此前被赋值后**从未使用** (死字段),
// 说明本 Agent 从未真正与 Frigate 通信. 以它是否为空作为能力探针,
// 是"诚实的单点真相": 没配置地址 ⇒ 明确报告不可用.
func (a *FrigateBridgeAgent) frigateAvailable() bool {
	return strings.TrimSpace(a.frigateURL) != ""
}

func (a *FrigateBridgeAgent) buildFrigateQuery(objectType, cameraName string) string {
	query := "all"

	switch objectType {
	case "person":
		query = "person 人"
	case "car", "vehicle":
		query = "car vehicle 车辆"
	case "dog", "cat", "animal":
		query = "dog cat animal 宠物"
	case "bird":
		query = "bird 鸟"
	}

	if cameraName != "" {
		query = cameraName + " " + query
	}

	return query
}

// convertToFrigateEvent converts search result to Frigate event format.
func (a *FrigateBridgeAgent) convertToFrigateEvent(r search.UnifiedResult) map[string]any {
	// Map class to Frigate label
	label := r.ClassName
	switch r.ClassName {
	case "person":
		label = "person"
	case "car", "vehicle":
		label = "car"
	case "dog":
		label = "dog"
	case "cat":
		label = "cat"
	default:
		label = "unknown"
	}

	return map[string]any{
		"id":          r.ID,
		"timestamp":   r.Timestamp,
		"time_str":    agentcommon.FormatTimestamp(r.Timestamp),
		"camera_name": r.CameraName,
		"camera_id":   r.CameraID,
		"label":       label,
		"confidence":  float64(r.Score),
		"thumbnail":   r.ThumbnailURL,
		"description": r.Description,
		"zone":        a.extractZone(r.CameraName),
		"duration":    0, // Would be calculated from consecutive detections
	}
}

// extractZone extracts zone name from camera name.
func (a *FrigateBridgeAgent) extractZone(cameraName string) string {
	// Common zone patterns
	zones := []string{"front_door", "backyard", "garage", "living_room", "bedroom"}
	for _, zone := range zones {
		if agentcommon.ContainsSubstring(cameraName, zone) {
			return zone
		}
	}
	return "default"
}

// filterDuplicates removes duplicate events based on time window.
func (a *FrigateBridgeAgent) filterDuplicates(events []map[string]any) []map[string]any {
	if len(events) == 0 {
		return events
	}

	// Sort by timestamp
	// Group events within 30-second window as duplicates
	window := int64(30) // seconds

	var filtered []map[string]any
	var lastTimestamp int64 = 0
	var lastCamera string = ""

	for _, event := range events {
		ts := event["timestamp"].(int64)
		camera := event["camera_name"].(string)

		// Skip if within window of same camera
		if ts-lastTimestamp < window && camera == lastCamera {
			continue
		}

		filtered = append(filtered, event)
		lastTimestamp = ts
		lastCamera = camera
	}

	return filtered
}

// applyContextUnderstanding applies intelligent context to events.
func (a *FrigateBridgeAgent) applyContextUnderstanding(events []map[string]any) []map[string]any {
	for _, event := range events {
		label := event["label"].(string)
		confidence := event["confidence"].(float64)

		// Classify importance
		importance := "normal"
		description := ""

		switch label {
		case "person":
			if confidence > 0.9 {
				importance = "important"
				description = "检测到人员"
			}
		case "car", "vehicle":
			importance = "info"
			description = "检测到车辆"
		case "dog", "cat":
			importance = "info"
			description = "检测到宠物"
		default:
			if confidence < 0.7 {
				importance = "low"
				description = "低置信度检测"
			}
		}

		event["importance"] = importance
		event["context"] = description
	}

	return events
}

// analyzeEventStats analyzes event statistics.
func (a *FrigateBridgeAgent) analyzeEventStats(events []map[string]any) map[string]any {
	stats := map[string]any{
		"total":     len(events),
		"by_label":  map[string]int{},
		"by_camera": map[string]int{},
		"by_hour":   map[int]int{},
	}

	labelCount := make(map[string]int)
	cameraCount := make(map[string]int)
	hourCount := make(map[int]int)

	for _, event := range events {
		label := event["label"].(string)
		camera := event["camera_name"].(string)
		ts := event["timestamp"].(int64)

		labelCount[label]++
		cameraCount[camera]++
		hourCount[time.Unix(ts, 0).Hour()]++
	}

	stats["by_label"] = labelCount
	stats["by_camera"] = cameraCount
	stats["by_hour"] = hourCount

	return stats
}

// identifyImportantEvents identifies important visitor events.
func (a *FrigateBridgeAgent) identifyImportantEvents(events []map[string]any) []map[string]any {
	var important []map[string]any

	for _, event := range events {
		// Person detection with high confidence is important
		if event["label"] == "person" && event["confidence"].(float64) > 0.85 {
			important = append(important, event)
		}

		// Package delivery detection (could be enhanced with custom model)
		desc := event["description"].(string)
		if agentcommon.ContainsSubstring(desc, "package") || agentcommon.ContainsSubstring(desc, "快递") {
			important = append(important, event)
		}
	}

	return important
}

// generateDailySummary generates a text summary.
func (a *FrigateBridgeAgent) generateDailySummary(stats map[string]any, important []map[string]any) string {
	total := stats["total"].(int)

	if total == 0 {
		return "今天没有检测到任何事件"
	}

	summary := fmt.Sprintf("今天共检测到 %d 个事件", total)

	if len(important) > 0 {
		summary += fmt.Sprintf("，其中 %d 个重要事件", len(important))
	}

	return summary
}

// calculateSecurityLevel calculates overall security level.
func (a *FrigateBridgeAgent) calculateSecurityLevel(events []map[string]any) string {
	// Count suspicious events
	suspicious := 0
	for _, event := range events {
		conf := event["confidence"].(float64)
		if conf < 0.7 {
			suspicious++
		}
	}

	if suspicious > len(events)/3 {
		return "需要关注"
	}
	if suspicious > 0 {
		return "基本安全"
	}
	return "安全"
}

// getSecurityStatus returns security status based on critical alerts.
func (a *FrigateBridgeAgent) getSecurityStatus(criticalCount int) string {
	if criticalCount > 3 {
		return "🚨 需要立即处理"
	}
	if criticalCount > 0 {
		return "⚠️ 有待处理告警"
	}
	return "✅ 安全"
}

// =============================================================================
// Text Formatters
// =============================================================================

// formatEventsSummary formats events summary text.
func (a *FrigateBridgeAgent) formatEventsSummary(result map[string]any) string {
	total := result["total_count"].(int)
	timeRange := result["time_range_str"].(string)
	events := result["events"].([]map[string]any)

	text := fmt.Sprintf("📹 Frigate 事件 - %s\n\n", timeRange)
	text += fmt.Sprintf("共 %d 个事件\n\n", total)

	// Group by label
	labelGroups := make(map[string][]map[string]any)
	for _, event := range events {
		label := event["label"].(string)
		labelGroups[label] = append(labelGroups[label], event)
	}

	text += "事件统计:\n"
	for label, items := range labelGroups {
		text += fmt.Sprintf("  • %s: %d 次\n", label, len(items))
	}

	return text
}

// formatDailyReport formats daily report text.
func (a *FrigateBridgeAgent) formatDailyReport(report map[string]any) string {
	dateStr := report["date_str"].(string)
	securityLevel := report["security_level"].(string)
	stats := report["event_stats"].(map[string]any)
	important := report["important_events"].([]map[string]any)

	text := fmt.Sprintf("📋 Frigate 日报 - %s\n\n", dateStr)

	text += fmt.Sprintf("🔒 安全状态: %s\n\n", securityLevel)

	text += fmt.Sprintf("📊 事件统计:\n")
	text += fmt.Sprintf("  • 总事件: %d 次\n", stats["total"])

	if labelStats, ok := stats["by_label"].(map[string]int); ok {
		for label, count := range labelStats {
			text += fmt.Sprintf("  • %s: %d\n", label, count)
		}
	}

	if len(important) > 0 {
		text += fmt.Sprintf("\n👤 重要事件:\n")
		for _, event := range important {
			if len(important) > 3 {
				break
			}
			timeStr := event["time_str"].(string)
			text += fmt.Sprintf("  • %s - %s\n", timeStr, event["label"])
		}
	}

	return text
}

// formatAlertCheck formats alert check result.
func (a *FrigateBridgeAgent) formatAlertCheck(result map[string]any) string {
	checkedAt := result["checked_at_str"].(string)
	totalAlerts := result["total_alerts"].(int)
	criticalCount := result["critical_count"].(int)
	securityStatus := result["security_status"].(string)

	text := fmt.Sprintf("🔍 Frigate 告警检查 - %s\n\n", checkedAt)
	text += fmt.Sprintf("%s\n\n", securityStatus)
	text += fmt.Sprintf("检查结果:\n")
	text += fmt.Sprintf("  • 总告警: %d\n", totalAlerts)
	text += fmt.Sprintf("  • 紧急: %d\n", criticalCount)

	return text
}

// formatCameraStatus formats camera status text.
//
// ★ S10 (2026-10-28): 改为**安全取值**. 修复前对所有字段做强制类型断言
// (status["fps"].(int) 等), 一旦字段缺失就 panic ——
// 而"字段缺失"正是无 Frigate 客户端时的正常情形.
// 现在缺失字段一律显示"未知", 绝不 panic, 绝不猜测.
func (a *FrigateBridgeAgent) formatCameraStatus(status map[string]any) string {
	cameraName, _ := status["camera_name"].(string)
	onlineStatus, _ := status["status"].(string)
	dataAvailable, _ := status["data_available"].(bool)

	text := fmt.Sprintf("📹 摄像头状态 - %s\n\n", cameraName)

	// 设备侧状态不可得 ⇒ 明确说明, 不逐项列出推测值.
	if !dataAvailable {
		text += "⚠️ 设备实时状态不可用\n"
		if reason, ok := status["reason"].(string); ok && reason != "" {
			text += "原因: " + reason + "\n"
		}
		text += "\n为避免误导, 在线状态 / 分辨率 / 帧率 / 录制状态均不显示推测值.\n"

		if known, _ := status["today_events_known"].(bool); known {
			if n, ok := status["today_events"].(int); ok {
				text += fmt.Sprintf("\n📊 今日检测事件: %d —— 此项来自本系统检索, 可信\n", n)
			}
		}
		return text
	}

	fps, fpsOK := status["fps"].(int)
	resolution, resOK := status["resolution"].(string)
	todayEvents, eventsOK := status["today_events"].(int)
	recording, recOK := status["recording"].(bool)

	statusIcon := "🟢"
	if onlineStatus != "online" {
		statusIcon = "🔴"
	}
	text += fmt.Sprintf("%s 状态: %s\n", statusIcon, onlineStatus)

	if resOK && fpsOK {
		text += fmt.Sprintf("📐 分辨率: %s @ %d FPS\n", resolution, fps)
	} else {
		text += "📐 分辨率: 未知\n"
	}

	if eventsOK {
		text += fmt.Sprintf("📹 今日事件: %d\n", todayEvents)
	} else {
		text += "📹 今日事件: 未知\n"
	}

	if recOK {
		text += fmt.Sprintf("%s 录像: %s\n",
			map[bool]string{true: "🟢", false: "🔴"}[recording],
			map[bool]string{true: "开启", false: "关闭"}[recording])
	} else {
		text += "🔴 录像: 未知\n"
	}

	return text
}
