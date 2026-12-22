/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    components/common/Loading/Loading.vue
 * @Brief     :    Inline loading spinner - optional fullscreen mode and
 *                 custom text.
 *------------------------------------------------------------------------------
 */
<script setup lang="ts">
interface Props {
  fullscreen?: boolean
  text?: string
}

withDefaults(defineProps<Props>(), {
  fullscreen: false,
  text: '加载中...',
})
</script>

<template>
  <div v-if="fullscreen" class="rv-loading rv-loading--fullscreen">
    <div class="rv-loading__content">
      <div class="rv-loading__spinner" />
      <div v-if="text" class="rv-loading__text">{{ text }}</div>
    </div>
  </div>
  <div v-else class="rv-loading">
    <div class="rv-loading__spinner" />
    <div v-if="text" class="rv-loading__text">{{ text }}</div>
  </div>
</template>

<style scoped lang="scss">
.rv-loading {
  display: inline-flex;
  align-items: center;
  gap: 12px;

  &--fullscreen {
    position: fixed;
    inset: 0;
    background: rgba(3, 7, 18, 0.8);
    backdrop-filter: blur(4px);
    display: flex;
    align-items: center;
    justify-content: center;
    z-index: 2000;
  }

  &__content {
    display: flex;
    flex-direction: column;
    align-items: center;
    gap: 16px;
  }

  &__spinner {
    width: 40px;
    height: 40px;
    border: 3px solid rgba(99, 102, 241, 0.2);
    border-top-color: var(--primary-500);
    border-radius: 50%;
    animation: spin 0.8s linear infinite;
  }

  &__text {
    font-size: 0.9rem;
    color: var(--text-secondary);
  }
}

@keyframes spin {
  to {
    transform: rotate(360deg);
  }
}
</style>
