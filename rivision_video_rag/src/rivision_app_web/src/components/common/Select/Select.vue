/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    components/common/Select/Select.vue
 * @Brief     :    Design-system select - v-model driven, options array,
 *                 placeholder, disabled items.
 *------------------------------------------------------------------------------
 */
<script setup lang="ts">
import { computed } from 'vue'

interface Option {
  value: string | number
  label: string
  disabled?: boolean
}

interface Props {
  modelValue?: string | number
  options: Option[]
  placeholder?: string
  disabled?: boolean
  clearable?: boolean
}

const props = withDefaults(defineProps<Props>(), {
  modelValue: '',
  placeholder: '请选择',
  disabled: false,
  clearable: false,
})

const emit = defineEmits<{
  (e: 'update:modelValue', value: string | number): void
  (e: 'change', value: string | number): void
}>()

const selectedLabel = computed(() => {
  const option = props.options.find((o) => o.value === props.modelValue)
  return option?.label || ''
})

const handleChange = (e: Event) => {
  const value = (e.target as HTMLSelectElement).value
  emit('update:modelValue', value)
  emit('change', value)
}

const handleClear = () => {
  emit('update:modelValue', '')
  emit('change', '')
}
</script>

<template>
  <div class="rv-select" :class="{ 'rv-select--disabled': disabled }">
    <select
      :value="modelValue"
      :disabled="disabled"
      class="rv-select__field"
      @change="handleChange"
    >
      <option v-if="placeholder" value="" disabled>{{ placeholder }}</option>
      <option
        v-for="option in options"
        :key="option.value"
        :value="option.value"
        :disabled="option.disabled"
      >
        {{ option.label }}
      </option>
    </select>

    <div class="rv-select__controls">
      <button v-if="clearable && modelValue" class="rv-select__clear" @click="handleClear">
        ✕
      </button>
      <span class="rv-select__arrow">▼</span>
    </div>
  </div>
</template>

<style scoped lang="scss">
.rv-select {
  position: relative;
  display: flex;
  align-items: center;
  background: var(--bg-secondary);
  border: 1px solid var(--border-default);
  border-radius: var(--radius-md);
  transition: all var(--transition-fast);

  &:hover:not(.rv-select--disabled) {
    border-color: var(--border-hover);
  }

  &:focus-within {
    border-color: var(--primary-500);
    box-shadow: 0 0 0 3px rgba(99, 102, 241, 0.1);
  }

  &--disabled {
    opacity: 0.5;
    cursor: not-allowed;
  }

  &__field {
    flex: 1;
    padding: 12px 40px 12px 14px;
    background: transparent;
    border: none;
    color: var(--text-primary);
    font-size: 0.9rem;
    cursor: pointer;
    outline: none;
    appearance: none;

    &:disabled {
      cursor: not-allowed;
    }
  }

  &__controls {
    position: absolute;
    right: 12px;
    display: flex;
    align-items: center;
    gap: 8px;
    pointer-events: none;
  }

  &__clear {
    width: 18px;
    height: 18px;
    background: rgba(100, 116, 139, 0.2);
    border: none;
    border-radius: 50%;
    color: var(--text-muted);
    font-size: 0.6rem;
    cursor: pointer;
    pointer-events: auto;
    display: flex;
    align-items: center;
    justify-content: center;
    transition: all var(--transition-fast);

    &:hover {
      background: rgba(239, 68, 68, 0.2);
      color: var(--error);
    }
  }

  &__arrow {
    font-size: 0.6rem;
    color: var(--text-muted);
  }
}
</style>
