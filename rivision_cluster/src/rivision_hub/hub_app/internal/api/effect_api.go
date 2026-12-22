/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    effect_api.go
 * @Brief     :    Effect Ledger 查询接口 (让不可逆副作用台账可审计).
 *
 * @为什么需要 (2026-10-30 复核确认) ★
 *
 *	★ 缺陷:
 *	  Effect Ledger 的**写入侧**完整 (Claim / MarkDone / MarkFailed / ReclaimStale),
 *	  但**读取侧**只有内部幂等判定用的 GetByHash.
 *	  storage/effect.go:427 ListByStatus 的注释明写 "for ops dashboards",
 *	  却**零生产调用者** —— 没有任何 API 路由暴露它.
 *	  ⇒ 台账写了但没人读 ⇒ 运维侧无法回答:
 *	    "过去 24 小时到底执行了哪些不可逆动作? 哪些失败了? 谁执行的?"
 *	  ⇒ 这让"高危操作必须人工确认 + 全程留痕"的叙事在**审计侧**落空.
 *
 *	★ 修复:
 *	  增加 GET /api/v1/effects 路由, 复用现成的 storage.EffectDAO.
 *	  admin-only (不可逆动作的台账属于敏感信息).
 *
 *	★ 为什么复用现成 DAO 而不是新写查询:
 *	  ListByStatus 已经存在且正确 (含 ORDER BY updated_at DESC),
 *	  零生产调用者说明缺的是**出口**, 不是实现 ⇒ 加路由即可.
 */

package api

import (
	"net/http"
	"strconv"

	"github.com/gin-gonic/gin"
	"github.com/rivision/rivision_hub/hub_app/internal/storage"
)

// EffectHandlers 提供 Effect Ledger 的只读查询接口.
//
// ★ 为什么用 db 而非注入 EffectDAO:
//
//	避免给 api.NewServer 增加第 N 个参数 (参数爆炸), 且 EffectDAO 本身很薄
//	(只是 db 的包装). Server 已持有 db ⇒ 直接构造即可.
type EffectHandlers struct {
	db *storage.DB
}

// NewEffectHandlers 构造 EffectHandlers.
//
// ★ db 为 nil 时 List 返回 503 而不是 panic.
func NewEffectHandlers(db *storage.DB) *EffectHandlers {
	return &EffectHandlers{db: db}
}

// List 处理 GET /api/v1/effects
//
// 查询参数:
//
//	status  按状态过滤 (可选): pending / done / failed / not_delivered
//	limit   返回条数上限 (默认 50, 最大 200)
//	offset  偏移 (默认 0, 仅在不带 status 时生效)
func (h *EffectHandlers) List(c *gin.Context) {
	if h.db == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{
			"success": false,
			"error":   "effect ledger not available",
		})
		return
	}

	status := c.Query("status")
	limit, _ := strconv.Atoi(c.DefaultQuery("limit", "50"))
	if limit <= 0 {
		limit = 50
	}
	if limit > 200 {
		limit = 200
	}
	offset, _ := strconv.Atoi(c.DefaultQuery("offset", "0"))
	if offset < 0 {
		offset = 0
	}

	dao := storage.NewEffectDAO(h.db, nil)

	// ★ status 为空时列出全部 (运维看板需要总览),
	//   有 status 时走 ListByStatus (已有的正确实现).
	var effects []*storage.Effect
	var err error
	if status == "" {
		effects, err = dao.ListAll(c.Request.Context(), limit, offset)
	} else {
		effects, err = dao.ListByStatus(c.Request.Context(), status, limit)
	}
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{
			"success": false,
			"error":   err.Error(),
		})
		return
	}

	items := make([]gin.H, 0, len(effects))
	for _, e := range effects {
		items = append(items, gin.H{
			"id":            e.ID,
			"capability":    e.Capability,
			"args_hash":     e.ArgsHash,
			"args_snapshot": e.ArgsSnapshot,
			"status":        e.Status,
			"receiver_ack":  e.ReceiverAck,
			"error":         e.Error,
			"attempts":      e.Attempts,
			"claimed_by":    e.ClaimedBy,
			"fence":         e.Fence,
			"created_at":    e.CreatedAt,
			"updated_at":    e.UpdatedAt,
		})
	}

	c.JSON(http.StatusOK, gin.H{
		"success": true,
		"data": gin.H{
			"effects": items,
			"total":   len(items),
			"status":  status,
		},
	})
}
