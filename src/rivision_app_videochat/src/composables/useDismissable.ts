/**
 * useDismissable —— 通用"可消解浮层"控制器
 *
 * 解决什么问题:
 *   浮层 (flyout / dropdown / popover) 打开后, 用户按下 ESC 或点击浮层外部时,
 *   浮层应自动消失. 这是桌面软件的通用惯例:
 *     - Radix UI      : ESC 关闭 + outside pointerdown 关闭
 *     - Element Plus  : ESC 关闭 + click outside 关闭
 *     - Ant Design    : ESC 关闭 + click outside 关闭
 *     - VSCode / Figma / Chrome: 同上
 *   若只有"再次点击触发按钮"一种关闭方式, 存在三个客观问题:
 *     1. 无障碍缺陷: 键盘用户没有退出路径 (WCAG 2.1 SC 2.1.2 "No Keyboard Trap")
 *     2. 浮层遮住目标时, 无法直接点击被遮内容 (须先关浮层, 多一次操作)
 *     3. 与项目内其它浮层行为不一致 (@菜单支持 ESC, Modal.vue 默认 closeOnEscape: true)
 *
 * 设计要点:
 *   1. 受控式 (controlled): 调用方持有 open 状态, 本 composable 只负责
 *      "何时该关闭" —— 不侵入业务状态, 可与任意状态管理方式共存
 *   2. ESC: document 级 keydown, 仅在浮层打开时挂载 (无常驻开销)
 *   3. 点击外部: 用 pointerdown 而非 click ——
 *      click 会在拖拽选中文本时误触发; pointerdown 响应更早, 手感更跟手
 *   4. 触发按钮本身不算"外部" (否则点按钮会"先关后开"抖动)
 *   5. onBeforeClose 可拦截关闭 (如: 顶层弹窗存在时, 底层浮层不应抢 ESC)
 *   6. onUnmounted 自动解绑, 防内存泄漏
 *
 * @example
 *   useDismissable({
 *     isOpen: () => openFlyout.value !== 'none',
 *     close: () => closeFlyout(),
 *     contentRefs: [flyoutScopeRef, flyoutTimeRef, flyoutMoreRef],
 *     triggerRefs: [chipCameraRef, chipTimeRef, chipMoreRef],
 *     onBeforeClose: () => !showConfirmDialog.value,
 *   })
 */
import { onUnmounted, watchEffect, type Ref } from 'vue'

export interface DismissableOptions {
  /** 浮层当前是否打开 (由调用方持有) */
  isOpen: () => boolean
  /** 请求关闭 (由调用方实现真正的状态变更) */
  close: (reason: DismissReason) => void
  /** 浮层内容元素 (点击它们不算"点击外部") */
  contentRefs?: Array<Ref<HTMLElement | null>>
  /** 触发元素 (点击它们不算"点击外部") */
  triggerRefs?: Array<Ref<HTMLElement | null>>
  /** 关闭前的拦截钩子, 返回 false 可阻止本次关闭 */
  onBeforeClose?: (reason: DismissReason) => boolean | void
}

/** 关闭原因 —— 两者需要不同的后续处理 (ESC 需归还焦点, 外部点击不能抢焦点) */
export type DismissReason = 'escape' | 'outside'

export function useDismissable(options: DismissableOptions) {
  const { isOpen, close, contentRefs = [], triggerRefs = [], onBeforeClose } = options

  /** 命中任一白名单元素 → 不算"外部" */
  function containsTarget(refs: Array<Ref<HTMLElement | null>>, target: EventTarget | null): boolean {
    if (!(target instanceof Node)) return false
    return refs.some((r) => {
      const el = r.value
      return !!el && el.contains(target)
    })
  }

  function isOutside(target: EventTarget | null): boolean {
    if (containsTarget(contentRefs, target)) return false
    if (containsTarget(triggerRefs, target)) return false
    return true
  }

  // ── ESC ──
  function handleKeydown(e: KeyboardEvent) {
    if (e.key !== 'Escape') return
    // 更内层已消费 (如 @菜单) → 不重复处理
    if (e.defaultPrevented) return
    e.preventDefault()
    e.stopPropagation()
    doClose('escape')
  }

  // ── 点击外部 (pointerdown, 比 click 更跟手且不误伤拖拽选中文本) ──
  function handlePointerDown(e: PointerEvent) {
    if (!isOutside(e.target)) return
    doClose('outside')
  }

  function doClose(reason: DismissReason) {
    if (!isOpen()) return
    if (onBeforeClose?.(reason) === false) return
    close(reason)
  }

  let bound = false

  function bind() {
    if (bound) return
    document.addEventListener('keydown', handleKeydown)
    document.addEventListener('pointerdown', handlePointerDown, true)
    bound = true
  }

  function unbind() {
    if (!bound) return
    document.removeEventListener('keydown', handleKeydown)
    document.removeEventListener('pointerdown', handlePointerDown, true)
    bound = false
  }

  /**
   * ★ 关键: 用 watchEffect 而非"setup 时同步一次".
   *   isOpen() 内部读取了响应式状态 (如 openFlyout.value), watchEffect 会
   *   自动把它登记为依赖 → openFlyout 每次变化都自动重新挂载/卸载监听.
   *
   *   之前的 bug: 只在 setup 阶段调用一次 sync(), 那时浮层必然是关闭的,
   *   于是永远走 unbind() 分支 → 监听器从未绑定, ESC / 点击外部全部失效.
   */
  watchEffect(() => {
    if (isOpen()) bind()
    else unbind()
  })

  onUnmounted(unbind)

  return { bind, unbind }
}
