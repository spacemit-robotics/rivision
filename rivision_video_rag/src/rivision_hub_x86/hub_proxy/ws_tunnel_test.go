// =============================================================================
// WebSocket 隧道回归测试 (P2: 缓冲读取器丢字节)
//
// 场景: 后端在 101 响应后**紧接着**发送首个 WebSocket 帧, 客户端也在握手后
// 立即发送一帧. http.ReadResponse(backendBuf) / Hijack 返回的 clientBuf 都可能
// 已经预读了这些字节; 若双向 copy 直接读裸连接, 这些字节会被丢弃.
// =============================================================================

package main

import (
	"bufio"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"
)

// TestWSTunnelKeepsBufferedFrames: 101 之后紧跟的首帧必须原样转发, 双向都要.
func TestWSTunnelKeepsBufferedFrames(t *testing.T) {
	// ---- 假后端: 一个 101 响应 + 紧随其后的 "server-first" 帧 ----
	backendLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen backend: %v", err)
	}
	defer backendLn.Close()

	gotFromClient := make(chan string, 1)
	go func() {
		conn, err := backendLn.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		br := bufio.NewReader(conn)
		// 读完 upgrade 请求头.
		if _, err := http.ReadRequest(br); err != nil {
			return
		}
		// 一次性写出 101 + 首帧, 让代理的 bufio 预读到帧数据.
		conn.Write([]byte("HTTP/1.1 101 Switching Protocols\r\n" +
			"Upgrade: websocket\r\nConnection: Upgrade\r\n\r\n" +
			"server-first-frame"))
		buf := make([]byte, 32)
		n, _ := conn.Read(buf)
		gotFromClient <- string(buf[:n])
	}()

	// ---- 启动被测代理 ----
	target, _ := url.Parse("ws://" + backendLn.Addr().String())
	srv := httptest.NewServer(wsProxyHandler(target))
	defer srv.Close()

	// ---- 客户端: 握手后立刻写一帧, 并读取后端首帧 ----
	conn, err := net.Dial("tcp", srv.Listener.Addr().String())
	if err != nil {
		t.Fatalf("dial proxy: %v", err)
	}
	defer conn.Close()
	req := "GET /ws/test HTTP/1.1\r\nHost: " + srv.Listener.Addr().String() +
		"\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n\r\n"
	if _, err := conn.Write([]byte(req)); err != nil {
		t.Fatalf("write upgrade: %v", err)
	}

	br := bufio.NewReader(conn)
	resp, err := http.ReadResponse(br, nil)
	if err != nil {
		t.Fatalf("read upgrade response: %v", err)
	}
	if resp.StatusCode != http.StatusSwitchingProtocols {
		t.Fatalf("want 101, got %d", resp.StatusCode)
	}

	// 握手完成后立即发送客户端首帧.
	if _, err := conn.Write([]byte("client-first-frame")); err != nil {
		t.Fatalf("write client frame: %v", err)
	}

	// 读后端首帧: 必须完整收到 (不能因缓冲区被绕过而丢).
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	buf := make([]byte, len("server-first-frame"))
	if _, err := io.ReadFull(br, buf); err != nil {
		t.Fatalf("read server-first frame: %v", err)
	}
	if string(buf) != "server-first-frame" {
		t.Fatalf("got %q", string(buf))
	}

	// 后端也应收到客户端的首帧.
	select {
	case got := <-gotFromClient:
		if got != "client-first-frame" {
			t.Fatalf("backend got %q", got)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("backend did not receive client frame")
	}
}
