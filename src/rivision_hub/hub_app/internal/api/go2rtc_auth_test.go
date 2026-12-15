/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    go2rtc_auth_test.go
 * @Brief     :    Unit tests for /go2rtc playback tokens and nginx auth_request checks.
 *------------------------------------------------------------------------------
 */

package api

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/rivision/rivision_hub/hub_app/internal/conf"
	"github.com/rivision/rivision_hub/hub_app/pkg/worker"
)

func newTokenHandler(secret string) *CameraHandlers {
	cfg := &conf.Config{}
	cfg.Auth.JWTSecret = secret
	return &CameraHandlers{
		cfg:      cfg,
		registry: worker.NewRegistry(worker.Config{MaxWorkers: 8}),
	}
}

// signPayloadForTest 独立重算签名, 用于构造过期/篡改的令牌.
func signPayloadForTest(h *CameraHandlers, payload string) string {
	mac := hmac.New(sha256.New, []byte(h.cfg.Auth.JWTSecret))
	mac.Write([]byte(payload))
	return base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

// TestPlaybackTokenRoundTrip: 令牌应能解析回签发时的 (worker IP, 流 ID).
func TestPlaybackTokenRoundTrip(t *testing.T) {
	h := newTokenHandler("test-secret")
	tok := h.SignPlaybackToken("10.5.90.180", "cam-abc")
	if tok == "" {
		t.Fatal("empty token")
	}
	ip, stream, err := h.verifyPlaybackToken(tok)
	if err != nil {
		t.Fatalf("verify: %v", err)
	}
	// ★ worker IP 自身含 ".", 解析必须从右往左, 否则 IP 会被截断.
	if ip != "10.5.90.180" || stream != "cam-abc" {
		t.Fatalf("got ip=%q stream=%q", ip, stream)
	}
}

// TestPlaybackTokenTampered: 改动签名必须失败.
func TestPlaybackTokenTampered(t *testing.T) {
	h := newTokenHandler("test-secret")
	tok := h.SignPlaybackToken("10.5.90.180", "cam-abc")
	if _, _, err := h.verifyPlaybackToken(tok + "x"); err == nil {
		t.Fatal("tampered signature accepted")
	}
}

// TestPlaybackTokenWrongSecret: 换个密钥签发的令牌必须失败.
func TestPlaybackTokenWrongSecret(t *testing.T) {
	h := newTokenHandler("test-secret")
	tok := h.SignPlaybackToken("10.5.90.180", "cam-abc")
	h.cfg.Auth.JWTSecret = "other-secret"
	if _, _, err := h.verifyPlaybackToken(tok); err == nil {
		t.Fatal("token verified with wrong secret")
	}
}

// TestPlaybackTokenExpired: 过期令牌即使签名正确也必须失败.
func TestPlaybackTokenExpired(t *testing.T) {
	h := newTokenHandler("test-secret")
	past := time.Now().Add(-time.Minute).Unix()
	payload := fmt.Sprintf("g2r1.10.5.90.180.cam-abc.%d", past)
	if _, _, err := h.verifyPlaybackToken(payload + "." + signPayloadForTest(h, payload)); err == nil {
		t.Fatal("expired token accepted")
	}
}

// TestPlaybackTokenNoSecret: 未配置密钥时不签发也不接受.
func TestPlaybackTokenNoSecret(t *testing.T) {
	h := newTokenHandler("")
	if tok := h.SignPlaybackToken("10.5.90.180", "cam-abc"); tok != "" {
		t.Fatalf("expected empty token without secret, got %q", tok)
	}
	if _, _, err := h.verifyPlaybackToken("g2r1.10.5.90.180.cam-abc.1.abc"); err == nil {
		t.Fatal("token accepted without secret")
	}
}

// TestAuthorizeGo2rtcProxy 覆盖 nginx auth_request 子请求的放行/拒绝矩阵.
func TestAuthorizeGo2rtcProxy(t *testing.T) {
	gin.SetMode(gin.TestMode)
	h := newTokenHandler("test-secret")
	// 注册一个 Worker, 这样 IP 白名单校验才会放行 10.5.90.180.
	if err := h.registry.Register(&worker.RegisterRequest{ID: "w-1", Name: "w1", IP: "10.5.90.180"}); err != nil {
		t.Fatalf("register worker: %v", err)
	}
	tok := h.SignPlaybackToken("10.5.90.180", "cam-abc")

	cases := []struct {
		name   string
		uri    string
		g2path string
		ip     string
		remote string
		want   int
	}{
		{"playback ok", "/go2rtc/10_5_90_180/ws?src=cam-abc&token=" + tok, "ws", "10.5.90.180", "127.0.0.1:5555", http.StatusOK},
		{"management path", "/go2rtc/10_5_90_180/api/streams?token=" + tok, "api/streams", "10.5.90.180", "127.0.0.1:5555", http.StatusForbidden},
		{"missing token", "/go2rtc/10_5_90_180/ws?src=cam-abc", "ws", "10.5.90.180", "127.0.0.1:5555", http.StatusForbidden},
		{"ip mismatch", "/go2rtc/10_5_90_181/ws?src=cam-abc&token=" + tok, "ws", "10.5.90.181", "127.0.0.1:5555", http.StatusForbidden},
		{"src mismatch", "/go2rtc/10_5_90_180/ws?src=cam-other&token=" + tok, "ws", "10.5.90.180", "127.0.0.1:5555", http.StatusForbidden},
		{"unknown worker ip", "/go2rtc/10_5_90_199/ws?src=cam-abc&token=" + h.SignPlaybackToken("10.5.90.199", "cam-abc"), "ws", "10.5.90.199", "127.0.0.1:5555", http.StatusForbidden},
		{"non loopback caller", "/go2rtc/10_5_90_180/ws?src=cam-abc&token=" + tok, "ws", "10.5.90.180", "10.0.0.9:5555", http.StatusForbidden},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "/api/v1/internal/go2rtc-auth", nil)
			req.RemoteAddr = tc.remote
			req.Header.Set("X-Original-URI", tc.uri)
			req.Header.Set("X-Go2rtc-Path", tc.g2path)
			req.Header.Set("X-Go2rtc-IP", tc.ip)
			w := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(w)
			c.Request = req
			h.AuthorizeGo2rtcProxy(c)
			if w.Code != tc.want {
				t.Fatalf("want %d, got %d", tc.want, w.Code)
			}
		})
	}
}
