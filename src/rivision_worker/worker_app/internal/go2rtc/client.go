package go2rtc

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/rivision/rivision_worker/worker_app/internal/stream/relay"
	"github.com/rivision/rivision_worker/worker_app/pkg/logger"
)

// Client go2rtc HTTP 客户端 (外部模式)
//
// v3 设计: 主要由 worker_app 内嵌管理 via GortsplibRelay (relay 包的 relay.RelayClient 接口)。
// 此 Client 保留用于 HTTP-only 外部模式（如 go2rtc 由 systemd 管理时）。
// ⚠️ 注意: 如果使用 GortsplibRelay（推荐），此 Client 不会被实例化。
type Client struct {
	cfg        *Config
	httpClient *http.Client
	mu         sync.RWMutex
	available  bool
}

// Config go2rtc 配置
type Config struct {
	// APIURL go2rtc API 地址 (内部访问)
	APIURL string
	// ExternalURL go2rtc 外部可访问地址 (给浏览器用)
	ExternalURL string
	// RTSPPort RTSP 监听端口 (go2rtc systemd service 配置)
	RTSPPort int
	// APIPort API 监听端口
	APIPort int
}

// StreamInfo 流信息
type StreamInfo struct {
	Name    string   `json:"name"`
	URL     string   `json:"url"`
	Status  string   `json:"status"`
	Clients int      `json:"clients"`
	Codecs  []string `json:"codecs,omitempty"`
}

// StreamsResponse API 响应
type StreamsResponse map[string]json.RawMessage

// NewClient 创建 go2rtc HTTP 客户端
// v3: go2rtc 由 systemd 管理，不再由 worker_app 启动
func NewClient(cfg *Config) *Client {
	if cfg.APIURL == "" {
		cfg.APIURL = "http://127.0.0.1:1984"
	}
	if cfg.RTSPPort == 0 {
		cfg.RTSPPort = 8554
	}
	if cfg.APIPort == 0 {
		cfg.APIPort = 1984
	}

	return &Client{
		cfg:        cfg,
		httpClient: &http.Client{Timeout: 5 * time.Second},
	}
}

// IsAvailable 检查 go2rtc 是否可用 (通过健康检查)
func (c *Client) IsAvailable() bool {
	c.mu.RLock()
	defer c.mu.RUnlock()

	if !c.available {
		// 尝试 ping
		if err := c.ping(); err == nil {
			c.mu.RUnlock()
			c.mu.Lock()
			c.available = true
			c.mu.Unlock()
			c.mu.RLock()
		}
	}
	return c.available
}

// ping 健康检查
func (c *Client) ping() error {
	ctx, cancel := context.WithTimeout(context.Background(), 2 * time.Second)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, "GET", c.cfg.APIURL+"/", nil)
	if err != nil {
		return err
	}

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("status: %d", resp.StatusCode)
	}
	return nil
}

// RegisterStream 注册流到 go2rtc
// name: 流名称 (如 "camera-01")
// sourceURL: RTSP 源 URL (如 "rtsp://127.0.0.1:8554/camera-01")
//
// go2rtc API 使用 PATCH 方法:
// PATCH /api/streams?src=<source>&name=<stream_name>
func (c *Client) RegisterStream(name, sourceURL string) error {
	if !c.IsAvailable() {
		return fmt.Errorf("go2rtc not available")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// 使用 PATCH 方法 + URL query 参数格式
	// go2rtc API: PATCH /api/streams?src=<source>&name=<stream_name>
	reqURL := fmt.Sprintf("%s/api/streams?src=%s&name=%s",
		c.cfg.APIURL,
		url.QueryEscape(sourceURL),
		url.QueryEscape(name),
	)

	req, err := http.NewRequestWithContext(ctx, "PATCH", reqURL, nil)
	if err != nil {
		return fmt.Errorf("create request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("request: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusCreated {
		body, _ := io.ReadAll(resp.Body)
		return fmt.Errorf("status: %d, body: %s", resp.StatusCode, string(body))
	}

	logger.Info().
		Str("name", name).
		Str("source_url", sourceURL).
		Msg("stream registered to go2rtc")

	return nil
}

// UnregisterStream 取消注册流
func (c *Client) UnregisterStream(name string) error {
	if !c.IsAvailable() {
		return fmt.Errorf("go2rtc not available")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, "DELETE", c.cfg.APIURL+"/api/streams/"+name, nil)
	if err != nil {
		return fmt.Errorf("create request: %w", err)
	}

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("request: %w", err)
	}
	defer resp.Body.Close()

	// 404 也认为成功 (流不存在)
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusNotFound {
		body, _ := io.ReadAll(resp.Body)
		return fmt.Errorf("status: %d, body: %s", resp.StatusCode, string(body))
	}

	logger.Info().Str("name", name).Msg("stream unregistered from go2rtc")
	return nil
}

// GetStreams 获取所有流
func (c *Client) GetStreams() (map[string]*StreamInfo, error) {
	if !c.IsAvailable() {
		return nil, fmt.Errorf("go2rtc not available")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, "GET", c.cfg.APIURL+"/api/streams", nil)
	if err != nil {
		return nil, fmt.Errorf("create request: %w", err)
	}

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("request: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("status: %d", resp.StatusCode)
	}

	var streams StreamsResponse
	if err := json.NewDecoder(resp.Body).Decode(&streams); err != nil {
		return nil, fmt.Errorf("decode: %w", err)
	}

	result := make(map[string]*StreamInfo)
	for name, raw := range streams {
		var info StreamInfo
		if err := json.Unmarshal(raw, &info); err != nil {
			// 如果解析失败，创建一个基本结构
			info = StreamInfo{Name: name, Status: "unknown"}
		} else {
			info.Name = name
		}
		result[name] = &info
	}

	return result, nil
}

// GetStreamURL 获取流的播放 URL
// 支持的协议: ws, mse, hls, mp4, flv, rtsp
func (c *Client) GetStreamURL(name, protocol string) string {
	// 优先使用外部地址给浏览器用
	host := c.cfg.ExternalURL
	if host == "" {
		host = c.cfg.APIURL
	}
	host = strings.TrimPrefix(host, "http://")
	host = strings.TrimPrefix(host, "https://")
	host = strings.TrimPrefix(host, "ws://")
	host = strings.TrimPrefix(host, "wss://")

	switch protocol {
	case "ws":
		return fmt.Sprintf("ws://%s/api/ws?src=%s", host, name)
	case "mse":
		return fmt.Sprintf("ws://%s/api/ws?src=%s&mode=mse", host, name)
	case "hls":
		return fmt.Sprintf("http://%s/api/stream.m3u8?src=%s", host, name)
	case "mp4":
		return fmt.Sprintf("http://%s/api/stream.mp4?src=%s", host, name)
	case "flv":
		return fmt.Sprintf("http://%s/api/stream.flv?src=%s", host, name)
	case "rtsp":
		return fmt.Sprintf("rtsp://%s/%s", host, name)
	default:
		return fmt.Sprintf("ws://%s/api/ws?src=%s", host, name)
	}
}

// GetAPIURL 返回 API URL
func (c *Client) GetAPIURL() string {
	return c.cfg.APIURL
}

// GetExternalURL 返回外部可访问的 URL
func (c *Client) GetExternalURL() string {
	if c.cfg.ExternalURL != "" {
		return c.cfg.ExternalURL
	}
	return c.cfg.APIURL
}

// GetRTSPPort 返回 RTSP 端口
func (c *Client) GetRTSPPort() int {
	return c.cfg.RTSPPort
}

// Start 对于 HTTP-only 客户端是 no-op（go2rtc 由外部管理）。
func (c *Client) Start(_ context.Context) error { return nil }

// Stop 对于 HTTP-only 客户端是 no-op。
func (c *Client) Stop(_ context.Context) error { return nil }

// Running 报告 go2rtc 是否可达（与 IsAvailable 相同）。
func (c *Client) Running() bool { return c.IsAvailable() }

// AddStream 是 RegisterStream 的别名，用于满足 relay.RelayClient 接口。
// spec.Kind 忽略，spec.URL 作为 source URL。
func (c *Client) AddStream(ctx context.Context, name string, spec relay.ProducerSpec) (string, error) {
	if err := c.RegisterStream(name, spec.URL); err != nil {
		return "", err
	}
	return fmt.Sprintf("rtsp://127.0.0.1:%d/%s", c.cfg.RTSPPort, name), nil
}

// RemoveStream 是 UnregisterStream 的别名，用于满足 relay.RelayClient 接口。
func (c *Client) RemoveStream(_ context.Context, name string) error {
	return c.UnregisterStream(name)
}

// ListStreams 从 GetStreams 提取流名称列表。
func (c *Client) ListStreams() []string {
	streams, err := c.GetStreams()
	if err != nil || streams == nil {
		return nil
	}
	names := make([]string, 0, len(streams))
	for name := range streams {
		names = append(names, name)
	}
	return names
}

// Close 关闭客户端 (无资源需要释放，保留接口兼容性)
func (c *Client) Close() error {
	return nil
}
