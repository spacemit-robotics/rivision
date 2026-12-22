<script setup lang="ts">
import { computed, ref } from 'vue'
import type { SOPViolationPayload } from '@/types/plugin'
import Button from '@/components/ui/Button.vue'
import Tag from '@/components/ui/Tag.vue'

interface Props {
  data: SOPViolationPayload
  compact?: boolean
}

const props = withDefaults(defineProps<Props>(), {
  compact: false,
})

const emit = defineEmits<{
  (e: 'acknowledge', data: SOPViolationPayload): void
  (e: 'escalate', data: SOPViolationPayload): void
  (e: 'addNote', data: SOPViolationPayload): void
}>()

// Severity colors and icons
const severityConfig: Record<string, { color: string; bg: string; icon: string; label: string }> = {
  low: { color: 'info', bg: 'rgba(59, 130, 246, 0.15)', icon: 'ℹ️', label: '低' },
  medium: { color: 'warning', bg: 'rgba(245, 158, 11, 0.15)', icon: '⚠️', label: '中' },
  high: { color: 'danger', bg: 'rgba(239, 68, 68, 0.15)', icon: '🔶', label: '高' },
  critical: { color: 'danger', bg: 'rgba(239, 68, 68, 0.25)', icon: '🚨', label: '严重' },
}

const severity = computed(() => props.data.severity || 'low')
const config = computed(() => severityConfig[severity.value] || severityConfig.low)

const hasVideo = computed(() => !!props.data.video_clip)
const hasAdvice = computed(() => !!props.data.advice)

// ★ P0 FIX (2026-11-06, bug #thumbnail-blank-box):
//   缩略图加载失败标记. 旧实现只藏 <img> ⇒ 容器留纯色空白 (无信息).
const clipThumbFailed = ref(false)
const onClipThumbError = (e: Event) => {
  clipThumbFailed.value = true
  const el = e.target as HTMLImageElement
  el.style.display = 'none'
}

const handleAcknowledge = () => emit('acknowledge', props.data)
const handleEscalate = () => emit('escalate', props.data)
const handleAddNote = () => emit('addNote', props.data)
</script>

<template>
  <div
    class="sop-compliance-card"
    :class="[`sop-compliance-card--${severity}`, { 'sop-compliance-card--compact': compact }]"
    :style="{ '--severity-bg': config.bg }"
  >
    <!-- Header -->
    <div class="sop-compliance-card__header">
      <div class="sop-compliance-card__severity">
        <span class="sop-compliance-card__icon">{{ config.icon }}</span>
        <Tag :type="(config.color as any)" size="small">{{ config.label }}级违规</Tag>
      </div>
      <div v-if="data.station" class="sop-compliance-card__station">
        📍 {{ data.station }}
      </div>
    </div>

    <!-- Video Clip -->
    <div v-if="hasVideo && !compact" class="sop-compliance-card__video">
      <div v-if="data.video_clip?.thumbnail_url && !clipThumbFailed" class="sop-compliance-card__thumbnail">
        <img
          :src="data.video_clip.thumbnail_url"
          :alt="`Video for violation`"
          @error="onClipThumbError"
        />
        <div v-if="data.video_clip.video_url" class="sop-compliance-card__play-overlay">
          <span class="sop-compliance-card__play-icon">▶️</span>
        </div>
      </div>
      <!-- ★ P0 FIX (2026-11-06, bug #thumbnail-blank-box):
           缩略图加载失败 ⇒ 退化为占位, 不再留纯色空白块. -->
      <div v-else-if="data.video_clip?.thumbnail_url && clipThumbFailed" class="sop-compliance-card__video-placeholder">
        <span>📹 录像不可用</span>
      </div>
      <div v-else class="sop-compliance-card__video-placeholder">
        <span>📹 违规录像</span>
      </div>
    </div>

    <!-- Content -->
    <div class="sop-compliance-card__content">
      <!-- Worker Info -->
      <div v-if="data.worker_name || data.worker_id" class="sop-compliance-card__worker">
        <span class="sop-compliance-card__worker-icon">👤</span>
        <span>{{ data.worker_name || data.worker_id }}</span>
      </div>

      <!-- Violation Type -->
      <h3 class="sop-compliance-card__type">{{ data.violation_type || '未知违规类型' }}</h3>

      <!-- Description -->
      <p class="sop-compliance-card__description">
        {{ data.description || '暂无描述' }}
      </p>

      <!-- Advice -->
      <div v-if="hasAdvice" class="sop-compliance-card__advice">
        <div class="sop-compliance-card__advice-header">
          <span>💡</span>
          <span>处理建议</span>
        </div>
        <p class="sop-compliance-card__advice-text">{{ data.advice }}</p>
      </div>
    </div>

    <!-- Progress Steps -->
    <div v-if="data.compliance_steps && !compact" class="sop-compliance-card__progress">
      <div class="sop-compliance-card__progress-header">
        <span>📋</span>
        <span>合规进度</span>
      </div>
      <div class="sop-compliance-card__progress-bar">
        <div
          class="sop-compliance-card__progress-fill"
          :style="{ width: `${data.compliance_rate || 0}%` }"
        ></div>
      </div>
      <div class="sop-compliance-card__progress-label">
        {{ data.compliance_rate || 0 }}%
      </div>
    </div>

    <!-- Footer -->
    <div class="sop-compliance-card__footer">
      <div class="sop-compliance-card__time">
        <span v-if="data.timestamp">🕐 {{ new Date(data.timestamp * 1000).toLocaleString('zh-CN') }}</span>
      </div>
      <div class="sop-compliance-card__actions">
        <Button
          variant="primary"
          size="small"
          @click="handleAcknowledge"
        >
          确认
        </Button>
        <Button
          variant="warning"
          size="small"
          @click="handleEscalate"
        >
          升级
        </Button>
        <Button
          variant="ghost"
          size="small"
          @click="handleAddNote"
        >
          备注
        </Button>
      </div>
    </div>
  </div>
</template>

<style scoped>
.sop-compliance-card {
  background: var(--bg-card);
  border: 1px solid var(--border-subtle);
  border-left: 4px solid var(--border-default);
  border-radius: var(--radius-lg);
  overflow: hidden;
  transition: all var(--transition-normal);
}

.sop-compliance-card--low {
  border-left-color: var(--info);
}

.sop-compliance-card--medium {
  border-left-color: var(--warning);
}

.sop-compliance-card--high {
  border-left-color: var(--error);
}

.sop-compliance-card--critical {
  border-left-color: var(--error);
  animation: pulse-border 2s ease-in-out infinite;
}

.sop-compliance-card--compact {
  /* Compact styles */
}

.sop-compliance-card__header {
  display: flex;
  justify-content: space-between;
  align-items: center;
  padding: 12px 16px;
  background: var(--severity-bg);
  border-bottom: 1px solid var(--border-subtle);
}

.sop-compliance-card__severity {
  display: flex;
  align-items: center;
  gap: 8px;
}

.sop-compliance-card__icon {
  font-size: 1.2rem;
}

.sop-compliance-card__station {
  font-size: 0.8rem;
  color: var(--text-secondary);
}

.sop-compliance-card__video {
  width: 100%;
  height: 160px;
  overflow: hidden;
  background: var(--bg-secondary);
}

.sop-compliance-card__thumbnail {
  position: relative;
  width: 100%;
  height: 100%;
}

.sop-compliance-card__thumbnail img {
  width: 100%;
  height: 100%;
  object-fit: cover;
}

.sop-compliance-card__play-overlay {
  position: absolute;
  inset: 0;
  display: flex;
  align-items: center;
  justify-content: center;
  background: rgba(0, 0, 0, 0.3);
}

.sop-compliance-card__play-icon {
  font-size: 2rem;
  opacity: 0.8;
}

.sop-compliance-card__video-placeholder {
  width: 100%;
  height: 100%;
  display: flex;
  align-items: center;
  justify-content: center;
  color: var(--text-muted);
}

.sop-compliance-card__content {
  padding: 16px;
}

.sop-compliance-card__worker {
  display: flex;
  align-items: center;
  gap: 6px;
  font-size: 0.85rem;
  color: var(--text-secondary);
  margin-bottom: 8px;
}

.sop-compliance-card__worker-icon {
  font-size: 0.9rem;
}

.sop-compliance-card__type {
  font-size: 1rem;
  font-weight: 600;
  color: var(--text-primary);
  margin-bottom: 8px;
}

.sop-compliance-card__description {
  font-size: 0.9rem;
  color: var(--text-secondary);
  line-height: 1.5;
}

.sop-compliance-card__advice {
  margin-top: 12px;
  padding: 12px;
  background: var(--bg-secondary);
  border-radius: var(--radius-md);
}

.sop-compliance-card__advice-header {
  display: flex;
  align-items: center;
  gap: 6px;
  font-size: 0.85rem;
  font-weight: 600;
  color: var(--text-primary);
  margin-bottom: 6px;
}

.sop-compliance-card__advice-text {
  font-size: 0.85rem;
  color: var(--text-secondary);
  line-height: 1.4;
}

.sop-compliance-card__progress {
  padding: 12px 16px;
  border-top: 1px solid var(--border-subtle);
}

.sop-compliance-card__progress-header {
  display: flex;
  align-items: center;
  gap: 6px;
  font-size: 0.85rem;
  font-weight: 600;
  color: var(--text-primary);
  margin-bottom: 8px;
}

.sop-compliance-card__progress-bar {
  width: 100%;
  height: 8px;
  background: var(--bg-secondary);
  border-radius: 4px;
  overflow: hidden;
}

.sop-compliance-card__progress-fill {
  height: 100%;
  background: var(--primary);
  border-radius: 4px;
  transition: width var(--transition-normal);
}

.sop-compliance-card__progress-label {
  font-size: 0.75rem;
  color: var(--text-muted);
  text-align: right;
  margin-top: 4px;
}

.sop-compliance-card__footer {
  display: flex;
  justify-content: space-between;
  align-items: center;
  padding: 12px 16px;
  background: var(--bg-secondary);
  border-top: 1px solid var(--border-subtle);
}

.sop-compliance-card__time {
  font-size: 0.8rem;
  color: var(--text-muted);
}

.sop-compliance-card__actions {
  display: flex;
  gap: 8px;
}

@keyframes pulse-border {
  0%, 100% {
    box-shadow: 0 0 0 0 rgba(239, 68, 68, 0.4);
  }
  50% {
    box-shadow: 0 0 0 4px rgba(239, 68, 68, 0.1);
  }
}
</style>
