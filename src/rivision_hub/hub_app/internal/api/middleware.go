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
	"crypto/subtle"
	"net"
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/rivision/rivision_hub/hub_app/pkg/serviceauth"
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

// RequireAuthWS returns a middleware like RequireAuth but also accepts the
// token from the "token" query parameter.
//
// Why: the browser WebSocket API cannot set request headers, so a WebSocket
// handshake has no way to carry an Authorization header. Query tokens are
// accepted **only** on routes that opt in via this middleware, because query
// strings end up in access logs.
func (m *AuthMiddleware) RequireAuthWS() gin.HandlerFunc {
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

// RequireServiceToken guards Hub endpoints that are called by Workers (not by
// browsers). The Worker presents the shared service token, so a user JWT is
// not accepted here.
//
// Why separate from RequireAuth: /rules/sync is polled by every Worker on a
// timer. Requiring a user session would force Workers to hold user credentials,
// which is both impractical and a much larger blast radius if a Worker is
// compromised.
//
// When no token is configured the request is still restricted to private
// network peers (mirroring the Worker-side rule), so a missing token never
// silently means "open to the internet".
//
// ★ 例外: 经过反向代理的请求一律要求令牌.
//
//	随包部署的 nginx 把 /api/ 转发到 127.0.0.1:9280, 因此公网客户端看到的
//	TCP 对端也是 loopback. 只看网段会把"公网 → nginx → hub_app"当成可信
//	Worker 请求, 未认证者即可伪造告警/推理上报. 反向代理必然追加
//	X-Forwarded-For / X-Real-IP 等头, 据此区分"直连"与"经代理":
//	- 直连 (Worker 从 LAN 调用): 无代理头 ⇒ 沿用无令牌兼容模式;
//	- 经代理: 必须出示服务令牌.
func (m *AuthMiddleware) RequireServiceToken() gin.HandlerFunc {
	return func(c *gin.Context) {
		want := serviceauth.Token()
		if want == "" {
			if !isPrivatePeer(c.Request.RemoteAddr) {
				c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": "service endpoint is only reachable from a private network"})
				return
			}
			if cameViaReverseProxy(c.Request) {
				c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{
					"error": "service token is required for requests forwarded by a reverse proxy",
					"hint":  "set auth_token (hub) / WORKER_SERVICE_TOKEN (worker) to a shared secret",
				})
				return
			}
			c.Set("role", "service")
			c.Next()
			return
		}

		got := strings.TrimSpace(c.GetHeader(serviceauth.HeaderToken))
		if got == "" {
			// 兼容标准写法: Authorization: Bearer <token>
			if parts := strings.SplitN(c.GetHeader("Authorization"), " ", 2); len(parts) == 2 && strings.EqualFold(parts[0], "bearer") {
				got = strings.TrimSpace(parts[1])
			}
		}
		if subtle.ConstantTimeCompare([]byte(got), []byte(want)) != 1 {
			c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": "invalid service token"})
			return
		}
		c.Set("role", "service")
		c.Next()
	}
}

// cameViaReverseProxy reports whether r carries headers that an HTTP reverse
// proxy adds. Clients can forge these headers, but forging them can only make
// the request *stricter* (it then needs a service token), never looser.
func cameViaReverseProxy(r *http.Request) bool {
	if r == nil {
		return false
	}
	for _, h := range []string{"X-Forwarded-For", "X-Real-IP", "X-Forwarded-Host", "X-Forwarded-Proto", "Forwarded"} {
		if strings.TrimSpace(r.Header.Get(h)) != "" {
			return true
		}
	}
	return false
}

// isPrivatePeer reports whether the TCP peer of remoteAddr is loopback or a
// private address. It deliberately ignores X-Forwarded-For, which any client
// can forge.
func isPrivatePeer(remoteAddr string) bool {
	host, _, err := net.SplitHostPort(remoteAddr)
	if err != nil {
		host = remoteAddr
	}
	ip := net.ParseIP(host)
	if ip == nil {
		return false
	}
	return ip.IsLoopback() || ip.IsPrivate()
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
