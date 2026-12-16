/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    components/common/Empty/Empty.vue
 * @Brief     :    Empty-state placeholder - icon, description, optional
 *                 action slot.
 *------------------------------------------------------------------------------
 */
<script setup lang="ts">
interface Props {
  height?: string
  description?: string
  image?: string
}

withDefaults(defineProps<Props>(), {
  height: '200px',
  description: '暂无数据',
  image: '',
})
</script>

<template>
  <div class="rv-empty" :style="{ height }">
    <div v-if="image" class="rv-empty__image">
      <img :src="image" :alt="description" />
    </div>
    <div v-else class="rv-empty__icon">📭</div>
    <div class="rv-empty__description">{{ description }}</div>
    <div v-if="$slots.default" class="rv-empty__action">
      <slot />
    </div>
  </div>
</template>

<style scoped lang="scss">
.rv-empty {
  display: flex;
  flex-direction: column;
  align-items: center;
  justify-content: center;
  padding: 40px 20px;
  text-align: center;

  &__image {
    margin-bottom: 16px;

    img {
      max-width: 120px;
      max-height: 120px;
      opacity: 0.5;
    }
  }

  &__icon {
    font-size: 3rem;
    margin-bottom: 16px;
    opacity: 0.5;
  }

  &__description {
    font-size: 0.9rem;
    color: var(--text-muted);
    margin-bottom: 16px;
  }

  &__action {
    display: flex;
    gap: 12px;
  }
}
</style>
