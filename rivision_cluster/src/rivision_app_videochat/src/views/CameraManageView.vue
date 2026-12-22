<script setup lang="ts">
/*
 * 2026-10-14 P1: videochat 端摄像头管理页面
 *   - 列表: 拉 cameras + groups, 显示表格
 *   - 搜索: 按 name/location 过滤
 *   - 筛选: 按 status / group
 *   - 统计: total / online / offline
 *   - 操作: 添加 / 编辑 / 删除 / 测试连接 / 启用-禁用
 *   - 业务逻辑对齐 web 端 CamerasView (1074 行), 但用 videochat 风格简化 UI
 */
import { ref, computed, onMounted, onUnmounted } from 'vue'
import {
  camerasApi,
  type CameraInfo,
} from '@/api/cameras'
import CameraFormDialog from '@/components/camera/CameraFormDialog.vue'
import CameraPreviewDialog from '@/components/camera/CameraPreviewDialog.vue'
import Button from '@/components/ui/Button.vue'
import Empty from '@/components/ui/Empty.vue'
import Tag from '@/components/ui/Tag.vue'
// ★ 2026-11-05 根因修复 (bug #camera-list-stale-in-sidebar):
//   管理页与侧栏共用 cameraStore ⇒ 任一处写操作后, 两边同时收敛.
import { useCameraStore } from '@/stores/camera'

// 状态
const searchQuery = ref('')
const filterStatus = ref('')
const filterGroup = ref('')
const selectedIds = ref<Set<string>>(new Set())

const cameraStore = useCameraStore()

// ★ 2026-11-05: 本地视图模型直接派生自 store, 不再独立持有副本.
//   cameras/groups/nodes 是 store 的 computed, 任何写入都会自动反映到本页.
const cameras = computed(() => cameraStore.enrichedCameras)
const groups = computed(() => cameraStore.groups)
const nodes = computed(() => cameraStore.nodes)
const loading = computed(() => cameraStore.loading)

// 弹窗
const showForm = ref(false)
const editing = ref<CameraInfo | null>(null)
const showDeleteConfirm = ref(false)
const toDelete = ref<CameraInfo | null>(null)
// ★ 2026-10-14 P3: 预览弹窗
const showPreview = ref(false)
const previewing = ref<CameraInfo | null>(null)

// 测试
const testing = ref<string | null>(null)
const testResults = ref<Record<string, { success: boolean; message: string }>>({})

// 自动刷新
let refreshTimer: number | null = null

// 加载
/**
 * ★ 2026-11-05 根因修复: 数据源收敛到 cameraStore.
 *   管理页与侧栏读同一份数据 ⇒ 任一处写操作后两边同时收敛, 不再需要刷新页面.
 *   保留本地 30s 轮询作为兜底 (WS 断开时的最终保障).
 */
async function load(force = true) {
  await cameraStore.reload()
}

onMounted(() => {
  load()
  // 自动刷新 (30s) —— WS 不可用时的兜底
  refreshTimer = window.setInterval(load, 30000)
})
onUnmounted(() => {
  if (refreshTimer !== null) {
    clearInterval(refreshTimer)
    refreshTimer = null
  }
})

// 过滤
const filteredCameras = computed(() => {
  let r = cameras.value
  if (searchQuery.value) {
    const q = searchQuery.value.toLowerCase()
    r = r.filter(
      (c) =>
        c.name.toLowerCase().includes(q) ||
        (c.location || '').toLowerCase().includes(q) ||
        (c.url || '').toLowerCase().includes(q)
    )
  }
  if (filterStatus.value) {
    r = r.filter((c) => c.status === filterStatus.value)
  }
  if (filterGroup.value) {
    r = r.filter((c) => c.group_id === filterGroup.value)
  }
  return r
})

// 统计
const stats = computed(() => ({
  total: cameras.value.length,
  online: cameras.value.filter((c) => c.status === 'online').length,
  offline: cameras.value.filter((c) => c.status === 'offline').length,
  enabled: cameras.value.filter((c) => c.enabled).length,
}))

// group 名称映射
const groupNameMap = computed(() => {
  const m: Record<string, string> = {}
  for (const g of groups.value) m[g.id] = g.name
  return m
})

// 选中
function toggleSelect(id: string) {
  if (selectedIds.value.has(id)) selectedIds.value.delete(id)
  else selectedIds.value.add(id)
}
function clearSelection() {
  selectedIds.value.clear()
}

// 操作
function openCreate() {
  editing.value = null
  showForm.value = true
}
function openEdit(c: CameraInfo) {
  editing.value = c
  showForm.value = true
}
function onSaved() {
  // ★ 2026-11-05: store.create/update 的 finally 已经 reload 过 ⇒ 侧栏/管理页
  //   都已是最新. 这里**不再**重复 load() ——
  //   多一次 reload 意味着多一轮并发请求, 虽然 requestSeq 能保证不被旧响应覆盖,
  //   但白白增加 Hub 负担, 且可能触发 loading 闪烁.
}
function askDelete(c: CameraInfo) {
  toDelete.value = c
  showDeleteConfirm.value = true
}
async function confirmDelete() {
  if (!toDelete.value) return
  try {
    // ★ 2026-11-05: 走 store ⇒ 删除后侧栏同步消失.
    await cameraStore.remove(toDelete.value.id)
    showDeleteConfirm.value = false
    toDelete.value = null
  } catch (e) {
    console.error('delete failed', e)
    alert('删除失败: ' + (e as Error).message)
  }
}

/**
 * ★ 2026-10-14 P3: 打开预览弹窗
 * 后端返回流 URL (http_fmp4 / hls / ws), 用 <video> 播放
 */
function openPreview(c: CameraInfo) {
  previewing.value = c
  showPreview.value = true
}

async function toggleEnabled(c: CameraInfo) {
  try {
    // ★ 2026-11-05: 走 store ⇒ 启用/禁用状态同步到侧栏.
    await cameraStore.update(c.id, { enabled: !c.enabled })
  } catch (e) {
    console.error('toggle failed', e)
  }
}
async function onTest(c: CameraInfo) {
  testing.value = c.id
  testResults.value[c.id] = { success: false, message: '测试中…' }
  try {
    // ★ 2026-10-14 P2: 改用真实 URL 测试 (test-connection 端点)
    // 后端: Hub → Worker /probe/connect → TCP 握手, 不会改 online 状态
    // 推荐传入 c.node_id 让测试在该 worker 上跑 (与生产路径一致)
    const res = await camerasApi.testConn(c.url || '', 3000, c.node_id || undefined)
    testResults.value[c.id] = {
      success: res.success,
      message: res.success
        ? `连接正常${res.latency ? ` (${res.latency}ms)` : ''}`
        : (res.message || res.error || '连接失败'),
    }
    // ★ BUG FIX: 测试成功后, 前端立即更新本地 status (worker 心跳可能滞后)
    //   - 成功: 标 online
    //   - 失败: 如果当前是 online, 降级为 offline (保持"状态"语义正确)
    //
    // ★ 2026-11-05 根因修复: 改走 store.applyStatus().
    //   之前直接 `c.status = 'online'` —— 但 c 现在来自 cameraStore.enrichedCameras
    //   (computed 的派生对象), 直接改它**不会**写回 store 的源数组,
    //   ⇒ 状态改了但下一次 computed 重算就丢失, 且 UI 可能不刷新.
    //   统一通过 store 修改源数据, 保证状态真实落到 store 且响应式生效.
    if (res.success) {
      cameraStore.applyStatus(c.id, 'online')
    } else if (c.status === 'online') {
      cameraStore.applyStatus(c.id, 'offline')
    }
  } catch (e) {
    testResults.value[c.id] = { success: false, message: (e as Error).message }
    if (c.status === 'online') cameraStore.applyStatus(c.id, 'offline')
  } finally {
    testing.value = null
  }
}

// 状态颜色
function statusColor(status: string) {
  switch (status) {
    case 'online':
      return 'success'
    case 'offline':
      return 'error'
    case 'error':
      return 'warning'
    default:
      return 'default'
  }
}
function statusLabel(status: string) {
  switch (status) {
    case 'online':
      return '在线'
    case 'offline':
      return '离线'
    case 'error':
      return '异常'
    default:
      return status || '未知'
  }
}
</script>

<template>
  <div class="cam-mgr">
    <!-- Header -->
    <header class="cam-mgr__header">
      <div>
        <h1 class="cam-mgr__title">📹 摄像头管理</h1>
        <p class="cam-mgr__subtitle">添加、编辑、删除摄像头, 配置 RTSP/视频流</p>
      </div>
      <div class="cam-mgr__actions">
        <Button variant="ghost" @click="() => load()" :disabled="loading">
          {{ loading ? '加载中…' : '🔄 刷新' }}
        </Button>
        <Button @click="openCreate">➕ 添加摄像头</Button>
      </div>
    </header>

    <!-- Stats -->
    <div class="cam-mgr__stats">
      <div class="stat-card">
        <div class="stat-card__label">总数</div>
        <div class="stat-card__value">{{ stats.total }}</div>
      </div>
      <div class="stat-card stat-card--success">
        <div class="stat-card__label">在线</div>
        <div class="stat-card__value">{{ stats.online }}</div>
      </div>
      <div class="stat-card stat-card--error">
        <div class="stat-card__label">离线</div>
        <div class="stat-card__value">{{ stats.offline }}</div>
      </div>
      <div class="stat-card stat-card--info">
        <div class="stat-card__label">已启用</div>
        <div class="stat-card__value">{{ stats.enabled }}</div>
      </div>
    </div>

    <!-- Filter Bar -->
    <div class="cam-mgr__filters">
      <input
        v-model="searchQuery"
        type="text"
        class="cam-mgr__search"
        placeholder="🔍 搜索名称 / 位置 / URL"
      />
      <select v-model="filterStatus" class="cam-mgr__select">
        <option value="">全部状态</option>
        <option value="online">在线</option>
        <option value="offline">离线</option>
        <option value="error">异常</option>
      </select>
      <select v-model="filterGroup" class="cam-mgr__select">
        <option value="">全部分组</option>
        <option v-for="g in groups" :key="g.id" :value="g.id">{{ g.name }}</option>
      </select>
      <div v-if="selectedIds.size > 0" class="cam-mgr__batch">
        已选 {{ selectedIds.size }} 项
        <button class="link" @click="clearSelection">清除</button>
      </div>
    </div>

    <!-- Table -->
    <main class="cam-mgr__main">
      <div v-if="loading && cameras.length === 0" class="cam-mgr__status">加载中…</div>
      <Empty v-else-if="cameras.length === 0" description="暂无摄像头, 点击右上角添加" />
      <div v-else-if="filteredCameras.length === 0" class="cam-mgr__status">无匹配的摄像头</div>
      <table v-else class="cam-table">
        <thead>
          <tr>
            <th class="cam-table__check">
              <input
                type="checkbox"
                :checked="filteredCameras.length > 0 && filteredCameras.every((c) => selectedIds.has(c.id))"
                @change="
                  (e: any) => {
                    if (e.target.checked) filteredCameras.forEach((c) => selectedIds.add(c.id))
                    else filteredCameras.forEach((c) => selectedIds.delete(c.id))
                  }
                "
              />
            </th>
            <th>名称</th>
            <th>位置</th>
            <th>分组</th>
            <th>状态</th>
            <th>URL</th>
            <th>操作</th>
          </tr>
        </thead>
        <tbody>
          <tr
            v-for="c in filteredCameras"
            :key="c.id"
            :class="{ 'cam-table__row--off': !c.enabled }"
          >
            <td>
              <input
                type="checkbox"
                :checked="selectedIds.has(c.id)"
                @change="toggleSelect(c.id)"
              />
            </td>
            <td>
              <div class="cam-name">
                <span class="cam-name__title">{{ c.name }}</span>
                <Tag v-if="!c.enabled" type="warning" size="small">已禁用</Tag>
              </div>
            </td>
            <td class="cam-table__loc">{{ c.location || '—' }}</td>
            <td>
              <span v-if="c.group_id" class="cam-group-pill">
                {{ groupNameMap[c.group_id] || c.group_id }}
              </span>
              <span v-else class="muted">未分组</span>
            </td>
            <td>
              <Tag :type="statusColor(c.status) as any" size="small">
                {{ statusLabel(c.status) }}
              </Tag>
              <div v-if="testResults[c.id]" class="cam-test-result">
                {{ testResults[c.id].success ? '✅' : '❌' }}
                {{ testResults[c.id].message }}
              </div>
            </td>
            <td class="cam-table__url" :title="c.url">{{ c.url }}</td>
            <td class="cam-table__actions">
              <button
                class="icon-btn"
                title="预览实时视频流"
                @click="openPreview(c)"
              >
                👁️
              </button>
              <button
                class="icon-btn"
                title="测试连接"
                :disabled="testing === c.id"
                @click="onTest(c)"
              >
                {{ testing === c.id ? '⏳' : '🔌' }}
              </button>
              <button
                class="icon-btn"
                :title="c.enabled ? '禁用' : '启用'"
                @click="toggleEnabled(c)"
              >
                {{ c.enabled ? '🚫' : '✅' }}
              </button>
              <button class="icon-btn" title="编辑" @click="openEdit(c)">✏️</button>
              <button class="icon-btn icon-btn--danger" title="删除" @click="askDelete(c)">🗑️</button>
            </td>
          </tr>
        </tbody>
      </table>
    </main>

    <!-- Form Dialog -->
    <CameraFormDialog
      v-model="showForm"
      :camera="editing"
      :groups="groups"
      :nodes="nodes"
      @saved="onSaved"
    />

    <!-- ★ 2026-10-14 P3: 预览弹窗 -->
    <CameraPreviewDialog
      v-model="showPreview"
      :camera="previewing"
    />

    <!-- Delete Confirm -->
    <Teleport to="body">
      <div v-if="showDeleteConfirm" class="rv-modal" @click.self="showDeleteConfirm = false">
        <div class="rv-modal__content">
          <div class="rv-modal__header">
            <h3 class="rv-modal__title">确认删除</h3>
          </div>
          <div class="rv-modal__body">
            <p>
              即将删除摄像头 <strong>{{ toDelete?.name }}</strong>
            </p>
            <p class="muted">该操作不可恢复, Worker 上的视频流也会停止.</p>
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
.cam-mgr {
  /* 正常流式布局: 作为 .settings-view__content 的子元素, 自然撑满父容器 */
  display: flex;
  flex-direction: column;
  background: var(--bg-primary);
  width: 100%;
  min-height: 100%;
}

.cam-mgr__header {
  display: flex;
  justify-content: space-between;
  align-items: flex-end;
  margin-bottom: 24px;
  flex-wrap: wrap;
  gap: 12px;
}

.cam-mgr__title {
  font-size: 1.5rem;
  font-weight: 700;
  color: var(--text-primary);
  margin-bottom: 4px;
}

.cam-mgr__subtitle {
  font-size: 0.9rem;
  color: var(--text-secondary);
}

.cam-mgr__actions {
  display: flex;
  gap: 8px;
}

.cam-mgr__stats {
  display: grid;
  grid-template-columns: repeat(auto-fit, minmax(140px, 1fr));
  gap: 12px;
  margin-bottom: 20px;
}

.stat-card {
  background: var(--bg-card);
  border: 1px solid var(--border-subtle);
  border-radius: var(--radius-md);
  padding: 14px 18px;
}

.stat-card__label {
  font-size: 0.8rem;
  color: var(--text-muted);
  margin-bottom: 6px;
}

.stat-card__value {
  font-size: 1.6rem;
  font-weight: 700;
  color: var(--text-primary);
  font-family: var(--font-mono, monospace);
}

.stat-card--success .stat-card__value {
  color: var(--success);
}

.stat-card--error .stat-card__value {
  color: var(--error, #ef4444);
}

.stat-card--info .stat-card__value {
  color: var(--primary-500);
}

.cam-mgr__filters {
  display: flex;
  gap: 10px;
  margin-bottom: 16px;
  flex-wrap: wrap;
  align-items: center;
}

.cam-mgr__search {
  flex: 1;
  min-width: 200px;
  padding: 8px 12px;
  background: var(--bg-secondary);
  border: 1px solid var(--border-subtle);
  border-radius: var(--radius-sm);
  color: var(--text-primary);
  font-size: 0.9rem;
}

.cam-mgr__select {
  padding: 8px 12px;
  background: var(--bg-secondary);
  border: 1px solid var(--border-subtle);
  border-radius: var(--radius-sm);
  color: var(--text-primary);
  font-size: 0.9rem;
  min-width: 140px;
}

.cam-mgr__batch {
  font-size: 0.85rem;
  color: var(--text-secondary);
  padding: 4px 12px;
  background: var(--bg-secondary);
  border-radius: var(--radius-sm);
}

.link {
  background: none;
  border: none;
  color: var(--primary-500);
  cursor: pointer;
  margin-left: 8px;
}

.cam-mgr__status {
  text-align: center;
  padding: 60px 20px;
  color: var(--text-secondary);
}

.cam-mgr__main {
  background: var(--bg-card);
  border: 1px solid var(--border-subtle);
  border-radius: var(--radius-md);
  overflow: hidden;
}

.cam-table {
  width: 100%;
  border-collapse: collapse;
  font-size: 0.9rem;
}

.cam-table th,
.cam-table td {
  padding: 12px 14px;
  text-align: left;
  border-bottom: 1px solid var(--border-subtle);
}

.cam-table th {
  background: var(--bg-secondary);
  color: var(--text-secondary);
  font-weight: 600;
  font-size: 0.8rem;
  text-transform: uppercase;
  letter-spacing: 0.5px;
}

.cam-table__row--off {
  opacity: 0.55;
}

.cam-name {
  display: flex;
  align-items: center;
  gap: 8px;
}

.cam-name__title {
  font-weight: 600;
  color: var(--text-primary);
}

.cam-table__loc,
.cam-table__url {
  color: var(--text-secondary);
  font-size: 0.85rem;
  font-family: var(--font-mono, monospace);
}

.cam-table__url {
  max-width: 280px;
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
}

.cam-group-pill {
  display: inline-block;
  padding: 2px 10px;
  background: rgba(99, 102, 241, 0.15);
  color: var(--primary-500);
  border-radius: 999px;
  font-size: 0.8rem;
}

.muted {
  color: var(--text-muted);
  font-size: 0.85rem;
}

.cam-test-result {
  font-size: 0.75rem;
  color: var(--text-muted);
  margin-top: 2px;
}

.cam-table__actions {
  display: flex;
  gap: 4px;
}

.icon-btn {
  width: 30px;
  height: 30px;
  display: flex;
  align-items: center;
  justify-content: center;
  background: var(--bg-secondary);
  border: 1px solid var(--border-subtle);
  border-radius: var(--radius-sm);
  cursor: pointer;
  font-size: 0.9rem;
  transition: all var(--transition-fast);
}

.icon-btn:hover {
  background: var(--bg-hover, rgba(99, 102, 241, 0.1));
  border-color: var(--primary-500);
}

.icon-btn:disabled {
  opacity: 0.5;
  cursor: not-allowed;
}

.icon-btn--danger:hover {
  background: rgba(239, 68, 68, 0.1);
  border-color: var(--error, #ef4444);
}

/* Modal (local for confirm) */
.rv-modal {
  position: fixed;
  inset: 0;
  background: rgba(0, 0, 0, 0.7);
  backdrop-filter: blur(4px);
  display: flex;
  align-items: center;
  justify-content: center;
  z-index: 1000;
  padding: 20px;
}

.rv-modal__content {
  background: var(--bg-card);
  border: 1px solid var(--border-default);
  border-radius: var(--radius-xl);
  box-shadow: 0 20px 60px rgba(0, 0, 0, 0.5);
  overflow: hidden;
  max-width: 460px;
  width: 100%;
}

.rv-modal__header {
  padding: 18px 22px;
  border-bottom: 1px solid var(--border-subtle);
}

.rv-modal__title {
  font-size: 1.05rem;
  font-weight: 600;
  color: var(--text-primary);
}

.rv-modal__body {
  padding: 22px;
  font-size: 0.9rem;
  color: var(--text-primary);
}

.rv-modal__body p {
  margin-bottom: 10px;
}

.rv-modal__footer {
  display: flex;
  justify-content: flex-end;
  gap: 10px;
  padding: 14px 22px;
  border-top: 1px solid var(--border-subtle);
  background: var(--bg-secondary);
}
</style>
