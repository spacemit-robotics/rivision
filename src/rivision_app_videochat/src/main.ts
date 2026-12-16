import { createApp } from 'vue'
import { createPinia } from 'pinia'
import router from './router'
import App from './App.vue'

// Global styles
import './assets/styles/main.css'

// Plugin handler 注册 (可插拔架构, 必须在 mount 之前)
import { registerAllHandlers } from './composables/pluginRegistry'
registerAllHandlers()

const app = createApp(App)

// Pinia
const pinia = createPinia()
app.use(pinia)

// Router
app.use(router)

// Mount
app.mount('#app')
