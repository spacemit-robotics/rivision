/**
 * VideoChat Agent 数据层
 *
 * 设计依据:
 *   - spec.md §4.4 定义 Agent 4 要素 (Name/Description/Parameters/Run)
 *   - spec.md §13.1.3 后端 GET /api/v1/agents 返回 {name, description, parameters, enabled, tags}
 *   - product.md 附录 B 列出 17 个 Agent 全清单
 *   - 本文件是"前端 UI 增强层", category/icon/color/defaultQuery 不在 API 返回里
 *
 * 17 个 Agent = 5 通用 + 3 ToB 安防 + 2 ToB 零售 + 2 ToB 工业 + 3 ToC 家庭 + 2 ToC 媒体
 *
 * ============================================================
 * 阶段路线 TODO
 * ============================================================
 * Phase 1 (当前, 已完成 2026-10-12):
 *   - 17 个 Agent 静态定义 + AGENT_DEFS 导出
 *   - deriveCategory() 从后端 tags 派生 category
 *   - groupByCategory() / findAgentDef() / mergeAgentWithMeta() helpers
 *   - 侧栏"智能体 (N)"组 + 3 最近 + 搜索 + 展开 (AppLayout.vue)
 *   - 主页 v18 极简空状态 + /@# chip (ChatView.vue)
 *   - useRecentAgents composable + localStorage 持久化 (SSR-safe)
 *
 * ★★ Agent 可用性 = 单一真相源 (2026-11-05) ★★
 *
 *   根因: 本文件此前硬编码 17 条 Agent, 与后端实际可用性**完全脱钩**.
 *         线上 hub_app.toml 又曾把 8 个未实装 Agent 的 enabled 从 false
 *         手工改成 true ⇒ UI 展示了用户一点就报错的入口 (视频剪辑/Frigate 桥接等).
 *
 *   修法: 可用性由**后端 registry** 说了算 (GET /api/v1/agents 返回 enabled),
 *         本文件只负责 **UI 元数据** (icon / label / 描述 / category).
 *         后端只返回**已注册**的 Agent —— 未实装/未接入的 Agent 根本不注册,
 *         因此前端只需按 agentsStore.agents (后端返回的 enabled=true 集合) 过滤,
 *         不再维护第二份"可用性"清单, 从根上消除前后端各说各话。
 *
 *   实测 (Hub 10.5.90.187, 逐个 POST /agents/{name}/invoke) 判定:
 *     - 真实可用: search_events / summarize_events / generate_advice / generate_report
 *                  / analyze_trend / manage_alert / manage_camera / security_audit
 *                  / analyze_efficiency (工业库 4 工位, 瓶颈分析真实)
 *                  / sop_monitor (需 workstation_id, 传真实 id 后正常)
 *     - 空数据:   media_search (链路通但媒体库为空)
 *     - 未就绪:   customer_insight / sales_coach (零售库无数据 → 输出"访客/¥0.00"假画像)
 *     - 误导:     fall_detection (仅按"跌倒"关键词搜文本, 无识别类别 → 谎报"未检测到跌倒")
 *     - 名不副实: daily_life (把全部检测事件当"家庭活动")
 *     - 未接入:   frigate_bridge (无 [frigate] 配置 → status=unavailable)
 *     - 未实现:   video_edit (renderer=nil → backend unavailable)
 *
 * Phase 2 (下一步, ~2 周):
 *   - chip 升级为命令面板: "/ 弹出 slash commands", "@ 弹 Agent 选择", "# 弹历史对话"
 *   - 接入后端 /api/v1/agents 实测, AGENT_DEFS 改为从 store 动态加载
 *   - 移除硬编码 RECENT_AGENT_DEFAULTS, 改用 useRecentAgents 真实统计
 *
 * Phase 3 (ToC 扩展, ~1 个月):
 *   - fall_detection / daily_life / frigate_bridge / media_search / video_edit
 *     实装后端实现, 移除 official: false 标记
 *   - 增加 ToC 场景引导 (iOS/Android/Web 多端接入文档)
 *
 * Phase 4 (重构清理, ~2 周):
 *   - 统一 InputBox 组件, 移除 ChatView 内联 composer (消除孤儿代码)
 *   - 提取 AgentCategory 为独立 enum 文件 (如需多端共享, 移到 packages/shared)
 *   - 引入 useAgentRegistry composable 统一管理后端 Agent + 前端增强
 *   - 升级 Vue Router 守卫, 根据 enabled 状态动态显示 Agent
 * ============================================================
 */

import type { Agent } from '@/types'

// ============================================================================
// 类型定义 (合并了原计划的 types/agent.ts, 避免文件碎片化)
// ============================================================================

export type AgentCategory =
  | '通用' | 'ToB 安防' | 'ToB 零售' | 'ToB 工业' | 'ToC 家庭' | 'ToC 媒体'

export const CATEGORY_ORDER: AgentCategory[] = [
  '通用', 'ToB 安防', 'ToB 零售', 'ToB 工业', 'ToC 家庭', 'ToC 媒体',
]

/** category 默认图标 */
const CATEGORY_ICON: Record<AgentCategory, string> = {
  '通用': '⚙️', 'ToB 安防': '🛡️', 'ToB 零售': '🛍️',
  'ToB 工业': '🏭', 'ToC 家庭': '🏠', 'ToC 媒体': '🎬',
}

/** category 配色 (引用 AppLayout 局部 --v18-cat-* 变量) */
const CATEGORY_COLOR: Record<AgentCategory, string> = {
  '通用': 'var(--v18-cat-general)', 'ToB 安防': 'var(--v18-cat-security)',
  'ToB 零售': 'var(--v18-cat-retail)', 'ToB 工业': 'var(--v18-cat-industrial)',
  'ToC 家庭': 'var(--v18-cat-home)', 'ToC 媒体': 'var(--v18-cat-media)',
}

/** 完整 Agent UI 增强定义 */
export interface AgentDef {
  name: string                  // 内部 ID (后端 Agent.name)
  label: string                 // 中文显示名
  description: string           // 中文描述
  category: AgentCategory
  icon: string                  // emoji
  color: string                 // CSS 变量
  defaultQuery: string          // 点击后预填的查询
  /** false = 扩展 Agent (Phase 3 ToC 暂未实装), 用于显示 "扩展" 标签 */
  official: boolean
}

/** 合并后端 Agent 与前端增强的复合对象 */
export interface AgentWithMeta {
  def: AgentDef
  enabled: boolean
}

// ============================================================================
// Helpers
// ============================================================================

/** 从后端 tags 数组推导 category, 不在 6 大类中则归到 '通用' */
export function deriveCategory(tags: string[] | undefined): AgentCategory {
  if (!tags || tags.length === 0) return '通用'
  const first = tags[0]
  if (CATEGORY_ORDER.includes(first as AgentCategory)) {
    return first as AgentCategory
  }
  return '通用'
}

/** 查找 AgentDef, 找不到返回 undefined */
export function findAgentDef(name: string): AgentDef | undefined {
  return AGENT_DEFS.find(a => a.name === name)
}

/** 合并后端 Agent 与前端 AgentDef, 返回 null 表示后端有但前端没定义 */
export function mergeAgentWithMeta(backendAgent: Agent): AgentWithMeta | null {
  const def = findAgentDef(backendAgent.name)
  if (!def) return null
  return { def, enabled: backendAgent.enabled }
}

/** 按 category 分组 (展开态显示用) */
export function groupByCategory(agents: AgentDef[]): Array<[AgentCategory, AgentDef[]]> {
  const map = new Map<AgentCategory, AgentDef[]>()
  for (const cat of CATEGORY_ORDER) map.set(cat, [])
  for (const a of agents) map.get(a.category)?.push(a)
  return Array.from(map.entries()).filter(([_, arr]) => arr.length > 0)
}

/**
 * ★ 2026-11-05: 按后端 registry 过滤出**真正可用**的 Agent 定义.
 *
 * 这是"可用性单一真相源"的前端落点:
 *   - 后端 `GET /api/v1/agents` 只返回**已注册**的 Agent, 且带 `enabled` 标记;
 *   - 未实装/未接入的 Agent 在后端根本不注册 ⇒ 这里自然被过滤掉;
 *   - 前端不再自己维护一份"哪些能用"的清单 (那正是本次问题的根因).
 *
 * @param defs        前端 UI 元数据表 (AGENT_DEFS)
 * @param backendNames 后端返回的 Agent 名称集合 (通常来自 agentsStore)
 * @returns 过滤后的 AgentDef 列表, 保持 defs 的原有顺序
 *
 * ★ 后端列表为空时 (未加载 / 加载失败) 返回空数组而非全量:
 *   宁可暂时不显示入口, 也不要展示一堆点了就报错的死入口.
 *   上游 UI (AppLayout) 已有 "未在后端注册" 的置灰兜底, 二者叠加保证不误导.
 */
export function filterAvailableAgents(
  defs: AgentDef[],
  backendNames: Set<string> | string[]
): AgentDef[] {
  const nameSet = backendNames instanceof Set ? backendNames : new Set(backendNames)
  if (nameSet.size === 0) return []
  return defs.filter((d) => nameSet.has(d.name))
}

// ============================================================================
// 17 个 Agent 完整定义 (UI 元数据表)
//
// ★ 这不是"可用 Agent 列表", 而是**全部 Agent 的 UI 元数据**.
//   实际展示哪些, 由后端 registry 决定 —— 见文件头说明与 filterAvailableAgents.
//   即便某条记录对应后端未实现的 Agent (如 video_edit), 本表也保留其 UI 元数据,
//   以便后端将来实装后**无需改前端**即可自动出现.
// ============================================================================

export const AGENT_DEFS: AgentDef[] = [
  // ── 通用 5 ──────────────────────────────────────────
  { name: 'search_events',       label: '事件搜索',   description: '用自然语言搜索历史视频',         category: '通用',     icon: '🔍', defaultQuery: '请帮我搜索过去1小时内重要的检测事件',              official: true },
  { name: 'summarize_events',    label: '事件摘要',   description: '总结一段时间内的事件',           category: '通用',     icon: '📋', defaultQuery: '请总结过去30分钟内发生的重要事件',                  official: true },
  { name: 'analyze_trend',       label: '趋势分析',   description: '分析事件趋势, 生成图表数据',     category: '通用',     icon: '📈', defaultQuery: '请分析过去24小时的检测事件趋势',                    official: true },
  { name: 'generate_advice',     label: '智能建议',   description: '基于历史数据生成优化建议',         category: '通用',     icon: '💡', defaultQuery: '基于今天的事件, 请给我一些优化建议',                  official: true },
  { name: 'generate_report',     label: '生成报告',   description: '生成结构化报告 (日报/周报/月报)', category: '通用',     icon: '📑', defaultQuery: '请生成今日的安防报告',                              official: true },
  // ── ToB 安防 3 ──────────────────────────────────────
  { name: 'manage_alert',        label: '告警管理',   description: '智能管理告警, 过滤噪音',         category: 'ToB 安防', icon: '🚨', defaultQuery: '列出最近未处理的高风险告警',                        official: true },
  { name: 'manage_camera',       label: '摄像头管理', description: '管理摄像头设备, 查看状态',         category: 'ToB 安防', icon: '📹', defaultQuery: '列出所有在线摄像头并显示状态',                      official: true },
  { name: 'security_audit',      label: '安全审计',   description: '执行系统安全审计',               category: 'ToB 安防', icon: '🔒', defaultQuery: '请执行最近1小时的安全审计',                        official: true },
  // ── ToB 零售 2 ──────────────────────────────────────
  { name: 'customer_insight',    label: '客户洞察',   description: '分析客户行为特征',                 category: 'ToB 零售', icon: '👥', defaultQuery: '分析最近进店客户的兴趣特征',                        official: true },
  { name: 'sales_coach',         label: '销售教练',   description: '提供销售话术和推荐建议',           category: 'ToB 零售', icon: '🎯', defaultQuery: '给当前客户推荐合适的销售话术',                      official: true },
  // ── ToB 工业 2 ──────────────────────────────────────
  { name: 'sop_monitor',         label: 'SOP 监控',   description: '监控 SOP 合规情况',               category: 'ToB 工业', icon: '⚙️', defaultQuery: '检查当前所有工位的 SOP 合规情况',                    official: true },
  { name: 'analyze_efficiency',  label: '效率分析',   description: '分析生产效率, 找出瓶颈工位',     category: 'ToB 工业', icon: '📊', defaultQuery: '分析当前生产线的效率并找出瓶颈工位',                official: true },
  // ── ToC 家庭 3 (Phase 3 规划) ───────────────────────
  { name: 'fall_detection',      label: '跌倒检测',   description: '老人/儿童跌倒检测',               category: 'ToC 家庭', icon: '🆘', defaultQuery: '今天有发生跌倒事件吗?',                            official: false },
  { name: 'daily_life',          label: '生活助手',   description: '家庭日常生活记录与提醒',           category: 'ToC 家庭', icon: '🏠', defaultQuery: '今天家人都做了什么?',                              official: false },
  { name: 'frigate_bridge',      label: 'Frigate 桥接', description: '对接 Frigate NVR 系统',         category: 'ToC 家庭', icon: '🌉', defaultQuery: '查询 Frigate 摄像头状态',                          official: false },
  // ── ToC 媒体 2 (Phase 3 规划) ───────────────────────
  { name: 'media_search',        label: '媒体搜索',   description: '在媒体库中搜索视频',               category: 'ToC 媒体', icon: '🎬', defaultQuery: '搜索上周末的精彩视频',                              official: false },
  { name: 'video_edit',          label: '视频剪辑',   description: '智能剪辑精彩片段',                 category: 'ToC 媒体', icon: '✂️', defaultQuery: '把今天的视频剪辑成30秒的精彩集锦',                  official: false },
].map(a => ({ ...a, color: CATEGORY_COLOR[a.category] }) as AgentDef)

/** 默认 3 最近 (TODO: 基于实际使用统计优化) */
export const RECENT_AGENT_DEFAULTS = ['manage_alert', 'search_events', 'summarize_events']
