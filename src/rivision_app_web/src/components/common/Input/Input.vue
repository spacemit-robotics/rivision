/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    components/common/Input/Input.vue
 * @Brief     :    Design-system input - v-model driven, error message,
 *                 clearable, prefix/suffix slots.
 *------------------------------------------------------------------------------
 */
<script setup lang="ts">
import { computed } from 'vue'

interface Props {
  modelValue?: string | number
  type?: 'text' | 'password' | 'email' | 'number' | 'search'
  placeholder?: string
  disabled?: boolean
  readonly?: boolean
  error?: string
  prefix?: string
  suffix?: string
  clearable?: boolean
}

const props = withDefaults(defineProps<Props>(), {
  modelValue: '',
  type: 'text',
  placeholder: '',
  disabled: false,
  readonly: false,
  clearable: false,
})

const emit = defineEmits<{
  (e: 'update:modelValue', value: string | number): void
  (e: 'focus'): void
  (e: 'blur'): void
  (e: 'clear'): void
}>()

const inputValue = computed({
  get: () => props.modelValue,
  set: (val) => emit('update:modelValue', val as string | number),
})

const hasValue = computed(() => !!props.modelValue)

const handleClear = () => {
  emit('update:modelValue', '')
  emit('clear')
}
</script>

<template>
  <div class="rv-input" :class="{ 'rv-input--error': error, 'rv-input--disabled': disabled }">
    <span v-if="prefix" class="rv-input__prefix">{{ prefix }}</span>

    <input
      v-model="inputValue"
      :type="type"
      :placeholder="placeholder"
      :disabled="disabled"
      :readonly="readonly"
      class="rv-input__field"
      @focus="emit('focus')"
      @blur="emit('blur')"
    />

    <button v-if="clearable && hasValue" class="rv-input__clear" @click="handleClear">
      ✕
    </button>

    <span v-if="suffix" class="rv-input__suffix">{{ suffix }}</span>

    <div v-if="error" class="rv-input__error">{{ error }}</div>
  </div>
</template>

<style scoped lang="scss">
.rv-input {
  position: relative;
  display: flex;
  align-items: center;
  background: var(--bg-secondary);
  border: 1px solid var(--border-default);
  border-radius: var(--radius-md);
  transition: all var(--transition-fast);

  &:hover:not(.rv-input--disabled) {
    border-color: var(--border-hover);
  }

  &:focus-within {
    border-color: var(--primary-500);
    box-shadow: 0 0 0 3px rgba(99, 102, 241, 0.1);
  }

  &--error {
    border-color: var(--error);

    &:focus-within {
      box-shadow: 0 0 0 3px rgba(239, 68, 68, 0.1);
    }
  }

  &--disabled {
    opacity: 0.5;
    cursor: not-allowed;
  }

  &__prefix,
  &__suffix {
    padding: 0 12px;
    color: var(--text-muted);
    font-size: 0.9rem;
    user-select: none;
  }

  &__field {
    flex: 1;
    padding: 12px;
    background: transparent;
    border: none;
    color: var(--text-primary);
    font-size: 0.9rem;
    outline: none;

    &::placeholder {
      color: var(--text-muted);
    }

    &:disabled {
      cursor: not-allowed;
    }
  }

  &__clear {
    width: 28px;
    height: 28px;
    margin-right: 8px;
    background: rgba(100, 116, 139, 0.2);
    border: none;
    border-radius: 50%;
    color: var(--text-muted);
    font-size: 0.7rem;
    cursor: pointer;
    display: flex;
    align-items: center;
    justify-content: center;
    transition: all var(--transition-fast);

    &:hover {
      background: rgba(239, 68, 68, 0.2);
      color: var(--error);
    }
  }

  &__error {
    position: absolute;
    bottom: -20px;
    left: 0;
    font-size: 0.75rem;
    color: var(--error);
  }
}
</style>
