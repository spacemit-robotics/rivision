/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    middleware_auth_test.go
 * @Brief     :    Unit tests for the auth middleware chain used by the
 *                 stream management routes.
 *------------------------------------------------------------------------------
 */

package api

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"

	"github.com/rivision/rivision_hub/hub_app/pkg/serviceauth"
)

// newAuthTestMiddleware 构造中间件 (鉴权逻辑由 AuthHandlers 提供).
func newAuthTestMiddleware() *AuthMiddleware {
	return NewAuthMiddleware(&AuthHandlers{})
}

// runChain 用给定的中间件链请求一个 200 的终点, 返回最终状态码.
func runChain(t *testing.T, mws ...gin.HandlerFunc) int {
	t.Helper()
	gin.SetMode(gin.TestMode)
	r := gin.New()
	chain := append(append([]gin.HandlerFunc{}, mws...), func(c *gin.Context) {
		c.Status(http.StatusOK)
	})
	r.DELETE("/api/v1/streams/:id", chain...)

	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodDelete, "/api/v1/streams/cam-1", nil)
	r.ServeHTTP(w, req)
	return w.Code
}

// TestStreamDeleteRequiresAuth: 未携带令牌的删除请求必须在鉴权层被拒绝,
// 不能到达 handler (handler 会以 Hub 服务身份通知 Worker 停流).
func TestStreamDeleteRequiresAuth(t *testing.T) {
	m := newAuthTestMiddleware()

	if got := runChain(t, m.RequireAuth()); got != http.StatusUnauthorized {
		t.Fatalf("RequireAuth: want 401, got %d", got)
	}
	if got := runChain(t, m.RequireAuth(), m.RequireRole("admin")); got != http.StatusUnauthorized {
		t.Fatalf("RequireAuth+RequireRole: want 401, got %d", got)
	}
}

// TestRequireRoleRejectsNonAdmin: 已认证但非 admin 的用户不能停流.
func TestRequireRoleRejectsNonAdmin(t *testing.T) {
	gin.SetMode(gin.TestMode)
	m := newAuthTestMiddleware()

	r := gin.New()
	r.DELETE("/api/v1/streams/:id",
		func(c *gin.Context) { c.Set("role", "viewer") },
		m.RequireRole("admin"),
		func(c *gin.Context) { c.Status(http.StatusOK) })

	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodDelete, "/api/v1/streams/cam-1", nil))
	if w.Code != http.StatusForbidden {
		t.Fatalf("want 403 for non-admin, got %d", w.Code)
	}
}

// TestRequireRoleAllowsAdmin: admin 用户的请求应放行到 handler.
func TestRequireRoleAllowsAdmin(t *testing.T) {
	gin.SetMode(gin.TestMode)
	m := newAuthTestMiddleware()

	r := gin.New()
	r.DELETE("/api/v1/streams/:id",
		func(c *gin.Context) { c.Set("role", "admin") },
		m.RequireRole("admin"),
		func(c *gin.Context) { c.Status(http.StatusOK) })

	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodDelete, "/api/v1/streams/cam-1", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("want 200 for admin, got %d", w.Code)
	}
}

// TestRequireServiceTokenRejectsProxiedRequestWithoutToken:
// 未配置服务令牌时, 直连的 Worker 请求仍被允许 (兼容模式), 但经过反向代理
// 的请求必须出示令牌 —— 否则"公网 → nginx → hub_app"会因为 TCP 对端是
// loopback 而被当成可信 Worker, 任何人都能伪造告警/推理上报.
func TestRequireServiceTokenRejectsProxiedRequestWithoutToken(t *testing.T) {
	gin.SetMode(gin.TestMode)
	m := newAuthTestMiddleware()

	run := func(hdr map[string]string) int {
		r := gin.New()
		r.POST("/api/v1/nodes/alerts", m.RequireServiceToken(), func(c *gin.Context) {
			c.Status(http.StatusOK)
		})
		req := httptest.NewRequest(http.MethodPost, "/api/v1/nodes/alerts", nil)
		req.RemoteAddr = "10.5.90.161:51234" // LAN 上的 Worker
		for k, v := range hdr {
			req.Header.Set(k, v)
		}
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		return w.Code
	}

	// 直连 (无代理头): 兼容模式放行.
	if got := run(nil); got != http.StatusOK {
		t.Fatalf("direct request: want 200, got %d", got)
	}
	// 经反向代理 (nginx 会追加这些头): 无令牌必须拒绝.
	for _, h := range []string{"X-Forwarded-For", "X-Real-IP", "X-Forwarded-Proto"} {
		if got := run(map[string]string{h: "203.0.113.9"}); got != http.StatusUnauthorized {
			t.Fatalf("proxied request with %s: want 401, got %d", h, got)
		}
	}
}

// TestRequireServiceTokenAcceptsProxiedRequestWithToken: 带正确令牌的代理请求放行.
func TestRequireServiceTokenAcceptsProxiedRequestWithToken(t *testing.T) {
	gin.SetMode(gin.TestMode)
	serviceauth.SetToken("s3cret")
	t.Cleanup(func() { serviceauth.SetToken("") })
	m := newAuthTestMiddleware()

	r := gin.New()
	r.POST("/api/v1/nodes/alerts", m.RequireServiceToken(), func(c *gin.Context) { c.Status(http.StatusOK) })

	newReq := func(token string) *http.Request {
		req := httptest.NewRequest(http.MethodPost, "/api/v1/nodes/alerts", nil)
		// 经 nginx 转发时 TCP 对端是本机代理.
		req.RemoteAddr = "127.0.0.1:41234"
		req.Header.Set("X-Forwarded-For", "203.0.113.9")
		if token != "" {
			req.Header.Set("X-Rivision-Service-Token", token)
		}
		return req
	}

	w := httptest.NewRecorder()
	r.ServeHTTP(w, newReq("s3cret"))
	if w.Code != http.StatusOK {
		t.Fatalf("valid token: want 200, got %d", w.Code)
	}

	w = httptest.NewRecorder()
	r.ServeHTTP(w, newReq("wrong"))
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("wrong token: want 401, got %d", w.Code)
	}
}
