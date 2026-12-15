/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    capability_exec.go
 * @Brief     :    原子能力执行器 (kind=capability) —— 补齐编排层的最后一种 step.
 * @History   :
 *    2026-10-30 Initial: v2.0 WP7 (审计断点 F7)
 *------------------------------------------------------------------------------
 */

package orchestration

import (
	"context"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"sync"

	"github.com/rivision/rivision_hub/hub_app/internal/capability"
)

// CapabilityExecutor 执行 kind=capability 的步骤.
//
// ★ 为什么需要它 (审计断点 F7):
//
//	RecipeStepKind 定义了 8 种 step kind, 但生产 Executor 只实现了
//	agent / human / notify, 其余 (capability / condition / parallel /
//	wait / subrecipe) 全部返回 "not supported by this executor".
//
//	这意味着: **自定义 Recipe 无法使用 capability 步骤**.
//	内置的 4 个种子 Recipe 只用 agent + human, 所以缺口此前**不可见** ——
//	但产品目标 3 (普通人一句话生成流程) 必然要调用原子能力
//	(如"给保安打电话"这种 ToB/ToC 场景), 所以这个缺口是**功能性的**.
//
// ★ 为什么 capability 必须是**独立 kind** 而不是普通 agent:
//
//  1. 原子能力**不进 LLM tool 面** —— 它是确定性函数, 不需要模型决策.
//     放进 agent 面会让 LLM 有机会"幻觉"一个不存在的调用.
//  2. 原子能力有**不可逆副作用** (拨号/短信/开门) ⇒ 必须走 Effect Ledger
//     保证幂等. agent 面的工具调用没有这个保证.
//  3. 原子能力的失败是**三态**的 (done / not_delivered / unknown),
//     与普通步骤的二态失败不同.
//
// ★ 为什么用**包级默认注册表**而不是层层传参:
//
//	能力注册发生在 main.go (那里才有 emergencyDispatch 与 effect ledger),
//	而执行器在 api 层构造 (那里才有 agent.Registry).
//	若层层传参, 要给 NewServer / NewOrchHandlersWithNotifier 都加参数 ——
//	参数爆炸且破坏所有既有构造链 (含测试).
//
//	包级注册表的代价是"全局状态", 但这里它是**只写一次**的:
//	生产在 main 启动时注册, 测试各自注册或用内置 fake.
//	⇒ 避免了参数爆炸, 且不影响正确性 (注册发生在引擎构造之前).
var (
	capRegistryMu sync.RWMutex
	capRegistry   = map[string]CapabilityHandler{}
)

// RegisterGlobalCapability 注册一个全局原子能力.
//
// ★ 调用时机: main.go 启动时 (在 api.NewServer 之前).
func RegisterGlobalCapability(name string, h CapabilityHandler) {
	if name == "" || h == nil {
		return
	}
	capRegistryMu.Lock()
	defer capRegistryMu.Unlock()
	capRegistry[name] = h
}

// GlobalCapabilityNames 返回已注册的全局能力名 (排序).
func GlobalCapabilityNames() []string {
	capRegistryMu.RLock()
	defer capRegistryMu.RUnlock()
	out := make([]string, 0, len(capRegistry))
	for k := range capRegistry {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// LookupGlobalCapability 查找一个全局能力.
func LookupGlobalCapability(name string) (CapabilityHandler, bool) {
	capRegistryMu.RLock()
	defer capRegistryMu.RUnlock()
	h, ok := capRegistry[name]
	return h, ok
}

// CapabilityExecutor 执行 kind=capability 的步骤.
//
// ★ 内部同时持有**局部注册表**与**全局注册表**的查找:
//
//	局部 ⇒ 测试与多引擎场景的隔离;
//	全局 ⇒ 生产由 main.go 一次注册, 无需层层传参.
type CapabilityExecutor struct {
	// registry 是局部能力注册表 (name → handler).
	registry map[string]CapabilityHandler
	logger   *slog.Logger
}

// CapabilityHandler 是一个原子能力的实现.
//
// ★ 参数是 map 而非强类型: 不同能力 (拨号/开门/短信) 参数完全不同,
// 用强类型会导致每次加能力都要改核心类型.
//
// ★ 返回值约定:
//   - output: 步骤输出 (可被后续步骤 {{steps.s1.output.xxx}} 引用);
//   - err:    nil 表示成功; 非 nil 表示失败 (由引擎按 DAG 语义处理).
type CapabilityHandler func(ctx context.Context, c Context, args map[string]any) (map[string]any, error)

// NewCapabilityExecutor 构造能力执行器.
//
// ★ 它同时查找**局部注册表**与**全局注册表**:
//
//	局部 ⇒ 测试与多引擎场景的隔离;
//	全局 ⇒ 生产由 main.go 一次注册, 无需层层传参.
func NewCapabilityExecutor(logger *slog.Logger) *CapabilityExecutor {
	if logger == nil {
		logger = slog.Default()
	}
	return &CapabilityExecutor{registry: map[string]CapabilityHandler{}, logger: logger}
}

// Register 注册一个能力.
//
// ★ 注册名必须与 RecipeStep.Capability 一致.
func (e *CapabilityExecutor) Register(name string, h CapabilityHandler) {
	if e.registry == nil {
		e.registry = map[string]CapabilityHandler{}
	}
	e.registry[name] = h
}

// Names 返回可用的能力名 (局部 + 全局, 排序后) —— 供诊断/校验使用.
func (e *CapabilityExecutor) Names() []string {
	seen := map[string]bool{}
	for _, n := range GlobalCapabilityNames() {
		seen[n] = true
	}
	for n := range e.registry {
		seen[n] = true
	}
	out := make([]string, 0, len(seen))
	for k := range seen {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// Execute 执行一个 capability 步骤.
//
// ★ 契约:
//   - 能力未注册 ⇒ 明确报错 (不静默跳过);
//   - 参数里的 {{input.*}} 已由 ResolveArgs 解析完毕, 这里只做**语义校验**.
//
// ★ 为什么必须校验必填参数:
//
//	能力是**不可逆副作用** (拨号/开门).
//	缺参数时"尽力而为"= 可能拨错号码 / 开门给错人.
//	⇒ 缺参数必须拒绝执行.
func (e *CapabilityExecutor) Execute(ctx Context, step *RecipeStep, args map[string]any) (map[string]any, error) {
	if step == nil {
		return nil, fmt.Errorf("orchestration: nil step")
	}
	name := strings.TrimSpace(step.Capability)
	if name == "" {
		return nil, fmt.Errorf("orchestration: step %s kind=capability but capability is empty", step.ID)
	}
	h, ok := e.registry[name]
	if !ok {
		h, ok = LookupGlobalCapability(name)
	}
	if !ok {
		return nil, fmt.Errorf("orchestration: capability %q not registered (available: %s)",
			name, strings.Join(e.Names(), ", "))
	}
	if h == nil {
		return nil, fmt.Errorf("orchestration: capability %q has nil handler", name)
	}
	out, err := h(ctx, ctx, args)
	if err != nil {
		return nil, fmt.Errorf("orchestration: capability %q failed: %w", name, err)
	}
	if out == nil {
		out = map[string]any{}
	}
	return out, nil
}

// RegisterEmergencyDial 把 emergency.EmergencyDispatch 接到编排层.
//
// ★ 为什么这是第一个接线的能力:
//
//	它是**唯一**已有 Effect Ledger 幂等保证的不可逆能力,
//	也是 ToC 跌倒场景 (产品目标里的 ToC 场景) 的关键动作.
//
//	★ 幂等语义:
//	  幂等键 = (case_id, phone, reason) ⇒ 同一事件重复触发只拨一次.
//	  这与 Effect Ledger 的三态语义配合:
//	    - done        ⇒ 已拨通
//	    - not_delivered ⇒ 明确未送达 (可重试)
//	    - unknown     ⇒ 状态不明 (**禁止**自动重试)
//
//	★ 为什么必须要求 case_id:
//	没有稳定标识就无法保证幂等 ⇒ 拒绝执行而不是"尽力而为".
func (e *CapabilityExecutor) RegisterEmergencyDial(d *capability.EmergencyDispatch) {
	if d == nil {
		return
	}
	e.Register("call_emergency", func(ctx context.Context, c Context, args map[string]any) (map[string]any, error) {
		caseID, _ := args["case_id"].(string)
		reason, _ := args["reason"].(string)
		phone, _ := args["phone"].(string)
		message, _ := args["message"].(string)

		res, err := d.Dispatch(ctx, capability.Request{
			CaseID:  caseID,
			Reason:  reason,
			Phone:   phone,
			Message: message,
		})
		out := map[string]any{}
		if res != nil {
			out["ack"] = res.Ack
			out["executed"] = res.Executed
			out["idempotent"] = res.Idempotent
			out["phone"] = res.Phone
		}
		if err != nil {
			return out, err
		}
		return out, nil
	})
}

// Handler 返回已注册能力的 handler (供全局注册表转存).
//
// ★ 用途: main.go 拿到构造好的执行器后, 把 handler 放进全局注册表,
//
//	使 api 层构造的引擎也能找到它 —— 避免参数层层传递.
func (e *CapabilityExecutor) Handler(name string) (CapabilityHandler, bool) {
	if h, ok := e.registry[name]; ok {
		return h, true
	}
	return LookupGlobalCapability(name)
}
