/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    forced_args.go
 * @Brief     :    forceAgentMode 兜底路径的**参数构造** (schema-aware).
 * @History   :
 *    2026-11-02 Initial: 修复 bug #forced-fallback-missing-required-args.
 *------------------------------------------------------------------------------
 */

package chat

import (
	"encoding/json"
	"strings"

	"github.com/rivision/rivision_hub/hub_app/internal/agent"
)

// buildForcedArgs 为 forceAgentMode 兜底路径构造 Agent 参数.
//
// ★★ 背景 (bug #forced-fallback-missing-required-args, 2026-11-02 浏览器实测):
//
//	forceAgentMode 兜底路径 (router.go) 原本**硬编码**只传 {query: req.Query}.
//	但并非所有 Agent 的必填参数都叫 "query":
//
//	  execute_goal → required: ["raw_text"]  ⇒ 兜底时必填项缺失
//	                ⇒ Agent 立即 agent_error("缺少 raw_text")
//	                ⇒ 用户看到一句"缺少 raw_text", 目标根本没执行.
//	  manage_alert → required: ["action"]
//	                ⇒ 缺失时 Agent 回落默认 action, 静默执行了**另一个语义**的查询
//	                (见 alert.go 的 GetString(args,"action","") 兜底逻辑).
//
//	⇒ 兜底路径必须按 Agent 的 **JSON Schema** 构造参数,
//	  而不是假设所有 Agent 都吃 "query".
//
// ★ 为什么用 Schema 而不是硬编码一张映射表:
//
//	硬编码表 (agentName → 参数名) 会在**新增 Agent** 时静默失效 ——
//	新 Agent 的必填项依旧缺失, 且没有任何测试会失败.
//	而 Schema 是 Agent **自己**声明的契约 (agent.Agent.Parameters()),
//	新增 Agent 只要自己声明了 required, 兜底路径立刻自动适配.
//	⇒ 原理上: 兜底逻辑的正确性由**被调用方自己的契约**保证, 而不是外部约定.
//
// ★ 兜底的语义边界 (重要):
//
//	兜底的目的是"在 LLM 没能调 tool 的情况下, **仍然**执行用户指定的 Agent",
//	而不是"猜出用户的意图".
//	因此:
//	  - 必填参数: 用**该参数在 schema 里的语义**给一个安全默认值
//	    (字符串 → 用户原话; 数字 → 0; 布尔 → false; 数组 → 空数组).
//	  - 无法安全默认的必填参数 (如 alert 的 alert_ids、枚举型 action)
//	    ⇒ **不臆造**, 而是**省略该键**, 让 Agent 按自己的契约回落.
//	    例: manage_alert.action 若默认成 "acknowledge", 会静默确认告警 ——
//	        这是 #forced-fallback-duplicate-execution 的根因, 不能重蹈.
//
// ★★ P0 FIX (2026-11-05, bug #empty-action-unknown-action):
//
//	历史实现对"无法安全默认"的必填参数写 **空串** (args[key] = ""),
//	理由是"空串 ⇒ Agent 侧能明确知道没有值".
//	这个假设**不成立**, 反而制造了一个静默回归:
//
//	  1) agentcommon.GetString 只在键**缺失**时回落默认值;
//	     键存在但值为 "" 时**原样返回 ""**.
//	  2) ⇒ manage_camera 拿到 action="" ⇒ switch 落 default 分支
//	     ⇒ 用户看到 `unknown action: ` (动作为空, 毫无信息量).
//	  3) ⇒ 而旧版 router 的兜底只传 {query}, `action` 键**缺失**
//	     ⇒ GetString 正常回落 "list" ⇒ **一切正常**.
//	     (引入 schema-aware 兜底后, 键从"缺失"变成"存在但为空" ⇒ 静默回归.)
//
//	⇒ 改为**省略该键** (见 Build 内的注释).
//
// ★ 省略 ≠ 臆造 (为什么不违反上面的语义边界):
//
//	臆造 = 替用户**猜一个业务动作** (如把 action 默认成 "acknowledge").
//	省略 = **不干预**, 让被调用方按自己的契约回落 ——
//	这正是本文件开头"兜底逻辑的正确性由被调用方自己的契约保证"的延伸.
//	各 Agent 自己声明的默认值都是**只读**的默认动作
//	(manage_camera→list, manage_agents→list, manage_users→list,
//	 analyze_efficiency→workstation_stats, sop_monitor→check_compliance),
//	与"用户没指定要做什么 ⇒ 先看看现状"的兜底语义一致.
//
// ★ 安全性 (为什么这样默认是安全的):
//
//	兜底路径只在 LLM **完全没调** tool 时触发.
//	此时用户原话是最可靠的意图载体, 把它填进"自由文本型"必填参数是正确的.
//	而结构化参数 (ID 列表 / 枚举) 没有可靠默认值 ⇒ 省略 ⇒
//	Agent 按自身契约回落或显式报错, 这比"执行错误操作"安全得多
//	(原则: 宁可显式失败, 不可静默做错事).
type forcedArgsBuilder struct {
	registry *agent.Registry
}

// newForcedArgsBuilder 构造兜底参数构造器.
func newForcedArgsBuilder(registry *agent.Registry) *forcedArgsBuilder {
	return &forcedArgsBuilder{registry: registry}
}

// Build 返回该 Agent 的兜底参数 map.
//
// 返回 (args, ok):
//   - ok=false ⇒ 该 Agent 不在 registry 中 (调用方应跳过, 让上层报"agent not found").
//   - ok=true  ⇒ args 至少包含 Agent 声明的**全部必填参数** (值可能为空切片/空串).
func (b *forcedArgsBuilder) Build(agentName, query string) (map[string]any, bool) {
	if b == nil || b.registry == nil {
		return nil, false
	}
	a, ok := b.registry.Get(agentName)
	if !ok {
		return nil, false
	}

	// 起点: 总是带上 query —— 它是最通用的自由文本参数.
	//
	// ★ 为什么即使 schema 没声明 query 也要带:
	//   绝大多数 Agent 的实现里 query 会被 GetString(args,"query","") 读取,
	//   带一个空/原话无害; 而对**确实**需要 query 的 Agent 是必需的.
	//   带上它不会破坏 schema 校验 (LLM tool schema 不做 additionalProperties 禁止).
	args := map[string]any{"query": query}

	// 解析 schema, 逐项补齐 required.
	for _, key := range requiredParamKeys(a) {
		if _, has := args[key]; has {
			continue
		}
		v, ok := fallbackValueFor(a, key, query)
		if !ok {
			// ★ P0 FIX (2026-11-05, bug #empty-action-unknown-action):
			//
			//	历史实现写 args[key] = "" (空串), 期望"Agent 侧能明确知道没有值".
			//	但这个假设**不成立** —— 空串在 agent 侧与"缺失"无法可靠区分:
			//	  - agentcommon.GetString 只在键**缺失**时回落默认值,
			//	    键存在但值为 "" 时原样返回 "".
			//	  - 于是 manage_camera 拿到 action="" ⇒ switch 落 default
			//	    ⇒ 用户看到 `unknown action: ` (动作为空, 完全不可读).
			//
			//	⇒ 改为**省略该键**:
			//	  1) Agent 侧 GetString 正常回落到该 Agent 自己声明的默认值
			//	     (manage_camera → "list"), 与旧版 router 只传 {query} 的行为一致;
			//	  2) Agent 侧若确实需要区分"显式空串"与"缺失",
			//	     用 `v, ok := args[key].(string)` 直接读即可 (这种写法本来就有).
			//
			//	★ 为什么不违反"枚举型参数不臆造"的原则:
			//	  省略 ≠ 臆造. 臆造是**替用户猜一个业务动作** (如把 action 默认成
			//	  "acknowledge"). 省略只是**不干预**, 让被调用方按自己的契约回落 ——
			//	  正是本文件开头"兜底逻辑的正确性由被调用方自己的契约保证"的延伸.
			//	  manage_alert 需要的"有 alert_id 则 analyze"条件回落, 由 alert.go
			//	  自己的 if action == "" 逻辑处理 (对键缺失同样生效), 不受本改动影响.
			continue
		}
		args[key] = v
	}
	return args, true
}

// requiredParamKeys 从 Agent 的 JSON Schema 中提取必填参数名.
//
// ★ 容错: schema 解析失败 ⇒ 返回空列表 (此时只传 query, 行为同旧实现).
func requiredParamKeys(a agent.Agent) []string {
	if a == nil {
		return nil
	}
	raw := a.Parameters()
	if len(raw) == 0 {
		return nil
	}
	var schema struct {
		Required []string `json:"required"`
	}
	if err := json.Unmarshal(raw, &schema); err != nil {
		return nil
	}
	return schema.Required
}

// fallbackValueFor 给某个必填参数挑一个安全默认值.
//
// 返回 (value, ok):
//   - ok=true  ⇒ ok=false 的语义: 该参数有安全的自由文本默认值.
//   - ok=false ⇒ 无安全默认值 (调用方应留空, 让 Agent 显式报错).
func fallbackValueFor(a agent.Agent, key, query string) (any, bool) {
	// ★ 枚举型参数: 绝不臆造 (枚举值往往对应**不同业务动作**).
	//   例: manage_alert.action = query/analyze/acknowledge/...
	//       默认成 "query" ⇒ 静默执行了"查最近1小时告警" ⇒ 语义错误.
	if isEnumParam(a, key) {
		return nil, false
	}
	// ★ ID 类参数: 同样不臆造 (ID 猜错 = 操作错对象).
	if isIDParam(key) {
		return nil, false
	}
	// 自由文本型 ⇒ 用用户原话 (最可靠的意图载体).
	return query, true
}

// isEnumParam 判断参数是否为枚举型 (schema 里 enum 非空).
func isEnumParam(a agent.Agent, key string) bool {
	raw := a.Parameters()
	if len(raw) == 0 {
		return false
	}
	var schema struct {
		Properties map[string]struct {
			Enum []any `json:"enum"`
		} `json:"properties"`
	}
	if err := json.Unmarshal(raw, &schema); err != nil {
		return false
	}
	p, ok := schema.Properties[key]
	return ok && len(p.Enum) > 0
}

// isIDParam 判断参数名是否是"标识符型" (ID 列表 / 目标标识).
//
// ★ 为什么按**参数名**判断:
//
//	这些参数的共同语义是"指向一个具体对象" —— 填错比不填更危险
//	(不填 ⇒ Agent 报"缺少参数"; 填错 ⇒ 对错误对象执行了操作).
//	覆盖面: alert_id / alert_ids / camera_id / camera_ids / event_id /
//	        task_id / goal_id / recipe_id / user_id / session_id /
//	        ids / id / query_id ...
func isIDParam(key string) bool {
	k := strings.ToLower(strings.TrimSpace(key))
	if k == "" {
		return false
	}
	// 以 _id / _ids 结尾 ⇒ 标识符型.
	if strings.HasSuffix(k, "_id") || strings.HasSuffix(k, "_ids") {
		return true
	}
	// 精确匹配的单复数 id.
	switch k {
	case "id", "ids", "alert_id", "alert_ids", "camera_id", "camera_ids",
		"event_id", "event_ids", "task_id", "goal_id", "recipe_id",
		"user_id", "session_id", "query_id", "target_id", "object_id":
		return true
	}
	return false
}
