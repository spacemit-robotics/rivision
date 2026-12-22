/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    components/layout/AppSidebar.vue
 * @Brief     :    Left navigation rail - primary routes, alert badge,
 *                 collapse control. Highlights the current route via the
 *                 vue-router `useRoute()` hook.
 *------------------------------------------------------------------------------
 */
<script setup lang="ts">
import { computed, onMounted } from 'vue'
import { useRoute, useRouter } from 'vue-router'
import { useAppStore, useAlertStore, useNodeStore, useAuthStore } from '@/stores'
// 静态 svg 资源 — 走 public/ 路径，避免 vite asset transform
// 完整 logo (3梯形 + SPACEMIT + 进迭时空) 来自 spacemit 官方, login + sidebar 共用
// viewBox 0 0 158 48, 比例 3.29:1, 在 sidebar 用 width: 132px 渲染 → 高 40px
const spacemitLogo = '/spacemit-logo.svg'

const route = useRoute()
const router = useRouter()
const appStore = useAppStore()
const alertStore = useAlertStore()
const nodeStore = useNodeStore()
const authStore = useAuthStore()

// ★ FIX (2026-09-08): 系统状态面板数据从未加载
// 问题: AppSidebar 从未调用 fetchNodes()，导致 nodeStore.nodes 永远为空数组，
//       systemStats computed 全部显示 0%。
// 修复: 在 onMounted 中主动拉取节点列表，使 CPU/内存/节点数等数据真实显示。
onMounted(() => {
  nodeStore.fetchNodes()
})

// 系统资源使用率（从 nodeStore 获取真实数据）
const systemStats = computed(() => [
  { label: 'CPU', value: nodeStore.stats.avg_cpu_percent, color: '#10b981' },
  { label: '内存', value: nodeStore.stats.avg_mem_percent, color: '#3b82f6' },
  { label: 'AI', value: nodeStore.nodes.length > 0 ? Math.round(nodeStore.nodes.reduce((sum, n) => sum + (n.npuUsage || 0), 0) / nodeStore.nodes.length) : 0, color: '#f59e0b' },
])

// 用户信息（从 authStore 获取真实数据）
const currentUser = computed(() => authStore.user)
const userInitials = computed(() => {
  const u = currentUser.value
  if (!u) return 'JD'
  return (u.username || u.name || 'JD').substring(0, 2).toUpperCase()
})

const navItems = [
  { name: 'Home', label: '首页', icon: '🏠', path: '/' },
  { name: 'Search', label: '搜索', icon: '🔍', path: '/search' },
  { name: 'Live', label: '监控', icon: '📹', path: '/live' },
]

const adminItems = [
  { name: 'Nodes', label: '节点', icon: '💻', path: '/nodes' },
  { name: 'Alerts', label: '告警', icon: '⚠️', path: '/alerts', badge: true },
  // 2026-10-14 P0: 补全摄像头管理入口
  { name: 'Cameras', label: '摄像头', icon: '🎥', path: '/cameras' },
]

const isActive = (name: string) => route.name === name

const handleNavClick = (item: { name: string; path: string }) => {
  router.push(item.path)
}

// 退出登录
const handleLogout = async () => {
  if (confirm('确定要退出登录吗？')) {
    await authStore.logout()
    localStorage.clear()
    sessionStorage.clear()
    router.push('/login')
  }
}
</script>

<template>
  <aside class="sidebar" :class="{ collapsed: appStore.sidebarCollapsed }">
    <!-- Logo 区域 - 完整复刻原始 logo (3梯形 + SPACEMIT + 进迭时空)
         width: 132px 显式固定, 高度按 viewBox 3.29:1 自动算 = 40px
         不再 height+auto 推算, 避免浏览器按 natural 推算溢出截断 -->
    <div class="sidebar-header">
      <a href="/" class="logo" title="SPACEMIT · 进迭时空">
        <img :src="spacemitLogo" alt="SPACEMIT 进迭时空" class="logo-full" />
      </a>
    </div>

    <!-- 导航菜单 -->
    <nav class="nav-section">
      <div class="nav-group">
        <div class="nav-label">导航</div>
        <div
          v-for="item in navItems"
          :key="item.name"
          class="nav-item"
          :class="{ active: isActive(item.name) }"
          @click="handleNavClick(item)"
        >
          <span class="nav-icon">{{ item.icon }}</span>
          <span class="nav-text">{{ item.label }}</span>
        </div>
      </div>

      <div class="nav-group">
        <div class="nav-label">管理</div>
        <div
          v-for="item in adminItems"
          :key="item.name"
          class="nav-item"
          :class="{ active: isActive(item.name) }"
          @click="handleNavClick(item)"
        >
          <span class="nav-icon">{{ item.icon }}</span>
          <span class="nav-text">{{ item.label }}</span>
          <span v-if="item.badge && alertStore.unreadCount > 0" class="nav-badge">
            {{ alertStore.unreadCount > 99 ? '99+' : alertStore.unreadCount }}
          </span>
        </div>
      </div>

    </nav>

    <!-- 底部用户信息 -->
    <div class="sidebar-footer">
      <!-- 系统状态 -->
      <div class="system-stats">
        <div class="stats-header">
          <span class="stats-title">系统状态</span>
          <span class="stats-nodes">{{ nodeStore.onlineNodeCount }}/{{ nodeStore.totalNodes }} 节点</span>
        </div>
        <div class="stats-bars">
          <div v-for="stat in systemStats" :key="stat.label" class="stat-row">
            <span class="stat-label">{{ stat.label }}</span>
            <div class="stat-bar">
              <div class="stat-fill" :style="{ width: stat.value + '%', background: stat.color }"></div>
            </div>
            <span class="stat-value">{{ stat.value }}%</span>
          </div>
        </div>
      </div>

      <div class="user-card" @click="handleLogout">
        <div class="user-avatar">{{ userInitials }}</div>
        <div class="user-info">
          <div class="user-name">{{ currentUser?.username || currentUser?.name || 'User' }}</div>
          <div class="user-role">{{ currentUser?.role === 'admin' ? '系统管理员' : '普通用户' }}</div>
        </div>
        <button class="logout-btn" title="退出登录">🚪</button>
      </div>
    </div>
  </aside>
</template>

<style scoped lang="scss">
.sidebar {
  width: var(--sidebar-width);
  background: rgba(10, 15, 26, 0.98);
  border-right: 1px solid var(--border-subtle);
  display: flex;
  flex-direction: column;
  position: fixed;
  top: 0;
  left: 0;
  height: 100vh;
  z-index: 100;
  transition: width var(--transition-normal);

  &.collapsed {
    width: var(--sidebar-collapsed-width);

    .logo-full {
      /* 折叠时只显示左侧 3 梯形 (裁 viewBox 0 0 36 48)
       * 24x32 保留梯形原比例 (31x38) */
      width: 24px;
      height: 32px;
      object-fit: cover;
      object-position: 0 0;
    }
    .nav-text,
    .nav-label,
    .nav-badge,
    .user-info {
      display: none;
    }

    .nav-item {
      justify-content: center;
      padding: 12px;
    }
  }
}

.sidebar-header {
  padding: 20px;
  border-bottom: 1px solid var(--border-subtle);
}

.logo {
  display: flex;
  align-items: center;
  /* 防止 logo 比容器宽时溢出截断 */
  min-width: 0;
  width: 100%;
}

.logo-full {
  /* 完整复刻原始 logo (3梯形 + SPACEMIT + 进迭时空)
   * viewBox 0 0 158 48, 比例 3.29:1
   * 显式 width: 132px → 高度自动 = 40px
   * 不用 height+auto, 因为浏览器会按 SVG natural 推算 width 容易溢出 */
  width: 132px;
  height: auto;
  display: block;
  object-fit: contain;
  flex-shrink: 0;
}

.nav-section {
  flex: 1;
  padding: 16px 12px;
  overflow-y: auto;
}

.nav-group {
  margin-bottom: 20px;
}

.nav-label {
  font-size: 0.7rem;
  font-weight: 600;
  color: var(--text-muted);
  text-transform: uppercase;
  letter-spacing: 0.08em;
  padding: 0 12px;
  margin-bottom: 8px;
}

.nav-item {
  display: flex;
  align-items: center;
  gap: 12px;
  padding: 10px 12px;
  border-radius: var(--radius-md);
  color: var(--text-secondary);
  font-size: 0.9rem;
  font-weight: 500;
  cursor: pointer;
  transition: all var(--transition-fast);
  margin-bottom: 4px;
  position: relative;

  &::before {
    content: '';
    position: absolute;
    left: 0;
    top: 50%;
    transform: translateY(-50%);
    width: 3px;
    height: 0;
    background: linear-gradient(180deg, var(--primary-500), var(--accent-500));
    border-radius: 0 2px 2px 0;
    transition: height var(--transition-fast);
  }

  &:hover {
    background: rgba(99, 102, 241, 0.08);
    color: var(--text-primary);

    &::before {
      height: 20px;
    }
  }

  &.active {
    background: linear-gradient(135deg, rgba(99, 102, 241, 0.2), rgba(6, 182, 212, 0.1));
    color: var(--text-primary);
    border: 1px solid var(--border-default);

    &::before {
      height: 24px;
    }
  }
}

.nav-icon {
  font-size: 1.1rem;
  width: 24px;
  text-align: center;
  flex-shrink: 0;
}

.nav-badge {
  margin-left: auto;
  padding: 2px 8px;
  background: rgba(239, 68, 68, 0.2);
  color: var(--error);
  font-size: 0.7rem;
  font-weight: 600;
  border-radius: 10px;
  animation: pulse 2s ease-in-out infinite;
}

.sidebar-footer {
  padding: 16px;
  border-top: 1px solid var(--border-subtle);
}

.system-stats {
  background: var(--bg-secondary);
  border-radius: var(--radius-md);
  padding: 12px;
  margin-bottom: 12px;
}

.stats-header {
  display: flex;
  justify-content: space-between;
  align-items: center;
  margin-bottom: 10px;
}

.stats-title {
  font-size: 0.75rem;
  font-weight: 600;
  color: var(--text-secondary);
  text-transform: uppercase;
  letter-spacing: 0.05em;
}

.stats-nodes {
  font-size: 0.7rem;
  color: var(--success);
  background: rgba(16, 185, 129, 0.1);
  padding: 2px 6px;
  border-radius: var(--radius-sm);
}

.stats-bars {
  display: flex;
  flex-direction: column;
  gap: 8px;
}

.stat-row {
  display: flex;
  align-items: center;
  gap: 8px;
}

.stat-label {
  font-size: 0.7rem;
  color: var(--text-muted);
  width: 32px;
}

.stat-bar {
  flex: 1;
  height: 6px;
  background: var(--bg-card);
  border-radius: 3px;
  overflow: hidden;
}

.stat-fill {
  height: 100%;
  border-radius: 3px;
  transition: width 0.5s ease;
}

.stat-value {
  font-size: 0.7rem;
  color: var(--text-secondary);
  width: 32px;
  text-align: right;
  font-family: var(--font-mono);
}

.user-card {
  display: flex;
  align-items: center;
  gap: 12px;
  padding: 10px;
  border-radius: var(--radius-md);
  cursor: pointer;
  transition: background var(--transition-fast);

  &:hover {
    background: rgba(99, 102, 241, 0.1);
  }
}

.user-avatar {
  width: 36px;
  height: 36px;
  border-radius: 50%;
  background: linear-gradient(135deg, var(--primary-500), var(--primary-700));
  display: flex;
  align-items: center;
  justify-content: center;
  font-size: 0.85rem;
  font-weight: 600;
  border: 2px solid var(--primary-500);
  flex-shrink: 0;
}

.user-info {
  min-width: 0;
}

.user-name {
  font-size: 0.85rem;
  font-weight: 600;
  color: var(--text-primary);
  white-space: nowrap;
  overflow: hidden;
  text-overflow: ellipsis;
}

.user-role {
  font-size: 0.75rem;
  color: var(--text-muted);
}

.logout-btn {
  margin-left: auto;
  padding: 6px;
  background: rgba(239, 68, 68, 0.1);
  border: none;
  border-radius: var(--radius-sm);
  cursor: pointer;
  font-size: 0.9rem;
  transition: all var(--transition-fast);
  opacity: 0.7;

  &:hover {
    opacity: 1;
    background: rgba(239, 68, 68, 0.2);
  }
}

@keyframes pulse {
  0%, 100% {
    opacity: 1;
  }
  50% {
    opacity: 0.5;
  }
}
</style>
