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
	"bytes"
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
	// spatialDAO 是空间层级的读入口 (sites/zones).
	//
	// ★ 2026-11-04: 为 nil 时所有空间增强能力**自动降级**:
	//   dispatch 不带 zone_id, 检索退回 location 字符串路径.
	//   ⇒ 保持向后兼容 (老部署/单测不需要注入).
	spatialDAO *storage.SpatialDAO
	// wsHub 用于把摄像头列表变更推送给前端.
	//
	// ★ 2026-11-05 根因修复 (bug #camera-list-stale-in-sidebar):
	//   摄像头是**集群共享资源** —— Hub 的 SQLite 是唯一真相源,
	//   所有前端 (任意机器/任意浏览器/任意用户) 都读同一份列表.
	//   此前 CRUD 后不广播 ⇒ 其它会话只能靠 F5 刷新才看得到新摄像头.
	//
	//   注入 wsHub 后, Create/Update/Delete 会广播 EventTypeCameraList,
	//   前端 cameraStore 收到即 reload ⇒ 跨标签页/跨机器实时收敛.
	//
	//   为 nil 时静默跳过广播 (保持单测/老部署兼容).
	wsHub *WSHub
}

// NewCameraHandlers constructs a CameraHandlers with the given dependencies.
func NewCameraHandlers(cfg *conf.Config, cameraDAO *storage.CameraDAO, registry *worker.Registry) *CameraHandlers {
	return &CameraHandlers{cfg: cfg, cameraDAO: cameraDAO, registry: registry}
}

// SetWSHub 注入 WebSocket Hub (用于广播摄像头列表变更).
//
// ★ 为什么要用 setter 而不是改构造函数:
//
//	构造函数签名被 server.go 与多个测试调用 ⇒ 改签名会造成大范围改动.
//	⇒ setter 是零回归的注入方式 (与 SetSpatialDAO 同理).
func (h *CameraHandlers) SetWSHub(hub *WSHub) {
	h.wsHub = hub
}

// broadcastCameraListChange 广播"摄像头列表已变更"事件.
//
// ★ 为什么 payload 不带完整摄像头列表:
//
//	带全量列表的话, 每次变更都要序列化整个 cameras 列表推给所有客户端,
//	而客户端本来就会自己 GET 一份权威数据 (单一真相源在 Hub 的 DB).
//	⇒ 只推"脏标记 + 变更类型", 客户端收到后自行 reload.
//	⇒ 载荷小, 且不会出现"推送的数据与 DB 不一致"的时序问题.
//
// ★ 为什么只广播给 frontend:
//
//	camera_list 是**纯前端语义**的事件 (重新拉列表).
//	worker 连的是 /ws/worker (Type="worker"), 它不关心列表, 收这个事件纯属噪音.
//	⇒ 用 BroadcastToType("frontend", ...) 精确投递.
//
//	★ 注意与 events.go 里 camera_status 的区别:
//	  那里的 payload 是 {"event": <Event>} 嵌套结构 (事件存档),
//	  而这里直接平铺 {action, camera_id} —— 前端解析方式不同, 不要混淆.
func (h *CameraHandlers) broadcastCameraListChange(action, cameraID string) {
	if h.wsHub == nil {
		return
	}
	h.wsHub.BroadcastToType("frontend", EventTypeCameraList, map[string]interface{}{
		"action":    action, // "created" | "updated" | "deleted"
		"camera_id": cameraID,
	})
}

// SetSpatialDAO 注入空间层级 DAO.
//
// ★ 为什么要用 setter 而不是改构造函数:
//
//	构造函数签名被 server.go 与多个测试调用 ⇒ 改签名会造成大范围改动.
//	⇒ setter 是零回归的注入方式.
func (h *CameraHandlers) SetSpatialDAO(dao *storage.SpatialDAO) {
	h.spatialDAO = dao
}

// cameraSpatial 是一个摄像头的**结构化空间上下文**.
//
// ★ 为什么需要独立类型 (而不是直接用 storage.Zone):
//
//	Zone 是**存储实体** (含 aliases/description/时间戳等持久化字段).
//	dispatch 需要的是**投影** (只保留要下发的字段) + 派生的层级路径.
//	⇒ 分离"实体"与"投影", 避免把整个实体塞进网络协议.
type cameraSpatial struct {
	ZoneID   string
	ZoneName string
	SiteID   string
	SiteName string
	ZonePath string
}

// resolveCameraSpatial 解析摄像头的结构化空间上下文.
//
// ★ 解析链路 (逐级回退, 保证总有结果):
//
//	① camera_zone_id 直接命中 zone          (最强: 显式配置的区域)
//	② camera.location 按名字命中 zone        (迁移兼容: location 物化成的 zone)
//	③ 都不中 ⇒ 返回 nil                     (退回纯 location 路径)
//
// ★ 为什么优先级是 ①→②:
//
//	① 是**显式配置**, 运维明确指定 ⇒ 最高优先级.
//	② 是**推断**, location 只是个标签 ⇒ 次之.
//	⇒ 若两者冲突, 相信显式配置.
//
// ★ 为什么失败返回 nil 而不是报错:
//
//	空间层级是增强信息. dispatch 的**主要职责**是把摄像头流建起来.
//	⇒ 空间解析失败不该阻断建流.
func (h *CameraHandlers) resolveCameraSpatial(cam *storage.Camera) *cameraSpatial {
	if h.spatialDAO == nil || cam == nil {
		return nil
	}

	var zone *storage.Zone

	// ① 显式配置的区域.
	if cam.CameraZoneID != "" {
		if z, err := h.spatialDAO.GetZone(cam.CameraZoneID); err == nil && z != nil {
			zone = z
		}
	}

	// ② 由 location 推断.
	if zone == nil && cam.Location != "" {
		if z, err := h.spatialDAO.FindZoneByNameAnySite(cam.Location); err == nil {
			zone = z
		}
	}

	if zone == nil {
		return nil
	}

	out := &cameraSpatial{
		ZoneID:   zone.ID,
		ZoneName: zone.Name,
	}

	// 站点.
	if zone.SiteID != "" {
		if s, err := h.spatialDAO.GetSite(zone.SiteID); err == nil && s != nil {
			out.SiteID = s.ID
			out.SiteName = s.Name
		}
	}

	// 层级路径.
	out.ZonePath = h.buildZonePath(zone)

	return out
}

// buildZonePath 构造区域的层级路径 ("园区A/1 号厂房/东门").
//
// ★ 为什么需要路径 (而不只是 ID):
//
//	Episode 的自然语言摘要与 LLM prompt 需要**可读**的空间上下文.
//	ID 对模型无意义, 路径才有意义.
//
// ★ 为什么限制深度 (maxZonePathDepth):
//
//	层级树深度不可控 (数据错误可能造出很深的链或环).
//	⇒ 限制遍历步数 ⇒ 不会有无限循环, 也不会产出无意义的超长路径.
const maxZonePathDepth = 8

func (h *CameraHandlers) buildZonePath(zone *storage.Zone) string {
	if zone == nil {
		return ""
	}
	parts := []string{zone.Name}
	parentID := zone.ParentID
	for i := 0; i < maxZonePathDepth && parentID != ""; i++ {
		parent, err := h.spatialDAO.GetZone(parentID)
		if err != nil || parent == nil {
			break
		}
		parts = append([]string{parent.Name}, parts...)
		parentID = parent.ParentID
	}
	return strings.Join(parts, "/")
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
//
//	(a) Cameras created before the worker started (NodeID="") get assigned
//	(b) Cameras whose worker just restarted get their streams re-established
//	   (worker loses in-memory stream state on restart, but ReceiveStream is
//	   idempotent at go2rtc level so re-dispatch is safe)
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
		if err := h.DispatchStreamToWorker(ctx, cam, nil, "", 0, "", ""); err != nil {
			slog.Default().Warn("autoDispatchCameras: dispatch failed",
				"camera_id", cam.ID, "error", err.Error())
			continue
		}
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
//
//	url-level    - rtsp_url / http_fmp4_url / hls_url / rtsp_url (浏览器 fallback 直接走 RTSP 播放器)
//	streams dict - streams.mp4 / streams.flv / streams.m3u8 / streams.mjpeg / streams.ws
//	兼容性       - worker_host / go2rtc_port / http_flv_url / http_url (旧版本)
//
// 所有字段都是 omitempty, 老前端任选其一即可。
type StreamInfo struct {
	// 顶层 (LiveView 主路径解析)
	RTSPURL     string `json:"rtsp_url,omitempty"`
	HTTPFMP4URL string `json:"http_fmp4_url,omitempty"`
	HLSURL      string `json:"hls_url,omitempty"`
	WSURL       string `json:"ws_url,omitempty"`
	HTTPURL     string `json:"http_url,omitempty"` // alias of HTTP FLV
	WebRTCURL   string `json:"webrtc_url,omitempty"`

	// VideoCard 备用字典 (matches VideoCard preferred order)
	Streams *StreamVariants `json:"streams,omitempty"`

	// 元信息
	WorkerHost string `json:"worker_host,omitempty"`
	Go2RTCPort int    `json:"go2rtc_port,omitempty"`
	SourceURL  string `json:"source_url,omitempty"`
	Status     string `json:"status"`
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
//	RTSP     → 直接将 RTSPUrl 发给 worker
//	ONVIF    → Hub 解析设备 RTSP URL 后发给 worker
//	GB28181  → Hub 解析 SIP/RTP 地址后发给 worker（worker 自转 RTSP）
//
// 流程: DB 写 → 选 worker → 发 ReceiveRequest → 更新 camera 状态
func (h *CameraHandlers) Create(c *gin.Context) {
	// ★★★ 2026-11-05 根因修复 (bug #camera-list-stale-in-sidebar, 二次根因):
	//
	//   广播必须绑定在 **DB 提交点**, 而不是 HTTP 200 成功分支.
	//
	//   ★ 为什么 (这是"增加摄像头后需要刷新页面"的**真实根因**):
	//
	//     摄像头列表的**唯一真相源**是 Hub 的 SQLite.
	//     "摄像头存在了"这个事实在 `cameraDAO.Create()` 返回的那一刻就成立了,
	//     与后续的 dispatch (把流下发到 worker) **完全无关** ——
	//     dispatch 失败只影响"能不能看视频", 不影响"摄像头在列表里".
	//
	//     而旧代码把 broadcast 挂在 `c.JSON(http.StatusCreated, ...)` 之后:
	//         DB 写入成功 → dispatch 失败 → return 502  ⇒ **broadcast 被跳过**
	//     实测 (2026-11-05, 生产):
	//         POST /api/v1/cameras → 502 "视频流下发失败"
	//         GET  /api/v1/cameras → 摄像头**确实在里面**
	//         前端 store.create() 抛异常 ⇒ reload() 没执行
	//         且没有任何 broadcast ⇒ 侧栏永远看不到 ⇒ **必须 F5 刷新**
	//
	//     这解释了用户报告的全部现象: "增加摄像头之后, 看起来需要刷新页面才行".
	//
	//   ★ 修法: defer + 标志位 —— 只要 DB 提交过, 无论 HTTP 响应是
	//     200 / 400 / 502, 都必须广播.
	//
	//   ★ 为什么用 defer 而不是把 broadcast 挪到 DB 写入之后几行:
	//     Create/Update/Delete 都有**多条**早退分支 (probe 拒绝 / dispatch 失败 /
	//     回滚 / worker 通知失败...), 每条都可能绕过手写的 broadcast 调用.
	//     defer 是**结构化**的保证: 覆盖所有 return 路径, 不依赖人肉记住每个分支.
	//
	//   ★ 为什么用标志位而不是无条件广播:
	//     probe-first 拒绝路径 (URL 不可达) 是在 DB 写入**之前** return 的,
	//     此时系统状态**没有变化**, 不该打扰所有客户端重拉.
	var committedCameraID string
	defer func() {
		if committedCameraID != "" {
			h.broadcastCameraListChange("created", committedCameraID)
		}
	}()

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

	// ★★★ 2026-11-05: DB 提交点 —— 从这里起"摄像头已存在"是既成事实.
	//
	//   置位后, 函数末尾的 defer 会广播 camera_list, **无论**后续
	//   dispatch 成功还是失败 (502 / 400 / 500).
	//
	//   这修复了"增加摄像头后必须刷新页面才能看到"的根因:
	//   旧代码把 broadcast 挂在 201 响应之后 ⇒ dispatch 失败时整个广播被跳过,
	//   而摄像头其实已经在 DB 里了 ⇒ 前端永远看不到.
	committedCameraID = cam.ID

	// ── 图1 规划: DB 写成功后，触发 worker 流接收 ──────────────────────
	//
	// ★ P0-A FIX: 创建失败时不再静默忽略 —— 返回 502, 让前端知道流没建起来.
	//   (创建场景不涉及"释放旧流", 所以无需回滚; 但仍需让用户知道结果.)
	//
	// ★ 2026-11-05: 注意这里 return 502 时, 上面的 defer **仍然会广播** ——
	//   这是刻意的: 摄像头确实已入库, 前端必须显示它.
	//   前端会同时看到 502 的错误提示和列表里的新摄像头 (流没起来, 但摄像头在).
	if err := h.DispatchStreamToWorker(c.Request.Context(), cam, req.AIConfigs, req.ONVIFHost, req.ONVIFPort, req.ONVIFUsername, req.ONVIFPassword); err != nil {
		slog.Default().Error("CreateCamera: dispatch failed",
			"camera_id", cam.ID, "error", err.Error())
		c.JSON(http.StatusBadGateway, gin.H{
			"error":     "摄像头已创建, 但视频流下发失败: " + err.Error(),
			"camera_id": cam.ID,
			"camera":    toCameraInfo(cam),
			"stream_ok": false,
		})
		return
	}

	c.JSON(http.StatusCreated, toCameraInfo(cam))
}

// DispatchStreamToWorker resolves the final RTSP URL for the protocol and
// dispatches a ReceiveRequest to the target worker.
//
// Protocol routing:
//
//	rtsp    → use req.URL directly
//	onvif   → resolve RTSP URL from ONVIF device via real SOAP GetStreamUri
//	gb28181 → Hub has already parsed RTP address into req.URL
//
// ★ P0 FIX (2026-10-30, bug #hub-panic-missing-cancel-error):
//
//	参数类型从匿名接口 `interface{ Done() <-chan struct{} }` 改为标准
//	`context.Context`.
//
//	★ 为什么:
//	  1. **正确性**: 匿名接口只暴露 Done(), 丢掉了 Err()/Deadline()/Value(),
//	     迫使被调方用适配器 (ctxAdapter) 补齐 —— 而适配器的 Err() 恒为 nil,
//	     正是生产 panic "context: internal error: missing cancel error" 的根因.
//	     改成 context.Context 后, 类型系统**强制**调用方提供一个自洽的 Context.
//	  2. **兼容性**: 所有既有调用点本来就传的是合法的 context.Context
//	     (c.Request.Context() 或上游 ctx), 无需任何改动即可编译通过.
//	  3. **可测试性**: 单元测试可直接传 context.Background()/WithCancel(),
//	     不必构造假 Done() 通道.
//
// DispatchStreamToWorker 把 stream 下发给 worker.
//
// ★ P0-A FIX (2026-11-03, bug #camera-update-silent-stream-loss):
//
//	原实现返回 void, 所有失败路径只打 log. 上层 (Update) 无法得知 dispatch 是否成功,
//	于是 "先释放旧流 → 新流建不起来" 时, Hub 仍返回 200 OK, UI 显示 "保存成功",
//	但 worker 侧旧流已删、新流未建 ⇒ go2rtc 无 producer ⇒ 前端黑屏.
//
//	现在返回 error, 由调用方决定回滚与错误传播.
//
//	错误语义:
//	  - nil: dispatch 成功 (worker 接受或已幂等处理)
//	  - 非 nil: dispatch 失败, 旧流可能已被释放, 调用方**必须**回滚并恢复
func (h *CameraHandlers) DispatchStreamToWorker(ctx context.Context, cam *storage.Camera, aiConfigs []AIConfig, onvifHost string, onvifPort int, onvifUsername, onvifPassword string) error {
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
			// ★ P0 FIX (2026-10-30, bug #hub-panic-missing-cancel-error):
			//   ctx 现在就是标准的 context.Context, 直接用, 不需要适配器.
			resolved, err := h.resolveONVIFRTSP(ctx, onvifHost, port, onvifUsername, onvifPassword)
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
			return fmt.Errorf("gb28181 camera has no URL")
		}
	}

	if rtspURL == "" && cam.Protocol != "gb28181" {
		slog.Default().Warn("camera has no RTSP URL, skipping stream dispatch",
			"camera_id", cam.ID, "protocol", cam.Protocol)
		return fmt.Errorf("camera has no RTSP URL (protocol=%s)", cam.Protocol)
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
			return fmt.Errorf("no available worker: %w", err)
		}
		targetWorkerID = w.ID
	}

	if targetWorkerID == "" || h.registry == nil {
		slog.Default().Warn("no worker assigned, skipping stream dispatch", "camera_id", cam.ID)
		return fmt.Errorf("no worker assigned for camera")
	}

	// 3. 构造 AI 配置
	//
	// ★ 近期修复 (2026-11-03, bug #config-digest-never-sent-to-worker):
	//   digest 必须基于**实际下发的那份配置**计算, 否则 digest 与内容不符,
	//   worker 侧的漂移检测会变成假信号 (每次 AutoDispatch 都判定"配置变了").
	//
	//   因此先解析出"实际要下发的配置", 再据此构造 streamCfg 与 digest.
	effectiveAIConfigs := resolveEffectiveAIConfigs(cam, aiConfigs)
	effectiveSampleFPS := resolveEffectiveSampleFPS(cam, 0)

	streamCfg := worker.StreamConfig{}
	for _, ac := range effectiveAIConfigs {
		streamCfg.AIConfigs = append(streamCfg.AIConfigs, worker.AIConfig{
			Type:            ac.Type,
			ModelID:         ac.ModelID,
			Enabled:         ac.Enabled,
			Threshold:       ac.Threshold,
			IntervalSeconds: 0,
		})
	}
	if effectiveSampleFPS > 0 {
		streamCfg.SampleFPS = effectiveSampleFPS
	}

	// 4. 发 ReceiveRequest 给 worker
	//
	// ★ digest 的计算基准必须是 **cam.URL (存储的稳定源地址)**, 不能用 rtspURL.
	//
	//   原因: 对 ONVIF 协议, rtspURL 是每次调用 resolveONVIFRTSP 通过 SOAP
	//   实时解析出来的, 可能带上会话参数/临时端口 ⇒ **同一份配置两次 dispatch
	//   得到不同 digest** ⇒ worker 每次都判定"配置变了" ⇒ 反复重建流.
	//
	//   这与 Update 里 digestChanged 的基准 (originalURL = cam.URL) 保持一致.
	digestBasisURL := cam.URL
	if digestBasisURL == "" {
		digestBasisURL = rtspURL
	}
	streamReq := &worker.StreamReceiveRequest{
		CameraID:   cam.ID,
		CameraName: cam.Name,
		// ★ 2026-11-03 (bug #episode-zone-always-empty):
		//   下发摄像头位置, 让 Worker 能为 Episode 填充 zone.
		//
		//   为什么必须下发 (而不是 Worker 自己推断):
		//     摄像头位置是**业务配置**, 权威来源就是本表的 location 列.
		//     Worker 侧没有摄像头元数据表 ⇒ 无从得知.
		//
		//   为什么与 detection 层同源:
		//     detection 的地点语义本就来自 cameras.location
		//     (IntentParser 地点映射 / reranker / LLM prompt 都用它).
		//     ⇒ Episode 用同一份 location, 两层语义一致,
		//        不会出现"检测层说东门、事件层说东门区域"的不一致.
		CameraLocation: cam.Location,
		RTSPURL:        rtspURL,
		Protocol:       cam.Protocol,
		Config:         streamCfg,
		// ★ 近期修复: 下发配置摘要, 让 worker 能检测配置漂移.
		ConfigDigest: computeCameraConfigDigest(digestBasisURL, cam.Protocol, effectiveAIConfigs, effectiveSampleFPS),
	}

	// ★ 2026-11-04 (bug #episode-zone-always-empty 的上游根因修复):
	//
	//	附加**结构化空间上下文** (区域 ID / 名称 / 站点 / 层级路径).
	//
	//	★ 为什么 CameraLocation 不够:
	//	  location 是自由文本, 表达不了层级、父子关系、归属站点.
	//	  ⇒ 实测线上 zone 值分裂成 "东门"(589) / "东门A区"(1668) 两种,
	//	    用户问 "东门" 只能靠 LIKE 碰运气.
	//
	//	★ 为什么在这里 (而不是 Worker) 解析:
	//	  zones/sites 是 Hub 的权威元数据 ⇒ 只有 Hub 能解析出完整层级.
	//	  Worker 只负责存与用.
	//
	//	★ 为什么解析失败不阻断 dispatch:
	//	  空间层级是**增强信息**; 缺失时退回 CameraLocation 路径 (旧行为).
	//	  ⇒ 单点故障不放大成整体不可用.
	if sp := h.resolveCameraSpatial(cam); sp != nil {
		streamReq.CameraZoneID = sp.ZoneID
		streamReq.CameraZoneName = sp.ZoneName
		streamReq.CameraSiteID = sp.SiteID
		streamReq.CameraSiteName = sp.SiteName
		streamReq.CameraZonePath = sp.ZonePath
		// ★ 关键: 区域的**规范名**优先于自由文本 location 作为 zone.
		//   否则 Episode 的 zone 仍是 "东门"/"东门A区" 这种分裂的自由文本.
		if sp.ZoneName != "" {
			streamReq.CameraLocation = sp.ZoneName
		}
	}

	log := slog.Default().With(
		"camera_id", cam.ID,
		"worker_id", targetWorkerID,
		"protocol", cam.Protocol,
		"rtsp_url", rtspURL,
	)

	// ★ P0 FIX (2026-10-30, bug #hub-panic-missing-cancel-error):
	//   ctx 现在就是标准的 context.Context, 直接用, 不需要适配器.
	resp, err := h.registry.SendStreamRequest(ctx, targetWorkerID, streamReq)
	if err != nil {
		log.Error("dispatchStreamToWorker: SendStreamRequest failed", "error", err.Error())
		return fmt.Errorf("send stream request to worker %s: %w", targetWorkerID, err)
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
		// ★ 根因修复 (2026-10-14): 持久化 cam.NodeID 到 DB
		// 历史教训: 之前只 UpdateStatus(online) 但忘了把 cam.NodeID 写回 DB,
		//   导致 cam.NodeID 永远为空 → GetStream API 走 rtsp_only 兜底 →
		//   浏览器拿不到 http_fmp4_url/hls_url/ws_url → 一直 "加载视频流…"
		// 修复: cam.NodeID 为空 (即用户没手动指定, hub 自动选 worker) 时,
		//   把选出的 targetWorkerID 持久化. 后续 GetStream 能正确找到 worker, 拼出完整 URL.
		// 条件: 仅在 cam.NodeID 原本为空时写, 避免覆盖用户已指定的 node_id.
		if h.cameraDAO != nil && cam.NodeID == "" && targetWorkerID != "" {
			cam.NodeID = targetWorkerID
			if err := h.cameraDAO.Update(cam); err != nil {
				log.Warn("dispatchStreamToWorker: persist cam.NodeID failed",
					"camera_id", cam.ID, "worker_id", targetWorkerID, "error", err.Error())
				// 不阻断主流程: 即使 NodeID 写回失败, status 已是 online,
				// 用户至少能看到 "在线", 下次 NodeRegister 触发 AutoDispatch 还会再尝试
			} else {
				log.Info("dispatchStreamToWorker: persisted cam.NodeID to DB",
					"camera_id", cam.ID, "worker_id", targetWorkerID)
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
			return fmt.Errorf("worker rejected stream (lease error, retryable): %s", resp.Error)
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
			// AlreadyExists 表示 task 仍存活 ⇒ 客观上在线, 不算 dispatch 失败.
			return nil
		} else {
			log.Warn("dispatchStreamToWorker: worker rejected stream",
				"error", resp.Error,
				"error_code", resp.ErrorCode)
			// ★ P0-A FIX: worker 明确拒绝 (如新 URL 不可达) 必须向上传播,
			//   否则上层会返回 200 OK, UI 显示"保存成功"但流已丢失.
			return fmt.Errorf("worker rejected stream: %s (code=%s)", resp.Error, resp.ErrorCode)
		}
	}
	return nil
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
//
// ★ P0 FIX (2026-10-30, bug #hub-panic-missing-cancel-error):
//
//	实测 hub_app 于 13:25:12 panic 崩溃 (systemd status=2/INVALIDARGUMENT,
//	随后 Restart=on-failure 重启):
//
//	  panic: context: internal error: missing cancel error
//	  context.(*cancelCtx).cancel(...)
//	  context.(*timerCtx).cancel(...)
//	  context.(*cancelCtx).propagateCancel.func2()
//
//	★ 原理 (Go 1.21+ 的 context 内部契约):
//	  Go 1.21 起 context 增加了 **cancelCtx 的传播优化**:
//	  当一个 child context 被创建时, 若 parent 实现了 `AfterFunc` 或
//	  其 Done() 通道**已关闭**, parent 会在 child 被 cancel 时
//	  **要求** 通过 `Err()` 取回 cancel 原因.
//
// //	  `propagateCancel` 内部逻辑 (Go src/context/context.go):
//
//   - parent.Done() != nil 且未关闭 ⇒ 启动 goroutine 监听 parent.Done(),
//     关闭时调用 child.cancel(false, parent.Err(), Cause(parent))
//
//   - parent.Done() == nil ⇒ 走 `propagateCancel` 的"无 cancel 传播"分支,
//     但 Go 会记下 parent **没有 Err 的 cancel 能力**
//
//     本 bug 的具体触发链:
//     1. `ctxAdapter.Done()` 透传 gin 的 Done() 通道;
//     2. `ctxAdapter.Err()` **永远返回 nil** —— 即使 Done() 已经关闭;
//     3. 当 gin 请求超时/客户端断开, gin 的 Done() 关闭, 但 Err() 仍是 nil;
//     4. 某个下游代码把 ctxAdapter 当 parent 创建了 `context.WithTimeout(ctxAdapter)`;
//     5. Go 的 propagateCancel 发现 parent.Done() 已关闭 ⇒ 取 parent.Err()
//     ⇒ 得到 nil ⇒ 但**同时** parent 已经被 cancel 过 ⇒ Go 期望拿到
//     "cancel error" 却拿到 nil ⇒ panic "missing cancel error".
//
//     ★ 结论 (契约层):
//     自定义 Context 实现必须满足 Go 的**隐式契约**:
//     (a) Done() 关闭 ⇒ Err() 必须返回非 nil 的 error;
//     (b) Done() == nil ⇒ 该 context 永不可取消.
//     违反 (a) 会在 Go 1.21+ 内部直接 panic —— 这是 Go 明确的行为
//     (context.go 中有对应的 panic 分支), 不是竞态, 100% 复现.
//
//     ★ 修复方案 (采用**标准做法**: 直接用请求自身的 context):
//     gin 的 `c.Request.Context()` **本身就是**合法的 context.Context
//     (它实现了 Done/Deadline/Err/Value), 且 Err() 与 Done() 严格一致.
//     所以根本不需要 ctxAdapter 这个适配器 —— 直接透传即可.
//
//     保留 ctxDone 作为**兼容 shim**, 但改为正确实现:
//
//   - Err(): 若 Done() 已关闭且上游未提供 error, 返回 context.Canceled
//
//   - Deadline(): 透传 (gin 已实现)
//
//   - Value(): 透传 (gin 已实现)
//     这样即使未来有人再调 ctxDone, 也不会 panic.
func ctxDone(c interface {
	Done() <-chan struct{}
	Err() error
}) context.Context {
	return &ctxAdapter{ch: c}
}

type ctxAdapter struct {
	ch interface {
		Done() <-chan struct{}
		Err() error
	}
}

func (a *ctxAdapter) Done() <-chan struct{} { return a.ch.Done() }

// Deadline 透传上游 (gin.Context 已实现 Deadline); 无 Deadline 时返回零值+false.
func (a *ctxAdapter) Deadline() (deadline time.Time, ok bool) {
	type deadliner interface{ Deadline() (time.Time, bool) }
	if d, ok := a.ch.(deadliner); ok {
		return d.Deadline()
	}
	return
}

// ★ 关键: Err() 必须与 Done() 保持一致.
//
//	Go 的 context 内部契约要求: "If Done is closed, Err must return a
//	non-nil error explaining why." 违反 ⇒ Go 1.21+ 内部 panic
//	"context: internal error: missing cancel error".
//
//	gin.Context.Err() 在 hasRequestContext() 为 false 时返回 nil,
//	但其 Done() 同样返回 nil 通道 —— 这种情况是自洽的 (永不可取消).
//	真正危险的是 "Done() 已关闭但 Err() == nil" 的组合, 这里显式兜底.
func (a *ctxAdapter) Err() error {
	if err := a.ch.Err(); err != nil {
		return err
	}
	// 上游没给 error, 但若 Done() 已关闭, 必须返回一个非 nil error,
	// 否则下游 withTimeout/withCancel 会触发 Go 内部 panic.
	select {
	case <-a.ch.Done():
		return context.Canceled
	default:
		return nil
	}
}

func (a *ctxAdapter) Value(key interface{}) interface{} {
	type valuer interface{ Value(any) any }
	if v, ok := a.ch.(valuer); ok {
		return v.Value(key)
	}
	return nil
}

// Update updates an existing camera.
func (h *CameraHandlers) Update(c *gin.Context) {
	id := c.Param("id")

	// ★★★ 2026-11-05 根因修复 (bug #camera-list-stale-in-sidebar, 二次根因):
	//
	//   Update 的分支比 Create 更多, 旧代码只在**最后一个** c.JSON(200) 之后
	//   广播, 于是以下路径全部漏广播 (而 DB 其实已经改了):
	//     - url/node 变更 → dispatch 失败 → 502 (已 rollback)
	//     - digest 变更 → 配置重建失败 → 502
	//     - spatial 变更 → 重下发失败 → 200 + warning
	//   ⇒ 任何一条都会让侧栏/管理页看到**陈旧**的摄像头, 必须刷新页面.
	//
	//   修法同 Create: 广播绑定到 **DB 提交点** (cameraDAO.Update 成功之后),
	//   用 defer + 标志位覆盖所有 return 路径.
	var committed bool
	defer func() {
		if committed {
			h.broadcastCameraListChange("updated", id)
		}
	}()

	var req struct {
		Name     string `json:"name"`
		URL      string `json:"url"`
		Protocol string `json:"protocol"`
		// ★ P0-B FIX (2026-11-03, bug #camera-update-wipes-node-id):
		//   指针语义: nil=未传(保持原值), 非 nil=显式设置(可为空串=清空).
		//
		//   原实现用 string + 无条件赋值 `cam.NodeID = req.NodeID`:
		//   前端未选节点时传 `node_id: undefined` → JSON 缺字段 → Go 反序列化为 "" →
		//   无条件覆盖把已有 node_id 清空 ⇒ GetStream 找不到 worker → 走 rtsp_only 兜底
		//   → 前端拿不到 ws_url → 永久黑屏.
		//   同理 group_id 也有完全相同的问题 (前端 `group_id: form.group_id || undefined`).
		//
		//   用 *string 才能区分"未传"与"显式清空".
		NodeID      *string `json:"node_id"`
		GroupID     *string `json:"group_id"`
		Location    string  `json:"location"`
		Description string  `json:"description"`
		// CameraZoneID 是摄像头所属**区域**的 ID (指向 zones 表).
		//
		//	★ 2026-11-04: 与 location 并存的**权威**空间归属.
		//
		//	  location 是自由文本标签 ("东门"), 会分裂、无法区分同名区域.
		//	  camera_zone_id 是权威标识 ⇒ 精确过滤走索引 + 同名区域可区分.
		//
		//	★ 语义: 空串 = 未传 (保持原值).
		//	  与 NodeID/GroupID 的指针语义不同 —— 这里空串只表示"未传",
		//	  避免误清空运维显式配置的区域归属.
		CameraZoneID string `json:"camera_zone_id"`
		// 指针: nil=未传(保持原值), true=启用, false=禁用
		Enabled   *bool      `json:"enabled"`
		AIConfigs []AIConfig `json:"ai_configs"`
		// P1-7 FIX: SampleFPS 也能影响 vision-taskd task, 一起参与 ConfigDigest.
		SampleFPS int `json:"sample_fps"`
		// ONVIF 凭证（更新时可选）
		ONVIFHost     string `json:"onvif_host,omitempty"`
		ONVIFPort     int    `json:"onvif_port,omitempty"`
		ONVIFUsername string `json:"onvif_username,omitempty"`
		ONVIFPassword string `json:"onvif_password,omitempty"`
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
	// ★ 2026-11-03 (bug #camera-location-change-never-reaches-worker):
	//   原始 Location, 用于判断位置是否变更 (决定是否需要重下发).
	originalLocation := cam.Location

	if req.Name != "" {
		cam.Name = req.Name
	}
	if req.URL != "" {
		cam.URL = req.URL
	}
	if req.Protocol != "" {
		cam.Protocol = req.Protocol
	}
	// ★ P0-B FIX: node_id / group_id 改为"未传则保持原值"的部分更新语义.
	//
	//   nil   → 未传, 保持原值 (前端表单未选节点/未选分组时不再误清空).
	//   非 nil → 显式设置; 若为空串, 视为"用户主动清空" (允许, 但下方会校验).
	if req.NodeID != nil {
		cam.NodeID = *req.NodeID
	}
	if req.GroupID != nil {
		cam.GroupID = *req.GroupID
	}
	if req.Location != "" {
		cam.Location = req.Location
	}
	// ★ 2026-11-04: 区域归属变更.
	//
	//	★ 为什么必须支持:
	//	  摄像头被重新划区是常见运维操作 (如把"东门A"从"东门"调整到"东门A区").
	//	  若不支持 ⇒ 区域归属永远只能靠 location 文本推断 ⇒ 空间层级形同虚设.
	//
	//	★ 为什么空串不生效:
	//	  前端表单未提交该字段时 JSON 里可能是 "" ⇒ 无条件赋值会误清空.
	//	  ⇒ 与 location 保持一致的非空才覆盖语义.
	originalZoneID := cam.CameraZoneID
	if req.CameraZoneID != "" {
		cam.CameraZoneID = req.CameraZoneID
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

	// ★★★ 2026-11-03 关键 BUG FIX (bug #config-drift-detection-never-fires):
	//
	//   原实现是 `cfg := prevCfg` —— 这是**指针别名**, 不是拷贝!
	//   于是紧接着的 `cfg.AIConfigs = items` / `cfg.SampleFPS = ...`
	//   会**直接改写 prevCfg**.
	//
	//   后果: digest 对比时 oldDigest 和 newDigest 用的**都是新配置**
	//         ⇒ newDigest == oldDigest ⇒ digestChanged 永远为 false
	//         ⇒ **配置漂移检测整条链路从未生效过** (与本次要实现的
	//           "近期"目标直接冲突).
	//
	//   实测复现 (2026-11-03, 生产环境):
	//     PUT camera 把 threshold 从 0.5 改成 0.7
	//       ⇒ Hub 日志无 "config digest changed"
	//       ⇒ worker 侧 generation 不变, config_digest 不变
	//       ⇒ vision-taskd 仍在用旧阈值跑推理
	//
	//   修复: 必须做**深拷贝**, 让 prevCfg 保持"修改前的快照".
	//
	//   注意: 不能只拷贝 AIConfigs 切片 —— SampleFPS / ONVIF 凭证等标量
	//   同样会被改写, 都要保住原值.
	cfg := &storage.CameraConfig{}
	if prevCfg != nil {
		cfg = prevCfg.Clone()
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

	// ★ P0-A FIX (2026-11-03, bug #camera-update-silent-stream-loss):
	//   URL/NodeID 变更的**前置校验必须发生在 DB 写入之前**.
	//
	//   原理: DB 写入是"提交点". 一旦提交, 新 URL 就成了系统的事实.
	//   如果在提交之后才做可达性校验, 校验失败时 DB 里已经躺着坏 URL,
	//   而 worker 侧还跑着旧流 ⇒ **DB 与实际不一致** (DB 说 .121, 实际流 .94).
	//   后续任何按 DB URL 判断的逻辑 (如 GetStream 的 rtsp_url、UI 展示) 都会误导.
	//
	//   因此: probe-first 必须前置到 DB 提交之前, 失败则完全不碰 DB 和旧流.
	urlChanged := req.URL != "" && req.URL != originalURL
	nodeChanged := req.NodeID != nil && *req.NodeID != originalNodeID

	// ★ 2026-11-03 (bug #camera-location-change-never-reaches-worker):
	//
	//	location 变化必须触发**重新下发**, 否则 Worker 永远收不到新位置.
	//
	//	★ 根因:
	//	  UpdateCamera 只在 (nodeChanged || urlChanged || digestChanged) 时 dispatch.
	//	  ⇒ 只改 location 时**不 dispatch** ⇒ Worker 的 streams.camera_location
	//	    保持旧值 ⇒ Episode 的 zone 用旧位置 ⇒ RAG 给出**过期地点**.
	//
	//	★ 为什么必须重下发而不是"只更新 Hub 侧":
	//	  位置是**摄像头属性**, 但 Worker 侧的 Episode 需要它.
	//	  Worker 没有摄像头元数据表 ⇒ 只能靠建流时下发.
	//	  ⇒ 位置变更必须走 dispatch 链路.
	//
	//	★ 为什么**不需要** release+recreate (不像 url/node 变化):
	//	  location 不影响 vision-taskd task 的任何参数
	//	  (RTSPUrl / AIConfigs / SampleFPS 都不含 location)
	//	  ⇒ 重建 task 是无谓的 NPU 开销与流中断.
	//	  ⇒ 只需**幂等重下发** (worker 的 AlreadyExists 快速路径),
	//	     让它更新 streams.camera_location 即可.
	//
	//	★ 为什么"重下发"足够:
	//	  Worker 的 HandleReceive → CreateStream 会把 CameraLocation 写进
	//	  streams 表 (INSERT OR REPLACE) ⇒ 位置即刻更新.
	//	  之后**新生成**的 Episode 就会带上新 zone.
	//	  (已生成的 Episode 不回填 —— 它们记录的是**事件发生当时**的位置,
	//	   回填会用"现在的位置"污染"过去的事实", 是错误的行为.)
	//	★ 为什么不能与 cam.Location 比较:
	//	  cam.Location 在上方 (字段更新段) 已被赋成新值
	//	  ⇒ `req.Location != cam.Location` **恒为 false** ⇒ 分支永不触发.
	//	  ⇒ 必须与**修改前**的 originalLocation 比较.
	locationChanged := req.Location != "" && req.Location != originalLocation

	// ★ 2026-11-04: 区域归属变更也需要重下发.
	//
	//	★ 为什么:
	//	  Worker 的 streams 表持有 camera_zone_id / camera_zone_name /
	//	  camera_site_id / camera_site_path 快照 ⇒ Episode 的 zone_id
	//	  完全依赖这些字段.
	//	  ⇒ 区域变了但不下发 ⇒ 新 Episode 仍然带旧区域 ⇒ 空间语义陈旧.
	//
	//	★ 为什么与 locationChanged 同一个分支:
	//	  两者都是"只改元数据、不改流参数" ⇒ 同样可以幂等重下发,
	//	  同样不需要重建 vision-taskd task.
	zoneChanged := req.CameraZoneID != "" && req.CameraZoneID != originalZoneID
	spatialChanged := locationChanged || zoneChanged

	if urlChanged {
		// probe-first: 新 URL 可达性预检 (worker 执行 TCP/RTSP 握手, 无 task/无资源消耗).
		//
		// 不可达 → 400 直接返回, **完全不碰旧流和 DB** ⇒ 零副作用.
		if err := h.probeStreamURLOnWorker(c.Request.Context(), originalNodeID, req.URL); err != nil {
			slog.Default().Warn("UpdateCamera: new RTSP URL unreachable; rejecting update, old stream and DB untouched",
				"camera_id", id, "new_url", req.URL, "error", err.Error())
			c.JSON(http.StatusBadRequest, gin.H{
				"error":             "视频流地址不可达, 更新已取消 (原有视频流保持不变): " + err.Error(),
				"camera_id":         id,
				"url":               req.URL,
				"rejected":          true,
				"old_stream_intact": true,
			})
			return
		}
	}

	if err := h.cameraDAO.Update(cam); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}

	// ★★★ 2026-11-05: DB 提交点 —— 从这里起"摄像头已被修改"是既成事实.
	//
	//   置位后, 函数末尾的 defer 会广播 camera_list, **无论**后续
	//   dispatch 成功还是失败 (502 / 200+warning).
	committed = true

	// node_id / url 变化 → 走 delete→create (旧 stream 必须释放).
	//
	// ★ P0-A FIX (2026-11-03, bug #camera-update-silent-stream-loss):
	//   原流程: release(旧) → dispatch(新) → 无论成败都返回 200.
	//   失败时旧流已删、新流未建 ⇒ go2rtc 无 producer ⇒ 前端黑屏, 而 UI 显示"保存成功".
	//
	//   新流程 (三段式, 保证原子性):
	//     (1) probe-first: URL 变更时先探测新 URL 可达性 (见上方, DB 提交前完成).
	//     (2) release + dispatch: 探测通过才释放旧流并下发新流.
	//     (3) 回滚: dispatch 失败 → DB 还原为原 URL/NodeID → 重新 dispatch 旧 URL 恢复旧流
	//         → 返回 502 + 明确错误 ⇒ 前端能感知失败.
	//
	//   原理: "删除" 是不可逆副作用, 因此必须在删除**之前**完成所有可失败的前置校验;
	//   删除之后若失败, 必须有对称的恢复动作, 否则系统进入不可用状态.
	if nodeChanged || urlChanged {
		// (2) 释放旧 stream (避免 AlreadyExists 命中旧 RTSPUrl 的 task).
		if originalNodeID != "" {
			h.releaseStreamOnWorker(originalNodeID, id)
		}

		// (3) 下发新流; 失败则回滚.
		if err := h.DispatchStreamToWorker(c.Request.Context(), cam, req.AIConfigs, "", 0, "", ""); err != nil {
			slog.Default().Error("UpdateCamera: dispatch failed after release; rolling back to previous URL",
				"camera_id", id, "new_url", cam.URL, "old_url", originalURL, "error", err.Error())
			h.rollbackCameraStream(id, originalURL, originalNodeID, originalProtocol, req.AIConfigs)
			c.JSON(http.StatusBadGateway, gin.H{
				"error":       "视频流下发失败, 已回滚到原地址: " + err.Error(),
				"camera_id":   id,
				"rolled_back": true,
			})
			return
		}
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
		if err := h.DispatchStreamToWorker(c.Request.Context(), cam, req.AIConfigs, "", 0, "", ""); err != nil {
			slog.Default().Error("UpdateCamera: config rebuild dispatch failed",
				"camera_id", id, "error", err.Error())
			c.JSON(http.StatusBadGateway, gin.H{
				"error":     "配置重建失败: " + err.Error(),
				"camera_id": id,
			})
			return
		}
		c.JSON(http.StatusOK, gin.H{"camera": toCameraInfo(cam), "config_rebuilt": true})
		return
	}

	// ★ 2026-11-03 (bug #camera-location-change-never-reaches-worker):
	//   location 变更 → **幂等重下发** (不 release, 不重建 task).
	//
	//   理由: location 不参与 vision-taskd task 的任何参数
	//   ⇒ 重建 task 是无谓的 NPU 开销 + 流中断.
	//   只需让 Worker 更新 streams.camera_location.
	if spatialChanged {
		slog.Default().Info("UpdateCamera: spatial context changed; re-dispatching to propagate to worker",
			"camera_id", id,
			"worker_id", cam.NodeID,
			"old_location", originalLocation,
			"new_location", cam.Location,
			"old_zone_id", originalZoneID,
			"new_zone_id", cam.CameraZoneID)
		if cam.NodeID != "" {
			if err := h.DispatchStreamToWorker(c.Request.Context(), cam, req.AIConfigs, "", 0, "", ""); err != nil {
				// ★ 注意: **不回滚 DB**.
				//
				//   理由: location 已在 Hub 侧生效 (查询/映射都用新值),
				//   且重下发失败是**暂时性**的 (网络/worker 忙).
				//   若回滚 DB, 会造成"DB 说 A、实际 worker 跑 B"的不一致,
				//   比"worker 暂时没收到位置"更难排查.
				//
				//   ⇒ 记录告警, 位置会在下次任意 dispatch (建流/重启/配置变更) 时自动补齐.
				slog.Default().Warn("UpdateCamera: location re-dispatch failed; worker will catch up on next dispatch",
					"camera_id", id, "error", err.Error())
				c.JSON(http.StatusOK, gin.H{
					"camera":              toCameraInfo(cam),
					"location_propagated": false,
					"warning":             "位置已更新, 但下发到 worker 失败, 将在下次下发时自动生效: " + err.Error(),
				})
				return
			}
		}
		c.JSON(http.StatusOK, gin.H{"camera": toCameraInfo(cam), "location_propagated": true})
		return
	}

	c.JSON(http.StatusOK, toCameraInfo(cam))

	// ★ 2026-11-05: 广播由函数开头的 defer 统一负责 (绑定 DB 提交点),
	//   这里不再重复调用 —— 重复广播会让所有客户端多拉一次全表.
}

// probeStreamURLOnWorker 让 worker 探测 RTSP URL 的可达性.
//
// 原理: worker 是唯一真正持有到摄像头网络路径的节点 (Hub 所在网段未必能直达摄像头),
// 因此探测必须由 worker 执行.
//
// 返回 nil 表示可达; 非 nil 表示不可达 (含错误原因).
func (h *CameraHandlers) probeStreamURLOnWorker(ctx context.Context, workerID, rtspURL string) error {
	if h.registry == nil {
		return fmt.Errorf("worker registry unavailable")
	}

	var workerObj *worker.Worker
	var err error
	if workerID != "" {
		workerObj, err = h.registry.GetWorker(workerID)
		if err != nil || workerObj == nil {
			return fmt.Errorf("worker %s not found or offline", workerID)
		}
	} else {
		workerObj, err = h.registry.SelectLeastLoaded()
		if err != nil {
			return fmt.Errorf("no available worker: %w", err)
		}
	}

	base := workerObj.Endpoints.APIBase
	if base == "" {
		base = fmt.Sprintf("http://%s:%d", workerObj.IP, workerObj.Port)
	}

	body, _ := json.Marshal(struct {
		URL       string `json:"url"`
		TimeoutMs int    `json:"timeout_ms"`
	}{URL: rtspURL, TimeoutMs: 5000})

	probeCtx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()

	httpReq, err := http.NewRequestWithContext(probeCtx, "POST", base+"/api/v1/streams/probe/connect", bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("build probe request: %w", err)
	}
	httpReq.Header.Set("Content-Type", "application/json")

	resp, err := http.DefaultClient.Do(httpReq)
	if err != nil {
		return fmt.Errorf("probe request to worker failed: %w", err)
	}
	defer resp.Body.Close()

	var result struct {
		Success bool   `json:"success"`
		Error   string `json:"error"`
		Message string `json:"message"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return fmt.Errorf("invalid probe response: %w", err)
	}
	if !result.Success {
		msg := result.Error
		if msg == "" {
			msg = result.Message
		}
		if msg == "" {
			msg = "unreachable"
		}
		return fmt.Errorf("%s", msg)
	}
	return nil
}

// rollbackCameraStream 在 URL 更新失败后恢复原有流.
//
// 步骤:
//  1. DB 还原为 originalURL / originalNodeID / originalProtocol.
//  2. 重新 dispatch 旧 URL, 让 worker 重建原 task + go2rtc producer.
//
// 目的是让"更新失败"不留下"流丢失"的破坏性后果 —— 用户看到的仍是原来可用的视频流.
func (h *CameraHandlers) rollbackCameraStream(cameraID, originalURL, originalNodeID, originalProtocol string, aiConfigs []AIConfig) {
	if h.cameraDAO == nil {
		return
	}
	cam, err := h.cameraDAO.Get(cameraID)
	if err != nil || cam == nil {
		slog.Default().Error("rollbackCameraStream: cannot load camera for rollback",
			"camera_id", cameraID, "error", err.Error())
		return
	}

	cam.URL = originalURL
	cam.NodeID = originalNodeID
	if originalProtocol != "" {
		cam.Protocol = originalProtocol
	}
	if err := h.cameraDAO.Update(cam); err != nil {
		slog.Default().Error("rollbackCameraStream: DB restore failed",
			"camera_id", cameraID, "error", err.Error())
		return
	}

	// 重新下发旧流 (用独立 ctx, 不受原 HTTP 请求取消影响).
	rollbackCtx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()
	if err := h.DispatchStreamToWorker(rollbackCtx, cam, aiConfigs, "", 0, "", ""); err != nil {
		slog.Default().Error("rollbackCameraStream: re-dispatch of previous URL failed",
			"camera_id", cameraID, "url", originalURL, "error", err.Error())
		return
	}
	slog.Default().Info("rollbackCameraStream: previous stream restored",
		"camera_id", cameraID, "url", originalURL, "node_id", originalNodeID)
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
	// ★ P0-C FIX (2026-11-03): 超时从 15s 放宽到 120s.
	//
	//   原理: worker 端 DELETE /api/v1/streams/:id → DeleteStream 的最坏耗时是
	//   DeleteTask (ws RPC) + WaitOperation (60s) + 本地清理. 若 Hub 侧 15s 就放弃,
	//   worker 仍在后台删任务, 而 Hub 紧接着 dispatch 新流 ⇒ 两者竞态,
	//   新 task 可能撞上"旧 task 尚未释放端口" ⇒ 建流失败.
	//
	//   超时必须 ≥ worker 侧清理上界, 否则 release 与 dispatch 之间存在竞态窗口.
	notifyCtx, notifyCancel := context.WithTimeout(context.Background(), 120*time.Second)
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

// resolveEffectiveAIConfigs 取出本次下发应当使用的 AI 配置.
//
// ★ 近期修复 (2026-11-03, bug #config-digest-never-sent-to-worker):
//
//	digest 必须基于**实际下发的那份配置**计算, 否则 digest 与内容不符,
//	worker 侧的漂移检测就是假信号.
//
//	优先级:
//	  (1) 请求里带了 ai_configs → 用请求的 (调用方明确指定).
//	  (2) 请求没带 → 回落到 DB 里 camera.config 存的 (例如 AutoDispatchCameras
//	      这种"按现有配置重新下发"的路径).
//
//	原因: AutoDispatchCameras 走的是 DispatchStreamToWorker(ctx, cam, nil, ...),
//	aiConfigs 为 nil. 若此时 digest 用空列表计算, 会得到一个与真实配置完全不同的
//	摘要 ⇒ worker 每次收到 AutoDispatch 都判定"配置变了" ⇒ 反复重建流.
//	这是必须避免的假阳性.
func resolveEffectiveAIConfigs(cam *storage.Camera, requested []AIConfig) []AIConfig {
	if len(requested) > 0 {
		return requested
	}
	// 回落: 从 DB 的 camera.config 解析.
	if cam == nil || cam.Config == "" {
		return nil
	}
	cfg, err := storage.ParseCameraConfig(cam.Config)
	if err != nil || cfg == nil || len(cfg.AIConfigs) == 0 {
		return nil
	}
	items := make([]AIConfig, 0, len(cfg.AIConfigs))
	for _, it := range cfg.AIConfigs {
		items = append(items, AIConfig{
			Type:         it.Type,
			ModelID:      it.ModelID,
			Threshold:    it.Threshold,
			Enabled:      it.Enabled,
			CoreAffinity: it.CoreAffinity,
			CoreCount:    it.CoreCount,
		})
	}
	return items
}

// resolveEffectiveSampleFPS 取出本次下发应当使用的采样率 (0 = 未设置).
func resolveEffectiveSampleFPS(cam *storage.Camera, requested int) int {
	if requested > 0 {
		return requested
	}
	if cam == nil || cam.Config == "" {
		return 0
	}
	cfg, err := storage.ParseCameraConfig(cam.Config)
	if err != nil || cfg == nil {
		return 0
	}
	return cfg.SampleFPS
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
//
// 修复:
//
//	(a) 记录 worker 通知失败的错误 (而不是 _ discard).
//	(b) 通知失败时不阻断 HTTP 响应 (camera 在 Hub DB 中已删), 但要明确记录 error_code,
//	    供运维定位 "残留 zombie stream" 现象.
//	(c) 即使 worker 通知失败, 仍 release worker 上的 StreamAssignment, 避免后续
//	    /streams/list 接口返回已删除的流.
func (h *CameraHandlers) Delete(c *gin.Context) {
	id := c.Param("id")

	// ★★★ 2026-11-05 根因修复 (bug #camera-list-stale-in-sidebar, 二次根因):
	//
	//   旧代码把 broadcast 挂在**最后一个** c.JSON(200) 之后, 而"通知 worker
	//   停止流失败"这条分支是**提前 return** 的 ⇒ 摄像头已从 DB 删除, 但
	//   **没有广播** ⇒ 所有前端侧栏里的这个摄像头一直显示着, 必须刷新页面才消失.
	//
	//   实测 (2026-11-05, 生产): DELETE 返回
	//     {"success":true,"warning":"camera deleted, but worker stream release failed: ..."}
	//   ⇒ 该分支正是漏广播的那条.
	//
	//   修法同 Create/Update: 广播绑定 DB 提交点 (cameraDAO.Delete 成功之后),
	//   defer + 标志位覆盖所有 return 路径.
	var committed bool
	defer func() {
		if committed {
			h.broadcastCameraListChange("deleted", id)
		}
	}()

	// 先查出摄像头信息（需要 worker_id 来通知 worker 停止流）
	cam, _ := h.cameraDAO.Get(id)

	if err := h.cameraDAO.Delete(id); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}

	// ★ 2026-11-05: DB 提交点 —— 从这里起"摄像头已被删除"是既成事实.
	//   置位后 defer 会广播, 无论后续 worker 通知成功还是失败.
	committed = true

	// 通知 worker 停止流（与 Create 配对）
	// worker_app HandleReceive 中 StreamID = cameraID，Stop 时使用相同的 key
	if cam != nil && cam.NodeID != "" && h.registry != nil {
		streamID := id // 直接使用 camera ID
		// 用独立 ctx (与 HTTP request 解耦) 确保 DELETE 请求返回时 worker 通知仍可完成.
		notifyCtx, notifyCancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer notifyCancel()

		var workerErr error
		if err := h.registry.RequestStreamRelease(notifyCtx, cam.NodeID, streamID); err != nil {
			workerErr = err
			// P0-2: 不再静默 _ 丢弃. 记录 error 以便运维定位 worker 端僵尸流.
			// Hub 端 camera DB 已删, 仍返回 200 给前端 (camera 业务已关闭),
			// 但前端可从 response body 中的 warning 字段看到 "worker 流未释放".
			slog.Default().Warn("DeleteCamera: worker stop notification failed; zombie stream may remain",
				"camera_id", id,
				"worker_id", cam.NodeID,
				"stream_id", streamID,
				"error", err.Error(),
				"remediation", "manual DELETE /api/v1/streams/"+streamID+" on worker "+cam.NodeID)
		}

		// 同步释放 registry 的 StreamAssignment, 避免后续 /streams/list 返回已删除的流.
		//
		// ★ 无论 worker 停流是否成功都要执行:
		//   摄像头记录已从 DB 删除, Hub 侧这份分配必然失效.
		//   修复前该步骤在 worker 失败时被跳过 ⇒ /streams/list 继续返回
		//   指向已删除摄像头的分配. 失败仅 log warn, 不阻断响应.
		if releaseErr := h.registry.ReleaseStream(streamID); releaseErr != nil {
			slog.Default().Warn("DeleteCamera: ReleaseStream from registry failed",
				"camera_id", id,
				"stream_id", streamID,
				"error", releaseErr.Error())
		}

		if workerErr != nil {
			c.JSON(http.StatusOK, gin.H{
				"success":        true,
				"warning":        "camera deleted, but worker stream release failed: " + workerErr.Error(),
				"retry":          "release request has been queued for background retry",
				"remediation":    "DELETE /api/v1/streams/" + streamID + " on worker " + cam.NodeID,
				"worker_node_id": cam.NodeID,
				"stream_id":      streamID,
			})
			return
		}
	}

	c.JSON(http.StatusOK, gin.H{"success": true})

	// ★ 2026-11-05: 广播由函数开头的 defer 统一负责 (绑定 DB 提交点),
	//   这里不再重复调用 —— 重复广播会让所有客户端多拉一次全表.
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
			// ★ 播放令牌绑定 (worker IP, 流 ID, 短期有效期).
			//   K3 上由 nginx 的 auth_request 调 AuthorizeGo2rtcProxy 校验,
			//   令牌为空时 nginx 会拒绝 (见 rivision-hub.conf).
			playToken := h.SignPlaybackToken(w.IP, id)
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

// =============================================================================
// /go2rtc 播放鉴权
// =============================================================================

// go2rtcPlayTokenPrefix 是播放令牌 payload 的前缀, 防止其它签名的字符串被复用.
const go2rtcPlayTokenPrefix = "g2r1"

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

// SignPlaybackToken 签发 /go2rtc 播放令牌.
//
// 格式: g2r1.<worker_ip>.<stream_id>.<exp>.<sig>
//
//	sig = base64url(HMAC-SHA256(secret, "g2r1.<ip>.<stream>.<exp>"))
//
// nginx 的 auth_request 会调用 AuthorizeGo2rtcProxy 用同一密钥校验,
// 因此令牌只能在指定 worker 上播放指定流, 且短期过期.
//
// 返回空串表示未配置密钥 (此时 nginx 侧一律拒绝, 见配置注释).
func (h *CameraHandlers) SignPlaybackToken(workerIP, streamID string) string {
	if h.cfg == nil || h.cfg.Auth.JWTSecret == "" {
		return ""
	}
	exp := time.Now().Add(playbackTokenTTL).Unix()
	payload := fmt.Sprintf("%s.%s.%s.%d", go2rtcPlayTokenPrefix, workerIP, streamID, exp)
	mac := hmac.New(sha256.New, []byte(h.cfg.Auth.JWTSecret))
	mac.Write([]byte(payload))
	return payload + "." + base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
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
	if prefixIdx < 0 || rest[:prefixIdx] != go2rtcPlayTokenPrefix {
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
	// 绑定到流: src 必须与令牌中的流一致, 否则令牌可被复用到同 worker 的其它流.
	if streamID == "" {
		return "", "", fmt.Errorf("token has no stream")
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
	// ★ 播放令牌: nginx 的 auth_request 会校验签名/有效期/worker IP/流 ID,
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
			"success":        false,
			"error":          "worker probe failed: " + err.Error(),
			"worker_node_id": workerObj.ID,
			"worker_ip":      workerObj.IP,
			"worker_port":    workerObj.Port,
			"api_base":       base,
			"diagnostic":     diag,
			"remediation":    "remediation_steps",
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
//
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
//
// ★ P0 FIX (2026-11-04, bug #camera-test-always-succeeds):
//
//	此前实现是**硬编码 stub**:
//	    c.JSON(200, gin.H{"success": true, "message": "camera X is reachable", "latency": 15})
//	⇒ 无论摄像头是否真实可达, **永远返回 success=true**.
//
//	危害 (实测已发生):
//	  2026-11-03 22:14 ~ 2026-11-04 09:58, Worker 10.5.90.70 因磁盘写满
//	  处于崩溃循环 (连续 11 小时无进程监听 9181) —— 而本接口在此期间
//	  依然对任何摄像头返回"连接正常".
//	  ⇒ 用户看到"摄像头正常", 实际整条视频链路已断. 这是比"误报失败"
//	    更危险的**假阳性**: 它掩盖了真实故障, 让运维不去查 Worker.
//
//	修复: 走与 POST /cameras/test-connection 相同的真实探测链路
//	      (Hub → Worker /api/v1/streams/probe/connect → 摄像头 TCP+RTSP).
//	为什么必须由 worker 探测:
//	  worker 是唯一真正持有到摄像头网络路径的节点 (Hub 网段未必能直达摄像头).
func (h *CameraHandlers) Test(c *gin.Context) {
	id := c.Param("id")
	cam, err := h.cameraDAO.Get(id)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"success": false, "error": err.Error()})
		return
	}
	if cam == nil {
		c.JSON(http.StatusNotFound, gin.H{"success": false, "error": "camera not found"})
		return
	}

	// 无 URL ⇒ 无法探测, 明确报错 (而不是假装成功).
	if strings.TrimSpace(cam.URL) == "" {
		c.JSON(http.StatusOK, gin.H{
			"success": false,
			"error":   "camera has no RTSP URL configured",
		})
		return
	}

	// 优先用摄像头绑定的 worker; 否则由 Hub 选择负载最低的可用 worker.
	probeErr := h.probeStreamURLOnWorker(c.Request.Context(), cam.NodeID, cam.URL)
	if probeErr != nil {
		c.JSON(http.StatusOK, gin.H{
			"success": false,
			"error":   probeErr.Error(),
			"message": "连接失败: " + probeErr.Error(),
		})
		return
	}

	c.JSON(http.StatusOK, gin.H{
		"success": true,
		"message": "camera " + id + " is reachable",
		"latency": 0,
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
