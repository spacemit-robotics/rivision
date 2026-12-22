/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    sop_monitor.go
 * @Brief     :    SOP Monitor Agent - monitors SOP compliance and tracks violations.
 *                  Supports actions: check_compliance, alert_violation, track_progress,
 *                  analyze_violation, generate_checklist.
 * @History   :
 *    2026-10-10 Initial: Week 11-12 ToB Industrial scenario (spec.md §17.2)
 *------------------------------------------------------------------------------
 */

package industrial

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/rivision/rivision_hub/hub_app/internal/agent"
	"github.com/rivision/rivision_hub/hub_app/internal/agent/agentcommon"
	"github.com/rivision/rivision_hub/hub_app/internal/knowledge/industrial"
)

// SOPMonitorAgent implements the sop_monitor Agent.
type SOPMonitorAgent struct {
	agentcommon.BaseAgent
	knowledge *industrial.IndustrialKnowledge
	logger    *slog.Logger
}

// sopMonitorValidActions P0 FIX (2026-11-05): 用于 agentcommon.EmitUnknownActionError
//
//	与 schema enum 保持一致.
var sopMonitorValidActions = []string{
	"check_compliance", "alert_violation", "track_progress", "analyze_violation", "generate_checklist",
}

// NewSOPMonitorAgent creates a new SOPMonitorAgent.
func NewSOPMonitorAgent(knowledge *industrial.IndustrialKnowledge) *SOPMonitorAgent {
	return &SOPMonitorAgent{
		BaseAgent: *agentcommon.NewBaseAgent(),
		knowledge: knowledge,
		logger:    slog.Default(),
	}
}

// Name returns the Agent name.
func (a *SOPMonitorAgent) Name() string {
	return "sop_monitor"
}

// Description returns the Agent description for LLM decision-making.
func (a *SOPMonitorAgent) Description() string {
	return `SOP合规监控: 检查工作流程是否符合标准操作程序、追踪违规行为、生成合规报告.
    当用户问"检查工位合规性"、"有没有违规"、"追踪SOP进度"、"生成合规清单"时使用.
    支持检查合规性、告警违规、追踪进度、分析违规原因、生成清单等操作.`
}

// Parameters returns the JSON Schema for agent parameters.
func (a *SOPMonitorAgent) Parameters() json.RawMessage {
	return json.RawMessage(`{
        "type": "object",
        "properties": {
            "action": {
                "type": "string",
                "enum": ["check_compliance", "alert_violation", "track_progress", "analyze_violation", "generate_checklist"],
                "description": "操作类型: check_compliance=检查合规性, alert_violation=告警违规, track_progress=追踪进度, analyze_violation=分析违规, generate_checklist=生成清单"
            },
            "workstation_id": {
                "type": "string",
                "description": "工位ID (check_compliance/track_progress 时可选)"
            },
            "sop_id": {
                "type": "string",
                "description": "SOP ID"
            },
            "violation_id": {
                "type": "string",
                "description": "违规记录ID (analyze_violation 时必填)"
            },
            "severity": {
                "type": "string",
                "enum": ["critical", "major", "minor"],
                "description": "违规严重程度 (alert_violation 时可选)"
            },
            "description": {
                "type": "string",
                "description": "违规描述 (alert_violation 时可选)"
            },
            "step_order": {
                "type": "integer",
                "description": "步骤序号 (alert_violation 时可选)"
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

// Run executes the SOP monitor agent.
func (a *SOPMonitorAgent) Run(ctx context.Context, args map[string]any,
	session *agent.Session) (<-chan *agent.AgentEvent, error) {
	events := make(chan *agent.AgentEvent, 50)

	go func() {
		defer close(events)

		// Extract arguments
		//
		// ★ P0 FIX (2026-11-05, bug #default-action-not-in-enum):
		//   历史默认是 "query", 但 schema 的 enum 是
		//   [check_compliance, alert_violation, track_progress, analyze_violation, generate_checklist]
		//   —— "query" **不在 enum 内** ⇒ 缺 action 时必然落到 default 分支
		//   ⇒ 报 `unknown action: query` (一个永远无法被执行的默认值).
		//   ⇒ 改为 enum 的首个成员 (只读语义, 与"用户没指定要做什么"的兜底相符).
		action := agentcommon.GetString(args, "action", "check_compliance")
		workstationID := agentcommon.GetString(args, "workstation_id", "")
		sopID := agentcommon.GetString(args, "sop_id", "")
		violationID := agentcommon.GetString(args, "violation_id", "")
		severity := agentcommon.GetString(args, "severity", "minor")
		description := agentcommon.GetString(args, "description", "")
		stepOrder := agentcommon.GetInt(args, "step_order", 0)

		// Get time range
		_, _ = agentcommon.ParseTimeRange(args)

		// Agent start event
		a.EmitAgentStart(events, a.Name(), args)

		// Defensive: if knowledge is not configured, emit a graceful error
		if a.knowledge == nil {
			a.EmitError(events, a.Name(), fmt.Errorf("knowledge store not configured"))
			return
		}

		// Dispatch based on action
		switch action {
		case "check_compliance":
			a.handleCheckCompliance(ctx, events, workstationID, sopID)
		case "alert_violation":
			a.handleAlertViolation(ctx, events, workstationID, sopID, stepOrder, severity, description)
		case "track_progress":
			a.handleTrackProgress(ctx, events, workstationID, sopID)
		case "analyze_violation":
			a.handleAnalyzeViolation(ctx, events, violationID)
		case "generate_checklist":
			a.handleGenerateChecklist(ctx, events, workstationID, sopID)
		default:
			agentcommon.EmitUnknownActionError(events, a.Name(), action, sopMonitorValidActions)
		}

		// Agent end
		a.EmitAgentEnd(events, a.Name())
	}()

	return events, nil
}

// handleCheckCompliance checks if workstation activity follows SOP.
func (a *SOPMonitorAgent) handleCheckCompliance(ctx context.Context, events chan<- *agent.AgentEvent,
	workstationID, sopID string) {

	a.EmitProgress(events, a.Name(), 20, "正在检查合规性...")

	// Get workstation info
	var workstation *industrial.Workstation
	var err error

	if workstationID != "" {
		workstation, err = a.knowledge.WorkstationStore.Get(ctx, workstationID)
		if err != nil {
			a.EmitError(events, a.Name(), err)
			return
		}
		if workstation == nil {
			a.EmitError(events, a.Name(), fmt.Errorf("workstation not found: %s", workstationID))
			return
		}
	}

	// Get SOP
	if sopID == "" && workstation != nil && len(workstation.SOPIDs) > 0 {
		sopID = workstation.SOPIDs[0]
	}

	sop, err := a.knowledge.SOPStore.Get(ctx, sopID)
	if err != nil {
		a.EmitError(events, a.Name(), err)
		return
	}
	if sop == nil {
		a.EmitError(events, a.Name(), fmt.Errorf("SOP not found: %s", sopID))
		return
	}

	a.EmitProgress(events, a.Name(), 50, "分析合规状态...")

	// Check recent violations
	timeEnd := time.Now().Unix()
	timeStart := timeEnd - 86400 // last 24 hours

	violations, _, err := a.knowledge.ViolationStore.GetByTimeRange(ctx, timeStart, timeEnd, 100, 0)
	if err != nil {
		a.logger.Warn("failed to get violations", "error", err)
	}

	// Filter violations for this workstation/sop
	var relevantViolations []*industrial.ViolationRecord
	for _, v := range violations {
		if workstationID != "" && v.WorkstationID != workstationID {
			continue
		}
		if v.SOPID == sopID {
			relevantViolations = append(relevantViolations, v)
		}
	}

	// Calculate compliance rate
	var complianceRate float64 = 100.0
	if len(violations) > 0 {
		criticalCount := 0
		majorCount := 0
		for _, v := range relevantViolations {
			switch v.Severity {
			case industrial.ViolationCritical:
				criticalCount += 3
			case industrial.ViolationMajor:
				majorCount += 1
			}
		}
		penalty := float64(criticalCount*10 + majorCount*2)
		complianceRate = max(0, 100-penalty)
	}

	// Build compliance result
	result := map[string]any{
		"sop_id":           sop.ID,
		"sop_name":         sop.Name,
		"workstation_id":   workstationID,
		"workstation_name": "",
		"compliance_rate":  complianceRate,
		"violations_today": len(relevantViolations),
		"total_steps":      len(sop.Steps),
		"safety_notes":     sop.SafetyNotes,
	}

	if workstation != nil {
		result["workstation_name"] = workstation.Name
		result["workstation_status"] = workstation.Status
	}

	// Add violation summary
	if len(relevantViolations) > 0 {
		violationSummary := make([]map[string]any, 0)
		for _, v := range relevantViolations {
			violationSummary = append(violationSummary, map[string]any{
				"id":          v.ID,
				"step_order":  v.StepOrder,
				"severity":    v.Severity,
				"description": v.Description,
				"timestamp":   agentcommon.FormatTimestamp(v.Timestamp),
			})
		}
		result["violations"] = violationSummary
	}

	a.EmitData(events, a.Name(), "sop_compliance", result)

	// Generate compliance text
	text := fmt.Sprintf("📋 SOP合规检查结果\n\n")
	text += fmt.Sprintf("SOP: %s\n", sop.Name)
	if workstation != nil {
		text += fmt.Sprintf("工位: %s (%s)\n", workstation.Name, workstation.Status)
	}
	text += fmt.Sprintf("合规率: %.1f%%\n", complianceRate)
	text += fmt.Sprintf("今日违规: %d 条\n", len(relevantViolations))

	if complianceRate >= 90 {
		text += "\n✅ 合规状态良好"
	} else if complianceRate >= 70 {
		text += "\n⚠️ 合规状态需要注意"
	} else {
		text += "\n🚨 合规状态需要立即改善"
	}

	a.EmitText(events, a.Name(), text)

	// Add action buttons
	a.EmitAction(events, a.Name(), "查看详细", "view_sop", map[string]any{"sop_id": sopID})
	a.EmitAction(events, a.Name(), "生成清单", "generate_checklist", map[string]any{"sop_id": sopID, "workstation_id": workstationID})

	a.EmitProgress(events, a.Name(), 100, "检查完成")
}

// handleAlertViolation alerts when SOP violation is detected.
func (a *SOPMonitorAgent) handleAlertViolation(ctx context.Context, events chan<- *agent.AgentEvent,
	workstationID, sopID string, stepOrder int, severity, description string) {

	if workstationID == "" || sopID == "" {
		a.EmitError(events, a.Name(), fmt.Errorf("workstation_id and sop_id are required"))
		return
	}

	a.EmitProgress(events, a.Name(), 30, "正在记录违规...")

	// Create violation record
	violation := &industrial.ViolationRecord{
		WorkstationID: workstationID,
		SOPID:         sopID,
		StepOrder:     stepOrder,
		Description:   description,
		Severity:      industrial.ViolationSeverity(severity),
		Resolved:      false,
	}

	err := a.knowledge.ViolationStore.Create(ctx, violation)
	if err != nil {
		a.EmitError(events, a.Name(), err)
		return
	}

	a.EmitProgress(events, a.Name(), 60, "生成违规告警...")

	// Get workstation and SOP info
	workstation, _ := a.knowledge.WorkstationStore.Get(ctx, workstationID)
	sop, _ := a.knowledge.SOPStore.Get(ctx, sopID)

	// Build violation alert
	alert := map[string]any{
		"type":             "sop_violation",
		"violation_id":     violation.ID,
		"workstation_id":   workstationID,
		"workstation_name": "",
		"sop_id":           sopID,
		"sop_name":         "",
		"step_order":       stepOrder,
		"severity":         severity,
		"description":      description,
		"timestamp":        time.Now().Unix(),
		"timestamp_str":    time.Now().Format("2006-01-02 15:04:05"),
	}

	if workstation != nil {
		alert["workstation_name"] = workstation.Name
	}
	if sop != nil {
		alert["sop_name"] = sop.Name
		// Get step warning if available
		for _, step := range sop.Steps {
			if step.Order == stepOrder && step.Warning != "" {
				alert["warning"] = step.Warning
				break
			}
		}
	}

	a.EmitData(events, a.Name(), "sop_violation", alert)

	// Generate alert text
	severityIcon := map[string]string{
		"critical": "🚨",
		"major":    "⚠️",
		"minor":    "ℹ️",
	}
	icon := severityIcon[severity]
	if icon == "" {
		icon = "ℹ️"
	}

	text := fmt.Sprintf("%s SOP违规告警\n\n", icon)
	text += fmt.Sprintf("工位: %s\n", alert["workstation_name"])
	text += fmt.Sprintf("SOP: %s\n", alert["sop_name"])
	text += fmt.Sprintf("严重程度: %s\n", severity)
	text += fmt.Sprintf("描述: %s\n", description)

	if warning, ok := alert["warning"].(string); ok && warning != "" {
		text += fmt.Sprintf("\n⚠️ 警告: %s", warning)
	}

	a.EmitText(events, a.Name(), text)

	// Add action buttons
	a.EmitAction(events, a.Name(), "查看详情", "view_violation", map[string]any{"violation_id": violation.ID})
	a.EmitAction(events, a.Name(), "分析原因", "analyze_violation", map[string]any{"violation_id": violation.ID})
	a.EmitAction(events, a.Name(), "标记已处理", "resolve_violation", map[string]any{"violation_id": violation.ID})

	a.EmitProgress(events, a.Name(), 100, "违规已记录")
}

// handleTrackProgress tracks SOP step completion progress.
func (a *SOPMonitorAgent) handleTrackProgress(ctx context.Context, events chan<- *agent.AgentEvent,
	workstationID, sopID string) {

	a.EmitProgress(events, a.Name(), 20, "正在获取进度...")

	// Get workstation
	var workstation *industrial.Workstation
	var err error

	if workstationID != "" {
		workstation, err = a.knowledge.WorkstationStore.Get(ctx, workstationID)
		if err != nil {
			a.EmitError(events, a.Name(), err)
			return
		}
	}

	// Get SOP
	if sopID == "" && workstation != nil && len(workstation.SOPIDs) > 0 {
		sopID = workstation.SOPIDs[0]
	}

	sop, err := a.knowledge.SOPStore.Get(ctx, sopID)
	if err != nil {
		a.EmitError(events, a.Name(), err)
		return
	}
	if sop == nil {
		a.EmitError(events, a.Name(), fmt.Errorf("SOP not found: %s", sopID))
		return
	}

	a.EmitProgress(events, a.Name(), 50, "分析进度数据...")

	// Get recent violations to estimate progress
	timeEnd := time.Now().Unix()
	timeStart := timeEnd - 3600 // last hour

	violations, _, _ := a.knowledge.ViolationStore.GetByTimeRange(ctx, timeStart, timeEnd, 100, 0)

	// Count violations by step
	stepViolations := make(map[int]int)
	for _, v := range violations {
		if v.SOPID == sopID && (workstationID == "" || v.WorkstationID == workstationID) {
			stepViolations[v.StepOrder]++
		}
	}

	// Build progress info
	steps := make([]map[string]any, 0, len(sop.Steps))
	for _, step := range sop.Steps {
		stepInfo := map[string]any{
			"order":            step.Order,
			"description":      step.Description,
			"duration_minutes": step.DurationMinutes,
			"expected_result":  step.ExpectedResult,
			"violations":       stepViolations[step.Order],
		}
		if step.Warning != "" {
			stepInfo["warning"] = step.Warning
		}
		steps = append(steps, stepInfo)
	}

	// Calculate estimated progress (based on violation patterns)
	estimatedStep := len(sop.Steps)
	if len(stepViolations) > 0 {
		maxStep := 0
		for step := range stepViolations {
			if step > maxStep {
				maxStep = step
			}
		}
		estimatedStep = maxStep + 1
		if estimatedStep > len(sop.Steps) {
			estimatedStep = len(sop.Steps)
		}
	}

	progress := map[string]any{
		"sop_id":           sop.ID,
		"sop_name":         sop.Name,
		"workstation_id":   workstationID,
		"workstation_name": "",
		"current_step":     estimatedStep,
		"total_steps":      len(sop.Steps),
		"progress_percent": float64(estimatedStep) / float64(len(sop.Steps)) * 100,
		"steps":            steps,
	}

	if workstation != nil {
		progress["workstation_name"] = workstation.Name
	}

	a.EmitData(events, a.Name(), "sop_progress", progress)

	// Generate progress text
	text := fmt.Sprintf("📊 SOP执行进度\n\n")
	text += fmt.Sprintf("SOP: %s\n", sop.Name)
	if workstation != nil {
		text += fmt.Sprintf("工位: %s\n", workstation.Name)
	}
	text += fmt.Sprintf("进度: 步骤 %d / %d (%.0f%%)\n\n", estimatedStep, len(sop.Steps), progress["progress_percent"])

	text += "步骤详情:\n"
	for _, step := range steps {
		order := step["order"].(int)
		desc := step["description"].(string)
		violations := step["violations"].(int)

		status := "✅"
		if order == estimatedStep {
			status = "🔄"
		} else if order > estimatedStep {
			status = "⏳"
		}

		if violations > 0 {
			status = "⚠️"
		}

		text += fmt.Sprintf("%s 步骤%d: %s", status, order, desc)
		if violations > 0 {
			text += fmt.Sprintf(" (%d次违规)", violations)
		}
		text += "\n"
	}

	a.EmitText(events, a.Name(), text)

	// Add action buttons
	a.EmitAction(events, a.Name(), "检查合规性", "check_compliance", map[string]any{"sop_id": sopID, "workstation_id": workstationID})
	a.EmitAction(events, a.Name(), "生成清单", "generate_checklist", map[string]any{"sop_id": sopID, "workstation_id": workstationID})

	a.EmitProgress(events, a.Name(), 100, "进度已更新")
}

// handleAnalyzeViolation analyzes violation details and suggests improvements.
func (a *SOPMonitorAgent) handleAnalyzeViolation(ctx context.Context, events chan<- *agent.AgentEvent,
	violationID string) {

	if violationID == "" {
		a.EmitError(events, a.Name(), fmt.Errorf("violation_id is required"))
		return
	}

	a.EmitProgress(events, a.Name(), 20, "正在分析违规...")

	// Get violation
	violation, err := a.knowledge.ViolationStore.Get(ctx, violationID)
	if err != nil {
		a.EmitError(events, a.Name(), err)
		return
	}
	if violation == nil {
		a.EmitError(events, a.Name(), fmt.Errorf("violation not found: %s", violationID))
		return
	}

	a.EmitProgress(events, a.Name(), 40, "获取上下文...")

	// Get related SOP and workstation
	sop, _ := a.knowledge.SOPStore.Get(ctx, violation.SOPID)
	workstation, _ := a.knowledge.WorkstationStore.Get(ctx, violation.WorkstationID)

	// Get similar violations for pattern analysis
	timeEnd := time.Now().Unix()
	timeStart := timeEnd - 604800 // last week

	allViolations, _, _ := a.knowledge.ViolationStore.GetByTimeRange(ctx, timeStart, timeEnd, 1000, 0)

	// Find similar violations (same SOP, same step)
	var similarViolations []*industrial.ViolationRecord
	for _, v := range allViolations {
		if v.SOPID == violation.SOPID && v.StepOrder == violation.StepOrder && v.ID != violation.ID {
			similarViolations = append(similarViolations, v)
		}
	}

	a.EmitProgress(events, a.Name(), 70, "生成分析结果...")

	// Build analysis result
	analysis := map[string]any{
		"violation_id":     violation.ID,
		"sop_id":           violation.SOPID,
		"sop_name":         "",
		"workstation_id":   violation.WorkstationID,
		"workstation_name": "",
		"step_order":       violation.StepOrder,
		"severity":         violation.Severity,
		"description":      violation.Description,
		"timestamp":        agentcommon.FormatTimestamp(violation.Timestamp),
		"similar_count":    len(similarViolations),
		"resolution":       violation.Resolved,
	}

	if sop != nil {
		analysis["sop_name"] = sop.Name
		for _, step := range sop.Steps {
			if step.Order == violation.StepOrder {
				analysis["step_description"] = step.Description
				analysis["expected_result"] = step.ExpectedResult
				analysis["step_warning"] = step.Warning
				break
			}
		}
	}

	if workstation != nil {
		analysis["workstation_name"] = workstation.Name
		analysis["workstation_status"] = workstation.Status
	}

	// Generate suggestions based on pattern
	var suggestions []string
	if len(similarViolations) >= 3 {
		suggestions = append(suggestions, "⚠️ 该步骤近期频繁出现违规，建议重新培训操作人员")
	}
	if violation.Severity == industrial.ViolationCritical {
		suggestions = append(suggestions, "🚨 此违规为严重级别，建议立即整改")
	}
	if sop != nil && sop.SafetyNotes != "" {
		suggestions = append(suggestions, fmt.Sprintf("📋 相关安全提示: %s", sop.SafetyNotes))
	}
	if len(similarViolations) > 0 {
		suggestions = append(suggestions, fmt.Sprintf("📊 过去一周同步骤违规: %d次", len(similarViolations)))
	}

	analysis["suggestions"] = suggestions

	a.EmitData(events, a.Name(), "violation_analysis", analysis)

	// Generate analysis text
	text := fmt.Sprintf("🔍 违规分析报告\n\n")
	text += fmt.Sprintf("SOP: %s\n", analysis["sop_name"])
	text += fmt.Sprintf("工位: %s\n", analysis["workstation_name"])
	text += fmt.Sprintf("步骤: %d - %s\n", violation.StepOrder, analysis["step_description"])
	text += fmt.Sprintf("严重程度: %s\n", violation.Severity)
	text += fmt.Sprintf("描述: %s\n", violation.Description)

	if stepWarning, ok := analysis["step_warning"].(string); ok && stepWarning != "" {
		text += fmt.Sprintf("\n⚠️ 步骤警告: %s", stepWarning)
	}

	if len(suggestions) > 0 {
		text += "\n\n📝 改进建议:\n"
		for _, s := range suggestions {
			text += s + "\n"
		}
	}

	a.EmitText(events, a.Name(), text)

	// Add action buttons
	a.EmitAction(events, a.Name(), "查看SOP", "view_sop", map[string]any{"sop_id": violation.SOPID})
	a.EmitAction(events, a.Name(), "查看工位", "view_workstation", map[string]any{"workstation_id": violation.WorkstationID})

	a.EmitProgress(events, a.Name(), 100, "分析完成")
}

// handleGenerateChecklist generates SOP compliance checklist.
func (a *SOPMonitorAgent) handleGenerateChecklist(ctx context.Context, events chan<- *agent.AgentEvent,
	workstationID, sopID string) {

	a.EmitProgress(events, a.Name(), 20, "正在生成清单...")

	// Get workstation
	var workstation *industrial.Workstation
	var err error

	if workstationID != "" {
		workstation, err = a.knowledge.WorkstationStore.Get(ctx, workstationID)
		if err != nil {
			a.EmitError(events, a.Name(), err)
			return
		}
	}

	// Get SOP
	if sopID == "" && workstation != nil && len(workstation.SOPIDs) > 0 {
		sopID = workstation.SOPIDs[0]
	}

	sop, err := a.knowledge.SOPStore.Get(ctx, sopID)
	if err != nil {
		a.EmitError(events, a.Name(), err)
		return
	}
	if sop == nil {
		a.EmitError(events, a.Name(), fmt.Errorf("SOP not found: %s", sopID))
		return
	}

	a.EmitProgress(events, a.Name(), 60, "构建清单项...")

	// Build checklist
	items := make([]map[string]any, 0, len(sop.Steps))
	for _, step := range sop.Steps {
		item := map[string]any{
			"order":           step.Order,
			"description":     step.Description,
			"expected_result": step.ExpectedResult,
			"checked":         false,
		}
		if step.Warning != "" {
			item["warning"] = step.Warning
			item["safety_critical"] = true
		}
		items = append(items, item)
	}

	checklist := map[string]any{
		"sop_id":           sop.ID,
		"sop_name":         sop.Name,
		"sop_version":      sop.Version,
		"workstation_id":   workstationID,
		"workstation_name": "",
		"category":         sop.Category,
		"total_duration":   sop.DurationMins,
		"equipment":        sop.Equipment,
		"safety_notes":     sop.SafetyNotes,
		"items":            items,
		"generated_at":     time.Now().Format("2006-01-02 15:04:05"),
	}

	if workstation != nil {
		checklist["workstation_name"] = workstation.Name
	}

	a.EmitData(events, a.Name(), "sop_checklist", checklist)

	// Generate checklist text
	text := fmt.Sprintf("📝 SOP合规检查清单\n\n")
	text += fmt.Sprintf("SOP: %s (v%s)\n", sop.Name, sop.Version)
	if workstation != nil {
		text += fmt.Sprintf("工位: %s\n", workstation.Name)
	}
	text += fmt.Sprintf("预计时长: %d分钟\n", sop.DurationMins)
	text += fmt.Sprintf("设备: %s\n\n", strings.Join(sop.Equipment, ", "))

	if sop.SafetyNotes != "" {
		text += fmt.Sprintf("⚠️ 安全提示: %s\n\n", sop.SafetyNotes)
	}

	text += "检查项目:\n"
	for _, item := range items {
		order := item["order"].(int)
		desc := item["description"].(string)
		safety := ""
		if item["safety_critical"] != nil && item["safety_critical"].(bool) {
			safety = " [安全关键]"
		}
		text += fmt.Sprintf("☐ 步骤%d: %s%s\n", order, desc, safety)
	}

	a.EmitText(events, a.Name(), text)

	a.EmitProgress(events, a.Name(), 100, "清单已生成")
}
