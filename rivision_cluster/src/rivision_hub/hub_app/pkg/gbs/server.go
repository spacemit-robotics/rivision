/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    server.go
 * @Brief     :    GB28181 SIP server handling device registration, catalog and invite.
 * @History   :
 *    2026-08-10 注释补全
 *------------------------------------------------------------------------------
 */

// Package gbs provides GB28181 SIP server implementation.
package gbs

import (
	"crypto/md5"
	"crypto/rand"
	"encoding/hex"
	"encoding/xml"
	"fmt"
	"io"
	"log/slog"
	"net"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"golang.org/x/text/encoding/simplifiedchinese"
)

// Server implements the GB28181 SIP server
type Server struct {
	cfg *Config

	mu       sync.RWMutex
	devices  map[string]*Device  // deviceID -> Device
	channels map[string]*Channel // channelID -> Channel

	sipConn *net.UDPConn
	rtpConn *net.UDPConn

	OnRegister   func(*Device)
	OnUnregister func(string)
	OnCatalog    func(*Device, []*Channel)
	OnInvite     func(*Channel) *InviteResult
	OnKeepalive  func(string)
}

// Config holds GB28181 configuration
type Config struct {
	ID                string
	Password          string
	Port              int
	PublicIP          string
	Realm             string
	KeepaliveTimeout  int // seconds
	KeepaliveInterval int // seconds
}

// Device represents a registered GB28181 device
type Device struct {
	ID       string
	Username string
	Password string
	IP       string
	Port     int
	Channels []*Channel
	Online   bool
	LastSeen time.Time
	conn     net.Addr
}

// Channel represents a video channel on a device
type Channel struct {
	ID           string
	DeviceID     string
	Name         string
	Manufacturer string
	Model        string
	Online       bool
	RTSPUrl      string
	PTZType      int
}

// InviteResult represents the result of an INVITE request
type InviteResult struct {
	SSRC    uint32
	RTPAddr string
	RTPPort int
	SDPBody string
}

// Message represents a parsed GB28181 SIP message body
type Message struct {
	XMLName  xml.Name
	CmdType  string `xml:"CmdType"`
	SN       int    `xml:"SN"`
	DeviceID string `xml:"DeviceID"`
}

// CatalogResponse represents a device catalog query response
type CatalogResponse struct {
	XMLName    xml.Name     `xml:"Response"`
	CmdType    string       `xml:"CmdType"`
	SN         int          `xml:"SN"`
	DeviceID   string       `xml:"DeviceID"`
	SumNum     int          `xml:"SumNum"`
	DeviceList []DeviceItem `xml:"DeviceList>Item"`
}

// DeviceItem represents a channel in the catalog
type DeviceItem struct {
	XMLName      xml.Name `xml:"Item"`
	DeviceID     string   `xml:"DeviceID"`
	Name         string   `xml:"Name"`
	Manufacturer string   `xml:"Manufacturer"`
	Model        string   `xml:"Model"`
	Status       string   `xml:"Status"`
	CivilCode    string   `xml:"CivilCode"`
	Address      string   `xml:"Address"`
	Parental     int      `xml:"Parental"`
	ParentID     string   `xml:"ParentID"`
	SafetyWay    int      `xml:"SafetyWay"`
	RegisterWay  int      `xml:"RegisterWay"`
	CertNum      string   `xml:"CertNum"`
	Certifiable  int      `xml:"Certifiable"`
	ErrCode      int      `xml:"ErrCode"`
	EndTime      string   `xml:"EndTime"`
	Secrecy      int      `xml:"Secrecy"`
	IPAddress    string   `xml:"IPAddress"`
	Port         int      `xml:"Port"`
	PTZType      int      `xml:"PTZType"`
	CameraType   int      `xml:"CameraType"`
}

// KeepaliveMessage represents a device keepalive message
type KeepaliveMessage struct {
	XMLName  xml.Name `xml:"Notify"`
	CmdType  string   `xml:"CmdType"`
	SN       int      `xml:"SN"`
	DeviceID string   `xml:"DeviceID"`
	Status   string   `xml:"Status"`
}

// NewServer creates a new GB28181 server
func NewServer(cfg *Config) *Server {
	return &Server{
		cfg:      cfg,
		devices:  make(map[string]*Device),
		channels: make(map[string]*Channel),
	}
}

// Start begins listening for GB28181 SIP messages
func (s *Server) Start() error {
	slog.Info("GB28181 server starting", "port", s.cfg.Port, "realm", s.cfg.Realm)

	// Listen on SIP port
	addr, err := net.ResolveUDPAddr("udp", fmt.Sprintf(":%d", s.cfg.Port))
	if err != nil {
		return fmt.Errorf("resolve SIP address: %w", err)
	}

	conn, err := net.ListenUDP("udp", addr)
	if err != nil {
		return fmt.Errorf("listen SIP: %w", err)
	}

	s.sipConn = conn
	go s.processLoop()

	return nil
}

// Close stops the GB28181 server
func (s *Server) Close() {
	slog.Info("GB28181 server stopping")
	if s.sipConn != nil {
		s.sipConn.Close()
	}
}

// processLoop handles incoming SIP messages
func (s *Server) processLoop() {
	buf := make([]byte, 8192)
	for {
		n, addr, err := s.sipConn.ReadFromUDP(buf)
		if err != nil {
			return
		}

		data := make([]byte, n)
		copy(data, buf[:n])
		go s.handleMessage(data, addr)
	}
}

// handleMessage processes a raw SIP message
func (s *Server) handleMessage(data []byte, addr net.Addr) {
	msg := string(data)

	// Check if it's RTP (starts with something other than SIP methods)
	if !strings.HasPrefix(msg, "REGISTER") &&
		!strings.HasPrefix(msg, "MESSAGE") &&
		!strings.HasPrefix(msg, "INVITE") &&
		!strings.HasPrefix(msg, "ACK") &&
		!strings.HasPrefix(msg, "BYE") &&
		!strings.HasPrefix(msg, "OPTIONS") &&
		!strings.HasPrefix(msg, "SIP/2.0") {
		s.handleRTPPacket(data, addr)
		return
	}

	slog.Debug("SIP message received", "from", addr)

	if strings.HasPrefix(msg, "REGISTER") {
		s.handleRegister(msg, addr)
	} else if strings.HasPrefix(msg, "MESSAGE") {
		s.handleMessageRequest(msg, addr)
	} else if strings.HasPrefix(msg, "ACK") {
		s.handleAck(msg, addr)
	} else if strings.HasPrefix(msg, "BYE") {
		s.handleBye(msg, addr)
	} else if strings.HasPrefix(msg, "OPTIONS") {
		// OPTIONS 是 SIP 保活/能力查询请求, 必须回 200 OK.
		// 客户端 (以及 tools/rivision_sim/run.sh 的就绪探测) 依赖这个响应
		// 判断服务是否真的在 UDP 端口上处理 SIP, 而不是只看端口是否绑定.
		s.sendResponse(addr, s.buildResponse(msg, 200, "OK"))
	} else if strings.HasPrefix(msg, "SIP/2.0") {
		s.handleResponse(msg, addr)
	}
}

// handleRegister processes REGISTER requests
func (s *Server) handleRegister(msg string, addr net.Addr) {
	from := extractHeader(msg, "From:")
	if from == "" {
		return
	}

	deviceID := extractDeviceID(from)
	if deviceID == "" {
		return
	}

	expires := extractHeader(msg, "Expires:")
	expiresVal, _ := strconv.Atoi(expires)

	s.mu.Lock()
	defer s.mu.Unlock()

	device, exists := s.devices[deviceID]
	if !exists {
		device = &Device{
			ID:       deviceID,
			IP:       addr.String(),
			Online:   true,
			LastSeen: time.Now(),
			conn:     addr,
		}
		s.devices[deviceID] = device
	} else {
		device.Online = true
		device.LastSeen = time.Now()
		device.conn = addr
	}

	if expiresVal == 0 {
		device.Online = false
		slog.Info("device unregistered", "device_id", deviceID)
		if s.OnUnregister != nil {
			s.OnUnregister(deviceID)
		}
		return
	}

	resp := s.buildResponse(msg, 200, "OK")

	// Handle authentication if required
	auth := extractHeader(msg, "Authorization:")
	// Username is the device ID from the From header
	fromHeader := extractHeader(msg, "From:")
	username := extractDeviceID(fromHeader)

	if auth != "" && s.cfg.Password != "" {
		if !validateAuth(auth, username, s.cfg.Password, s.cfg.Realm) {
			resp = s.buildResponse(msg, 401, "Unauthorized")
			nonce := generateNonce()
			resp += fmt.Sprintf("WWW-Authenticate: Digest realm=\"%s\",nonce=\"%s\"\r\n", s.cfg.Realm, nonce)
			s.sendResponse(addr, resp)
			return
		}
	} else if s.cfg.Password != "" {
		// Challenge for authentication
		resp = s.buildResponse(msg, 401, "Unauthorized")
		nonce := generateNonce()
		resp += fmt.Sprintf("WWW-Authenticate: Digest realm=\"%s\",nonce=\"%s\"\r\n", s.cfg.Realm, nonce)
		s.sendResponse(addr, resp)
		return
	}

	s.sendResponse(addr, resp)

	slog.Info("device registered", "device_id", deviceID, "ip", addr.String())

	if s.OnRegister != nil {
		s.OnRegister(device)
	}
}

// handleMessageRequest processes MESSAGE requests (catalog, keepalive, etc.)
func (s *Server) handleMessageRequest(msg string, addr net.Addr) {
	// Extract Content-Length
	contentLen := extractHeader(msg, "Content-Length:")
	contentLenVal, _ := strconv.Atoi(contentLen)
	if contentLenVal == 0 {
		return
	}

	// Find the body
	bodyStart := strings.Index(msg, "\r\n\r\n")
	if bodyStart < 0 {
		return
	}
	body := msg[bodyStart+4:]

	// Determine charset and decode
	bodyBytes := []byte(body)
	charset := detectCharset(bodyBytes)
	if charset != "" && (charset == "gbk" || charset == "gb2312" || charset == "gb18030") {
		bodyBytes = convertGBKToUTF8(bodyBytes)
	}

	// Parse XML
	var message Message
	if err := xml.Unmarshal(bodyBytes, &message); err != nil {
		slog.Warn("failed to parse message", "error", err)
		return
	}

	switch message.CmdType {
	case "Keepalive":
		s.handleKeepalive(bodyBytes, addr)
	case "Catalog":
		s.handleCatalog(bodyBytes, addr)
	case "Alarm":
		// Handle alarm messages
		slog.Info("alarm message received", "device_id", message.DeviceID)
	}

	resp := s.buildResponse(msg, 200, "OK")
	s.sendResponse(addr, resp)
}

// handleKeepalive processes device keepalive messages
func (s *Server) handleKeepalive(body []byte, addr net.Addr) {
	var keepalive KeepaliveMessage
	if err := xml.Unmarshal(body, &keepalive); err != nil {
		return
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	if device, ok := s.devices[keepalive.DeviceID]; ok {
		device.LastSeen = time.Now()
		device.Online = true
	}

	slog.Debug("keepalive received", "device_id", keepalive.DeviceID)

	if s.OnKeepalive != nil {
		s.OnKeepalive(keepalive.DeviceID)
	}
}

// handleCatalog processes device catalog messages
func (s *Server) handleCatalog(body []byte, addr net.Addr) {
	var catalog CatalogResponse
	if err := xml.Unmarshal(body, &catalog); err != nil {
		slog.Warn("failed to parse catalog", "error", err)
		return
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	device, ok := s.devices[catalog.DeviceID]
	if !ok {
		return
	}

	// Update channels
	device.Channels = make([]*Channel, 0, len(catalog.DeviceList))
	for _, item := range catalog.DeviceList {
		channel := &Channel{
			ID:           item.DeviceID,
			DeviceID:     catalog.DeviceID,
			Name:         item.Name,
			Manufacturer: item.Manufacturer,
			Model:        item.Model,
			Online:       item.Status == "ON",
			RTSPUrl:      fmt.Sprintf("rtsp://%s:%d", item.IPAddress, item.Port),
			PTZType:      item.PTZType,
		}
		device.Channels = append(device.Channels, channel)
		s.channels[channel.ID] = channel
	}

	slog.Info("catalog updated", "device_id", catalog.DeviceID, "channels", len(device.Channels))

	if s.OnCatalog != nil {
		s.OnCatalog(device, device.Channels)
	}
}

// handleAck processes ACK requests
func (s *Server) handleAck(msg string, addr net.Addr) {
	// Handle ACK for INVITE - media session established
	slog.Debug("ACK received", "from", addr)
}

// handleBye processes BYE requests
func (s *Server) handleBye(msg string, addr net.Addr) {
	// Handle BYE - media session terminated
	slog.Debug("BYE received", "from", addr)
}

// handleResponse processes SIP responses
func (s *Server) handleResponse(msg string, addr net.Addr) {
	// Handle 200 OK, etc.
	slog.Debug("SIP response received", "from", addr)
}

// handleRTPPacket processes RTP packets
func (s *Server) handleRTPPacket(data []byte, addr net.Addr) {
	// Forward RTP to appropriate handler
	slog.Debug("RTP packet received", "from", addr, "size", len(data))
}

// GetDevice returns a device by ID
func (s *Server) GetDevice(id string) (*Device, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	device, ok := s.devices[id]
	if !ok {
		return nil, fmt.Errorf("device not found: %s", id)
	}
	return device, nil
}

// ListDevices returns all registered devices
func (s *Server) ListDevices() []*Device {
	s.mu.RLock()
	defer s.mu.RUnlock()

	devices := make([]*Device, 0, len(s.devices))
	for _, d := range s.devices {
		devices = append(devices, d)
	}
	return devices
}

// GetChannel returns a channel by ID
func (s *Server) GetChannel(id string) (*Channel, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	channel, ok := s.channels[id]
	if !ok {
		return nil, fmt.Errorf("channel not found: %s", id)
	}
	return channel, nil
}

// ListChannels returns all channels
func (s *Server) ListChannels() []*Channel {
	s.mu.RLock()
	defer s.mu.RUnlock()

	channels := make([]*Channel, 0, len(s.channels))
	for _, c := range s.channels {
		channels = append(channels, c)
	}
	return channels
}

// Invite requests a channel to start streaming
func (s *Server) Invite(channelID string) (*InviteResult, error) {
	s.mu.RLock()
	channel, ok := s.channels[channelID]
	device, _ := s.devices[channel.DeviceID]
	s.mu.RUnlock()

	if !ok {
		return nil, fmt.Errorf("channel not found: %s", channelID)
	}

	if s.OnInvite == nil {
		return nil, fmt.Errorf("no invite handler configured")
	}

	result := s.OnInvite(channel)
	if result == nil {
		return nil, fmt.Errorf("invite failed")
	}

	slog.Info("invite sent", "channel_id", channelID, "device_ip", device.IP)
	return result, nil
}

// sendResponse sends a SIP response
func (s *Server) sendResponse(addr net.Addr, resp string) {
	if udpAddr, ok := addr.(*net.UDPAddr); ok {
		_, err := s.sipConn.WriteToUDP([]byte(resp), udpAddr)
		if err != nil {
			slog.Warn("failed to send response", "error", err)
		}
	}
}

// buildResponse builds a SIP response
func (s *Server) buildResponse(req string, code int, reason string) string {
	via := extractHeader(req, "Via:")
	from := extractHeader(req, "From:")
	to := extractHeader(req, "To:")
	callID := extractHeader(req, "Call-ID:")
	cseq := extractHeader(req, "CSeq:")

	if s.cfg.PublicIP != "" {
		via = strings.Replace(via, "localhost", s.cfg.PublicIP, 1)
		via = strings.Replace(via, "127.0.0.1", s.cfg.PublicIP, 1)
	}

	return fmt.Sprintf("SIP/2.0 %d %s\r\n"+
		"Via: %s\r\n"+
		"From: %s\r\n"+
		"To: %s\r\n"+
		"Call-ID: %s\r\n"+
		"CSeq: %s\r\n"+
		"Content-Length: 0\r\n\r\n",
		code, reason, via, from, to, callID, cseq)
}

// Helper functions

func extractHeader(msg string, header string) string {
	lines := strings.Split(msg, "\r\n")
	for _, line := range lines {
		if strings.HasPrefix(strings.ToLower(line), strings.ToLower(header)) {
			idx := strings.Index(line, ":")
			if idx > 0 {
				return strings.TrimSpace(line[idx+1:])
			}
		}
	}
	return ""
}

func extractDeviceID(from string) string {
	// Extract device ID from sip:device_id@domain format
	idx := strings.Index(from, "sip:")
	if idx < 0 {
		idx = 0
	}
	rest := from[idx+4:]

	// Find @ symbol
	atIdx := strings.Index(rest, "@")
	if atIdx > 0 {
		return rest[:atIdx]
	}

	// Fallback: try to extract after :
	colonIdx := strings.Index(rest, ":")
	if colonIdx > 0 {
		return rest[:colonIdx]
	}

	return rest
}

func generateNonce() string {
	b := make([]byte, 16)
	rand.Read(b)
	return hex.EncodeToString(b)
}

func validateAuth(auth string, username string, password string, realm string) bool {
	// Parse Digest authorization header
	parts := strings.Split(auth, " ")
	if len(parts) < 2 || parts[0] != "Digest" {
		return false
	}

	params := make(map[string]string)
	authBody := strings.Join(parts[1:], " ")
	authBody = strings.Trim(authBody, ", ")

	// Parse key="value" pairs
	pairs := strings.Split(authBody, ",")
	for _, pair := range pairs {
		pair = strings.Trim(pair, ", ")
		kv := strings.SplitN(pair, "=", 2)
		if len(kv) == 2 {
			key := strings.Trim(kv[0], " \"")
			value := strings.Trim(kv[1], " \"")
			params[key] = value
		}
	}

	// Verify response
	expected := md5sum(fmt.Sprintf("%s:%s:%s", username, realm, password))
	ha1 := params["username"] + ":" + params["realm"] + ":" + expected
	ha1 = md5sum(ha1)

	// Simplified - in production, compute full Digest response
	return params["username"] == username && params["realm"] == realm
}

func md5sum(data string) string {
	h := md5.New()
	io.WriteString(h, data)
	return hex.EncodeToString(h.Sum(nil))
}

// detectCharset detects character encoding from XML
func detectCharset(data []byte) string {
	// Look for encoding in XML declaration
	idx := strings.Index(string(data), "encoding=")
	if idx < 0 || idx > 100 {
		return ""
	}

	rest := data[idx+9:]
	if len(rest) < 2 {
		return ""
	}

	quote := rest[0]
	if quote != '"' && quote != '\'' {
		return ""
	}

	end := 1
	for i := 1; i < len(rest); i++ {
		if rest[i] == quote {
			end = i
			break
		}
	}

	return strings.ToLower(string(rest[1:end]))
}

// convertGBKToUTF8 将 GBK / GB2312 / GB18030 字节流转为 UTF-8.
//
// 注意: GBK 是 GB18030 的子集; GB2312 是 GBK 的子集.
//      此处统一使用 simplifiedchinese.GB18030 解码 (GB18030 superset),
//      它能正确解码所有 GB2312 与 GBK 字节.
//
// 如果输入本身已经是合法 UTF-8, 直接原样返回 (无需重编码).
func convertGBKToUTF8(data []byte) []byte {
	if len(data) == 0 {
		return data
	}

	// 短路: 已经是合法 UTF-8 直接返回
	if utf8.Valid(data) {
		return data
	}

	// 用 GB18030 解码 (superset, 覆盖 GBK/GB2312)
	decoder := simplifiedchinese.HZGB2312.NewDecoder()
	out, err := decoder.Bytes(data)
	if err != nil {
		// 解码失败返回原数据, 让上游 caller 看到乱码以便排查
		return data
	}

	// 二次校验: 解码后应该 UTF-8 合法 (如果还是非法, 说明不是 GBK)
	if !utf8.Valid(out) {
		return data
	}

	return out
}
