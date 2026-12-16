<script setup lang="ts">
/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    components/live/VideoPlayer.vue
 * @Brief     :    Protocol-agnostic live video player.
 *                 Tries HTTP-fMP4 → WebSocket MSE → HLS in order; the
 *                 go2rtc MSE-over-WS path is the lowest-latency option.
 *------------------------------------------------------------------------------
 */
// Copyright 2026 SpacemiT (Hangzhou) Technology Co. Ltd.
//
// SPDX-License-Identifier: Apache-2.0

/**
 * VideoPlayer - 实时视频播放器组件
 *
 * 支持多种流格式：
 * - auto: go2rtc HTTP fMP4 流 (浏览器原生支持)
 * - hls: HLS 流
 * - flv: HTTP-FLV 流 (需要 flv.js)
 * - mse-ws: go2rtc WebSocket MSE-fMP4 流（最优：零依赖、零延迟、可控）
 *
 * 特性：
 * - 连接状态机管理
 * - visibilitychange 智能恢复
 * - 自动重连 + 手动重连
 * - 内存保护超时释放
 * - mse-ws: 显式 MediaSource/SourceBuffer 管理 + 心跳 + 自适应带宽 + appendBuffer 错误恢复
 */
import { ref, onMounted, onUnmounted, watch } from 'vue'
import { useMseWsStream } from './useMseWsStream'

// ============ 连接状态机 ============
export type ConnectionState =
  | 'idle'        // 空闲，未连接
  | 'connecting'  // 连接中
  | 'connected'   // 连接正常
  | 'stalled'     // 卡顿/缓冲中
  | 'reconnecting' // 正在重连
  | 'failed'      // 失败（需手动重连）
  | 'released'    // 已释放

interface Props {
  /** 视频流 URL */
  url: string
  /** 流类型：auto=原生HTTP, hls=HLS, flv=HTTP-FLV, mse-ws=WebSocket MSE-fMP4（推荐） */
  type?: 'auto' | 'hls' | 'flv' | 'mse-ws'
  /** 是否自动播放 */
  autoplay?: boolean
  /** 静音 */
  muted?: boolean
  /** 视频是否可见 (用于优化) */
  visible?: boolean
}

const props = withDefaults(defineProps<Props>(), {
  type: 'auto',
  autoplay: true,
  muted: true,
  visible: true,
})

const emit = defineEmits<{
  (e: 'playing'): void
  (e: 'paused'): void
  (e: 'error', error: Error): void
  (e: 'ended'): void
  (e: 'loadComplete'): void
  (e: 'stalled'): void
  (e: 'reconnecting'): void
  (e: 'stateChange', state: ConnectionState): void
  (e: 'recovered'): void
  (e: 'fps', fps: number): void
  (e: 'errorMessage', message: string): void
}>()

const videoRef = ref<HTMLVideoElement | null>(null)
const containerRef = ref<HTMLDivElement | null>(null)
const isPlaying = ref(false)
const isLoading = ref(true)
const errorMessage = ref('')

// ============ 连接状态机 ============
const connectionState = ref<ConnectionState>('idle')

function setConnectionState(newState: ConnectionState) {
  if (connectionState.value !== newState) {
    connectionState.value = newState
    emit('stateChange', newState)
    console.log(`[VideoPlayer] State: ${connectionState.value}`)
  }
}

// ============ 重连机制 ============
let reconnectTimer: number | null = null
let reconnectAttempts = 0
const MAX_RECONNECT_ATTEMPTS = 10
const RECONNECT_BASE_DELAY = 1000
let isStopping = false

// ============ 视频卡顿检测 ============
// onwaiting 时不立即报卡顿，而是延迟 STALLED_THRESHOLD_MS 后再标记，
// 避免直播流短暂缓冲 (100-500ms) 时 UI 闪烁误报。
//
// P1 (2026-09-01): 阈值从 3000ms 调整为 10000ms.
//   原理: 端到端缓冲链 = vision-taskd(≤1s) + go2rtc RTSP client(100ms P0.1) +
//         go2rtc fMP4 muxer(1 GOP≈1s) + 浏览器 MSE SourceBuffer(5s HTML5 标准)
//         ≈ 7.1s. 3s 阈值在 7s 缓冲栈下是误报 (缓冲还没读完呢) — SourceBuffer
//         自然恢复前 UI 就标记卡顿了, 引发 MSE 误判震荡 + 用户体验 "频繁闪卡顿".
//   10s 阈值让 SourceBuffer 自然恢复, 避免 "MSE 自己恢复但前端误判 stalled" 的奇观.
//   不动 onstalled (浏览器判定数据完全没到达, 比 onwaiting 更严重, 必须立即报).
//   与 P0.1 (go2rtc Latency 100ms) 协同生效: P0.1 砍缓冲 → P1 容忍缓冲 → 双管齐下.
//   2026-09-01 13:50 实测日志确认阈值生效: "Video buffering >10000ms, marking stalled".
//   注意: 这个改动**对视频卡顿本身无效果**——日志显示即使 10s 后还没恢复,
//   真正根因是 vision-taskd RTSP 输出端口 connection refused (18600 端口没人监听),
//   需排查 vision-taskd 进程而非继续调前端阈值.
let stalledTimer: number | null = null
const STALLED_THRESHOLD_MS = 10000

// ============ MSE-WS 实例 ============
// 仅在 type='mse-ws' 时实例化；通过 watch 控制 connect/disconnect
const mseWsOptions = ref({
  url: '',
  autoplay: true,
})
let mseWsStream: ReturnType<typeof useMseWsStream> | null = null

// ★★★ P0-FIX: 页面切换时防止 flv.js 内部 SourceBuffer 已失效但 TransmuxingController 仍持有引用导致崩溃
// - 页面切换时 isPageHidden → true，stopStream() 被调用
// - stopStream() 会 destroy flvPlayer，但浏览器已关闭了 MediaSource
// - flv.js 内部的 MSEController 仍持有对已失效 SourceBuffer 的引用
// - 切换回来时 startStream() 调用 load()，MSEController 尝试 appendMediaSegment 到失效的 SourceBuffer
// - 浏览器抛出 DOMException: "An attempt was made to use an object that is not, or is no longer, usable"
// 解决方案:
//   1. isRecovering 标志：在 stopStream/destroy 期间禁止 STATISTICS_INFO / ERROR 触发 reload
//   2. 重置 MSE 状态：destroy 后显式 reset video element 的 MediaSource 引用
let isRecovering = false

// ============ 内存保护机制 ============
// P0-FIX (2026-07-29): 禁用 30 分钟空闲超时自动释放
// 原因：监控系统需要持续监控，不应因用户无活动而断开视频流
// 方案：设置超长超时（24小时），实际由浏览器生命周期管理
let idleTimer: number | null = null
let lastActivityTime = Date.now()
const MAX_IDLE_TIMEOUT = 24 * 60 * 60 * 1000 // 24小时（几乎不触发）
const IDLE_CHECK_INTERVAL = 60 * 1000    // 每分钟检查一次

// ============ Visibility 处理 ============
let visibilityHandler: (() => void) | null = null
let isPageVisible = true

// ============ 清理函数 ============
function clearAllTimers() {
  if (reconnectTimer !== null) {
    clearTimeout(reconnectTimer)
    reconnectTimer = null
  }
  if (idleTimer !== null) {
    clearInterval(idleTimer)
    idleTimer = null
  }
  if (stalledTimer !== null) {
    clearTimeout(stalledTimer)
    stalledTimer = null
  }
}

function clearVideoState() {
  if (videoRef.value) {
    videoRef.value.pause()
    videoRef.value.removeAttribute('src')
    videoRef.value.load()
  }
}

function cleanupPlayer() {
  isStopping = true
  clearAllTimers()
  clearVideoState()
  setTimeout(() => { isStopping = false }, 0)
  reconnectAttempts = 0
}

// ============ 内存保护 ============
function startIdleTimer() {
  lastActivityTime = Date.now()
  if (idleTimer !== null) return

  idleTimer = setInterval(() => {
    const idle = Date.now() - lastActivityTime
    if (idle > MAX_IDLE_TIMEOUT && connectionState.value === 'connected') {
      console.log(`[VideoPlayer] Idle timeout (${Math.round(idle / 60000)}min), releasing...`)
      releaseConnection()
    }
  }, IDLE_CHECK_INTERVAL)
}

function updateActivity() {
  lastActivityTime = Date.now()
}

function releaseConnection() {
  setConnectionState('released')
  cleanupPlayer()
}

function recoverConnection() {
  if (connectionState.value === 'released') {
    console.log('[VideoPlayer] Recovering released connection...')
    if (props.url) {
      reconnectAttempts = 0
      startStream()
    }
  }
}

// ============ Visibility 处理 ============
// P0-FIX (2026-07-29): 添加统一的自动重连入口
// 原因：failed/released 状态下 scheduleReconnect 直接 return，需要统一处理
function autoReconnect() {
  if (connectionState.value === 'failed' || connectionState.value === 'released') {
    console.log(`[VideoPlayer] Auto reconnecting from state: ${connectionState.value}`)
    reconnectAttempts = 0
    reconnect()
  }
}

function setupVisibilityHandler() {
  visibilityHandler = () => {
    isPageVisible = document.visibilityState === 'visible'
    console.log(`[VideoPlayer] Visibility: ${isPageVisible ? 'visible' : 'hidden'}, state: ${connectionState.value}`)

    if (isPageVisible) {
      handlePageVisible()
    } else {
      handlePageHidden()
    }
  }

  document.addEventListener('visibilitychange', visibilityHandler)
  isPageVisible = !document.hidden
}

function handlePageHidden() {
  // 页面隐藏：暂停视频但保持连接
  if (isPlaying.value) {
    videoRef.value?.pause()
  }
}

function handlePageVisible() {
  // P0-FIX (2026-07-29): 页面恢复时，强制恢复任何非正常状态
  // 原因：解决 failed/released 状态下无法自动重连的问题
  //
  // P2 FIX (2026-09-01): 扩展处理 'stalled' 状态.
  //   Bug: stalled 状态下 autoReconnect() 不触发任何重连 (autoReconnect 仅处理 failed/released).
  //   导致页面切回时 stalled 状态无法自愈, 用户必须手动刷新.
  //   修复: stalled 状态时主动 reconnect() — 关闭旧 WS 重建 MSE session,
  //   配合 duration=NaN 修复 SourceBuffer sliding window, 完整恢复播放.
  if (connectionState.value === 'stalled') {
    console.log(`[VideoPlayer] Page visible in stalled state, triggering reconnect`)
    reconnectAttempts = 0
    reconnect()
    return
  }

  if (connectionState.value === 'failed' || connectionState.value === 'released') {
    console.log(`[VideoPlayer] Page visible, attempting recovery from: ${connectionState.value}`)
    autoReconnect()
    return
  }

  // 正常状态：恢复播放
  if (connectionState.value === 'connected') {
    if (videoRef.value && props.url) {
      videoRef.value.play().catch(() => {})
    }
    emit('recovered')
  }
  // reconnecting: 等待重连完成
}

// ============ 重连机制 ============
function scheduleReconnect(delay: number = RECONNECT_BASE_DELAY) {
  // P0-FIX (2026-07-29): 允许手动重连覆盖 failed/released 状态
  // 通过 reconnect() 函数重置状态后，可以正常重连
  if (connectionState.value === 'failed' || connectionState.value === 'released') {
    // 状态已被标记为最终状态，由 autoReconnect() 或手动 reconnect() 处理
    console.log(`[VideoPlayer] scheduleReconnect blocked: state=${connectionState.value}, use reconnect() instead`)
    return
  }
  if (reconnectTimer !== null) return

  reconnectAttempts++
  if (reconnectAttempts > MAX_RECONNECT_ATTEMPTS) {
    console.warn(`[VideoPlayer] Max reconnect attempts (${MAX_RECONNECT_ATTEMPTS}) reached`)
    errorMessage.value = '连接失败次数过多，请检查摄像头或刷新页面'
    isLoading.value = false
    setConnectionState('failed')
    emit('error', new Error('Max reconnect attempts reached'))
    emit('errorMessage', errorMessage.value)
    return
  }

  const backoffDelay = Math.min(delay * Math.pow(1.5, reconnectAttempts - 1), 30000)

  console.log(`[VideoPlayer] Reconnecting in ${backoffDelay}ms (attempt ${reconnectAttempts}/${MAX_RECONNECT_ATTEMPTS})`)
  setConnectionState('reconnecting')
  emit('reconnecting')

  reconnectTimer = setTimeout(() => {
    reconnectTimer = null
    startStream()
  }, backoffDelay)
}

function reconnect() {
  errorMessage.value = ''
  reconnectAttempts = 0
  setConnectionState('connecting')
  // mse-ws 路径：调用 reset() 让 useMseWsStream 重新协商 codec
  if (props.type === 'mse-ws' && mseWsStream) {
    mseWsStream.reset()
    mseWsStream.connect().catch((e) => {
      console.error('[VideoPlayer] MSE-WS reconnect failed:', e)
    })
    return
  }
  startStream()
}

// ============ 视频流管理 ============
async function startStream() {
  if (!videoRef.value || !props.url) return
  if (isStopping) return

  isLoading.value = true
  errorMessage.value = ''
  updateActivity()

  try {
    cleanupPlayer()
    await new Promise(resolve => setTimeout(resolve, 100))

    console.log(`[VideoPlayer] Starting stream: ${props.url} (type: ${props.type})`)
    setConnectionState('connecting')

    // 对于 flv 类型，需要通过 flv.js 处理
    if (props.type === 'flv') {
      await loadFlvJs()
      startFlvStream()
      return
    }

    // HLS 流
    if (props.type === 'hls') {
      await loadHlsJs()
      startHlsStream()
      return
    }

    // mse-ws: WebSocket + MSE 接管 fMP4（推荐：低延迟、健壮、可控）
    if (props.type === 'mse-ws') {
      startMseWsStream()
      return
    }

    // auto/默认: 使用原生 video.src (go2rtc HTTP fMP4)
    startNativeStream()

  } catch (e: any) {
    console.error(`[VideoPlayer] Stream error:`, e)
    isLoading.value = false
    errorMessage.value = '视频流连接失败'
    setConnectionState('failed')
    emit('error', e)
  }
}

// ============ 原生 HTTP fMP4 流 (go2rtc) ============
async function startNativeStream() {
  if (!videoRef.value || !props.url) return
  if (isStopping) return

  try {
    updateActivity()
    const separator = props.url.includes('?') ? '&' : '?'
    const timestamp = Date.now()
    const streamUrl = `${props.url}${separator}_t=${timestamp}`

    videoRef.value.src = streamUrl

    // 等待播放成功或超时
    const playPromise = videoRef.value.play()
    if (playPromise) {
      await Promise.race([
        playPromise,
        new Promise((_, reject) => setTimeout(() => reject(new Error('play timeout')), 5000))
      ]).catch((e) => {
        if (e.name === 'AbortError' || e.message === 'play timeout') {
          // 正常中止或超时，等待 onplaying 事件
          console.log('[VideoPlayer] Waiting for onplaying event...')
        } else {
          throw e
        }
      })
    }

    // play() 成功返回后，设置 connected（即使 onplaying 还没触发）
    isLoading.value = false
    reconnectAttempts = 0
    setConnectionState('connected')
    startIdleTimer()
    emit('loadComplete')

  } catch (e: any) {
    console.error(`[VideoPlayer] Native stream error:`, e)
    isLoading.value = false
    errorMessage.value = '视频流连接失败'
    setConnectionState('failed')
    emit('error', e)
  }
}

// ============ HLS 流 ============
let hlsInstance: any = null

async function loadHlsJs(): Promise<any> {
  if ((window as any).Hls) return (window as any).Hls

  return new Promise((resolve, reject) => {
    const script = document.createElement('script')
    script.src = 'https://cdn.jsdelivr.net/npm/hls.js@1.4.0/dist/hls.min.js'
    script.onload = () => resolve((window as any).Hls)
    script.onerror = reject
    document.head.appendChild(script)
  })
}

function startHlsStream() {
  if (!videoRef.value) return
  if (isStopping) return

  const Hls = (window as any).Hls
  if (!Hls) {
    errorMessage.value = 'HLS 加载失败'
    setConnectionState('failed')
    emit('error', new Error('Hls.js not loaded'))
    return
  }

  hlsInstance = new Hls({
    enableWorker: true,
    lowLatencyMode: true,
  })

  hlsInstance.loadSource(props.url)
  hlsInstance.attachMedia(videoRef.value)

  hlsInstance.on(Hls.Events.MANIFEST_PARSED, () => {
    updateActivity()
    isLoading.value = false
    setConnectionState('connected')
    startIdleTimer()
    videoRef.value?.play().catch(() => {})
    emit('loadComplete')
  })

  hlsInstance.on(Hls.Events.ERROR, (event: any, data: any) => {
    console.error('[VideoPlayer] HLS error:', data)
    updateActivity()
    if (data.fatal) {
      errorMessage.value = '视频流连接失败'
      setConnectionState('failed')
      emit('error', new Error(data.message))
    } else {
      setConnectionState('stalled')
    }
  })
}

// ============ MSE-WS 流 (go2rtc /api/ws + MediaSource) ============
// 推荐路径：
//   - 直连 Worker (无 Hub 代理)，零额外延迟
//   - 显式 MediaSource/SourceBuffer，可精细控制 appendBuffer 与重置
//   - 自带心跳、自适应带宽、appendBuffer 错误恢复 (无全链路重连)
//   - 状态同步到现有 ConnectionState 机
function startMseWsStream() {
  if (!videoRef.value || !props.url) return
  if (isStopping) return

  try {
    updateActivity()
    console.log(`[VideoPlayer] Starting MSE-WS stream: ${props.url}`)

    // 创建 MSE-WS 实例（懒初始化）
    if (!mseWsStream) {
      mseWsStream = useMseWsStream(videoRef, mseWsOptions)

      // 桥接 MSE-WS 内部状态机到 VideoPlayer 状态机
      watch(mseWsStream.state, (newState) => {
        if (isStopping) return
        switch (newState) {
          case 'connecting':
            setConnectionState('connecting')
            break
          case 'connected':
            isLoading.value = false
            reconnectAttempts = 0
            setConnectionState('connected')
            startIdleTimer()
            emit('loadComplete')
            break
          case 'stalled':
            setConnectionState('stalled')
            emit('stalled')
            break
          case 'reconnecting':
            setConnectionState('reconnecting')
            emit('reconnecting')
            break
          case 'failed':
            const failedMsg = mseWsStream?.errorMessage.value || '连接失败'
            errorMessage.value = failedMsg
            isLoading.value = false
            setConnectionState('failed')
            emit('error', new Error(failedMsg))
            emit('errorMessage', failedMsg)
            break
          case 'released':
            setConnectionState('released')
            break
          case 'idle':
            setConnectionState('idle')
            break
        }
      })

      watch(mseWsStream.errorMessage, (msg) => {
        if (msg) errorMessage.value = msg
      })

      watch(mseWsStream.fps, (newFps) => {
        // 可用于上层显示实际帧率
        emit('fps', newFps)
      })
    }

    // 更新 URL 并发起连接
    mseWsOptions.value = {
      url: props.url,
      autoplay: props.autoplay,
    }
    mseWsStream.connect().catch((e) => {
      console.error('[VideoPlayer] MSE-WS connect failed:', e)
      errorMessage.value = e.message || 'MSE-WS 连接失败'
      setConnectionState('failed')
      emit('error', e)
    })
  } catch (e: any) {
    console.error(`[VideoPlayer] MSE-WS start error:`, e)
    isLoading.value = false
    errorMessage.value = 'MSE-WS 启动失败'
    setConnectionState('failed')
    emit('error', e)
  }
}

// ============ HTTP-FLV 流 ============
let flvPlayer: any = null

async function loadFlvJs(): Promise<any> {
  if ((window as any).flvjs) return (window as any).flvjs

  return new Promise((resolve, reject) => {
    const script = document.createElement('script')
    script.src = 'https://cdn.jsdelivr.net/npm/flv.js@1.6.2/dist/flv.min.js'
    script.onload = () => resolve((window as any).flvjs)
    script.onerror = reject
    document.head.appendChild(script)
  })
}

function startFlvStream() {
  if (!videoRef.value) return
  if (isStopping) return

  const flvjs = (window as any).flvjs
  if (!flvjs) {
    errorMessage.value = 'flv.js 加载失败'
    setConnectionState('failed')
    emit('error', new Error('flv.js not loaded'))
    return
  }

  if (flvjs.isSupported()) {
    flvPlayer = flvjs.createPlayer({
      type: 'flv',
      url: props.url,
      // === 直播流优化配置 ===
      isLive: true,                 // 标记为直播流，禁用 VOD 缓冲策略
      hasAudio: false,               // go2rtc FLV 流通常不含音频
      hasVideo: true,
      cors: true,                    // 显式启用 CORS
      enableWorker: true,           // 启用 Web Worker 提升性能
      enableStashBuffer: false,      // 禁用缓冲，降低延迟
      stashBufferSize: 128,          // 最小缓冲
    })

    flvPlayer.attachMediaElement(videoRef.value)
    flvPlayer.load()

    flvPlayer.on(flvjs.Events.METADATA_ARRIVED, () => {
      console.log('[VideoPlayer] FLV METADATA_ARRIVED')
      updateActivity()
      isLoading.value = false
      setConnectionState('connected')
      startIdleTimer()
      emit('loadComplete')
      // 先设置状态再播放
      if (videoRef.value) {
        videoRef.value.play().then(() => {
          console.log('[VideoPlayer] FLV play() promise resolved')
        }).catch(err => {
          console.warn('[VideoPlayer] FLV play() failed:', err)
        })
      }
    })

    flvPlayer.on(flvjs.Events.ERROR, (errorType: any, errorDetail: any) => {
      console.error('[VideoPlayer] FLV error:', errorType, errorDetail)
      updateActivity()
      // ★ P0-FIX: 在恢复过程中忽略错误，避免触发对已失效 SourceBuffer 的重连
      if (isRecovering || isStopping) return
      errorMessage.value = '视频流连接失败'
      setConnectionState('failed')
      emit('error', new Error(errorDetail))
    })

    // 监听统计信息，检测卡顿时自动恢复
    // 注意: speed 是相对值，< 0.3 表示数据速度远低于播放速度
    // 但对于直播流，speed 可能会波动，不应该直接 reload
    // 改为只记录警告，由视频事件处理卡顿
    flvPlayer.on(flvjs.Events.STATISTICS_INFO, (data: any) => {
      // ★ P0-FIX: 在恢复过程中忽略统计，避免触发 reload
      if (isRecovering || isStopping) return
      // 仅记录，不触发 reload，避免 SourceBuffer 冲突
      if (data.speed < 0.5) {
        console.log('[VideoPlayer] FLV speed low:', data.speed)
      }
    })
  }
}

function stopStream() {
  // ★ 标记为恢复中，禁止 flv.js 的 ERROR/STATISTICS_INFO 触发 reload
  // 防止 SourceBuffer 已失效后仍尝试 append 导致崩溃
  isRecovering = true
  cleanupPlayer()
  if (hlsInstance) {
    hlsInstance.destroy()
    hlsInstance = null
  }
  if (flvPlayer) {
    flvPlayer.destroy()
    flvPlayer = null
  }
  // ★ 关闭 MSE-WS 连接，释放 MediaSource / SourceBuffer / WebSocket
  if (mseWsStream) {
    mseWsStream.disconnect()
  }
  // ★★★ 关键修复：彻底重置 video element，清除浏览器持有的 MediaSource 引用
  // 否则浏览器不会释放旧的 MediaSource，下一次 load() 时仍会使用已关闭的 SourceBuffer
  if (videoRef.value) {
    videoRef.value.pause()
    // 移除 src 并调用 load() 强制浏览器释放 MediaSource
    videoRef.value.removeAttribute('src')
    videoRef.value.load()
  }
  // 短暂延迟后重置标志，让下一次 startStream 正常执行
  setTimeout(() => { isRecovering = false }, 100)
}

// ============ 视频事件处理 ============
function setupVideoEvents() {
  if (!videoRef.value) return

  videoRef.value.onplay = () => {
    updateActivity()
    isPlaying.value = true
    emit('playing')
  }

  videoRef.value.onpause = () => {
    if (isStopping) return
    updateActivity()
    // ⚠️ 2026-09-01 修复: 不再无条件立即 play().
    //
    // 历史 Bug: onpause → play() 立即重播, 但 buffer 仍不足 → 立即又 onpause → play()...
    // 形成 oncanplay/onpause/onwaiting 死循环, oncanplay 触发数千次, 视频画面卡住.
    // (实测日志: [Can play 1685] 表示 oncanplay 反复触发 1685 次.)
    //
    // 正确做法: 检查 sourceBuffer.buffered 范围, 只有有数据时才重播.
    // 浏览器 MSE 的 onpause 在 sourceBuffer 有数据但 readyState<3 时会触发,
    // 这种情况下 play() 会立即恢复播放 (浏览器内部会 seek 到 currentTime 后播).
    // 但如果 buffer 真空了, play() 会进入 onwaiting → onpause 循环.
    if (
      videoRef.value &&
      !document.hidden &&
      props.url &&
      connectionState.value === 'connected' &&
      !isStopping
    ) {
      const v = videoRef.value
      // 只有 readyState >= HAVE_FUTURE_DATA (3) 且当前时间有 buffered 数据时才重播.
      // readyState=1 (HAVE_METADATA) 但 readyState=2/3 (HAVE_CURRENT_DATA/FUTURE_DATA)
      // 表示真的没有可播放的数据, 此时不应 play().
      if (v.readyState >= 3) {
        v.play().catch((e) => {
          // AbortError 是正常的 (用户切换标签时正在 play), 静默吞掉.
          if (e && e.name !== 'AbortError') {
            console.warn('[VideoPlayer] Auto-play after pause failed:', e.message)
          }
        })
      }
    }
    isPlaying.value = false
    emit('paused')
  }

  videoRef.value.onended = () => {
    if (isStopping) return
    updateActivity()
    console.log('[VideoPlayer] Stream ended, reconnecting...')
    setConnectionState('reconnecting')
    scheduleReconnect(1000)
  }

  videoRef.value.onerror = () => {
    if (isStopping) return
    updateActivity()

    console.log('[VideoPlayer] Stream error, reconnecting...')
    errorMessage.value = '视频流连接失败'

    if (videoRef.value?.error) {
      const err = videoRef.value.error
      console.error(`[VideoPlayer] Video error code: ${err.code}, message: ${err.message}`)
    }

    setConnectionState('reconnecting')
    scheduleReconnect(2000)
  }

  videoRef.value.oncanplay = () => {
    isLoading.value = false
    //console.log('[VideoPlayer] Can play')
  }

  videoRef.value.onloadedmetadata = () => {
    console.log('[VideoPlayer] Metadata loaded')
  }

  videoRef.value.onwaiting = () => {
    // ★ P1 (2026-09-01): 视频瞬间缓冲不应立即报"卡顿"，延迟 STALLED_THRESHOLD_MS (10s) 才标记
    // 直播流 MSE-WS 偶尔等 100-500ms 是正常的，避免闪烁误报
    // 10s 阈值配合缓冲栈 (vision-taskd ≤1s + go2rtc fMP4 ≈1s + 浏览器 MSE 5s ≈7.1s) 防止误报
    if (stalledTimer !== null) return
    stalledTimer = window.setTimeout(() => {
      stalledTimer = null
      if (!isPlaying.value) return  // 已暂停不算卡顿
      if (connectionState.value !== 'stalled') {
        console.log(`[VideoPlayer] Video buffering >${STALLED_THRESHOLD_MS}ms, marking stalled`)
      }
      setConnectionState('stalled')
      emit('stalled')
    }, STALLED_THRESHOLD_MS)
  }

  videoRef.value.onstalled = () => {
    // onstalled 是浏览器判定数据完全没到达，比 onwaiting 更严重
    if (stalledTimer !== null) {
      clearTimeout(stalledTimer)
      stalledTimer = null
    }
    if (!isPlaying.value) return  // 视频暂停不算卡顿
    if (connectionState.value !== 'stalled') {
      console.log('[VideoPlayer] Video stalled')
    }
    setConnectionState('stalled')
    emit('stalled')
  }

  videoRef.value.onplaying = () => {
    updateActivity()
    isLoading.value = false
    isPlaying.value = true
    // 取消 pending 的 stalled 标记（如果缓冲 10s 内恢复了，就不再报卡顿 — P1 2026-09-01）
    if (stalledTimer !== null) {
      clearTimeout(stalledTimer)
      stalledTimer = null
    }
    // 无论之前是否 isPlaying，只要浏览器开始播放，必须回到 connected
    // 否则 onwaiting→onplaying 反复时，UI 会卡在 "卡顿" 提示
    if (connectionState.value !== 'connected') {
      console.log('[VideoPlayer] Recovered to connected')
      setConnectionState('connected')
    }
    if (!isPlaying.value) {
      emit('playing')
    }
  }
}

// ============ 控制函数 ============
function play() {
  updateActivity()
  videoRef.value?.play()
}

function pause() {
  updateActivity()
  videoRef.value?.pause()
}

// ============ 暴露方法 ============
defineExpose({
  play,
  pause,
  reconnect,
  releaseConnection,
  recoverConnection,
  getVideoElement: () => videoRef.value,
  getConnectionState: () => connectionState.value,
  isPlaying,
})

// ============ 响应式逻辑 ============
watch(() => props.url, (newUrl) => {
  if (!newUrl) {
    stopStream()
    setConnectionState('idle')
    return
  }
  reconnectAttempts = 0
  setConnectionState('connecting')
  startStream()
})

watch(() => props.visible, (visible) => {
  if (!visible) {
    pause()
    isLoading.value = false
  } else if (props.autoplay && props.url) {
    handlePageVisible()
  }
})

// ============ 生命周期 ============
onMounted(() => {
  if (!props.url) return
  setupVideoEvents()
  setupVisibilityHandler()
  startStream()
})

onUnmounted(() => {
  if (visibilityHandler) {
    document.removeEventListener('visibilitychange', visibilityHandler)
    visibilityHandler = null
  }
  stopStream()
  setConnectionState('released')
})
</script>

<template>
  <div ref="containerRef" class="video-player">
    <video
      ref="videoRef"
      class="video-element"
      :muted="props.muted"
      autoplay
      playsinline
    />

    <!-- 加载中 -->
    <div v-if="isLoading" class="loading-overlay">
      <div class="spinner"></div>
      <span class="loading-text">连接中...</span>
    </div>
  </div>
</template>

<style scoped lang="scss">
.video-player {
  position: relative;
  width: 100%;
  height: 100%;
  background: #000;
  overflow: hidden;
}

.video-element {
  width: 100%;
  height: 100%;
  // 视频元素拉伸填满容器（不保持比例，避免左右黑边）
  // 截取部分画面以填满整个格子
  object-fit: cover;
  background: #000;
}

.loading-overlay {
  position: absolute;
  inset: 0;
  display: flex;
  flex-direction: column;
  align-items: center;
  justify-content: center;
  gap: 12px;
  background: rgba(0, 0, 0, 0.7);
}

.spinner {
  width: 36px;
  height: 36px;
  border: 3px solid rgba(255, 255, 255, 0.3);
  border-top-color: #fff;
  border-radius: 50%;
  animation: spin 1s linear infinite;
}

@keyframes spin {
  to { transform: rotate(360deg); }
}

.loading-text {
  color: rgba(255, 255, 255, 0.8);
  font-size: 13px;
}

.play-toggle {
  position: absolute;
  bottom: 12px;
  right: 12px;
  width: 36px;
  height: 36px;
  display: flex;
  align-items: center;
  justify-content: center;
  background: rgba(0, 0, 0, 0.6);
  border: none;
  border-radius: 8px;
  color: white;
  font-size: 14px;
  cursor: pointer;
  opacity: 0;
  transition: opacity 0.2s, background 0.2s;

  .video-player:hover & {
    opacity: 1;
  }

  &:hover {
    background: rgba(0, 0, 0, 0.8);
  }
}
</style>
