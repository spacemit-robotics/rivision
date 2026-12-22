/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    intent_router.go
 * @Brief     :    PreRouter - 在 ChatRouter.Run 之前对用户 query 做"意图路由".
 *                  参考 deepseek-harness / OpenAI Function Calling / Anthropic Tool Use 范式:
 *                    1) 规则层: 关键词 + 模板匹配 (O(ms), 100% 命中)
 *                    2) LLM 兜底层: 小模型做 intent classification (O(100ms), 高召回)
 *                  命中后, 把推断的 agent 写回 req.AgentNames, 让 ChatRouter 走 forceAgentMode
 *                  硬路径 (必调 tool, 不会闲聊), 同时把 @label 拼回 query 让 user/UI 无感.
 *
 * @History   :
 *    2026-10-16 Initial: 解决 "今天有什么事情发生" 闲聊失败问题
 *------------------------------------------------------------------------------
 */

package chat

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/rivision/rivision_hub/hub_app/internal/agent/agentmeta"
	"github.com/rivision/rivision_hub/hub_app/pkg/llm"
)

// IntentResult 是 PreRouter 的输出.
type IntentResult struct {
	// AgentNames 是推断的候选 agent 列表 (按优先级排序). 写入 req.AgentNames.
	// 为空表示无明确意图, 让 ChatRouter 走全 tool + system prompt 软路径.
	AgentNames []string `json:"agent_names"`
	// Confidence 0~1. < 0.6 时不写回, 留给 ChatRouter 软路径.
	Confidence float64 `json:"confidence"`
	// Reason 是 trace 日志, 帮助排查.
	Reason string `json:"reason"`
	// Source 标记来源: "rule" | "llm" | "none".
	Source string `json:"source"`
}

// PreRouter 在 ChatRouter.Run 之前意图分类.
type PreRouter struct {
	llm  llm.ExtendedLLMManager
	log  *slog.Logger
	conf *PreRouterConfig
}

// PreRouterConfig 控制 PreRouter 行为.
type PreRouterConfig struct {
	// Enabled 是否启用. 测试时可关闭, 让 ChatRouter 走原路径.
	Enabled bool
	// ConfidenceThreshold 低于此值不写回 req.AgentNames, 让 ChatRouter 软路径兜底.
	ConfidenceThreshold float64
	// LLMTimeout LLM 兜底分类的超时时间 (短超时, 避免拖慢主链路).
	LLMTimeout time.Duration
	// LLMEnabled 是否启用 LLM 兜底 (规则命中时不会调用, 只在规则无命中时调用).
	LLMEnabled bool
}

// DefaultPreRouterConfig 是推荐配置.
func DefaultPreRouterConfig() *PreRouterConfig {
	return &PreRouterConfig{
		Enabled:             true,
		ConfidenceThreshold: 0.6,
		// ★ P0 FIX (2026-10-22, bug #prerouter-timeout-always-fires):
		//   原值 3s 是按"云端大模型 API"估的, 但本项目跑的是**本地**
		//   llama-server (Qwen3-0.6B-Q4_K_M, RISC-V NPU 后端).
		//
		//   实测 (2026-10-22, 10.5.90.187) intent 分类 prompt (251 tokens,
		//   无 tools) 的真实耗时是 **3.4s ~ 4.1s**:
		//       run#1: 4.11s   run#2: 3.42s   run#3: 3.44s
		//   也就是说 3s 的超时**刚好卡在实测耗时之下**, 属于"时好时坏"——
		//   这正是线上日志里时有时无的
		//       "[PreRouter] LLM intent classification failed: context deadline exceeded"
		//   的来源. 只要本地模型稍微慢一点(冷启动/并发/NPU 被抢), 兜底层就失效,
		//   100% 请求退化为 fallthrough 软路径 —— PreRouter 的 LLM 兜底形同虚设.
		//
		//   (注: 3.4s 这个数字本身也不理想 —— 本机 prompt eval 只有 ~170 tok/s,
		//   根因见 hub_ai 的 NPU 核绑定问题: llama-server 的 18 个线程被绑在
		//   core 0-7 (视觉保留核) 而不是 NPU 核 8-15. 那是独立的性能问题.)
		//
		//   修复: 放宽到 60s. 规则层是 O(ms) 的快路径, 只有规则不命中才会走到这里,
		//   多花几秒换回 LLM 兜底能力是划算的; 且该超时远小于 http.Server 的
		//   WriteTimeout (生产配置 request_timeout=240s), 不会把连接切断.
		LLMTimeout: 60 * time.Second,
		LLMEnabled: true,
	}
}

// NewPreRouter 构造 PreRouter. llm 可为 nil (仅规则模式).
func NewPreRouter(llmMgr llm.ExtendedLLMManager, log *slog.Logger, conf *PreRouterConfig) *PreRouter {
	if log == nil {
		log = slog.Default()
	}
	if conf == nil {
		conf = DefaultPreRouterConfig()
	}
	return &PreRouter{llm: llmMgr, log: log, conf: conf}
}

// Route 是主入口. 在 ChatRouter.Run 之前调用, 写回 req.AgentNames.
//
// 行为:
//   - 若 req.AgentNames 已非空 (@mention 路径), 跳过 PreRouter (用户已明确指定).
//   - 否则先规则层: 命中且 confidence>=阈值, 立即返回 (O(ms)).
//   - 否则 LLM 兜底层: 小模型分类, 超时/失败时降级到不修改.
//   - 都不命中: 不修改, 让 ChatRouter 软路径处理.
func (p *PreRouter) Route(ctx context.Context, req *ChatRequest) *IntentResult {
	// ★ P2-2 (2026-10-16, pre_router_metrics): 全局 metrics 收集.
	m := GlobalPreRouterMetrics()
	if p == nil || !p.conf.Enabled || req == nil {
		m.RecordFallthrough()
		return &IntentResult{Source: "none"}
	}
	// 用户已指定 @mention → 跳过 (用户意图是强约束)
	if len(req.AgentNames) > 0 {
		m.RecordUserMention()
		return &IntentResult{
			AgentNames: req.AgentNames,
			Confidence: 1.0,
			Source:     "user",
			Reason:     "user-specified @mention, skip PreRouter",
		}
	}
	// 空 query 跳过
	q := strings.TrimSpace(req.Query)
	if q == "" {
		m.RecordFallthrough()
		return &IntentResult{Source: "none"}
	}

	// 1) 规则层 (O(ms), 高 precision)
	if result := p.routeByRules(q); result != nil && result.Confidence >= p.conf.ConfidenceThreshold {
		req.AgentNames = result.AgentNames
		// ★ P2-2: 记录 metrics + 区分 chitchat vs 真实意图命中
		if result.Reason == "RULE_CHITCHAT: explicit greeting" {
			m.RecordChitchat()
		} else {
			m.RecordRuleHit(result.Confidence)
		}
		p.log.Info("[PreRouter] rule hit",
			"query", q, "agent_names", result.AgentNames,
			"confidence", result.Confidence, "reason", result.Reason)
		return result
	}

	// 2) LLM 兜底层 (O(100ms), 高 recall)
	if p.conf.LLMEnabled && p.llm != nil {
		llmCtx, cancel := context.WithTimeout(ctx, p.conf.LLMTimeout)
		defer cancel()
		if llmResult := p.routeByLLM(llmCtx, q); llmResult != nil && llmResult.Confidence >= p.conf.ConfidenceThreshold {
			req.AgentNames = llmResult.AgentNames
			m.RecordLLMHit(llmResult.Confidence)
			p.log.Info("[PreRouter] LLM hit",
				"query", q, "agent_names", llmResult.AgentNames,
				"confidence", llmResult.Confidence, "reason", llmResult.Reason)
			return llmResult
		}
	}

	// 3) 都不命中 → 让 ChatRouter 软路径处理
	m.RecordFallthrough()
	p.log.Debug("[PreRouter] no match, fallthrough to soft path", "query", q)
	return &IntentResult{Source: "none"}
}

// === 规则层 ===

// routeByRules 关键词 + 模板匹配. 返回 nil 表示规则无命中.
func (p *PreRouter) routeByRules(query string) *IntentResult {
	// 按优先级顺序检查: 越具体越靠前

	// ★ 规则 -1 (2026-11-02): 明确要求**执行一套流程** → execute_goal
	//
	//	★ 为什么必须排在**最前** (而不是插在中间):
	//	  "巡查一下昨晚门口的异常情况" 同时命中:
	//	    - 规则 0 的 "异常"  → manage_alert
	//	    - 本规则的 "巡查"  → execute_goal
	//	  用户说"巡查"时语义是**执行一套既定流程** (建任务/跑步骤),
	//	  不是"查告警" ⇒ 必须优先命中本规则.
	//
	//	★ 为什么用"动作词 + 流程词"的**双词**判定 (而非单词):
	//	  单个 "执行" 太泛 ("执行删除" 是 manage_alert 的作用域);
	//	  单个 "巡查" 也有歧义. 但 **动作词 ∩ 流程语义** 的组合
	//	  才真正表达"跑一套流程", 误命中概率极低.
	//
	//	★ 动作词表的**设计口径** (2026-11-02 实测修正):
	//	  第一组是"显式执行动词" (执行/跑/走/做/按/依照/发起) —— 语义最强.
	//	  第二组是"流程动词 + 量词" 的口语化变体:
	//	    巡查一下 / 巡检一遍 / 点检一次 / 复盘一次 / 跟进一下 …
	//	  ⇒ 覆盖真实用户的自然表达, 而不是只覆盖书面语.
	//
	//	★ 置信度 0.9:
	//	  与其它高确定性规则 (RULE_ALERT / RULE_TIME_* / RULE_REPORT 同为 0.9~0.95) 对齐.
	//	  高于阈值 0.6 ⇒ 规则层直接生效, 不再走 LLM 兜底 (省一次推理).
	//
	//	★ 为什么这是**确定性**修复而非依赖 LLM:
	//	  实测 (2026-11-02, 目标机 llama-server Qwen3-0.6B):
	//	    - 把 execute_goal 排到工具列表首位 ⇒ 仍选不出来 (不是位置效应)
	//	    - 只留 execute_goal + search_events ⇒ 仍选 search_events (不是工具缺失)
	//	    - 同模型对其它 agent 的路由命中率 6/8 ⇒ 模型能力可用, 是**语义判别**不足
	//	  ⇒ 靠 LLM 在 18 个工具里做语义消歧不可靠 (0.6B 模型尤其如此);
	//	    规则层是 O(ms) + 确定性 ⇒ 是这类"有明确句式模板"的意图的正确落点.
	if matchAny(query, []string{
		// ★ 显式执行动词.
		"执行", "跑一遍", "跑一次", "跑个", "走一遍", "走一次", "做一次", "做个",
		"按流程", "按标准", "按照流程", "依照", "发起", "启动", "开始",
		// ★ 流程动词 + 量词 (口语变体).
		"巡查一下", "巡查一遍", "巡检一下", "巡检一遍", "点检一下", "点检一次",
		"复盘一下", "复盘一次", "跟进一下", "跑一次", "做一遍",
	}) &&
		matchAny(query, []string{
			"流程", "巡查", "巡检", "点检", "复盘", "标准",
			"作业", "sop", "SOP", "方案", "步骤", "跟进",
		}) {
		return &IntentResult{
			AgentNames: []string{"execute_goal"},
			Confidence: 0.9,
			Source:     "rule",
			Reason:     "RULE_EXECUTE_GOAL: explicit flow execution intent",
		}
	}

	// 规则 0 (★ P2-1, 2026-10-16): "异常/告警/未处理" 优先于时间+动作词规则
	//   原因: "今天有什么异常" 同时含"今天"和"异常", 但用户语义更接近"看告警"
	//   之前: 规则 1 在前, 会命中 summarize_events, 错过告警场景
	//   现在: 规则 0 先检查告警类关键词, 让"今天有什么异常" 走 manage_alert
	if matchAny(query, []string{"异常", "告警", "报警", "未处理", "已处理"}) {
		return &IntentResult{
			AgentNames: []string{"manage_alert"},
			Confidence: 0.9,
			Source:     "rule",
			Reason:     "RULE_ALERT",
		}
	}

	// 规则 1: 时间词 + 动作词 → summarize_events (默认) 或 search_events
	if matchTimeAction(query) {
		// 子规则: "总结/汇总/概括/梳理" 优先 summarize_events
		if matchAny(query, []string{"总结", "汇总", "概括", "梳理", "简报", "摘要"}) {
			return &IntentResult{
				AgentNames: []string{"summarize_events"},
				Confidence: 0.95,
				Source:     "rule",
				Reason:     "RULE_TIME_SUMMARIZE: time word + summarize verb",
			}
		}
		// 子规则: "找/搜索/看/查" → search_events
		if matchAny(query, []string{"找", "搜索", "查", "搜", "寻找"}) {
			return &IntentResult{
				AgentNames: []string{"search_events"},
				Confidence: 0.95,
				Source:     "rule",
				Reason:     "RULE_TIME_SEARCH: time word + search verb",
			}
		}
		// 默认: 模糊时间场景 → summarize_events (用户没明确说"找", 通常是想看汇总)
		return &IntentResult{
			AgentNames: []string{"summarize_events"},
			Confidence: 0.85,
			Source:     "rule",
			Reason:     "RULE_TIME_DEFAULT: time word + vague verb, default summarize",
		}
	}

	// 规则 2 (★ P2-1 调整顺序, 2026-10-16): 老人/小孩 + 摔倒 → fall_detection
	//   之前: 规则 3 打架/摔倒 → search_events 在前, 老人摔倒会先命中 search_events
	//   现在: 老人 + 摔倒优先 fall_detection (因为有更具体的意图)
	if matchAny(query, []string{"老人", "小孩", "婴儿", "孕妇", "病人"}) &&
		matchAny(query, []string{"摔倒", "跌倒", "摔了", "摔", "倒了"}) {
		return &IntentResult{
			AgentNames: []string{"fall_detection"},
			Confidence: 0.95,
			Source:     "rule",
			Reason:     "RULE_FALL_DETECTION: elderly/child + fall",
		}
	}
	if matchAny(query, []string{"家里", "家中", "家中", "家中发生", "在家"}) {
		return &IntentResult{
			AgentNames: []string{"daily_life"},
			Confidence: 0.85,
			Source:     "rule",
			Reason:     "RULE_DAILY_LIFE",
		}
	}

	// 规则 3: 具体行为名词 → search_events
	if matchAny(query, []string{"打架", "斗殴", "摔倒", "跌倒", "闯入", "翻越", "徘徊"}) {
		return &IntentResult{
			AgentNames: []string{"search_events"},
			Confidence: 0.9,
			Source:     "rule",
			Reason:     "RULE_BEHAVIOR_NOUN",
		}
	}

	// 规则 5: 客流/销售 → customer_insight / sales_coach
	if matchAny(query, []string{"客流", "人流量", "进店", "驻留"}) {
		return &IntentResult{
			AgentNames: []string{"customer_insight"},
			Confidence: 0.9,
			Source:     "rule",
			Reason:     "RULE_CUSTOMER_INSIGHT",
		}
	}
	if matchAny(query, []string{"销售话术", "销售技巧", "卖点", "客户分析"}) {
		return &IntentResult{
			AgentNames: []string{"sales_coach"},
			Confidence: 0.9,
			Source:     "rule",
			Reason:     "RULE_SALES_COACH",
		}
	}

	// 规则 6: 摄像头/设备 → manage_camera
	if matchAny(query, []string{"摄像头", "相机", "镜头", "设备列表", "在线状态", "离线"}) {
		return &IntentResult{
			AgentNames: []string{"manage_camera"},
			Confidence: 0.95,
			Source:     "rule",
			Reason:     "RULE_MANAGE_CAMERA",
		}
	}

	// 规则 7: 趋势/统计/对比 → analyze_trend
	if matchAny(query, []string{"趋势", "变化", "对比", "走势", "统计", "环比", "同比"}) {
		return &IntentResult{
			AgentNames: []string{"analyze_trend"},
			Confidence: 0.9,
			Source:     "rule",
			Reason:     "RULE_TREND",
		}
	}

	// 规则 8: 报告 → generate_report
	if matchAny(query, []string{"日报", "周报", "月报", "年度报告", "生成报告"}) {
		return &IntentResult{
			AgentNames: []string{"generate_report"},
			Confidence: 0.95,
			Source:     "rule",
			Reason:     "RULE_REPORT",
		}
	}

	// 规则 9: 建议/优化 → generate_advice
	if matchAny(query, []string{"建议", "怎么改进", "如何优化", "怎么提升", "推荐"}) {
		return &IntentResult{
			AgentNames: []string{"generate_advice"},
			Confidence: 0.85,
			Source:     "rule",
			Reason:     "RULE_ADVICE",
		}
	}

	// 规则 10: SOP/合规 → sop_monitor
	if matchAny(query, []string{"SOP", "合规", "操作规范", "标准操作"}) {
		return &IntentResult{
			AgentNames: []string{"sop_monitor"},
			Confidence: 0.9,
			Source:     "rule",
			Reason:     "RULE_SOP",
		}
	}

	// 规则 11: 效率/产能 → analyze_efficiency
	if matchAny(query, []string{"效率", "产能", "工时", "利用率"}) {
		return &IntentResult{
			AgentNames: []string{"analyze_efficiency"},
			Confidence: 0.9,
			Source:     "rule",
			Reason:     "RULE_EFFICIENCY",
		}
	}

	// 规则 12: 安全/审计 → security_audit
	if matchAny(query, []string{"安全检查", "审计", "安全审计", "安全报告"}) {
		return &IntentResult{
			AgentNames: []string{"security_audit"},
			Confidence: 0.9,
			Source:     "rule",
			Reason:     "RULE_SECURITY_AUDIT",
		}
	}

	// 规则 13: 媒体搜索/剪辑 → media_search / video_edit
	if matchAny(query, []string{"精彩瞬间", "精华", "片段", "剪辑", "拼接"}) {
		if matchAny(query, []string{"剪辑", "拼接", "合成"}) {
			return &IntentResult{
				AgentNames: []string{"video_edit"},
				Confidence: 0.9,
				Source:     "rule",
				Reason:     "RULE_VIDEO_EDIT",
			}
		}
		return &IntentResult{
			AgentNames: []string{"media_search"},
			Confidence: 0.9,
			Source:     "rule",
			Reason:     "RULE_MEDIA_SEARCH",
		}
	}

	// 规则 14: 闲聊兜底 (明显是问候/寒暄)
	if matchAny(query, []string{"你好", "您好", "hello", "hi", "嗨", "在吗", "谢谢", "再见"}) {
		return &IntentResult{
			AgentNames: nil, // 明确不调 agent
			Confidence: 0.95,
			Source:     "rule",
			Reason:     "RULE_CHITCHAT: explicit greeting",
		}
	}

	// ★★★ 规则 15 (2026-11-03, bug #meta-question-slow): 元问题 (meta-question) 快路径.
	//
	//	背景 (生产实测, 2026-11-03 10:01:51):
	//	  用户问"你是什么模型", 规则层**无命中** (既非问候, 也无时间/动作词),
	//	  ⇒ 走 PreRouter 的 LLM 兜底分类 (一次完整 LLM 调用),
	//	  ⇒ 再进 ChatRouter 软路径 (又一次完整 LLM 调用, 且带 17 个 tool schema).
	//	  实测 prompt 5348 tok, 单轮 108.8s ⇒ nginx 60s 空闲超时切断 ⇒
	//	  前端 "Error in input stream".
	//
	//	元问题的本质: 用户问的是**助手/系统自身**的属性
	//	  (你是谁 / 你是什么模型 / 你能做什么 / 你是怎么工作的),
	//	  与"视频监控数据"完全无关 ⇒ **不需要任何 agent**, 也不需要任何 tool schema.
	//
	//	为什么必须在这里拦 (而不是让 LLM 自己答):
	//	  1) 语义正确: 元问题的答案在服务端是**确定的事实** (模型名/能力清单),
	//	     不该让 0.6B 小模型去"猜" —— 实测它会答成
	//	     "我是基于机器学习模型构建的...通过实时搜索和分析" (答非所问).
	//	  2) 性能: 不带 17 个 tool schema ⇒ prompt 从 5348 tok 降到几百 tok,
	//	     冷启动 prompt eval 从 36.7s 降到 <1s.
	//	  3) 可靠性: 不依赖 LLM 是否在 0.6B 规模下稳定输出 JSON/文本.
	//
	//	注意: AgentNames 为 nil ⇒ 走 ChatRouter 的"软路径"(tools 置空),
	//	配合下面的 handleMetaQuestion 直接给出确定性答案.
	if isMetaQuestion(query) {
		return &IntentResult{
			AgentNames: nil, // 明确不调 agent
			Confidence: 0.95,
			Source:     "rule",
			Reason:     "RULE_META: assistant self-description question",
		}
	}

	// 规则无命中
	return nil
}

// metaQuestionPatterns 是"元问题"的识别词表 (助手/系统自身的属性).
//
// 覆盖三类:
//   - 身份类: 你是谁 / 你是什么模型 / 你的名字
//   - 能力类: 你能做什么 / 你会什么 / 你能帮我做什么
//   - 原理类: 你是怎么工作的 / 你的原理 / 你是怎么实现的
//
// ⚠️ 必须**保守**: 只匹配明确指向"助手自身"的问法.
//
//	绝不能误伤业务问句, 例如 "监控画面里有什么模型" (那是搜事件),
//	"摄像头支持人脸识别模型吗" (那是查设备能力).
//	所以这些词条都要求"你/您"作为主语或与身份词紧邻.
var metaQuestionPatterns = []string{
	// 身份类
	"你是什么模型", "你是什么ai", "你是什么系统", "你是什么助手",
	"你的模型", "你是谁", "你是机器人吗", "你有名字吗", "你的名字",
	"你用的什么模型", "你用的什么", "你基于什么", "你是人工智能吗",
	"你是真人吗", "你是程序吗",
	// 能力类
	"你能做什么", "你会做什么", "你能帮我做什么", "你能干什么",
	"你会什么", "你有什么功能", "你能帮我什么", "你可以做什么",
	// 原理类
	"你是怎么工作的", "你是怎么运行的", "你是怎么实现的", "你的工作原理",
	"你是怎么做的", "你的原理是什么",
}

// isMetaQuestion 判断 query 是否是"关于助手自身"的元问题.
//
// 设计原则: 宁可漏判 (走 LLM 兜底, 慢但正确), 不可误判
// (把业务问句当成元问题直接答, 答非所问).
func isMetaQuestion(query string) bool {
	q := strings.ToLower(strings.TrimSpace(query))
	if q == "" {
		return false
	}
	for _, p := range metaQuestionPatterns {
		if strings.Contains(q, p) {
			return true
		}
	}
	return false
}

// matchTimeAction 检查"时间词 + 动作词"组合.
// 解决"今天有什么事情发生"等高频场景.
func matchTimeAction(query string) bool {
	hasTime := matchAny(query, []string{
		"今天", "今早", "今晚", "今晨", "今",
		"昨天", "昨夜", "昨晚", "昨日",
		"前天", "上周", "上个月", "上月", "上周", "本周", "这周", "这个月",
		"过去", "最近", "刚才", "刚刚", "不久前",
		"今天", "今", "今早",
		"小时", "分钟", "天", "周", "月",
	})
	if !hasTime {
		return false
	}
	// 同时包含动作词 (中性: 不区分"找"和"总结", 在调用方细分)
	// ★ P2-1 (2026-10-16, eval set fix): 加入"总结/汇总"动词, 让"今天总结一下"命中规则 1
	// ★ 2026-11-02 修正 (既���缺陷, 与 execute_goal 规则无关):
	//	  hasAction 里缺 "查/找/搜/看" 这组**搜索动词**,
	//	  而规则 1 的子规则却用 matchAny(query, []string{"找","搜索","查",...})
	//	  来区分 search_events ⇒ 子规则**永远进不去** (前置条件不满足).
	//
	//	  后果: "查一下过去一小时的车流量" 这类**明确的时间+搜索**请求,
	//	        规则层完全无命中 ⇒ 白白走一次 LLM 兜底分类.
	//
	//	  为什么必须补:
	//	    规则 1 的子规则本来就**打算**处理这些词 (代码里写了),
	//	    只是被前置条件挡住 ⇒ 这是**实现与设计不一致**, 属客观缺陷.
	hasAction := matchAny(query, []string{
		"有什么", "发生", "出现", "事件", "事情", "事",
		"异常", "告警", "活动", "情况", "动态", "记录",
		"穿", "戴", "在", "是谁", "是谁", "是谁的", // 实体查询
		"总结", "汇总", "概括", "梳理", "简报", "摘要", // 总结类动作词
		"查", "找", "搜索", "搜", "看看", "查一下", "找一下", // ★ 搜索类动作词 (2026-11-02 补)
	})
	return hasAction
}

// matchAny 检查 query 是否包含 keywords 中任一关键词.
func matchAny(query string, keywords []string) bool {
	q := strings.ToLower(query)
	for _, kw := range keywords {
		if strings.Contains(q, strings.ToLower(kw)) {
			return true
		}
	}
	return false
}

// === LLM 兜底层 ===

// intentLLMSystemPrompt 是给 LLM 的 system prompt. 让模型只输出 JSON 避免啰嗦.
//
// ★ P1 FIX (2026-10-16, bug #missing-agent-llm-prompt):
//
//	之前: 16 个 agent 列表, 缺 frigate_bridge (告警桥接).
//	后果: LLM 兜底层永远选不到 frigate_bridge, 即便规则层能命中.
//	现在: 17 个 agent 全部列出 (与 spec §17 agent 数量一致).
//
// ★ P0 FIX (2026-11-02, bug #intent-prompt-agent-drift) ★★
//
//	★ 同一类 bug **再次复发**, 而且这次更严重.
//
//	★ 复发的原因 (这是本次修复的核心):
//	  上面的列表是**手工复制**的静态字符串.
//	  ⇒ 每次新增 agent 都必须**记得**回来改这里;
//	    忘了就静默丢失 (没有任何测试会失败) —— 这正是 P1 修的那个 bug 的成因.
//
//	★ 实测漂移 (2026-11-02):
//	  agentmeta 注册 20 个 agent, intent prompt 只列了 17 个.
//	  丢失的 3 个: execute_goal / manage_users / manage_agents
//	  ⇒ 后果: PreRouter 的 **LLM 兜底层永远选不到 execute_goal**.
//	    这是"execute_goal 触发率为 0"的**主要根因之一**.
//
//	★ 修复 (结构性, 而非再补一次名单):
//	  列表改为**从 agentmeta 自动生成** —— agentmeta 是 agent 描述的唯一真相源,
//	  新增 agent 时自动出现在这里 ⇒ 漂移在结构上不可能再发生.
//
//	★ 为什么 agentmeta 是正确的真相源:
//	  1. 它是 Registry.Register 的 metadata 来源 (生产注册路径), 不会与真实注册表脱节;
//	  2. 它的 system_prompt 已按渐进披露约定组织 (顶格斜杠分隔的触发词),
//	     直接复用即可给 LLM 正确的判别信号;
//	  3. 单一真相源 ⇒ 不存在"两处名单要同步"的维护负担.
const intentLLMSystemPromptTemplate = `You are an intent classifier for a video surveillance AI assistant.
Your job: map a user's Chinese (or English) query to ONE OR MORE agent names.

Available agents (use exact names):
%s
CRITICAL: When user query contains TIME word (今天/昨天/过去N小时) + vague verb (有什么/发生),
you MUST prefer summarize_events over answering "I don't have data" — assume user wants a real summary.

Output JSON ONLY (no prose, no markdown):
{"agent_names": ["<name1>", "<name2>"], "confidence": 0.0-1.0, "reason": "<one short line>"}

If query is chitchat (你好/谢谢) or too vague to classify confidently, output:
{"agent_names": [], "confidence": 0.0, "reason": "no clear intent"}`

// intentAgentLines 从 agentmeta 生成 agent 清单行.
//
// ★ 格式与原手写列表保持一致 ("- name: 说明"), 避免改变 LLM 的输入分布.
//
// ★ 只取 "Use for:" 之前的**能力句 + 触发词**部分:
//   - system_prompt 里 "Use for:" 之后是触发词, 正是分类需要的判别信号;
//   - "Use for:" 之后的 "NOT for ..." 是给 ChatRouter 用的排除性说明,
//     对"选哪个 agent"这一步是干扰 (会让 LLM 过度保守), 故不纳入.
//
// ★ 为什么不在 import 期生成而用 sync.Once:
//
//	agentmeta.registry 是包级 map, 理论上可被后续初始化写入;
//	sync.Once + 首次调用生成 ⇒ 保证内容完整, 且只生成一次.
var (
	intentPromptOnce sync.Once
	intentPromptText string
)

// intentAgentLines 生成 agent 清单 (按名称排序 ⇒ 输出稳定, 便于回归对比).
func intentAgentLines() string {
	names := agentmeta.Names()
	sort.Strings(names)

	lines := make([]string, 0, len(names))
	for _, name := range names {
		e, ok := agentmeta.Lookup(name)
		if !ok {
			continue
		}
		desc := intentCapabilityLine(e.SystemPrompt)
		if desc == "" {
			desc = name
		}
		lines = append(lines, fmt.Sprintf("- %s: %s", name, desc))
	}
	return strings.Join(lines, "\n")
}

// intentCapabilityLine 从 system_prompt 提取 "能力 + 触发词" 一行.
//
// ★ 复用 chat/progressive.go 的切分语义 (以 "Use for:" 为界),
//
//	保证两处对同一份 system_prompt 的理解一致.
func intentCapabilityLine(sp string) string {
	if sp == "" {
		return ""
	}
	sp = strings.TrimSpace(sp)
	idx := strings.Index(sp, "Use for:")
	if idx < 0 {
		return sp
	}
	capability := strings.TrimSpace(strings.TrimRight(sp[:idx], " .。"))
	triggers := strings.TrimSpace(sp[idx+len("Use for:"):])
	if j := strings.Index(triggers, ". "); j >= 0 {
		triggers = triggers[:j]
	}
	triggers = strings.TrimSpace(strings.TrimRight(triggers, " .。"))
	if capability == "" {
		return triggers
	}
	if triggers == "" {
		return capability
	}
	return capability + ". Use for: " + triggers
}

// IntentLLMSystemPrompt 返回最终的 intent 分类 prompt (含自动生成的 agent 清单).
func IntentLLMSystemPrompt() string {
	intentPromptOnce.Do(func() {
		intentPromptText = fmt.Sprintf(intentLLMSystemPromptTemplate, intentAgentLines())
	})
	return intentPromptText
}

// intentLLMSystemPrompt 是历史常量名 (保持兼容).
//
// ★ Deprecated: 改用 IntentLLMSystemPrompt() —— 它是**动态生成**的,
//
//	而旧的静态常量会与 agentmeta 漂移.
var intentLLMSystemPrompt = IntentLLMSystemPrompt()

// intentLLMResponse LLM 输出的 JSON schema.
type intentLLMResponse struct {
	AgentNames []string `json:"agent_names"`
	Confidence float64  `json:"confidence"`
	Reason     string   `json:"reason"`
}

// routeByLLM 调用 LLM 做 intent 分类. 失败返回 nil.
func (p *PreRouter) routeByLLM(ctx context.Context, query string) *IntentResult {
	if p.llm == nil {
		return nil
	}
	// 限制 query 长度, 避免超长 prompt
	q := query
	if len(q) > 200 {
		q = q[:200]
	}

	resp, err := p.llm.Chat(ctx, &llm.Request{
		Messages: []llm.Message{
			{Role: "system", Content: IntentLLMSystemPrompt()},
			{Role: "user", Content: q},
		},
		Temperature: 0.1, // 极低温度, 让 LLM 输出更确定
	}, &llm.TaskContext{Tier: "intent"})
	if err != nil {
		p.log.Warn("[PreRouter] LLM intent classification failed", "error", err)
		return nil
	}
	if resp == nil || resp.Content == "" {
		return nil
	}

	// 解析 JSON (兼容 LLM 在 JSON 外加 ```json ``` 包裹)
	content := strings.TrimSpace(resp.Content)
	content = strings.TrimPrefix(content, "```json")
	content = strings.TrimPrefix(content, "```")
	content = strings.TrimSuffix(content, "```")
	content = strings.TrimSpace(content)

	var out intentLLMResponse
	if err := json.Unmarshal([]byte(content), &out); err != nil {
		p.log.Warn("[PreRouter] failed to parse LLM intent JSON", "content", content, "error", err)
		return nil
	}
	// 过滤无效 agent name (防御 LLM 幻觉)
	validNames := make([]string, 0, len(out.AgentNames))
	for _, n := range out.AgentNames {
		if isValidAgentName(n) {
			validNames = append(validNames, n)
		}
	}
	return &IntentResult{
		AgentNames: validNames,
		Confidence: out.Confidence,
		Source:     "llm",
		Reason:     out.Reason,
	}
}

// validAgentNameRe 校验 agent name 格式 (防止 LLM 幻觉注入任意字符串).
var validAgentNameRe = regexp.MustCompile(`^[a-z][a-z0-9_]{0,40}$`)

// isValidAgentName 简单校验 agent name 格式.
func isValidAgentName(name string) bool {
	return validAgentNameRe.MatchString(name)
}
