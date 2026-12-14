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

// 全局样式
import './assets/styles/reset.scss'

const app = createApp(App)

// Pinia
const pinia = createPinia()
app.use(pinia)

// Router
app.use(router)

// 挂载
app.mount('#app')
