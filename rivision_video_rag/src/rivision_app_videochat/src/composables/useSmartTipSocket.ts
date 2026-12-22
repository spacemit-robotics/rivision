// =============================================================================
// P3-B (2026-10-16) 智能提示通用 WS 客户端 hook
// 客观依据: smart_tip 是通用信息推送通道, 告警只是 type="alert" 的输入之一.
//   未来还会有 type="system" (worker offline) / type="business" (库存告急).
//   本 hook 只负责 WS 连接/重连/订阅, 不做 UI 渲染 (UI 由 SmartTipInbox / TopToast 负责).
//
//   关系:
//     - useSmartTipSocket  ← 基础设施 (连接管理)
//     - stores/tips.ts     ← 状态管理 (in-memory tip 列表)
//     - SmartTipInbox.vue  ← 侧栏收件箱 UI
//     - TopToast.vue       ← 顶部 toast UI
// =============================================================================

import { getToken } from '@/utils/sharedAuth'
import { ref, onMounted, onBeforeUnmount, watch } from 'vue'
import type { SmartTip } from '@/types/smartTip'

interface UseSmartTipSocketOptions {
  /** 收到新 tip 时的回调 (用于 toast 立即弹出) */
  onNewTip?: (tip: SmartTip) => void
  /** WS 连接状态变化回调 */
  onConnectionChange?: (connected: boolean) => void
  /**
   * ★ 2026-11-05: 摄像头列表变更回调 (EventTypeCameraList = "camera_list").
   *   Hub 在摄像头 Create/Update/Delete 后广播该事件.
   *   摄像头是**集群共享资源** —— 任意机器/任意用户新增的摄像头,
   *   本端都应立即可见, 不必等用户手动刷新.
   */
  onCameraListChanged?: (action: string, cameraId: string) => void
  /**
   * ★ 2026-11-05: 摄像头**状态**变化回调 (EventTypeCamera = "camera_status").
   *   只影响单个摄像头的 online/offline, 不需要重拉全表.
   */
  onCameraStatusChanged?: (cameraId: string, status: string) => void
}

const connected = ref(false)
const tips = ref<SmartTip[]>([]) // 仅缓存最近 50 条, 持久化靠后端 PULL

let ws: WebSocket | null = null
let reconnectTimer: number | null = null
let reconnectDelay = 1000 // 指数退避, 最大 30s
const MAX_RECONNECT_DELAY = 30_000
const MAX_INMEM_TIPS = 50
// ★ P0 FIX (2026-10-21): 主动 disconnect 后禁止重连, 防止组件卸载后幽灵重连
let shouldReconnect = true

function connect(options: UseSmartTipSocketOptions) {
  if (ws && (ws.readyState === WebSocket.OPEN || ws.readyState === WebSocket.CONNECTING)) {
    return
  }
  try {
    const proto = window.location.protocol === 'https:' ? 'wss:' : 'ws:'
    const host = window.location.host
    // ★ P0 FIX (2026-10-21, bug #smart-tip-ws-404):
    //   历史代码连 `${proto}//${host}/ws` —— 这个路径后端**根本不存在**:
    //     后端实际注册 (server.go:496) 的是 v1.Group("/ws") 下的
    //       GET /ws/events   (前端用这个)
    //       GET /ws/worker   (worker 用这个)
    //       GET /ws/stats
    //       POST /ws/broadcast
    //   实测: curl /ws       -> 404 (路由不存在)
    //         curl /ws/events -> 400 (路由命中, 仅缺 WS 握手头)
    //   现象是控制台反复 "WebSocket handshake: 301" —— 301 只是 nginx 对
    //   无尾斜杠路径 location /ws/ 的常规跳转, **不是** nginx 的问题;
    //   真正的问题是前端 URL 写错了一个路径段.
    // ★ 鉴权: /ws/events 现在要求登录. 浏览器 WebSocket 无法设置请求头,
    //   所以 Hub 只在这一条路由上接受 ?token= (见后端 RequireAuthWS).
    const token = getToken()
    const wsURL = `${proto}//${host}/ws/events${token ? `?token=${encodeURIComponent(token)}` : ''}`
    ws = new WebSocket(wsURL)

    ws.onopen = () => {
      connected.value = true
      reconnectDelay = 1000
      options.onConnectionChange?.(true)
      console.debug('[smart-tip-socket] WS connected')
    }

    ws.onmessage = (ev) => {
      try {
        const msg = JSON.parse(ev.data)
        // 兼容 wsHub 两种格式: { type, data } 或直接 payload
        const evtType = msg.type || ''
        const evtData = msg.data || msg
        if (evtType === 'smart_tip' || evtData.type === 'smart_tip') {
          const tip = evtData as SmartTip
          // 内存缓存 (FIFO, 最大 50)
          tips.value = [tip, ...tips.value].slice(0, MAX_INMEM_TIPS)
          options.onNewTip?.(tip)
        }
        // ★ 2026-11-05 根因修复 (bug #camera-list-stale-in-sidebar):
        //   摄像头列表变更 → 通知调用方重拉.
        //   这是"跨标签页/跨机器"能收敛的关键: Hub 的 DB 是唯一真相源,
        //   列表变了必须由服务端主动通知, 不能指望前端轮询.
        else if (evtType === 'camera_list' || evtData.type === 'camera_list') {
          const action = evtData.action || 'changed'
          const cameraId = evtData.camera_id || ''
          console.debug('[smart-tip-socket] camera_list changed', action, cameraId)
          options.onCameraListChanged?.(action, cameraId)
        }
        // 摄像头状态变化 (online/offline) → 只更新单条, 不重拉全表
        else if (evtType === 'camera_status' || evtData.type === 'camera_status') {
          const cameraId = evtData.camera_id || evtData.id || evtData.event?.camera_id || ''
          const status = evtData.status || evtData.event?.metadata?.status || ''
          if (cameraId && status) {
            options.onCameraStatusChanged?.(cameraId, status)
          }
        }
      } catch (e) {
        console.warn('[smart-tip-socket] failed to parse message', e)
      }
    }

    ws.onerror = () => {
      // 不处理, onclose 会负责重连
    }

    ws.onclose = () => {
      connected.value = false
      options.onConnectionChange?.(false)
      // ★ P0 FIX (2026-10-21, bug #ghost-ws-reconnect):
      //   AppLayout 每次路由切换都会重新 mount → onMounted(connect) /
      //   onBeforeUnmount(disconnect) 成对触发. 但 onclose 是异步的:
      //   disconnect() 里的 ws.close() 会在 onclose 里再排一个重连定时器,
      //   组件已经卸载了它还会连回来 → 幽灵连接 + 控制台刷屏.
      //   用 shouldReconnect 门控: disconnect 时置 false, 只有还挂载时才重连.
      if (!shouldReconnect) {
        console.debug('[smart-tip-socket] WS closed (intentional disconnect)')
        return
      }
      console.debug(`[smart-tip-socket] WS closed, reconnect in ${reconnectDelay / 1000}s`)
      reconnectTimer = window.setTimeout(() => connect(options), reconnectDelay)
      // 指数退避
      reconnectDelay = Math.min(reconnectDelay * 2, MAX_RECONNECT_DELAY)
    }
  } catch (e) {
    console.warn('[smart-tip-socket] WS init failed', e)
    if (shouldReconnect) {
      reconnectTimer = window.setTimeout(() => connect(options), reconnectDelay)
    }
  }
}

function disconnect() {
  // 先关闸, 再关连接 —— 保证 onclose 里不会重新排队
  shouldReconnect = false
  if (reconnectTimer !== null) {
    clearTimeout(reconnectTimer)
    reconnectTimer = null
  }
  if (ws) {
    const old = ws
    ws = null
    old.close()
  }
  connected.value = false
}

/**
 * Vue composable: 订阅 smart_tip 推送
 *
 * @example
 *   // 在 App.vue 或 AppLayout.vue 顶层
 *   useSmartTipSocket({
 *     onNewTip: (tip) => tipStore.add(tip),
 *   })
 */
export function useSmartTipSocket(options: UseSmartTipSocketOptions = {}) {
  onMounted(() => {
    shouldReconnect = true
    connect(options)
  })
  onBeforeUnmount(() => disconnect())
  return { connected, tips, disconnect }
}
