<script setup lang="ts">
/**
 * UsersView.vue - admin 用户管理 (视频知识智能助手 设置 → 用户管理 tab)
 *
 * 功能:
 *   - 列出所有用户 (admin-only)
 *   - 创建用户 (username + password + role + email)
 *   - 编辑: 改 email / role / 启停
 *   - 重置密码
 *   - 删除 (自我保护 + last-admin 保护由后端处理)
 *   - 过滤: 角色 / 启用状态
 *
 * 2026-10-14 P2: 视频知识智能助手 admin 用户管理
 */
import { ref, computed, onMounted } from 'vue'
import { storeToRefs } from 'pinia'
import { useAuthStore } from '@/stores/auth'
import { usersApi, type User } from '@/api/users'
import Button from '@/components/ui/Button.vue'
import Empty from '@/components/ui/Empty.vue'

const authStore = useAuthStore()
const { user: currentUser } = storeToRefs(authStore)

// ====== 状态 ======
const loading = ref(false)
const error = ref<string | null>(null)
const users = ref<User[]>([])
const filterRole = ref('')
const filterEnabled = ref('')
const selectedIds = ref<Set<string>>(new Set())

// ====== 弹窗 ======
const showForm = ref(false)
const editing = ref<User | null>(null)
const showResetPwd = ref(false)
const showDeleteConfirm = ref(false)
const toDelete = ref<User | null>(null)

// ====== 表单 ======
const form = ref({
  username: '',
  password: '',
  role: 'viewer',
  email: '',
})

// ====== 重置密码 ======
const newPassword = ref('')
const pwdError = ref<string | null>(null)

// ====== 是否是 admin ======
const isAdmin = computed(() => currentUser.value?.role === 'admin')

// ====== 加载 ======
async function load() {
  if (!isAdmin.value) {
    error.value = '需要 admin 权限才能访问用户管理'
    return
  }
  loading.value = true
  error.value = null
  try {
    const params: { role?: string; enabled?: boolean; limit: number } = { limit: 100 }
    if (filterRole.value) params.role = filterRole.value
    if (filterEnabled.value !== '') params.enabled = filterEnabled.value === 'true'
    const res = await usersApi.getUsers(params)
    users.value = res.users || []
  } catch (e: any) {
    error.value = e?.response?.data?.error || e?.message || '加载用户失败'
  } finally {
    loading.value = false
  }
}

onMounted(() => {
  load()
})

// ====== 统计 ======
const stats = computed(() => ({
  total: users.value.length,
  admin: users.value.filter((u) => u.role === 'admin').length,
  enabled: users.value.filter((u) => u.enabled).length,
  online: users.value.filter((u) => {
    if (!u.last_login_at) return false
    return Date.now() / 1000 - u.last_login_at < 7 * 86400
  }).length,
}))

// ====== 过滤后列表 ======
const filteredUsers = computed(() => users.value)

// ====== 操作 ======
function openCreate() {
  editing.value = null
  form.value = { username: '', password: '', role: 'viewer', email: '' }
  showForm.value = true
}

function openEdit(u: User) {
  editing.value = u
  form.value = { username: u.username, password: '', role: u.role, email: u.email || '' }
  showForm.value = true
}

function openResetPwd(u: User) {
  editing.value = u
  newPassword.value = ''
  pwdError.value = null
  showResetPwd.value = true
}

function askDelete(u: User) {
  toDelete.value = u
  showDeleteConfirm.value = true
}

async function onSubmit() {
  if (!editing.value) {
    // 创建
    if (!form.value.username.trim()) {
      error.value = '请填写用户名'
      return
    }
    if (form.value.username.length < 3) {
      error.value = '用户名至少 3 字符'
      return
    }
    if (!form.value.password || form.value.password.length < 8) {
      error.value = '密码至少 8 字符'
      return
    }
    try {
      await usersApi.createUser({
        username: form.value.username.trim(),
        password: form.value.password,
        role: form.value.role,
        email: form.value.email.trim() || undefined,
      })
      showForm.value = false
      load()
    } catch (e: any) {
      error.value = e?.response?.data?.error || e?.message || '创建失败'
    }
  } else {
    // 编辑 (只改 email/role/enabled)
    try {
      await usersApi.updateUser(editing.value.id, {
        email: form.value.email.trim() || undefined,
        role: form.value.role,
      })
      showForm.value = false
      load()
    } catch (e: any) {
      error.value = e?.response?.data?.error || e?.message || '更新失败'
    }
  }
}

async function onResetPwd() {
  if (!editing.value) return
  if (!newPassword.value || newPassword.value.length < 8) {
    pwdError.value = '密码至少 8 字符'
    return
  }
  try {
    await usersApi.resetPassword(editing.value.id, newPassword.value)
    showResetPwd.value = false
  } catch (e: any) {
    pwdError.value = e?.response?.data?.error || e?.message || '重置失败'
  }
}

async function toggleEnabled(u: User) {
  try {
    await usersApi.updateUser(u.id, { enabled: !u.enabled })
    load()
  } catch (e: any) {
    error.value = e?.response?.data?.error || e?.message || '启停失败'
  }
}

async function confirmDelete() {
  if (!toDelete.value) return
  try {
    await usersApi.deleteUser(toDelete.value.id)
    showDeleteConfirm.value = false
    toDelete.value = null
    load()
  } catch (e: any) {
    error.value = e?.response?.data?.error || e?.message || '删除失败'
    showDeleteConfirm.value = false
    toDelete.value = null
  }
}

// ====== 格式化时间 ======
function formatTime(ts?: number): string {
  if (!ts) return '从未'
  const d = new Date(ts * 1000)
  return d.toLocaleString('zh-CN', { hour12: false })
}

function roleBadgeClass(role: string): string {
  switch (role) {
    case 'admin': return 'role-badge role-badge--admin'
    case 'operator': return 'role-badge role-badge--operator'
    case 'viewer': return 'role-badge role-badge--viewer'
    case 'api': return 'role-badge role-badge--api'
    default: return 'role-badge'
  }
}

function roleLabel(role: string): string {
  switch (role) {
    case 'admin': return '管理员'
    case 'operator': return '操作员'
    case 'viewer': return '观察员'
    case 'api': return 'API'
    default: return role
  }
}
</script>

<template>
  <div class="users-view">
    <!-- Header -->
    <header class="users-view__header">
      <div>
        <h1 class="users-view__title">👥 用户管理</h1>
        <p class="users-view__subtitle">
          创建、编辑、启停用户, 重置密码
          <span class="users-view__count">({{ stats.total }} 个用户, {{ stats.admin }} 个 admin)</span>
        </p>
      </div>
      <Button v-if="isAdmin" @click="openCreate">➕ 创建用户</Button>
    </header>

    <!-- 错误提示 -->
    <div v-if="error" class="users-view__error">
      ⚠️ {{ error }}
      <button @click="error = null" class="users-view__error-close">×</button>
    </div>

    <!-- 权限不足 -->
    <div v-if="!isAdmin" class="users-view__no-permission">
      🔒 当前用户 ({{ currentUser?.username }}) 不是 admin, 无法访问用户管理
    </div>

    <template v-else>
      <!-- 统计 -->
      <div class="users-view__stats">
        <div class="stat-card">
          <div class="stat-card__label">总数</div>
          <div class="stat-card__value">{{ stats.total }}</div>
        </div>
        <div class="stat-card stat-card--success">
          <div class="stat-card__label">启用</div>
          <div class="stat-card__value">{{ stats.enabled }}</div>
        </div>
        <div class="stat-card stat-card--info">
          <div class="stat-card__label">Admin</div>
          <div class="stat-card__value">{{ stats.admin }}</div>
        </div>
        <div class="stat-card">
          <div class="stat-card__label">7天内活跃</div>
          <div class="stat-card__value">{{ stats.online }}</div>
        </div>
      </div>

      <!-- 过滤 -->
      <div class="users-view__filters">
        <select v-model="filterRole" class="users-view__select" @change="load">
          <option value="">全部角色</option>
          <option value="admin">管理员</option>
          <option value="operator">操作员</option>
          <option value="viewer">观察员</option>
          <option value="api">API</option>
        </select>
        <select v-model="filterEnabled" class="users-view__select" @change="load">
          <option value="">全部状态</option>
          <option value="true">已启用</option>
          <option value="false">已停用</option>
        </select>
        <Button variant="ghost" :disabled="loading" @click="load">
          {{ loading ? '加载中…' : '🔄 刷新' }}
        </Button>
      </div>

      <!-- 表格 -->
      <div v-if="loading && users.length === 0" class="users-view__status">加载中…</div>
      <Empty v-else-if="users.length === 0" description="暂无用户" />
      <table v-else class="users-table">
        <thead>
          <tr>
            <th>用户名</th>
            <th>角色</th>
            <th>邮箱</th>
            <th>状态</th>
            <th>最后登录</th>
            <th>创建时间</th>
            <th>操作</th>
          </tr>
        </thead>
        <tbody>
          <tr
            v-for="u in filteredUsers"
            :key="u.id"
            :class="{ 'users-table__row--disabled': !u.enabled }"
          >
            <td>
              <strong>{{ u.username }}</strong>
              <span v-if="u.id === currentUser?.id" class="users-table__self-tag">你</span>
            </td>
            <td><span :class="roleBadgeClass(u.role)">{{ roleLabel(u.role) }}</span></td>
            <td class="users-table__email">{{ u.email || '—' }}</td>
            <td>
              <button
                class="enable-toggle"
                :class="{ 'enable-toggle--on': u.enabled }"
                :disabled="u.id === currentUser?.id"
                :title="u.id === currentUser?.id ? '不能禁用自己的账号' : (u.enabled ? '点击停用' : '点击启用')"
                @click="toggleEnabled(u)"
              >
                {{ u.enabled ? '● 启用' : '○ 停用' }}
              </button>
            </td>
            <td class="users-table__time">{{ formatTime(u.last_login_at) }}</td>
            <td class="users-table__time">{{ formatTime(u.created_at) }}</td>
            <td class="users-table__actions">
              <button class="link" @click="openEdit(u)">编辑</button>
              <button class="link" @click="openResetPwd(u)">重置密码</button>
              <button
                class="link link--danger"
                :disabled="u.id === currentUser?.id"
                :title="u.id === currentUser?.id ? '不能删除自己' : '删除'"
                @click="askDelete(u)"
              >删除</button>
            </td>
          </tr>
        </tbody>
      </table>
    </template>

    <!-- 创建/编辑用户弹窗 -->
    <Teleport to="body">
      <div v-if="showForm" class="rv-modal" @click.self="showForm = false">
        <div class="rv-modal__content">
          <div class="rv-modal__header">
            <h3 class="rv-modal__title">{{ editing ? '编辑用户' : '创建用户' }}</h3>
            <button class="rv-modal__close" @click="showForm = false">×</button>
          </div>
          <div class="rv-modal__body">
            <div class="form-row">
              <label class="form-label">用户名 <span class="required">*</span></label>
              <input
                v-model="form.username"
                type="text"
                class="form-input"
                :disabled="!!editing"
                placeholder="例: operator01"
                maxlength="64"
              />
              <p v-if="editing" class="form-hint">用户名不可修改</p>
            </div>

            <div v-if="!editing" class="form-row">
              <label class="form-label">密码 <span class="required">*</span></label>
              <input
                v-model="form.password"
                type="password"
                class="form-input"
                placeholder="至少 8 字符"
              />
            </div>

            <div class="form-row">
              <label class="form-label">角色 <span class="required">*</span></label>
              <select v-model="form.role" class="form-input">
                <option value="admin">管理员 (admin)</option>
                <option value="operator">操作员 (operator)</option>
                <option value="viewer">观察员 (viewer)</option>
                <option value="api">API</option>
              </select>
              <p class="form-hint">
                <span v-if="form.role === 'admin'">⚠️ 拥有完整系统权限, 包括管理 Agent/用户</span>
                <span v-else-if="form.role === 'operator'">可执行业务操作, 不能管理 Agent/用户</span>
                <span v-else-if="form.role === 'viewer'">只读权限, 仅可查看</span>
                <span v-else>仅用于 API 调用, 无登录权限</span>
              </p>
            </div>

            <div class="form-row">
              <label class="form-label">邮箱</label>
              <input
                v-model="form.email"
                type="email"
                class="form-input"
                placeholder="可选, 例: user@example.com"
              />
            </div>
          </div>
          <div class="rv-modal__footer">
            <Button variant="ghost" @click="showForm = false">取消</Button>
            <Button @click="onSubmit">{{ editing ? '保存' : '创建' }}</Button>
          </div>
        </div>
      </div>
    </Teleport>

    <!-- 重置密码弹窗 -->
    <Teleport to="body">
      <div v-if="showResetPwd" class="rv-modal" @click.self="showResetPwd = false">
        <div class="rv-modal__content rv-modal__content--small">
          <div class="rv-modal__header">
            <h3 class="rv-modal__title">重置密码: {{ editing?.username }}</h3>
            <button class="rv-modal__close" @click="showResetPwd = false">×</button>
          </div>
          <div class="rv-modal__body">
            <div class="form-row">
              <label class="form-label">新密码 <span class="required">*</span></label>
              <input
                v-model="newPassword"
                type="password"
                class="form-input"
                placeholder="至少 8 字符"
              />
            </div>
            <p v-if="pwdError" class="form-error">⚠️ {{ pwdError }}</p>
          </div>
          <div class="rv-modal__footer">
            <Button variant="ghost" @click="showResetPwd = false">取消</Button>
            <Button @click="onResetPwd">重置</Button>
          </div>
        </div>
      </div>
    </Teleport>

    <!-- 删除确认 -->
    <Teleport to="body">
      <div v-if="showDeleteConfirm" class="rv-modal" @click.self="showDeleteConfirm = false">
        <div class="rv-modal__content rv-modal__content--small">
          <div class="rv-modal__header">
            <h3 class="rv-modal__title">确认删除</h3>
            <button class="rv-modal__close" @click="showDeleteConfirm = false">×</button>
          </div>
          <div class="rv-modal__body">
            <p>即将删除用户 <strong>{{ toDelete?.username }}</strong> (id: {{ toDelete?.id }})</p>
            <p class="form-hint">此操作不可恢复, 用户的所有数据会一并清除</p>
          </div>
          <div class="rv-modal__footer">
            <Button variant="ghost" @click="showDeleteConfirm = false">取消</Button>
            <Button @click="confirmDelete">确认删除</Button>
          </div>
        </div>
      </div>
    </Teleport>
  </div>
</template>

<style scoped lang="scss">
.users-view {
  flex: 1;
  overflow-y: auto;
  background: var(--bg-primary);
  padding: 24px;
  width: 100%;
  max-width: 100%;
}

.users-view__header {
  max-width: 100%;
  margin: 0 auto 24px;
  display: flex;
  align-items: center;
  justify-content: space-between;
}

.users-view__title {
  font-size: 1.5rem;
  font-weight: 700;
  color: var(--text-primary);
  margin: 0 0 4px;
}

.users-view__subtitle {
  font-size: 0.9rem;
  color: var(--text-secondary);
  margin: 0;
}

.users-view__count {
  margin-left: 8px;
  color: var(--text-muted);
  font-size: 0.85rem;
}

.users-view__error {
  background: rgba(239, 68, 68, 0.1);
  border: 1px solid rgba(239, 68, 68, 0.3);
  color: var(--error, #ef4444);
  padding: 10px 16px;
  border-radius: var(--radius-sm);
  margin-bottom: 16px;
  display: flex;
  align-items: center;
  justify-content: space-between;
}

.users-view__error-close {
  background: transparent;
  border: none;
  color: inherit;
  font-size: 1.2rem;
  cursor: pointer;
  padding: 0;
  line-height: 1;
}

.users-view__no-permission {
  text-align: center;
  padding: 60px 20px;
  color: var(--text-muted);
  font-size: 0.95rem;
}

.users-view__stats {
  max-width: 100%;
  margin: 0 auto 16px;
  display: grid;
  grid-template-columns: repeat(auto-fit, minmax(140px, 1fr));
  gap: 12px;
}

.stat-card {
  background: var(--bg-card);
  border: 1px solid var(--border-subtle);
  border-radius: var(--radius-md);
  padding: 12px 16px;
}

.stat-card__label {
  font-size: 0.78rem;
  color: var(--text-muted);
  font-weight: 500;
  margin-bottom: 4px;
}

.stat-card__value {
  font-size: 1.5rem;
  font-weight: 700;
  color: var(--text-primary);
}

.stat-card--success .stat-card__value { color: var(--success, #10b981); }
.stat-card--info    .stat-card__value { color: var(--primary-500, #6366f1); }
.stat-card--error   .stat-card__value { color: var(--error, #ef4444); }

.users-view__filters {
  max-width: 100%;
  margin: 0 auto 16px;
  display: flex;
  gap: 8px;
  align-items: center;
}

.users-view__select {
  padding: 6px 12px;
  background: var(--bg-card);
  border: 1px solid var(--border-subtle);
  border-radius: var(--radius-sm);
  color: var(--text-primary);
  font-size: 0.85rem;
  cursor: pointer;
}

.users-view__status {
  max-width: 100%;
  margin: 40px auto;
  text-align: center;
  color: var(--text-muted);
  font-size: 0.95rem;
}

.users-table {
  max-width: 100%;
  margin: 0 auto;
  width: 100%;
  border-collapse: collapse;
  background: var(--bg-card);
  border: 1px solid var(--border-subtle);
  border-radius: var(--radius-md);
  overflow: hidden;
}

.users-table th {
  text-align: left;
  padding: 10px 12px;
  background: var(--bg-subtle);
  font-size: 0.78rem;
  font-weight: 600;
  color: var(--text-muted);
  text-transform: uppercase;
  letter-spacing: 0.04em;
  border-bottom: 1px solid var(--border-subtle);
}

.users-table td {
  padding: 10px 12px;
  font-size: 0.9rem;
  color: var(--text-primary);
  border-bottom: 1px solid var(--border-subtle);
  vertical-align: middle;
}

.users-table tr:last-child td { border-bottom: none; }
.users-table tr:hover td { background: var(--bg-subtle); }

.users-table__row--disabled td { opacity: 0.5; }

.users-table__self-tag {
  display: inline-block;
  margin-left: 6px;
  font-size: 0.7rem;
  padding: 1px 6px;
  border-radius: 3px;
  background: rgba(99, 102, 241, 0.15);
  color: var(--primary-600, #4f46e5);
  font-weight: 600;
}

.users-table__email { color: var(--text-secondary); font-family: var(--font-mono, monospace); font-size: 0.82rem; }
.users-table__time  { color: var(--text-muted); font-size: 0.8rem; font-family: var(--font-mono, monospace); }

.users-table__actions {
  display: flex;
  gap: 8px;
  flex-wrap: wrap;
}

.link {
  background: transparent;
  border: none;
  color: var(--primary-600, #4f46e5);
  font-size: 0.82rem;
  cursor: pointer;
  padding: 0;
  text-decoration: none;
}
.link:hover { text-decoration: underline; }
.link:disabled { color: var(--text-muted); cursor: not-allowed; }
.link--danger { color: var(--error, #ef4444); }

/* 角色 badge */
.role-badge {
  display: inline-block;
  font-size: 0.78rem;
  padding: 2px 8px;
  border-radius: 10px;
  font-weight: 600;
}
.role-badge--admin    { background: rgba(239, 68, 68, 0.12); color: #ef4444; }
.role-badge--operator { background: rgba(245, 158, 11, 0.12); color: #f59e0b; }
.role-badge--viewer   { background: rgba(99, 102, 241, 0.12); color: #6366f1; }
.role-badge--api      { background: rgba(107, 114, 128, 0.12); color: #6b7280; }

/* 启停 toggle */
.enable-toggle {
  background: transparent;
  border: 1px solid var(--border-subtle);
  border-radius: 10px;
  padding: 2px 10px;
  font-size: 0.78rem;
  cursor: pointer;
  color: var(--text-muted);
  font-weight: 600;
}
.enable-toggle--on {
  background: rgba(16, 185, 129, 0.12);
  border-color: var(--success, #10b981);
  color: var(--success, #10b981);
}
.enable-toggle:disabled {
  opacity: 0.5;
  cursor: not-allowed;
}

/* Modal 复用 CameraManageView 风格 */
.rv-modal {
  position: fixed; inset: 0;
  background: rgba(0, 0, 0, 0.5);
  display: flex; align-items: center; justify-content: center;
  z-index: 1000;
}
.rv-modal__content {
  background: var(--bg-card);
  border-radius: var(--radius-md);
  width: 480px;
  max-width: 90vw;
  max-height: 90vh;
  display: flex;
  flex-direction: column;
}
.rv-modal__content--small { width: 380px; }
.rv-modal__header {
  display: flex; align-items: center; justify-content: space-between;
  padding: 14px 20px;
  border-bottom: 1px solid var(--border-subtle);
}
.rv-modal__title { font-size: 1rem; font-weight: 600; margin: 0; }
.rv-modal__close {
  background: transparent; border: none; font-size: 1.4rem; cursor: pointer;
  color: var(--text-muted); line-height: 1;
}
.rv-modal__close:hover { color: var(--text-primary); }
.rv-modal__body { padding: 16px 20px; overflow-y: auto; display: flex; flex-direction: column; gap: 14px; }
.rv-modal__footer {
  display: flex; justify-content: flex-end; gap: 8px;
  padding: 12px 20px; border-top: 1px solid var(--border-subtle);
}

.form-row { display: flex; flex-direction: column; gap: 4px; }
.form-label { font-size: 0.85rem; color: var(--text-secondary); font-weight: 500; }
.required { color: var(--error, #ef4444); }
.form-input {
  background: var(--bg-secondary);
  border: 1px solid var(--border-subtle);
  border-radius: var(--radius-sm);
  color: var(--text-primary);
  padding: 8px 12px;
  font-size: 0.9rem;
  font-family: var(--font-mono, monospace);
  outline: none;
}
.form-input:focus { border-color: var(--primary-500); }
.form-input:disabled { opacity: 0.6; cursor: not-allowed; }
.form-hint { font-size: 0.78rem; color: var(--text-muted); margin: 4px 0 0; }
.form-error {
  color: var(--error, #ef4444);
  background: rgba(239, 68, 68, 0.08);
  padding: 6px 10px;
  border-radius: var(--radius-sm);
  font-size: 0.85rem;
  margin: 0;
}
</style>
