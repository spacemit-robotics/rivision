/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    efficiency.go
 * @Brief     :    Efficiency Analysis Agent - analyzes workstation efficiency
 *                  and production bottlenecks. Supports actions: workstation_stats,
 *                  bottleneck_analysis, compare_sops, optimization_suggestions.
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
	"sort"
	"time"

	"github.com/rivision/rivision_hub/hub_app/internal/agent"
	"github.com/rivision/rivision_hub/hub_app/internal/agent/agentcommon"
	"github.com/rivision/rivision_hub/hub_app/internal/knowledge/industrial"
)

// EfficiencyAgent implements the analyze_efficiency Agent.
type EfficiencyAgent struct {
	agentcommon.BaseAgent
	knowledge *industrial.IndustrialKnowledge
	logger    *slog.Logger
}

// efficiencyValidActions P0 FIX (2026-11-05): 用于 agentcommon.EmitUnknownActionError
//
//	与 schema enum 保持一致.
var efficiencyValidActions = []string{
	"workstation_stats", "bottleneck_analysis", "compare_sops", "optimization_suggestions",
}

// NewEfficiencyAgent creates a new EfficiencyAgent.
func NewEfficiencyAgent(knowledge *industrial.IndustrialKnowledge) *EfficiencyAgent {
	return &EfficiencyAgent{
		BaseAgent: *agentcommon.NewBaseAgent(),
		knowledge: knowledge,
		logger:    slog.Default(),
	}
}

// Name returns the Agent name.
func (a *EfficiencyAgent) Name() string {
	return "analyze_efficiency"
}

// Description returns the Agent description for LLM decision-making.
func (a *EfficiencyAgent) Description() string {
	return `生产效率分析: 分析工位利用率、识别生产瓶颈、对比SOP效率、生成优化建议.
    当用户问"工位效率如何"、"哪里有瓶颈"、"哪个SOP更快"、"怎么提高产能"时使用.
    支持效率统计、瓶颈分析、SOP对比、优化建议等操作.`
}

// Parameters returns the JSON Schema for agent parameters.
func (a *EfficiencyAgent) Parameters() json.RawMessage {
	return json.RawMessage(`{
        "type": "object",
        "properties": {
            "action": {
                "type": "string",
                "enum": ["workstation_stats", "bottleneck_analysis", "compare_sops", "optimization_suggestions"],
                "description": "操作类型: workstation_stats=工位统计, bottleneck_analysis=瓶颈分析, compare_sops=SOP对比, optimization_suggestions=优化建议"
            },
            "workstation_id": {
                "type": "string",
                "description": "工位ID (workstation_stats/bottleneck_analysis 时可选)"
            },
            "sop_id_1": {
                "type": "string",
                "description": "第一个SOP ID (compare_sops 时必填)"
            },
            "sop_id_2": {
                "type": "string",
                "description": "第二个SOP ID (compare_sops 时必填)"
            },
            "location": {
                "type": "string",
                "description": "车间/区域 (workstation_stats 时可选)"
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

// Run executes the efficiency analysis agent.
func (a *EfficiencyAgent) Run(ctx context.Context, args map[string]any,
	session *agent.Session) (<-chan *agent.AgentEvent, error) {
	events := make(chan *agent.AgentEvent, 50)

	go func() {
		defer close(events)

		// Extract arguments
		//
		// ★ P0 FIX (2026-11-05, bug #default-action-not-in-enum):
		//   历史默认是 "stats", 但 schema 的 enum 是
		//   [workstation_stats, bottleneck_analysis, compare_sops, optimization_suggestions]
		//   —— "stats" **不在 enum 内** ⇒ 缺 action 时必然落到 default 分支
		//   ⇒ 报 `unknown action: stats` (一个永远无法被执行的默认值).
		//   ⇒ 改为 enum 的首个成员 (只读语义, 与"用户没指定要做什么"的兜底相符).
		action := agentcommon.GetString(args, "action", "workstation_stats")
		workstationID := agentcommon.GetString(args, "workstation_id", "")
		sopID1 := agentcommon.GetString(args, "sop_id_1", "")
		sopID2 := agentcommon.GetString(args, "sop_id_2", "")
		location := agentcommon.GetString(args, "location", "")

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
		case "workstation_stats":
			a.handleWorkstationStats(ctx, events, workstationID, location)
		case "bottleneck_analysis":
			a.handleBottleneckAnalysis(ctx, events, location)
		case "compare_sops":
			a.handleCompareSOPs(ctx, events, sopID1, sopID2)
		case "optimization_suggestions":
			a.handleOptimizationSuggestions(ctx, events, workstationID, location)
		default:
			agentcommon.EmitUnknownActionError(events, a.Name(), action, efficiencyValidActions)
		}

		// Agent end
		a.EmitAgentEnd(events, a.Name())
	}()

	return events, nil
}

// handleWorkstationStats returns workstation utilization statistics.
func (a *EfficiencyAgent) handleWorkstationStats(ctx context.Context, events chan<- *agent.AgentEvent,
	workstationID, location string) {

	a.EmitProgress(events, a.Name(), 20, "正在获取工位统计...")

	var workstations []*industrial.Workstation
	var total int
	var err error

	if workstationID != "" {
		ws, err := a.knowledge.WorkstationStore.Get(ctx, workstationID)
		if err != nil {
			a.EmitError(events, a.Name(), err)
			return
		}
		if ws != nil {
			workstations = []*industrial.Workstation{ws}
			total = 1
		}
	} else if location != "" {
		workstations, total, err = a.knowledge.WorkstationStore.GetByLocation(ctx, location, 100, 0)
		if err != nil {
			a.EmitError(events, a.Name(), err)
			return
		}
	} else {
		workstations, total, err = a.knowledge.WorkstationStore.List(ctx, 100, 0)
		if err != nil {
			a.EmitError(events, a.Name(), err)
			return
		}
		total = len(workstations)
	}

	a.EmitProgress(events, a.Name(), 50, "计算效率指标...")

	// Calculate aggregate statistics
	var totalThroughput float64
	var totalUtilization float64
	var idleCount, busyCount, maintenanceCount, offlineCount int

	statusCounts := make(map[industrial.WorkstationStatus]int)
	efficiencyByStatus := make(map[industrial.WorkstationStatus]float64)

	for _, ws := range workstations {
		totalThroughput += ws.Throughput
		totalUtilization += ws.UtilizationRate

		statusCounts[ws.Status]++
		efficiencyByStatus[ws.Status] += ws.UtilizationRate

		switch ws.Status {
		case industrial.StatusIdle:
			idleCount++
		case industrial.StatusBusy:
			busyCount++
		case industrial.StatusMaintenance:
			maintenanceCount++
		case industrial.StatusOffline:
			offlineCount++
		}
	}

	avgThroughput := float64(0)
	avgUtilization := float64(0)
	if total > 0 {
		avgThroughput = totalThroughput / float64(total)
		avgUtilization = totalUtilization / float64(total)
	}

	// Calculate utilization distribution
	lowUtilCount := 0
	normalUtilCount := 0
	highUtilCount := 0
	for _, ws := range workstations {
		if ws.UtilizationRate < 50 {
			lowUtilCount++
		} else if ws.UtilizationRate < 80 {
			normalUtilCount++
		} else {
			highUtilCount++
		}
	}

	// Build workstation details
	wsDetails := make([]map[string]any, 0, len(workstations))
	for _, ws := range workstations {
		wsDetails = append(wsDetails, map[string]any{
			"id":               ws.ID,
			"name":             ws.Name,
			"location":         ws.Location,
			"status":           ws.Status,
			"throughput":       ws.Throughput,
			"utilization_rate": ws.UtilizationRate,
			"capacity":         ws.Capacity,
		})
	}

	// Sort by utilization rate descending
	sort.Slice(wsDetails, func(i, j int) bool {
		return wsDetails[i]["utilization_rate"].(float64) > wsDetails[j]["utilization_rate"].(float64)
	})

	result := map[string]any{
		"total_workstations": total,
		"avg_throughput":     avgThroughput,
		"avg_utilization":    avgUtilization,
		"status_summary": map[string]int{
			"idle":        idleCount,
			"busy":        busyCount,
			"maintenance": maintenanceCount,
			"offline":     offlineCount,
		},
		"utilization_distribution": map[string]int{
			"low":    lowUtilCount,
			"normal": normalUtilCount,
			"high":   highUtilCount,
		},
		"workstations": wsDetails,
	}

	a.EmitData(events, a.Name(), "workstation_stats", result)

	// Generate summary text
	text := fmt.Sprintf("📊 工位效率统计\n\n")
	text += fmt.Sprintf("工位总数: %d\n", total)
	text += fmt.Sprintf("平均产能: %.1f 单位/小时\n", avgThroughput)
	text += fmt.Sprintf("平均利用率: %.1f%%\n\n", avgUtilization)

	text += "状态分布:\n"
	text += fmt.Sprintf("🟢 空闲: %d\n", idleCount)
	text += fmt.Sprintf("🟡 忙碌: %d\n", busyCount)
	text += fmt.Sprintf("🔧 维护: %d\n", maintenanceCount)
	text += fmt.Sprintf("⚫ 离线: %d\n\n", offlineCount)

	text += "利用率分布:\n"
	text += fmt.Sprintf("低利用率(<50%%): %d\n", lowUtilCount)
	text += fmt.Sprintf("正常利用率(50-80%%): %d\n", normalUtilCount)
	text += fmt.Sprintf("高利用率(>80%%): %d\n", highUtilCount)

	a.EmitText(events, a.Name(), text)

	// Add action buttons
	a.EmitAction(events, a.Name(), "瓶颈分析", "bottleneck_analysis", map[string]any{"location": location})
	a.EmitAction(events, a.Name(), "优化建议", "optimization_suggestions", map[string]any{"location": location})

	a.EmitProgress(events, a.Name(), 100, "统计完成")
}

// handleBottleneckAnalysis identifies production bottlenecks.
func (a *EfficiencyAgent) handleBottleneckAnalysis(ctx context.Context, events chan<- *agent.AgentEvent,
	location string) {

	a.EmitProgress(events, a.Name(), 20, "正在分析瓶颈...")

	// Get all workstations
	var workstations []*industrial.Workstation
	var err error

	if location != "" {
		workstations, _, err = a.knowledge.WorkstationStore.GetByLocation(ctx, location, 100, 0)
	} else {
		workstations, _, err = a.knowledge.WorkstationStore.List(ctx, 100, 0)
	}
	if err != nil {
		a.EmitError(events, a.Name(), err)
		return
	}

	a.EmitProgress(events, a.Name(), 40, "获取违规数据...")

	// Get recent violations
	timeEnd := time.Now().Unix()
	timeStart := timeEnd - 604800 // last week

	violations, _, err := a.knowledge.ViolationStore.GetByTimeRange(ctx, timeStart, timeEnd, 1000, 0)
	if err != nil {
		a.logger.Warn("failed to get violations", "error", err)
	}

	// Count violations by workstation
	violationCounts := make(map[string]int)
	for _, v := range violations {
		violationCounts[v.WorkstationID]++
	}

	// Identify bottlenecks
	type bottleneck struct {
		workstation *industrial.Workstation
		score       float64
		violations  int
	}

	var bottlenecks []bottleneck
	for _, ws := range workstations {
		score := 0.0

		// Low utilization is a bottleneck (underutilization)
		if ws.UtilizationRate < 30 {
			score += (30 - ws.UtilizationRate) * 2
		}

		// High utilization might indicate overload
		if ws.UtilizationRate > 90 {
			score += (ws.UtilizationRate - 90) * 1.5
		}

		// Maintenance status is a bottleneck
		if ws.Status == industrial.StatusMaintenance {
			score += 50
		}

		// Offline is a major bottleneck
		if ws.Status == industrial.StatusOffline {
			score += 100
		}

		// Violations contribute to bottleneck
		violationCount := violationCounts[ws.ID]
		score += float64(violationCount) * 5

		if score > 20 {
			bottlenecks = append(bottlenecks, bottleneck{
				workstation: ws,
				score:       score,
				violations:  violationCount,
			})
		}
	}

	// Sort by score descending
	sort.Slice(bottlenecks, func(i, j int) bool {
		return bottlenecks[i].score > bottlenecks[j].score
	})

	// Limit to top 5
	if len(bottlenecks) > 5 {
		bottlenecks = bottlenecks[:5]
	}

	a.EmitProgress(events, a.Name(), 70, "生成分析报告...")

	// Build bottleneck details
	bottleneckDetails := make([]map[string]any, 0, len(bottlenecks))
	for _, b := range bottlenecks {
		var causes []string
		if b.workstation.Status == industrial.StatusMaintenance {
			causes = append(causes, "设备维护中")
		}
		if b.workstation.Status == industrial.StatusOffline {
			causes = append(causes, "设备离线")
		}
		if b.workstation.UtilizationRate < 30 {
			causes = append(causes, "利用率过低(产能浪费)")
		}
		if b.workstation.UtilizationRate > 90 {
			causes = append(causes, "超负荷运行")
		}
		if b.violations > 0 {
			causes = append(causes, fmt.Sprintf("本周%d次违规", b.violations))
		}

		bottleneckDetails = append(bottleneckDetails, map[string]any{
			"workstation_id":   b.workstation.ID,
			"workstation_name": b.workstation.Name,
			"location":         b.workstation.Location,
			"status":           b.workstation.Status,
			"utilization_rate": b.workstation.UtilizationRate,
			"violations":       b.violations,
			"score":            b.score,
			"causes":           causes,
		})
	}

	result := map[string]any{
		"bottleneck_count":   len(bottlenecks),
		"total_workstations": len(workstations),
		"bottlenecks":        bottleneckDetails,
	}

	a.EmitData(events, a.Name(), "bottleneck_analysis", result)

	// Generate summary text
	text := fmt.Sprintf("🔍 瓶颈分析报告\n\n")
	text += fmt.Sprintf("分析工位数: %d\n", len(workstations))
	text += fmt.Sprintf("发现瓶颈: %d个\n\n", len(bottlenecks))

	if len(bottlenecks) == 0 {
		text += "✅ 未发现明显瓶颈，生产运行正常"
	} else {
		text += "主要瓶颈:\n"
		for i, b := range bottlenecks {
			text += fmt.Sprintf("\n%d. %s (%s)\n", i+1, b.workstation.Name, b.workstation.Location)
			text += fmt.Sprintf("   利用率: %.1f%% | 违规: %d次\n", b.workstation.UtilizationRate, b.violations)
			for _, cause := range bottleneckDetails[i]["causes"].([]string) {
				text += fmt.Sprintf("   - %s\n", cause)
			}
		}
	}

	a.EmitText(events, a.Name(), text)

	// Add action buttons
	a.EmitAction(events, a.Name(), "查看工位", "view_workstation", map[string]any{"workstation_id": bottlenecks[0].workstation.ID})

	a.EmitProgress(events, a.Name(), 100, "分析完成")
}

// handleCompareSOPs compares efficiency of different SOP versions.
func (a *EfficiencyAgent) handleCompareSOPs(ctx context.Context, events chan<- *agent.AgentEvent,
	sopID1, sopID2 string) {

	if sopID1 == "" || sopID2 == "" {
		a.EmitError(events, a.Name(), fmt.Errorf("sop_id_1 and sop_id_2 are required"))
		return
	}

	a.EmitProgress(events, a.Name(), 20, "正在获取SOP信息...")

	// Get both SOPs
	sop1, err := a.knowledge.SOPStore.Get(ctx, sopID1)
	if err != nil {
		a.EmitError(events, a.Name(), err)
		return
	}
	if sop1 == nil {
		a.EmitError(events, a.Name(), fmt.Errorf("SOP not found: %s", sopID1))
		return
	}

	sop2, err := a.knowledge.SOPStore.Get(ctx, sopID2)
	if err != nil {
		a.EmitError(events, a.Name(), err)
		return
	}
	if sop2 == nil {
		a.EmitError(events, a.Name(), fmt.Errorf("SOP not found: %s", sopID2))
		return
	}

	a.EmitProgress(events, a.Name(), 50, "分析对比...")

	// Calculate metrics for comparison
	sop1Steps := len(sop1.Steps)
	sop2Steps := len(sop2.Steps)

	sop1TotalDuration := 0
	for _, step := range sop1.Steps {
		sop1TotalDuration += step.DurationMinutes
	}

	sop2TotalDuration := 0
	for _, step := range sop2.Steps {
		sop2TotalDuration += step.DurationMinutes
	}

	sop1Warnings := 0
	for _, step := range sop1.Steps {
		if step.Warning != "" {
			sop1Warnings++
		}
	}

	sop2Warnings := 0
	for _, step := range sop2.Steps {
		if step.Warning != "" {
			sop2Warnings++
		}
	}

	// Build comparison
	comparison := map[string]any{
		"sop1": map[string]any{
			"id":        sop1.ID,
			"name":      sop1.Name,
			"version":   sop1.Version,
			"steps":     sop1Steps,
			"duration":  sop1TotalDuration,
			"warnings":  sop1Warnings,
			"equipment": sop1.Equipment,
		},
		"sop2": map[string]any{
			"id":        sop2.ID,
			"name":      sop2.Name,
			"version":   sop2.Version,
			"steps":     sop2Steps,
			"duration":  sop2TotalDuration,
			"warnings":  sop2Warnings,
			"equipment": sop2.Equipment,
		},
		"comparison": map[string]any{
			"duration_diff":     sop2TotalDuration - sop1TotalDuration,
			"duration_diff_pct": 0.0,
			"steps_diff":        sop2Steps - sop1Steps,
			"warnings_diff":     sop2Warnings - sop1Warnings,
		},
	}

	if sop1TotalDuration > 0 {
		comparison["comparison"].(map[string]any)["duration_diff_pct"] =
			float64(sop2TotalDuration-sop1TotalDuration) / float64(sop1TotalDuration) * 100
	}

	// Determine which is more efficient
	var recommendation string
	if sop2TotalDuration < sop1TotalDuration && sop2Steps <= sop1Steps {
		recommendation = fmt.Sprintf("%s 效率更高(时间减少%d分钟)", sop2.Name, sop1TotalDuration-sop2TotalDuration)
	} else if sop1TotalDuration < sop2TotalDuration && sop1Steps <= sop2Steps {
		recommendation = fmt.Sprintf("%s 效率更高(时间减少%d分钟)", sop1.Name, sop2TotalDuration-sop1TotalDuration)
	} else {
		recommendation = "两者各有优劣，需根据实际情况选择"
	}
	comparison["recommendation"] = recommendation

	a.EmitData(events, a.Name(), "sop_comparison", comparison)

	// Generate comparison text
	text := fmt.Sprintf("📊 SOP效率对比\n\n")
	text += fmt.Sprintf("SOP 1: %s (v%s)\n", sop1.Name, sop1.Version)
	text += fmt.Sprintf("SOP 2: %s (v%s)\n\n", sop2.Name, sop2.Version)

	text += fmt.Sprintf("| 指标 | %s | %s |\n", sop1.Name, sop2.Name)
	text += fmt.Sprintf("|------|----|----|\n")
	text += fmt.Sprintf("| 步骤数 | %d | %d |\n", sop1Steps, sop2Steps)
	text += fmt.Sprintf("| 总时长 | %d分钟 | %d分钟 |\n", sop1TotalDuration, sop2TotalDuration)
	text += fmt.Sprintf("| 安全警告 | %d | %d |\n\n", sop1Warnings, sop2Warnings)

	text += fmt.Sprintf("💡 推荐: %s\n", recommendation)

	a.EmitText(events, a.Name(), text)

	// Add action buttons
	a.EmitAction(events, a.Name(), "查看SOP1", "view_sop", map[string]any{"sop_id": sopID1})
	a.EmitAction(events, a.Name(), "查看SOP2", "view_sop", map[string]any{"sop_id": sopID2})

	a.EmitProgress(events, a.Name(), 100, "对比完成")
}

// handleOptimizationSuggestions generates process optimization suggestions.
func (a *EfficiencyAgent) handleOptimizationSuggestions(ctx context.Context, events chan<- *agent.AgentEvent,
	workstationID, location string) {

	a.EmitProgress(events, a.Name(), 20, "正在收集数据...")

	// Get workstations
	var workstations []*industrial.Workstation
	var err error

	if workstationID != "" {
		ws, err := a.knowledge.WorkstationStore.Get(ctx, workstationID)
		if err != nil {
			a.EmitError(events, a.Name(), err)
			return
		}
		if ws != nil {
			workstations = []*industrial.Workstation{ws}
		}
	} else if location != "" {
		workstations, _, err = a.knowledge.WorkstationStore.GetByLocation(ctx, location, 100, 0)
	} else {
		workstations, _, err = a.knowledge.WorkstationStore.List(ctx, 100, 0)
	}
	if err != nil {
		a.EmitError(events, a.Name(), err)
		return
	}

	a.EmitProgress(events, a.Name(), 40, "分析效率数据...")

	// Get recent violations for pattern analysis
	timeEnd := time.Now().Unix()
	timeStart := timeEnd - 604800 // last week

	violations, _, err := a.knowledge.ViolationStore.GetByTimeRange(ctx, timeStart, timeEnd, 1000, 0)
	if err != nil {
		a.logger.Warn("failed to get violations", "error", err)
	}

	// Analyze violation patterns by SOP
	sopViolationCounts := make(map[string]int)
	sopViolationDetails := make(map[string][]*industrial.ViolationRecord)
	for _, v := range violations {
		sopViolationCounts[v.SOPID]++
		sopViolationDetails[v.SOPID] = append(sopViolationDetails[v.SOPID], v)
	}

	// Generate suggestions
	var suggestions []map[string]any

	// Low utilization suggestions
	for _, ws := range workstations {
		if ws.UtilizationRate < 50 && ws.Status == industrial.StatusIdle {
			suggestions = append(suggestions, map[string]any{
				"type":       "underutilization",
				"priority":   "high",
				"target":     ws.Name,
				"issue":      fmt.Sprintf("工位利用率仅%.1f%%，存在产能浪费", ws.UtilizationRate),
				"suggestion": "建议增加订单或调整生产计划",
			})
		}
	}

	// High violation SOP suggestions
	for sopID, count := range sopViolationCounts {
		if count >= 3 {
			sop, _ := a.knowledge.SOPStore.Get(ctx, sopID)
			if sop != nil {
				suggestions = append(suggestions, map[string]any{
					"type":       "sop_optimization",
					"priority":   "high",
					"target":     sop.Name,
					"issue":      fmt.Sprintf("本周%d次违规", count),
					"suggestion": "建议审查SOP步骤，加强操作培训",
				})
			}
		}
	}

	// Maintenance suggestion
	for _, ws := range workstations {
		if ws.Status == industrial.StatusMaintenance {
			suggestions = append(suggestions, map[string]any{
				"type":       "maintenance",
				"priority":   "medium",
				"target":     ws.Name,
				"issue":      "工位处于维护状态",
				"suggestion": "建议加快维护进度，减少产能损失",
			})
		}
	}

	// Equipment suggestion (workstations with many equipment)
	for _, ws := range workstations {
		if len(ws.Equipment) > 4 {
			suggestions = append(suggestions, map[string]any{
				"type":       "equipment_optimization",
				"priority":   "low",
				"target":     ws.Name,
				"issue":      fmt.Sprintf("工位设备过多(%d种)", len(ws.Equipment)),
				"suggestion": "考虑设备整合或标准化配置",
			})
		}
	}

	// High utilization suggestion
	for _, ws := range workstations {
		if ws.UtilizationRate > 90 {
			suggestions = append(suggestions, map[string]any{
				"type":       "overload",
				"priority":   "high",
				"target":     ws.Name,
				"issue":      fmt.Sprintf("工位利用率%.1f%%，超负荷运行", ws.UtilizationRate),
				"suggestion": "建议增加操作人员或考虑扩展产能",
			})
		}
	}

	// Sort by priority
	priorityOrder := map[string]int{"high": 0, "medium": 1, "low": 2}
	sort.Slice(suggestions, func(i, j int) bool {
		return priorityOrder[suggestions[i]["priority"].(string)] < priorityOrder[suggestions[j]["priority"].(string)]
	})

	a.EmitProgress(events, a.Name(), 80, "生成优化方案...")

	result := map[string]any{
		"suggestions":     suggestions,
		"total_count":     len(suggestions),
		"high_priority":   countByPriority(suggestions, "high"),
		"medium_priority": countByPriority(suggestions, "medium"),
		"low_priority":    countByPriority(suggestions, "low"),
	}

	a.EmitData(events, a.Name(), "optimization_suggestions", result)

	// Generate summary text
	text := fmt.Sprintf("💡 优化建议报告\n\n")
	text += fmt.Sprintf("共%d条建议\n\n", len(suggestions))

	highCount := countByPriority(suggestions, "high")
	mediumCount := countByPriority(suggestions, "medium")
	lowCount := countByPriority(suggestions, "low")

	if highCount > 0 {
		text += fmt.Sprintf("🔴 高优先级: %d条\n", highCount)
	}
	if mediumCount > 0 {
		text += fmt.Sprintf("🟡 中优先级: %d条\n", mediumCount)
	}
	if lowCount > 0 {
		text += fmt.Sprintf("🟢 低优先级: %d条\n", lowCount)
	}

	text += "\n详细建议:\n"
	for i, s := range suggestions {
		priorityIcon := map[string]string{"high": "🔴", "medium": "🟡", "low": "🟢"}
		icon := priorityIcon[s["priority"].(string)]
		text += fmt.Sprintf("\n%d. %s %s\n", i+1, icon, s["issue"])
		text += fmt.Sprintf("   建议: %s\n", s["suggestion"])
	}

	a.EmitText(events, a.Name(), text)

	// Add action buttons
	if len(suggestions) > 0 {
		a.EmitAction(events, a.Name(), "查看工位", "view_workstation", map[string]any{"workstation_id": workstations[0].ID})
	}

	a.EmitProgress(events, a.Name(), 100, "建议已生成")
}

// countByPriority counts suggestions by priority.
func countByPriority(suggestions []map[string]any, priority string) int {
	count := 0
	for _, s := range suggestions {
		if s["priority"].(string) == priority {
			count++
		}
	}
	return count
}
