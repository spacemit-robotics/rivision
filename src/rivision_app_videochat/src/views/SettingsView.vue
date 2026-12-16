<script setup lang="ts">
import { ref, computed, onMounted, watch } from 'vue'
import { useRouter, useRoute } from 'vue-router'
import { storeToRefs } from 'pinia'
import { useAuthStore } from '@/stores/auth'
import Card from '@/components/ui/Card.vue'
// 摄像头管理 (从 /cameras 迁移过来, 嵌入作为设置 tab)
import CameraManageView from '@/views/CameraManageView.vue'
// 用户管理 (admin-only, 通过 store 判断)
import UsersView from '@/views/UsersView.vue'
// 集群节点状态卡片
import ClusterStatusCard from '@/views/ClusterStatusCard.vue'

const router = useRouter()
const route = useRoute()
const authStore = useAuthStore()
const { user: currentUser } = storeToRefs(authStore)

// ====== Tab 状态 (URL ?tab= 同步) ======
type TabKey = 'general' | 'cameras' | 'users'
const activeTab = ref<TabKey>('general')

/** 是否是 admin (决定是否显示 "用户管理" tab) */
const isAdmin = computed(() => currentUser.value?.role === 'admin')

/** 可见的 tab 列表 */
const visibleTabs = computed<Array<{ key: TabKey; label: string; icon: string; adminOnly?: boolean }>>(() => {
  const tabs: Array<{ key: TabKey; label: string; icon: string; adminOnly?: boolean }> = [
    { key: 'general', label: '常规',     icon: '⚙️' },
    { key: 'cameras', label: '摄像头管理', icon: '📹' },
  ]
  if (isAdmin.value) {
    tabs.push({ key: 'users', label: '用户管理', icon: '👥', adminOnly: true })
  }
  return tabs
})

function readTabFromQuery(): TabKey {
  const t = (route.query.tab as string) || 'general'
  // 如果 url tab 不在 visible 里 (例如非 admin 访问 ?tab=users), 降级到 general
  if (!visibleTabs.value.some((tab) => tab.key === t)) return 'general'
  return t as TabKey
}

onMounted(() => {
  activeTab.value = readTabFromQuery()
})

// 监听 URL 变化 (例如用户从 /cameras 重定向过来)
watch(() => route.query.tab, () => {
  activeTab.value = readTabFromQuery()
})

function switchTab(tab: TabKey) {
  if (tab === activeTab.value) return
  activeTab.value = tab
  // 同步到 URL (便于刷新保留, 复制链接)
  router.replace({ query: { ...route.query, tab } })
}

// ====== 关闭按钮 (返回 /chat) ======
function closeSettings() {
  router.push('/chat')
}

const generalSettings = [
  {
    category: '连接',
    items: [
      { label: '后端地址', value: 'http://localhost:9280', type: 'text' },
    ],
  },
  {
    category: '显示',
    items: [
      { label: '主题', value: '深色', type: 'select' },
      { label: '字体大小', value: '中', type: 'select' },
    ],
  },
]
</script>
<template>
  <div class="settings-view">
    <!-- Header: 标题 + 关闭按钮 -->
    <header class="settings-view__header">
      <h1 class="settings-view__title">⚙️ 设置</h1>
      <button
        type="button"
        class="settings-view__close"
        aria-label="关闭设置, 返回聊天"
        title="关闭"
        @click="closeSettings"
      >
        <svg viewBox="0 0 24 24" width="20" height="20" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true">
          <line x1="18" y1="6" x2="6" y2="18" />
          <line x1="6" y1="6" x2="18" y2="18" />
        </svg>
      </button>
    </header>

    <!-- ★ Tab 切换: 常规 | 摄像头 | (admin) 用户 -->
    <div class="settings-view__tabs" role="tablist">
      <button
        v-for="tab in visibleTabs"
        :key="tab.key"
        type="button"
        role="tab"
        :aria-selected="activeTab === tab.key"
        :class="['settings-view__tab', { 'is-active': activeTab === tab.key }]"
        @click="switchTab(tab.key)"
      >
        {{ tab.icon }} {{ tab.label }}
        <span v-if="tab.adminOnly" class="settings-view__tab-badge">admin</span>
      </button>
    </div>

    <!-- ============== 常规设置 ============== -->
    <main v-if="activeTab === 'general'" class="settings-view__content">
      <Card v-for="section in generalSettings" :key="section.category" class="settings-section">
        <template #header>
          <h3 class="settings-section__title">{{ section.category }}</h3>
        </template>

        <div class="settings-section__items">
          <div
            v-for="item in section.items"
            :key="item.label"
            class="settings-item"
          >
            <span class="settings-item__label">{{ item.label }}</span>
            <span class="settings-item__value">{{ item.value }}</span>
          </div>
        </div>
      </Card>

      <!-- ★ 2026-10-14 P2: 集群节点状态卡片 -->
      <Card class="settings-section">
        <template #header>
          <h3 class="settings-section__title">集群状态</h3>
        </template>
        <ClusterStatusCard />
      </Card>

      <Card class="settings-section">
        <template #header>
          <h3 class="settings-section__title">关于</h3>
        </template>

        <div class="settings-section__about">
          <p><strong>视频知识智能助手</strong></p>
          <p>版本: 1.0.0</p>
        </div>
      </Card>
    </main>

    <!-- ============== 摄像头管理 (嵌入原 /cameras 页面) ============== -->
    <main v-else-if="activeTab === 'cameras'" class="settings-view__content settings-view__content--full">
      <CameraManageView />
    </main>

    <!-- ============== 用户管理 (admin-only) ============== -->
    <main v-else-if="activeTab === 'users'" class="settings-view__content settings-view__content--full">
      <UsersView />
    </main>
  </div>
</template>

<style scoped lang="scss">
.settings-view {
  flex: 1;                       /* 占满 main 区域 (sidebar 右侧) */
  overflow-y: auto;              /* 内容超出时垂直滚动 */
  background: var(--bg-primary);
  /* ★ 2026-10-14 布局留白 (优化版):
     固定 32px 内边距, 不再使用百分比
     - 原因: 百分比 80% 是相对 main 区域 (已减去 sidebar 280px), 实际边距约 20%, 留白过多
     - 32px 是现代 UI 行业标准 (Material Design 24/32px, Ant Design 24px)
     - 简洁: 一行规则, 视觉一致 */
  padding: 24px 32px;            /* 上下 24, 左右 32 */
}

.settings-view__header {
  display: flex;
  align-items: center;
  justify-content: space-between;
  margin-bottom: 16px;
}

.settings-view__title {
  font-size: 1.75rem;
  font-weight: 700;
  color: var(--text-primary);
}

/* 关闭按钮 (✕) — 右上角, 返回 /chat */
.settings-view__close {
  display: inline-flex;
  align-items: center;
  justify-content: center;
  width: 36px;
  height: 36px;
  background: var(--bg-subtle);
  border: 1px solid var(--border-subtle);
  border-radius: var(--radius-md);
  color: var(--text-secondary);
  cursor: pointer;
  padding: 0;
  transition: all var(--transition-fast);
}

.settings-view__close:hover {
  background: var(--bg-card);
  color: var(--text-primary);
  border-color: var(--primary-500);
  transform: translateY(-1px);
}

.settings-view__close:focus-visible {
  outline: 2px solid var(--primary-500);
  outline-offset: 2px;
}

/* Tab 切换 */
.settings-view__tabs {
  margin-bottom: 20px;
  display: flex;
  gap: 4px;
  border-bottom: 1px solid var(--border-subtle);
}

.settings-view__tab {
  padding: 10px 18px;
  background: transparent;
  border: none;
  border-bottom: 2px solid transparent;
  color: var(--text-secondary);
  font-size: 0.9rem;
  font-weight: 500;
  cursor: pointer;
  transition: all var(--transition-fast);
}

.settings-view__tab:hover {
  color: var(--text-primary);
}

.settings-view__tab.is-active {
  color: var(--primary-600);
  border-bottom-color: var(--primary-600);
  font-weight: 600;
}

.settings-view__tab-badge {
  margin-left: 6px;
  font-size: 0.65rem;
  font-weight: 600;
  padding: 1px 5px;
  background: rgba(239, 68, 68, 0.15);
  color: var(--error, #ef4444);
  border-radius: 3px;
  letter-spacing: 0.04em;
}

/* 内容区
   - 所有 tab 统一使用 80% 响应式居中 (见 .settings-view__content 顶层规则)
   - 摄像头/用户 tab: 内部撑满父容器
*/
.settings-view__content {
  display: flex;
  flex-direction: column;
  gap: 20px;
}

/* 常规 tab 卡片宽度: 全部占满 (2026-10-14 P3) */
.settings-view__content .settings-section {
  max-width: 100%;
  width: 100%;
}

/* 摄像头管理 / 用户管理 tab 撑满宽度 */
.settings-view__content--full {
  padding: 0;
}

.settings-section__title {
  font-size: 1rem;
  font-weight: 600;
  color: var(--text-primary);
}

.settings-section__items {
  display: flex;
  flex-direction: column;
}

.settings-item {
  display: flex;
  justify-content: space-between;
  padding: 12px 0;
  border-bottom: 1px solid var(--border-subtle);
}

.settings-item:last-child {
  border-bottom: none;
}

.settings-item__label {
  font-size: 0.9rem;
  color: var(--text-secondary);
}

.settings-item__value {
  font-size: 0.9rem;
  color: var(--text-primary);
}

.settings-section__about {
  font-size: 0.9rem;
  color: var(--text-secondary);
  line-height: 1.6;
}

.settings-section__about p {
  margin-bottom: 8px;
}

.settings-section__about p:last-child {
  margin-bottom: 0;
}
</style>
