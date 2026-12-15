/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    summarize.go
 * @Brief     :    summarize_events Agent - summarizes events within a time range.
 *                  Wraps search.Summarizer for LLM-based summary generation.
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
	"sort"
	"time"

	"github.com/rivision/rivision_hub/hub_app/internal/agent"
	"github.com/rivision/rivision_hub/hub_app/internal/agent/agentcommon"
	"github.com/rivision/rivision_hub/hub_app/internal/search"
)

// SummarizeAgent implements the summarize_events Agent.
type SummarizeAgent struct {
	engine     *search.Engine
	summarizer *search.Summarizer
	logger     *slog.Logger
}

// NewSummarizeAgent creates a new SummarizeAgent.
func NewSummarizeAgent(engine *search.Engine, summarizer *search.Summarizer) *SummarizeAgent {
	return &SummarizeAgent{
		engine:     engine,
		summarizer: summarizer,
		logger:     slog.Default(),
	}
}

// Name returns the Agent name.
func (a *SummarizeAgent) Name() string {
	return "summarize_events"
}

// Description returns the Agent description for LLM decision-making.
func (a *SummarizeAgent) Description() string {
	return `总结一段时间内发生的事件, 生成 timeline + 统计 + 高亮 + 建议.
    当用户问"总结一下"、"讲讲发生了什么"、"梳理一下今天的事"时使用.
    返回结构化摘要, 含时间线、统计、高亮、建议.`
}

// Parameters returns the JSON Schema for agent parameters.
func (a *SummarizeAgent) Parameters() json.RawMessage {
	return json.RawMessage(`{
        "type": "object",
        "properties": {
            "query": {
                "type": "string",
                "description": "总结主题, 如 '今天的告警'"
            },
            "time_start": {
                "type": "integer",
                "description": "起始时间戳 (Unix seconds)"
            },
            "time_end": {
                "type": "integer",
                "description": "结束时间戳 (Unix seconds)"
            },
            "camera_ids": {
                "type": "array",
                "items": {"type": "string"},
                "description": "摄像头 ID 列表"
            }
        },
        "required": ["query", "time_start", "time_end"]
    }`)
}

// Run executes the summarize agent.
func (a *SummarizeAgent) Run(ctx context.Context, args map[string]any,
	session *agent.Session) (<-chan *agent.AgentEvent, error) {
	events := make(chan *agent.AgentEvent, 50)

	go func() {
		defer close(events)

		// Extract arguments
		query := agentcommon.GetString(args, "query", "")
		// ★ P0 根治 (2026-10-21): 走 ResolveTimeRange 统一入口, 顶层 time_start/time_end
		//   不再绕过单位归一化 (LLM 写小时数时会被正确翻译).
		timeStart, timeEnd := agentcommon.ResolveTimeRange(args, 0, 0)
		cameraIDs := agentcommon.GetStringSlice(args, "camera_ids")

		if query == "" {
			query = "总结事件"
		}

		// Agent start event
		events <- agent.NewAgentStart(a.Name(), args)

		// Validate time range
		if timeStart == 0 || timeEnd == 0 {
			// Use session context or default to last 24 hours
			if session.TimeRange != nil {
				timeStart = session.TimeRange.Start
				timeEnd = session.TimeRange.End
			} else {
				now := time.Now().Unix()
				timeEnd = now
				timeStart = now - 86400 // 24 hours ago
			}
		}

		// Progress: searching for events
		events <- agent.NewProgressEvent(a.Name(), 10, "正在收集事件数据...")

		// Build search request
		req := &search.FederatedSearchRequest{
			Query:     query,
			CameraIDs: cameraIDs,
			TimeStart: timeStart,
			TimeEnd:   timeEnd,
			Limit:     50,
		}
		// ★ P0 FIX (2026-10-23, bug #at-mention-intent-responsibility):
		//   用户 @ 了本 agent 时, 由 ctx 传入强制意图 (summary_search),
		//   使 search 层跳过意图重新分类 → ForceNoText=true → 纯时间窗查询.
		//   未 @ 时 no-op, 行为不变.
		agentcommon.ApplyForcedIntent(ctx, req)

		// Override with session context if not specified
		if len(req.CameraIDs) == 0 && len(session.CameraIDs) > 0 {
			req.CameraIDs = session.CameraIDs
		}

		// Check if engine is available
		if a.engine == nil {
			events <- agent.NewAgentError(a.Name(), fmt.Errorf("search engine not available"))
			return
		}

		// Execute search
		resp, err := a.engine.Search(ctx, req)
		if err != nil {
			a.logger.Error("search failed for summarize", "error", err)
			events <- agent.NewAgentError(a.Name(), err)
			return
		}

		// Progress: generating summary
		events <- agent.NewProgressEvent(a.Name(), 50, "正在生成摘要...")

		// Generate summary using Summarizer
		var summaryResp *search.SummaryResponse
		if a.summarizer != nil {
			summaryReq := &search.SummaryRequest{
				Query:        query,
				Results:      resp.Results,
				NodesQueried: resp.NodesQueried,
				SearchTimeMs: resp.LatencyMs,
			}
			summaryResp, err = a.summarizer.GenerateSummary(ctx, summaryReq)
			if err != nil {
				a.logger.Warn("summarizer failed", "error", err)
				// Continue without LLM summary
			}
		}

		// Progress: formatting output
		events <- agent.NewProgressEvent(a.Name(), 80, "整理结果...")

		// Build structured summary data
		summaryData := a.buildSummaryData(resp, summaryResp, timeStart, timeEnd, query)

		// Send data event
		events <- agent.NewDataEvent(a.Name(), "summary", summaryData)

		// Send text delta with formatted summary
		if summaryResp != nil {
			text := a.formatSummaryText(summaryResp, resp)
			if text != "" {
				events <- agent.NewTextDelta(a.Name(), text)
			}
		} else {
			// Fallback text summary
			text := a.fallbackSummary(resp, query)
			events <- agent.NewTextDelta(a.Name(), text)
		}

		// Progress: done
		events <- agent.NewProgressEvent(a.Name(), 100, "摘要生成完成")

		// Store summary in session
		session.SetMetadata("last_summary", summaryData)

		// Agent end
		events <- agent.NewAgentEnd(a.Name())
	}()

	return events, nil
}

// buildSummaryData creates structured summary data.
func (a *SummarizeAgent) buildSummaryData(
	resp *search.FederatedSearchResponse,
	summaryResp *search.SummaryResponse,
	timeStart, timeEnd int64,
	query string,
) map[string]any {
	// Build stats
	stats := a.buildStats(resp)

	// Build highlights
	highlights := a.buildHighlights(resp)

	// Use LLM summary if available
	// ★ P0 FIX (2026-10-15, UI 2): 用结构化 timeline 替代 LLM 文字 timeline
	//   旧: timeline = LLM 文字 (Qwen3-0.6B 写故事, 不可控)
	//   新: timeline = a.buildTimeline(resp) 已存在, 直接返回结构化数组
	var advice string
	if summaryResp != nil {
		advice = summaryResp.Advice
		if len(summaryResp.Highlights) > 0 {
			highlights = append(highlights, summaryResp.Highlights...)
		}
	}
	timeline := a.buildTimeline(resp)

	return map[string]any{
		"query":       query,
		"time_start":  timeStart,
		"time_end":    timeEnd,
		"time_range":  fmt.Sprintf("%s - %s", agentcommon.FormatTimestamp(timeStart), agentcommon.FormatTimestamp(timeEnd)),
		"timeline":    timeline,
		"stats":       stats,
		"highlights":  highlights,
		"advice":      advice,
		"raw_results": len(resp.Results),
		"total":       resp.Total,
		"nodes":       resp.NodesQueried,
	}
}

// buildTimeline creates a timeline from search results.
func (a *SummarizeAgent) buildTimeline(resp *search.FederatedSearchResponse) []map[string]any {
	if resp == nil || resp.Results == nil || len(resp.Results) == 0 {
		return nil
	}

	// Sort by timestamp DESC (newest first, so Top 5 在卡片里就是最近 5 个)
	results := make([]search.UnifiedResult, len(resp.Results))
	copy(results, resp.Results)
	sort.Slice(results, func(i, j int) bool {
		return results[i].Timestamp > results[j].Timestamp
	})

	timeline := make([]map[string]any, 0, len(results))
	for _, r := range results {
		entry := map[string]any{
			"timestamp":     r.Timestamp,
			"timestamp_str": agentcommon.FormatTimestamp(r.Timestamp),
			"camera_id":     r.CameraID,
			"camera_name":   r.CameraName,
			"description":   r.Description,
			"class_name":    r.ClassName,
			"class_zh":      r.ClassZhName,
			"score":         r.Score,
			// ★ P0 FIX (2026-10-15, UI 2): 透传 ThumbnailURL 让前端能弹 lightbox
			"id":            r.DetectionID,
			"thumbnail_url": r.ThumbnailURL,
		}
		timeline = append(timeline, entry)
	}

	return timeline
}

// buildStats creates statistics from search results.
//
// ★ 修正 (2026-10-26): 区分 total_events 与 total_detections 两个口径.
//
//	旧问题: 无条件用 len(resp.Results) 填 total_events.
//	  在 detections 路径下, 一条结果 = 一个 YOLO 检测框, 而不是一个"事件".
//	  实测旧路径返回 10 条结果 timestamp 完全相同 —— 那是一帧里的多个检测框,
//	  报成 "10 个事件" 是数字虚高与语义误导.
//
//	现行口径:
//	  Source == "alerts"     → 一条 = 一个告警事件, total_events = len(Results)
//	  Source == "detections" → total_events = 0 (不谎报), total_detections = len(Results)
//	  其他/未知 (兼容旧响应)  → 保守按 detections 处理, 同时保留 total_events=len 以兼容
//	                          旧前端与既有测试的断言 (见 summarize_test.go 期望 total_events=5).
func (a *SummarizeAgent) buildStats(resp *search.FederatedSearchResponse) map[string]any {
	if resp == nil || resp.Results == nil {
		return map[string]any{
			"total_events":  0,
			"total_cameras": 0,
		}
	}

	classCount := make(map[string]int)
	cameraSet := make(map[string]bool)

	for _, r := range resp.Results {
		class := r.ClassZhName
		if class == "" {
			class = r.ClassName
		}
		if class == "" {
			class = "其他"
		}
		classCount[class]++
		cameraSet[r.CameraID] = true
	}

	stats := map[string]any{
		"total_events":  len(resp.Results),
		"total_cameras": len(cameraSet),
		"by_class":      classCount,
	}

	// 明确标注数据来源与单位, 让前端与 LLM 都能正确表述.
	switch resp.Source {
	case "alerts":
		stats["source"] = "alerts"
		stats["unit"] = "事件"
		// total_events 已是事件数 (alerts 一条 = 一个事件), 无需调整
	case "detections":
		stats["source"] = "detections"
		stats["unit"] = "检出次数"
		// 一条 = 一个检测框, 不是事件. 不谎报事件数.
		stats["total_events"] = 0
		stats["total_detections"] = len(resp.Results)
	default:
		// 兼容: 旧响应无 Source (或未知). 保持原行为, 仅补充标注.
		stats["unit"] = "条"
	}

	return stats
}

// buildHighlights creates highlight items from search results.
func (a *SummarizeAgent) buildHighlights(resp *search.FederatedSearchResponse) []string {
	if resp == nil || resp.Results == nil {
		return nil
	}

	var highlights []string
	seen := make(map[string]bool)

	// Find anomalies
	anomalyCount := 0
	for _, r := range resp.Results {
		if isAnomaly(r) {
			anomalyCount++
		}
	}
	if anomalyCount > 0 {
		highlights = append(highlights, fmt.Sprintf("⚠️ 检测到 %d 个需关注事件", anomalyCount))
	}

	// Camera coverage
	cameras := make(map[string]bool)
	for _, r := range resp.Results {
		cameras[r.CameraID] = true
	}
	if len(cameras) > 1 {
		highlights = append(highlights, fmt.Sprintf("📹 覆盖 %d 个摄像头", len(cameras)))
	}

	// Remove duplicates
	var unique []string
	for _, h := range highlights {
		if !seen[h] {
			seen[h] = true
			unique = append(unique, h)
		}
	}

	return unique
}

// formatSummaryText formats LLM summary for text output.
func (a *SummarizeAgent) formatSummaryText(resp *search.SummaryResponse, respSearch *search.FederatedSearchResponse) string {
	if resp == nil {
		return ""
	}

	var text string

	if resp.Timeline != "" {
		text += resp.Timeline + "\n\n"
	}

	if len(resp.Stats) > 0 {
		text += "📊 统计: "
		for class, count := range resp.Stats {
			text += fmt.Sprintf("%s %d次 ", class, count)
		}
		text += "\n"
	}

	if len(resp.Highlights) > 0 {
		text += "✨ 高亮:\n"
		for _, h := range resp.Highlights {
			if !agentcommon.ContainsString(resp.Highlights, h) {
				continue
			}
			text += "  • " + h + "\n"
		}
	}

	if resp.Advice != "" {
		text += "\n💡 建议: " + resp.Advice
	}

	return text
}

// fallbackSummary creates a text summary without LLM.
func (a *SummarizeAgent) fallbackSummary(resp *search.FederatedSearchResponse, query string) string {
	if resp == nil || resp.Results == nil || len(resp.Results) == 0 {
		return fmt.Sprintf("在指定时间范围内未找到与 '%s' 相关的事件。", query)
	}

	total := len(resp.Results)
	classCount := make(map[string]int)
	cameraSet := make(map[string]bool)

	for _, r := range resp.Results {
		class := r.ClassZhName
		if class == "" {
			class = r.ClassName
		}
		if class == "" {
			class = "其他"
		}
		classCount[class]++
		cameraSet[r.CameraID] = true
	}

	summary := fmt.Sprintf("在指定时间范围内共发现 %d 个事件\n", total)
	summary += fmt.Sprintf("涉及 %d 个摄像头\n", len(cameraSet))
	summary += "\n📊 分类统计:\n"
	for class, count := range classCount {
		summary += fmt.Sprintf("  • %s: %d 次\n", class, count)
	}

	return summary
}

// isAnomaly checks if a result is anomalous.
func isAnomaly(r search.UnifiedResult) bool {
	if r.Score > 0 && r.Score < 0.5 {
		return true
	}

	desc := r.Description + " " + r.ClassName + " " + r.ClassZhName
	keywords := []string{"异常", "可疑", "陌生人", "入侵", "闯入", "违停"}
	for _, kw := range keywords {
		if agentcommon.ContainsString([]string{desc}, kw) {
			return true
		}
	}
	return false
}
