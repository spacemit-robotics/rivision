/**
 * usePluginRegistry - 可插拔 Plugin Handler 注册中心
 *
 * 借鉴 videodb-chat 的 registerMessageHandler 模式 (Director/README.md 引用),
 * 把 PluginRenderer 中硬编码的 componentMap 字符串路由, 改为运行时注册.
 *
 * 收益:
 *  1. 新增 plugin type 无需修改 PluginRenderer 源码, 只在 App 启动时 register
 *  2. 组件可复用 (同一个组件可注册到多个 type)
 *  3. 类型安全 (handler signature 明确)
 *  4. 测试友好 (可注册 mock handler)
 *
 * 与原 componentMap 的对比:
 *  - 原: `{ search_results: 'VideoClipList' }` → 字符串查表, 渲染时 :is 动态组件
 *  - 新: `registry.register('search_results', VideoClipList)` → 直接 component ref
 */

import { ref, markRaw, type Component } from 'vue'

// ★ S-D (2026-10-28): legacy 回退需要把组件名解析成组件.
//   这些组件本身不依赖 usePluginRegistry, 因此在此直接导入**不会**形成循环依赖
//   (循环风险在 pluginRegistry.ts → usePluginRegistry.ts 这一侧, 那里已避免反向引用).
import VideoClipList from '@/components/chat/plugins/VideoClipList.vue'
import AlertCard from '@/components/chat/plugins/AlertCard.vue'
import AlertListCard from '@/components/chat/plugins/AlertListCard.vue'
import TrendChart from '@/components/chat/plugins/TrendChart.vue'
import SummaryCard from '@/components/chat/plugins/SummaryCard.vue'
import AdviceList from '@/components/chat/plugins/AdviceList.vue'
import ReportViewer from '@/components/chat/plugins/ReportViewer.vue'
import CustomerInsightCard from '@/components/chat/plugins/CustomerInsightCard.vue'
import SOPComplianceCard from '@/components/chat/plugins/SOPComplianceCard.vue'
import EfficiencyCard from '@/components/chat/plugins/EfficiencyCard.vue'
import VideoCard from '@/components/chat/plugins/VideoCard.vue'

/** Handler 接收的标准 props (与各插件组件 props 对齐) */
export interface PluginHandlerProps {
  /** 原始 plugin payload */
  plugin: any
  /** 紧凑模式 (侧栏/小窗) */
  compact?: boolean
  /** 当前消息是否最后一条 (用于骨架屏判断) */
  isLastConv?: boolean
}

/** Handler 组件必须 emit 的事件 */
export interface PluginHandlerEmits {
  (e: 'action', action: { type: string; payload: any }): void
  (e: 'error', error: any): void
}

/** Handler 注册项 */
export interface RegisteredHandler {
  type: string
  component: Component
  /** 注册时间 (用于调试) */
  registeredAt: number
  /** 可选描述 */
  description?: string
}

// 全局单例: 跨组件共享注册表
// (使用 module-level ref, 不需要 inject/provide)
const registry = ref<Map<string, RegisteredHandler>>(new Map())

/** 已注册的 handler 数量 (响应式, 用于调试面板) */
const handlerCount = ref(0)

/** 注册一个 plugin handler */
function registerHandler(
  type: string,
  component: Component,
  options?: { description?: string },
): void {
  if (!type || typeof type !== 'string') {
    console.warn('[usePluginRegistry] registerHandler: type must be a non-empty string')
    return
  }
  if (!component) {
    console.warn(`[usePluginRegistry] registerHandler(${type}): component is required`)
    return
  }

  // markRaw: 避免 Vue 把组件当作 reactive 对象递归代理 (性能)
  registry.value.set(type, {
    type,
    component: markRaw(component),
    registeredAt: Date.now(),
    description: options?.description,
  })
  handlerCount.value = registry.value.size
}

/** 注销一个 plugin handler */
function unregisterHandler(type: string): void {
  if (registry.value.has(type)) {
    registry.value.delete(type)
    handlerCount.value = registry.value.size
  }
}

/** 查找 handler (返回 reactive ref 以触发模板更新) */
function getHandler(type: string) {
  const hit = registry.value.get(type)
  if (hit) return hit
  // ★ S-D (2026-10-28): 二级回退 —— LEGACY_COMPONENT_MAP 此前是**死常量**,
  //   声明了 13 项映射但 getHandler 只查 registry, 从未被读取.
  //   现在把它接入回退链: registry 未命中时, 按 legacy 名称解析组件.
  //   这让"已声明但未注册"的类型也能正确渲染, 而不是掉进 UnknownPlugin.
  const legacyName = LEGACY_COMPONENT_MAP[type]
  if (legacyName) {
    const comp = LEGACY_COMPONENT_RESOLVER?.(legacyName)
    if (comp) {
      return {
        type,
        component: markRaw(comp),
        registeredAt: Date.now(),
        description: `legacy 回退: ${legacyName}`,
      }
    }
  }
  return null
}

/**
 * LEGACY_COMPONENT_MAP 里字符串 → 组件 的解析器.
 *
 * 由 pluginRegistry.ts 在模块加载时注入 (避免 usePluginRegistry 反向依赖
 * pluginRegistry 造成循环 import).
 */
let LEGACY_COMPONENT_RESOLVER: ((name: string) => any) | null = null

/** 注入 legacy 组件解析器 (由 pluginRegistry.ts 调用) */
export function setLegacyComponentResolver(fn: (name: string) => any): void {
  LEGACY_COMPONENT_RESOLVER = fn
}

/** 清空注册表 (仅供测试使用) */
function clearRegistry(): void {
  registry.value.clear()
  handlerCount.value = 0
}

/** 列出所有已注册的 type (调试用) */
function listRegisteredTypes(): string[] {
  return Array.from(registry.value.keys())
}

/** composable */
export function usePluginRegistry() {
  return {
    // state
    registry,
    handlerCount,
    // actions
    registerHandler,
    unregisterHandler,
    getHandler,
    clearRegistry,
    listRegisteredTypes,
  }
}

/** 兼容旧的字符串查表 (过渡期使用) */
// 注意: 旧 componentMap 是 string 路由, 新版用 component 直接注册.
// 这里保留字符串接口, 方便 PluginRenderer 兼容老调用, 但强烈建议改用 registerHandler.
export const LEGACY_COMPONENT_MAP: Record<string, string> = {
  search_results: 'VideoClipList',
  // ★ P0 FIX (2026-10-30, bug #episode-results-not-rendered):
  //   事件级叙事卡片, 与 search_results (帧级截图) 分开.
  episode_results: 'EpisodeCard',
  alert_list: 'AlertCard',
  trend: 'TrendChart',
  summary: 'SummaryCard',
  advice_list: 'AdviceList',
  report: 'ReportViewer',
  // Phase 2 & 3
  customer_insight: 'CustomerInsightCard',
  sop_violation: 'SOPComplianceCard',
  efficiency_analysis: 'EfficiencyCard',
  fall_detected: 'AlertCard',
  frigate_alert: 'AlertCard',
  media_clip: 'VideoClipList',
  video_edited: 'VideoCard',
}

/**
 * LEGACY_COMPONENT_MAP 的字符串 → 组件 解析表.
 *
 * ★ S-D (2026-10-28): 此前 LEGACY_COMPONENT_MAP 是**纯死常量** ——
 *   getHandler() 只查 registry, 从不读它; PluginRenderer 只在 DEV 模式
 *   把它 console.debug 出来. 注释里写的"过渡期使用"从未真正生效.
 *   现在它被接入 getHandler 的回退链 (见 setLegacyComponentResolver).
 */
export const LEGACY_COMPONENT_TABLE: Record<string, any> = {
  VideoClipList: VideoClipList,
  AlertCard: AlertCard,
  AlertListCard: AlertListCard,
  TrendChart: TrendChart,
  SummaryCard: SummaryCard,
  AdviceList: AdviceList,
  ReportViewer: ReportViewer,
  CustomerInsightCard: CustomerInsightCard,
  SOPComplianceCard: SOPComplianceCard,
  EfficiencyCard: EfficiencyCard,
  VideoCard: VideoCard,
}

// 注入解析器 (打破 usePluginRegistry ↔ pluginRegistry 的循环依赖)
setLegacyComponentResolver((name: string) => LEGACY_COMPONENT_TABLE[name] ?? null)
