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

<style scoped>
.rv-card {
  background: var(--bg-card);
  border-radius: var(--radius-lg);
  overflow: hidden;
  transition: all var(--transition-normal);
}

.rv-card--border {
  border: 1px solid var(--border-subtle);
}

.rv-card--shadow {
  box-shadow: 0 4px 16px rgba(0, 0, 0, 0.2);
}

.rv-card--hoverable {
  cursor: pointer;
}

.rv-card--hoverable:hover {
  border-color: var(--primary-500);
  transform: translateY(-4px);
  box-shadow: 0 12px 24px rgba(0, 0, 0, 0.3), 0 0 20px rgba(99, 102, 241, 0.3);
}

.rv-card--padding-none .rv-card__body {
  padding: 0;
}

.rv-card--padding-small .rv-card__body {
  padding: 12px;
}

.rv-card--padding-medium .rv-card__body {
  padding: 20px;
}

.rv-card--padding-large .rv-card__body {
  padding: 32px;
}

.rv-card__header {
  padding: 16px 20px;
  border-bottom: 1px solid var(--border-subtle);
  background: var(--bg-secondary);
}

.rv-card__footer {
  padding: 16px 20px;
  border-top: 1px solid var(--border-subtle);
  background: var(--bg-secondary);
}
</style>
