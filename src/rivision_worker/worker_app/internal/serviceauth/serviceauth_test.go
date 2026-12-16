/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    serviceauth_test.go
 * @Brief     :    Worker 管理 API 的服务身份校验.
 *------------------------------------------------------------------------------
 */

package serviceauth

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
)

// newTestRouter 构造一个与 cmd/main.go 相同结构的受保护路由组.
func newTestRouter() *gin.Engine {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	api := r.Group("/api/v1")
	api.Use(Require())
	api.POST("/streams/:stream_id/stop", func(c *gin.Context) {
		c.JSON(http.StatusOK, gin.H{"status": "stopped"})
	})
	// /health 是唯一公开的端点.
	r.GET("/health", func(c *gin.Context) { c.JSON(http.StatusOK, gin.H{"status": "ok"}) })
	return r
}

// doRequest 发一个请求, remoteAddr 模拟 TCP 对端地址.
func doRequest(r *gin.Engine, method, path, remoteAddr, token string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, nil)
	req.RemoteAddr = remoteAddr
	if token != "" {
		req.Header.Set(HeaderToken, token)
	}
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w
}

// TestManagementAPIRequiresToken: 配置了令牌时, 缺少令牌与令牌错误都必须被拒绝.
func TestManagementAPIRequiresToken(t *testing.T) {
	Init("s3cret", nil)
	t.Cleanup(func() { Init("", nil) })
	r := newTestRouter()

	cases := []struct {
		name   string
		token  string
		status int
	}{
		{"missing token", "", http.StatusUnauthorized},
		{"wrong token", "nope", http.StatusUnauthorized},
		{"correct token", "s3cret", http.StatusOK},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			w := doRequest(r, http.MethodPost, "/api/v1/streams/cam-1/stop", "10.0.0.5:1234", tc.token)
			if w.Code != tc.status {
				t.Fatalf("want %d, got %d (%s)", tc.status, w.Code, w.Body.String())
			}
		})
	}
}

// TestManagementAPIRejectsPublicPeer: 公网对端即使持有正确令牌也拒绝.
func TestManagementAPIRejectsPublicPeer(t *testing.T) {
	Init("s3cret", nil)
	t.Cleanup(func() { Init("", nil) })
	r := newTestRouter()

	w := doRequest(r, http.MethodPost, "/api/v1/streams/cam-1/stop", "8.8.8.8:1234", "s3cret")
	if w.Code != http.StatusForbidden {
		t.Fatalf("want 403 for public peer, got %d", w.Code)
	}
}

// TestHealthStaysPublic: /health 不经过鉴权 (运维探活依赖它).
func TestHealthStaysPublic(t *testing.T) {
	Init("s3cret", nil)
	t.Cleanup(func() { Init("", nil) })
	r := newTestRouter()

	w := doRequest(r, http.MethodGet, "/health", "10.0.0.5:1234", "")
	if w.Code != http.StatusOK {
		t.Fatalf("want 200 for /health, got %d", w.Code)
	}
}

// TestPrivateNetworkOnlyWhenNoToken: 未配置令牌时仍限制在私有网段.
func TestPrivateNetworkOnlyWhenNoToken(t *testing.T) {
	Init("", nil)
	r := newTestRouter()

	if w := doRequest(r, http.MethodPost, "/api/v1/streams/cam-1/stop", "10.0.0.5:1234", ""); w.Code != http.StatusOK {
		t.Fatalf("private peer should pass without token, got %d", w.Code)
	}
	if w := doRequest(r, http.MethodPost, "/api/v1/streams/cam-1/stop", "8.8.8.8:1234", ""); w.Code != http.StatusForbidden {
		t.Fatalf("public peer must be rejected, got %d", w.Code)
	}
}

// TestProxiedRequestRequiresTokenWhenNoneConfigured:
// 未配置令牌时, 带反向代理头的请求必须被拒绝.
//
// 原因: 若 Worker 端口被 Web 入口反代 (nginx → 127.0.0.1:9181), 公网客户端
// 看到的 TCP 对端也是 loopback, 只看网段就会把任何人当成可信调用者.
func TestProxiedRequestRequiresTokenWhenNoneConfigured(t *testing.T) {
	Init("", nil)
	t.Cleanup(func() { Init("", nil) })
	r := newTestRouter()

	for _, h := range []string{"X-Forwarded-For", "X-Real-IP", "Forwarded"} {
		req := httptest.NewRequest(http.MethodPost, "/api/v1/streams/cam-1/stop", nil)
		req.RemoteAddr = "127.0.0.1:5555"
		req.Header.Set(h, "203.0.113.9")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != http.StatusUnauthorized {
			t.Fatalf("%s without token: want 401, got %d", h, w.Code)
		}
	}

	// 配置令牌后 (中间件在启动时快照令牌, 因此重建路由), 代理请求带正确令牌即可通过.
	Init("s3cret", nil)
	r = newTestRouter()
	req := httptest.NewRequest(http.MethodPost, "/api/v1/streams/cam-1/stop", nil)
	req.RemoteAddr = "127.0.0.1:5555"
	req.Header.Set("X-Forwarded-For", "203.0.113.9")
	req.Header.Set(HeaderToken, "s3cret")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("proxied request with token: want 200, got %d", w.Code)
	}
}
