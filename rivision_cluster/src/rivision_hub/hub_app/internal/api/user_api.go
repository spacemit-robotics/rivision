/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    user_api.go
 * @Brief     :    P1: /api/v1/users CRUD HTTP handlers (admin-only).
 *                  Mirrors P1.2 manage_users Agent (the Agent is the chat-driven path,
 *                  this is the REST path for direct admin operations).
 * @History   :
 *    2026-10-13 Initial
 *------------------------------------------------------------------------------
 */

package api

import (
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/rivision/rivision_hub/hub_app/internal/conf"
	"github.com/rivision/rivision_hub/hub_app/internal/storage"
)

// UserAPIHandler 处理 /api/v1/users 路由.
type UserAPIHandler struct {
	cfg      *conf.Config
	userDAO  *storage.UserDAO
	auditDAO *storage.AuditDAO
	logger   *slog.Logger
}

// NewUserAPIHandler 构造 UserAPIHandler.
func NewUserAPIHandler(cfg *conf.Config, userDAO *storage.UserDAO, auditDAO *storage.AuditDAO, logger *slog.Logger) *UserAPIHandler {
	if logger == nil {
		logger = slog.Default()
	}
	return &UserAPIHandler{cfg: cfg, userDAO: userDAO, auditDAO: auditDAO, logger: logger}
}

// requireAdmin 校验 caller 是 admin role, 否则返回 403.
func (h *UserAPIHandler) requireAdmin(c *gin.Context) bool {
	role, _ := c.Get("role")
	roleStr, _ := role.(string)
	if roleStr != "admin" {
		c.JSON(http.StatusForbidden, gin.H{
			"error": "admin role required",
			"code":  "forbidden",
		})
		return false
	}
	return true
}

// auditWrite 写一条审计日志.
func (h *UserAPIHandler) auditWrite(c *gin.Context, action, targetID string, args map[string]any, result, errMsg string) {
	if h.auditDAO == nil {
		return
	}
	uid, _ := c.Get("user_id")
	uidStr, _ := uid.(string)
	uname, _ := c.Get("username")
	unameStr, _ := uname.(string)
	entry := &storage.AuditEntry{
		UserID:     uidStr,
		Username:   unameStr,
		Action:     action,
		TargetType: "user",
		TargetID:   targetID,
		Args:       args,
		Result:     result,
		ErrorMsg:   errMsg,
		IPAddress:  c.ClientIP(),
		UserAgent:  c.Request.UserAgent(),
		Timestamp:  time.Now().UTC(),
	}
	if err := h.auditDAO.Insert(entry); err != nil {
		h.logger.Error("audit write failed", "error", err, "action", action)
	}
}

// ListUsers GET /api/v1/users
// query: limit, offset, role, enabled
func (h *UserAPIHandler) ListUsers(c *gin.Context) {
	if !h.requireAdmin(c) {
		return
	}
	limit := 50
	offset := 0
	if l := c.Query("limit"); l != "" {
		_, _ = fmt.Sscanf(l, "%d", &limit)
	}
	if o := c.Query("offset"); o != "" {
		_, _ = fmt.Sscanf(o, "%d", &offset)
	}

	users, err := h.userDAO.List(limit, offset)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	total, _ := h.userDAO.Count()

	c.JSON(http.StatusOK, gin.H{
		"users":  users,
		"total":  total,
		"limit":  limit,
		"offset": offset,
	})
}

// GetUser GET /api/v1/users/:id
func (h *UserAPIHandler) GetUser(c *gin.Context) {
	if !h.requireAdmin(c) {
		return
	}
	id := c.Param("id")
	user, err := h.userDAO.GetByID(id)
	if err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "user not found"})
		return
	}
	c.JSON(http.StatusOK, user)
}

// CreateUserRequest POST /api/v1/users body
type CreateUserRequest struct {
	Username string `json:"username" binding:"required"`
	Password string `json:"password" binding:"required,min=8"`
	Email    string `json:"email"`
	Role     string `json:"role" binding:"required"`
}

// CreateUser POST /api/v1/users
func (h *UserAPIHandler) CreateUser(c *gin.Context) {
	if !h.requireAdmin(c) {
		return
	}
	var req CreateUserRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	// 校验 role
	if !isValidRole(req.Role) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid role: " + req.Role})
		return
	}
	pwHash, err := storage.HashPassword(req.Password)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "hash failed: " + err.Error()})
		return
	}
	user := &storage.User{
		ID:           uuid.New().String(),
		Username:     req.Username,
		Email:        req.Email,
		PasswordHash: pwHash,
		Role:         req.Role,
		Enabled:      true,
	}
	if err := h.userDAO.Create(user); err != nil {
		if strings.Contains(err.Error(), "UNIQUE") {
			h.auditWrite(c, "user.create", user.ID, map[string]any{"username": req.Username}, "failure", "duplicate username")
			c.JSON(http.StatusConflict, gin.H{"error": "username already exists"})
			return
		}
		h.auditWrite(c, "user.create", user.ID, map[string]any{"username": req.Username}, "failure", err.Error())
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	h.auditWrite(c, "user.create", user.ID, map[string]any{"username": req.Username, "role": req.Role}, "success", "")
	c.JSON(http.StatusCreated, user)
}

// UpdateUserRequest PUT /api/v1/users/:id body
type UpdateUserRequest struct {
	Email   *string `json:"email,omitempty"`
	Role    *string `json:"role,omitempty"`
	Enabled *bool   `json:"enabled,omitempty"`
}

// UpdateUser PUT /api/v1/users/:id
func (h *UserAPIHandler) UpdateUser(c *gin.Context) {
	if !h.requireAdmin(c) {
		return
	}
	id := c.Param("id")
	var req UpdateUserRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}

	// P0: 自我锁死检查 (修改自己)
	uid, _ := c.Get("user_id")
	uidStr, _ := uid.(string)
	if id == uidStr && req.Enabled != nil && !*req.Enabled {
		h.auditWrite(c, "user.disable", id, nil, "blocked", "self-disable")
		c.JSON(http.StatusForbidden, gin.H{"error": "不能禁用自己的账号"})
		return
	}
	if id == uidStr && req.Role != nil && *req.Role != "admin" {
		h.auditWrite(c, "user.assign_role", id, map[string]any{"role": *req.Role}, "blocked", "self-demote")
		c.JSON(http.StatusForbidden, gin.H{"error": "不能降级自己的角色"})
		return
	}

	// Last-admin 检查
	if req.Role != nil && *req.Role != "admin" {
		if isLastAdmin(id, h.userDAO) {
			h.auditWrite(c, "user.assign_role", id, map[string]any{"role": *req.Role}, "blocked", "last admin")
			c.JSON(http.StatusForbidden, gin.H{"error": "不能降级最后一个 admin"})
			return
		}
	}

	user, err := h.userDAO.GetByID(id)
	if err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "user not found"})
		return
	}

	if req.Email != nil {
		user.Email = *req.Email
	}
	if req.Role != nil {
		user.Role = *req.Role
	}
	if req.Enabled != nil {
		user.Enabled = *req.Enabled
	}
	if err := h.userDAO.Update(user); err != nil {
		h.auditWrite(c, "user.update", id, nil, "failure", err.Error())
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}

	args := map[string]any{}
	if req.Role != nil {
		args["role"] = *req.Role
	}
	if req.Enabled != nil {
		args["enabled"] = *req.Enabled
	}
	if req.Email != nil {
		args["email"] = *req.Email
	}
	h.auditWrite(c, "user.update", id, args, "success", "")
	c.JSON(http.StatusOK, user)
}

// DeleteUser DELETE /api/v1/users/:id
func (h *UserAPIHandler) DeleteUser(c *gin.Context) {
	if !h.requireAdmin(c) {
		return
	}
	id := c.Param("id")

	// Self-delete 防护
	uid, _ := c.Get("user_id")
	uidStr, _ := uid.(string)
	if id == uidStr {
		h.auditWrite(c, "user.delete", id, nil, "blocked", "self-delete")
		c.JSON(http.StatusForbidden, gin.H{"error": "不能删除自己"})
		return
	}
	// Last-admin 防护
	if isLastAdmin(id, h.userDAO) {
		h.auditWrite(c, "user.delete", id, nil, "blocked", "last admin")
		c.JSON(http.StatusForbidden, gin.H{"error": "不能删除最后一个 admin"})
		return
	}

	if err := h.userDAO.Delete(id); err != nil {
		h.auditWrite(c, "user.delete", id, nil, "failure", err.Error())
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	h.auditWrite(c, "user.delete", id, nil, "success", "")
	c.JSON(http.StatusOK, gin.H{"success": true, "id": id})
}

// ResetPasswordRequest POST /api/v1/users/:id/reset-password
type ResetPasswordRequest struct {
	NewPassword string `json:"new_password" binding:"required,min=8"`
}

// ResetPassword POST /api/v1/users/:id/reset-password
func (h *UserAPIHandler) ResetPassword(c *gin.Context) {
	if !h.requireAdmin(c) {
		return
	}
	id := c.Param("id")
	var req ResetPasswordRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	pwHash, err := storage.HashPassword(req.NewPassword)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "hash failed: " + err.Error()})
		return
	}
	if err := h.userDAO.UpdatePassword(id, pwHash); err != nil {
		h.auditWrite(c, "user.reset_password", id, nil, "failure", err.Error())
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	h.auditWrite(c, "user.reset_password", id, nil, "success", "")
	c.JSON(http.StatusOK, gin.H{"success": true, "id": id})
}

// isValidRole 检查 role 是否合法.
func isValidRole(role string) bool {
	switch role {
	case "admin", "operator", "viewer", "api":
		return true
	}
	return false
}

// isLastAdmin 查"目标 id 是唯一 admin 吗".
//
// 注意: 这是简化版, 不处理并发 race condition. P2 会用事务 + FOR UPDATE.
func isLastAdmin(targetID string, dao *storage.UserDAO) bool {
	users, err := dao.List(1000, 0)
	if err != nil {
		return false
	}
	adminCount := 0
	targetIsAdmin := false
	for _, u := range users {
		if u.Role == "admin" && u.Enabled {
			adminCount++
			if u.ID == targetID {
				targetIsAdmin = true
			}
		}
	}
	return targetIsAdmin && adminCount == 1
}

// silence unused import for strconv
var _ = strconv.Itoa
