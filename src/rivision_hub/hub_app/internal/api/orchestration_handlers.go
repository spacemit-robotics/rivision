/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    orchestration_handlers.go
 * @Brief     :    Phase2 编排 API —— Recipe / Task / Goal / Approval / 补偿台账.
 * @History   :
 *    2026-10-28 Initial: Phase 2 (契约 §4-§6)
 *------------------------------------------------------------------------------
 */

package api

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/rivision/rivision_hub/hub_app/internal/agent"
	"github.com/rivision/rivision_hub/hub_app/internal/notify"
	"github.com/rivision/rivision_hub/hub_app/internal/orchestration"
)

// OrchHandlers 是编排层的 HTTP handlers.
//
// ★ 线程模型: Engine 是无状态的 (状态全在 Store 里), handlers 共享一个 Engine.
//
//	Run 是同步阻塞的 —— 长任务走"创建 task + 后台 goroutine + 轮询 status"模式,
//	避免 HTTP 连接被长时间占用.
type OrchHandlers struct {
	store    orchestration.Store
	engine   *orchestration.Engine
	compiler *orchestration.GoalCompiler
	// deliverer 是 Phase4 投递器 (幂等 + 补偿台账).
	deliverer *orchestration.Deliverer
	// notifier 可选的站内通知引擎 (nil ⇒ 只走 SSE).
	notifier *notify.NotificationEngine
	// runner 是 Task Runner (v2.0 WP2) —— 消费 pending Task.
	//
	// ★ 修复审计断点 F2: Goal 创建的 Task 原本**没有任何消费者**,
	//   永远不会自己跑起来. Runner 补上 "Goal → Task 自动执行" 这一段.
	runner *orchestration.Runner
	// runnerCancel 停止 Runner 的 context 取消函数.
	runnerCancel context.CancelFunc
}

// NewOrchHandlers 构造编排 handlers.
//
// db 是 *sql.DB (从 storage.DB 解包); reg 是 agent.Registry (可为 nil ⇒ 仅测试).
func NewOrchHandlers(db *sql.DB, reg *agent.Registry) (*OrchHandlers, error) {
	return NewOrchHandlersWithNotifier(db, reg, nil)
}

// NewOrchHandlersWithNotifier 构造编排 handlers (带通知引擎).
func NewOrchHandlersWithNotifier(db *sql.DB, reg *agent.Registry,
	notifEngine *notify.NotificationEngine) (*OrchHandlers, error) {
	st := orchestration.NewSQLStore(db)
	if err := st.Init(context.Background()); err != nil {
		return nil, fmt.Errorf("orch handlers: init schema: %w", err)
	}
	var ex orchestration.StepExecutor
	if reg != nil {
		// ★ v2.0 WP7: 接入 CapabilityExecutor.
		//
		//	修复前: kind=capability 的步骤一律返回 "not supported" ⇒
		//	自定义 Recipe 无法使用原子能力 (拨号/开门/短信).
		//
		//	能力本身在 main.go 注册到全局注册表 (那里才有 effect ledger),
		//	这里只需构造执行器.
		capExec := orchestration.NewCapabilityExecutor(slog.Default())
		ex = orchestration.NewAgentExecutor(orchestration.NewAgentRegistryRunner(reg), capExec)
	}
	e := orchestration.NewEngine(orchestration.EngineConfig{
		Executor:   ex,
		Conditions: orchestration.CELCondition,
		Store:      st,
	})
	// ★ 内置种子 Recipe (2026-10-28): 线上库 recipes 表为空 ⇒ GoalCompiler
	//	恒 no_match ⇒ 编排层/DAG/HITL/补偿台账永远无法被触发.
	//	种子按 slug+version 幂等, 已存在的不覆盖 (保护运营在 UI 上的改动).
	seeded, skipped, serr := orchestration.EnsureSeedRecipes(context.Background(), st)
	if serr != nil {
		// 种子失败**不阻断**启动: 编排层仍可用 (运营可手工建 Recipe).
		slog.Default().Warn("orchestration: seed recipes failed", "error", serr)
	} else if seeded > 0 {
		slog.Default().Info("orchestration: seeded builtin recipes", "seeded", seeded, "skipped", skipped)
	}
	// ★ Phase4 投递器: SSE 通道用 NotifySender 桥接 (幂等由 store 保证).
	var sender orchestration.DeliverySender
	if notifEngine != nil {
		sender = orchestration.NewNotifySender(notifEngine)
	}
	return &OrchHandlers{store: st, engine: e,
		compiler:  orchestration.NewGoalCompiler(st),
		deliverer: orchestration.NewDeliverer(sender, st),
		notifier:  notifEngine}, nil
}

// StartRunner 启动 Task Runner (v2.0 WP2).
//
// ★ 为什么在 api 层启动而不是在 main.go:
//
//	Runner 需要 Deliverer (投递) 与 Store (持久化), 两者都在本 struct 里.
//	在 api 层启动 ⇒ Runner 与 Handler 共享同一个 Engine/Store/Deliverer,
//	不会出现"两个实例、两套语义".
//
// ★ 为什么后台自动执行是必需的 (审计断点 F2):
//
//	目标 3 是"普通人说一句话就实现目标". 若 Goal 创建的 Task 没人执行,
//	用户说一句话 → 得到一个 pending 的空壳 ⇒ 目标未达成.
//
// ★ 幂等性: Runner 通过 ClaimNextPendingTask **原子抢占**,
//
//	多实例并发不会重复执行.
func (h *OrchHandlers) StartRunner(ctx context.Context) {
	if h.runner == nil {
		h.runner = orchestration.NewRunner(h.engine, h.store, slog.Default())
	}
	// Runner 成功后走与 handleTaskCreate **完全相同**的投递路径.
	h.runner.SetOnSucceeded(func(ctx context.Context, task *orchestration.Task, recipe *orchestration.Recipe) {
		h.deliverTaskResult(ctx, task, recipe)
	})
	runCtx, cancel := context.WithCancel(ctx)
	h.runnerCancel = cancel
	h.runner.Start(runCtx)
	slog.Default().Info("orchestration: task runner started",
		"poll_interval", h.runner.PollInterval.String(),
		"concurrency", h.runner.Concurrency)
}

// StopRunner 停止 Task Runner.
func (h *OrchHandlers) StopRunner() {
	if h.runnerCancel != nil {
		h.runnerCancel()
	}
	if h.runner != nil {
		h.runner.Stop()
	}
}

// Store 暴露底层 Store (供 main.go / 测试用).
func (h *OrchHandlers) Store() orchestration.Store { return h.store }

// Compiler 暴露底层 GoalCompiler.
//
// ★ 为什么暴露 (2026-10-30) ★
//
//	对话层需要一个 Goal Agent 把"说一句话"接到编排层.
//	GoalCompiler 的构造依赖同一个 Store (orchestration.NewSQLStore(db)),
//	若 Agent 侧另建一个 Store ⇒ 两套 store 实例 ⇒ 同一份数据两个连接池,
//	且 Goal 的写入与 Runner 的读取可能落在不同连接上.
//
//	★★ 正确做法: **共享同一个 compiler 实例**.
//	  编排层已有 Runner 在消费 Task; 对话层只需把 Goal 编译成 Task,
//	  之后的执行/审批全部走既有路径 ⇒ 不引入第二套语义.
//
//	★ 为什么不把 Agent 放在 main.go 注册:
//	  orchH 在 api.NewServer 内部构造 (main.go 拿不到 compiler),
//	  而 registerAgents 在 NewServer **之前**调用 ⇒ main.go 顺序上拿不到.
//	  放在 NewServer 内注册 ⇒ 顺序天然正确 (compiler 已就绪).
func (h *OrchHandlers) Compiler() *orchestration.GoalCompiler { return h.compiler }

// Engine 暴露引擎 (供测试用).
func (h *OrchHandlers) Engine() *orchestration.Engine { return h.engine }

// ---------- Recipe ----------

// handleRecipeCreate 创建 Recipe 草稿.
//
// POST /api/v1/orch/recipes
func (h *OrchHandlers) handleRecipeCreate(c *gin.Context) {
	var r orchestration.Recipe
	if err := c.ShouldBindJSON(&r); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid recipe: " + err.Error()})
		return
	}
	if r.ID == "" {
		r.ID = "r-" + uuid.NewString()[:8]
	}
	now := time.Now().Unix()
	if r.CreatedAt == 0 {
		r.CreatedAt = now
	}
	r.UpdatedAt = now
	if err := h.store.SaveRecipe(c.Request.Context(), &r); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusCreated, r)
}

// handleRecipeList 列举 Recipe.
//
// GET /api/v1/orch/recipes?industry=&state=
func (h *OrchHandlers) handleRecipeList(c *gin.Context) {
	f := orchestration.RecipeFilter{
		Industry: c.Query("industry"),
		State:    c.Query("state"),
	}
	list, total, err := h.store.ListRecipes(c.Request.Context(), f)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{"recipes": list, "total": total})
}

// handleRecipeGet 取 Recipe (最新/指定版本).
//
// GET /api/v1/orch/recipes/:id?version=
func (h *OrchHandlers) handleRecipeGet(c *gin.Context) {
	var ver int
	fmt.Sscanf(c.Query("version"), "%d", &ver)
	r, err := h.store.GetRecipe(c.Request.Context(), c.Param("id"), ver)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	if r == nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "recipe not found"})
		return
	}
	c.JSON(http.StatusOK, r)
}

// handleRecipePublish 发布新版本.
//
// POST /api/v1/orch/recipes/:id/publish {"note": "..."}
func (h *OrchHandlers) handleRecipePublish(c *gin.Context) {
	var body struct {
		Note string `json:"note"`
	}
	_ = c.ShouldBindJSON(&body)
	r, err := h.store.GetRecipe(c.Request.Context(), c.Param("id"), 0)
	if err != nil || r == nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "recipe not found"})
		return
	}
	user := userIDOf(c)
	if err := h.store.PublishRecipe(c.Request.Context(), r, user, body.Note); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, r)
}

// handleRecipeValidate 校验 Recipe DAG.
//
// POST /api/v1/orch/recipes/validate
func (h *OrchHandlers) handleRecipeValidate(c *gin.Context) {
	var r orchestration.Recipe
	if err := c.ShouldBindJSON(&r); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid recipe: " + err.Error()})
		return
	}
	vr := orchestration.Validate(&r)
	c.JSON(http.StatusOK, gin.H{"valid": vr.Valid, "errors": vr.Errors, "warnings": vr.Warnings})
}

// ---------- Task ----------

// handleTaskCreate 从 Recipe 创建 Task 并**同步执行** (短任务) 或后台执行.
//
// POST /api/v1/orch/tasks {"recipe_id": "...", "inputs": {...}, "async": false}
func (h *OrchHandlers) handleTaskCreate(c *gin.Context) {
	var body struct {
		RecipeID string         `json:"recipe_id"`
		Version  int            `json:"version"`
		Inputs   map[string]any `json:"inputs"`
		Async    bool           `json:"async"`
	}
	if err := c.ShouldBindJSON(&body); err != nil || body.RecipeID == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "recipe_id required"})
		return
	}
	ctx := c.Request.Context()
	r, err := h.store.GetRecipe(ctx, body.RecipeID, body.Version)
	if err != nil || r == nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "recipe not found"})
		return
	}
	now := time.Now().Unix()
	task := &orchestration.Task{
		ID:       body.RecipeID + "-t-" + uuid.NewString()[:8],
		RecipeID: r.ID, RecipeVer: r.Version,
		UserID: userIDOf(c), Status: orchestration.TaskPending,
		Inputs: body.Inputs, CreatedAt: now, UpdatedAt: now,
	}
	if task.Inputs == nil {
		task.Inputs = map[string]any{}
	}
	if err := h.store.SaveTask(ctx, task); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}

	if body.Async {
		// 后台执行, 立即返回 task (前端轮询 / SSE 订阅).
		go func() {
			bg := context.Background()
			res, err := h.engine.Run(bg, task, r, nil)
			// ★ HITL 挂起**不是**失败: 任务在等人工审批, 终态未到.
			if err != nil && !errors.Is(err, orchestration.ErrTaskPaused) {
				task.Status = orchestration.TaskFailed
				task.Error = err.Error()
			} else {
				task.Status = res.Status
				task.Error = res.Error
				task.Outputs = res.Outputs
				if res.PausedStep != "" {
					task.PausedReason = res.PausedStep
				}
			}
			// ★ P0 FIX (2026-11-02, bug #async-task-ended-at-never-set):
			//
			//	终态任务必须落 EndedAt, 否则:
			//	  - 任务耗时永远算不出来 (EndedAt - StartedAt = -StartedAt);
			//	  - 审计无法回答"这个任务跑了多久";
			//	  - "已结束"与"进行中"在数据上无法区分 (EndedAt=0 是哨兵值).
			//
			//	★ 线上实测 (2026-11-02):
			//	  tasks 表: succeeded=17, 其中 **15 条 ended_at=0**.
			//	  这 15 条全部来自 **async 路径** (body.Async=true).
			//	  同步路径有 `if task.Status.IsTerminal()` 判定, async 路径漏了
			//	  ⇒ 同一缺陷存在于两个入口, 这里补齐.
			//
			//	★ waiting_human / waiting_input **不是**终态 ——
			//	  任务还会被 resume 继续跑, 此时写 EndedAt 会让"已结束"变成谎言.
			//	  故只对真终态 (succeeded/failed/cancelled/expired) 落 EndedAt.
			//
			//	★ 与 runner.go / resume 路径的判定保持一致 (共用 IsTerminal).
			if task.Status.IsTerminal() {
				task.EndedAt = time.Now().Unix()
			}
			task.UpdatedAt = time.Now().Unix()
			_ = h.store.SaveTask(bg, task)
			// ★ Phase4: 后台任务成功后同样投递.
			if task.Status == orchestration.TaskSucceeded {
				h.deliverTaskResult(bg, task, r)
			}
		}()
		c.JSON(http.StatusAccepted, task)
		return
	}

	// 同步执行 (短任务, 30s 内).
	res, err := h.engine.Run(ctx, task, r, nil)
	// ★ HITL 挂起: 返回 200 + waiting_human 状态 (不是 500) ——
	//   任务**没有失败**, 只是等人工审批, 前端应展示审批卡片.
	if err != nil && !errors.Is(err, orchestration.ErrTaskPaused) {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error(), "task_id": task.ID})
		return
	}
	task.Status = res.Status
	task.Error = res.Error
	task.Outputs = res.Outputs
	if res.PausedStep != "" {
		task.PausedReason = res.PausedStep
	}
	// ★ P0 FIX (2026-10-30, bug #task-ended-at-never-set):
	//   同步执行路径同样要落 EndedAt (与 runner.go / resume 路径一致).
	if task.Status.IsTerminal() {
		task.EndedAt = time.Now().Unix()
	}
	task.UpdatedAt = time.Now().Unix()
	_ = h.store.SaveTask(ctx, task)
	out := gin.H{"task": task, "steps": res.StepRuns}
	if res.Approval != nil {
		out["approval"] = res.Approval
	}
	// ★ Phase4: 任务成功 ⇒ 投递交付物 (SOP 卡 + 结论), 幂等.
	if task.Status == orchestration.TaskSucceeded {
		if dr := h.deliverTaskResult(ctx, task, r); dr != nil {
			out["delivery"] = dr
		}
	}
	c.JSON(http.StatusOK, out)
}

// deliverTaskResult 投递任务结果 (Phase4).
//
// ★ 幂等: 同 (task_id, channel) 只投一次 —— Deliverer + store 保证.
//
// ★ 为什么投递失败**不**让任务失败:
//
//	任务本身已经成功 (业务结果已产出). 投递是**后续**动作 ——
//	投递失败只意味着"用户暂时没收到", 不应该把已成功的业务标成失败.
//	但必须记录, 让运维看得见 (补偿台账/投递记录).
func (h *OrchHandlers) deliverTaskResult(ctx context.Context, task *orchestration.Task,
	recipe *orchestration.Recipe) *orchestration.DeliveryResult {
	if h.deliverer == nil {
		return nil
	}
	// ★★ G-13: 收件人必须在**计算幂等键之前**确定 ★★
	//
	//	原实现: BuildDeliveryPolicy 先算键 (无收件人) → 之后才填 Recipients
	//	⇒ 同一结论投给两个人时共用一个键 ⇒ 第二个人被**静默吞掉**.
	//
	//	⇒ 现在先确定收件人, 再把它传进构造器, 键与策略保持一致.
	recipients := []string{}
	if task.UserID != "" {
		recipients = append(recipients, task.UserID)
	}
	policy := orchestration.BuildDeliveryPolicy(task, recipe, task.Outputs, recipients...)
	res, err := h.deliverer.Delivery(ctx, policy)
	if err != nil {
		slog.Default().Warn("delivery failed",
			"task_id", task.ID, "channel", string(policy.Channel), "error", err)
		return nil
	}
	if !res.Delivered {
		slog.Default().Warn("delivery not confirmed",
			"task_id", task.ID, "channel", string(policy.Channel),
			"dedup", res.Deduplicated, "error", res.Error)
	}
	return res
}

// handleTaskGet 取 Task 详情 (含 checkpoints / step runs).
//
// GET /api/v1/orch/tasks/:id
func (h *OrchHandlers) handleTaskGet(c *gin.Context) {
	ctx := c.Request.Context()
	task, err := h.store.GetTask(ctx, c.Param("id"))
	if err != nil || task == nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "task not found"})
		return
	}
	// ★ 归属校验 (审计 G-18): Task 含输入/输出/审批信息, 不可跨用户读取.
	if !canAccessTask(c, task) {
		c.JSON(http.StatusForbidden, gin.H{"error": "forbidden"})
		return
	}
	cps, _ := h.store.ListCheckpoints(ctx, task.ID, 0, 0)
	runs, _ := h.store.ListStepRuns(ctx, task.ID)
	c.JSON(http.StatusOK, gin.H{"task": task, "checkpoints": cps, "steps": runs})
}

// handleTaskList 列举 Task.
//
// GET /api/v1/orch/tasks?status=&limit=
func (h *OrchHandlers) handleTaskList(c *gin.Context) {
	var limit int
	fmt.Sscanf(c.Query("limit"), "%d", &limit)
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	f := orchestration.TaskFilter{Status: c.Query("status"), Limit: limit}
	// ★ 归属收敛 (审计 G-18): 非管理员只能看到自己的任务.
	if !isAdmin(c) {
		f.UserID = userIDOf(c)
	}
	list, total, err := h.store.ListTasks(c.Request.Context(), f)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{"tasks": list, "total": total})
}

// handleTaskCancel 取消 Task.
//
// POST /api/v1/orch/tasks/:id/cancel
func (h *OrchHandlers) handleTaskCancel(c *gin.Context) {
	ctx := c.Request.Context()
	task, err := h.store.GetTask(ctx, c.Param("id"))
	if err != nil || task == nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "task not found"})
		return
	}
	// ★ 归属校验 (审计 G-18): 取消他人任务属于越权操作.
	if !canAccessTask(c, task) {
		c.JSON(http.StatusForbidden, gin.H{"error": "forbidden"})
		return
	}
	task.Status = orchestration.TaskCancelled
	task.UpdatedAt = time.Now().Unix()
	if err := h.store.SaveTask(ctx, task); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	_, _ = h.store.AppendCheckpoint(ctx, &orchestration.TaskCheckpoint{
		TaskID: task.ID, Event: orchestration.CkptCheckpoint,
		State: `{"reason":"user_cancel"}`,
	})
	c.JSON(http.StatusOK, task)
}

// handleTaskResume 从 checkpoint 恢复 Task (重跑).
//
// POST /api/v1/orch/tasks/:id/resume
func (h *OrchHandlers) handleTaskResume(c *gin.Context) {
	ctx := c.Request.Context()
	task, err := h.store.GetTask(ctx, c.Param("id"))
	if err != nil || task == nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "task not found"})
		return
	}
	r, err := h.store.GetRecipe(ctx, task.RecipeID, task.RecipeVer)
	if err != nil || r == nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "recipe snapshot not found"})
		return
	}
	// ★ resume = 从持久化 checkpoint 恢复 (跳过已完成步骤), 不是从头重跑.
	//
	//	为什么必须用 Resume 而不是 Run(nil):
	//	Run(nil) 从零状态开始 ⇒ 已完成的步骤会**重跑** ——
	//	  1. 重复调用 LLM (成本翻倍);
	//	  2. 重复的不可逆副作用 (已发出的通知).
	h.resumeTaskAsync(c.Request.Context(), task, r)
	c.JSON(http.StatusAccepted, gin.H{"task_id": task.ID, "status": "resuming"})
}

// resumeTaskAsync 从 checkpoint 恢复 Task 并在完成后投递.
//
// ★ P0 FIX (2026-10-30, bug #hitl-approve-does-not-resume):
//
//	原实现把 resume 逻辑内联在 handleTaskResume 里, 导致:
//	  - 人工审批 (POST /orch/approvals/:id/decide) 只更新 task_approvals 表,
//	    **从不触发**任务恢复 ⇒ 任务永远停在 waiting_human,
//	    "人工审批 → 报告送达"这条主链路**断在最后一米**.
//	  - 线上实证 (2026-10-30): appr-task-f28769e5-s3 已 approved,
//	    但 task-f28769e5 仍是 waiting_human, 无 delivery 记录.
//
//	★ 修复: 抽成方法, 由**两个入口**共用:
//	  1. POST /orch/tasks/:id/resume      (人工显式重跑)
//	  2. POST /orch/approvals/:id/decide   (审批通过后自动恢复)
//
//	★ 为什么用后台 goroutine 而不是同步执行:
//	  resume 会跑完整 DAG (含 LLM 调用), 耗时可达数十秒.
//	  HTTP 请求不能阻塞这么久 ⇒ 立即返回 202, 异步完成.
//
//	★ 为什么必须用 Engine.Resume 而不是 Run(nil):
//	Run(nil) 从零状态开始 ⇒ 已完成的步骤会**重跑** ——
//	  1. 重复调用 LLM (成本翻倍);
//	  2. 重复的不可逆副作用 (已发出的通知).
func (h *OrchHandlers) resumeTaskAsync(parent context.Context, task *orchestration.Task, r *orchestration.Recipe) {
	// ★ 用 context.WithoutCancel(parent) 承接:
	//   HTTP 请求返回后 ctx 会被取消, 但 resume 必须在请求**之后**继续跑.
	//   Go 1.21+ 提供 WithoutCancel 保留值语义但切断取消传播.
	bg := context.WithoutCancel(parent)
	go func() {
		res, err := h.engine.Resume(bg, task, r)
		// ★ HITL 挂起**不是**失败 (与 handleTaskCreate 的判定保持一致).
		//   任务在等人工审批, 终态未到.
		if err != nil && !errors.Is(err, orchestration.ErrTaskPaused) {
			task.Status = orchestration.TaskFailed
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
		//   终态任务必须落 EndedAt, 否则任务耗时永远算不出来
		//   (EndedAt - StartedAt = -StartedAt), 且"已结束"与"进行中"无法区分.
		//
		//   ★ 与 runner.go 的判定保持一致: waiting_human / waiting_input
		//     **不是**终态 (任务还会被恢复继续跑), 此时写 EndedAt 会让"已结束"变成谎言.
		//
		//   ★ 之前 runner.go 有此修复, 但本路径 (resume) 漏了 ⇒
		//     同一缺陷存在于两个入口, 这里补齐.
		//
		//   ★ 2026-11-02 清理: 原实现里这段判定**重复了两遍**
		//     (两次都写同一个 EndedAt) ⇒ 无害但冗余, 且容易在改动时
		//     只改一处. 合并为单次判定.
		if task.Status.IsTerminal() {
			task.EndedAt = time.Now().Unix()
		}
		task.UpdatedAt = time.Now().Unix()
		_ = h.store.SaveTask(bg, task)
		// ★ Phase4: resume 后成功也必须投递.
		//
		//	HITL 流程的**唯一**成功出口就是 resume —— 不在这里投递,
		//	则"人工审批 → 报告送达"这条主链路永远收不到通知,
		//	而 handleTaskCreate 的两条路径都会投递 (行为不一致).
		if task.Status == orchestration.TaskSucceeded {
			h.deliverTaskResult(bg, task, r)
		}
	}()
}

// ---------- Approvals (HITL) ----------

// handleApprovalList 列出待审批.
//
// GET /api/v1/orch/approvals?status=pending
func (h *OrchHandlers) handleApprovalList(c *gin.Context) {
	list, err := h.store.ListApprovals(c.Request.Context(), "", c.Query("status"), 100)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{"approvals": list, "total": len(list)})
}

// handleApprovalDecide 审批决策 (幂等).
//
// POST /api/v1/orch/approvals/:id/decide {"decision": "approve|reject", "note": "..."}
func (h *OrchHandlers) handleApprovalDecide(c *gin.Context) {
	var body struct {
		Decision string `json:"decision"`
		Note     string `json:"note"`
	}
	if err := c.ShouldBindJSON(&body); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "decision required"})
		return
	}
	ap, err := h.store.DecideApproval(c.Request.Context(), c.Param("id"),
		body.Decision, userIDOf(c), body.Note)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	// ★ P0 FIX (2026-10-30, bug #hitl-approve-does-not-resume):
	//
	//	审批通过后**必须自动恢复任务**, 否则 HITL 链路断在最后一米:
	//	  决策前: task.status = waiting_human, approval.status = pending
	//	  决策后 (修复前): approval.status = approved, 但 task 仍 waiting_human,
	//	                   没有任何 delivery ⇒ 用户永远收不到报告.
	//
	//	线上实证 (2026-10-30): appr-task-f28769e5-s3 审批 approved 后,
	//	task-f28769e5 卡在 waiting_human, 手工再调一次 /resume 才成功.
	//
	//	★ 为什么 approve 才恢复, reject 不恢复:
	//	  reject ⇒ 任务该步被否决, 应终止 (落 failed / cancelled), 而不是继续跑.
	//	  终止语义由 Engine 在 Resume 里读审批状态时处理 (engine.go:538 注释:
	//	  "resume 时 state.Done 里 没有 human 步 ... 若不查审批状态, resume 会再次
	//	   生成审批并挂起 ⇒ 永远跑不完").
	//	  为避免引入未验证的终止语义变更, 这里只做 approve ⇒ resume.
	if ap != nil && ap.Status == orchestration.ApprovalApproved && ap.TaskID != "" {
		h.resumeAfterApproval(c.Request.Context(), ap)
	}
	c.JSON(http.StatusOK, ap)
}

// resumeAfterApproval 审批通过后恢复任务 (best-effort, 不影响审批响应).
//
// ★ 为什么是 best-effort:
//
//	恢复是异步的 (含 LLM 调用, 可达数十秒), 不能阻塞审批接口.
//	若恢复失败 (recipe 快照丢失等), 任务会走 Engine 的错误分支落 failed,
//	用户仍能从 tasks 列表看到结果 —— 不需要在这里回滚审批状态.
//
// ★ 幂等性:
//
//	DecideApproval 本身幂等 (已决策直接返回), 但**重复调用 decide 会不会
//	触发两次 resume**?  不会 —— DecideApproval 在 status != pending 时直接返回,
//	不会再次走到本分支. 且 resume 本身按 checkpoint 跳过已完成步骤, 重复执行安全.
func (h *OrchHandlers) resumeAfterApproval(parent context.Context, ap *orchestration.TaskApproval) {
	ctx := context.WithoutCancel(parent)
	task, err := h.store.GetTask(ctx, ap.TaskID)
	if err != nil || task == nil {
		slog.Default().Warn("resume after approval: task not found",
			"task_id", ap.TaskID, "approval_id", ap.ID)
		return
	}
	// ★ 只恢复**仍在等待人工**的任务:
	//   任务若已被其它路径恢复 (状态已变), 不应再次 resume.
	if task.Status != orchestration.TaskWaitingHuman {
		slog.Default().Info("resume after approval: task not waiting_human, skip",
			"task_id", task.ID, "status", string(task.Status))
		return
	}
	r, err := h.store.GetRecipe(ctx, task.RecipeID, task.RecipeVer)
	if err != nil || r == nil {
		slog.Default().Error("resume after approval: recipe snapshot not found",
			"task_id", task.ID, "recipe_id", task.RecipeID, "recipe_version", task.RecipeVer)
		return
	}
	slog.Default().Info("resume after approval",
		"task_id", task.ID, "approval_id", ap.ID, "step_id", ap.StepID)
	h.resumeTaskAsync(ctx, task, r)
}

// handleDeliveryList 列出任务的投递记录 (Phase4).
//
// GET /api/v1/orch/tasks/:id/deliveries
func (h *OrchHandlers) handleDeliveryList(c *gin.Context) {
	st, ok := h.store.(orchestration.DeliveryStore)
	if !ok {
		c.JSON(http.StatusNotImplemented, gin.H{"error": "delivery store unavailable"})
		return
	}
	list, err := st.ListDeliveries(c.Request.Context(), c.Param("id"))
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{"deliveries": list, "total": len(list)})
}

// handleTaskDeliver 手动触发投递 (Phase4) —— 用于"重投"或首次投递.
//
// POST /api/v1/orch/tasks/:id/deliver {"channel": "sse|notify|ws"}
//
// ★ 幂等: 同 (task_id, channel) 只会真正投一次.
//
//	重复调用返回 deduped=true, 不产生副作用.
func (h *OrchHandlers) handleTaskDeliver(c *gin.Context) {
	ctx := c.Request.Context()
	task, err := h.store.GetTask(ctx, c.Param("id"))
	if err != nil || task == nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "task not found"})
		return
	}
	r, err := h.store.GetRecipe(ctx, task.RecipeID, task.RecipeVer)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	var body struct {
		Channel    string   `json:"channel"`
		Recipients []string `json:"recipients"`
	}
	_ = c.ShouldBindJSON(&body)
	// ★★ G-13: 先定收件人 → 再构造策略 (键必须绑定收件人) ★★
	//
	//	原实现: 构造策略 (键算好) → 才设 Recipients → 再用 IntentDeliveryKey
	//	        **重算** 键 (但仍不含收件人) ⇒ 同一结论投给两个人共用一个键
	//	        ⇒ 第二个人被静默吞掉.
	//
	//	⇒ 现在: 收件人先定, 作为参数进入构造器, 键一次性算对.
	recipients := body.Recipients
	if len(recipients) == 0 && task.UserID != "" {
		recipients = []string{task.UserID}
	}
	policy := orchestration.BuildDeliveryPolicy(task, r, task.Outputs, recipients...)
	if body.Channel != "" {
		policy.Channel = orchestration.DeliveryChannel(body.Channel)
		// ★ 渠道也是幂等键的组成部分 ⇒ 渠道改了必须重算键.
		//
		//	否则: 同一结论先走 SSE 再走 notify ⇒ 两者共用一个键
		//	      ⇒ notify 那次被判为重复而**被吞掉** ⇒ 用户收不到通知.
		policy.IdempotencyKey = orchestration.IntentDeliveryKey(
			task.RecipeID, task.Scope, task.Outputs, policy.Channel, policy.Recipients...)
	}
	res, derr := h.deliverer.Delivery(ctx, policy)
	if derr != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": derr.Error()})
		return
	}
	c.JSON(http.StatusOK, res)
}

// ---------- 补偿台账 ----------

// handleCompList 列出任务的补偿台账.
//
// GET /api/v1/orch/tasks/:id/compensations
func (h *OrchHandlers) handleCompList(c *gin.Context) {
	list, err := h.store.ListCompensations(c.Request.Context(), c.Param("id"))
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{"compensations": list, "total": len(list)})
}

// ---------- Goal (GoalCompiler, 契约 §6.4) ----------

// goalReq 把 goals 请求体转 CompileRequest (复用, 两个端点共用).
func (h *OrchHandlers) goalReq(c *gin.Context, preview bool) (*orchestration.CompileRequest, bool) {
	var body struct {
		RawText   string         `json:"raw_text"`
		SessionID string         `json:"session_id"`
		CameraIDs []string       `json:"camera_ids"`
		TimeRange string         `json:"time_range"`
		Extra     map[string]any `json:"extra"`
	}
	if err := c.ShouldBindJSON(&body); err != nil || body.RawText == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "raw_text required", "code": "bad_request"})
		return nil, false
	}
	_ = preview
	return &orchestration.CompileRequest{
		RawText: body.RawText, SessionID: body.SessionID,
		UserID: userIDOf(c), CameraIDs: body.CameraIDs,
		TimeRange: body.TimeRange, Source: orchestration.GoalUserNL,
		Extra: body.Extra,
	}, true
}

// goalResp 把 CompileResult 转契约 §6.4 响应形状
// (goal_id/status/confidence/recipe/inputs/missing/alternatives/sop_preview/task).
func goalResp(res *orchestration.CompileResult) gin.H {
	out := gin.H{
		"goal_id": res.GoalID, "status": string(res.Status),
		"confidence": res.Confidence, "inputs": res.Inputs,
		"missing": res.Missing, "alternatives": res.Alternatives,
	}
	if res.Recipe != nil {
		out["recipe"] = res.Recipe
	}
	if res.SOPPreview != nil {
		out["sop_preview"] = res.SOPPreview
	}
	if res.TaskID != "" {
		out["task"] = gin.H{"id": res.TaskID, "status": "pending"}
	}
	return out
}

// handleGoalCompile NL → Recipe, ready 时自动建 Task (契约 §6.4 POST /goals).
//
// POST /api/v1/goals {"raw_text": "...", "session_id": "...", "camera_ids": [...]}
func (h *OrchHandlers) handleGoalCompile(c *gin.Context) {
	req, ok := h.goalReq(c, false)
	if !ok {
		return
	}
	res, err := h.compiler.CompileAndStart(c.Request.Context(), req, true)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error(), "code": "bad_request"})
		return
	}
	c.JSON(http.StatusOK, goalResp(res))
}

// handleGoalPreview 只编译不执行 (契约 §6.4 POST /goals/preview).
func (h *OrchHandlers) handleGoalPreview(c *gin.Context) {
	req, ok := h.goalReq(c, true)
	if !ok {
		return
	}
	res, err := h.compiler.Compile(c.Request.Context(), req)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error(), "code": "bad_request"})
		return
	}
	c.JSON(http.StatusOK, goalResp(res))
}

// handleGoalGet 编译结果详情 (契约 §6.4 GET /goals/:id).
func (h *OrchHandlers) handleGoalGet(c *gin.Context) {
	g, err := h.store.GetGoal(c.Request.Context(), c.Param("id"))
	if err != nil || g == nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "goal not found", "code": "not_found"})
		return
	}
	// ★ 归属校验 (审计 G-18): Goal 含用户原话与解析出的实参, 不可跨用户读取.
	if !canAccessGoal(c, g) {
		c.JSON(http.StatusForbidden, gin.H{"error": "forbidden", "code": "forbidden"})
		return
	}
	c.JSON(http.StatusOK, g)
}

// handleGoalChoose 用户从 alternatives 选定 Recipe (契约 §6.4 POST /goals/:id/choose).
func (h *OrchHandlers) handleGoalChoose(c *gin.Context) {
	var body struct {
		RecipeID  string   `json:"recipe_id"`
		CameraIDs []string `json:"camera_ids"`
	}
	if err := c.ShouldBindJSON(&body); err != nil || body.RecipeID == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "recipe_id required", "code": "bad_request"})
		return
	}
	// ★ 归属校验 (审计 G-18): 选定 Recipe 会触发建 Task, 不可跨用户操作.
	//	失败即关闭 (fail-closed): Goal 读不出来时不能继续推进, 否则可能
	//	对不存在的 Goal 建 Task, 或绕过归属校验.
	g, gerr := h.store.GetGoal(c.Request.Context(), c.Param("id"))
	if gerr != nil || g == nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "goal not found", "code": "not_found"})
		return
	}
	if !canAccessGoal(c, g) {
		c.JSON(http.StatusForbidden, gin.H{"error": "forbidden", "code": "forbidden"})
		return
	}
	res, err := h.compiler.Choose(c.Request.Context(), c.Param("id"), body.RecipeID,
		&orchestration.CompileRequest{UserID: userIDOf(c), CameraIDs: body.CameraIDs})
	if err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": err.Error(), "code": "not_found"})
		return
	}
	c.JSON(http.StatusOK, goalResp(res))
}

// handleGoalSupply 补齐 missing 输入 (契约 §6.4 POST /goals/:id/supply).
func (h *OrchHandlers) handleGoalSupply(c *gin.Context) {
	var body struct {
		Answers map[string]any `json:"answers"`
	}
	if err := c.ShouldBindJSON(&body); err != nil || len(body.Answers) == 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "answers required", "code": "bad_request"})
		return
	}
	// ★ 归属校验 (审计 G-18): 补齐输入同样会推进任务, 不可跨用户操作.
	//	失败即关闭 (fail-closed), 理由同 handleGoalChoose.
	g, gerr := h.store.GetGoal(c.Request.Context(), c.Param("id"))
	if gerr != nil || g == nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "goal not found", "code": "not_found"})
		return
	}
	if !canAccessGoal(c, g) {
		c.JSON(http.StatusForbidden, gin.H{"error": "forbidden", "code": "forbidden"})
		return
	}
	res, err := h.compiler.Supply(c.Request.Context(), c.Param("id"), body.Answers)
	if err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": err.Error(), "code": "not_found"})
		return
	}
	c.JSON(http.StatusOK, goalResp(res))
}

// userIDOf 从 gin 上下文取用户 ID (无 auth 时降级为 anonymous).
func userIDOf(c *gin.Context) string {
	if v, ok := c.Get("user_id"); ok {
		if s, ok := v.(string); ok && s != "" {
			return s
		}
	}
	if v, ok := c.Get("userID"); ok {
		if s, ok := v.(string); ok && s != "" {
			return s
		}
	}
	return "anonymous"
}

// roleOf 返回当前请求的角色 (未鉴权时为空).
func roleOf(c *gin.Context) string {
	if v, ok := c.Get("role"); ok {
		if s, ok := v.(string); ok {
			return s
		}
	}
	return ""
}

// isAdmin 判断当前请求是否具备管理员权限.
func isAdmin(c *gin.Context) bool {
	switch strings.ToLower(roleOf(c)) {
	case "admin", "administrator", "superadmin":
		return true
	}
	return false
}

// canAccessTask 判断当前请求者是否有权访问该 Task.
//
// 规则: 管理员可见全部; 其余仅可见 user_id 与自己一致的任务.
// 无归属 (system/事件触发) 的任务只对管理员可见.
func canAccessTask(c *gin.Context, t *orchestration.Task) bool {
	if t == nil {
		return false
	}
	if isAdmin(c) {
		return true
	}
	owner := strings.TrimSpace(t.UserID)
	if owner == "" {
		return false
	}
	return owner == userIDOf(c)
}

// canAccessGoal 判断当前请求者是否有权访问该 Goal.
func canAccessGoal(c *gin.Context, g *orchestration.Goal) bool {
	if g == nil {
		return false
	}
	if isAdmin(c) {
		return true
	}
	owner := strings.TrimSpace(g.UserID)
	if owner == "" {
		return false
	}
	return owner == userIDOf(c)
}
