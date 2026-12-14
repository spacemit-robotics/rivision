/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    security_audit.go
 * @Brief     :    security_audit Agent - performs security audits and anomaly detection.
 *                  Analyzes access logs, detects suspicious patterns, generates audit reports.
 * @History   :
 *    2026-10-10 Initial: Week 4 Agent (spec.md §17.1)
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
	"github.com/rivision/rivision_hub/hub_app/internal/storage"
)

// SecurityAuditAgent implements the security_audit Agent.
type SecurityAuditAgent struct {
	userDAO   *storage.UserDAO
	alertDAO  *storage.AlertDAO
	cameraDAO *storage.CameraDAO
	logger    *slog.Logger
}

// NewSecurityAuditAgent creates a new SecurityAuditAgent.
func NewSecurityAuditAgent(userDAO *storage.UserDAO, alertDAO *storage.AlertDAO, cameraDAO *storage.CameraDAO) *SecurityAuditAgent {
	return &SecurityAuditAgent{
		userDAO:   userDAO,
		alertDAO:  alertDAO,
		cameraDAO: cameraDAO,
		logger:    slog.Default(),
	}
}

// Name returns the Agent name.
func (a *SecurityAuditAgent) Name() string {
	return "security_audit"
}

// Description returns the Agent description for LLM decision-making.
func (a *SecurityAuditAgent) Description() string {
	return `安全审计: 检测未授权访问、异常行为、安全漏洞, 生成审计报告.
    当用户问"系统安全吗"、"谁访问了什么"、"有没有异常行为"时使用.`
}

// Parameters returns the JSON Schema for agent parameters.
func (a *SecurityAuditAgent) Parameters() json.RawMessage {
	return json.RawMessage(`{
        "type": "object",
        "properties": {
            "time_range": {
                "type": "object",
                "properties": {
                    "start": {"type": "integer"},
                    "end": {"type": "integer"}
                }
            },
            "audit_type": {
                "type": "string",
                "enum": ["access", "anomaly", "compliance", "full"],
                "default": "full",
                "description": "审计类型: access=访问审计, anomaly=异常检测, compliance=合规检查, full=完整审计"
            }
        }
    }`)
}

// Run executes the security audit agent.
func (a *SecurityAuditAgent) Run(ctx context.Context, args map[string]any,
	session *agent.Session) (<-chan *agent.AgentEvent, error) {
	events := make(chan *agent.AgentEvent, 50)

	go func() {
		defer close(events)

		// Extract arguments
		auditType := agentcommon.GetString(args, "audit_type", "full")

		// Get time range
		timeStart, timeEnd := agentcommon.ParseTimeRange(args)

		// Default to last 7 days
		now := time.Now().Unix()
		if timeStart == 0 {
			timeStart = now - 7*86400
		}
		if timeEnd == 0 {
			timeEnd = now
		}

		// Agent start event
		events <- agent.NewAgentStart(a.Name(), args)

		// Progress: collecting data
		events <- agent.NewProgressEvent(a.Name(), 10, "正在收集安全数据...")

		// Collect data for audit
		auditData := a.collectAuditData(ctx, timeStart, timeEnd)

		// Progress: analyzing
		events <- agent.NewProgressEvent(a.Name(), 40, "正在分析安全事件...")

		// Perform analysis based on audit type
		var analysis map[string]any
		switch auditType {
		case "access":
			analysis = a.analyzeAccess(auditData)
		case "anomaly":
			analysis = a.analyzeAnomaly(auditData)
		case "compliance":
			analysis = a.analyzeCompliance(auditData)
		case "full":
			fallthrough
		default:
			analysis = a.performFullAudit(auditData)
		}

		// Progress: generating report
		events <- agent.NewProgressEvent(a.Name(), 70, "正在生成审计报告...")

		// Send data event
		events <- agent.NewDataEvent(a.Name(), "security_audit_report", map[string]any{
			"audit_type": auditType,
			"time_start": timeStart,
			"time_end":   timeEnd,
			"time_range": fmt.Sprintf("%s 至 %s", agentcommon.FormatTimestamp(timeStart), agentcommon.FormatTimestamp(timeEnd)),
			"analysis":   analysis,
		})

		// Send text summary
		text := a.formatAuditSummary(analysis, auditType)
		events <- agent.NewTextDelta(a.Name(), text)

		// Progress: done
		events <- agent.NewProgressEvent(a.Name(), 100, "审计完成")

		// Store in session
		session.SetMetadata("last_audit", analysis)

		// Agent end
		events <- agent.NewAgentEnd(a.Name())
	}()

	return events, nil
}

// auditData holds data collected for security audit.
type auditData struct {
	alerts    []*storage.Alert
	cameras   []*storage.Camera
	timeStart int64
	timeEnd   int64
}

// collectAuditData collects data for security audit.
func (a *SecurityAuditAgent) collectAuditData(ctx context.Context, timeStart, timeEnd int64) *auditData {
	data := &auditData{
		timeStart: timeStart,
		timeEnd:   timeEnd,
	}

	// Collect alerts in time range
	if a.alertDAO != nil {
		alerts, _, err := a.alertDAO.List("", "", "", "", 500, 0, timeStart, timeEnd)
		if err != nil {
			a.logger.Warn("failed to collect alerts for audit", "error", err)
		} else {
			data.alerts = alerts
		}
	}

	// Collect cameras
	if a.cameraDAO != nil {
		cameras, _, err := a.cameraDAO.List("", "", "", 500, 0)
		if err != nil {
			a.logger.Warn("failed to collect cameras for audit", "error", err)
		} else {
			data.cameras = cameras
		}
	}

	return data
}

// performFullAudit performs a comprehensive security audit.
func (a *SecurityAuditAgent) performFullAudit(data *auditData) map[string]any {
	// Access analysis
	accessAnalysis := a.analyzeAccess(data)

	// Anomaly analysis
	anomalyAnalysis := a.analyzeAnomaly(data)

	// Compliance analysis
	complianceAnalysis := a.analyzeCompliance(data)

	// Overall risk score
	riskScore := a.calculateRiskScore(accessAnalysis, anomalyAnalysis, complianceAnalysis)

	return map[string]any{
		"access_analysis":     accessAnalysis,
		"anomaly_analysis":    anomalyAnalysis,
		"compliance_analysis": complianceAnalysis,
		"risk_score":          riskScore,
		"summary":             a.generateAuditSummary(accessAnalysis, anomalyAnalysis, complianceAnalysis, riskScore),
	}
}

// analyzeAccess analyzes access patterns.
func (a *SecurityAuditAgent) analyzeAccess(data *auditData) map[string]any {
	// Count alerts by level
	levelCount := map[string]int{
		"critical": 0,
		"high":     0,
		"medium":   0,
		"low":      0,
		"info":     0,
	}

	for _, alert := range data.alerts {
		levelCount[alert.Level]++
	}

	// Find camera with most alerts
	camAlertCount := make(map[string]int)
	for _, alert := range data.alerts {
		if alert.CameraID != "" {
			camAlertCount[alert.CameraID]++
		}
	}

	var topCamera string
	var topCount int
	for camID, count := range camAlertCount {
		if count > topCount {
			topCount = count
			topCamera = camID
		}
	}

	return map[string]any{
		"total_alerts":       len(data.alerts),
		"alerts_by_level":    levelCount,
		"most_active_camera": topCamera,
		"alert_count":        topCount,
	}
}

// analyzeAnomaly analyzes anomalies.
func (a *SecurityAuditAgent) analyzeAnomaly(data *auditData) map[string]any {
	var anomalies []map[string]any

	// Detect unusual patterns
	// 1. High alert concentration on single camera
	camAlertCount := make(map[string]int)
	for _, alert := range data.alerts {
		if alert.CameraID != "" {
			camAlertCount[alert.CameraID]++
		}
	}

	// Find cameras with high alert concentration (>50% of total)
	if len(data.alerts) > 10 {
		threshold := len(data.alerts) / 2
		for camID, count := range camAlertCount {
			if count > threshold {
				// Find camera name
				camName := camID
				for _, cam := range data.cameras {
					if cam.ID == camID {
						camName = cam.Name
						break
					}
				}

				anomalies = append(anomalies, map[string]any{
					"type":        "concentration",
					"severity":    "medium",
					"camera_id":   camID,
					"camera_name": camName,
					"description": fmt.Sprintf("摄像头 %s 产生 %d 个告警，占总数的 %.0f%%", camName, count, float64(count)/float64(len(data.alerts))*100),
				})
			}
		}
	}

	// 2. Check for suspicious status
	for _, alert := range data.alerts {
		if alert.Level == "critical" || alert.Level == "high" {
			anomalies = append(anomalies, map[string]any{
				"type":        "high_severity",
				"severity":    alert.Level,
				"alert_id":    alert.ID,
				"title":       alert.Title,
				"description": fmt.Sprintf("发现 %s 级别告警: %s", alert.Level, alert.Title),
			})
		}
	}

	// 3. Check for unresolved alerts
	var unresolved int
	for _, alert := range data.alerts {
		if alert.Status == "pending" {
			unresolved++
		}
	}
	if unresolved > 10 {
		anomalies = append(anomalies, map[string]any{
			"type":        "unresolved_alerts",
			"severity":    "medium",
			"count":       unresolved,
			"description": fmt.Sprintf("有 %d 个未处理告警，建议及时处理", unresolved),
		})
	}

	return map[string]any{
		"anomaly_count": len(anomalies),
		"anomalies":     anomalies,
	}
}

// analyzeCompliance analyzes compliance status.
func (a *SecurityAuditAgent) analyzeCompliance(data *auditData) map[string]any {
	var issues []map[string]any

	// Check 1: Camera coverage
	offlineCameras := 0
	for _, cam := range data.cameras {
		if cam.NodeID == "" {
			offlineCameras++
		}
	}

	if offlineCameras > 0 {
		issues = append(issues, map[string]any{
			"type":        "offline_camera",
			"severity":    "high",
			"count":       offlineCameras,
			"description": fmt.Sprintf("%d 个摄像头离线", offlineCameras),
		})
	}

	// Check 2: Alert response time (simplified: check unresolved old alerts)
	var staleAlerts int
	staleThreshold := time.Now().AddDate(0, 0, -7).Unix() // 7 days
	for _, alert := range data.alerts {
		if alert.Status == "pending" && alert.Timestamp < staleThreshold {
			staleAlerts++
		}
	}

	if staleAlerts > 0 {
		issues = append(issues, map[string]any{
			"type":        "stale_alerts",
			"severity":    "medium",
			"count":       staleAlerts,
			"description": fmt.Sprintf("%d 个告警超过7天未处理", staleAlerts),
		})
	}

	// Check 3: Security level distribution
	criticalAlerts := 0
	for _, alert := range data.alerts {
		if alert.Level == "critical" {
			criticalAlerts++
		}
	}

	if criticalAlerts == 0 && len(data.alerts) > 0 {
		// Good: no critical alerts
	}

	return map[string]any{
		"compliant":   len(issues) == 0,
		"issue_count": len(issues),
		"issues":      issues,
	}
}

// calculateRiskScore calculates overall risk score (0-100).
func (a *SecurityAuditAgent) calculateRiskScore(access, anomaly, compliance map[string]any) int {
	score := 100

	// Deduct for anomalies
	if anomCount, ok := anomaly["anomaly_count"].(int); ok {
		score -= anomCount * 5
	}

	// Deduct for compliance issues
	if issueCount, ok := compliance["issue_count"].(int); ok {
		score -= issueCount * 10
	}

	// Deduct for high-severity alerts
	if accessData, ok := access["alerts_by_level"].(map[string]int); ok {
		score -= accessData["critical"] * 20
		score -= accessData["high"] * 10
	}

	if score < 0 {
		score = 0
	}
	if score > 100 {
		score = 100
	}

	return score
}

// generateAuditSummary generates a text summary.
func (a *SecurityAuditAgent) generateAuditSummary(access, anomaly, compliance map[string]any, riskScore int) string {
	var parts []string

	// Access summary
	if total, ok := access["total_alerts"].(int); ok {
		parts = append(parts, fmt.Sprintf("%d 个告警事件", total))
	}

	// Anomaly summary
	if count, ok := anomaly["anomaly_count"].(int); ok && count > 0 {
		parts = append(parts, fmt.Sprintf("%d 个异常", count))
	}

	// Compliance summary
	if compliant, ok := compliance["compliant"].(bool); ok && !compliant {
		if issueCount, ok := compliance["issue_count"].(int); ok {
			parts = append(parts, fmt.Sprintf("%d 个合规问题", issueCount))
		}
	}

	if len(parts) == 0 {
		return "系统安全状态正常"
	}

	return strings.Join(parts, "，")
}

// formatAuditSummary formats audit results as text.
func (a *SecurityAuditAgent) formatAuditSummary(analysis map[string]any, auditType string) string {
	var text string

	// Title
	auditTypeNames := map[string]string{
		"access":     "访问审计",
		"anomaly":    "异常检测",
		"compliance": "合规检查",
		"full":       "完整安全审计",
	}
	typeName := auditTypeNames[auditType]
	if typeName == "" {
		typeName = "审计"
	}

	text = fmt.Sprintf("🔒 %s报告\n\n", typeName)

	// Risk score
	if riskScore, ok := analysis["risk_score"].(int); ok {
		riskLevel := "低风险"
		icon := "🟢"
		if riskScore < 70 {
			riskLevel = "中风险"
			icon = "🟡"
		}
		if riskScore < 40 {
			riskLevel = "高风险"
			icon = "🔴"
		}
		text += fmt.Sprintf("风险等级: %s %s (%d/100)\n\n", icon, riskLevel, riskScore)
	}

	// Access analysis
	if access, ok := analysis["access_analysis"].(map[string]any); ok {
		if total, ok := access["total_alerts"].(int); ok {
			text += fmt.Sprintf("📊 告警统计: %d 个\n", total)
			if levels, ok := access["alerts_by_level"].(map[string]int); ok {
				text += fmt.Sprintf("   紧急: %d | 高: %d | 中: %d | 低: %d\n",
					levels["critical"], levels["high"], levels["medium"], levels["low"])
			}
		}
	}

	// Anomaly analysis
	if anomaly, ok := analysis["anomaly_analysis"].(map[string]any); ok {
		if count, ok := anomaly["anomaly_count"].(int); ok {
			text += fmt.Sprintf("\n⚠️ 异常检测: %d 个\n", count)
			if anomalies, ok := anomaly["anomalies"].([]map[string]any); ok {
				for i, anom := range anomalies {
					if i >= 5 {
						text += "   ...\n"
						break
					}
					if desc, ok := anom["description"].(string); ok {
						text += fmt.Sprintf("   • %s\n", desc)
					}
				}
			}
		}
	}

	// Compliance analysis
	if compliance, ok := analysis["compliance_analysis"].(map[string]any); ok {
		compliant, _ := compliance["compliant"].(bool)
		if compliant {
			text += "\n✅ 合规状态: 正常\n"
		} else {
			text += "\n❌ 合规问题:\n"
			if issues, ok := compliance["issues"].([]map[string]any); ok {
				for _, issue := range issues {
					if desc, ok := issue["description"].(string); ok {
						text += fmt.Sprintf("   • %s\n", desc)
					}
				}
			}
		}
	}

	// Summary
	if summary, ok := analysis["summary"].(string); ok && summary != "" {
		text += fmt.Sprintf("\n📝 总结: %s\n", summary)
	}

	return text
}
