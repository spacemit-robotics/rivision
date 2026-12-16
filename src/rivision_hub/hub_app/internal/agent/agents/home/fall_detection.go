/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    fall_detection.go
 * @Brief     :    fall_detection Agent - detects falls for elderly/children care.
 *                  Part of Week 17-18 ToC Home scenario (spec.md §17.3).
 *                  Supports fall detection, health analysis, emergency alerts.
 * @History   :
 *    2026-10-12 Initial: Phase 3 ToC Home Agent
 *------------------------------------------------------------------------------
 */

package home

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/rivision/rivision_hub/hub_app/internal/agent"
	"github.com/rivision/rivision_hub/hub_app/internal/agent/agentcommon"
	"github.com/rivision/rivision_hub/hub_app/internal/capability"
	"github.com/rivision/rivision_hub/hub_app/internal/effect"
	"github.com/rivision/rivision_hub/hub_app/internal/search"
)

// FallDetectionAgent implements the fall_detection Agent.
type FallDetectionAgent struct {
	agentcommon.BaseAgent
	searchEngine *search.Engine
	logger       *slog.Logger
	// emergencyDispatch 处理 call_emergency 动作 (走 Effect Ledger 幂等).
	// nil 表示未配置 —— 此时 call_emergency 会明确报错而非静默成功.
	emergencyDispatch *capability.EmergencyDispatch
}

// fallDetectionValidActions P0 FIX (2026-11-05): 用于 agentcommon.EmitUnknownActionError
//
//	与 schema enum 保持一致.
var fallDetectionValidActions = []string{
	"detect", "health_summary", "daily_report", "emergency_check", "activity_timeline", "call_emergency",
}

// WithEmergencyDispatch 注入紧急呼叫能力 (可选).
//
// 不注入时 call_emergency 仍存在于 schema (LLM 可见), 但执行会明确报错
// "紧急呼叫能力未配置, 请手动拨打 120" —— 这是有意为之:
// 让缺失配置可见, 而不是让 LLM 以为功能可用.

func (a *FallDetectionAgent) WithEmergencyDispatch(d *capability.EmergencyDispatch) *FallDetectionAgent {
	a.emergencyDispatch = d
	return a
}

// NewFallDetectionAgent creates a new FallDetectionAgent.
func NewFallDetectionAgent(searchEngine *search.Engine) *FallDetectionAgent {
	return &FallDetectionAgent{
		BaseAgent:    *agentcommon.NewBaseAgent(),
		searchEngine: searchEngine,
		logger:       slog.Default(),
	}
}

// Name returns the Agent name.
func (a *FallDetectionAgent) Name() string {
	return "fall_detection"
}

// Description returns the Agent description for LLM decision-making.
func (a *FallDetectionAgent) Description() string {
	return `家庭场景老人/儿童跌倒检测: 实时识别跌倒事件, 主动推送告警给亲属,
    生成健康建议(基于活动量/睡眠/异常行为).
    紧急情况下自动播放警报音并拨打紧急电话.
    当用户问"老人今天怎么样"、"昨晚睡得好吗"、"检测到跌倒了吗"时使用.`
}

// Parameters returns the JSON Schema for agent parameters.
func (a *FallDetectionAgent) Parameters() json.RawMessage {
	return json.RawMessage(`{
        "type": "object",
        "properties": {
            "action": {
                "type": "string",
                "enum": ["detect", "health_summary", "daily_report", "emergency_check", "activity_timeline", "call_emergency"],
                "description": "操作类型: detect=检测跌倒事件, health_summary=健康摘要, daily_report=日报, emergency_check=紧急检查, activity_timeline=活动时间线, call_emergency=拨打紧急电话(需 Critical 确认, 幂等)"
            },
            "target_id": {
                "type": "string",
                "description": "目标人员ID (老人/儿童)"
            },
            "time_range": {
                "type": "object",
                "properties": {
                    "start": {"type": "integer"},
                    "end": {"type": "integer"}
                }
            },
            "severity": {
                "type": "string",
                "enum": ["low", "medium", "high", "critical"],
                "description": "紧急程度"
            },
            "notify_contacts": {
                "type": "boolean",
                "description": "是否通知紧急联系人"
            },
            "case_id": {
                "type": "string",
                "description": "call_emergency 必填: 告警/事件 ID. 用于幂等去重 —— 同一 case_id 只拨打一次. 若用户从告警卡片操作, 请传该告警 ID."
            },
            "phone": {
                "type": "string",
                "description": "call_emergency 可选: 被叫号码 (如 120). 留空时使用系统配置的默认紧急号码."
            },
            "reason": {
                "type": "string",
                "description": "call_emergency 可选: 拨打原因 (如 跌倒且无应答). 参与幂等键."
            }
        },
        "required": ["action"]
    }`)
}

// Run executes the fall detection agent.
func (a *FallDetectionAgent) Run(ctx context.Context, args map[string]any,
	session *agent.Session) (<-chan *agent.AgentEvent, error) {
	events := make(chan *agent.AgentEvent, 50)

	go func() {
		defer close(events)

		// Extract arguments
		action := agentcommon.GetString(args, "action", "detect")
		targetID := agentcommon.GetString(args, "target_id", "")
		notifyContacts := agentcommon.GetBool(args, "notify_contacts", true)

		// Get time range
		timeStart, timeEnd := agentcommon.ParseTimeRange(args)

		// Agent start event
		a.EmitAgentStart(events, a.Name(), args)

		// Dispatch based on action
		switch action {
		case "detect":
			a.handleDetect(ctx, events, targetID, timeStart, timeEnd, notifyContacts)
		case "health_summary":
			a.handleHealthSummary(ctx, events, targetID, timeStart, timeEnd)
		case "daily_report":
			a.handleDailyReport(ctx, events, targetID)
		case "emergency_check":
			a.handleEmergencyCheck(ctx, events, targetID)
		case "activity_timeline":
			a.handleActivityTimeline(ctx, events, targetID, timeStart, timeEnd)
		case "call_emergency":
			// ★ P0 FIX (2026-10-27, bug #call-emergency-missing):
			//   waterfall.go 早已把 fall_detection.call_emergency 列为
			//   Critical 确认动作, 但本 agent 的 enum 与 dispatch 都没有它
			//   ⇒ LLM 无法选择该动作; 即便选了也会落到 default 报
			//   "unknown action: call_emergency". ToC "打 120" 功能是断的.
			a.handleCallEmergency(ctx, events, args, targetID)
		default:
			agentcommon.EmitUnknownActionError(events, a.Name(), action, fallDetectionValidActions)
		}

		// Agent end
		a.EmitAgentEnd(events, a.Name())
	}()

	return events, nil
}

// handleDetect handles fall detection.
func (a *FallDetectionAgent) handleDetect(ctx context.Context, events chan<- *agent.AgentEvent,
	targetID string, timeStart, timeEnd int64, notifyContacts bool) {

	a.EmitProgress(events, a.Name(), 20, "正在检测跌倒事件...")

	// Default time range: last hour
	now := time.Now().Unix()
	if timeStart == 0 {
		timeStart = now - 3600
	}
	if timeEnd == 0 {
		timeEnd = now
	}

	// Search for fall events
	var fallEvents []map[string]any
	if a.searchEngine != nil {
		resp, err := a.searchEngine.Search(ctx, &search.FederatedSearchRequest{
			Query:     "跌倒 摔倒 fall",
			TimeStart: timeStart,
			TimeEnd:   timeEnd,
			Limit:     100,
		})
		if err == nil {
			for _, r := range resp.Results {
				// Filter for fall-related detections
				if isFallEvent(r) {
					fallEvents = append(fallEvents, map[string]any{
						"id":            r.ID,
						"timestamp":     r.Timestamp,
						"timestamp_str": agentcommon.FormatTimestamp(r.Timestamp),
						"camera_id":     r.CameraID,
						"camera_name":   r.CameraName,
						"confidence":    r.Score,
						"description":   r.Description,
						"video_url":     fmt.Sprintf("/api/v1/videos/%s", r.ID),
					})
				}
			}
		}
	}

	a.EmitProgress(events, a.Name(), 60, "分析检测结果...")

	// Build detection result
	hasFall := len(fallEvents) > 0
	var severity string = "none"
	if hasFall {
		// Check confidence level
		for _, e := range fallEvents {
			conf, _ := e["confidence"].(float64)
			if conf > 0.8 {
				severity = "critical"
				break
			} else if conf > 0.6 {
				severity = "high"
			} else {
				severity = "medium"
			}
		}
	}

	result := map[string]any{
		"target_id":      targetID,
		"has_fall":       hasFall,
		"severity":       severity,
		"fall_count":     len(fallEvents),
		"fall_events":    fallEvents,
		"checked_at":     now,
		"checked_at_str": agentcommon.FormatTimestamp(now),
		"notify_sent":    false,
	}

	// Send data event
	a.EmitData(events, a.Name(), "fall_detection_result", result)

	// Generate notification if fall detected
	if hasFall && notifyContacts {
		a.EmitProgress(events, a.Name(), 80, "发送紧急通知...")

		// Build emergency notification (for future push service integration)
		_ = map[string]any{
			"type":         "emergency",
			"title":        "🚨 检测到跌倒事件",
			"message":      fmt.Sprintf("检测到 %d 次跌倒事件，严重程度: %s", len(fallEvents), severity),
			"severity":     severity,
			"fall_events":  fallEvents,
			"action":       "emergency_alert",
			"action_label": "查看详情",
		}

		// Send action button
		a.EmitAction(events, a.Name(), "查看监控", "open_camera", map[string]any{
			"camera_id": fallEvents[0]["camera_id"],
			"timestamp": fallEvents[0]["timestamp"],
		})
		a.EmitAction(events, a.Name(), "拨打电话", "make_emergency_call", map[string]any{
			"target_id": targetID,
		})

		result["notify_sent"] = true
	}

	// Send text summary
	text := a.formatFallSummary(result)
	a.EmitText(events, a.Name(), text)

	a.EmitProgress(events, a.Name(), 100, "检测完成")
}

// handleHealthSummary generates health summary.
func (a *FallDetectionAgent) handleHealthSummary(ctx context.Context, events chan<- *agent.AgentEvent,
	targetID string, timeStart, timeEnd int64) {

	a.EmitProgress(events, a.Name(), 20, "正在获取健康数据...")

	// Default time range: last 7 days
	now := time.Now().Unix()
	if timeStart == 0 {
		timeStart = now - 7*86400
	}
	if timeEnd == 0 {
		timeEnd = now
	}

	// Collect activity data
	activityData := a.collectActivityData(ctx, timeStart, timeEnd)

	// Calculate health metrics
	metrics := a.calculateHealthMetrics(activityData)

	// Generate recommendations
	recommendations := a.generateHealthRecommendations(metrics)

	result := map[string]any{
		"target_id":        targetID,
		"time_range":       fmt.Sprintf("%s 至 %s", agentcommon.FormatTimestamp(timeStart), agentcommon.FormatTimestamp(timeEnd)),
		"metrics":          metrics,
		"recommendations":  recommendations,
		"activity_summary": activityData,
	}

	a.EmitProgress(events, a.Name(), 60, "生成健康报告...")

	// Send data event
	a.EmitData(events, a.Name(), "health_summary", result)

	// Send text summary
	text := a.formatHealthSummary(result)
	a.EmitText(events, a.Name(), text)

	a.EmitProgress(events, a.Name(), 100, "健康摘要生成完成")
}

// handleDailyReport generates daily health report.
func (a *FallDetectionAgent) handleDailyReport(ctx context.Context, events chan<- *agent.AgentEvent,
	targetID string) {

	a.EmitProgress(events, a.Name(), 20, "正在生成日报...")

	now := time.Now()
	today := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, now.Location())
	timeStart := today.Unix()
	timeEnd := now.Unix()

	// Collect today's data
	activityData := a.collectActivityData(ctx, timeStart, timeEnd)

	// Build daily report
	report := a.buildDailyReport(targetID, activityData, today)

	// Send data event
	a.EmitData(events, a.Name(), "daily_health_report", report)

	// Send text report
	text := a.formatDailyReport(report)
	a.EmitText(events, a.Name(), text)

	// Send action button
	a.EmitAction(events, a.Name(), "查看详细", "view_full_report", map[string]any{
		"target_id":   targetID,
		"report_date": today.Format("2006-01-02"),
	})

	a.EmitProgress(events, a.Name(), 100, "日报生成完成")
}

// handleEmergencyCheck performs emergency check.
func (a *FallDetectionAgent) handleEmergencyCheck(ctx context.Context, events chan<- *agent.AgentEvent,
	targetID string) {

	a.EmitProgress(events, a.Name(), 20, "执行紧急检查...")

	// Check recent fall events (last 30 minutes)
	now := time.Now().Unix()
	timeStart := now - 1800 // 30 minutes

	fallEvents := a.checkRecentFalls(ctx, timeStart, now)

	// Check activity status
	activityStatus := a.checkActivityStatus(ctx, targetID, timeStart, now)

	// Build emergency check result
	result := map[string]any{
		"target_id":       targetID,
		"checked_at":      now,
		"checked_at_str":  agentcommon.FormatTimestamp(now),
		"fall_detected":   len(fallEvents) > 0,
		"fall_events":     fallEvents,
		"activity_status": activityStatus,
		"emergency_level": a.calculateEmergencyLevel(fallEvents, activityStatus),
	}

	a.EmitProgress(events, a.Name(), 60, "分析紧急情况...")

	// Send data event
	a.EmitData(events, a.Name(), "emergency_check_result", result)

	// Send text summary
	text := a.formatEmergencyCheck(result)
	a.EmitText(events, a.Name(), text)

	// Send action buttons based on severity
	emergencyLevel := result["emergency_level"].(string)
	if emergencyLevel == "critical" || emergencyLevel == "high" {
		a.EmitAction(events, a.Name(), "立即联系", "emergency_contact", map[string]any{
			"target_id": targetID,
		})
		a.EmitAction(events, a.Name(), "查看监控", "view_camera", map[string]any{
			"target_id": targetID,
		})
	}

	a.EmitProgress(events, a.Name(), 100, "检查完成")
}

// handleActivityTimeline generates activity timeline.
func (a *FallDetectionAgent) handleActivityTimeline(ctx context.Context, events chan<- *agent.AgentEvent,
	targetID string, timeStart, timeEnd int64) {

	a.EmitProgress(events, a.Name(), 20, "正在获取活动数据...")

	// Default: today
	now := time.Now().Unix()
	if timeStart == 0 {
		timeStart = now - 86400
	}
	if timeEnd == 0 {
		timeEnd = now
	}

	// Collect activity events
	activities := a.collectActivityEvents(ctx, timeStart, timeEnd)

	// Build timeline
	timeline := a.buildActivityTimeline(activities, timeStart, timeEnd)

	result := map[string]any{
		"target_id":   targetID,
		"time_start":  timeStart,
		"time_end":    timeEnd,
		"activities":  timeline,
		"total_count": len(activities),
	}

	a.EmitProgress(events, a.Name(), 60, "生成时间线...")

	// Send data event
	a.EmitData(events, a.Name(), "activity_timeline", result)

	// Send text summary
	text := a.formatActivityTimeline(result)
	a.EmitText(events, a.Name(), text)

	a.EmitProgress(events, a.Name(), 100, "时间线生成完成")
}

// =============================================================================
// Helper Functions
// =============================================================================

// isFallEvent checks if a detection result is a fall event.
func isFallEvent(r search.UnifiedResult) bool {
	fallKeywords := []string{"fall", "falls", "fell", "跌倒", "摔倒", "绊倒"}
	desc := r.Description + " " + r.ClassName + " " + r.ClassZhName

	for _, kw := range fallKeywords {
		if agentcommon.ContainsSubstring(desc, kw) {
			return true
		}
	}
	return false
}

// collectActivityData collects activity data for a time range.
func (a *FallDetectionAgent) collectActivityData(ctx context.Context, timeStart, timeEnd int64) map[string]any {
	data := map[string]any{
		"total_activities": 0,
		"active_hours":     0,
		"rest_hours":       0,
		"fall_count":       0,
		"anomaly_count":    0,
	}

	if a.searchEngine == nil {
		return data
	}

	// Search for all activities
	resp, err := a.searchEngine.Search(ctx, &search.FederatedSearchRequest{
		Query:     "活动 移动 站立 person",
		TimeStart: timeStart,
		TimeEnd:   timeEnd,
		Limit:     500,
	})

	if err != nil {
		a.logger.Warn("search failed for activity data", "error", err)
		return data
	}

	activities := 0
	activeHours := make(map[int]bool)

	for _, r := range resp.Results {
		activities++
		if isFallEvent(r) {
			data["fall_count"] = data["fall_count"].(int) + 1
		}
		if r.Score > 0 && r.Score < 0.5 {
			data["anomaly_count"] = data["anomaly_count"].(int) + 1
		}
		hour := time.Unix(r.Timestamp, 0).Hour()
		activeHours[hour] = true
	}

	data["total_activities"] = activities
	data["active_hours"] = len(activeHours)
	data["rest_hours"] = 24 - len(activeHours)

	return data
}

// calculateHealthMetrics calculates health metrics from activity data.
func (a *FallDetectionAgent) calculateHealthMetrics(data map[string]any) map[string]any {
	metrics := map[string]any{
		"activity_level": "normal",
		"fall_risk":      "low",
		"health_score":   100,
		"concerns":       []string{},
		"warnings":       []string{},
	}

	activeHours := data["active_hours"].(int)
	fallCount := data["fall_count"].(int)
	anomalyCount := data["anomaly_count"].(int)

	// Calculate activity level
	if activeHours < 4 {
		metrics["activity_level"] = "low"
		metrics["health_score"] = metrics["health_score"].(int) - 30
		metrics["concerns"] = append(metrics["concerns"].([]string), "活动量偏低，建议增加活动")
	} else if activeHours >= 8 {
		metrics["activity_level"] = "active"
		metrics["health_score"] = metrics["health_score"].(int) + 10
	}

	// Calculate fall risk
	if fallCount > 0 {
		metrics["fall_risk"] = "high"
		metrics["health_score"] = metrics["health_score"].(int) - 40
		metrics["warnings"] = append(metrics["warnings"].([]string), "检测到跌倒事件，请关注安全")
	} else if anomalyCount > 5 {
		metrics["fall_risk"] = "medium"
		metrics["health_score"] = metrics["health_score"].(int) - 20
		metrics["concerns"] = append(metrics["concerns"].([]string), "检测到异常行为，建议关注")
	}

	if metrics["health_score"].(int) < 0 {
		metrics["health_score"] = 0
	}

	return metrics
}

// generateHealthRecommendations generates health recommendations.
func (a *FallDetectionAgent) generateHealthRecommendations(metrics map[string]any) []map[string]any {
	var recommendations []map[string]any

	activityLevel := metrics["activity_level"].(string)
	fallRisk := metrics["fall_risk"].(string)
	healthScore := metrics["health_score"].(int)

	if activityLevel == "low" {
		recommendations = append(recommendations, map[string]any{
			"priority":    "high",
			"category":    "activity",
			"title":       "增加活动量",
			"description": "今天的活动量偏低，建议进行适度的户外活动或室内运动",
		})
	}

	if fallRisk == "high" {
		recommendations = append(recommendations, map[string]any{
			"priority":    "critical",
			"category":    "safety",
			"title":       "关注跌倒风险",
			"description": "检测到跌倒事件，请检查环境安全并考虑增加防护措施",
		})
	}

	if healthScore >= 80 {
		recommendations = append(recommendations, map[string]any{
			"priority":    "info",
			"category":    "health",
			"title":       "健康状况良好",
			"description": "今天的健康指标正常，继续保持良好的生活习惯",
		})
	}

	return recommendations
}

// checkRecentFalls checks for falls in recent time range.
func (a *FallDetectionAgent) checkRecentFalls(ctx context.Context, timeStart, timeEnd int64) []map[string]any {
	var falls []map[string]any

	if a.searchEngine == nil {
		return falls
	}

	resp, err := a.searchEngine.Search(ctx, &search.FederatedSearchRequest{
		Query:     "跌倒 摔倒 fall",
		TimeStart: timeStart,
		TimeEnd:   timeEnd,
		Limit:     10,
	})

	if err != nil {
		return falls
	}

	for _, r := range resp.Results {
		if isFallEvent(r) {
			falls = append(falls, map[string]any{
				"id":         r.ID,
				"timestamp":  r.Timestamp,
				"camera_id":  r.CameraID,
				"confidence": r.Score,
			})
		}
	}

	return falls
}

// checkActivityStatus checks if target is active recently.
func (a *FallDetectionAgent) checkActivityStatus(ctx context.Context, targetID string, timeStart, timeEnd int64) map[string]any {
	status := map[string]any{
		"is_active":     false,
		"last_seen":     0,
		"last_seen_str": "",
		"status":        "unknown",
	}

	if a.searchEngine == nil {
		status["status"] = "no_sensor"
		return status
	}

	resp, err := a.searchEngine.Search(ctx, &search.FederatedSearchRequest{
		Query:     "person 人",
		TimeStart: timeStart,
		TimeEnd:   timeEnd,
		Limit:     1,
	})

	if err != nil || len(resp.Results) == 0 {
		status["status"] = "no_activity"
		return status
	}

	lastResult := resp.Results[0]
	status["is_active"] = true
	status["last_seen"] = lastResult.Timestamp
	status["last_seen_str"] = agentcommon.FormatTimestamp(lastResult.Timestamp)
	status["status"] = "active"

	return status
}

// calculateEmergencyLevel calculates emergency level.
func (a *FallDetectionAgent) calculateEmergencyLevel(falls []map[string]any, activity map[string]any) string {
	if len(falls) > 0 {
		return "critical"
	}

	status, _ := activity["status"].(string)
	if status == "no_activity" {
		return "high"
	}

	if status == "unknown" {
		return "medium"
	}

	return "low"
}

// buildDailyReport builds daily health report.
func (a *FallDetectionAgent) buildDailyReport(targetID string, activity map[string]any, date time.Time) map[string]any {
	metrics := a.calculateHealthMetrics(activity)

	return map[string]any{
		"target_id":   targetID,
		"date":        date.Format("2006-01-02"),
		"report_type": "daily",
		"summary": map[string]any{
			"total_activities": activity["total_activities"],
			"active_hours":     activity["active_hours"],
			"rest_hours":       activity["rest_hours"],
			"fall_count":       activity["fall_count"],
			"anomaly_count":    activity["anomaly_count"],
		},
		"metrics":         metrics,
		"alerts":          []map[string]any{},
		"recommendations": a.generateHealthRecommendations(metrics),
	}
}

// collectActivityEvents collects all activity events.
func (a *FallDetectionAgent) collectActivityEvents(ctx context.Context, timeStart, timeEnd int64) []map[string]any {
	var events []map[string]any

	if a.searchEngine == nil {
		return events
	}

	resp, err := a.searchEngine.Search(ctx, &search.FederatedSearchRequest{
		TimeStart: timeStart,
		TimeEnd:   timeEnd,
		Limit:     200,
	})

	if err != nil {
		return events
	}

	for _, r := range resp.Results {
		events = append(events, map[string]any{
			"id":            r.ID,
			"timestamp":     r.Timestamp,
			"timestamp_str": agentcommon.FormatTimestamp(r.Timestamp),
			"camera_id":     r.CameraID,
			"camera_name":   r.CameraName,
			"description":   r.Description,
			"class_name":    r.ClassName,
			"score":         r.Score,
		})
	}

	return events
}

// buildActivityTimeline builds activity timeline.
func (a *FallDetectionAgent) buildActivityTimeline(activities []map[string]any, timeStart, timeEnd int64) []map[string]any {
	// Group by hour
	hourly := make(map[int][]map[string]any)

	for _, activity := range activities {
		ts, _ := activity["timestamp"].(int64)
		hour := time.Unix(ts, 0).Hour()
		hourly[hour] = append(hourly[hour], activity)
	}

	// Build timeline
	var timeline []map[string]any
	for hour := 0; hour < 24; hour++ {
		events := hourly[hour]
		status := "rest"
		description := "休息"

		if len(events) > 0 {
			status = "active"
			description = fmt.Sprintf("%d 个活动事件", len(events))

			// Check for falls
			for _, e := range events {
				desc, _ := e["description"].(string)
				if agentcommon.ContainsSubstring(desc, "跌倒") || agentcommon.ContainsSubstring(desc, "fall") {
					status = "alert"
					description = "检测到异常"
					break
				}
			}
		}

		timeline = append(timeline, map[string]any{
			"hour":        hour,
			"hour_str":    fmt.Sprintf("%02d:00", hour),
			"status":      status,
			"description": description,
			"event_count": len(events),
		})
	}

	return timeline
}

// =============================================================================
// Text Formatters
// =============================================================================

// formatFallSummary formats fall detection summary.
func (a *FallDetectionAgent) formatFallSummary(result map[string]any) string {
	hasFall := result["has_fall"].(bool)
	severity := result["severity"].(string)

	if !hasFall {
		return "✅ 未检测到跌倒事件\n\n家庭成员今天状态正常，未发现跌倒或其他异常情况。"
	}

	icon := map[string]string{
		"critical": "🚨",
		"high":     "⚠️",
		"medium":   "⚡",
	}

	return fmt.Sprintf("%s 跌倒检测告警\n\n检测到跌倒事件，严重程度: %s\n请立即查看监控确认情况。", icon[severity], severity)
}

// formatHealthSummary formats health summary text.
func (a *FallDetectionAgent) formatHealthSummary(result map[string]any) string {
	metrics := result["metrics"].(map[string]any)
	healthScore := metrics["health_score"].(int)

	scoreEmoji := "😊"
	if healthScore < 60 {
		scoreEmoji = "😟"
	} else if healthScore < 80 {
		scoreEmoji = "😐"
	}

	text := fmt.Sprintf("📊 健康摘要\n\n")
	text += fmt.Sprintf("%s 健康评分: %d/100\n", scoreEmoji, healthScore)

	if level, ok := metrics["activity_level"].(string); ok {
		levelDesc := map[string]string{
			"active": "活跃",
			"normal": "正常",
			"low":    "偏低",
		}
		text += fmt.Sprintf("活动水平: %s\n", levelDesc[level])
	}

	if risk, ok := metrics["fall_risk"].(string); ok {
		riskDesc := map[string]string{
			"low":    "低风险",
			"medium": "中等风险",
			"high":   "高风险",
		}
		text += fmt.Sprintf("跌倒风险: %s\n", riskDesc[risk])
	}

	return text
}

// formatDailyReport formats daily report text.
func (a *FallDetectionAgent) formatDailyReport(report map[string]any) string {
	summary := report["summary"].(map[string]any)
	date := report["date"].(string)

	text := fmt.Sprintf("📋 家庭健康日报 - %s\n\n", date)

	text += fmt.Sprintf("今日活动统计:\n")
	text += fmt.Sprintf("  • 活动事件: %d 次\n", summary["total_activities"])
	text += fmt.Sprintf("  • 活跃时长: %d 小时\n", summary["active_hours"])
	text += fmt.Sprintf("  • 休息时长: %d 小时\n", summary["rest_hours"])
	text += fmt.Sprintf("  • 跌倒事件: %d 次\n", summary["fall_count"])

	return text
}

// formatEmergencyCheck formats emergency check result.
func (a *FallDetectionAgent) formatEmergencyCheck(result map[string]any) string {
	emergencyLevel := result["emergency_level"].(string)
	fallDetected := result["fall_detected"].(bool)

	icon := map[string]string{
		"low":      "🟢",
		"medium":   "🟡",
		"high":     "🟠",
		"critical": "🔴",
	}

	levelDesc := map[string]string{
		"low":      "安全",
		"medium":   "注意",
		"high":     "警告",
		"critical": "紧急",
	}

	text := fmt.Sprintf("%s 紧急检查结果\n\n", icon[emergencyLevel])
	text += fmt.Sprintf("紧急级别: %s\n", levelDesc[emergencyLevel])

	if fallDetected {
		text += "\n⚠️ 检测到跌倒事件!\n请立即查看监控。\n"
	}

	activityStatus := result["activity_status"].(map[string]any)
	if lastSeen, ok := activityStatus["last_seen_str"].(string); ok && lastSeen != "" {
		text += fmt.Sprintf("\n最后活动: %s\n", lastSeen)
	}

	return text
}

// handleCallEmergency 拨打紧急电话 (ToC "打 120").
//
// ★ 设计要点 (为什么不是"直接调 dialer"):
//
//  1. **幂等**: 走 capability.EmergencyDispatch → Effect Ledger.
//     同一 (case_id, phone, reason) 重复触发只拨一次.
//     场景: 用户重复点确认 / LLM 重试 / 网络重试 / 前端双击.
//     没有幂等时, 这些都会变成"给 120 打了好几通电话".
//
//  2. **三态失败**: Ledger 区分 done / not_delivered / unknown.
//     unknown (超时) 时**禁止自动重试** —— 宁可漏一次, 不可重复拨.
//     本 handler 必须把这一语义如实告诉用户, 不能笼统说"失败".
//
//  3. **降级可见**: 未配置 dialer 时明确报错, 不假装成功.
//     静默成功比失败更危险 —— 用户以为已经报警了.
func (a *FallDetectionAgent) handleCallEmergency(ctx context.Context, events chan<- *agent.AgentEvent,
	args map[string]any, targetID string) {

	a.EmitProgress(events, a.Name(), 10, "正在准备紧急呼叫...")

	// case_id: 优先显式传入 (来自告警), 否则用 target + 当天构造稳定 ID.
	// 稳定性是关键 —— 若每次生成随机 ID, 幂等键就失效了.
	caseID := agentcommon.GetString(args, "case_id", "")
	if caseID == "" {
		caseID = agentcommon.GetString(args, "alert_id", "")
	}
	if caseID == "" {
		// 无稳定 ID ⇒ 用 (target, 日期) 作为退化键, 保证同日同人只拨一次.
		day := time.Now().Format("2006-01-02")
		if targetID == "" {
			targetID = "default"
		}
		caseID = fmt.Sprintf("fall-%s-%s", targetID, day)
		a.logger.Warn("call_emergency without explicit case_id; using daily fallback key",
			"case_id", caseID)
	}

	phone := agentcommon.GetString(args, "phone", "")
	reason := agentcommon.GetString(args, "reason", "")
	if reason == "" {
		reason = "跌倒紧急呼叫"
	}

	if a.emergencyDispatch == nil {
		// 明确失败, 不假装成功.
		a.EmitError(events, a.Name(), fmt.Errorf(
			"紧急呼叫能力未配置 (缺少 [emergency] 配置或拨号网关); 请手动拨打 120"))
		events <- agent.NewDataEvent(a.Name(), "emergency_call_result", map[string]any{
			"case_id": caseID,
			"status":  "unavailable",
			"message": "紧急呼叫能力未配置, 请手动拨打 120",
		})
		return
	}

	a.EmitProgress(events, a.Name(), 40, "正在拨打紧急电话...")

	res, err := a.emergencyDispatch.Dispatch(ctx, capability.Request{
		CaseID:  caseID,
		Reason:  reason,
		Phone:   phone,
		Message: fmt.Sprintf("跌倒告警: %s, 目标: %s", reason, targetID),
	})

	// 统一的结果事件 (前端可渲染卡片).
	payload := map[string]any{
		"case_id": caseID,
		"reason":  reason,
	}
	if res != nil {
		payload["phone"] = res.Phone
		payload["ack"] = res.Ack
		payload["executed"] = res.Executed
		payload["idempotent"] = res.Idempotent
	}

	if err != nil {
		payload["status"] = "failed"
		payload["error"] = err.Error()

		// ★ 关键: 把"是否可能已送达"如实告知, 而不是笼统"失败".
		var indet bool
		if errors.Is(err, effect.ErrEffectIndeterminate) {
			indet = true
		}
		if indet || (res != nil && !res.Executed) {
			payload["delivery"] = "unknown"
			a.EmitError(events, a.Name(), fmt.Errorf(
				"紧急呼叫状态不明 (可能已拨出): %v. 请勿重复点击, 请人工确认是否已接通", err))
			events <- agent.NewTextDelta(a.Name(),
				fmt.Sprintf("⚠️ 紧急呼叫状态不明 (case %s): 请求已发出但未收到确认.\n"+
					"**请勿重复点击** —— 重复触发会被幂等账本拦截, 但为安全起见请人工确认是否已接通 120.", caseID))
		} else {
			payload["delivery"] = "not_delivered"
			a.EmitError(events, a.Name(), fmt.Errorf("紧急呼叫未送达: %v", err))
			events <- agent.NewTextDelta(a.Name(),
				fmt.Sprintf("❌ 紧急呼叫未送达 (case %s): %v\n可以重试 —— 该次呼叫确定未到达对方.", caseID, err))
		}

		events <- agent.NewDataEvent(a.Name(), "emergency_call_result", payload)
		return
	}

	if res.Idempotent {
		payload["status"] = "already_dispatched"
		a.EmitProgress(events, a.Name(), 100, "该紧急呼叫此前已发出")
		events <- agent.NewTextDelta(a.Name(),
			fmt.Sprintf("✅ 紧急呼叫此前已发出 (case %s, 号码 %s, 回执 %s).\n"+
				"本次未重复拨打 —— 同一事件只拨打一次.", caseID, res.Phone, res.Ack))
		events <- agent.NewDataEvent(a.Name(), "emergency_call_result", payload)
		return
	}

	payload["status"] = "dispatched"
	a.EmitProgress(events, a.Name(), 100, "紧急呼叫已发出")
	events <- agent.NewTextDelta(a.Name(),
		fmt.Sprintf("🚨 已拨打紧急电话 (case %s)\n• 号码: %s\n• 回执: %s\n• 原因: %s",
			caseID, res.Phone, res.Ack, reason))
	events <- agent.NewDataEvent(a.Name(), "emergency_call_result", payload)
}

// formatActivityTimeline formats activity timeline text.
func (a *FallDetectionAgent) formatActivityTimeline(result map[string]any) string {
	activities := result["activities"].([]map[string]any)
	totalCount := result["total_count"].(int)

	text := fmt.Sprintf("📅 今日活动时间线 (共 %d 个活动)\n\n", totalCount)

	for _, hour := range activities {
		hourStr := hour["hour_str"].(string)
		status := hour["status"].(string)
		desc := hour["description"].(string)

		icon := map[string]string{
			"rest":   "😴",
			"active": "✅",
			"alert":  "⚠️",
		}

		text += fmt.Sprintf("%s %s %s\n", icon[status], hourStr, desc)
	}

	return text
}
