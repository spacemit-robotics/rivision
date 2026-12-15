/**
 * Plugin Types for rivision_app_videochat
 * Based on spec.md §14.3.1
 */

// ============================================================================
// Core Event Types
// ============================================================================

/** SSE event from backend */
export interface SSEEvent {
  type: string
  agent_name?: string
  payload: Record<string, any>
  timestamp?: string
}

/** Chat message in the UI
 * 注: ChatMessage 与 AgentStep 的"权威"定义在 types/index.ts
 * (plugin.ts 只通过 export * from './plugin' 被 index.ts 重新导出, 所以会自动合并)
 */
// 实际定义见 types/index.ts

// ============================================================================
// Plugin Payload Types (spec.md §14.3.1)
// ============================================================================

export type PluginType =
  | 'search_results'
  | 'alert_list'
  | 'trend'
  | 'summary'
  | 'customer_insight'
  | 'sop_violation'
  | 'efficiency_analysis'
  | 'fall_detected'
  | 'frigate_alert'
  | 'media_clip'
  | 'video_edited'
  | 'advice_list'
  | 'report'
  // ---- P0-C (2026-10-16) 告警分析/操作类 ----
  | 'alert_analysis'
  | 'acknowledge_result'
  | 'escalate_result'
  | 'ignore_result'
  | 'push_notification'
  // ---- P2 (2026-10-16) 撤销 ----
  | 'undo_acknowledge_result'
  | 'undo_ignore_result'
  | 'undo_escalate_result'
  // ---- P3-C (2026-10-16) 归并 ----
  | 'alert_group'
  // ---- P0 FIX (2026-10-22, bug #alert-group-ack-dead) 整组确认回执 ----
  | 'ack_group_result'
  // ---- S-D (2026-10-28): 契约对齐 ----
  //   后端 11 个 Agent emit 77 种 type, 此前只覆盖 34 种, 缺口 49 种
  //   全部走 UnknownPlugin (渲染 JSON 原文).
  //   ★ 完整清单以 pluginTypeMap.ts 的 PLUGIN_TYPE_MAP 为**单一事实来源**,
  //     由 tests/unit/pluginTypeMap.contract.test.ts 对照后端源码强制同步.
  //   这里保留手写 union 仅用于 IDE 补全提示; 真正的完备性由契约测试保证.
  | 'attention_heatmap'
  | 'camera_list'
  | 'camera_status'
  | 'live_stream'
  | 'video_playback'
  | 'snapshot'
  | 'security_audit_report'
  | 'customer_profile'
  | 'customer_preference'
  | 'customer_segments'
  | 'product_recommendation'
  | 'sales_coach_stage'
  | 'sop_compliance'
  | 'sop_checklist'
  | 'sop_progress'
  | 'violation_analysis'
  | 'workstation_stats'
  | 'bottleneck_analysis'
  | 'sop_comparison'
  | 'optimization_suggestions'
  | 'fall_detection_result'
  | 'emergency_call_result'
  | 'emergency_check_result'
  | 'health_summary'
  | 'activity_timeline'
  | 'daily_health_report'
  | 'daily_life_summary'
  | 'family_report'
  | 'anomaly_detection_result'
  | 'member_activity_analysis'
  | 'routine_analysis'
  | 'frigate_alert_check'
  | 'frigate_camera_status'
  | 'frigate_daily_report'
  | 'frigate_events'
  | 'frigate_subscription'
  | 'media_search_results'
  | 'media_timeline'
  | 'media_by_person'
  | 'media_by_location'
  | 'media_by_event'
  | 'media_favorites'
  | 'video_clip_result'
  | 'video_highlights_result'
  | 'video_merge_result'
  | 'video_music_result'
  | 'video_subtitles_result'
  | 'video_compile_result'
  | 'result'

/** Base plugin payload */
export interface BasePluginPayload {
  type: PluginType
  agent_name?: string
  /** 进度消息 (来自 SSE progress 事件) */
  status_message?: string
  /** 进度百分比 (0-100, 来自 SSE progress 事件) */
  percent?: number
  /** 状态 (progress | success | error) */
  status?: 'progress' | 'success' | 'error'
  [key: string]: any
}

// ============================================================================
// search_results → EventScreenshotList (原 VideoClipList)
// 2026-10-14: 因流媒体不存历史, 视频片段概念改为"事件触发的截图"
// ============================================================================

/**
 * 事件截图 (原 VideoClip).
 * - thumbnail_url: 事件发生时的摄像头截图 (必有, 大图)
 * - start_time: 事件时间 (秒, 既是 start 也是 end, 截图无时长)
 * - 不再有 video_url / end_time / duration 字段
 */
export interface EventScreenshot {
  id: string
  camera_id: string
  camera_name?: string
  /** 事件时间戳 (秒) */
  timestamp: number
  thumbnail_url?: string
  confidence: number
  description?: string
  tags?: string[]
}

/** @deprecated 别名, 保留向后兼容. 新代码请用 EventScreenshot. */
export interface VideoClip {
  id: string
  camera_id: string
  camera_name?: string
  start_time: number
  end_time: number
  thumbnail_url?: string
  video_url?: string
  confidence: number
  description?: string
  tags?: string[]
}

export interface SearchResultsPayload extends BasePluginPayload {
  type: 'search_results'
  /** 兼容后端 results 数组, 内部统一映射为 EventScreenshot */
  results: (EventScreenshot | VideoClip)[]
  total: number
  query?: string
}

// ============================================================================
// alert_list → AlertCard
// ============================================================================

// ★ P0 根治 (2026-10-21): 补齐实际数据中存在的等级.
//   历史定义只有 low/medium/high/critical, 但后端 NormalizeLevel 会产出 info,
//   且 vision-taskd 上报的 warning 在 2026-10-16 修复前留下一批历史数据.
//   权威定义见 @/constants/alertLevel (与后端 api/level.go 对齐).
export type AlertLevel = 'info' | 'low' | 'medium' | 'high' | 'critical' | 'warning'

export interface Alert {
  id: string
  level: AlertLevel
  title: string
  description: string
  camera_id?: string
  camera_name?: string
  snapshot_url?: string
  timestamp: number
  acknowledged?: boolean
  escalated?: boolean
  tags?: string[]
}

export interface AlertListPayload extends BasePluginPayload {
  type: 'alert_list'
  alerts: Alert[]
  total?: number
}

// ============================================================================
// trend → TrendChart
// ============================================================================

export type TrendMetric =
  | 'detection_count'
  | 'alert_count'
  | 'person_count'
  | 'vehicle_count'

export type TrendGroupBy = 'hour' | 'day' | 'camera' | 'object_type'

export interface TrendValue {
  label: string
  value: number
  timestamp?: number
}

export interface TrendPayload extends BasePluginPayload {
  type: 'trend'
  metric: TrendMetric
  group_by: TrendGroupBy
  values: TrendValue[]
  time_start: number
  time_end: number
}

// ============================================================================
// summary → SummaryCard
// ============================================================================

export interface SummaryTimeline {
  time: string
  event: string
  camera?: string
}

export interface SummaryStats {
  total_events: number
  total_alerts: number
  total_detections: number
  avg_confidence?: number
  [key: string]: any
}

export interface SummaryPayload extends BasePluginPayload {
  type: 'summary'
  title?: string
  time_range: {
    start: number
    end: number
  }
  timeline: SummaryTimeline[]
  stats: SummaryStats
  highlights: string[]
  advice?: string[]
}

// ============================================================================
// customer_insight → CustomerInsightCard (Phase 2)
// ============================================================================

export interface CustomerInsightPayload extends BasePluginPayload {
  type: 'customer_insight'
  customer_id?: string
  customer_name?: string
  behavior: {
    interest_points: string[]
    dwell_time?: number
    actions?: string[]
  }
  recommendation: string
  actions?: Array<{
    label: string
    type: string
    payload?: any
  }>
}

// ============================================================================
// sop_violation → SOPViolationCard (Phase 2)
// ============================================================================

export interface SOPViolationPayload extends BasePluginPayload {
  type: 'sop_violation'
  worker_id?: string
  worker_name?: string
  station?: string
  violation_type: string
  severity: 'low' | 'medium' | 'high' | 'critical'
  video_clip?: VideoClip
  advice?: string
}

// ============================================================================
// efficiency_analysis → EfficiencyCard (Phase 2)
// ============================================================================

export interface EfficiencySuggestion {
  priority: 'high' | 'medium' | 'low'
  target: string
  issue: string
  suggestion: string
}

export interface EfficiencyAnalysisPayload extends BasePluginPayload {
  type: 'efficiency_analysis'
  station: string
  station_id?: string
  current_rate: number
  baseline_rate: number
  causes: string[]
  bottlenecks?: Array<{
    workstation_id: string
    workstation_name?: string
    utilization_rate: number
    severity?: string
    violations?: number
  }>
  suggestions: EfficiencySuggestion[]
  trend_data?: TrendValue[]
}

// ============================================================================
// fall_detected → FallAlertCard (Phase 3)
// ============================================================================

export interface FallDetectedPayload extends BasePluginPayload {
  type: 'fall_detected'
  location: string
  time: number
  snapshot_url?: string
  person_name?: string
  actions_taken?: string[]
  severity: 'high' | 'critical'
}

// ============================================================================
// frigate_alert → FrigateAlertCard (Phase 3)
// ============================================================================

export interface FrigateAlertPayload extends BasePluginPayload {
  type: 'frigate_alert'
  label: string
  camera: string
  camera_name?: string
  snapshot_url?: string
  severity: 'low' | 'medium' | 'high' | 'critical'
  summary?: string
  timestamp: number
}

// ============================================================================
// media_clip → MediaClipList (Phase 3)
// ============================================================================

export interface MediaClip {
  id: string
  title?: string
  thumbnail_url?: string
  video_url: string
  duration?: number
  created_at: number
  tags?: string[]
}

export interface MediaClipPayload extends BasePluginPayload {
  type: 'media_clip'
  clips: MediaClip[]
  total: number
}

// ============================================================================
// video_edited → VideoPlayer (Phase 3)
// ============================================================================

export interface VideoEditedPayload extends BasePluginPayload {
  type: 'video_edited'
  url: string
  duration?: number
  title?: string
  actions?: Array<{
    label: string
    type: string
    payload?: any
  }>
}

// ============================================================================
// action events
// ============================================================================

export type ActionType =
  | 'acknowledge_alert'
  | 'escalate_alert'
  | 'play_video'
  | 'download_clip'
  | 'send_notification'
  | 'generate_quote'
  | 'lock_inventory'
  | 'call_emergency'
  | 'apply_coupon'
  | 'custom'

export interface ActionPayload {
  type: 'action'
  agent_name?: string
  label: string
  action_type: ActionType
  payload: Record<string, any>
}

// ============================================================================
// Advice List
// ============================================================================

export interface AdviceItem {
  id: string
  title: string
  description: string
  priority: 'low' | 'medium' | 'high'
  category?: string
  actions?: Array<{
    label: string
    type: string
  }>
}

export interface AdviceListPayload extends BasePluginPayload {
  type: 'advice_list'
  items: AdviceItem[]
  topic?: string
}

// ============================================================================
// Report
// ============================================================================

export interface ReportPayload extends BasePluginPayload {
  type: 'report'
  title: string
  content: string
  format: 'markdown' | 'html' | 'pdf'
  time_range?: {
    start: number
    end: number
  }
  metadata?: Record<string, any>
}

// ============================================================================
// Union type for all plugin payloads
// ============================================================================

export type PluginPayload =
  | SearchResultsPayload
  | AlertListPayload
  | TrendPayload
  | SummaryPayload
  | CustomerInsightPayload
  | SOPViolationPayload
  | EfficiencyAnalysisPayload
  | FallDetectedPayload
  | FrigateAlertPayload
  | MediaClipPayload
  | VideoEditedPayload
  | AdviceListPayload
  | ReportPayload
  | BasePluginPayload

// ============================================================================
// Action Events
// ============================================================================

export interface PluginAction {
  label: string
  type: 'primary' | 'secondary' | 'danger' | 'ghost'
  action_type: ActionType
  payload: Record<string, any>
}
