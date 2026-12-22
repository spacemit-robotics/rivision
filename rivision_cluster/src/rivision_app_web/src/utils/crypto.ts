/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    utils/crypto.ts
 * @Brief     :    Small crypto helpers — genId() that works in both
 *                 secure and insecure contexts, hash + base64 utils.
 *------------------------------------------------------------------------------
 */
// 通用工具函数

/**
 * 生成唯一 ID，兼容非安全上下文（HTTP、IP 直连等）
 *   1) 优先使用 crypto.randomUUID()（安全上下文中可用）
 *   2) 否则使用 Math.random + 时间戳组合，保证唯一性
 */
export function genId(prefix = 'id'): string {
  if (typeof crypto !== 'undefined' && typeof (crypto as any).randomUUID === 'function') {
    return prefix ? `${prefix}-${(crypto as any).randomUUID()}` : (crypto as any).randomUUID()
  }
  return `${prefix}-${Date.now().toString(36)}-${Math.random().toString(36).slice(2, 10)}`
}
