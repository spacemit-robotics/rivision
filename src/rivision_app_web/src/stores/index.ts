/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    stores/index.ts
 * @Brief     :    Pinia barrel — single import point for every domain
 *                 store. Use `import { useXxxStore } from '@/stores'`.
 *------------------------------------------------------------------------------
 */
// Pinia Store 统一导出（注意：useAuthStore 不从此 barrel 导出，避免循环依赖）
// 组件导入 useAuthStore 请直接用：import { useAuthStore } from '@/stores/auth'
// 其他 store 可继续从此 barrel 导入：import { useAppStore } from '@/stores'

export { useAppStore } from './app'
export { useSearchStore } from './search'
export { useCameraStore } from './camera'
export { useNodeStore } from './node'
export { useNodeGroupStore } from './nodeGroup'
export { useModelStore } from './model'
export { useRuleStore } from './rule'
export { useAlertStore } from './alert'
export { useSystemStore } from './system'
export { useWsStore } from './ws'
// useAuthStore 单独导出，避免与 ws.ts 产生循环依赖
export { useAuthStore } from './auth'
