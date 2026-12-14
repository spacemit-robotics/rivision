/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    composables/useIntersection.ts
 * @Brief     :    IntersectionObserver helper — drive lazy-load,
 *                 infinite scroll, "scroll into view" animations.
 *------------------------------------------------------------------------------
 */
import { ref, onMounted, onUnmounted } from 'vue'

/**
 * 懒加载 Hook (Intersection Observer)
 */
export function useIntersection(
  callback: (entries: IntersectionObserverEntry[]) => void,
  options: IntersectionObserverInit = {}
) {
  const targetRef = ref<HTMLElement | null>(null)
  let observer: IntersectionObserver | null = null

  onMounted(() => {
    if (targetRef.value) {
      observer = new IntersectionObserver(callback, options)
      observer.observe(targetRef.value)
    }
  })

  onUnmounted(() => {
    observer?.disconnect()
  })

  return {
    targetRef,
    isSupported: typeof IntersectionObserver !== 'undefined',
  }
}
