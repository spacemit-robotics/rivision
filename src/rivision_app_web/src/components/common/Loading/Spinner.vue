/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    components/common/Loading/Spinner.vue
 * @Brief     :    Pure spinner - three sizes, customisable colour.
 *                 Lower-level than Loading.vue (no text / fullscreen).
 *------------------------------------------------------------------------------
 */
<script setup lang="ts">
interface Props {
  size?: 'small' | 'medium' | 'large'
  color?: string
}

withDefaults(defineProps<Props>(), {
  size: 'medium',
  color: 'var(--primary-500)',
})
</script>

<template>
  <div class="rv-spinner" :class="`rv-spinner--${size}`" :style="{ '--spinner-color': color }">
    <div class="rv-spinner__circle" />
  </div>
</template>

<style scoped lang="scss">
.rv-spinner {
  display: inline-flex;
  align-items: center;
  justify-content: center;

  &--small {
    width: 16px;
    height: 16px;
  }

  &--medium {
    width: 32px;
    height: 32px;
  }

  &--large {
    width: 48px;
    height: 48px;
  }

  &__circle {
    width: 100%;
    height: 100%;
    border: 3px solid rgba(255, 255, 255, 0.1);
    border-top-color: var(--spinner-color, var(--primary-500));
    border-radius: 50%;
    animation: spin 0.8s linear infinite;
  }
}

@keyframes spin {
  to {
    transform: rotate(360deg);
  }
}
</style>
