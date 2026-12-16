/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    composables/useStorage.ts
 * @Brief     :    Reactive localStorage wrapper — auto-prefixes keys
 *                 with `rv2_` so the SPA owns its namespace and won't
 *                 collide with future bundles.
 *------------------------------------------------------------------------------
 */
import { ref, watch, type Ref } from 'vue'

const STORAGE_PREFIX = 'rv2_'

/**
 * 本地存储 Hook
 */
export function useStorage<T>(key: string, defaultValue: T) {
  const storageKey = STORAGE_PREFIX + key

  const getValue = (): T => {
    const stored = localStorage.getItem(storageKey)
    if (stored === null) {
      return defaultValue
    }
    try {
      return JSON.parse(stored) as T
    } catch {
      return stored as any
    }
  }

  const data = ref(getValue()) as Ref<T>

  const setValue = (value: T) => {
    data.value = value
    if (value === null || value === undefined) {
      localStorage.removeItem(storageKey)
    } else {
      localStorage.setItem(storageKey, JSON.stringify(value))
    }
  }

  watch(data, (newValue) => {
    setValue(newValue)
  }, { deep: true })

  const remove = () => {
    localStorage.removeItem(storageKey)
    data.value = defaultValue
  }

  return {
    data,
    setValue,
    remove,
  }
}
