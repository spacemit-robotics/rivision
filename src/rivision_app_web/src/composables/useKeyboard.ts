/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    composables/useKeyboard.ts
 * @Brief     :    Keyboard shortcut manager — register combos, listen
 *                 for global key events, auto-clean on unmount.
 *------------------------------------------------------------------------------
 */
import { ref, onMounted, onUnmounted } from 'vue'

/**
 * 键盘快捷键钩子
 */
export function useKeyboard() {
  const pressedKeys = ref<Set<string>>(new Set())

  const handlers: Array<{
    key: string
    ctrl?: boolean
    shift?: boolean
    alt?: boolean
    handler: () => void
  }> = []

  const onKeyDown = (e: KeyboardEvent) => {
    pressedKeys.value.add(e.key)

    // 检查注册的快捷键
    for (const item of handlers) {
      const ctrlMatch = item.ctrl ? e.ctrlKey || e.metaKey : !e.ctrlKey && !e.metaKey
      const shiftMatch = item.shift ? e.shiftKey : !e.shiftKey
      const altMatch = item.alt ? e.altKey : !e.altKey
      const keyMatch = e.key.toLowerCase() === item.key.toLowerCase()

      if (keyMatch && ctrlMatch && shiftMatch && altMatch) {
        e.preventDefault()
        item.handler()
      }
    }
  }

  const onKeyUp = (e: KeyboardEvent) => {
    pressedKeys.value.delete(e.key)
  }

  const register = (
    key: string,
    handler: () => void,
    options: { ctrl?: boolean; shift?: boolean; alt?: boolean } = {}
  ) => {
    handlers.push({ key, handler, ...options })
  }

  const unregister = (key: string) => {
    const index = handlers.findIndex((h) => h.key === key)
    if (index !== -1) {
      handlers.splice(index, 1)
    }
  }

  onMounted(() => {
    window.addEventListener('keydown', onKeyDown)
    window.addEventListener('keyup', onKeyUp)
  })

  onUnmounted(() => {
    window.removeEventListener('keydown', onKeyDown)
    window.removeEventListener('keyup', onKeyUp)
  })

  return {
    pressedKeys,
    register,
    unregister,
  }
}
