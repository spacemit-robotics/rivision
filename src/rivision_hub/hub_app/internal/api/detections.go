/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    detections.go
 * @Brief     :    检测数据聚合 HTTP 端点 (Hub 侧)
 *
 *                  POST /api/v1/detections/aggregate
 *                    Body: { time_start, time_end, camera_ids?, ... }
 *                    Resp: { total, avg_confidence, by_hour[], by_camera[], by_class[], anomaly_events[] ... }
 *
 *                  内部: 复用 search.Engine.Aggregate (串行打所有 worker 的
 *                        /api/v1/detections/aggregate 端点, 合并 by_* 维度)
 *
 * @History   :
 *    2026-10-16 P0 FIX bug #report-empty: 旧 report.go 用 SearchByTime 拉 1000
 *                  条明细再客户端聚合, 24h 400 万被截断. 改用 1 条 SQL 聚合.
 *------------------------------------------------------------------------------
 */

package api

import (
	"context"
	"net/http"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/rivision/rivision_hub/hub_app/internal/search"
)

// DetectionsHandler 检测数据 HTTP 处理器
type DetectionsHandler struct {
	engine *search.Engine
}

// NewDetectionsHandler 构造 DetectionsHandler
func NewDetectionsHandler(engine *search.Engine) *DetectionsHandler {
	return &DetectionsHandler{engine: engine}
}

// Aggregate 处理 POST /api/v1/detections/aggregate.
//
// 请求体: AggregateRequest (与 worker 端字段对齐, 见 search.AggregateRequest).
// 响应体: { success: true, data: AggregateResponse }.
//
// 超时: 90s (24h 400 万行扫描约 80-150s, 给 90s 兜底).
//
// 失败处理: 返回 500 + { success: false, error: "..." }.
//
//	不做 fallback 降级 (聚合是数据统计, 失败就明确报错, 不应伪装成功).
func (h *DetectionsHandler) Aggregate(c *gin.Context) {
	var req search.AggregateRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{
			"success": false,
			"error":   "invalid request: " + err.Error(),
		})
		return
	}

	// 兜底: time_end<=time_start 时默认查最近 24h
	if req.TimeEnd <= req.TimeStart {
		now := time.Now().Unix()
		req.TimeEnd = now
		req.TimeStart = now - 86400
	}

	// 兜底: top_n 限位
	if req.TopNClass <= 0 {
		req.TopNClass = 50
	}
	if req.TopNClass > 200 {
		req.TopNClass = 200
	}
	if req.TopNCamera <= 0 {
		req.TopNCamera = 20
	}
	if req.TopNCamera > 100 {
		req.TopNCamera = 100
	}

	// 240s 超时 (24h 400 万行 ~80-180s, 给 240s 兜底, 防止 ctx 提前命中)
	ctx, cancel := context.WithTimeout(c.Request.Context(), 240*time.Second)
	defer cancel()

	resp, err := h.engine.Aggregate(ctx, &req)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{
			"success": false,
			"error":   "aggregate failed: " + err.Error(),
		})
		return
	}

	c.JSON(http.StatusOK, gin.H{
		"success": true,
		"data":    resp,
	})
}
