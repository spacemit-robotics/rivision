/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    server.go
 * @Brief     :    RTSP relay server implementing OPTIONS/DESCRIBE/SETUP/PLAY/PAUSE/TEARDOWN.
 * @History   :
 *    2026-08-10 注释补全
 *------------------------------------------------------------------------------
 */

// Package rtsp provides RTSP relay server implementation.
package rtsp

import (
	"fmt"
	"log/slog"
	"net"
	"strings"
	"sync"
	"time"
)

// Server implements RTSP server for streaming relay.
type Server struct {
	cfg *Config

	mu       sync.RWMutex
	streams  map[string]*Stream
	listener net.Listener
	running  bool
}

// Config holds RTSP server configuration.
type Config struct {
	Listen   string // e.g., ":8554"
	BaseURL  string
	Auth     string // "none", "basic", "digest"
	Username string
	Password string
}

// Stream represents an active RTSP stream.
type Stream struct {
	ID         string
	Name       string
	SourceURL  string
	Status     StreamStatus
	Clients    int
	BytesSent  uint64
	CreatedAt  time.Time
	LastAccess time.Time
}

// StreamStatus represents the status of a stream.
type StreamStatus string

const (
	StatusIdle   StreamStatus = "idle"
	StatusActive StreamStatus = "active"
	StatusError  StreamStatus = "error"
)

// NewServer creates a new RTSP server.
func NewServer(cfg *Config) *Server {
	if cfg == nil {
		cfg = &Config{
			Listen:  ":8554",
			BaseURL: "rtsp://127.0.0.1:8554",
		}
	}

	return &Server{
		cfg:     cfg,
		streams: make(map[string]*Stream),
	}
}

// Start begins listening for RTSP connections.
func (s *Server) Start() error {
	slog.Info("RTSP server starting", "listen", s.cfg.Listen)

	ln, err := net.Listen("tcp", s.cfg.Listen)
	if err != nil {
		return fmt.Errorf("listen: %w", err)
	}

	s.listener = ln
	s.running = true

	go s.acceptLoop()

	return nil
}

// Close stops the RTSP server.
func (s *Server) Close() {
	slog.Info("RTSP server stopping")
	s.running = false
	if s.listener != nil {
		s.listener.Close()
	}
}

// acceptLoop accepts incoming RTSP connections.
func (s *Server) acceptLoop() {
	for s.running {
		conn, err := s.listener.Accept()
		if err != nil {
			if !s.running {
				return
			}
			slog.Warn("accept error", "error", err)
			continue
		}

		go s.handleConnection(conn)
	}
}

// handleConnection handles an RTSP connection.
func (s *Server) handleConnection(conn net.Conn) {
	defer conn.Close()

	conn.SetReadDeadline(time.Now().Add(60 * time.Second))

	buf := make([]byte, 4096)
	n, err := conn.Read(buf)
	if err != nil {
		return
	}

	request := string(buf[:n])
	slog.Debug("RTSP request received", "request", truncate(request, 200))

	// Parse RTSP request
	lines := strings.Split(request, "\r\n")
	if len(lines) == 0 {
		return
	}

	// Parse request line: OPTIONS rtsp://... RTSP/1.0
	parts := strings.Split(lines[0], " ")
	if len(parts) < 3 {
		return
	}

	method := parts[0]
	url := parts[1]

	// Extract stream name from URL
	streamName := s.extractStreamName(url)
	if streamName == "" {
		s.sendError(conn, 404, "Stream Not Found")
		return
	}

	switch method {
	case "OPTIONS":
		s.handleOptions(conn)
	case "DESCRIBE":
		s.handleDescribe(conn, streamName)
	case "SETUP":
		s.handleSetup(conn, streamName, request)
	case "PLAY":
		s.handlePlay(conn, streamName, request)
	case "PAUSE":
		s.handlePause(conn, streamName)
	case "TEARDOWN":
		s.handleTeardown(conn, streamName)
	default:
		s.sendError(conn, 501, "Not Implemented")
	}
}

// extractStreamName extracts the stream name from RTSP URL.
func (s *Server) extractStreamName(url string) string {
	// URL format: rtsp://host:port/stream/name or /stream/name
	url = strings.TrimPrefix(url, "rtsp://")
	if idx := strings.Index(url, "/"); idx >= 0 {
		return url[idx+1:]
	}
	return url
}

// handleOptions handles RTSP OPTIONS request.
func (s *Server) handleOptions(conn net.Conn) {
	resp := "RTSP/1.0 200 OK\r\n" +
		"CSeq: 1\r\n" +
		"Public: OPTIONS, DESCRIBE, SETUP, TEARDOWN, PLAY, PAUSE\r\n" +
		"\r\n"
	conn.Write([]byte(resp))
}

// handleDescribe handles RTSP DESCRIBE request.
func (s *Server) handleDescribe(conn net.Conn, streamName string) {
	s.mu.Lock()
	stream, exists := s.streams[streamName]
	if !exists {
		stream = &Stream{
			ID:        streamName,
			Name:      streamName,
			Status:    StatusIdle,
			CreatedAt: time.Now(),
		}
		s.streams[streamName] = stream
	}
	stream.LastAccess = time.Now()
	s.mu.Unlock()

	// Build SDP response
	sdp := fmt.Sprintf("v=0\r\n"+
		"o=- %d %d IN IP4 127.0.0.1\r\n"+
		"s=%s\r\n"+
		"c=IN IP4 0.0.0.0\r\n"+
		"t=0 0\r\n"+
		"m=video 0 RTP/AVP 96\r\n"+
		"a=rtpmap:96 H264/90000\r\n"+
		"a=control:%s/streamid=0\r\n",
		time.Now().Unix(), time.Now().Unix(), streamName, s.cfg.BaseURL)

	resp := fmt.Sprintf("RTSP/1.0 200 OK\r\n"+
		"CSeq: 2\r\n"+
		"Content-Type: application/sdp\r\n"+
		"Content-Length: %d\r\n"+
		"\r\n%s",
		len(sdp), sdp)

	conn.Write([]byte(resp))
}

// handleSetup handles RTSP SETUP request.
func (s *Server) handleSetup(conn net.Conn, streamName string, request string) {
	s.mu.Lock()
	defer s.mu.Unlock()

	stream, exists := s.streams[streamName]
	if !exists {
		stream = &Stream{
			ID:        streamName,
			Name:      streamName,
			Status:    StatusActive,
			CreatedAt: time.Now(),
		}
		s.streams[streamName] = stream
	}

	stream.Clients++
	stream.LastAccess = time.Now()
	stream.Status = StatusActive

	// Extract transport
	transport := "RTP/AVP/TCP;unicast;interleaved=0-1"
	if strings.Contains(request, "RTP/AVP") {
		if strings.Contains(request, "unicast") {
			transport = "RTP/AVP/UDP;unicast;client_port=0-0;server_port=0-0"
		}
	}

	resp := fmt.Sprintf("RTSP/1.0 200 OK\r\n"+
		"CSeq: 3\r\n"+
		"Session: %s\r\n"+
		"Transport: %s\r\n"+
		"\r\n",
		stream.ID, transport)

	conn.Write([]byte(resp))
}

// handlePlay handles RTSP PLAY request.
func (s *Server) handlePlay(conn net.Conn, streamName string, request string) {
	s.mu.Lock()
	defer s.mu.Unlock()

	stream, exists := s.streams[streamName]
	if !exists {
		s.sendError(conn, 404, "Stream Not Found")
		return
	}

	stream.Status = StatusActive
	stream.LastAccess = time.Now()

	// Extract session
	session := ""
	for _, line := range strings.Split(request, "\r\n") {
		if strings.HasPrefix(line, "Session:") {
			session = strings.TrimSpace(strings.TrimPrefix(line, "Session:"))
			break
		}
	}

	rtpInfo := fmt.Sprintf("url=%s/streamid=0", s.cfg.BaseURL)

	resp := fmt.Sprintf("RTSP/1.0 200 OK\r\n"+
		"CSeq: 4\r\n"+
		"Session: %s\r\n"+
		"RTP-Info: %s\r\n"+
		"Range: npt=0.000-\r\n"+
		"\r\n",
		session, rtpInfo)

	conn.Write([]byte(resp))
}

// handlePause handles RTSP PAUSE request.
func (s *Server) handlePause(conn net.Conn, streamName string) {
	s.mu.Lock()
	defer s.mu.Unlock()

	stream, exists := s.streams[streamName]
	if !exists {
		s.sendError(conn, 404, "Stream Not Found")
		return
	}

	stream.Status = StatusIdle

	resp := "RTSP/1.0 200 OK\r\n" +
		"CSeq: 5\r\n" +
		"\r\n"
	conn.Write([]byte(resp))
}

// handleTeardown handles RTSP TEARDOWN request.
func (s *Server) handleTeardown(conn net.Conn, streamName string) {
	s.mu.Lock()
	defer s.mu.Unlock()

	stream, exists := s.streams[streamName]
	if exists {
		stream.Clients--
		if stream.Clients <= 0 {
			stream.Status = StatusIdle
			stream.Clients = 0
		}
	}

	resp := "RTSP/1.0 200 OK\r\n" +
		"CSeq: 6\r\n" +
		"\r\n"
	conn.Write([]byte(resp))
}

// sendError sends an error response.
func (s *Server) sendError(conn net.Conn, code int, reason string) {
	resp := fmt.Sprintf("RTSP/1.0 %d %s\r\n"+
		"CSeq: 1\r\n"+
		"\r\n",
		code, reason)
	conn.Write([]byte(resp))
}

// GetStream returns a stream by name.
func (s *Server) GetStream(name string) (*Stream, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	stream, exists := s.streams[name]
	if !exists {
		return nil, fmt.Errorf("stream not found: %s", name)
	}
	return stream, nil
}

// ListStreams returns all streams.
func (s *Server) ListStreams() []*Stream {
	s.mu.RLock()
	defer s.mu.RUnlock()

	streams := make([]*Stream, 0, len(s.streams))
	for _, stream := range s.streams {
		streams = append(streams, stream)
	}
	return streams
}

// AddStream adds a new stream source.
func (s *Server) AddStream(name string, sourceURL string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if _, exists := s.streams[name]; exists {
		return fmt.Errorf("stream already exists: %s", name)
	}

	s.streams[name] = &Stream{
		ID:        name,
		Name:      name,
		SourceURL: sourceURL,
		Status:    StatusIdle,
		CreatedAt: time.Now(),
	}

	return nil
}

// RemoveStream removes a stream.
func (s *Server) RemoveStream(name string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if _, exists := s.streams[name]; !exists {
		return fmt.Errorf("stream not found: %s", name)
	}

	delete(s.streams, name)
	return nil
}

func truncate(s string, maxLen int) string {
	if len(s) <= maxLen {
		return s
	}
	return s[:maxLen] + "..."
}
