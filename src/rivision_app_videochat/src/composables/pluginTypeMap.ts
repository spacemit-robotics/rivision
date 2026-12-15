/**
 * pluginTypeMap - 后端 data event type ↔ 前端渲染组件 的**单一事实来源**
 *
 * ═══════════════════════════════════════════════════════════════════════════
 * S-D (2026-10-28): 插件契约对齐
 * ═══════════════════════════════════════════════════════════════════════════
 *
 * 【问题】后端 11 个 Agent emit 77 种 data event type, 前端只注册 34 种.
 *   缺口 49 种 → 线上全部走 UnknownPlugin, 渲染成 JSON 原文.
 *   已实测确认: manage_camera 发出的 "camera_list" 在前端无 handler,
 *   PluginRenderer 走 FallbackRenderer → UnknownPlugin → JSON.stringify(plugin).
 *
 * 【为什么不能逐个补组件】
 *   49 个专用 .vue ≈ 4000 行样板, 且后端每加一个 Agent 就再产生一批新类型,
 *   样板永远追不上 —— 这是"逐字段手工搬运"模式的必然结果 (与 F20 bbox 蒸发同源).
 *
 * 【本文件的解法】把"类型 → 组件"的映射收敛到**一张表**, 并按渲染需求分 3 档:
 *
 *   1. 专用组件 (SPECIALIZED)  — 需要专用视觉表达, 必须专门实现
 *      例: attention_heatmap 需 canvas 画热力图
 *
 *   2. 语义组件 (SEMANTIC)     — 已有组件的语义正好匹配, 直接复用
 *      例: customer_profile → CustomerInsightCard (它本来就渲染 profile)
 *
 *   3. 通用组件 (GENERIC)      — payload 是同构的键值/列表, 由 DataCard 运行时识别
 *      例: camera_list / video_clip_result / sop_progress ...
 *
 * 【不变式】(由 contract test 强制)
 *   后端 emit 的每一个 type, 都必须能在本文件中找到映射.
 *   这条不变式是防止"第 50 个缺口"出现的唯一机制.
 */

/** 渲染策略 */
export type RenderStrategy =
  | 'specialized'  // 专用组件
  | 'semantic'     // 复用已有语义组件
  | 'generic'      // 通用 DataCard

export interface PluginTypeMapping {
  /** 策略 */
  strategy: RenderStrategy
  /** 中文标题 (通用组件用) */
  title?: string
  /** 备注: 说明为何是这个策略 */
  note?: string
}

/**
 * 完整的 type → 映射表.
 *
 * ★ 键必须与后端 emit 的 type 字面量**完全一致** (snake_case).
 *   后端定义见: src/rivision_hub/hub_app/internal/agent/agents/**
 */
export const PLUGIN_TYPE_MAP: Record<string, PluginTypeMapping> = {
  // ──────────────────── 通用 (ToB 通用 Agent) ────────────────────
  search_results:      { strategy: 'semantic', title: '搜索结果' },
  // ★ P0 FIX (2026-10-30, bug #episode-results-not-rendered):
  //   episode_results 是**事件级叙事** (跨帧聚合的 title/summary/outcome/actions),
  //   与 search_results 的**帧级截图**是不同语义粒度.
  //   ⇒ 必须专用组件 EpisodeCard, 不能复用 VideoClipList (张冠李戴).
  episode_results:     { strategy: 'semantic', title: '事件记录' },
  alert_list:          { strategy: 'semantic', title: '告警列表' },
  trend:               { strategy: 'semantic', title: '趋势' },
  summary:             { strategy: 'semantic', title: '摘要' },
  advice_list:         { strategy: 'semantic', title: '建议列表' },
  report:              { strategy: 'semantic', title: '报告' },

  // ──────────────────── 编排 / 价值层 (goal / recipe / HITL) ────────────────────
  // ★ 2026-11-02 新增. 修复 bug #goal-result-not-rendered:
  //   实测 (浏览器端 e2e) 用户说"巡查一下东门昨天有没有异常" ⇒ 后端 Goal Agent
  //   产出 goal_result 事件, 但前端无 handler ⇒ 界面显示
  //   "goal_result (此类型暂未注册渲染组件)".
  //   ⇒ 用户完全看不到匹配到的流程 / SOP 步骤 / 置信度, "说句话实现目标" 在 UI 上是黑盒.
  //
  //   为何必须 specialized (不能落到 DataCard 通用卡片):
  //     payload 是嵌套结构 {recipe{...}, sop_preview{steps[]}, alternatives[]},
  //     DataCard 运行时识别会拍平成键值表, 丢掉 SOP 的**有序步骤**与**责任人**,
  //     以及 status 四态 (ready/needs_input/ambiguous/no_match) 的语义差异.
  goal_result:         { strategy: 'specialized', title: '目标执行结果',
                          note: '需专用组件: 匹配流程 + SOP 步骤 + HITL 审批入口' },

  // ──────────────────── 管理类 Agent ────────────────────
  agent_list:          { strategy: 'semantic', title: 'Agent 列表' },
  agent_detail:        { strategy: 'semantic', title: 'Agent 详情' },
  agent_stats:         { strategy: 'semantic', title: 'Agent 统计' },
  agent_status:        { strategy: 'semantic', title: 'Agent 状态' },
  audit_log:           { strategy: 'semantic', title: '审计日志' },
  user_list:           { strategy: 'semantic', title: '用户列表' },
  user_detail:         { strategy: 'semantic', title: '用户详情' },
  user_created:        { strategy: 'semantic', title: '用户已创建' },
  user_updated:        { strategy: 'semantic', title: '用户已更新' },
  user_deleted:        { strategy: 'semantic', title: '用户已删除' },
  password_reset:      { strategy: 'semantic', title: '密码已重置' },

  // ──────────────────── 告警操作类 ────────────────────
  alert_analysis:      { strategy: 'semantic', title: '告警深挖' },
  acknowledge_result:  { strategy: 'semantic', title: '已确认' },
  escalate_result:     { strategy: 'semantic', title: '已升级' },
  ignore_result:       { strategy: 'semantic', title: '已忽略' },
  push_notification:   { strategy: 'semantic', title: '已推送' },
  undo_acknowledge_result: { strategy: 'semantic', title: '撤销确认' },
  undo_escalate_result:    { strategy: 'semantic', title: '撤销升级' },
  undo_ignore_result:      { strategy: 'semantic', title: '撤销忽略' },
  alert_group:         { strategy: 'semantic', title: '告警组' },
  ack_group_result:    { strategy: 'semantic', title: '整组确认回执' },

  // ──────────────────── 零售 (customer_insight / sales_coach) ────────────────────
  // ★ attention_heatmap 需要 canvas 画热力图 ⇒ 必须专用
  attention_heatmap:   { strategy: 'specialized', title: '关注热力图',
                          note: '需 canvas 渲染 2D 热力图' },
  customer_profile:    { strategy: 'semantic', title: '客户画像' },
  customer_preference: { strategy: 'semantic', title: '客户偏好' },
  customer_segments:   { strategy: 'generic',   title: '客户分群' },
  product_recommendation: { strategy: 'generic', title: '产品推荐' },
  sales_coach_stage:   { strategy: 'semantic', title: '销售辅导阶段' },

  // ──────────────────── 安防 (manage_camera / security_audit) ────────────────────
  camera_list:         { strategy: 'generic',   title: '摄像头列表' },
  camera_status:       { strategy: 'generic',   title: '摄像头状态' },
  live_stream:         { strategy: 'generic',   title: '实时画面' },
  video_playback:      { strategy: 'generic',   title: '录像回放' },
  snapshot:            { strategy: 'generic',   title: '抓拍画面' },
  security_audit_report: { strategy: 'generic', title: '安全审计报告' },

  // ──────────────────── 工业 (sop_monitor / analyze_efficiency) ────────────────────
  sop_violation:       { strategy: 'semantic',   title: 'SOP 违规' },
  sop_compliance:      { strategy: 'generic',    title: 'SOP 合规情况' },
  sop_checklist:       { strategy: 'generic',    title: 'SOP 检查清单' },
  sop_progress:        { strategy: 'generic',    title: 'SOP 进度' },
  violation_analysis:  { strategy: 'generic',    title: '违规分析' },
  workstation_stats:   { strategy: 'generic',    title: '工位统计' },
  bottleneck_analysis: { strategy: 'generic',    title: '瓶颈分析' },
  sop_comparison:      { strategy: 'generic',    title: 'SOP 对比' },
  optimization_suggestions: { strategy: 'generic', title: '优化建议' },

  // ──────────────────── 家庭 (fall_detection / daily_life) ────────────────────
  fall_detection_result: { strategy: 'generic',  title: '跌倒检测结果' },
  emergency_call_result: { strategy: 'generic',  title: '紧急呼叫结果' },
  emergency_check_result: { strategy: 'generic', title: '紧急检查结果' },
  health_summary:      { strategy: 'generic',    title: '健康摘要' },
  activity_timeline:   { strategy: 'generic',    title: '活动时间线' },
  daily_health_report: { strategy: 'generic',    title: '每日健康报告' },
  daily_life_summary:  { strategy: 'generic',    title: '日常生活摘要' },
  family_report:       { strategy: 'generic',    title: '家庭报告' },
  anomaly_detection_result: { strategy: 'generic', title: '异常检测结果' },
  member_activity_analysis: { strategy: 'generic', title: '成员活动分析' },
  routine_analysis:    { strategy: 'generic',    title: '日常分析' },

  // ──────────────────── Frigate ────────────────────
  frigate_alert_check: { strategy: 'generic',    title: '告警检查' },
  frigate_camera_status: { strategy: 'generic',  title: '摄像头状态' },
  frigate_daily_report: { strategy: 'generic',   title: '每日报告' },
  frigate_events:      { strategy: 'generic',    title: '告警事件' },
  frigate_subscription: { strategy: 'generic',   title: '订阅信息' },

  // ──────────────────── 媒体 (media_search / video_edit) ────────────────────
  media_search_results: { strategy: 'generic',   title: '媒体检索结果' },
  media_timeline:      { strategy: 'generic',    title: '媒体时间线' },
  media_by_person:     { strategy: 'generic',    title: '按人物检索' },
  media_by_location:   { strategy: 'generic',    title: '按位置检索' },
  media_by_event:      { strategy: 'generic',    title: '按事件检索' },
  media_favorites:     { strategy: 'generic',    title: '收藏夹' },
  video_clip_result:   { strategy: 'generic',    title: '视频剪辑' },
  video_highlights_result: { strategy: 'generic', title: '精彩片段' },
  video_merge_result:  { strategy: 'generic',    title: '视频合并' },
  video_music_result:  { strategy: 'generic',    title: '背景音乐' },
  video_subtitles_result: { strategy: 'generic', title: '字幕生成' },
  video_compile_result: { strategy: 'generic',   title: '视频合成' },

  // ──────────────────── 其他 ────────────────────
  //
  // 注: 'result' 与 'customer_insight' 等 7 个历史类型已移出本表,
  //     原因与来源见下方 LEGACY_DEAD_TYPES 的逐条说明.
}

/**
 * 显式登记的**死注册** (前端注册过, 但后端从不 emit 那种 data event).
 *
 * ★ 为什么单独登记而不是直接删:
 *   这 7 个是**历史猜测性注册** —— 当年把"Agent 名字"或"结果 map 的字段名"
 *   当成了 plugin type. 它们不导致线上故障 (后端不发 ⇒ 永不命中),
 *   但保留在注册表里会:
 *     1. 误导维护者 ("这个 type 有渲染" 的错觉)
 *     2. 让"后端 emit 覆盖率"这个指标失真
 *
 *   因此: 从 PLUGIN_TYPE_MAP 移出 (那是**后端契约表**, 必须与后端一致),
 *   但在 LEGACY_DEAD_TYPES 中**显式留档**, 由契约测试强制:
 *   "任何新的死注册必须被登记" —— 防止死注册悄悄增加.
 *
 * 逐条来源 (实测):
 *   customer_insight / efficiency_analysis / fall_detected /
 *   frigate_alert / media_clip / video_edited
 *     → 这些是 **Agent 名字**, 不是 data event type.
 *       (如 fall_detected 实际是 result map 里的**字段名**,
 *        fall_detection agent 真正 emit 的是 emergency_call_result)
 *   result
 *     → chat/events.go 里的**字段名** ("result": result), 不是 event type.
 */
export const LEGACY_DEAD_TYPES: Record<string, string> = {
  customer_insight: 'Agent 名字, 非 data event type (真实 emit: customer_profile 等)',
  efficiency_analysis: 'Agent 名字, 非 data event type (真实 emit: workstation_stats 等)',
  fall_detected: 'result map 的字段名, 非 event type (真实 emit: emergency_call_result)',
  frigate_alert: 'Agent 名字, 非 data event type (真实 emit: frigate_events 等)',
  media_clip: 'Agent 名字, 非 data event type (真实 emit: media_search_results 等)',
  video_edited: 'Agent 名字, 非 data event type (真实 emit: video_clip_result 等)',
  result: 'chat/events.go 的字段名, 非 event type',
}

/**
 * 后端 emit 类型的**权威清单** (77 种).
 *
 * ★ 这份清单与 `PLUGIN_TYPE_MAP` 的键必须保持一致 ——
 *   由 `pluginTypeMap.contract.test.ts` 强制.
 *
 * 它从后端源码实测提取 (覆盖 NewDataEvent 与 agentcommon.EmitData 两条发射路径).
 */
export const BACKEND_EMIT_TYPES: string[] = [
  'ack_group_result', 'acknowledge_result', 'activity_timeline',
  'advice_list', 'agent_detail', 'agent_list', 'agent_stats', 'agent_status',
  'alert_analysis', 'alert_group', 'alert_list', 'anomaly_detection_result',
  'attention_heatmap', 'audit_log', 'bottleneck_analysis', 'camera_list',
  'camera_status', 'customer_preference', 'customer_profile',
  'customer_segments', 'daily_health_report', 'daily_life_summary',
  'emergency_call_result', 'emergency_check_result', 'escalate_result',
  // ★ P0 FIX (2026-10-30, bug #episode-results-not-rendered):
  //   episode_results 由 search_events Agent 投递 (跨帧聚合的事件叙事).
  'episode_results',
  'fall_detection_result', 'family_report', 'frigate_alert_check',
  'frigate_camera_status', 'frigate_daily_report', 'frigate_events',
  'frigate_subscription', 'goal_result', 'health_summary', 'ignore_result', 'live_stream',
  'media_by_event', 'media_by_location', 'media_by_person', 'media_favorites',
  'media_search_results', 'media_timeline', 'member_activity_analysis',
  'optimization_suggestions', 'password_reset', 'product_recommendation',
  'push_notification', 'report', 'routine_analysis',
  'sales_coach_stage', 'search_results', 'security_audit_report', 'snapshot',
  'sop_checklist', 'sop_comparison', 'sop_compliance', 'sop_progress',
  'sop_violation', 'summary', 'trend', 'undo_acknowledge_result',
  'undo_escalate_result', 'undo_ignore_result', 'user_created',
  'user_deleted', 'user_detail', 'user_list', 'user_updated',
  'video_clip_result', 'video_compile_result', 'video_highlights_result',
  'video_merge_result', 'video_music_result', 'video_playback',
  'video_subtitles_result', 'violation_analysis', 'workstation_stats',
]
