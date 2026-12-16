<script setup lang="ts">
/**
 * P1: UserFormCard plugin
 * 用于 manage_users Agent 的 create / update 操作的 UI 渲染.
 * 把 LLM 推过来的 data 事件 (user_list, user_detail, user_created, user_updated) 渲染为可读卡片.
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

function onDisable(userId: string) {
  emit('action', { type: 'user.disable', payload: { user_id: userId } })
}
function onDelete(userId: string) {
  emit('action', { type: 'user.delete', payload: { user_id: userId } })
}
function onResetPassword(userId: string) {
  emit('action', { type: 'user.reset_password', payload: { user_id: userId } })
}
</script>

<template>
  <div class="user-card">
    <div v-if="type === 'user_list'" class="user-card__list">
      <div class="user-card__header">
        <span class="user-card__title">👥 用户列表</span>
        <span class="user-card__count">共 {{ data?.data?.total || 0 }} 人</span>
      </div>
      <div v-for="u in data?.data?.users || []" :key="u.id" class="user-row">
        <div class="user-row__info">
          <span class="user-row__name">{{ u.username }}</span>
          <span class="user-row__role" :class="`user-row__role--${u.role}`">{{ u.role }}</span>
          <span v-if="!u.enabled" class="user-row__disabled">已禁用</span>
        </div>
        <div class="user-row__actions">
          <button
            class="user-row__btn"
            :disabled="!u.enabled"
            @click="onDisable(u.id)"
            title="禁用"
          >
            🚫
          </button>
          <button class="user-row__btn" @click="onResetPassword(u.id)" title="重置密码">
            🔑
          </button>
          <button class="user-row__btn user-row__btn--danger" @click="onDelete(u.id)" title="删除">
            🗑️
          </button>
        </div>
      </div>
      <p v-if="(data?.data?.users || []).length === 0" class="user-card__empty">暂无用户</p>
    </div>

    <div v-else-if="type === 'user_detail'" class="user-card__detail">
      <h4>{{ data?.data?.username }}</h4>
      <dl>
        <dt>ID</dt>
        <dd>{{ data?.data?.id }}</dd>
        <dt>邮箱</dt>
        <dd>{{ data?.data?.email || '—' }}</dd>
        <dt>角色</dt>
        <dd>{{ data?.data?.role }}</dd>
        <dt>状态</dt>
        <dd>{{ data?.data?.enabled ? '✅ 启用' : '❌ 禁用' }}</dd>
        <dt>最后登录</dt>
        <dd>
          {{
            data?.data?.last_login_at
              ? new Date(data.data.last_login_at * 1000).toLocaleString()
              : '从未'
          }}
        </dd>
      </dl>
    </div>

    <div v-else-if="type === 'user_created'" class="user-card__success">
      ✅ 已创建用户 <strong>{{ data?.data?.username }}</strong>
      <small>(id: {{ data?.data?.id }}, role: {{ data?.data?.role }})</small>
    </div>

    <div v-else-if="type === 'user_updated'" class="user-card__success">
      ✅ 已更新用户 <strong>{{ data?.data?.username }}</strong>
    </div>

    <div v-else-if="type === 'user_deleted'" class="user-card__success">
      🗑️ 已删除用户 {{ data?.data?.id }}
    </div>

    <div v-else-if="type === 'password_reset'" class="user-card__success">
      🔑 已重置用户 <strong>{{ data?.data?.id }}</strong> 的密码
    </div>

    <div v-else class="user-card__raw">
      <pre>{{ JSON.stringify(data, null, 2) }}</pre>
    </div>
  </div>
</template>

<style scoped>
.user-card {
  background: var(--bg-card);
  border: 1px solid var(--border-subtle);
  border-radius: var(--radius-md);
  padding: 14px 16px;
  margin: 4px 0;
  max-width: 520px;
}

.user-card__header {
  display: flex;
  justify-content: space-between;
  align-items: center;
  margin-bottom: 10px;
  font-size: 0.9rem;
  color: var(--text-secondary);
}
.user-card__title {
  font-weight: 600;
  color: var(--text-primary);
}
.user-card__count {
  font-size: 0.8rem;
  background: var(--bg-subtle);
  padding: 2px 8px;
  border-radius: 999px;
}

.user-row {
  display: flex;
  justify-content: space-between;
  align-items: center;
  padding: 8px 0;
  border-bottom: 1px solid var(--border-subtle);
}
.user-row:last-child {
  border-bottom: none;
}
.user-row__info {
  display: flex;
  align-items: center;
  gap: 8px;
}
.user-row__name {
  font-weight: 500;
  color: var(--text-primary);
}
.user-row__role {
  font-size: 0.72rem;
  padding: 1px 6px;
  border-radius: 4px;
  background: var(--bg-subtle);
  color: var(--text-secondary);
}
.user-row__role--admin {
  background: rgba(239, 68, 68, 0.15);
  color: #ef4444;
}
.user-row__role--operator {
  background: rgba(99, 102, 241, 0.15);
  color: var(--primary-600);
}
.user-row__role--viewer {
  background: rgba(16, 185, 129, 0.15);
  color: #10b981;
}
.user-row__disabled {
  font-size: 0.72rem;
  color: #ef4444;
}

.user-row__actions {
  display: flex;
  gap: 4px;
}
.user-row__btn {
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
.user-row__btn:hover:not(:disabled) {
  background: var(--border-subtle);
}
.user-row__btn:disabled {
  opacity: 0.4;
  cursor: not-allowed;
}
.user-row__btn--danger:hover {
  background: rgba(239, 68, 68, 0.2);
}

.user-card__detail h4 {
  margin: 0 0 8px 0;
  color: var(--text-primary);
}
.user-card__detail dl {
  display: grid;
  grid-template-columns: max-content 1fr;
  gap: 4px 12px;
  margin: 0;
  font-size: 0.85rem;
}
.user-card__detail dt {
  color: var(--text-secondary);
}
.user-card__detail dd {
  margin: 0;
  color: var(--text-primary);
}

.user-card__success {
  font-size: 0.9rem;
  color: var(--text-primary);
}
.user-card__success small {
  display: block;
  color: var(--text-secondary);
  font-size: 0.78rem;
  margin-top: 4px;
}

.user-card__empty {
  color: var(--text-muted);
  text-align: center;
  padding: 16px;
  margin: 0;
  font-size: 0.85rem;
}

.user-card__raw pre {
  font-size: 0.75rem;
  color: var(--text-secondary);
  background: var(--bg-subtle);
  padding: 8px;
  border-radius: 4px;
  overflow-x: auto;
  margin: 0;
}
</style>
