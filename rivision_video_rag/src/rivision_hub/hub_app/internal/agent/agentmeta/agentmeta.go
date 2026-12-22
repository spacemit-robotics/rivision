/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    agentmeta.go
 * @Brief     :    Agent 注册元数据的**唯一真相源** (中立包).
 *
 * @为什么需要 (2026-10-30) ★
 *
 *	★ 事实:
 *	  Agent 的注册元数据 (industry + system_prompt) 决定:
 *	    - 前端按什么分类展示该 Agent;
 *	    - ChatRouter 动态构造的 system prompt 里, LLM 何时该调用该 Agent.
 *	  ⇒ 它是**行为性配置**, 不是展示性文案.
 *
 *	★ 为什么必须抽成中立包:
 *	  execute_goal Agent 需要在 **api 层**注册 (因为 GoalCompiler
 *	  由 OrchHandlers 构造, 而 OrchHandlers 在 api.NewServer 内部创建),
 *	  其余 Agent 在 **main 层**注册.
 *	  两处都需要同一份元数据表 ⇒ 若各写一份 ⇒ 必然漂移.
 *	  ⇒ 抽到 internal/agent/agentmeta, 两边共用.
 *
 *	★ 本文件由 main.go 的 registerAgentMetadata **原样迁移**而来
 *	  (2026-10-30), 内容未作任何修改, 仅为位置搬迁.
 *	  main.go 的 registerAgentMetadata 已改为调用本包.
 */

package agentmeta

// Entry 是一个 Agent 的注册元数据.
//
// ★ Industry 供前端分类展示;
// ★ SystemPrompt 进入 ChatRouter 动态构造的 system prompt.
type Entry struct {
	Industry     string
	SystemPrompt string
}

// registry 是 (agent_name → 元数据) 的唯一真相源.
var registry = map[string]Entry{
	"search_events": {
		Industry: "通用",
		// ★ 2026-11-02: 时间词提到触发词**最前** (原为末尾括号内).
		//
		//	★ 原因 (实测): 渐进披露预算 24 token, 摘要按 "/" 贪心前缀保留.
		//	  原写法 "找/.../摔倒 + 时间词 (今天/昨天/...)" 的括号部分
		//	  被切碎 ⇒ 时间词全部丢失 ⇒ LLM 首轮看不到
		//	  "带时间词的查询该用它" 这一判据.
		//
		//	★ 为什么时间词要靠前:
		//	  search_events 与其他 agent 的区分主要靠"时间" (通用 vs 时间限定).
		//	  时间词必须进预算 ⇒ 必须排在前面.
		SystemPrompt: "视频事件搜索. Use for: 今天/昨天/过去一小时/刚才/最近/发生了什么/有什么/谁/异常/打架/摔倒/找/搜索/查/看. " +
			"Always returns structured detection list with timestamps.",
	},
	"summarize_events": {
		Industry: "通用",
		// ★ 2026-11-02: 同上, 时间词提到最前 (见 search_events 的说明).
		SystemPrompt: "视频摘要. Use for: 总结/汇总/梳理/概括/今天/昨天/过去一小时/今天早上. " +
			"Returns natural-language summary with timeline + recommendations.",
	},
	"analyze_trend": {
		Industry:     "通用",
		SystemPrompt: "趋势分析. Use for: 趋势/变化/对比/走势/统计/环比/同比. Returns time-series chart + delta analysis.",
	},
	"generate_advice": {
		Industry:     "通用",
		SystemPrompt: "智能建议. Use for: 建议/怎么改进/如何优化/怎么提升/推荐. Returns actionable suggestions based on data.",
	},
	"generate_report": {
		Industry:     "通用",
		SystemPrompt: "报告生成. Use for: 报告/日报/周报/月报/年度报告. Returns downloadable markdown/PDF report.",
	},
	"manage_alert": {
		Industry:     "ToB-Security",
		SystemPrompt: "告警管理. Use for: 告警/报警/未处理/异常事件. Can batch resolve, filter, escalate. Dangerous ops require confirmation.",
	},
	"manage_camera": {
		Industry:     "ToB-Security",
		SystemPrompt: "摄像头管理. Use for: 摄像头/相机/设备/列表/在线状态/离线. Can list, configure, restart devices.",
	},
	"security_audit": {
		Industry:     "ToB-Security",
		SystemPrompt: "安全审计. Use for: 审计/安全检查/安全报告. Returns audit log summary and risk report.",
	},
	"customer_insight": {
		Industry:     "ToB-Retail",
		SystemPrompt: "客流洞察. Use for: 客流/人流量/进店/驻留. Returns customer flow charts and zone heatmaps.",
	},
	"sales_coach": {
		Industry:     "ToB-Retail",
		SystemPrompt: "销售教练. Use for: 销售/话术/卖点/客户分析. Returns coaching tips. apply_coupon/refund require confirmation.",
	},
	"sop_monitor": {
		Industry:     "ToB-Industrial",
		SystemPrompt: "SOP监控. Use for: SOP/合规/操作规范/标准操作. Returns compliance check results.",
	},
	"analyze_efficiency": {
		Industry:     "ToB-Industrial",
		SystemPrompt: "效率分析. Use for: 效率/产能/工时/利用率. Returns efficiency metrics and bottleneck analysis.",
	},
	"fall_detection": {
		Industry:     "ToC-Home",
		SystemPrompt: "跌倒检测. Use for: 跌倒/摔倒/老人. Detects falls from video. call_emergency requires Critical confirmation.",
	},
	"daily_life": {
		Industry:     "ToC-Home",
		SystemPrompt: "家庭日记. Use for: 家里/今天发生了什么/小孩/老人. Returns family activity summary.",
	},
	"frigate_bridge": {
		Industry:     "ToC-Home",
		SystemPrompt: "告警桥接. Use for: 转发告警/推送通知/外部联动/同步到第三方系统/联动门禁/联动照明. Bridges Frigate NVR events to external systems.",
	},
	"media_search": {
		Industry:     "ToC-Media",
		SystemPrompt: "媒体搜索. Use for: 视频片段/精彩瞬间/精华. Returns clip suggestions.",
	},
	"video_edit": {
		Industry:     "ToC-Media",
		SystemPrompt: "视频剪辑. Use for: 剪辑/拼接/合成. Returns timeline edit plan.",
	},
	"manage_agents": {
		Industry:     "System",
		SystemPrompt: "Agent管理 (admin only). Use for: 启用/禁用/卸载/查看 Agent. Dangerous ops require Critical confirmation.",
	},
	"manage_users": {
		Industry:     "System",
		SystemPrompt: "用户管理 (admin only). Use for: 创建/删除/禁用/重置密码/分配角色. Dangerous ops require Critical confirmation.",
	},
	// ★ execute_goal (2026-10-30): 对话 → 编排 的桥接.
	//
	//	★ 2026-11-02 修正 (根因修复, 非措辞美化) ★
	//
	//	★ 原措辞的问题 (实测确认):
	//	  原: "执行流程/目标. Use for: 用户明确要求执行一套既定流程
	//	       (巡查/点检/顾客跟进/流失复盘). NOT for plain 查询/搜索/总结..."
	//
	//	  ChatRouter 默认开启**渐进披露** (router.go:712),
	//	  未披露的 agent 只给**一句话摘要**, 预算
	//	  progressiveSummaryTokenLimit = 24 token.
	//
	//	  摘要派生走 splitCapabilityTriggers:
	//	    1. 以 "Use for:" 切出 capability 与 triggers;
	//	    2. triggers 再按 **"/"** 切分成独立触发词 (truncateTriggerList).
	//
	//	  ⇒ 原措辞把触发词写在**圆括号内**, 切分后第一个"词"变成
	//	     "用户明确要求执行一套既定流程 (巡查" —— 是个残句,
	//	     24 token 预算只够保留它 ⇒ **一个示例词都没留下**.
	//
	//	  实测 (progressive_goal_summary_test.go):
	//	    摘要 = "执行流程/目标. 适用于: 用户明确要求执行一套既定流…"
	//	    ⇒ LLM 首轮完全看不到"巡查/点检/顾客跟进"这些具体信号,
	//	      也看不到排除性判据 (NOT for plain ...) ⇒
	//	      在"查一下昨晚门口异常"这类请求上仍会选 search_events.
	//
	//	★ 修正原则 (遵循本文件既有的约定):
	//	  其余 agent 一律是 "能力. Use for: 触发词1/触发词2/触发词3. 补充说明."
	//	  —— 触发词**顶格斜杠分隔**, 不加括号.
	//	  ⇒ 这样 truncateTriggerList 能逐词保留, 预算内留下最有判别力的那几个.
	//
	//	★ 为什么把示例词放在最前 (顺序即优先级):
	//	  truncateTriggerList 是**贪心前缀**保留 ⇒
	//	  排在前面的词先占预算 ⇒ 必须把判别力最强的放最前.
	//
	//	★ 能力名也要写成"动词先行", 让 LLM 在只看到前几个字时
	//	  也能判断这是"执行动作"而非"查询动作".
	"execute_goal": {
		Industry: "通用",
		SystemPrompt: "执行既定流程. Use for: 巡查/点检/顾客跟进/流失复盘/设备巡检/生成巡查报告. " +
			"NOT for plain 查询/搜索/总结/趋势 —— 那些用各自的查询类能力. " +
			"本能力会真的建任务、跑步骤、可能触发人工确认.",
	},
}

// Tags 返回指定 Agent 的注册 metadata (可直接传给 Registry.Register).
//
// ★ 返回值形如 ["industry:ToB-Security", "system_prompt:..."].
//
//	Registry.Register 解析这些前缀并拆成 metadata.
//
// ★ 未登记的 Agent 返回 nil ⇒ 等价于普通 agent (可见性由角色默认值决定).
func Tags(name string) []string {
	e, ok := registry[name]
	if !ok {
		return nil
	}
	out := make([]string, 0, 2)
	if e.Industry != "" {
		out = append(out, "industry:"+e.Industry)
	}
	if e.SystemPrompt != "" {
		out = append(out, "system_prompt:"+e.SystemPrompt)
	}
	return out
}

// Lookup 返回原始条目 (供测试与诊断).
func Lookup(name string) (Entry, bool) {
	e, ok := registry[name]
	return e, ok
}

// Names 返回所有已登记的 Agent 名 (供测试断言表完整性).
func Names() []string {
	out := make([]string, 0, len(registry))
	for k := range registry {
		out = append(out, k)
	}
	return out
}
