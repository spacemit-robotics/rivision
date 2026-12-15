// =============================================================================
// P3-B (2026-10-16) 智能提示类型定义
// 客观依据: smart_tip 是通用信息推送, 告警只是 type="alert" 输入之一.
//   字段设计参考后端 internal/api/handlers.go:SmartTip struct.
// =============================================================================

export type SmartTipType =
  | 'alert'      // 告警 (来自 manage_alert)
  | 'system'     // 系统事件 (worker offline, 摄像头掉线)
  | 'business'   // 业务建议 (库存告急, 客流异常)
  | 'task'       // 任务完成 (报告生成, 巡检完成)
  | 'collab'     // 协作 (他人确认, 任务分派)
  | 'learning'   // 学习/优化 (AI 学到你常忽略某类告警)

export type SmartTipLevel = 'critical' | 'high' | 'medium' | 'low' | 'info'

export type SmartTipStatus = 'unread' | 'read' | 'dismissed' | 'acted'

export interface SmartTip {
  id: string
  user_id: string
  type: SmartTipType
  level: SmartTipLevel
  title: string
  body: string
  payload: Record<string, any>
  source: string
  status: SmartTipStatus
  created_at: number
  // ★ 2026-10-16 fix: 加 read_at/acted_at (对齐后端 SmartTip struct)
  //   0 = 未读/未处理; 非 0 = Unix 秒
  read_at?: number
  acted_at?: number
  action_url?: string
  action_query?: string
  // ★ P0 FIX (2026-10-21, bug #llm-cannot-extract-alert-id-from-nl-query):
  //   action_context = 结构化 key=value 上下文, 只发给 LLM, 用户看不到.
  //   例: "alert_id=alert-abc123, camera_id=cam-0341, alert_type=intrusion"
  //   为空时降级用 action_query 原文 (兼容旧 tip).
  action_context?: string
}
