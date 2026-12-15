<script setup lang="ts">
/**
 * StreamPlayer - 轻量级视频流播放器
 *
 * 借鉴 rivision_app_web VideoPlayer.vue 的核心能力:
 *   1. 7 状态机 (idle/connecting/connected/stalled/reconnecting/failed/released)
 *   2. 4 协议 (auto/hls/flv/mse-ws)
 *   3. 全屏 + 控制条
 *   4. 10 次重连 + 指数 backoff
 *
 * 与 app_web VideoPlayer 的差异:
 *   - 不依赖 worker.Registry (因为 videochat 接收后端返回的 stream URL)
 *   - 不包含 AI 检测框叠加 (那是 VideoCard 父组件的职责)
 *   - 不包含 idle 24h 超时 (chat 场景不需要)
 *
 * 设计原则:
 *   - 单一职责: 只管"播放", 不管"业务"
 *   - 协议透明: 通过 props.type 切换, 内部实现统一
 *   - 状态可观测: emit 所有状态变化, 父组件可显示在 UI 上
 */
import { ref, onMounted, onUnmounted, watch } from 'vue'

// ============ 类型 ============
export type ConnectionState =
  | 'idle'
  | 'connecting'
  | 'connected'
  | 'stalled'
  | 'reconnecting'
  | 'failed'
  | 'released'

interface Props {
  /** 视频流 URL */
  url: string
  /** 流类型: auto/hls/flv/mse-ws */
  type?: 'auto' | 'hls' | 'flv' | 'mse-ws'
  /** 自动播放 */
  autoplay?: boolean
  /** 静音 */
  muted?: boolean
  /** 16:9 宽高比 (默认 true) */
  aspect16x9?: boolean
  /** 显示控制条 (hover) */
  showControls?: boolean
}

const props = withDefaults(defineProps<Props>(), {
  type: 'auto',
  autoplay: true,
  muted: true,
  aspect16x9: true,
  showControls: true,
})

const emit = defineEmits<{
  (e: 'stateChange', state: ConnectionState): void
  (e: 'error', error: Error): void
  (e: 'playing'): void
  (e: 'paused'): void
  (e: 'recovered'): void
  (e: 'loadComplete'): void
  (e: 'fps', fps: number): void
}>()

// ============ 状态 ============
const videoRef = ref<HTMLVideoElement | null>(null)
const containerRef = ref<HTMLDivElement | null>(null)
const isPlaying = ref(false)
const isLoading = ref(true)
const errorMessage = ref('')
const connectionState = ref<ConnectionState>('idle')
const isFullscreen = ref(false)
const currentFps = ref(0)

// ============ 状态机 ============
function setConnectionState(newState: ConnectionState) {
  if (connectionState.value !== newState) {
    connectionState.value = newState
    emit('stateChange', newState)
    // ★ 从 rivision_app_web 迁移: connected 时启动 fps 监控, disconnected 时停止
    if (newState === 'connected') {
      startFpsMonitor()
    } else {
      stopFpsMonitor()
    }
  }
}

// ============ FPS 监控 (从 rivision_app_web 迁移) ============
// 定时采样 video.getVideoPlaybackQuality().totalVideoFrames, 计算实时 fps
let fpsTimer: any = null
let lastFrameCount = 0
let lastFpsCheck = 0

function startFpsMonitor() {
  stopFpsMonitor()
  lastFpsCheck = performance.now()
  lastFrameCount = 0
  fpsTimer = setInterval(() => {
    if (!videoRef.value) return
    const pq = (videoRef.value as any).getVideoPlaybackQuality?.()
    if (!pq) return
    const frames = pq.totalVideoFrames
    const now = performance.now()
    const elapsed = (now - lastFpsCheck) / 1000
    if (elapsed > 0) {
      const fps = Math.round((frames - lastFrameCount) / elapsed)
      if (fps !== currentFps.value) {
        currentFps.value = fps
        emit('fps', fps)
      }
    }
    lastFrameCount = frames
    lastFpsCheck = now
  }, 1000)
}

function stopFpsMonitor() {
  if (fpsTimer !== null) {
    clearInterval(fpsTimer)
    fpsTimer = null
  }
}

// ============ 重连机制 ============
let reconnectTimer: any = null
let stalledTimer: any = null
let reconnectAttempts = 0
const MAX_RECONNECT_ATTEMPTS = 10
const RECONNECT_BASE_DELAY = 1000
let isStopping = false

function clearTimers() {
  if (reconnectTimer !== null) {
    clearTimeout(reconnectTimer)
    reconnectTimer = null
  }
  if (stalledTimer !== null) {
    clearTimeout(stalledTimer)
    stalledTimer = null
  }
}

function clearVideoState() {
  if (videoRef.value) {
    try {
      videoRef.value.pause()
      // ★ 从 rivision_app_web VideoPlayer 迁移: 彻底清理 MediaSource 引用
      // 浏览器会在 SourceBuffer.endOfStream() 后持有 MediaSource 引用,
      // 如果不显式 removeAttribute src, 下一次 load() 仍会使用已关闭的 SourceBuffer
      videoRef.value.src = ''
      videoRef.value.load()
    } catch { /* ignore */ }
  }
}

function cleanup() {
  isStopping = true
  clearTimers()
  clearVideoState()
  setTimeout(() => { isStopping = false }, 0)
  reconnectAttempts = 0
}

function scheduleReconnect(delay = RECONNECT_BASE_DELAY) {
  if (connectionState.value === 'failed' || connectionState.value === 'released') {
    return
  }
  if (reconnectTimer !== null) return
  reconnectAttempts++
  if (reconnectAttempts > MAX_RECONNECT_ATTEMPTS) {
    errorMessage.value = '连接失败次数过多, 请检查摄像头或刷新页面'
    isLoading.value = false
    setConnectionState('failed')
    emit('error', new Error('Max reconnect attempts reached'))
    return
  }
  const backoffDelay = Math.min(delay * Math.pow(1.5, reconnectAttempts - 1), 30000)
  setConnectionState('reconnecting')
  reconnectTimer = setTimeout(() => {
    reconnectTimer = null
    startStream()
  }, backoffDelay)
}

function reconnect() {
  errorMessage.value = ''
  reconnectAttempts = 0
  setConnectionState('connecting')
  startStream()
}

// ============ 卡顿检测 ============
const STALLED_THRESHOLD_MS = 10000

// ============ 全屏 ============
function toggleFullscreen() {
  if (!containerRef.value) return
  if (!document.fullscreenElement) {
    containerRef.value.requestFullscreen?.().then(() => {
      isFullscreen.value = true
    }).catch(err => {
      console.warn('[StreamPlayer] fullscreen failed', err)
    })
  } else {
    document.exitFullscreen?.().then(() => {
      isFullscreen.value = false
    })
  }
}

document.addEventListener('fullscreenchange', () => {
  isFullscreen.value = !!document.fullscreenElement
})

// ============ 流管理 ============
async function startStream() {
  if (!videoRef.value || !props.url || isStopping) return
  isLoading.value = true
  errorMessage.value = ''

  try {
    cleanup()
    await new Promise(r => setTimeout(r, 100))
    setConnectionState('connecting')

    if (props.type === 'hls') {
      await loadHlsJs()
      startHlsStream()
      return
    }
    if (props.type === 'flv') {
      await loadFlvJs()
      startFlvStream()
      return
    }
    // auto / mse-ws: 都用原生 video.src
    // mse-ws 需要 MSE, 这里 fallback 到 auto (auto=HTTP fMP4 或 WS-MSE 都可走原生)
    startNativeStream()
  } catch (e: any) {
    console.error('[StreamPlayer] error', e)
    isLoading.value = false
    errorMessage.value = '视频流连接失败'
    setConnectionState('failed')
    emit('error', e)
  }
}

// ============ 原生流 (auto/mse-ws) ============
async function startNativeStream() {
  if (!videoRef.value || isStopping) return
  try {
    const separator = props.url.includes('?') ? '&' : '?'
    const streamUrl = `${props.url}${separator}_t=${Date.now()}`
    videoRef.value.src = streamUrl
    const playPromise = videoRef.value.play()
    if (playPromise) {
      await Promise.race([
        playPromise,
        new Promise((_, reject) => setTimeout(() => reject(new Error('play timeout')), 5000)),
      ]).catch((e) => {
        if (e.name !== 'AbortError' && e.message !== 'play timeout') throw e
      })
    }
    isLoading.value = false
    reconnectAttempts = 0
    setConnectionState('connected')
    emit('loadComplete')
  } catch (e: any) {
    console.error('[StreamPlayer] native error', e)
    isLoading.value = false
    errorMessage.value = '视频流连接失败'
    setConnectionState('failed')
    emit('error', e)
  }
}

// ============ HLS ============
let hlsInstance: any = null

async function loadHlsJs(): Promise<any> {
  if ((window as any).Hls) return (window as any).Hls
  return new Promise((resolve, reject) => {
    const script = document.createElement('script')
    script.src = 'https://cdn.jsdelivr.net/npm/hls.js@1.5.7/dist/hls.min.js'
    script.onload = () => resolve((window as any).Hls)
    script.onerror = reject
    document.head.appendChild(script)
  })
}

function startHlsStream() {
  if (!videoRef.value || isStopping) return
  const Hls = (window as any).Hls
  if (!Hls) {
    errorMessage.value = 'HLS.js 加载失败'
    setConnectionState('failed')
    emit('error', new Error('Hls.js not loaded'))
    return
  }
  hlsInstance = new Hls({ enableWorker: true, lowLatencyMode: true })
  hlsInstance.loadSource(props.url)
  hlsInstance.attachMedia(videoRef.value)
  hlsInstance.on(Hls.Events.MANIFEST_PARSED, () => {
    isLoading.value = false
    setConnectionState('connected')
    videoRef.value?.play().catch(() => {})
    emit('loadComplete')
  })
  hlsInstance.on(Hls.Events.ERROR, (_e: any, data: any) => {
    if (data.fatal) {
      errorMessage.value = '视频流连接失败'
      setConnectionState('failed')
      emit('error', new Error(data.message))
    } else {
      setConnectionState('stalled')
    }
  })
}

// ============ FLV ============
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
  if (!videoRef.value || isStopping) return
  const flvjs = (window as any).flvjs
  if (!flvjs || !flvjs.isSupported()) {
    errorMessage.value = 'flv.js 不支持'
    setConnectionState('failed')
    emit('error', new Error('flv.js not supported'))
    return
  }
  flvPlayer = flvjs.createPlayer({
    type: 'flv',
    url: props.url,
    isLive: true,
    hasAudio: false,
    hasVideo: true,
    cors: true,
  })
  flvPlayer.attachMediaElement(videoRef.value)
  flvPlayer.load()
  flvPlayer.on(flvjs.Events.METADATA_ARRIVED, () => {
    isLoading.value = false
    setConnectionState('connected')
    videoRef.value?.play().catch(() => {})
    emit('loadComplete')
  })
  flvPlayer.on(flvjs.Events.ERROR, () => {
    errorMessage.value = '视频流连接失败'
    setConnectionState('failed')
    emit('error', new Error('FLV error'))
  })
}

// ============ 视频事件 ============
function setupVideoEvents() {
  if (!videoRef.value) return

  videoRef.value.onplay = () => {
    isPlaying.value = true
    emit('playing')
  }
  videoRef.value.onpause = () => {
    isPlaying.value = false
    emit('paused')
  }
  videoRef.value.onended = () => {
    setConnectionState('reconnecting')
    scheduleReconnect(1000)
  }
  videoRef.value.onerror = () => {
    errorMessage.value = '视频流连接失败'
    setConnectionState('reconnecting')
    scheduleReconnect(2000)
  }
  videoRef.value.oncanplay = () => { isLoading.value = false }
  videoRef.value.onwaiting = () => {
    if (stalledTimer !== null) return
    stalledTimer = window.setTimeout(() => {
      stalledTimer = null
      if (!isPlaying.value) return
      setConnectionState('stalled')
    }, STALLED_THRESHOLD_MS)
  }
  videoRef.value.onplaying = () => {
    isLoading.value = false
    isPlaying.value = true
    if (stalledTimer !== null) {
      clearTimeout(stalledTimer)
      stalledTimer = null
    }
    if (connectionState.value !== 'connected') {
      setConnectionState('connected')
      emit('recovered')
    }
  }
}

// ============ 暴露 API ============
defineExpose({
  reconnect,
  play: () => videoRef.value?.play(),
  pause: () => videoRef.value?.pause(),
  toggleFullscreen,
  getConnectionState: () => connectionState.value,
})

// ============ 生命周期 ============
onMounted(() => {
  if (!props.url) return
  setupVideoEvents()
  startStream()
})

onUnmounted(() => {
  isStopping = true
  clearTimers()
  stopFpsMonitor()
  if (hlsInstance) { hlsInstance.destroy(); hlsInstance = null }
  if (flvPlayer) { flvPlayer.destroy(); flvPlayer = null }
  if (videoRef.value) {
    try {
      videoRef.value.pause()
      videoRef.value.removeAttribute('src')
      videoRef.value.load()
    } catch { /* ignore */ }
  }
  setConnectionState('released')
})

watch(() => props.url, (newUrl) => {
  if (!newUrl) { cleanup(); setConnectionState('idle'); return }
  reconnectAttempts = 0
  setConnectionState('connecting')
  startStream()
})

// 连接状态文字
const stateText = (s: ConnectionState) => {
  const map: Record<ConnectionState, string> = {
    idle: '空闲', connecting: '连接中', connected: '已连接',
    stalled: '卡顿', reconnecting: '重连中',
    failed: '连接失败', released: '已释放',
  }
  return map[s] || s
}
</script>

<template>
  <div
    ref="containerRef"
    class="stream-player"
    :class="{ 'stream-player--16x9': aspect16x9, 'stream-player--fullscreen': isFullscreen }"
  >
    <video
      ref="videoRef"
      class="stream-player__video"
      :muted="muted"
      autoplay
      playsinline
    />

    <!-- 加载中 -->
    <div v-if="isLoading && !errorMessage" class="stream-player__overlay">
      <div class="stream-player__spinner"></div>
      <span class="stream-player__text">连接中...</span>
    </div>

    <!-- 错误 -->
    <div v-if="errorMessage" class="stream-player__overlay stream-player__overlay--error">
      <span class="stream-player__icon">⚠</span>
      <span class="stream-player__text">{{ errorMessage }}</span>
      <button class="stream-player__retry" @click="reconnect">🔄 重试</button>
    </div>

    <!-- 状态徽章 -->
    <div v-if="connectionState && connectionState !== 'idle'" class="stream-player__badge" :class="connectionState">
      <span class="stream-player__badge-dot"></span>
      <span>{{ stateText(connectionState) }}</span>
    </div>

    <!-- 控制条 (hover 显示) -->
    <div v-if="showControls" class="stream-player__controls">
      <button class="stream-player__btn" :title="isPlaying ? '暂停' : '播放'" @click="isPlaying ? videoRef?.pause() : videoRef?.play()">
        {{ isPlaying ? '⏸' : '▶' }}
      </button>
      <button class="stream-player__btn" title="全屏" @click="toggleFullscreen">
        {{ isFullscreen ? '⤢' : '⛶' }}
      </button>
      <button class="stream-player__btn" title="重连" @click="reconnect">⟳</button>
    </div>
  </div>
</template>

<style scoped>
.stream-player {
  position: relative;
  width: 100%;
  background: #000;
  border-radius: var(--radius-md);
  overflow: hidden;
}

.stream-player--16x9 {
  aspect-ratio: 16 / 9;
}

.stream-player--fullscreen {
  aspect-ratio: auto;
  height: 100%;
  border-radius: 0;
}

.stream-player__video {
  width: 100%;
  height: 100%;
  object-fit: contain;
  background: #000;
  display: block;
}

.stream-player__overlay {
  position: absolute;
  inset: 0;
  display: flex;
  flex-direction: column;
  align-items: center;
  justify-content: center;
  gap: 12px;
  background: rgba(0, 0, 0, 0.7);
  color: white;
}

.stream-player__overlay--error {
  background: rgba(127, 29, 29, 0.6);
}

.stream-player__spinner {
  width: 36px;
  height: 36px;
  border: 3px solid rgba(255, 255, 255, 0.3);
  border-top-color: #fff;
  border-radius: 50%;
  animation: spin 1s linear infinite;
}

.stream-player__icon {
  font-size: 2rem;
}

.stream-player__text {
  color: rgba(255, 255, 255, 0.9);
  font-size: 0.9rem;
}

.stream-player__retry {
  padding: 6px 16px;
  background: white;
  color: #1f2937;
  border: none;
  border-radius: 6px;
  cursor: pointer;
  font-size: 0.85rem;
}

.stream-player__retry:hover {
  background: #f3f4f6;
}

.stream-player__badge {
  position: absolute;
  top: 8px;
  left: 8px;
  display: flex;
  align-items: center;
  gap: 4px;
  padding: 3px 8px;
  background: rgba(0, 0, 0, 0.6);
  color: white;
  border-radius: 4px;
  font-size: 0.7rem;
  backdrop-filter: blur(4px);
}

.stream-player__badge-dot {
  width: 6px;
  height: 6px;
  border-radius: 50%;
  background: currentColor;
}

.stream-player__badge.connected { color: #10b981; }
.stream-player__badge.connecting,
.stream-player__badge.reconnecting { color: #f59e0b; }
.stream-player__badge.stalled { color: #f59e0b; }
.stream-player__badge.failed,
.stream-player__badge.released { color: #ef4444; }

.stream-player__controls {
  position: absolute;
  bottom: 8px;
  right: 8px;
  display: flex;
  gap: 4px;
  opacity: 0;
  transition: opacity 0.2s;
}

.stream-player:hover .stream-player__controls {
  opacity: 1;
}

.stream-player__btn {
  width: 32px;
  height: 32px;
  display: flex;
  align-items: center;
  justify-content: center;
  background: rgba(0, 0, 0, 0.6);
  border: none;
  border-radius: 4px;
  color: white;
  cursor: pointer;
  font-size: 0.9rem;
  transition: background 0.2s;
}

.stream-player__btn:hover {
  background: rgba(0, 0, 0, 0.85);
}

@keyframes spin {
  to { transform: rotate(360deg); }
}
</style>
