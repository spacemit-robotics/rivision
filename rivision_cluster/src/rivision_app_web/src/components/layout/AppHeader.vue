/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    components/layout/AppHeader.vue
 * @Brief     :    Top bar - global quick-search, alert badge,
 *                 user/profile menu, sidebar toggle. Sticky at the top
 *                 of every authenticated page.
 *------------------------------------------------------------------------------
 */
<script setup lang="ts">
import { ref } from 'vue'
import { useRouter } from 'vue-router'
import { useAppStore } from '@/stores'

const router = useRouter()
const appStore = useAppStore()

const searchQuery = ref('')

const handleSearch = () => {
  if (searchQuery.value.trim()) {
    router.push({ name: 'Search', query: { q: searchQuery.value } })
  }
}

const handleKeyDown = (e: KeyboardEvent) => {
  if (e.key === 'Enter') {
    handleSearch()
  }
}
</script>

<template>
  <header class="app-header">
    <!-- 左侧：侧边栏切换 + 搜索 -->
    <div class="header-left">
      <button class="sidebar-toggle" @click="appStore.toggleSidebar">
        <span class="toggle-icon">☰</span>
      </button>

      <div class="global-search">
        <span class="search-icon">🔍</span>
        <input
          v-model="searchQuery"
          type="text"
          class="search-input"
          placeholder="全局搜索摄像头、告警、节点..."
          @keydown="handleKeyDown"
        />
        <div class="search-shortcut">
          <span class="key-badge">⌘</span>
          <span class="key-badge">K</span>
        </div>
      </div>
    </div>

    <!-- 右侧：用户 -->
    <div class="header-right">
    </div>
  </header>
</template>

<style scoped lang="scss">
.app-header {
  height: var(--header-height);
  background: rgba(10, 15, 26, 0.95);
  backdrop-filter: blur(20px);
  border-bottom: 1px solid var(--border-subtle);
  display: flex;
  align-items: center;
  justify-content: space-between;
  padding: 0 20px;
  position: sticky;
  top: 0;
  z-index: 50;
}

.header-left {
  display: flex;
  align-items: center;
  gap: 16px;
}

.sidebar-toggle {
  width: 40px;
  height: 40px;
  border-radius: var(--radius-md);
  background: transparent;
  border: 1px solid var(--border-subtle);
  color: var(--text-secondary);
  display: flex;
  align-items: center;
  justify-content: center;
  cursor: pointer;
  transition: all var(--transition-fast);

  &:hover {
    background: rgba(99, 102, 241, 0.1);
    border-color: var(--border-hover);
    color: var(--text-primary);
  }

  .toggle-icon {
    font-size: 1.2rem;
  }
}

.global-search {
  position: relative;
  width: 400px;
}

.search-icon {
  position: absolute;
  left: 14px;
  top: 50%;
  transform: translateY(-50%);
  font-size: 1rem;
  color: var(--text-muted);
  pointer-events: none;
}

.search-input {
  width: 100%;
  padding: 10px 80px 10px 42px;
  background: var(--bg-secondary);
  border: 1px solid var(--border-subtle);
  border-radius: var(--radius-lg);
  color: var(--text-primary);
  font-size: 0.9rem;
  outline: none;
  transition: all var(--transition-fast);

  &::placeholder {
    color: var(--text-muted);
  }

  &:focus {
    border-color: var(--primary-500);
    box-shadow: 0 0 0 3px rgba(99, 102, 241, 0.1);
  }
}

.search-shortcut {
  position: absolute;
  right: 12px;
  top: 50%;
  transform: translateY(-50%);
  display: flex;
  gap: 3px;
  pointer-events: none;
}

.key-badge {
  padding: 3px 6px;
  background: rgba(99, 102, 241, 0.1);
  border: 1px solid var(--border-subtle);
  border-radius: var(--radius-sm);
  font-family: var(--font-mono);
  font-size: 0.7rem;
  color: var(--text-muted);
}

.header-right {
  display: flex;
  align-items: center;
  gap: 12px;
}

.header-btn {
  position: relative;
  width: 40px;
  height: 40px;
  border-radius: var(--radius-md);
  background: transparent;
  border: 1px solid var(--border-subtle);
  color: var(--text-secondary);
  display: flex;
  align-items: center;
  justify-content: center;
  cursor: pointer;
  transition: all var(--transition-fast);

  &:hover {
    background: rgba(99, 102, 241, 0.1);
    border-color: var(--border-hover);
    color: var(--text-primary);
  }

  .btn-icon {
    font-size: 1.2rem;
  }
}

</style>
