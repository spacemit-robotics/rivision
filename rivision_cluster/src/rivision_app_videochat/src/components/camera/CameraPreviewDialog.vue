<script setup lang="ts">
/**
 * CameraPreviewDialog.vue - 摄像头实时预览弹窗
 *
 * 设计:
 *   - 单摄像头, 大尺寸 Modal (90vw x 80vh)
 *   - 协议优先级 (按 web VideoCard.vue 验证过的顺序):
 *     1. ws-mse-fmp4 (ws_url)            - 唯一浏览器可播 live, 经 nginx /go2rtc/.../ws 升级到 WS
 *     2. HTTP-fMP4  (http_fmp4_url)      - 浏览器原生硬伤, fallback
 *     3. HTTP-FLV  (http_url/streams.flv) - 需 flv.js, 暂用 video.src 测试
 *     4. HLS       (hls_url)             - 需 hls.js, 暂用 video.src 测试
 *     5. fallback buildFallbackStreamUrl: ws://{ip}:1984 直连 worker go2rtc
 *   - 3 次重试: 覆盖 worker reconcileLoop 30s 自愈窗口
 *   - 复用 web 端移植过来的 VideoPlayer 组件 (支持 auto/hls/flv/mse-ws 四种 type)
 *   - 错误兜底: 提示用户去编辑页选 Worker
 *
 * 2026-10-14 P3: 视频知识智能助手
 * 2026-10-14 P4: 借鉴 web VideoCard.vue 兜底机制 (buildFallbackStreamUrl + 3 次重试)
 * 2026-10-14 P5: 移植 web 端 VideoPlayer.vue + useMseWsStream.ts
 *                修复 "video.src = http://.../ws?src=..." 浏览器当 HTTP 资源加载
 *                导致的 400 + No MIME 错误 (useMseWsStream 会用 new WebSocket + MediaSource
 *                真正走 WS upgrade, 浏览器把 ws_url 视为 WS 协议)
 * 2026-10-14 P6: 协议显示改为摄像头接入协议 (RTSP/ONVIF/GB28181) 而非传输层协议
 */
import { ref, computed, onUnmounted, watch } from 'vue'
import Modal from '@/components/ui/Modal.vue'
import Button from '@/components/ui/Button.vue'
import VideoPlayer from '@/components/live/VideoPlayer.vue'
import { camerasApi, type CameraInfo } from '@/api/cameras'
import { nodesApi, type NodeInfo } from '@/api/nodes'

interface Props {
  modelValue: boolean
  camera: CameraInfo | null
}

const props = defineProps<Props>()
const emit = defineEmits<{
  (e: 'update:modelValue', v: boolean): void
  (e: 'edit', camera: CameraInfo): void
}>()

// ====== 状态 ======
const loading = ref(false)
const error = ref<string | null>(null)
const retryCount = ref(0)

// 与 web VideoPlayer 协议类型对齐
export type StreamType = 'auto' | 'hls' | 'flv' | 'mse-ws'

const streamInfo = ref<{
  rtsp_url?: string
  source_url?: string
  status?: string
  http_fmp4_url?: string
  http_url?: string
  hls_url?: string
  ws_url?: string
  webrtc_url?: string
  streams?: {
    mp4?: string
    flv?: string
    m3u8?: string
    mjpeg?: string
    ws?: string
  }
  worker_host?: string
  go2rtc_port?: number
} | null>(null)

/** 选中的协议 + URL (最终给 VideoPlayer) */
const selectedUrl = ref('')
const selectedType = ref<StreamType>('auto')
const selectedFromFallback = ref(false)

// P5: worker 节点缓存 (用于 fallback 兜底拼流 URL)
const workerCache = ref<NodeInfo[]>([])

async function loadWorkerCache() {
  try {
    const res = await nodesApi.getNodes({ type: 'worker' })
    workerCache.value = res.nodes || []
  } catch {
    workerCache.value = []
  }
}

// ====== 加载流信息 ======
const MAX_RETRIES = 3
const RETRY_DELAY_MS = 2000

async function loadStream() {
  if (!props.camera) return
  loading.value = true
  error.value = null
  retryCount.value = 0
  selectedUrl.value = ''
  selectedFromFallback.value = false

  // 确保 worker 缓存就绪
  if (workerCache.value.length === 0) {
    loadWorkerCache()
  }

  // P4: 3 次重试 (覆盖 worker reconcileLoop 30s 自愈窗口)
  let info: any = null
  let lastErr: any = null
  for (let attempt = 0; attempt <= MAX_RETRIES; attempt++) {
    try {
      info = await camerasApi.getStreamUrl(props.camera.id)
      if (info) {
        // 拿到完整 URL → 跳出重试
        if (
          info.http_fmp4_url ||
          info.hls_url ||
          info.ws_url ||
          info.streams?.mp4 ||
          info.streams?.m3u8 ||
          info.streams?.ws
        ) {
          break
        }
        // rtsp_only: 大概率 hub DB 还没写 cam.NodeID (老数据/未触发 AutoDispatch)
        // 继续重试, 给 worker 心跳 + AutoDispatch 一点时间
      }
    } catch (e: any) {
      lastErr = e
    }
    retryCount.value = attempt + 1
    if (attempt < MAX_RETRIES) {
      await new Promise((r) => setTimeout(r, RETRY_DELAY_MS))
    }
  }

  if (!info) {
    error.value = lastErr?.response?.data?.error || lastErr?.message || '加载流信息失败'
    loading.value = false
    return
  }

  streamInfo.value = info

  // P5: 按 web VideoCard 协议优先级选最合适的浏览器流 URL + type
  const picked = pickBestStream(info)
  if (picked) {
    selectedUrl.value = picked.url
    selectedType.value = picked.type
  } else if (info.status === 'rtsp_only' && props.camera.node_id) {
    // P4: 兜底 — hub 返回 rtsp_only, 直连 worker go2rtc
    const fallback = buildFallbackStreamUrl(props.camera)
    if (fallback) {
      selectedUrl.value = fallback.url
      selectedType.value = fallback.type
      selectedFromFallback.value = true
      error.value = `Hub 未返回可播放 URL (rtsp_only), 已使用兜底直连 worker go2rtc: ${fallback.url}`
    } else {
      error.value = `摄像头未分配 Worker, 无法播放. 请在管理页编辑该摄像头并选择 Worker.`
    }
  } else {
    if (!error.value) {
      error.value = `无可用流 URL (后端 status: ${info.status || 'unknown'}). 摄像头可能未分配 Worker.`
    }
  }

  loading.value = false
}

/**
 * P5: 按 web VideoCard 协议优先级选最合适的浏览器流 URL + type.
 * 协议优先级 (与 web LiveView.vue:loadFullscreenStream 一致):
 *   1. ws-mse-fmp4 (ws_url)            - 唯一浏览器可播 live 协议 (WebSocket + MediaSource)
 *   2. http-fmp4   (http_fmp4_url)     - 浏览器原生硬伤, 仅 fallback
 *   3. http-flv    (http_url)          - 需 flv.js (VideoPlayer 已集成)
 *   4. hls         (hls_url)           - 需 hls.js (VideoPlayer 已集成)
 *
 * 重要: ws_url 是 http://.../go2rtc/.../ws? 格式, **不是** ws:// 协议
 *   - 不能直接 video.src (会 400 + No MIME)
 *   - 必须传给 VideoPlayer type='mse-ws', 它会用 new WebSocket + MediaSource 处理
 *   - 浏览器向 nginx 发 WS Upgrade 请求, nginx 会自动转给 worker go2rtc
 */
function pickBestStream(info: any): { url: string; type: StreamType } | null {
  if (!info) return null
  // 1. ws-mse-fmp4 — 唯一浏览器可播 live 协议
  if (info.ws_url || info.streams?.ws) {
    return { url: info.ws_url || info.streams.ws, type: 'mse-ws' }
  }
  // 2. http-fmp4 — 浏览器原生硬伤, 仅 fallback
  if (info.streams?.mp4) {
    return { url: info.streams.mp4, type: 'auto' }
  }
  if (info.http_fmp4_url) {
    return { url: info.http_fmp4_url, type: 'auto' }
  }
  // 3. http-flv — 需 flv.js (VideoPlayer 内置)
  if (info.streams?.flv) {
    return { url: info.streams.flv, type: 'flv' }
  }
  if (info.http_url) {
    return { url: info.http_url, type: 'flv' }
  }
  // 4. hls — 需 hls.js (VideoPlayer 内置)
  if (info.streams?.m3u8) {
    return { url: info.streams.m3u8, type: 'hls' }
  }
  if (info.hls_url) {
    return { url: info.hls_url, type: 'hls' }
  }
  return null
}

/**
 * P4: 兜底流 URL 构造 (借鉴 web VideoCard.vue:152-180).
 * 当 hub /stream 返回 rtsp_only (通常因为 cam.NodeID 为空) 时,
 * 用 camera.workerId 在 worker 缓存中查 IP, 直连 worker go2rtc 的 1984 端口.
 *
 * 返回 ws://{ip}:1984/api/ws?src=... 真实 WS URL, 给 VideoPlayer type='mse-ws'
 * 处理 (useMseWsStream 会用 new WebSocket + MediaSource 真正走 WS 协议).
 *
 * 浏览器到 worker 的网络必须可达 (同子网), 如果 worker 在 NAT 后会失败.
 */
function buildFallbackStreamUrl(camera: CameraInfo): { url: string; type: StreamType } | null {
  if (!camera.node_id || !camera.id) return null
  const node = workerCache.value.find((n) => n.id === camera.node_id)
  if (!node?.ip) return null
  const streamID = camera.id  // worker_app HandleReceive 注册到 go2rtc 的 key 就是 cameraID
  const encoded = encodeURIComponent(streamID)
  const httpPort = 1984  // go2rtc 默认 HTTP API 端口 (worker_app.yaml relay.api_port)
  return {
    url: `ws://${node.ip}:${httpPort}/api/ws?src=${encoded}`,
    type: 'mse-ws',
  }
}

/** 当前摄像头接入协议 (源协议: RTSP/ONVIF/GB28181, 用户视角的关键信息) */
const currentProtocol = computed(() => {
  // P6-FIX: 显示摄像头接入协议 (camera.protocol), 不显示传输层协议 (MSE/FLV/HLS)
  // 原因: 用户关心的是摄像头用哪种协议接入 (RTSP/ONVIF/GB28181), 不是 go2rtc 中间件走什么协议
  const src = props.camera?.protocol || ''
  const srcMap: Record<string, string> = {
    rtsp: 'RTSP',
    onvif: 'ONVIF',
    gb28181: 'GB28181',
  }
  if (src && srcMap[src.toLowerCase()]) return srcMap[src.toLowerCase()]
  if (src) return src.toUpperCase()
  return 'RTSP' // 默认
})

/** 当前播放的 src */
const currentStreamSrc = computed(() => selectedUrl.value)

// P5: 监听 VideoPlayer 错误 → 显示到 overlay
const playerError = ref<string | null>(null)
function onPlayerError(msg: string) {
  playerError.value = msg
}

/** 显示在 overlay 的错误 (loadStream 阶段的 error 优先, player 实时错误次之) */
const displayError = computed(() => error.value || playerError.value)

/**
 * P4: "前往编辑" 按钮 — 当摄像头未分配 Worker 时, 让用户直接跳到编辑页选 worker
 * (此处仅 emit, 实际跳转由父组件 CameraManageView 处理)
 */
function onGoEdit() {
  if (props.camera) emit('edit', props.camera)
}

function onClose() {
  emit('update:modelValue', false)
}

function onRefresh() {
  playerError.value = null
  loadStream()
}

// ====== 生命周期 ======
watch(
  () => [props.modelValue, props.camera],
  ([open, cam]) => {
    if (open && cam) {
      loadStream()
    } else if (!open) {
      // 关闭: 清空状态
      streamInfo.value = null
      error.value = null
      playerError.value = null
      selectedUrl.value = ''
    }
  },
  { immediate: true }
)

onUnmounted(() => {
  selectedUrl.value = ''
})
</script>

<template>
  <Modal
    :model-value="modelValue"
    :title="`📹 预览: ${camera?.name || ''}`"
    width="900px"
    @update:model-value="(v: boolean) => emit('update:modelValue', v)"
  >
    <div class="cam-preview">
      <!-- 视频区 -->
      <div class="cam-preview__video-wrap">
        <!-- P5: 改用 VideoPlayer 替代原生 video, 真正支持 ws:// 协议 + flv/hls/mse-ws -->
        <VideoPlayer
          v-if="selectedUrl"
          :url="selectedUrl"
          :type="selectedType"
          :autoplay="true"
          :muted="true"
          :visible="true"
          @error-message="onPlayerError"
        />

        <!-- 加载中 (P4: 显示重试进度, 覆盖 worker reconcileLoop 30s 自愈窗口) -->
        <div v-if="loading" class="cam-preview__overlay">
          <div class="cam-preview__spinner"></div>
          <p>加载视频流…</p>
          <p v-if="retryCount > 0" class="cam-preview__retry-hint">
            🔄 重试中 ({{ retryCount }}/{{ MAX_RETRIES }}) · 等待 worker 端 stream 自愈
          </p>
        </div>

        <!-- 错误 (P4: 明确错误 + "前往编辑" 引导, 当未分配 worker 时尤其有用) -->
        <div v-else-if="displayError && !selectedUrl" class="cam-preview__overlay cam-preview__overlay--error">
          <p class="cam-preview__error-icon">⚠️</p>
          <p class="cam-preview__error-msg">{{ displayError }}</p>
          <div class="cam-preview__error-actions">
            <Button size="small" @click="onRefresh">🔄 重试</Button>
            <!-- P4: 当 status=rtsp_only 或未分配 worker 时, 引导用户去编辑选 worker -->
            <Button
              v-if="camera && (!camera.node_id || streamInfo?.status === 'rtsp_only')"
              size="small"
              variant="primary"
              @click="onGoEdit"
            >✏️ 前往编辑 (分配 Worker)</Button>
          </div>
        </div>

        <!-- 玩家实时错误 (有 selectedUrl 但播放失败, e.g. WS 拒接) -->
        <div v-else-if="displayError && selectedUrl" class="cam-preview__overlay cam-preview__overlay--error cam-preview__overlay--top">
          <p class="cam-preview__error-msg">⚠️ {{ displayError }}</p>
          <div class="cam-preview__error-actions">
            <Button size="small" @click="onRefresh">🔄 重试</Button>
          </div>
        </div>
      </div>

      <!-- 信息条 -->
      <div class="cam-preview__info">
        <div class="cam-preview__info-row">
          <span class="cam-preview__info-label">📡 协议:</span>
          <span class="cam-preview__info-value">{{ currentProtocol }}</span>
        </div>
        <div v-if="streamInfo?.worker_host" class="cam-preview__info-row">
          <span class="cam-preview__info-label">🖥️ Worker:</span>
          <span class="cam-preview__info-value">{{ streamInfo.worker_host }}:{{ streamInfo.go2rtc_port || 1984 }}</span>
        </div>
        <div v-if="streamInfo?.source_url" class="cam-preview__info-row">
          <span class="cam-preview__info-label">🔗 源 URL:</span>
          <code class="cam-preview__info-value cam-preview__info-value--code">{{ streamInfo.source_url }}</code>
        </div>
        <div v-if="currentStreamSrc" class="cam-preview__info-row">
          <span class="cam-preview__info-label">🎬 播放 URL:</span>
          <code class="cam-preview__info-value cam-preview__info-value--code">{{ currentStreamSrc }}</code>
        </div>
      </div>
    </div>

    <template #footer>
      <Button variant="ghost" @click="onClose">关闭</Button>
      <Button :disabled="loading" @click="onRefresh">🔄 刷新</Button>
    </template>
  </Modal>
</template>

<style scoped lang="scss">
.cam-preview {
  display: flex;
  flex-direction: column;
  gap: 12px;
}

.cam-preview__video-wrap {
  position: relative;
  width: 100%;
  aspect-ratio: 16 / 9;
  background: #000;
  border-radius: var(--radius-sm);
  overflow: hidden;
}

.cam-preview__overlay {
  position: absolute;
  inset: 0;
  display: flex;
  flex-direction: column;
  align-items: center;
  justify-content: center;
  gap: 12px;
  background: rgba(0, 0, 0, 0.7);
  color: #fff;
  text-align: center;
  padding: 20px;

  &--error {
    background: rgba(220, 38, 38, 0.85);
  }

  // P5: 玩家错误时只覆盖视频上方, 不完全遮挡视频画面
  &--top {
    top: 0;
    bottom: auto;
    background: rgba(220, 38, 38, 0.9);
    flex-direction: row;
    gap: 16px;
    padding: 8px 12px;
    border-radius: 0 0 var(--radius-sm) var(--radius-sm);
    justify-content: space-between;
  }
}

.cam-preview__error-icon {
  font-size: 32px;
  margin: 0;
}

.cam-preview__error-msg {
  font-size: 14px;
  margin: 0;
  max-width: 600px;
  word-break: break-all;
}

.cam-preview__error-actions {
  display: flex;
  gap: 8px;
  flex-wrap: wrap;
  justify-content: center;
}

.cam-preview__spinner {
  width: 36px;
  height: 36px;
  border: 3px solid rgba(255, 255, 255, 0.3);
  border-top-color: #fff;
  border-radius: 50%;
  animation: cam-spin 1s linear infinite;
}

@keyframes cam-spin {
  to { transform: rotate(360deg); }
}

.cam-preview__retry-hint {
  font-size: 12px;
  opacity: 0.85;
  margin: 0;
}

.cam-preview__info {
  display: flex;
  flex-direction: column;
  gap: 4px;
  font-size: 13px;
  padding: 8px 0;
}

.cam-preview__info-row {
  display: flex;
  gap: 8px;
  align-items: baseline;
}

.cam-preview__info-label {
  flex-shrink: 0;
  opacity: 0.7;
  min-width: 80px;
}

.cam-preview__info-value {
  flex: 1;
  word-break: break-all;

  &--code {
    font-family: var(--font-mono, monospace);
    font-size: 12px;
    background: rgba(0, 0, 0, 0.04);
    padding: 2px 6px;
    border-radius: 4px;
  }
}
</style>
