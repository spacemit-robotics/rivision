<script setup lang="ts">
/**
 * Login View - 三种登录方式
 *
 * 1. 密码登录: 用户名 + 密码 (传统账号)
 * 2. 扫码登录: 电脑展示二维码, 手机扫描后确认 (仿 dsh-desktop 平台登录)
 * 3. 演示模式: 无需账号直接体验, 30 分钟有效
 */
import { ref, computed, onMounted, onUnmounted, watch, nextTick } from 'vue'
import { useRouter, useRoute } from 'vue-router'
import { useAuthStore } from '@/stores/auth'
import { authApi } from '@/api'
import type { QRStatusResponse, QRNewResponse } from '@/api/auth'
import QRCode from 'qrcode'

const router = useRouter()
const route = useRoute()
const auth = useAuthStore()

// ====== Tab 切换 ======
type TabMode = 'password' | 'qrcode' | 'demo'
const activeTab = ref<TabMode>('password')

// ====== 密码登录 ======
const username = ref('')
const password = ref('')
const showPassword = ref(false)
const submitting = ref(false)
const errorMsg = ref('')

const canSubmit = computed(() => {
  // 移除 8 字符限制, 让后端统一验证 (默认 admin/admin = 5 字符)
  return username.value.trim().length > 0 && password.value.length > 0
})

async function onPasswordLogin() {
  if (!canSubmit.value || submitting.value) return

  submitting.value = true
  errorMsg.value = ''
  try {
    await auth.login({ username: username.value.trim(), password: password.value })
    const redirect = (route.query.redirect as string) || '/chat'
    router.replace(redirect)
  } catch (e: any) {
    errorMsg.value = auth.error || e?.message || '登录失败'
  } finally {
    submitting.value = false
  }
}

// ====== 演示模式 ======
const demoLoading = ref(false)
const demoError = ref('')
async function onDemoLogin() {
  if (demoLoading.value) return
  demoLoading.value = true
  demoError.value = ''
  try {
    await auth.loginDemo()
    const redirect = (route.query.redirect as string) || '/chat'
    router.replace(redirect)
  } catch (e: any) {
    demoError.value = e?.message || '演示模式启动失败'
  } finally {
    demoLoading.value = false
  }
}

// ====== 扫码登录 ======
const qrSession = ref<QRNewResponse | null>(null)
const qrStatus = ref<QRStatusResponse | null>(null)
const qrError = ref('')
const qrLoading = ref(false)
const qrCountdown = ref(0) // 剩余秒数
const qrCanvas = ref<HTMLCanvasElement | null>(null)
let pollTimer: number | null = null
let countdownTimer: number | null = null

const qrUrl = computed(() => {
  if (!qrSession.value) return ''
  // 完整 URL: 当前 origin + qrSession.qr_url
  // qr_url 是 "host/mobile/confirm?qr=...&token=...", 来自后端 c.Request.Host
  // 为了保证 mobile 端能跳到 hub, 用 location.origin 替换
  const path = qrSession.value.qr_url
  return `${window.location.protocol}//${path}`
})

// 渲染二维码到 canvas (带重试, 因为模板 ref 在 v-else-if 里需要 nextTick 后才能拿到)
async function renderQRToCanvas(retries = 8) {
  for (let i = 0; i < retries; i++) {
    if (qrCanvas.value && qrUrl.value) {
      try {
        await QRCode.toCanvas(qrCanvas.value, qrUrl.value, {
          width: 200,
          margin: 1,
          color: {
            dark: '#1f2937',
            light: '#ffffff',
          },
        })
        return // 成功
      } catch (e) {
        console.error('[QR] render failed:', e)
        return
      }
    }
    await nextTick()
  }
  console.warn('[QR] canvas ref still null after retries')
}

// activeTab 切换到 qrcode 时自动触发 startQRSession
// 消除 click handler 的时序依赖: 不管从哪个 tab 切过来, 只要切到 qrcode 就初始化
watch(activeTab, (tab, prevTab) => {
  if (tab === 'qrcode') {
    // 已初始化过的不重复启动 (session 还在有效期内)
    if (!qrSession.value) {
      startQRSession()
    }
  } else if (prevTab === 'qrcode') {
    // 离开 qrcode tab: 停止轮询, 清理 session
    stopPolling()
    stopCountdown()
    qrSession.value = null
    qrStatus.value = null
  }
})

// qrSession 变化时画二维码 (canvas 在 v-else-if 里, 需要等 DOM 渲染)
watch(qrSession, async () => {
  if (qrSession.value) {
    await renderQRToCanvas()
  }
})

const qrStatusText = computed(() => {
  if (!qrStatus.value) return '等待生成二维码...'
  switch (qrStatus.value.status) {
    case 'pending':
      return '请使用手机扫描二维码'
    case 'scanned':
      return '已扫描, 请在手机上点击确认'
    case 'confirmed':
      return '确认成功, 正在登录...'
    case 'expired':
      return '二维码已过期, 请刷新重试'
    default:
      return qrStatus.value.status
  }
})

const qrStatusColor = computed(() => {
  switch (qrStatus.value?.status) {
    case 'scanned':
      return '#f59e0b' // amber
    case 'confirmed':
      return '#10b981' // green
    case 'expired':
      return '#ef4444' // red
    default:
      return 'var(--text-secondary)'
  }
})

// Tab 切换处理 (消除 inline 表达式, 统一入口)
function onTabClick(tab: TabMode) {
  activeTab.value = tab
  // qrcode tab 初始化由 watch(activeTab) 处理
}

async function startQRSession() {
  qrLoading.value = true
  qrError.value = ''
  try {
    const session = await authApi.createQRLogin()
    qrSession.value = session
    qrStatus.value = {
      id: session.id,
      status: 'pending',
      expires_at: session.expires_at,
    }
    qrCountdown.value = session.ttl_sec
    startCountdown()
    startPolling()
  } catch (e: any) {
    qrError.value = e?.response?.data?.error || e?.message || '生成二维码失败'
  } finally {
    qrLoading.value = false
  }
}

function startCountdown() {
  stopCountdown()
  countdownTimer = window.setInterval(() => {
    qrCountdown.value -= 1
    if (qrCountdown.value <= 0) {
      stopCountdown()
    }
  }, 1000)
}

function stopCountdown() {
  if (countdownTimer !== null) {
    clearInterval(countdownTimer)
    countdownTimer = null
  }
}

function startPolling() {
  stopPolling()
  pollTimer = window.setInterval(async () => {
    if (!qrSession.value) return
    try {
      const status = await authApi.pollQRLogin(qrSession.value.id)
      qrStatus.value = status
      if (status.status === 'confirmed' && status.token && status.user) {
        stopPolling()
        stopCountdown()
        // 自动登录
        auth.loginWithToken(status.token, status.user as any)
        const redirect = (route.query.redirect as string) || '/chat'
        router.replace(redirect)
      } else if (status.status === 'expired') {
        stopPolling()
        stopCountdown()
      }
    } catch (e) {
      // 轮询失败不显示错误, 下次重试
      console.warn('[QR] poll error:', e)
    }
  }, 2000)
}

function stopPolling() {
  if (pollTimer !== null) {
    clearInterval(pollTimer)
    pollTimer = null
  }
}

function refreshQR() {
  stopPolling()
  stopCountdown()
  startQRSession()
}

function cancelQR() {
  stopPolling()
  stopCountdown()
  qrSession.value = null
  qrStatus.value = null
  qrError.value = ''
}

onUnmounted(() => {
  stopPolling()
  stopCountdown()
})

onMounted(() => {
  if (auth.isAuthenticated) {
    const redirect = (route.query.redirect as string) || '/chat'
    router.replace(redirect)
  }
})
</script>

<template>
  <div class="login-view">
    <div class="login-card">
      <!-- ★ Logo: 使用 SPACEMIT 官方完整 logo (深色版: 黑字 + 三色绿梯形, 适配浅色主题) -->
      <div class="login-card__logo">
        <img
          src="/spacemit-logo-dark.svg"
          alt="SPACEMIT 进迭时空"
          class="login-card__logo-img"
        />
      </div>
      <p class="login-card__subtitle">视频知识智能助手</p>

      <!-- Tab 切换 -->
      <div class="login-card__tabs" role="tablist">
        <button
          type="button"
          role="tab"
          :aria-selected="activeTab === 'password'"
          :class="['login-card__tab', { 'is-active': activeTab === 'password' }]"
          @click="onTabClick('password')"
        >
          🔑 密码登录
        </button>
        <button
          type="button"
          role="tab"
          :aria-selected="activeTab === 'qrcode'"
          :class="['login-card__tab', { 'is-active': activeTab === 'qrcode' }]"
          @click="onTabClick('qrcode')"
        >
          📱 扫码登录
        </button>
        <button
          type="button"
          role="tab"
          :aria-selected="activeTab === 'demo'"
          :class="['login-card__tab', { 'is-active': activeTab === 'demo' }]"
          @click="onTabClick('demo')"
        >
          ⚡ 演示模式
        </button>
      </div>

      <!-- ============== 密码登录 ============== -->
      <form
        v-if="activeTab === 'password'"
        class="login-card__form"
        @submit.prevent="onPasswordLogin"
      >
        <div class="login-field">
          <label class="login-field__label" for="username">用户名</label>
          <input
            id="username"
            v-model="username"
            type="text"
            class="login-field__input"
            placeholder="admin"
            autocomplete="username"
            :disabled="submitting"
            required
          />
        </div>

        <div class="login-field">
          <label class="login-field__label" for="password">密码</label>
          <div class="login-field__password-wrap">
            <input
              id="password"
              v-model="password"
              :type="showPassword ? 'text' : 'password'"
              class="login-field__input login-field__input--with-toggle"
              placeholder="请输入密码"
              autocomplete="current-password"
              name="password"
              :disabled="submitting"
              required
            />
            <button
              v-if="password.length > 0"
              type="button"
              class="login-field__toggle"
              :class="{ 'is-active': showPassword }"
              @click="showPassword = !showPassword"
              tabindex="-1"
              :aria-label="showPassword ? '隐藏密码' : '显示密码'"
              :aria-pressed="showPassword"
            >
              <!-- 闭眼 (密码可见时) -->
              <svg
                v-if="showPassword"
                class="login-field__toggle-icon"
                viewBox="0 0 24 24"
                fill="none"
                stroke="currentColor"
                stroke-width="2"
                stroke-linecap="round"
                stroke-linejoin="round"
                aria-hidden="true"
              >
                <path d="M17.94 17.94A10.07 10.07 0 0 1 12 20c-7 0-11-8-11-8a18.45 18.45 0 0 1 5.06-5.94M9.9 4.24A9.12 9.12 0 0 1 12 4c7 0 11 8 11 8a18.5 18.5 0 0 1-2.16 3.19m-6.72-1.07a3 3 0 1 1-4.24-4.24" />
                <line x1="1" y1="1" x2="23" y2="23" />
              </svg>
              <!-- 张眼 (密码隐藏时) -->
              <svg
                v-else
                class="login-field__toggle-icon"
                viewBox="0 0 24 24"
                fill="none"
                stroke="currentColor"
                stroke-width="2"
                stroke-linecap="round"
                stroke-linejoin="round"
                aria-hidden="true"
              >
                <path d="M1 12s4-8 11-8 11 8 11 8-4 8-11 8-11-8-11-8z" />
                <circle cx="12" cy="12" r="3" />
              </svg>
            </button>
          </div>
        </div>

        <p v-if="errorMsg" class="login-card__error" role="alert">
          ⚠️ {{ errorMsg }}
        </p>

        <button
          type="submit"
          class="login-card__button"
          :disabled="!canSubmit || submitting"
        >
          {{ submitting ? '登录中...' : '登 录' }}
        </button>

        <p class="login-card__hint">
          默认账号: <code>admin</code> / <code>admin</code>, 没有账号? 请联系管理员开通
        </p>
      </form>

      <!-- ============== 扫码登录 ============== -->
      <div v-else-if="activeTab === 'qrcode'" class="login-card__form login-card__qrcode">
        <!-- 加载中: 骨架屏 + spinner -->
        <div v-if="qrLoading" class="login-card__qr-loading">
          <div class="login-card__qr-skeleton">
            <div class="login-card__qr-skeleton-inner"></div>
          </div>
          <p class="login-card__qr-loading-text">
            <span class="login-card__qr-spinner"></span>
            正在生成二维码...
          </p>
        </div>

        <template v-else-if="qrSession">
          <div class="login-card__qr-frame">
            <canvas
              ref="qrCanvas"
              class="login-card__qr-canvas"
              aria-label="登录二维码"
            ></canvas>
          </div>

          <!-- 状态行: 状态文字 + 倒计时 并排, 节省高度 -->
          <div class="login-card__qr-status-row">
            <p class="login-card__qr-status" :style="{ color: qrStatusColor }">
              {{ qrStatusText }}
            </p>
            <span v-if="qrCountdown > 0" class="login-card__qr-timer">
              ⏱ {{ qrCountdown }}s
            </span>
          </div>

          <div class="login-card__qr-actions">
            <button
              v-if="qrStatus?.status === 'expired'"
              type="button"
              class="login-card__button"
              @click="refreshQR"
            >
              刷新二维码
            </button>
            <button
              v-else
              type="button"
              class="login-card__button login-card__button--ghost"
              @click="cancelQR"
            >
              取消扫码
            </button>
          </div>
        </template>

        <p v-if="qrError" class="login-card__error" role="alert">
          ⚠️ {{ qrError }}
        </p>

        <p class="login-card__hint">
          📌 用手机相机扫描, 5 分钟内有效.
        </p>
      </div>

      <!-- ============== 演示模式 ============== -->
      <div v-else-if="activeTab === 'demo'" class="login-card__form login-card__demo">
        <div class="login-card__demo-icon">⚡</div>
        <p class="login-card__demo-title">无需账号, 一键体验</p>
        <p class="login-card__demo-desc">
          演示模式自动创建临时账号, 拥有只读权限.<br />
          30 分钟后自动过期, 适合初次体验平台功能.
        </p>

        <p v-if="demoError" class="login-card__error" role="alert">
          ⚠️ {{ demoError }}
        </p>

        <button
          type="button"
          class="login-card__button login-card__button--demo"
          :disabled="demoLoading"
          @click="onDemoLogin"
        >
          {{ demoLoading ? '启动中...' : '🚀 进入演示模式' }}
        </button>

        <p class="login-card__hint">
          💡 提示: 演示模式下你只能查看和体验, 无权修改数据.
        </p>
      </div>
    </div>
  </div>
</template>

<style scoped>
.login-view {
  display: flex;
  align-items: center;
  justify-content: center;
  min-height: 100vh;
  background: var(--bg-primary);
  padding: 16px;
}

.login-card {
  width: 100%;
  max-width: 460px;
  padding: 36px 32px;
  background: var(--bg-card);
  border: 1px solid var(--border-subtle);
  border-radius: var(--radius-xl);
  box-shadow: 0 8px 32px rgba(0, 0, 0, 0.12);
}

/* ★ SPACEMIT 官方完整 logo 容器
 * 使用 spacemit-logo-dark.svg (黑字 + 三色绿梯形, 已适配浅色背景)
 * 原 spacemit-logo.svg 是白色版本, 用于深色卡片 */
.login-card__logo {
  display: flex;
  align-items: center;
  justify-content: center;
  margin: 0 0 8px 0;
}

.login-card__logo-img {
  height: 48px;
  width: auto;
  display: block;
  object-fit: contain;
}

.login-card__subtitle {
  font-size: 0.95rem;
  color: var(--text-secondary);
  margin: 0 0 24px 0;
  text-align: center;
}

.login-card__tabs {
  display: flex;
  gap: 4px;
  margin-bottom: 24px;
  border-bottom: 1px solid var(--border-subtle);
}

.login-card__tab {
  flex: 1;
  padding: 10px 4px;
  background: transparent;
  border: none;
  border-bottom: 2px solid transparent;
  color: var(--text-secondary);
  font-size: 0.88rem;
  font-weight: 500;
  cursor: pointer;
  transition: all var(--transition-fast);
  white-space: nowrap;
}

.login-card__tab:hover {
  color: var(--text-primary);
}

.login-card__tab.is-active {
  color: var(--primary-600);
  border-bottom-color: var(--primary-600);
}

.login-card__form {
  display: flex;
  flex-direction: column;
  gap: 16px;
  /* ★ 三个 tab 统一最小高度, 切换时不会闪跳 */
  min-height: 380px;
}

.login-field {
  display: flex;
  flex-direction: column;
  gap: 6px;
}

.login-field__label {
  font-size: 0.85rem;
  color: var(--text-secondary);
  font-weight: 500;
}

.login-field__input {
  width: 100%;
  padding: 10px 14px;
  border: 1px solid var(--border-subtle);
  border-radius: var(--radius-md);
  background: var(--bg-primary);
  color: var(--text-primary);
  font-size: 0.95rem;
  transition: border-color var(--transition-fast);
  box-sizing: border-box;
}

/* 密码框专用: 右侧预留 40px 给 toggle 按钮 */
.login-field__input--with-toggle {
  padding-right: 44px;
}

.login-field__input:focus {
  outline: none;
  border-color: var(--primary-500);
}

.login-field__input:disabled {
  opacity: 0.6;
  cursor: not-allowed;
}

.login-field__password-wrap {
  position: relative;
}

.login-field__toggle {
  position: absolute;
  right: 6px;
  top: 50%;
  transform: translateY(-50%);
  display: inline-flex;
  align-items: center;
  justify-content: center;
  width: 32px;
  height: 32px;
  background: transparent;
  border: none;
  cursor: pointer;
  padding: 0;
  border-radius: var(--radius-sm);
  color: var(--text-muted);
  transition: color var(--transition-fast), background var(--transition-fast);
  /* ★ 浮在 input 之上, 防止密码字符遮挡 */
  z-index: 1;
}

.login-field__toggle:hover {
  background: var(--bg-subtle);
  color: var(--text-primary);
}

.login-field__toggle:focus-visible {
  outline: 2px solid var(--primary-500);
  outline-offset: 1px;
}

.login-field__toggle.is-active {
  color: var(--primary-600, #6366f1);
}

.login-field__toggle-icon {
  width: 18px;
  height: 18px;
  display: block;
  pointer-events: none;
}

.login-card__error {
  background: rgba(239, 68, 68, 0.1);
  color: #ef4444;
  padding: 10px 12px;
  border-radius: var(--radius-md);
  font-size: 0.9rem;
  margin: 0;
  border: 1px solid rgba(239, 68, 68, 0.2);
}

.login-card__button {
  width: 100%;
  padding: 12px;
  background: linear-gradient(135deg, var(--primary-600), var(--primary-700));
  color: white;
  border: none;
  border-radius: var(--radius-md);
  font-size: 0.95rem;
  font-weight: 600;
  cursor: pointer;
  transition: all var(--transition-fast);
}

.login-card__button:hover:not(:disabled) {
  transform: translateY(-1px);
  box-shadow: 0 6px 20px rgba(99, 102, 241, 0.35);
}

.login-card__button:disabled {
  opacity: 0.5;
  cursor: not-allowed;
}

.login-card__button--ghost {
  background: transparent;
  color: var(--text-secondary);
  border: 1px solid var(--border-subtle);
  box-shadow: none;
}

.login-card__button--ghost:hover:not(:disabled) {
  background: var(--bg-subtle);
  box-shadow: none;
  transform: none;
}

.login-card__button--demo {
  background: linear-gradient(135deg, #f59e0b, #d97706);
}

.login-card__button--demo:hover:not(:disabled) {
  box-shadow: 0 6px 20px rgba(245, 158, 11, 0.35);
}

.login-card__hint {
  font-size: 0.82rem;
  color: var(--text-muted);
  margin: 8px 0 0 0;
  text-align: center;
}

.login-card__hint code {
  background: var(--bg-subtle);
  padding: 2px 6px;
  border-radius: 4px;
  font-size: 0.85em;
}

/* ============ 扫码登录样式 ============ */
.login-card__qrcode {
  align-items: center;
}

.login-card__qr-frame {
  width: 180px;
  height: 180px;
  border: 1px solid var(--border-subtle);
  border-radius: var(--radius-md);
  display: flex;
  align-items: center;
  justify-content: center;
  background: #ffffff;
  margin: 0 auto;
  padding: 6px;
  box-sizing: border-box;
}

.login-card__qr-canvas {
  width: 168px !important;
  height: 168px !important;
  display: block;
}

/* 状态行: 状态文字 + 倒计时 chip 并排 */
.login-card__qr-status-row {
  display: flex;
  align-items: center;
  justify-content: center;
  gap: 8px;
  flex-wrap: wrap;
}

.login-card__qr-status {
  font-size: 0.88rem;
  font-weight: 600;
  text-align: center;
  margin: 0;
  transition: color var(--transition-fast);
}

.login-card__qr-timer {
  font-size: 0.75rem;
  color: var(--text-muted);
  background: var(--bg-subtle);
  padding: 2px 8px;
  border-radius: 10px;
  white-space: nowrap;
}

.login-card__qr-actions {
  width: 100%;
  display: flex;
  gap: 8px;
}

/* 加载骨架屏 + spinner */
.login-card__qr-loading {
  display: flex;
  flex-direction: column;
  align-items: center;
  gap: 12px;
}

.login-card__qr-skeleton {
  width: 180px;
  height: 180px;
  border: 1px solid var(--border-subtle);
  border-radius: var(--radius-md);
  background: var(--bg-subtle);
  display: flex;
  align-items: center;
  justify-content: center;
  animation: qr-skeleton-pulse 1.4s ease-in-out infinite;
}

.login-card__qr-skeleton-inner {
  width: 120px;
  height: 120px;
  border: 2px dashed var(--border-subtle);
  border-radius: var(--radius-sm);
}

@keyframes qr-skeleton-pulse {
  0%, 100% { opacity: 1; }
  50% { opacity: 0.5; }
}

.login-card__qr-loading-text {
  display: flex;
  align-items: center;
  gap: 8px;
  font-size: 0.88rem;
  color: var(--text-secondary);
  margin: 0;
}

.login-card__qr-spinner {
  display: inline-block;
  width: 14px;
  height: 14px;
  border: 2px solid var(--border-subtle);
  border-top-color: var(--primary-500, #6366f1);
  border-radius: 50%;
  animation: qr-spin 0.7s linear infinite;
  flex-shrink: 0;
}

@keyframes qr-spin {
  to { transform: rotate(360deg); }
}

/* ============ 演示模式样式 ============ */
.login-card__demo {
  align-items: center;
  text-align: center;
}

.login-card__demo-icon {
  font-size: 2.4rem;
  margin-bottom: 4px;
  line-height: 1;
}

.login-card__demo-title {
  font-size: 1.05rem;
  font-weight: 600;
  color: var(--text-primary);
  margin: 0 0 4px 0;
}

.login-card__demo-desc {
  font-size: 0.85rem;
  color: var(--text-secondary);
  line-height: 1.55;
  margin: 0 0 4px 0;
}
</style>
