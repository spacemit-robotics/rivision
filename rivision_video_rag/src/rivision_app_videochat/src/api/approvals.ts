/**
 * approvals.ts - 编排审批 (HITL) 的 API 客户端.
 *
 * ═══════════════════════════════════════════════════════════════════════════
 * 价值层人机协同的**前端入口** (2026-11-02 新增)
 * ═══════════════════════════════════════════════════════════════════════════
 *
 * 【为什么必须有这个文件】
 *
 *   后端的 HITL 链路 (2026-10-30 已实现, 2026-11-02 线上验证通过):
 *     Goal → Recipe DAG → StepHuman 挂起 → TaskApproval → 人工 decide
 *           → Resume 恢复 → 终态 → Deliverer 投递
 *
 *   但**前端完全没有消费这一层**:
 *     - api/ 目录下无 approvals.ts;
 *     - pluginTypeMap 里无审批相关 type;
 *     - 聊天界面里无审批卡片.
 *
 *   实测 (2026-11-02, 浏览器端 e2e):
 *     浏览器发一句话 → 后端 goal/task 全部正常 → 任务挂在 waiting_human
 *     → 审批已落库 (appr-task-xxx-s3, status=pending)
 *     → **浏览器界面无任何提示** ⇒ 用户永远不知道要确认
 *     ⇒ 人在回路被"人在"这一环断掉.
 *
 *   本文件补上"人在回路"的**最后一公里**.
 */

import client from './client'

/** 审批状态 */
export type ApprovalStatus = 'pending' | 'approved' | 'rejected' | 'expired' | 'cancelled'

/** 审批类型 */
export type ApprovalKind = 'confirm' | 'input' | 'choice'

/**
 * 后端 TaskApproval 的前端视图.
 *
 * ★ 字段与后端 internal/orchestration/types.go 的 TaskApproval 严格对齐:
 *   id, task_id, step_id, kind, prompt, options, token, status,
 *   decided_by, decided_at, comment, created_at
 */
export interface Approval {
  id: string
  task_id: string
  step_id: string
  kind: ApprovalKind
  prompt: string
  /** 选项 (kind=choice 时非空) */
  options: string[] | null
  /** 令牌 (与 waterfall 同构的不可篡改票据) */
  token: string
  status: ApprovalStatus
  decided_by: string
  decided_at: number
  comment: string
  created_at: number
}

/** 审批列表响应 */
export interface ApprovalListResponse {
  approvals: Approval[]
  total: number
}

/**
 * 拉取审批列表.
 *
 * ★ 为什么支持 status 过滤:
 *   审批是**持久化**的, 不像 SSE 那样一次性.
 *   页面刷新 / 用户中途离开 ⇒ 审批还在 pending.
 *   ⇒ 前端挂载时必须主动拉一次, 否则会漏掉"刷新前就挂起"的审批.
 */
export async function listApprovals(
  status?: ApprovalStatus,
  signal?: AbortSignal
): Promise<Approval[]> {
  const params = status ? { status } : {}
  const res = await client.get<ApprovalListResponse>('/orch/approvals', { params, signal })
  return res.data?.approvals ?? []
}

/**
 * 提交审批决定.
 *
 * ★ 关键: 后端在审批通过后会**自动触发任务恢复**
 *   (handleApprovalDecide → resumeAfterApproval),
 *   所以前端只需提交决定, **不需要**再手动调 resume.
 *
 * ★ 注意后端字段名是 `note` 不是 `comment`
 *   (见 hub internal/api/orchestration_handlers.go: handleApprovalDecide).
 *   写错会导致 note 静默丢失 (Go 的 ShouldBindJSON 不报错).
 */
export async function decideApproval(
  approvalId: string,
  decision: 'approve' | 'reject',
  note?: string
): Promise<Approval> {
  const res = await client.post<Approval>(
    `/orch/approvals/${encodeURIComponent(approvalId)}/decide`,
    { decision, note: note ?? '' }
  )
  return res.data
}

/**
 * 拉取任务详情 (用于展示任务当前状态/步骤进度).
 */
export interface OrchestrationTask {
  id: string
  goal_id: string
  recipe_id: string
  recipe_version: number
  status: string
  current_steps: string[] | null
  inputs: Record<string, unknown>
  outputs: Record<string, unknown>
  error: string
  paused_reason: string
  started_at: number
  ended_at: number
}

/**
 * 拉取任务.
 */
export async function getTask(taskId: string, signal?: AbortSignal): Promise<OrchestrationTask> {
  const res = await client.get<OrchestrationTask>(
    `/orch/tasks/${encodeURIComponent(taskId)}`,
    { signal }
  )
  return res.data
}
