/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    user_preference_handler.go
 * @Brief     :    User Preference API - per-user key-value preferences
 *                  GET    /api/v1/preferences            → 列出当前用户所有偏好
 *                  GET    /api/v1/preferences/:key       → 取单个
 *                  PUT    /api/v1/preferences/:key       → 写单个
 *                  DELETE /api/v1/preferences/:key       → 删单个
 *
 *                  摄像头范围用法:
 *                    GET    /api/v1/preferences/chat.camera_ids
 *                    PUT    /api/v1/preferences/chat.camera_ids  body={"value":"[\"cam-1\",\"cam-2\"]"}
 *                            或 PUT  /api/v1/preferences/chat.camera_ids  body={"json":["cam-1","cam-2"]}
 * @History   :
 *    2026-10-14 Initial: 替代前端 localStorage 持久化
 *------------------------------------------------------------------------------
 */

package api

import (
	"encoding/json"
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/rivision/rivision_hub/hub_app/internal/storage"
)

// PreferenceHandler exposes user_preferences table via REST.
type PreferenceHandler struct {
	prefDAO *storage.UserPreferenceDAO
}

// NewPreferenceHandler constructs a PreferenceHandler.
func NewPreferenceHandler(prefDAO *storage.UserPreferenceDAO) *PreferenceHandler {
	return &PreferenceHandler{prefDAO: prefDAO}
}

// getUserID extracts user_id from gin context (set by auth middleware).
func (h *PreferenceHandler) getUserID(c *gin.Context) (string, bool) {
	uid, ok := c.Get("user_id")
	if !ok {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "unauthorized"})
		return "", false
	}
	s, ok := uid.(string)
	if !ok || s == "" {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "unauthorized"})
		return "", false
	}
	return s, true
}

// List returns all preferences for the current user.
func (h *PreferenceHandler) List(c *gin.Context) {
	userID, ok := h.getUserID(c)
	if !ok {
		return
	}
	all, err := h.prefDAO.GetAllByUser(userID)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	// 返回 map 而非 array, 前端直接 Object.assign 到本地 cache
	c.JSON(http.StatusOK, gin.H{"preferences": all})
}

// Get returns a single preference by key.
func (h *PreferenceHandler) Get(c *gin.Context) {
	userID, ok := h.getUserID(c)
	if !ok {
		return
	}
	key := strings.TrimSpace(c.Param("key"))
	if key == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "key required"})
		return
	}
	value, err := h.prefDAO.Get(userID, key)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	if value == "" {
		// 用 404 表示未设置, 前端可走默认值
		c.JSON(http.StatusNotFound, gin.H{"error": "preference not set", "key": key})
		return
	}
	c.JSON(http.StatusOK, gin.H{"key": key, "value": value})
}

// SetRequest is the body for PUT /preferences/:key.
// Supports two formats:
//  1. {"value": "<raw string>"} - 直接存字符串
//  2. {"json": <any JSON>}     - 自动 JSON-encode 后存
type SetRequest struct {
	Value *string `json:"value"`
	JSON  any     `json:"json"`
}

// Set writes a single preference.
func (h *PreferenceHandler) Set(c *gin.Context) {
	userID, ok := h.getUserID(c)
	if !ok {
		return
	}
	key := strings.TrimSpace(c.Param("key"))
	if key == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "key required"})
		return
	}
	// 简单 key 校验: 避免注入超长 key
	if len(key) > 64 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "key too long (max 64 chars)"})
		return
	}

	var req SetRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid body: " + err.Error()})
		return
	}

	// 优先 json 字段, 其次 value 字段
	var valueToStore string
	if req.JSON != nil {
		// 重新 marshal (因为 gin 解码后的 interface{} 可能不是规范格式)
		bytes, err := json.Marshal(req.JSON)
		if err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "marshal json field: " + err.Error()})
			return
		}
		valueToStore = string(bytes)
	} else if req.Value != nil {
		valueToStore = *req.Value
	} else {
		c.JSON(http.StatusBadRequest, gin.H{"error": "body must include 'value' (string) or 'json' (any)"})
		return
	}

	if err := h.prefDAO.Set(userID, key, valueToStore); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{"key": key, "value": valueToStore, "ok": true})
}

// Delete removes a single preference.
func (h *PreferenceHandler) Delete(c *gin.Context) {
	userID, ok := h.getUserID(c)
	if !ok {
		return
	}
	key := strings.TrimSpace(c.Param("key"))
	if key == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "key required"})
		return
	}
	if err := h.prefDAO.Delete(userID, key); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{"key": key, "ok": true})
}
