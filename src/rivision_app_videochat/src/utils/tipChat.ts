// =============================================================================
// SmartTip → Chat 入口参数构造 (★ P0 FIX 2026-10-21)
// =============================================================================
// 背景:
//   smart_tip 点击后要跳到 /chat 并触发一次提问. 这里存在两个受众:
//     1. 用户 (UI 气泡)  — 需要**可读**的自然语言
//     2. LLM            — 需要**结构化**的 key=value (Qwen3-0.6B 从自然语言抽
//                         alert_id 极不可靠, 这是 bug #llm-cannot-extract-alert-id-from-nl-query)
//
//   chatStore.sendMessage(query, { display_text }) 天然支持双轨:
//     query       → 发给后端 → LLM
//     display_text → 渲染在用户气泡里
//   所以这里产出两份文本, 由 ChatView 分别使用.
//
// 设计决策:
//   - ctx 走 **history.state** (router.push 的 state 选项), 不走 URL query.
//     原因: ctx 是纯给 LLM 的机器数据, 放 URL 会 (a) 撑爆 URL 长度
//     (b) 暴露在浏览器历史/日志里 (c) 编码转义踩坑.
//
//     ★★ 读取陷阱 (2026-10-26, bug #tip-context-lost-route-state-undefined):
//        写入: router.push({ state: { tipQuery } })  → 落到 window.history.state
//        读取: **不能**用 route.state !
//              实测 vue-router 4.6.4: currentRoute.value.state === undefined,
//              Object.keys(route) 里根本没有 state —— resolve() 只拷贝
//              params/hash/redirectedFrom/href, state 仅存在于 history.state.
//              正确写法见 ChatView.vue 的 routeState computed:
//                router.options.history.state
//        清理: `router.replace({ state: {} })` **清不掉** (内部是
//              assign({}, history.state, ..., data), 传空对象覆盖不了任何字段),
//              必须显式传空串: { state: { tipQuery: '', tipDisplayText: '' } }.
//
//   - 保留 query.preset 作为**降级路径**: 若 state 丢失 (直接刷新/分享链接),
//     仍能用 preset 原文工作, 只是 LLM 抽取 alert_id 退化为尽力而为.
//
// 三个入口 (AppLayout 侧栏 / TipsView 全部页 / SmartTipToast 弹窗) 共用此 helper,
// 避免各自实现导致行为漂移.
// =============================================================================
import type { SmartTip } from '@/types/smartTip'

/** Chat 入口参数: query 给 LLM, displayText 给用户 */
export interface TipChatParams {
  /** 发给 LLM 的 query (含结构化 ctx) */
  query: string
  /** 显示在用户气泡里的文本 (纯自然语言, 无机器噪声) */
  displayText: string
}

/**
 * 把 smart_tip 转成 chat 入口参数.
 * @param tip 智能提示
 * @returns null 表示该 tip 没有可用的 chat 入口 (无 action_query)
 */
export function buildTipChatParams(tip: SmartTip): TipChatParams | null {
  const actionQuery = (tip.action_query || '').trim()
  if (!actionQuery) return null

  // 用户可读文本: 纯自然语言
  const displayText = actionQuery

  // 给 LLM 的 query: 自然语言 + 结构化 ctx (用户看不到这层)
  const ctx = (tip.action_context || '').trim()
  const query = ctx ? `${actionQuery}\n[context] ${ctx}` : actionQuery

  return { query, displayText }
}

/**
 * 构造跳转到 /chat 的 route (含 state 携带 ctx).
 * @param tip 智能提示
 * @returns null 表示该 tip 没有可用的 chat 入口
 */
export function buildTipChatRoute(tip: SmartTip): {
  path: string
  query: Record<string, string>
  state: Record<string, any>
} | null {
  const params = buildTipChatParams(tip)
  if (!params) return null
  return {
    path: '/chat',
    // preset = 用户可读版 (降级路径 + UI 回显)
    query: { preset: params.displayText },
    // state = LLM 版 (主路径)
    state: { tipQuery: params.query, tipDisplayText: params.displayText },
  }
}
