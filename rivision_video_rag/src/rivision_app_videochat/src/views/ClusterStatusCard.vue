<script setup lang="ts">
/**
 * ClusterStatusCard.vue - 集群节点状态概览 (嵌入 SettingsView 关于卡片)
 *
 * 设计目标:
 *   - 视频知识智能助手 普通用户也能看到"系统有 N 个 worker 在跑"
 *   - 不做节点 CRUD (那是 web 端 NodesView 的事)
 *   - 只读, 30s 自动刷新
 *
 * 2026-10-14 P2: 视频知识智能助手 cluster 状态卡片
 */
import { ref, computed, onMounted, onUnmounted } from 'vue'
import { nodesApi, type NodeInfo } from '@/api/nodes'

const nodes = ref<NodeInfo[]>([])
const loading = ref(false)
const error = ref<string | null>(null)
let refreshTimer: number | null = null

async function load() {
  loading.value = true
  error.value = null
  try {
    const res = await nodesApi.getNodes({ type: 'worker' })
    nodes.value = res.nodes || []
  } catch (e: any) {
    // ★ 2026-10-14 P3: 详细错处理
    const status = e?.response?.status
    const msg = e?.response?.data?.error || e?.response?.data?.message
    if (status === 403) {
      error.value = `权限不足 (403) - 当前角色: ${currentRole.value || '?'} - 集群状态需要登录后访问`
    } else if (status === 401) {
      error.value = '登录已失效, 请重新登录'
    } else if (status === 404) {
      error.value = '集群 API 不存在 (404) - 后端可能未启动或路由未注册'
    } else if (status) {
      error.value = `HTTP ${status}: ${msg || e?.message || '请求失败'}`
    } else {
      error.value = `网络错误: ${e?.message || '无法连接到 Hub'}`
    }
    console.error('[ClusterStatusCard] load failed:', e)
  } finally {
    loading.value = false
  }
}

/** 当前用户角色 (用于错提示) */
const currentRole = ref<string | null>(null)
try {
  const u = localStorage.getItem('user')
  if (u) {
    const parsed = JSON.parse(u) as { role?: string }
    currentRole.value = parsed.role || null
  }
} catch {
  // ignore
}

onMounted(() => {
  load()
  refreshTimer = window.setInterval(load, 30000)
})

onUnmounted(() => {
  if (refreshTimer !== null) {
    clearInterval(refreshTimer)
    refreshTimer = null
  }
})

const stats = computed(() => {
  const total = nodes.value.length
  const online = nodes.value.filter((n) => n.status === 'online').length
  const degraded = nodes.value.filter((n) => n.status === 'degraded').length
  const offline = nodes.value.filter((n) => n.status === 'offline').length
  const totalCores = nodes.value.reduce((s, n) => s + (n.cpu_cores || 0), 0)
  const avgNpu = nodes.value.length > 0
    ? Math.round(nodes.value.reduce((s, n) => s + (n.npu_percent || 0), 0) / nodes.value.length)
    : 0
  const totalStreams = nodes.value.reduce((s, n) => s + (n.camera_count || 0), 0)
  return { total, online, degraded, offline, totalCores, avgNpu, totalStreams }
})

function statusIcon(status?: string): string {
  if (status === 'online') return '🟢'
  if (status === 'degraded') return '🟡'
  if (status === 'offline') return '⚪'
  return '⚪'
}
</script>

<template>
  <div class="cluster-card">
    <!-- 错误状态 -->
    <div v-if="error" class="cluster-card__error">
      ⚠️ {{ error }}
      <button class="cluster-card__retry" @click="load">重试</button>
    </div>

    <!-- 摘要统计 -->
    <div v-else class="cluster-card__stats">
      <div class="cluster-stat cluster-stat--success">
        <div class="cluster-stat__label">在线</div>
        <div class="cluster-stat__value">{{ stats.online }}</div>
      </div>
      <div class="cluster-stat cluster-stat--warning">
        <div class="cluster-stat__label">降级</div>
        <div class="cluster-stat__value">{{ stats.degraded }}</div>
      </div>
      <div class="cluster-stat cluster-stat--muted">
        <div class="cluster-stat__label">离线</div>
        <div class="cluster-stat__value">{{ stats.offline }}</div>
      </div>
      <div class="cluster-stat cluster-stat--info">
        <div class="cluster-stat__label">总 CPU 核</div>
        <div class="cluster-stat__value">{{ stats.totalCores }}</div>
      </div>
      <div class="cluster-stat cluster-stat--info">
        <div class="cluster-stat__label">活动流</div>
        <div class="cluster-stat__value">{{ stats.totalStreams }}</div>
      </div>
    </div>

    <!-- 节点列表 (简化, 只显示状态/名称/IP) -->
    <div v-if="!loading && nodes.length > 0" class="cluster-card__nodes">
      <h4 class="cluster-card__nodes-title">Worker 节点 ({{ nodes.length }})</h4>
      <ul class="cluster-card__node-list">
        <li
          v-for="n in nodes"
          :key="n.id"
          class="cluster-card__node"
        >
          <span :class="['cluster-card__node-dot', `cluster-card__node-dot--${n.status}`]"></span>
          <span class="cluster-card__node-name">{{ n.name || n.id }}</span>
          <span class="cluster-card__node-ip">{{ n.ip }}:{{ n.port }}</span>
          <span class="cluster-card__node-meta">
            <span v-if="n.camera_count != null">📹 {{ n.camera_count }}</span>
            <span v-if="n.npu_percent != null">🧠 {{ n.npu_percent }}%</span>
          </span>
        </li>
      </ul>
    </div>

    <p v-else-if="!loading" class="cluster-card__empty">
      暂无 worker 节点注册
    </p>

    <p class="cluster-card__hint">
      💡 这是只读概览。完整的节点管理 (启停/重启/区域分配) 请使用 web 端。
    </p>
  </div>
</template>

<style scoped lang="scss">
.cluster-card {
  display: flex;
  flex-direction: column;
  gap: 14px;
}

.cluster-card__error {
  display: flex;
  align-items: center;
  gap: 8px;
  padding: 8px 12px;
  background: rgba(239, 68, 68, 0.08);
  border: 1px solid rgba(239, 68, 68, 0.3);
  border-radius: var(--radius-sm);
  color: var(--error, #ef4444);
  font-size: 0.85rem;
}
.cluster-card__retry {
  background: transparent;
  border: 1px solid currentColor;
  color: inherit;
  border-radius: var(--radius-sm);
  padding: 2px 8px;
  cursor: pointer;
  font-size: 0.78rem;
}

.cluster-card__stats {
  display: grid;
  grid-template-columns: repeat(auto-fit, minmax(100px, 1fr));
  gap: 10px;
}

.cluster-stat {
  padding: 10px 12px;
  background: var(--bg-secondary);
  border: 1px solid var(--border-subtle);
  border-radius: var(--radius-sm);
}
.cluster-stat__label {
  font-size: 0.72rem;
  color: var(--text-muted);
  margin-bottom: 2px;
}
.cluster-stat__value {
  font-size: 1.3rem;
  font-weight: 700;
  color: var(--text-primary);
}
.cluster-stat--success .cluster-stat__value { color: var(--success, #10b981); }
.cluster-stat--warning .cluster-stat__value { color: var(--warning, #f59e0b); }
.cluster-stat--muted   .cluster-stat__value { color: var(--text-muted); }
.cluster-stat--info    .cluster-stat__value { color: var(--primary-500, #6366f1); }

.cluster-card__nodes-title {
  font-size: 0.85rem;
  font-weight: 600;
  color: var(--text-secondary);
  margin: 0 0 6px;
}

.cluster-card__node-list {
  list-style: none;
  padding: 0;
  margin: 0;
  display: flex;
  flex-direction: column;
  gap: 4px;
}

.cluster-card__node {
  display: flex;
  align-items: center;
  gap: 8px;
  padding: 6px 10px;
  background: var(--bg-secondary);
  border: 1px solid var(--border-subtle);
  border-radius: var(--radius-sm);
  font-size: 0.82rem;
}

.cluster-card__node-dot {
  width: 8px;
  height: 8px;
  border-radius: 50%;
  flex-shrink: 0;
}
.cluster-card__node-dot--online   { background: #10b981; box-shadow: 0 0 6px rgba(16, 185, 129, 0.5); }
.cluster-card__node-dot--degraded { background: #f59e0b; }
.cluster-card__node-dot--offline  { background: #9ca3af; }

.cluster-card__node-name {
  font-weight: 500;
  color: var(--text-primary);
  flex: 1;
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
  font-family: var(--font-sans, system-ui, sans-serif);
}

.cluster-card__node-ip {
  color: var(--text-muted);
  font-family: var(--font-mono, monospace);
  font-size: 0.78rem;
}

.cluster-card__node-meta {
  display: flex;
  gap: 6px;
  color: var(--text-muted);
  font-size: 0.75rem;
}

.cluster-card__empty {
  color: var(--text-muted);
  text-align: center;
  padding: 20px;
  font-size: 0.85rem;
}

.cluster-card__hint {
  font-size: 0.78rem;
  color: var(--text-muted);
  background: var(--bg-secondary);
  padding: 6px 10px;
  border-radius: var(--radius-sm);
  margin: 0;
  border-left: 3px solid var(--primary-500, #6366f1);
}
</style>
