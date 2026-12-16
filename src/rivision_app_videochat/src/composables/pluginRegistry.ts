/**
 * pluginRegistry - 集中式 Handler 注册
 *
 * 在 App 启动时 (main.ts 或 App.vue) 调用一次 registerAllHandlers(),
 * 把所有 plugin type → component 映射注册到 usePluginRegistry.
 *
 * 借鉴 videodb-chat:
 *   registerMessageHandler("video", ChatVideo)
 *   registerMessageHandler("search_results", ChatSearchResults)
 *   ...
 * (videodb-chat/src/components/chat/ChatInterface.vue:519-521)
 *
 * 优势:
 *  - 新增 plugin type 只改这一个文件
 *  - 单元测试时可以用一个 mock registry 替换
 *  - 不会污染 PluginRenderer.vue
 */

import { usePluginRegistry } from '@/composables/usePluginRegistry'

// 静态导入所有 handler 组件 (异步组件不必要, 这些都是小卡片)
import AlertCard from '@/components/chat/plugins/AlertCard.vue'
// ★ P0 FIX (2026-10-21, bug #alert-list-no-card): alert_list 是**列表**容器,
//   必须用会遍历 alerts[] 的 AlertListCard, 不能用单条的 AlertCard.
//   之前注册成 AlertCard → 后端返回 23 条告警但前端一张卡都不渲染, 只剩 markdown 摘要.
import AlertListCard from '@/components/chat/plugins/AlertListCard.vue'
import AlertGroupCard from '@/components/chat/plugins/AlertGroupCard.vue'
import AlertAnalysisCard from '@/components/chat/plugins/AlertAnalysisCard.vue'
import AcknowledgeCard from '@/components/chat/plugins/AcknowledgeCard.vue'
import EscalateCard from '@/components/chat/plugins/EscalateCard.vue'
import IgnoreCard from '@/components/chat/plugins/IgnoreCard.vue'
import PushCard from '@/components/chat/plugins/PushCard.vue'
import UndoCard from '@/components/chat/plugins/UndoCard.vue'
// ★ P0 FIX (2026-10-22, bug #alert-group-ack-dead): 整组确认回执卡片
//   后端 batch_acknowledge 完成后 emit 'ack_group_result', 没有 handler 会渲染成 UnknownPlugin.
import AckGroupResultCard from '@/components/chat/plugins/AckGroupResultCard.vue'
// 2026-10-16 撤回 ConfirmCard 注册: 现有 chat store 已有 ConfirmDialog 弹窗
// (stores/chat.ts:686 处理 action_type=confirm_required), 不需要走 plugin.
import VideoClipList from '@/components/chat/plugins/VideoClipList.vue'
// ★ P0 FIX (2026-10-30, bug #episode-results-not-rendered):
//   episode_results 是**事件级叙事** (title/summary/outcome/actors/actions),
//   与 search_results 的**帧级截图**语义粒度不同.
//   ⇒ 专用 EpisodeCard, 不可复用 VideoClipList (张冠李戴会让用户误解).
import EpisodeCard from '@/components/chat/plugins/EpisodeCard.vue'
import VideoCard from '@/components/chat/plugins/VideoCard.vue'
import TrendChart from '@/components/chat/plugins/TrendChart.vue'
import SummaryCard from '@/components/chat/plugins/SummaryCard.vue'
import AdviceList from '@/components/chat/plugins/AdviceList.vue'
import ReportViewer from '@/components/chat/plugins/ReportViewer.vue'
import CustomerInsightCard from '@/components/chat/plugins/CustomerInsightCard.vue'
import SOPComplianceCard from '@/components/chat/plugins/SOPComplianceCard.vue'
import EfficiencyCard from '@/components/chat/plugins/EfficiencyCard.vue'
import SalesCoachCard from '@/components/chat/plugins/SalesCoachCard.vue'
import UserFormCard from '@/components/chat/plugins/UserFormCard.vue'
import AgentFormCard from '@/components/chat/plugins/AgentFormCard.vue'
// ★ S-D (2026-10-28): 通用数据卡片 + 热力图专用卡片
import DataCard from '@/components/chat/plugins/DataCard.vue'
import AttentionHeatmapCard from '@/components/chat/plugins/AttentionHeatmapCard.vue'
// ★ 2026-11-02 新增: 价值层入口卡片 (goal / recipe / SOP / HITL 审批).
import GoalResultCard from '@/components/chat/plugins/GoalResultCard.vue'
// ★ S-D: 单一事实来源 —— 后端 emit type ↔ 前端渲染组件
import { PLUGIN_TYPE_MAP } from '@/composables/pluginTypeMap'

/**
 * SEMANTIC_COMPONENTS: strategy='semantic' 的 type → 已有语义组件.
 *
 * 只包含**语义确实匹配**的类型; 不匹配的一律落到 DataCard
 * (宁可渲染成通用表格, 也不要渲染成语义错误的卡片 —— 后者更危险:
 *  用户会以为看到的就是它, 实际是另一种数据).
 */
const SEMANTIC_COMPONENTS: Record<string, any> = {
  search_results: VideoClipList,
  // ★ P0 FIX (2026-10-30, bug #episode-results-not-rendered):
  //   见 import 处的说明 —— 事件级 vs 帧级, 必须分开渲染.
  episode_results: EpisodeCard,
  alert_list: AlertListCard,
  trend: TrendChart,
  summary: SummaryCard,
  advice_list: AdviceList,
  report: ReportViewer,
  customer_insight: CustomerInsightCard,
  customer_profile: CustomerInsightCard,
  customer_preference: CustomerInsightCard,
  sop_violation: SOPComplianceCard,
  efficiency_analysis: EfficiencyCard,
  fall_detected: AlertCard,
  frigate_alert: AlertCard,
  media_clip: VideoClipList,
  video_edited: VideoCard,
  alert_analysis: AlertAnalysisCard,
  acknowledge_result: AcknowledgeCard,
  escalate_result: EscalateCard,
  ignore_result: IgnoreCard,
  push_notification: PushCard,
  undo_acknowledge_result: UndoCard,
  undo_ignore_result: UndoCard,
  undo_escalate_result: UndoCard,
  alert_group: AlertGroupCard,
  ack_group_result: AckGroupResultCard,
  agent_list: AgentFormCard,
  agent_detail: AgentFormCard,
  agent_stats: AgentFormCard,
  agent_status: AgentFormCard,
  audit_log: AgentFormCard,
  user_list: UserFormCard,
  user_detail: UserFormCard,
  user_created: UserFormCard,
  user_updated: UserFormCard,
  user_deleted: UserFormCard,
  password_reset: UserFormCard,
  sales_coach_stage: SalesCoachCard,
}

/**
 * SPECIALIZED_COMPONENTS: strategy='specialized' 的 type → **专用**组件.
 *
 * ★ 为什么必须单独一张表 (而不是像之前那样"所有 specialized 都渲染成热力图"):
 *   之前 registerStrategyMappings 里 specialized 分支无条件注册
 *   AttentionHeatmapCard, 看起来能跑, 实则把任何专用类型都画成热力图 ——
 *   **张冠李戴**, 与 alert_list→AlertCard 那次同类 bug 一样危险.
 *
 *   正确做法: specialized 类型必须**逐一**列出对应组件;
 *   新增 specialized 类型时若忘记登记, 契约测试会失败 (见下).
 */
export const SPECIALIZED_COMPONENTS: Record<string, any> = {
  attention_heatmap: AttentionHeatmapCard,
  // ★ 2026-11-02: goal / recipe / HITL 价值层的入口卡片.
  //   渲染: 匹配到的流程 + SOP 步骤 + 人工审批按钮.
  goal_result: GoalResultCard,
}

/**
 * 一次性注册所有 plugin handler
 * App 启动时调用即可.
 */
export function registerAllHandlers(): void {
  const { registerHandler } = usePluginRegistry()

  // ---- 一对一映射 (核心 6 个) ----
  // 2026-10-14: 视频片段 → 事件截图 (流媒体不存历史)
  registerHandler('search_results', VideoClipList, { description: '事件截图列表 (流媒体不存历史, 仅显示事件触发时的截图)' })
  registerHandler('alert_list', AlertListCard, { description: '告警列表容器 (遍历 alerts[] 渲染 N 张 AlertCard)' })
  registerHandler('trend', TrendChart, { description: '趋势图表' })
  registerHandler('summary', SummaryCard, { description: '总结卡片' })
  registerHandler('advice_list', AdviceList, { description: '建议列表' })
  registerHandler('report', ReportViewer, { description: '报告查看器' })

  // ---- 媒体类 (Phase 3) ----
  registerHandler('media_clip', VideoClipList, { description: '媒体事件截图列表 (复用 EventScreenshotList)' })
  registerHandler('video_edited', VideoCard, { description: '编辑后的媒体单条卡片' })

  // ---- Phase 2 业务类 (修正 v1 的张冠李戴: 不再把 4 个都路由到 AlertCard) ----
  registerHandler('customer_insight', CustomerInsightCard, { description: '客户洞察卡片' })
  registerHandler('sop_violation', SOPComplianceCard, { description: 'SOP 违规卡片' })
  registerHandler('efficiency_analysis', EfficiencyCard, { description: '效率分析卡片' })

  // ---- P1 管理类 Agent UI ----
  registerHandler('user_list', UserFormCard, { description: '用户列表 (manage_users)' })
  registerHandler('user_detail', UserFormCard, { description: '用户详情 (manage_users)' })
  registerHandler('user_created', UserFormCard, { description: '用户已创建 (manage_users)' })
  registerHandler('user_updated', UserFormCard, { description: '用户已更新 (manage_users)' })
  registerHandler('user_deleted', UserFormCard, { description: '用户已删除 (manage_users)' })
  registerHandler('password_reset', UserFormCard, { description: '密码已重置 (manage_users)' })
  registerHandler('agent_list', AgentFormCard, { description: 'Agent列表 (manage_agents)' })
  registerHandler('agent_status', AgentFormCard, { description: 'Agent状态变更 (manage_agents)' })
  registerHandler('agent_stats', AgentFormCard, { description: 'Agent统计 (manage_agents)' })
  registerHandler('agent_detail', AgentFormCard, { description: 'Agent详情 (manage_agents)' })
  registerHandler('audit_log', AgentFormCard, { description: '审计日志 (manage_agents)' })

  // ---- Phase 3 告警类 ----
  // fall_detected / frigate_alert: 暂用 AlertCard (P1: 后续可独立 FallAlertCard)
  registerHandler('fall_detected', AlertCard, { description: '跌倒告警 (复用 AlertCard)' })
  registerHandler('frigate_alert', AlertCard, { description: 'Frigate 告警 (复用 AlertCard)' })

  // ---- P0-C (2026-10-16) 告警分析/操作类 ----
  // 之前这 5 个 plugin type 走 UnknownPlugin 兜底, 用户看到灰色 JSON.
  // 现在每个都有专用组件.
  registerHandler('alert_analysis',    AlertAnalysisCard, { description: '告警深挖 (截图 + VLM + 5min 上下文 + LLM 决策)' })
  registerHandler('acknowledge_result', AcknowledgeCard,  { description: '告警已确认卡片' })
  registerHandler('escalate_result',    EscalateCard,     { description: '告警已升级卡片 (P0-A 修复: 保留 pending, 通知值班)' })
  registerHandler('ignore_result',      IgnoreCard,       { description: '告警已忽略卡片 (标为误报, 加入 ML 训练集)' })
  registerHandler('push_notification',  PushCard,         { description: '告警已推送卡片 (5 通道状态)' })
  // ---- P3-C (2026-10-16) 告警归并 ----
  registerHandler('alert_group',         AlertGroupCard,   { description: '归并告警组 (同 camera+type 5min 内 N 条合并)' })
  // 注: confirm_required 走 chat store 的 ConfirmDialog, 不注册为 plugin (见 stores/chat.ts:686).

  // ---- P2 (2026-10-16) 撤销 ----
  registerHandler('undo_acknowledge_result', UndoCard, { description: '撤销确认结果' })
  registerHandler('undo_ignore_result',      UndoCard, { description: '撤销忽略结果' })
  registerHandler('undo_escalate_result',    UndoCard, { description: '撤销升级结果' })

  // ---- P0 FIX (2026-10-22, bug #alert-group-ack-dead) ----
  registerHandler('ack_group_result', AckGroupResultCard, { description: '整组确认回执 (逐条结果 + 逐条撤销)' })

  // ══════════════════════════════════════════════════════════════════════
  // ★ S-D (2026-10-28): 契约对齐 —— 由映射表统一注册剩余全部类型
  // ══════════════════════════════════════════════════════════════════════
  //
  // 背景: 后端 11 个 Agent emit 77 种 type, 此前只注册 34 种,
  //       缺口 49 种 → 线上全走 UnknownPlugin (渲染 JSON 原文).
  //       已实测: manage_camera 发出的 "camera_list" 无 handler.
  //
  // 解法: PLUGIN_TYPE_MAP 是**单一事实来源**, 按渲染需求分 3 档:
  //   specialized → 专用组件 (需专用视觉表达, 如 canvas 热力图)
  //   semantic    → 复用语义匹配的已有组件
  //   generic     → DataCard 运行时识别 payload 形状
  //
  // 契约 (由 pluginTypeMap.contract.test.ts 强制):
  //   后端 emit 的每个 type 都必须有映射, 否则测试失败.
  registerStrategyMappings(registerHandler)
}

/**
 * 按 PLUGIN_TYPE_MAP 注册所有类型.
 *
 * 分工: 上面的显式 registerHandler 负责"有专用组件"的类型 (表达力优先),
 *       本函数负责"映射表里声明了 strategy 的全部类型".
 *       显式注册优先 (同 type 后注册会覆盖, 故先跑本函数再跑显式注册更安全;
 *       但当前实现里两者 type 集合不相交, 顺序无关).
 */
function registerStrategyMappings(
  registerHandler: (t: string, c: any, o?: { description?: string }) => void,
): void {
  for (const [type, mapping] of Object.entries(PLUGIN_TYPE_MAP)) {
    switch (mapping.strategy) {
      case 'specialized':
        registerHandler(type, SPECIALIZED_COMPONENTS[type] ?? DataCard, {
          description: `专用组件: ${mapping.title ?? type}`,
        })
        break
      case 'semantic':
        registerHandler(type, SEMANTIC_COMPONENTS[type] ?? DataCard, {
          description: `语义组件: ${mapping.title ?? type}`,
        })
        break
      case 'generic':
      default:
        registerHandler(type, DataCard, {
          description: `通用卡片: ${mapping.title ?? type}`,
        })
        break
    }
  }
}
