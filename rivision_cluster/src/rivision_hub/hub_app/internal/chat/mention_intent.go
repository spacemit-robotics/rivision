/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    mention_intent.go
 * @Brief     :    @mention → 检索意图 的确定性映射表.
 *
 * @Problem   :    (bug #at-mention-intent-responsibility, 2026-10-23)
 *
 *	用户 @ 了 summarize_events (意图明确), 但检索层仍拿残句 "执行" 重新猜意图,
 *	猜成 general_search → ForceNoText=false → LIKE '%执行%' → 0 结果.
 *
 *	根因不是关键词表不够长, 而是**意图被解析了两次**:
 *	  第一次 (确定性, 用户显式表达) 被丢弃
 *	  第二次 (概率性, 对残句重新猜测) 被采用
 *
 * @Principle :
 *
 *	确定性信号 > 概率性信号.
 *	当用户已通过 @mention 明确指定 agent 时, 该选择就是检索意图的**权威来源**,
 *	不应再交给 0.6B LLM 或关键词表重新解释.
 *
 * @Scope     :
 *
 *	本表只映射"agent 名 → 检索意图", 不改动任何既有路由逻辑.
 *	未命中的 agent 一律返回 false, 走原有解析路径 (fail-open, 零回归风险).
 *------------------------------------------------------------------------------
 */

package chat

import (
	"context"
	"regexp"
	"strings"

	"github.com/rivision/rivision_hub/hub_app/internal/agent/agentcommon"
)

// ForcedIntentContextKey 是承载"@mention 强制检索意图"的 context key.
//
//	⚠️ 这是 agentcommon.ForcedIntentKey 的**别名**, 必须共享同一个类型.
//
//	历史缺陷 (2026-10-23): 本文件原本自定义了 `type forcedIntentCtxKey struct{}`,
//	而 agentcommon 侧自定义了 `type forcedIntentKeyType struct{}`.
//	Go 中不同命名类型永不相等 → context.Value 读取必然失败 →
//	修复静默失效 (不报错、不 panic、只是没效果).
//	TestForcedIntentContextPropagation 专门捕获该问题.
//
//	为什么基座在 agentcommon 而不是本包:
//	  chat → agentcommon 是既有依赖方向; agentcommon → chat 会 import 循环.
//	  故契约放在双方共同依赖的底层包, 本包只做别名以保持调用点可读.
type ForcedIntentContextKey = agentcommon.ForcedIntentCtxKeyType

// ForcedIntentFromContext 从 ctx 读取 @mention 推导出的强制检索意图.
//
//	供 chat 包内部及测试使用; agent 层请用 agentcommon.ApplyForcedIntent.
func ForcedIntentFromContext(ctx context.Context) (string, bool) {
	if ctx == nil {
		return "", false
	}
	v, ok := ctx.Value(agentcommon.ForcedIntentKey).(string)
	if !ok || v == "" {
		return "", false
	}
	return v, true
}

// agentNameToForcedIntent: agent name → 强制检索意图.
//
//	数据源: agents.ts 的 defaultQuery + 各 agent 实际检索行为.
//	维护: 新增检索类 agent 时, 若其检索语义与默认意图不同, 必须在此登记.
//
//	⚠️ 只有"检索语义明确"的 agent 才应登记.
//	   不登记 = 维持现有行为 (由 Parse 猜测), 属于安全默认.
//	   错登记 = 强制了错误意图, 反而制造新 bug —— 宁可漏登, 不可错登.
var agentNameToForcedIntent = map[string]string{
	// ---- 通用 (5) ----
	// summarize_events: 摘要 = 时间窗内**全部**事件, 不做文本过滤.
	//   强制 summary_search → Route() 返回 ForceNoText=true → 只按时间窗查.
	//   这正是 "@事件摘要 执行" 期望的语义.
	"summarize_events": "summary_search",

	// search_events: 通用检索, 意图本就开放.
	//
	// ★ P0 FIX (2026-11-10, bug #search-events-forced-general-search-0-results):
	//
	//	原注释说"登记为 general_search 只是显式化用户的选择, 不改变行为" ——
	//	**这个前提是错的**, 实测证明它改变行为, 且是灾难性的:
	//
	//	  生产对照实验 (2026-11-10, 10.5.90.127):
	//	    同一 query "最近1小时发生了什么" + 同一时间窗 + 同样未选摄像头:
	//	      @事件搜索 (forced=general_search) → 0 条  ❌
	//	      @事件摘要 (forced=summary_search) → 50 条 ✅
	//
	//	根因: general_search 的 Route() 是 ForceNoText=false ⇒ Worker 拿 query
	//	  做 description LIKE '%最近1小时发生了什么%'. 而 description 是 VLM 生成的
	//	  自然语言 ("一名男子站在街道旁的树荫下..."), 绝无可能包含这种指令式短语
	//	  ⇒ 必然 0 命中 ⇒ "未找到与 xxx 相关的视频片段".
	//
	//	⚠️ 与"没选摄像头"**无关**: 空 camera_ids 本就是 broadcast 全量搜索
	//	  (engine.go: "req.CameraIDs 为空 → broadcast"), 数据一直都在.
	//
	//	修复不在本表, 而在 search 层 (ParseWithForcedIntentIndustry):
	//	  general_search 是 classifyIntent 的**兜底值** (含义 = "没找到更具体的意图"),
	//	  不是"禁止更具体的意图". 故强制成 general_search 时, 允许已校准的
	//	  确定性规则把它细化 (search/intent.go: refineGenericForcedIntent).
	//
	//	本表保留该登记的理由:
	//	  - @事件搜索 的语义确实是"通用检索" (不锁死某个具体意图), 与用户预期一致;
	//	  - 强制意图为 general_search 时, 引擎走双路并行 (sqlite + qdrant),
	//	    而具体意图 (vehicle_search 等) 走 CLIP-first 单路 —— 前者召回更全.
	"search_events": "general_search",

	// ⚠️ analyze_trend / generate_advice / generate_report **刻意不登记**.
	//   原因: 这三个 agent 的检索条件高度依赖 query 内容
	//   ("最近24小时" / "今天" / "按小时分组"), 意图跨度大
	//   (可能落到 aggregate_query / summary_search / behavior_analysis).
	//   强制成单一意图会**丢失**分组的灵活性, 属于错登记.
	//   维持 Parse() 猜测是正确选择.

	// ---- ToB 安防 (3) ----
	// manage_alert: 告警管理 → 告警检索. alert_search 走 SQL rule_name 过滤,
	//   与 agent 语义一致, 可安全强制.
	"manage_alert": "alert_search",

	// security_audit: 安全审计 → 本质是 anomaly_check (时间窗 + 异常检查).
	//   Route(anomaly_check) 也是 ForceNoText=true, 与审计语义一致.
	"security_audit": "anomaly_check",

	// ⚠️ manage_camera **刻意不登记**: 它检索的是摄像头元数据而非视频事件,
	//   走的是另一条路径 (CameraDAO), 与 search intent 无关. 强制会误导.

	// ---- ToB 零售 / 工业 (4) ----
	// ⚠️ 全部不登记: customer_insight / sales_coach / sop_monitor / analyze_efficiency
	//   均为**业务语义**而非视觉检索语义, 强制单一视觉意图会破坏其多源聚合逻辑.
	//   维持现状.

	// ---- ToC 家庭 (3) ----
	// fall_detection: 跌倒检测 → 固定查 person 类 + 行为, 语义确定.
	//   登记为 anomaly_check (与 isAnomalyQuery 的既有语义一致).
	"fall_detection": "anomaly_check",
}

// forcedIntentForAgents 从 agent 名列表推导强制检索意图.
//
//	返回 "" 表示无法强制 (未登记 / 为空 / 全部未登记), 调用方应回退正常解析.
//
//	多 agent 场景的处理: 只有当**所有**已登记 agent 的强制意图**一致**时才强制.
//	若用户 @ 了两个语义冲突的 agent (如 summarize_events + search_events),
//	强制任一方都是错的 → 返回 "", 走原路径让 LLM 裁决.
//
//	这是保守但正确的设计: 冲突时退化为现状, 而非引入错误.
func forcedIntentForAgents(agentNames []string) string {
	if len(agentNames) == 0 {
		return ""
	}

	var candidate string
	registered := 0

	for _, name := range agentNames {
		intent, ok := agentNameToForcedIntent[name]
		if !ok {
			// 未登记的 agent 存在 → 不能确定性地强制.
			//   (保守: 宁可不强制, 也不要猜错.)
			return ""
		}
		registered++
		if candidate == "" {
			candidate = intent
		} else if candidate != intent {
			// 语义冲突 → 不强制.
			return ""
		}
	}

	// 全部已登记且意图一致 (registered == len(agentNames) 由上面保证).
	return candidate
}

// resolveMentionIntent 是 extractMentions 之后必须调用的一步:
//
//	(1) 把 "@<agent>" 从 req.Query 中剥离
//	(2) 依据 req.AgentNames 推导 req.ForcedIntent
//
// 必须在 extractMentions 之后调用 (它依赖 AgentNames 已被填充).
//
// ── 为什么必须剥离 mention 文本 ──────────────────────────────────────
//
//	mentionRe 匹配的是 "@token", 若不剥离, "@事件摘要 执行" 会原样进入检索层.
//	实测 (2026-10-23): 剥离前 Parse("@事件摘要 执行") 的 cleaned_query
//	是 "@事件摘要 执行" —— 整串会变成 LIKE 条件, 必然 0 命中.
//
//	注意: 剥离只移除 @ 及其后的 agent token, **不动其余文字**.
//	"@事件摘要 最近有黑色车吗" → "最近有黑色车吗", 颜色/时间语义完整保留.
//
// ── 与既有代码的兼容性 ──────────────────────────────────────────────
//
//	· extractMentions 原本就只读 req.Query 不改它 (router.go:54-100),
//	  所以剥离是**新增行为**, 不改变既有赋值.
//	· 剥离发生在 Session 加载之前, 因此 ensureSessionTitle 生成的标题
//	  仍会自己拼 "@<label> " 前缀 (它用的是 cleanQuery + prefix 逻辑),
//	  侧栏展示不受影响.
//	· LLM 看到的 user 消息也会更干净 —— 不再要求 0.6B 模型自己遵守
//	  "without the @ prefix" 这句软约束 (router.go:1837).
func (r *ChatRouter) resolveMentionIntent(req *ChatRequest) {
	if req == nil {
		return
	}

	// (1) 剥离 mention
	if cleaned, ok := r.stripMentions(req.Query); ok {
		req.Query = cleaned
	}

	// (2) 推导强制意图
	//   forcedIntentForAgents 内部保证: 空/未登记/冲突 时返回 "",
	//   此时 ForcedIntent 保持空 → search 层走原 Parse 路径.
	req.ForcedIntent = forcedIntentForAgents(req.AgentNames)
}

// stripMentions 从 query 中移除所有 "@<agent>" 片段.
//
//	返回值 (cleaned, true): 发生了剥离
//	返回值 (cleaned, false): 没有可剥离的 mention, 原样返回
//
//	实现要点:
//	  - ⚠️ **只剥离能对应到真实 agent 的 token**.
//	    若无条件按 mentionRe 剥离, 正文里的邮箱 (a@b.com) 会被误伤
//	    (实测 "邮箱 a@b.com" → "邮箱 a.com") —— 这类误删会静默损坏用户输入.
//	    判定方式与 extractMentions 一致: name 或 label 能在 registry /
//	    agentLabelToName 中命中, 才认定它是 mention.
//	  - 剥离后做空白压缩与 Trim, 保证 "执行" 而不是 " 执行".
//	  - ⚠️ 不改变"是否为空"的语义: 若剥离后为空, 交由上游的既有逻辑处理
//	    (summarize agent 本身就有 query=="" 的兜底, 见 summarize.go:99).
func (r *ChatRouter) stripMentions(query string) (string, bool) {
	if query == "" || !strings.Contains(query, "@") {
		return query, false
	}

	idx := mentionRe.FindAllStringIndex(query, -1)
	if len(idx) == 0 {
		return query, false
	}

	var b strings.Builder
	last := 0
	stripped := false

	for _, span := range idx {
		token := query[span[0]+1 : span[1]] // 去掉 '@'
		if !r.isRegisteredAgentToken(token) {
			// 不是已知 agent (如邮箱域名 b.com) → 保留原样.
			continue
		}
		b.WriteString(query[last:span[0]])
		last = span[1]
		stripped = true
	}
	if !stripped {
		return query, false
	}
	b.WriteString(query[last:])

	cleaned := regexp.MustCompile(`\s+`).ReplaceAllString(b.String(), " ")
	cleaned = strings.TrimSpace(cleaned)
	return cleaned, true
}

// isRegisteredAgentToken 判断 token 是否是一个已知的 agent (name 或中文 label).
//
//	与 extractMentions 的判定规则保持一致:
//	  1) 直接是 agent name (e.g. "search_events")
//	  2) 是中文 label (e.g. "事件摘要")
func (r *ChatRouter) isRegisteredAgentToken(token string) bool {
	if token == "" {
		return false
	}
	if r.registry != nil {
		if _, ok := r.registry.Get(token); ok {
			return true
		}
	}
	if name, ok := agentLabelToName[token]; ok {
		if r.registry != nil {
			if _, ok := r.registry.Get(name); ok {
				return true
			}
		} else {
			// 无 registry 时仅凭 label 表判定 (测试环境).
			return true
		}
	}
	return false
}
