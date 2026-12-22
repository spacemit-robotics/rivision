/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    composables/useDebounce.ts
 * @Brief     :    Debounce / throttle hooks wrapping lodash-es. Three
 *                 exports: `useDebounce` (ref-based), `useDebounceFn`
 *                 (function-based) and `useThrottle`.
 *------------------------------------------------------------------------------
 */
import { ref, watch, type Ref } from 'vue'
import { debounce as lodashDebounce, type DebounceSettings } from 'lodash-es'

/**
 * 防抖 Hook - 返回一个 ref
 */
export function useDebounce<T>(value: Ref<T>, delay: number = 300, options?: DebounceSettings) {
  const debouncedValue = ref(value.value) as Ref<T>
  const debouncedFn = lodashDebounce((val: T) => {
    debouncedValue.value = val
  }, delay, options)

  watch(value, (newVal) => {
    debouncedFn(newVal)
  })

  return debouncedValue
}

/**
 * 防抖函数 Hook - 返回一个可调用的防抖函数
 */
export function useDebounceFn<T extends (...args: any[]) => any>(fn: T, delay: number = 300) {
  return lodashDebounce(fn, delay)
}

/**
 * 节流 Hook
 */
export function useThrottle<T>(value: Ref<T>, delay: number = 300) {
  const throttledValue = ref(value.value) as Ref<T>
  let lastUpdate = 0

  watch(value, (newVal) => {
    const now = Date.now()
    if (now - lastUpdate >= delay) {
      throttledValue.value = newVal
      lastUpdate = now
    }
  })

  return throttledValue
}
