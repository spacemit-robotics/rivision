<script setup lang="ts">
import { ref } from 'vue'
import { useRouter } from 'vue-router'

const router = useRouter()
const seconds = ref(5)

setTimeout(() => {
  router.push('/')
}, seconds.value * 1000)
</script>

<template>
  <div class="not-found-view">
    <div class="not-found-content">
      <div class="error-code">404</div>
      <h1 class="error-title">页面未找到</h1>
      <p class="error-description">
        抱歉，您访问的页面不存在或已被移除
      </p>
      <button class="back-btn" @click="router.push('/')">
        返回首页 ({{ seconds }}s)
      </button>
    </div>
  </div>
</template>

<style scoped>
.not-found-view {
  display: flex;
  align-items: center;
  justify-content: center;
  min-height: 100vh;
  background: var(--bg-primary);
}

.not-found-content {
  text-align: center;
  padding: 40px;
}

.error-code {
  font-size: 120px;
  font-weight: 800;
  color: var(--primary-600);
  line-height: 1;
  margin-bottom: 16px;
  text-shadow: 0 4px 20px rgba(59, 130, 246, 0.3);
}

.error-title {
  font-size: 2rem;
  font-weight: 700;
  color: var(--text-primary);
  margin-bottom: 12px;
}

.error-description {
  font-size: 1rem;
  color: var(--text-secondary);
  margin-bottom: 32px;
}

.back-btn {
  padding: 12px 24px;
  background: var(--primary-600);
  color: white;
  border: none;
  border-radius: var(--radius-md);
  font-size: 1rem;
  font-weight: 500;
  cursor: pointer;
  transition: all var(--transition-fast);
}

.back-btn:hover {
  background: var(--primary-700);
  transform: translateY(-2px);
}
</style>
