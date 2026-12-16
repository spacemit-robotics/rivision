/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    serviceauth.go
 * @Brief     :    Service-identity guard for the Worker management API.
 *------------------------------------------------------------------------------
 */

// Package serviceauth protects the Worker HTTP API from unauthenticated
// callers on the network, and stamps the same identity on the Worker's
// outbound calls to the Hub.
//
// Threat model: the Worker API port (default 9181) is reachable from the LAN.
// Without a guard, any client that can reach it may stop or delete monitoring
// streams, rewrite rule programs or read alert data. The Hub is the only
// legitimate caller of the management endpoints, so the guard has two layers:
//
//  1. Shared secret: when a token is configured, every request must carry it
//     (Authorization: Bearer <token> or X-Rivision-Service-Token).
//  2. Network scope: the peer must be loopback or a private (RFC1918 / ULA)
//     address. A Worker never belongs on a public address, so public peers are
//     rejected outright even when they somehow hold the token.
//
// The token is the primary control; the network check is defence in depth for
// the case where no token has been provisioned yet.
package serviceauth

import (
	"crypto/subtle"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"sync"

	"github.com/gin-gonic/gin"
)

// HeaderToken is the alternate header accepted in addition to
// "Authorization: Bearer <token>".
const HeaderToken = "X-Rivision-Service-Token"

// EnvToken overrides the configured token.
const EnvToken = "WORKER_SERVICE_TOKEN"

var (
	mu     sync.RWMutex
	token  string
	logger = slog.Default()
)

// Init installs the shared secret (may be empty) and the logger used by the
// middleware. Call once at boot.
func Init(t string, l *slog.Logger) {
	mu.Lock()
	defer mu.Unlock()
	token = strings.TrimSpace(t)
	if l != nil {
		logger = l
	}
}

// Token returns the configured token (may be empty).
func Token() string {
	mu.RLock()
	defer mu.RUnlock()
	return token
}

// isTrustedPeer reports whether ip is loopback or a private/ULA address.
func isTrustedPeer(ip net.IP) bool {
	if ip == nil {
		return false
	}
	return ip.IsLoopback() || ip.IsPrivate()
}

// peerIP extracts the IP from a net/http RemoteAddr ("ip:port").
func peerIP(remoteAddr string) string {
	host, _, err := net.SplitHostPort(remoteAddr)
	if err != nil {
		return remoteAddr
	}
	return host
}

// tokenFromRequest extracts the shared secret from the request headers.
func tokenFromRequest(c *gin.Context) string {
	if v := strings.TrimSpace(c.GetHeader(HeaderToken)); v != "" {
		return v
	}
	auth := c.GetHeader("Authorization")
	parts := strings.SplitN(auth, " ", 2)
	if len(parts) == 2 && strings.EqualFold(parts[0], "bearer") {
		return strings.TrimSpace(parts[1])
	}
	return ""
}

// Require returns a Gin middleware enforcing the rules described in the
// package documentation.
func Require() gin.HandlerFunc {
	mu.RLock()
	want := token
	l := logger
	mu.RUnlock()

	if want == "" {
		l.Warn("worker service token is not configured; management API is restricted to private networks only",
			"remediation", "set WORKER_SERVICE_TOKEN (or worker.service_token) to a shared secret")
	}

	return func(c *gin.Context) {
		// ★ 用 RemoteAddr 而不是 c.ClientIP():
		//   gin 默认信任所有代理 ⇒ ClientIP() 取自可伪造的 X-Forwarded-For,
		//   攻击者可声称自己是 127.0.0.1 绕过网段检查. 这里只看 TCP 对端地址.
		if !isTrustedPeer(net.ParseIP(peerIP(c.Request.RemoteAddr))) {
			c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": "management API is only reachable from a private network"})
			return
		}

		if want != "" {
			if subtle.ConstantTimeCompare([]byte(tokenFromRequest(c)), []byte(want)) != 1 {
				c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": "invalid service token"})
				return
			}
		} else if viaReverseProxy(c.Request) {
			// ★ 未配置令牌时, 只允许"直连". 一旦请求经过反向代理
			//   (带 X-Forwarded-For / X-Real-IP 等头), TCP 对端必然是本机
			//   代理进程, 网段检查就失去意义 ⇒ 必须出示令牌, 否则拒绝.
			//   伪造这些头只会让请求更严格, 不会更宽松.
			c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{
				"error": "service token is required for requests forwarded by a reverse proxy",
				"hint":  "set WORKER_SERVICE_TOKEN (or worker.service_token) to a shared secret",
			})
			return
		}

		c.Next()
	}
}

// viaReverseProxy reports whether r carries headers that an HTTP reverse proxy
// adds.
func viaReverseProxy(r *http.Request) bool {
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

// Apply stamps the service identity on an outbound request (Worker -> Hub).
// Safe to call on every request; it is a no-op when no token is configured.
func Apply(req *http.Request) {
	if req == nil {
		return
	}
	if t := Token(); t != "" {
		req.Header.Set(HeaderToken, t)
	}
}
