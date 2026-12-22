<script setup lang="ts">
// =============================================================================
// P0-C (2026-10-16) escalate_result 专用组件
// 用途: 用户点击 [升级] 或 LLM "升级这个告警" 时, 后端 emit
//       escalate_result plugin type.
// 关键 (P0-A 修复): 升级 = 保留 status=pending + 通知 oncall, 不是 resolved!
//   这里显示升级记录 + 通知状态, 表明"告警仍在待处理状态".
// =============================================================================
import { computed } from 'vue'
import Button from '@/components/ui/Button.vue'

interface Notification {
  notified_channels?: string[]
  notify_error?: string
}

interface Props {
  alert_id?: string
  status?: string
  by?: string
  at?: string
  reason?: string
  escalation_count?: number
  notification?: Notification
  snapshot_url?: string
  alert_card_url?: string
  can_undo?: boolean
}

const props = withDefaults(defineProps<Props>(), {
  status: 'escalated',
  can_undo: false,
  escalation_count: 1,
})

const emit = defineEmits<{
  (e: 'action', action: { type: string; payload: any }): void
  (e: 'error', err: any): void
}>()

// ★ P0 FIX (2026-10-22, bug #alert-group-ack-dead):
//   具名事件 → 统一 action 契约 (PluginRenderer 只透传 @action/@error).
const onUndo = () =>
  emit('action', {
    type: 'undo_escalate_alert',
    payload: { alert_id: props.alert_id || '' },
  })

const onView = () =>
  emit('action', {
    type: 'view_alert',
    payload: { alert_id: props.alert_id || '' },
  })

const notifOK = computed(() =>
  props.notification && props.notification.notified_channels && props.notification.notified_channels.length > 0
)
</script>

<template>
  <div class="esc-card">
    <div class="esc-card__icon">⬆️</div>
    <div class="esc-card__body">
      <div class="esc-card__title">告警已升级到值班通道</div>
      <div class="esc-card__row"><span>处理人:</span><b>{{ by }}</b></div>
      <div class="esc-card__row"><span>时间:</span><b>{{ at }}</b></div>
      <div class="esc-card__row"><span>原因:</span><b>{{ reason || '(未填)' }}</b></div>
      <div class="esc-card__row"><span>累计升级:</span><b>{{ escalation_count }} 次</b></div>

      <!-- 通知状态 -->
      <div class="esc-card__notif" :class="{ 'esc-card__notif--ok': notifOK, 'esc-card__notif--err': !notifOK }">
        <span v-if="notifOK">📨 已通知通道: {{ (notification?.notified_channels || []).join(', ') }}</span>
        <span v-else>⚠️ {{ notification?.notify_error || '未送达值班通道, 请手动通知' }}</span>
      </div>

      <div class="esc-card__hint">
        💡 status 仍为 <b>pending</b>, 告警未从列表移除, 值班主管会处理.
      </div>

      <div class="esc-card__actions">
        <Button v-if="alert_card_url" variant="ghost" size="small" @click="onView">📋 查看告警</Button>
        <Button v-if="can_undo" variant="ghost" size="small" @click="onUndo">↩ 撤销升级</Button>
      </div>
    </div>
  </div>
</template>

<style scoped>
.esc-card {
  display: flex;
  gap: 12px;
  align-items: flex-start;
  padding: 12px 16px;
  margin: 8px 0;
  background: rgba(245, 158, 11, 0.08);
  border: 1px solid rgba(245, 158, 11, 0.3);
  border-radius: var(--radius-md);
}
.esc-card__icon { font-size: 1.4rem; line-height: 1; }
.esc-card__body { flex: 1; }
.esc-card__title { font-size: 0.95rem; font-weight: 500; color: var(--text-primary); }
.esc-card__row {
  font-size: 0.85rem;
  color: var(--text-secondary);
  margin-top: 4px;
}
.esc-card__row span { color: var(--text-muted); margin-right: 6px; }
.esc-card__notif {
  margin-top: 8px;
  padding: 6px 10px;
  border-radius: var(--radius-sm);
  font-size: 0.85rem;
}
.esc-card__notif--ok  { background: rgba(34, 197, 94, 0.12); color: rgb(34, 197, 94); }
.esc-card__notif--err { background: rgba(239, 68, 68, 0.12); color: rgb(239, 68, 68); }
.esc-card__hint {
  margin-top: 8px;
  font-size: 0.8rem;
  color: var(--text-muted);
  font-style: italic;
}
.esc-card__actions {
  display: flex;
  gap: 8px;
  margin-top: 8px;
}
</style>
