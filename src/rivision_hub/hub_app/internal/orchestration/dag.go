/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    dag.go
 * @Brief     :    Recipe DAG 引擎 —— 确定性拓扑调度 + 条件 + 重试 + 超时 + 并行网关.
 * @History   :
 *    2026-10-28 Initial: Phase 2
 *------------------------------------------------------------------------------
 */

package orchestration

import (
	"context"
	"fmt"
	"regexp"
	"sort"
	"strings"

	"github.com/rivision/rivision_hub/hub_app/internal/scope"
)

// ── DAG 图结构 ────────────────────────────────────────────────────────────

// Graph 是 Recipe steps 的有向无环图 (机器可执行面).
type Graph struct {
	// Steps 按 step_key 索引.
	Steps map[string]*RecipeStep
	// Order 是拓扑序 (确定性: 同层按 step_key 字典序).
	Order []string
	// Deps[step] 列出 step 的前置依赖.
	Deps map[string][]string
	// Reverse[step] 列出依赖 step 的后继.
	Reverse map[string][]string
	// Roots 是无依赖的节点 (入口).
	Roots []string
	// Leaks 是"依赖了不存在的 step"的节点 (悬空依赖).
	Leaks []string
}

// BuildGraph 从 Recipe 的 steps 构建 DAG.
//
// 失败情形 (返回 error):
//   - step_key 重复
//   - 存在环
//
// 悬空依赖 (depends_on 指向不存在的 step) **不**返回 error, 而是记录到
// Graph.Leaks —— 因为契约 §6.3 的 validate 端点把它当**错误**报出,
// 但引擎运行时应当**跳过**该依赖并继续跑可运行的分支 (避免一个笔误
// 让整条流程全废). 调用方 (validate API) 负责把 Leaks 升级为错误.
func BuildGraph(steps []RecipeStep) (*Graph, error) {
	g := &Graph{
		Steps:   make(map[string]*RecipeStep, len(steps)),
		Deps:    make(map[string][]string, len(steps)),
		Reverse: make(map[string][]string, len(steps)),
	}
	// 1) 索引 + 查重.
	for i := range steps {
		s := steps[i]
		if s.ID == "" {
			return nil, fmt.Errorf("orchestration: step at index %d has empty id", i)
		}
		if _, dup := g.Steps[s.ID]; dup {
			return nil, fmt.Errorf("orchestration: duplicate step id %q", s.ID)
		}
		g.Steps[s.ID] = &s
		g.Deps[s.ID] = append([]string(nil), s.DependsOn...)
	}
	// 2) 反向边 + 悬空依赖检测.
	for id, deps := range g.Deps {
		for _, d := range deps {
			if _, ok := g.Steps[d]; !ok {
				g.Leaks = append(g.Leaks, id)
				continue
			}
			g.Reverse[d] = append(g.Reverse[d], id)
		}
	}
	// 排序保证确定性 (map 迭代顺序随机 ⇒ 结果不可复现).
	sort.Strings(g.Leaks)
	for k := range g.Reverse {
		sort.Strings(g.Reverse[k])
	}
	// 3) 拓扑排序 (Kahn) —— 同时检测环.
	indeg := make(map[string]int, len(g.Steps))
	for id, deps := range g.Deps {
		// 只统计**存在**的依赖 (悬空依赖不计入入度, 否则永远排不出来).
		n := 0
		for _, d := range deps {
			if _, ok := g.Steps[d]; ok {
				n++
			}
		}
		indeg[id] = n
	}
	// 入口 = 入度 0.
	var queue []string
	for id, d := range indeg {
		if d == 0 {
			queue = append(queue, id)
		}
	}
	sort.Strings(queue)
	g.Roots = append([]string(nil), queue...)

	for len(queue) > 0 {
		id := queue[0]
		queue = queue[1:]
		g.Order = append(g.Order, id)
		for _, nxt := range g.Reverse[id] {
			indeg[nxt]--
			if indeg[nxt] == 0 {
				queue = append(queue, nxt)
			}
		}
	}
	// 4) 环检测: 拓扑序长度 < 节点数 ⇒ 有环.
	if len(g.Order) != len(g.Steps) {
		var cyclic []string
		for id := range g.Steps {
			found := false
			for _, o := range g.Order {
				if o == id {
					found = true
					break
				}
			}
			if !found {
				cyclic = append(cyclic, id)
			}
		}
		sort.Strings(cyclic)
		return nil, fmt.Errorf("orchestration: cycle detected involving steps: %s",
			strings.Join(cyclic, ", "))
	}
	return g, nil
}

// requiresSOPStep 判断某个机器步骤是否**必须**有对应的 SOP 步骤.
//
// ★ 为什么控制流步骤豁免:
//
//	condition / parallel / wait 是**编排控制流**, 不是"人要做的操作".
//	用户不需要 (也无法) 对一个条件分支做人工操作.
//	若要求它们也有 SOP 步骤, 每个 Recipe 都得为 DAG 节点编造一个人读步骤 ——
//	那是噪音, 反而降低了 SOP 的可读性.
//
//	★ 反过来, 真正"有人参与"的步骤 (agent / human / notify / capability)
//	  必须有人读说明:
//	  - agent: 系统会调用某个 agent —— 用户要知道系统在干什么;
//	  - human: 人工审批 —— 绝对必须有说明 (否则用户不知道要批什么);
//	  - notify: 通知 —— 用户要知道会收到什么;
//	  - capability: 原子能力 (如拨号) —— 不可逆副作用, 必须说明.
func requiresSOPStep(k RecipeStepKind) bool {
	switch k {
	case StepAgent, StepHuman, StepNotify, StepCapability:
		return true
	default:
		return false
	}
}

// Validate 做静态校验 (契约 §6.3 `POST /api/v1/recipes/validate`).
type ValidationError struct {
	Path    string `json:"path"`
	Code    string `json:"code"`
	Message string `json:"message"`
}

// ValidationWarning 是非致命问题.
type ValidationWarning struct {
	Path    string `json:"path"`
	Code    string `json:"code"`
	Message string `json:"message"`
}

// GraphNode 是给前端画布用的节点描述.
type GraphNode struct {
	ID     string `json:"id"`
	Kind   string `json:"kind"`
	Status string `json:"status"`
}

// GraphEdge 是给前端画布用的连线.
type GraphEdge struct {
	From string `json:"from"`
	To   string `json:"to"`
}

// ValidationResult 是 validate 端点的响应 (契约 §6.3).
type ValidationResult struct {
	Valid    bool                `json:"valid"`
	Errors   []ValidationError   `json:"errors"`
	Warnings []ValidationWarning `json:"warnings"`
	Graph    struct {
		Nodes []GraphNode `json:"nodes"`
		Edges []GraphEdge `json:"edges"`
	} `json:"graph"`
	Cycles []string `json:"cycles"`
}

// Validate 校验 Recipe 的 DAG 与输入覆盖.
//
// 校验项 (对应契约 §6.3 示例):
//   - UNDEFINED_INPUT: 引用了未声明的输入
//   - UNKNOWN_STEP_REF: 引用了不存在的 step
//   - DANGLING_DEPENDENCY: depends_on 指向不存在的 step
//   - NO_DEPENDS: 步骤无依赖且非入口 (可能不可达)
//   - MISSING_REQUIRED_INPUT: 必填输入没有任何来源
//   - CYCLE: 存在环
func Validate(r *Recipe) *ValidationResult {
	res := &ValidationResult{
		Errors:   []ValidationError{},
		Warnings: []ValidationWarning{},
		Cycles:   []string{},
	}

	// 1) 图结构.
	g, err := BuildGraph(r.Steps)
	if err != nil {
		// 环: 从错误信息里抽出步骤名.
		msg := err.Error()
		res.Cycles = append(res.Cycles, strings.Split(msg, ": ")[len(strings.Split(msg, ": "))-1])
		res.Errors = append(res.Errors, ValidationError{
			Path: "steps", Code: "CYCLE", Message: msg,
		})
		res.Valid = false
		return res
	}

	// 2) 悬空依赖.
	for _, id := range g.Leaks {
		res.Errors = append(res.Errors, ValidationError{
			Path:    "steps." + id + ".depends_on",
			Code:    "DANGLING_DEPENDENCY",
			Message: fmt.Sprintf("步骤 %s 依赖了不存在的步骤", id),
		})
	}

	// 3) 输入声明集合.
	declared := make(map[string]RecipeInput, len(r.Inputs))
	for _, in := range r.Inputs {
		declared[in.Key] = in
	}
	// step 输出名 (作为 {{steps.s1.output.yyy}} 的可引用空间).
	stepOutputs := make(map[string]bool, len(r.Steps))
	for _, s := range r.Steps {
		stepOutputs[s.ID] = true
	}

	// 4) 逐 step 校验 args 引用.
	for _, s := range r.Steps {
		for argKey, tmpl := range s.Args {
			for _, ref := range parseTemplateRefs(tmpl) {
				switch ref.kind {
				case "input":
					if _, ok := declared[ref.path]; !ok {
						res.Errors = append(res.Errors, ValidationError{
							Path:    fmt.Sprintf("steps.%s.args.%s", s.ID, argKey),
							Code:    "UNDEFINED_INPUT",
							Message: fmt.Sprintf("引用了未声明的输入 %s", ref.path),
						})
					}
				case "steps":
					// 引用格式: steps.<step_id>.<...>
					if !stepOutputs[ref.path] {
						res.Errors = append(res.Errors, ValidationError{
							Path:    fmt.Sprintf("steps.%s.args.%s", s.ID, argKey),
							Code:    "UNKNOWN_STEP_REF",
							Message: fmt.Sprintf("引用了不存在的步骤 %s", ref.path),
						})
					}
				}
			}
		}
		// 5) agent kind 必须有 agent_name.
		if s.Kind == StepAgent && s.AgentName == "" {
			res.Errors = append(res.Errors, ValidationError{
				Path:    "steps." + s.ID + ".agent_name",
				Code:    "MISSING_AGENT_NAME",
				Message: "kind=agent 的步骤必须指定 agent_name",
			})
		}
		// 6) 无依赖且非入口 ⇒ 可能是孤岛.
		if len(s.DependsOn) == 0 && len(g.Roots) > 1 {
			// 只有当它不在 roots 里时才是孤岛.
			inRoot := false
			for _, r := range g.Roots {
				if r == s.ID {
					inRoot = true
					break
				}
			}
			if !inRoot {
				res.Warnings = append(res.Warnings, ValidationWarning{
					Path:    "steps." + s.ID,
					Code:    "NO_DEPENDS",
					Message: "步骤无依赖且非入口，可能不可达",
				})
			}
		}
	}

	// 7) 必填输入必须有来源 (inferred 的可由编译器补, 不算缺).
	for _, in := range r.Inputs {
		if !in.Required {
			continue
		}
		covered := false
		for _, s := range r.Steps {
			for _, tmpl := range s.Args {
				for _, ref := range parseTemplateRefs(tmpl) {
					if ref.kind == "input" && ref.path == in.Key {
						covered = true
					}
				}
			}
		}
		if !covered {
			res.Warnings = append(res.Warnings, ValidationWarning{
				Path:    "inputs." + in.Key,
				Code:    "MISSING_REQUIRED_INPUT",
				Message: fmt.Sprintf("必填输入 %s 未被任何步骤使用", in.Key),
			})
		}
	}

	// 8) 输出声明的引用检查.
	for _, o := range r.Outputs {
		for _, ref := range parseTemplateRefs(o.From) {
			if ref.kind == "input" {
				if _, ok := declared[ref.path]; !ok {
					res.Errors = append(res.Errors, ValidationError{
						Path:    "outputs." + o.Key,
						Code:    "UNDEFINED_INPUT",
						Message: fmt.Sprintf("引用了未声明的输入 %s", ref.path),
					})
				}
			}
			if ref.kind == "steps" && !stepOutputs[ref.path] {
				res.Errors = append(res.Errors, ValidationError{
					Path:    "outputs." + o.Key,
					Code:    "UNKNOWN_STEP_REF",
					Message: fmt.Sprintf("引用了不存在的步骤 %s", ref.path),
				})
			}
		}
	}

	// 9) ★ v2.0 WP7: SOP 满射检查 (机器步骤 ⇒ 必须有人读步骤).
	//
	//	不变量: ∀ machine step s, ∃ SOP step φ: φ.LinkedStepID = s.ID
	//
	//	★ 为什么这需要**区分两种情况**:
	//
	//	  情况一: Recipe **完全没有** SOP (SOP.Steps 为空).
	//	    ⇒ 这是合法的 "机器专用 Recipe" (只被 API/自动化调用, 不面向人).
	//	    ⇒ 只给 Warning, 不阻断.
	//
	//	  情况二: Recipe **有** SOP, 但没覆盖全部机器步骤.
	//	    ⇒ 用户看到的操作流程**少了一步** ——
	//	      用户按 SOP 操作却漏掉了系统实际做的事.
	//	    ⇒ 这是**错误的信息** ⇒ 判为 Error.
	//
	//	⇒ 判据: "声明了 SOP 就必须完整" (有则必须全).
	{
		// SOP 侧: 收集被引用的 step ID.
		covered := make(map[string]bool, len(r.SOP.Steps))
		hasSOP := len(r.SOP.Steps) > 0
		for _, sp := range r.SOP.Steps {
			if sp.LinkedStepID == "" {
				res.Warnings = append(res.Warnings, ValidationWarning{
					Path:    fmt.Sprintf("sop.steps.%d", sp.No),
					Code:    "SOP_STEP_UNLINKED",
					Message: "SOP 步骤未关联到任何机器步骤 (linked_step_id 为空)",
				})
				continue
			}
			if !stepOutputs[sp.LinkedStepID] {
				res.Errors = append(res.Errors, ValidationError{
					Path:    fmt.Sprintf("sop.steps.%d.linked_step_id", sp.No),
					Code:    "SOP_DANGLING_LINK",
					Message: fmt.Sprintf("SOP 步骤关联了不存在的机器步骤 %s", sp.LinkedStepID),
				})
				continue
			}
			covered[sp.LinkedStepID] = true
		}

		if !hasSOP {
			// 情况一: 没有 SOP ⇒ 只警告 (机器专用 Recipe 是合法的).
			res.Warnings = append(res.Warnings, ValidationWarning{
				Path:    "sop",
				Code:    "SOP_MISSING",
				Message: "Recipe 未提供 SOP —— 面向普通用户的流程不可用 (目标 3: 告诉他操作流程)",
			})
		} else {
			// 情况二: 有 SOP ⇒ 必须覆盖全部"有人参与"的机器步骤.
			//
			// ★ 例外: condition / parallel 这类**控制流**步骤不是"人要做的事",
			//   它们没有对应的人工操作 ⇒ 不要求 SOP 覆盖.
			//   (否则每个 Recipe 都得为 DAG 节点编造一个人读步骤, 那是噪音.)
			for _, s := range r.Steps {
				if !requiresSOPStep(s.Kind) {
					continue
				}
				if !covered[s.ID] {
					res.Errors = append(res.Errors, ValidationError{
						Path:    fmt.Sprintf("steps.%s", s.ID),
						Code:    "SOP_STEP_MISSING",
						Message: fmt.Sprintf("机器步骤 %s 没有对应的 SOP 步骤 (用户看不到这一步)", s.ID),
					})
				}
			}
		}
	}

	// 10) 填充图结构 (供前端画布).
	for _, id := range g.Order {
		s := g.Steps[id]
		status := "ok"
		res.Graph.Nodes = append(res.Graph.Nodes, GraphNode{
			ID: id, Kind: string(s.Kind), Status: status,
		})
	}
	for _, id := range g.Order {
		for _, d := range g.Deps[id] {
			if _, ok := g.Steps[d]; !ok {
				continue
			}
			res.Graph.Edges = append(res.Graph.Edges, GraphEdge{From: d, To: id})
		}
	}

	res.Valid = len(res.Errors) == 0
	return res
}

// Layers 把拓扑序切成"层": 同层步骤互相无依赖 ⇒ 可并发执行.
//
// 分层算法: 反复取出所有"依赖已全部落在更早层"的节点.
//
// ★ 为什么要分层而不是直接并发跑拓扑序:
//
//	拓扑序只是"先后"关系, 不保证"无依赖关系".
//	例: s1 → s2, s1 → s3, s4 (无依赖). 拓扑序可能是 [s1,s4,s2,s3],
//	若逐个并发跑, s4 会与 s2/s3 同时执行 —— 但 s4 与 s2/s3 无依赖, 这是对的;
//	问题在于 s2/s3 之间也无依赖, 应当并发.
//	分层能给出**最大并发度**, 且保证依赖严格先于被依赖者.
func (g *Graph) Layers() [][]string {
	// 每个节点的最深层次 = max(依赖节点的层次) + 1.
	depth := make(map[string]int, len(g.Steps))
	maxDepth := 0
	for _, id := range g.Order {
		d := 0
		for _, dep := range g.Deps[id] {
			if _, ok := g.Steps[dep]; !ok {
				continue // 悬空依赖忽略
			}
			if dd, ok := depth[dep]; ok && dd+1 > d {
				d = dd + 1
			}
		}
		depth[id] = d
		if d > maxDepth {
			maxDepth = d
		}
	}
	layers := make([][]string, maxDepth+1)
	for _, id := range g.Order {
		d := depth[id]
		layers[d] = append(layers[d], id)
	}
	// 每层内按 step_id 排序 ⇒ 执行顺序确定性.
	for i := range layers {
		sort.Strings(layers[i])
	}
	return layers
}

// templateRef 是模板引用 {{...}} 的解析结果.
type templateRef struct {
	kind string // "input" | "steps"
	path string // input: key; steps: step_id
	// rest 是 steps 引用的剩余路径 (如 "output.answer" → 字段 "answer").
	// input 引用不用此字段.
	rest string
	// body 是 {{}} 内的原始文本 (用于精确重建引用).
	body string
}

// parseTemplateRefs 解析 "{{input.camera_id}}" / "{{steps.s1.output.answer}}".
//
// 格式: {{input.<key>}} 或 {{steps.<step_id>.<rest>}}.
// 未知前缀 (如 {{now}}) 返回空 (调用方自行处理).
func parseTemplateRefs(tmpl string) []templateRef {
	var out []templateRef
	rest := tmpl
	for {
		i := strings.Index(rest, "{{")
		if i < 0 {
			return out
		}
		j := strings.Index(rest[i:], "}}")
		if j < 0 {
			return out
		}
		body := strings.TrimSpace(rest[i+2 : i+j])
		rest = rest[i+j+2:]

		switch {
		case strings.HasPrefix(body, "input."):
			out = append(out, templateRef{kind: "input", path: body[len("input."):], body: body})
		case strings.HasPrefix(body, "steps."):
			// steps.<step_id>.<rest> ⇒ step_id 是第一段, rest 保留余下.
			seg := body[len("steps."):]
			remainder := ""
			if k := strings.Index(seg, "."); k > 0 {
				remainder = seg[k+1:]
				seg = seg[:k]
			}
			out = append(out, templateRef{kind: "steps", path: seg, rest: remainder, body: body})
		}
	}
}

// ResolveTemplate 把模板字符串解析为具体值.
//
// 解析规则:
//   - 整个字符串是单个 {{...}} ⇒ 返回该引用的**原始类型** (不是字符串)
//     (否则 camera_id[] 会被变成字符串, 破坏下游参数类型).
//   - 字符串内嵌多个引用 ⇒ 字符串插值.
//   - 引用不存在 ⇒ 保留原文 (不报错) —— 由 validate 端点负责报错.
func ResolveTemplate(tmpl string, inputs map[string]any, stepOutputs map[string]any) any {
	refs := parseTemplateRefs(tmpl)
	if len(refs) == 0 {
		return tmpl
	}
	// 单个引用且**占满整个字符串** ⇒ 保留原类型.
	//
	// ★ 为什么必须检查"占满" (2026-10-28 单测暴露):
	//	只数 "{{" 个数是不够的 —— "你好，{{input.name}}，请确认"
	//	恰好也只有一个 "{{", 但它是插值不是单引用.
	//	若误判为单引用, 会直接返回 "张三" 而丢掉环绕文本.
	if len(refs) == 1 && strings.Count(tmpl, "{{") == 1 {
		pat := regexp.MustCompile(`\{\{\s*` + regexp.QuoteMeta(refs[0].raw()) + `\s*\}\}`)
		if loc := pat.FindStringIndex(tmpl); loc != nil {
			before := strings.TrimSpace(tmpl[:loc[0]])
			after := strings.TrimSpace(tmpl[loc[1]:])
			if before == "" && after == "" {
				if v, ok := lookupRef(refs[0], inputs, stepOutputs); ok {
					return v
				}
				return tmpl
			}
		}
	}
	// 插值: 对每个已解析的 ref, 精确替换其原文 (含原始空白变体).
	//
	// ★ 为什么不用全局正则替换:
	//	未知引用 (如 {{now}}) 必须保留 (由 validate 端点报错),
	//	全局替换会把它们一并改掉.
	//
	// ★ 为什么用正则精确匹配单个 ref 的 body:
	//	body 里可能有空格变体 ({{input.name}} vs {{ input.name }}),
	//	而模板原文的空白与 parse 时 Trim 后的 body 不一致.
	//	用正则 `\{\{\s*body\s*\}\}` 匹配该 ref 的全部空白变体.
	out := tmpl
	for _, ref := range refs {
		v, ok := lookupRef(ref, inputs, stepOutputs)
		if !ok {
			continue
		}
		pat := regexp.MustCompile(`\{\{\s*` + regexp.QuoteMeta(ref.raw()) + `\s*\}\}`)
		out = pat.ReplaceAllLiteralString(out, toString(v))
	}
	return out
}

// raw 还原模板引用文本.
func (t templateRef) raw() string { return t.body }

// lookupRef 解析单个引用.
func lookupRef(ref templateRef, inputs map[string]any, stepOutputs map[string]any) (any, bool) {
	switch ref.kind {
	case "input":
		v, ok := inputs[ref.path]
		return v, ok
	case "steps":
		raw, ok := stepOutputs[ref.path]
		if !ok {
			return nil, false
		}
		outs, ok := raw.(map[string]any)
		if !ok {
			return nil, false
		}
		// steps.<id>.<rest>: rest 形如 "output.answer" 或直接 "answer".
		// 逐段下钻, 缺失则返回 false (调用方保留原文).
		//
		// ★ 输出有两种形状, 必须都支持 (2026-10-28 线上实测暴露):
		//
		//	(A) LangGraph 风格 —— 步骤输出是 {"output": {...}, ...}:
		//	    {{steps.s1.output.answer}} ⇒ outs["output"]["answer"]
		//
		//	(B) 扁平风格 (AgentRegistryRunner 的真实输出) ——
		//	    {"data": {...}, "text": "...", "events": [...]}, **没有** output 层:
		//	    {{steps.s1.output.text}} ⇒ outs["text"]
		//
		//	为什么必须支持 (B):
		//	  引擎的步骤输出来自 AgentRegistryRunner, 它把 Agent 的
		//	  data/text 事件**扁平合并**进输出 map (没有 output 包装).
		//	  线上实测: 按 (A) 解析 ⇒ 永远找不到 ⇒ 模板原样透传给 Agent
		//	  ⇒ Agent 收到字面量 "{{steps.s1.output.text}}" 而非真实结果.
		//
		//	判定: 若 outs 里有 "output" 且它是 map ⇒ 形状 (A);
		//	      否则 ⇒ 形状 (B), 直接把 outs 当容器.
		if ref.rest == "" {
			return outs, true
		}
		seg := strings.Split(ref.rest, ".")

		// 形状 (A) 判定.
		outputMap, hasOutput := outs["output"].(map[string]any)

		var cur any
		switch {
		case hasOutput:
			if seg[0] == "output" {
				// 显式 output 前缀: 从 outs 顶层逐段下钻 (天然经过 output 键).
				cur = any(outs)
			} else {
				// 简写: 直接进入 output 子 map.
				cur = any(outputMap)
			}
		default:
			// 形状 (B): 扁平输出. 若带 output 前缀则**剥掉**它.
			if seg[0] == "output" {
				seg = seg[1:]
				if len(seg) == 0 {
					return outs, true
				}
			}
			cur = any(outs)
		}
		// 逐段下钻.
		for _, s := range seg {
			m, ok := cur.(map[string]any)
			if !ok {
				return nil, false
			}
			cur, ok = m[s]
			if !ok {
				return nil, false
			}
		}
		return cur, true
	}
	return nil, false
}

// toString 把任意值转成字符串 (用于插值).
func toString(v any) string {
	switch t := v.(type) {
	case string:
		return t
	case fmt.Stringer:
		return t.String()
	default:
		return fmt.Sprintf("%v", v)
	}
}

// ResolveArgs 解析一个 step 的全部 args.
//
// ★ v2.0 (审计断点 F3 的结构性修复): 传入 scope, 由本函数**统一**注入范围类参数.
//
//	为什么是这里而不是在每个 Agent 里各写一遍:
//	  - Agent 有 19 个, 每个都自己解析范围 ⇒ 19 条可能出错的路径;
//	  - 在这里注入 ⇒ 范围参数只有一条来源, 且对所有 Agent 一致.
//	  - "过滤参数被静默丢弃"这一失效模式在此**语法上不可达**.
//
//	覆盖规则:
//	  1) 若 step.Args 显式声明了 camera_ids / time_range, 用模板解析结果
//	     (Recipe 作者可以进一步**收窄**范围, 但不能放宽);
//	  2) 否则用 scope 的值;
//	  3) 两者都没有 ⇒ 不注入 (由调用方决定是否拒绝执行).
//
//	★ 不变式 I-SCOPE 在此**强制**:
//	  实参里的范围不得比 scope 更宽 ⇒ 用 scope.BuildScopedArgs 统一收窄.
//	  收窄而不是报错: Recipe 写错一个摄像头 ID 不该让链路崩,
//	  而"放宽"是安全问题 ⇒ 收紧是 fail-safe.
func ResolveArgs(step *RecipeStep, inputs map[string]any, stepOutputs map[string]any, sc scope.Scope) map[string]any {
	extra := make(map[string]any, len(step.Args))
	for k, tmpl := range step.Args {
		extra[k] = ResolveTemplate(tmpl, inputs, stepOutputs)
	}
	return scope.BuildScopedArgs(sc, extra)
}

// contextRef 是 context.Context 的最小包装 (供 Context 接口用).
type contextRef struct {
	context.Context
	taskID string
	// sc 是本次执行的声明范围 (v2.0 WP0).
	//
	// ★ 范围随 Context 下发, 使执行器**只能**从声明范围取过滤条件.
	sc   scope.Scope
	user string
	ckpt func(event, stepID string, state map[string]any) error
}

func (c *contextRef) Checkpoint(event, stepID string, state map[string]any) error {
	if c.ckpt == nil {
		return nil
	}
	return c.ckpt(event, stepID, state)
}

func (c *contextRef) TaskID() string { return c.taskID }

// Scope 实现 Context 接口 (v2.0 WP0).
func (c *contextRef) Scope() scope.Scope { return c.sc }

// UserID 实现 Context 接口 (v2.0 WP0).
func (c *contextRef) UserID() string { return c.user }
