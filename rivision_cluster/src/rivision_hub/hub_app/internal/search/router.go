/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    router.go
 * @Brief     :    搜索意图路由决策: 根据 ParsedIntent 决定走哪条搜索路径
 * @History   :
 *    2026-09-02 新建 (P0 修复: 解决 bug #search-no-results)
 *------------------------------------------------------------------------------
 */

package search

import (
	"fmt"
	"log/slog"
)

// SearchRoute 搜索路径枚举
//
// 不同 Intent 对应不同的最优搜索策略:
//   - 时间窗查询 (summary/anomaly/location) → 纯 SQLite 即可, CLIP 不擅长时间/抽象
//   - 视觉对象查询 (vehicle/color/behavior) → CLIP 文本 + SQLite 双路
//   - 告警查询 → SQLite 为主 (已有告警表), CLIP 辅助
//   - 通用查询 → 双路并行 + LLM 转 CLIP
type SearchRoute string

const (
	// RouteSQLiteOnly 仅走 SQLite 时间过滤 (不用 CLIP)
	// 适用: summary_search / anomaly_check / location_search
	RouteSQLiteOnly SearchRoute = "sqlite_only"

	// RouteHybridCLIPTextFirst CLIP 文本为主 + SQLite 预过滤
	// 适用: vehicle_search / color_search
	RouteHybridCLIPTextFirst SearchRoute = "hybrid_clip_text_first"

	// RouteHybridSQLiteFirst SQLite 时间过滤为主 + CLIP 辅助
	// 适用: alert_search / behavior_analysis
	RouteHybridSQLiteFirst SearchRoute = "hybrid_sqlite_first"

	// RouteHybridBoth 双路并行 + RRF 融合
	// 适用: general_search
	RouteHybridBoth SearchRoute = "hybrid_both"

	// RouteNegation 否定查询 (查空)
	// 适用: negation_query ("没有/未检测到/不在")
	// 走 SQLite NOT EXISTS 策略，返回无记录的摄像头/时段
	RouteNegation SearchRoute = "negation"

	// RouteAggregate 聚合统计查询
	// 适用: aggregate_query ("每小时/每天/每周" + "数量/流量/统计")
	// 走 SQLite GROUP BY，返回聚合结果（不是原始记录）
	RouteAggregate SearchRoute = "aggregate"

	// RouteMeta Meta 查询（系统建议/分析类）
	// 适用: meta_query ("优化建议" / "如何改进" / "有什么规律")
	// 不走检索流程，直接调用 LLM Agent 分析历史数据后给出建议
	RouteMeta SearchRoute = "meta"

	// RouteCrossCamera 跨摄像头追踪查询
	// 适用: cross_camera_query ("从...到..." / "经过哪些摄像头" / "轨迹追踪")
	// 策略: 1) 提取车辆/人外观特征  2) 多摄像头关联搜索  3) 时序排列
	RouteCrossCamera SearchRoute = "cross_camera"
)

// RouteDecision 路由决策结果
type RouteDecision struct {
	Route         SearchRoute // 路由路径
	PrimaryEngine string      // 主搜索引擎: "sqlite" | "qdrant"
	SecondaryEng  string      // 辅搜索引擎: "" | "sqlite" | "qdrant"
	UseLLMForClip bool        // 是否需要 LLM 生成 CLIP 友好描述
	Rationale     string      // 决策理由 (日志/debug)
	ForceNoText   bool        // 是否强制清除 CleanedQuery (禁止 Worker 文本模糊)
}

// Route 根据 ParsedIntent 决定搜索路径
//
// 决策原则:
//  1. 时间窗查询 → SQL only (CLIP 对时间/抽象词无能为力)
//  2. 视觉对象查询 → CLIP 优先 + SQL 预过滤
//  3. 告警/行为查询 → SQL 优先 + CLIP 精排
//  4. 通用查询 → 双路并行
func Route(intent *ParsedIntent) *RouteDecision {
	if intent == nil {
		return defaultRoute()
	}

	switch intent.Intent {
	case "summary_search":
		// ★ P0 FIX (2026-10-08, bug #video-summary-empty):
		// 现象: 视频摘要"今天有什么事情发生" → total=0
		// 根因: buildCleanedQuery 移除时间词后剩 "有什么事情发生？" (非空),
		//       之前 ForceNoText=false → Worker 拿这个 cleaned_query 做
		//       `description LIKE '%有什么事情发生%'` → detections.description
		//       字段多为空 → 0 命中 → 总结果空.
		// 验证对比 (anomaly_check vs summary_search):
		//   anomaly_check  ForceNoText=true  → cleaned_query=""  → 20 person
		//   summary_search ForceNoText=false → cleaned_query="有什么事情发生？" → 0
		// 修复: summary_search 同样 ForceNoText=true (禁止文本过滤), 让 SQL
		//       只按时间窗查 — 视频摘要本质就是"时间窗内全部 detection 摘要".
		//       UseLLMForClip=true 保留 → LLM 仍生成自然语言摘要, 但 RAG 路径
		//       由 Hub generateAnswer 负责, 不依赖 Qdrant CLIP 召回 (后者有
		//       embedding timeout 风险).
		// 同时 SecondaryEng 设为 sqlite-only 同源: 不再走 Qdrant 双路 RRF,
		//       因为 SQLite-only 已能拿到时间窗全部 detection, RRF 反而引入
		//       CLIP 失败拖累.
		return &RouteDecision{
			Route:         RouteSQLiteOnly,
			PrimaryEngine: "sqlite",
			UseLLMForClip: true,
			ForceNoText:   true,
			Rationale:     "summary: 时间窗全量 detection, 禁文本过滤 (description 多空), LLM 生成摘要",
		}

	case "anomaly_check":
		// "今天有什么异常" - 时间窗 + 异常检查
		// 同样不应走 CLIP, 用 SQL 时间过滤 + description LIKE
		return &RouteDecision{
			Route:         RouteSQLiteOnly,
			PrimaryEngine: "sqlite",
			UseLLMForClip: false,
			ForceNoText:   true,
			Rationale:     "anomaly: 时间窗+异常检查, 走 SQL 时间过滤 + description 模糊",
		}

	case "location_search":
		// "东门停车场" - 位置过滤
		// 已经有明确的 camera_ids, 无需 CLIP
		return &RouteDecision{
			Route:         RouteSQLiteOnly,
			PrimaryEngine: "sqlite",
			UseLLMForClip: false,
			ForceNoText:   true,
			Rationale:     "location: 摄像头已明确, 走 SQL camera_id 过滤",
		}

	case "vehicle_search":
		// "黑色宝马" - 具体视觉对象
		// CLIP 文本 + SQL 类名过滤 (黑色→颜色, 宝马→车辆类型→COCO car)
		return &RouteDecision{
			Route:         RouteHybridCLIPTextFirst,
			PrimaryEngine: "qdrant",
			SecondaryEng:  "sqlite",
			UseLLMForClip: true,
			ForceNoText:   false,
			Rationale:     "vehicle: 具体视觉对象, CLIP 文本描述 + SQL 类名过滤",
		}

	case "color_search":
		// "红色衣服的人" - 颜色 + 物体
		// CLIP 擅长颜色, 走 CLIP 文本 + SQL person 过滤
		return &RouteDecision{
			Route:         RouteHybridCLIPTextFirst,
			PrimaryEngine: "qdrant",
			SecondaryEng:  "sqlite",
			UseLLMForClip: true,
			ForceNoText:   false,
			Rationale:     "color: 颜色+物体, CLIP 擅长颜色语义 + SQL 类名过滤",
		}

	case "alert_search":
		// "今天所有告警" - 告警查询
		//
		// ★ FIX (2026-10-26): 原注释声称走 "rule_name LIKE '告警%'", 但:
		//   1. 该 LIKE **从未在任何代码中实现** (全仓库仅此一行注释);
		//   2. 即便实现也永远返回 0 条 —— alerts.title 的实际内容是中文类别列表
		//      ("人" / "汽车 / 卡车"), 永远不会包含"告警"二字.
		//   现改为直接走 Worker 的 alerts 召回路径 (与 occurrence_query 一致).
		return &RouteDecision{
			Route:         RouteSQLiteOnly,
			PrimaryEngine: "sqlite",
			SecondaryEng:  "",
			UseLLMForClip: false,
			ForceNoText:   true, // 告警查询不做文本过滤: 用户要的是"全部告警"
			Rationale:     "alert: 直查 alerts 表 (VLM描述+截图), 不碰 detections",
		}

	case "occurrence_query":
		// ★ 新增 (2026-10-26): 事件查询 —— "发生了什么" / "有什么异常" / "有哪些告警"
		//
		// 为什么需要独立 intent:
		//   这类问题过去落到 general_search → RouteHybridBoth → 同时查 detections 与 Qdrant.
		//   但 detections 是 YOLO 帧: thumbnail_url/description 恒空, 同帧多类拆成多行,
		//   完全无法回答"发生了什么". 答案只能来自 VLM 富化的 alerts 表
		//   (生产实测 20 万条告警中 99.9% 带截图, 54.7% 带自然语言描述).
		//
		// 路由决策:
		//   - 只走 SQLite (alerts), 不走 Qdrant: 向量检索对"列举事件"无增益,
		//     且 detections/向量库都没有 VLM 语义描述.
		//   - ForceNoText: 事件查询不应把告警按关键词筛掉 (用户没指定关键词).
		//   - 禁止回退 detections: 回退等于用无语义的检测框冒充事件.
		return &RouteDecision{
			Route:         RouteSQLiteOnly,
			PrimaryEngine: "sqlite",
			SecondaryEng:  "",
			UseLLMForClip: false,
			ForceNoText:   true,
			Rationale:     "occurrence: 列举事件, 直查 alerts(VLM描述+截图), 禁止回退 detections",
		}

	case "behavior_analysis":
		// "打架/摔倒/翻越" - 行为分析
		// SQL class_name (person) + CLIP 视觉验证
		return &RouteDecision{
			Route:         RouteHybridSQLiteFirst,
			PrimaryEngine: "sqlite",
			SecondaryEng:  "qdrant",
			UseLLMForClip: true, // "打架" → "肢体冲突"
			ForceNoText:   false,
			Rationale:     "behavior: 行为分析, SQL class_name 过滤 + LLM 转 CLIP 描述",
		}

	case "general_search":
		// 默认通用查询, 双路并行
		return &RouteDecision{
			Route:         RouteHybridBoth,
			PrimaryEngine: "sqlite",
			SecondaryEng:  "qdrant",
			UseLLMForClip: true,
			ForceNoText:   false,
			Rationale:     "general: 通用查询, SQLite + Qdrant 双路并行 + RRF 融合",
		}

	case "negation_query":
		// ★ P0 FIX (2026-09-02): 否定查询 — 查空摄像头/时段
		// "今天哪个摄像头没有检测到人" / "没有车经过的时段"
		// 走 SQLite NOT EXISTS，返回摄像头/时段列表（无记录）
		// 不走 CLIP（向量检索只能找"有"，无法表达"无"）
		return &RouteDecision{
			Route:         RouteNegation,
			PrimaryEngine: "sqlite",
			SecondaryEng:  "",
			UseLLMForClip: false,
			ForceNoText:   true, // 禁止 Worker 做文本过滤（这是查空）
			Rationale:     "negation: 否定查询(查空), 走 SQLite NOT EXISTS",
		}

	case "aggregate_query":
		// ★ P0 FIX (2026-09-02): 聚合统计查询
		// "过去一周每小时人流量" / "哪个区域告警最多" / "每天检测数量"
		// 走 SQLite GROUP BY，返回聚合结果（不是原始记录）
		// 不走 CLIP（聚合统计不是向量检索场景）
		return &RouteDecision{
			Route:         RouteAggregate,
			PrimaryEngine: "sqlite",
			SecondaryEng:  "",
			UseLLMForClip: false,
			ForceNoText:   true, // 禁止 Worker 做文本过滤
			Rationale:     "aggregate: 聚合统计查询, 走 SQLite GROUP BY",
		}

	case "meta_query":
		// ★ P0 FIX (2026-09-02): Meta 查询
		// "有什么优化建议" / "最近有什么问题" / "如何改进"
		// 不走标准检索流程，由 Engine.Search() 特殊处理，调用 LLM Agent
		return &RouteDecision{
			Route:         RouteMeta,
			PrimaryEngine: "llm",
			SecondaryEng:  "",
			UseLLMForClip: false,
			ForceNoText:   true,
			Rationale:     "meta: 系统建议/分析类查询, 走 LLM Agent",
		}

	case "cross_camera_query":
		// ★ P0 FIX (2026-09-02): 跨摄像头追踪查询
		// "这辆车从东门到南门" / "这个人在哪些画面中出现过" / "轨迹追踪"
		// 策略: 先提取目标外观特征 → 多摄像头关联搜索 → 时序排列
		// 使用 CLIP 文本 + 多摄像头检索，配合时序排序
		return &RouteDecision{
			Route:         RouteHybridBoth,
			PrimaryEngine: "qdrant",
			SecondaryEng:  "sqlite",
			UseLLMForClip: true, // CLIP 提取外观特征向量
			ForceNoText:   false,
			Rationale:     "cross_camera: 跨摄像头追踪, CLIP 特征 + 多摄像头检索 + 时序排序",
		}

	default:
		return defaultRoute()
	}
}

func defaultRoute() *RouteDecision {
	return &RouteDecision{
		Route:         RouteHybridBoth,
		PrimaryEngine: "sqlite",
		SecondaryEng:  "qdrant",
		UseLLMForClip: true,
		ForceNoText:   false,
		Rationale:     "unknown intent, fallback to hybrid both",
	}
}

// String 用于日志
func (r *RouteDecision) String() string {
	return fmt.Sprintf("Route=%s Primary=%s Secondary=%s UseLLM=%v ForceNoText=%v Reason=%s",
		r.Route, r.PrimaryEngine, r.SecondaryEng, r.UseLLMForClip, r.ForceNoText, r.Rationale)
}

// LogRouteDecision 记录路由决策日志
func LogRouteDecision(intent *ParsedIntent, decision *RouteDecision) {
	slog.Info("search route decision",
		"intent", intent.Intent,
		"route", string(decision.Route),
		"primary", decision.PrimaryEngine,
		"secondary", decision.SecondaryEng,
		"use_llm_for_clip", decision.UseLLMForClip,
		"force_no_text", decision.ForceNoText,
		"rationale", decision.Rationale,
	)
}
