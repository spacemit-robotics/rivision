/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    daily_life.go
 * @Brief     :    daily_life Agent - analyzes daily life patterns and routines.
 *                  Part of Week 17-18 ToC Home scenario (spec.md §17.3).
 *                  Supports daily summary, anomaly detection, routine analysis.
 * @History   :
 *    2026-10-12 Initial: Phase 3 ToC Home Agent
 *------------------------------------------------------------------------------
 */

package home

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"time"

	"github.com/rivision/rivision_hub/hub_app/internal/agent"
	"github.com/rivision/rivision_hub/hub_app/internal/agent/agentcommon"
	"github.com/rivision/rivision_hub/hub_app/internal/search"
)

// DailyLifeAgent implements the daily_life Agent.
type DailyLifeAgent struct {
	agentcommon.BaseAgent
	searchEngine *search.Engine
	logger       *slog.Logger
}

// dailyLifeValidActions P0 FIX (2026-11-05): 用于 agentcommon.EmitUnknownActionError
//
//	与 schema enum 保持一致.
var dailyLifeValidActions = []string{
	"daily_summary", "family_report", "routine_analysis", "anomaly_detection", "member_activity",
}

// NewDailyLifeAgent creates a new DailyLifeAgent.
func NewDailyLifeAgent(searchEngine *search.Engine) *DailyLifeAgent {
	return &DailyLifeAgent{
		BaseAgent:    *agentcommon.NewBaseAgent(),
		searchEngine: searchEngine,
		logger:       slog.Default(),
	}
}

// Name returns the Agent name.
func (a *DailyLifeAgent) Name() string {
	return "daily_life"
}

// Description returns the Agent description for LLM decision-making.
func (a *DailyLifeAgent) Description() string {
	return `家庭日常生活分析: 识别家庭成员活动规律, 异常行为检测, 健康建议.
    当用户问"家里人都做了什么"、"今天有什么异常"、"生成家庭日报"、"分析生活习惯"时使用.`
}

// Parameters returns the JSON Schema for agent parameters.
func (a *DailyLifeAgent) Parameters() json.RawMessage {
	return json.RawMessage(`{
        "type": "object",
        "properties": {
            "action": {
                "type": "string",
                "enum": ["daily_summary", "family_report", "routine_analysis", "anomaly_detection", "member_activity"],
                "description": "操作类型: daily_summary=日总结, family_report=家庭报告, routine_analysis=习惯分析, anomaly_detection=异常检测, member_activity=成员活动"
            },
            "member_id": {
                "type": "string",
                "description": "成员ID (可选，用于个人分析)"
            },
            "date": {
                "type": "string",
                "description": "日期 (YYYY-MM-DD格式，默认今天)"
            },
            "time_range": {
                "type": "object",
                "properties": {
                    "start": {"type": "integer"},
                    "end": {"type": "integer"}
                }
            }
        },
        "required": ["action"]
    }`)
}

// Run executes the daily life agent.
func (a *DailyLifeAgent) Run(ctx context.Context, args map[string]any,
	session *agent.Session) (<-chan *agent.AgentEvent, error) {
	events := make(chan *agent.AgentEvent, 50)

	go func() {
		defer close(events)

		// Extract arguments
		action := agentcommon.GetString(args, "action", "daily_summary")
		memberID := agentcommon.GetString(args, "member_id", "")
		dateStr := agentcommon.GetString(args, "date", "")

		// Get time range
		timeStart, timeEnd := agentcommon.ParseTimeRange(args)

		// Agent start event
		a.EmitAgentStart(events, a.Name(), args)

		// Dispatch based on action
		switch action {
		case "daily_summary":
			a.handleDailySummary(ctx, events, dateStr)
		case "family_report":
			a.handleFamilyReport(ctx, events, dateStr)
		case "routine_analysis":
			a.handleRoutineAnalysis(ctx, events, memberID, timeStart, timeEnd)
		case "anomaly_detection":
			a.handleAnomalyDetection(ctx, events, dateStr)
		case "member_activity":
			a.handleMemberActivity(ctx, events, memberID, timeStart, timeEnd)
		default:
			agentcommon.EmitUnknownActionError(events, a.Name(), action, dailyLifeValidActions)
		}

		// Agent end
		a.EmitAgentEnd(events, a.Name())
	}()

	return events, nil
}

// handleDailySummary generates daily life summary.
func (a *DailyLifeAgent) handleDailySummary(ctx context.Context, events chan<- *agent.AgentEvent, dateStr string) {
	a.EmitProgress(events, a.Name(), 20, "正在获取今日数据...")

	// Parse date
	var date time.Time
	if dateStr != "" {
		var err error
		date, err = time.Parse("2006-01-02", dateStr)
		if err != nil {
			date = time.Now()
		}
	} else {
		date = time.Now()
	}

	// Calculate time range for the day
	dayStart := time.Date(date.Year(), date.Month(), date.Day(), 0, 0, 0, 0, date.Location())
	dayEnd := dayStart.Add(24 * time.Hour)
	timeStart := dayStart.Unix()
	timeEnd := dayEnd.Unix()

	// Collect activities
	activities := a.collectDayActivities(ctx, timeStart, timeEnd)

	// Analyze activities
	analysis := a.analyzeDayActivities(activities)

	// Build summary
	summary := map[string]any{
		"date":         date.Format("2006-01-02"),
		"date_str":     date.Format("2006年1月2日"),
		"weekday":      date.Weekday().String(),
		"activities":   analysis,
		"total_events": len(activities),
	}

	a.EmitProgress(events, a.Name(), 60, "生成总结...")

	// Send data event
	a.EmitData(events, a.Name(), "daily_life_summary", summary)

	// Send text summary
	text := a.formatDailySummary(summary)
	a.EmitText(events, a.Name(), text)

	a.EmitProgress(events, a.Name(), 100, "总结生成完成")
}

// handleFamilyReport generates comprehensive family report.
func (a *DailyLifeAgent) handleFamilyReport(ctx context.Context, events chan<- *agent.AgentEvent, dateStr string) {
	a.EmitProgress(events, a.Name(), 20, "正在生成家庭报告...")

	// Parse date
	var date time.Time
	if dateStr != "" {
		var err error
		date, err = time.Parse("2006-01-02", dateStr)
		if err != nil {
			date = time.Now()
		}
	} else {
		date = time.Now()
	}

	// Calculate time range for the day
	dayStart := time.Date(date.Year(), date.Month(), date.Day(), 0, 0, 0, 0, date.Location())
	dayEnd := dayStart.Add(24 * time.Hour)
	timeStart := dayStart.Unix()
	timeEnd := dayEnd.Unix()

	// Collect activities for all family members
	activities := a.collectDayActivities(ctx, timeStart, timeEnd)

	// Analyze by member
	memberActivities := a.analyzeByMember(activities)

	// Detect anomalies
	anomalies := a.detectAnomalies(activities)

	// Generate insights
	insights := a.generateFamilyInsights(memberActivities, anomalies)

	// Build report
	report := map[string]any{
		"date":          date.Format("2006-01-02"),
		"date_str":      date.Format("2006年1月2日 星期一"),
		"weekday":       date.Weekday().String(),
		"member_count":  len(memberActivities),
		"total_events":  len(activities),
		"members":       memberActivities,
		"anomalies":     anomalies,
		"insights":      insights,
		"health_alerts": []string{},
	}

	// Check for health alerts
	healthAlerts := a.checkHealthAlerts(activities)
	report["health_alerts"] = healthAlerts

	a.EmitProgress(events, a.Name(), 60, "整理报告...")

	// Send data event
	a.EmitData(events, a.Name(), "family_report", report)

	// Send text report
	text := a.formatFamilyReport(report)
	a.EmitText(events, a.Name(), text)

	// Send action button
	a.EmitAction(events, a.Name(), "查看详细", "view_full_report", map[string]any{
		"date": date.Format("2006-01-02"),
	})

	a.EmitProgress(events, a.Name(), 100, "报告生成完成")
}

// handleRoutineAnalysis analyzes daily routines.
func (a *DailyLifeAgent) handleRoutineAnalysis(ctx context.Context, events chan<- *agent.AgentEvent,
	memberID string, timeStart, timeEnd int64) {

	a.EmitProgress(events, a.Name(), 20, "正在收集数据...")

	// Default: last 7 days
	now := time.Now().Unix()
	if timeStart == 0 {
		timeStart = now - 7*86400
	}
	if timeEnd == 0 {
		timeEnd = now
	}

	// Collect weekly activities
	activities := a.collectDayActivities(ctx, timeStart, timeEnd)

	// Analyze routines
	routines := a.analyzeRoutines(activities)

	// Build routine analysis
	analysis := map[string]any{
		"member_id":      memberID,
		"time_start":     timeStart,
		"time_end":       timeEnd,
		"time_range_str": fmt.Sprintf("%s 至 %s", agentcommon.FormatTimestamp(timeStart), agentcommon.FormatTimestamp(timeEnd)),
		"routines":       routines,
		"insights":       a.generateRoutineInsights(routines),
	}

	a.EmitProgress(events, a.Name(), 60, "分析生活规律...")

	// Send data event
	a.EmitData(events, a.Name(), "routine_analysis", analysis)

	// Send text
	text := a.formatRoutineAnalysis(analysis)
	a.EmitText(events, a.Name(), text)

	a.EmitProgress(events, a.Name(), 100, "分析完成")
}

// handleAnomalyDetection detects anomalies in daily life.
func (a *DailyLifeAgent) handleAnomalyDetection(ctx context.Context, events chan<- *agent.AgentEvent, dateStr string) {
	a.EmitProgress(events, a.Name(), 20, "正在检测异常...")

	// Parse date
	var date time.Time
	if dateStr != "" {
		var err error
		date, err = time.Parse("2006-01-02", dateStr)
		if err != nil {
			date = time.Now()
		}
	} else {
		date = time.Now()
	}

	// Calculate time range for the day
	dayStart := time.Date(date.Year(), date.Month(), date.Day(), 0, 0, 0, 0, date.Location())
	dayEnd := dayStart.Add(24 * time.Hour)
	timeStart := dayStart.Unix()
	timeEnd := dayEnd.Unix()

	// Collect activities
	activities := a.collectDayActivities(ctx, timeStart, timeEnd)

	// Detect anomalies
	anomalies := a.detectAnomalies(activities)

	// Build result
	result := map[string]any{
		"date":          date.Format("2006-01-02"),
		"date_str":      date.Format("2006年1月2日"),
		"total_events":  len(activities),
		"anomaly_count": len(anomalies),
		"anomalies":     anomalies,
		"risk_level":    a.calculateRiskLevel(anomalies),
	}

	a.EmitProgress(events, a.Name(), 60, "分析异常情况...")

	// Send data event
	a.EmitData(events, a.Name(), "anomaly_detection_result", result)

	// Send text
	text := a.formatAnomalyResult(result)
	a.EmitText(events, a.Name(), text)

	// Send action if anomalies found
	if len(anomalies) > 0 {
		a.EmitAction(events, a.Name(), "查看详情", "view_anomalies", map[string]any{
			"date": date.Format("2006-01-02"),
		})
	}

	a.EmitProgress(events, a.Name(), 100, "检测完成")
}

// handleMemberActivity analyzes specific member's activity.
func (a *DailyLifeAgent) handleMemberActivity(ctx context.Context, events chan<- *agent.AgentEvent,
	memberID string, timeStart, timeEnd int64) {

	a.EmitProgress(events, a.Name(), 20, "正在获取活动数据...")

	// Default: today
	now := time.Now().Unix()
	if timeStart == 0 {
		timeStart = now - 86400
	}
	if timeEnd == 0 {
		timeEnd = now
	}

	// Collect activities
	activities := a.collectDayActivities(ctx, timeStart, timeEnd)

	// Filter for member
	memberActivities := a.filterByMember(activities, memberID)

	// Analyze member activity
	analysis := a.analyzeMemberActivity(memberActivities, memberID, timeStart, timeEnd)

	a.EmitProgress(events, a.Name(), 60, "分析活动模式...")

	// Send data event
	a.EmitData(events, a.Name(), "member_activity_analysis", analysis)

	// Send text
	text := a.formatMemberActivity(analysis)
	a.EmitText(events, a.Name(), text)

	a.EmitProgress(events, a.Name(), 100, "分析完成")
}

// =============================================================================
// Helper Functions
// =============================================================================

// collectDayActivities collects all activities for a day.
func (a *DailyLifeAgent) collectDayActivities(ctx context.Context, timeStart, timeEnd int64) []map[string]any {
	var activities []map[string]any

	if a.searchEngine == nil {
		return activities
	}

	resp, err := a.searchEngine.Search(ctx, &search.FederatedSearchRequest{
		Query:     "person 人 活动 activity",
		TimeStart: timeStart,
		TimeEnd:   timeEnd,
		Limit:     500,
	})

	if err != nil {
		a.logger.Warn("search failed for daily activities", "error", err)
		return activities
	}

	for _, r := range resp.Results {
		ts := time.Unix(r.Timestamp, 0)
		activities = append(activities, map[string]any{
			"id":          r.ID,
			"timestamp":   r.Timestamp,
			"hour":        ts.Hour(),
			"time_str":    agentcommon.FormatTimestamp(r.Timestamp),
			"camera_id":   r.CameraID,
			"camera_name": r.CameraName,
			"description": r.Description,
			"class_name":  r.ClassName,
			"score":       r.Score,
			"location":    r.CameraName,
		})
	}

	return activities
}

// analyzeDayActivities analyzes activities for the day.
func (a *DailyLifeAgent) analyzeDayActivities(activities []map[string]any) map[string]any {
	// Group by hour
	hourly := make(map[int][]map[string]any)
	hourlyCount := make(map[int]int)

	for _, activity := range activities {
		hour := activity["hour"].(int)
		hourly[hour] = append(hourly[hour], activity)
		hourlyCount[hour]++
	}

	// Find peak hours
	var peakHour int
	var peakCount int
	for hour, count := range hourlyCount {
		if count > peakCount {
			peakCount = count
			peakHour = hour
		}
	}

	// Calculate statistics
	activeHours := 0
	for _, count := range hourlyCount {
		if count > 0 {
			activeHours++
		}
	}

	// Group by location
	locationCount := make(map[string]int)
	for _, activity := range activities {
		location := activity["camera_name"].(string)
		if location == "" {
			location = "未知"
		}
		locationCount[location]++
	}

	return map[string]any{
		"total_events":   len(activities),
		"active_hours":   activeHours,
		"peak_hour":      peakHour,
		"peak_count":     peakCount,
		"hourly_count":   hourlyCount,
		"location_count": locationCount,
	}
}

// analyzeByMember analyzes activities grouped by family member.
func (a *DailyLifeAgent) analyzeByMember(activities []map[string]any) []map[string]any {
	// Group by camera (as proxy for member/location)
	cameraActivities := make(map[string][]map[string]any)

	for _, activity := range activities {
		cameraID := activity["camera_id"].(string)
		cameraActivities[cameraID] = append(cameraActivities[cameraID], activity)
	}

	// Build member analysis
	var members []map[string]any
	for cameraID, acts := range cameraActivities {
		// Calculate statistics
		var hours []int
		firstSeen := int64(0)
		lastSeen := int64(0)

		for _, act := range acts {
			ts := act["timestamp"].(int64)
			if firstSeen == 0 || ts < firstSeen {
				firstSeen = ts
			}
			if ts > lastSeen {
				lastSeen = ts
			}
			hours = append(hours, act["hour"].(int))
		}

		members = append(members, map[string]any{
			"member_id":      cameraID,
			"member_name":    acts[0]["camera_name"],
			"activity_count": len(acts),
			"first_seen":     firstSeen,
			"last_seen":      lastSeen,
			"first_seen_str": agentcommon.FormatTimestamp(firstSeen),
			"last_seen_str":  agentcommon.FormatTimestamp(lastSeen),
			"active_hours":   len(hours),
			"activities":     acts,
		})
	}

	return members
}

// detectAnomalies detects anomalies in activities.
func (a *DailyLifeAgent) detectAnomalies(activities []map[string]any) []map[string]any {
	var anomalies []map[string]any

	// Check for unusual activity patterns
	anomalyKeywords := []string{"异常", "可疑", "陌生人", "入侵", "违停"}

	for _, activity := range activities {
		desc := activity["description"].(string)

		for _, keyword := range anomalyKeywords {
			if agentcommon.ContainsSubstring(desc, keyword) {
				anomalies = append(anomalies, map[string]any{
					"type":        "unusual_activity",
					"severity":    "medium",
					"timestamp":   activity["timestamp"],
					"time_str":    activity["time_str"],
					"camera_id":   activity["camera_id"],
					"camera_name": activity["camera_name"],
					"description": desc,
				})
				break
			}
		}

		// Check for low confidence detections
		score, _ := activity["score"].(float64)
		if score > 0 && score < 0.5 {
			anomalies = append(anomalies, map[string]any{
				"type":        "low_confidence",
				"severity":    "low",
				"timestamp":   activity["timestamp"],
				"time_str":    activity["time_str"],
				"camera_id":   activity["camera_id"],
				"description": fmt.Sprintf("低置信度检测: %s", desc),
				"confidence":  score,
			})
		}
	}

	return anomalies
}

// generateFamilyInsights generates insights for the family.
func (a *DailyLifeAgent) generateFamilyInsights(members []map[string]any, anomalies []map[string]any) []string {
	var insights []string

	// Activity insight
	if len(members) > 2 {
		insights = append(insights, "👨‍👩‍👧‍👦 家庭成员都有活动记录")
	}

	// Anomaly insight
	if len(anomalies) == 0 {
		insights = append(insights, "✅ 今天没有检测到异常活动")
	} else if len(anomalies) < 3 {
		insights = append(insights, "⚠️ 检测到少量异常，建议关注")
	} else {
		insights = append(insights, "🚨 检测到多处异常，请仔细检查")
	}

	return insights
}

// checkHealthAlerts checks for health-related alerts.
func (a *DailyLifeAgent) checkHealthAlerts(activities []map[string]any) []string {
	var alerts []string

	// Check for fall-like events
	fallKeywords := []string{"跌倒", "摔倒", "fall"}
	for _, activity := range activities {
		desc := activity["description"].(string)
		for _, kw := range fallKeywords {
			if agentcommon.ContainsSubstring(desc, kw) {
				alerts = append(alerts, fmt.Sprintf("⚠️ %s 检测到疑似跌倒事件", activity["time_str"]))
				break
			}
		}
	}

	// Check for no activity (elderly alone)
	if len(activities) < 5 {
		alerts = append(alerts, "📉 今日活动量偏低，可能需要关注")
	}

	return alerts
}

// analyzeRoutines analyzes daily routines.
func (a *DailyLifeAgent) analyzeRoutines(activities []map[string]any) []map[string]any {
	// Group by hour across all days
	hourlyAvg := make(map[int]float64)
	hourlyCount := make(map[int]int)

	for _, activity := range activities {
		hour := activity["hour"].(int)
		hourlyCount[hour]++
	}

	// Calculate average per day (assuming 7 days)
	days := 7
	for hour, count := range hourlyCount {
		hourlyAvg[hour] = float64(count) / float64(days)
	}

	// Find routine patterns
	var routines []map[string]any

	// Morning routine (6-9)
	morningCount := 0
	for h := 6; h <= 9; h++ {
		morningCount += hourlyCount[h]
	}
	if morningCount > 10 {
		routines = append(routines, map[string]any{
			"time":      "6:00-9:00",
			"label":     "早间活动",
			"intensity": morningCount,
		})
	}

	// Afternoon routine (14-17)
	afternoonCount := 0
	for h := 14; h <= 17; h++ {
		afternoonCount += hourlyCount[h]
	}
	if afternoonCount > 10 {
		routines = append(routines, map[string]any{
			"time":      "14:00-17:00",
			"label":     "午后活动",
			"intensity": afternoonCount,
		})
	}

	// Evening routine (19-22)
	eveningCount := 0
	for h := 19; h <= 22; h++ {
		eveningCount += hourlyCount[h]
	}
	if eveningCount > 10 {
		routines = append(routines, map[string]any{
			"time":      "19:00-22:00",
			"label":     "晚间活动",
			"intensity": eveningCount,
		})
	}

	return routines
}

// generateRoutineInsights generates insights about routines.
func (a *DailyLifeAgent) generateRoutineInsights(routines []map[string]any) []string {
	var insights []string

	if len(routines) >= 3 {
		insights = append(insights, "📅 生活规律良好，有稳定的日常作息")
	} else if len(routines) >= 1 {
		insights = append(insights, "📆 有部分固定的活动时间")
	} else {
		insights = append(insights, "📋 今日活动较为分散")
	}

	return insights
}

// filterByMember filters activities for a specific member.
func (a *DailyLifeAgent) filterByMember(activities []map[string]any, memberID string) []map[string]any {
	if memberID == "" {
		return activities
	}

	var filtered []map[string]any
	for _, activity := range activities {
		if activity["camera_id"] == memberID {
			filtered = append(filtered, activity)
		}
	}
	return filtered
}

// analyzeMemberActivity analyzes a specific member's activity.
func (a *DailyLifeAgent) analyzeMemberActivity(activities []map[string]any, memberID string, timeStart, timeEnd int64) map[string]any {
	// Calculate statistics
	var hours []int
	earliest := int64(0)
	latest := int64(0)

	for _, act := range activities {
		ts := act["timestamp"].(int64)
		if earliest == 0 || ts < earliest {
			earliest = ts
		}
		if ts > latest {
			latest = ts
		}
		hours = append(hours, act["hour"].(int))
	}

	// Unique hours
	uniqueHours := make(map[int]bool)
	for _, h := range hours {
		uniqueHours[h] = true
	}

	// Calculate active duration (hours)
	var activeDuration int
	if earliest > 0 && latest > 0 {
		earliestHour := time.Unix(earliest, 0).Hour()
		latestHour := time.Unix(latest, 0).Hour()
		activeDuration = latestHour - earliestHour + 1
	}

	return map[string]any{
		"member_id":       memberID,
		"total_events":    len(activities),
		"active_hours":    len(uniqueHours),
		"active_duration": activeDuration,
		"first_activity":  earliest,
		"last_activity":   latest,
		"first_str":       agentcommon.FormatTimestamp(earliest),
		"last_str":        agentcommon.FormatTimestamp(latest),
		"time_range_str":  fmt.Sprintf("%s 至 %s", agentcommon.FormatTimestamp(timeStart), agentcommon.FormatTimestamp(timeEnd)),
		"activities":      activities,
	}
}

// calculateRiskLevel calculates overall risk level from anomalies.
func (a *DailyLifeAgent) calculateRiskLevel(anomalies []map[string]any) string {
	if len(anomalies) == 0 {
		return "low"
	}

	criticalCount := 0
	mediumCount := 0

	for _, anomaly := range anomalies {
		severity, _ := anomaly["severity"].(string)
		switch severity {
		case "high", "critical":
			criticalCount++
		case "medium":
			mediumCount++
		}
	}

	if criticalCount > 0 {
		return "critical"
	} else if mediumCount > 2 {
		return "high"
	} else if mediumCount > 0 {
		return "medium"
	}
	return "low"
}

// =============================================================================
// Text Formatters
// =============================================================================

// formatDailySummary formats daily summary text.
func (a *DailyLifeAgent) formatDailySummary(summary map[string]any) string {
	analysis := summary["activities"].(map[string]any)

	text := fmt.Sprintf("📋 今日生活摘要 - %s\n\n", summary["date_str"])

	text += fmt.Sprintf("总活动事件: %d 次\n", analysis["total_events"])
	text += fmt.Sprintf("活跃时段: %d 小时\n", analysis["active_hours"])

	if peakHour, ok := analysis["peak_hour"].(int); ok {
		text += fmt.Sprintf("活动高峰: %d:00 (%d 次)\n", peakHour, analysis["peak_count"])
	}

	return text
}

// formatFamilyReport formats family report text.
func (a *DailyLifeAgent) formatFamilyReport(report map[string]any) string {
	text := fmt.Sprintf("👨‍👩‍👧‍👦 家庭日报 - %s\n\n", report["date_str"])

	text += fmt.Sprintf("家庭成员活动: %d 人\n", report["member_count"])
	text += fmt.Sprintf("总活动事件: %d 次\n", report["total_events"])

	// Show anomalies
	if anomalies, ok := report["anomalies"].([]map[string]any); ok && len(anomalies) > 0 {
		text += fmt.Sprintf("\n⚠️ 异常检测: %d 项\n", len(anomalies))
	}

	// Show insights
	if insights, ok := report["insights"].([]string); ok {
		text += "\n💡 今日洞察:\n"
		for _, insight := range insights {
			text += fmt.Sprintf("  • %s\n", insight)
		}
	}

	return text
}

// formatRoutineAnalysis formats routine analysis text.
func (a *DailyLifeAgent) formatRoutineAnalysis(analysis map[string]any) string {
	text := fmt.Sprintf("📅 生活规律分析\n\n")
	text += fmt.Sprintf("时间段: %s\n\n", analysis["time_range_str"])

	if routines, ok := analysis["routines"].([]map[string]any); ok && len(routines) > 0 {
		text += "🕐 发现的规律:\n"
		for _, routine := range routines {
			text += fmt.Sprintf("  • %s: %s\n", routine["time"], routine["label"])
		}
	}

	if insights, ok := analysis["insights"].([]string); ok {
		text += "\n💡 分析结论:\n"
		for _, insight := range insights {
			text += fmt.Sprintf("  • %s\n", insight)
		}
	}

	return text
}

// formatAnomalyResult formats anomaly detection result.
func (a *DailyLifeAgent) formatAnomalyResult(result map[string]any) string {
	riskLevel := result["risk_level"].(string)

	icon := map[string]string{
		"low":      "🟢",
		"medium":   "🟡",
		"high":     "🟠",
		"critical": "🔴",
	}

	text := fmt.Sprintf("%s 异常检测结果 - %s\n\n", icon[riskLevel], result["date_str"])
	text += fmt.Sprintf("检测到异常: %d 项\n", result["anomaly_count"])

	if anomalies, ok := result["anomalies"].([]map[string]any); ok && len(anomalies) > 0 {
		text += "\n异常详情:\n"
		for i, anomaly := range anomalies {
			if i >= 5 {
				text += "  ...\n"
				break
			}
			timeStr, _ := anomaly["time_str"].(string)
			desc, _ := anomaly["description"].(string)
			text += fmt.Sprintf("  • %s - %s\n", timeStr, desc)
		}
	}

	return text
}

// formatMemberActivity formats member activity analysis.
func (a *DailyLifeAgent) formatMemberActivity(analysis map[string]any) string {
	text := fmt.Sprintf("👤 成员活动分析\n\n")
	text += fmt.Sprintf("时间范围: %s\n\n", analysis["time_range_str"])

	text += fmt.Sprintf("总活动次数: %d\n", analysis["total_events"])
	text += fmt.Sprintf("活跃时段: %d 小时\n", analysis["active_hours"])
	text += fmt.Sprintf("活跃时长: %d 小时\n", analysis["active_duration"])

	if firstStr, ok := analysis["first_str"].(string); ok && firstStr != "" {
		text += fmt.Sprintf("首次活动: %s\n", firstStr)
	}
	if lastStr, ok := analysis["last_str"].(string); ok && lastStr != "" {
		text += fmt.Sprintf("最后活动: %s\n", lastStr)
	}

	return text
}
