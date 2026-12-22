/**
 * alertLevel.ts - 告警等级的唯一权威定义 (Single Source of Truth)
 *
 * ★ P0 根治 (2026-10-21, bug #snapshot-not-shown-for-most-alerts):
 *   历史问题: AlertCard.vue 里写死 `level === 'critical' || level === 'high'`
 *   才自动展开截图. 但实际数据分布是:
 *       info(1214) 51% / high(568) 24% / warning(566) 24% / critical(0) 0%
 *   (critical 是幻觉等级 — api/level.go 的 NormalizeLevel 从未产出过它,
 *    因为 vision-taskd 只上报 info / warning, 归一化后落到 info / high)
 *   结果: **76% 的告警不自动显示截图**, 用户误以为"没有截图".
 *   而 DB 里 98.9% 的告警其实都有图, 代理端点也全部 200.
 *
 *   根因不是漏写一个词, 而是**等级字面量散落在多个文件各自硬编码**:
 *     - AlertCard.vue:      autoExpandSnapshot 白名单
 *     - AlertListCard.vue:  levelOrder 排序
 *     - tips.ts:            levelWeight 排序
 *     - smartTip.ts:        SmartTipLevel 类型
 *   后端 api/level.go 是权威 (canonicalLevels 5 档 + NormalizeLevel 别名映射),
 *   前端却各写一份 → 必然漂移.
 *
 * 本文件把前端的等级定义收敛到一处, 并与后端 api/level.go 对齐.
 * ★ 后端改了 level 体系, 只需改这里 + 后端, 不会再漏.
 */

/** 告警等级 (与后端 api/level.go 的 canonicalLevels 对齐, 含历史遗留的 warning) */
export type AlertLevel = 'info' | 'low' | 'medium' | 'high' | 'critical' | 'warning'

/**
 * 全部合法等级 (顺序 = 优先级从高到低).
 * 依据后端 api/level.go:
 *   - canonicalLevels = {info, low, medium, high, critical}
 *   - warning 是 2026-10-16 修复 NormalizeLevel **之前**的历史数据,
 *     DB 仍有 566 条, 且 vision-taskd 默认就发 warning, 必须保留显示能力.
 */
export const ALERT_LEVELS: readonly AlertLevel[] = [
  'critical',
  'high',
  'warning',
  'medium',
  'low',
  'info',
] as const

/** 等级优先级 (越大越紧急). 未列出的等级按 0 处理. */
const PRIORITY: Record<AlertLevel, number> = {
  critical: 5,
  high: 4,
  warning: 3,
  medium: 2,
  low: 1,
  info: 0,
}

/**
 * 自动展开截图的等级门槛 (>= 此优先级就自动展开).
 *
 * ★ 2026-10-21 修正: 从 3 降到 0 (即**全部等级自动展开**).
 *
 *   为什么改: 原设计是"critical/high 紧急卡片自动展开, 其余折叠", 意图是
 *   避免视觉淹没. 但实测数据证明该意图不成立:
 *     info(1214) 51.4% / high(568) 24.1% / warning(566) 24.0% / critical(0) 0%
 *   - info 占了**一半以上**, 折叠它等于让多数告警默认无图
 *   - critical 是幻觉等级 (NormalizeLevel 从未产出), 该分支是死代码
 *   - 且 info 与其他等级在**信息完整度上无差异**: 都是 vlm_status=completed,
 *     98.9% 有 thumbnail, 都有完整 VLM 描述
 *   保留折叠的实测覆盖率只有 48.3%, 即**半数以上告警用户看不到截图**,
 *   线上已就此提问 → 折叠策略本身是错的.
 *
 *   现在: 有截图就显示. 视觉淹没的担忧改由 VLM 描述的独立折叠控制
 *   (vlmExpanded, 见 AlertCard.vue), 那才是真正冗长的内容.
 */
export const AUTO_EXPAND_PRIORITY = 0

/**
 * 取等级的优先级 (大小写/空格容错, 未知等级返回 0).
 * 供排序等场景使用 —— 注意 0 是"最低优先级", 与"是否合法"是两件事,
 * 所以 shouldAutoExpand 额外做了 `in PRIORITY` 的合法性判断.
 */
export function levelPriority(level: unknown): number {
  if (typeof level !== 'string') return 0
  const normalized = level.trim().toLowerCase()
  return PRIORITY[normalized as AlertLevel] ?? 0
}

/**
 * 该等级是否应自动展开截图.
 *
 * 注意: 无效/未知 level 一律返回 false.
 *   阈值降到 0 后, 若直接用 `priority >= 0`, 空字符串/null/undefined 也会
 *   命中 (它们的 priority 默认就是 0) → 脏数据的告警会强制展开.
 *   所以这里显式做"等级必须合法"的前置判断.
 */
export function shouldAutoExpand(level: unknown): boolean {
  if (typeof level !== 'string') return false
  const normalized = level.trim().toLowerCase()
  if (!(normalized in PRIORITY)) return false // 未知等级 → 不自动展开
  return PRIORITY[normalized as AlertLevel] >= AUTO_EXPAND_PRIORITY
}

/** 按优先级降序排序 (未知等级沉底, 同级保持原序) */
export function sortByLevelDesc<T>(items: T[], getLevel: (item: T) => unknown): T[] {
  return items
    .map((item, idx) => ({ item, idx, p: levelPriority(getLevel(item)) }))
    .sort((a, b) => (b.p - a.p) || (a.idx - b.idx))
    .map((x) => x.item)
}