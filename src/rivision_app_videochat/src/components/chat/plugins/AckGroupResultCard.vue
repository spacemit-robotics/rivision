<script setup lang="ts">
// =============================================================================
// P0 FIX (2026-10-22, bug #alert-group-ack-dead) 整组确认回执卡片
//
// 用途: 后端 manage_alert agent 执行 batch_acknowledge 后 emit
//       ack_group_result plugin type.
//
// 为什么需要这张卡:
//   整组确认是**批量**写操作, 用户最关心「到底哪几条成了、哪几条被跳过」
//   —— 告警漏确认 = 安全漏报. 所以必须逐条展示, 不能只给一个数字.
//   旧实现 (AlertGroupCard 的 ack_group 事件) 连后端入口都没有, 更谈不上回执.
//
// 数据来源: 后端 NewDataEvent 的 data 字段被 PluginRenderer 平铺到 plugin 顶层.
//   group_id / requested / acknowledged / skipped / failed
//   skipped_ids / failed_ids / items[{alert_id,status,detail}] / by / at / can_undo
// =============================================================================
import { computed } from 'vue'
import Button from '@/components/ui/Button.vue'

interface BatchAckItem {
  alert_id: string
  status: string
  detail?: string
}

interface Props {
  plugin?: any
  group_id?: string
  requested?: number
  acknowledged?: number
  skipped?: number
  failed?: number
  skipped_ids?: string[]
  failed_ids?: string[]
  items?: BatchAckItem[]
  by?: string
  at?: string
  can_undo?: boolean
}

const props = withDefaults(defineProps<Props>(), {
  requested: 0,
  acknowledged: 0,
  skipped: 0,
  failed: 0,
  by: 'system',
})

// ---- 三层兼容取值 (后端历史上有过多种 payload 形状) ----
const src = computed<any>(() => props.plugin?.data || props.plugin?.payload || props.plugin || {})

const realGroupID = computed(() => props.group_id ?? src.value.group_id ?? '')
const realRequested = computed(() => props.requested ?? src.value.requested ?? 0)
const realAcked = computed(() => props.acknowledged ?? src.value.acknowledged ?? 0)
const realSkipped = computed(() => props.skipped ?? src.value.skipped ?? 0)
const realFailed = computed(() => props.failed ?? src.value.failed ?? 0)
const realBy = computed(() => props.by ?? src.value.by ?? 'system')
const realAt = computed(() => props.at ?? src.value.at ?? '')
const realItems = computed<BatchAckItem[]>(() => props.items ?? src.value.items ?? [])
const realCanUndo = computed(() => props.can_undo ?? src.value.can_undo ?? false)

const emit = defineEmits<{
  (e: 'action', action: { type: string; payload: any }): void
  (e: 'error', err: any): void
}>()

// 逐条明细: 优先用 items (含每条状态), 缺失时用 skipped_ids/failed_ids 兜底
const detailRows = computed(() => {
  if (realItems.value.length > 0) {
    return realItems.value.map((it) => ({
      id: it.alert_id,
      status: it.status,
      detail: it.detail || '',
    }))
  }
  const rows: Array<{ id: string; status: string; detail: string }> = []
  for (const id of props.skipped_ids ?? src.value.skipped_ids ?? []) {
    rows.push({ id, status: 'already_acknowledged', detail: '' })
  }
  for (const id of props.failed_ids ?? src.value.failed_ids ?? []) {
    rows.push({ id, status: 'not_found', detail: '' })
  }
  return rows
})

const statusMeta: Record<string, { icon: string; label: string; cls: string }> = {
  acknowledged: { icon: '✅', label: '已确认', cls: 'ack-group-result__row--ok' },
  already_acknowledged: { icon: '⏭️', label: '此前已确认 (跳过)', cls: 'ack-group-result__row--skip' },
  not_found: { icon: '❓', label: '告警不存在', cls: 'ack-group-result__row--fail' },
  failed: { icon: '❌', label: '写入失败', cls: 'ack-group-result__row--fail' },
}

const rowMeta = (status: string) =>
  statusMeta[status] || { icon: '•', label: status, cls: 'ack-group-result__row--skip' }

// ★ 撤销走**逐条** undo_acknowledge_alert, 不做"一键撤销整组":
//   1. 后端 UndoAcknowledge 有 5 分钟时间窗 + "admin 可撤任何人 / operator 只能撤自己"
//      的跨用户规则, 批量撤销会把这些逐条校验语义压扁, 容易越权.
//   2. 已有单条撤销路径 (undo_acknowledge_alert → undo_acknowledge) 是完整实现过的,
//      复用它零风险; 自造批量撤销接口等于引入一条未经测试的新写路径.
//   3. 逐条撤销的粒度对"漏确认"更友好: 成功的那几条能撤, 跳过的本来就不需要撤.
const onUndoOne = (alertId: string) =>
  emit('action', {
    type: 'undo_acknowledge_alert',
    payload: { alert_id: alertId },
  })
</script>

<template>
  <div class="ack-group-result" :class="{ 'ack-group-result--partial': realFailed > 0 || realSkipped > 0 }">
    <div class="ack-group-result__icon">{{ realFailed > 0 ? '⚠️' : '✅' }}</div>
    <div class="ack-group-result__body">
      <div class="ack-group-result__title">
        {{ realFailed > 0 ? '整组确认部分完成' : '整组确认完成' }}
      </div>

      <div class="ack-group-result__counts">
        <span class="ack-group-result__count ack-group-result__count--ok">成功 {{ realAcked }}</span>
        <span v-if="realSkipped > 0" class="ack-group-result__count ack-group-result__count--skip">
          跳过 {{ realSkipped }}
        </span>
        <span v-if="realFailed > 0" class="ack-group-result__count ack-group-result__count--fail">
          失败 {{ realFailed }}
        </span>
        <span class="ack-group-result__count">共 {{ realRequested }}</span>
      </div>

      <div class="ack-group-result__meta">
        <span>处理人: <b>{{ realBy }}</b></span>
        <span v-if="realAt">时间: <b>{{ realAt }}</b></span>
        <span v-if="realGroupID">组: <code>{{ realGroupID }}</code></span>
      </div>

      <!-- 逐条明细: 告警漏确认 = 安全漏报, 必须让用户看到每一条的结果 -->
      <!-- 逐条撤销: 复用成熟的单条 undo_acknowledge 路径 -->
      <ul v-if="detailRows.length > 0" class="ack-group-result__rows">
        <li
          v-for="row in detailRows"
          :key="row.id"
          class="ack-group-result__row"
          :class="rowMeta(row.status).cls"
        >
          <span class="ack-group-result__row-icon">{{ rowMeta(row.status).icon }}</span>
          <code class="ack-group-result__row-id">{{ row.id }}</code>
          <span class="ack-group-result__row-label">{{ rowMeta(row.status).label }}</span>
          <span v-if="row.detail" class="ack-group-result__row-detail">{{ row.detail }}</span>
          <Button
            v-if="row.status === 'acknowledged' && realCanUndo"
            variant="ghost"
            size="small"
            @click="onUndoOne(row.id)"
          >
            ↩ 撤销
          </Button>
        </li>
      </ul>

      <div v-if="realFailed > 0" class="ack-group-result__warn">
        ⚠️ 有 {{ realFailed }} 条未确认成功, 请检查告警列表.
      </div>
    </div>
  </div>
</template>

<style scoped>
.ack-group-result {
  display: flex;
  gap: 12px;
  align-items: flex-start;
  padding: 12px 16px;
  margin: 8px 0;
  background: rgba(34, 197, 94, 0.08);
  border: 1px solid rgba(34, 197, 94, 0.3);
  border-radius: var(--radius-md);
}
.ack-group-result--partial {
  background: rgba(245, 158, 11, 0.08);
  border-color: rgba(245, 158, 11, 0.3);
}
.ack-group-result__icon { font-size: 1.4rem; line-height: 1; }
.ack-group-result__body { flex: 1; min-width: 0; }
.ack-group-result__title {
  font-size: 0.95rem;
  font-weight: 500;
  color: var(--text-primary);
}
.ack-group-result__counts {
  display: flex;
  flex-wrap: wrap;
  gap: 10px;
  margin-top: 6px;
  font-size: 0.8rem;
  color: var(--text-secondary);
}
.ack-group-result__count--ok { color: rgb(34, 197, 94); font-weight: 600; }
.ack-group-result__count--skip { color: rgb(245, 158, 11); font-weight: 600; }
.ack-group-result__count--fail { color: rgb(239, 68, 68); font-weight: 600; }
.ack-group-result__meta {
  display: flex;
  flex-wrap: wrap;
  gap: 12px;
  margin-top: 4px;
  font-size: 0.8rem;
  color: var(--text-secondary);
}
.ack-group-result__rows {
  list-style: none;
  margin: 8px 0 0;
  padding: 0;
  max-height: 220px;
  overflow-y: auto;
  border: 1px solid var(--border-subtle);
  border-radius: var(--radius-sm);
}
.ack-group-result__row {
  display: flex;
  align-items: center;
  gap: 8px;
  padding: 4px 8px;
  font-size: 0.78rem;
  border-bottom: 1px solid var(--border-subtle);
}
.ack-group-result__row:last-child { border-bottom: none; }
.ack-group-result__row-id {
  flex: 1;
  min-width: 0;
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
  color: var(--text-primary);
}
.ack-group-result__row-label { color: var(--text-secondary); white-space: nowrap; }
.ack-group-result__row-detail {
  color: var(--text-muted);
  font-size: 0.72rem;
  max-width: 30%;
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
}
.ack-group-result__row--skip { background: rgba(245, 158, 11, 0.06); }
.ack-group-result__row--fail { background: rgba(239, 68, 68, 0.06); }
.ack-group-result__warn {
  margin-top: 8px;
  font-size: 0.8rem;
  color: rgb(239, 68, 68);
}
.ack-group-result__actions { margin-top: 8px; }
.ack-group-result__hint {
  font-size: 0.78rem;
  color: var(--text-muted);
}
</style>
