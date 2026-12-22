/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    search.go
 * @Brief     :    search_events Agent - searches historical video events.
 *                  Wraps search.Engine for federated search across workers.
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
	"strings"

	"github.com/rivision/rivision_hub/hub_app/internal/agent"
	"github.com/rivision/rivision_hub/hub_app/internal/agent/agentcommon"
	"github.com/rivision/rivision_hub/hub_app/internal/search"
)

// SearchAgent implements the search_events Agent.
type SearchAgent struct {
	engine *search.Engine
	logger *slog.Logger

	// P0-13 (2026-10-13): 继承 BaseAgent 以获得 RunInGoroutine panic recover
	agentcommon.BaseAgent
}

// NewSearchAgent creates a new SearchAgent.
func NewSearchAgent(engine *search.Engine) *SearchAgent {
	return &SearchAgent{
		engine:    engine,
		logger:    slog.Default(),
		BaseAgent: *agentcommon.NewBaseAgent(),
	}
}

// Name returns the Agent name.
func (a *SearchAgent) Name() string {
	return "search_events"
}

// Description returns the Agent description for LLM decision-making.
func (a *SearchAgent) Description() string {
	return `在历史视频中搜索相关事件, 返回匹配的视频片段.
    当用户问"找某个时刻发生了什么事"、"查某摄像头某时间的视频"、"找穿红衣的人"时使用.
    返回的视频片段包含时间戳、画面、置信度.`
}

// Parameters returns the JSON Schema for agent parameters.
func (a *SearchAgent) Parameters() json.RawMessage {
	return json.RawMessage(`{
        "type": "object",
        "properties": {
            "query": {
                "type": "string",
                "description": "自然语言搜索查询, 如 '穿红衣的人'"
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
                "description": "摄像头 ID 列表, 空表示全部"
            },
            "top_k": {
                "type": "integer",
                "default": 10,
                "description": "返回结果数量"
            }
        },
        "required": ["query"]
    }`)
}

// Run executes the search agent.
func (a *SearchAgent) Run(ctx context.Context, args map[string]any,
	session *agent.Session) (<-chan *agent.AgentEvent, error) {
	events := make(chan *agent.AgentEvent, 50)

	// P0-13 (2026-10-13): 改用 BaseAgent.RunInGoroutine 提供 panic recover
	// 防止 Agent 内部任何 panic 导致 channel 永不 close, ChatRouter 死锁.
	a.RunInGoroutine(ctx, events, func() {
		// Extract arguments
		query := agentcommon.GetString(args, "query", "")
		if query == "" {
			events <- agent.NewAgentError(a.Name(), fmt.Errorf("query is required"))
			return
		}

		// Agent start event
		events <- agent.NewAgentStart(a.Name(), args)

		// Build search request
		// ★ P0 根治 (2026-10-21): 走 ResolveTimeRange 统一入口, 顶层字段不再绕过归一化
		timeStart, timeEnd := agentcommon.ResolveTimeRange(args, 0, 0)
		req := &search.FederatedSearchRequest{
			Query:     query,
			CameraIDs: agentcommon.GetStringSlice(args, "camera_ids"),
			TimeStart: timeStart,
			TimeEnd:   timeEnd,
			Limit:     agentcommon.GetInt(args, "top_k", 10),
		}
		// ★ P0 FIX (2026-10-23, bug #at-mention-intent-responsibility):
		//   用户 @ 了本 agent 时, 强制意图使 search 层跳过意图重新分类.
		//   未 @ 时 no-op, 行为不变.
		agentcommon.ApplyForcedIntent(ctx, req)

		// Override with session context if not specified
		if req.TimeStart == 0 && session.TimeRange != nil {
			req.TimeStart = session.TimeRange.Start
		}
		if req.TimeEnd == 0 && session.TimeRange != nil {
			req.TimeEnd = session.TimeRange.End
		}
		if len(req.CameraIDs) == 0 && len(session.CameraIDs) > 0 {
			req.CameraIDs = session.CameraIDs
		}

		// Progress: searching
		events <- agent.NewProgressEvent(a.Name(), 20, "正在搜索视频...")

		// Check if engine is available
		if a.engine == nil {
			events <- agent.NewAgentError(a.Name(), fmt.Errorf("search engine not available"))
			return
		}

		// Execute search using existing search.Engine
		resp, err := a.engine.Search(ctx, req)
		if err != nil {
			a.logger.Error("search failed", "error", err, "query", query)
			events <- agent.NewAgentError(a.Name(), err)
			return
		}

		// Progress: processing results
		events <- agent.NewProgressEvent(a.Name(), 70, "处理搜索结果...")

		// Store results in session metadata for other agents
		if resp.Results != nil {
			session.SetMetadata("search_results", resp.Results)
			session.SetMetadata("search_total", resp.Total)
		}

		// Send data event with search results
		results := make([]map[string]any, 0, len(resp.Results))
		for _, r := range resp.Results {
			// ★ P0 FIX (2026-10-14): 补全 VideoClip 所需字段.
			// 前端 VideoClipList 要求 start_time/end_time (秒级时间戳),
			// 否则 formatTime 显示 "NaN-NaN-NaN", formatDuration 显示 "0:01".
			// 修复: 检测 timestamp (秒) 和 start_time/end_time (秒) 是否缺失,
			// 若缺失则用 detection event 的 timestamp 填充.
			// 注意: Detection 只有 timestamp, 无 start_time/end_time 概念,
			// 这里把 timestamp 作为时刻点填充, duration 设为 1 秒 (最小感知单位).
			var startTime, endTime int64
			if r.Timestamp > 0 {
				startTime = r.Timestamp
				endTime = r.Timestamp + 1 // 1秒duration, 让用户看到最小时间跨度
			}

			result := map[string]any{
				"id":            r.ID,
				"camera_id":     r.CameraID,
				"camera_name":   r.CameraName,
				"timestamp":     r.Timestamp,
				"timestamp_str": agentcommon.FormatTimestamp(r.Timestamp),
				"start_time":    startTime,     // ★ 新增: EventScreenshot 必需
				"end_time":      endTime,       // ★ 新增: EventScreenshot 必需 (设为+1秒避免0 duration)
				"description":   r.Description, // ★ 前端卡片渲染需要
				"class_name":    r.ClassName,
				"class_zh":      r.ClassZhName,
				"score":         r.Score,
				"thumbnail":     r.ThumbnailURL,
				"source_node":   r.SourceNode,
			}
			results = append(results, result)
		}

		// 注: description 仍发给前端用于卡片渲染, 但 LLM tool message 中会被剥离
		//   防止 LLM 在 summary 中复述 description, 造成与卡片重复.
		//   见 router.go executeToolCall() 的 toolContent 构造.

		events <- agent.NewDataEvent(a.Name(), "search_results", map[string]any{
			"results":       results,
			"total":         resp.Total,
			"latency_ms":    resp.LatencyMs,
			"nodes_queried": resp.NodesQueried,
			"query":         query,
		})

		// ★ P0 FIX (2026-10-30, bug #hub-never-queries-episodes):
		//
		//	★ 缺陷:
		//	  修复前, 本 Agent **只**检索 detections (帧级检测流水).
		//	  detections 没有"事件"概念 ⇒ 回答不了
		//	  "发生了什么 / 谁做了什么 / 结果如何",
		//	  只能罗列时间点和检测框 —— 即"搜索结果罗列".
		//
		//	★ 修复:
		//	  并行查询知识层的 Episode, 把 **叙事** (title/summary/outcome)
		//	  作为**独立的证据类型**发给 LLM.
		//
		//	★ 为什么 Episode 作为**独立** data event 而不是塞进 results:
		//	  两者是**不同的语义粒度**:
		//	    - search_results = 帧级证据 (哪里/什么时候/什么物体)
		//	    - episode_results = 事件级证据 (发生了什么/结果如何)
		//	  混在一个数组里, LLM 无法区分"这是一件发生过的完整事件"
		//	  与"这只是某一帧检测到过人" ⇒ 会混为一谈.
		//	  分开投递 ⇒ LLM 可分别引用, grounding 也能区分证据类型.
		//
		//	★ 为什么用 goroutine 并行而不是串行:
		//	  两者都是 IO 等待 (跨网络), 串行会让总延迟 = 两者之和.
		//	  并行 ⇒ 总延迟 = max(两者), 与 detections 检索同量级.
		//
		//	★ 为什么 Episode 查询失败**不**让整个 Agent 失败:
		//	  Episode 是**增强**而非**必需** —— 没有它仍能给出 detections 答案
		//	  (质量下降但不崩溃). 这是"优雅降级"原则.
		epCh := make(chan []search.Episode, 1)
		go func() {
			// ★ P0 FIX (2026-10-30, bug #episode-query-single-camera-only):
			//
			//	★ 缺陷:
			//	  原实现只传 firstCameraID(req.CameraIDs) —— 即**只查第一个摄像头**.
			//	  ⇒ 用户在界面上选了 3 个摄像头, 问"这些摄像头里发生了什么",
			//	    Episode 检索只覆盖 1/3 的范围 ⇒ 答案**系统性缺失**.
			//
			//	★ 为什么这是严重问题 (原理):
			//	  Episode 是事件级证据. 若只覆盖部分摄像头,
			//	  LLM 看到的证据集就是**有偏样本** ——
			//	  它会自信地说"没有异常"而实际上只是没看到其它摄像头.
			//	  这是**假阴性**, 比报错更危险.
			//
			//	★ 修复: 传**全部**摄像头 ID, 由 Worker 做集合 (交集) 查询.
			//	  Worker 侧已支持 camera_ids (逗号分隔).
			eps, err := a.engine.SearchEpisodes(ctx, &search.EpisodeQuery{
				Q:         query,
				CameraIDs: req.CameraIDs,
				TimeStart: req.TimeStart,
				TimeEnd:   req.TimeEnd,
				Limit:     20,
			})
			if err != nil {
				a.logger.Warn("episode search failed (degrading to detections only)",
					"error", err, "query", query)
				epCh <- nil
				return
			}
			a.logger.Info("episode search done",
				"query", query, "count", len(eps))
			epCh <- eps
		}()

		// Generate text summary
		summary := a.buildSummary(resp, query)
		if summary != "" {
			events <- agent.NewTextDelta(a.Name(), summary)
		}

		// 等待 Episode 结果并投递为独立证据.
		eps := <-epCh
		if len(eps) > 0 {
			epResults := make([]map[string]any, 0, len(eps))
			for _, ep := range eps {
				// ★ actors/actions 投影成**扁平字符串列表**:
				//   LLM 的 tool message 里, 结构化数组的 token 成本高,
				//   且 "class_zh_name" 这类字段名对 LLM 没有信息增量.
				//   投影成 "人" / "进入" 这样的中文短语, 语义密度更高.
				actorNames := make([]string, 0, len(ep.Actors))
				for _, a := range ep.Actors {
					name := a.ClassZhName
					if name == "" {
						name = a.ClassName
					}
					if name != "" {
						actorNames = append(actorNames, name)
					}
				}
				actionVerbs := make([]string, 0, len(ep.Actions))
				for _, act := range ep.Actions {
					verb := act.Verb
					if verb == "" {
						continue
					}
					if act.Subject != "" {
						verb = verb + "(" + act.Subject + ")"
					}
					// ★ P0 FIX (2026-10-30, bug #episode-action-object-always-empty):
					//   把客体也带上 ⇒ "人与椅子交互" 而不是 "人交互".
					//   ★ 为什么对 LLM 有价值:
					//     宾语是**关系**的另一半. 只给动词时 LLM 只能说"发生交互",
					//     给出宾语后 LLM 才能回答"顾客和货架发生了交互".
					if act.Object != "" {
						verb = verb + "→" + act.Object
					}
					actionVerbs = append(actionVerbs, verb)
				}
				// ★ P0 FIX (2026-10-30, bug #episode-actor-appearance-always-empty):
				//   外观特征随参与者一起投影 ⇒ LLM 能回答"穿红衣的人来过吗".
				actorDetails := make([]string, 0, len(ep.Actors))
				for _, a := range ep.Actors {
					name := a.ClassZhName
					if name == "" {
						name = a.ClassName
					}
					if name == "" {
						continue
					}
					if a.Appearance != "" {
						name = name + "(" + a.Appearance + ")"
					}
					actorDetails = append(actorDetails, name)
				}
				epResults = append(epResults, map[string]any{
					"episode_id":       ep.ID,
					"id":               ep.ID,
					"camera_id":        ep.CameraID,
					"camera_name":      ep.CameraName,
					"title":            ep.Title,
					"summary":          ep.Summary,
					"outcome_type":     ep.OutcomeType,
					"outcome_label":    ep.OutcomeLabel,
					"outcome_severity": ep.OutcomeSever,
					"started_at":       ep.StartedAt,
					"ended_at":         ep.EndedAt,
					"duration_ms":      ep.DurationMs,
					"actors":           actorNames,
					"actor_details":    actorDetails,
					"actions":          actionVerbs,
				})
			}
			events <- agent.NewDataEvent(a.Name(), "episode_results", map[string]any{
				"results": epResults,
				"total":   len(epResults),
				"query":   query,
			})
			// 文本层提示: 让 LLM 知道有**叙事级**证据可用.
			events <- agent.NewTextDelta(a.Name(),
				fmt.Sprintf("已找到 %d 条事件记录（含经过过程与结果判定）。", len(epResults)))
		}

		// Progress: done
		events <- agent.NewProgressEvent(a.Name(), 100, "搜索完成")

		// Agent end
		events <- agent.NewAgentEnd(a.Name())
	}) // RunInGoroutine 的 fn 结束; close(events) 由 BaseAgent 在 defer 中统一处理

	return events, nil
}

// firstCameraID 取摄像头列表的第一个 ID.
//
// ★ 已废弃 (2026-10-30, bug #episode-query-single-camera-only):
//
//	原注释说明了为什么只取第一个:
//
//		"Worker 的端点只接受单个 camera_id. 若 Hub 传数组, Worker 会静默忽略
//		 ⇒ 返回全局结果, 看起来'限定生效'实则没生效.
//		 取第一个摄像头 ⇒ 至少范围是正确的子集, 不会越权. 子集优于全集."
//
//	★ 这个"子集优于全集"的取舍是对的, 但**不够好**:
//
//	Worker 现在已支持 camera_ids (逗号分隔, 交集语义),
//	⇒ 可以传完整集合, 既不越权也不漏.
//
//	★ 为什么仍然保留这个函数:
//
//		它仍是 detections 检索的**降级路径**的一部分,
//		且删除会破坏可能存在的调用方/测试.
//		保留但标注废弃, 并在注释里写清新的正解.
//
// ★ 新代码请直接用 req.CameraIDs (整个集合).
func firstCameraID(ids []string) string {
	if len(ids) == 0 {
		return ""
	}
	return ids[0]
}

// buildSummary creates a text summary of search results.
//
// ★ P0 FIX (2026-11-10, bug #zero-results-misattributed-to-no-data):
//
//	原实现对 0 结果只有一句话: "未找到与 '%s' 相关的视频片段。"
//	这让**两种完全不同的失败**在用户看来一模一样:
//	  (a) 时间窗内真的没有数据;
//	  (b) 时间窗内**有**数据, 但被文本过滤 (LIKE) 过滤掉了.
//
//	实测 (2026-11-10, 生产 10.5.90.127):
//	  query="最近1小时发生了什么" 走 general_search (ForceNoText=false)
//	  ⇒ Worker 用 LIKE '%最近1小时发生了什么%' 过滤 VLM 描述 ⇒ 0 命中.
//	  而同一时间窗的同一批摄像头实际有 50 条事件.
//
//	用户看到"未找到"时, 合理推断是"我选的时间段没数据", 于是去调时间范围 ——
//	但真因是查询方式错了. 这是**误导性**的失败反馈.
//
//	修复: 0 结果时区分两种情形, 给出**可行动**的下一步.
func (a *SearchAgent) buildSummary(resp *search.FederatedSearchResponse, query string) string {
	if resp == nil || resp.Results == nil {
		return ""
	}

	total := len(resp.Results)
	if total == 0 {
		return a.buildZeroResultMessage(resp, query)
	}

	// Count by camera
	cameraCount := make(map[string]int)
	// Count by class
	classCount := make(map[string]int)
	earliest := int64(0)
	latest := int64(0)

	for _, r := range resp.Results {
		cameraCount[r.CameraID]++
		class := r.ClassZhName
		if class == "" {
			class = r.ClassName
		}
		if class == "" {
			class = "其他"
		}
		classCount[class]++

		ts := r.Timestamp
		if earliest == 0 || ts < earliest {
			earliest = ts
		}
		if ts > latest {
			latest = ts
		}
	}

	// Build summary text
	summary := fmt.Sprintf("找到 %d 条相关记录", total)

	if len(cameraCount) > 0 {
		summary += fmt.Sprintf(", 涉及 %d 个摄像头", len(cameraCount))
	}

	// Add time range
	if earliest > 0 {
		startStr := agentcommon.FormatTimestamp(earliest)
		endStr := agentcommon.FormatTimestamp(latest)
		summary += fmt.Sprintf(", 时间范围: %s - %s", startStr, endStr)
	}

	return summary
}

// buildZeroResultMessage 生成 0 结果时的**可行动**提示.
//
//	判据: 本次检索是否启用了文本过滤 (ForceNoText=false).
//
//	为什么用 intent 而不是直接看结果数:
//	  结果为 0 时, 无法从结果本身区分"没数据"与"过滤过头".
//	  但**路由决策**知道: 若 Route().ForceNoText=false, 说明 Worker 拿 query
//	  做了文本过滤 ⇒ 0 结果更可能是"过滤过头"而非"真没数据".
//
//	⚠️ 为什么不能只看 intent 名字:
//	  intent → ForceNoText 的映射是 router.go 的 Route() 决定的, 是**单一真相源**.
//	  这里复用 search.Route() 而不是自己维护一张表, 避免两处漂移.
func (a *SearchAgent) buildZeroResultMessage(resp *search.FederatedSearchResponse, query string) string {
	// 默认文案: 真没数据.
	msg := fmt.Sprintf("未找到与 '%s' 相关的视频片段。", query)

	// resp.ParsedIntent 为 nil ⇒ 无法判定 ⇒ 保持默认文案.
	if resp.ParsedIntent == nil {
		return msg
	}

	// 复用路由决策判断是否启用了文本过滤.
	decision := search.Route(resp.ParsedIntent)
	if decision == nil || !decision.ForceNoText {
		// 启用了文本过滤 ⇒ 0 结果很可能是"过滤过头".
		//
		// 追加诊断信息: 让用户知道 (1) 实际检索了什么 (2) 怎么改.
		msg += fmt.Sprintf(
			"\n\n提示: 本次检索在所选时间范围内**按关键词过滤**了画面描述文本, "+
				"可能因为描述里没有出现该关键词而被全部过滤掉。"+
				"若是想了解该时间段内的整体情况, 请改问「最近1小时发生了什么」这类开放问题。")
	}

	// 附上实际检索范围, 让用户知道系统搜了什么 (而不是猜).
	scope := a.describeSearchScope(resp)
	if scope != "" {
		msg += "\n\n" + scope
	}

	return msg
}

// describeSearchScope 描述本次实际检索的范围 (时间窗 + 覆盖摄像头数).
//
//	目的: 消除"用户不知道系统到底搜了什么范围"这一根本性的信任问题.
//	★ 与"是否要提示用户选摄像头"的关系:
//	  空 camera_ids 本就是 broadcast 全量搜索 (engine.go 明确注释),
//	  所以这里**告知**范围, 而**不阻塞**用户 —— 让用户自己决定要不要收窄.
func (a *SearchAgent) describeSearchScope(resp *search.FederatedSearchResponse) string {
	if resp == nil {
		return ""
	}
	var parts []string

	// 覆盖的 worker 节点数.
	if resp.NodesQueried > 0 {
		parts = append(parts, fmt.Sprintf("已检索 %d 个节点的全部摄像头", resp.NodesQueried))
	} else {
		parts = append(parts, "已检索全部摄像头")
	}

	// 意图 (让用户知道系统是怎么理解这个问题的).
	if resp.ParsedIntent != nil && resp.ParsedIntent.Intent != "" {
		parts = append(parts, fmt.Sprintf("检索方式: %s", intentLabel(resp.ParsedIntent.Intent)))
	}

	return "检索范围: " + strings.Join(parts, ", ")
}

// intentLabel 把检索意图翻译成用户能懂的说法 (避免暴露内部英文标识).
//
//	内部 intent 名字是给开发者看的; 直接展示 "occurrence_query" 对用户无意义.
func intentLabel(intent string) string {
	switch intent {
	case "occurrence_query":
		return "事件列举 (按时间列出发生过的事)"
	case "summary_search":
		return "时间窗摘要 (列出该时段全部事件)"
	case "anomaly_check":
		return "异常检查"
	case "alert_search":
		return "告警检索"
	case "vehicle_search":
		return "车辆检索"
	case "color_search":
		return "颜色检索"
	case "behavior_analysis":
		return "行为分析"
	case "location_search":
		return "位置过滤"
	case "aggregate_query":
		return "聚合统计"
	case "negation_query":
		return "反向查找 (查无记录)"
	case "cross_camera_query":
		return "跨摄像头追踪"
	case "complex_entity_query":
		return "多条件组合检索"
	case "general_search":
		return "通用检索 (关键词 + 语义)"
	default:
		return "通用检索"
	}
}
