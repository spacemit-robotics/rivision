<script setup lang="ts">
/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    components/live/VideoCard.vue
 * @Brief     :    Single-cell video card - preview + AI bbox overlay +
 *                 status badge + select/fullscreen actions.
 *                 Used inside LiveView's grid slots.
 *------------------------------------------------------------------------------
 */
/**
 * VideoCard - 单个摄像头视频卡片组件
 * 
 * 功能：
 * - 显示摄像头预览/视频流
 * - AI 检测框叠加
 * - 状态指示
 * - 选中高亮
 * - 全屏播放
 */
import { ref, computed, watch, onMounted, onUnmounted } from 'vue'
import type { Camera } from '@/types'
import type { CameraLiveStatus, LiveDetection } from '@/types/live'
import { camerasApi } from '@/api/modules/cameras'
import { useNodeStore } from '@/stores'
import VideoPlayer from './VideoPlayer.vue'

// ★ P0-FIX (2026-08-12): 注入 nodeStore 用于兜底拼接流地址 (Hub /stream 返回为空时自愈)
const nodeStore = useNodeStore()

// ============ Props ============
interface Props {
  camera: Camera
  status?: CameraLiveStatus
  selected?: boolean
  hasVideoStream?: boolean  // 是否有视频流
}

const props = withDefaults(defineProps<Props>(), {
  selected: false,
  hasVideoStream: false,
})

const emit = defineEmits<{
  (e: 'fullscreen', camera: Camera): void
  (e: 'edit', camera: Camera): void
  (e: 'delete', camera: Camera): void
  (e: 'remove'): void  // ★ 新增：从 slot 移除摄像头
  // ★ 已移除: modelChanged 事件 (检测/理解切换按钮已下线)
}>()

// ============ 状态 ============
// ★ 已移除: 检测(YOLO)/理解(VLM) 切换按钮相关状态 (yoloEnabled/vlmEnabled/loadingYolo/loadingVlm/feedbackMsg)
const streamUrl = ref('')
const streamWsUrl = ref('')
// 流类型: auto=原生HTTP, hls=HLS协议, flv=HTTP-FLV, mse-ws=WebSocket MSE-fMP4（推荐）
const streamType = ref<'auto' | 'hls' | 'flv' | 'mse-ws'>('auto')
const videoTypeForPlayer = computed(() => streamType.value)
const isCardVisible = ref(true)
const videoPlaying = ref(false)
const cardRef = ref<HTMLElement | null>(null)
// ★ P0-FIX (2026-08-12): 增加流加载失败原因 (401/5xx/网络/CORS),
//    用于在占位图上显示具体错误, 而非笼统的"等待视频流"
const streamLoadError = ref<string | null>(null)
let streamLoadPromise: Promise<void> | null = null

// 上一次成功加载的 camera ID 和 URL，用于避免重复加载
let lastLoadedCameraId: string | null = null
let lastLoadedUrl: string | null = null

// ============ 初始化 ============
watch(() => props.camera, () => {
  // ★ 已移除: YOLO/VLM 开关状态本地同步
  // 加载视频流地址（只在 camera ID 真正变化时加载）
  loadStreamUrl()
}, { immediate: true })

// ============ 计算属性 ============

// 是否有视频流可以播放（需要关联节点和配置流地址）
const canPlay = computed(() => {
  return !!props.camera.workerId && !!props.camera.streamUrl
})

// 状态标签 - 根据摄像头配置情况显示
const statusLabel = computed(() => {
  if (!props.camera.workerId) return '未关联节点'
  if (!props.camera.streamUrl) return '未配置流'
  if (props.camera.status === 'offline') return '离线'
  if (props.camera.status === 'error') return '错误'
  return '在线'
})

// 状态颜色
const statusClass = computed(() => {
  if (!props.camera.workerId) return 'unconfigured'
  if (!props.camera.streamUrl) return 'unconfigured'
  if (props.camera.status === 'offline') return 'offline'
  if (props.camera.status === 'error') return 'error'
  return 'online'
})

// 检测统计
const detectionStats = computed(() => {
  if (!props.status?.detections) return null

  const stats = {
    person: 0,
    vehicle: 0,
    object: 0,
    alert: 0,
  }
  
  props.status.detections.forEach(d => {
    switch (d.type) {
      case 'person':
        stats.person++
        break
      case 'vehicle':
        stats.vehicle++
        break
      case 'object':
      case 'abandoned':
        stats.object++
        break
    }
  })

  return stats
})

// 连接状态文本映射
const connectionStateText = computed(() => {
  const stateMap: Record<string, string> = {
    idle: '空闲',
    connecting: '连接中',
    connected: '已连接',
    stalled: '卡顿',
    reconnecting: '重连中',
    failed: '连接失败',
    released: '已释放',
  }
  return stateMap[connectionState.value] || connectionState.value
})

// ============ 方法 ============

// ★ 已移除: toggleYolo / toggleVlm 函数 (检测/理解切换按钮已下线)

/**
 * ★ P0-FIX (2026-08-12): 兜底流地址构造
 * 当 Hub /api/v1/cameras/{id}/stream 返回空数据 (老 worker、字段缺失、
 * 或 GetStream 仍为占位实现) 时, 从 nodeStore 查 worker 信息,
 * 用 go2rtc 默认端口 (HTTP=1984) 直接拼 URL.
 *
 * 浏览器优先 (与主路径一致: ws-mse-fmp4 最高):
 *   1. ws://{ip}:1984/api/ws?src={cameraId}    WebSocket MSE-fMP4 (推荐, 直连 go2rtc)
 *   2. http://{ip}:1984/api/stream.flv?src={cameraId}  HTTP-FLV (flv.js)
 *   3. http://{ip}:1984/api/stream.mp4?src={cameraId}  HTTP-fMP4 (浏览器原生)
 *   4. http://{ip}:1984/api/stream.m3u8?src={cameraId} HLS (hls.js)
 *
 * 注: 这正是用户 ffplay rtsp://node6:8556/live/0 走的是同一个 go2rtc 实例,
 *     8556 是 RTSP 端口, 我们用 HTTP 1984 走浏览器友好路径.
 */
function buildFallbackStreamUrl(camera: Camera): { url: string; type: 'auto' | 'hls' | 'flv' | 'mse-ws' } | null {
  if (!camera.workerId || !camera.id) return null

  // 从 nodeStore 找 worker
  const node = nodeStore.nodes.find(n => n.id === camera.workerId)
  if (!node || !node.ip) return null

  // go2rtc stream key: 直接使用 camera.id，不加 "stream-" 前缀。
  // worker_app HandleReceive 中 StreamID = cameraID，与 go2rtc 注册的 key 一致。
  const streamID = camera.id
  const encoded = encodeURIComponent(streamID)
  // 默认 go2rtc HTTP API 端口 (worker_app.yaml relay.api_port 默认 1984)
  const httpPort = 1984
  // ★ 用户要求 ws-mse-fmp4 最高 → fallback 也优先 ws
  return {
    url: `ws://${node.ip}:${httpPort}/api/ws?src=${encoded}`,
    type: 'mse-ws',
  }
}

// 加载视频流地址 (防抖：同一时间只执行一个请求)
// 优化: 只在 camera ID 真正变化时才重新加载
async function loadStreamUrl() {
  if (!props.camera.id || !props.camera.workerId) {
    streamUrl.value = ''
    return
  }

  // ★ 优化: 如果 camera ID 没变且已有 URL，不重新加载
  if (lastLoadedCameraId === props.camera.id && lastLoadedUrl) {
    console.log(`[VideoCard] Camera ${props.camera.id} already loaded, skipping`)
    return
  }

  // 如果已有请求在执行，等待其完成
  if (streamLoadPromise) {
    try {
      await streamLoadPromise
    } catch {}
    // 如果请求后已有 URL 且 camera ID 匹配，直接使用
    if (lastLoadedCameraId === props.camera.id && streamUrl.value) return
  }

  const currentCameraId = props.camera.id

  streamLoadPromise = (async () => {
    try {
      // P0 FIX (2026-09-11): 最多 3 次重试 (每次间隔 2s) 处理 reconcileLoop 自愈窗口.
      // 原因: 用户报告"添加摄像头失败，刷新后正常"——worker 后台 StartStream 失败时
      //       stream.Status 进入 Reconciling/Error/Orphaned, reconcileLoop 30s 后修复.
      //       修复前前端立即拉流必然失败. 3 次重试 (6s) 覆盖大部分 reconcileLoop 一轮窗口,
      //       让用户无需手动刷新页面.
      const MAX_RETRIES = 3
      const RETRY_DELAY_MS = 2000

      for (let attempt = 0; attempt <= MAX_RETRIES; attempt++) {
        const result = await camerasApi.getStreamUrl(props.camera.id)
        // 检查摄像头是否已变化（组件可能被复用）
        if (props.camera.id !== currentCameraId) return

      // 后端返回 streams.mp4 格式: http://10.5.90.162:1984/api/stream.mp4?src=cam_xxx
      // 由于浏览器可能无法直接访问 Worker IP，需要通过 Hub nginx 代理
      // 代理路径格式: /api/v1/cameras/{id}/stream -> Hub 内部代理到 Worker
      let url = ''
      let type: 'auto' | 'hls' | 'flv' | 'mse-ws' = 'auto'

      if (typeof result === 'string') {
        url = result
      } else if (result && typeof result === 'object') {
        const r = result as any

      // ★★★ P0-FIX (2026-09-01 v2): 协议优先级决策 —— ws-mse-fmp4 唯一稳定路径
      //
      // 实测验证 stream.mp4 (auto) 在 Firefox/Chrome 都卡住:
      //   - Firefox: NS_ERROR_DOM_MEDIA_DECODE_ERR / avcodec_send_packet: Invalid data
      //   - Chrome: 同样卡在第一帧 (currentTime 不前进)
      //   - 原因: 浏览器原生 <video src="..."> 不支持 live chunked mp4 持续流
      //           (HTTP Transfer-Encoding: chunked + 无 Content-Length = 浏览器等到 "end of file")
      //   - ffplay 能播是因为它是 RTSP 协议客户端, 不是浏览器
      //   - go2rtc 官方 latency 评级: HTTP* = bad, MSE = medium, WebRTC = best
      //
      // 浏览器播放 live mp4 流, 只有两个选项:
      //   1. MSE (WebSocket) —— Firefox/Chrome 原生支持, 延迟 ~1-3s, go2rtc 直接支持
      //   2. WebRTC —— 延迟最低, 但实现复杂 (SDP, STUN/TURN, ICE), 工作量大
      //
      // 本次选 MSE (后续可加 WebRTC).
      //
      // 新优先级 (按稳定性排序, 仅保留浏览器可正常播放的协议):
      //   1. ws-mse-fmp4 (MSE)        —— 唯一浏览器可播 live 的协议
      //   2. http-fmp4 (auto)         —— 浏览器原生硬伤, 仅作 fallback (基本用不上)
      //   3. http_fmp4_url (兼容字段)   —— 同上
      //   4. WebRTC (后续可加)         —— 占位预留
      //
      // 1. ws-mse-fmp4 (MSE 状态机, 浏览器唯一可播 live 协议 —— Firefox/Chrome 都支持 H.264 MSE)
      if (!url && (r.ws_url || r.streams?.ws)) {
        url = r.ws_url || r.streams.ws
        streamWsUrl.value = url
        type = 'mse-ws'
        console.log(`[VideoCard] using ws-mse-fmp4 (1st, browser-only viable): ${url}`)
      }

      // 2. http-fmp4 (浏览器原生硬伤, fallback)
      if (!url && r.streams?.mp4) {
        url = r.streams.mp4
        type = 'auto'
        console.log(`[VideoCard] using http-fmp4 (2nd, has browser limitation): ${url}`)
      }

      // 2.1. 兼容字段 http_fmp4_url
      if (!url && r.http_fmp4_url) {
        url = r.http_fmp4_url
        type = 'auto'
        console.log(`[VideoCard] using http_fmp4_url (2.1, compatible): ${url}`)
      }

      // 3. HTTP-FLV (flv.js, 首帧最快但易崩溃) —— 暂时保留, 但 flv.js 也用 MSE, 不一定更稳
      if (!url && r.streams?.flv) {
        url = r.streams.flv
        type = 'flv'
      }

      // 3.5. 兼容字段 http_url
      if (!url && r.http_url) {
        url = r.http_url
        type = 'flv'
      }

      // 4. HLS (hls.js, 延迟高)
      if (!url && r.streams?.m3u8) {
        url = r.streams.m3u8
        type = 'hls'
      }

      // 4.5. 兼容字段 hls_url
      if (!url && r.hls_url) {
        url = r.hls_url
        type = 'hls'
      }

        // 4. Fallback 3: 兜底 FLV（直接拼接 go2rtc stream.flv）
        if (!url && r.worker_host && r.go2rtc_port) {
          url = `http://${r.worker_host}:${r.go2rtc_port}/api/stream.flv?src=${encodeURIComponent(props.camera.id)}`
          type = 'flv'
        }

        // 5. Fallback 4: MJPEG (兼容性最好，画质差)
        if (!url && r.streams?.mjpeg) {
          url = r.streams.mjpeg
          type = 'auto'
        }

        // 6. Fallback 5: 使用 source_url 构建 go2rtc FLV URL（direct 模式）
        if (!url && r.source_url && r.source_url.startsWith('rtsp://')) {
          const rtspUrl = encodeURIComponent(r.source_url)
          if (r.worker_host && r.go2rtc_port) {
            url = `http://${r.worker_host}:${r.go2rtc_port}/api/stream.flv?src=${rtspUrl}`
            type = 'flv'
          }
        }

        // 7. Fallback 6: http_flv_url (兼容旧 API)
        if (!url && r.http_flv_url) {
          url = r.http_flv_url
          type = 'flv'
        }

        // 8. Fallback 7: source_url 本身就是 flv
        if (!url && r.source_url && r.source_url.includes('.flv')) {
          url = r.source_url
          type = 'flv'
        }
      }

      // 9. ★ P0-FIX (2026-08-12): 最终兜底 —— Hub /stream 返回空时,
      //    从 nodeStore 找 worker, 用 worker.ip + 默认 go2rtc 端口 (HTTP 1984 / RTSP 18554) 拼
      //    这是用户 ffplay rtsp://node6:8556/live/0 同一条 URL 系列
      if (!url) {
        const fallback = buildFallbackStreamUrl(props.camera)
        if (fallback) {
          url = fallback.url
          type = fallback.type
          console.warn(`[VideoCard] Hub /stream returned no usable URL, falling back to nodeStore-derived URL: ${url}`)
        }
      }

      // 再次检查摄像头是否已变化
      if (props.camera.id !== currentCameraId) return

      if (url) {
        streamUrl.value = url
        streamType.value = type
        streamWsUrl.value = ''
        // ★ 记录已加载的 camera ID 和 URL，避免重复加载
        lastLoadedCameraId = props.camera.id
        lastLoadedUrl = url
        console.log(`[VideoCard] stream ready: camera=${props.camera.id}, type=${type}, url=${url} (attempt=${attempt + 1})`)
        // P0 FIX (2026-09-11): 拿到 URL 后再做一次 stream.mp4 health check, 确认 producer 真的可用
        // (vision-taskd RTSP server 还没起时 go2rtc 也能 AddStream 成功但拉流空)
        // 简化: 仅当 type=mse-ws 时做 mp4 健康检查
        if (type === 'mse-ws') {
          const healthCheck = await fetch(url.replace(/\/ws\?/, '/api/stream.mp4?'), {
            method: 'HEAD',
            signal: AbortSignal.timeout(2000),
          }).catch(() => null)
          if (!healthCheck || !healthCheck.ok) {
            console.warn(`[VideoCard] mp4 health check failed (status=${healthCheck?.status}); will retry (attempt=${attempt + 1})`)
            url = ''
            streamUrl.value = ''
          }
        }
        if (url) return  // 成功拿到且 health check OK
      } else {
        console.warn(`[VideoCard] no usable stream URL for camera=${props.camera.id} (attempt=${attempt + 1}), response:`, result)
      }

      // 重试间隔 (最后一次不 sleep)
      if (attempt < MAX_RETRIES) {
        console.log(`[VideoCard] retrying stream URL load in ${RETRY_DELAY_MS}ms (attempt=${attempt + 1}/${MAX_RETRIES + 1})`)
        await new Promise(r => setTimeout(r, RETRY_DELAY_MS))
      }
      }  // end for
      // 全部重试用完
      streamUrl.value = ''
      streamWsUrl.value = ''
      streamLoadError.value = '流尚未就绪，已重试 3 次仍未恢复'
      console.error(`[VideoCard] stream URL load failed after ${MAX_RETRIES + 1} attempts`)
    } catch (e: any) {
      if (props.camera.id === currentCameraId) {
        console.error('[VideoCard] 获取视频流地址失败:', e)
        streamUrl.value = ''
        streamWsUrl.value = ''
        // ★ P0-FIX (2026-08-12): 把 401/5xx/网络错误暴露到 UI, 便于排查
        const code = e?.code ?? e?.originalStatus ?? 'unknown'
        const reason = e?.message || '未知错误'
        if (code === 401) {
          streamLoadError.value = '认证失败 (Token 可能过期)'
        } else if (code >= 500) {
          streamLoadError.value = `服务异常 (${code})`
        } else if (code === 0 || e?.networkError) {
          streamLoadError.value = '无法连接 Hub'
        } else {
          streamLoadError.value = `加载失败 (${code})`
        }
      }
    } finally {
      if (props.camera.id === currentCameraId) {
        streamLoadPromise = null
      }
    }
  })()

  await streamLoadPromise
}

// 处理全屏点击 - 只有有视频流时才能全屏
function handleFullscreen() {
  if (canPlay.value) {
    emit('fullscreen', props.camera)
  }
}

// 处理编辑 - 由父组件打开编辑弹窗
function handleEdit() {
  emit('edit', props.camera)
}

// 处理删除 - 通知父组件由自定义弹窗进行二次确认
function handleDelete() {
  emit('delete', props.camera)
}

// ★ 已移除: toggleYolo / toggleVlm 函数 (检测/理解切换按钮已下线)

// 视频事件处理
const playerRef = ref<InstanceType<typeof VideoPlayer> | null>(null)
const connectionState = ref<string>('idle')
const playerErrorMessage = ref<string>('')

function handleVideoPlaying() {
  videoPlaying.value = true
}

function handleVideoError(error: Error) {
  console.error('视频播放错误:', error)
  videoPlaying.value = false
}

function handleConnectionStateChange(state: string) {
  connectionState.value = state
  console.log(`[VideoCard] Connection state: ${state}`)
}

function handlePlayerErrorMessage(msg: string) {
  playerErrorMessage.value = msg
  console.log(`[VideoCard] Player error message: ${msg}`)
}

function handleVideoRecovered() {
  console.log('[VideoCard] Video recovered')
  videoPlaying.value = true
}

// 手动重连
function retryStream() {
  if (playerRef.value) {
    playerRef.value.reconnect()
  } else {
    loadStreamUrl()
  }
}

// 观察卡片可见性 (IntersectionObserver) - 用于 OSD 性能优化
// 不再直接 pause 视频：tab 切换（display:none）会触发 IntersectionObserver
// 瞬态信号，造成误判。视频的暂停/恢复由 document.visibilityState 全局控制。
let observer: IntersectionObserver | null = null

onMounted(() => {
  if (cardRef.value) {
    observer = new IntersectionObserver(
      (entries) => {
        entries.forEach((entry) => {
          isCardVisible.value = entry.isIntersecting
        })
      },
      { threshold: 0, rootMargin: '100px' }
    )
    observer.observe(cardRef.value)
  }
})

onUnmounted(() => {
  if (observer) {
    observer.disconnect()
  }
})
</script>

<template>
  <div
    ref="cardRef"
    class="video-card"
    :class="{ selected, offline: statusClass === 'offline' || statusClass === 'unconfigured' }"
  >
    <!-- 视频区域 -->
    <div class="video-area">
      <!-- 视频播放器 (有流地址时始终保持组件，用 CSS visibility 控制) -->
      <VideoPlayer
        v-if="streamUrl"
        ref="playerRef"
        :url="streamUrl"
        :type="videoTypeForPlayer"
        :autoplay="true"
        :muted="true"
        :visible="isCardVisible"
        class="video-player"
        :class="{ 'video-hidden': !isCardVisible }"
        @playing="handleVideoPlaying"
        @error="handleVideoError"
        @state-change="handleConnectionStateChange"
        @recovered="handleVideoRecovered"
        @error-message="handlePlayerErrorMessage"
      />

      <!-- 快照或占位图 (无流时，或有流但被隐藏时显示) -->
      <div v-if="!streamUrl || !isCardVisible" class="video-stream">
        <img
          v-if="camera.snapshotUrl"
          :src="camera.snapshotUrl"
          :alt="camera.name"
          class="snapshot"
        />
        <!-- 未配置或无流时的占位符 -->
        <div v-else class="video-placeholder">
          <span class="placeholder-icon">{{ streamLoadError ? '⚠️' : '📹' }}</span>
          <span class="placeholder-text">
            {{ streamLoadError
               || (!camera.workerId ? '未关联节点'
                   : (!camera.streamUrl ? '未配置流地址'
                      : '等待视频流...'))
            }}
          </span>
        </div>
      </div>

      <!-- AI 检测框叠加 -->
      <div v-if="status?.detections?.length" class="detection-overlay">
        <div
          v-for="detection in status.detections.slice(0, 5)"
          :key="detection.id"
          class="detection-box"
          :class="detection.type"
          :style="{
            left: `${detection.bbox.x}%`,
            top: `${detection.bbox.y}%`,
            width: `${detection.bbox.width}%`,
            height: `${detection.bbox.height}%`,
          }"
        >
          <span v-if="detection.type === 'person'" class="detection-label">人</span>
          <span v-else-if="detection.type === 'vehicle'" class="detection-label">车</span>
        </div>
      </div>

      <!-- 操作按钮组 (编辑|移除|全屏), hover 视频区时显示 -->
      <div class="card-actions">
        <button
          class="action-btn action-btn-edit"
          title="编辑摄像头配置"
          @click.stop="handleEdit"
        >
          <svg xmlns="http://www.w3.org/2000/svg" width="14" height="14" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round">
            <path d="M11 4H4a2 2 0 0 0-2 2v14a2 2 0 0 0 2 2h14a2 2 0 0 0 2-2v-7"></path>
            <path d="M18.5 2.5a2.121 2.121 0 0 1 3 3L12 15l-4 1 1-4 9.5-9.5z"></path>
          </svg>
        </button>
        <button
          class="action-btn action-btn-remove"
          title="从网格移除"
          @click.stop="emit('remove')"
        >
          <svg xmlns="http://www.w3.org/2000/svg" width="14" height="14" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round">
            <line x1="18" y1="6" x2="6" y2="18"></line>
            <line x1="6" y1="6" x2="18" y2="18"></line>
          </svg>
        </button>
        <button
          class="action-btn action-btn-fullscreen"
          :class="{ disabled: !canPlay }"
          :title="canPlay ? '全屏' : '请先配置摄像头'"
          @click.stop="handleFullscreen"
        >
          <svg xmlns="http://www.w3.org/2000/svg" width="14" height="14" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round">
            <polyline points="15 3 21 3 21 9"></polyline>
            <polyline points="9 21 3 21 3 15"></polyline>
            <line x1="21" y1="3" x2="14" y2="10"></line>
            <line x1="3" y1="21" x2="10" y2="14"></line>
          </svg>
        </button>
      </div>

      <!-- 连接失败时显示重试按钮 + 错误原因 -->
      <div v-if="connectionState === 'failed'" class="retry-overlay">
        <div class="retry-error-text">{{ playerErrorMessage || '连接失败，请重试' }}</div>
        <button class="retry-btn" @click.stop="retryStream">
          <svg xmlns="http://www.w3.org/2000/svg" width="20" height="20" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round">
            <polyline points="23 4 23 10 17 10"></polyline>
            <path d="M20.49 15a9 9 0 1 1-2.12-9.36L23 10"></path>
          </svg>
          <span>重试连接</span>
        </button>
      </div>

      <!-- 摄像头信息覆盖层 -->
      <div class="video-overlay">
        <div class="overlay-top">
          <span :class="['status-badge', statusClass]">
            {{ statusLabel }}
          </span>
        </div>
        <div class="overlay-bottom">
          <div class="camera-info">
            <span class="camera-name">{{ camera.name || '未命名' }}</span>
            <span v-if="camera.location" class="camera-location">{{ camera.location }}</span>
          </div>
        </div>
      </div>
    </div>

    <!-- 统计栏 -->
    <div class="stats-bar">
      <div class="stats-left">
        <!-- 连接状态指示器 -->
        <span
          v-if="connectionState && connectionState !== 'idle'"
          class="connection-indicator"
          :class="connectionState"
          :title="connectionStateText"
        >
          <span class="indicator-dot"></span>
          <span class="indicator-text">{{ connectionStateText }}</span>
        </span>
        <span v-if="detectionStats?.person" class="stat-badge person">
          {{ detectionStats.person }}人
        </span>
        <span v-if="detectionStats?.vehicle" class="stat-badge vehicle">
          {{ detectionStats.vehicle }}
        </span>
        <span v-if="detectionStats?.object" class="stat-badge object">
          {{ detectionStats.object }}
        </span>
        <span v-if="status?.detections?.some(d => d.type === 'abandoned')" class="stat-badge alert">
          ⚠️
        </span>
      </div>
    </div>

    <!-- ★ 已移除: 操作反馈信息 (切换 YOLO/VLM 按钮已下线) -->
  </div>
</template>

<style scoped lang="scss">
// 连接状态指示器
.connection-indicator {
  display: inline-flex;
  align-items: center;
  gap: 4px;
  padding: 2px 6px;
  font-size: 0.65rem;
  border-radius: 4px;
  background: rgba(0, 0, 0, 0.3);

  .indicator-dot {
    width: 6px;
    height: 6px;
    border-radius: 50%;
  }

  &.connected {
    color: var(--success);
    .indicator-dot {
      background: var(--success);
      box-shadow: 0 0 4px var(--success);
    }
  }

  &.connecting, &.reconnecting {
    color: var(--warning);
    .indicator-dot {
      background: var(--warning);
      animation: pulse 1s infinite;
    }
  }

  &.stalled {
    color: #f59e0b;
    .indicator-dot {
      background: #f59e0b;
      animation: pulse 2s infinite;
    }
  }

  &.failed, &.released {
    color: var(--error);
    .indicator-dot {
      background: var(--error);
    }
  }

  &.idle {
    color: #6b7280;
    .indicator-dot {
      background: #6b7280;
    }
  }
}

@keyframes pulse {
  0%, 100% { opacity: 1; }
  50% { opacity: 0.4; }
}

// 视频网格 - 每个格子保持 16:9 比例，自动 wrap，避免黑边
.video-grid {
  display: grid;
  gap: 12px;
  flex: 1;
  min-width: 0;
  min-height: 0;
  align-content: start;

  // grid-1: 单个视频占满整个区域
  &.grid-1 { grid-template-columns: 1fr; }
  // grid-4: 2x2 网格，每个格子保持 16:9
  &.grid-4 { grid-template-columns: repeat(2, 1fr); grid-auto-rows: 1fr; }
  // grid-9: 3x3 网格
  &.grid-9 { grid-template-columns: repeat(3, 1fr); grid-auto-rows: 1fr; }
  // grid-16: 4x4 网格
  &.grid-16 { grid-template-columns: repeat(4, 1fr); grid-auto-rows: 1fr; }
}

// 视频卡片 - 内部视频用 cover 填满，但卡片高度由 grid auto-row 决定
.video-card {
  aspect-ratio: 16 / 9;
  display: flex;
  flex-direction: column;
  background: var(--bg-card);
  border: 1px solid var(--border-subtle);
  border-radius: var(--radius-lg);
  overflow: hidden;
  transition: all 0.2s ease;
  cursor: pointer;
  min-height: 0;
  max-height: 100%;

  &:hover {
    border-color: var(--primary-500);
    transform: translateY(-2px);
    box-shadow: 0 4px 16px rgba(0, 0, 0, 0.25);
  }

  &.selected {
    border-color: var(--primary);
    box-shadow: 0 0 20px rgba(99, 102, 241, 0.3);
  }

  &.offline {
    .video-area {
      background: linear-gradient(135deg, #1a1a2e 0%, #0a0a1a 100%);
    }
  }
}

// 视频区域 - 用 flex 撑满 video-card 剩余空间，让 grid cell 完全填满
.video-area {
  position: relative;
  flex: 1;
  min-height: 0;
  background: linear-gradient(135deg, #1a1a2e 0%, #16213e 100%);
  overflow: hidden;
}

.video-stream,
.video-player,
.video-placeholder {
  position: absolute;
  inset: 0;
  width: 100%;
  height: 100%;
}

.video-stream {
  width: 100%;
  height: 100%;

  .snapshot {
    width: 100%;
    height: 100%;
    object-fit: cover;
  }
}

.video-player {
  width: 100%;
  height: 100%;

  &.video-hidden {
    visibility: hidden;
    position: absolute;
    pointer-events: none;
  }
}

.video-placeholder {
  width: 100%;
  height: 100%;
  display: flex;
  flex-direction: column;
  align-items: center;
  justify-content: center;
  gap: 8px;

  .placeholder-icon {
    font-size: 48px;
    opacity: 0.3;
  }

  .placeholder-text {
    font-size: 0.85rem;
    color: #666;
  }
}

// 检测框叠加层
.detection-overlay {
  position: absolute;
  inset: 0;
  pointer-events: none;
}

.detection-box {
  position: absolute;
  border: 2px solid;
  border-radius: 4px;
  transition: all 0.1s;

  &.person {
    border-color: var(--error);
    background: rgba(239, 68, 68, 0.2);
  }

  &.vehicle {
    border-color: var(--accent);
    background: rgba(6, 182, 212, 0.2);
  }

  &.object {
    border-color: var(--warning);
    background: rgba(245, 158, 11, 0.2);
  }

  &.abandoned {
    border-color: var(--error);
    border-style: dashed;
    background: rgba(239, 68, 68, 0.3);
  }
}

.detection-label {
  position: absolute;
  top: -18px;
  left: 0;
  padding: 1px 6px;
  background: inherit;
  border-radius: 4px;
  font-size: 0.65rem;
  font-weight: 600;
  color: white;
}

// 操作按钮组 (编辑|删除|全屏)
.card-actions {
  position: absolute;
  top: 8px;
  right: 8px;
  display: flex;
  gap: 4px;
  z-index: 10;
  opacity: 0;
  transition: opacity 0.2s;
}

.video-card:hover .card-actions {
  opacity: 1;
}

// 连接失败重试覆盖层
.retry-overlay {
  position: absolute;
  inset: 0;
  display: flex;
  flex-direction: column;
  align-items: center;
  justify-content: center;
  gap: 12px;
  background: rgba(0, 0, 0, 0.7);
  z-index: 15;

  .retry-error-text {
    color: rgba(255, 255, 255, 0.85);
    font-size: 0.8rem;
    text-align: center;
    max-width: 80%;
    word-break: break-word;
    line-height: 1.4;
  }

  .retry-btn {
    display: flex;
    flex-direction: column;
    align-items: center;
    gap: 8px;
    padding: 16px 24px;
    background: rgba(239, 68, 68, 0.2);
    border: 1px solid var(--error);
    border-radius: 8px;
    color: white;
    font-size: 0.9rem;
    cursor: pointer;
    transition: all 0.2s;

    &:hover {
      background: rgba(239, 68, 68, 0.3);
      transform: scale(1.05);
    }

    svg {
      color: var(--error);
    }
  }
}

.action-btn {
  width: 28px;
  height: 28px;
  display: flex;
  align-items: center;
  justify-content: center;
  background: rgba(0, 0, 0, 0.65);
  border: none;
  border-radius: 4px;
  color: white;
  cursor: pointer;
  transition: background-color 0.15s, transform 0.15s;
  backdrop-filter: blur(4px);

  &:hover:not(.disabled) {
    transform: scale(1.08);
  }
}

.action-btn-edit:hover {
  background: rgba(59, 130, 246, 0.85);
}

.action-btn-delete:hover,
.action-btn-remove:hover {
  background: rgba(239, 68, 68, 0.85);
}

.action-btn-fullscreen:hover {
  background: rgba(0, 0, 0, 0.85);
}

.action-btn.disabled {
  opacity: 0.4;
  cursor: not-allowed;
}

.action-btn svg {
  width: 14px;
  height: 14px;
}

// 视频覆盖层
.video-overlay {
  position: absolute;
  inset: 0;
  display: flex;
  flex-direction: column;
  justify-content: space-between;
  background: linear-gradient(
    180deg,
    rgba(0, 0, 0, 0.6) 0%,
    transparent 30%,
    transparent 70%,
    rgba(0, 0, 0, 0.8) 100%
  );
  padding: 8px;
  pointer-events: none;
}

.overlay-top {
  display: flex;
  justify-content: flex-start;
}

.overlay-bottom {
  display: flex;
  justify-content: space-between;
  align-items: flex-end;
}

.camera-info {
  display: flex;
  flex-direction: column;
  gap: 2px;
}

.camera-name {
  font-size: 0.9rem;
  font-weight: 600;
  color: white;
}

.camera-location {
  font-size: 0.75rem;
  color: rgba(255, 255, 255, 0.7);
}

// 状态徽章
.status-badge {
  padding: 4px 10px;
  border-radius: 10px;
  font-size: 0.7rem;
  font-weight: 600;
  color: white;

  &.online {
    background: rgba(16, 185, 129, 0.9);
  }

  &.offline {
    background: rgba(239, 68, 68, 0.9);
  }

  &.error {
    background: rgba(245, 158, 11, 0.9);
  }

  &.unconfigured {
    background: rgba(100, 116, 139, 0.9);
  }

  &.starting {
    background: rgba(245, 158, 11, 0.9);
  }
}

// 统计栏
.stats-bar {
  display: flex;
  justify-content: space-between;
  align-items: center;
  padding: 6px 10px;
  min-height: 32px;
  background: var(--bg-secondary);
  border-top: 1px solid var(--border);
  font-size: 11px;
}

.stats-left {
  display: flex;
  gap: 6px;
}

.stat-badge {
  padding: 3px 8px;
  border-radius: 6px;
  font-size: 0.7rem;
  font-weight: 600;

  &.person {
    background: rgba(239, 68, 68, 0.15);
    color: var(--error);
  }

  &.vehicle {
    background: rgba(6, 182, 212, 0.15);
    color: var(--accent);
  }

  &.object {
    background: rgba(245, 158, 11, 0.15);
    color: var(--warning);
  }

  &.alert {
    background: rgba(239, 68, 68, 0.15);
    color: var(--error);
  }
}
</style>
