/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    api/index.ts
 * @Brief     :    Public API barrel — re-exports `apiClient`, `request`,
 *                 `wsClient`, `WsClient`, every path constant and every
 *                 domain API module. Consumers should `import { ... } from
 *                 '@/api'` rather than reaching into sub-paths.
 *------------------------------------------------------------------------------
 */
// API 模块统一导出

export { default as apiClient, request } from './client'
export { wsClient, WsClient } from './ws'

// 路径常量（单一事实源，请使用而非硬编码 URL）
export * from './paths'

// API 模块（命名导出 searchApi 与模块 default 互为别名）
export * from './modules/auth'
export * from './modules/system'
export * from './modules/search'
export * from './modules/cameras'
export * from './modules/nodes'
export * from './modules/models'
export * from './modules/rules'
export * from './modules/alerts'
export * from './modules/analytics'
export * from './modules/inference'
export * from './modules/owl'
export * from './modules/nodeGroups'
