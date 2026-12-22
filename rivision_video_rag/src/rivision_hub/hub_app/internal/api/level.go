/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    level.go
 * @Brief     :    Alert level normalization utility.
 *                  spec.md §17.1 规定告警 level 必须是 low/medium/high/critical,
 *                  但 vision-taskd 通过 /api/v1/nodes/alerts 上报时可能发 "warning"
 *                  (searchproto.go:279 注释 "e.g. \"warning\"")。
 *                  如果不做归一化, Agent 的 levelCount[critical/high/medium/low/info]
 *                  永远累加不到 warning, 导致告警面板 "500 条告警, 4 个 level 都是 0"。
 *
 *                  本工具在 Hub 入口统一把任意 level 值归一化到 spec 规定的 4 档,
 *                  保证下游 Agent 统计逻辑与 spec 对齐.
 * @History   :
 *    2026-10-16 P0 FIX: alert level 全 0 归一化
 *------------------------------------------------------------------------------
 */

package api

import (
	"strings"
)

// CanonicalLevel spec.md §17.1 / §17.2 规定的合法告警 level.
const (
	LevelInfo     = "info"
	LevelLow      = "low"
	LevelMedium   = "medium"
	LevelHigh     = "high"
	LevelCritical = "critical"
)

// levelAlias 兼容 vision-taskd / 历史 worker 发的非标准 level 值.
// 依据:
//   - "warning" → high  (vision-taskd 默认值, 实际场景多为需要立即关注)
//   - "warn"    → medium
//   - "error"   → high
//   - "fatal"   → critical
//   - "emergency" → critical
//   - "notice"  → medium
//   - "minor"   → low
//   - "debug"   → info
//   - "trace"   → info
var levelAlias = map[string]string{
	"warning":   LevelHigh,
	"warn":      LevelMedium,
	"error":     LevelHigh,
	"fatal":     LevelCritical,
	"emergency": LevelCritical,
	"notice":    LevelMedium,
	"minor":     LevelLow,
	"debug":     LevelInfo,
	"trace":     LevelInfo,
}

// canonicalLevels spec 规定的 4 档.
var canonicalLevels = map[string]bool{
	LevelInfo:     true,
	LevelLow:      true,
	LevelMedium:   true,
	LevelHigh:     true,
	LevelCritical: true,
}

// NormalizeLevel 把任意来源的 level 字符串归一化到 spec 规定的 4 档.
//
// 行为:
//  1. 去掉首尾空格 + 转小写
//  2. 命中 levelAlias 别名 → 映射到标准值
//  3. 已是标准 4 档之一 → 原样返回
//  4. 空字符串 / 未知值 → 返回 LevelMedium (中优先级兜底, 避免被丢弃)
//
// 用法: 在 Hub 接收 worker 告警的入口 (NodeReportAlert) 处调用,
//
//	保证写入 DB 的 level 一定是 spec 规定的合法值.
func NormalizeLevel(raw string) string {
	s := strings.ToLower(strings.TrimSpace(raw))
	if s == "" {
		return LevelMedium
	}
	if canonicalLevels[s] {
		return s
	}
	if v, ok := levelAlias[s]; ok {
		return v
	}
	return LevelMedium
}

// IsCanonicalLevel 检查字符串是否是 spec 规定的 5 档 (含 info).
// 用于 JSON Schema enum 校验 / 前端 enum 同步.
//
// 注意: 本函数不做归一化, 调用方应先调用 NormalizeLevel.
func IsCanonicalLevel(s string) bool {
	return canonicalLevels[s]
}
