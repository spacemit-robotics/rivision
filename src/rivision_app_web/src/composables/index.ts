/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    composables/index.ts
 * @Brief     :    Barrel for Vue 3 composables (hooks). Each composable
 *                 is a thin, testable wrapper that components can opt-in
 *                 to via `import { useXxx } from '@/composables'`.
 *------------------------------------------------------------------------------
 */
// Composables 统一导出

export { useDebounce, useDebounceFn, useThrottle } from './useDebounce'
export { usePagination } from './usePagination'
export { useIntersection } from './useIntersection'
export { useKeyboard } from './useKeyboard'
export { useStorage } from './useStorage'
export { useVideoStream } from './useVideoStream'
export { useVideoPlayer } from './useVideoPlayer'
