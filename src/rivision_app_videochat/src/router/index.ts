/**
 * Chat Router Configuration
 *
 * 嵌套布局: /chat /agents /settings 都需要 AppLayout 包裹 (侧栏 + 顶栏)
 * /login 单独渲染, 不套 layout
 *
 * P0: 加入 auth 守卫, 未登录跳 /login?redirect=...
 */

import { createRouter, createWebHistory, type RouteRecordRaw } from 'vue-router'
import AppLayout from '@/components/layout/AppLayout.vue'
import { useAuthStore } from '@/stores/auth'

const routes: RouteRecordRaw[] = [
  {
    path: '/',
    redirect: '/chat',
  },
  {
    path: '/login',
    name: 'Login',
    component: () => import('@/views/LoginView.vue'),
    meta: { title: '登录', layout: 'none', public: true },
  },
  {
    // ★ 手机扫码后跳转的确认页 (public: 不需登录)
    path: '/mobile/confirm',
    name: 'MobileConfirm',
    component: () => import('@/views/MobileConfirmView.vue'),
    meta: { title: '扫码登录确认', layout: 'none', public: true },
  },
  {
    path: '/',
    component: AppLayout,
    meta: { requiresAuth: true },
    children: [
      {
        path: 'chat',
        name: 'Chat',
        component: () => import('@/views/ChatView.vue'),
        meta: { title: '视频智能助手', requiresAuth: true },
      },
      {
        path: 'agents',
        name: 'AgentStore',
        component: () => import('@/views/AgentStoreView.vue'),
        meta: { title: 'Agent 商店', requiresAuth: true },
      },
      {
        path: 'settings',
        name: 'Settings',
        component: () => import('@/views/SettingsView.vue'),
        meta: { title: '设置', requiresAuth: true },
      },
      {
        // 2026-10-14 P1: 摄像头管理 (2026-10-14 改造: 嵌入到设置 tab, 旧 URL 重定向)
        path: 'cameras',
        redirect: '/settings?tab=cameras',
      },
      {
        // ★ P0 FIX (2026-10-21, bug #tips-404-no-route):
        //   点 SmartTipInbox 的"查看全部 N 条"会 emit navigate('/tips'),
        //   但此前没有此路由 → 404. 现在加进来.
        path: 'tips',
        name: 'Tips',
        component: () => import('@/views/TipsView.vue'),
        meta: { title: '智能提示', requiresAuth: true },
      },
    ],
  },
  {
    path: '/:pathMatch(.*)*',
    name: 'NotFound',
    component: () => import('@/views/NotFoundView.vue'),
    meta: { title: '404', public: true },
  },
]

const router = createRouter({
  history: createWebHistory(),
  routes,
})

/**
 * P0: Auth 守卫
 * - 启动时调用 initFromStorage, 把 localStorage 中的 token 加载到 store
 * - 受保护路由未登录 → 跳 /login?redirect=<原路径>
 * - 已登录访问 /login → 跳到 /chat
 */
router.beforeEach((to, _from, next) => {
  const auth = useAuthStore()
  // 首次访问时初始化 (从 localStorage 读 token)
  if (!auth.token) {
    auth.initFromStorage()
  }

  const requiresAuth = to.matched.some((r) => r.meta?.requiresAuth)
  const isPublic = to.matched.some((r) => r.meta?.public)

  if (requiresAuth && !auth.isAuthenticated) {
    // 受保护 + 未登录 → /login
    next({ path: '/login', query: { redirect: to.fullPath } })
    return
  }

  if (to.path === '/login' && auth.isAuthenticated) {
    // 已登录访问 /login → 跳到 redirect 或 /chat
    const redirect = (to.query.redirect as string) || '/chat'
    next(redirect)
    return
  }

  next()
})

// Update page title on navigation
router.beforeEach((to, _from, next) => {
  const title = to.meta.title as string | undefined
  document.title = title ? `${title} - VideoChat` : 'VideoChat'
  next()
})

export default router
