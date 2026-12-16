/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    main.ts
 * @Brief     :    Vite entrypoint — creates the Vue app, wires Pinia,
 *                 the router and global stylesheet, then mounts #app.
 *------------------------------------------------------------------------------
 */
import { createApp } from 'vue'
import { createPinia } from 'pinia'
import router from './router'
import App from './App.vue'
import { useAuthStore } from '@/stores/auth'
import { useWsStore } from '@/stores/ws'
import { setSessionInvalidator } from '@/utils/session'

// 全局样式
import './assets/styles/reset.scss'

const app = createApp(App)

// Pinia
const pinia = createPinia()
app.use(pinia)

// Router
app.use(router)

// 401 会话失效: 由 api/client.ts 调用, 这里统一清除内存 + 持久化状态.
// 放在 main.ts 注册可以避免 client.ts 直接依赖 Pinia store (循环依赖).
// 注: app.use(pinia) 已在上方执行, 回调内 useAuthStore() 才能拿到 active pinia.
setSessionInvalidator(() => {
  useAuthStore().clearSession()
  useWsStore().disconnect()
})

// 挂载
app.mount('#app')
