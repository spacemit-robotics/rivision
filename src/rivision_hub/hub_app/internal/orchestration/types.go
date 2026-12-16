/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    types.go
 * @Brief     :    (C) 编排层契约 DTO —— Recipe / Goal / Task / Checkpoint / Approval.
 * @History   :
 *    2026-10-28 Initial: Phase 2 (契约 §4.1 / §4.2 逐字段对齐)
 *------------------------------------------------------------------------------
 */

// Package orchestration 实现 (C) 编排层: Recipe DAG 引擎 + Task 生命周期 +
// Checkpoint 持久化 + HITL 审批 + 补偿台账.
//
// ★ 分层原则 (与 Phase 1 一致):
//
//	机器做判断, LLM 只做表达.
//
//	Recipe 的 DAG 拓扑、条件判定、重试、超时、并行网关、HITL 挂起
//	全部是**确定性**逻辑 —— 可复现、可测试、可断点续跑.
//	LLM 只出现在 Agent 步骤内部 (agent kind), 由既有 19 个 Agent 承担.
//
// ★ 契约对齐声明:
//
//	本文件的类型定义**逐字段**对齐
//	docs/contract-freeze-B-episode-C-orchestration-v1.md
//	§4.1 (Recipe) / §4.2 (Goal / Task / TaskCheckpoint / TaskApproval).
//	任何偏离都会让"契约冻结"失去意义 ⇒ 修改前必须先改契约.
package orchestration

import (
	"context"
	"time"

	"github.com/rivision/rivision_hub/hub_app/internal/scope"
)

// RecipeStepKind 是步骤类型 (契约 §4.1).
type RecipeStepKind string

const (
	// StepAgent 调用某个已注册 Agent.
	StepAgent RecipeStepKind = "agent"
	// StepCapability 调用原子能力 (不进 LLM tools).
	StepCapability RecipeStepKind = "capability"
	// StepCondition 条件分支 (CEL).
	StepCondition RecipeStepKind = "condition"
	// StepParallel 并行网关 (depends_on 的兄弟节点全部完成后触发).
	StepParallel RecipeStepKind = "parallel"
	// StepWait 等待 (定时/外部事件).
	StepWait RecipeStepKind = "wait"
	// StepHuman 人工确认 (HITL 挂起点).
	StepHuman RecipeStepKind = "human"
	// StepNotify 通知投递.
	StepNotify RecipeStepKind = "notify"
	// StepSubRecipe 引用另一个 Recipe.
	StepSubRecipe RecipeStepKind = "subrecipe"
)

// RecipeState 是 Recipe 的生命周期状态 (契约 §4.1).
type RecipeState string

const (
	// RecipeDraft 草稿 (可编辑).
	RecipeDraft RecipeState = "draft"
	// RecipePublished 已发布 (可被 GoalCompiler 命中).
	RecipePublished RecipeState = "published"
	// RecipeArchived 已归档 (不可被命中, 但历史任务仍可回溯).
	RecipeArchived RecipeState = "archived"
)

// RecipeTrigger 是触发条件 (契约 §4.1).
type RecipeTrigger struct {
	// Mode: manual | auto | event.
	Mode string `json:"mode"`
	// EventTypes: mode=event 时, 监听的事件类型 (alert.created / episode.created).
	EventTypes []string `json:"event_types"`
	// Condition: CEL 表达式.
	Condition string `json:"condition"`
	// CooldownSec: 冷却期 (秒), 防止同一触发源反复触发.
	CooldownSec int `json:"cooldown_sec"`
}

// RecipeInput 是 Recipe 的输入声明 (契约 §4.1).
type RecipeInput struct {
	Key         string   `json:"key"`
	Type        string   `json:"type"` // string|int|float|bool|camera_id[]|time_range|enum
	Required    bool     `json:"required"`
	Description string   `json:"description"`
	Default     any      `json:"default,omitempty"`
	Enum        []string `json:"enum,omitempty"`
	// Inferred: 是否可由 GoalCompiler 自动推断 (无需追问用户).
	Inferred bool `json:"inferred"`
}

// RecipeStep 是 DAG 中的一个节点 (契约 §4.1).
type RecipeStep struct {
	ID         string            `json:"id"` // Recipe 内唯一, 如 "s1"
	Name       string            `json:"name"`
	Kind       RecipeStepKind    `json:"kind"`
	AgentName  string            `json:"agent_name"` // kind=agent
	Capability string            `json:"capability"` // kind=capability / subrecipe
	Args       map[string]string `json:"args"`       // 值支持 {{input.xxx}} / {{steps.s1.output.yyy}}
	DependsOn  []string          `json:"depends_on"` // DAG 边
	Condition  string            `json:"condition"`  // CEL, 命中才执行
	TimeoutMs  int               `json:"timeout_ms"`
	Retries    int               `json:"retries"`
	// Optional: 失败不阻断整体.
	Optional bool `json:"optional"`
	// ContinueOnError: 失败后继续跑后续依赖步骤.
	ContinueOnError bool `json:"continue_on_error"`
	// AllowFinalWithoutTool: 是否允许"无工具调用轮"直接结束.
	//
	// 依据 (2026-10-23 对标审核, 借鉴 DeepTutor finish_instruction):
	//   "无工具轮"是 LLM 编排的真实失败模式 —— 模型在拿到工具结果后
	//   试图直接编答案, 而实际所需数据尚未取到.
	//   false (默认, 严格): 最后一轮若无工具调用, 引擎**不得**收尾,
	//                       必须再给一轮带工具的机会 (等价 LangGraph 的
	//                       finish 条件边 / DeepTutor finish_instruction).
	//   true (宽松): 允许工具面已耗尽时直接收尾.
	AllowFinalWithoutTool bool `json:"allow_final_without_tool"`
	// UserHint: 人读说明 (不出现在机器计划里, 但展示给用户).
	UserHint string `json:"user_hint"`
}

// RecipeOutput 是 Recipe 的输出声明 (契约 §4.1).
type RecipeOutput struct {
	Key  string `json:"key"`
	From string `json:"from"` // "{{steps.s3.output.answer}}" 或 "{{input.time_range}}"
}

// RecipeSOP 是面向普通人的操作流程卡 (契约 §4.1).
//
// ★ Recipe.SOP 与 Recipe.Steps 是**同一流程的两种表示**:
//
//	SOP 面向人 (销售员/店长/保安), Steps 面向机器 (Agent/DAG).
//	二者用 SOPStep.LinkedStepID 绑定.
//	这是"说句话就实现目标, 并且告诉他操作流程"的全部数据结构答案.
type RecipeSOP struct {
	// Summary: 一句话, 这个流程干什么.
	Summary string `json:"summary"`
	// Prereq: 前置条件.
	Prereq []string `json:"prereq"`
	// Roles: 涉及角色, 如 ["store_manager","sales_rep"].
	Roles []string `json:"roles"`
	// Steps: 操作步骤.
	Steps []RecipeSOPStep `json:"steps"`
	// Escalation: 什么时候升级给谁.
	Escalation string `json:"escalation"`
	// Checklist: 收尾检查项.
	Checklist []string `json:"checklist"`
}

// RecipeSOPStep 是 SOP 的一个步骤 (契约 §4.1).
type RecipeSOPStep struct {
	No           int      `json:"no"` // 从 1 开始
	Title        string   `json:"title"`
	Detail       string   `json:"detail"`
	TalkTrack    string   `json:"talk_track"` // 话术模板 (可直接复制给客户)
	OwnerRole    string   `json:"owner_role"`
	DurationS    int      `json:"duration_s"`     // 预估耗时
	LinkedStepID string   `json:"linked_step_id"` // 关联到 steps[].id
	Evidence     []string `json:"evidence"`       // 支撑该步骤的 Case IDs
}

// RecipePermissions 是治理信息 (契约 §4.1).
type RecipePermissions struct {
	RequiredRoles []string `json:"required_roles"`
	// Dangerous: 进入 waterfall 确认流程.
	Dangerous       bool     `json:"dangerous"`
	ConfirmRequired bool     `json:"confirm_required"`
	Scopes          []string `json:"scopes"` // cameras:read / alerts:write ...
}

// Recipe 是可复用的编排 DAG (契约 §4.1).
type Recipe struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Slug        string `json:"slug"`    // 唯一英文标识, URL 用
	Version     int    `json:"version"` // 每次 publish +1
	Description string `json:"description"`
	Industry    string `json:"industry"` // retail|security|industrial|home|media

	// ── 触发 ──
	Trigger RecipeTrigger `json:"trigger"`

	// ── 机器执行面 ──
	Inputs  []RecipeInput  `json:"inputs"`
	Steps   []RecipeStep   `json:"steps"`
	Outputs []RecipeOutput `json:"outputs"`

	// ── 人读面 (目标 3 的落点: 告诉他操作流程) ──
	SOP RecipeSOP `json:"sop"`

	// ── 治理 ──
	Permissions RecipePermissions `json:"permissions"`
	// Success: CEL 表达式, 判定任务成功.
	Success string      `json:"success"`
	State   RecipeState `json:"state"`
	Tags    []string    `json:"tags"`
	// CreatedBy / 时间戳.
	CreatedBy   string `json:"created_by"`
	CreatedAt   int64  `json:"created_at"`
	UpdatedAt   int64  `json:"updated_at"`
	PublishedAt int64  `json:"published_at"`
}

// GoalSource 是 Goal 的来源 (契约 §4.2).
type GoalSource string

const (
	// GoalUserNL 用户自然语言.
	GoalUserNL GoalSource = "user_nl"
	// GoalTemplate 模板.
	GoalTemplate GoalSource = "template"
	// GoalFollowup 追问.
	GoalFollowup GoalSource = "followup"
	// GoalScheduled 定时.
	GoalScheduled GoalSource = "scheduled"
	// GoalEval kb eval 离线评测 (不计入线上统计).
	GoalEval GoalSource = "eval"
)

// Goal 是"用户的一句话"编译成 Recipe 的结果 (契约 §4.2).
type Goal struct {
	ID        string         `json:"id"`
	UserID    string         `json:"user_id"`
	SessionID string         `json:"session_id"`
	RawText   string         `json:"raw_text"`  // 用户原话
	RecipeID  string         `json:"recipe_id"` // 编译命中的 Recipe
	RecipeVer int            `json:"recipe_version"`
	Inputs    map[string]any `json:"inputs"` // 解析后的输入实参
	// Missing: 仍缺失的必填输入 (需追问用户).
	Missing    []string   `json:"missing"`
	Confidence float64    `json:"confidence"`
	Source     GoalSource `json:"source"`
	// Alternatives: 供用户二选一.
	Alternatives []GoalCandidate `json:"alternatives"`
	TaskID       string          `json:"task_id"` // 编译后立即创建的 Task
	CreatedAt    int64           `json:"created_at"`
}

// GoalCandidate 是一个候选 Recipe (契约 §4.2).
type GoalCandidate struct {
	RecipeID   string  `json:"recipe_id"`
	RecipeName string  `json:"recipe_name"`
	Score      float64 `json:"score"`
	Reason     string  `json:"reason"`
}

// TaskStatus 是 Task 状态 (契约 §4.2).
type TaskStatus string

const (
	// TaskPending 已创建未开始.
	TaskPending TaskStatus = "pending"
	// TaskRunning 执行中.
	TaskRunning TaskStatus = "running"
	// TaskWaitingInput 等待补齐输入.
	TaskWaitingInput TaskStatus = "waiting_input"
	// TaskWaitingHuman 等待人工审批 (HITL).
	TaskWaitingHuman TaskStatus = "waiting_human"
	// TaskSucceeded 成功.
	TaskSucceeded TaskStatus = "succeeded"
	// TaskFailed 失败.
	TaskFailed TaskStatus = "failed"
	// TaskCancelled 已取消.
	TaskCancelled TaskStatus = "cancelled"
	// TaskExpired 过期.
	TaskExpired TaskStatus = "expired"
)

// IsTerminal 判断状态是否终态.
func (s TaskStatus) IsTerminal() bool {
	switch s {
	case TaskSucceeded, TaskFailed, TaskCancelled, TaskExpired:
		return true
	}
	return false
}

// Task 是一次编排执行 (契约 §4.2).
type Task struct {
	ID       string `json:"id"`
	GoalID   string `json:"goal_id"`
	RecipeID string `json:"recipe_id"`
	// RecipeVer: 冻结版本, Recipe 改版不影响在跑任务.
	RecipeVer int        `json:"recipe_version"`
	UserID    string     `json:"user_id"`
	SessionID string     `json:"session_id"`
	Status    TaskStatus `json:"status"`
	// CurrentSteps 是"**当前正在执行**的 step_key 集合" (并行网关时多个),
	// **不是**"下一个要执行的". 历史明细见 task_step_runs 表.
	CurrentSteps []string       `json:"current_steps"`
	Inputs       map[string]any `json:"inputs"`
	Outputs      map[string]any `json:"outputs"`
	Error        string         `json:"error"`
	PausedReason string         `json:"paused_reason"`

	// TriggerType: manual|event|schedule|followup.
	TriggerType string `json:"trigger_type"`
	// CorrelationID: 与 Episode/Alert 的关联.
	CorrelationID string `json:"correlation_id"`

	// ── v2.0 WP0: 范围契约 / 预算 / 意图幂等 ──
	//
	// Scope 是本次执行的**声明范围**.
	//
	// ★ 它是"范围诚实性"的唯一载体:
	//   声明了什么, 就只能查什么; 交付物里说的范围也来自它.
	//
	// ★ 为什么固化成 Task 的字段而不是每次现算:
	//   编译期是唯一能同时看到"用户原话 + 请求上下文 + Recipe 声明"的时刻.
	//   固化成 Task.Scope 后, 执行期只能读不能改 ⇒ 范围漂移不可能发生.
	Scope scope.Scope `json:"scope"`

	// Budget 是本次执行的资源上界 (编译期生成, 执行期强制).
	Budget Budget `json:"budget"`

	// IntentKey 是意图级幂等键.
	//
	// ★ 不是 task_id: task_id 每次都新 ⇒ 挡不住重复.
	//   同一句话 + 同一范围必须命中同一个 Task, 否则会跑两遍并投递两次.
	IntentKey string `json:"intent_key"`

	StartedAt int64 `json:"started_at"`
	EndedAt   int64 `json:"ended_at"`
	ExpiresAt int64 `json:"expires_at"`
	CreatedAt int64 `json:"created_at"`
	UpdatedAt int64 `json:"updated_at"`
}

// Budget 是执行的资源上界 (编译期生成, 执行期强制).
//
// ★ 为什么必须有**全局**预算 (而不是只有 step.TimeoutMs):
//
//	step 级 timeout 只管"单步别卡死"; 它管不住"步数很多 × 每步都不超时"
//	的整体失控. 一句话触发的流程必须有总额上界.
//
// ★ 超限必须是**显式失败**, 不能静默截断:
//
//	静默截断会产生"看起来成功但少跑了步骤"的结果 ——
//	那正是审计断点 F3 那类静默语义缺陷的重演.
type Budget struct {
	// WallClockMs 全局墙钟上界.
	WallClockMs int64 `json:"wall_clock_ms"`
	// MaxSteps 总步数上界.
	MaxSteps int `json:"max_steps"`
	// MaxToolCalls 总工具调用上界.
	MaxToolCalls int `json:"max_tool_calls"`
}

// DefaultBudget 返回兜底预算.
func DefaultBudget() Budget {
	return Budget{WallClockMs: 5 * 60 * 1000, MaxSteps: 12, MaxToolCalls: 24}
}

// Checkpoint 事件类型 (契约 §4.2 TaskCheckpoint.Event).
const (
	CkptStepStart  = "step_start"
	CkptStepEnd    = "step_end"
	CkptStepError  = "step_error"
	CkptCheckpoint = "checkpoint"
	CkptResume     = "resume"
	CkptUndo       = "undo"
	CkptRedo       = "redo"
)

// TaskCheckpoint 是 LangGraph Checkpointer 的等价物 (契约 §4.2).
//
// ★ append-only: 旧的 checkpoint 全部保留, 新执行以**更大的 seq** 追加,
//
//	**不物理删除** (保留审计轨迹; 与 LangGraph time travel 的物理重写不同).
type TaskCheckpoint struct {
	ID     int64  `json:"id"`
	TaskID string `json:"task_id"`
	// Seq: 单调递增 (per task).
	Seq    int    `json:"seq"`
	StepID string `json:"step_id"`
	// State: JSON —— 已完成 steps 的输出、可重入上下文.
	State      string `json:"state"`
	StateBytes int    `json:"state_bytes"`
	// Event: step_start|step_end|step_error|checkpoint|resume|undo|redo.
	Event     string `json:"event"`
	TraceID   string `json:"trace_id"`
	CreatedAt int64  `json:"created_at"`
}

// Approval 状态 (契约 §4.2 TaskApproval.Status).
const (
	ApprovalPending  = "pending"
	ApprovalApproved = "approved"
	ApprovalRejected = "rejected"
	ApprovalExpired  = "expired"
)

// TaskApproval 是持久化的 HITL 审批 (契约 §4.2).
//
// 对应 waterfall 的 confirm token, 但**持久化** ⇒ 进程重启不丢审批.
type TaskApproval struct {
	ID     string `json:"id"`
	TaskID string `json:"task_id"`
	StepID string `json:"step_id"`
	// Kind: confirm | choice | input.
	Kind    string   `json:"kind"`
	Prompt  string   `json:"prompt"`
	Options []string `json:"options"`
	// Token: SHA-256, 与现有 waterfall token 机制同构.
	Token     string `json:"token"`
	Status    string `json:"status"`
	DecidedBy string `json:"decided_by"`
	DecidedAt int64  `json:"decided_at"`
	Comment   string `json:"comment"`
	CreatedAt int64  `json:"created_at"`
}

// StepRun 状态 (契约 §5.2 task_step_runs.status).
const (
	StepRunRunning   = "running"
	StepRunSucceeded = "succeeded"
	StepRunFailed    = "failed"
	StepRunSkipped   = "skipped"
	StepRunTimeout   = "timeout"
)

// TaskStepRun 是每步执行明细 (契约 §5.2).
type TaskStepRun struct {
	ID         string         `json:"id"`
	TaskID     string         `json:"task_id"`
	StepID     string         `json:"step_id"`
	Attempt    int            `json:"attempt"`
	Status     string         `json:"status"`
	Input      map[string]any `json:"input"`
	Output     map[string]any `json:"output"`
	Error      string         `json:"error"`
	DurationMs int64          `json:"duration_ms"`
	StartedAt  int64          `json:"started_at"`
	EndedAt    int64          `json:"ended_at"`
}

// Compensation 状态 —— 补偿台账 (Phase 2 新增).
//
// ★ 为什么需要独立的台账 (而不是复用 task_step_runs):
//
//	task_step_runs 记录"步骤做了什么", 是**执行审计**;
//	补偿台账记录"这个副作用**如何撤销**", 是**恢复语义**.
//
//	不可逆副作用 (拨号/发短信/改配置) 失败后, 系统必须能:
//	  1. 知道哪些副作用已经发生 (不能重复发生);
//	  2. 知道每个副作用的补偿动作是什么;
//	  3. 按**逆序**执行补偿 (Saga 语义) —— 后发生的先撤销.
//
//	与 effect.Ledger 的关系:
//	  - effect.Ledger 保证**单次**副作用的 at-most-once (幂等键维度);
//	  - 补偿台账保证**多次**副作用的 exactly-once-compensate (任务维度).
//	两者互补, 不是替代.
const (
	// CompPending 待补偿.
	CompPending = "pending"
	// CompDone 已补偿.
	CompDone = "done"
	// CompFailed 补偿失败 (需人工介入).
	CompFailed = "failed"
	// CompSkipped 免补偿 (该副作用设计为不可逆, 如已送达的短信).
	CompSkipped = "skipped"
)

// Compensation 是补偿台账的一条记录.
type Compensation struct {
	ID     string `json:"id"`
	TaskID string `json:"task_id"`
	// StepID: 产生该副作用的步骤.
	StepID string `json:"step_id"`
	// Seq: 逆序补偿的依据 (越大越先补偿).
	Seq int `json:"seq"`
	// EffectKey: 幂等键 (与 effect.Ledger 的 CanonicalHash 同构).
	EffectKey string `json:"effect_key"`
	// Action: 补偿动作名 (由注册的补偿器解析).
	Action string `json:"action"`
	// Payload: 补偿所需参数 (JSON).
	Payload map[string]any `json:"payload"`
	// Status: pending|done|failed|skipped.
	Status string `json:"status"`
	// Reversible: false ⇒ 免补偿 (Skipped).
	Reversible    bool   `json:"reversible"`
	Error         string `json:"error"`
	CreatedAt     int64  `json:"created_at"`
	CompensatedAt int64  `json:"compensated_at"`
}

// Compensator 是补偿动作的执行器.
//
// 签名与 effect.Executor 同构 (ack, outcome, error), 便于复用同一套
// "已送达/未送达/未知" 三态语义.
type Compensator func(ctx Context, payload map[string]any) (ack string, outcome Outcome, err error)

// Context 是编排层的最小上下文抽象.
//
// ★ 为什么要自己定义而不是直接用 context.Context:
//
//	补偿器与 Agent 执行器可能需要**引擎内部状态** (如当前 step 的 checkpoint
//	序号), 放在 Context 里可以让补偿台账在执行补偿时**追加 checkpoint**
//	(否则补偿动作对审计是不可见的 —— 这是 Saga 实现最常见的漏洞).
type Context interface {
	context.Context
	// Checkpoint 追加一条 checkpoint 事件.
	Checkpoint(event, stepID string, state map[string]any) error
	// TaskID 返回当前任务 ID.
	TaskID() string
	// Scope 返回本次执行的声明范围.
	//
	// ★ 执行器**只能**从这里取范围 —— 这是"过滤参数不会被丢弃"的
	//   结构性保证 (审计证明 T2).
	//
	// ★ 这是一个**有意的破坏性变更**: 宁可编译期报错 (所有实现都要改),
	//   也不让范围悄悄缺失 —— 后者会让 Agent 静默退化成"查全部摄像头".
	Scope() scope.Scope
	// UserID 返回当前执行的用户 ID (用于把范围与会话绑定).
	UserID() string
}

// Outcome 是副作用结果三态 (与 effect.Outcome 同构).
type Outcome int

const (
	// OutcomeDone 对方已确认.
	OutcomeDone Outcome = iota
	// OutcomeNotDelivered 确定未送达 (重试安全).
	OutcomeNotDelivered
	// OutcomeUnknown 可能已发生 (禁止自动重试).
	OutcomeUnknown
)

// NowFunc 是时钟 (便于测试注入).
type NowFunc func() time.Time
