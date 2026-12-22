<script setup lang="ts">
interface Props {
  fullscreen?: boolean
  text?: string
  size?: 'small' | 'medium' | 'large'
}

withDefaults(defineProps<Props>(), {
  fullscreen: false,
  text: '加载中...',
  size: 'medium',
})
</script>

<template>
  <div v-if="fullscreen" class="rv-loading rv-loading--fullscreen">
    <div class="rv-loading__content">
      <div class="rv-loading__spinner" :class="`rv-loading__spinner--${size}`" />
      <div v-if="text" class="rv-loading__text">{{ text }}</div>
    </div>
  </div>
  <div v-else class="rv-loading">
    <div class="rv-loading__spinner" :class="`rv-loading__spinner--${size}`" />
    <div v-if="text" class="rv-loading__text">{{ text }}</div>
  </div>
</template>

<style scoped>
.rv-loading {
  display: inline-flex;
  align-items: center;
  gap: 12px;
}

.rv-loading--fullscreen {
  position: fixed;
  inset: 0;
  background: rgba(3, 7, 18, 0.8);
  backdrop-filter: blur(4px);
  display: flex;
  align-items: center;
  justify-content: center;
  z-index: 2000;
}

.rv-loading__content {
  display: flex;
  flex-direction: column;
  align-items: center;
  gap: 16px;
}

.rv-loading__spinner {
  border: 3px solid rgba(99, 102, 241, 0.2);
  border-top-color: var(--primary-500);
  border-radius: 50%;
  animation: spin 0.8s linear infinite;
}

.rv-loading__spinner--small {
  width: 20px;
  height: 20px;
  border-width: 2px;
}

.rv-loading__spinner--medium {
  width: 40px;
  height: 40px;
}

.rv-loading__spinner--large {
  width: 60px;
  height: 60px;
  border-width: 4px;
}

.rv-loading__text {
  font-size: 0.9rem;
  color: var(--text-secondary);
}

@keyframes spin {
  to {
    transform: rotate(360deg);
  }
}
</style>
