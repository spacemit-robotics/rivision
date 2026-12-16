/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    components/common/Card/Card.vue
 * @Brief     :    Generic content card - header / body / footer slots,
 *                 hoverable & shadow modifiers.
 *------------------------------------------------------------------------------
 */
<script setup lang="ts">
interface Props {
  hoverable?: boolean
  shadow?: boolean
  border?: boolean
  padding?: 'none' | 'small' | 'medium' | 'large'
}

const props = withDefaults(defineProps<Props>(), {
  hoverable: false,
  shadow: false,
  border: true,
  padding: 'medium',
})

const classes = [
  'rv-card',
  `rv-card--padding-${props.padding}`,
  {
    'rv-card--hoverable': props.hoverable,
    'rv-card--shadow': props.shadow,
    'rv-card--border': props.border,
  },
]
</script>

<template>
  <div :class="classes">
    <div v-if="$slots.header" class="rv-card__header">
      <slot name="header" />
    </div>

    <div class="rv-card__body">
      <slot />
    </div>

    <div v-if="$slots.footer" class="rv-card__footer">
      <slot name="footer" />
    </div>
  </div>
</template>

<style scoped lang="scss">
.rv-card {
  background: var(--bg-card);
  border-radius: var(--radius-lg);
  overflow: hidden;
  transition: all var(--transition-normal);

  &--border {
    border: 1px solid var(--border-subtle);
  }

  &--shadow {
    box-shadow: 0 4px 16px rgba(0, 0, 0, 0.2);
  }

  &--hoverable {
    cursor: pointer;

    &:hover {
      border-color: var(--primary-500);
      transform: translateY(-4px);
      box-shadow: 0 12px 24px rgba(0, 0, 0, 0.3), var(--glow-primary);
    }
  }

  &--padding {
    &-none {
      .rv-card__body {
        padding: 0;
      }
    }

    &-small {
      .rv-card__body {
        padding: 12px;
      }
    }

    &-medium {
      .rv-card__body {
        padding: 20px;
      }
    }

    &-large {
      .rv-card__body {
        padding: 32px;
      }
    }
  }

  &__header {
    padding: 16px 20px;
    border-bottom: 1px solid var(--border-subtle);
    background: var(--bg-secondary);
  }

  &__body {
    // padding 由 --padding 变体控制
  }

  &__footer {
    padding: 16px 20px;
    border-top: 1px solid var(--border-subtle);
    background: var(--bg-secondary);
  }
}
</style>
