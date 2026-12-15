/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    engine.go
 * @Brief     :    编排引擎 —— 驱动 Recipe DAG, 处理条件/重试/超时/并行/HITL/补偿.
 * @History   :
 *    2026-10-28 Initial: Phase 2
 *------------------------------------------------------------------------------
 */

package orchestration

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"sync"
	"time"
)

// ── 错误类型 ──────────────────────────────────────────────────────────────

// ErrTaskPaused 表示任务因 HITL 挂起 (非失败).
var ErrTaskPaused = errors.New("orchestration: task paused awaiting human approval")

// ErrStepFailed 表示某步骤最终失败.
var ErrStepFailed = errors.New("orchestration: step failed")

// ErrCancelled 表示任务被取消.
var ErrCancelled = errors.New("orchestration: task cancelled")

// ErrBudgetExceeded 表示执行超出声明的资源上界.
//
// ★ 语义: 这是**显式失败**, 不是"部分成功".
//
//	静默截断会让上层以为流程跑完了 —— 那是审计里反复出现的
//	"状态全绿但语义错误"类缺陷.
var ErrBudgetExceeded = errors.New("orchestration: execution budget exceeded")

// ── 执行器接口 ────────────────────────────────────────────────────────────

// StepExecutor 执行单个步骤.
//
// 返回的 output map 会进入 stepOutputs, 供后续步骤用 {{steps.sX.output.yyy}} 引用.
type StepExecutor interface {
	Execute(ctx Context, step *RecipeStep, args map[string]any) (map[string]any, error)
}

// StepExecutorFunc 是 StepExecutor 的函数式实现.
type StepExecutorFunc func(ctx Context, step *RecipeStep, args map[string]any) (map[string]any, error)

// Execute 实现 StepExecutor.
func (f StepExecutorFunc) Execute(ctx Context, step *RecipeStep, args map[string]any) (map[string]any, error) {
	return f(ctx, step, args)
}

// ConditionEvaluator 求值 CEL 条件.
//
// 返回 true 表示条件命中 (执行该步).
type ConditionEvaluator func(ctx context.Context, expr string, env map[string]any) (bool, error)

// CompensatorRegistry 解析补偿动作名 → Compensator.
type CompensatorRegistry interface {
	Get(action string) (Compensator, bool)
}

// CompensatorMap 是基于 map 的 CompensatorRegistry.
type CompensatorMap map[string]Compensator

// Get 实现 CompensatorRegistry.
func (m CompensatorMap) Get(action string) (Compensator, bool) {
	c, ok := m[action]
	return c, ok
}

// ── 引擎 ──────────────────────────────────────────────────────────────────

// Engine 是 Recipe DAG 的执行引擎.
type Engine struct {
	executor   StepExecutor
	conditions ConditionEvaluator
	comps      CompensatorRegistry
	logger     *slog.Logger
	now        NowFunc

	// store 持久化 (可选; nil ⇒ 纯内存运行, 不写 checkpoint/审批).
	store Store
}

// EngineConfig 是 Engine 的构造参数.
type EngineConfig struct {
	Executor   StepExecutor
	Conditions ConditionEvaluator
	// Comps 解析补偿动作 (nil ⇒ 无补偿能力).
	Comps CompensatorRegistry
	// Store 持久化 (nil ⇒ 不落库).
	Store  Store
	Logger *slog.Logger
	// Now 时钟 (nil ⇒ time.Now).
	Now NowFunc
}

// NewEngine 创建引擎.
func NewEngine(cfg EngineConfig) *Engine {
	e := &Engine{
		executor:   cfg.Executor,
		conditions: cfg.Conditions,
		comps:      cfg.Comps,
		store:      cfg.Store,
		logger:     cfg.Logger,
		now:        cfg.Now,
	}
	if e.logger == nil {
		e.logger = slog.Default()
	}
	if e.now == nil {
		e.now = time.Now
	}
	return e
}

// RunResult 是一次执行的结果.
type RunResult struct {
	TaskID string `json:"task_id"`
	// Status 是最终任务状态.
	Status TaskStatus `json:"status"`
	// Outputs 是 Recipe 声明的输出 (已解析).
	Outputs map[string]any `json:"outputs"`
	// Error 是失败原因 (非空时 Status=failed).
	Error string `json:"error"`
	// PausedStep 是挂起的步骤 (HITL).
	PausedStep string `json:"paused_step"`
	// Approval 是 HITL 生成的待审批单 (非 nil 时任务挂起).
	Approval *TaskApproval `json:"approval,omitempty"`
	// StepRuns 是逐步执行明细.
	StepRuns []TaskStepRun `json:"step_runs"`
	// Compensations 是本次产生的补偿台账记录.
	Compensations []Compensation `json:"compensations"`
	// DurationMs 耗时.
	DurationMs int64 `json:"duration_ms"`
}

// RunState 是引擎的内部可变状态 (可被 checkpoint 持久化).
type RunState struct {
	// StepOutputs 是各步骤的输出 (供后续引用).
	//
	// ★ 类型必须是 map[string]any (而不是 map[string]map[string]any):
	//	Go 的类型断言是**精确匹配** —— map[string]map[string]any 存进 any
	//	后, 再断言 map[string]any 会失败 (二者是不同类型).
	//	(2026-10-28 单测暴露: 全部模板引用解析失败, 返回原文.)
	StepOutputs map[string]any `json:"step_outputs"`
	// Done 是已成功完成的步骤.
	Done map[string]bool `json:"done"`
	// Failed 是已失败但被容错的步骤.
	Failed map[string]bool `json:"failed"`
	// Skipped 是被条件跳过或依赖失败的步骤.
	Skipped map[string]bool `json:"skipped"`
	// CompSeq 是补偿台账的序号 (逆序补偿用).
	CompSeq int `json:"comp_seq"`
}

// newRunState 创建空状态.
func newRunState() *RunState {
	return &RunState{
		StepOutputs: map[string]any{},
		Done:        map[string]bool{},
		Failed:      map[string]bool{},
		Skipped:     map[string]bool{},
	}
}

// Resume 从持久化的 checkpoint 恢复 Task.
//
// ★ 为什么必须显式提供 Resume 而不是直接调 Run(nil):
//
//	Run(nil) 会从**零状态**开始 —— 已完成的步骤会被重跑.
//	对于"查事件 → 生成报告 → 人工确认"这类流程, 重跑意味着:
//	  1. 重复调用 LLM (成本翻倍);
//	  2. 重复的副作用 (如已发出的通知);
//
//	Resume 从 store 里 LoadRunState, 恢复 Done/Skipped/Failed/StepOutputs,
//	于是已完成的步骤被跳过, 只跑没跑的部分.
//
// ★ 审批语义:
//
//	如果上一次是因为 HITL 挂起, 且该 human 步的审批已通过,
//	Run 内部会检测到并把该步标记为 done ⇒ 继续跑后续步骤.
func (e *Engine) Resume(ctx context.Context, task *Task, recipe *Recipe) (*RunResult, error) {
	var state *RunState
	if e.store != nil {
		loaded, err := e.store.LoadRunState(ctx, task.ID)
		if err != nil {
			e.logger.Warn("load run state failed; restarting from scratch",
				"task_id", task.ID, "error", err)
		} else {
			state = loaded
		}
	}
	if state == nil {
		state = newRunState()
	}
	// 追加一条 resume checkpoint (审计: 谁在什么时候恢复了任务).
	e.persistCheckpoint(ctx, task, "", CkptResume, map[string]any{
		"done": len(state.Done), "skipped": len(state.Skipped),
	})
	return e.Run(ctx, task, recipe, state)
}

// Run 驱动一个 Recipe 走完 (或在 HITL 处挂起).
//
// ★ 执行模型 (确定性拓扑调度):
//
//	按拓扑序遍历; 每个步骤在其**全部依赖**完成后执行.
//	同一"层"的步骤 (依赖集合相同) 视为并行 ⇒ 并发执行.
//
//	为什么不用"工作流引擎"式的队列驱动:
//	  队列驱动需要额外的调度器线程与状态机, 且**恢复**语义复杂.
//	  拓扑序 + 依赖判定足以表达契约的全部 step kind, 且天然可恢复
//	  (从 checkpoint 恢复 = 用持久化的 RunState 跳过已完成的步骤).
//
// ★ HITL 语义:
//
//	kind=human 的步骤**不执行**, 而是生成 TaskApproval 并把任务置为
//	waiting_human. 任务**不结束** —— 审批通过后由 Resume 继续.
//	这与"步骤失败"是不同的事: 失败是终态 error, HITL 是可恢复的挂起.
func (e *Engine) Run(ctx context.Context, task *Task, recipe *Recipe, state *RunState) (*RunResult, error) {
	if state == nil {
		state = newRunState()
	}
	if state.StepOutputs == nil {
		state.StepOutputs = map[string]any{}
	}
	if state.Done == nil {
		state.Done = map[string]bool{}
	}
	if state.Failed == nil {
		state.Failed = map[string]bool{}
	}
	if state.Skipped == nil {
		state.Skipped = map[string]bool{}
	}

	start := time.Now()
	res := &RunResult{
		TaskID:        task.ID,
		Outputs:       map[string]any{},
		StepRuns:      []TaskStepRun{},
		Compensations: []Compensation{},
	}

	g, err := BuildGraph(recipe.Steps)
	if err != nil {
		res.Status = TaskFailed
		res.Error = err.Error()
		return res, err
	}

	// ★ 补偿台账: 记录本次执行中产生的不可逆副作用.
	//
	// 为什么用 defer: 即使流程中途失败/HITL 挂起, 已发生的副作用
	// 也必须登记 —— 否则崩溃后无法知道"哪些东西需要撤销".
	var comps []Compensation
	defer func() {
		res.Compensations = comps
	}()

	// ★ v2.0 (WP3): 预算闸门.
	//
	//	为什么必须有全局预算 (而不只是 step.TimeoutMs):
	//	  step 级 timeout 只管"单步别卡死"; 它管不住"步数很多 × 每步都不超时"
	//	  的整体失控. 一句话触发的流程必须有总额上界.
	//
	//	为什么超限必须**失败**而不是静默截断:
	//	  静默截断会产生"看起来成功但少跑了步骤"的结果 ——
	//	  那正是审计断点 F3 那类静默语义缺陷的重演.
	budget := task.Budget
	if budget.MaxSteps <= 0 || budget.WallClockMs <= 0 {
		budget = DefaultBudget()
	}
	deadline := start.Add(time.Duration(budget.WallClockMs) * time.Millisecond)
	executed := 0

	// 逐层执行.
	for _, layer := range g.Layers() {
		// 取消检查.
		select {
		case <-ctx.Done():
			res.Status = TaskCancelled
			res.Error = ctx.Err().Error()
			return res, ctx.Err()
		default:
		}

		// ★ 预算闸门 1: 全局墙钟.
		if time.Now().After(deadline) {
			res.Status = TaskFailed
			res.Error = fmt.Sprintf("budget exceeded: wall_clock > %dms", budget.WallClockMs)
			res.DurationMs = time.Since(start).Milliseconds()
			return res, fmt.Errorf("orchestration: %w", ErrBudgetExceeded)
		}
		// ★ 预算闸门 2: 总步数.
		if executed >= budget.MaxSteps {
			res.Status = TaskFailed
			res.Error = fmt.Sprintf("budget exceeded: steps > %d", budget.MaxSteps)
			res.DurationMs = time.Since(start).Milliseconds()
			return res, fmt.Errorf("orchestration: %w", ErrBudgetExceeded)
		}

		// 决定本层要跑哪些步骤.
		type toRun struct {
			step *RecipeStep
			skip bool
		}
		batch := make([]toRun, 0, len(layer))
		for _, id := range layer {
			s := g.Steps[id]

			// 已完成 (恢复场景) ⇒ 跳过.
			if state.Done[id] {
				continue
			}
			// ★ 依赖失败 ⇒ 只有当"失败的依赖"不可容错时才跳过.
			//
			// 为什么要区分 (2026-10-28 单测暴露):
			//   optional 步骤的失败是"可容忍"的 —— 整体继续, 依赖方也继续
			//   (用空输出跑, 而不是全链路停摆).
			//   否则 optional 语义就是"失败不记录 error"而已, 与注释的
			//   "失败不阻断整体"不符.
			//   continue_on_error 的步骤失败同理: 它声明了"后续照常跑".
			depBlocked := false
			for _, d := range s.DependsOn {
				if _, ok := g.Steps[d]; !ok {
					continue // 悬空依赖: 忽略
				}
				if state.Failed[d] {
					depStep := g.Steps[d]
					tolerated := depStep != nil && (depStep.Optional || depStep.ContinueOnError)
					if !tolerated {
						depBlocked = true
						break
					}
					continue
				}
				if state.Skipped[d] {
					depBlocked = true
					break
				}
			}
			if depBlocked {
				state.Skipped[id] = true
				batch = append(batch, toRun{step: s, skip: true})
				continue
			}
			batch = append(batch, toRun{step: s})
		}
		if len(batch) == 0 {
			continue
		}

		// ★ 条件求值 (CEL) —— 在**真正执行前**判断.
		//
		// 为什么在引擎层求值而不是塞给 Agent:
		//   条件是**拓扑/流程**语义 (要不要跑这一步), 属于编排层职责.
		//   塞给 Agent 会让"跳过"与"执行后判定失败"混淆, 且无法静态校验.
		runnable := make([]toRun, 0, len(batch))
		for _, item := range batch {
			if item.skip {
				continue
			}
			ok, err := e.evalCondition(ctx, item.step, task, state)
			if err != nil {
				e.logger.Warn("condition evaluation failed; skipping step",
					"task_id", task.ID, "step_id", item.step.ID, "error", err)
				state.Skipped[item.step.ID] = true
				continue
			}
			if !ok {
				state.Skipped[item.step.ID] = true
				e.logger.Info("step skipped by condition",
					"task_id", task.ID, "step_id", item.step.ID)
				continue
			}
			runnable = append(runnable, item)
		}
		if len(runnable) == 0 {
			continue
		}

		// ★ human 步骤不进执行器 —— 在并发执行前分离.
		//
		// 为什么必须分离 (2026-10-28 生产故障):
		//   主循环之前把 human 也送进 execStep, 生产 AgentExecutor 对
		//   kind=human 返回 error, 导致任务 failed 而不是 waiting_human.
		//   单测 fakeExecutor 对所有 kind 都返回成功, 所以单测是绿的.
		//   human 语义是"挂起等审批", 不需要执行器输出.
		execRunnable := make([]toRun, 0, len(runnable))
		humanSteps := make([]toRun, 0, 1)
		for _, item := range runnable {
			if item.step.Kind == StepHuman {
				humanSteps = append(humanSteps, item)
				continue
			}
			execRunnable = append(execRunnable, item)
		}

		// ★ 并发执行本层 (同层步骤互相无依赖 ⇒ 可并发).
		//
		// 单个步骤失败**不**中断本层其它步骤 (与 DAG 语义一致:
		// 失败只影响依赖它的分支).
		type stepOutcome struct {
			idx    int
			output map[string]any
			err    error
			run    TaskStepRun
		}
		results := make([]stepOutcome, len(execRunnable))
		var wg sync.WaitGroup
		for i, item := range execRunnable {
			wg.Add(1)
			go func(idx int, item toRun) {
				defer wg.Done()
				// ★ P0 修复: 步骤级 panic 隔离.
				//
				//	为什么必须在**这里** recover (而不是 Runner 层):
				//	  步骤是在 goroutine 里跑的 ⇒ Runner 的 defer/recover **抓不到**
				//	  (panic 发生在另一个 goroutine).
				//	  未 recover 的 panic 会直接终止**整个进程** ⇒
				//	  一个 agent 的 nil 解引用就能让 Hub 挂掉.
				//
				//	为什么把它转成"步骤失败"而不是"整个任务失败":
				//	  语义上, 某个步骤崩了是该步骤失败; 其余分支照常 (与 DAG 语义一致,
				//	  也与 "单步失败不中断本层其它步骤" 的既有约定一致).
				//	  不可恢复的失败仍会让任务落到 failed (下游依赖步骤会失败).
				//
				//	★ 语义正确性: panic 被转成 error 后, 该步骤标记为失败,
				//	  任务状态仍是 failed —— 不会伪装成成功.
				defer func() {
					if p := recover(); p != nil {
						stepID := item.step.ID
						e.logger.Error("step panicked; recovered",
							"task_id", task.ID, "step_id", stepID, "panic", p)
						results[idx] = stepOutcome{
							idx: idx,
							err: fmt.Errorf("step %s panicked: %v", stepID, p),
							run: TaskStepRun{
								TaskID:    task.ID,
								StepID:    stepID,
								Status:    "failed",
								Error:     fmt.Sprintf("panic: %v", p),
								StartedAt: e.now().Unix(),
								EndedAt:   e.now().Unix(),
							},
						}
					}
				}()
				out, run, err := e.execStep(ctx, task, item.step, state)
				results[idx] = stepOutcome{idx: idx, output: out, err: err, run: run}
			}(i, item)
		}
		wg.Wait()

		// 收集本层结果 (按原始顺序 ⇒ 确定性).
		for _, so := range results {
			if so.run.StepID == "" {
				continue
			}
			res.StepRuns = append(res.StepRuns, so.run)
			// ★ 落 step run 明细 (执行审计) —— 供 SSE 进度流与 UI 展示.
			e.persistStepRun(ctx, &so.run)
			if so.err == nil {
				state.Done[so.run.StepID] = true
				if so.output != nil {
					state.StepOutputs[so.run.StepID] = so.output
				}
				// ★ 落 checkpoint (step_end) + 可重入状态.
				//
				//	为什么必须每步都落:
				//	  - resume 语义 (从 checkpoint 跳过已完成步骤) 依赖它;
				//	  - 崩溃恢复后能知道"跑到哪一步了";
				//	  - SSE 进度流可以据此推送 step_step_result.
				e.persistCheckpoint(ctx, task, so.run.StepID, CkptStepEnd, so.run.Output)
				continue
			}
			// 失败处理.
			state.Failed[so.run.StepID] = true
			e.persistCheckpoint(ctx, task, so.run.StepID, CkptStepError, map[string]any{
				"error": so.err.Error(), "status": so.run.Status,
			})
			step := g.Steps[so.run.StepID]
			if step != nil && step.Optional {
				e.logger.Warn("optional step failed; continuing",
					"task_id", task.ID, "step_id", so.run.StepID, "error", so.err)
				continue
			}
			if step != nil && step.ContinueOnError {
				e.logger.Warn("step failed but continue_on_error set; continuing",
					"task_id", task.ID, "step_id", so.run.StepID, "error", so.err)
				continue
			}
			// ★ 真失败: 触发补偿 (逆序) 并结束任务.
			//
			// ★ 补偿来源 (2026-10-28 单测暴露):
			//	补偿台账在 store 里 (由副作用步骤运行时登记), 不是本次
			//	Run 调用的局部变量. 失败时必须从 store 加载, 否则崩溃恢复
			//	后的失败会"看不见"之前登记的补偿.
			res.Status = TaskFailed
			res.Error = fmt.Sprintf("step %s failed: %v", so.run.StepID, so.err)
			compList := comps
			if e.store != nil {
				stored, err := e.store.ListCompensations(ctx, task.ID)
				if err == nil && len(stored) > 0 {
					compList = make([]Compensation, 0, len(stored))
					for _, c := range stored {
						compList = append(compList, *c)
					}
				}
			}
			compErr := e.compensate(ctx, task, compList)
			if compErr != nil {
				e.logger.Error("compensation failed", "task_id", task.ID, "error", compErr)
				res.Error += "; compensation error: " + compErr.Error()
			}
			// 把实际执行的补偿回填到结果 (含从 store 加载的).
			res.Compensations = compList
			res.DurationMs = time.Since(start).Milliseconds()
			return res, fmt.Errorf("%w: %s", ErrStepFailed, res.Error)
		}

		// HITL: 本层若有 human 步骤 ⇒ 先查审批是否已通过 (恢复场景),
		// 未通过才生成审批并挂起.
		//
		// ★ 为什么必须查 (2026-10-28 单测暴露):
		//	resume 时 state.Done 里没有 human 步 (暂停时它没"完成"),
		//	若不查审批状态, resume 会再次生成审批并挂起 ⇒ 永远跑不完.
		//	审批通过 ⇒ 该 human 步视为 done, 继续跑后续.
		for _, item := range humanSteps {
			if e.store != nil {
				// 查该任务该步骤最新的审批.
				apprs, err := e.store.ListApprovals(ctx, task.ID, "", 0)
				if err == nil {
					approved := false
					for _, a := range apprs {
						if a.StepID == item.step.ID && a.Status == ApprovalApproved {
							approved = true
							break
						}
					}
					if approved {
						state.Done[item.step.ID] = true
						e.logger.Info("human step already approved; continuing",
							"task_id", task.ID, "step_id", item.step.ID)
						continue
					}
				}
			}
			// ★ 挂起前落可重入状态 (resume 时据此跳过已完成的步骤).
			e.persistRunState(ctx, task, state)
			appr, err := e.createApproval(ctx, task, item.step)
			if err != nil {
				res.Status = TaskFailed
				res.Error = fmt.Sprintf("create approval for %s: %v", item.step.ID, err)
				res.DurationMs = time.Since(start).Milliseconds()
				return res, err
			}
			res.Approval = appr
			res.PausedStep = item.step.ID
			res.Status = TaskWaitingHuman
			res.Error = ""
			res.DurationMs = time.Since(start).Milliseconds()
			// ★ 挂起**不**触发补偿: 任务还没结束, 只是等人工.
			//   补偿只在"确定不再继续"时执行 (失败/取消).
			e.logger.Info("task paused for human approval",
				"task_id", task.ID, "step_id", item.step.ID, "approval_id", appr.ID)
			return res, ErrTaskPaused
		}

		// ★ 本层完成 ⇒ 落可重入状态 (resume 语义).
		e.persistRunState(ctx, task, state)
		executed += len(execRunnable)
	}

	// 全部步骤跑完 ⇒ 解析 Recipe 声明的输出.
	res.Outputs = e.resolveOutputs(recipe, state)
	res.Status = TaskSucceeded
	res.DurationMs = time.Since(start).Milliseconds()
	return res, nil
}

// execStep 执行单个步骤 (含重试与超时).
func (e *Engine) execStep(ctx context.Context, task *Task, step *RecipeStep, state *RunState) (map[string]any, TaskStepRun, error) {
	// ★ v2.0 (审计断点 F3 的结构性修复): scope 参与实参构造.
	//   过滤条件只在这里注入 ⇒ 下层拿到的 camera/time 一定与声明一致.
	args := ResolveArgs(step, task.Inputs, state.StepOutputs, task.Scope)

	run := TaskStepRun{
		ID:        fmt.Sprintf("%s-%s-%d", task.ID, step.ID, e.now().UnixNano()),
		TaskID:    task.ID,
		StepID:    step.ID,
		Attempt:   1,
		Status:    StepRunRunning,
		Input:     args,
		Output:    map[string]any{},
		StartedAt: e.now().Unix(),
	}
	// ★ step_start checkpoint (执行前落) —— 让 UI 能实时显示"正在跑哪一步".
	e.persistCheckpoint(ctx, task, step.ID, CkptStepStart, map[string]any{
		"input": args, "attempt": 1,
	})

	timeout := time.Duration(step.TimeoutMs) * time.Millisecond
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	attempts := step.Retries + 1
	if attempts < 1 {
		attempts = 1
	}

	var lastErr error
	for attempt := 1; attempt <= attempts; attempt++ {
		run.Attempt = attempt

		// 每步一个超时 ctx.
		stepCtx, cancel := context.WithTimeout(ctx, timeout)
		// ★ v2.0: contextRef 携带声明范围与用户 ID.
		//   执行器由此拿到**真实**的范围, 而非"生产恒空、只有单测非空"的假兜底.
		ectx := &contextRef{Context: stepCtx, taskID: task.ID, sc: task.Scope, user: task.UserID}

		out, err := e.executor.Execute(ectx, step, args)

		cancel()

		if err == nil {
			run.Status = StepRunSucceeded
			run.Output = out
			run.EndedAt = e.now().Unix()
			run.DurationMs = (run.EndedAt - run.StartedAt) * 1000
			if out == nil {
				out = map[string]any{}
			}
			return out, run, nil
		}

		lastErr = err
		// 超时单独标记 (便于 UI 区分).
		if errors.Is(err, context.DeadlineExceeded) {
			run.Status = StepRunTimeout
		} else {
			run.Status = StepRunFailed
		}
		run.Error = err.Error()

		// ctx 已取消 ⇒ 不再重试.
		if ctx.Err() != nil {
			break
		}
		if attempt < attempts {
			e.logger.Warn("step failed; retrying",
				"task_id", task.ID, "step_id", step.ID,
				"attempt", attempt, "max", attempts, "error", err)
			// 线性退避 (确定性: 不引入随机抖动, 便于复现).
			select {
			case <-ctx.Done():
				attempt = attempts
			case <-time.After(time.Duration(attempt) * 100 * time.Millisecond):
			}
		}
	}

	run.EndedAt = e.now().Unix()
	run.DurationMs = (run.EndedAt - run.StartedAt) * 1000
	return nil, run, lastErr
}

// evalCondition 求值 step 的 CEL 条件.
//
// 无条件 ⇒ 命中 (true).
// 有条件但求值失败 ⇒ 保守**跳过**该步 (而不是执行), 并记录 warn.
//
//	为什么保守: 条件不明确时执行可能造成副作用; 跳过最多损失一次机会.
func (e *Engine) evalCondition(ctx context.Context, step *RecipeStep, task *Task, state *RunState) (bool, error) {
	if step.Condition == "" {
		return true, nil
	}
	if e.conditions == nil {
		return true, nil // 无求值器 ⇒ 不阻塞执行
	}
	env := map[string]any{
		"inputs":  task.Inputs,
		"outputs": state.StepOutputs,
		"task_id": task.ID,
	}
	// 把 step 输出扁平化到 env 顶层, 便于 CEL 写 "steps.s1.output.x" 之外的简单表达式.
	for k, v := range state.StepOutputs {
		env[k] = v
	}
	return e.conditions(ctx, step.Condition, env)
}

// createApproval 为 human 步骤生成待审批单.
func (e *Engine) createApproval(ctx context.Context, task *Task, step *RecipeStep) (*TaskApproval, error) {
	appr := &TaskApproval{
		ID:     fmt.Sprintf("appr-%s-%s", task.ID, step.ID),
		TaskID: task.ID,
		StepID: step.ID,
		Kind:   "confirm",
		Prompt: step.Name,
		Status: ApprovalPending,
		// Token: SHA-256(task_id|step_id|created_at) —— 与 waterfall 同构.
		Token:     ApprovalToken(task.ID, step.ID, e.now().Unix()),
		CreatedAt: e.now().Unix(),
	}
	if e.store != nil {
		if err := e.store.CreateApproval(ctx, appr); err != nil {
			return nil, fmt.Errorf("persist approval: %w", err)
		}
	}
	return appr, nil
}

// compensate 逆序执行补偿 (Saga 语义).
//
// ★ 为什么逆序:
//
//	后发生的副作用依赖先发生的 (如"先发短信后改配置", 撤销要先改回配置).
//	正序补偿会产生不一致的中间态.
//
// ★ 为什么只补偿 reversible 的:
//
//	已送达的短信无法撤回 ⇒ 标记 skipped (诚实记录, 不假装补偿成功).
func (e *Engine) compensate(ctx context.Context, task *Task, comps []Compensation) error {
	if len(comps) == 0 {
		return nil
	}
	// 逆序.
	ordered := make([]Compensation, len(comps))
	copy(ordered, comps)
	sort.Slice(ordered, func(i, j int) bool {
		return ordered[i].Seq > ordered[j].Seq
	})

	var firstErr error
	for i := range ordered {
		c := &ordered[i]
		if !c.Reversible {
			c.Status = CompSkipped
			continue
		}
		if e.comps == nil {
			c.Status = CompFailed
			c.Error = "no compensator registry configured"
			if firstErr == nil {
				firstErr = fmt.Errorf("compensation %s: %s", c.Action, c.Error)
			}
			continue
		}
		fn, ok := e.comps.Get(c.Action)
		if !ok {
			c.Status = CompFailed
			c.Error = fmt.Sprintf("unknown compensation action %q", c.Action)
			if firstErr == nil {
				firstErr = fmt.Errorf("compensation %s: %s", c.Action, c.Error)
			}
			continue
		}
		ectx := &contextRef{Context: ctx, taskID: task.ID}
		ack, outcome, err := fn(ectx, c.Payload)
		switch outcome {
		case OutcomeDone:
			c.Status = CompDone
		case OutcomeNotDelivered:
			c.Status = CompFailed
			c.Error = err.Error()
		case OutcomeUnknown:
			// 可能已补偿也可能未补偿 ⇒ 标记 failed 需人工确认.
			c.Status = CompFailed
			c.Error = "indeterminate: " + err.Error()
		}
		if err != nil && c.Status == CompDone {
			// 执行器说成功但返回错误 ⇒ 保守按 failed.
			c.Status = CompFailed
		}
		c.CompensatedAt = e.now().Unix()
		if c.Status == CompFailed && firstErr == nil {
			firstErr = fmt.Errorf("compensation %s failed: %s", c.Action, c.Error)
		}
		_ = ack
	}
	return firstErr
}

// resolveOutputs 解析 Recipe 声明的输出.
func (e *Engine) resolveOutputs(recipe *Recipe, state *RunState) map[string]any {
	out := map[string]any{}
	for _, o := range recipe.Outputs {
		v := ResolveTemplate(o.From, map[string]any{}, state.StepOutputs)
		out[o.Key] = v
	}
	return out
}

// persistCheckpoint 追加一条 checkpoint (append-only).
//
// ★ 为什么失败不阻断:
//
//	持久化失败**不能**让业务执行失败 —— 引擎的职责是跑流程,
//	落库是辅助. 但必须记 warn, 否则会出现"以为落库了其实没有"
//	的静默数据丢失.
func (e *Engine) persistCheckpoint(ctx context.Context, task *Task, stepID, event string, state map[string]any) {
	if e.store == nil {
		return
	}
	blob, err := json.Marshal(state)
	if err != nil {
		e.logger.Warn("checkpoint state marshal failed",
			"task_id", task.ID, "step_id", stepID, "error", err)
		return
	}
	if _, err := e.store.AppendCheckpoint(ctx, &TaskCheckpoint{
		TaskID: task.ID, StepID: stepID,
		State: string(blob), StateBytes: len(blob),
		Event: event, CreatedAt: e.now().Unix(),
	}); err != nil {
		e.logger.Warn("append checkpoint failed",
			"task_id", task.ID, "step_id", stepID, "event", event, "error", err)
	}
}

// persistRunState 落可重入状态 (供 resume 跳过已完成步骤).
func (e *Engine) persistRunState(ctx context.Context, task *Task, state *RunState) {
	if e.store == nil {
		return
	}
	if err := e.store.SaveRunState(ctx, task.ID, state); err != nil {
		e.logger.Warn("save run state failed", "task_id", task.ID, "error", err)
	}
}

// persistStepRun 落一步执行明细.
func (e *Engine) persistStepRun(ctx context.Context, run *TaskStepRun) {
	if e.store == nil || run == nil {
		return
	}
	if err := e.store.SaveStepRun(ctx, run); err != nil {
		e.logger.Warn("save step run failed",
			"task_id", run.TaskID, "step_id", run.StepID, "error", err)
	}
}
