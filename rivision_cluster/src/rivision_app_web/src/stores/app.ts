/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    stores/app.ts
 * @Brief     :    Global UI state — sidebar, theme, device type, page
 *                 title, fullscreen flag. Persists to localStorage so the
 *                 shell looks the same after a refresh.
 *------------------------------------------------------------------------------
 */
import { defineStore } from 'pinia'
import { ref, computed } from 'vue'

export type SidebarCollapsed = boolean
export type Theme = 'dark' | 'light'

export const useAppStore = defineStore('app', () => {
  // State
  const sidebarCollapsed = ref(false)
  const theme = ref<Theme>('dark')
  const deviceType = ref<'desktop' | 'tablet' | 'mobile'>('desktop')
  const pageLoading = ref(false)
  const pageTitle = ref('')

  // 全屏状态
  const isFullscreen = ref(false)

  // Getters
  const isMobile = computed(() => deviceType.value === 'mobile')
  const isTablet = computed(() => deviceType.value === 'tablet')
  const isDesktop = computed(() => deviceType.value === 'desktop')

  // Actions
  function toggleSidebar() {
    sidebarCollapsed.value = !sidebarCollapsed.value
    localStorage.setItem('sidebarCollapsed', String(sidebarCollapsed.value))
  }

  function setSidebarCollapsed(collapsed: boolean) {
    sidebarCollapsed.value = collapsed
    localStorage.setItem('sidebarCollapsed', String(collapsed))
  }

  function setTheme(newTheme: Theme) {
    theme.value = newTheme
    localStorage.setItem('theme', newTheme)
    document.documentElement.setAttribute('data-theme', newTheme)
  }

  function toggleTheme() {
    setTheme(theme.value === 'dark' ? 'light' : 'dark')
  }

  function setDeviceType(type: 'desktop' | 'tablet' | 'mobile') {
    deviceType.value = type
  }

  function setPageLoading(loading: boolean) {
    pageLoading.value = loading
  }

  function setPageTitle(title: string) {
    pageTitle.value = title
    document.title = `${title} - RiVision V2`
  }

  function setFullscreen(full: boolean) {
    isFullscreen.value = full
    if (full) {
      document.documentElement.requestFullscreen?.()
    } else {
      document.exitFullscreen?.()
    }
  }

  function initFromStorage() {
    // 恢复侧边栏状态
    const storedSidebar = localStorage.getItem('sidebarCollapsed')
    if (storedSidebar !== null) {
      sidebarCollapsed.value = storedSidebar === 'true'
    }

    // 恢复主题
    const storedTheme = localStorage.getItem('theme')
    if (storedTheme) {
      theme.value = storedTheme as Theme
      document.documentElement.setAttribute('data-theme', storedTheme)
    }

    // 检测设备类型
    const width = window.innerWidth
    if (width < 768) {
      deviceType.value = 'mobile'
      sidebarCollapsed.value = true
    } else if (width < 1024) {
      deviceType.value = 'tablet'
    } else {
      deviceType.value = 'desktop'
    }

    // 监听窗口大小变化
    window.addEventListener('resize', () => {
      const width = window.innerWidth
      if (width < 768) {
        deviceType.value = 'mobile'
        sidebarCollapsed.value = true
      } else if (width < 1024) {
        deviceType.value = 'tablet'
      } else {
        deviceType.value = 'desktop'
      }
    })
  }

  return {
    // State
    sidebarCollapsed,
    theme,
    deviceType,
    pageLoading,
    pageTitle,
    isFullscreen,
    // Getters
    isMobile,
    isTablet,
    isDesktop,
    // Actions
    toggleSidebar,
    setSidebarCollapsed,
    setTheme,
    toggleTheme,
    setDeviceType,
    setPageLoading,
    setPageTitle,
    setFullscreen,
    initFromStorage,
  }
})
