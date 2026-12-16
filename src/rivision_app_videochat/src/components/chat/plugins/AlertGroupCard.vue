<script setup lang="ts">
// =============================================================================
// P3-C (2026-10-16) 告警归并组卡片
// 客观依据: 同摄像头 5min 内同一 type 反复告警 (如徘徊), 后端归并后单独 emit
//   alert_group plugin type. 前端渲染"🔁 N 次 X (15:00-15:05)" + 展开按钮 + 整组确认.
//
// 与 AlertCard 的区别:
//   - AlertCard: 单条告警, 1 个事件 / 1 个 ID
//   - AlertGroupCard: 1 个归并组, N 条告警, N 个 ID, 1 个 group_id
// =============================================================================
import { computed, ref } from 'vue'
import type { AlertLevel } from '@/types/plugin'
import Button from '@/components/ui/Button.vue'

interface Props {
  // 来自 PluginRenderer 的 plugin prop (后端 emit 的整个 data 字典)
  plugin?: any
  // 兼容直接传
  group_id?: string
  key?: string
  type?: string
  level?: AlertLevel
  status?: string
  title?: string
  message?: string
  camera_id?: string
  // ★ P0 FIX (2026-10-22, bug #alert-card-shows-camera-id): 后端现在会 emit
  //   camera_name (如「东门A」), 优先显示它而非 cam-xxxx 机器 ID.
  camera_name?: string
  timestamp?: number
  first_at?: number
  last_at?: number
  time_range?: string
  count?: number
  alert_ids?: string[]
  snapshot_url?: string
  vlm_status?: string
  processed?: boolean
  can_ack_group?: boolean
}

const props = withDefaults(defineProps<Props>(), {
  count: 0,
  can_ack_group: true,
  level: 'medium',
  vlm_status: 'unknown',
})

const emit = defineEmits<{
  (e: 'action', action: { type: string; payload: any }): void
  (e: 'error', err: any): void
}>()

// ★ P0 FIX (2026-10-22, bug #alert-group-ack-dead):
//   之前 emit 的是具名事件 'ack_group' / 'view' / 'expand', 而
//   PluginRenderer 只透传 @action / @error → ChatMessage 也只绑 @action.
//   Vue 组件事件**不冒泡**, 所以「整组确认」按钮点击后事件被静默丢弃,
//   点了完全没反应 (与 bug #alert-card-buttons-dead 同根因).
//   现在统一 emit('action', {type, payload}), 与 store 的 case 命名严格对齐.
const onView = (alertId: string) =>
  emit('action', { type: 'view_alert', payload: { alert_id: alertId } })

const onAckGroup = () =>
  emit('action', {
    type: 'ack_group_alert',
    payload: { alert_ids: realAlertIDs.value, group_id: realGroupID.value },
  })

// 数据从 plugin 读 (后端 emit 的 data 字段)
const realTitle = computed(() => props.title || props.plugin?.title || '🔁 归并组')
const realCount = computed(() => props.count ?? props.plugin?.count ?? 0)
const realLevel = computed(() => props.level || props.plugin?.level || 'medium')
const realTimeRange = computed(() => props.time_range || props.plugin?.time_range || '')
const realAlertIDs = computed<string[]>(() => props.alert_ids || props.plugin?.alert_ids || [])
const realCameraID = computed(() => props.camera_id || props.plugin?.camera_id || '')
// ★ P0 FIX (2026-10-22): 优先显示摄像头名称(东门A), 回退到 camera_id
const realCameraName = computed(() => props.camera_name || props.plugin?.camera_name || '')
const realCameraLabel = computed(() => realCameraName.value || realCameraID.value)
const realSnapshotURL = computed(() => props.snapshot_url || props.plugin?.snapshot_url || '')
const realGroupID = computed(() => props.group_id || props.plugin?.group_id || '')
const realProcessed = computed(() => props.processed ?? props.plugin?.processed ?? false)
const realType = computed(() => props.type || props.plugin?.type || '')
const realMessage = computed(() => props.message || props.plugin?.message || '')

const expanded = ref(false)

// ★ P0 FIX (2026-10-22, bug #alert-card-empty-snapshot-box):
//   截图加载失败时藏掉整个容器, 不只藏 <img> (否则留下灰底空框).
//   后端已改为无 thumbnail 时不发 snapshot_url, 这里是前端兜底.
const groupSnapshotFailed = ref(false)
const onGroupSnapshotError = (e: Event) => {
  groupSnapshotFailed.value = true
  const el = e.target as HTMLImageElement
  el.style.display = 'none'
}

const levelConfig: Record<string, { color: string; icon: string }> = {
  low:      { color: 'info',    icon: 'ℹ️' },
  medium:   { color: 'warning', icon: '⚠️' },
  high:     { color: 'danger',  icon: '🔶' },
  critical: { color: 'danger',  icon: '🚨' },
}
const config = computed(() => levelConfig[realLevel.value] || levelConfig.medium)

const onExpand = () => {
  expanded.value = !expanded.value
  // expand 是纯前端 UI 状态切换, 不需要上报后端 —— 不再 emit 具名事件
  // (具名事件无法穿透 PluginRenderer, 且这个事件本来就没有后端语义).
}
</script>

<template>
  <div class="alert-group" :class="`alert-group--${realLevel}`">
    <!-- 头部: 归并标题 + 折叠按钮 -->
    <div class="alert-group__header">
      <span class="alert-group__icon" :class="`alert-group__icon--${realLevel}`">{{ config.icon }}</span>
      <div class="alert-group__title-block">
        <div class="alert-group__title">
          🔁 <b>{{ realType || '事件' }}</b> × <b class="alert-group__count">{{ realCount }}</b>
        </div>
        <div class="alert-group__meta">
          <span v-if="realCameraLabel">📷 {{ realCameraLabel }}</span>
          <span>⏱ {{ realTimeRange }}</span>
          <span v-if="realProcessed" class="alert-group__processed">✓ 已部分处理</span>
        </div>
      </div>
      <button class="alert-group__toggle" @click="onExpand">
        {{ expanded ? '收起' : '展开' }} {{ realCount }} 条
      </button>
    </div>

    <!-- 摘要消息 (VLM 描述全文) -->
    <div v-if="realMessage" class="alert-group__message">
      🧠 {{ realMessage }}
    </div>

    <!-- 截图 (用第一条) -->
    <div v-if="realSnapshotURL && !groupSnapshotFailed && expanded" class="alert-group__snapshot">
      <img
        :src="realSnapshotURL"
        :alt="`Group ${realGroupID} snapshot`"
        @error="onGroupSnapshotError"
      />
    </div>

    <!-- 展开后: alert IDs 列表 (前端可点回单条告警) -->
    <div v-if="expanded" class="alert-group__list">
      <div class="alert-group__list-title">组内 {{ realCount }} 条告警 ID:</div>
      <ul class="alert-group__ids">
        <li v-for="aid in realAlertIDs" :key="aid" class="alert-group__id-item">
          <code>{{ aid }}</code>
          <Button variant="ghost" size="small" @click="onView(aid)">查看</Button>
        </li>
      </ul>
    </div>

    <!-- 操作: 整组确认 -->
    <div v-if="can_ack_group && !realProcessed" class="alert-group__actions">
      <Button variant="primary" size="small" @click="onAckGroup">
        ✅ 整组确认 ({{ realCount }} 条)
      </Button>
    </div>
  </div>
</template>

<style scoped>
.alert-group {
  background: var(--bg-card);
  border: 1px solid var(--border-subtle);
  border-left: 4px solid var(--border-default);
  border-radius: var(--radius-lg);
  margin: 8px 0;
  overflow: hidden;
}
.alert-group--critical { border-left-color: var(--error); animation: pulse-border 2s ease-in-out infinite; }
.alert-group--high     { border-left-color: var(--error); }
.alert-group--medium   { border-left-color: var(--warning); }
.alert-group--low      { border-left-color: var(--info); }
.alert-group--info     { border-left-color: var(--info); }

.alert-group__header {
  display: flex;
  align-items: center;
  gap: 12px;
  padding: 12px 16px;
  background: var(--alert-bg);
  border-bottom: 1px solid var(--border-subtle);
}
.alert-group__icon {
  font-size: 1.4rem;
  padding: 6px 8px;
  border-radius: 8px;
}
.alert-group__icon--critical { background: rgba(239, 68, 68, 0.2); }
.alert-group__icon--high     { background: rgba(239, 68, 68, 0.15); }
.alert-group__icon--medium   { background: rgba(245, 158, 11, 0.15); }
.alert-group__icon--low      { background: rgba(59, 130, 246, 0.15); }
.alert-group__icon--info     { background: rgba(59, 130, 246, 0.1); }

.alert-group__title-block { flex: 1; }
.alert-group__title {
  font-size: 1rem;
  font-weight: 500;
  color: var(--text-primary);
}
.alert-group__count { color: var(--primary); }
.alert-group__meta {
  display: flex;
  gap: 12px;
  font-size: 0.8rem;
  color: var(--text-secondary);
  margin-top: 2px;
}
.alert-group__processed { color: rgb(34, 197, 94); }

.alert-group__toggle {
  padding: 4px 12px;
  background: var(--bg-tertiary);
  border: 1px solid var(--border-subtle);
  border-radius: var(--radius-sm);
  color: var(--text-primary);
  font-size: 0.85rem;
  cursor: pointer;
}
.alert-group__toggle:hover { background: var(--bg-secondary); }

.alert-group__message {
  padding: 10px 16px;
  font-size: 0.85rem;
  color: var(--text-secondary);
  background: var(--bg-secondary);
  border-bottom: 1px solid var(--border-subtle);
  line-height: 1.5;
}

.alert-group__snapshot img {
  width: 100%;
  /* ★ P0 FIX (2026-10-27, bug #alert-snapshot-cropped):
     原: max-height: 200px; object-fit: cover;
     与 AlertCard 同一根因 —— cover + 高度上限会裁切 16:9 缩略图.
     修正: 去高度上限, 让高度随宽度自适应; 用 contain 保证完整显示. */
  height: auto;
  max-height: none;
  object-fit: contain;
  display: block;
  background: var(--bg-secondary);
}

.alert-group__list {
  padding: 12px 16px;
  background: var(--bg-secondary);
  border-bottom: 1px solid var(--border-subtle);
}
.alert-group__list-title {
  font-size: 0.8rem;
  color: var(--text-muted);
  margin-bottom: 6px;
}
.alert-group__ids {
  list-style: none;
  padding: 0;
  margin: 0;
  display: flex;
  flex-direction: column;
  gap: 4px;
}
.alert-group__id-item {
  display: flex;
  align-items: center;
  gap: 8px;
  padding: 4px 8px;
  background: var(--bg-card);
  border-radius: 4px;
}
.alert-group__id-item code {
  flex: 1;
  font-family: monospace;
  font-size: 0.8rem;
  color: var(--text-primary);
}

.alert-group__actions {
  display: flex;
  gap: 8px;
  padding: 10px 16px;
  background: var(--bg-tertiary);
  border-top: 1px solid var(--border-subtle);
}

@keyframes pulse-border {
  0%, 100% { box-shadow: 0 0 0 0 rgba(239, 68, 68, 0.4); }
  50%      { box-shadow: 0 0 0 4px rgba(239, 68, 68, 0.1); }
}
</style>
