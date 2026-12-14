/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    middleware.go
 * @Brief     :    Provides Gin middleware for authentication, role and permission checks.
 * @History   :
 *    2026-08-10 注释补全
 *------------------------------------------------------------------------------
 */

package api

import (
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"
)

// AuthMiddleware provides authentication middleware.
type AuthMiddleware struct {
	auth *AuthHandlers
}

// NewAuthMiddleware creates a new auth middleware bound to the given handlers.
func NewAuthMiddleware(auth *AuthHandlers) *AuthMiddleware {
	return &AuthMiddleware{auth: auth}
}

// RequireAuth returns a middleware that aborts the request unless a valid
// JWT or API token is supplied in the Authorization header.
func (m *AuthMiddleware) RequireAuth() gin.HandlerFunc {
	return func(c *gin.Context) {
		token := extractToken(c)
		if token == "" {
			c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": "authentication required"})
			return
		}

		// Try JWT first
		claims, err := m.auth.ValidateToken(token)
		if err == nil {
			c.Set("user_id", claims.UserID)
			c.Set("username", claims.Username)
			c.Set("role", claims.Role)
			c.Next()
			return
		}

		// Try API token
		userID, err := m.auth.ValidateAPIToken(token)
		if err == nil {
			c.Set("user_id", userID)
			c.Set("role", "api")
			c.Next()
			return
		}

		c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": "invalid token"})
	}
}

// RequireAuthSSE returns a middleware like RequireAuth but additionally accepts
// the token from the "token" query parameter.
//
// Why: browser-native EventSource cannot set the Authorization header, so SSE
// endpoints have no way to carry a bearer token otherwise. Query tokens are
// accepted **only** on routes that explicitly opt in via this middleware —
// accepting them globally would leak credentials into access logs.
func (m *AuthMiddleware) RequireAuthSSE() gin.HandlerFunc {
	return func(c *gin.Context) {
		token := extractToken(c)
		if token == "" {
			token = strings.TrimSpace(c.Query("token"))
		}
		if token == "" {
			c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": "authentication required"})
			return
		}

		claims, err := m.auth.ValidateToken(token)
		if err == nil {
			c.Set("user_id", claims.UserID)
			c.Set("username", claims.Username)
			c.Set("role", claims.Role)
			c.Next()
			return
		}

		userID, err := m.auth.ValidateAPIToken(token)
		if err == nil {
			c.Set("user_id", userID)
			c.Set("role", "api")
			c.Next()
			return
		}

		c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": "invalid token"})
	}
}

// RequireRole returns a middleware that allows access only for the listed roles.
// Admin users bypass the check.
func (m *AuthMiddleware) RequireRole(roles ...string) gin.HandlerFunc {
	return func(c *gin.Context) {
		userRole, exists := c.Get("role")
		if !exists {
			c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": "role not found"})
			return
		}

		role := userRole.(string)
		if role == "admin" {
			c.Next()
			return
		}

		for _, r := range roles {
			if r == role {
				c.Next()
				return
			}
		}

		c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": "insufficient permissions"})
	}
}

// RequirePermission returns a middleware that allows access only when the
// authenticated role grants the requested permission.
func (m *AuthMiddleware) RequirePermission(permission string) gin.HandlerFunc {
	return func(c *gin.Context) {
		role, _ := c.Get("role")
		if role == "admin" {
			c.Next()
			return
		}

		// Get role permissions from database
		roles := m.auth.userDAO.GetRoles()
		for _, r := range roles {
			if r.Name == role.(string) || r.ID == role.(string) {
				for _, p := range r.Permissions {
					if p == "*" || p == permission || strings.HasPrefix(permission, strings.TrimSuffix(p, "*")) {
						c.Next()
						return
					}
				}
			}
		}

		c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": "permission denied"})
	}
}

// OptionalAuth tries to authenticate but does not require a valid token.
// It populates user_id/username/role context values when authentication succeeds.
func (m *AuthMiddleware) OptionalAuth() gin.HandlerFunc {
	return func(c *gin.Context) {
		token := extractToken(c)
		if token == "" {
			c.Next()
			return
		}

		// Try JWT
		claims, err := m.auth.ValidateToken(token)
		if err == nil {
			c.Set("user_id", claims.UserID)
			c.Set("username", claims.Username)
			c.Set("role", claims.Role)
		}

		c.Next()
	}
}
