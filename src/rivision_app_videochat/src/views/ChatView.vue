<script setup lang="ts">
import { ref, onMounted, onUnmounted, onActivated, nextTick, watch, computed } from 'vue'
import { useRoute, useRouter } from 'vue-router'
import { useChatStore } from '@/stores/chat'
import ChatMessage from '@/components/chat/ChatMessage.vue'
import MediaPreview from '@/components/chat/MediaPreview.vue'
// ★ 方案 B (2026-10-21): TimeRangeSelector 已改为 composer 内的 🕐 飞窗,
//   不再常驻显示, 因此不再 import (组件文件保留, 供其它页面复用).
// ★ 重构 (2026-10-13): CameraSelector 已迁到 sidebar (CameraPanelSidebar)
//   input 区只显示范围指示, 不再需要完整选择器
import ConfirmDialog from '@/components/chat/ConfirmDialog.vue'
import { findAgentDef, RECENT_AGENT_DEFAULTS, AGENT_DEFS, filterAvailableAgents } from '@/data/agents'
import { useRecentAgents } from '@/composables/useRecentAgents'
import { useAgentsStore } from '@/stores/agents'
import { useCameraStore } from '@/stores/camera'
import { useDismissable, type DismissReason } from '@/composables/useDismissable'
import { uploadFile, isUploadable, type UploadResult } from '@/api/uploads'
// ★ 2026-11-05: 摄像头列表改由 cameraStore 提供 (见下方 cameraStore 定义),
//   这里只需 CameraInfo 类型.
import { type CameraInfo } from '@/api'

// ★ 2026-10-26: 显式声明组件名, 供 AppLayout 的 <keep-alive :include="['ChatView']"> 匹配.
//   script setup 的隐式 name 依赖构建期推断, 生产构建 (minify) 后可能丢失,
//   导致 include 静默失效 —— keep-alive 不报错, 只是不缓存, 很难察觉.
defineOptions({ name: 'ChatView' })

const chatStore = useChatStore()
const agentsStore = useAgentsStore()
const route = useRoute()
const router = useRouter()
const { trackUse } = useRecentAgents(RECENT_AGENT_DEFAULTS)

// ★ P0 FIX (2026-10-26, bug #tip-context-lost-route-state-undefined):
//
//	原实现假设 `route.state` 存在 —— **这个假设是错的**, 是下面这行注释
//	"运行时确实存在" 带来的误判. 实测 (vue-router 4.6.4, 真实 web history):
//
//	  router.currentRoute.value.state === undefined
//	  Object.keys(route) = [fullPath, hash, query, name, path, params,
//	                        matched, meta, redirectedFrom, href]   ← 无 state
//	  window.history.state = { ..., tipQuery: "..." }               ← 只在这里
//
//	源码依据 (vue-router.mjs):
//	  - pushWithRedirect: `const data = to.state` → 仅传给 finalizeNavigation
//	  - finalizeNavigation: `routerHistory.push(toLocation.fullPath, data)`
//	    → state 只写进 history.state
//	  - `currentRoute.value = toLocation`, 而 toLocation = resolve(to),
//	    resolve() 只拷贝 params/hash/redirectedFrom/href → **不含 state**
//
//	后果: routeState 恒为 {}, stateQuery 恒为 '', 于是**永远走 preset 降级路径**,
//	      结构化 ctx 100% 丢失 → LLM 只能从自然语言里猜 alert_id
//	      → 产出 "东门A · alarm" 这种假 ID → alert_not_found.
//	      实测 3/3 稳定复现.
//
//	修复: 从 router.options.history.state 读取 (state 的真实落点).
//	      仍保留 route.state 作为兼容回退 —— 万一将来 vue-router 把 state
//	      挂到 route 上, 两条路都能工作.
const routeState = computed<Record<string, any>>(() => {
  // ★ 必须先读一个**响应式**依赖 (route.fullPath), 否则本 computed 只依赖
  //   非响应式的 history.state → 被永久缓存 → watch 永远拿不到新值.
  //   这是 history.state 方案最容易踩的坑, 故显式建立依赖.
  void route.fullPath

  // 1) 真实落点: history.state (vue-router 4 的实际行为)
  const hist = (router.options.history as { state?: Record<string, any> }).state
  if (hist && (hist.tipQuery || hist.tipDisplayText)) {
    return hist
  }
  // 2) 兼容回退: 某些版本/配置下 route 上可能有 state
  const fromRoute = (route as unknown as { state?: Record<string, any> }).state
  return fromRoute ?? {}
})

// ★ P2: 摄像头列表 (用于 @mention 解析)
// ★ 2026-11-05 根因修复 (bug #camera-list-stale-in-sidebar):
//   改读 cameraStore (单一真相源) ⇒ 与侧栏/管理页共用同一份数据.
//   新增摄像头后 @ 菜单立即能识别, 无需刷新页面.
const cameraStore = useCameraStore()
const cameraList = computed(() => cameraStore.enrichedCameras)
const cameraListByName = computed(() => {
  const m = new Map<string, string>() // name → id
  for (const c of cameraList.value) m.set(c.name, c.id)
  return m
})

// ============================================================
// ★ 方案 B (2026-10-21): Composer 范围 (scope) 管理
//
// 三类"范围资源", 在输入框内以 chip 形式展示:
//   📹 摄像头  — 单个摄像头 (来自 sidebar 单选 / @mention / composer 飞窗)
//   📍 位置    — 整个位置   (来自 sidebar 位置组复选 / composer 飞窗)
//   🕐 时间    — 时间范围   (来自 composer 飞窗)
//
// 三者互不排斥, 可同时存在. 与后端的对应关系:
//   camera_ids  ← 📹 摄像头
//   locations   ← 📍 位置      (Hub 端展开成 camera_ids, 与上者取并集)
//   time_range  ← 🕐 时间
// ============================================================

/** 当前打开的飞窗 (互斥, 同时最多 1 个) */
type FlyoutKind = 'none' | 'camera' | 'time' | 'more'
const openFlyout = ref<FlyoutKind>('none')

/** 飞窗内的时间范围自定义输入 */
const customStart = ref('')
const customEnd = ref('')

/**
 * ★ 2026-10-21: 自定义时间表单是否展开.
 * 原实现把"起始/结束"表单直接塞在预设列表下方, 导致:
 *   1. flyout 被撑到 594px 宽 (偏离原型的 340px)
 *   2. 表单落在 max-height:280px 滚动区之外 → 输入框被完全裁掉, 无法使用
 * 现改为: 预设走 2 列 grid (与原型一致), 自定义表单默认折叠,
 * 点击「自定义」才展开, 且展开区在滚动区之外, 永不被裁剪.
 */
const showCustomTime = ref(false)

/** 飞窗内的子 TAB (摄像头 / 位置) */
const scopeTab = ref<'cameras' | 'locations'>('cameras')

function closeFlyout() {
  openFlyout.value = 'none'
}

// ============================================================
// ★ 2026-10-21: flyout 锚定机制 (bug #flyout-detached-from-trigger)
//
// 问题: 三个 flyout 的 CSS 全部锚在 .cb__surface (输入框整体, 696px 宽) 的
//   左/右边界, 而不是锚在各自的触发 chip 上. 实测:
//     摄像头 flyout 左边缘 vs chip 左边缘 = -10px   (勉强能用)
//     时间   flyout 左边缘 vs chip 左边缘 = -109px  (向左伸出, 脱节)
//     更多   flyout 左边缘 vs chip 左边缘 = +191px  (点左边弹右边, 完全脱节)
//   "更多" 尤其荒谬: 点击 x=508 的 62px 宽按钮, 菜单却出现在 x=699.
//
// 原理: 弹出层必须锚定在触发源上 (Fitts 定律 / 视觉归属),
//   用户才能把"菜单出现"与"刚才点的那一下"关联起来.
//   CSS 无法直接引用兄弟元素的尺寸, 故用 JS 测量 + CSS 变量注入.
//
// 做法: 打开 flyout 时测量对应 chip 相对 .cb__surface 的中心 X,
//   写入 --fly-left, CSS 用 left: var(--fly-left) 消费.
//   同时写入 --fly-caret 供小箭头定位.
// ============================================================

/** .cb__surface 元素 */
const surfaceRef = ref<HTMLElement | null>(null)
/** ★ 2026-10-21: ResizeObserver 实例, 卸载时需 disconnect (防泄漏) */
let surfaceRO: ResizeObserver | null = null
/**
 * ★ 2026-10-21: 三个触发 chip 的 DOM 引用.
 * 注意: Vue 3 的 `ref="a.b"` 字符串 ref 只支持"reactive 对象的属性路径",
 * 对普通对象里的 `ref()` 无效 (会被当成字符串 key, 永远拿不到元素).
 * 故这里用三个独立的 ref, 模板里分别绑定.
 */
const chipCameraRef = ref<HTMLElement | null>(null)
const chipTimeRef = ref<HTMLElement | null>(null)
const chipMoreRef = ref<HTMLElement | null>(null)

/**
 * ★ 2026-10-21: 三个 flyout 内容元素的 ref.
 * 用于 useDismissable 判断"点击是否落在浮层内部"
 * (点内部不关闭, 点外部才关闭).
 */
const flyScopeRef = ref<HTMLElement | null>(null)
const flyTimeRef = ref<HTMLElement | null>(null)
const flyMoreRef = ref<HTMLElement | null>(null)

/** chip DOM 取值表 */
function getChipEl(kind: Exclude<FlyoutKind, 'none'>): HTMLElement | null {
  if (kind === 'camera') return chipCameraRef.value
  if (kind === 'time') return chipTimeRef.value
  return chipMoreRef.value
}

/** flyout 锚点样式 (绑定到 .cb__surface 上, 供内部绝对定位的 flyout 消费) */
const flyoutStyle = ref<Record<string, string>>({})

/**
 * 重新测量并设置当前打开的 flyout 的锚点.
 *
 * 对齐策略 (标准 dropdown 模式, 逐级降级):
 *   1. 首选: flyout 左边缘对齐触发 chip 左边缘 (视觉归属最强)
 *   2. 若右侧溢出 surface: 改为右边缘对齐 chip 右边缘 (向左展开)
 *   3. 若仍放不下 (窄屏): 退化为"整宽面板"模式 —
 *      flyout 宽度 = surface 宽度, left = 0, 小箭头仍指向 chip
 *
 * 宽度用 CSS 变量 --fly-natural 定义 (单一数据源), JS 只读不算.
 */
function syncFlyoutAnchor(kind?: Exclude<FlyoutKind, 'none'>) {
  const k = kind ?? (openFlyout.value === 'none' ? undefined : openFlyout.value)
  const surface = surfaceRef.value
  const chip = k ? getChipEl(k) : null
  if (!surface || !chip) {
    flyoutStyle.value = {}
    return
  }
  const sRect = surface.getBoundingClientRect()
  const cRect = chip.getBoundingClientRect()
  // chip 相对 surface 左边缘的位置
  const chipLeft = cRect.left - sRect.left
  const chipRight = cRect.right - sRect.left
  const chipCenter = chipLeft + cRect.width / 2

  // flyout 自然宽度 (从 CSS 变量 --fly-natural 读取, 避免与样式表脱节)
  const flyEl = surface.querySelector('.cb__fly') as HTMLElement | null
  if (!flyEl) return
  const naturalVar = getComputedStyle(flyEl).getPropertyValue('--fly-natural')
  const naturalW = parseFloat(naturalVar) || flyEl.offsetWidth || 280

  const PAD = 8
  const CARET_INSET = 14   // 箭头距 flyout 边缘的最小距离
  const usableW = sRect.width - PAD * 2

  let width = naturalW
  let left: number

  if (naturalW <= usableW) {
    // 1) 优先左对齐 chip 左边缘
    left = chipLeft
    if (left + width > sRect.width - PAD) {
      // 2) 右侧溢出 → 改为右对齐 chip 右边缘
      const rightAligned = chipRight - width
      if (rightAligned >= PAD) {
        left = rightAligned
      } else {
        // 3) 仍放不下 → 整宽面板
        width = sRect.width
        left = 0
      }
    }
  } else {
    // 3) flyout 本身就比可用宽度宽 → 整宽面板
    width = sRect.width
    left = 0
  }

  // 箭头落在 chip 中心, 夹在 flyout 内部
  let caret = chipCenter - left
  caret = Math.min(Math.max(caret, CARET_INSET), Math.max(CARET_INSET, width - CARET_INSET))

  flyoutStyle.value = {
    '--fly-left': `${Math.round(left)}px`,
    '--fly-width': `${Math.round(width)}px`,
    '--fly-caret': `${Math.round(caret)}px`,
  }
}

function toggleFlyout(kind: FlyoutKind) {
  openFlyout.value = openFlyout.value === kind ? 'none' : kind
  if (openFlyout.value !== 'none') {
    nextTick(() => syncFlyoutAnchor(openFlyout.value as Exclude<FlyoutKind, 'none'>))
  } else {
    flyoutStyle.value = {}
  }
}

// ============================================================
// ★ 2026-10-21: flyout 的 ESC / 点击外部关闭
//
// 变更前: 只能"再次点击 A"关闭 —— 键盘用户无退出路径 (WCAG 2.1 SC 2.1.2
//   "No Keyboard Trap" 违规), 且浮层遮挡时无法直接点击被遮内容,
//   与项目内其它浮层 (@菜单 / Modal.vue) 行为不一致.
// 变更后: ESC 与点击外部均自动关闭, 与桌面软件通用惯例一致.
//
// 层级优先级 (ESC 自内向外消解):
//   @提及菜单 (最内层) → flyout (中层) → ConfirmDialog (最外层)
//   顶层弹窗存在时, 底层 flyout 不抢 ESC.
// ============================================================
useDismissable({
  isOpen: () => openFlyout.value !== 'none',
  close: (reason: DismissReason) => {
    // ⚠️ 必须先取出被关闭的那个 flyout, 再置空 —
    //    否则置空后再读 openFlyout 永远是 'none', 焦点归还会失效.
    const closing = openFlyout.value
    openFlyout.value = 'none'
    flyoutStyle.value = {}
    // ESC 关闭后把焦点还给触发按钮 (键盘用户的可预期行为);
    // 点击外部关闭时绝不能抢焦点 —— 那会打断用户原本要点的目标.
    if (reason === 'escape' && closing !== 'none') {
      const map: Record<Exclude<FlyoutKind, 'none'>, HTMLElement | null> = {
        camera: chipCameraRef.value,
        time: chipTimeRef.value,
        more: chipMoreRef.value,
      }
      nextTick(() => map[closing]?.focus())
    }
  },
  contentRefs: [flyScopeRef, flyTimeRef, flyMoreRef],
  triggerRefs: [chipCameraRef, chipTimeRef, chipMoreRef],
  // 顶层确认框存在时, ESC 归它; flyout 不抢
  onBeforeClose: () => !showConfirmDialog.value,
})

/**
 * ★ 2026-10-21: 打开时间飞窗时, 若当前是"自定义"区间, 自动展开自定义表单,
 * 否则用户会看到一个 2 列 grid 里没有任何高亮项 (看不出当前选了什么).
 */
watch(openFlyout, (k) => {
  if (k === 'time' && currentTimePreset.value === 'custom') {
    showCustomTime.value = true
  }
})

/** 摄像头名称 → CameraInfo, 用于 chip 显示 */
const cameraById = computed(() => {
  const m = new Map<string, CameraInfo>()
  for (const c of cameraList.value) m.set(c.id, c)
  return m
})

/** 已选摄像头 (解析成可展示的列表, 过滤掉已被删除的) */
const scopeCameras = computed(() => {
  return chatStore.currentCameraIds
    .map(id => cameraById.value.get(id))
    .filter(Boolean) as CameraInfo[]
})

/** 已选位置 */
const scopeLocations = computed(() => chatStore.currentLocations)

/** 某个位置下的摄像头数量 (chip 上显示 "· 5 路") */
function locationCameraCount(loc: string): number {
  return cameraList.value.filter(c => (c.location || '').trim() === loc).length
}

/** 移除一个摄像头 chip */
function removeScopeCamera(id: string) {
  chatStore.setCameraIds(chatStore.currentCameraIds.filter(c => c !== id))
}

/** 移除一个位置 chip */
function removeScopeLocation(loc: string) {
  chatStore.setLocations(chatStore.currentLocations.filter(l => l !== loc))
}

/** 移除时间范围 chip */
function removeScopeTime() {
  chatStore.setCurrentTimeRange(null)
}

// ---------- 位置分组 (flyout 内用) ----------

/** 按 location 分组的摄像头 (仅 business location, 不含 group_id/node_id 兜底) */
const locationGroups = computed(() => {
  const m = new Map<string, CameraInfo[]>()
  for (const c of cameraList.value) {
    const loc = (c.location || '').trim()
    if (!loc) continue
    if (!m.has(loc)) m.set(loc, [])
    m.get(loc)!.push(c)
  }
  return Array.from(m.entries())
    .map(([name, cams]) => ({
      name,
      cameras: cams,
      onlineCount: cams.filter(c => c.status === 'online').length,
    }))
    .sort((a, b) => a.name.localeCompare(b.name, 'zh-CN'))
})

/** 某位置的三态: 'none' | 'partial' | 'full' */
function locationState(name: string): 'none' | 'partial' | 'full' {
  const group = locationGroups.value.find(g => g.name === name)
  if (!group) return 'none'
  // 位置本身被选中 → 整组纳入
  if (chatStore.currentLocations.includes(name)) return 'full'
  const sel = group.cameras.filter(c => chatStore.currentCameraIds.includes(c.id)).length
  if (sel === 0) return 'none'
  if (sel === group.cameras.length) return 'full'
  return 'partial'
}

/** 切换位置的选中状态 (飞窗内) */
function toggleScopeLocation(name: string) {
  const state = locationState(name)
  const group = locationGroups.value.find(g => g.name === name)
  if (!group) return

  const locs = new Set(chatStore.currentLocations)
  const ids = new Set(chatStore.currentCameraIds)

  if (state === 'full') {
    // 取消整组
    locs.delete(name)
    for (const c of group.cameras) ids.delete(c.id)
  } else if (state === 'partial') {
    // 部分 → 补齐为全选 (走"整组选中"语义)
    locs.delete(name)
    for (const c of group.cameras) ids.add(c.id)
  } else {
    // 未选 → 选中整组 (位置级语义)
    locs.add(name)
  }
  chatStore.setLocations(Array.from(locs))
  chatStore.setCameraIds(Array.from(ids))
}

/** 切换单个摄像头的选中状态 (飞窗内) */
function toggleScopeCamera(cam: CameraInfo) {
  const loc = (cam.location || '').trim()
  const ids = new Set(chatStore.currentCameraIds)
  const locs = new Set(chatStore.currentLocations)

  // 该摄像头所属位置当前是"整组选中" → 降级为部分选中 (保持有效范围)
  if (loc && locs.has(loc)) {
    locs.delete(loc)
    const group = locationGroups.value.find(g => g.name === loc)
    if (group) for (const c of group.cameras) ids.add(c.id)
    if (ids.has(cam.id)) ids.delete(cam.id)
    else ids.add(cam.id)
  } else {
    if (ids.has(cam.id)) ids.delete(cam.id)
    else ids.add(cam.id)
  }
  chatStore.setLocations(Array.from(locs))
  chatStore.setCameraIds(Array.from(ids))
}

// ---------- 时间范围 (flyout 内用) ----------

type TimePreset = 'none' | 'hour1' | 'hour24' | 'today' | 'yesterday' | 'week' | 'custom'

/** 当前时间范围对应的预设 (用于 flyout 高亮) */
const currentTimePreset = computed<TimePreset>(() => {
  const r = chatStore.currentTimeRange
  if (!r) return 'none'
  const now = Date.now()
  const startOfDay = (d: Date) => { const x = new Date(d); x.setHours(0,0,0,0); return x.getTime() }
  const diffMin = (now - r.start * 1000) / 60000
  const durMin = (r.end - r.start) / 60
  if (Math.abs(diffMin - 60) < 2 && durMin < 90) return 'hour1'
  if (Math.abs(diffMin - 1440) < 2 && durMin < 1500) return 'hour24'
  if (Math.abs(r.start * 1000 - startOfDay(new Date())) < 60000) return 'today'
  const y = new Date(); y.setDate(y.getDate() - 1)
  if (Math.abs(r.start * 1000 - startOfDay(y)) < 60000) return 'yesterday'
  if (Math.abs(diffMin - 7 * 1440) < 5) return 'week'
  return 'custom'
})

/** 应用时间范围预设 */
function applyTimePreset(kind: TimePreset) {
  const now = new Date()
  const sMs = (d: Date) => { const x = new Date(d); x.setHours(0,0,0,0); return x.getTime() }
  let start: number, end: number

  switch (kind) {
    case 'none':
      chatStore.setCurrentTimeRange(null)
      return
    case 'hour1':
      start = now.getTime() - 3600_000; end = now.getTime(); break
    case 'hour24':
      start = now.getTime() - 24 * 3600_000; end = now.getTime(); break
    case 'today':
      start = sMs(now); end = now.getTime(); break
    case 'yesterday': {
      const y = new Date(now); y.setDate(y.getDate() - 1)
      start = sMs(y); end = sMs(y) + 24 * 3600_000 - 1000; break
    }
    case 'week':
      start = now.getTime() - 7 * 24 * 3600_000; end = now.getTime(); break
    case 'custom':
      return  // 走自定义表单
    default:
      return
  }
  chatStore.setCurrentTimeRange({
    start: Math.floor(start / 1000),
    end: Math.floor(end / 1000),
  })
}

/** 应用自定义时间范围 */
function applyCustomTimeRange() {
  if (!customStart.value || !customEnd.value) return
  const s = new Date(customStart.value).getTime()
  const e = new Date(customEnd.value).getTime()
  if (Number.isNaN(s) || Number.isNaN(e)) return
  if (e < s) return
  chatStore.setCurrentTimeRange({
    start: Math.floor(s / 1000),
    end: Math.floor(e / 1000),
  })
}

/** 时间范围的可读摘要 (chip 上显示) */
const timeRangeLabel = computed(() => {
  const r = chatStore.currentTimeRange
  if (!r) return ''
  const durMin = Math.round((r.end - r.start) / 60)
  const dur = durMin >= 60 ? `${Math.round(durMin / 60)} 小时` : `${durMin} 分钟`
  return dur
})

// ★ 摄像头范围完全在 sidebar 管理 (2026-10-14 重构)
//   输入区不再有范围指示条, 只在选中 > 0 时显示一个"取消"小按钮
//   详细状态/已选名单在 sidebar 摄像头组头部 + pills 中可见

// ============================================================
// P1: ConfirmDialog 状态 (危险操作二次确认)
// ============================================================
/** 当前待确认的 token */
const pendingConfirmToken = ref<string | null>(null)
/** 当前待确认的操作信息 */
const pendingConfirmInfo = computed(() => {
  if (!pendingConfirmToken.value) return null
  return chatStore.confirmTokens[pendingConfirmToken.value] ?? null
})
/** ConfirmDialog 是否显示 */
const showConfirmDialog = computed(() => pendingConfirmToken.value !== null)

/** 用户点击确认: 调用 sendMessageWithConfirm */
const onConfirmDangerous = async () => {
  if (!pendingConfirmToken.value) return
  const token = pendingConfirmToken.value
  pendingConfirmToken.value = null
  await chatStore.sendMessageWithConfirm(token)
}

/** 用户取消确认 */
const onCancelConfirm = () => {
  // ⚠️ P0-2 顺带修复 (2026-10-23):
  //   crypto.randomUUID 仅在 secure context (https / localhost) 可用.
  //   187 是 HTTP 内网部署 ⇒ crypto.randomUUID 为 undefined ⇒ TypeError
  //   ⇒ 用户点"取消"会抛异常, 取消流程也走不完.
  //   复用 store 里已有的 generateId (带 fallback), 保持全应用一致.
  chatStore.messages.push({
    id: chatStore.generateId(),
    role: 'system',
    content: `⚠️ 已取消操作`,
    timestamp: new Date(),
    plugins: [],
    isStreaming: false,
  })
  pendingConfirmToken.value = null
}

/** 监听 store.confirmTokens 变化: 有新 token 时自动弹出 ConfirmDialog */
watch(
  () => Object.keys(chatStore.confirmTokens),
  (keys) => {
    if (keys.length > 0 && !pendingConfirmToken.value) {
      // 取最新的 token (最后一个)
      pendingConfirmToken.value = keys[keys.length - 1]
    }
  },
  { deep: true }
)

const inputText = ref('')
const messageListRef = ref<HTMLElement | null>(null)
const inputRef = ref<HTMLTextAreaElement | null>(null)
const fileInputRef = ref<HTMLInputElement | null>(null)
const isUploading = ref(false)
const attachments = ref<Array<UploadResult & { id: string }>>([])

// ============================================================
// @ 命令面板 (支持两个 TAB: Agent / 摄像头)
// ============================================================
const showAtMenu = ref(false)
const atMenuIndex = ref(0)
const atMenuTab = ref<'agents' | 'cameras' | 'locations'>('agents')  // ★ P2: 当前激活的 TAB

/** @mention 查询字符串 */
const atQuery = computed(() => {
  if (!showAtMenu.value) return ''
  const text = inputText.value
  const cursor = inputRef.value?.selectionStart ?? text.length
  const before = text.slice(0, cursor)
  const atIdx = before.lastIndexOf('@')
  if (atIdx < 0) return ''
  const tail = before.slice(atIdx + 1)
  if (/\s/.test(tail)) return ''
  return tail
})

// ============================================================
// 快捷提问 chip (★ 2026-10-26 修订: 仅空状态显示)
//
// 目的: 新用户首次进入时不知道该问什么, 给两个"点一下就能发"的可见起点.
//
// ★ 为什么只在空状态 (hasMessages=false) 显示:
//   旧实现: 常驻在输入框内部顶部, 只判断 !isStreaming.
//   后果 (实测):
//     1) 已有对话后每次输入都看到两条示例问题 → 视觉噪音, 且永久撑高输入框 27px.
//     2) 更危险: 若用户已通过工具栏选了"时间范围" chip, 再点"过去1小时…",
//        store 里 currentTimeRange 的优先级**高于** query 里的自然语言时间
//        (chat.ts: options.time_range ?? currentTimeRange ?? undefined),
//        实际查询的时间段与按钮文案不符, 且无任何提示.
//   故改为挂在 .chat-empty 空状态区: 需要引导时在, 已有对话时自动消失,
//   顺带规避上述时间范围静默覆盖问题 (空状态下用户尚未选范围).
//
// 文案约束 (均为实测):
//   1) 必须带明确时间窗口, 否则后端 parseTimeRange 兜底 24h, 与文案不符.
//   2) 用 "发生了什么"(summary_search, ForceNoText=true), 不用 "发生什么事情"
//      (会被洗成 general_search + 文本 LIKE, 易 0 结果).
//   3) 纯摄像头类查询走自然语言会落到视频检索管线, 故此处不带该 chip;
//      需要摄像头元数据请 @摄像头管理.
// ============================================================
interface QuickPrompt {
  icon: string
  label: string
  query: string
}

// ★ 2026-10-26: 缺省提问 —— **单一事实来源**.
//
// 输入框为空时:
//   - placeholder 显示的灰色提示 = 本常量
//   - 点右侧发送按钮 = 发送本常量
// 二者共用同一个常量, 保证"看到的灰字" 与 "实际发出去的话" **永远一致**;
// 若将来改文案, 只改这一处, 不会出现"提示写 A、实际发 B"的漂移.
//
// 措辞依据 (线上 /search/parse 实测):
//   "过去1小时有什么事情发生" → summary_search, cleaned='什么事情发生',
//                                no_text_filter=true, 时间窗 1h ✅
//   注意不要写成 "发生什么事情" —— 它不含关键词 "事情发生", 会被洗成
//   general_search + 文本 LIKE, 易 0 结果 (见上方文案约束第 2 条).
const DEFAULT_QUERY = '过去1小时有什么事情发生'

const QUICK_PROMPTS: QuickPrompt[] = [
  { icon: '✨', label: DEFAULT_QUERY, query: DEFAULT_QUERY },
  { icon: '🚨', label: '有什么异常', query: '过去1小时有什么异常' },
]

// 写进输入框再走统一的 handleSend, 以复用 @mention / 附件 / 范围透传逻辑,
// 并让用户气泡的 display_text 与实际 query 一致 (可追溯).
const onQuickPrompt = (p: QuickPrompt) => {
  if (chatStore.isStreaming) return
  inputText.value = p.query
  nextTick(() => { void handleSend() })
}

/**
 * ★ 2026-11-05: @ 菜单只展示**后端已注册且启用**的 Agent.
 *
 * 根因: atAgentItems 此前直接用 AGENT_DEFS (硬编码 17 条) ⇒ 把"视频剪辑"、
 *       "Frigate 桥接"这类后端根本没实现的入口摆给用户, 点下去只得到
 *       "backend unavailable" 之类的失败提示.
 *
 * 修法: 可用性以**后端 registry** 为准 (agentsStore.agents, 来自
 *       GET /api/v1/agents 的 enabled 标记). 后端未注册的 Agent 不展示.
 *       加载中/失败时列表为空 —— 宁可暂时没有入口, 也不给必然失败的入口.
 */
const availableAgentDefs = computed(() => {
  const names = new Set(
    agentsStore.agents.filter((a) => a.enabled).map((a) => a.name)
  )
  return filterAvailableAgents(AGENT_DEFS, names)
})

/** Agent 列表 (按 TAB 过滤) */
const atAgentItems = computed(() => {
  const q = atQuery.value.toLowerCase()
  if (!q) return availableAgentDefs.value
  return availableAgentDefs.value.filter(
    a => a.name.includes(q) || a.label.toLowerCase().includes(q) || a.description.toLowerCase().includes(q)
  )
})

/** ★ P2: 摄像头列表 (按 TAB 过滤, name/location 模糊匹配) */
const atCameraItems = computed(() => {
  const q = atQuery.value.toLowerCase()
  if (!q) return cameraList.value.slice(0, 20)  // 无 query 时最多显示 20 个
  return cameraList.value
    .filter(c =>
      c.name.toLowerCase().includes(q) ||
      (c.location && c.location.toLowerCase().includes(q)) ||
      (c.description && c.description.toLowerCase().includes(q))
    )
    .slice(0, 20)
})

/** 当前 TAB 的菜单项数量 */
const currentTabCount = computed(() => {
  if (atMenuTab.value === 'agents') return atAgentItems.value.length
  if (atMenuTab.value === 'cameras') return atCameraItems.value.length
  return atLocationItems.value.length
})

/** ★ 方案 B (2026-10-21): 位置列表 (@ 菜单第 3 个 TAB) */
const atLocationItems = computed(() => {
  const q = atQuery.value.toLowerCase()
  const all = locationGroups.value.map(g => ({
    name: g.name,
    cameraCount: g.cameras.length,
    onlineCount: g.onlineCount,
  }))
  if (!q) return all
  return all.filter(l => l.name.toLowerCase().includes(q))
})

/**
 * ★ 方案 B (2026-10-21): 选中位置 → 填充 @位置名 + 同步到 currentLocations
 *
 * 语义: 选中一个位置 = 该位置下所有摄像头纳入范围.
 * 与 @摄像头 的区别: @摄像头 是单点, @位置 是整组.
 */
const selectLocationFromMenu = (loc: { name: string }) => {
  const text = inputText.value
  const cursor = inputRef.value?.selectionStart ?? text.length
  const before = text.slice(0, cursor)
  const atIdx = before.lastIndexOf('@')
  if (atIdx < 0) return
  const after = text.slice(cursor)
  const head = text.slice(0, atIdx)
  inputText.value = head + '@' + loc.name + ' ' + after
  showAtMenu.value = false
  // ★ 关键: 把位置写入 store.currentLocations (Hub 端会展开成 camera_ids)
  if (!chatStore.currentLocations.includes(loc.name)) {
    chatStore.setLocations([...chatStore.currentLocations, loc.name])
  }
  nextTick(() => {
    const newPos = (head + '@' + loc.name + ' ').length
    inputRef.value?.focus()
    inputRef.value?.setSelectionRange(newPos, newPos)
    autoResize()
  })
}

watch(atQuery, () => {
  atMenuIndex.value = 0
})

const onInput = () => {
  autoResize()
  const text = inputText.value
  const cursor = inputRef.value?.selectionStart ?? text.length
  const before = text.slice(0, cursor)
  const atIdx = before.lastIndexOf('@')
  if (atIdx < 0) {
    showAtMenu.value = false
    return
  }
  const tail = before.slice(atIdx + 1)
  if (/\s/.test(tail)) {
    showAtMenu.value = false
    return
  }
  showAtMenu.value = true
  atMenuIndex.value = 0
  // ★ P2: 智能 TAB 切换: query 含数字/中文 → 更像摄像头名
  // 自动优先切到 cameras tab
  const q = tail
  if (/[\d\u4e00-\u9fa5]/.test(q)) {
    // 摄像头名通常含中文或数字 (如 "东门A", "Camera-01")
    atMenuTab.value = 'cameras'
  } else {
    atMenuTab.value = 'agents'
  }
}
/** ★ P2: 选中摄像头 → 填充 @摄像头名 并同步到 currentCameraIds */
const selectCameraFromMenu = (cam: CameraInfo) => {
  const text = inputText.value
  const cursor = inputRef.value?.selectionStart ?? text.length
  const before = text.slice(0, cursor)
  const atIdx = before.lastIndexOf('@')
  if (atIdx < 0) return
  const after = text.slice(cursor)
  const head = text.slice(0, atIdx)
  inputText.value = head + '@' + cam.name + ' ' + after
  showAtMenu.value = false
  // ★ 关键: 把摄像头 id 写入 store.currentCameraIds
  chatStore.currentCameraIds = [cam.id]
  nextTick(() => {
    const newPos = (head + '@' + cam.name + ' ').length
    inputRef.value?.focus()
    inputRef.value?.setSelectionRange(newPos, newPos)
    autoResize()
  })
}

const selectAgentFromMenu = (agent = atAgentItems.value[atMenuIndex.value]) => {
  if (!agent) return
  const text = inputText.value
  const cursor = inputRef.value?.selectionStart ?? text.length
  const before = text.slice(0, cursor)
  const atIdx = before.lastIndexOf('@')
  if (atIdx < 0) return
  const after = text.slice(cursor)
  const head = text.slice(0, atIdx)
  // ★ UX 改进 (2026-10-15, bug #mention-show-internal-name):
  //   之前: 插入 '@' + agent.name → 用户看到 "@search_events" (技术标识符)
  //   现在: 插入 '@' + agent.label → 用户看到 "@事件搜索" (用户友好)
  //   - parseAtMentions 同时支持 @name 和 @label, 见下方
  //   - chat store 仍能正确提取 agent_names
  inputText.value = head + '@' + agent.label + ' ' + after
  showAtMenu.value = false
  nextTick(() => {
    const newPos = (head + '@' + agent.label + ' ').length
    inputRef.value?.focus()
    inputRef.value?.setSelectionRange(newPos, newPos)
    autoResize()
  })
}

const closeAtMenu = () => {
  showAtMenu.value = false
}

// 拦截 keydown 处理菜单导航 (优先级高于默认 Enter 发送)
const handleKeydownWithMenu = (e: KeyboardEvent) => {
  // ★ 2026-10-26: IME 组词期间不拦截任何按键 — 否则中文用户用回车/方向键
  //   选候选词会误触发菜单选择 (选错 Agent/摄像头) 或误发送.
  if (e.isComposing || e.keyCode === 229) return
  if (showAtMenu.value) {
    // Tab 切换: Ctrl+Tab 在 Agent/摄像头/位置间循环
    if (e.key === 'Tab' && e.ctrlKey) {
      e.preventDefault()
      // ★ 方案 B (2026-10-21): 3 个 TAB 循环
      const tabs: Array<'agents' | 'cameras' | 'locations'> = ['agents', 'cameras', 'locations']
      const cur = tabs.indexOf(atMenuTab.value)
      atMenuTab.value = tabs[(cur + 1) % tabs.length]
      atMenuIndex.value = 0
      return
    }
    const itemCount = currentTabCount.value
    if (itemCount === 0) return
    if (e.key === 'ArrowDown') {
      e.preventDefault()
      atMenuIndex.value = (atMenuIndex.value + 1) % itemCount
      return
    }
    if (e.key === 'ArrowUp') {
      e.preventDefault()
      atMenuIndex.value =
        (atMenuIndex.value - 1 + itemCount) % itemCount
      return
    }
    if (e.key === 'Enter' || e.key === 'Tab') {
      e.preventDefault()
      if (atMenuTab.value === 'agents') {
        selectAgentFromMenu()
      } else if (atMenuTab.value === 'cameras') {
        const cam = atCameraItems.value[atMenuIndex.value]
        if (cam) selectCameraFromMenu(cam)
      } else {
        // ★ 方案 B (2026-10-21): 位置 TAB
        const loc = atLocationItems.value[atMenuIndex.value]
        if (loc) selectLocationFromMenu(loc)
      }
      return
    }
    if (e.key === 'Escape') {
      e.preventDefault()
      closeAtMenu()
      return
    }
  }
  handleKeydown(e)
}

// 失焦时关闭菜单 (点击别处)
const handleBlur = () => {
  // 延迟关闭, 让点击菜单项的 @click 先触发
  setTimeout(() => { showAtMenu.value = false }, 150)
}

// 监听 ESC 关闭的全局事件 (textarea 在 focus 时由 keydown 处理)
// 点击 chip "@ 引用 Agent" 直接弹出 (无 query 模式)
const onAt = () => {
  if (!inputText.value.endsWith('@')) {
    inputText.value = inputText.value + '@'
  }
  nextTick(() => {
    inputRef.value?.focus()
    onInput()
  })
}

// P0: 鉴权已经在 router 守卫层强制 (未登录跳 /login), 这里不再生成匿名 user_id.
// P2: 同时加载摄像头列表 (用于 @mention 解析)
onMounted(async () => {
  // ★ 2026-11-05: 加载后端 Agent 列表 (@ 菜单的数据源).
  //   @ 菜单只展示后端已注册且启用的 Agent —— 单一真相源在 registry.
  //   AppLayout 也会加载一次, 但 ChatView 可能被 keep-alive 复用/独立进入,
  //   这里再拉一次保证 @ 菜单数据就绪 (Pinia store 会去重, 开销可忽略).
  void agentsStore.loadAgents()

  // ★ 2026-11-05: 摄像头列表统一由 cameraStore 负责加载 (此处不再重复拉取).
  //   侧栏/管理页/@菜单都读同一份数据, 写操作后自动收敛.
  void cameraStore.load()
})

// ============================================================
// Chat 逻辑
// ============================================================
const scrollToBottom = async () => {
  await nextTick()
  if (messageListRef.value) {
    messageListRef.value.scrollTop = messageListRef.value.scrollHeight
  }
}

watch(
  () => chatStore.messages.length,
  () => scrollToBottom()
)

// ============================================================
// Plugin Action 处理: 把 ChatMessage 的 @action 事件转发到 chatStore
// (ChatMessage → ChatView → chatStore.handlePluginAction)
// 这样组件层只关心"发什么", 不关心"做什么"
// ============================================================
const handlePluginAction = (action: { type: string; payload: any }) => {
  // 透传到 store, store 里有 switch 处理每种 action_type
  chatStore.handlePluginAction(action)
}

const handlePluginError = (err: any) => {
  // 兜底: 在 UI 上显示错误 (而不是只在 console)
  console.error('[ChatView] plugin error:', err)
  // 可选: 用 chatStore.error 推一个全局错误条
  // (当前 store.error 会覆盖当前内容, 这里用 console 简单处理, P1 可改为 UI Toast)
}

// ============================================================
// @mention 解析: "@agent_label" → agent_names, "@摄像头名" → camera_ids
// ============================================================
/**
 * 解析 @mention, 返回干净 query + agent_names + camera_ids
 * 规则:
 *   - @后跟 agent label (e.g. "@事件搜索") 或 agent name (e.g. "@search_events")
 *     → agentNames (返回的是 name, 喂给后端)
 *   - @后跟摄像头名字 (cameraListByName 匹配) → cameraIds
 *   - 其他 → 忽略 (由 LLM 处理)
 *
 * ★ UX (2026-10-15, bug #mention-show-internal-name):
 *   输入框现在显示 @label (用户友好), 所以必须支持 label 解析.
 *   仍然兼容 name (防止用户手打 @search_events, 或历史 data)
 */
const parseAtMentions = (text: string): {
  cleanQuery: string
  agentNames: string[]
  cameraIds: string[]
  locations: string[]
} => {
  const agentNames: string[] = []
  const cameraIds: string[] = []
  // ★ 方案 B (2026-10-21): 位置 (@前区 → locations)
  const locations: string[] = []
  const re = /@([a-zA-Z\u4e00-\u9fa5][a-zA-Z0-9_\-\u4e00-\u9fa5]*)/g
  // ★ label → name 映射, O(1) 查找
  //
  // ★ 2026-11-05: 只取**后端可用**的 Agent 定义.
  //   否则用户手打 "@视频剪辑" 仍会被解析成 agent_names=[video_edit],
  //   绕过了 @ 菜单的过滤 ⇒ 后端收到一个不可实现的 agent_names.
  //   与 @ 菜单 (atAgentItems) 用同一个 availableAgentDefs, 保证两处口径一致.
  const labelToName = new Map<string, string>()
  const availableNames = new Set<string>()
  for (const def of availableAgentDefs.value) {
    if (def.label) labelToName.set(def.label, def.name)
    availableNames.add(def.name)
  }
  let m: RegExpExecArray | null
  while ((m = re.exec(text)) !== null) {
    const token = m[1]
    // ★ 先试 @label (用户友好路径): "@事件搜索" → "search_events"
    const nameByLabel = labelToName.get(token)
    if (nameByLabel && !agentNames.includes(nameByLabel)) {
      agentNames.push(nameByLabel)
      continue
    }
    // 再试 @name (技术路径, 兼容): "@search_events" → "search_events"
    if (availableNames.has(token) && !agentNames.includes(token)) {
      agentNames.push(token)
      continue
    }
    // 再试摄像头
    const camId = cameraListByName.value.get(token)
    if (camId && !cameraIds.includes(camId)) {
      cameraIds.push(camId)
      continue
    }
    // ★ 方案 B (2026-10-21): 最后试位置 (摄像头名优先, 避免歧义)
    if (locationGroups.value.some(g => g.name === token) && !locations.includes(token)) {
      locations.push(token)
    }
  }
  // cleanQuery 去掉 @xxx 前缀
  const cleanQuery = text.replace(re, '').replace(/\s+/g, ' ').trim()
  return { cleanQuery, agentNames, cameraIds, locations }
}

// ★ P0 FIX (2026-10-21, bug #llm-cannot-extract-alert-id-from-nl-query):
//   llmQueryOverride 用于"用户可读文本 != 发给 LLM 的 query"的场景 (smart_tip 入口).
//   例如: 用户气泡显示 "详细分析这条告警（东门A · 陌生人滞留，紧急级）",
//   而 LLM 收到 "... \n[context] alert_id=alert-abc123, camera_id=cam-0341",
//   小模型能稳定 key-value 抽取, 不会把整句当成 alert_id.
//   为 undefined 时行为完全不变 (普通输入框).
const handleSend = async (
  llmQueryOverride?: string,
  opts?: { useDefaultIfEmpty?: boolean },
) => {
  const typed = inputText.value.trim()
  // ★ 2026-10-26: 输入框为空时点发送按钮 → 发送缺省提问 (与 placeholder 同一个常量).
  //   仅当调用方显式传 useDefaultIfEmpty (即"点按钮") 才生效:
  //   空输入按 Enter **不** 触发, 避免用户误按回车白烧一次 LLM 请求.
  //   有附件时不走缺省 (附件自带 "请分析这张图片" 兜底), 保持既有语义.
  const useDefault = typed === '' && attachments.value.length === 0 &&
    opts?.useDefaultIfEmpty === true
  const text = useDefault ? DEFAULT_QUERY : typed
  if ((!text && attachments.value.length === 0) || chatStore.isStreaming) return
  const { cleanQuery, agentNames, cameraIds, locations } = parseAtMentions(text)
  inputText.value = ''
  const atts = attachments.value.slice()
  attachments.value = []
  // 发送给 LLM 的实际 query: override 优先, 否则用剥掉 @mention 的 cleanQuery
  const queryToLLM = llmQueryOverride ?? cleanQuery
  try {
    // ★ UX (2026-10-15, bug #mention-show-internal-name):
    //   sendMessage 的第一个参数是 cleanQuery (剥掉 @mention, 给后端 + LLM),
    //   display_text 传原始 text (含 @事件搜索 等 label), 用于 UI 显示/历史回查.
    //   这样用户看到的是 "@事件搜索 行人" 而不是 "行人", 知道当时选了什么 agent.
    await chatStore.sendMessage(queryToLLM || (atts.length ? '请分析这张图片' : ''), {
      agent_names: agentNames.length ? agentNames : undefined,
      // ★ P2: camera_ids 透传 (优先级: 1. parseAtMentions 解析  2. sidebar CameraPanelSidebar 选中)
      camera_ids: cameraIds.length > 0
        ? cameraIds
        : (chatStore.currentCameraIds.length > 0 ? chatStore.currentCameraIds : undefined),
      // ★ 方案 B (2026-10-21): locations 透传 (与 camera_ids 并集, Hub 端展开成 camera_ids)
      locations: locations.length > 0
        ? locations
        : (chatStore.currentLocations.length > 0 ? chatStore.currentLocations : undefined),
      attachments: atts.map(a => ({ url: a.url, type: a.type, name: a.name, media_id: a.media_id })),
      display_text: text,
    })
  } catch (e) {
    console.error('[handleSend] store.sendMessage 抛错:', e)
    chatStore.error = e instanceof Error ? e.message : String(e)
  }
  inputRef.value?.focus()
}

/**
 * 发送按钮 / 回车的无参包装.
 * ★ P0 FIX (2026-10-21): 不能直接 `@click="handleSend"` —
 *   handleSend(llmQueryOverride?) 的参数会被 DOM 事件对象 (PointerEvent) 填充,
 *   导致 query 被污染成 "[object PointerEvent]". 必须用无参包装隔开.
 *
 * ★ 2026-10-26: 点按钮时允许"空输入发送缺省提问" (useDefaultIfEmpty),
 *   使输入框为空时按钮仍可用: 灰色 placeholder 写什么, 点一下就发什么.
 *   回车路径不传该选项 —— 空输入误按回车不应消耗一次请求.
 *
 * ★★★ P0 (2026-11-10, bug #stop-button-ineffective): 按态分派.
 *
 *   修复前: 按钮在 streaming 态**只显示** ■ 符号, 但点击仍走 handleSend,
 *   而 handleSend 开头有 `if (chatStore.isStreaming) return` ⇒ 直接返回,
 *   **什么都没发生** ⇒ 用户点"停止"毫无反应, 只能等后端跑完 (实测 35-40s).
 *
 *   修复后: streaming 态的点击 = **停止**; 其余态 = 发送.
 *   这才让按钮的视觉语义 (■) 与行为语义一致 —— 控件必须言行一致.
 */
const onSendClick = () => {
  // ★ 流式中 ⇒ 停止, 而不是发送.
  if (chatStore.isStreaming) {
    void chatStore.stopStreaming()
    return
  }
  return handleSend(undefined, { useDefaultIfEmpty: true })
}

// ============================================================
// ★ 方案 B (2026-10-21): 发送按钮四态
//
//   idle      — 无内容; ★ 2026-10-26 改为**可点击**: 点击发送缺省提问
//   blocked   — 有内容但需要用户先处理 (当前无此场景, 预留)
//   ready     — 可发送
//   streaming — 流式中, 点击 = 停止
// ============================================================
type SendState = 'idle' | 'blocked' | 'ready' | 'streaming'
const sendState = computed<SendState>(() => {
  if (chatStore.isStreaming) return 'streaming'
  const hasContent = !!inputText.value.trim() || attachments.value.length > 0
  return hasContent ? 'ready' : 'idle'
})

// ============================================================
// 多模态附件 (image / video) 上传
// ============================================================
const onAttachClick = () => {
  fileInputRef.value?.click()
}

const onFileSelected = async (e: Event) => {
  const target = e.target as HTMLInputElement
  const files = Array.from(target.files || [])
  // 清空 input, 允许重复选择同一文件
  target.value = ''
  if (files.length === 0) return
  isUploading.value = true
  for (const file of files) {
    if (!isUploadable(file)) {
      console.warn('[Upload] 跳过不支持的文件:', file.name, file.type, file.size)
      continue
    }
    try {
      const res = await uploadFile(file)
      attachments.value.push({ ...res, id: res.media_id })
    } catch (err) {
      console.error('[Upload] 失败:', file.name, err)
      chatStore.error = `上传失败: ${file.name}`
    }
  }
  isUploading.value = false
}

const removeAttachment = (id: string) => {
  attachments.value = attachments.value.filter(a => a.id !== id)
}

const handleKeydown = (e: KeyboardEvent) => {
  // ★ 2026-10-26: 中文输入法 (IME) 组词中按回车是"上屏/确认候选词",
  //   不是"发送". 原实现未判断 isComposing, 中文用户选词按回车会误发送.
  //   这在引入"快捷提问"后更危险 (误发 = 一次真实 LLM 调用 + 会话记录).
  //   keyCode 229 是部分浏览器 (Safari/旧 Chrome) 在组词期间的兜底标识.
  if (e.isComposing || e.keyCode === 229) return
  if (e.key === 'Enter' && !e.shiftKey) {
    e.preventDefault()
    handleSend()
  }
}

const autoResize = () => {
  if (inputRef.value) {
    inputRef.value.style.height = 'auto'
    inputRef.value.style.height = Math.min(inputRef.value.scrollHeight, 150) + 'px'
  }
}

// ============================================================
// /@# chip 行为
// TODO Phase 2: 实现真正的命令面板
//   - "/" 弹出 slash commands 列表 (/search /report /clear)
//   - "@" 弹出 Agent 列表 (从 AGENT_DEFS 渲染)
//   - "#" 弹出 chatStore.sessions 列表
// 本期: 仅插入字符 + focus, 维持 dsh 范式视觉
// ============================================================
const onSlash = () => {
  if (!inputText.value.startsWith('/')) {
    inputText.value = '/' + inputText.value
  }
  nextTick(() => inputRef.value?.focus())
}

// ============================================================
// P0 FIX (2026-10-21, bug #tip-query-not-consumed-when-on-chat):
//   原 onMounted 只在组件首次挂载时解析 route.query.
//   用户已在 /chat 页面时点 tip → router.push → query 变化 → onMounted 不重跑 → tip 不生效.
//   修复: 抽取为 handleRouteQuery() 并加 watch, 覆盖所有 query 变化场景.
//   注意: onMounted 和 watch 都可能触发 handleRouteQuery; 通过 router.replace 异步清 query 防止重复.
//
// ★ P0 FIX (2026-10-21, bug #llm-cannot-extract-alert-id-from-nl-query):
//   双轨输入:
//     - route.state.tipQuery      → 发给 LLM (含结构化 ctx)
//     - route.state.tipDisplayText / route.query.preset → 用户气泡显示
//   state 优先 (主路径), query.preset 降级 (state 丢失时, 如直接分享链接).
// ============================================================
/** 上一次处理的入口参数快照, 用于防止 onMounted 和 watch 重复处理 */
let lastHandledPreset = ''
let lastHandledAgent = ''
let lastHandledStateQuery = ''

/** 统一处理 route 中的入口参数 (state.tipQuery / query.preset / query.agent) */
const handleRouteQuery = async () => {
  const preset = route.query.preset as string | undefined
  const agentName = route.query.agent as string | undefined
  // ★ 从 route state 取 LLM 版 query (含结构化 ctx)
  const stateQuery = (routeState.value?.tipQuery as string | undefined) || ''
  if (!preset && !agentName && !stateQuery) return
  // 防止 onMounted 和 watch 重复处理同一入口
  if (
    preset === lastHandledPreset &&
    agentName === lastHandledAgent &&
    stateQuery === lastHandledStateQuery
  ) {
    return
  }
  lastHandledPreset = preset || ''
  lastHandledAgent = agentName || ''
  lastHandledStateQuery = stateQuery
  if (stateQuery) {
    // ★ smart_tip 入口: 用户气泡显示可读文本, LLM 收到含 ctx 的 query
    const displayText = (routeState.value?.tipDisplayText as string | undefined) || preset || stateQuery
    inputText.value = displayText
    await nextTick()
    await handleSend(stateQuery)
  } else if (preset) {
    // 降级路径: 无 state (直接分享链接 / 旧版 tip), 用 preset 原文
    inputText.value = preset
    await nextTick()
    handleSend()
  } else if (agentName) {
    const def = findAgentDef(agentName)
    if (def) {
      trackUse(agentName)
      inputText.value = def.defaultQuery
      await nextTick()
      handleSend()
    }
  }
  // 清理 query, 避免 F5 重复触发; 异步执行让 watch 和 onMounted 都能看到 query
  //
  // ★ P0 FIX (2026-10-26, bug #tip-state-not-cleared):
  //   原写法 `router.replace({ query: {}, state: {} })` **清不掉 state**.
  //   源码依据 (vue-router.mjs 的 history.replace):
  //     changeLocation(to, assign({}, history$1.state, buildState(...), data, {...}), true)
  //   —— 旧 history.state 先被铺开, 传入的 `data` 只做覆盖.
  //   传 `{}` 没有任何字段 → 一个字段都覆盖不掉 → tipQuery 残留.
  //   实测: replace({state:{}}) 后 history.state.tipQuery 仍是旧值.
  //
  //   残留的后果不只是"重复触发": 下次用户**从别的入口**进入 /chat 时,
  //   陈旧的 tipQuery 仍在 history.state 里, 会被当成新的 tip 入口消费.
  //
  //   修复: 显式把字段置空串 (空串会被 `stateQuery || ''` 判为无值).
  nextTick(() =>
    router.replace({ query: {}, state: { tipQuery: '', tipDisplayText: '' } })
  )
}

onMounted(async () => {
  scrollToBottom()
  chatStore.loadSessions()
  await handleRouteQuery()

  // ★ 2026-10-21: 监听 composer 尺寸变化 / 窗口 resize, 重新对齐 flyout
  //   触发场景: chat-empty 动画过渡 (max-width 768px → 960px),
  //             上传附件后 chip 宽度变化, 窗口 resize, devtools 开关面板.
  watch(openFlyout, (k) => {
    if (k !== 'none') nextTick(() => syncFlyoutAnchor(k))
  })
  if (surfaceRef.value && 'ResizeObserver' in window) {
    surfaceRO = new ResizeObserver(() => {
      if (openFlyout.value !== 'none') syncFlyoutAnchor()
    })
    surfaceRO.observe(surfaceRef.value)
  }
  window.addEventListener('resize', reAnchor)
})

/** flyout 重锚定 (顶部声明 + 在 onMounted 注册) */
function reAnchor() {
  if (openFlyout.value !== 'none') syncFlyoutAnchor()
}

/**
 * ★ 2026-10-21: 卸载时清理全局监听.
 * 之前 resize listener 与 ResizeObserver 无对应清理 ——
 * 路由切走再回来会不断累积 (每个 ChatView 实例都留一份), 属内存泄漏.
 */
onUnmounted(() => {
  window.removeEventListener('resize', reAnchor)
  surfaceRO?.disconnect()
  surfaceRO = null
})

/**
 * ★ 2026-10-26: keep-alive 生效后, 从 /agents 等页面返回时组件**不再重新挂载**,
 * onMounted 不会重跑. 这里补上返回时需要的两件事:
 *   1) 重新锚定 flyout — 离开期间窗口可能变化, 缓存的绝对坐标会错位.
 *   2) 滚动到底 — 用户返回时最关心的是最新消息, 而不是离开时的位置.
 * 注意: 不在这里重新 loadSessions / handleRouteQuery ——
 *   session 切换由 store 驱动; 路由 tip/agent 入口由下方 route watch 处理.
 */
onActivated(() => {
  if (openFlyout.value !== 'none') nextTick(() => syncFlyoutAnchor())
  scrollToBottom()
})

/**
 * ★ 2026-10-26: 切换会话时清空输入框.
 *
 * 加 keep-alive 之前, 切会话会重建组件, inputText 自然归零;
 * 现在组件被缓存, 若不显式清理, 上一个会话的草稿会带到新会话里 ——
 * 用户很容易把 A 会话的半句话发给 B 会话的上下文 (隐性数据串味).
 * 保留"切会话即清空"的原语义, 与 ChatGPT 等产品一致.
 */
watch(
  () => chatStore.sessionId,
  () => { inputText.value = '' },
)

/**
 * 监听路由入口参数变化, 覆盖已在 /chat 时点 tip / 点智能体 的场景.
 * ★ P0 FIX (2026-10-21): 同时监听 route.state
 *   tip 入口的 LLM 版 query 走 route.state (query.preset 只放用户可读版),
 *   若只监听 query, state 变化时不会触发.
 */
watch(
  () => [route.query, routeState.value?.tipQuery],
  () => {
    handleRouteQuery()
  }
)

// ============================================================
// 阶段演进 TODO
// ============================================================
// TODO Phase 2: /@# chip 升级为真正的命令面板
//   - "/" 输入后弹出 slash commands 弹窗 (内置命令: /search /report /clear /help)
//   - "@" 输入后弹出 Agent 选择浮层 (从 AGENT_DEFS 渲染, 显示 emoji + label + 描述)
//   - "#" 输入后弹出 chatStore.sessions 列表 (支持选择历史对话引用)
//   - 弹窗定位: textarea 下方绝对定位, 键盘 ↑↓ 选择, Enter 确认, Esc 关闭
//   - 状态管理: 新建 useCommandPanel composable, ref 控制显示/隐藏/选中索引
//
// TODO Phase 4: 考虑将内联 composer 抽取为独立组件, 与其他 chat 子组件统一风格
//   - 当前直接内联在 ChatView.vue (方案 A, 已采用)
//   - 历史: 曾计划用 InputBox.vue, 后因样式与 v18 不一致/接口对接成本, 改为内联实现
//   - InputBox.vue 已删除 (2026-10-14)
</script>

<template>
  <div class="chat-view">
    <!-- ============ 消息 / 欢迎区 ============ -->
    <div ref="messageListRef" class="chat-view__scroll">
      <!-- v18 极简空状态 -->
      <div v-if="!chatStore.hasMessages && !chatStore.isLoading" class="chat-empty">
        <div class="chat-empty__brand">
          <svg class="chat-empty__logo" viewBox="0 0 32 48" fill="none" aria-label="SPACEMIT">
            <path fill="#b0e237" d="m13.391 38.35-9.83-4.915a1.83 1.83 0 0 1-1.012-1.638V22.4a1.83 1.83 0 0 1 2.649-1.638l9.83 4.916a1.83 1.83 0 0 1 1.013 1.637v9.399a1.83 1.83 0 0 1-2.65 1.637"/>
            <path fill="#c0e767" d="m20.077 19.214 7.628-3.815a1.83 1.83 0 0 0 1.012-1.637V6.527a1.625 1.625 0 0 0-2.348-1.449L18.74 8.89a1.83 1.83 0 0 0-1.012 1.637v7.235a1.624 1.624 0 0 0 2.35 1.452"/>
            <path fill="#d0ee90" d="m19.715 28.464 4.131-2.065a1.83 1.83 0 0 0 1.012-1.637v-3.776a1.374 1.374 0 0 0-1.989-1.23l-4.13 2.066a1.83 1.83 0 0 0-1.012 1.637v3.774a1.374 1.374 0 0 0 1.988 1.231"/>
          </svg>
          <h1 class="chat-empty__title">视频知识智能助手</h1>
          <p class="chat-empty__subtitle">进迭时空 · 视频智能平台</p>
        </div>
        <div class="chat-empty__tip">
          <span class="chat-empty__tip-icon">💡</span>
          <span>直接描述你的问题, AI 自动选择最合适的 Agent 处理</span>
        </div>

        <!-- ═══ 快捷提问 chips (★ 2026-10-26: 仅空状态 + 无已选时间范围) ═══
             首次进入时的"可见起点", 点一下直接发送.

             为什么还要排除 currentTimeRange:
               即便处于空状态, 用户仍可先从工具栏/composer 选好"时间范围" chip.
               此时若再点"过去1小时发生了什么", store 的优先级是
                 options.time_range ?? currentTimeRange ?? undefined
               → 已选范围**覆盖**文案里的"过去1小时", 实际查询窗口与按钮文案
                 不符, 且界面上没有任何提示 (静默不一致).
               两个都表达时间时无法调和, 故直接不给入口: 用户已明确选择了时间段,
               说明他知道要查什么, 不需要示例引导.
               摄像头/位置范围不冲突 (那是过滤维度, 与时间正交), 不隐藏. -->
        <div
          v-if="!chatStore.isStreaming && !chatStore.currentTimeRange"
          class="chat-empty__quick"
        >
          <button
            v-for="qp in QUICK_PROMPTS"
            :key="qp.query"
            class="chat-empty__quick-item"
            :title="`发送: ${qp.query}`"
            @click="onQuickPrompt(qp)"
          >
            <span class="chat-empty__quick-icon">{{ qp.icon }}</span>
            <span>{{ qp.label }}</span>
          </button>
        </div>
      </div>

      <!-- 对话历史 -->
      <div v-else class="chat-view__messages">
        <ChatMessage
          v-for="message in chatStore.messages"
          :key="message.id"
          :message="message"
          @action="handlePluginAction"
          @pluginError="handlePluginError"
        />

        <div v-if="chatStore.isLoading" class="chat-view__loading">
          <div class="chat-view__avatar">AI</div>
          <div class="chat-view__loading-bubble">
            <span class="chat-view__loading-dot animate-typing"></span>
            <span class="chat-view__loading-dot animate-typing" style="animation-delay: 0.2s"></span>
            <span class="chat-view__loading-dot animate-typing" style="animation-delay: 0.4s"></span>
          </div>
        </div>
      </div>
    </div>

    <!--
      ⚠️ 错误条: 提到 v-if/v-else 之外, 保证任何状态下用户都能看到反馈.
      之前放在 v-else 块内, 当 messages 被清空时整个块不渲染 → 错误不可见.
    -->
    <div v-if="chatStore.error" class="chat-view__error-banner">
      <span class="chat-view__error-icon">!</span>
      <span class="chat-view__error-text">{{ chatStore.error }}</span>
      <button class="chat-view__error-dismiss" @click="chatStore.error = null" title="关闭">×</button>
    </div>

    <!-- ============ 输入区 (方案 B: chip 化重构) ============ -->
    <div class="chat-view__composer">
      <div class="cb" :class="{ 'cb--empty': chatStore.messages.length === 0 }">
        <div ref="surfaceRef" class="cb__surface" :style="flyoutStyle">
          <!-- ═══ 范围 chips 区 (摄像头 / 位置 / 时间) ═══ -->
          <div v-if="scopeCameras.length || scopeLocations.length || chatStore.currentTimeRange" class="cb__res-row">
            <!-- 📹 摄像头 chip -->
            <span
              v-for="cam in scopeCameras"
              :key="'cam-' + cam.id"
              class="cb__res cb__res--cam"
              :title="cam.location ? `${cam.name} · ${cam.location}` : cam.name"
            >
              📹 <b>{{ cam.name }}</b>
              <span v-if="cam.location" class="cb__res__sub">· {{ cam.location }}</span>
              <button class="cb__res__x" title="移除此摄像头" @click="removeScopeCamera(cam.id)">×</button>
            </span>

            <!-- 📍 位置 chip (整组) -->
            <span
              v-for="loc in scopeLocations"
              :key="'loc-' + loc"
              class="cb__res cb__res--loc"
              :title="`${loc} · ${locationCameraCount(loc)} 个摄像头`"
            >
              📍 <b>{{ loc }}</b>
              <span class="cb__res__sub">· {{ locationCameraCount(loc) }} 路</span>
              <button class="cb__res__x" title="移除此位置" @click="removeScopeLocation(loc)">×</button>
            </span>

            <!-- 🕐 时间范围 chip -->
            <span v-if="chatStore.currentTimeRange" class="cb__res cb__res--time" title="时间范围">
              🕐 <b>{{ timeRangeLabel }}</b>
              <button class="cb__res__x" title="清除时间范围" @click="removeScopeTime">×</button>
            </span>
          </div>

          <!-- ═══ 已上传媒体预览 ═══ -->
          <div v-if="attachments.length > 0" class="cb__attachments">
            <MediaPreview
              v-for="att in attachments"
              :key="att.id"
              :url="att.url"
              :type="att.type"
              :name="att.name"
              :size="att.size"
              @remove="removeAttachment(att.id)"
            />
          </div>

          <!-- ═══ 输入区 ═══ -->
          <div class="cb__input">
            <textarea
              ref="inputRef"
              v-model="inputText"
              class="cb__ta"
              :placeholder="attachments.length > 0 ? '描述这张图片/视频...' : DEFAULT_QUERY"
              rows="1"
              :disabled="chatStore.isStreaming"
              @keydown="handleKeydownWithMenu"
              @input="onInput"
              @blur="handleBlur"
            />

            <!-- ★ P2: @ 菜单 (支持 Agent / 摄像头 / 位置 三个 TAB) -->
            <div
              v-if="showAtMenu"
              class="at-menu"
              @mousedown.prevent
            >
              <!-- TAB 切换 -->
              <div class="at-menu__tabs">
                <button
                  class="at-menu__tab"
                  :class="{ 'at-menu__tab--active': atMenuTab === 'agents' }"
                  @click="atMenuTab = 'agents'; atMenuIndex = 0"
                >
                  🤖 Agent
                  <span class="tab-count">{{ atAgentItems.length }}</span>
                </button>
                <button
                  class="at-menu__tab"
                  :class="{ 'at-menu__tab--active': atMenuTab === 'cameras' }"
                  @click="atMenuTab = 'cameras'; atMenuIndex = 0"
                >
                  📹 摄像头
                  <span class="tab-count">{{ atCameraItems.length }}</span>
                </button>
                <!-- ★ 方案 B (2026-10-21): 位置 TAB -->
                <button
                  class="at-menu__tab"
                  :class="{ 'at-menu__tab--active': atMenuTab === 'locations' }"
                  @click="atMenuTab = 'locations'; atMenuIndex = 0"
                >
                  📍 位置
                  <span class="tab-count">{{ atLocationItems.length }}</span>
                </button>
                <span class="at-menu__header-tip">↑↓ 切换 · Enter 确认 · Ctrl+Tab 换TAB</span>
              </div>

              <!-- Agent 列表 -->
              <div v-if="atMenuTab === 'agents'">
                <div v-if="atAgentItems.length === 0" class="at-menu__empty">
                  没有匹配的 Agent
                </div>
                <div
                  v-for="(a, i) in atAgentItems"
                  :key="a.name"
                  class="at-menu__item"
                  :class="{ 'at-menu__item--active': i === atMenuIndex }"
                  @mouseenter="atMenuIndex = i; atMenuTab = 'agents'"
                  @mousedown="selectAgentFromMenu(a)"
                >
                  <span class="at-menu__icon">{{ a.icon }}</span>
                  <div class="at-menu__body">
                    <div class="at-menu__name">
                      {{ a.label }}<span class="at-menu__id">@{{ a.name }}</span>
                    </div>
                    <div class="at-menu__desc">{{ a.description }}</div>
                  </div>
                </div>
              </div>

              <!-- 摄像头列表 -->
              <div v-if="atMenuTab === 'cameras'">
                <div v-if="atCameraItems.length === 0" class="at-menu__empty">
                  没有匹配的摄像头
                </div>
                <div
                  v-for="(cam, i) in atCameraItems"
                  :key="cam.id"
                  class="at-menu__item"
                  :class="{ 'at-menu__item--active': i === atMenuIndex }"
                  @mouseenter="atMenuIndex = i; atMenuTab = 'cameras'"
                  @mousedown="selectCameraFromMenu(cam)"
                >
                  <span class="at-menu__icon">{{ cam.status === 'online' ? '🟢' : '🔴' }}</span>
                  <div class="at-menu__body">
                    <div class="at-menu__name">
                      {{ cam.name }}
                      <span v-if="cam.location" class="at-menu__location">📍 {{ cam.location }}</span>
                    </div>
                    <div v-if="cam.description" class="at-menu__desc">{{ cam.description }}</div>
                  </div>
                </div>
              </div>

              <!-- ★ 方案 B (2026-10-21): 位置列表 -->
              <div v-if="atMenuTab === 'locations'">
                <div v-if="atLocationItems.length === 0" class="at-menu__empty">
                  没有匹配的位置
                </div>
                <div
                  v-for="(loc, i) in atLocationItems"
                  :key="loc.name"
                  class="at-menu__item"
                  :class="{ 'at-menu__item--active': i === atMenuIndex }"
                  @mouseenter="atMenuIndex = i; atMenuTab = 'locations'"
                  @mousedown="selectLocationFromMenu(loc)"
                >
                  <span class="at-menu__icon">📍</span>
                  <div class="at-menu__body">
                    <div class="at-menu__name">
                      {{ loc.name }}
                      <span class="at-menu__id">{{ loc.cameraCount }} 路 · {{ loc.onlineCount }} 在线</span>
                    </div>
                  </div>
                </div>
              </div>
            </div>
          </div>

          <!-- ═══ 工具栏 (左: 选择器 / 右: 附件 + 发送) ═══ -->
          <div class="cb__bar">
            <div class="cb__bar-row">
              <div class="cb__ctx">
                <!-- 📹 摄像头 / 位置 选择器 -->
                <button
                  ref="chipCameraRef"
                  class="cb__chip"
                  :class="{ 'cb__chip--on': scopeCameras.length > 0 || scopeLocations.length > 0 }"
                  @click="toggleFlyout('camera')"
                >
                  <span class="cb__chip__e">📹</span>
                  <span class="cb__chip__l">摄像头</span>
                  <span v-if="scopeCameras.length || scopeLocations.length" class="cb__chip__badge">
                    {{ scopeCameras.length + scopeLocations.length }}
                  </span>
                </button>
                <!-- 🕐 时间范围 -->
                <button
                  ref="chipTimeRef"
                  class="cb__chip"
                  :class="{ 'cb__chip--on': !!chatStore.currentTimeRange }"
                  @click="toggleFlyout('time')"
                >
                  <span class="cb__chip__e">🕐</span>
                  <span class="cb__chip__l">时间范围</span>
                </button>
                <!-- 更多 -->
                <button
                  ref="chipMoreRef"
                  class="cb__chip cb__chip--quiet"
                  :class="{ 'cb__chip--on': openFlyout === 'more' }"
                  title="更多"
                  @click="toggleFlyout('more')"
                >
                  <span class="cb__chip__e">＋</span>
                  <span class="cb__chip__l">更多</span>
                </button>
              </div>

              <div class="cb__acts">
                <input
                  ref="fileInputRef"
                  type="file"
                  accept="image/*,video/*"
                  multiple
                  style="display: none"
                  @change="onFileSelected"
                />
                <button
                  class="cb__icon"
                  :class="{ 'cb__icon--uploading': isUploading }"
                  :title="isUploading ? '上传中...' : '附件 (图片/视频)'"
                  :disabled="isUploading || chatStore.isStreaming"
                  @click="onAttachClick"
                >
                  <span v-if="isUploading" class="composer__spinner"></span>
                  <span v-else>📎</span>
                </button>
                  <!-- ★ 方案 B: 发送键四态 (单一控件, ↑ / ■ 交叉淡入) -->
                  <!-- ★ 2026-10-26: idle 态不再 disabled —— 空输入时点一下
                       即发送 placeholder 显示的缺省提问, 避免"点了没反应像坏掉". -->
                  <button
                    class="cb__send"
                    :data-state="sendState"
                    :title="sendState === 'streaming'
                      ? '停止生成'
                      : (sendState === 'idle' ? `发送: ${DEFAULT_QUERY}` : '发送 (Enter)')"
                    @click="onSendClick"
                  >
                  <span class="cb__send__g cb__send__g--a">↑</span>
                  <span class="cb__send__g cb__send__g--s">■</span>
                </button>
              </div>
            </div>
          </div>

          <!-- ═══ 飞窗: 摄像头 / 位置 ═══ -->
          <div v-if="openFlyout === 'camera'" ref="flyScopeRef" class="cb__fly cb__fly--scope">
            <div class="cb__fly__tabs">
              <button
                class="cb__fly__tab"
                :class="{ 'cb__fly__tab--on': scopeTab === 'cameras' }"
                @click="scopeTab = 'cameras'"
              >
                📹 摄像头 <span class="cb__fly__c">{{ cameraList.length }}</span>
              </button>
              <button
                class="cb__fly__tab"
                :class="{ 'cb__fly__tab--on': scopeTab === 'locations' }"
                @click="scopeTab = 'locations'"
              >
                📍 位置 <span class="cb__fly__c">{{ locationGroups.length }}</span>
              </button>
            </div>

            <div class="cb__fly__body">
              <!-- 摄像头列表 -->
              <template v-if="scopeTab === 'cameras'">
                <div v-if="cameraList.length === 0" class="cb__fly__empty">暂无摄像头</div>
                <button
                  v-for="cam in cameraList"
                  :key="cam.id"
                  class="cb__fly__row"
                  :class="{ 'cb__fly__row--on': chatStore.currentCameraIds.includes(cam.id) }"
                  @click="toggleScopeCamera(cam)"
                >
                  <span class="cb__fly__ck">
                    {{ chatStore.currentCameraIds.includes(cam.id) ? '☑' : '☐' }}
                  </span>
                  <span class="cb__fly__dot" :class="{ 'cb__fly__dot--off': cam.status !== 'online' }"></span>
                  <span class="cb__fly__body-text">
                    <span class="cb__fly__title">{{ cam.name }}</span>
                    <span v-if="cam.location" class="cb__fly__sub">📍 {{ cam.location }}</span>
                  </span>
                </button>
              </template>

              <!-- 位置列表 (三态) -->
              <template v-else>
                <div v-if="locationGroups.length === 0" class="cb__fly__empty">暂无位置</div>
                <button
                  v-for="g in locationGroups"
                  :key="g.name"
                  class="cb__fly__row"
                  :class="{ 'cb__fly__row--on': locationState(g.name) === 'full' }"
                  @click="toggleScopeLocation(g.name)"
                >
                  <span class="cb__fly__ck" :class="{ 'cb__fly__ck--partial': locationState(g.name) === 'partial' }">
                    {{ locationState(g.name) === 'full' ? '☑' : (locationState(g.name) === 'partial' ? '◪' : '☐') }}
                  </span>
                  <span class="cb__fly__body-text">
                    <span class="cb__fly__title">{{ g.name }}</span>
                    <span class="cb__fly__sub">{{ g.cameras.length }} 路 · {{ g.onlineCount }} 在线</span>
                  </span>
                </button>
              </template>
            </div>
          </div>

          <!-- ═══ 飞窗: 时间范围 ═══ -->
          <!--
            ★ 2026-10-21 重构 (对齐 docs/prototypes/composer-plan-b.html:630 原型):
              原型 = 固定 340px 宽 + 2 列 grid + 「自定义」为 toggle 按钮.
              之前实现 = 全宽 594px + 单列 6 行 + 自定义表单常驻在滚动区内 → 被裁剪不可用.
          -->
          <div v-if="openFlyout === 'time'" ref="flyTimeRef" class="cb__fly cb__fly--time">
            <div class="cb__fly__body cb__fly__body--grid">
              <button
                class="cb__fly__row cb__fly__row--tile"
                :class="{ 'cb__fly__row--on': currentTimePreset === 'none' }"
                @click="applyTimePreset('none')"
              >
                <span class="cb__fly__ck">{{ currentTimePreset === 'none' ? '☑' : '☐' }}</span>
                <span class="cb__fly__body-text">
                  <span class="cb__fly__title">不限</span>
                  <span class="cb__fly__sub">NLP 解析</span>
                </span>
              </button>
              <button
                class="cb__fly__row cb__fly__row--tile"
                :class="{ 'cb__fly__row--on': currentTimePreset === 'hour1' }"
                @click="applyTimePreset('hour1')"
              >
                <span class="cb__fly__ck">{{ currentTimePreset === 'hour1' ? '☑' : '☐' }}</span>
                <span class="cb__fly__body-text">
                  <span class="cb__fly__title">最近 1 小时</span>
                </span>
              </button>
              <button
                class="cb__fly__row cb__fly__row--tile"
                :class="{ 'cb__fly__row--on': currentTimePreset === 'hour24' }"
                @click="applyTimePreset('hour24')"
              >
                <span class="cb__fly__ck">{{ currentTimePreset === 'hour24' ? '☑' : '☐' }}</span>
                <span class="cb__fly__body-text">
                  <span class="cb__fly__title">最近 24 小时</span>
                </span>
              </button>
              <button
                class="cb__fly__row cb__fly__row--tile"
                :class="{ 'cb__fly__row--on': currentTimePreset === 'today' }"
                @click="applyTimePreset('today')"
              >
                <span class="cb__fly__ck">{{ currentTimePreset === 'today' ? '☑' : '☐' }}</span>
                <span class="cb__fly__body-text">
                  <span class="cb__fly__title">今天</span>
                  <span class="cb__fly__sub">00:00 至今</span>
                </span>
              </button>
              <button
                class="cb__fly__row cb__fly__row--tile"
                :class="{ 'cb__fly__row--on': currentTimePreset === 'yesterday' }"
                @click="applyTimePreset('yesterday')"
              >
                <span class="cb__fly__ck">{{ currentTimePreset === 'yesterday' ? '☑' : '☐' }}</span>
                <span class="cb__fly__body-text">
                  <span class="cb__fly__title">昨天</span>
                </span>
              </button>
              <button
                class="cb__fly__row cb__fly__row--tile"
                :class="{ 'cb__fly__row--on': currentTimePreset === 'week' }"
                @click="applyTimePreset('week')"
              >
                <span class="cb__fly__ck">{{ currentTimePreset === 'week' ? '☑' : '☐' }}</span>
                <span class="cb__fly__body-text">
                  <span class="cb__fly__title">本周</span>
                  <span class="cb__fly__sub">7 天</span>
                </span>
              </button>
            </div>

            <!-- 自定义: 默认折叠, 点击切换; 位于滚动区之外, 永不被裁剪 -->
            <div class="cb__fly__foot">
              <button
                type="button"
                class="cb__fly__toggle"
                :class="{ 'cb__fly__toggle--on': showCustomTime || currentTimePreset === 'custom' }"
                :aria-expanded="showCustomTime"
                @click="showCustomTime = !showCustomTime"
              >
                <span class="cb__fly__toggle-e">✏</span>
                <span>自定义</span>
                <span class="cb__fly__toggle-caret">{{ showCustomTime ? '▴' : '▾' }}</span>
              </button>
              <button
                type="button"
                class="cb__fly__toggle cb__fly__toggle--danger"
                title="清除时间范围"
                @click="chatStore.setCurrentTimeRange(null); showCustomTime = false"
              >
                <span class="cb__fly__toggle-e">✕</span>
                <span>清除</span>
              </button>
            </div>

            <div v-if="showCustomTime" class="cb__fly__custom">
              <label class="cb__fly__field">
                <span class="cb__fly__field-l">起始</span>
                <input type="datetime-local" v-model="customStart" />
              </label>
              <label class="cb__fly__field">
                <span class="cb__fly__field-l">结束</span>
                <input type="datetime-local" v-model="customEnd" />
              </label>
              <div class="cb__fly__row-btns">
                <button class="cb__fly__btn" @click="applyCustomTimeRange">应用</button>
                <button class="cb__fly__btn cb__fly__btn--ghost" @click="customStart = ''; customEnd = ''">清空输入</button>
              </div>
            </div>
          </div>

          <!-- ═══ 飞窗: 更多 (低频入口汇总) ═══ -->
          <div v-if="openFlyout === 'more'" ref="flyMoreRef" class="cb__fly cb__fly--more">
            <div class="cb__fly__body">
              <div class="cb__fly__group">输入助手</div>
              <button class="cb__fly__row" @click="closeFlyout(); onSlash()">
                <span class="cb__fly__dot cb__fly__dot--plain">/</span>
                <span class="cb__fly__body-text">
                  <span class="cb__fly__title">快捷命令</span>
                  <span class="cb__fly__sub">在输入框中插入 "/"</span>
                </span>
              </button>
              <button class="cb__fly__row" @click="closeFlyout(); onAt()">
                <span class="cb__fly__dot cb__fly__dot--plain">@</span>
                <span class="cb__fly__body-text">
                  <span class="cb__fly__title">引用 Agent / 摄像头 / 位置</span>
                  <span class="cb__fly__sub">在输入框中插入 "@"</span>
                </span>
              </button>

              <div class="cb__fly__group">范围</div>
              <button class="cb__fly__row" @click="closeFlyout(); chatStore.setCameraIds([]); chatStore.setLocations([])">
                <span class="cb__fly__dot cb__fly__dot--plain">✕</span>
                <span class="cb__fly__body-text">
                  <span class="cb__fly__title">清空全部范围</span>
                  <span class="cb__fly__sub">恢复为全部摄像头</span>
                </span>
              </button>
            </div>
          </div>
        </div>
      </div>
    </div>

    <!-- ========================================================
         P1: 危险操作二次确认对话框
         ======================================================== -->
    <ConfirmDialog
      v-if="showConfirmDialog && pendingConfirmInfo"
      :visible="showConfirmDialog"
      :title="`确认执行: ${pendingConfirmInfo.actionName}`"
      :message="`你即将执行危险操作: ${pendingConfirmInfo.actionName}`"
      :details="`Agent: ${pendingConfirmInfo.agentName}\n参数: ${JSON.stringify(pendingConfirmInfo.args, null, 2)}`"
      :critical="true"
      confirm-text="确认执行"
      cancel-text="取消"
      @confirm="onConfirmDangerous"
      @cancel="onCancelConfirm"
    />
  </div>
</template>

<style scoped>
/* ============================================================
   Chat View
   ============================================================ */
.chat-view {
  display: flex;
  flex-direction: column;
  flex: 1;
  background: var(--bg-primary);
  min-height: 0;
}

/* ============ Scroll Area ============ */
.chat-view__scroll {
  flex: 1;
  overflow-y: auto;
  background: var(--bg-primary);
  /* ★ FIX (2026-10-21, bug #flex-overflow-breaks-layout):
     flex 子项默认 min-height:auto, 内容超高时会撑破容器而不是滚动,
     导致消息区被推出可视范围 (Agent Trail / log 看不见).
     必须显式 min-height:0 允许收缩, 溢出交给 overflow-y 处理.
     空状态由 .chat-empty 自身的 min-height:60vh 保证可见. */
  min-height: 0;
}

/* ============ Messages ============ */
.chat-view__messages {
  width: 100%;
  /* ★ 2026-11-02: 底部留白加大 (8px → 24px).
   *
   *   原因: 最后一条消息里的**审批按钮**位于卡片底部,
   *   而消息流是独立滚动容器 (.chat-view__scroll).
   *   底部留白不足时, 卡片底部会紧贴容器下沿 ⇒ 按钮难以点中
   *   (实测被输入框的摄像头 chip 行拦截点击).
   *   ⇒ 留白 + 卡片内 scrollIntoView 双保险. */
  padding: 16px 32px 24px;
}

.chat-view__loading {
  display: flex;
  gap: 12px;
  margin: 16px 0;
}

.chat-view__avatar {
  width: 32px;
  height: 32px;
  background: var(--primary-500);
  color: white;
  border-radius: var(--radius-md);
  display: flex;
  align-items: center;
  justify-content: center;
  font-size: 0.75rem;
  font-weight: 600;
  flex-shrink: 0;
}

.chat-view__loading-bubble {
  display: flex;
  align-items: center;
  gap: 4px;
  padding: 12px 16px;
  background: var(--bg-bubble-assistant);
  border-radius: var(--radius-lg);
  border-bottom-left-radius: 4px;
}

.chat-view__loading-dot {
  width: 6px;
  height: 6px;
  background: var(--text-tertiary);
  border-radius: 50%;
}

.chat-view__error {
  display: flex;
  align-items: center;
  gap: 10px;
  padding: 12px 16px;
  background: var(--error-bg);
  border: 1px solid var(--error);
  border-radius: var(--radius-md);
  color: var(--error);
  font-size: 0.85rem;
  margin: 16px 0;
}

.chat-view__error-icon {
  width: 20px;
  height: 20px;
  background: var(--error);
  color: white;
  border-radius: 50%;
  display: flex;
  align-items: center;
  justify-content: center;
  font-size: 0.75rem;
  font-weight: 700;
  flex-shrink: 0;
}

/* ============ Error Banner (永远可见) ============ */
.chat-view__error-banner {
  display: flex;
  align-items: center;
  gap: 10px;
  padding: 10px 16px;
  background: var(--error-bg, #fee2e2);
  border-top: 1px solid var(--error, #ef4444);
  color: var(--error, #ef4444);
  font-size: 0.85rem;
  flex-shrink: 0;
}
.chat-view__error-text {
  flex: 1;
  word-break: break-all;
}
.chat-view__error-dismiss {
  background: transparent;
  border: none;
  color: var(--error, #ef4444);
  font-size: 1.2rem;
  cursor: pointer;
  padding: 0 6px;
  line-height: 1;
}
.chat-view__error-dismiss:hover {
  opacity: 0.6;
}

/* ============ Composer (方案 B: chip 化重构) ============ */
.chat-view__composer {
  padding: 12px 24px 16px;
  background: var(--bg-primary);
  border-top: 1px solid var(--border-default);
}

/* ── 包裹层: 控制 max-width + 容器查询 ── */
.cb {
  container: cb-composer / inline-size;
  width: 100%;
  max-width: 960px;
  margin: 0 auto;
  transition: max-width 600ms cubic-bezier(.16, 1, .3, 1);
}
.cb--empty { max-width: 768px; }

/* ── 内容层 ── */
.cb__surface {
  position: relative;
  background: var(--bg-card);
  border: 1px solid rgba(226, 232, 240, 0.85);
  border-radius: 26px;
  box-shadow: 0 1px 2px rgba(0,0,0,.025), 0 10px 28px -10px rgba(0,0,0,.08);
  transition: border-color 200ms, box-shadow 200ms;
}
.cb__surface:focus-within {
  border-color: var(--primary-200);
  box-shadow: 0 1px 2px rgba(0,0,0,.025), 0 0 0 4px rgba(59,130,246,.07);
}

/* ── ★ 2026-10-26: 快捷提问 chips (空状态专用) ──
   挂在 .chat-empty 内, 仅在 !hasMessages 时渲染.
   用户首次进入不知道该问什么时, 给两个"点一下即可发送"的可见起点.
   已有对话后自动消失, 因此不会占据输入区, 也不会与用户已选的时间范围 chip
   产生"文案说 A、实际查 B"的静默冲突. */
.chat-empty__quick {
  display: flex;
  flex-wrap: wrap;
  justify-content: center;
  gap: 8px;
}
.chat-empty__quick-item {
  display: inline-flex;
  align-items: center;
  gap: 5px;
  height: 30px;
  padding: 0 12px;
  border: 1px solid rgba(226, 232, 240, 0.9);
  border-radius: 999px;
  background: transparent;
  color: var(--text-secondary, #475569);
  font-size: 12.5px;
  font-weight: 500;
  line-height: 1;
  cursor: pointer;
  transition: background 150ms, border-color 150ms, color 150ms;
}
.chat-empty__quick-item:hover {
  background: var(--primary-50, #eff6ff);
  border-color: var(--primary-200, #bfdbfe);
  color: var(--primary-700, #1d4ed8);
}
.chat-empty__quick-item:active {
  transform: translateY(0.5px);
}
.chat-empty__quick-icon {
  font-size: 12px;
  line-height: 1;
}

/* ── 范围 chips 行 ── */
.cb__res-row {
  display: flex;
  flex-wrap: wrap;
  gap: 5px;
  padding: 8px 14px 0;
}
.cb__res {
  display: inline-flex;
  align-items: center;
  gap: 4px;
  height: 26px;
  padding: 0 3px 0 8px;
  border-radius: 8px;
  font-size: 12.3px;
  font-weight: 500;
  line-height: 1;
  white-space: nowrap;
  max-width: 100%;
  transition: opacity 150ms;
}
.cb__res--cam {
  background: rgba(168, 85, 247, 0.09);
  border: 1px solid rgba(168, 85, 247, 0.28);
  color: #6b21a8;
}
.cb__res--loc {
  background: rgba(245, 158, 11, 0.10);
  border: 1px solid rgba(245, 158, 11, 0.30);
  color: #92400e;
}
.cb__res--time {
  background: rgba(6, 182, 212, 0.10);
  border: 1px solid rgba(6, 182, 212, 0.30);
  color: #155e75;
}
.cb__res b { font-weight: 650; color: inherit; }
.cb__res__sub { font-weight: 400; opacity: 0.75; font-size: 11.5px; }
.cb__res__x {
  display: inline-grid;
  place-items: center;
  width: 17px; height: 17px;
  border: 0; border-radius: 5px;
  background: rgba(0,0,0,.08);
  color: inherit;
  cursor: pointer; font-size: 12px; line-height: 1;
  transition: background 150ms;
}
.cb__res__x:hover { background: rgba(0,0,0,.15); }

/* ── 附件区 ── */
.cb__attachments {
  display: flex; flex-wrap: wrap; gap: 6px;
  padding: 0 14px 6px;
}

/* ── 输入层 ── */
.cb__input { padding: 4px 14px 4px; }
.cb__ta {
  display: block; width: 100%;
  resize: none; overflow: hidden;
  background: transparent; border: 0; outline: 0;
  font: inherit; font-size: 14.5px; line-height: 1.6;
  color: var(--text-primary);
  min-height: 28px; max-height: 200px;
  padding: 0;
  font-family: inherit;
  transition: height 150ms ease-out;
}
.cb__ta::placeholder { color: var(--text-muted); }

/* ── 工具栏 ── */
.cb__bar { padding: 4px 10px 10px; }
.cb__bar-row {
  display: flex; flex-wrap: wrap; align-items: center;
  justify-content: flex-end; gap: 4px;
}
.cb__ctx { display: flex; flex: 1 1 auto; min-width: 0; flex-wrap: wrap; align-items: center; gap: 2px; }
.cb__acts { display: flex; flex: 0 0 auto; min-width: 0; align-items: center; justify-content: flex-end; gap: 5px; }

/* ── Rail chip ── */
.cb__chip {
  display: inline-flex; align-items: center; height: 30px;
  max-width: 100%; padding: 0 8px;
  border: 0; border-radius: 8px;
  background: transparent; color: var(--text-primary);
  font-size: 13.5px; font-weight: 500; font-family: inherit;
  cursor: pointer;
  transition: background-color 150ms, color 150ms, transform 150ms;
}
.cb__chip:hover { background: var(--bg-tertiary); }
.cb__chip:active { transform: scale(.97); }
.cb__chip--on { background: rgba(59,130,246,.10); color: var(--primary-700); }
.cb__chip--quiet { color: var(--text-tertiary); font-weight: 500; }
.cb__chip__e { font-size: 14px; line-height: 1; display: inline-grid; place-items: center; }
.cb__chip__l { display: none; margin-left: 5px; min-width: 0; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; max-width: 140px; }
.cb__chip__badge {
  display: inline-flex; align-items: center; justify-content: center;
  min-width: 18px; height: 18px; padding: 0 4px;
  background: var(--primary-500); color: #fff;
  border-radius: 999px; font-size: 10.5px; font-weight: 700;
}
@container cb-composer (min-width: 600px) { .cb__chip__l { display: inline-block; } }

/* ── 图标按钮 ── */
.cb__icon {
  display: inline-grid; place-items: center;
  width: 30px; height: 30px;
  border: 0; border-radius: 9px;
  background: transparent; color: var(--text-tertiary);
  cursor: pointer; font-size: 14.5px;
  transition: background 150ms, color 150ms;
}
.cb__icon:hover { background: var(--bg-tertiary); color: var(--text-primary); }
.cb__icon--uploading { background: var(--bg-tertiary); }

/* ── 发送键: 四态 (单一控件) ── */
.cb__send {
  position: relative;
  display: inline-grid; place-items: center;
  width: 30px; height: 30px; flex-shrink: 0;
  border: 0; border-radius: 9999px;
  cursor: pointer;
  transition: background-color 200ms, box-shadow 200ms, transform 200ms;
}
  .cb__send:active:not(:disabled) { transform: scale(.95); }
  /* ★ 2026-10-26: idle 态可点击 (发送缺省提问), 但仍要视觉上"轻",
     让用户知道当前没有自定义内容; hover 时轻微上浮表示"可点". */
  .cb__send[data-state="idle"] { color: var(--text-muted); box-shadow: inset 0 0 0 1px var(--border-default); }
  .cb__send[data-state="idle"]:hover { color: var(--text-secondary, #475569); box-shadow: inset 0 0 0 1px var(--border-strong, #cbd5e1); }
.cb__send[data-state="ready"] { background: var(--primary-500); color: #fff; box-shadow: 0 0 0 3px rgba(59,130,246,.18); }
.cb__send[data-state="ready"]:hover { transform: translateY(-1px); box-shadow: 0 0 0 5px rgba(59,130,246,.18); }
.cb__send[data-state="streaming"] { background: var(--primary-500); color: #fff; cursor: pointer; }
/* ★ P0 (2026-11-10, bug #stop-button-ineffective):
   streaming 态是**可点击的停止按钮**, 不是"进行中不可交互"的状态.
   原样式 cursor: progress 暗示"点不动", 与实际可点击的行为矛盾 ⇒
   用户以为按钮坏了, 于是不去点 ⇒ 停止功能形同虚设.
   改为 pointer, 并在 hover 时给轻微反馈 (见下方 hover 规则). */
.cb__send__g { grid-area: 1/1; display: grid; place-items: center; transition: opacity 200ms, transform 200ms; }
.cb__send__g--a { opacity: 1; transform: scale(1); }
.cb__send__g--s { opacity: 0; transform: scale(.5); }
.cb__send[data-state="streaming"] .cb__send__g--a { opacity: 0; transform: scale(.5); }
.cb__send[data-state="streaming"] .cb__send__g--s { opacity: 1; transform: scale(1); }
.cb__send__ring {
  position: absolute; inset: -3px; border-radius: 9999px;
  border: 2px solid rgba(59,130,246,.15); border-top-color: var(--primary-500);
  animation: cbspin .7s linear infinite; pointer-events: none;
}
@keyframes cbspin { to { transform: rotate(360deg); } }

/* ── 飞窗 ── */
.cb__fly {
  position: absolute; z-index: 50;
  /* ★ 2026-10-21 (bug #flyout-detached-from-trigger):
     取消硬编码 left/right, 改为 JS 注入的 --fly-left
     (基于各自触发 chip 的中心 X 测量, 边界夹到 surface 内) */
  left: var(--fly-left, 0px);
  right: auto;
  background: var(--bg-card);
  border: 1px solid var(--border-default);
  border-radius: 14px;
  box-shadow: var(--shadow-xl);
  animation: flyin 180ms cubic-bezier(0,0,.2,1);
  min-width: 0;
  bottom: calc(100% + 10px);    /* ★ 留 10px 给下方小箭头 */
  /* ★ 2026-10-21: 宽度由 JS 计算 (--fly-width), --fly-natural 为自然宽度参考 */
  width: var(--fly-width, var(--fly-natural, 280px));
}
/* ★ 2026-10-21: 三种 flyout 共享 .cb__fly 的 left/width 锚定
   --fly-natural = 自然宽度; JS 据此判断是否放得下, 放不下则退化为整宽面板. */
.cb__fly--scope { --fly-natural: 420px; }
.cb__fly--time  { --fly-natural: 360px; }
.cb__fly--more  { --fly-natural: 280px; }

/* ★ 2026-10-21: 小箭头指向触发 chip
   使用 CSS clip-path 绘制三角形, X 位置由 --fly-caret 控制 */
.cb__fly::after {
  content: ''; position: absolute;
  left: var(--fly-caret, 50%);
  bottom: -7px; transform: translateX(-50%);
  width: 14px; height: 7px;
  background: var(--bg-card);
  clip-path: polygon(0 0, 100% 0, 50% 100%);
  pointer-events: none;
}
.cb__fly::before {
  /* 第二层阴影三角形, 套在第一层下方 1px 形成边框效果 */
  content: ''; position: absolute;
  left: var(--fly-caret, 50%);
  bottom: -8px; transform: translateX(-50%);
  width: 16px; height: 8px;
  background: var(--border-default);
  clip-path: polygon(0 0, 100% 0, 50% 100%);
  pointer-events: none;
  z-index: -1;
}

@keyframes flyin {
  from { opacity: 0; transform: translateY(4px) scale(.98); }
  to   { opacity: 1; transform: translateY(0) scale(1); }
}

.cb__fly__tabs { display: flex; gap: 2px; padding: 6px 8px 4px; border-bottom: 1px solid var(--border-subtle); }
.cb__fly__tab {
  flex: 1; padding: 6px 4px;
  background: transparent; border: 0; border-radius: 6px;
  font: inherit; font-family: inherit;
  font-size: 12px; font-weight: 500; color: var(--text-secondary);
  cursor: pointer; transition: background 150ms, color 150ms;
  display: flex; align-items: center; justify-content: center; gap: 4px;
}
.cb__fly__tab:hover { background: var(--bg-tertiary); }
.cb__fly__tab--on { background: rgba(59,130,246,.10); color: var(--primary-700); font-weight: 600; }
.cb__fly__c { font-size: 10.5px; background: rgba(0,0,0,.06); padding: 0 5px; border-radius: 8px; color: var(--text-tertiary); font-weight: 500; }
.cb__fly__tab--on .cb__fly__c { background: rgba(59,130,246,.15); color: var(--primary-700); }

.cb__fly__body { padding: 4px; max-height: 280px; overflow-y: auto; }

/* ★ 2026-10-21: 时间预设走 2 列 grid (对齐原型 .fly__grid) */
.cb__fly__body--grid {
  display: grid;
  grid-template-columns: repeat(2, minmax(0, 1fr));
  gap: 2px;
  max-height: none;      /* 6 个预设 2 列 = 3 行, 不需要滚动 */
  overflow: visible;
}
.cb__fly__row--tile { align-items: flex-start; padding: 7px 8px; gap: 6px; }
.cb__fly__row--tile .cb__fly__ck { margin-top: 1px; }

/* ★ 2026-10-21: 底部操作条 (自定义 toggle / 清除) —— 位于滚动区之外 */
.cb__fly__foot {
  display: flex;
  align-items: center;
  gap: 4px;
  padding: 5px 6px;
  border-top: 1px solid var(--border-subtle);
  background: var(--bg-secondary);
  border-radius: 0 0 13px 13px;
}
.cb__fly__toggle {
  flex: 1;
  display: flex;
  align-items: center;
  gap: 6px;
  padding: 6px 8px;
  border: 0;
  border-radius: 8px;
  background: transparent;
  color: var(--text-secondary);
  font: inherit; font-family: inherit;
  font-size: 12.5px; font-weight: 500;
  cursor: pointer;
  transition: background 120ms, color 120ms;
}
.cb__fly__toggle:hover { background: var(--bg-tertiary); color: var(--text-primary); }
.cb__fly__toggle--on { background: rgba(59,130,246,.10); color: var(--primary-700); font-weight: 600; }
.cb__fly__toggle-e { font-size: 12px; flex-shrink: 0; }
.cb__fly__toggle-caret { margin-left: auto; font-size: 10px; opacity: .6; }
.cb__fly__toggle--danger { flex: 0 0 auto; }
.cb__fly__toggle--danger:hover { color: #ef4444; }

.cb__fly__empty { padding: 16px 12px; text-align: center; color: var(--text-muted); font-size: 12px; }
.cb__fly__group { padding: 4px 8px 2px; font-size: 10.5px; font-weight: 650; color: var(--text-tertiary); text-transform: uppercase; letter-spacing: .04em; }

.cb__fly__row {
  display: flex; align-items: center; gap: 8px; padding: 7px 10px;
  background: transparent; border: 0; border-radius: 8px;
  cursor: pointer; font: inherit; font-family: inherit;
  text-align: left; width: 100%;
  color: var(--text-primary); font-size: 13px;
  transition: background 120ms;
}
.cb__fly__row:hover { background: var(--bg-tertiary); }
.cb__fly__row--on { background: rgba(59,130,246,.08); color: var(--primary-700); }
.cb__fly__row--on:hover { background: rgba(59,130,246,.13); }
.cb__fly__ck { width: 16px; height: 16px; display: grid; place-items: center; border: 1.5px solid var(--border-default); border-radius: 4px; background: #fff; font-size: 11px; color: transparent; flex-shrink: 0; }
.cb__fly__row--on .cb__fly__ck { background: var(--primary-500); border-color: var(--primary-500); color: #fff; }
.cb__fly__ck--partial { color: #b45309; background: #fff; border-color: #b45309; }
.cb__fly__dot { width: 8px; height: 8px; border-radius: 50%; background: var(--success); flex-shrink: 0; }
.cb__fly__dot--off { background: var(--text-muted); }
.cb__fly__dot--plain { font-size: 13px; font-weight: 700; color: var(--text-secondary); background: transparent; }
.cb__fly__body-text { flex: 1; min-width: 0; }
.cb__fly__title { font-weight: 600; font-size: 12.8px; display: block; }
.cb__fly__sub { font-size: 11px; color: var(--text-tertiary); display: block; margin-top: 1px; }

/* ★ 2026-10-21: 自定义时间表单 —— 移到滚动区之外, 完整可见, 不再被裁剪 */
.cb__fly__custom {
  padding: 10px 12px 12px;
  display: flex; flex-direction: column; gap: 7px;
  border-top: 1px solid var(--border-subtle);
  background: var(--bg-primary);
  border-radius: 0 0 13px 13px;
}
.cb__fly__field {
  display: flex; align-items: center; gap: 8px;
  font-size: 12.5px; color: var(--text-secondary);
}
.cb__fly__field-l { flex: 0 0 28px; text-align: right; color: var(--text-tertiary); }
.cb__fly__custom input {
  flex: 1; min-width: 0; padding: 5px 8px;
  font: inherit; font-family: inherit;
  border: 1px solid var(--border-default); border-radius: 6px;
  background: var(--bg-card); color: var(--text-primary);
  font-size: 12.5px;
}
.cb__fly__custom input:focus { outline: 2px solid var(--primary-200); border-color: var(--primary-500); }
.cb__fly__row-btns { display: flex; justify-content: flex-end; gap: 6px; }
.cb__fly__btn { padding: 5px 14px; border: 0; border-radius: 6px; font: inherit; font-family: inherit; font-size: 12.5px; cursor: pointer; background: var(--primary-600); color: #fff; }
.cb__fly__btn--ghost { background: var(--bg-secondary); color: var(--text-secondary); border: 1px solid var(--border-default); }
.cb__fly__btn:hover { opacity: 0.9; }

/* spinner 复用 */
.composer__spinner {
  width: 14px; height: 14px;
  border: 2px solid rgba(99, 102, 241, 0.3);
  border-top-color: var(--primary-500);
  border-radius: 50%;
  animation: spin .8s linear infinite;
}
@keyframes spin { to { transform: rotate(360deg); } }

/* ============================================================
   ★ FIX (2026-10-21, bug #chat-empty-css-accidentally-deleted):
   v18 极简空状态 — 方案 B 重构 composer 时误删了本块, 导致:
     1. .chat-empty__logo 失去 width/height → SVG 退回 300×150 默认尺寸
        并被 flex 拉伸成巨型绿色图形, 顶满整个消息区
     2. 标题/副标题/提示条失去排版 (字号/居中/背景圆角)
     3. .chat-empty 失去 min-height:60vh, 配合 .chat-view__scroll 缺 min-height:0
        → flex 撑破容器, 消息区与 Agent Trail (log) 被推出可视范围
   以下为原样恢复, 勿删.
   ============================================================ */
.chat-empty {
  flex: 1;
  display: flex;
  flex-direction: column;
  align-items: center;
  justify-content: center;
  padding: 48px 32px;
  gap: 24px;
  min-height: 60vh;
}

.chat-empty__brand {
  display: flex;
  flex-direction: column;
  align-items: center;
  gap: 12px;
}

.chat-empty__logo {
  width: 56px;
  height: 56px;
  flex-shrink: 0;   /* ★ 防止 flex 容器中 SVG 被拉伸变形 */
}

.chat-empty__title {
  font-size: 22px;
  font-weight: 700;
  margin: 0;
  color: var(--text-primary);
}

.chat-empty__subtitle {
  font-size: 13px;
  color: var(--text-muted);
  margin: 0;
}

.chat-empty__tip {
  display: flex;
  align-items: center;
  gap: 6px;
  padding: 10px 16px;
  background: var(--bg-tertiary);
  border-radius: 8px;
  font-size: 12px;
  color: var(--text-muted);
}

/* ★ 2026-10-21: 原本无样式 (孤儿 class), 补上以保证 emoji 不错位 */
.chat-empty__tip-icon {
  font-size: 13px;
  line-height: 1;
  flex-shrink: 0;
}

/* @ menu 保持兼容 */
.at-menu {
  position: absolute; bottom: calc(100% + 6px); left: 0; right: 0;
  max-height: 360px; overflow-y: auto;
  background: var(--bg-card, #1a2438);
  border: 1px solid var(--border-default, #2d3a52);
  border-radius: 12px; box-shadow: 0 -8px 24px rgba(0,0,0,.25); z-index: 100; padding: 4px 0;
}
.at-menu__tabs { display: flex; align-items: center; padding: 4px 8px; gap: 4px; border-bottom: 1px solid var(--border-subtle, rgba(255,255,255,.06)); position: sticky; top: 0; background: var(--bg-card, #1a2438); z-index: 1; }
.at-menu__tab { display: inline-flex; align-items: center; gap: 4px; padding: 4px 10px; background: transparent; border: 1px solid transparent; border-radius: 6px; font-size: 12px; color: var(--text-muted, #64748b); cursor: pointer; transition: all .15s; }
.at-menu__tab:hover { background: var(--bg-tertiary, #0f172a); color: var(--text-primary); }
.at-menu__tab--active { background: rgba(79,127,255,.15); border-color: rgba(79,127,255,.4); color: var(--primary, #4f7fff); font-weight: 500; }
.tab-count { font-size: 10px; background: rgba(255,255,255,.1); padding: 0 4px; border-radius: 8px; margin-left: 2px; }
.at-menu__header-tip { margin-left: auto; font-size: 10px; color: var(--text-muted, #64748b); }
.at-menu__empty { padding: 16px 12px; text-align: center; color: var(--text-muted, #64748b); font-size: 12px; }
.at-menu__item { display: flex; align-items: flex-start; gap: 10px; padding: 8px 12px; cursor: pointer; transition: background .1s; }
.at-menu__item--active { background: rgba(79,127,255,.12); }
.at-menu__icon { font-size: 18px; width: 24px; text-align: center; flex-shrink: 0; }
.at-menu__body { flex: 1; min-width: 0; }
.at-menu__name { font-size: 13px; font-weight: 600; color: var(--text-primary); display: flex; align-items: baseline; gap: 6px; flex-wrap: wrap; }
.at-menu__id { font-size: 11px; color: var(--text-muted); font-weight: 400; font-family: ui-monospace, monospace; }
.at-menu__location { font-size: 10px; color: #06b6d4; font-weight: 400; }
.at-menu__desc { font-size: 11px; color: var(--text-muted, #64748b); margin-top: 2px; line-height: 1.3; }

/* .composer__main 需要 relative 定位 */
.composer__main { position: relative; }
</style>
