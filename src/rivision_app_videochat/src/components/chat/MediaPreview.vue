<script setup lang="ts">
/**
 * MediaPreview - 上传后媒体的本地预览
 *
 * 显示: 缩略图 (image) 或 视频第一帧 (video) + 文件名 + 大小 + 删除按钮
 */
import { computed } from 'vue'

interface Props {
  url: string          // 后端返回的 URL
  type: 'image' | 'video'
  name: string
  size: number
}

const props = defineProps<Props>()

const emit = defineEmits<{
  (e: 'remove'): void
}>()

const sizeStr = computed(() => {
  const kb = props.size / 1024
  if (kb < 1024) return `${kb.toFixed(1)} KB`
  return `${(kb / 1024).toFixed(1)} MB`
})

const onRemove = (e: Event) => {
  e.stopPropagation()
  emit('remove')
}
</script>

<template>
  <div class="media-preview" :class="`media-preview--${type}`">
    <div class="media-preview__thumb">
      <img v-if="type === 'image'" :src="url" :alt="name" />
      <video v-else :src="url" muted preload="metadata" />
      <div class="media-preview__badge">
        {{ type === 'image' ? '🖼️' : '🎬' }}
      </div>
    </div>
    <div class="media-preview__info">
      <div class="media-preview__name" :title="name">{{ name }}</div>
      <div class="media-preview__size">{{ sizeStr }}</div>
    </div>
    <button class="media-preview__remove" title="移除" @click="onRemove">×</button>
  </div>
</template>

<style scoped>
.media-preview {
  display: flex;
  align-items: center;
  gap: 8px;
  padding: 6px 8px;
  background: var(--bg-secondary);
  border: 1px solid var(--border-subtle);
  border-radius: var(--radius-md);
  font-size: 0.8rem;
  max-width: 220px;
}

.media-preview__thumb {
  position: relative;
  width: 40px;
  height: 40px;
  border-radius: var(--radius-sm);
  overflow: hidden;
  background: var(--bg-primary);
  flex-shrink: 0;
}

.media-preview__thumb img,
.media-preview__thumb video {
  width: 100%;
  height: 100%;
  object-fit: cover;
}

.media-preview__badge {
  position: absolute;
  top: 0;
  right: 0;
  background: rgba(0, 0, 0, 0.6);
  color: white;
  font-size: 0.65rem;
  padding: 1px 3px;
  border-bottom-left-radius: 4px;
}

.media-preview__info {
  flex: 1;
  min-width: 0;
  display: flex;
  flex-direction: column;
  gap: 1px;
}

.media-preview__name {
  white-space: nowrap;
  overflow: hidden;
  text-overflow: ellipsis;
  color: var(--text-primary);
  font-weight: 500;
}

.media-preview__size {
  color: var(--text-muted);
  font-size: 0.7rem;
}

.media-preview__remove {
  width: 20px;
  height: 20px;
  display: flex;
  align-items: center;
  justify-content: center;
  background: transparent;
  border: none;
  color: var(--text-muted);
  cursor: pointer;
  border-radius: 50%;
  font-size: 1.1rem;
  flex-shrink: 0;
}

.media-preview__remove:hover {
  background: var(--error);
  color: white;
}
</style>
