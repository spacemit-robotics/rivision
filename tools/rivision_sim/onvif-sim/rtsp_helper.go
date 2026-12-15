// Copyright 2026 SpacemiT (Hangzhou) Technology Co. Ltd.
//
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/sirupsen/logrus"
)

// SimpleRTSPServer 管理 simple-rtsp-server 进程
type SimpleRTSPServer struct {
	Port    int
	Mp4Dir  string
	cmd     *exec.Cmd
	started bool
}

// NewSimpleRTSPServer 创建管理器
func NewSimpleRTSPServer(port int, mp4Dir string) *SimpleRTSPServer {
	return &SimpleRTSPServer{
		Port:   port,
		Mp4Dir: mp4Dir,
	}
}

// IsPortAvailable 检查端口是否可用
func IsPortAvailable(port int) bool {
	conn, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", port), 500*time.Millisecond)
	if err != nil {
		return true
	}
	conn.Close()
	return false
}

// IsRTSPServer 检测端口是否为 RTSP 服务器
func IsRTSPServer(port int) bool {
	conn, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", port), 1*time.Second)
	if err != nil {
		return false
	}
	defer conn.Close()

	conn.SetDeadline(time.Now().Add(2 * time.Second))
	_, err = conn.Write([]byte("OPTIONS rtsp://127.0.0.1/test RTSP/1.0\r\nCSeq: 1\r\n\r\n"))
	if err != nil {
		return false
	}

	buf := make([]byte, 256)
	n, err := conn.Read(buf)
	if err != nil {
		return false
	}

	return strings.Contains(string(buf[:n]), "RTSP/1.0")
}

// findRTSPServer 查找 rtsp-server 可执行文件
func findRTSPServer() string {
	exePath, _ := os.Executable()
	exeDir := filepath.Dir(exePath)

	candidates := []string{
		filepath.Join(exeDir, "rtsp-server"),
		"./bin/rtsp-server",
		"../bin/rtsp-server",
	}

	for _, path := range candidates {
		if _, err := os.Stat(path); err == nil {
			absPath, _ := filepath.Abs(path)
			return absPath
		}
	}
	return ""
}

// EnsureRTSPServer 确保 RTSP 服务器可用
func (s *SimpleRTSPServer) EnsureRTSPServer() (bool, error) {
	if !IsPortAvailable(s.Port) {
		if IsRTSPServer(s.Port) {
			logrus.Infof("检测到 RTSP 服务器已运行在端口 %d", s.Port)
			return false, nil
		}
		return false, fmt.Errorf("端口 %d 被占用但不是 RTSP 服务器", s.Port)
	}

	rtspServerPath := findRTSPServer()
	if rtspServerPath == "" {
		return false, fmt.Errorf("未找到 rtsp-server，请先启动: ./bin/rtsp-server 1 1 ./mp4path/ %d", s.Port)
	}

	return true, s.Start(rtspServerPath)
}

// Start 启动 rtsp-server
func (s *SimpleRTSPServer) Start(rtspServerPath string) error {
	if s.started {
		return nil
	}

	args := []string{"1", "1", s.Mp4Dir, fmt.Sprintf("%d", s.Port)}
	logrus.Infof("启动 rtsp-server: %s %v", rtspServerPath, args)

	s.cmd = exec.Command(rtspServerPath, args...)
	s.cmd.Stdout = os.Stdout
	s.cmd.Stderr = os.Stderr

	if err := s.cmd.Start(); err != nil {
		return fmt.Errorf("启动 rtsp-server 失败: %w", err)
	}

	for i := 0; i < 20; i++ {
		time.Sleep(100 * time.Millisecond)
		if !IsPortAvailable(s.Port) {
			s.started = true
			logrus.Infof("rtsp-server 已启动 (端口 %d)", s.Port)
			return nil
		}
	}

	return fmt.Errorf("rtsp-server 启动超时")
}

// Stop 停止 rtsp-server
func (s *SimpleRTSPServer) Stop() {
	if s.cmd != nil && s.cmd.Process != nil {
		s.cmd.Process.Kill()
		s.cmd.Wait()
		logrus.Info("rtsp-server 已停止")
	}
}
