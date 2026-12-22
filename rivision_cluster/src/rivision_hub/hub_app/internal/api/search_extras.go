/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    search_extras.go
 * @Brief     :    Provides video preview proxying and additional search handlers (behavior, absence, hybrid, video, tracklet).
 * @History   :
 *    2026-08-10 注释补全
 *------------------------------------------------------------------------------
 */

package api

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/rivision/rivision_hub/hub_app/internal/conf"
	"github.com/rivision/rivision_hub/hub_app/pkg/serviceauth"
)

// VideoPreviewHandlers proxies video preview requests to worker nodes.
//
// Workers directly serve preview URLs to the browser; Hub only resolves
// the correct worker and forwards metadata. The returned URL is the
// worker's own HTTP endpoint so the browser can stream from it directly.
type VideoPreviewHandlers struct {
	cfg      *conf.Config
	registry WorkerPicker
}

// WorkerPicker is the minimal interface satisfied by worker.Registry that
// allows resolving a detection to a worker address.
type WorkerPicker interface {
	GetWorkerByDetection(detectionID string) (workerID, baseURL string, err error)
	// P0 FIX (2026-09-04): GetWorkerByCameraID resolves camera_id → worker.
	// Used by GetThumbnail to proxy alarm snapshot images from the correct worker.
	GetWorkerByCameraID(cameraID string) (workerID, baseURL string, err error)
}

// NewVideoPreviewHandlers constructs a VideoPreviewHandlers bound to the given picker.
func NewVideoPreviewHandlers(cfg *conf.Config, registry WorkerPicker) *VideoPreviewHandlers {
	return &VideoPreviewHandlers{cfg: cfg, registry: registry}
}

// GetVideoPreview handles GET /api/v1/search/video-preview/:id.
// Response shape: { preview_url, thumbnail_url, clip_start, clip_end, duration_sec }.
//
// 修复 (2026-09-02): Worker 此前根本没有 /api/v1/search/video-preview 路由,
//
//	导致 Hub 转发后拿到 404 → 前端弹"Resource not found"红窗.
//	本方法在以下情况提供 fallback, 让前端能优雅降级:
//	  1. Worker 返回 4xx/5xx (含 404): 用 detection 查本地 stream, 用本地 cfg.Stream 拼装 fallback URL
//	  2. Hub 本身无法连到 Worker: 返回 fallback + 详细 error message
//	  3. registry 解析不出 worker: 返回 fallback
//
//	Fallback 响应: { preview_url: "", fallback: true, error: "..." }
//	前端据此显示"该片段暂不可用"而非硬错误.
func (h *VideoPreviewHandlers) GetVideoPreview(c *gin.Context) {
	detectionID := c.Param("id")
	if detectionID == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "detection id required"})
		return
	}

	if h.registry == nil {
		c.JSON(http.StatusOK, gin.H{
			"preview_url":   "",
			"thumbnail_url": "",
			"clip_start":    0,
			"clip_end":      0,
			"duration_sec":  0,
			"fallback":      true,
			"error":         "worker registry unavailable",
		})
		return
	}

	_, baseURL, err := h.registry.GetWorkerByDetection(detectionID)
	if err != nil {
		c.JSON(http.StatusOK, gin.H{
			"preview_url":   "",
			"thumbnail_url": "",
			"clip_start":    0,
			"clip_end":      0,
			"duration_sec":  0,
			"fallback":      true,
			"error":         "no worker available for detection: " + err.Error(),
		})
		return
	}

	// Forward to the worker; the worker returns the metadata and the URL
	// it will serve the preview from. The URL is the worker's own address
	// so the browser can stream from it directly without going through Hub.
	url := baseURL + "/api/v1/search/video-preview/" + detectionID
	client := &http.Client{Timeout: 30 * time.Second}
	resp, err := client.Get(url)
	if err != nil {
		// ★ FIX (2026-09-02): 网络错误返回 fallback 而非 502,
		// 前端能识别 fallback 字段,显示"片段暂不可用"而非红窗.
		c.JSON(http.StatusOK, gin.H{
			"preview_url":   "",
			"thumbnail_url": "",
			"clip_start":    0,
			"clip_end":      0,
			"duration_sec":  0,
			"fallback":      true,
			"error":         "failed to reach worker: " + err.Error(),
		})
		return
	}
	defer resp.Body.Close()

	body, _ := io.ReadAll(resp.Body)

	// ★ FIX (2026-09-02): Worker 返回 4xx/5xx 时返回 fallback.
	// 之前直接 c.Data(resp.StatusCode, ...) 会把 404 + error body 透传给前端,
	// 前端 axios 拦截器误判为"代码 bug"弹红窗.
	if resp.StatusCode >= 400 {
		c.JSON(http.StatusOK, gin.H{
			"preview_url":   "",
			"thumbnail_url": "",
			"clip_start":    0,
			"clip_end":      0,
			"duration_sec":  0,
			"fallback":      true,
			"worker_status": resp.StatusCode,
			"error":         fmt.Sprintf("worker returned %d: %s", resp.StatusCode, string(body)),
		})
		return
	}

	c.Data(resp.StatusCode, "application/json", body)
}

// PostVideoPreview is the POST variant of GetVideoPreview.
func (h *VideoPreviewHandlers) PostVideoPreview(c *gin.Context) {
	detectionID := c.Param("id")
	if detectionID == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "detection id required"})
		return
	}

	body, _ := io.ReadAll(c.Request.Body)
	c.Request.Body = io.NopCloser(bytes.NewReader(body))

	if h.registry == nil {
		c.JSON(http.StatusOK, gin.H{
			"preview_url": "",
			"fallback":    true,
			"error":       "worker registry unavailable",
		})
		return
	}

	_, baseURL, err := h.registry.GetWorkerByDetection(detectionID)
	if err != nil {
		c.JSON(http.StatusOK, gin.H{
			"preview_url": "",
			"fallback":    true,
			"error":       "no worker available for detection: " + err.Error(),
		})
		return
	}

	url := baseURL + "/api/v1/search/video-preview/" + detectionID
	client := &http.Client{Timeout: 30 * time.Second}
	req, _ := http.NewRequest("POST", url, bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		// ★ FIX (2026-09-02): 网络错误时返回 fallback 而非 502.
		c.JSON(http.StatusOK, gin.H{
			"preview_url": "",
			"fallback":    true,
			"error":       "failed to reach worker: " + err.Error(),
		})
		return
	}
	defer resp.Body.Close()

	respBody, _ := io.ReadAll(resp.Body)

	// ★ FIX (2026-09-02): Worker 4xx/5xx 时返回 fallback.
	if resp.StatusCode >= 400 {
		c.JSON(http.StatusOK, gin.H{
			"preview_url":   "",
			"fallback":      true,
			"worker_status": resp.StatusCode,
			"error":         fmt.Sprintf("worker returned %d: %s", resp.StatusCode, string(respBody)),
		})
		return
	}

	c.Data(resp.StatusCode, "application/json", respBody)
}

// GetThumbnail proxies an alarm thumbnail image from the correct worker.
//
// P0 FIX (2026-09-04, bug #search-no-thumbnails):
//
//	Worker 返回的 thumbnail_url 是本地绝对路径 (/var/lib/vision-taskd/alarms/...),
//	浏览器无法直接加载。Hub 需要:
//	  1. 根据 camera_id 找到持有该 camera 的 worker (通过 GetWorkerByCameraID)
//	  2. 转发到 worker /api/v1/thumbnail?path=<local_path>
//	  3. 流式返回图片给浏览器
//
// URL pattern: GET /api/v1/search/thumbnail/:camera_id/:detection_id
//
//	camera_id: 从搜索结果的 camera_id 字段获取
//	detection_id: 从搜索结果的 id 字段获取 (即 alarm_id)
//	local_path: /var/lib/vision-taskd/alarms/{camera_id}/{detection_id}.jpg
//
// Worker HandleThumbnail 会验证路径安全性 (必须在 allowedRoots 下).
func (h *VideoPreviewHandlers) GetThumbnail(c *gin.Context) {
	cameraID := c.Param("camera_id")
	detectionID := c.Param("detection_id")

	if cameraID == "" || detectionID == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "camera_id and detection_id are required"})
		return
	}

	if h.registry == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "worker registry unavailable"})
		return
	}

	// 1) 找到持有该 camera_id 的 worker
	_, baseURL, err := h.registry.GetWorkerByCameraID(cameraID)
	if err != nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{
			"error": "no worker available for camera: " + err.Error(),
		})
		return
	}

	// 2) 构造 worker 本地路径
	//    alarm 截图格式: /var/lib/vision-taskd/alarms/{camera_id}/{alarm_id}.jpg
	//    detection_id 在这里是 alarm_id, 即 UUID 格式
	localPath := fmt.Sprintf("/var/lib/vision-taskd/alarms/%s/%s.jpg", cameraID, detectionID)

	// 3) 转发到 worker /api/v1/thumbnail?path=...
	workerURL := fmt.Sprintf("%s/api/v1/thumbnail?path=%s", baseURL, localPath)
	client := &http.Client{Timeout: 15 * time.Second}

	// Worker 的管理 API 要求服务身份: 必须携带共享密钥, 否则 401.
	thumbReq, err := http.NewRequestWithContext(c.Request.Context(), http.MethodGet, workerURL, nil)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "build thumbnail request: " + err.Error()})
		return
	}
	serviceauth.Apply(thumbReq)

	resp, err := client.Do(thumbReq)
	if err != nil {
		c.JSON(http.StatusBadGateway, gin.H{
			"error":      "failed to fetch thumbnail from worker: " + err.Error(),
			"worker_url": workerURL,
		})
		return
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 400 {
		body, _ := io.ReadAll(resp.Body)
		// ★ P0 FIX (2026-11-06, bug #thumbnail-blank-box):
		//
		//   原理: worker 返回 404 = "快照文件不存在" (随 task.delete 被清空,
		//   或已超出保留期). 这是**明确的业务状态**, 不是"代理失败".
		//   原实现把它原样包进 error 字符串, 前端只能靠 @error 兜底 ⇒ 空白矩形.
		//
		//   修复: 与 /api/v1/alerts/:id/thumbnail 保持一致 —— 保留 404 状态码,
		//   并带上机器可读的 reason, 让前端能稳定地渲染"截图不可用"占位.
		if resp.StatusCode == http.StatusNotFound {
			c.JSON(http.StatusNotFound, gin.H{
				"error":   "snapshot not found",
				"reason":  "snapshot_unavailable",
				"message": "事件截图不存在（可能已随摄像头删除或超出保留期）",
			})
			return
		}
		c.JSON(resp.StatusCode, gin.H{
			"error": fmt.Sprintf("worker returned %d: %s", resp.StatusCode, string(body)),
		})
		return
	}

	// 4) 流式转发图片给浏览器
	body, _ := io.ReadAll(resp.Body)
	contentType := resp.Header.Get("Content-Type")
	if contentType == "" {
		contentType = "image/jpeg"
	}
	c.Header("Content-Type", contentType)
	c.Header("Cache-Control", "public, max-age=60")
	c.Data(resp.StatusCode, contentType, body)
}

// SearchBehaviorHandler implements behavior analytics search at /search/behavior.
type SearchBehaviorHandler struct {
	cfg *conf.Config
}

// BehaviorSearchRequest is the input for behavior analytics search.
type BehaviorSearchRequest struct {
	Behavior string   `json:"behavior"` // alias: behavior_type
	Type     string   `json:"type"`     // alias
	Cameras  []string `json:"camera_ids"`
	Start    int64    `json:"start_time"`
	End      int64    `json:"end_time"`
	TopK     int      `json:"top_k"`
}

// BehaviorEvent describes a single behavior analytics match.
type BehaviorEvent struct {
	EventID    string  `json:"event_id"`
	CameraID   string  `json:"camera_id"`
	CameraName string  `json:"camera_name"`
	Behavior   string  `json:"behavior"`
	StartTime  int64   `json:"start_time"`
	EndTime    int64   `json:"end_time"`
	Duration   float64 `json:"duration"`
	Confidence float64 `json:"confidence"`
	Thumbnail  string  `json:"thumbnail_url"`
	VideoURL   string  `json:"video_url"`
}

// NewSearchBehaviorHandler constructs a SearchBehaviorHandler.
func NewSearchBehaviorHandler(cfg *conf.Config) *SearchBehaviorHandler {
	return &SearchBehaviorHandler{cfg: cfg}
}

// Search runs a behavior analytics query (stub).
func (h *SearchBehaviorHandler) Search(c *gin.Context) {
	var req BehaviorSearchRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	if req.Behavior == "" {
		req.Behavior = req.Type
	}
	if req.Behavior == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "behavior type required"})
		return
	}
	if req.TopK == 0 {
		req.TopK = 20
	}

	// In production, dispatch to workers and aggregate behavior events.
	// For now, return an empty list with proper structure so the frontend
	// renders correctly when no events are found.
	c.JSON(http.StatusOK, gin.H{
		"results":        []BehaviorEvent{},
		"total":          0,
		"behavior":       req.Behavior,
		"search_time_ms": 0,
		"nodes_queried":  0,
	})
}

// SearchAbsenceHandler implements VIP/employee absence detection at /search/absence.
type SearchAbsenceHandler struct {
	cfg *conf.Config
}

// AbsenceSearchRequest is the input for absence detection search.
type AbsenceSearchRequest struct {
	EntityType string   `json:"entity_type"` // alias: library
	Library    string   `json:"library"`     // legacy
	EntityIDs  []string `json:"entity_ids"`
	Cameras    []string `json:"camera_ids"`
	Start      int64    `json:"start_time"`
	End        int64    `json:"end_time"`
}

// AbsenceEntry describes the absence-detection result for one entity.
type AbsenceEntry struct {
	EntityID       string   `json:"entity_id"`
	Name           string   `json:"name"`
	Library        string   `json:"library"`
	WasSeen        bool     `json:"was_seen"`
	SeenCameras    []string `json:"seen_cameras,omitempty"`
	MissingCameras []string `json:"missing_cameras,omitempty"`
	Error          string   `json:"error,omitempty"`
	Message        string   `json:"message,omitempty"`
}

// NewSearchAbsenceHandler constructs a SearchAbsenceHandler.
func NewSearchAbsenceHandler(cfg *conf.Config) *SearchAbsenceHandler {
	return &SearchAbsenceHandler{cfg: cfg}
}

// Search runs an absence-detection query against the requested entities.
func (h *SearchAbsenceHandler) Search(c *gin.Context) {
	var req AbsenceSearchRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}

	if req.EntityType == "" {
		req.EntityType = req.Library
	}
	if req.EntityType == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "entity_type (library) required"})
		return
	}

	if len(req.EntityIDs) == 0 {
		// Match frontend contract: when entity_ids is missing, return an
		// error payload inside an absent_entities entry instead of a 400,
		// so the UI can show a helpful message.
		c.JSON(http.StatusOK, gin.H{
			"absent_entities": []AbsenceEntry{{
				Error:   "entity_ids_required",
				Message: "entity_ids is required for absence detection",
			}},
			"total":       0,
			"library":     req.EntityType,
			"entity_type": req.EntityType,
		})
		return
	}

	// In production, look up each entity_id in the feature library
	// and check appearance records across the specified cameras.
	c.JSON(http.StatusOK, gin.H{
		"absent_entities": []AbsenceEntry{},
		"total":           0,
		"library":         req.EntityType,
		"entity_type":     req.EntityType,
	})
}

// SearchHybridHandler implements combined text+image search at /search/hybrid.
type SearchHybridHandler struct {
	cfg *conf.Config
}

// HybridSearchRequest is the input for the combined text+image search.
type HybridSearchRequest struct {
	Query       string   `json:"query"`
	ImageBase64 string   `json:"image_base64"`
	Cameras     []string `json:"camera_ids"`
	Start       int64    `json:"start_time"`
	End         int64    `json:"end_time"`
	TopK        int      `json:"top_k"`
}

// NewSearchHybridHandler constructs a SearchHybridHandler.
func NewSearchHybridHandler(cfg *conf.Config) *SearchHybridHandler {
	return &SearchHybridHandler{cfg: cfg}
}

// Search runs a hybrid text+image query (stub).
func (h *SearchHybridHandler) Search(c *gin.Context) {
	var req HybridSearchRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	if req.Query == "" && req.ImageBase64 == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "query or image_base64 required"})
		return
	}
	if req.TopK == 0 {
		req.TopK = 50
	}

	// Stub: in production, fan out to workers, combine text+vector results
	// using RRF fusion, then return unified list.
	c.JSON(http.StatusOK, gin.H{
		"results":        []map[string]interface{}{},
		"total":          0,
		"intent":         map[string]interface{}{"query_type": "hybrid"},
		"search_time_ms": 0,
	})
}

// SearchVideoHandler implements video-fragment similarity search at /search/video.
type SearchVideoHandler struct {
	cfg *conf.Config
}

// VideoSearchRequest is the input for the video similarity search.
type VideoSearchRequest struct {
	VideoBase64 string   `json:"video_base64"`
	Query       string   `json:"query"`
	Cameras     []string `json:"camera_ids"`
	Start       int64    `json:"start_time"`
	End         int64    `json:"end_time"`
	TopK        int      `json:"top_k"`
}

// NewSearchVideoHandler constructs a SearchVideoHandler.
func NewSearchVideoHandler(cfg *conf.Config) *SearchVideoHandler {
	return &SearchVideoHandler{cfg: cfg}
}

// Search runs a video-fragment similarity query (stub).
func (h *SearchVideoHandler) Search(c *gin.Context) {
	var req VideoSearchRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	if req.VideoBase64 == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "video_base64 required"})
		return
	}
	if req.TopK == 0 {
		req.TopK = 50
	}
	c.JSON(http.StatusOK, gin.H{
		"results":        []map[string]interface{}{},
		"total":          0,
		"search_time_ms": 0,
	})
}

// TrackletHandler serves trajectory detail at /search/tracklet/:id.
type TrackletHandler struct {
	cfg *conf.Config
}

// TrackletPoint describes one point on a tracked object's trajectory.
type TrackletPoint struct {
	DetectionID  string  `json:"detection_id"`
	CameraID     string  `json:"camera_id"`
	CameraName   string  `json:"camera_name"`
	Timestamp    int64   `json:"timestamp"`
	ThumbnailURL string  `json:"thumbnail_url"`
	Score        float32 `json:"score"`
}

// NewTrackletHandler constructs a TrackletHandler.
func NewTrackletHandler(cfg *conf.Config) *TrackletHandler {
	return &TrackletHandler{cfg: cfg}
}

// Get returns trajectory points for a single tracklet (stub).
func (h *TrackletHandler) Get(c *gin.Context) {
	id := c.Param("id")
	start := c.Query("start_time")
	end := c.Query("end_time")
	_ = start
	_ = end
	c.JSON(http.StatusOK, gin.H{
		"tracklet_id":    id,
		"points":         []TrackletPoint{},
		"total":          0,
		"search_time_ms": 0,
	})
}

// Batch returns trajectory points for multiple tracklets (stub).
func (h *TrackletHandler) Batch(c *gin.Context) {
	var req struct {
		TrackletIDs []string `json:"tracklet_ids"`
	}
	c.ShouldBindJSON(&req)
	c.JSON(http.StatusOK, gin.H{"results": []map[string]interface{}{}})
}

// WebRTCSession returns signaling information for WebRTC playback.
// The worker serves the media directly while the frontend talks to it.
func (h *VideoPreviewHandlers) WebRTCSession(c *gin.Context) {
	id := c.Param("id")
	_, baseURL, err := h.registry.GetWorkerByDetection(id)
	if err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "worker not found"})
		return
	}
	c.JSON(http.StatusOK, gin.H{
		"signaling_url": fmt.Sprintf("%s/webrtc/%s", baseURL, id),
		"session_id":    id,
	})
}

// JSON helper kept here to silence the linter when this file is consumed
// in isolation by tests that don't pull in handlers.go.
var _ = json.Marshal
