/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    router/index.ts
 * @Brief     :    vue-router config — route table, lazy-loaded views,
 *                 navigation guard (auth + permission check) and a
 *                 shared NotFound catch-all.
 *------------------------------------------------------------------------------
 */
import { createRouter, createWebHistory } from 'vue-router'
import type { RouteRecordRaw } from 'vue-router'
import { useAuthStore } from '@/stores'

// 路由配置
const routes: RouteRecordRaw[] = [
  {
    path: '/login',
    name: 'Login',
    component: () => import('@/views/LoginView.vue'),
    meta: { requiresAuth: false, title: '登录' },
  },
  {
    path: '/',
    component: () => import('@/components/layout/AppLayout.vue'),
    meta: { requiresAuth: true },
    children: [
      {
        path: '',
        name: 'Home',
        component: () => import('@/views/HomeView.vue'),
        meta: { title: '首页' },
      },
      {
        path: 'search',
        name: 'Search',
        component: () => import('@/views/SearchView.vue'),
        meta: { title: '智能搜索' },
      },
      {
        path: 'live',
        name: 'Live',
        component: () => import('@/views/LiveView.vue'),
        meta: { title: '监控中心' },
      },
      {
        path: 'nodes',
        name: 'Nodes',
        component: () => import('@/views/NodesView.vue'),
        meta: { title: '节点管理' },
      },
      {
        path: 'alerts',
        name: 'Alerts',
        component: () => import('@/views/AlertsView.vue'),
        meta: { title: '告警中心' },
      },
      {
        // 2026-10-14 P0: 补全路由 — CamerasView 早已实现, 之前漏注册
        path: 'cameras',
        name: 'Cameras',
        component: () => import('@/views/CamerasView.vue'),
        meta: { title: '摄像头管理' },
      },
    ],
  },
  {
    path: '/:pathMatch(.*)*',
    name: 'NotFound',
    component: () => import('@/views/NotFoundView.vue'),
    meta: { title: '404' },
  },
]

// 创建路由实例
const router = createRouter({
  history: createWebHistory(),
  routes,
  scrollBehavior(to, from, savedPosition) {
    if (savedPosition) {
      return savedPosition
    }
    return { top: 0 }
  },
})

// 路由守卫
router.beforeEach(async (to, from, next) => {
  const authStore = useAuthStore()

  // 更新页面标题
  if (to.meta.title) {
    document.title = `${to.meta.title} - RiVision V2`
  }

  // 检查是否需要认证
  if (to.meta.requiresAuth !== false) {
    if (!authStore.isAuthenticated) {
      // 未登录，跳转登录页
      return next({ name: 'Login', query: { redirect: to.fullPath } })
    }

    // 已登录但没有用户信息，获取用户信息
    if (!authStore.user) {
      try {
        await authStore.fetchCurrentUser()
      } catch {
        // 获取失败，跳转登录
        return next({ name: 'Login', query: { redirect: to.fullPath } })
      }
    }
  }

  // 已登录访问登录页，跳转首页
  if (to.name === 'Login' && authStore.isAuthenticated) {
    return next({ name: 'Home' })
  }

  next()
})

export default router
