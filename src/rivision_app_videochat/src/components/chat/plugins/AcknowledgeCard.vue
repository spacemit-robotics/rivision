<script setup lang="ts">
// =============================================================================
// P0-C (2026-10-16) acknowledge_result 专用组件
// 用途: 用户点击 [确认告警] 或 LLM "确认这个告警" 时, 后端 emit
//       acknowledge_result plugin type. 显示处理记录 + 撤销按钮.
// =============================================================================
import { computed } from 'vue'
import type { Alert, AlertLevel } from '@/types/plugin'
import Button from '@/components/ui/Button.vue'

interface Props {
  alert_id?: string
  status?: string
  by?: string
  at?: string
  snapshot_url?: string
  vlm_status?: string
  alert_card_url?: string
  can_undo?: boolean
  already_acknowledged?: boolean
}

const props = withDefaults(defineProps<Props>(), {
  status: 'acknowledged',
  by: 'system',
  can_undo: false,
  already_acknowledged: false,
})

const emit = defineEmits<{
  (e: 'action', action: { type: string; payload: any }): void
  (e: 'error', err: any): void
}>()

// ★ P0 FIX (2026-10-22, bug #alert-group-ack-dead):
//   之前 emit('undo', ...) / emit('view', ...) 是**具名事件**, 而
//   PluginRenderer 只透传 @action / @error. Vue 组件事件不冒泡 →
//   「撤销确认」「查看告警」两个按钮点了完全没反应.
//   现在统一 emit('action', {type, payload}), 与 store 的 case 对齐.
const onUndo = () =>
  emit('action', {
    type: 'undo_acknowledge_alert',
    payload: { alert_id: props.alert_id || '' },
  })

const onView = () =>
  emit('action', {
    type: 'view_alert',
    payload: { alert_id: props.alert_id || '' },
  })

const isAlready = computed(() => props.already_acknowledged || props.status === 'already_acknowledged')
</script>

<template>
  <div class="ack-card" :class="{ 'ack-card--already': isAlready }">
    <div class="ack-card__icon">{{ isAlready ? 'ℹ️' : '✅' }}</div>
    <div class="ack-card__body">
      <div class="ack-card__title">
        {{ isAlready ? '告警已被确认 (无变更)' : '告警已确认' }}
      </div>
      <div class="ack-card__meta">
        <span>处理人: <b>{{ by }}</b></span>
        <span>时间: <b>{{ at }}</b></span>
        <span v-if="vlm_status" class="ack-card__vlm">VLM: {{ vlm_status }}</span>
      </div>
      <div class="ack-card__actions">
        <Button v-if="alert_card_url" variant="ghost" size="small" @click="onView">📋 查看告警</Button>
        <Button v-if="can_undo && !isAlready" variant="ghost" size="small" @click="onUndo">↩ 撤销确认</Button>
      </div>
    </div>
  </div>
</template>

<style scoped>
.ack-card {
  display: flex;
  gap: 12px;
  align-items: flex-start;
  padding: 12px 16px;
  margin: 8px 0;
  background: rgba(34, 197, 94, 0.08);
  border: 1px solid rgba(34, 197, 94, 0.3);
  border-radius: var(--radius-md);
}
.ack-card--already {
  background: var(--bg-tertiary);
  border-color: var(--border-subtle);
}
.ack-card__icon { font-size: 1.4rem; line-height: 1; }
.ack-card__body { flex: 1; }
.ack-card__title { font-size: 0.95rem; font-weight: 500; color: var(--text-primary); }
.ack-card__meta {
  display: flex;
  flex-wrap: wrap;
  gap: 12px;
  margin-top: 4px;
  font-size: 0.8rem;
  color: var(--text-secondary);
}
.ack-card__vlm { color: var(--text-muted); }
.ack-card__actions {
  display: flex;
  gap: 8px;
  margin-top: 8px;
}
</style>
