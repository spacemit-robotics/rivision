/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    App.vue
 * @Brief     :    SPA root - global error boundary, auth bootstrap,
 *                 ToastContainer portal, and the RouterView mount
 *                 point. Mounts exactly once.
 *------------------------------------------------------------------------------
 */
<script setup lang="ts">
import { onMounted, ref } from 'vue'
import { useRouter } from 'vue-router'
import { useAuthStore, useAppStore, useWsStore } from '@/stores'
import { useToast } from '@/composables/useToast'
import ToastContainer from '@/components/common/Toast/ToastContainer.vue'

const router = useRouter()
const authStore = useAuthStore()
const appStore = useAppStore()
const wsStore = useWsStore()
const toast = useToast()
const wsRetryCount = ref(0)
const WS_MAX_RETRIES = 3
const WS_RETRY_DELAY = 3000

async function connectWebSocket() {
  if (!authStore.isAuthenticated) return
  try {
    await wsStore.connect()
    if (wsRetryCount.value > 0) {
      toast.success('WebSocket reconnect successful')
    }
    wsRetryCount.value = 0
  } catch (error) {
    wsRetryCount.value++
    console.error(`WebSocket connection failed (${wsRetryCount.value}/${WS_MAX_RETRIES}):`, error)

    if (wsRetryCount.value === 1) {
      toast.warning('Real-time connection failed, retrying...')
    } else if (wsRetryCount.value >= WS_MAX_RETRIES) {
      toast.error('Real-time connection failed, please refresh the page')
    }

    if (wsRetryCount.value < WS_MAX_RETRIES) {
      setTimeout(connectWebSocket, WS_RETRY_DELAY * wsRetryCount.value)
    }
  }
}

// ★ P0-exp FIX: 监听 API 401 事件，清除过期 token 并强制重新登录
// 注：此监听已迁移到 api/client.ts 401 handler 直接调用 router.push，
// 此处保留作为双重保险（其他模块也可能 dispatch 此事件）
function handleTokenInvalid() {
  authStore.logout()
  wsStore.disconnect()
  router.push('/login')
}

onMounted(async () => {
  appStore.initFromStorage()
  authStore.initFromStorage()
  await connectWebSocket()
  window.addEventListener('auth:token-invalid', handleTokenInvalid)
})
</script>

<template>
  <RouterView v-slot="{ Component }">
    <component :is="Component" />
  </RouterView>
  <ToastContainer />
</template>

<style>
#app {
  min-height: 100vh;
}
</style>
