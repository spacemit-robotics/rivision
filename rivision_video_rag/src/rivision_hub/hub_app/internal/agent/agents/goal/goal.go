/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    goal.go
 * @Brief     :    对话 → 编排 的桥接 Agent (让"说一句话就实现目标"真正闭环).
 *
 * @为什么需要 (2026-10-30 复核确认) ★
 *
 *	★ 客观事实 (已核实):
 *	  - 编排层**完整可用且在生产运行**:
 *	      recipes = 4 条 (全部 published), tasks = 25 条 (17 succeeded),
 *	      task_step_runs = 62 条 ⇒ Runner 确实在跑 (server.go:259 StartRunner).
 *	  - Goal → Task → Runner 这一段**已经接通**.
 *	  - 但 **Chat / Agent 层对 orchestration 零引用**
 *	      (grep "orchestration" internal/chat/ internal/agent/ ⇒ 0 命中)
 *	  - 前端也**从不调用** /api/v1/goals (grep 前端 API 路径 ⇒ 无 goals).
 *
 *	★ 结论 (修正了"编排层未接线"的笼统说法):
 *	  断点不是"编排层不可用", 而是**最后一跳缺失**:
 *	    "说一句话" → 编排层  ⇒  断了.
 *	  编排层目前只能被**人工调 REST API** 驱动,
 *	  而产品的核心叙事是"普通人说一句话就实现目标" (server.go:256 注释原话).
 *
 *	★ 为什么这是必须解决的 (不是"nice to have"):
 *	  1. 用户在对话里说"查一下昨晚门口有没有异常" —— 这正是
 *	     security-night-patrol recipe 的语义 (其 tags 就含"昨晚""门口""查""异常").
 *	     编排层已经具备执行该 recipe 的全部能力 (含人工确认节点),
 *	     但对话层根本不会触发它 ⇒ 能力存在但用户永远用不到.
 *	  2. 编排层已有的 HITL (human 步骤 → TaskApproval) 与确认票据机制,
 *	     说明这条路径**本来就是设计给对话调用的** (人工确认要在对话里问).
 *	  3. 缺口是**最后一跳**, 补它不需要改编排层, 只需新增一个 Agent.
 *
 *	★ 为什么用 Agent 而不是让 ChatRouter 直接调编排层:
 *	  - 与现有架构一致: 所有能力都通过 Agent 暴露给 LLM (渐进披露/角色可见性).
 *	  - Agent 机制已提供 @mention 强制路径、角色可见性、启用开关、审计元数据.
 *	  - 直接在 ChatRouter 里调会绕过角色可见性 ⇒ 观众角色能触发有副作用的 recipe.
 *
 *	★ 安全设计 (最重要):
 *	  - 本 Agent **只做"编译"**, 不自己执行 —— 执行由 Runner + HITL 完成.
 *	  - 只有 status=ready 的 Goal 才自动建 Task (CompileAndStart 内部保证),
 *	    且 recipe 里的人工确认步骤会挂起任务等待审批.
 *	  - needs_input / ambiguous / no_match 三种情况都**如实告知**用户,
 *	    绝不假装"已安排".
 */

package goal

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"

	"github.com/rivision/rivision_hub/hub_app/internal/agent"
	"github.com/rivision/rivision_hub/hub_app/internal/orchestration"
)

// GoalAgent 把用户的自然语言目标编译成编排层的 Goal (进而创建 Task).
//
// ★ 边界 (刻意收窄):
//
//	本 Agent **不执行**任何副作用. 它的唯一动作是"编译 + (ready 时)建 Task".
//	真正的执行由 orchestration.Runner 消费, 人工确认由 HITL 审批单把关.
type GoalAgent struct {
	compiler *orchestration.GoalCompiler
	logger   *slog.Logger
}

// NewGoalAgent 构造 GoalAgent.
//
// ★ compiler 为 nil 时 Run 会明确报错, 而不是静默无响应
//
//	(编排层初始化失败时 main.go 不会注册本 Agent ⇒ 正常路径下不会为 nil).
func NewGoalAgent(compiler *orchestration.GoalCompiler, logger *slog.Logger) *GoalAgent {
	return &GoalAgent{compiler: compiler, logger: logger}
}

// Name 返回 Agent 唯一标识.
func (a *GoalAgent) Name() string { return "execute_goal" }

// Description 返回 LLM 决策依据.
//
// ★ 触发场景必须写得**精确**, 否则 LLM 会在普通查询时误触发
//
//	(误触发 = 白白建 Task + 触发人工审批, 是真实的打扰).
func (a *GoalAgent) Description() string {
	return `执行一个"流程/目标" (execute_goal). 把用户的自然语言目标编译成编排任务并执行.

【何时使用我 - 只在这些场景】
  用户明确要求**执行一套既定流程/方案**, 而不是单纯查数据. 例如:
  - "巡查一下昨晚的异常情况" / "生成巡查报告"
  - "做一次设备点检" / "给设备生成点检报告"
  - "跟进一下进店顾客" / "生成销售话术和跟进清单"
  - "复盘一下流失顾客"

【何时不要用我 - 重要】
  - 只是"查/看看/搜/找"某条事件或某段视频 ⇒ 用 search_events
  - 只是"总结/汇总" ⇒ 用 summarize_events
  - 只是"趋势/统计" ⇒ 用 analyze_trend
  - 只是要一份普通报告 ⇒ 用 generate_report
  ⇒ 本 Agent 会真的**建任务、跑步骤、可能弹出人工确认**, 不该滥用.

【执行结果会怎样】
  - 目标明确且信息齐全 ⇒ 自动开始执行, 并返回步骤进度与人工确认点
  - 缺少必要信息 (如摄像头/时间范围) ⇒ 返回需要补充哪些信息, 不会瞎猜
  - 目标模糊 ⇒ 返回候选方案供用户选择, 不会擅自选一个
  - 无匹配流程 ⇒ 明确说没有匹配的流程, 不会假装已开始`
}

// Parameters 返回 JSON Schema.
func (a *GoalAgent) Parameters() json.RawMessage {
	return json.RawMessage(`{
        "type": "object",
        "properties": {
            "raw_text": {
                "type": "string",
                "description": "用户的原始目标描述 (保持自然语言, 不要改写成关键词). 例: '巡查一下昨晚门口的异常情况'"
            },
            "camera_ids": {
                "type": "array",
                "items": {"type": "string"},
                "description": "涉及的摄像头 ID 列表 (可选). 若用户指明了具体摄像头则传."
            },
            "time_range": {
                "type": "string",
                "description": "时间范围 (可选). 例: '昨天' '过去一小时' '今天早上' '2026-10-29T20:00:00~2026-10-30T08:00:00'"
            }
        },
        "required": ["raw_text"]
    }`)
}

// Run 执行 Agent.
func (a *GoalAgent) Run(ctx context.Context, args map[string]any,
	session *agent.Session) (<-chan *agent.AgentEvent, error) {
	events := make(chan *agent.AgentEvent, 32)

	go func() {
		defer close(events)

		events <- agent.NewAgentStart(a.Name(), args)

		if a.compiler == nil {
			events <- agent.NewAgentError(a.Name(), errors.New("编排层未就绪, 无法编译目标"))
			events <- agent.NewAgentEnd(a.Name())
			return
		}

		rawText, _ := args["raw_text"].(string)
		if rawText == "" {
			events <- agent.NewAgentError(a.Name(), errors.New("缺少 raw_text"))
			events <- agent.NewAgentEnd(a.Name())
			return
		}

		cameraIDs := toStringSlice(args["camera_ids"])
		timeRange, _ := args["time_range"].(string)

		// ★ 会话上下文继承 (2026-10-30) ★
		//
		//	★ 为什么必须继承:
		//	  配方 (如 security-night-patrol) 把 camera_ids 标为 Required.
		//	  但用户在对话里已经**选好了摄像头** (前端多选 → session.CameraIDs),
		//	  且 ChatRouter 每轮都把快照注入 agentSess (router.go:2179/2182).
		//	  ⇒ 若不继承, 用户刚在 UI 里选了摄像头, 转头系统说"缺少摄像头" ⇒ 荒谬.
		//
		//	★ 优先级: 显式参数 > 会话上下文.
		//	  LLM 明确传了 camera_ids ⇒ 以它为准 (用户当轮可能改口了).
		//	  没传 ⇒ 用会话上下文.
		if len(cameraIDs) == 0 && session != nil {
			cameraIDs = append([]string(nil), session.CameraIDs...)
		}
		if timeRange == "" && session != nil && session.TimeRange != nil {
			timeRange = formatSessionTimeRange(session.TimeRange)
		}

		req := &orchestration.CompileRequest{
			RawText:   rawText,
			SessionID: sessionIDOf(session),
			// ★★ 2026-11-02 BUG FIX: 必须传 UserID.
			//
			//	原实现不传 ⇒ Task.UserID 为空 ⇒ deliverTaskResult 收件人列表为空
			//	⇒ NotifySender.Send 报 "delivery has no recipients"
			//	⇒ **投递全部失败**, 用户永远收不到结果.
			//
			//	实测 (2026-11-02, 浏览器 e2e):
			//	  task-d3de2ab6.user_id = ""
			//	  task_deliveries: status=failed, error="orchestration: delivery has no recipients"
			//
			//	会话的 UserID 由 ChatRouter 注入 (router.go:2178 agent.NewSession(snap.ID, snap.UserID)),
			//	所以这里直接取即可.
			UserID:    userIDOf(session),
			CameraIDs: cameraIDs,
			TimeRange: timeRange,
			Source:    orchestration.GoalUserNL,
		}

		// ★ CompileAndStart: status=ready 时才建 Task (内部保证).
		//   其余状态 (needs_input / ambiguous / no_match) 只编译不建任务.
		res, err := a.compiler.CompileAndStart(ctx, req, true)
		if err != nil {
			events <- agent.NewAgentError(a.Name(), fmt.Errorf("目标编译失败: %w", err))
			events <- agent.NewAgentEnd(a.Name())
			return
		}

		events <- agent.NewDataEvent(a.Name(), "goal_result", goalResultPayload(res))

		// 如实告知用户**实际**发生了什么 —— 不粉饰.
		events <- agent.NewTextDelta(a.Name(), goalNarrative(res))

		events <- agent.NewAgentEnd(a.Name())
	}()

	return events, nil
}

// goalResultPayload 把编译结果转成前端可渲染的结构化数据.
func goalResultPayload(res *orchestration.CompileResult) map[string]any {
	if res == nil {
		return map[string]any{}
	}
	out := map[string]any{
		"goal_id":    res.GoalID,
		"status":     string(res.Status),
		"confidence": res.Confidence,
		"missing":    res.Missing,
	}
	if res.Recipe != nil {
		out["recipe"] = map[string]any{
			"id":      res.Recipe.ID,
			"slug":    res.Recipe.Slug,
			"name":    res.Recipe.Name,
			"version": res.Recipe.Version,
			"summary": res.Recipe.Summary,
		}
	}
	if res.TaskID != "" {
		out["task_id"] = res.TaskID
	}
	if res.SOPPreview != nil {
		out["sop_preview"] = res.SOPPreview
	}
	alts := make([]map[string]any, 0, len(res.Alternatives))
	for _, alt := range res.Alternatives {
		alts = append(alts, map[string]any{
			"recipe_id":   alt.RecipeID,
			"recipe_name": alt.RecipeName,
			"score":       alt.Score,
			"reason":      alt.Reason,
		})
	}
	out["alternatives"] = alts
	return out
}

// goalNarrative 生成给用户看的说明.
//
// ★ 核心原则: **如实反映真实状态**.
//
//	之前多处断点的共同病根就是"对外报喜, 内部报错"
//	(通知通道虚假上报 / 拨号桩返回假失败). 这里必须反过来:
//	只有真的建了 Task 才会说"已开始执行".
func goalNarrative(res *orchestration.CompileResult) string {
	if res == nil {
		return "目标编译未返回结果."
	}
	switch res.Status {
	case orchestration.GoalReady:
		if res.TaskID != "" {
			return fmt.Sprintf("已开始执行「%s」(任务 %s). 执行过程中如需人工确认会提示你.",
				res.Recipe.Name, res.TaskID)
		}
		return fmt.Sprintf("已匹配到流程「%s」, 正在准备执行.", res.Recipe.Name)

	case orchestration.GoalNeedsInput:
		missing := "若干信息"
		if len(res.Missing) > 0 {
			missing = strings.Join(res.Missing, "、")
		}
		return fmt.Sprintf("流程「%s」已匹配, 但还缺少: %s. 请补充后我再开始.",
			res.Recipe.Name, missing)

	case orchestration.GoalAmbiguous:
		alt := ""
		if len(res.Alternatives) > 0 {
			alt = fmt.Sprintf(" (最接近的是「%s」)", res.Alternatives[0].RecipeName)
		}
		return fmt.Sprintf("你的目标有多种理解%s, 请确认要做哪一个:", alt)

	case orchestration.GoalNoMatch:
		return "没有找到匹配的执行流程. 可以换个说法, 或直接用搜索/分析类能力."

	default:
		return fmt.Sprintf("目标状态: %s", res.Status)
	}
}

// formatSessionTimeRange 把会话的时间范围转成编排层认识的 "start-end" 绝对区间.
//
// ★ 为什么用绝对区间而不是相对时长:
//
//	编排层的 normalizeTimeExpr 只认两种形态:
//	  - 绝对区间 "start-end" ⇒ 原样保留;
//	  - 纯时长 "1h"/"8h"     ⇒ 归一到分钟.
//	会话里的 TimeRange 本来就是绝对 Unix 秒 ⇒ 直接拼成绝对区间最忠实
//	(不会像相对时长那样在"编译时刻"与"执行时刻"之间产生漂移).
func formatSessionTimeRange(tr *agent.TimeRange) string {
	if tr == nil || tr.Start <= 0 || tr.End <= 0 || tr.End <= tr.Start {
		return ""
	}
	return fmt.Sprintf("%d-%d", tr.Start, tr.End)
}

// toStringSlice 把 any 转为 []string (宽松: 兼容 []any 与 []string).
func toStringSlice(v any) []string {
	switch t := v.(type) {
	case nil:
		return nil
	case []string:
		return t
	case []any:
		out := make([]string, 0, len(t))
		for _, item := range t {
			if s, ok := item.(string); ok && s != "" {
				out = append(out, s)
			}
		}
		return out
	}
	return nil
}

// sessionIDOf 提取会话 ID (nil 安全).
func sessionIDOf(s *agent.Session) string {
	if s == nil {
		return ""
	}
	return s.ID
}

// userIDOf 提取用户 ID (nil 安全).
//
// ★ 2026-11-02 新增: 用于把用户身份传给 Task, 使投递有收件人.
//
//	详见 Run() 中 CompileRequest.UserID 处的说明.
func userIDOf(s *agent.Session) string {
	if s == nil {
		return ""
	}
	return s.UserID
}
