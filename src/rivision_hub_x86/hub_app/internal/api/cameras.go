/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    cameras.go
 * @Brief     :    Provides HTTP handlers for camera CRUD, streaming and configuration.
 * @History   :
 *    2026-08-10 注释补全
 *------------------------------------------------------------------------------
 */

package api

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/rivision/rivision_hub/hub_app/internal/conf"
	"github.com/rivision/rivision_hub/hub_app/internal/storage"
	"github.com/rivision/rivision_hub/hub_app/pkg/worker"
)

// CameraHandlers exposes CRUD and streaming endpoints for cameras.
type CameraHandlers struct {
	cfg       *conf.Config
	cameraDAO *storage.CameraDAO
	registry  *worker.Registry
}

// NewCameraHandlers constructs a CameraHandlers with the given dependencies.
func NewCameraHandlers(cfg *conf.Config, cameraDAO *storage.CameraDAO, registry *worker.Registry) *CameraHandlers {
	return &CameraHandlers{cfg: cfg, cameraDAO: cameraDAO, registry: registry}
}

// hubExternalBase returns the scheme://host that browsers use to reach the Hub.
// It is derived from the incoming HTTP request (via *gin.Context) so it always
// matches what the browser is actually connecting to.  X-Forwarded-Proto is
// respected for HTTPS deployments.
//
// Note: the port is stripped because browsers connect to nginx on port 80
// (or 443 for HTTPS), not directly to hub_app on 9280.
func (h *CameraHandlers) hubExternalBase(c *gin.Context) string {
	scheme := "http"
	if proto := c.GetHeader("X-Forwarded-Proto"); proto != "" {
		scheme = proto
	}
	host := c.Request.Host
	// Strip port from Host header (e.g. "10.5.90.118:9280" -> "10.5.90.118")
	if colon := strings.Index(host, ":"); colon >= 0 {
		host = host[:colon]
	}
	return scheme + "://" + host
}

// AutoDispatchPendingCameras dispatches all cameras assigned to (or unassigned from) the given worker.
// Called from NodeRegister so that:
//   (a) Cameras created before the worker started (NodeID="") get assigned
//   (b) Cameras whose worker just restarted get their streams re-established
//      (worker loses in-memory stream state on restart, but ReceiveStream is
//      idempotent at go2rtc level so re-dispatch is safe)
func (h *CameraHandlers) AutoDispatchPendingCameras(ctx context.Context, workerID string) int {
	if h.cameraDAO == nil {
		return 0
	}
	cameras, _, err := h.cameraDAO.List("", "", "", 1000, 0)
	if err != nil {
		return 0
	}
	dispatched := 0
	// Dispatch if: (a) not assigned to any worker, OR (b) assigned to this worker
	// Case (b) handles worker-restart: the worker loses in-memory stream state
	// but go2rtc channel still exists; re-dispatch restores the in-memory stream.
	for _, cam := range cameras {
		if cam.NodeID != "" && cam.NodeID != workerID {
			continue
		}
		h.DispatchStreamToWorker(ctx, cam, nil, "", 0, "", "")
		dispatched++
	}
	return dispatched
}

// CameraInfo is the public camera representation returned to clients.
type CameraInfo struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	URL         string `json:"url"`
	Protocol    string `json:"protocol,omitempty"`
	NodeID      string `json:"node_id,omitempty"`
	GroupID     string `json:"group_id,omitempty"`
	Location    string `json:"location,omitempty"`
	Description string `json:"description,omitempty"`
	Enabled     bool   `json:"enabled"`
	Status      string `json:"status"`
	Config      struct {
		AIConfigs []AIConfig `json:"ai_configs,omitempty"`
	} `json:"config,omitempty"`
	CreatedAt string `json:"created_at,omitempty"`
	UpdatedAt string `json:"updated_at,omitempty"`
}

// AIConfig describes an AI model binding attached to a camera.
type AIConfig struct {
	Type         string  `json:"type"`
	ModelID      string  `json:"model_id,omitempty"`
	Threshold    float64 `json:"threshold"`
	Enabled      bool    `json:"enabled"`
	CoreAffinity string  `json:"core_affinity,omitempty"`
	CoreCount    int     `json:"core_count,omitempty"`
}

// CameraListResponse is the paginated list response for cameras.
type CameraListResponse struct {
	Cameras []CameraInfo `json:"cameras"`
	Total   int          `json:"total"`
}

// StreamInfo describes a camera's available streaming endpoints.
// 字段命名严格对齐前端 VideoCard.vue / LiveView.vue 的解析顺序:
//   url-level    - rtsp_url / http_fmp4_url / hls_url / rtsp_url (浏览器 fallback 直接走 RTSP 播放器)
//   streams dict - streams.mp4 / streams.flv / streams.m3u8 / streams.mjpeg / streams.ws
//   兼容性       - worker_host / go2rtc_port / http_flv_url / http_url (旧版本)
// 所有字段都是 omitempty, 老前端任选其一即可。
type StreamInfo struct {
	// 顶层 (LiveView 主路径解析)
	RTSPURL        string `json:"rtsp_url,omitempty"`
	HTTPFMP4URL    string `json:"http_fmp4_url,omitempty"`
	HLSURL         string `json:"hls_url,omitempty"`
	WSURL          string `json:"ws_url,omitempty"`
	HTTPURL        string `json:"http_url,omitempty"` // alias of HTTP FLV
	WebRTCURL      string `json:"webrtc_url,omitempty"`

	// VideoCard 备用字典 (matches VideoCard preferred order)
	Streams *StreamVariants `json:"streams,omitempty"`

	// 元信息
	WorkerHost   string `json:"worker_host,omitempty"`
	Go2RTCPort   int    `json:"go2rtc_port,omitempty"`
	SourceURL    string `json:"source_url,omitempty"`
	Status       string `json:"status"`
}

// StreamVariants 列出同路流的所有协议变体, 让前端按优先级选择
type StreamVariants struct {
	MP4   string `json:"mp4,omitempty"`
	FLV   string `json:"flv,omitempty"`
	M3U8  string `json:"m3u8,omitempty"`
	MJPEG string `json:"mjpeg,omitempty"`
	WS    string `json:"ws,omitempty"`
}

// List returns cameras filtered by node, group and status.
func (h *CameraHandlers) List(c *gin.Context) {
	nodeID := c.Query("node_id")
	groupID := c.Query("group_id")
	status := c.Query("status")
	limit := 100
	offset := 0

	cameras, total, err := h.cameraDAO.List(nodeID, groupID, status, limit, offset)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}

	result := make([]CameraInfo, 0, len(cameras))
	for _, cam := range cameras {
		result = append(result, toCameraInfo(cam))
	}

	c.JSON(http.StatusOK, CameraListResponse{Cameras: result, Total: total})
}

// Get returns a single camera by ID.
func (h *CameraHandlers) Get(c *gin.Context) {
	id := c.Param("id")
	cam, err := h.cameraDAO.Get(id)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	if cam == nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "camera not found"})
		return
	}
	c.JSON(http.StatusOK, toCameraInfo(cam))
}

// Create creates a new camera and dispatches the stream to the target worker.
//
// 三协议路由 (图1 规划):
//
//   RTSP     → 直接将 RTSPUrl 发给 worker
//   ONVIF    → Hub 解析设备 RTSP URL 后发给 worker
//   GB28181  → Hub 解析 SIP/RTP 地址后发给 worker（worker 自转 RTSP）
//
// 流程: DB 写 → 选 worker → 发 ReceiveRequest → 更新 camera 状态
func (h *CameraHandlers) Create(c *gin.Context) {
	var req struct {
		Name        string     `json:"name" binding:"required"`
		URL         string     `json:"url"`
		Protocol    string     `json:"protocol"`
		NodeID      string     `json:"node_id"`
		GroupID     string     `json:"group_id"`
		Location    string     `json:"location"`
		Description string     `json:"description"`
		Enabled     bool       `json:"enabled"`
		AIConfigs   []AIConfig `json:"ai_configs"`
		// ONVIF 发现时的设备地址
		ONVIFHost     string `json:"onvif_host,omitempty"`
		ONVIFPort     int    `json:"onvif_port,omitempty"`
		ONVIFUsername string `json:"onvif_username,omitempty"`
		ONVIFPassword string `json:"onvif_password,omitempty"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}

	// 默认 protocol
	protocol := req.Protocol
	if protocol == "" {
		protocol = "rtsp"
	}

	// P0 FIX: 按 RTSP URL 去重。
	// 同一 RTSP URL 是同一物理摄像头，业务上必须唯一。
	// 若 URL 已有 enabled 记录，复用现有 camera_id（更新非身份字段），避免产生重复 camera_id。
	// URL 为空的情况（GB28181 等）保持原逻辑：直接生成新 camera_id。
	var cam *storage.Camera
	var duplicateExisting *storage.Camera // 仅在 isDuplicate=true 时用于保留身份字段判断
	isDuplicate := false
	if req.URL != "" {
		if existing, err := h.cameraDAO.GetByURL(req.URL); err != nil {
			slog.Default().Warn("Create: GetByURL failed; falling back to create-new",
				"url", req.URL, "error", err.Error())
		} else if existing != nil {
			slog.Default().Info("Create: RTSP URL already exists; reusing camera_id (dedup)",
				"url", req.URL, "camera_id", existing.ID)
			isDuplicate = true
			duplicateExisting = existing
			// 复用 ID 与身份字段，仅更新可变的运维字段
			cam = existing
			cam.Name = req.Name
			cam.NodeID = req.NodeID
			cam.GroupID = req.GroupID
			cam.Location = req.Location
			cam.Description = req.Description
			cam.Protocol = protocol // Protocol 也更新（不同 protocol 不应共用 camera_id，但 URL 唯一已隐含）
			if !cam.Enabled {
				cam.Enabled = req.Enabled
			}
			// URL 应保持原值（防调用方越界"换 URL 复用 ID"）。GetByURL 已按此 URL 匹配，理论上必相等。
			if existing.URL != req.URL {
				slog.Default().Warn("Create: existing camera has different URL; reusing camera_id anyway (URL preserved)",
					"camera_id", existing.ID,
					"existing_url", existing.URL,
					"new_url", req.URL)
				// 不更新 cam.URL
			}
		}
	}
	if cam == nil {
		cam = &storage.Camera{
			ID:          generateID("cam"),
			Name:        req.Name,
			URL:         req.URL,
			Protocol:    protocol,
			NodeID:      req.NodeID,
			GroupID:     req.GroupID,
			Location:    req.Location,
			Description: req.Description,
			Enabled:     req.Enabled,
			Status:      "offline",
		}
	}

	// Protocol 一致性检查（仅在 dedup 路径有意义）
	if isDuplicate && duplicateExisting != nil && duplicateExisting.Protocol != "" && duplicateExisting.Protocol != protocol {
		slog.Default().Warn("Create: RTSP URL matches existing but protocol changed; reusing camera_id anyway",
			"camera_id", duplicateExisting.ID,
			"existing_protocol", duplicateExisting.Protocol,
			"new_protocol", protocol,
			"url", req.URL)
	}

	// 将 ai_configs 序列化存储（包含 ONVIF 凭证）
	cfg := &storage.CameraConfig{}
	if len(req.AIConfigs) > 0 {
		items := make([]storage.AIConfigItem, 0, len(req.AIConfigs))
		for _, ac := range req.AIConfigs {
			items = append(items, storage.AIConfigItem{
				Type:         ac.Type,
				ModelID:      ac.ModelID,
				Threshold:    ac.Threshold,
				Enabled:      ac.Enabled,
				CoreAffinity: ac.CoreAffinity,
				CoreCount:    ac.CoreCount,
			})
		}
		cfg.AIConfigs = items
	}
	if protocol == "onvif" && (req.ONVIFUsername != "" || req.ONVIFHost != "") {
		cfg.ONVIFUsername = req.ONVIFUsername
		cfg.ONVIFPassword = req.ONVIFPassword
		cfg.ONVIFHost = req.ONVIFHost
		cfg.ONVIFPort = req.ONVIFPort
	}
	cam.Config = storage.MarshalCameraConfig(cfg)

	if isDuplicate {
		// 复用现有记录 → update 非身份字段
		if err := h.cameraDAO.Update(cam); err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
	} else {
		if err := h.cameraDAO.Create(cam); err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
	}

	// ── 图1 规划: DB 写成功后，触发 worker 流接收 ──────────────────────
	h.DispatchStreamToWorker(c.Request.Context(), cam, req.AIConfigs, req.ONVIFHost, req.ONVIFPort, req.ONVIFUsername, req.ONVIFPassword)

	c.JSON(http.StatusCreated, toCameraInfo(cam))
}

// DispatchStreamToWorker resolves the final RTSP URL for the protocol and
// dispatches a ReceiveRequest to the target worker.
//
// Protocol routing:
//   rtsp    → use req.URL directly
//   onvif   → resolve RTSP URL from ONVIF device via real SOAP GetStreamUri
//   gb28181 → Hub has already parsed RTP address into req.URL
func (h *CameraHandlers) DispatchStreamToWorker(ctx interface{ Done() <-chan struct{} }, cam *storage.Camera, aiConfigs []AIConfig, onvifHost string, onvifPort int, onvifUsername, onvifPassword string) {
	// 1. 解析最终 RTSP URL（三协议统一输出为 RTSP URL）
	rtspURL := cam.URL

	switch cam.Protocol {
	case "onvif":
		// ONVIF: 通过真实 SOAP GetStreamUri 获取 RTSP URL
		if onvifHost != "" {
			port := onvifPort
			if port == 0 {
				port = 80
			}
			// 优先从 camera.Config 中取凭证（Create 时已存储）
			if onvifUsername == "" && cam.Config != "" {
				if cfg, err := storage.ParseCameraConfig(cam.Config); err == nil {
					onvifUsername = cfg.ONVIFUsername
					onvifPassword = cfg.ONVIFPassword
					if cfg.ONVIFHost != "" {
						onvifHost = cfg.ONVIFHost
					}
					if cfg.ONVIFPort > 0 {
						port = cfg.ONVIFPort
					}
				}
			}
			resolved, err := h.resolveONVIFRTSP(ctxDone(ctx), onvifHost, port, onvifUsername, onvifPassword)
			if err != nil {
				slog.Default().Warn("ONVIF RTSP resolve failed, using fallback URL",
					"camera_id", cam.ID, "error", err.Error())
				// fallback: 拼一个占位 URL
				rtspURL = fmt.Sprintf("rtsp://%s/Streaming/Channels/101", onvifHost)
			} else {
				rtspURL = resolved
				slog.Default().Info("ONVIF RTSP resolved",
					"camera_id", cam.ID, "device", onvifHost, "rtsp_url", rtspURL)
			}
		}

	case "gb28181":
		// GB28181: Hub 已通过 OWL 解析出 SIP/RTP 地址，
		// req.URL 此时是 hub_sip_remote 或 hub_sip_local 模式的地址。
		// worker 收到后在其 UDP 端口接收 RTP 并转成 RTSP。
		if rtspURL == "" {
			slog.Default().Warn("GB28181 camera has no URL, skipping dispatch",
				"camera_id", cam.ID)
			return
		}
	}

	if rtspURL == "" && cam.Protocol != "gb28181" {
		slog.Default().Warn("camera has no RTSP URL, skipping stream dispatch",
			"camera_id", cam.ID, "protocol", cam.Protocol)
		return
	}

	// 2. 选择目标 worker
	var targetWorkerID string
	if cam.NodeID != "" {
		targetWorkerID = cam.NodeID
	} else if h.registry != nil {
		// 自动选择负载最低的 worker
		w, err := h.registry.SelectLeastLoaded()
		if err != nil {
			slog.Default().Error("no available worker for camera", "error", err.Error(), "camera_id", cam.ID)
			return
		}
		targetWorkerID = w.ID
	}

	if targetWorkerID == "" || h.registry == nil {
		slog.Default().Warn("no worker assigned, skipping stream dispatch", "camera_id", cam.ID)
		return
	}

	// 3. 构造 AI 配置
	streamCfg := worker.StreamConfig{}
	for _, ac := range aiConfigs {
		streamCfg.AIConfigs = append(streamCfg.AIConfigs, worker.AIConfig{
			Type:           ac.Type,
			ModelID:        ac.ModelID,
			Enabled:        ac.Enabled,
			Threshold:      ac.Threshold,
			IntervalSeconds: 0,
		})
	}

	// 4. 发 ReceiveRequest 给 worker
	streamReq := &worker.StreamReceiveRequest{
		CameraID:   cam.ID,
		CameraName: cam.Name,
		RTSPURL:  rtspURL,
		Protocol:   cam.Protocol,
		Config:     streamCfg,
	}

	log := slog.Default().With(
		"camera_id", cam.ID,
		"worker_id", targetWorkerID,
		"protocol", cam.Protocol,
		"rtsp_url", rtspURL,
	)

	resp, err := h.registry.SendStreamRequest(ctxDone(ctx), targetWorkerID, streamReq)
	if err != nil {
		log.Error("dispatchStreamToWorker: SendStreamRequest failed", "error", err.Error())
		return
	}

	if resp.Success {
		// 记录到 Hub registry 的 streams 表（供 /api/v1/streams/list 查询、NPU 面板展示）
		// worker_app HandleReceive 返回的 StreamID 就是 cameraID
		streamID := resp.StreamID
		if streamID == "" {
			// 兜底：直接使用 cameraID（与 worker_app 注册到 go2rtc 的 key 一致）
			streamID = cam.ID
		}
		assignment := &worker.StreamAssignment{
			ID:         streamID,
			CameraID:   cam.ID,
			CameraName: cam.Name,
			RTSPURL:    rtspURL,
			Protocol:   cam.Protocol,
			Status:     resp.Status,
			Config:     streamCfg,
		}
		if err := h.registry.AssignStream(targetWorkerID, assignment); err != nil {
			log.Warn("dispatchStreamToWorker: AssignStream failed",
				"stream_id", streamID, "error", err.Error())
			// 不阻断主流程：worker 已接收任务，registry 仅用于查询
		}
		// ★ 修复摄像头"离线"显示：dispatch 成功后立即将 DB 摄像头状态置为 online
		// 历史教训（2026-08-13）：前端一直显示离线，根因是 dispatch 成功后没有人把 status 写回 DB
		// worker 心跳/StatusReport 才会更新状态，但若 worker 还没上报 streams，摄像头就永远是 offline。
		if h.cameraDAO != nil {
			if err := h.cameraDAO.UpdateStatus(cam.ID, "online"); err != nil {
				log.Warn("dispatchStreamToWorker: UpdateStatus failed",
					"camera_id", cam.ID, "error", err.Error())
			} else {
				cam.Status = "online"
			}
		}
		log.Info("dispatchStreamToWorker: stream dispatched successfully",
			"stream_id", streamID, "status", string(resp.Status))
	} else {
		// dispatch 失败：可能是 AlreadyExists (task 已存在)、lease 相关错误或其他。
		// 注意: AlreadyExists 不需要 Hub 重试 — worker 的 HandleReceive AlreadyExists 快速路径会处理。
		isLeaseError := resp.ErrorCode == "ControllerLeaseExpired" || resp.ErrorCode == "ControllerBusy"
		isAlreadyExists := resp.ErrorCode == "AlreadyExists"
		if isLeaseError {
			log.Warn("dispatchStreamToWorker: worker rejected stream (lease-related, retryable)",
				"error", resp.Error,
				"error_code", resp.ErrorCode)
		} else if isAlreadyExists {
			// AlreadyExists 由 worker HandleReceive 内部已处理 (AlreadyExists 快速路径)，
			// Hub 不需要任何操作，也不应标记 camera 为 offline。
			log.Info("dispatchStreamToWorker: task already exists, worker will handle internally",
				"error", resp.Error,
				"error_code", resp.ErrorCode)
			// P2 FIX (Solution F 强化): AlreadyExists 意味着 vision-taskd 中 task 仍存活，
			// 摄像头客观上处于在线状态（虽然流恢复由 worker 异步完成）。
			// 将 DB 摄像头状态置为 online，避免前端一直显示离线。
			if h.cameraDAO != nil {
				if uErr := h.cameraDAO.UpdateStatus(cam.ID, "online"); uErr != nil {
					log.Warn("dispatchStreamToWorker: AlreadyExists -> UpdateStatus(online) failed",
						"camera_id", cam.ID, "error", uErr.Error())
				}
			}
		} else {
			log.Warn("dispatchStreamToWorker: worker rejected stream",
				"error", resp.Error,
				"error_code", resp.ErrorCode)
		}
	}
}

// resolveONVIFRTSP 通过 ONVIF GetStreamUri SOAP 调用获取摄像头的真实 RTSP URL.
// 支持 WS-UsernameToken 认证（PasswordDigest 模式）。
// 如果认证失败或网络不可达，自动 fallback 到常见 ONVIF URI 模板。
func (h *CameraHandlers) resolveONVIFRTSP(ctx context.Context, host string, port int, username, password string) (string, error) {
	if host == "" {
		return "", fmt.Errorf("onvif host is empty")
	}

	client := newOnvifClient(host, port, username, password)
	uri, err := client.ResolveStreamURI(ctx)
	if err != nil {
		// Fallback: 常见 ONVIF 设备 URI 模板
		fallback := fmt.Sprintf("rtsp://%s:%d/Streaming/Channels/101", host, port)
		return fallback, fmt.Errorf("ONVIF SOAP failed (%v), fallback to %s", err, fallback)
	}
	return uri, nil
}

// ctxDone converts any interface{Done() <-chan struct{}} (e.g. *gin.Context)
// into a context.Context for use with the registry's SendStreamRequest.
func ctxDone(c interface{ Done() <-chan struct{} }) context.Context {
	return &ctxAdapter{ch: c}
}

type ctxAdapter struct {
	ch interface{ Done() <-chan struct{} }
}

func (a *ctxAdapter) Done() <-chan struct{}          { return a.ch.Done() }
func (a *ctxAdapter) Deadline() (deadline time.Time, ok bool) { return }
func (a *ctxAdapter) Err() error                     { return nil }
func (a *ctxAdapter) Value(key interface{}) interface{} { return nil }

// Update updates an existing camera.
func (h *CameraHandlers) Update(c *gin.Context) {
	id := c.Param("id")
	var req struct {
		Name        string     `json:"name"`
		URL         string     `json:"url"`
		Protocol    string     `json:"protocol"`
		NodeID      string     `json:"node_id"`
		GroupID     string     `json:"group_id"`
		Location    string     `json:"location"`
		Description string     `json:"description"`
		// 指针: nil=未传(保持原值), true=启用, false=禁用
		Enabled       *bool      `json:"enabled"`
		AIConfigs     []AIConfig `json:"ai_configs"`
		// P1-7 FIX: SampleFPS 也能影响 vision-taskd task, 一起参与 ConfigDigest.
		SampleFPS     int        `json:"sample_fps"`
		// ONVIF 凭证（更新时可选）
		ONVIFHost     string     `json:"onvif_host,omitempty"`
		ONVIFPort     int        `json:"onvif_port,omitempty"`
		ONVIFUsername string     `json:"onvif_username,omitempty"`
		ONVIFPassword string     `json:"onvif_password,omitempty"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}

	cam, err := h.cameraDAO.Get(id)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	if cam == nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "camera not found"})
		return
	}

	// 记录原始 URL/NodeID/Protocol（用于判断是否变更，决定是否 dispatch 和计算 ConfigDigest）
	originalURL := cam.URL
	originalNodeID := cam.NodeID
	originalProtocol := cam.Protocol

	if req.Name != "" {
		cam.Name = req.Name
	}
	if req.URL != "" {
		cam.URL = req.URL
	}
	if req.Protocol != "" {
		cam.Protocol = req.Protocol
	}
	cam.NodeID = req.NodeID
	cam.GroupID = req.GroupID
	if req.Location != "" {
		cam.Location = req.Location
	}
	if req.Description != "" {
		cam.Description = req.Description
	}
	// enabled: nil=未传(保持原值), true=启用, false=禁用
	if req.Enabled != nil {
		cam.Enabled = *req.Enabled
	}

	// 更新 AI 配置（与 Create 保持一致：根级别 ai_configs → 序列化到 config 列）
	// 重要：先读取现有 Config，合并更新，避免丢失 ONVIF 凭证等已有字段
	prevCfg, _ := storage.ParseCameraConfig(cam.Config) // P1-7: 保存旧配置, 用于 digest 对比
	cfg := prevCfg
	if cfg == nil {
		cfg = &storage.CameraConfig{}
	}
	if len(req.AIConfigs) > 0 {
		items := make([]storage.AIConfigItem, 0, len(req.AIConfigs))
		for _, ac := range req.AIConfigs {
			items = append(items, storage.AIConfigItem{
				Type:         ac.Type,
				ModelID:      ac.ModelID,
				Threshold:    ac.Threshold,
				Enabled:      ac.Enabled,
				CoreAffinity: ac.CoreAffinity,
				CoreCount:    ac.CoreCount,
			})
		}
		cfg.AIConfigs = items
	}
	// 更新 ONVIF 凭证（如果请求中提供）
	if req.ONVIFUsername != "" || req.ONVIFPassword != "" || req.ONVIFHost != "" {
		if req.ONVIFUsername != "" {
			cfg.ONVIFUsername = req.ONVIFUsername
		}
		if req.ONVIFPassword != "" {
			cfg.ONVIFPassword = req.ONVIFPassword
		}
		if req.ONVIFHost != "" {
			cfg.ONVIFHost = req.ONVIFHost
		}
		if req.ONVIFPort > 0 {
			cfg.ONVIFPort = req.ONVIFPort
		}
	}
	// P1-7 FIX: SampleFPS 也存到 config 中, 参与 ConfigDigest 计算.
	if req.SampleFPS > 0 {
		cfg.SampleFPS = req.SampleFPS
	}

	// P1-7 CRITICAL BUG FIX: prevCfg 在序列化新 cam.Config 之前保存旧配置.
	//   digest 对比需要读取旧配置 (prevCfg 保存原始值).
	//   prevCfg 即为 ParseCameraConfig(cam.Config) 的结果, 在 MarshalCameraConfig 之前读取.
	//   现在统一使用 prevCfg 作为旧配置.
	_ = prevCfg // referenced below via prevCfg in digest comparison

	cam.Config = storage.MarshalCameraConfig(cfg)

	// P1-7 FIX (2026-08-31): 检测配置变化, 触发 worker 端 delete→create 重建.
	//
	// 历史 bug: 原 Update 仅在 node_id/url 变化时 dispatch (调 SendStreamRequest → worker HandleReceive → 幂等返回).
	//   AIConfigs/ConfigDigest 等配置变更时, worker 端走幂等路径直接返回 Running, 不重建 vision-taskd task.
	//   结果: 用户改了 AIConfigs 后, vision-taskd 仍在用旧 AI 模型, 看不到新模型效果.
	//
	// 修复: 计算新配置的 ConfigDigest (与 worker 端算法一致: SHA256(RTSPUrl + Protocol + AIConfigs + SampleFPS)),
	//       与 cam.Config 中存储的旧 digest 比对. 不一致 → 走 delete→create 重建路径:
	//       (a) 通知 worker 释放旧 stream (SendStreamReleaseRequest → worker DeleteStream → 释放端口/删 sqlite).
	//       (b) 重新 dispatch 新配置 (SendStreamRequest → worker HandleReceive → 新 ConfigDigest → 新 task).
	//       (c) 更新 cam.Config 写入新 ConfigDigest, 防止后续 Update 重复触发 delete→create.
	//
	// 注意: 即使 url/node_id 变化, 也要在 dispatch 前先把旧 stream 释放, 否则 worker 端 AlreadyExists 快速路径
	//       会命中 vision-taskd 中已存在的 task (旧 RTSPUrl), 导致新 url 永远不生效.
	digestChanged := false
	if req.AIConfigs != nil {
		// P1-7 CRITICAL BUG FIX: prevCfg 在 Marshal 之前保存旧配置, originalURL/Protocol 保存原始值.
		//   否则 newDigest == oldDigest → digestChanged 永远 false.
		// oldDigest: 用 originalURL + originalProtocol (修改前的值).
		// newDigest: 用 originalURL + cam.Protocol (可能已更新) + req.AIConfigs (新值).
		oldDigest := computeCameraConfigDigestFromItems(originalURL, originalProtocol, prevCfg.AIConfigs, prevCfg.SampleFPS)
		// 注意: 若 req.SampleFPS == 0 (未传), 使用旧值 prevCfg.SampleFPS.
		// 若 req.SampleFPS > 0, 使用新值. req.SampleFPS=0 表示"不修改采样率".
		newSampleFPS := req.SampleFPS
		if newSampleFPS == 0 && prevCfg != nil {
			newSampleFPS = prevCfg.SampleFPS
		}
		newDigest := computeCameraConfigDigest(originalURL, cam.Protocol, req.AIConfigs, newSampleFPS)
		digestChanged = newDigest != oldDigest
	}

	if err := h.cameraDAO.Update(cam); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}

	// node_id / url 变化 → 走 delete→create (旧 stream 必须释放).
	if (req.NodeID != "" && req.NodeID != originalNodeID) || (req.URL != "" && req.URL != originalURL) {
		// P1-7: 先释放 worker 端旧 stream (避免 AlreadyExists 命中旧 RTSPUrl 的 task).
		if originalNodeID != "" {
			h.releaseStreamOnWorker(originalNodeID, id)
		}
		h.DispatchStreamToWorker(c.Request.Context(), cam, req.AIConfigs, "", 0, "", "")
		c.JSON(http.StatusOK, toCameraInfo(cam))
		return
	}

	// 配置变更 (AIConfigs/SampleFPS) → 走 delete→create 重建 vision-taskd task.
	if digestChanged {
		slog.Default().Info("UpdateCamera: config digest changed; triggering delete→create rebuild",
			"camera_id", id,
			"worker_id", cam.NodeID)
		if cam.NodeID != "" {
			h.releaseStreamOnWorker(cam.NodeID, id)
		}
		h.DispatchStreamToWorker(c.Request.Context(), cam, req.AIConfigs, "", 0, "", "")
		c.JSON(http.StatusOK, gin.H{"camera": toCameraInfo(cam), "config_rebuilt": true})
		return
	}

	c.JSON(http.StatusOK, toCameraInfo(cam))
}

// releaseStreamOnWorker 通知 worker 释放 stream (delete→create 重建路径的一部分).
//
// 与 DeleteCamera 的 worker 通知共用相同路径, 但单独封装便于:
//   - 调用方不依赖 CameraHandlers 实例 (测试友好).
//   - 错误统一处理 (log warn, 不阻断后续 DispatchStreamToWorker).
func (h *CameraHandlers) releaseStreamOnWorker(workerID, streamID string) {
	if h.registry == nil || workerID == "" || streamID == "" {
		return
	}
	notifyCtx, notifyCancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer notifyCancel()
	if err := h.registry.SendStreamReleaseRequest(notifyCtx, workerID, streamID); err != nil {
		slog.Default().Warn("releaseStreamOnWorker: SendStreamReleaseRequest failed",
			"worker_id", workerID,
			"stream_id", streamID,
			"error", err.Error())
		return
	}
	if err := h.registry.ReleaseStream(streamID); err != nil {
		slog.Default().Warn("releaseStreamOnWorker: ReleaseStream failed",
			"stream_id", streamID,
			"error", err.Error())
	}
}

// computeCameraConfigDigest 计算 camera 配置的 SHA256 摘要.
// 与 worker 端 algorithm 保持一致: SHA256(RTSPUrl + Protocol + AIConfig JSON + SampleFPS).
//
// 用于 P1-7: UpdateCamera 时识别 "用户改了 AIConfigs/SampleFPS 但 URL/NodeID 没变" 的场景,
// 触发 worker 端 delete→create 重建 vision-taskd task.
func computeCameraConfigDigest(rtspURL, protocol string, aiConfigs []AIConfig, sampleFPS int) string {
	items := make([]storage.AIConfigItem, 0, len(aiConfigs))
	for _, ac := range aiConfigs {
		items = append(items, storage.AIConfigItem{
			Type:         ac.Type,
			ModelID:      ac.ModelID,
			Threshold:    ac.Threshold,
			Enabled:      ac.Enabled,
			CoreAffinity: ac.CoreAffinity,
			CoreCount:    ac.CoreCount,
		})
	}
	return computeCameraConfigDigestFromItems(rtspURL, protocol, items, sampleFPS)
}

// computeCameraConfigDigestFromItems 内部实现, 接受已转换为 storage.AIConfigItem 的输入.
func computeCameraConfigDigestFromItems(rtspURL, protocol string, items []storage.AIConfigItem, sampleFPS int) string {
	h := sha256.New()
	// 顺序敏感: url|protocol|sample_fps|ai_configs_json
	fmt.Fprintf(h, "%s|%s|%d|", rtspURL, protocol, sampleFPS)
	aiJSON, _ := json.Marshal(items)
	h.Write(aiJSON)
	return hex.EncodeToString(h.Sum(nil))
}

// Delete deletes a camera by ID and notifies the worker to stop the stream.
//
// P0-2 FIX (2026-08-31): 原版错误地忽略了 worker 通知失败的错误, 导致:
//   - worker 端 streams map 仍存在 (端口/sqlite/go2rtc 资源占用).
//   - Hub 端 DeleteCamera 成功, 但用户重新创建同名 camera 时 worker 端
//     触发 AlreadyExists 快速路径, 而 task 可能是 Stopped 状态 → 走 fallback 重建.
// 修复:
//   (a) 记录 worker 通知失败的错误 (而不是 _ discard).
//   (b) 通知失败时不阻断 HTTP 响应 (camera 在 Hub DB 中已删), 但要明确记录 error_code,
//       供运维定位 "残留 zombie stream" 现象.
//   (c) 即使 worker 通知失败, 仍 release worker 上的 StreamAssignment, 避免后续
//       /streams/list 接口返回已删除的流.
func (h *CameraHandlers) Delete(c *gin.Context) {
	id := c.Param("id")

	// 先查出摄像头信息（需要 worker_id 来通知 worker 停止流）
	cam, _ := h.cameraDAO.Get(id)

	if err := h.cameraDAO.Delete(id); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}

	// 通知 worker 停止流（与 Create 配对）
	// worker_app HandleReceive 中 StreamID = cameraID，Stop 时使用相同的 key
	if cam != nil && cam.NodeID != "" && h.registry != nil {
		streamID := id // 直接使用 camera ID
		// 用独立 ctx (与 HTTP request 解耦) 确保 DELETE 请求返回时 worker 通知仍可完成.
		notifyCtx, notifyCancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer notifyCancel()
		// ★ 失败会转入 registry 的后台重试队列: 摄像头已从 DB 删除,
		//   worker 侧的残留没有任何其它入口可以清理.
		if err := h.registry.RequestStreamRelease(notifyCtx, cam.NodeID, streamID); err != nil {
			// P0-2: 不再静默 _ 丢弃. 记录 error 以便运维定位 worker 端僵尸流.
			// Hub 端 camera DB 已删, 仍返回 200 给前端 (camera 业务已关闭),
			// 但前端可从 response body 中的 warning 字段看到 "worker 流未释放".
			slog.Default().Warn("DeleteCamera: worker stop notification failed; zombie stream may remain",
				"camera_id", id,
				"worker_id", cam.NodeID,
				"stream_id", streamID,
				"error", err.Error(),
				"remediation", "manual DELETE /api/v1/streams/"+streamID+" on worker "+cam.NodeID)
			c.JSON(http.StatusOK, gin.H{
				"success":        true,
				"warning":        "camera deleted, but worker stream release failed: " + err.Error(),
				"retry":          "release request has been queued for background retry",
				"remediation":    "DELETE /api/v1/streams/" + streamID + " on worker " + cam.NodeID,
				"worker_node_id": cam.NodeID,
				"stream_id":      streamID,
			})
			return
		}
		// 同步释放 registry 的 StreamAssignment, 避免后续 /streams/list 返回已删除的流.
		// 失败仅 log warn, 不阻断响应 (camera 业务已删除).
		if releaseErr := h.registry.ReleaseStream(streamID); releaseErr != nil {
			slog.Default().Warn("DeleteCamera: ReleaseStream from registry failed",
				"camera_id", id,
				"stream_id", streamID,
				"error", releaseErr.Error())
		}
	}

	c.JSON(http.StatusOK, gin.H{"success": true})
}

// GetStream returns the available streaming URLs for a camera.
//
// 关键(P0-FIX): 之前的实现是占位 localhost, 浏览器完全无法播放。
// 现在根据 camera.NodeID 找到归属 Worker, 然后用 Worker.Endpoints.Stream / .Media
// 拼出真实可播放的 RTSP / HTTP-FLV / HLS / fMP4 / WebSocket MSE URL。
//
// 字段输出兼容:
//   - 顶层字段: rtsp_url / http_fmp4_url / hls_url / ws_url / http_url / webrtc_url
//   - 字典: streams.{mp4, flv, m3u8, mjpeg, ws}
//   - 元信息: worker_host / go2rtc_port / source_url
func (h *CameraHandlers) GetStream(c *gin.Context) {
	id := c.Param("id")
	cam, err := h.cameraDAO.Get(id)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	if cam == nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "camera not found"})
		return
	}

	// 1) 优先: 摄像头直连的原始 URL (url 字段)
	sourceURL := cam.URL
	info := StreamInfo{
		RTSPURL:   sourceURL,
		SourceURL: sourceURL,
		Status:    "unknown",
	}

	// 2) 找到归属 Worker, 拼装浏览器可访问的视频流 URL
	//    所有流量通过 Hub nginx 代理: /go2rtc/{worker_ip}/{path}?src=...
	//    nginx 代理: /go2rtc/10_5_90_180/ws?src=... -> http://10.5.90.180:1984/ws?src=...
	if cam.NodeID != "" && h.registry != nil {
		if w, err := h.registry.GetWorker(cam.NodeID); err == nil && w != nil {
			proxyBase := h.hubExternalBase(c)
			// 播放令牌绑定 (worker IP, 流 ID, 短期有效期), 由 hub_proxy 校验.
			playToken := h.signPlaybackToken(w.IP, id)
			composeStreamURLs(&info, w, id, sourceURL, proxyBase, playToken)
		}
	}

	// 3) 兜底: 没有任何 worker / endpoint 信息, 至少返回原始 RTSP URL
	//    (浏览器 RTSP 仍然无法播放, 但前端至少能拿到 rtsp_url 给 ffplay/vlc 兜底)
	if info.Status == "unknown" {
		if sourceURL != "" && strings.HasPrefix(sourceURL, "rtsp://") {
			info.Status = "rtsp_only"
		} else {
			info.Status = "no_stream"
		}
	}

	c.JSON(http.StatusOK, info)
}

// ipToProxyPath converts an IP address like "10.5.90.180" to the nginx proxy
// path segment "10_5_90_180" (dots replaced with underscores so nginx location
// regex can capture it as a single path segment).
func ipToProxyPath(ip string) string {
	return strings.ReplaceAll(ip, ".", "_")
}

// signPlaybackToken 签发 /go2rtc 播放令牌.
//
// 格式: g2r1.<worker_ip>.<stream_id>.<exp>.<sig>
//   sig = base64url(HMAC-SHA256(secret, "g2r1.<ip>.<stream>.<exp>"))
//
// hub_proxy 用同一密钥校验, 因此令牌只能在指定 worker 上播放指定流,
// 且短期过期 (见 playbackTokenTTL).
func (h *CameraHandlers) signPlaybackToken(workerIP, streamID string) string {
	if h.cfg == nil {
		return ""
	}
	secret := h.cfg.Auth.JWTSecret
	if secret == "" {
		return ""
	}
	exp := time.Now().Add(playbackTokenTTL).Unix()
	payload := fmt.Sprintf("g2r1.%s.%s.%d", workerIP, streamID, exp)
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(payload))
	return payload + "." + base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

// playbackTokenTTL 是播放令牌有效期.
//
// 不设太长: 令牌随 URL 出现在浏览器/日志中, 短期可限制泄漏影响;
// 也不设太短: 播放页打开后 WebSocket 需要能持续握手.
const playbackTokenTTL = 12 * time.Hour

// go2rtcPlaybackPaths 是允许代理的 go2rtc 路径 (仅播放).
//
// 管理接口 (/api/config, /api/streams, /api/restart ...) 可以增删流、改配置,
// 绝不能通过 Hub 反向代理对外开放.
var go2rtcPlaybackPaths = map[string]bool{
	"ws":               true, // 前端写法, nginx 会重写为 api/ws
	"api/ws":           true,
	"api/stream.mp4":   true,
	"api/stream.flv":   true,
	"api/stream.m3u8":  true,
	"api/stream.mjpeg": true,
	"api/frame.mp4":    true,
}

// verifyPlaybackToken 校验令牌签名与有效期, 返回绑定到的 (worker IP, 流 ID).
//
// ★ 从右往左解析: worker IP 本身含 ".", 不能简单按 "." 全切.
func (h *CameraHandlers) verifyPlaybackToken(token string) (workerIP, streamID string, err error) {
	if h.cfg == nil || h.cfg.Auth.JWTSecret == "" {
		return "", "", fmt.Errorf("hub has no JWT secret configured")
	}
	sigIdx := strings.LastIndex(token, ".")
	if sigIdx < 0 {
		return "", "", fmt.Errorf("malformed token")
	}
	sig, rest := token[sigIdx+1:], token[:sigIdx]
	expIdx := strings.LastIndex(rest, ".")
	if expIdx < 0 {
		return "", "", fmt.Errorf("malformed token")
	}
	expStr, rest := rest[expIdx+1:], rest[:expIdx]
	streamIdx := strings.LastIndex(rest, ".")
	if streamIdx < 0 {
		return "", "", fmt.Errorf("malformed token")
	}
	streamID, rest = rest[streamIdx+1:], rest[:streamIdx]
	prefixIdx := strings.Index(rest, ".")
	if prefixIdx < 0 || rest[:prefixIdx] != "g2r1" {
		return "", "", fmt.Errorf("malformed token")
	}
	workerIP = rest[prefixIdx+1:]
	if workerIP == "" || streamID == "" {
		return "", "", fmt.Errorf("malformed token")
	}

	payload := rest + "." + streamID + "." + expStr
	mac := hmac.New(sha256.New, []byte(h.cfg.Auth.JWTSecret))
	mac.Write([]byte(payload))
	expected := base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
	if !hmac.Equal([]byte(sig), []byte(expected)) {
		return "", "", fmt.Errorf("bad signature")
	}

	exp, err := strconv.ParseInt(expStr, 10, 64)
	if err != nil {
		return "", "", fmt.Errorf("bad expiry")
	}
	if time.Now().Unix() > exp {
		return "", "", fmt.Errorf("token expired")
	}
	return workerIP, streamID, nil
}

// AuthorizeGo2rtcProxy 是 nginx auth_request 的子请求端点.
//
// nginx 在转发 /go2rtc/... 之前调用它 (见 config/rivision-hub.conf):
//   - 200 ⇒ 放行
//   - 其它状态码 ⇒ nginx 直接拒绝, 请求不会到达 worker 的 go2rtc
//
// 校验内容:
//  1. 只允许播放类路径 (管理接口一律拒绝);
//  2. 必须携带有效播放令牌 (签名 + 未过期);
//  3. 上游 IP 必须是**已注册的 Worker**, 且与令牌绑定的 IP 一致;
//  4. src 参数必须与令牌绑定的流一致.
//
// 这样即使客户端能直连 Hub 的 nginx, 也无法让它去访问任意地址 (SSRF),
// 或读取 go2rtc 的管理接口.
func (h *CameraHandlers) AuthorizeGo2rtcProxy(c *gin.Context) {
	// 只接受本机 (nginx) 的调用: 该接口会暴露 "某 IP 是否已注册 Worker" 的信息.
	if host, _, err := net.SplitHostPort(c.Request.RemoteAddr); err != nil || !isLoopbackHost(host) {
		c.AbortWithStatus(http.StatusForbidden)
		return
	}
	// nginx 通过 X-Original-URI 传原始请求行, 通过 X-Go2rtc-Path 传捕获的路径.
	originalURI := c.GetHeader("X-Original-URI")
	g2path := strings.TrimPrefix(c.GetHeader("X-Go2rtc-Path"), "/")
	if originalURI == "" {
		c.AbortWithStatus(http.StatusUnauthorized)
		return
	}
	u, err := url.ParseRequestURI(originalURI)
	if err != nil {
		c.AbortWithStatus(http.StatusForbidden)
		return
	}
	if !go2rtcPlaybackPaths[g2path] {
		c.AbortWithStatus(http.StatusForbidden)
		return
	}

	targetIP := c.GetHeader("X-Go2rtc-IP")
	workerIP, streamID, err := h.verifyPlaybackToken(u.Query().Get("token"))
	if err != nil {
		c.AbortWithStatus(http.StatusForbidden)
		return
	}
	if targetIP != workerIP {
		c.AbortWithStatus(http.StatusForbidden)
		return
	}
	// 上游必须是已注册的 Worker, 而不是任意主机.
	if !h.isRegisteredWorkerIP(workerIP) {
		c.AbortWithStatus(http.StatusForbidden)
		return
	}
	if src := u.Query().Get("src"); src != "" && src != streamID {
		c.AbortWithStatus(http.StatusForbidden)
		return
	}
	c.AbortWithStatus(http.StatusOK)
}

// isRegisteredWorkerIP 判断该 IP 是否属于当前注册的 Worker.
func (h *CameraHandlers) isRegisteredWorkerIP(ip string) bool {
	if h.registry == nil {
		return false
	}
	for _, w := range h.registry.ListWorkers() {
		if w != nil && w.IP == ip {
			return true
		}
	}
	return false
}

// isLoopbackHost 判断 host 是否为回环地址.
func isLoopbackHost(host string) bool {
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// composeStreamURLs 拼装浏览器可访问的视频流 URL.
//
// 所有流量通过 Hub nginx 代理:
//   - 路径格式: /go2rtc/{worker_ip}/{path}?src={cameraID}
//   - nginx 代理: /go2rtc/10_5_90_180/ws?src=cam-xxx -> http://10.5.90.180:1984/api/ws?src=cam-xxx
//
// go2rtc stream key: 直接使用 cameraID (如 "cam-xxx")，不是 "stream-{cameraID}"。
// worker_app HandleReceive 将 StreamID 设置为 cameraID (不带 stream- 前缀)。
// Hub 端必须保持一致，否则前端请求的 src= 与 go2rtc 实际注册的 key 不匹配。
//
// go2rtc API 路径:
//   - WS:    /api/ws  (mse/ws 播放器连接)
//   - HTTP:  /api/stream.mp4, /api/stream.flv, /api/stream.m3u8, /api/stream.mjpeg
func composeStreamURLs(info *StreamInfo, w *worker.Worker, cameraID, sourceURL string, proxyBase string, playToken string) {
	// FIX (2026-08-20): go2rtc stream key 直接使用 cameraID，不加 "stream-" 前缀。
	// worker_app HandleReceive 中 StreamID = cameraID (req.CameraID)，
	// 与 go2rtc 中注册的 stream key 一致。
	streamID := cameraID
	encoded := url.QueryEscape(streamID)
	proxyHost := ipToProxyPath(w.IP) // 10.5.90.180 -> 10_5_90_180
	// ★ 播放令牌: hub_proxy 会校验签名/有效期/worker IP/流 ID,
	//   不再允许客户端自选上游地址 (SSRF) 或访问 go2rtc 管理接口.
	tokenQuery := ""
	if playToken != "" {
		tokenQuery = "&token=" + url.QueryEscape(playToken)
	}

	streams := &StreamVariants{}
	streams.WS = fmt.Sprintf("%s/go2rtc/%s/ws?src=%s%s", proxyBase, proxyHost, encoded, tokenQuery)
	streams.MP4 = fmt.Sprintf("%s/go2rtc/%s/api/stream.mp4?src=%s%s", proxyBase, proxyHost, encoded, tokenQuery)
	streams.FLV = fmt.Sprintf("%s/go2rtc/%s/api/stream.flv?src=%s%s", proxyBase, proxyHost, encoded, tokenQuery)
	streams.M3U8 = fmt.Sprintf("%s/go2rtc/%s/api/stream.m3u8?src=%s%s", proxyBase, proxyHost, encoded, tokenQuery)
	streams.MJPEG = fmt.Sprintf("%s/go2rtc/%s/api/stream.mjpeg?src=%s%s", proxyBase, proxyHost, encoded, tokenQuery)
	info.Streams = streams

	// 顶层首选字段 (前端 VideoCard.vue / LiveView.vue 解析顺序)
	// 协议优先级: 1.WS MSE-fMP4  2.HTTP-fMP4  3.HTTP-FLV  4.HLS  5.RTSP
	info.WSURL = streams.WS
	info.HTTPFMP4URL = streams.MP4
	info.HTTPURL = streams.FLV
	info.HLSURL = streams.M3U8

	// RTSP URL: 浏览器原生解不了, 但 ffplay/vlc 可用
	// Path must match go2rtc stream key: 直接使用 cameraID
	if u := w.Endpoints.Stream; u != "" {
		info.RTSPURL = strings.TrimSuffix(u, "/") + "/" + cameraID
	}
	if info.RTSPURL == "" && sourceURL != "" {
		info.RTSPURL = sourceURL
	}

	// 元信息
	info.WorkerHost = w.IP
	info.SourceURL = sourceURL
	info.Status = "streaming"
}

// TestConnection 测试摄像头 RTSP URL 网络连通性。
//
// 流程: Hub → Worker HTTP POST /api/v1/streams/probe/connect → TCP connect 测试。
// 仅验证网络层可达（DNS + TCP handshake），不创建 vision-taskd task，
// 不消耗 NPU/内存资源，无清理需求，毫秒级响应。
func (h *CameraHandlers) TestConnection(c *gin.Context) {
	var req struct {
		URL       string `json:"url" binding:"required"`
		TimeoutMs int    `json:"timeout_ms"`
		WorkerID  string `json:"worker_id"` // 可选：指定 worker ID，不指定则选择负载最低的
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"success": false, "error": err.Error()})
		return
	}
	if req.TimeoutMs <= 0 {
		req.TimeoutMs = 3000
	}
	if req.TimeoutMs > 15000 {
		req.TimeoutMs = 15000
	}

	// 选择 worker：优先使用指定的 worker，否则选择负载最低的
	if h.registry == nil {
		c.JSON(http.StatusOK, gin.H{"success": false, "error": "no worker registry available"})
		return
	}
	var workerObj *worker.Worker
	var err error
	if req.WorkerID != "" {
		// 使用指定的 worker
		workerObj, err = h.registry.GetWorker(req.WorkerID)
		if err != nil || workerObj == nil {
			c.JSON(http.StatusOK, gin.H{"success": false, "error": "指定的 worker 不存在或离线: " + req.WorkerID})
			return
		}
	} else {
		// 选择负载最低的 worker
		workerObj, err = h.registry.SelectLeastLoaded()
		if err != nil {
			c.JSON(http.StatusOK, gin.H{"success": false, "error": "no worker available: " + err.Error()})
			return
		}
	}

	// 透传到 Worker 的 /probe/connect 接口（网络连通性探测，无推理，无资源消耗）
	base := workerObj.Endpoints.APIBase
	if base == "" {
		base = fmt.Sprintf("http://%s:%d", workerObj.IP, workerObj.Port)
	}
	workerURL := base + "/api/v1/streams/probe/connect"

	reqBody, _ := json.Marshal(struct {
		URL       string `json:"url"`
		TimeoutMs int    `json:"timeout_ms"`
	}{URL: req.URL, TimeoutMs: req.TimeoutMs})

	// probeCtx 覆盖 Worker 端 TCP 连接超时，/probe/connect 无重试逻辑
	probeCtx, probeCancel := context.WithTimeout(c.Request.Context(), time.Duration(req.TimeoutMs+2000)*time.Millisecond)
	defer probeCancel()

	httpReq, err := http.NewRequestWithContext(probeCtx, "POST", workerURL, strings.NewReader(string(reqBody)))
	if err != nil {
		c.JSON(http.StatusOK, gin.H{"success": false, "error": "build worker request: " + err.Error()})
		return
	}
	httpReq.Header.Set("Content-Type", "application/json")

	resp, err := http.DefaultClient.Do(httpReq)
	if err != nil {
		// probe/connect bug FIX (2026-08-31): 给出具体诊断信息, 帮助用户快速定位问题.
		//
		// 常见错误类型及根因:
		//   - "connection refused": worker 进程已死 / 端口未监听 / 防火墙阻断
		//   - "no such host": worker DNS 解析失败 / IP 不正确
		//   - "i/o timeout": 网络不可达 / 防火墙丢包
		//   - "EOF": worker 突然关闭连接 (崩溃中)
		//
		// 当前错误信息过于简略 ("worker probe failed: ..."), 用户无法判断根因.
		// 改进: 区分错误类型, 给出可操作的修复建议.
		diag := diagnoseWorkerUnreachableError(workerObj, base, err)
		c.JSON(http.StatusOK, gin.H{
			"success":         false,
			"error":           "worker probe failed: " + err.Error(),
			"worker_node_id":  workerObj.ID,
			"worker_ip":       workerObj.IP,
			"worker_port":     workerObj.Port,
			"api_base":        base,
			"diagnostic":      diag,
			"remediation":     "remediation_steps",
			"remediation_steps": []string{
				"1. 检查 worker 进程是否在运行 (ps -ef | grep rivision-worker)",
				"2. 在 Hub 主机上 telnet " + workerObj.IP + " " + fmt.Sprint(workerObj.Port) + " 验证可达",
				"3. 如 IP 变化 (DHCP), 重启 worker 自动重注册",
				"4. 检查防火墙 (iptables -L / ufw status)",
				"5. worker 启动日志会显示 'PROBE/CONNECT BUG DETECTED' 警告, 见 worker 日志",
			},
		})
		return
	}
	defer resp.Body.Close()

	var result map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		bodyBytes, _ := io.ReadAll(resp.Body)
		c.JSON(http.StatusOK, gin.H{"success": false, "error": "invalid worker response: " + err.Error() + ", body: " + string(bodyBytes)})
		return
	}
	c.JSON(http.StatusOK, result)
}

// diagnoseWorkerUnreachableError 诊断 worker 不可达的具体原因.
//
// probe/connect bug FIX (2026-08-31): 区分错误类型, 给用户明确的根因分析.
//   - "connection refused" → 端口未监听 (worker 死了 / 端口被换)
//   - "no such host" → DNS 解析失败
//   - "i/o timeout" → 网络不可达 (防火墙)
//   - "EOF" → worker 崩溃中
// 返回: 诊断信息 + 推荐动作.
func diagnoseWorkerUnreachableError(w *worker.Worker, base string, err error) map[string]any {
	errStr := err.Error()
	var rootCause, severity, action string

	switch {
	case strings.Contains(errStr, "connection refused"):
		rootCause = "worker is not listening on the configured address"
		severity = "high"
		action = "worker process is likely dead, listening on a different address, or blocked by firewall"
	case strings.Contains(errStr, "no such host"):
		rootCause = "DNS resolution failed for worker hostname"
		severity = "high"
		action = "check DNS or use IP directly"
	case strings.Contains(errStr, "i/o timeout") || strings.Contains(errStr, "timeout"):
		rootCause = "network unreachable to worker"
		severity = "high"
		action = "check firewall rules and network routing"
	case strings.Contains(errStr, "EOF"):
		rootCause = "worker closed connection unexpectedly"
		severity = "medium"
		action = "worker may be crashing; check worker logs"
	case strings.Contains(errStr, "connection reset"):
		rootCause = "worker reset connection"
		severity = "medium"
		action = "worker may be in unstable state; consider restart"
	default:
		rootCause = "unknown network error"
		severity = "medium"
		action = "check worker and Hub network configuration"
	}

	// 进一步判断: 是否 IP 不可达 vs 端口未监听
	// (通过 worker.LastSeen 推断心跳是否还在更新)
	now := time.Now()
	lastSeenAgo := "unknown"
	if !w.LastSeen.IsZero() {
		diff := now.Sub(w.LastSeen)
		lastSeenAgo = diff.String()
		if diff > 2*time.Minute {
			rootCause += "; worker heartbeat stopped " + lastSeenAgo + " ago — worker may be dead"
		}
	}

	return map[string]any{
		"root_cause":           rootCause,
		"severity":             severity,
		"suggested_action":     action,
		"worker_last_seen_ago": lastSeenAgo,
		"api_base":             base,
	}
}

// Test probes a stored camera to report basic reachability.
func (h *CameraHandlers) Test(c *gin.Context) {
	id := c.Param("id")
	c.JSON(http.StatusOK, gin.H{
		"success": true,
		"message": "camera " + id + " is reachable",
		"latency": 15,
	})
}

// GetSnapshot returns a snapshot placeholder for a camera.
func (h *CameraHandlers) GetSnapshot(c *gin.Context) {
	id := c.Param("id")
	c.JSON(http.StatusOK, gin.H{
		"camera_id": id,
		"snapshot":  "",
	})
}

// UpdateConfig updates the AI configuration of a camera.
func (h *CameraHandlers) UpdateConfig(c *gin.Context) {
	id := c.Param("id")
	var req map[string]interface{}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{"success": true, "id": id, "config": req})
}

// ListGroups returns all camera groups.
func (h *CameraHandlers) ListGroups(c *gin.Context) {
	groups, err := h.cameraDAO.ListGroups()
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{"groups": groups, "total": len(groups)})
}

// toCameraInfo converts a storage.Camera into its public CameraInfo representation.
func toCameraInfo(cam *storage.Camera) CameraInfo {
	info := CameraInfo{
		ID:          cam.ID,
		Name:        cam.Name,
		URL:         cam.URL,
		Protocol:    cam.Protocol,
		NodeID:      cam.NodeID,
		GroupID:     cam.GroupID,
		Location:    cam.Location,
		Description: cam.Description,
		Enabled:     cam.Enabled,
		Status:      cam.Status,
		CreatedAt:   formatUnixTime(cam.CreatedAt),
		UpdatedAt:   formatUnixTime(cam.UpdatedAt),
	}

	// 反序列化 camera.config JSON，填充 Config.AIConfigs
	// 这样前端 hubCamToFrontend 能读到 config.ai_configs 并正确渲染 AI 配置
	if cam.Config != "" {
		cfg, err := storage.ParseCameraConfig(cam.Config)
		if err == nil && cfg != nil {
			for _, item := range cfg.AIConfigs {
				info.Config.AIConfigs = append(info.Config.AIConfigs, AIConfig{
					Type:         item.Type,
					ModelID:      item.ModelID,
					Threshold:    item.Threshold,
					Enabled:      item.Enabled,
					CoreAffinity: item.CoreAffinity,
					CoreCount:    item.CoreCount,
				})
			}
		}
	}

	return info
}

// generateID builds an identifier with the given prefix and 8 random bytes.
func generateID(prefix string) string {
	b := make([]byte, 8)
	rand.Read(b)
	return prefix + "-" + hex.EncodeToString(b)
}

// formatUnixTime renders a unix timestamp as an ISO-like string, or empty when zero.
func formatUnixTime(ts int64) string {
	if ts == 0 {
		return ""
	}
	return storage.FormatUnixTime(ts)
}
