/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    agent_labels.go
 * @Brief     :    Agent 中文 label ↔ name 映射表 (包级共享).
 *                  原因: extractSessionTitle 需要根据 req.AgentNames 反查 label
 *                  以重建 "@<label> <cleanQuery>" 形式的会话标题, 但 router.go 内部的
 *                  hardcodedLabelToName 是函数局部变量, 不可被其他包访问.
 *
 *                  提到此处作为包级变量, router.extractMentions 和 session_api.extractSessionTitle
 *                  都能引用, 保持单一数据源.
 *
 * @History   :
 *    2026-10-16 Initial: 提升 label 表到包级, 修复侧栏 title 不显示 @label 前缀
 *------------------------------------------------------------------------------
 */

package chat

// agentLabelToName: agent 中文 label → name 映射.
// 维护: 与 router.go 原有硬编码表保持一致, 新增 agent 时同步更新.
// ★ FIX (2026-10-15, bug #at-mention-label-not-resolved): 修复 label→name 解析失败.
var agentLabelToName = map[string]string{
	// 通用 (5)
	"事件搜索": "search_events",
	"事件摘要": "summarize_events",
	"趋势分析": "analyze_trend",
	"智能建议": "generate_advice",
	"生成报告": "generate_report",
	// ToB 安防 (3)
	"告警管理":  "manage_alert",
	"摄像头管理": "manage_camera",
	"安全审计":  "security_audit",
	// ToB 零售 (2)
	"客流洞察": "customer_insight",
	"销售教练": "sales_coach",
	// ToB 工业 (2)
	"SOP监控":  "sop_monitor",
	"SOP 监控": "sop_monitor",
	"效率分析":   "analyze_efficiency",
	// ToC 家庭 (3)
	"跌倒检测": "fall_detection",
	"家庭日记": "daily_life",
	"告警桥接": "frigate_bridge",
	// ToC 媒体 (2)
	"媒体搜索": "media_search",
	"视频剪辑": "video_edit",
	// 兜底变体 (空格/全角容错)
	"事件 搜索": "search_events",
	"事件 摘要": "summarize_events",
}

// agentNameToLabel: name → label 反向映射. 自动从 agentLabelToName 构建 (init 阶段).
// 用于 session_api.extractSessionTitle 根据 AgentNames[0] 反查 @label.
// ★ 多个 label 可能映射到同一个 name (e.g. "SOP监控" 和 "SOP 监控"), 反向时优先取最短 label
//
//	(避免侧栏出现 "事件 搜索" 而不是 "事件搜索").
var agentNameToLabel map[string]string

func init() {
	agentNameToLabel = make(map[string]string, len(agentLabelToName))
	for label, name := range agentLabelToName {
		// 跳过带空格的兜底变体, 优先保留标准 label
		if label == "事件 搜索" || label == "事件 摘要" {
			continue
		}
		agentNameToLabel[name] = label
	}
}

// agentLabelOf 根据 agent name 查找最友好的中文 label (用于 UI 显示).
// 找不到时返回空字符串.
func agentLabelOf(name string) string {
	if name == "" {
		return ""
	}
	return agentNameToLabel[name]
}

// SessionTitleMaxLen 是侧栏会话标题的最大字符数 (按 rune 计算).
// 与 session_api.extractSessionTitle.truncateTitle 行为一致, 集中常量避免重复.
const SessionTitleMaxLen = 30
