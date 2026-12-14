/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    agent_exec.go
 * @Brief     :    AgentRegistry → StepExecutor 适配器 (编排引擎调用 Agent).
 * @History   :
 *    2026-10-28 Initial: Phase 2
 *------------------------------------------------------------------------------
 */

package orchestration

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/rivision/rivision_hub/hub_app/internal/agent"
)

// AgentRunner 是引擎需要的 Agent 调用抽象.
//
// ★ 为什么不直接依赖 agent.Registry:
//
//	引擎 core (dag/engine) 必须保持可单测 —— 单测不应拉起真实 Agent.
//	AgentRunner 是最小接口, 生产实现 AgentRegistryRunner, 单测用 StepExecutorFunc.
type AgentRunner interface {
	// RunAgent 调用指定 Agent, 返回其结构化输出.
	//
	// 约定:
	//   - 超时由引擎的 step.TimeoutMs 保证 (此处 ctx 已带 deadline).
	//   - 返回 map 必须 JSON 可序列化 (直接进 step 输出 / 下游 args 渲染).
	RunAgent(ctx context.Context, agentName string, args map[string]any,
		sess *AgentSession) (map[string]any, error)
}

// AgentSession 是 Agent 执行所需的最小会话信息.
type AgentSession struct {
	SessionID string
	UserID    string
	UserRole  string
	CameraIDs []string
	// TimeRange 是本次执行的声明时间窗 (v2.0 WP0).
	//
	// ★ 为 nil 表示未声明时间范围 —— 与 CameraIDs 为空的语义**不同**
	//   (后者表示"未声明摄像头"), 见 scope.Scope.
	TimeRange *agent.TimeRange
}

// AgentRegistryRunner 是 AgentRunner 的生产实现.
//
// 调用链:
//
//	RecipeStep (kind=agent, agent_name, args 模板已渲染)
//	  → Registry.Get(agent_name)
//	  → agent.NewSession + 透传 CameraIDs/UserRole
//	  → Agent.Run(ctx, args, sess) —— 消费其事件 channel, 汇总 data/text 事件
//	  → 返回 {"events": [...], "data": {...}, "text": "..."} 结构化输出
type AgentRegistryRunner struct {
	Registry *agent.Registry
	// Timeout 兜底超时 (step.TimeoutMs 为 0 时用).
	Timeout time.Duration
}

// NewAgentRegistryRunner 构造生产 Runner.
func NewAgentRegistryRunner(reg *agent.Registry) *AgentRegistryRunner {
	return &AgentRegistryRunner{Registry: reg, Timeout: 120 * time.Second}
}

// RunAgent 调用 Registry 中的 Agent 并汇总输出.
func (r *AgentRegistryRunner) RunAgent(ctx context.Context, agentName string,
	args map[string]any, sess *AgentSession) (map[string]any, error) {
	if r.Registry == nil {
		return nil, fmt.Errorf("orchestration: agent registry is nil")
	}
	a, ok := r.Registry.Get(agentName)
	if !ok {
		return nil, fmt.Errorf("orchestration: agent %q not found", agentName)
	}
	if !r.Registry.IsEnabled(agentName) {
		return nil, fmt.Errorf("orchestration: agent %q is disabled", agentName)
	}

	as := agent.NewSession("", "")
	if sess != nil {
		as = agent.NewSession(sess.SessionID, sess.UserID)
		as.UserRole = sess.UserRole
		as.CameraIDs = sess.CameraIDs
		// ★ v2.0: 时间范围也随会话下发 (原先只有 CameraIDs, 时间范围无处可取).
		if sess.TimeRange != nil {
			as.TimeRange = sess.TimeRange
		}
	}
	// 把编排上下文字段也塞进 Metadata (Agent 可按需读取).
	as.SetMetadata("orch.task_id", ctx.Value(ctxTaskIDKey{}))
	as.SetMetadata("orch.step_id", ctx.Value(ctxStepIDKey{}))

	events, err := a.Run(ctx, args, as)
	if err != nil {
		return nil, fmt.Errorf("orchestration: agent %q run: %w", agentName, err)
	}

	// 汇总: 收集 data 事件 payload + text 片段.
	out := map[string]any{}
	var texts []string
	var datas []any
loop:
	for {
		select {
		case <-ctx.Done():
			return nil, fmt.Errorf("orchestration: agent %q: %w", agentName, ctx.Err())
		case ev, ok := <-events:
			if !ok {
				break loop
			}
			if ev == nil {
				continue
			}
			switch ev.Type {
			case agent.EventData:
				datas = append(datas, ev.Payload)
				// 扁平化: data 事件的 payload 直接合并进输出 (后写覆盖先写).
				for k, v := range ev.Payload {
					out[k] = v
				}
			case agent.EventTextDelta:
				if t, ok := ev.Payload["text"].(string); ok {
					texts = append(texts, t)
				}
			case agent.EventAgentError:
				msg := fmt.Sprintf("%v", ev.Payload)
				return nil, fmt.Errorf("orchestration: agent %q error: %s", agentName, msg)
			}
		}
	}
	if len(texts) > 0 {
		out["text"] = strings.Join(texts, "")
	}
	if len(datas) > 0 {
		out["events"] = datas
	}
	// 保证 JSON 可序列化 (提前暴露不可序列化输出).
	if _, err := json.Marshal(out); err != nil {
		return nil, fmt.Errorf("orchestration: agent %q output not JSON-serializable: %w", agentName, err)
	}
	return out, nil
}

// ctxTaskIDKey / ctxStepIDKey 是 Runner 透传的 ctx key.
type ctxTaskIDKey struct{}
type ctxStepIDKey struct{}

// NewAgentExecutor 把 AgentRunner 包装成引擎的 StepExecutor.
//
// 行为:
//   - kind=agent ⇒ Runner.RunAgent(step.AgentName, renderedArgs).
//   - kind=capability ⇒ CapabilityRegistry 执行 (v2.0 WP7).
//   - 返回输出直接作为 step 输出 (引擎负责写回、落 checkpoint).
//
// ★ caps 可为 nil (老构造链兼容):
//
//	此时 kind=capability 仍返回明确的 "not supported" 错误 —— 与修复前一致,
//	但**不会**误报成功.
func NewAgentExecutor(runner AgentRunner, caps ...*CapabilityExecutor) StepExecutor {
	var capExec *CapabilityExecutor
	if len(caps) > 0 {
		capExec = caps[0]
	}
	return StepExecutorFunc(func(c Context, step *RecipeStep, args map[string]any) (map[string]any, error) {
		switch step.Kind {
		case StepAgent:
			// ★ v2.0 (审计断点 F3 的结构性修复): 把**声明范围**放进 session.
			//
			//	改前: sess := &AgentSession{SessionID: c.TaskID()}
			//	      ⇒ CameraIDs 恒空 ⇒ Agent 的 session fallback 恒不生效
			//	      ⇒ 只能靠 args 里的 key 名, 而 key 名不一致就被静默丢弃.
			//
			//	改后: 范围来自 c.Scope() (即 Task.Scope), 与 args 注入的是同一份,
			//	      ⇒ Agent 拿到的范围与声明范围**恒等**.
			sc := c.Scope()
			sess := &AgentSession{
				SessionID: c.TaskID(),
				UserID:    c.UserID(),
				CameraIDs: sc.CameraIDs,
			}
			if sc.HasTime() {
				sess.TimeRange = &agent.TimeRange{Start: sc.Time.Start, End: sc.Time.End}
			}
			return runner.RunAgent(c, step.AgentName, args, sess)
		case StepCapability:
			// ★ v2.0 WP7 (审计断点 F7): 原子能力不再"不支持".
			if capExec == nil {
				return nil, fmt.Errorf("orchestration: capability steps need a CapabilityExecutor (capability %q)", step.Capability)
			}
			return capExec.Execute(c, step, args)
		default:
			return nil, fmt.Errorf("orchestration: executor cannot run kind %q (use engine default)", step.Kind)
		}
	})
}

// Ensure AgentRegistryRunner 实现 AgentRunner.
var _ AgentRunner = (*AgentRegistryRunner)(nil)
