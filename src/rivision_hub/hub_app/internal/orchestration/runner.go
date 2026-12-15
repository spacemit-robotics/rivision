/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    runner.go
 * @Brief     :    Task Runner —— 消费 pending Task, 让 Goal 自动跑起来.
 * @History   :
 *    2026-10-30 Initial: v2.0 WP2 (审计断点 F2 的修复)
 *------------------------------------------------------------------------------
 */

package orchestration

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"
)

// Runner 轮询并执行 pending Task.
//
// ★ 为什么必须有这个 (审计断点 F2):
//
//	GoalCompiler.CompileAndStart 只创建 status=pending 的 Task,
//	全仓**没有任何消费者** ⇒ 它永远不会自己跑起来.
//	Phase4 的 E2E 之所以"通过", 是因为它**另外**显式调了
//	POST /api/v1/orch/tasks ⇒ 走的是另一条路径.
//	本 Runner 补的正是 "Goal → Task" 这一段.
//
// ★ 为什么必须复用 engine.Run (而不是另写一套执行逻辑):
//
//	engine.Run 已经有 checkpoint / resume / 补偿 / HITL 语义.
//	另写一套 ⇒ 出现两套语义 (v1.0 附录 D 已经踩过"两条路径行为不一致"的坑).
type Runner struct {
	engine *Engine
	store  Store
	logger *slog.Logger
	now    NowFunc

	// PollInterval 轮询间隔.
	PollInterval time.Duration
	// Concurrency 同时执行的任务数上限.
	Concurrency int

	// onSucceeded 是"任务成功后投递"的回调 (由 api 层注入 Deliverer).
	//
	// ★ 为什么用回调而不是在 Runner 里直接调 Deliverer:
	//   Deliverer 在 api 层 (依赖通知引擎). 编排层依赖 api 层会造成反向依赖.
	//   回调注入 = 依赖倒置, 且编排层仍可单测.
	onSucceeded OnSucceeded

	stop chan struct{}
}

// OnSucceeded 是"任务成功后投递"的回调签名.
type OnSucceeded func(ctx context.Context, task *Task, recipe *Recipe)

// NewRunner 构造 Runner.
func NewRunner(engine *Engine, store Store, logger *slog.Logger) *Runner {
	if logger == nil {
		logger = slog.Default()
	}
	return &Runner{
		engine:       engine,
		store:        store,
		logger:       logger,
		now:          time.Now,
		PollInterval: time.Second,
		Concurrency:  4,
		stop:         make(chan struct{}),
	}
}

// SetOnSucceeded 注入"成功后投递"回调.
func (r *Runner) SetOnSucceeded(fn OnSucceeded) { r.onSucceeded = fn }

// Start 启动后台循环 (非阻塞).
func (r *Runner) Start(ctx context.Context) {
	go r.loop(ctx)
}

// Stop 停止后台循环.
func (r *Runner) Stop() {
	select {
	case <-r.stop:
		// 已停止, 幂等.
	default:
		close(r.stop)
	}
}

// loop 是轮询主循环.
func (r *Runner) loop(ctx context.Context) {
	t := time.NewTicker(r.PollInterval)
	defer t.Stop()
	sem := make(chan struct{}, r.Concurrency)
	for {
		select {
		case <-ctx.Done():
			return
		case <-r.stop:
			return
		case <-t.C:
			for {
				task, recipe, ok := r.claimNext(ctx)
				if !ok {
					break
				}
				sem <- struct{}{}
				go func(tk *Task, rc *Recipe) {
					defer func() { <-sem }()
					r.runOne(ctx, tk, rc)
				}(task, recipe)
			}
		}
	}
}

// claimNext 领取一个可执行的 pending Task.
//
// ★ Recipe 缺失的处理:
//
//	Recipe 被删/改版 ⇒ 任务无法执行 ⇒ 直接落 failed.
//	绝不能让它静默挂在 pending (否则队列会逐渐卡死, 且用户看不到任何错误).
func (r *Runner) claimNext(ctx context.Context) (*Task, *Recipe, bool) {
	task, err := r.store.ClaimNextPendingTask(ctx, r.now().Unix())
	if err != nil {
		r.logger.Error("claim pending task failed", "error", err)
		return nil, nil, false
	}
	if task == nil {
		return nil, nil, false
	}
	recipe, err := r.store.GetRecipe(ctx, task.RecipeID, task.RecipeVer)
	if err != nil || recipe == nil {
		// ★★★ 2026-10-30 (G-17 收尾, 线上事故 task-e8daf47d):
		//
		//	★ 这个分支的**判定**是对的 (断路保护: 配方取不到就必须落终态,
		//	  绝不能让它静默挂在 pending 无限重试), 但**诊断信息**是错的.
		//
		//	线上现象: Hub 日志唯一一条 error
		//	  "claimed task has no recipe; failing it, task_id=task-e8daf47d, recipe_id=r-visit"
		//	⇒ 看起来像"r-visit 被删了". 但查库证明 Recipe **根本没被删**:
		//	  recipes: r-visit | version=3 | published   (还在!)
		//	  task:    recipe_version=1                   (钉的是 v1)
		//
		//	真正原因是**版本钉死读不到历史版本** (recipes 表按 id 主键只存一行,
		//	publish 原地覆盖 version ⇒ 旧版本行消失), 已由
		//	SQLStore.GetRecipe 的三段式回落修复.
		//
		//	★ 所以这里的日志必须**带上 recipe_version**, 否则排查时
		//	  会误判成"配方被删"而走上错误方向.
		//
		//	★ 错误文案也必须区分两种成因:
		//	  · recipe_id 查不到      ⇒ 真的被删/不存在 ⇒ "recipe not found"
		//	  · recipe_id 在但版本对不上 ⇒ 版本钉死问题 ⇒ "recipe version not found"
		//	  (前者不可恢复, 后者可能被"改用最新版"救回)
		if err != nil {
			r.logger.Error("claimed task has no recipe; failing it",
				"task_id", task.ID, "recipe_id", task.RecipeID,
				"recipe_version", task.RecipeVer, "error", err)
		} else if cur, cerr := r.store.GetRecipe(ctx, task.RecipeID, 0); cerr != nil || cur == nil {
			r.logger.Error("claimed task has no recipe; failing it",
				"task_id", task.ID, "recipe_id", task.RecipeID,
				"recipe_version", task.RecipeVer, "reason", "recipe_id not found")
		} else {
			// Recipe 本身还在, 只是**这个版本**取不到.
			r.logger.Error("claimed task recipe version unavailable; failing it",
				"task_id", task.ID, "recipe_id", task.RecipeID,
				"recipe_version", task.RecipeVer,
				"reason", "versioned recipe not retrievable")
		}
		task.Status = TaskFailed
		task.Error = fmt.Sprintf("recipe not found: %s (version %d)",
			task.RecipeID, task.RecipeVer)
		// ★ P0 FIX (2026-10-30, bug #failed-task-ended-at-zero):
		//   failed 是**真终态** ⇒ 必须落 EndedAt.
		//   线上实测 task-e8daf47d: status=failed 但 ended_at=0
		//   ⇒ "任务耗时"永远算不出来 (EndedAt-StartedAt = -StartedAt),
		//   "已结束"与"进行中"在数据上无法区分.
		//   与 runOne 的终态判定保持一致 (succeeded/failed/cancelled/expired).
		task.EndedAt = r.now().Unix()
		task.UpdatedAt = r.now().Unix()
		_ = r.store.SaveTask(ctx, task)
		return nil, nil, false
	}
	return task, recipe, true
}

// runOne 执行一个 Task, 并处理终态.
//
// ★ panic 保护: 不回收的话 Task 永远停在 running, 队列会逐渐卡死.
//
//	(与编排层的"失败必须显式落终态"原则一致.)
func (r *Runner) runOne(ctx context.Context, task *Task, recipe *Recipe) {
	defer func() {
		if p := recover(); p != nil {
			r.logger.Error("task panicked", "task_id", task.ID, "panic", p)
			task.Status = TaskFailed
			task.Error = fmt.Sprintf("panic: %v", p)
			// ★ panic 也是终态 ⇒ 落 EndedAt (否则任务永远"未结束").
			task.EndedAt = r.now().Unix()
			task.UpdatedAt = r.now().Unix()
			_ = r.store.SaveTask(ctx, task)
		}
	}()

	res, err := r.engine.Run(ctx, task, recipe, nil)

	// ★ HITL 挂起**不是**失败 (与 handleTaskCreate 的判定保持一致).
	//   任务在等人工审批, 终态未到 ⇒ 状态必须是 waiting_human, 不能是 failed.
	if err != nil && !errors.Is(err, ErrTaskPaused) {
		task.Status = TaskFailed
		task.Error = err.Error()
	} else {
		task.Status = res.Status
		task.Error = res.Error
		task.Outputs = res.Outputs
		if res.PausedStep != "" {
			task.PausedReason = res.PausedStep
		}
	}
	// ★ P0 FIX (2026-10-30, bug #task-ended-at-never-set):
	//   终态任务必须落 EndedAt, 否则:
	//     - 任务耗时永远算不出来 (EndedAt - StartedAt = -StartedAt);
	//     - 审计无法回答"这个任务跑了多久";
	//     - "已结束" 与 "进行中" 在数据上无法区分 (EndedAt=0 是哨兵值).
	//
	//   ★ 但 waiting_human / waiting_input **不是**终态 —— 任务还会被恢复继续跑,
	//     此时写 EndedAt 会让"已结束"变成谎言.
	//     故只对真终态 (succeeded / failed / cancelled / expired) 落 EndedAt.
	switch task.Status {
	case TaskSucceeded, TaskFailed, TaskCancelled, TaskExpired:
		task.EndedAt = r.now().Unix()
	}
	task.UpdatedAt = r.now().Unix()
	_ = r.store.SaveTask(ctx, task)

	r.logger.Info("task finished",
		"task_id", task.ID, "status", string(task.Status), "error", task.Error)

	if task.Status == TaskSucceeded && r.onSucceeded != nil {
		r.onSucceeded(ctx, task, recipe)
	}
}
