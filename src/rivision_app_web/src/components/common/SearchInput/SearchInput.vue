/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    components/common/SearchInput/SearchInput.vue
 * @Brief     :    Search-specific input - debounced v-model, clear
 *                 button, loading spinner. Wraps Input.vue with
 *                 search-friendly defaults.
 *------------------------------------------------------------------------------
 */
<script setup lang="ts">
import { ref, computed, watch } from 'vue'
import { useDebounceFn } from '@/composables/useDebounce'

interface Props {
  modelValue?: string
  placeholder?: string
  disabled?: boolean
  loading?: boolean
  debounce?: number
  clearable?: boolean
  autofocus?: boolean
}

const props = withDefaults(defineProps<Props>(), {
  modelValue: '',
  placeholder: '搜索...',
  disabled: false,
  loading: false,
  debounce: 300,
  clearable: false,
  autofocus: false,
})

const emit = defineEmits<{
  (e: 'update:modelValue', value: string): void
  (e: 'search', value: string): void
  (e: 'focus'): void
  (e: 'blur'): void
  (e: 'clear'): void
}>()

const inputRef = ref<HTMLInputElement | null>(null)
const isFocused = ref(false)

const localValue = ref(props.modelValue)

watch(
  () => props.modelValue,
  (val) => {
    localValue.value = val
  }
)

const debouncedSearch = useDebounceFn((value: string) => {
  emit('search', value)
}, props.debounce)

const handleInput = (e: Event) => {
  const value = (e.target as HTMLInputElement).value
  localValue.value = value
  emit('update:modelValue', value)
  debouncedSearch(value)
}

const handleClear = () => {
  localValue.value = ''
  emit('update:modelValue', '')
  emit('clear')
  inputRef.value?.focus()
}

const handleFocus = () => {
  isFocused.value = true
  emit('focus')
}

const handleBlur = () => {
  isFocused.value = false
  emit('blur')
}

const focus = () => {
  inputRef.value?.focus()
}

defineExpose({ focus })
</script>

<template>
  <div
    class="search-input"
    :class="{ 'search-input--focused': isFocused, 'search-input--disabled': disabled }"
  >
    <span class="search-input__icon">
      <svg width="16" height="16" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2">
        <circle cx="11" cy="11" r="8" />
        <path d="m21 21-4.35-4.35" />
      </svg>
    </span>

    <input
      ref="inputRef"
      :value="localValue"
      :placeholder="placeholder"
      :disabled="disabled"
      :autofocus="autofocus"
      class="search-input__field"
      @input="handleInput"
      @focus="handleFocus"
      @blur="handleBlur"
      @keydown.enter="emit('search', localValue)"
    />

    <span v-if="loading" class="search-input__loading">
      <div class="loading-spinner" />
    </span>

    <button
      v-else-if="clearable && localValue"
      class="search-input__clear"
      @click="handleClear"
    >
      ✕
    </button>
  </div>
</template>

<style scoped lang="scss">
.search-input {
  display: flex;
  align-items: center;
  background: var(--bg-secondary);
  border: 1px solid var(--border-default);
  border-radius: var(--radius-lg);
  padding: 0 12px;
  transition: all var(--transition-fast);

  &:hover:not(.search-input--disabled) {
    border-color: var(--border-hover);
  }

  &--focused {
    border-color: var(--primary-500);
    box-shadow: 0 0 0 3px rgba(99, 102, 241, 0.1);
  }

  &--disabled {
    opacity: 0.5;
    cursor: not-allowed;
  }

  &__icon {
    color: var(--text-muted);
    display: flex;
    align-items: center;
    margin-right: 8px;
  }

  &__field {
    flex: 1;
    padding: 10px 0;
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

  &__loading {
    display: flex;
    align-items: center;
    margin-left: 8px;
  }

  &__clear {
    width: 24px;
    height: 24px;
    margin-left: 8px;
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
}

.loading-spinner {
  width: 16px;
  height: 16px;
  border: 2px solid rgba(99, 102, 241, 0.2);
  border-top-color: var(--primary-500);
  border-radius: 50%;
  animation: spin 0.8s linear infinite;
}

@keyframes spin {
  to {
    transform: rotate(360deg);
  }
}
</style>
