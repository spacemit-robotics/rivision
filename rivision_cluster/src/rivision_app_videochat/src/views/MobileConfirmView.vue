<script setup lang="ts">
/**
 * Mobile Confirm View
 *
 * 扫码登录的手机端确认页面.
 * 用户用手机扫了电脑上的二维码后, 会跳到本页面.
 * 如果手机端已登录 (有 token), 提示"在电脑上确认"; 点击按钮即把当前用户绑到 QR 会话.
 * 如果手机端未登录, 提示"请先在手机上登录或注册".
 */
import { ref, computed, onMounted } from 'vue'
import { useRoute, useRouter } from 'vue-router'
import { authApi } from '@/api'
import { useAuthStore } from '@/stores/auth'

const route = useRoute()
const router = useRouter()
const auth = useAuthStore()

const qrId = computed(() => (route.query.qr as string) || '')
const token = computed(() => (route.query.token as string) || '')

const loading = ref(false)
const success = ref(false)
const errorMsg = ref('')
const alreadyConfirmed = ref(false)

const isAuthed = computed(() => auth.isAuthenticated)
const username = computed(() => auth.user?.username || '')

onMounted(() => {
  if (!qrId.value || !token.value) {
    errorMsg.value = '无效的二维码参数'
  }
})

async function onConfirm() {
  if (!qrId.value || !token.value) return
  if (!isAuthed.value) {
    errorMsg.value = '请先在手机上登录账号, 再回来确认'
    return
  }
  loading.value = true
  errorMsg.value = ''
  try {
    // 1. 通知 hub 二维码已被扫描
    try {
      await authApi.markQRScanned(qrId.value)
    } catch {
      // 忽略 scanned 失败, 继续 confirm
    }
    // 2. 正式确认: 携带 token + 当前用户 JWT (client 会在 Authorization 头里加)
    const res = await authApi.confirmQRLogin(qrId.value, token.value)
    if (res.success) {
      success.value = true
      setTimeout(() => router.push('/chat'), 800)
    } else {
      errorMsg.value = res.message || '确认失败'
    }
  } catch (e: any) {
    errorMsg.value = e?.response?.data?.error || e?.message || '确认失败'
  } finally {
    loading.value = false
  }
}

function goLogin() {
  router.push({
    path: '/login',
    query: { redirect: route.fullPath },
  })
}
</script>

<template>
  <div class="mobile-confirm">
    <div class="mobile-confirm__card">
      <div class="mobile-confirm__icon">
        <span v-if="success">✅</span>
        <span v-else-if="errorMsg">⚠️</span>
        <span v-else>📱</span>
      </div>

      <h1 class="mobile-confirm__title">
        {{ success ? '已确认' : '扫码登录确认' }}
      </h1>

      <p v-if="!errorMsg && !success" class="mobile-confirm__desc">
        请确认是<b>本人操作</b>后, 点击下方按钮授权电脑端登录.
      </p>

      <div v-if="isAuthed" class="mobile-confirm__user">
        <div class="mobile-confirm__avatar">{{ username.charAt(0).toUpperCase() }}</div>
        <div>
          <div class="mobile-confirm__username">{{ username }}</div>
          <div class="mobile-confirm__role">{{ auth.user?.role || 'user' }}</div>
        </div>
      </div>

      <p v-if="errorMsg" class="mobile-confirm__error">{{ errorMsg }}</p>

      <template v-if="!success">
        <button
          v-if="isAuthed"
          class="mobile-confirm__button"
          :disabled="loading || !qrId || !token"
          @click="onConfirm"
        >
          {{ loading ? '确认中...' : '✓ 授权登录' }}
        </button>
        <button v-else class="mobile-confirm__button" @click="goLogin">
          先去登录
        </button>
      </template>

      <p v-if="success" class="mobile-confirm__success-hint">
        电脑端正在登录, 请稍候...
      </p>
    </div>
  </div>
</template>

<style scoped>
.mobile-confirm {
  display: flex;
  align-items: center;
  justify-content: center;
  min-height: 100vh;
  background: linear-gradient(135deg, #667eea 0%, #764ba2 100%);
  padding: 16px;
}

.mobile-confirm__card {
  width: 100%;
  max-width: 360px;
  background: white;
  border-radius: 16px;
  padding: 32px 24px;
  text-align: center;
  box-shadow: 0 20px 60px rgba(0, 0, 0, 0.3);
}

.mobile-confirm__icon {
  font-size: 3.5rem;
  margin-bottom: 12px;
}

.mobile-confirm__title {
  font-size: 1.4rem;
  font-weight: 700;
  color: #1f2937;
  margin: 0 0 12px 0;
}

.mobile-confirm__desc {
  font-size: 0.95rem;
  color: #6b7280;
  line-height: 1.6;
  margin: 0 0 24px 0;
}

.mobile-confirm__user {
  display: flex;
  align-items: center;
  gap: 12px;
  background: #f3f4f6;
  padding: 12px 16px;
  border-radius: 12px;
  margin-bottom: 24px;
  text-align: left;
}

.mobile-confirm__avatar {
  width: 40px;
  height: 40px;
  background: linear-gradient(135deg, #667eea, #764ba2);
  color: white;
  font-size: 1.2rem;
  font-weight: 600;
  display: flex;
  align-items: center;
  justify-content: center;
  border-radius: 50%;
  flex-shrink: 0;
}

.mobile-confirm__username {
  font-size: 0.95rem;
  font-weight: 600;
  color: #1f2937;
}

.mobile-confirm__role {
  font-size: 0.78rem;
  color: #6b7280;
}

.mobile-confirm__error {
  background: #fef2f2;
  color: #dc2626;
  padding: 10px 12px;
  border-radius: 8px;
  font-size: 0.88rem;
  margin: 0 0 16px 0;
  border: 1px solid #fecaca;
}

.mobile-confirm__button {
  width: 100%;
  padding: 14px;
  background: linear-gradient(135deg, #667eea, #764ba2);
  color: white;
  border: none;
  border-radius: 12px;
  font-size: 1rem;
  font-weight: 600;
  cursor: pointer;
  transition: all 0.2s;
}

.mobile-confirm__button:hover:not(:disabled) {
  transform: translateY(-1px);
  box-shadow: 0 8px 20px rgba(102, 126, 234, 0.4);
}

.mobile-confirm__button:disabled {
  opacity: 0.5;
  cursor: not-allowed;
}

.mobile-confirm__success-hint {
  font-size: 0.9rem;
  color: #10b981;
  margin: 16px 0 0 0;
}
</style>
