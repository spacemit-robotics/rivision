/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    manager.go
 * @Package   :    node
 * @Brief     :    Worker 节点管理器，负责与 Hub 注册、心跳和状态上报
 * @Component :    Node Management
 * @Protocol  :    HTTP REST API
 *
 * @Core Responsibilities:
 *   - Hub 注册/注销 (Register)
 *   - 心跳保活 (Heartbeat with retry & backoff)
 *   - 流状态上报 (StatusReport)
 *   - 告警上报 (AlertReport - v3: 接收 vision-taskd alarm.event/alarm.enriched)
 *
 * @v3 Changes:
 *   - 移除本地模型扫描 (由 vision-taskd 提供 model.list)
 *   - 移除规则同步 (告警规则由 vision-taskd 内置)
 *   - 新增告警转发 (从 vision-taskd 事件到 Hub)
 *------------------------------------------------------------------------------
 */

package node

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/rivision/rivision_worker/worker_app/internal/ruleprog"
	"github.com/rivision/rivision_worker/worker_app/internal/serviceauth"
	"github.com/rivision/rivision_worker/worker_app/internal/store/sqlite"
	"github.com/rivision/rivision_worker/worker_app/pkg/buildinfo"
	"github.com/rivision/rivision_worker/worker_app/pkg/config"
	"github.com/rivision/rivision_worker/worker_app/pkg/logger"
)

type Status string

const (
	StatusOnline   Status = "online"
	StatusOffline  Status = "offline"
	StatusDegraded Status = "degraded"
)

type Manager struct {
	cfg     *config.Config
	dbStore *sqlite.Store
	client  *httpClient

	mu sync.RWMutex
	// status / metrics 由 mu 保护
	status  Status
	metrics *Metrics
	// activeStreams: 活跃流计数 (由 stream.Manager 周期性写入)
	activeStreams int
	// registeredNodeID: Hub 注册后返回的节点 ID
	registeredNodeID string
	// probe/connect bug FIX: 注册到 Hub 的 APIBase (用于 startup 自检).
	registeredAPIBase string

	stopCh chan struct{}
	wg     sync.WaitGroup
}

// ModelInfo 模型信息
type ModelInfo struct {
	ID     string `json:"id"`
	Task   string `json:"task"`
	Family string `json:"family"`
	Status string `json:"status"`
}

type Metrics struct {
	CPUPercent    float64 `json:"cpu_percent"`
	MemoryPercent float64 `json:"memory_percent"`
	NPUPercent    float64 `json:"npu_percent"`
	ActiveStreams int     `json:"active_streams"`
	FPSAvg        float64 `json:"fps_avg"`
}

// Capabilities Worker 上报的能力描述
type Capabilities struct {
	YoloEnabled   bool          `json:"yolo_enabled"`
	VlmEnabled    bool          `json:"vlm_enabled"`
	ClipEnabled   bool          `json:"clip_enabled"`
	MaxStreams    int           `json:"max_streams"`
	Models        []string      `json:"models"`          // 模型 ID 列表
	ModelConfigs  []ModelConfig `json:"model_configs"`   // 详细模型配置
}

// ModelConfig 模型详细配置
type ModelConfig struct {
	ModelID           string  `json:"model_id"`
	Type              string  `json:"type"`              // yolo, vlm, clip
	Version           string  `json:"version,omitempty"`
	Enabled           bool    `json:"enabled,omitempty"`
	Threshold         float64 `json:"threshold,omitempty"`
	IntervalSeconds   int     `json:"interval_seconds,omitempty"`
	StoreEmbedding    bool    `json:"store_embedding,omitempty"`
	GenerateThumbnail bool    `json:"generate_thumbnail,omitempty"`
	MinConfidence     float64 `json:"min_confidence,omitempty"`
	TopK              int     `json:"top_k,omitempty"`
}

type RegisterRequest struct {
	ID             string       `json:"id"`
	Name           string       `json:"name"`
	IP             string       `json:"ip"`
	Port           int          `json:"port"`
	Capabilities   []string     `json:"capabilities"`
	CapabilitiesV2 Capabilities `json:"capabilities_v2,omitempty"`
	MaxChannels    int          `json:"max_channels"`
	Models         []string     `json:"models"`

	// v2 扩展字段
	ProtocolVersion string    `json:"protocol_version,omitempty"`
	SoftwareVersion string    `json:"software_version,omitempty"`
	InstanceID      string    `json:"instance_id,omitempty"`
	Endpoints       Endpoints `json:"endpoints,omitempty"`
}

// Endpoints 表示 worker 暴露的多个端点
type Endpoints struct {
	APIBase string `json:"api_base,omitempty"`
	Metrics string `json:"metrics,omitempty"`
	AI      string `json:"ai,omitempty"`
	Stream  string `json:"stream,omitempty"`
	Media   string `json:"media,omitempty"`
}

type RegisterResponse struct {
	Success          bool     `json:"success"`
	NodeID           string   `json:"node_id"`
	AssignedChannels []string `json:"assigned_channels"`
	Config           struct {
		HeartbeatInterval int `json:"heartbeat_interval"`
		StreamTimeout     int `json:"stream_timeout"`
	} `json:"config"`
}

type HeartbeatRequest struct {
	NodeID    string   `json:"node_id"`
	Status    Status   `json:"status"`
	Metrics   *Metrics `json:"metrics,omitempty"`
	Timestamp int64    `json:"timestamp"`
}

type HeartbeatResponse struct {
	Success      bool          `json:"success"`
	PendingTasks []PendingTask `json:"pending_tasks"`
}

type PendingTask struct {
	Type     string `json:"type"`
	CameraID string `json:"camera_id"`
	Priority string `json:"priority"`
}

// ============================================================================
// 上报接口: 推理结果 & 告警
// ============================================================================

// InferenceReport 推理结果上报 (worker -> hub)
type InferenceReport struct {
	NodeID     string                 `json:"node_id"`
	StreamID   string                 `json:"stream_id"`
	CameraID   string                 `json:"camera_id"`
	Timestamp  int64                  `json:"timestamp"`
	Detections []Detection            `json:"detections"`
	VLMText    string                 `json:"vlm_text,omitempty"`        // P2-3 修复: 标准字段名
	VLMDesc    string                 `json:"vlm_description,omitempty"` // 兼容旧名
	ClipEmbDim int                    `json:"clip_embedding_dim,omitempty"`
	ClipVec    []float32              `json:"clip_vec,omitempty"` // P2-3 修复: 跨 worker 聚合用
	LatencyMs  int64                  `json:"latency_ms"`
	Metadata   map[string]interface{} `json:"metadata,omitempty"`
}

// Detection 单条检测上报
type Detection struct {
	DetectionID string  `json:"detection_id"`
	ClassID     int     `json:"class_id"`
	ClassName   string  `json:"class_name"`
	ClassZhName string  `json:"class_zh_name"`
	Confidence  float64 `json:"confidence"`
	BBox        *BBox   `json:"bbox,omitempty"` // 对齐 hub: 指针
}

// BBox 边界框
type BBox struct {
	X1 float64 `json:"x1"`
	Y1 float64 `json:"y1"`
	X2 float64 `json:"x2"`
	Y2 float64 `json:"y2"`
}

// AlertReport 告警上报 (worker -> hub)
type AlertReport struct {
	NodeID    string                 `json:"node_id"`
	StreamID  string                 `json:"stream_id"`
	CameraID  string                 `json:"camera_id"`
	Type      string                 `json:"type"`
	Level     string                 `json:"level"`
	Title     string                 `json:"title"`
	Message   string                 `json:"message"`
	AlarmID   string                 `json:"alarm_id"` // vision-taskd 业务幂等键，Hub 用作 upsert key
	RuleID    string                 `json:"rule_id,omitempty"`
	Thumbnail string                 `json:"thumbnail,omitempty"` // P2-2 修复: 顶级化
	Timestamp int64                  `json:"timestamp"`
	Metadata  map[string]interface{} `json:"metadata,omitempty"`
}

// StatusReportRequest 流状态上报请求
type StatusReportRequest struct {
	NodeID    string             `json:"node_id"`
	Streams   []StreamStatusInfo `json:"streams"`
	Timestamp int64              `json:"timestamp"`
}

type StreamStatusInfo struct {
	StreamID      string  `json:"stream_id"`
	CameraID      string  `json:"camera_id"`
	Status        string  `json:"status"`
	FPS           float64 `json:"fps"`
	NPUUsage      float64 `json:"npu_usage"`
	LastFrameTime int64   `json:"last_frame_time"`
}

// httpClient HTTP 客户端 (简化版)
type httpClient struct {
	baseURL string
	timeout time.Duration
	nodeID  string
	client  *http.Client
}

// NewHTTPClient 创建 HTTP 客户端
func NewHTTPClient(baseURL string, timeout time.Duration) *httpClient {
	return &httpClient{
		baseURL: baseURL,
		timeout: timeout,
		client: &http.Client{
			Timeout: timeout,
		},
	}
}

// SetNodeID 设置节点 ID
func (c *httpClient) SetNodeID(nodeID string) {
	c.nodeID = nodeID
}

// Get 发送 GET 请求
func (c *httpClient) Get(ctx context.Context, url string, result interface{}) error {
	req, err := http.NewRequestWithContext(ctx, "GET", url, nil)
	if err != nil {
		return err
	}
	if c.nodeID != "" {
		req.Header.Set("X-Node-ID", c.nodeID)
	}
	// ★ 服务身份: Hub 的 Worker 上报接口要求它 (与 Worker 管理 API 同一密钥).
	serviceauth.Apply(req)

	resp, err := c.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if result != nil {
		return json.NewDecoder(resp.Body).Decode(result)
	}
	return nil
}

// Post 发送 POST 请求 (简化实现)
func (c *httpClient) Post(ctx context.Context, url string, body interface{}, result interface{}) error {
	data, err := json.Marshal(body)
	if err != nil {
		return err
	}

	req, err := http.NewRequestWithContext(ctx, "POST", url, bytes.NewReader(data))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	if c.nodeID != "" {
		req.Header.Set("X-Node-ID", c.nodeID)
	}
	// ★ 服务身份: Hub 的 Worker 上报接口要求它.
	//   否则任意能访问 Hub 的客户端都能伪造告警 (写库 + WebSocket 广播).
	serviceauth.Apply(req)

	resp, err := c.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	// 简化: 假设返回 JSON
	if result != nil {
		return json.NewDecoder(resp.Body).Decode(result)
	}
	return nil
}

// NewManager 创建节点管理器
func NewManager(cfg *config.Config, dbStore *sqlite.Store) *Manager {
	// main.go 已按 YAML>env>fingerprint 优先级设置好 cfg.Worker.NodeID
	// 此处仅做防御性兜底: 如果 cfg 仍未设置, 才调用 ResolveStableNodeID()
	// 避免重复调用覆盖 main.go 中已确定的 node_id
	if cfg.Worker.NodeID == "" {
		cfg.Worker.NodeID = ResolveStableNodeID()
	}

	mgr := &Manager{
		cfg:     cfg,
		dbStore: dbStore,
		client:  NewHTTPClient(cfg.GetHubURL(), time.Duration(cfg.Server.Timeout)*time.Second),
		status:  StatusOffline,
		metrics: &Metrics{},
		stopCh:  make(chan struct{}),
	}
	mgr.client.SetNodeID(cfg.Worker.NodeID)
	return mgr
}

func (m *Manager) Start() error {
	m.mu.Lock()
	m.status = StatusOnline
	m.mu.Unlock()

	// 重试注册 (指数退避)
	var lastErr error
	retryCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	for attempt, delay := 0, time.Second; attempt < 6; attempt++ {
		if err := m.register(); err != nil {
			lastErr = err
			logger.Warn().Err(err).Int("attempt", attempt+1).
				Msg("Failed to register with Hub; will retry")
			select {
			case <-retryCtx.Done():
				lastErr = retryCtx.Err()
				break
			case <-time.After(delay):
				delay *= 2
				if delay > 10*time.Second {
					delay = 10 * time.Second
				}
			}
			continue
		}
		lastErr = nil
		break
	}
	if lastErr != nil {
		logger.Error().Err(lastErr).Msg("Failed to register with Hub")
		return lastErr
	}

	m.wg.Add(1)
	go m.heartbeatLoop()

	return nil
}

func (m *Manager) Stop() {
	close(m.stopCh)
	m.wg.Wait()

	m.mu.Lock()
	m.status = StatusOffline
	m.mu.Unlock()
}

func (m *Manager) register() error {
	ip := getOutboundIP()
	apiBase := fmt.Sprintf("http://%s:%d", ip, m.cfg.Server.Port)

	// 构建详细的模型配置
	modelConfigs := []ModelConfig{
		{
			ModelID: "yolov8n-k3",
			Type:     "yolo",
			Version:  "local-1",
			Enabled:  true,
		},
		{
			ModelID: "fastvlm-k3",
			Type:     "vlm",
			Version:  "local-1",
			Enabled:  true,
		},
		{
			ModelID: "cn-clip-k3",
			Type:     "clip",
			Version:  "local-1",
			Enabled:  true,
		},
	}

	req := RegisterRequest{
		ID:              m.cfg.Worker.NodeID,
		Name:            m.cfg.Worker.Name,
		IP:              ip,
		Port:            m.cfg.Server.Port,
		Capabilities:    []string{"yolo", "vlm", "clip"},
		CapabilitiesV2: Capabilities{
			YoloEnabled:  true,
			VlmEnabled:   true,
			ClipEnabled:  true,
			MaxStreams:   m.cfg.VisionTask.MaxTasks,
			Models:       []string{"yolov8n-k3", "fastvlm-k3", "cn-clip-k3"},
			ModelConfigs: modelConfigs,
		},
		MaxChannels:     m.cfg.VisionTask.MaxTasks,
		// ProtocolVersion 报告的是**本 worker 实际会说的话**, 不是一个常量。
		//
		// 此前这里硬编码 "v1", 而同一个二进制明明已经挂上了 v2 的规则程序
		// 端点 (internal/ruleprog) —— 于是 Hub 记录的版本与真实能力不符,
		// 运维没有任何办法从节点列表看出这个边缘支持 v2.
		//
		// 改成引用 ruleprog.ProtocolVersion 之后, 端点加进来, 版本自动跟上;
		// 不需要有人记得回来改这个字符串.
		ProtocolVersion: ruleprog.ProtocolVersion,
		SoftwareVersion: buildinfo.Version,
		InstanceID:      fmt.Sprintf("%s-%d", m.cfg.Worker.NodeID, time.Now().Unix()),
		Endpoints: Endpoints{
			APIBase: apiBase,
			Metrics: fmt.Sprintf("http://%s:%d/metrics", ip, m.cfg.Metrics.Port),
			// Stream: go2rtc RTSP 推流端点，供 Hub 组合 ffplay/vlc 的 RTSP URL
			Stream: fmt.Sprintf("rtsp://%s:%d", ip, m.cfg.Relay.RTSPPort),
			// Media: go2rtc HTTP API 端点，供 Hub 组合浏览器可访问的流 URL
			// Hub nginx 代理: /go2rtc/{ip}/api/stream.mp4?src=... -> http://{ip}:{api_port}/api/stream.mp4?src=...
			Media: fmt.Sprintf("http://%s:%d", ip, m.cfg.Relay.APIPort),
		},
	}

	var resp RegisterResponse
	regCtx, regCancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer regCancel()
	if err := m.client.Post(regCtx, m.cfg.GetHubURL()+"/nodes/register", req, &resp); err != nil {
		return fmt.Errorf("failed to register: %w", err)
	}

	m.client.SetNodeID(resp.NodeID)

	m.mu.Lock()
	m.status = StatusOnline
	m.registeredNodeID = resp.NodeID
	// probe/connect bug FIX: 保存注册的 APIBase, 供 startup 自检用.
	m.registeredAPIBase = apiBase
	m.mu.Unlock()

	logger.Info().Str("node_id", resp.NodeID).Bool("success", resp.Success).Msg("Registered with Hub")
	return nil
}

// GetRegisteredAPIBase 返回注册到 Hub 的 APIBase (probe/connect bug 自检用).
func (m *Manager) GetRegisteredAPIBase() string {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.registeredAPIBase
}

func (m *Manager) heartbeatLoop() {
	defer m.wg.Done()

	ticker := time.NewTicker(m.cfg.GetHeartbeatInterval())
	defer ticker.Stop()

	logger.Info().Dur("interval", m.cfg.GetHeartbeatInterval()).Msg("Heartbeat loop started")

	for {
		select {
		case <-m.stopCh:
			logger.Info().Msg("Heartbeat loop stopped")
			return
		case <-ticker.C:
			m.sendHeartbeatWithRetry()
		}
	}
}

func (m *Manager) sendHeartbeatWithRetry() {
	const maxRetries = 3
	backoff := 500 * time.Millisecond

	for attempt := 0; attempt <= maxRetries; attempt++ {
		if attempt > 0 {
			time.Sleep(backoff)
			backoff *= 2
		}
		if m.sendHeartbeat() {
			return
		}
	}

	logger.Error().Int("max_retries", maxRetries).Msg("Heartbeat failed after all retries")

	m.mu.Lock()
	m.status = StatusOffline
	m.mu.Unlock()

	// 心跳完全失败时自动触发重新注册
	// Hub 重启或网络断开后，worker 需要重新注册才能恢复正常通信
	logger.Warn().Msg("Attempting to re-register with Hub after heartbeat failure")
	if err := m.register(); err != nil {
		logger.Error().Err(err).Msg("Re-registration failed; will retry on next heartbeat cycle")
	} else {
		logger.Info().Msg("Re-registration successful")
	}
}

func (m *Manager) sendHeartbeat() bool {
	m.mu.RLock()
	status := m.status
	metrics := m.metrics
	m.mu.RUnlock()

	req := HeartbeatRequest{
		NodeID:    m.cfg.Worker.NodeID,
		Status:    status,
		Timestamp: time.Now().Unix(),
	}
	if metrics != nil {
		req.Metrics = &Metrics{
			CPUPercent:    metrics.CPUPercent,
			MemoryPercent: metrics.MemoryPercent,
			NPUPercent:    metrics.NPUPercent,
			ActiveStreams: metrics.ActiveStreams,
			FPSAvg:        metrics.FPSAvg,
		}
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	var resp HeartbeatResponse
	if err := m.client.Post(ctx, m.cfg.GetHubURL()+"/nodes/heartbeat", req, &resp); err != nil {
		logger.Debug().Err(err).Msg("Heartbeat send failed")
		return false
	}

	if len(resp.PendingTasks) > 0 {
		logger.Info().Interface("tasks", resp.PendingTasks).Msg("Received pending tasks from Hub")
	}

	// P3-FIX (2026-09-03): 心跳成功 → 同步 m.status = online。
	// 历史 bug: sendHeartbeatWithRetry 在 3 次失败时把 m.status 改成 StatusOffline，
	// 调 register() 重新注册。如果 register() 失败，状态留在 Offline；
	// 之后心跳 HTTP 成功，sendHeartbeat() 返回 true，但 sendHeartbeatWithRetry
	// 只是直接 return，不会重置状态。结果：
	//   - Hub 端：worker.status = online (正常)
	//   - Worker 进程：m.status = StatusOffline (实际)
	//   - IsRegistered() 返回 false → alert engine 上报告警被拒 (node not registered)
	m.mu.Lock()
	if m.status != StatusOnline {
		logger.Info().
			Str("prev_status", string(m.status)).
			Str("new_status", string(StatusOnline)).
			Msg("Heartbeat succeeded: restoring worker status to online")
		m.status = StatusOnline
	}
	m.mu.Unlock()

	return true
}

// ReportAlert 上报告警到 Hub (v3: 由 vision-taskd 事件触发)
func (m *Manager) ReportAlert(ctx context.Context, alert *AlertReport) error {
	if !m.IsRegistered() {
		return fmt.Errorf("node not registered with Hub")
	}
	if alert.NodeID == "" {
		alert.NodeID = m.cfg.Worker.NodeID
	}
	if alert.Level == "" {
		alert.Level = "warning"
	}
	if alert.Timestamp == 0 {
		alert.Timestamp = time.Now().Unix()
	}

	var resp struct {
		Success bool   `json:"success"`
		Error   string `json:"error,omitempty"`
	}
	if err := m.client.Post(ctx, m.cfg.GetHubURL()+"/nodes/alerts", alert, &resp); err != nil {
		return fmt.Errorf("failed to report alert: %w", err)
	}
	if !resp.Success {
		return fmt.Errorf("alert report failed: %s", resp.Error)
	}

	// 日志优化: 不再打印 "Alert reported to Hub" —
	// alert/engine.go 已在 sendToHub 成功路径打印 "alert sent to Hub successfully",
	// 失败时返回 error 由 caller 打印, 两条 info 日志完全重复.
	// 保留 Debug 日志便于排障 (默认日志级别下不可见).
	logger.Debug().
		Str("alarm_id", alert.AlarmID).
		Str("stream_id", alert.StreamID).
		Msg("ReportAlert: POST /nodes/alerts succeeded")
	return nil
}

// ReportInference 上报推理结果到 Hub
func (m *Manager) ReportInference(ctx context.Context, report *InferenceReport) error {
	if !m.IsRegistered() {
		return fmt.Errorf("node not registered with Hub")
	}
	if report.NodeID == "" {
		report.NodeID = m.cfg.Worker.NodeID
	}

	var resp struct {
		Success bool   `json:"success"`
		Error   string `json:"error,omitempty"`
	}
	if err := m.client.Post(ctx, m.cfg.GetHubURL()+"/nodes/inferences", report, &resp); err != nil {
		return fmt.Errorf("failed to report inference: %w", err)
	}
	if !resp.Success {
		return fmt.Errorf("inference report failed: %s", resp.Error)
	}

	logger.Debug().
		Str("node_id", report.NodeID).
		Str("stream_id", report.StreamID).
		Int("detections", len(report.Detections)).
		Msg("Inference reported to Hub")
	return nil
}

// ReportStatus 上报流状态到 Hub
func (m *Manager) ReportStatus(ctx context.Context, report *StatusReportRequest) error {
	if !m.IsRegistered() {
		return fmt.Errorf("node not registered with Hub")
	}
	if report.NodeID == "" {
		report.NodeID = m.cfg.Worker.NodeID
	}
	if report.Timestamp == 0 {
		report.Timestamp = time.Now().Unix()
	}

	var resp struct {
		Success       bool   `json:"success"`
		StreamsSynced int    `json:"streams_synced"`
		Error         string `json:"error,omitempty"`
	}
	if err := m.client.Post(ctx, m.cfg.GetHubURL()+"/status/report", report, &resp); err != nil {
		return fmt.Errorf("failed to report status: %w", err)
	}
	if !resp.Success {
		return fmt.Errorf("status report failed: %s", resp.Error)
	}
	logger.Debug().
		Str("node_id", report.NodeID).
		Int("streams", len(report.Streams)).
		Int("synced", resp.StreamsSynced).
		Msg("Status reported to Hub")
	return nil
}

// UpdateMetrics 更新指标
func (m *Manager) UpdateMetrics(metrics *Metrics) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.metrics = metrics
}

// SetActiveStreamCount 设置活跃流数量
func (m *Manager) SetActiveStreamCount(n int) {
	m.mu.Lock()
	m.activeStreams = n
	m.mu.Unlock()
}

// ActiveStreamCount 获取活跃流数量
func (m *Manager) ActiveStreamCount() int {
	m.mu.RLock()
	n := m.activeStreams
	m.mu.RUnlock()
	return n
}

// GetMetrics 获取指标
func (m *Manager) GetMetrics() *Metrics {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.metrics
}

func (m *Manager) GetStatus() Status {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.status
}

// GetNodeID 获取当前注册的节点 ID
func (m *Manager) GetNodeID() string {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if m.registeredNodeID != "" {
		return m.registeredNodeID
	}
	return m.cfg.Worker.NodeID // 回退到配置中的 NodeID
}

// GetConfigNodeID 获取配置的节点 ID
func (m *Manager) GetConfigNodeID() string {
	return m.cfg.Worker.NodeID
}

func (m *Manager) IsRegistered() bool {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.status != StatusOffline
}

// getOutboundIP 探测本机出口 IP
func getOutboundIP() string {
	conn, err := net.Dial("udp", "8.8.8.8:80")
	if err == nil {
		defer conn.Close()
		if addr, ok := conn.LocalAddr().(*net.UDPAddr); ok && addr.IP != nil {
			ip := addr.IP.String()
			if ip != "" && ip != "0.0.0.0" && ip != "<nil>" {
				return ip
			}
		}
	}
	return ""
}

// VerifyRegisteredIPReachable startup 时验证注册到 Hub 的 IP 实际可达.
//
// probe/connect bug (2026-08-31) FIX: 用户报告 "worker probe failed: dial tcp 10.5.90.162:9181: connect: connection refused",
// 根本原因之一是 worker 注册到 Hub 的 IP 不可达:
//   场景 A: 多网卡机器, getOutboundIP 返回 docker bridge IP (172.17.0.x), Hub 端无法连接.
//   场景 B: worker 实际 IP 是 10.5.90.162 但监听在 127.0.0.1 (worker 配置错误绑定本地).
//   场景 C: worker 重启后 DHCP 换了 IP, 旧 IP 已不可达, Hub 端缓存旧 IP.
//
// 修复: 注册成功后, 自己用 net.Dial 试连自己的 APIBase, 验证是否真的可达.
//   失败仅 log warn (不阻断), 提示用户检查网络/配置.
func VerifyRegisteredIPReachable(apiBase string, timeoutSec int) error {
	if apiBase == "" {
		return fmt.Errorf("apiBase is empty")
	}
	// apiBase 形如 "http://10.5.90.162:9181", 解析出 host:port.
	u, parseErr := url.Parse(apiBase)
	if parseErr != nil {
		return fmt.Errorf("parse apiBase: %w", parseErr)
	}
	host := u.Hostname()
	port := u.Port()
	if host == "" || port == "" {
		return fmt.Errorf("invalid apiBase: missing host or port")
	}

	dialer := &net.Dialer{Timeout: time.Duration(timeoutSec) * time.Second}
	conn, err := dialer.Dial("tcp", net.JoinHostPort(host, port))
	if err != nil {
		return fmt.Errorf("dial %s:%s failed: %w", host, port, err)
	}
	conn.Close()
	return nil
}

// unused imports
var (
	_ = io.ReadAll
	_ = strings.Contains
)
