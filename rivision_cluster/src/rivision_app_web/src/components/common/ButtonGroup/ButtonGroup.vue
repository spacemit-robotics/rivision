/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    components/common/ButtonGroup/ButtonGroup.vue
 * @Brief     :    Joined button cluster - horizontally glued buttons
 *                 share borders and sizes.
 *------------------------------------------------------------------------------
 */
<script setup lang="ts">
import { computed } from 'vue'

interface Props {
  type?: 'default' | 'primary' | 'secondary'
  size?: 'small' | 'medium' | 'large'
}

const props = withDefaults(defineProps<Props>(), {
  type: 'default',
  size: 'medium',
})
</script>

<template>
  <div class="btn-group" :class="[`btn-group--${type}`, `btn-group--${size}`]">
    <slot />
  </div>
</template>

<style scoped lang="scss">
.btn-group {
  display: inline-flex;

  &--default {
    :deep(.rv-button) {
      &:not(:first-child):not(:last-child) {
        border-radius: 0;
      }

      &:first-child {
        border-top-right-radius: 0;
        border-bottom-right-radius: 0;
      }

      &:last-child {
        border-top-left-radius: 0;
        border-bottom-left-radius: 0;
      }

      &:not(:last-child) {
        border-right: none;
      }
    }
  }

  &--primary {
    :deep(.rv-button--primary) {
      &:not(:first-child):not(:last-child) {
        border-radius: 0;
      }

      &:first-child {
        border-top-right-radius: 0;
        border-bottom-right-radius: 0;
      }

      &:last-child {
        border-top-left-radius: 0;
        border-bottom-left-radius: 0;
      }

      &:not(:last-child) {
        border-right-color: rgba(255, 255, 255, 0.3);
      }
    }
  }

  &--secondary {
    :deep(.rv-button--secondary) {
      &:not(:first-child):not(:last-child) {
        border-radius: 0;
      }

      &:first-child {
        border-top-right-radius: 0;
        border-bottom-right-radius: 0;
      }

      &:last-child {
        border-top-left-radius: 0;
        border-bottom-left-radius: 0;
      }
    }
  }

  &--small {
    :deep(.rv-button--small) {
      padding: 6px 12px;
    }
  }

  &--medium {
    :deep(.rv-button--medium) {
      padding: 10px 16px;
    }
  }

  &--large {
    :deep(.rv-button--large) {
      padding: 12px 20px;
    }
  }
}
</style>
