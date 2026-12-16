/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    auth.go
 * @Brief     :    Provides authentication handlers (JWT and API token) and password helpers.
 * @History   :
 *    2026-08-10 注释补全
 *------------------------------------------------------------------------------
 */

package api

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"strings"
	"time"
	"unicode"

	"github.com/gin-gonic/gin"
	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
	"github.com/rivision/rivision_hub/hub_app/internal/conf"
	"github.com/rivision/rivision_hub/hub_app/internal/storage"
	"golang.org/x/crypto/bcrypt"
)

// AuthHandlers exposes authentication and user-related endpoints.
type AuthHandlers struct {
	cfg     *conf.Config
	userDAO *storage.UserDAO
}

// NewAuthHandlers constructs an AuthHandlers with the given dependencies.
func NewAuthHandlers(cfg *conf.Config, userDAO *storage.UserDAO) *AuthHandlers {
	return &AuthHandlers{cfg: cfg, userDAO: userDAO}
}

// Sentinel errors returned by the authentication helpers.
var (
	ErrInvalidCredentials  = errors.New("invalid credentials")
	ErrTokenExpired        = errors.New("token expired")
	ErrInvalidToken        = errors.New("invalid token")
	ErrWeakPassword        = errors.New("password too weak")
	ErrInvalidPasswordHash = errors.New("invalid password hash format")
)

// bcryptCost is the cost factor used by bcrypt for password hashing.
// 10 is the default; 12 is slower but more secure.
const bcryptCost = 10

// Claims represents JWT claims.
type Claims struct {
	UserID   string `json:"user_id"`
	Username string `json:"username"`
	Role     string `json:"role"`
	jwt.RegisteredClaims
}

// Login handles user login.
func (h *AuthHandlers) Login(c *gin.Context) {
	var req struct {
		Username string `json:"username" binding:"required"`
		Password string `json:"password" binding:"required"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "username and password required"})
		return
	}

	user, err := h.userDAO.GetByUsername(req.Username)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	if user == nil || !user.Enabled {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "invalid credentials"})
		return
	}

	if !checkPassword(req.Password, user.PasswordHash) {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "invalid credentials"})
		return
	}

	token, err := h.generateToken(user)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to generate token"})
		return
	}

	h.userDAO.UpdateLastLogin(user.ID)

	c.JSON(http.StatusOK, gin.H{
		"success": true,
		"token":   token,
		"user": gin.H{
			"id":       user.ID,
			"username": user.Username,
			"email":    user.Email,
			"role":     user.Role,
		},
	})
}

// subjectOf returns the authenticated user's ID from the request context.
//
// ## Why this helper exists
//
// The handlers used to write `userID.(string)` — an **unchecked** type
// assertion. When the request carries no `user_id` (an unauthenticated
// request, or one whose middleware set a different key), the assertion
// panics: `interface conversion: interface {} is nil, not string`.
//
// gin's Recovery middleware caught the panic and turned it into a **500**,
// which is the wrong answer twice over: the request was not authorized, so
// it should be a 401, and a panic on a missing field is not something a
// handler should be able to cause at all.
//
// This helper makes the failure mode explicit: an absent or non-string
// `user_id` is an authentication failure, and the caller answers 401.
//
// @param c - the request context.
// @returns the user ID, and whether one was present.
func subjectOf(c *gin.Context) (string, bool) {
	value, ok := c.Get("user_id")
	if !ok {
		return "", false
	}
	id, ok := value.(string)
	if !ok || id == "" {
		return "", false
	}
	return id, true
}

// Me returns current user info.
func (h *AuthHandlers) Me(c *gin.Context) {
	userID, ok := subjectOf(c)
	if !ok {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "not authenticated"})
		return
	}
	user, err := h.userDAO.GetByID(userID)
	if err != nil || user == nil {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "user not found"})
		return
	}
	c.JSON(http.StatusOK, gin.H{
		"id":       user.ID,
		"username": user.Username,
		"email":    user.Email,
		"role":     user.Role,
		"created":  user.CreatedAt,
	})
}

// Logout handles logout.
func (h *AuthHandlers) Logout(c *gin.Context) {
	c.JSON(http.StatusOK, gin.H{"success": true, "message": "logged out"})
}

// Refresh refreshes JWT token.
func (h *AuthHandlers) Refresh(c *gin.Context) {
	userID, ok := subjectOf(c)
	if !ok {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "not authenticated"})
		return
	}
	user, err := h.userDAO.GetByID(userID)
	if err != nil || user == nil {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "user not found"})
		return
	}

	token, err := h.generateToken(user)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to generate token"})
		return
	}

	c.JSON(http.StatusOK, gin.H{
		"success": true,
		"token":   token,
	})
}

// ChangePassword changes user password.
func (h *AuthHandlers) ChangePassword(c *gin.Context) {
	userID, ok := subjectOf(c)
	if !ok {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "not authenticated"})
		return
	}
	var req struct {
		OldPassword string `json:"old_password" binding:"required"`
		NewPassword string `json:"new_password" binding:"required"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}

	if err := validatePasswordStrength(req.NewPassword); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}

	user, err := h.userDAO.GetByID(userID)
	if err != nil || user == nil {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "user not found"})
		return
	}

	if !checkPassword(req.OldPassword, user.PasswordHash) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "incorrect old password"})
		return
	}

	newHash, err := hashPassword(req.NewPassword)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to hash password"})
		return
	}
	if err := h.userDAO.UpdatePassword(user.ID, newHash); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}

	c.JSON(http.StatusOK, gin.H{"success": true, "message": "password changed"})
}

// CreateToken creates a long-lived API token.
func (h *AuthHandlers) CreateToken(c *gin.Context) {
	userID, ok := subjectOf(c)
	if !ok {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "not authenticated"})
		return
	}
	var req struct {
		Name       string `json:"name" binding:"required"`
		ExpiryDays int    `json:"expiry_days"` // 0 = no expiry
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}

	rawToken := uuid.New().String()
	tokenHash := hashToken(rawToken)

	var expiresAt int64
	if req.ExpiryDays > 0 {
		expiresAt = time.Now().AddDate(0, 0, req.ExpiryDays).Unix()
	}

	token := &storage.APIToken{
		ID:        uuid.New().String(),
		UserID:    userID,
		Name:      req.Name,
		TokenHash: tokenHash,
		ExpiresAt: expiresAt,
	}

	if err := h.userDAO.CreateToken(token); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}

	c.JSON(http.StatusCreated, gin.H{
		"success":    true,
		"token":      rawToken,
		"name":       req.Name,
		"expires_at": expiresAt,
		"created_at": token.CreatedAt,
	})
}

// GetRoles returns available roles.
func (h *AuthHandlers) GetRoles(c *gin.Context) {
	roles := h.userDAO.GetRoles()
	c.JSON(http.StatusOK, gin.H{"roles": roles})
}

// generateToken generates a JWT token.
func (h *AuthHandlers) generateToken(user *storage.User) (string, error) {
	return h.generateTokenWithDuration(user, time.Duration(h.cfg.Auth.JWTExpirationHours)*time.Hour)
}

// generateTokenWithDuration generates a JWT token with custom expiration (used by demo mode).
func (h *AuthHandlers) generateTokenWithDuration(user *storage.User, d time.Duration) (string, error) {
	expirationTime := time.Now().Add(d)
	claims := &Claims{
		UserID:   user.ID,
		Username: user.Username,
		Role:     user.Role,
		RegisteredClaims: jwt.RegisteredClaims{
			ExpiresAt: jwt.NewNumericDate(expirationTime),
			IssuedAt:  jwt.NewNumericDate(time.Now()),
			Issuer:    "rivision_hub",
		},
	}

	token := jwt.NewWithClaims(jwt.SigningMethodHS256, claims)
	return token.SignedString([]byte(h.cfg.Auth.JWTSecret))
}

// ValidateToken validates a JWT token and returns claims.
func (h *AuthHandlers) ValidateToken(tokenString string) (*Claims, error) {
	token, err := jwt.ParseWithClaims(tokenString, &Claims{}, func(token *jwt.Token) (interface{}, error) {
		return []byte(h.cfg.Auth.JWTSecret), nil
	})
	if err != nil {
		return nil, ErrInvalidToken
	}

	claims, ok := token.Claims.(*Claims)
	if !ok || !token.Valid {
		return nil, ErrInvalidToken
	}

	return claims, nil
}

// ValidateAPIToken validates an API token.
func (h *AuthHandlers) ValidateAPIToken(tokenString string) (string, error) {
	tokenHash := hashToken(tokenString)
	token, err := h.userDAO.GetTokenByHash(tokenHash)
	if err != nil || token == nil {
		return "", ErrInvalidToken
	}

	if token.ExpiresAt > 0 && token.ExpiresAt < time.Now().Unix() {
		return "", ErrTokenExpired
	}

	h.userDAO.UpdateTokenLastUsed(token.ID)

	return token.UserID, nil
}

// hashPassword hashes a password using bcrypt with the configured cost factor.
func hashPassword(password string) (string, error) {
	b, err := bcrypt.GenerateFromPassword([]byte(password), bcryptCost)
	if err != nil {
		return "", err
	}
	return string(b), nil
}

// checkPassword 校验明文密码与 bcrypt 哈希
//
// 严格模式: 仅接受 bcrypt 格式 ($2a$ / $2b$ / $2y$), 老明文 hash 会被拒绝.
// 如需迁移老数据, 请先实现数据迁移脚本 (清空 users 表, 让用户重新注册).
func checkPassword(password, hash string) bool {
	if !isBcryptHash(hash) {
		return false
	}
	return bcrypt.CompareHashAndPassword([]byte(hash), []byte(password)) == nil
}

// isBcryptHash reports whether the given string is a valid bcrypt hash.
//
// Format: $2[aby]$<cost>$<22-char salt><31-char hash> = 60 characters total.
func isBcryptHash(hash string) bool {
	if len(hash) != 60 {
		return false
	}
	if hash[0] != '$' || hash[3] != '$' || hash[6] != '$' {
		return false
	}
	return hash[1] == '2' && (hash[2] == 'a' || hash[2] == 'b' || hash[2] == 'y')
}

// validatePasswordStrength 校验密码强度
//
// 要求:
//   - 最少 8 字符
//   - 至少 1 个字母
//   - 至少 1 个数字
func validatePasswordStrength(password string) error {
	if len(password) < 8 {
		return errors.New("password must be at least 8 characters")
	}
	hasLetter := false
	hasDigit := false
	for _, r := range password {
		switch {
		case unicode.IsLetter(r):
			hasLetter = true
		case unicode.IsDigit(r):
			hasDigit = true
		}
	}
	if !hasLetter || !hasDigit {
		return errors.New("password must contain at least one letter and one digit")
	}
	return nil
}

// hashToken creates a SHA256 hash of a token.
//
// API tokens use SHA256 rather than bcrypt because the hashed token must
// be looked up directly (without comparing against a plaintext candidate).
func hashToken(token string) string {
	hash := sha256.Sum256([]byte(token))
	return hex.EncodeToString(hash[:])
}

// extractToken extracts token from Authorization header.
func extractToken(c *gin.Context) string {
	authHeader := c.GetHeader("Authorization")
	if authHeader == "" {
		return ""
	}

	parts := strings.SplitN(authHeader, " ", 2)
	if len(parts) != 2 {
		return ""
	}

	if strings.ToLower(parts[0]) == "bearer" {
		return parts[1]
	}

	if strings.ToLower(parts[0]) == "token" {
		return parts[1]
	}

	return ""
}
