<script setup lang="ts">
// =============================================================================
// P2 (2026-10-16) 通用撤销结果卡片 (ack/ignore/escalate 共用)
// 客观依据: 3 个 undo 操作的 emit 字段形态一致 (alert_id, status=undone,
//   restored_status, by, at, snapshot_url, alert_card_url, can_undo=false).
//   合并为 1 个组件, 通过 prop op 区分颜色/图标/文案.
//
//   数据来源: PluginRenderer 把整个 emit payload 作为 plugin prop 传进来.
//   后端 emit 的 data 字段直接展开到 plugin 对象顶层. 我们的字段:
//     alert_id, restored_status, remaining_esc (仅 escalate), by, at, ...
//   op 通过 plugin.type 推断: undo_acknowledge_result → acknowledge.
// =============================================================================
import { computed } from 'vue'
import Button from '@/components/ui/Button.vue'

interface Props {
  // 来自 PluginRenderer 的 plugin prop (含 type + 所有后端 emit 字段)
  plugin?: any
  // 也兼容直接传字段
  alert_id?: string
  restored_status?: string
  remaining_esc?: number
  by?: string
  at?: string
  alert_card_url?: string
}

const props = withDefaults(defineProps<Props>(), {
  by: 'system',
  restored_status: 'pending',
})

// 从 plugin.type 推断 op
const op = computed<'acknowledge' | 'ignore' | 'escalate' | 'unknown'>(() => {
  const t = (props.plugin && props.plugin.type) || ''
  if (t === 'undo_acknowledge_result') return 'acknowledge'
  if (t === 'undo_ignore_result') return 'ignore'
  if (t === 'undo_escalate_result') return 'escalate'
  return 'unknown'
})

// 兼容 plugin 嵌套 (后端实际可能把 data 嵌套在 plugin.data / plugin.payload)
// 真实数据可能在 plugin 顶层, 也可能在 plugin.data
const realAlertID = computed(() => props.alert_id || props.plugin?.alert_id || '')
const realBy = computed(() => props.by || props.plugin?.by || 'system')
const realAt = computed(() => props.at || props.plugin?.at || '')
const realRestored = computed(() => props.restored_status || props.plugin?.restored_status || 'pending')
const realRemainingEsc = computed(() => props.remaining_esc ?? props.plugin?.remaining_esc ?? 0)
const realCardURL = computed(() => props.alert_card_url || props.plugin?.alert_card_url || '')

const emit = defineEmits<{
  (e: 'action', action: { type: string; payload: any }): void
  (e: 'error', err: any): void
}>()

// ★ P0 FIX (2026-10-22, bug #alert-group-ack-dead):
//   具名事件 → 统一 action 契约 (PluginRenderer 只透传 @action/@error).
const onView = () =>
  emit('action', {
    type: 'view_alert',
    payload: { alert_id: realAlertID.value },
  })

const config = computed(() => {
  switch (op.value) {
    case 'acknowledge':
      return { icon: '↩️', title: '确认已撤销', hint: '告警状态已恢复, 你可以重新确认' }
    case 'ignore':
      return { icon: '↩️', title: '忽略已撤销', hint: '告警状态已恢复, 误报标记已撤回, 不再加入 ML 训练集' }
    case 'escalate':
      return { icon: '↩️', title: '升级已撤销', hint: `最后一条升级记录已撤销 (剩余 ${realRemainingEsc.value} 条). ⚠️ 值班通道已发出的通知无法撤回.` }
    default:
      return { icon: '↩️', title: '操作已撤销', hint: '' }
  }
})
</script>

<template>
  <div class="undo-card">
    <div class="undo-card__icon">{{ config.icon }}</div>
    <div class="undo-card__body">
      <div class="undo-card__title">{{ config.title }}</div>
      <div class="undo-card__row"><span>处理人:</span><b>{{ realBy }}</b></div>
      <div class="undo-card__row"><span>时间:</span><b>{{ realAt }}</b></div>
      <div class="undo-card__row">
        <span>状态:</span>
        <b class="undo-card__restored">已恢复为 {{ realRestored }}</b>
      </div>
      <div class="undo-card__hint">{{ config.hint }}</div>
      <div class="undo-card__actions">
        <Button v-if="realCardURL" variant="ghost" size="small" @click="onView">📋 查看告警</Button>
      </div>
    </div>
  </div>
</template>

<style scoped>
.undo-card {
  display: flex;
  gap: 12px;
  align-items: flex-start;
  padding: 12px 16px;
  margin: 8px 0;
  background: rgba(99, 102, 241, 0.08);
  border: 1px solid rgba(99, 102, 241, 0.3);
  border-radius: var(--radius-md);
}
.undo-card__icon { font-size: 1.4rem; line-height: 1; }
.undo-card__body { flex: 1; }
.undo-card__title { font-size: 0.95rem; font-weight: 500; color: var(--text-primary); }
.undo-card__row {
  font-size: 0.85rem;
  color: var(--text-secondary);
  margin-top: 4px;
}
.undo-card__row span { color: var(--text-muted); margin-right: 6px; }
.undo-card__restored { color: rgb(99, 102, 241); }
.undo-card__hint {
  margin-top: 6px;
  font-size: 0.8rem;
  color: var(--text-muted);
  font-style: italic;
}
.undo-card__actions { margin-top: 8px; }
</style>
