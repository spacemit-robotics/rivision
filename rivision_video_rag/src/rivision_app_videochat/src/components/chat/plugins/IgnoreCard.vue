<script setup lang="ts">
// =============================================================================
// P0-C (2026-10-16) ignore_result 专用组件
// 用途: 用户点击 [忽略] 或 LLM "忽略这个误报" 时, 后端 emit
//       ignore_result plugin type. 显示已标为误报 + 加入 ML 训练集 + 撤销.
// =============================================================================
import { computed } from 'vue'
import Button from '@/components/ui/Button.vue'

interface Props {
  alert_id?: string
  status?: string
  by?: string
  at?: string
  resolution?: string
  snapshot_url?: string
  alert_card_url?: string
  can_undo?: boolean
  already_resolved?: boolean
  marked_as?: string
}

const props = withDefaults(defineProps<Props>(), {
  status: 'ignored',
  by: 'system',
  can_undo: false,
  already_resolved: false,
  marked_as: 'false_positive',
})

const emit = defineEmits<{
  (e: 'action', action: { type: string; payload: any }): void
  (e: 'error', err: any): void
}>()

// ★ P0 FIX (2026-10-22, bug #alert-group-ack-dead):
//   具名事件 → 统一 action 契约 (PluginRenderer 只透传 @action/@error).
const onUndo = () =>
  emit('action', {
    type: 'undo_ignore_alert',
    payload: { alert_id: props.alert_id || '' },
  })

const onView = () =>
  emit('action', {
    type: 'view_alert',
    payload: { alert_id: props.alert_id || '' },
  })

const isAlready = computed(() => props.already_resolved || props.status === 'already_resolved')
</script>

<template>
  <div class="ign-card" :class="{ 'ign-card--already': isAlready }">
    <div class="ign-card__icon">{{ isAlready ? 'ℹ️' : '🚫' }}</div>
    <div class="ign-card__body">
      <div class="ign-card__title">
        {{ isAlready ? '告警已被处理' : '告警已忽略 (标为误报)' }}
      </div>
      <div v-if="!isAlready" class="ign-card__hint">
        ℹ️ 该告警已加入 ML 训练集 ({{ marked_as }}), 用于减少未来误报.
      </div>
      <div class="ign-card__meta">
        <span>处理人: <b>{{ by }}</b></span>
        <span>时间: <b>{{ at }}</b></span>
        <span v-if="resolution">说明: <b>{{ resolution }}</b></span>
      </div>
      <div class="ign-card__actions">
        <Button v-if="alert_card_url" variant="ghost" size="small" @click="onView">📋 查看</Button>
        <Button v-if="can_undo && !isAlready" variant="ghost" size="small" @click="onUndo">↩ 撤销忽略</Button>
      </div>
    </div>
  </div>
</template>

<style scoped>
.ign-card {
  display: flex;
  gap: 12px;
  align-items: flex-start;
  padding: 12px 16px;
  margin: 8px 0;
  background: var(--bg-tertiary);
  border: 1px solid var(--border-subtle);
  border-radius: var(--radius-md);
}
.ign-card--already { opacity: 0.85; }
.ign-card__icon { font-size: 1.4rem; line-height: 1; }
.ign-card__body { flex: 1; }
.ign-card__title { font-size: 0.95rem; font-weight: 500; color: var(--text-primary); }
.ign-card__hint { margin-top: 4px; font-size: 0.8rem; color: var(--text-muted); }
.ign-card__meta {
  display: flex;
  flex-wrap: wrap;
  gap: 12px;
  margin-top: 6px;
  font-size: 0.8rem;
  color: var(--text-secondary);
}
.ign-card__actions { display: flex; gap: 8px; margin-top: 8px; }
</style>
