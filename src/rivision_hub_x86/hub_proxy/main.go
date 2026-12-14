// =============================================================================
// rivision_hub Go reverse proxy (port 8280)
//
// Replaces nginx when apt install nginx is unavailable.
//
// Routes:
//   /api/*            -> http://127.0.0.1:9280/api/*     (hub_app REST API)
//   /ws/*             -> ws://127.0.0.1:9280/ws/*       (hub_app WebSocket)
//   /go2rtc/<ip>/...  -> http://<ip>:1984/...           (worker go2rtc)
//
// Build:
//   CGO_ENABLED=0 go build -ldflags "-s -w" -o hub_proxy ./cmd/hub_proxy
// =============================================================================

package main

import (
	"bufio"
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/tls"
	"encoding/base64"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// =============================================================================
// 编译期配置（可通过 flag 或环境变量覆盖）
// =============================================================================

var (
	listenAddr   = flag.String("listen", ":8280", "Listen address")
	hubAppURLStr = flag.String("hub", "http://127.0.0.1:9280", "hub_app base URL")
	hubWSURLStr  = flag.String("hub-ws", "ws://127.0.0.1:9280", "hub_app WebSocket base URL")
	webRoot      = flag.String("web", "/opt/rivision/rivision-hub/web", "Static web root (SPA fallback to index.html); empty to disable")
	logStdout    = flag.Bool("log", true, "Log to stdout")
	// jwtSecret 与 hub_app 共用同一密钥 (HS256), 用于校验 /go2rtc 的播放令牌.
	jwtSecret = flag.String("jwt-secret", os.Getenv("RIVISION_HUB_JWT_SECRET"),
		"HS256 secret shared with hub_app (defaults to RIVISION_HUB_JWT_SECRET)")
	jwtSecretFile = flag.String("jwt-secret-file", "./data/jwt_secret",
		"File holding the HS256 secret when -jwt-secret is empty")
	// go2rtcRequireAuth=false 仅用于兼容旧部署, 默认必须鉴权.
	go2rtcRequireAuth = flag.Bool("go2rtc-auth", true,
		"Require a signed playback token on /go2rtc/ (disable only for trusted networks)")
)

// =============================================================================
// WebSocket 反向代理
// =============================================================================
//
// BUG-FIX: 原 /ws/ 走 httputil.ReverseProxy, 但 stdlib http.Client 不支持
// "ws://" scheme, 会返回 502 "unsupported protocol scheme \"ws\""。
// 这里对 /ws/* 单独处理：检测 Upgrade 头 → Hijack → dial 后端 → 双向 copy。
//
// =============================================================================

func wsProxyHandler(target *url.URL) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()

		// 1. 确认是 WebSocket upgrade 请求
		if !isWebSocketUpgrade(r) {
			http.Error(w, "expected WebSocket upgrade", http.StatusUpgradeRequired)
			accessLog(r, http.StatusUpgradeRequired, start)
			return
		}

		// 2. Hijack 客户端连接
		hj, ok := w.(http.Hijacker)
		if !ok {
			http.Error(w, "hijacking not supported", http.StatusInternalServerError)
			accessLog(r, http.StatusInternalServerError, start)
			return
		}
		clientConn, clientBuf, err := hj.Hijack()
		if err != nil {
			log.Printf("[ws] hijack failed: %v", err)
			http.Error(w, err.Error(), http.StatusInternalServerError)
			accessLog(r, http.StatusInternalServerError, start)
			return
		}
		defer clientConn.Close()

		// 3. Dial 后端 WS（保留 target 的 host，path 用原请求 path）
		backendURL := *target
		backendURL.Path = singleJoiningSlash(target.Path, r.URL.Path)
		backendURL.RawQuery = r.URL.RawQuery

		// httpURL := *target; httpURL.Path = ...; httpURL.Scheme = "http" 后转 ws
		// 直接用 net.Dial 后手动写 HTTP upgrade 请求
		backendHost := backendURL.Host
		if !strings.Contains(backendHost, ":") {
			if backendURL.Scheme == "wss" || backendURL.Scheme == "https" {
				backendHost += ":443"
			} else {
				backendHost += ":80"
			}
		}

		var backendConn net.Conn
		if backendURL.Scheme == "wss" || backendURL.Scheme == "https" {
			backendConn, err = tls.Dial("tcp", backendHost, &tls.Config{MinVersion: tls.VersionTLS12})
		} else {
			backendConn, err = net.Dial("tcp", backendHost)
		}
		if err != nil {
			log.Printf("[ws] dial backend %s failed: %v", backendHost, err)
			// 直接回 502 给客户端
			clientBuf.WriteString("HTTP/1.1 502 Bad Gateway\r\nContent-Length: 0\r\nConnection: close\r\n\r\n")
			clientBuf.Flush()
			accessLog(r, http.StatusBadGateway, start)
			return
		}
		defer backendConn.Close()
		backendBuf := bufio.NewReader(backendConn)

		// 4. 写 upgrade 请求到后端（透传客户端 header，但 host 用后端的）
		backendPath := backendURL.Path
		if backendPath == "" {
			backendPath = "/"
		}
		if err := r.Write(backendConn); err != nil {
			log.Printf("[ws] write upgrade to backend failed: %v", err)
			accessLog(r, http.StatusBadGateway, start)
			return
		}

		// 5. 读后端 101 response 透传给客户端
		resp, err := http.ReadResponse(backendBuf, r)
		if err != nil {
			log.Printf("[ws] read backend upgrade response failed: %v", err)
			clientBuf.WriteString("HTTP/1.1 502 Bad Gateway\r\nContent-Length: 0\r\nConnection: close\r\n\r\n")
			clientBuf.Flush()
			accessLog(r, http.StatusBadGateway, start)
			return
		}
		if err := resp.Write(clientConn); err != nil {
			log.Printf("[ws] write upgrade to client failed: %v", err)
			accessLog(r, http.StatusBadGateway, start)
			return
		}
		if resp.StatusCode != http.StatusSwitchingProtocols {
			log.Printf("[ws] backend upgrade failed: %s", resp.Status)
			accessLog(r, resp.StatusCode, start)
			return
		}

		accessLog(r, http.StatusSwitchingProtocols, start)
		log.Printf("[ws] %s %s -> %s (connected)", r.RemoteAddr, r.URL.RequestURI(), backendHost+backendPath)

		// 6. 双向 copy（任一方向断开则结束）
		//
		// ★ P2: 必须走各自的 bufio.Reader, 不能直接读裸连接.
		//
		//	http.ReadResponse(backendBuf, ...) 可能已经预读了 101 之后的
		//	首个 WebSocket 帧; hijack 返回的 clientBuf 同样可能已缓冲了
		//	客户端的数据. 直接 io.Copy(conn) 会丢掉这些字节, 表现为
		//	首条消息丢失或帧解析失败.
		done := make(chan struct{}, 2)
		go func() {
			// 客户端 → 后端: 先冲掉 clientBuf 里已缓冲的数据.
			io.Copy(backendConn, clientBuf)
			done <- struct{}{}
		}()
		go func() {
			// 后端 → 客户端: 使用 backendBuf (保留已预读的帧).
			io.Copy(clientConn, backendBuf)
			done <- struct{}{}
		}()
		<-done
	})
}

func isWebSocketUpgrade(r *http.Request) bool {
	if !strings.EqualFold(r.Header.Get("Upgrade"), "websocket") {
		return false
	}
	conn := r.Header.Get("Connection")
	// 允许 "Connection: Upgrade" 或 "keep-alive, Upgrade"
	for _, part := range strings.Split(conn, ",") {
		if strings.EqualFold(strings.TrimSpace(part), "upgrade") {
			return true
		}
	}
	return false
}

// tlsDial 旧占位，已改为直接用 tls.Dial（保留符号以兼容未来扩展）
var _ = tlsDialImpl

func tlsDialImpl(network, addr string) (net.Conn, error) {
	return tls.Dial(network, addr, &tls.Config{
		MinVersion: tls.VersionTLS12,
	})
}

// =============================================================================
// go2rtc 路由正则
// 匹配 /go2rtc/10_5_90_180/ws?src=cam-xxx
//       /go2rtc/10_5_90_180/api/stream.mp4?src=cam-xxx
// =============================================================================

var go2rtcRe = regexp.MustCompile(
	`^/go2rtc/(\d+)_(\d+)_(\d+)_(\d+)/([^?]*)(\?.*)?$`,
)

// =============================================================================
// 日志辅助
// =============================================================================

func accessLog(r *http.Request, status int, start time.Time) {
	if !*logStdout {
		return
	}
	log.Printf("%s %s %s %d %s",
		r.RemoteAddr,
		r.Method,
		r.URL.RequestURI(),
		status,
		time.Since(start),
	)
}

// =============================================================================
// 通用代理 handler
// =============================================================================

type proxyHandler struct {
	target    *url.URL
	transport *http.Transport
}

func newProxyHandler(target *url.URL) http.Handler {
	p := &proxyHandler{
		target: target,
		transport: &http.Transport{
			MaxIdleConns:        200,
			MaxIdleConnsPerHost: 50,
			IdleConnTimeout:     90 * time.Second,
			// 24h read timeout (video long-lived connection)
			ResponseHeaderTimeout: 24 * time.Hour,
		},
	}
	rp := &httputil.ReverseProxy{
		Director:  p.directorFunc,
		Transport: p.transport,
		// BUG-FIX (2026-10-09): hub_app 的 hubExternalBase() 会砍掉 host 中的端口，
		// 导致 ws_url / http_fmp4_url 等 URL 缺端口（例如返回
		// "http://10.5.90.125/go2rtc/10_5_90_158/ws?src=..."）。
		// 浏览器用这个 URL 会去连 80 端口（无人监听），然后报 CORS。
		//
		// 这里在 hub_proxy 出口把所有这种 URL 改写：
		//   1. 加回端口：     http://{host}/go2rtc/... -> http://{host}:{port}/go2rtc/...
		//   2. WS 改协议：    http://{host}:{port}/go2rtc/.../ws?... -> ws://{host}:{port}/go2rtc/.../ws?...
		//
		// 只针对摄像头 stream 接口的 JSON 响应做改写，避免影响其他 API。
		ModifyResponse: func(resp *http.Response) error {
			rewriteStreamURLsInResponse(resp)
			return nil
		},
	}
	return rp
}

// streamURLRewriteRe 匹配 hub_app 返回的 "http://{host}/go2rtc/{ip}/{path}?{query}" 格式。
// 注: 端口号缺失, scheme 是 http (即使是 WS URL 也错)
var streamURLRewriteRe = regexp.MustCompile(`http://([0-9.]+|[\w.\-]+)(:[0-9]+)?/go2rtc/`)

// extractHostPort 把 listen 地址 (例如 ":8280" 或 "10.5.90.125:8280") 转成
// "host:port" 形式, 用于补到 hub_app 返回的 URL 中。
func extractHostPort(addr string) string {
	host, port := "", ""
	if strings.HasPrefix(addr, ":") {
		port = strings.TrimPrefix(addr, ":")
	} else {
		// 用 net.SplitHostPort 解析
		h, p, err := net.SplitHostPort(addr)
		if err == nil {
			return h + ":" + p
		}
		// 没端口, 只有 host
		host = addr
	}
	// 兜底
	if port == "" {
		port = "80"
	}
	if host == "" {
		host = "127.0.0.1"
	}
	return host + ":" + port
}

// rewriteStreamURLsInResponse 修改 hub_app 返回的摄像头流 URL:
//   - 加上 hub_proxy 监听的端口 (修复 hubExternalBase 砍端口的 bug)
//   - 把 ws URL 的 scheme 从 http 改为 ws (修复 hub_app composeStreamURLs 用错 scheme 的 bug)
func rewriteStreamURLsInResponse(resp *http.Response) {
	if resp == nil || resp.Request == nil {
		return
	}
	// 只对摄像头流接口 (GET /api/v1/cameras/{id}/stream) 改写
	reqPath := resp.Request.URL.Path
	if !strings.Contains(reqPath, "/cameras/") || !strings.HasSuffix(reqPath, "/stream") {
		return
	}
	// 只处理 JSON 响应
	ct := resp.Header.Get("Content-Type")
	if !strings.Contains(ct, "application/json") {
		return
	}
	// 拿浏览器原始访问的 host (用于补端口和 ws scheme)
	// resp.Request.Host 是浏览器原始的 Host 头 ("10.5.90.125:8280"),
	// 不会被 ReverseProxy.Director 改写.
	originalHost := resp.Request.Host
	if originalHost == "" {
		// 兜底: 用 hub_proxy 自己的 listen 地址
		originalHost = extractHostPort(*listenAddr)
	}

	// 读取 body
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return
	}
	resp.Body.Close()

	// 改写: 把所有 "http://{anyhost}/go2rtc/..." 改为 "http://{originalHost}/go2rtc/..."
	// (只加端口, 不改 scheme — 让 ws URL 仍是 http://, 因为:
	//   1. WebSocket 构造函数接受 http:// (浏览器内部升 ws://)
	//   2. fetch() health check 用同 URL 时需要 http:// scheme
	//   3. nginx 部署的等价行为就是返回 http:// URL, 浏览器用同 URL 既当 ws 又当 http fetch
	//   这是 web spec 允许的: https://developer.mozilla.org/en-US/docs/Web/API/WebSocket/WebSocket
	//   "The URL must use one of the following schemes: ws, wss, http, or https")
	rewritten := streamURLRewriteRe.ReplaceAllFunc(body, func(match []byte) []byte {
		// match 形如 "http://10.5.90.125/go2rtc/"
		s := string(match)
		// 提取 host (去掉 "http://" 和 "/go2rtc/")
		rest := s[len("http://"):]
		end := strings.Index(rest, "/go2rtc/")
		host := rest[:end]
		// 如果 host 没有端口, 加上 hub_proxy 自己的端口
		if !strings.Contains(host, ":") {
			host = originalHost
		}
		return []byte("http://" + host + "/go2rtc/")
	})

	// 重新放回 body
	resp.Body = io.NopCloser(bytes.NewReader(rewritten))
	// 关键: 改 Content-Length
	resp.Header.Set("Content-Length", strconv.Itoa(len(rewritten)))
	resp.ContentLength = int64(len(rewritten))
}

func (p *proxyHandler) directorFunc(r *http.Request) {
	// 保留原 path，只改 host/scheme
	r.URL.Scheme = p.target.Scheme
	r.URL.Host = p.target.Host
	if p.target.Path != "" && p.target.Path != "/" {
		r.URL.Path = singleJoiningSlash(p.target.Path, r.URL.Path)
	}
	// 标准头
	if r.Header.Get("X-Forwarded-For") == "" {
		r.Header.Set("X-Forwarded-For", r.RemoteAddr)
	}
	if r.Header.Get("X-Real-IP") == "" {
		// 从 RemoteAddr 提取 IP
		if idx := strings.LastIndex(r.RemoteAddr, ":"); idx > 0 {
			r.Header.Set("X-Real-IP", r.RemoteAddr[:idx])
		} else {
			r.Header.Set("X-Real-IP", r.RemoteAddr)
		}
	}
	if r.Header.Get("X-Forwarded-Proto") == "" {
		if r.TLS != nil {
			r.Header.Set("X-Forwarded-Proto", "https")
		} else {
			r.Header.Set("X-Forwarded-Proto", "http")
		}
	}
}

func singleJoiningSlash(a, b string) string {
	aslash := strings.HasSuffix(a, "/")
	bslash := strings.HasPrefix(b, "/")
	switch {
	case aslash && bslash:
		return a + b[1:]
	case !aslash && !bslash:
		return a + "/" + b
	}
	return a + b
}

// =============================================================================
// go2rtc 动态代理
// =============================================================================

type go2rtcHandler struct {
	transport *http.Transport
}

func newGo2rtcHandler() *go2rtcHandler {
	return &go2rtcHandler{
		transport: &http.Transport{
			MaxIdleConns:        200,
			MaxIdleConnsPerHost: 50,
			IdleConnTimeout:     90 * time.Second,
			// 24h read timeout (video long-lived connection)
			ResponseHeaderTimeout: 24 * time.Hour,
		},
	}
}

func (g *go2rtcHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	m := go2rtcRe.FindStringSubmatch(r.URL.Path)
	if m == nil {
		http.Error(w, "invalid go2rtc path: "+r.URL.Path, http.StatusBadRequest)
		accessLog(r, http.StatusBadRequest, start)
		return
	}

	ip1, ip2, ip3, ip4 := m[1], m[2], m[3], m[4]
	g2path := m[5]
	// m[6] 是 query，已包含在 r.URL.RawQuery

	targetIP := strings.Join([]string{ip1, ip2, ip3, ip4}, ".")

	// go2rtc v1.9.x WS 端点: /ws -> /api/ws
	if g2path == "ws" {
		g2path = "api/ws"
	}

	// ★ 访问控制 (P1):
	//
	//	修复前: 任何能访问 Hub 的客户端都可以把任意 IPv4 填进路径,
	//	hub_proxy 会带着 Hub 的网络权限去访问 <ip>:1984, 既是 SSRF,
	//	也把 go2rtc 的管理接口 (配置/重启流) 一并暴露.
	//
	//	修复后:
	//	  1. 必须携带 hub_app 签发的短期播放令牌 (绑定 worker IP + 流 ID);
	//	  2. 上游 IP 必须与令牌中的 worker IP 一致 (不能自由指定);
	//	  3. 只允许播放类方法与路径, 管理接口一律拒绝.
	if err := authorizeGo2rtc(r, targetIP, g2path); err != nil {
		log.Printf("[go2rtc] denied %s: %v", r.URL.RequestURI(), err)
		http.Error(w, "forbidden: "+err.Error(), http.StatusForbidden)
		accessLog(r, http.StatusForbidden, start)
		return
	}

	target := &url.URL{
		Scheme:   "http",
		Host:     targetIP + ":1984",
		Path:     "/" + g2path,
		RawQuery: r.URL.RawQuery,
	}

	// 打印调试
	log.Printf("[go2rtc] %s -> %s", r.URL.RequestURI(), target.String())

	// CORS preflight：浏览器在发跨域 POST/PUT 之前会先发 OPTIONS
	// 我们直接返回 204 + CORS 头，不转发到 go2rtc
	if r.Method == http.MethodOptions {
		setCORSHeaders(w, r)
		w.WriteHeader(http.StatusNoContent)
		accessLog(r, http.StatusNoContent, start)
		return
	}

	// 复制请求
	outReq := r.Clone(r.Context())
	outReq.URL = target
	if outReq.Header.Get("X-Forwarded-For") == "" {
		outReq.Header.Set("X-Forwarded-For", r.RemoteAddr)
	}

	// 透传 WebSocket 头（httputil.ReverseProxy 自动处理 Upgrade）

	// 自定义 transport：在 RoundTrip 前强制覆盖 Host 头
	// BUG-FIX: go2rtc 1.9.x 检查 Host + Origin 同源策略：
	//   - 接受条件: Host == Origin (即 "http://{host}:{port}" 一致)
	//   - 拒绝条件: Host != Origin 或 Origin 是其他主机 (跨域 WS)
	// hub_proxy 转发时把 Host 改成 127.0.0.1:1984，Origin 也必须改成 "http://127.0.0.1:1984"，
	// 让 go2rtc 以为是同源连接，绕过 403 Forbidden。
	wrappedTransport := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		req.Host = "127.0.0.1:1984"
		if origin := req.Header.Get("Origin"); origin != "" {
			// 浏览器跨域时 Origin 是 "http://10.5.90.125:8280",
			// 我们改成 "http://127.0.0.1:1984" 让 go2rtc 认为是同源
			req.Header.Set("Origin", "http://127.0.0.1:1984")
		}
		return g.transport.RoundTrip(req)
	})

	rp := &httputil.ReverseProxy{
		Director: func(req *http.Request) {
			req.URL = target
		},
		Transport: wrappedTransport,
		// 关闭响应缓冲，允许流式传输
		FlushInterval: -1,
		// BUG-FIX: go2rtc 自身不带 CORS 头，浏览器会拒绝跨域读 mp4 响应。
		// 在 ModifyResponse 里给所有响应（包括 4xx/5xx）注入 CORS 头。
		ModifyResponse: func(resp *http.Response) error {
			setCORSHeadersOnResponse(resp, r)
			return nil
		},
	}

	rp.ServeHTTP(w, outReq)
	accessLog(r, http.StatusOK, start)
}

// =============================================================================
// /go2rtc 访问控制
// =============================================================================

// go2rtcPlayTokenPrefix 是播放令牌 payload 的前缀, 防止其它签名的字符串被复用.
const go2rtcPlayTokenPrefix = "g2r1"

// go2rtcSecret 返回用于校验播放令牌的 HS256 密钥.
//
// 与 hub_app 使用同一份密钥 (环境变量或 data/jwt_secret).
func go2rtcSecret() []byte {
	if *jwtSecret != "" {
		return []byte(*jwtSecret)
	}
	if b, err := os.ReadFile(*jwtSecretFile); err == nil {
		if s := strings.TrimSpace(string(b)); s != "" {
			return []byte(s)
		}
	}
	return nil
}

// signGo2rtcPayload 计算 payload 的 HMAC-SHA256 (base64url, 无填充).
func signGo2rtcPayload(payload string, secret []byte) string {
	mac := hmac.New(sha256.New, secret)
	mac.Write([]byte(payload))
	return base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

// allowedGo2rtcPath 判断该路径是否属于"仅播放"白名单.
//
// go2rtc 的管理接口 (/api/config, /api/streams, /api/restart ...) 一律拒绝:
// 这些接口可以增删流、改配置, 不应通过 Hub 代理对外开放.
func allowedGo2rtcPath(p string) bool {
	switch p {
	case "api/ws", "api/stream.mp4", "api/stream.flv",
		"api/stream.m3u8", "api/stream.mjpeg", "api/frame.mp4":
		return true
	}
	return false
}

// authorizeGo2rtc 校验播放令牌并确认上游 IP 与令牌一致.
//
// 令牌格式: <token> 查询参数, 内容 "g2r1.<worker_ip>.<stream_id>.<exp>.<sig>",
// 其中 sig = base64url(HMAC-SHA256(secret, "g2r1.<worker_ip>.<stream_id>.<exp>")).
func authorizeGo2rtc(r *http.Request, targetIP, g2path string) error {
	if !*go2rtcRequireAuth {
		return nil
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		return fmt.Errorf("method %s not allowed", r.Method)
	}
	if !allowedGo2rtcPath(g2path) {
		return fmt.Errorf("path %q not in playback whitelist", g2path)
	}

	token := r.URL.Query().Get("token")
	if token == "" {
		return fmt.Errorf("missing token")
	}
	// ★ 从右往左解析: worker IP 本身含 ".", 不能简单按 "." 全切.
	//   格式 <prefix>.<ip>.<stream>.<exp>.<sig> ⇒ 末尾四段固定, 其余是 IP.
	dot := strings.LastIndex(token, ".")
	if dot < 0 {
		return fmt.Errorf("malformed token")
	}
	sig, rest := token[dot+1:], token[:dot]
	dot = strings.LastIndex(rest, ".")
	if dot < 0 {
		return fmt.Errorf("malformed token")
	}
	expStr, rest := rest[dot+1:], rest[:dot]
	dot = strings.LastIndex(rest, ".")
	if dot < 0 {
		return fmt.Errorf("malformed token")
	}
	streamID, rest := rest[dot+1:], rest[:dot]
	dot = strings.Index(rest, ".")
	if dot < 0 || rest[:dot] != go2rtcPlayTokenPrefix {
		return fmt.Errorf("malformed token")
	}
	workerIP := rest[dot+1:]
	if workerIP == "" || streamID == "" {
		return fmt.Errorf("malformed token")
	}

	secret := go2rtcSecret()
	if len(secret) == 0 {
		return fmt.Errorf("proxy has no JWT secret configured")
	}
	payload := rest + "." + streamID + "." + expStr
	if !hmac.Equal([]byte(sig), []byte(signGo2rtcPayload(payload, secret))) {
		return fmt.Errorf("bad signature")
	}

	exp, err := strconv.ParseInt(expStr, 10, 64)
	if err != nil {
		return fmt.Errorf("bad expiry")
	}
	if time.Now().Unix() > exp {
		return fmt.Errorf("token expired")
	}
	if workerIP != targetIP {
		return fmt.Errorf("token is for worker %s, not %s", workerIP, targetIP)
	}
	// src 必须与令牌绑定的流一致, 否则令牌可被复用到同 worker 的其它流.
	if src := r.URL.Query().Get("src"); src != "" && src != streamID {
		return fmt.Errorf("token is for stream %s, not %s", streamID, src)
	}
	return nil
}

// =============================================================================
// CORS 辅助：go2rtc 不发 CORS 头，浏览器跨域会 block，
// 这里统一在 hub_proxy 出口补齐 Access-Control-Allow-* 头。
// =============================================================================

func setCORSHeaders(w http.ResponseWriter, r *http.Request) {
	origin := r.Header.Get("Origin")
	if origin == "" {
		// 非浏览器请求（同源脚本等）不需要 CORS 头
		return
	}
	h := w.Header()
	h.Set("Access-Control-Allow-Origin", origin)
	h.Set("Vary", "Origin")
	h.Set("Access-Control-Allow-Credentials", "true")
	h.Set("Access-Control-Allow-Methods", "GET, POST, PUT, DELETE, OPTIONS, HEAD")
	h.Set("Access-Control-Allow-Headers", "Origin, Content-Type, Accept, Authorization, X-Requested-With, Range")
	h.Set("Access-Control-Expose-Headers", "Content-Length, Content-Range, Content-Type, Accept-Ranges")
	h.Set("Access-Control-Max-Age", "86400")
}

func setCORSHeadersOnResponse(resp *http.Response, r *http.Request) {
	origin := r.Header.Get("Origin")
	if origin == "" {
		return
	}
	h := resp.Header
	if h.Get("Access-Control-Allow-Origin") == "" {
		h.Set("Access-Control-Allow-Origin", origin)
	}
	if h.Get("Vary") == "" {
		h.Set("Vary", "Origin")
	}
	if h.Get("Access-Control-Allow-Credentials") == "" {
		h.Set("Access-Control-Allow-Credentials", "true")
	}
	if h.Get("Access-Control-Expose-Headers") == "" {
		h.Set("Access-Control-Expose-Headers", "Content-Length, Content-Range, Content-Type, Accept-Ranges")
	}
}

// =============================================================================
// 主入口
// =============================================================================

func main() {
	flag.Parse()

	hubAppURL, err := url.Parse(*hubAppURLStr)
	if err != nil {
		log.Fatalf("invalid hub URL: %v", err)
	}

	mux := http.NewServeMux()

	// /api/* -> hub_app
	mux.Handle("/api/", newProxyHandler(hubAppURL))

	// /ws/* -> hub_app WebSocket
	// BUG-FIX: 不能用 newProxyHandler, 因为 stdlib http.Client 不支持 ws:// scheme
	// (返回 502 "unsupported protocol scheme \"ws\"")。改用 wsProxyHandler。
	hubWSURL, err := url.Parse(*hubWSURLStr)
	if err != nil {
		log.Fatalf("invalid hub-ws URL: %v", err)
	}
	mux.Handle("/ws/", wsProxyHandler(hubWSURL))

	// /go2rtc/... -> worker go2rtc
	mux.Handle("/go2rtc/", newGo2rtcHandler())

	// 根路径：健康检查
	mux.HandleFunc("/health", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"status":"ok","service":"hub_proxy","listen":"` + *listenAddr + `"}`))
	})

	// 默认 handler：静态文件 + SPA fallback
	//
	// 浏览器访问 / 时返回 web root 的 index.html。
	// 对于 SPA，所有不存在的路径（且不是 /api、/ws、/go2rtc）fallback 到 index.html。
	// 设置了 -web='' 时，保留旧的"只返回 text/plain"行为，便于纯 API 模式部署。
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if *webRoot == "" {
			if r.URL.Path == "/" {
				w.Header().Set("Content-Type", "text/plain")
				w.Write([]byte("rivision_hub proxy on " + *listenAddr + "\n"))
				return
			}
			http.NotFound(w, r)
			return
		}

		// 安全：禁止 path 越出 webRoot
		cleanPath := filepath.Clean(r.URL.Path)
		if cleanPath == "." {
			cleanPath = "/"
		}
		fsPath := filepath.Join(*webRoot, cleanPath)

		// 如果请求路径是一个真实存在的文件（且不是目录），直接 serve
		if info, err := os.Stat(fsPath); err == nil && !info.IsDir() {
			http.ServeFile(w, r, fsPath)
			return
		}

		// 否则：尝试按目录索引（fsPath/index.html），例如 /assets -> /assets/index.html
		if strings.HasSuffix(cleanPath, "/") {
			idx := filepath.Join(fsPath, "index.html")
			if _, err := os.Stat(idx); err == nil {
				http.ServeFile(w, r, idx)
				return
			}
		}

		// SPA fallback：返回根 index.html
		rootIdx := filepath.Join(*webRoot, "index.html")
		if _, err := os.Stat(rootIdx); err == nil {
			// 把请求路径回填到 /index.html，避免相对路径错乱
			http.ServeFile(w, r, rootIdx)
			return
		}

		// web 根没配 index.html，fallback 到旧行为
		if r.URL.Path == "/" {
			w.Header().Set("Content-Type", "text/plain")
			w.Write([]byte("rivision_hub proxy on " + *listenAddr + " (no web root)\n"))
			return
		}
		http.NotFound(w, r)
	})

	// 包装 access log
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		sw := &statusRecorder{ResponseWriter: w, status: 200}
		mux.ServeHTTP(sw, r)
		accessLog(r, sw.status, start)
	})

	srv := &http.Server{
		Addr:              *listenAddr,
		Handler:           handler,
		ReadHeaderTimeout: 10 * time.Second,
		// 24h read/write timeout (for video long-lived connections)
		ReadTimeout:  24 * time.Hour,
		WriteTimeout: 24 * time.Hour,
		// IdleTimeout
		IdleTimeout: 120 * time.Second,
	}

	log.Printf("========================================")
	log.Printf("  rivision_hub proxy starting")
	log.Printf("  listen   : %s", *listenAddr)
	log.Printf("  hub_app  : %s", *hubAppURLStr)
	log.Printf("  hub_ws   : %s", *hubWSURLStr)
	log.Printf("  go2rtc   : dynamic /go2rtc/<ip>/...")
	log.Printf("  web_root : %s", *webRoot)
	log.Printf("========================================")

	if err := srv.ListenAndServe(); err != nil {
		log.Printf("server stopped: %v", err)
		os.Exit(1)
	}
}

// =============================================================================
// 工具：statusRecorder
// =============================================================================

type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (s *statusRecorder) WriteHeader(code int) {
	s.status = code
	s.ResponseWriter.WriteHeader(code)
}

func (s *statusRecorder) Write(b []byte) (int, error) {
	return s.ResponseWriter.Write(b)
}

// Hijack 支持 WebSocket
func (s *statusRecorder) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	if hj, ok := s.ResponseWriter.(http.Hijacker); ok {
		return hj.Hijack()
	}
	return nil, nil, http.ErrNotSupported
}

// Unwrap 让 http.ResponseController (及 httputil.ReverseProxy 的
// 定时刷新逻辑) 能拿到底层 ResponseWriter.
//
// ★ 为什么必须有: ReverseProxy 在 FlushInterval > 0 时会通过
// http.NewResponseController(rw).Flush() 主动刷缓冲. 若最外层被
// statusRecorder 包住且不透明, 类型断言失败 ⇒ 刷新静默失效,
// SSE 对话输出、fMP4 视频分片都会在 HTTP 缓冲里滞留,
// 表现为对话延迟、首帧等待、播放卡顿.
func (s *statusRecorder) Unwrap() http.ResponseWriter {
	return s.ResponseWriter
}

// Flush 显式透传 (Unwrap 已足够, 这里保留以兼容直接类型断言的调用方).
func (s *statusRecorder) Flush() {
	if f, ok := s.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

// roundTripperFunc 让 func 作为 http.RoundTripper
type roundTripperFunc func(*http.Request) (*http.Response, error)

func (f roundTripperFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}
