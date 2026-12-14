<script setup lang="ts">
/**
 * VideoCard - 视频卡片组件 (v2)
 *
 * 借鉴 videodb-chat/ChatVideo.vue 的范式:
 *  1. status 状态机: progress → success | error
 *  2. LoadingMessage 状态条: 显示 agent_name + status_message
 *  3. 骨架屏: progress 状态显示 pulse 动画占位
 *  4. 全屏/内嵌播放: 主操作区
 *  5. 真实 Action: 播放/下载/复制/导出 (而非 console.log)
 *
 * 与原 VideoClipList 差异:
 *  - 卡片式而非网格式, 适合"单条"视频强调展示
 *  - 包含完整状态机 + 骨架屏
 *  - Action 真实化 (复用 store.handlePluginAction)
 *
 * 触发场景:
 *  - search_results 卡片 (1 个 clip 突出显示时, 替代整网格)
 *  - video_edited 事件 (主显示)
 *  - media_clip 单独展示
 */
import { computed, ref } from 'vue'
import type { VideoClip, VideoEditedPayload } from '@/types/plugin'
import Button from '@/components/ui/Button.vue'
import Empty from '@/components/ui/Empty.vue'
import Loading from '@/components/ui/Loading.vue'
import StreamPlayer from './StreamPlayer.vue'

interface Props {
  plugin: any  // 兼容 VideoEditedPayload | SearchResultsPayload | MediaClipPayload
  compact?: boolean
  isLastConv?: boolean
}

const props = withDefaults(defineProps<Props>(), {
  compact: false,
  isLastConv: false,
})

const emit = defineEmits<{
  (e: 'action', action: { type: string; payload: any }): void
  (e: 'error', error: any): void
}>()

// 状态: 优先用 plugin.status, 兜底 'success'
const status = computed(() => props.plugin?.status || 'success')
const statusMessage = computed(() => props.plugin?.status_message || '')
const agentName = computed(() => props.plugin?.agent_name || '')

// 解析视频源 (兼容多种 payload 格式)
const videoData = computed(() => {
  // 格式 1: VideoEditedPayload { type: 'video_edited', url, ... }
  if (props.plugin?.url) {
    return {
      stream_url: props.plugin.url,
      thumbnail_url: props.plugin.thumbnail_url,
      title: props.plugin.title || '视频',
      duration: props.plugin.duration,
    }
  }
  // 格式 2: VideoClip (search_results 的首个)
  if (props.plugin?.results && Array.isArray(props.plugin.results) && props.plugin.results.length === 1) {
    const c = props.plugin.results[0]
    return {
      stream_url: c.video_url,
      thumbnail_url: c.thumbnail_url,
      title: c.description || c.camera_name || '视频',
      duration: c.end_time && c.start_time ? c.end_time - c.start_time : undefined,
    }
  }
  // 格式 3: 直接传 VideoClip 对象
  if (props.plugin?.video_url || props.plugin?.stream_url) {
    return {
      stream_url: props.plugin.video_url || props.plugin.stream_url,
      thumbnail_url: props.plugin.thumbnail_url,
      title: props.plugin.title || props.plugin.description || '视频',
      duration: props.plugin.duration,
    }
  }
  return null
})

// 智能流类型识别: 根据 URL 后缀判断协议
const streamType = computed<'auto' | 'hls' | 'flv' | 'mse-ws'>(() => {
  const url = videoData.value?.stream_url || ''
  if (url.includes('.m3u8')) return 'hls'
  if (url.includes('.flv')) return 'flv'
  if (url.startsWith('ws://') || url.startsWith('wss://')) return 'mse-ws'
  return 'auto'
})

// 内嵌播放器展开
const showPlayer = ref(false)

// ★ P0 FIX (2026-11-06, bug #thumbnail-blank-box):
//   缩略图加载失败标记. 旧实现只藏 <img>, 容器 (aspect-ratio 16/9 + 黑底)
//   留下纯色空白 ⇒ 无信息的故障表现. 现在渲染占位图标.
const thumbFailed = ref(false)
const onThumbError = (e: Event) => {
  thumbFailed.value = true
  const el = e.target as HTMLImageElement
  el.style.display = 'none'
}

// 格式化时长
const formatDuration = (seconds: number | undefined): string => {
  if (!seconds || seconds <= 0) return ''
  const m = Math.floor(seconds / 60)
  const s = Math.round(seconds % 60)
  return `${m}:${s.toString().padStart(2, '0')}`
}

// 真实 Action: 播放
const onPlay = () => {
  if (!videoData.value?.stream_url) {
    emit('error', { code: 'no_stream_url', message: '视频源不可用' })
    return
  }
  showPlayer.value = !showPlayer.value
}

// 真实 Action: 复制链接
const onCopyLink = async () => {
  const url = videoData.value?.stream_url
  if (!url) return
  try {
    await navigator.clipboard.writeText(url)
    emit('action', { type: 'copy_link', payload: { url } })
  } catch (e) {
    emit('error', { code: 'clipboard_failed', message: '复制失败, 请手动复制: ' + url })
  }
}

// 真实 Action: 下载
const onDownload = () => {
  if (!videoData.value?.stream_url) return
  // 浏览器原生下载: 创建一个临时 a 标签
  const a = document.createElement('a')
  a.href = videoData.value.stream_url
  a.download = (videoData.value.title || 'video') + '.mp4'
  a.target = '_blank'
  document.body.appendChild(a)
  a.click()
  document.body.removeChild(a)
  emit('action', { type: 'download_video', payload: { url: videoData.value.stream_url, title: videoData.value.title } })
}

// 真实 Action: 导出片段 (向后端请求封装好的 MP4)
const onExport = () => {
  if (!videoData.value?.stream_url) return
  // 复用 handlePluginAction 透传, 让 ChatView/store 决定如何处理
  emit('action', { type: 'export_clip', payload: {
    url: videoData.value.stream_url,
    title: videoData.value.title,
    duration: videoData.value.duration,
  } })
}

// 错误重试
const onRetry = () => {
  emit('action', { type: 'retry_load', payload: { plugin_type: props.plugin?.type } })
}
</script>

<template>
  <div class="video-card" :class="{ 'video-card--compact': compact }">
    <!-- 1) Loading / Status 状态条 (Agent 视角) -->
    <div
      v-if="status === 'progress' || status === 'error'"
      class="video-card__status"
      :class="`video-card__status--${status}`"
    >
      <Loading v-if="status === 'progress'" size="small" />
      <span v-else class="video-card__status-icon">⚠</span>
      <div class="video-card__status-body">
        <div v-if="agentName" class="video-card__status-agent">
          🤖 @{{ agentName }}
        </div>
        <div class="video-card__status-msg">
          {{ statusMessage || (status === 'progress' ? '正在加载视频...' : '加载失败') }}
        </div>
      </div>
      <button
        v-if="status === 'error'"
        class="video-card__retry"
        @click="onRetry"
      >
        🔄 重试
      </button>
    </div>

    <!-- 2) 骨架屏: progress 状态下显示 -->
    <div v-if="status === 'progress'" class="video-card__skeleton">
      <div class="video-card__skeleton-thumb"></div>
      <div class="video-card__skeleton-lines">
        <div class="video-card__skeleton-line video-card__skeleton-line--w60"></div>
        <div class="video-card__skeleton-line video-card__skeleton-line--w40"></div>
        <div class="video-card__skeleton-line video-card__skeleton-line--w80"></div>
      </div>
    </div>

    <!-- 3) 主内容: success 状态 -->
    <template v-else-if="status === 'success'">
      <!-- 空态: 无视频源 -->
      <Empty v-if="!videoData" height="120px" description="暂无视频数据" />

      <!-- 视频卡片主体 -->
      <div v-else class="video-card__body">
        <!-- 缩略图 / 播放区 -->
        <div class="video-card__player-area">
          <!-- 缩略图 (默认) -->
          <div v-if="!showPlayer" class="video-card__thumb" @click="onPlay">
            <img
              v-if="videoData.thumbnail_url && !thumbFailed"
              :src="videoData.thumbnail_url"
              :alt="videoData.title"
              @error="onThumbError"
            />
            <!-- ★ P0 FIX (2026-11-06, bug #thumbnail-blank-box):
                 缩略图加载失败 ⇒ 显示占位, 不再留下纯色空白矩形. -->
            <div v-else-if="videoData.thumbnail_url && thumbFailed" class="video-card__thumb-placeholder">
              <span>🎬</span>
            </div>
            <div v-else class="video-card__thumb-placeholder">
              <span>🎬</span>
            </div>
            <div v-if="videoData.duration" class="video-card__duration">
              ⏱ {{ formatDuration(videoData.duration) }}
            </div>
            <div class="video-card__play-overlay">
              <div class="video-card__play-btn">▶</div>
            </div>
          </div>

          <!-- 内嵌播放器 (使用 StreamPlayer: 全屏/重连/状态机) -->
          <StreamPlayer
            v-else-if="videoData.stream_url"
            :url="videoData.stream_url"
            :type="streamType"
            :autoplay="true"
            :muted="true"
            class="video-card__player"
            @error="(e) => emit('error', { code: 'playback_failed', message: e?.message || '视频播放失败' })"
          />
        </div>

        <!-- 信息区 -->
        <div class="video-card__info">
          <div class="video-card__title">{{ videoData.title }}</div>
          <div v-if="videoData.duration" class="video-card__meta">
            ⏱ 时长 {{ formatDuration(videoData.duration) }}
          </div>
        </div>

        <!-- 操作栏 (真实 Action) -->
        <div class="video-card__actions">
          <Button
            v-if="videoData.stream_url"
            variant="primary"
            size="small"
            @click="onPlay"
          >
            {{ showPlayer ? '⏸ 收起' : '▶ 播放' }}
          </Button>
          <Button
            v-if="videoData.stream_url"
            variant="ghost"
            size="small"
            @click="onDownload"
          >
            ⬇ 下载
          </Button>
          <Button
            v-if="videoData.stream_url"
            variant="ghost"
            size="small"
            @click="onExport"
          >
            📤 导出
          </Button>
          <Button
            v-if="videoData.stream_url"
            variant="ghost"
            size="small"
            @click="onCopyLink"
          >
            🔗 复制链接
          </Button>
        </div>
      </div>
    </template>

    <!-- 4) 错误状态 (无重试按钮时) -->
    <div v-else-if="status === 'error' && !statusMessage" class="video-card__error-state">
      <p>⚠ 视频加载失败</p>
    </div>
  </div>
</template>

<style scoped>
.video-card {
  background: var(--bg-card);
  border: 1px solid var(--border-subtle);
  border-radius: var(--radius-lg);
  overflow: hidden;
  width: 100%;
}

.video-card--compact {
  font-size: 0.85rem;
}

/* ============ Status 条 ============ */
.video-card__status {
  display: flex;
  align-items: center;
  gap: 8px;
  padding: 8px 12px;
  background: var(--bg-secondary);
  border-bottom: 1px solid var(--border-subtle);
  font-size: 0.8rem;
}

.video-card__status--progress {
  background: linear-gradient(90deg, #f0f9ff, #e0f2fe);
  color: #0369a1;
  border-bottom-color: #bae6fd;
}

.video-card__status--error {
  background: linear-gradient(90deg, #fef2f2, #fee2e2);
  color: #b91c1c;
  border-bottom-color: #fecaca;
}

.video-card__status-icon {
  font-size: 1rem;
}

.video-card__status-body {
  flex: 1;
  min-width: 0;
}

.video-card__status-agent {
  font-weight: 600;
  font-size: 0.75rem;
  opacity: 0.8;
}

.video-card__status-msg {
  font-size: 0.85rem;
  white-space: nowrap;
  overflow: hidden;
  text-overflow: ellipsis;
}

.video-card__retry {
  padding: 4px 10px;
  background: white;
  border: 1px solid currentColor;
  border-radius: var(--radius-sm);
  font-size: 0.75rem;
  cursor: pointer;
  color: inherit;
}

.video-card__retry:hover {
  background: rgba(255, 255, 255, 0.5);
}

/* ============ 骨架屏 ============ */
.video-card__skeleton {
  padding: 16px;
  animation: pulse 1.5s ease-in-out infinite;
}

.video-card__skeleton-thumb {
  width: 100%;
  aspect-ratio: 16 / 9;
  background: linear-gradient(90deg, #e5e7eb, #f3f4f6, #e5e7eb);
  background-size: 200% 100%;
  border-radius: var(--radius-md);
  margin-bottom: 12px;
}

.video-card__skeleton-lines {
  display: flex;
  flex-direction: column;
  gap: 8px;
}

.video-card__skeleton-line {
  height: 12px;
  background: linear-gradient(90deg, #e5e7eb, #f3f4f6, #e5e7eb);
  background-size: 200% 100%;
  border-radius: var(--radius-sm);
}

.video-card__skeleton-line--w40 { width: 40%; }
.video-card__skeleton-line--w60 { width: 60%; }
.video-card__skeleton-line--w80 { width: 80%; }

@keyframes pulse {
  0%, 100% { opacity: 1; }
  50% { opacity: 0.6; }
}

/* ============ 主内容 ============ */
.video-card__body {
  display: flex;
  flex-direction: column;
  gap: 12px;
  padding: 12px;
}

.video-card__player-area {
  position: relative;
  width: 100%;
}

.video-card__thumb {
  position: relative;
  width: 100%;
  aspect-ratio: 16 / 9;
  background: #000;
  border-radius: var(--radius-md);
  overflow: hidden;
  cursor: pointer;
}

.video-card__thumb img {
  width: 100%;
  height: 100%;
  object-fit: cover;
}

.video-card__thumb-placeholder {
  width: 100%;
  height: 100%;
  display: flex;
  align-items: center;
  justify-content: center;
  font-size: 3rem;
  color: #6b7280;
}

.video-card__duration {
  position: absolute;
  bottom: 8px;
  right: 8px;
  padding: 3px 8px;
  background: rgba(0, 0, 0, 0.75);
  color: white;
  border-radius: var(--radius-sm);
  font-size: 0.75rem;
  font-variant-numeric: tabular-nums;
}

.video-card__play-overlay {
  position: absolute;
  inset: 0;
  display: flex;
  align-items: center;
  justify-content: center;
  background: rgba(0, 0, 0, 0.25);
  transition: background var(--transition-fast);
}

.video-card__thumb:hover .video-card__play-overlay {
  background: rgba(0, 0, 0, 0.45);
}

.video-card__play-btn {
  width: 56px;
  height: 56px;
  display: flex;
  align-items: center;
  justify-content: center;
  background: rgba(255, 255, 255, 0.95);
  color: #111;
  border-radius: 50%;
  font-size: 1.5rem;
  font-weight: bold;
  box-shadow: 0 4px 20px rgba(0, 0, 0, 0.3);
  transition: transform var(--transition-fast);
}

.video-card__thumb:hover .video-card__play-btn {
  transform: scale(1.1);
}

.video-card__player {
  width: 100%;
  aspect-ratio: 16 / 9;
  background: #000;
  border-radius: var(--radius-md);
}

/* ============ 信息区 ============ */
.video-card__info {
  padding: 0 4px;
}

.video-card__title {
  font-size: 0.95rem;
  font-weight: 600;
  color: var(--text-primary);
  margin-bottom: 4px;
  word-break: break-word;
}

.video-card__meta {
  font-size: 0.75rem;
  color: var(--text-muted);
}

/* ============ 操作栏 ============ */
.video-card__actions {
  display: flex;
  gap: 6px;
  flex-wrap: wrap;
  padding: 8px 4px 4px;
  border-top: 1px solid var(--border-subtle);
  margin-top: 4px;
  padding-top: 12px;
}

/* ============ 错误状态 ============ */
.video-card__error-state {
  padding: 24px;
  text-align: center;
  color: var(--text-muted);
  font-size: 0.9rem;
}

/* ============ Compact 模式 ============ */
.video-card--compact .video-card__body {
  padding: 8px;
  gap: 8px;
}

.video-card--compact .video-card__title {
  font-size: 0.85rem;
}
</style>
