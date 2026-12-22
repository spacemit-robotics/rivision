<script setup lang="ts">
/**
 * 事件截图列表 (EventScreenshotList)
 *
 * 2026-10-14 重构: 因流媒体不存历史视频, 取消"视频片段"概念, 改为
 * "事件触发的截图". 点击缩略图弹大图 (lightbox), 展示摄像头/时间/置信度/描述.
 *
 * 兼容两种调用:
 *   1) <EventScreenshotList :clips="..." />   - 旧用法, 直接传 VideoClip[]
 *   2) <EventScreenshotList :plugin="..." />   - 新用法, 从 plugin.data.results 提取
 *   后端 SSE payload: {type: "search_results", data: {results: [...], total: N}}
 *   字段兼容: 后端发 thumbnail + score + start_time, 统一映射为 EventScreenshot
 */
import { computed, ref } from 'vue'
import type { EventScreenshot, VideoClip } from '@/types/plugin'
import Button from '@/components/ui/Button.vue'
import Tag from '@/components/ui/Tag.vue'
import Modal from '@/components/ui/Modal.vue'

interface Props {
  /** 旧用法: 直接传 VideoClip[] */
  clips?: any[]
  /** 新用法: 透传 plugin 对象 */
  plugin?: any
  compact?: boolean
}

const props = withDefaults(defineProps<Props>(), {
  compact: false,
})

const rawClips = computed<any[]>(() => {
  if (Array.isArray(props.clips) && props.clips.length > 0) return props.clips
  const fromPlugin = props.plugin?.data?.results || props.plugin?.results
  if (Array.isArray(fromPlugin)) return fromPlugin
  return []
})

const screenshots = computed<EventScreenshot[]>(() =>
  rawClips.value.map((r: any) => ({
    id: r.id,
    camera_id: r.camera_id,
    camera_name: r.camera_name || '',
    // 兼容后端字段: start_time / end_time / timestamp 全部映射为 timestamp
    timestamp: r.timestamp || r.start_time || 0,
    thumbnail_url: r.thumbnail_url || r.thumbnail || '',
    confidence: r.confidence ?? r.score ?? 0,
    description: r.description,
    tags: r.tags,
  }))
)

const emit = defineEmits<{
  (e: 'screenshotClick', ss: EventScreenshot): void
  (e: 'download', ss: EventScreenshot): void
}>()

const selected = ref<EventScreenshot | null>(null)
const showLightbox = ref(false)

const formatTime = (ts: number) => {
  if (!ts) return ''
  const date = new Date(ts * 1000)
  return date.toLocaleString('zh-CN', {
    month: '2-digit',
    day: '2-digit',
    hour: '2-digit',
    minute: '2-digit',
    second: '2-digit',
  })
}

const getConfidenceColor = (confidence: number) => {
  if (confidence >= 0.9) return 'success'
  if (confidence >= 0.7) return 'warning'
  return 'danger'
}

const handleClick = (ss: EventScreenshot) => {
  selected.value = ss
  showLightbox.value = true
  emit('screenshotClick', ss)
}

const handleDownload = (ss: EventScreenshot, e: Event) => {
  e.stopPropagation()
  if (!ss.thumbnail_url) return
  // 直接下载图片
  const a = document.createElement('a')
  a.href = ss.thumbnail_url
  a.download = `screenshot_${ss.id}_${ss.timestamp}.jpg`
  a.target = '_blank'
  document.body.appendChild(a)
  a.click()
  document.body.removeChild(a)
  emit('download', ss)
}

const closeLightbox = () => {
  showLightbox.value = false
  selected.value = null
}

// ★ P0 FIX (2026-11-06, bug #thumbnail-blank-box):
//
//   现象: 事件截图全部显示成**白框** (用户实测).
//
//   根因 (纯前端):
//     旧代码 `@error="($event.target as HTMLImageElement).style.display = 'none'"`
//     只把 <img> 藏起来, 但外层 .screenshot-item__thumbnail 容器
//     仍有 `height: 160px` + `background: var(--bg-primary)` (白底)
//     ⇒ 留下一个 160px 高的空白矩形 —— 正是用户看到的"白框".
//     而且用户无法区分"图片加载失败"和"图片还在加载".
//
//   修复: 记录哪些截图加载失败, 用**有信息的占位**替换白框:
//     🖼️ 截图不可用
//     (相机已删除 / 证据已过期)
//
//   原理: 故障状态必须有可读的表达. 一个纯白矩形不携带任何信息,
//   用户无法据此判断是"相机挂了"还是"历史证据被清理了".
//
//   数据来源: 后端 GET /api/v1/alerts/:id/thumbnail 在快照文件缺失时
//   返回 404 + {reason: "snapshot_unavailable"} (见 hub alerts.go),
//   因此这里只需区分"加载失败"与"有图", 无需再区分失败的具体原因.
const failedIds = ref<Set<string>>(new Set())

const isFailed = (id: string) => failedIds.value.has(id)

const onThumbError = (id: string, e: Event) => {
  const el = e.target as HTMLImageElement
  el.style.display = 'none'
  // 触发响应式更新 ⇒ 渲染占位块
  failedIds.value = new Set(failedIds.value).add(id)
}
</script>

<template>
  <div
    v-if="screenshots.length > 0"
    class="event-screenshot-list"
    :class="{ 'event-screenshot-list--compact': compact }"
  >
    <!-- Header -->
    <div class="event-screenshot-list__header">
      <h3 class="event-screenshot-list__title">📸 事件截图</h3>
      <span class="event-screenshot-list__count">{{ screenshots.length }} 张截图</span>
    </div>

    <!-- Screenshot Grid -->
    <div class="event-screenshot-list__grid">
      <div
        v-for="ss in screenshots"
        :key="ss.id"
        class="screenshot-item"
        @click="handleClick(ss)"
      >
        <!-- Thumbnail -->
        <div class="screenshot-item__thumbnail">
          <img
            v-if="ss.thumbnail_url && !isFailed(ss.id)"
            :src="ss.thumbnail_url"
            :alt="`截图 - ${ss.camera_name || ss.camera_id}`"
            loading="lazy"
            @error="onThumbError(ss.id, $event)"
          />
          <!-- ★ P0 FIX (2026-11-06): 加载失败时显示有信息的占位, 不再留白框 -->
          <div
            v-else-if="ss.thumbnail_url && isFailed(ss.id)"
            class="screenshot-item__placeholder screenshot-item__placeholder--failed"
          >
            <span class="screenshot-item__placeholder-icon">🖼️</span>
            <span class="screenshot-item__placeholder-text">截图不可用</span>
            <span class="screenshot-item__placeholder-hint">相机已删除或证据已过期</span>
          </div>
          <div v-else class="screenshot-item__placeholder">
            <span>🖼️</span>
          </div>

          <!-- Confidence Badge (右上角, 替代旧 duration) -->
          <div class="screenshot-item__confidence">
            {{ Math.round(ss.confidence * 100) }}%
          </div>

          <!-- Hover Overlay -->
          <div class="screenshot-item__overlay">
            <span>🔍 点击查看大图</span>
          </div>
        </div>

        <!-- Info -->
        <div class="screenshot-item__info">
          <div class="screenshot-item__meta">
            <span v-if="ss.camera_name" class="screenshot-item__camera">
              📹 {{ ss.camera_name }}
            </span>
            <span class="screenshot-item__time">
              🕐 {{ formatTime(ss.timestamp) }}
            </span>
          </div>

          <div class="screenshot-item__description">
            {{ ss.description || '事件截图' }}
          </div>

          <div class="screenshot-item__footer">
            <Tag
              :type="getConfidenceColor(ss.confidence)"
              size="small"
            >
              {{ Math.round(ss.confidence * 100) }}% 置信度
            </Tag>

            <div class="screenshot-item__actions">
              <button
                v-if="ss.thumbnail_url"
                class="screenshot-item__action"
                title="下载截图"
                @click="handleDownload(ss, $event)"
              >
                ⬇️
              </button>
            </div>
          </div>

          <!-- ★ P0 FIX (2026-10-15, UI 3): 暂时隐藏 tags, 精简卡片高度
               后续若产品需要展示, 可改为 thumbnail 左下角 overlay. -->
          <div
            v-if="false && ss.tags && ss.tags.length > 0"
            class="screenshot-item__tags"
          >
            <Tag
              v-for="tag in ss.tags.slice(0, 3)"
              :key="tag"
              type="default"
              size="small"
            >
              {{ tag }}
            </Tag>
          </div>
        </div>
      </div>
    </div>

    <!-- Lightbox (大图查看) -->
    <Modal
      v-model="showLightbox"
      :title="selected?.camera_name || '事件截图'"
      width="900px"
    >
      <div class="screenshot-lightbox">
        <img
          v-if="selected?.thumbnail_url && !isFailed(selected.id)"
          :src="selected.thumbnail_url"
          :alt="`截图 - ${selected?.camera_name}`"
          class="screenshot-lightbox__image"
          @error="onThumbError(selected.id, $event)"
        />
        <div
          v-else
          class="screenshot-lightbox__placeholder"
        >
          <!-- ★ P0 FIX (2026-11-06): 区分"本来就没有截图"与"截图加载失败" -->
          <p v-if="selected && isFailed(selected.id)">🖼️ 截图不可用（相机已删除或证据已过期）</p>
          <p v-else>截图不可用</p>
        </div>

        <div v-if="selected" class="screenshot-lightbox__info">
          <p>
            <strong>摄像头:</strong> {{ selected.camera_name }}
            <span v-if="selected.camera_id" class="screenshot-lightbox__camera-id">
              ({{ selected.camera_id }})
            </span>
          </p>
          <p>
            <strong>时间:</strong> {{ formatTime(selected.timestamp) }}
          </p>
          <p>
            <strong>置信度:</strong> {{ Math.round(selected.confidence * 100) }}%
          </p>
          <p v-if="selected.description">
            <strong>描述:</strong> {{ selected.description }}
          </p>
        </div>
      </div>

      <template #footer>
        <Button variant="ghost" @click="closeLightbox">关闭</Button>
        <Button
          v-if="selected?.thumbnail_url"
          variant="primary"
          @click="selected && handleDownload(selected, $event)"
        >
          下载截图
        </Button>
      </template>
    </Modal>
  </div>
</template>

<style scoped>
.event-screenshot-list {
  background: var(--bg-card);
  border: 1px solid var(--border-subtle);
  border-radius: var(--radius-lg);
  overflow: hidden;
}

.event-screenshot-list__header {
  display: flex;
  justify-content: space-between;
  align-items: center;
  padding: 10px 14px;
  border-bottom: 1px solid var(--border-subtle);
  background: var(--bg-secondary);
}

.event-screenshot-list__title {
  font-size: 0.92rem;
  font-weight: 600;
  color: var(--text-primary);
  margin: 0;
}

.event-screenshot-list__count {
  font-size: 0.8rem;
  color: var(--text-muted);
}

.event-screenshot-list__grid {
  display: grid;
  /* ★ P0 FIX (2026-10-15, UI 7): 调大列宽避免过挤
   *   1532px 容器: 260px 列 + 12px gap → 4 列 (1040px), 5 列太挤
   *   720px 容器: 260px → 2 列 (512px)
   *   1920px 屏: 260px → 5 列 (1292px) */
  grid-template-columns: repeat(auto-fill, minmax(260px, 1fr));
  gap: 12px;
  padding: 12px;
}

.event-screenshot-list--compact .event-screenshot-list__grid {
  /* compact 模式: 180px, 用户要求 1 排 4 个在普通模式生效 */
  grid-template-columns: repeat(auto-fill, minmax(160px, 1fr));
  gap: 10px;
  padding: 10px;
}

.screenshot-item {
  background: var(--bg-secondary);
  border: 1px solid var(--border-subtle);
  border-radius: var(--radius-md);
  overflow: hidden;
  cursor: pointer;
  transition: all var(--transition-fast);
}

.screenshot-item:hover {
  border-color: var(--primary-500);
  transform: translateY(-2px);
  box-shadow: 0 8px 16px rgba(0, 0, 0, 0.3);
}

.screenshot-item__thumbnail {
  position: relative;
  width: 100%;
  /* ★ P0 FIX (2026-10-15, UI 5): 130→160px, 16:10 比例更舒展, 列宽 180px 时视觉平衡 */
  height: 160px;
  overflow: hidden;
  background: var(--bg-primary);
}

.screenshot-item__thumbnail img {
  width: 100%;
  height: 100%;
  object-fit: cover;
  transition: transform 0.3s ease;
}

.screenshot-item:hover .screenshot-item__thumbnail img {
  transform: scale(1.05);
}

.screenshot-item__placeholder {
  width: 100%;
  height: 100%;
  display: flex;
  align-items: center;
  justify-content: center;
  font-size: 3rem;
  opacity: 0.3;
}

/* ★ P0 FIX (2026-11-06, bug #thumbnail-blank-box):
   截图加载失败时的占位样式.
   旧实现只藏 <img>, 容器留 160px 白底 ⇒ 用户看到空白矩形 (无任何信息).
   现在用带图标的浅色卡片代替, 明确告诉用户"截图不可用"及原因. */
.screenshot-item__placeholder--failed {
  flex-direction: column;
  gap: 4px;
  opacity: 1;
  background: var(--bg-secondary);
  color: var(--text-muted);
  text-align: center;
  padding: 8px;
}
.screenshot-item__placeholder-icon { font-size: 1.8rem; opacity: 0.5; }
.screenshot-item__placeholder-text {
  font-size: 0.78rem;
  font-weight: 600;
  color: var(--text-secondary);
}
.screenshot-item__placeholder-hint {
  font-size: 0.68rem;
  color: var(--text-muted);
  line-height: 1.3;
}

.screenshot-item__confidence {
  position: absolute;
  top: 8px;
  right: 8px;
  padding: 4px 8px;
  background: rgba(0, 0, 0, 0.75);
  border-radius: var(--radius-sm);
  font-size: 0.75rem;
  color: white;
  font-weight: 600;
}

.screenshot-item__overlay {
  position: absolute;
  inset: 0;
  display: flex;
  align-items: center;
  justify-content: center;
  background: rgba(0, 0, 0, 0.5);
  color: white;
  font-size: 0.85rem;
  opacity: 0;
  transition: opacity var(--transition-fast);
}

.screenshot-item:hover .screenshot-item__overlay {
  opacity: 1;
}

.screenshot-item__info {
  /* ★ P0 FIX (2026-10-15, UI 5): 加大间距和字号, 配合 180px 列宽 */
  padding: 12px 12px 10px;
}

.screenshot-item__meta {
  display: flex;
  justify-content: space-between;
  font-size: 0.78rem;
  color: var(--text-muted);
  margin-bottom: 8px;
}

.screenshot-item__camera,
.screenshot-item__time {
  display: flex;
  align-items: center;
  gap: 4px;
}

.screenshot-item__description {
  /* ★ P0 FIX (2026-10-15, UI 5): 描述限 2 行截断, 0.78rem 更清晰 */
  font-size: 0.82rem;
  color: var(--text-secondary);
  margin-bottom: 8px;
  line-height: 1.4;
  display: -webkit-box;
  -webkit-line-clamp: 2;
  -webkit-box-orient: vertical;
  overflow: hidden;
  text-overflow: ellipsis;
  word-break: break-word;
}

.screenshot-item__footer {
  display: flex;
  justify-content: space-between;
  align-items: center;
}

.screenshot-item__actions {
  display: flex;
  gap: 4px;
}

.screenshot-item__action {
  width: 28px;
  height: 28px;
  display: flex;
  align-items: center;
  justify-content: center;
  background: transparent;
  border: 1px solid var(--border-subtle);
  border-radius: var(--radius-sm);
  cursor: pointer;
  transition: all var(--transition-fast);
  font-size: 0.9rem;
}

.screenshot-item__action:hover {
  background: var(--bg-card-hover);
  border-color: var(--primary-500);
}

.screenshot-item__tags {
  display: flex;
  flex-wrap: wrap;
  gap: 4px;
  margin-top: 8px;
}

/* Lightbox */
.screenshot-lightbox {
  display: flex;
  flex-direction: column;
  gap: 16px;
}

.screenshot-lightbox__image {
  width: 100%;
  max-height: 60vh;
  object-fit: contain;
  background: black;
  border-radius: var(--radius-md);
}

.screenshot-lightbox__placeholder {
  width: 100%;
  height: 200px;
  display: flex;
  align-items: center;
  justify-content: center;
  background: var(--bg-secondary);
  border-radius: var(--radius-md);
  color: var(--text-muted);
}

.screenshot-lightbox__info {
  font-size: 0.9rem;
  color: var(--text-secondary);
  padding: 12px;
  background: var(--bg-secondary);
  border-radius: var(--radius-md);
}

.screenshot-lightbox__info p {
  margin-bottom: 6px;
  line-height: 1.5;
}

.screenshot-lightbox__camera-id {
  font-family: ui-monospace, monospace;
  font-size: 0.8rem;
  color: var(--text-muted);
}

.screenshot-lightbox__info p:last-child {
  margin-bottom: 0;
}
</style>
