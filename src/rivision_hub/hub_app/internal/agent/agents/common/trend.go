/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    trend.go
 * @Brief     :    analyze_trend Agent - analyzes event trends and generates chart data.
 *                  Uses search.Engine for aggregation and trend analysis.
 * @History   :
 *    2026-10-10 Initial: Week 3 Agent (spec.md §17.1)
 *------------------------------------------------------------------------------
 */

package common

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

// TrendAgent implements the analyze_trend Agent.
type TrendAgent struct {
	engine *search.Engine
	logger *slog.Logger
}

// NewTrendAgent creates a new TrendAgent.
func NewTrendAgent(engine *search.Engine) *TrendAgent {
	return &TrendAgent{
		engine: engine,
		logger: slog.Default(),
	}
}

// Name returns the Agent name.
func (a *TrendAgent) Name() string {
	return "analyze_trend"
}

// Description returns the Agent description for LLM decision-making.
func (a *TrendAgent) Description() string {
	return `分析事件趋势, 生成图表数据.
    当用户问"看趋势"、"看变化"、"对比"时使用.
    支持按小时/天/摄像头分组, 返回图表数据.`
}

// Parameters returns the JSON Schema for agent parameters.
func (a *TrendAgent) Parameters() json.RawMessage {
	return json.RawMessage(`{
        "type": "object",
        "properties": {
            "metric": {
                "type": "string",
                "enum": ["detection_count", "alert_count", "person_count", "vehicle_count"],
                "description": "分析指标"
            },
            "group_by": {
                "type": "string",
                "enum": ["hour", "day", "camera", "object_type"],
                "default": "hour",
                "description": "分组方式"
            },
            "time_start": {
                "type": "integer",
                "description": "起始时间戳 (Unix seconds)"
            },
            "time_end": {
                "type": "integer",
                "description": "结束时间戳 (Unix seconds)"
            }
        },
        "required": ["metric", "time_start", "time_end"]
    }`)
}

// Run executes the trend analysis agent.
func (a *TrendAgent) Run(ctx context.Context, args map[string]any,
	session *agent.Session) (<-chan *agent.AgentEvent, error) {
	events := make(chan *agent.AgentEvent, 50)

	go func() {
		defer close(events)

		// Extract arguments
		metric := agentcommon.GetString(args, "metric", "detection_count")
		groupBy := agentcommon.GetString(args, "group_by", "hour")
		// ★ P0 根治 (2026-10-21): 走 ResolveTimeRange 统一入口, 顶层字段不再绕过归一化
		timeStart, timeEnd := agentcommon.ResolveTimeRange(args, 0, 0)

		// Agent start event
		events <- agent.NewAgentStart(a.Name(), args)

		// Validate time range
		// ★ ResolveTimeRange 已做自愈 (start>0&&end==0 → end=now, start>end → 交换),
		//   这里只兜底"完全未指定"的情况.
		if timeStart == 0 || timeEnd == 0 {
			now := time.Now().Unix()
			if timeStart == 0 {
				timeStart = now - 86400 // Default to last 24 hours
			}
			if timeEnd == 0 {
				timeEnd = now
			}
		}

		// Progress: collecting data
		events <- agent.NewProgressEvent(a.Name(), 20, "正在收集数据...")

		// Build chart data based on metric and group_by
		chartData, err := a.analyzeTrend(ctx, metric, groupBy, timeStart, timeEnd, session)
		if err != nil {
			a.logger.Error("trend analysis failed", "error", err)
			events <- agent.NewAgentError(a.Name(), err)
			return
		}

		// Progress: done
		events <- agent.NewProgressEvent(a.Name(), 80, "生成图表...")

		// Send chart data event
		events <- agent.NewDataEvent(a.Name(), "trend", chartData)

		// Generate text summary
		summary := a.buildTrendSummary(chartData, metric, groupBy)
		if summary != "" {
			events <- agent.NewTextDelta(a.Name(), summary)
		}

		// Progress: done
		events <- agent.NewProgressEvent(a.Name(), 100, "分析完成")

		// Agent end
		events <- agent.NewAgentEnd(a.Name())
	}()

	return events, nil
}

// analyzeTrend performs trend analysis based on metric and group_by.
func (a *TrendAgent) analyzeTrend(ctx context.Context, metric, groupBy string,
	timeStart, timeEnd int64, session *agent.Session) (map[string]any, error) {

	// Build search request for aggregation
	req := &search.FederatedSearchRequest{
		TimeStart: timeStart,
		TimeEnd:   timeEnd,
		Limit:     1000,
	}

	// Add camera filter from session
	if len(session.CameraIDs) > 0 {
		req.CameraIDs = session.CameraIDs
	}

	// Check if engine is available
	if a.engine == nil {
		return nil, fmt.Errorf("search engine not available")
	}

	// Search for data points
	resp, err := a.engine.Search(ctx, req)
	if err != nil {
		return nil, err
	}

	// Aggregate based on group_by
	chartData := a.aggregateData(resp.Results, metric, groupBy, timeStart, timeEnd)

	return chartData, nil
}

// aggregateData aggregates results into chart data.
func (a *TrendAgent) aggregateData(results []search.UnifiedResult, metric, groupBy string,
	timeStart, timeEnd int64) map[string]any {

	var labels []string
	var values []int
	var chartType string

	switch groupBy {
	case "hour":
		chartType = "line"
		labels, values = a.aggregateByHour(results, timeStart, timeEnd)
	case "day":
		chartType = "bar"
		labels, values = a.aggregateByDay(results, timeStart, timeEnd)
	case "camera":
		chartType = "pie"
		labels, values = a.aggregateByCamera(results)
	case "object_type":
		chartType = "bar"
		labels, values = a.aggregateByType(results)
	default:
		chartType = "line"
		labels, values = a.aggregateByHour(results, timeStart, timeEnd)
	}

	return map[string]any{
		"metric":     metric,
		"group_by":   groupBy,
		"chart_type": chartType,
		"labels":     labels,
		"values":     values,
		"time_start": timeStart,
		"time_end":   timeEnd,
	}
}

// aggregateByHour aggregates results by hour.
func (a *TrendAgent) aggregateByHour(results []search.UnifiedResult, timeStart, timeEnd int64) ([]string, []int) {
	// Create hourly buckets
	hours := make(map[string]int)

	// Calculate number of hours
	duration := timeEnd - timeStart
	hourCount := int(duration / 3600)
	if hourCount < 1 {
		hourCount = 24
	}
	if hourCount > 168 { // Max 7 days
		hourCount = 168
	}

	// Initialize buckets
	startTime := time.Unix(timeStart, 0).Truncate(time.Hour)
	for i := 0; i < hourCount; i++ {
		t := startTime.Add(time.Duration(i) * time.Hour)
		key := t.Format("15:04")
		hours[key] = 0
	}

	// Fill buckets
	for _, r := range results {
		t := time.Unix(r.Timestamp, 0)
		key := t.Format("15:04")
		if _, ok := hours[key]; ok {
			hours[key]++
		}
	}

	// Convert to slices
	labels := make([]string, 0, len(hours))
	values := make([]int, 0, len(hours))
	for label, value := range hours {
		labels = append(labels, label)
		values = append(values, value)
	}

	return labels, values
}

// aggregateByDay aggregates results by day.
func (a *TrendAgent) aggregateByDay(results []search.UnifiedResult, timeStart, timeEnd int64) ([]string, []int) {
	days := make(map[string]int)

	for _, r := range results {
		t := time.Unix(r.Timestamp, 0).Truncate(24 * time.Hour)
		key := t.Format("01-02")
		days[key]++
	}

	labels := make([]string, 0, len(days))
	values := make([]int, 0, len(days))
	for label, value := range days {
		labels = append(labels, label)
		values = append(values, value)
	}

	return labels, values
}

// aggregateByCamera aggregates results by camera.
func (a *TrendAgent) aggregateByCamera(results []search.UnifiedResult) ([]string, []int) {
	cameras := make(map[string]int)

	for _, r := range results {
		camName := r.CameraName
		if camName == "" {
			camName = r.CameraID
		}
		cameras[camName]++
	}

	labels := make([]string, 0, len(cameras))
	values := make([]int, 0, len(cameras))
	for label, value := range cameras {
		labels = append(labels, label)
		values = append(values, value)
	}

	return labels, values
}

// aggregateByType aggregates results by object type.
func (a *TrendAgent) aggregateByType(results []search.UnifiedResult) ([]string, []int) {
	types := make(map[string]int)

	for _, r := range results {
		className := r.ClassZhName
		if className == "" {
			className = r.ClassName
		}
		if className == "" {
			className = "其他"
		}
		types[className]++
	}

	labels := make([]string, 0, len(types))
	values := make([]int, 0, len(types))
	for label, value := range types {
		labels = append(labels, label)
		values = append(values, value)
	}

	return labels, values
}

// buildTrendSummary creates a text summary of trend analysis.
func (a *TrendAgent) buildTrendSummary(chartData map[string]any, metric, groupBy string) string {
	labels, _ := chartData["labels"].([]string)
	values, _ := chartData["values"].([]int)

	if len(values) == 0 {
		return "暂无趋势数据"
	}

	// Calculate statistics
	var total int
	var maxVal int
	var maxIdx int
	for i, v := range values {
		total += v
		if v > maxVal {
			maxVal = v
			maxIdx = i
		}
	}

	avg := float64(total) / float64(len(values))

	var summary string
	switch groupBy {
	case "hour":
		summary = fmt.Sprintf("按小时统计: 共 %d 个时间点, %d 个事件", len(values), total)
		if maxIdx < len(labels) {
			summary += fmt.Sprintf(", 高峰时段: %s (%d 次)", labels[maxIdx], maxVal)
		}
	case "day":
		summary = fmt.Sprintf("按天统计: 共 %d 天, %d 个事件", len(values), total)
		if maxIdx < len(labels) {
			summary += fmt.Sprintf(", 高峰日: %s (%d 次)", labels[maxIdx], maxVal)
		}
	case "camera":
		summary = fmt.Sprintf("按摄像头统计: 共 %d 个摄像头, %d 个事件", len(values), total)
		if maxIdx < len(labels) {
			summary += fmt.Sprintf(", 最多: %s (%d 次)", labels[maxIdx], maxVal)
		}
	case "object_type":
		summary = fmt.Sprintf("按类别统计: 共 %d 种类型, %d 个事件", len(values), total)
		if maxIdx < len(labels) {
			summary += fmt.Sprintf(", 最常见: %s (%d 次)", labels[maxIdx], maxVal)
		}
	}

	summary += fmt.Sprintf(", 平均: %.1f 次/项", avg)

	return summary
}
