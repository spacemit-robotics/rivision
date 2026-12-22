/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    auth_qr.go
 * @Brief     :    扫码登录 + 演示模式 处理器.
 *                  参考 dsh-desktop 的 platform-login 流程:
 *                  1. 前端请求 /auth/qr/new → 后端生成 qr_id + 短期 token
 *                  2. 二维码内容 = hub_url + qr_id (用户用手机扫描)
 *                  3. 手机端调用 /auth/qr/{id}/confirm → 标记已扫码
 *                  4. 前端轮询 /auth/qr/{id} → 状态变更为 confirmed 时返回 JWT
 *
 *                  演示模式:
 *                  - /auth/demo → 创建/获取 demo 用户 → 返回临时 JWT (30min)
 *                  - 用于初次体验, 无需账号
 * @History   :
 *    2026-10-13 Initial: 扫码登录 + 演示模式
 *------------------------------------------------------------------------------
 */

package api

import (
	"crypto/rand"
	"encoding/hex"
	"net/http"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/rivision/rivision_hub/hub_app/internal/storage"
)

// QRLoginSession 描述一个扫码登录会话.
type QRLoginSession struct {
	ID        string    `json:"id"`     // 唯一 ID (前端二维码内容)
	Token     string    `json:"-"`      // 短期验证 token (手机端确认时用)
	Status    string    `json:"status"` // pending | scanned | confirmed | expired
	UserID    string    `json:"-"`      // 确认后绑定的用户
	Username  string    `json:"-"`      // 确认后绑定的用户名
	JWT       string    `json:"-"`      // 确认后返回的 JWT
	CreatedAt time.Time `json:"created_at"`
	ExpiresAt time.Time `json:"expires_at"`
	ScannedAt time.Time `json:"scanned_at,omitempty"`
	ConfirmAt time.Time `json:"confirm_at,omitempty"`
}

// QRLoginManager 管理所有活跃的 QR 会话.
type QRLoginManager struct {
	mu       sync.RWMutex
	sessions map[string]*QRLoginSession
	ttl      time.Duration
}

// NewQRLoginManager 创建 QR 登录管理器.
func NewQRLoginManager(ttl time.Duration) *QRLoginManager {
	if ttl == 0 {
		ttl = 5 * time.Minute
	}
	return &QRLoginManager{
		sessions: make(map[string]*QRLoginSession),
		ttl:      ttl,
	}
}

// Create 创建一个新的 QR 会话.
func (m *QRLoginManager) Create() *QRLoginSession {
	m.mu.Lock()
	defer m.mu.Unlock()

	id := randomHex(16)
	token := randomHex(32)
	now := time.Now()
	sess := &QRLoginSession{
		ID:        id,
		Token:     token,
		Status:    "pending",
		CreatedAt: now,
		ExpiresAt: now.Add(m.ttl),
	}
	m.sessions[id] = sess

	// 启动过期清理 goroutine
	go func() {
		time.Sleep(m.ttl)
		m.mu.Lock()
		if s, ok := m.sessions[id]; ok && s.Status == "pending" {
			s.Status = "expired"
		}
		m.mu.Unlock()
	}()

	return sess
}

// Get 获取 QR 会话.
func (m *QRLoginManager) Get(id string) *QRLoginSession {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if s, ok := m.sessions[id]; ok {
		return s
	}
	return nil
}

// ConfirmByToken 通过手机端的 token 确认扫码 (返回 QR session).
func (m *QRLoginManager) ConfirmByToken(token, userID, username string) *QRLoginSession {
	m.mu.Lock()
	defer m.mu.Unlock()

	for _, s := range m.sessions {
		if s.Token == token {
			s.UserID = userID
			s.Username = username
			s.Status = "confirmed"
			s.ConfirmAt = time.Now()
			return s
		}
	}
	return nil
}

// MarkScanned 标记二维码已被扫描 (可选状态).
func (m *QRLoginManager) MarkScanned(id string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if s, ok := m.sessions[id]; ok && s.Status == "pending" {
		s.Status = "scanned"
		s.ScannedAt = time.Now()
		return true
	}
	return false
}

// SetJWT 绑定 JWT 到 session (确认后由 hub 调用).
func (m *QRLoginManager) SetJWT(id, jwt string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if s, ok := m.sessions[id]; ok {
		s.JWT = jwt
	}
}

// randomHex 生成随机十六进制字符串.
func randomHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// mustHashPassword 是 hashPassword 的 panic 版本, 用于初始化不可失败的场景.
func mustHashPassword(p string) string {
	h, err := hashPassword(p)
	if err != nil {
		panic(err)
	}
	return h
}

// ================ HTTP Handlers ================
// 注: 路由注册在 server.go 的 setupRoutes 中集中管理, 此处只定义 handler.

// handleQRNew 生成新的二维码登录会话.
//
// 响应: { id, expires_at, qr_url }
// 前端在 UI 上展示 QR 码, 用户用手机扫描后通过此 URL 跳转到手机端确认页.
func (s *Server) handleQRNew(c *gin.Context) {
	sess := s.qrManager.Create()

	// QR 码内容: hub_url + /mobile/confirm?qr=<id>&token=<token>
	// 这里使用相对路径, 前端拼完整 URL
	qrContent := c.Request.Host + "/mobile/confirm?qr=" + sess.ID + "&token=" + sess.Token

	c.JSON(http.StatusOK, gin.H{
		"success":    true,
		"id":         sess.ID,
		"token":      sess.Token, // 前端轮询时不用, 但手机端确认时用
		"qr_url":     qrContent,
		"expires_at": sess.ExpiresAt.Unix(),
		"ttl_sec":    int(s.qrManager.ttl.Seconds()),
	})
}

// handleQRStatus 轮询 QR 会话状态.
//
// 状态机:
//   - pending    : 等待扫描
//   - scanned    : 已被扫描, 等待确认
//   - confirmed  : 已确认, 返回 JWT
//   - expired    : 已过期
func (s *Server) handleQRStatus(c *gin.Context) {
	id := c.Param("id")
	sess := s.qrManager.Get(id)
	if sess == nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "session not found"})
		return
	}

	// 检查过期
	if sess.Status == "pending" && time.Now().After(sess.ExpiresAt) {
		sess.Status = "expired"
	}

	resp := gin.H{
		"id":         sess.ID,
		"status":     sess.Status,
		"expires_at": sess.ExpiresAt.Unix(),
	}

	if sess.Status == "confirmed" {
		// 生成 JWT
		if sess.JWT == "" && sess.UserID != "" {
			user, err := s.userDAO.GetByID(sess.UserID)
			if err == nil && user != nil {
				token, err := s.authH.generateToken(user)
				if err == nil {
					sess.JWT = token
					s.userDAO.UpdateLastLogin(user.ID)
				}
			}
		}
		if sess.JWT != "" {
			resp["token"] = sess.JWT
			resp["user"] = gin.H{
				"id":       sess.UserID,
				"username": sess.Username,
				"role":     "", // 不查了, 前端可从 token 解码
			}
		}
	}

	c.JSON(http.StatusOK, resp)
}

// handleQRScanned 标记二维码已被扫描 (手机端调用, 公开 webhook).
//
// 用于在 UI 上显示 "已扫描, 请在手机上确认" 状态.
func (s *Server) handleQRScanned(c *gin.Context) {
	id := c.Param("id")
	if !s.qrManager.MarkScanned(id) {
		c.JSON(http.StatusNotFound, gin.H{"error": "session not found or invalid state"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"success": true})
}

// handleQRConfirm 手机端确认登录.
//
// 携带 JWT (确认者已经登录), 把当前用户绑定到 QR session.
// 然后前端轮询 /auth/qr/{id} 时会拿到 JWT.
func (s *Server) handleQRConfirm(c *gin.Context) {
	_ = c.Param("id") // 通过 token 找到 session, id 用于反查
	userIDStr, _ := subjectOf(c)
	username, _ := c.Get("username")
	usernameStr, _ := username.(string)
	if userIDStr == "" {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "user not found in context"})
		return
	}

	// 通过 token 而不是 id 找到 session (防止 ID 猜测)
	var req struct {
		Token string `json:"token" binding:"required"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "token required"})
		return
	}

	sess := s.qrManager.ConfirmByToken(req.Token, userIDStr, usernameStr)
	if sess == nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "invalid token or session expired"})
		return
	}

	// 立即生成 JWT
	user, err := s.userDAO.GetByID(userIDStr)
	if err != nil || user == nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "user not found"})
		return
	}
	token, err := s.authH.generateToken(user)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to generate token"})
		return
	}
	sess.JWT = token
	s.userDAO.UpdateLastLogin(user.ID)

	c.JSON(http.StatusOK, gin.H{
		"success": true,
		"message": "已确认登录, 请在电脑上查看",
	})
}

// handleDemoLogin 演示模式登录.
//
// 自动创建/使用 demo 用户, 返回 30 分钟有效的临时 JWT.
// 用于初次体验, 无需账号.
func (s *Server) handleDemoLogin(c *gin.Context) {
	// 1. 查找或创建 demo 用户
	demoUsername := "demo_user"
	user, _ := s.userDAO.GetByUsername(demoUsername)
	if user == nil {
		// 创建 demo 用户 (idempotent: 若存在则忽略)
		now := time.Now().Unix()
		newUser := &storage.User{
			ID:           randomHex(8),
			Username:     demoUsername,
			Email:        "demo@rivision.local",
			Role:         "viewer", // 演示模式用最低权限
			Enabled:      true,
			PasswordHash: mustHashPassword("demo-no-password"),
			CreatedAt:    now,
			UpdatedAt:    now,
		}
		if err := s.userDAO.Create(newUser); err != nil {
			// 如果已存在, 重新查询
			user, _ = s.userDAO.GetByUsername(demoUsername)
			if user == nil {
				c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to create demo user: " + err.Error()})
				return
			}
		} else {
			user = newUser
		}
	}

	if !user.Enabled {
		c.JSON(http.StatusForbidden, gin.H{"error": "demo user disabled"})
		return
	}

	// 2. 生成 30 分钟短效 token
	token, err := s.authH.generateTokenWithDuration(user, 30*time.Minute)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to generate demo token"})
		return
	}

	s.userDAO.UpdateLastLogin(user.ID)

	c.JSON(http.StatusOK, gin.H{
		"success": true,
		"token":   token,
		"user": gin.H{
			"id":       user.ID,
			"username": user.Username,
			"email":    user.Email,
			"role":     user.Role,
			"is_demo":  true,
		},
		"expires_in": 1800, // 30 min
		"message":    "演示模式已启动, 30 分钟后自动过期",
	})
}
