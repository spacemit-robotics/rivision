<script setup lang="ts">
// =============================================================================
// P0-C (2026-10-16) push_notification 专用组件
// 用途: 用户点击 [推送] 或 LLM "把告警推到企业微信" 时, 后端 emit
//       push_notification plugin type. 显示 5 通道状态 + 推送预览 + 历史.
// =============================================================================
import { computed } from 'vue'
import Button from '@/components/ui/Button.vue'

interface Props {
  alert_id?: string
  title?: string
  message?: string
  level?: string
  camera_id?: string
  channel?: string
  priority?: string
  pushed_at?: string
  notifier_used?: boolean
  snapshot_url?: string
  alert_card_url?: string
  all_channels?: string[]
  pushed_channel?: string
  can_undo?: boolean
}

const props = withDefaults(defineProps<Props>(), {
  notifier_used: false,
  can_undo: false,
  all_channels: () => ['app', 'email', 'sms', 'webhook', 'slack'],
})

const emit = defineEmits<{
  (e: 'action', action: { type: string; payload: any }): void
  (e: 'error', err: any): void
}>()

// ★ P0 FIX (2026-10-22, bug #alert-group-ack-dead):
//   具名事件 → 统一 action 契约 (PluginRenderer 只透传 @action/@error).
//   push 的 payload 必须带 alert_id (后端 handlePush 需要), 从 props 取.
const onPushChannel = (channel: string) =>
  emit('action', {
    type: 'push_alert',
    payload: { alert_id: props.alert_id || '', channel },
  })

const onView = () =>
  emit('action', {
    type: 'view_alert',
    payload: { alert_id: props.alert_id || '' },
  })

const allChannels = computed(() => props.all_channels || ['app', 'email', 'sms', 'webhook', 'slack'])
const pushedChannel = computed(() => props.pushed_channel || props.channel || '')

const isPushed = (ch: string) => ch === pushedChannel.value
</script>

<template>
  <div class="push-card">
    <div class="push-card__icon">📢</div>
    <div class="push-card__body">
      <div class="push-card__title">{{ title || '告警' }} <span class="push-card__level" :class="`push-card__level--${level}`">{{ level }}</span></div>
      <div class="push-card__msg">{{ message }}</div>
      <div class="push-card__meta">
        <span>通道: <b>{{ pushedChannel }}</b></span>
        <span>优先级: <b>{{ priority }}</b></span>
        <span>推送时间: <b>{{ pushed_at }}</b></span>
        <span v-if="!notifier_used" class="push-card__warn">⚠️ notifier 未注入, 仅 Chat UI 可见</span>
      </div>

      <!-- 5 通道状态 (P0-C) -->
      <div class="push-card__channels">
        <span
          v-for="ch in allChannels"
          :key="ch"
          class="push-card__chip"
          :class="{
            'push-card__chip--pushed': isPushed(ch),
            'push-card__chip--idle': !isPushed(ch) && notifier_used,
            'push-card__chip--disabled': !notifier_used,
          }"
          :title="isPushed(ch) ? '本告警已推送此通道' : (notifier_used ? `点击一键推送 ${ch}` : '通道未配置')"
          @click="!isPushed(ch) && notifier_used && onPushChannel(ch)"
        >
          {{ ch }}{{ isPushed(ch) ? ' ✓' : '' }}
        </span>
      </div>

      <div class="push-card__actions">
        <Button v-if="alert_card_url" variant="ghost" size="small" @click="onView">📋 查看告警</Button>
      </div>
    </div>
  </div>
</template>

<style scoped>
.push-card {
  display: flex;
  gap: 12px;
  align-items: flex-start;
  padding: 12px 16px;
  margin: 8px 0;
  background: rgba(99, 102, 241, 0.08);
  border: 1px solid rgba(99, 102, 241, 0.3);
  border-radius: var(--radius-md);
}
.push-card__icon { font-size: 1.4rem; line-height: 1; }
.push-card__body { flex: 1; }
.push-card__title { font-size: 0.95rem; font-weight: 500; color: var(--text-primary); }
.push-card__level {
  display: inline-block;
  padding: 1px 6px;
  margin-left: 6px;
  font-size: 0.7rem;
  border-radius: 8px;
  vertical-align: middle;
}
.push-card__level--critical { background: rgba(239, 68, 68, 0.2); color: rgb(239, 68, 68); }
.push-card__level--high     { background: rgba(239, 68, 68, 0.15); color: rgb(239, 68, 68); }
.push-card__level--medium   { background: rgba(245, 158, 11, 0.15); color: rgb(245, 158, 11); }
.push-card__level--low,
.push-card__level--info     { background: rgba(59, 130, 246, 0.15); color: rgb(59, 130, 246); }
.push-card__msg {
  margin-top: 4px;
  font-size: 0.85rem;
  color: var(--text-secondary);
  line-height: 1.5;
  max-height: 100px;
  overflow-y: auto;
}
.push-card__meta {
  display: flex;
  flex-wrap: wrap;
  gap: 12px;
  margin-top: 6px;
  font-size: 0.8rem;
  color: var(--text-secondary);
}
.push-card__warn { color: var(--warning); }
.push-card__channels {
  display: flex;
  gap: 6px;
  margin-top: 10px;
  flex-wrap: wrap;
}
.push-card__chip {
  padding: 3px 10px;
  font-size: 0.75rem;
  border-radius: 12px;
  background: var(--bg-tertiary);
  color: var(--text-secondary);
  cursor: default;
  user-select: none;
}
.push-card__chip--pushed   { background: rgba(34, 197, 94, 0.2); color: rgb(34, 197, 94); }
.push-card__chip--idle     { cursor: pointer; }
.push-card__chip--idle:hover { background: rgba(99, 102, 241, 0.2); color: rgb(99, 102, 241); }
.push-card__chip--disabled { opacity: 0.5; }
.push-card__actions { margin-top: 8px; }
</style>
