/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    server_test.go
 * @Brief     :    Unit tests for the GB28181 SIP server: OPTIONS liveness
 *                 probe and REGISTER device bookkeeping.
 *------------------------------------------------------------------------------
 */

package gbs

import (
	"fmt"
	"net"
	"strings"
	"testing"
	"time"
)

// sipRequest 构造一条最小 SIP 请求.
func sipRequest(method, body string) string {
	return method + " sip:34020000002000000001@127.0.0.1 SIP/2.0\r\n" +
		"Via: SIP/2.0/UDP 127.0.0.1:5060;rport;branch=z9hG4bK-test\r\n" +
		"From: <sip:34020000001320000001@3402000000>;tag=test\r\n" +
		"To: <sip:34020000001320000001@3402000000>\r\n" +
		"Call-ID: test-call-id\r\n" +
		"CSeq: 1 " + method + "\r\n" +
		"Content-Length: " + fmt.Sprint(len(body)) + "\r\n\r\n" + body
}

// newTestServer 启动一个监听随机端口的 SIP 服务.
func newTestServer(t *testing.T) (*Server, *net.UDPConn) {
	t.Helper()
	// 先占一个空闲端口, 再交给服务监听, 避免测试间端口冲突.
	probe, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatalf("probe listen: %v", err)
	}
	port := probe.LocalAddr().(*net.UDPAddr).Port
	probe.Close()

	cfg := &Config{Port: port, Realm: "3402000000"}
	s := NewServer(cfg)
	if err := s.Start(); err != nil {
		t.Fatalf("start server: %v", err)
	}
	t.Cleanup(s.Close)

	client, err := net.DialUDP("udp", nil, &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: port})
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	t.Cleanup(func() { client.Close() })
	return s, client
}

// TestOptionsReturnsOK: OPTIONS 必须得到 200 OK, 这是 liveness 探测的基础.
func TestOptionsReturnsOK(t *testing.T) {
	_, client := newTestServer(t)

	if _, err := client.Write([]byte(sipRequest("OPTIONS", ""))); err != nil {
		t.Fatalf("write: %v", err)
	}
	_ = client.SetReadDeadline(time.Now().Add(3 * time.Second))
	buf := make([]byte, 4096)
	n, err := client.Read(buf)
	if err != nil {
		t.Fatalf("no SIP response to OPTIONS: %v", err)
	}
	resp := string(buf[:n])
	if !strings.HasPrefix(resp, "SIP/2.0 200") {
		t.Fatalf("want 200 OK, got %q", strings.SplitN(resp, "\r\n", 2)[0])
	}
	if !strings.Contains(resp, "CSeq: 1 OPTIONS") {
		t.Fatalf("response missing CSeq echo: %q", resp)
	}
}

// TestRegisterTracksDevice: REGISTER 应登记设备并在 expires=0 时注销.
func TestRegisterTracksDevice(t *testing.T) {
	s, client := newTestServer(t)

	register := "REGISTER sip:34020000002000000001@127.0.0.1 SIP/2.0\r\n" +
		"Via: SIP/2.0/UDP 127.0.0.1:5060;rport;branch=z9hG4bK-reg\r\n" +
		"From: <sip:34020000001320000001@3402000000>;tag=reg\r\n" +
		"To: <sip:34020000001320000001@3402000000>\r\n" +
		"Call-ID: reg-call-id\r\n" +
		"CSeq: 1 REGISTER\r\n" +
		"Expires: 3600\r\n" +
		"Content-Length: 0\r\n\r\n"

	if _, err := client.Write([]byte(register)); err != nil {
		t.Fatalf("write: %v", err)
	}
	_ = client.SetReadDeadline(time.Now().Add(3 * time.Second))
	buf := make([]byte, 4096)
	if _, err := client.Read(buf); err != nil {
		t.Fatalf("no response to REGISTER: %v", err)
	}

	deadline := time.Now().Add(2 * time.Second)
	for {
		s.mu.RLock()
		dev, ok := s.devices["34020000001320000001"]
		online := ok && dev.Online
		s.mu.RUnlock()
		if online {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("device was not registered")
		}
		time.Sleep(20 * time.Millisecond)
	}

	// expires=0 => 注销
	unregister := strings.Replace(register, "Expires: 3600", "Expires: 0", 1)
	if _, err := client.Write([]byte(unregister)); err != nil {
		t.Fatalf("write: %v", err)
	}
	deadline = time.Now().Add(2 * time.Second)
	for {
		s.mu.RLock()
		dev := s.devices["34020000001320000001"]
		offline := dev != nil && !dev.Online
		s.mu.RUnlock()
		if offline {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("device was not unregistered")
		}
		time.Sleep(20 * time.Millisecond)
	}
}
