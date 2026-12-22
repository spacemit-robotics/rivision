/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    alert_resolver.go
 * @Brief     :    告警 ID 真实性校验器 (P2-2, 2026-10-26).
 *                  在 pre-execute waterfall 弹确认框**之前**确认告警真的存在.
    10| * @History   :
 *    2026-10-26 Initial: P2-2 — 确认框对不存在的告警 ID 无效
 *------------------------------------------------------------------------------
*/

package api

import (
	"github.com/rivision/rivision_hub/hub_app/internal/chat"
	"github.com/rivision/rivision_hub/hub_app/internal/storage"
)

// daoAlertResolver 基于 AlertDAO 的告警存在性校验器 (生产实现).
//
// ★ 为什么放在 api 层而不是 chat 层:
//
//	chat 包不应直接 import storage (分层 chat → agent → storage),
//	否则有包循环依赖风险. 用接口 (chat.AlertResolver) 反转依赖,
//	与既有的 daoLocationResolver 完全同构.
type daoAlertResolver struct {
	dao *storage.AlertDAO
}

// AlertExists 实现 chat.AlertResolver.
//
// 语义:
//   - 告警存在     → (true, nil)
//   - 告警不存在   → (false, nil)   ← "确实没有"不是错误
//   - 查询出错     → (false, err)   ← 调用方 fail-open 放行
//
// ⚠️ 为什么"不存在"返回 nil error 而不是 error:
//
//	调用方 (ValidateAlertIDRealness) 对 error 采取 fail-open (放行),
//	因为"查不到"不等于"不存在" (DB 抖动 / 超时). 只有**明确**确认
//	库里没有这条告警时, 才返回 (false, nil) 让调用方拦截.
func (r *daoAlertResolver) AlertExists(alertID string) (bool, error) {
	if r == nil || r.dao == nil {
		return false, nil
	}
	alert, err := r.dao.Get(alertID)
	if err != nil {
		return false, err
	}
	return alert != nil, nil
}

// NewAlertResolver 构造基于 AlertDAO 的告警存在性校验器.
//
// dao 为 nil 时返回 nil (调用方跳过注入 → 跳过校验, 行为与老版本一致).
func NewAlertResolver(dao *storage.AlertDAO) chat.AlertResolver {
	if dao == nil {
		return nil
	}
	return &daoAlertResolver{dao: dao}
}
