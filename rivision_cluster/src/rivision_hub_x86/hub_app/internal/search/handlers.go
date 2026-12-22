/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    handlers.go
 * @Brief     :    Provides Gin HTTP handlers for the federated search endpoints.
 * @History   :
 *    2026-08-10 注释补全
 *------------------------------------------------------------------------------
 */

package search

import (
	"github.com/gin-gonic/gin"
)

// SearchSmart runs a smart (NLP-parsed + federated) search.
func (e *Engine) SearchSmart(c *gin.Context) {
	var req FederatedSearchRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(400, gin.H{"success": false, "error": err.Error()})
		return
	}
	if req.Type == "" {
		req.Type = "hybrid"
	}
	resp, err := e.Search(c.Request.Context(), &req)
	if err != nil {
		c.JSON(500, gin.H{"success": false, "error": err.Error()})
		return
	}
	c.JSON(200, gin.H{"success": true, "data": resp})
}

// SearchText runs a text-only search.
func (e *Engine) SearchText(c *gin.Context) {
	var req FederatedSearchRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(400, gin.H{"success": false, "error": err.Error()})
		return
	}
	req.Type = "text"
	resp, err := e.Search(c.Request.Context(), &req)
	if err != nil {
		c.JSON(500, gin.H{"success": false, "error": err.Error()})
		return
	}
	c.JSON(200, gin.H{"success": true, "data": resp})
}

// SearchImage runs a vector-only image search using a base64-encoded image.
func (e *Engine) SearchImage(c *gin.Context) {
	var req struct {
		Query     string   `json:"query"`
		CameraIDs []string `json:"camera_ids"`
		TimeStart int64    `json:"time_start"`
		TimeEnd   int64    `json:"time_end"`
		Limit     int      `json:"limit"`
		Image     string   `json:"image"` // base64
		// ★ P1 FIX (2026-10-10, multi-industry-intent):
		//   SearchImage 也会走 Engine.Search(), 内部会调 IntentParser.Parse,
		//   即使纯图片搜索也会让 Intent 解析 req.Query (用于业务语义路由).
		//   为空时用默认 DefaultIndustry ("security").
		Industry string `json:"industry,omitempty"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(400, gin.H{"success": false, "error": err.Error()})
		return
	}

	fedReq := &FederatedSearchRequest{
		Query:     req.Query,
		Type:      "vector",
		QueryImage: req.Image, // 修复: Image → QueryImage
		CameraIDs: req.CameraIDs,
		TimeStart: req.TimeStart,
		TimeEnd:   req.TimeEnd,
		Limit:     req.Limit,
		// ★ P1 FIX (2026-10-10, multi-industry-intent):
		//   把客户端的 industry 传给 Engine, 让 IntentParser 加载对应行业的 intent_prompt.
		//   与 /search/parse /search/rag /search/smart 行为一致.
		Industry: req.Industry,
		Options:   Options{EnableClip: true},
	}
	resp, err := e.Search(c.Request.Context(), fedReq)
	if err != nil {
		c.JSON(500, gin.H{"success": false, "error": err.Error()})
		return
	}
	c.JSON(200, gin.H{"success": true, "data": resp})
}

// SearchHybrid runs a hybrid search combining text and vector queries.
func (e *Engine) SearchHybrid(c *gin.Context) {
	var req FederatedSearchRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(400, gin.H{"success": false, "error": err.Error()})
		return
	}
	req.Type = "hybrid"
	resp, err := e.Search(c.Request.Context(), &req)
	if err != nil {
		c.JSON(500, gin.H{"success": false, "error": err.Error()})
		return
	}
	c.JSON(200, gin.H{"success": true, "data": resp})
}
