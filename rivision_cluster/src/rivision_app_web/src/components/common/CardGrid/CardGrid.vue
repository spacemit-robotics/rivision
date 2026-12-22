/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    components/common/CardGrid/CardGrid.vue
 * @Brief     :    Responsive auto-fit grid for cards - configurable
 *                 column count, min/max card width, gap.
 *------------------------------------------------------------------------------
 */
<script setup lang="ts">
import { computed } from 'vue'

interface Props {
  column: number
  gap?: number
  minColumnWidth?: number
  maxColumnWidth?: number
}

const props = withDefaults(defineProps<Props>(), {
  gap: 16,
  minColumnWidth: 200,
  maxColumnWidth: 400,
})

const gridStyle = computed(() => ({
  gridTemplateColumns: `repeat(${props.column}, minmax(${props.minColumnWidth}px, ${props.maxColumnWidth}px))`,
  gap: `${props.gap}px`,
}))
</script>

<template>
  <div class="card-grid" :style="gridStyle">
    <slot />
  </div>
</template>

<style scoped lang="scss">
.card-grid {
  display: grid;
  width: 100%;
}
</style>
