<script setup lang="ts">
/**
 * P1: AgentFormCard plugin
 * 用于 manage_agents Agent 的 list / enable / disable / stats / audit 的 UI 渲染.
 */
import { computed } from 'vue'

const props = defineProps<{
  plugin: any
  compact?: boolean
  isLastConv?: boolean
}>()

const emit = defineEmits<{
  (e: 'action', action: { type: string; payload: any }): void
  (e: 'error', error: any): void
}>()

const data = computed(() => props.plugin?.data || {})
const type = computed(() => data.value?.type || '')

function onDisable(name: string) {
  emit('action', { type: 'agent.disable', payload: { agent_name: name } })
}
function onEnable(name: string) {
  emit('action', { type: 'agent.enable', payload: { agent_name: name } })
}
</script>

<template>
  <div class="agent-card">
    <div v-if="type === 'agent_list'" class="agent-card__list">
      <div class="agent-card__header">
        <span class="agent-card__title">🤖 Agent 列表</span>
        <span class="agent-card__count"
          >可见 {{ data?.data?.visible_count }} / 总计 {{ data?.data?.total }}</span
        >
      </div>
      <div v-for="a in data?.data?.agents || []" :key="a.name" class="agent-row">
        <div class="agent-row__info">
          <span class="agent-row__name">{{ a.name }}</span>
          <span v-if="a.enabled" class="agent-row__status">✅</span>
          <span v-else class="agent-row__status agent-row__status--off">⛔</span>
          <span v-if="!a.visible_to_role" class="agent-row__restricted">对你不可见</span>
        </div>
        <div class="agent-row__actions">
          <button
            v-if="a.enabled"
            class="agent-row__btn"
            @click="onDisable(a.name)"
            title="禁用"
            :disabled="!a.visible_to_role"
          >
            ⛔
          </button>
          <button
            v-else
            class="agent-row__btn agent-row__btn--enable"
            @click="onEnable(a.name)"
            title="启用"
            :disabled="!a.visible_to_role"
          >
            ✅
          </button>
        </div>
      </div>
    </div>

    <div v-else-if="type === 'agent_status'" class="agent-card__success">
      <strong>{{ data?.data?.agent }}</strong
      >: {{ data?.data?.enabled ? '✅ 已启用' : '⛔ 已禁用' }}
    </div>

    <div v-else-if="type === 'agent_stats'" class="agent-card__stats">
      <div class="stats-grid">
        <div class="stat-item">
          <span class="stat-item__label">总数</span>
          <span class="stat-item__value">{{ data?.data?.total }}</span>
        </div>
        <div class="stat-item stat-item--ok">
          <span class="stat-item__label">启用</span>
          <span class="stat-item__value">{{ data?.data?.enabled }}</span>
        </div>
        <div class="stat-item stat-item--off">
          <span class="stat-item__label">禁用</span>
          <span class="stat-item__value">{{ data?.data?.disabled }}</span>
        </div>
      </div>
    </div>

    <div v-else-if="type === 'agent_detail'" class="agent-card__detail">
      <h4>{{ data?.data?.name }}</h4>
      <p class="desc">{{ data?.data?.description }}</p>
      <div class="meta">
        <span>启用: {{ data?.data?.enabled ? '✅' : '⛔' }}</span>
      </div>
    </div>

    <div v-else-if="type === 'audit_log'" class="agent-card__audit">
      <div class="agent-card__header">
        <span class="agent-card__title">📜 审计日志</span>
        <span class="agent-card__count">{{ data?.data?.count || 0 }} 条</span>
      </div>
      <div v-for="e in data?.data?.entries || []" :key="e.id" class="audit-row">
        <span class="audit-row__time">{{ new Date(e.timestamp * 1000).toLocaleString() }}</span>
        <span class="audit-row__user">{{ e.username || e.user_id }}</span>
        <span class="audit-row__action">{{ e.action }}</span>
        <span v-if="e.target_id" class="audit-row__target">→ {{ e.target_id }}</span>
        <span class="audit-row__result" :class="`audit-row__result--${e.result}`">{{ e.result }}</span>
      </div>
    </div>

    <div v-else class="agent-card__raw">
      <pre>{{ JSON.stringify(data, null, 2) }}</pre>
    </div>
  </div>
</template>

<style scoped>
.agent-card {
  background: var(--bg-card);
  border: 1px solid var(--border-subtle);
  border-radius: var(--radius-md);
  padding: 14px 16px;
  margin: 4px 0;
  max-width: 560px;
}
.agent-card__header {
  display: flex;
  justify-content: space-between;
  align-items: center;
  margin-bottom: 10px;
  font-size: 0.9rem;
  color: var(--text-secondary);
}
.agent-card__title {
  font-weight: 600;
  color: var(--text-primary);
}
.agent-card__count {
  font-size: 0.8rem;
  background: var(--bg-subtle);
  padding: 2px 8px;
  border-radius: 999px;
}
.agent-row {
  display: flex;
  justify-content: space-between;
  align-items: center;
  padding: 6px 0;
  border-bottom: 1px solid var(--border-subtle);
}
.agent-row:last-child {
  border-bottom: none;
}
.agent-row__info {
  display: flex;
  align-items: center;
  gap: 8px;
}
.agent-row__name {
  font-family: var(--font-mono, monospace);
  font-size: 0.88rem;
  color: var(--text-primary);
}
.agent-row__status {
  font-size: 0.9rem;
}
.agent-row__status--off {
  opacity: 0.6;
}
.agent-row__restricted {
  font-size: 0.72rem;
  color: #ef4444;
  background: rgba(239, 68, 68, 0.1);
  padding: 1px 6px;
  border-radius: 4px;
}
.agent-row__actions {
  display: flex;
  gap: 4px;
}
.agent-row__btn {
  background: var(--bg-subtle);
  border: none;
  border-radius: 4px;
  width: 28px;
  height: 28px;
  cursor: pointer;
  font-size: 0.85rem;
  display: flex;
  align-items: center;
  justify-content: center;
}
.agent-row__btn:disabled {
  opacity: 0.4;
  cursor: not-allowed;
}
.agent-row__btn--enable:hover {
  background: rgba(16, 185, 129, 0.2);
}
.agent-card__success {
  font-size: 0.9rem;
}
.agent-card__stats {
  padding: 4px 0;
}
.stats-grid {
  display: grid;
  grid-template-columns: repeat(3, 1fr);
  gap: 8px;
}
.stat-item {
  background: var(--bg-subtle);
  border-radius: var(--radius-sm);
  padding: 8px 12px;
  text-align: center;
}
.stat-item__label {
  display: block;
  font-size: 0.78rem;
  color: var(--text-secondary);
  margin-bottom: 2px;
}
.stat-item__value {
  display: block;
  font-size: 1.5rem;
  font-weight: 700;
  color: var(--text-primary);
}
.stat-item--ok .stat-item__value {
  color: #10b981;
}
.stat-item--off .stat-item__value {
  color: #ef4444;
}
.agent-card__detail h4 {
  margin: 0 0 6px 0;
  font-family: var(--font-mono, monospace);
}
.agent-card__detail .desc {
  margin: 0 0 6px 0;
  font-size: 0.85rem;
  color: var(--text-secondary);
}
.agent-card__detail .meta {
  font-size: 0.8rem;
  color: var(--text-muted);
}
.audit-row {
  display: grid;
  grid-template-columns: max-content max-content 1fr max-content max-content;
  gap: 8px;
  align-items: center;
  padding: 4px 0;
  font-size: 0.78rem;
  border-bottom: 1px solid var(--border-subtle);
}
.audit-row:last-child {
  border-bottom: none;
}
.audit-row__time {
  color: var(--text-muted);
  font-family: var(--font-mono, monospace);
}
.audit-row__user {
  color: var(--primary-600);
}
.audit-row__action {
  color: var(--text-primary);
  font-family: var(--font-mono, monospace);
}
.audit-row__target {
  color: var(--text-secondary);
}
.audit-row__result {
  padding: 1px 6px;
  border-radius: 4px;
  font-size: 0.72rem;
}
.audit-row__result--success {
  background: rgba(16, 185, 129, 0.15);
  color: #10b981;
}
.audit-row__result--failure,
.audit-row__result--blocked {
  background: rgba(239, 68, 68, 0.15);
  color: #ef4444;
}
.agent-card__raw pre {
  font-size: 0.75rem;
  color: var(--text-secondary);
  background: var(--bg-subtle);
  padding: 8px;
  border-radius: 4px;
  overflow-x: auto;
  margin: 0;
}
</style>
