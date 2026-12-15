/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    advice.go
 * @Brief     :    generate_advice Agent - generates optimization advice based on historical data.
 *                  Combines LLM with historical data analysis from search.Engine.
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

// AdviceAgent implements the generate_advice Agent.
type AdviceAgent struct {
	engine     *search.Engine
	summarizer *search.Summarizer
	logger     *slog.Logger
}

// NewAdviceAgent creates a new AdviceAgent.
func NewAdviceAgent(engine *search.Engine, summarizer *search.Summarizer) *AdviceAgent {
	return &AdviceAgent{
		engine:     engine,
		summarizer: summarizer,
		logger:     slog.Default(),
	}
}

// Name returns the Agent name.
func (a *AdviceAgent) Name() string {
	return "generate_advice"
}

// Description returns the Agent description for LLM decision-making.
func (a *AdviceAgent) Description() string {
	return `基于历史数据生成优化建议.
    当用户问"怎么改进"、"如何优化"、"有什么建议"时使用.
    结合事件趋势、异常模式、规则引擎, 输出可执行的建议.`
}

// Parameters returns the JSON Schema for agent parameters.
func (a *AdviceAgent) Parameters() json.RawMessage {
	return json.RawMessage(`{
        "type": "object",
        "properties": {
            "topic": {
                "type": "string",
                "description": "建议主题, 如 '减少误报'"
            },
            "context": {
                "type": "object",
                "description": "上下文数据"
            },
            "time_range": {
                "type": "object",
                "properties": {
                    "start": {"type": "integer"},
                    "end": {"type": "integer"}
                }
            }
        },
        "required": ["topic"]
    }`)
}

// Run executes the advice generation agent.
func (a *AdviceAgent) Run(ctx context.Context, args map[string]any,
	session *agent.Session) (<-chan *agent.AgentEvent, error) {
	events := make(chan *agent.AgentEvent, 50)

	go func() {
		defer close(events)

		// Extract arguments
		topic := agentcommon.GetString(args, "topic", "")
		if topic == "" {
			topic = "系统优化建议"
		}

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
		events <- agent.NewProgressEvent(a.Name(), 10, "正在收集历史数据...")

		// Collect data for analysis
		data := a.collectDataForAdvice(ctx, timeStart, timeEnd, session)

		// Progress: analyzing patterns
		events <- agent.NewProgressEvent(a.Name(), 40, "正在分析模式...")

		// Analyze and generate advice
		//
		// ★ 2026-11-02: 移除了原先的 "RAG Enhancement" 分支.
		//
		//	原因 (与 report.go 同构):
		//	  1. `NewAdviceAgentWithRAG` **零调用方** ⇒ 生产 `ragPipeline` 恒为 nil
		//	     ⇒ 该分支**从未执行过**.
		//	  2. `retrieveRAGKnowledge` 检索的是"知识库", 但 rag 包无生产 KnowledgeStore
		//	     ⇒ 即便接线也是空索引.
		//	  3. 更关键: `ragContext` 参数**传进了 generateAdviceList 但函数体里从未被使用**
		//	     ⇒ 整条链路是"接了线但什么都不做"的假接线.
		//
		//	⇒ 本 Agent 的建议完全基于**当前周期的真实统计** (collectDataForAdvice),
		//	  不依赖任何外部知识库 —— 这才是诚实的实现.
		adviceList := a.generateAdviceList(data, topic)

		// Progress: formatting output
		events <- agent.NewProgressEvent(a.Name(), 70, "整理建议...")

		// Send data event with advice list
		adviceData := map[string]any{
			"topic":      topic,
			"time_start": timeStart,
			"time_end":   timeEnd,
			"advice":     adviceList,
			"stats":      data,
		}
		events <- agent.NewDataEvent(a.Name(), "advice_list", adviceData)

		// Send text summary
		text := a.formatAdviceText(adviceList, topic, data)
		events <- agent.NewTextDelta(a.Name(), text)

		// Progress: done
		events <- agent.NewProgressEvent(a.Name(), 100, "建议生成完成")

		// Store in session
		session.SetMetadata("last_advice", adviceList)

		// Agent end
		events <- agent.NewAgentEnd(a.Name())
	}()

	return events, nil
}

// adviceData holds data collected for advice generation.
type adviceData struct {
	totalEvents  int
	totalAlerts  int
	cameraCount  int
	topClasses   map[string]int
	anomalyCount int
	peakHours    map[int]int
}

// collectDataForAdvice collects data for advice generation.
func (a *AdviceAgent) collectDataForAdvice(ctx context.Context, timeStart, timeEnd int64,
	session *agent.Session) map[string]any {

	// Check if engine is available
	if a.engine == nil {
		return nil
	}

	// Build search request
	req := &search.FederatedSearchRequest{
		TimeStart: timeStart,
		TimeEnd:   timeEnd,
		Limit:     500,
	}

	if len(session.CameraIDs) > 0 {
		req.CameraIDs = session.CameraIDs
	}

	// Execute search
	resp, err := a.engine.Search(ctx, req)
	if err != nil {
		a.logger.Warn("search failed for advice", "error", err)
		return nil
	}

	// Analyze results
	data := make(map[string]any)
	data["total_events"] = len(resp.Results)
	data["nodes_queried"] = resp.NodesQueried

	// Count by class
	classCount := make(map[string]int)
	cameraSet := make(map[string]int)
	anomalyCount := 0
	hourCount := make(map[int]int)

	for _, r := range resp.Results {
		class := r.ClassZhName
		if class == "" {
			class = r.ClassName
		}
		if class == "" {
			class = "其他"
		}
		classCount[class]++
		cameraSet[r.CameraID]++

		if r.Score > 0 && r.Score < 0.5 {
			anomalyCount++
		}

		hour := time.Unix(r.Timestamp, 0).Hour()
		hourCount[hour]++
	}

	data["camera_count"] = len(cameraSet)
	data["top_classes"] = classCount
	data["anomaly_count"] = anomalyCount
	data["hour_distribution"] = hourCount

	return data
}

// generateAdviceList generates advice based on collected data.
func (a *AdviceAgent) generateAdviceList(data map[string]any, topic string) []map[string]any {
	var adviceList []map[string]any

	// Extract data
	totalEvents, _ := data["total_events"].(int)
	cameraCount, _ := data["camera_count"].(int)
	anomalyCount, _ := data["anomaly_count"].(int)
	topClasses, _ := data["top_classes"].(map[string]int)

	// Generate advice based on patterns
	if anomalyCount > totalEvents/10 {
		adviceList = append(adviceList, map[string]any{
			"priority":    "high",
			"category":    "检测质量",
			"title":       "降低误报率",
			"description": fmt.Sprintf("检测到 %d 个低置信度事件，建议检查摄像头角度和光线条件", anomalyCount),
			"action":      "调整检测阈值或优化摄像头配置",
		})
	}

	if cameraCount > 10 {
		// Find most active cameras
		var maxCam string
		var maxCount int
		for cam, count := range topClasses {
			if count > maxCount {
				maxCount = count
				maxCam = cam
			}
		}
		if maxCam != "" {
			adviceList = append(adviceList, map[string]any{
				"priority":    "medium",
				"category":    "资源分配",
				"title":       "优化监控覆盖",
				"description": fmt.Sprintf("摄像头 %s 检测事件最多，建议评估其监控区域是否需要调整", maxCam),
				"action":      "考虑重新分配监控资源或增加重点区域覆盖",
			})
		}
	}

	// Time-based advice
	if hourDist, ok := data["hour_distribution"].(map[int]int); ok {
		var peakHour int
		var peakCount int
		for hour, count := range hourDist {
			if count > peakCount {
				peakCount = count
				peakHour = hour
			}
		}
		if peakHour > 0 {
			adviceList = append(adviceList, map[string]any{
				"priority":    "low",
				"category":    "运维建议",
				"title":       "高峰时段注意",
				"description": fmt.Sprintf("事件高峰出现在 %d:00 左右，建议在此时间段加强监控", peakHour),
				"action":      "可设置定时任务在高峰时段优先处理告警",
			})
		}
	}

	// General advice based on topic
	switch topic {
	case "减少误报", "降低误报":
		adviceList = append(adviceList,
			map[string]any{
				"priority":    "high",
				"category":    "配置优化",
				"title":       "调整检测灵敏度",
				"description": "适当提高置信度阈值，减少低质量检测结果",
				"action":      "在规则配置中增加最小置信度要求",
			},
			map[string]any{
				"priority":    "medium",
				"category":    "环境优化",
				"title":       "改善光线条件",
				"description": "光线不足会导致误报增加，建议安装补光灯",
				"action":      "检查夜间照明设备工作状态",
			},
		)
	case "提升性能", "性能优化":
		adviceList = append(adviceList,
			map[string]any{
				"priority":    "high",
				"category":    "系统配置",
				"title":       "优化搜索范围",
				"description": fmt.Sprintf("当前搜索 %d 条记录，可考虑限制时间范围或摄像头数量", totalEvents),
				"action":      "使用更精确的过滤条件减少搜索范围",
			},
		)
	default:
		// General optimization advice
		adviceList = append(adviceList,
			map[string]any{
				"priority":    "medium",
				"category":    "常规维护",
				"title":       "定期检查摄像头状态",
				"description": "建议每周检查一次摄像头角度和清洁度",
				"action":      "建立摄像头维护检查清单",
			},
		)
	}

	// Add topic-specific advice
	adviceList = append(adviceList, map[string]any{
		"priority":    "info",
		"category":    "数据洞察",
		"title":       fmt.Sprintf("关于 '%s' 的建议", topic),
		"description": fmt.Sprintf("在过去7天内共处理 %d 个事件，涉及 %d 个摄像头", totalEvents, cameraCount),
		"action":      "请根据实际情况采纳或调整建议",
	})

	return adviceList
}

// formatAdviceText formats advice list as text.
func (a *AdviceAgent) formatAdviceText(adviceList []map[string]any, topic string, data map[string]any) string {
	if len(adviceList) == 0 {
		return "暂无针对该主题的建议"
	}

	var text string
	text = fmt.Sprintf("📋 基于 '%s' 主题的分析，建议如下:\n\n", topic)

	for i, advice := range adviceList {
		priority, _ := advice["priority"].(string)
		title, _ := advice["title"].(string)
		description, _ := advice["description"].(string)

		icon := "📌"
		switch priority {
		case "high":
			icon = "🔴"
		case "medium":
			icon = "🟡"
		case "low":
			icon = "🟢"
		}

		text += fmt.Sprintf("%d. %s %s\n", i+1, icon, title)
		text += fmt.Sprintf("   %s\n\n", description)
	}

	return text
}
