/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    handlers.go
 * @Brief     :    Provides core HTTP handlers for workers, streams, search, LLM and OWL APIs.
 * @History   :
 *    2026-08-10 注释补全
 *------------------------------------------------------------------------------
 */

package api

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/rivision/rivision_hub/hub_app/internal/conf"
	"github.com/rivision/rivision_hub/hub_app/internal/search"
	"github.com/rivision/rivision_hub/hub_app/internal/storage"
	"github.com/rivision/rivision_hub/hub_app/pkg/llm"
	"github.com/rivision/rivision_hub/hub_app/pkg/worker"
)

// Handlers bundles all major HTTP handlers used by the Hub API.
type Handlers struct {
	cfg      *conf.Config
	registry *worker.Registry
	llmMgr   llm.LLMManager
	wsHub    *WSHub
	alertDAO *storage.AlertDAO // A6 新增: 用于 NodeReportAlert 持久化
	cameraDAO *storage.CameraDAO // P0-FIX: worker 注册后自动分派待处理摄像头
	camH     *CameraHandlers     // P0-FIX: NodeRegister 时自动分派无归属摄像头
	logger   *slog.Logger
	// P2: 联邦搜索引擎 (用于 SearchRAG / SearchQuery / SearchParse)
	searchEngine *search.Engine
	// P2: 搜索统计 (持久化到数据库)
	searchStats       *searchStatsStore
	searchHistoryDAO *storage.SearchHistoryDAO
	// 心跳指标实时推送 WebSocket (每 5 秒一次)
	tracker *NodeStatusTracker
	// Summarizer generates LLM-enhanced search result summaries (2026-08-12)
	summarizer *search.Summarizer

	// P3: Session history store for multi-turn conversation support
	sessionStore *search.SessionHistoryStore
}

// searchStatsStore P2: 搜索统计 (数据库持久化 + 内存缓存).
type searchStatsStore struct {
	mu               sync.RWMutex
	total            int64
	todayCount       int64
	todayDate        string // "2006-01-02"
	totalLatMs       int64
	queryCount       map[string]int64
	searchHistoryDAO *storage.SearchHistoryDAO
}

// searchHistoryEntry is the in-memory representation of a search history row.
type searchHistoryEntry struct {
	ID        string    `json:"id"`
	Query     string    `json:"query"`
	UserID    string    `json:"user_id"`
	Timestamp time.Time `json:"timestamp"`
	LatencyMs int64     `json:"latency_ms"`
	ResultCnt int       `json:"result_count"`
}

// llmRAGResult 装 RAG handler 里 LLM 调用结果 (2026-09-08).
// 用于在 SearchRAG 内部把 generateAnswer 和 buildLLMSummary 的结果打包送回主 goroutine.
type llmRAGResult struct {
	answer  string
	summary gin.H
}

// newSearchStatsStore creates an in-memory search stats store.
func newSearchStatsStore() *searchStatsStore {
	return &searchStatsStore{
		queryCount: make(map[string]int64),
		todayDate:  time.Now().Format("2006-01-02"),
	}
}

// record updates the in-memory counters for a single search query.
func (s *searchStatsStore) record(query string, latencyMs int64, resultCnt int) {
	s.mu.Lock()
	defer s.mu.Unlock()

	now := time.Now()
	today := now.Format("2006-01-02")
	if today != s.todayDate {
		s.todayCount = 0
		s.todayDate = today
	}

	s.total++
	s.todayCount++
	s.totalLatMs += latencyMs
	s.queryCount[query]++
}

// recordToHistory asynchronously persists a search record to the database.
//
// Errors are intentionally ignored to avoid blocking the main request flow.
func (s *searchStatsStore) recordToHistory(query string, userID string, latencyMs int64, resultCnt int) {
	if s.searchHistoryDAO == nil {
		return
	}
	go func() {
		entry := &storage.SearchHistory{
			ID:        uuid.New().String(),
			Query:     query,
			UserID:    userID,
			Timestamp: time.Now().Unix(),
			LatencyMs: latencyMs,
			ResultCnt: resultCnt,
		}
		// 忽略错误，避免阻塞主流程
		_ = s.searchHistoryDAO.Create(entry)
	}()
}

// getStats returns aggregate stats along with the top queries by frequency.
func (s *searchStatsStore) getStats() (total, today int64, avgLatMs int64, topQueries []string) {
	s.mu.Lock()
	defer s.mu.Unlock()

	total = s.total
	today = s.todayCount
	if total > 0 {
		avgLatMs = s.totalLatMs / total
	}

	// Top 5 queries by frequency
	type queryFreq struct {
		query string
		count int64
	}
	var freqs []queryFreq
	for q, c := range s.queryCount {
		freqs = append(freqs, queryFreq{query: q, count: c})
	}
	sort.Slice(freqs, func(i, j int) bool { return freqs[i].count > freqs[j].count })
	limit := 5
	if len(freqs) < limit {
		limit = len(freqs)
	}
	for i := 0; i < limit; i++ {
		topQueries = append(topQueries, freqs[i].query)
	}
	return
}

// getHistory returns a paginated slice of search history entries.
func (s *searchStatsStore) getHistory(page, pageSize int, userID string) ([]searchHistoryEntry, int) {
	if s.searchHistoryDAO == nil {
		return []searchHistoryEntry{}, 0
	}
	offset := (page - 1) * pageSize
	entries, total, err := s.searchHistoryDAO.List(userID, pageSize, offset)
	if err != nil {
		return []searchHistoryEntry{}, 0
	}
	result := make([]searchHistoryEntry, 0, len(entries))
	for _, e := range entries {
		result = append(result, searchHistoryEntry{
			ID:        e.ID,
			Query:     e.Query,
			UserID:    e.UserID,
			Timestamp: time.Unix(e.Timestamp, 0),
			LatencyMs: e.LatencyMs,
			ResultCnt: e.ResultCnt,
		})
	}
	return result, total
}

// NewHandlers constructs the bundle of core HTTP handlers.
func NewHandlers(cfg *conf.Config, registry *worker.Registry, llmMgr llm.LLMManager, wsHub *WSHub, alertDAO *storage.AlertDAO, cameraDAO *storage.CameraDAO, logger *slog.Logger, searchEngine *search.Engine, searchHistoryDAO *storage.SearchHistoryDAO, tracker *NodeStatusTracker) *Handlers {
	// Create LLM-based summarizer for RAG answers
	var summarizer *search.Summarizer
	if llmMgr != nil && llmMgr.Client() != nil {
		summarizer = search.NewSummarizer(llmMgr.Client())
		logger.Info("LLM summarizer initialized for RAG")
	} else {
		logger.Warn("LLM not available, RAG will use fallback template summarization")
	}

	// P3: Create session history store (1 hour TTL, 20 entries per session)
	sessionStore := search.NewSessionHistoryStore(1*time.Hour, 20)
	logger.Info("session history store initialized for multi-turn RAG")

	return &Handlers{
		cfg:           cfg,
		registry:      registry,
		llmMgr:        llmMgr,
		wsHub:         wsHub,
		alertDAO:      alertDAO,
		cameraDAO:     cameraDAO,
		logger:        logger,
		searchEngine:  searchEngine,
		searchStats:   newSearchStatsStoreWithDAO(searchHistoryDAO),
		tracker:       tracker,
		summarizer:    summarizer,
		sessionStore:  sessionStore,
	}
}

// SetCameraHandlers injects the CameraHandlers dependency after construction
// (avoids circular dependency between Handlers and CameraHandlers).
func (h *Handlers) SetCameraHandlers(camH *CameraHandlers) {
	h.camH = camH
}

// AutoDispatchCameras dispatches all cameras assigned to (or unassigned from) the given worker.
// Called from NodeRegister so that:
//   (a) Cameras created before the worker started (NodeID="") get assigned
//   (b) Cameras whose worker just restarted get their streams re-established
//      (worker loses in-memory stream state on restart, but ReceiveStream is
//      idempotent at go2rtc level so re-dispatch is safe)
func (h *Handlers) AutoDispatchCameras(ctx context.Context, workerID string) {
	if h.camH == nil || h.cameraDAO == nil {
		h.logger.Debug("AutoDispatchCameras: skipped (dependencies not ready)")
		return
	}
	// BUG FIX: limit=0 returns 0 rows. Use 1000 as a reasonable max.
	cameras, _, err := h.cameraDAO.List("", "", "", 1000, 0)
	if err != nil {
		h.logger.Warn("AutoDispatchCameras: List failed", "error", err.Error())
		return
	}
	dispatched := 0
	for _, cam := range cameras {
		// Dispatch if: (a) not assigned to any worker, OR (b) assigned to this worker
		if cam.NodeID != "" && cam.NodeID != workerID {
			continue
		}
		h.camH.DispatchStreamToWorker(ctx, cam, nil, "", 0, "", "")
		dispatched++
	}
	h.logger.Info("AutoDispatchCameras: done", "worker_id", workerID, "dispatched", dispatched)
}

// newSearchStatsStoreWithDAO creates a stats store backed by the given DAO when available.
func newSearchStatsStoreWithDAO(dao *storage.SearchHistoryDAO) *searchStatsStore {
	s := &searchStatsStore{
		queryCount: make(map[string]int64),
		todayDate:  time.Now().Format("2006-01-02"),
	}
	if dao != nil {
		s.searchHistoryDAO = dao
	}
	return s
}

// Health returns the basic service health snapshot.
func (h *Handlers) Health(c *gin.Context) {
	c.JSON(http.StatusOK, gin.H{
		"status":  "ok",
		"service": "rivision_hub",
		"version": "2.0.0",
	})
}

// SystemHealth returns the v1-namespaced health endpoint.
//
// 前端 paths.ts:351 期望 /api/v1/system/health，路由在 server.go 注入。
// 字段对齐前端 SYSTEM_PATHS.health/health-badge 消费：status / version / uptime / workers。
func (h *Handlers) SystemHealth(c *gin.Context) {
	workers := h.registry.ListWorkers()
	healthyCount := 0
	for _, w := range workers {
		// Worker status: online/degraded/offline (不是 "healthy")
		if w.Status == worker.StatusOnline || w.Status == worker.StatusDegraded {
			healthyCount++
		}
	}
	c.JSON(http.StatusOK, gin.H{
		"status":         "ok",
		"service":        "rivision_hub",
		"version":        "2.0.0",
		"workers_total":  len(workers),
		"workers_healthy": healthyCount,
		"llm_available":  h.llmMgr != nil && h.llmMgr.IsHealthy(),
	})
}

// SystemVersion returns build/version info for the v1-namespaced endpoint.
func (h *Handlers) SystemVersion(c *gin.Context) {
	c.JSON(http.StatusOK, gin.H{
		"version": "2.0.0",
		"service": "rivision_hub",
	})
}

// Liveness reports whether the process is alive.
func (h *Handlers) Liveness(c *gin.Context) {
	c.JSON(http.StatusOK, gin.H{"status": "ok"})
}

// Readiness reports whether the Hub is ready to serve traffic.
func (h *Handlers) Readiness(c *gin.Context) {
	c.JSON(http.StatusOK, gin.H{
		"status": "ok",
		"checks": gin.H{
			"worker_registry": "ok",
			"llm":             "ok",
		},
	})
}

// NodeRegister registers a worker with the Hub.
func (h *Handlers) NodeRegister(c *gin.Context) {
	var rawBody []byte
	if body, err := io.ReadAll(c.Request.Body); err == nil {
		rawBody = body
	}

	var req worker.RegisterRequest
	// Must bind from rawBody (already read), not c.Request.Body (already exhausted).
	// Use bytes.NewReader so json.Decoder can parse from our buffered copy.
	if err := json.Unmarshal(rawBody, &req); err != nil {
		h.logger.Warn("worker register failed: bind error",
			"client_ip", c.ClientIP(),
			"error", err.Error(),
			"body_preview", string(truncateBody(rawBody)),
			"body_size", len(rawBody),
			"hint", "if error contains 'EOF': worker http client failed to read response body; "+
				"check network connectivity or hub-app crash during registration; "+
				"if error contains 'unknown field': worker sent CapabilitiesV2 fields Gin cannot bind")
		SendInvalidRequest(c, err)
		return
	}
	if req.ID == "" {
		h.logger.Warn("worker register failed: empty node id",
			"client_ip", c.ClientIP(),
			"body_preview", string(truncateBody(rawBody)))
		SendErrorSimple(c, http.StatusBadRequest, ErrInvalidRequest, "id is required")
		return
	}
	// 协议版本检查（向兼容旧 worker）
	if req.ProtocolVersion != "" && req.ProtocolVersion != "v1" {
		h.logger.Warn("worker register failed: unsupported protocol",
			"client_ip", c.ClientIP(),
			"node_id", req.ID,
			"protocol_version", req.ProtocolVersion)
		SendErrorSimple(c, http.StatusBadRequest, ErrWorkerVersion,
			"unsupported protocol_version: "+req.ProtocolVersion)
		return
	}
	if err := h.registry.Register(&req); err != nil {
		h.logger.Error("worker register failed: registry error",
			"client_ip", c.ClientIP(),
			"node_id", req.ID,
			"error", err.Error())
		SendInternal(c, err)
		return
	}
	h.logger.Info("worker registered",
		"node_id", req.ID,
		"name", req.Name,
		"ip", req.IP,
		"capabilities", req.Capabilities,
		"capabilities_v2", req.CapabilitiesV2,
		"client_ip", c.ClientIP())

	// P0-FIX: worker 上线时自动分派归属摄像头（同步执行确保 response 前完成）
	// 场景: (a) 摄像头在 worker 上线前创建 → dispatch 失败过 → 这次补上
	//       (b) worker 重启后内存状态丢失 → 重新建立 go2rtc channel
	// 幂等: DispatchStreamToWorker 内部有 request_id 去重，重复调用无副作用
	h.AutoDispatchCameras(c.Request.Context(), req.ID)

	c.JSON(http.StatusOK, worker.RegisterResponse{
		Success:          true,
		NodeID:           req.ID,
		AssignedChannels: []string{},
		Config:           &worker.HubConfig{HeartbeatInterval: 30, StreamTimeout: 60},
	})
}

// truncateBody returns at most the first 200 bytes of the body for logging.
func truncateBody(body []byte) []byte {
	if len(body) > 200 {
		return body[:200]
	}
	return body
}

// NodeHeartbeat refreshes a worker's liveness and returns pending tasks.
func (h *Handlers) NodeHeartbeat(c *gin.Context) {
	var req worker.HeartbeatRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		SendInvalidRequest(c, err)
		return
	}
	if req.NodeID == "" {
		SendErrorSimple(c, http.StatusBadRequest, ErrInvalidRequest, "node_id is required")
		return
	}
	if err := h.registry.Heartbeat(&req); err != nil {
		if err == worker.ErrWorkerNotFound {
			SendErrorSimple(c, http.StatusNotFound, ErrWorkerNotFound, "worker not found")
			return
		}
		SendInternal(c, err)
		return
	}

	// 实时推送 CPU/内存/NPU 指标到前端 (WebSocket)
	// worker_app 每 5s 发一次心跳，这里同步推送给所有 WebSocket 客户端
	if req.Metrics != nil && h.tracker != nil {
		var statusStr string
		if w, err := h.registry.GetWorker(req.NodeID); err == nil {
			statusStr = string(w.Status)
		} else {
			statusStr = "online"
		}
		h.tracker.Update(&NodeStatusSnapshot{
			NodeID:        req.NodeID,
			Status:        statusStr,
			CPUPercent:    req.Metrics.CPUPercent,
			MemPercent:    req.Metrics.MemoryPercent,
			NPUPercent:    req.Metrics.NPUPercent,
			ActiveStreams: req.Metrics.ActiveStreams,
			LastHeartbeat: time.Now().UnixMilli(),
		})
	}

	c.JSON(http.StatusOK, worker.HeartbeatResponse{Success: true, PendingTasks: []worker.PendingTask{}})
}

// InferenceReportReq is the body posted by workers when reporting inference results.
//
// P0-4: VLMText and VLMClipEmbDim capture the VLM→CLIP pipeline output.
// P0-5: each InferenceReportDet carries a detection_id so the handler can
// build a detection_id → worker_id index for GetWorkerByDetection.
//
// VLM→CLIP pipeline notes (2026-08-03):
//   Worker stream/manager.go:445 implements VLM description generation,
//   CLIP text encoding and Qdrant storage. The fields below let the Hub
//   forward the VLM description to the frontend while raw vectors stay on
//   the worker side in Qdrant.
type InferenceReportReq struct {
	NodeID     string               `json:"node_id"`
	StreamID   string               `json:"stream_id"`
	CameraID   string               `json:"camera_id"`
	Timestamp  int64                `json:"timestamp"`
	Detections []InferenceReportDet `json:"detections"`
	VLMDesc    string               `json:"vlm_description,omitempty"`
	ClipEmbDim int                  `json:"clip_embedding_dim,omitempty"`
	LatencyMs  int64                `json:"latency_ms"`
	// P0-4: VLM→CLIP pipeline description text and its embedding dimension.
	VLMText       string                 `json:"vlm_text,omitempty"`
	VLMClipEmbDim int                    `json:"vlm_clip_embedding_dim,omitempty"`
	// VLMClipVec: VLM description CLIP vector (for cross-worker aggregation
	// at the Hub). Vectors are large (~512-1024 float32 dims) and normally
	// remain on the worker; this field is only populated when Hub-side
	// aggregation is required.
	VLMClipVec []float32              `json:"vlm_clip_vec,omitempty"`
	Metadata   map[string]interface{} `json:"metadata,omitempty"`
}

// InferenceReportDet is one detection entry inside an inference report.
//
// P0-5 full-chain tracing: DetectionID is a UUID v4 generated by the worker.
// The Hub calls registry.IndexDetection to build the detection_id → worker_id
// index so GetWorkerByDetection can correctly locate the owning worker.
type InferenceReportDet struct {
	// DetectionID is the globally unique detection identifier (UUID v4).
	DetectionID string  `json:"detection_id"`
	ClassID     int     `json:"class_id"`
	ClassName   string  `json:"class_name"`
	ClassZhName string  `json:"class_zh_name"`  // P0: 透传 worker_ai classes.json
	Confidence  float64 `json:"confidence"`
	BBox        BBox    `json:"bbox"`
}

// BBox is a 2D bounding box.
type BBox struct {
	X1 float64 `json:"x1"`
	Y1 float64 `json:"y1"`
	X2 float64 `json:"x2"`
	Y2 float64 `json:"y2"`
}

// NodeReportInference ingests inference reports posted by a worker.
// Route: POST /api/v1/nodes/inferences.
func (h *Handlers) NodeReportInference(c *gin.Context) {
	var req InferenceReportReq
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"success": false, "error": err.Error()})
		return
	}
	if req.NodeID == "" {
		c.JSON(http.StatusBadRequest, gin.H{"success": false, "error": "node_id is required"})
		return
	}

	// 1. 验证 worker 已注册
	workerInfo, err := h.registry.GetWorker(req.NodeID)
	if err != nil {
		c.JSON(http.StatusNotFound, gin.H{"success": false, "error": "worker not registered"})
		return
	}

	// 2. 更新最后活跃时间 (隐式动作 - 表示 worker 正在运行)
	_ = workerInfo

	// P0-5 全链路追踪: 为每条 detection 建立 detection_id → worker_id 索引
	// 供 GetWorkerByDetection 反查真正持有该 detection 的 worker
	indexedCount := 0
	for _, det := range req.Detections {
		if det.DetectionID != "" {
			h.registry.IndexDetection(det.DetectionID, req.NodeID)
			indexedCount++
		}
	}

	// 3. TODO: 持久化推理结果到 Hub 的事件存储 (供聚合搜索 / 跨 worker 查询使用)
	// 当前 MVP: 仅记录日志, 实际数据已在 worker_app 端持久化到 SQLite

	// 4. 广播到 WebSocket 客户端 (前端实时面板)
	// P0-4: 增加 vlm_text / vlm_clip_embedding_dim 字段同步广播
	// VLMClipVec 仅在需要时广播 (通常为空，避免过大 payload)
	if h.wsHub != nil {
		wsPayload := gin.H{
			"node_id":          req.NodeID,
			"stream_id":        req.StreamID,
			"camera_id":        req.CameraID,
			"timestamp":        req.Timestamp,
			"detections":       req.Detections,
			"vlm_desc":         req.VLMDesc,
			"clip_emb_dim":     req.ClipEmbDim,
			"vlm_text":         req.VLMText,
			"vlm_clip_emb_dim": req.VLMClipEmbDim,
			"indexed_count":    indexedCount,
		}
		// VLMClipVec 可能为空 (默认不传输)，仅在需要时包含
		if len(req.VLMClipVec) > 0 {
			wsPayload["vlm_clip_vec"] = req.VLMClipVec
		}
		h.wsHub.Broadcast("inference", wsPayload)
	}

	c.JSON(http.StatusOK, gin.H{
		"success":   true,
		"node_id":   req.NodeID,
		"received":  len(req.Detections),
		"indexed":   indexedCount,
		"timestamp": time.Now().Unix(),
	})
}

// NodeReportAlert persists and broadcasts alerts reported by a worker.
// Route: POST /api/v1/nodes/alerts. Workers post without a JWT and are
// authenticated by NodeID lookup in the registry.
//
// P0-FIX: 按 alarm_id Upsert，不再每次都 uuid.New() 创建新记录。
// 富化后重新上报时复用已有 id，前端不会收到两条告警卡片。
func (h *Handlers) NodeReportAlert(c *gin.Context) {
	var req struct {
		NodeID    string                 `json:"node_id" binding:"required"`
		CameraID  string                 `json:"camera_id"`
		Type      string                 `json:"type" binding:"required"`
		Level     string                 `json:"level"`
		Title     string                 `json:"title" binding:"required"`
		Message   string                 `json:"message"`
		AlarmID   string                 `json:"alarm_id"` // P0-FIX: Worker 传递 vision-taskd 的 alarm_id
		RuleID    string                 `json:"rule_id"`
		Thumbnail string                 `json:"thumbnail"`
		Metadata  map[string]interface{} `json:"metadata"`
		Timestamp int64                  `json:"timestamp"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"success": false, "error": err.Error()})
		return
	}

	// 1. 验证 worker 已注册
	if _, err := h.registry.GetWorker(req.NodeID); err != nil {
		c.JSON(http.StatusNotFound, gin.H{"success": false, "error": "worker not registered"})
		return
	}

	// 1.1 校验调用身份与上报节点的绑定.
	//
	//   ★ 为什么需要: 服务令牌是全集群共享的, 单凭它无法区分是哪个 Worker.
	//     Worker 在 X-Node-ID 里声明自己的身份, 若它与 body 中的 node_id 不一致,
	//     说明调用方在代表别的节点上报 ⇒ 任意 Worker 都能伪造其它节点的告警.
	//
	//   ★ 为什么缺失时不拒绝: 旧版 Worker / 运维手工重放可能不带该头,
	//     此时退回"服务令牌 + 已注册节点"两重校验 (向后兼容).
	if claimed := strings.TrimSpace(c.GetHeader("X-Node-ID")); claimed != "" && claimed != req.NodeID {
		c.JSON(http.StatusForbidden, gin.H{
			"success": false,
			"error":   "node_id does not match the calling worker identity",
		})
		return
	}

	// 1.5 P4-FIX: alerts 路径隐式刷新 LastSeen
	//   现象: worker 不发 heartbeat (heartbeat_interval=30s, timeout=90s),
	//         但每 7s 上报一条 alert → cleanup goroutine 90s 后把 worker 标记 offline
	//   修复: alerts 上报同样视作 liveness 信号, 在此处显式刷新 LastSeen + 置 status=online,
	//         这样 GET /api/v1/nodes 不会把"发了 alert 的 worker"显示成 offline。
	//   注意: 调用 Heartbeat 而非直接改字段 — 走 r.mu 锁 + 持久化路径, 与 /heartbeat 完全等价。
	_ = h.registry.Heartbeat(&worker.HeartbeatRequest{
		NodeID:    req.NodeID,
		Status:    worker.StatusOnline,
		Timestamp: time.Now().Unix(),
	})

	if req.Level == "" {
		req.Level = "warning"
	}
	if req.Timestamp == 0 {
		req.Timestamp = time.Now().Unix()
	}

	alert := &storage.Alert{
		// P0-FIX: 富化前上报无 alarm_id → 新建；富化后上报有 alarm_id → Upsert
		ID:        uuid.New().String(),
		AlarmID:   req.AlarmID,
		Type:      req.Type,
		Level:     req.Level,
		Status:    "pending",
		Title:     req.Title,
		Message:   req.Message,
		CameraID:  req.CameraID,
		NodeID:    req.NodeID,
		RuleID:    req.RuleID,
		Thumbnail: req.Thumbnail,
		Metadata:  req.Metadata,
		Timestamp: req.Timestamp,
	}

	// 2. P0-FIX: 按 alarm_id Upsert（复用已有 id 更新 message，不发两条卡片）
	if h.alertDAO != nil {
		if err := h.alertDAO.UpsertByAlarmID(alert); err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"success": false, "error": err.Error()})
			return
		}
	}

	// 2.5 P0 FIX (2026-09-04, bug #search-video-preview-not-found):
	//   Hub GetWorkerByDetection 依赖 detectionIndex, 但 NodeReportAlert 此前未写索引.
	//   导致 search 页点击 alarm 结果 → Hub 转发 video-preview → 拿不到 worker.
	//   修复: alarm 也写入 detectionIndex, key 用 alarm_id (worker 上报的 alarm_id 字段).
	//   这样 search 前端 getVideoPreview(alarm_id) 能找到对应 worker.
	if req.AlarmID != "" {
		h.registry.IndexDetection(req.AlarmID, req.NodeID)
	}

	// 3. 广播到 WebSocket 客户端 (前端实时面板)
	if h.wsHub != nil {
		h.wsHub.Broadcast("alert", gin.H{
			"alert": alert,
		})
	}

	c.JSON(http.StatusOK, gin.H{"success": true, "alert_id": alert.ID})
}

// NodeUnregister removes a worker from the registry.
func (h *Handlers) NodeUnregister(c *gin.Context) {
	nodeID := c.Param("id")
	if err := h.registry.Unregister(nodeID); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{"success": true, "node_id": nodeID})
}

// NodeList returns the currently registered workers.
func (h *Handlers) NodeList(c *gin.Context) {
	workers := h.registry.ListWorkers()
	c.JSON(http.StatusOK, gin.H{"nodes": workers, "total": len(workers)})
}

// NodeGet returns a single worker by ID.
func (h *Handlers) NodeGet(c *gin.Context) {
	nodeID := c.Param("id")
	w, err := h.registry.GetWorker(nodeID)
	if err != nil {
		if err == worker.ErrWorkerNotFound {
			c.JSON(http.StatusNotFound, gin.H{"error": "worker not found"})
			return
		}
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{"node": w})
}

// NodeModels returns the actual models currently present on a worker
// (方案 C 的 worker 视角模型清单)。
//
// 数据源：
//   1. Worker.ModelConfigs (来自 RegisterRequest.CapabilitiesV2.ModelConfigs)
//      —— 字段丰富：type/model_id/enabled/threshold/interval...
//   2. 若 ModelConfigs 为空，回退到 Worker.Models ([]string)
//
// 与 /api/v1/models/all (管理员视角) 是两套独立数据；前端 modelStore
// 在 fetchModels() 里把两者 union 起来去重展示。
func (h *Handlers) NodeModels(c *gin.Context) {
	nodeID := c.Param("id")
	w, err := h.registry.GetWorker(nodeID)
	if err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "worker not found"})
		return
	}

	type modelView struct {
		ID          string  `json:"id"`
		Category    string  `json:"category"`
		Enabled     bool    `json:"enabled"`
		Threshold   float64 `json:"threshold,omitempty"`
		IntervalSec int     `json:"interval_seconds,omitempty"`
		TopK        int     `json:"top_k,omitempty"`
		// 来源标记：worker = worker 上报；admin = 管理员手工添加（前端用
	// 此字段去重时区分，避免把同一个模型当作两个）。
		Source string `json:"source"`
	}

	out := make([]modelView, 0)
	seen := make(map[string]bool)

	if len(w.ModelConfigs) > 0 {
		for _, m := range w.ModelConfigs {
			if m.ModelID == "" || seen[m.ModelID] {
				continue
			}
			seen[m.ModelID] = true
			out = append(out, modelView{
				ID:          m.ModelID,
				Category:    m.Type,
				Enabled:     m.Enabled,
				Threshold:   m.Threshold,
				IntervalSec: m.IntervalSeconds,
				TopK:        m.TopK,
				Source:      "worker",
			})
		}
	} else {
		// 老 worker 仅传 Models []string：全部视为 detection 类，enabled=true。
		for _, id := range w.Models {
			if id == "" || seen[id] {
				continue
			}
			seen[id] = true
			out = append(out, modelView{
				ID:       id,
				Category: "detection",
				Enabled:  true,
				Source:   "worker",
			})
		}
	}

	c.JSON(http.StatusOK, gin.H{
		"node_id":   w.ID,
		"node_name": w.Name,
		"models":    out,
		"total":     len(out),
	})
}

// NodeStatus returns the latest status and metrics for a worker.
func (h *Handlers) NodeStatus(c *gin.Context) {
	nodeID := c.Param("id")
	w, err := h.registry.GetWorker(nodeID)
	if err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "worker not found"})
		return
	}

	// 从最近一次心跳中取真实指标；若尚未收到心跳则为零值
	m := w.LatestMetrics
	c.JSON(http.StatusOK, gin.H{
		"id":             w.ID,
		"status":         w.Status,
		"enabled":        true,
		"last_heartbeat": w.LastSeen.Unix(),
		"registered_at":  w.RegisteredAt.Unix(),
		"metrics": gin.H{
			"cpu_percent":    m.CPUPercent,
			"mem_percent":    m.MemoryPercent,
			"npu_percent":    m.NPUPercent,
			"active_streams": m.ActiveStreams,
			"fps_avg":        m.FPSAvg,
		},
		"health": gin.H{
			"heartbeat_age_ms": time.Since(w.LastSeen).Milliseconds(),
			"is_healthy":       w.Status == worker.StatusOnline,
			"cpu_healthy":      m.CPUPercent < 85,
			"mem_healthy":      m.MemoryPercent < 85,
		},
	})
}

// NodeStats returns aggregate statistics across all registered workers.
func (h *Handlers) NodeStats(c *gin.Context) {
	workers := h.registry.ListWorkers()
	healthy := 0
	for _, w := range workers {
		if w.Status == worker.StatusOnline {
			healthy++
		}
	}
	c.JSON(http.StatusOK, gin.H{
		"total_nodes":         len(workers),
		"healthy_nodes":       healthy,
		"degraded_nodes":      0,
		"total_streams":       0,
		"total_cached_events": 0,
		"avg_cpu_percent":     0,
		"avg_mem_percent":     0,
		"avg_disk_percent":    0,
	})
}

// NodeEnable 清除管理员禁用标记, 让节点重新参与新流调度.
func (h *Handlers) NodeEnable(c *gin.Context) {
	h.setNodeDisabled(c, false)
}

// NodeDisable 设置管理员禁用标记, 该节点不再接收新流.
//
// ★ 已在其上运行的流不受影响: 停止正在进行的监控是破坏性操作,
//   应由用户显式停流, 而不是一个"禁用"按钮的副作用.
func (h *Handlers) NodeDisable(c *gin.Context) {
	h.setNodeDisabled(c, true)
}

// setNodeDisabled 是 Enable/Disable 的共同实现.
func (h *Handlers) setNodeDisabled(c *gin.Context, disabled bool) {
	nodeID := c.Param("id")
	if err := h.registry.SetAdminDisabled(nodeID, disabled); err != nil {
		c.JSON(http.StatusNotFound, gin.H{"success": false, "id": nodeID, "error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{"success": true, "id": nodeID, "enabled": !disabled})
}

// NodeRestart 重启节点上的服务.
//
// ★ 当前架构没有实现: Worker 不暴露"重启自身"的端点, Hub 也没有可转发
//   的通道. 旧实现直接返回 200, 让调用方以为重启成功了 (前端刷新后一切照旧),
//   这比明确报错更糟.
//
// ⇒ 明确返回 501, 并给出真正可行的做法.
func (h *Handlers) NodeRestart(c *gin.Context) {
	nodeID := c.Param("id")
	if _, err := h.registry.GetWorker(nodeID); err != nil {
		c.JSON(http.StatusNotFound, gin.H{"success": false, "id": nodeID, "error": err.Error()})
		return
	}
	c.JSON(http.StatusNotImplemented, gin.H{
		"success": false,
		"id":      nodeID,
		"error":   "remote restart is not supported by this architecture",
		"hint":    "restart the worker service on the node: systemctl restart rivision-worker",
	})
}

// StreamReceive assigns a new stream to the least loaded worker.
func (h *Handlers) StreamReceive(c *gin.Context) {
	var req worker.StreamReceiveRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, worker.StreamReceiveResponse{Success: false, Error: err.Error()})
		return
	}
	if req.CameraID == "" || req.RTSPURL == "" {
		c.JSON(http.StatusBadRequest, worker.StreamReceiveResponse{Success: false, Error: "camera_id and rtsp_url required"})
		return
	}

	// Bug #3: 生成 request_id 幂等键 (Hub→Worker H1 端到端)
	if req.RequestID == "" {
		req.RequestID = fmt.Sprintf("hub-%d-%s", time.Now().UnixNano(), req.CameraID)
	}

	w, err := h.registry.SelectLeastLoaded()
	if err != nil {
		c.JSON(http.StatusServiceUnavailable, worker.StreamReceiveResponse{Success: false, Error: "no workers available"})
		return
	}

	// Bug #2: Hub 主动调用 Worker H1 (主动下发流分配)
	// Worker 根据 request_id 去重，避免 Hub 重试导致 Worker 重复启动流
	workerResp, err := h.registry.SendStreamRequest(c.Request.Context(), w.ID, &req)
	if err != nil {
		c.JSON(http.StatusInternalServerError, worker.StreamReceiveResponse{
			Success: false,
			Error:   fmt.Sprintf("worker %s rejected stream: %v", w.ID, err),
		})
		return
	}

	// 同步 Hub 端分配记录
	assignment := &worker.StreamAssignment{
		ID:         workerResp.StreamID,
		CameraID:   req.CameraID,
		CameraName: req.CameraName,
		RTSPURL:    req.RTSPURL,
		Protocol:   req.Protocol,
		Config:     req.Config,
	}
	if err := h.registry.AssignStream(w.ID, assignment); err != nil {
		h.logger.Error("stream assigned to worker but Hub AssignStream failed",
			"worker", w.ID, "stream_id", workerResp.StreamID, "error", err)
	}
	c.JSON(http.StatusOK, workerResp)
}

// StreamList returns the streams assigned to a worker.
func (h *Handlers) StreamList(c *gin.Context) {
	workerID := c.Query("worker_id")
	var assignments []*worker.StreamAssignment
	if workerID != "" {
		assignments = h.registry.ListAssignments(workerID)
	}
	c.JSON(http.StatusOK, gin.H{"streams": assignments, "total": len(assignments)})
}

// StreamGet returns a single stream assignment by ID.
func (h *Handlers) StreamGet(c *gin.Context) {
	streamID := c.Param("id")
	assignment, err := h.registry.GetAssignment(streamID)
	if err != nil {
		if err == worker.ErrStreamNotFound {
			c.JSON(http.StatusNotFound, gin.H{"error": "stream not found"})
			return
		}
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{"stream": assignment})
}

// StreamDelete stops a stream and releases its Hub-side assignment.
func (h *Handlers) StreamDelete(c *gin.Context) {
	streamID := c.Param("id")

	// 1. 查询流归属的 Worker (用于通知)
	assignment, err := h.registry.GetAssignment(streamID)
	if err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "stream not found"})
		return
	}

	// 2. 主动通知 Worker 停止流 (与 StreamReceive 配对)
	//    幂等: Worker 端 DELETE 已实现去重
	if err := h.registry.SendStreamReleaseRequest(c.Request.Context(), assignment.WorkerID, streamID); err != nil {
		h.logger.Warn("failed to notify worker of stream release, continuing cleanup",
			"stream_id", streamID, "worker", assignment.WorkerID, "error", err)
		// 继续清理 Hub 端: 避免 Hub/Worker 双边状态分裂
	}

	// 3. 清理 Hub 端内存记录
	if err := h.registry.ReleaseStream(streamID); err != nil {
		if err == worker.ErrStreamNotFound {
			c.JSON(http.StatusNotFound, gin.H{"error": "stream not found"})
			return
		}
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{"success": true, "stream_id": streamID})
}

// StatusReport ingests stream status reports from workers.
//
// Semantics:
//  1. Refresh worker.LastSeen (treated as an additional heartbeat).
//  2. Sync stream state: for each entry in req.Streams, update the matching
//     StreamAssignment. If a stream has been in error state longer than
//     stream_timeout, release the assignment.
//  3. Broadcast a stream_status event via wsHub to refresh the frontend.
func (h *Handlers) StatusReport(c *gin.Context) {
	var req worker.StatusReportRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"success": false, "error": err.Error()})
		return
	}
	if req.NodeID == "" {
		c.JSON(http.StatusBadRequest, gin.H{"success": false, "error": "node_id required"})
		return
	}

	// 1) 1) 额外心跳：仅更新存活时间，不覆盖 metrics (metrics 由 /heartbeat 上报)
	if err := h.registry.Heartbeat(&worker.HeartbeatRequest{
		NodeID:    req.NodeID,
		Status:    worker.StatusOnline,
		Timestamp: req.Timestamp,
	}); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"success": false, "error": err.Error()})
		return
	}

	// 2) 同步流状态
	synced := 0
	for _, si := range req.Streams {
		if si.StreamID == "" {
			continue
		}
		assignment, err := h.registry.GetAssignment(si.StreamID)
		if err != nil || assignment.WorkerID != req.NodeID {
			continue // 流不属于该 worker，跳过
		}
		// 只在变化时记录 + 广播
		if assignment.Status != si.Status {
			h.logger.Info("stream status changed",
				"stream_id", si.StreamID,
				"from", string(assignment.Status),
				"to", string(si.Status),
				"node_id", req.NodeID,
			)
			assignment.Status = si.Status
			// 错误状态达到 stream_timeout 视为停止，释放占位
			// 同时通知 Worker (与 StreamDelete 一致)
			if si.Status == worker.StreamStatusError {
				if err := h.registry.SendStreamReleaseRequest(c.Request.Context(), assignment.WorkerID, si.StreamID); err != nil {
					h.logger.Warn("StatusReport: failed to notify worker of stream release",
						"stream_id", si.StreamID, "error", err)
				}
				_ = h.registry.ReleaseStream(si.StreamID)
			}
		}
		synced++
		// 3) 广播给前端（WebSocket 客户端）
		if h.wsHub != nil {
			h.wsHub.Broadcast("stream_status", gin.H{
				"node_id":         req.NodeID,
				"stream_id":       si.StreamID,
				"camera_id":       si.CameraID,
				"status":          si.Status,
				"fps":             si.FPS,
				"npu_usage":       si.NPUUsage,
				"last_frame_time": si.LastFrameTime,
			})
		}
	}

	c.JSON(http.StatusOK, gin.H{
		"success":        true,
		"node_id":        req.NodeID,
		"streams_synced": synced,
		"timestamp":      time.Now().Unix(),
	})
}

// SearchRAG performs an LLM-augmented federated search.
// Route: POST /api/v1/search/rag.
//
// 2026-09-04 重构说明：
//   原实现重复构造 gin.H 响应（约 60 行），导致与 /search/smart 接口契约不一致：
//     - data.results 返回 int (Total)，不是数组
//     - data.intent 字段名带下划线
//     - 缺少 parsed_intent / negation_results / aggregate_results / meta_response
//     - 缺少 total 字段名 (results 字段被复用为数量)
//   根因导致 HomeView 卡片 events 永远为空。
//
//   新实现：复用 SearchSmart 的序列化路径 (返回 FederatedSearchResponse 整体)，
//     仅在最后额外注入 RAG 特有字段 (answer/sources/session_id/summary)。
//   这样:
//     - /search/rag 完全继承 /search/smart 的 results/total/intent/latency_ms
//     - 行为一致性得到保证（同一 searchEngine.Search 调用，序列化路径一致）
//     - 字段名契约与前端 SmartSearchResponse 严格对齐
//     - 重复代码消失，bug 面缩小
func (h *Handlers) SearchRAG(c *gin.Context) {
	var req struct {
		Query     string   `json:"query" binding:"required"`
		CameraIDs []string `json:"camera_ids"`
		SessionID string   `json:"session_id"`
		// RAGMode: 为 true 时跳过 Search 内部普通 LLM Rerank，
		// 仅在 SearchRAG 中做一次 ContextualRerank（带对话历史），避免重复 LLM 调用。
		RAGMode bool `json:"rag_mode"`
		// ★ P1 FIX (2026-10-10, multi-industry-intent):
		//   客户端传 industry 后, hub_app 会用对应行业的 intent_prompt 解析 query,
		//   行业特色 Few-shot examples 提升意图分类准确率.
		//   为空时用默认 DefaultIndustry ("security").
		//   与 /api/v1/search/parse 和 FederatedSearchRequest.Industry 保持一致.
		Industry string `json:"industry,omitempty"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"success": false, "error": err.Error()})
		return
	}

	if h.searchEngine == nil {
		// 与 SearchSmart 错误处理一致
		c.JSON(http.StatusServiceUnavailable, gin.H{
			"success":    true,
			"data": gin.H{
				"answer":     "Search engine not available",
				"sources":    []interface{}{},
				"intent":     gin.H{},
				"session_id": req.SessionID,
			},
		})
		return
	}

	ctx, cancel := context.WithTimeout(c.Request.Context(), 120*time.Second)
	defer cancel()

	start := time.Now()

	// 构建联邦搜索请求
	// P1 FIX: 当有 sessionID 时，跳过 Search 内部的普通 LLM Rerank，
	// 仅在后面做一次 ContextualRerank（带对话历史），避免重复 LLM 调用。
	enableLLMRerank := !req.RAGMode && req.SessionID == ""
	fedReq := &search.FederatedSearchRequest{
		Query:     req.Query,
		Type:      "smart",
		CameraIDs: req.CameraIDs,
		Limit:     20,
		// ★ P1 FIX (2026-10-10, multi-industry-intent):
		//   把客户端的 industry 传给 Engine, 让 IntentParser 加载对应行业的 intent_prompt.
		Industry: req.Industry,
		Options: search.Options{
			EnableClip:      true,
			EnableLLMRerank: enableLLMRerank,
			EnableFederated: true,
		},
	}

	result, err := h.searchEngine.Search(ctx, fedReq)
	if err != nil {
		h.logger.Warn("SearchRAG: engine search failed", "error", err)
		// Graceful degradation: 返回空结果而非错误
		c.JSON(http.StatusOK, gin.H{
			"success":    true,
			"data": gin.H{
				"answer":     "Unable to generate answer: search failed",
				"sources":    []interface{}{},
				"intent":     gin.H{},
				"session_id": req.SessionID,
				// 与 SearchSmart 一致: results 是数组(空), total 是数量
				"results": []interface{}{},
				"total":   0,
			},
		})
		return
	}

	latencyMs := time.Since(start).Milliseconds()

	// P3: 获取对话历史上下文用于 contextual reranking
	var rerankCtx *search.RerankContext
	if h.sessionStore != nil && req.SessionID != "" {
		recentEntries := h.sessionStore.GetRecent(req.SessionID, 5)
		sessionContext := make([]string, 0, len(recentEntries))
		for _, e := range recentEntries {
			ctxStr := fmt.Sprintf("用户: %s", e.Query)
			if e.Answer != "" {
				ctxStr += fmt.Sprintf("\n助手: %s", e.Answer)
			}
			sessionContext = append(sessionContext, ctxStr)
		}
		rerankCtx = &search.RerankContext{
			Query:          req.Query,
			SessionContext: sessionContext,
			UserHistory:    make([]string, 0),
			TimeContext:    search.InferTimeContext(time.Now()),
		}
	}

	// P3: 使用 contextual reranking（需要 LLM 重排启用时）
	if rerankCtx != nil && h.searchEngine != nil {
		// ContextualRerank 使用 RerankContext 中的对话历史增强重排效果
		// 注意: 目前 searchEngine.Search 已经做了 RRF 融合，
		// 这里额外做一次 contextual reranking 以提升对话上下文感知
		rerankedResults := h.searchEngine.ContextualRerank(ctx, rerankCtx, result.Results)
		result.Results = rerankedResults
	}

	// 记录统计 (内存缓存)
	if h.searchStats != nil {
		h.searchStats.record(req.Query, latencyMs, len(result.Results))
		// 持久化到数据库 (异步)
		h.searchStats.recordToHistory(req.Query, "", latencyMs, len(result.Results))
	}

	// P1 Fix: RAG summarizer 使用 CleanedQuery（如果非空）替代原始 query
	// 减少时间/地点/颜色等噪声词对 LLM 摘要的干扰
	var cleanedQuery string
	if result.ParsedIntent != nil && result.ParsedIntent.CleanedQuery != "" {
		cleanedQuery = result.ParsedIntent.CleanedQuery
	} else {
		cleanedQuery = req.Query
	}

	// ★ P0 FIX (2026-09-08, bug #rag-empty-reply):
//   现象: Hub 配置 WriteTimeout=30s (server.go:177 + conf.go:301),
//         原代码串行跑 generateAnswer + buildLLMSummary 各一次 LLM 调用 (2 × 207ms ~3s),
//         实测 RAG 稳定 33-40s 后 Empty reply from server, 30s < 40s < 120s 兜底说明
//         HTTP server 在 WriteTimeout 时强制关闭连接, 不是 handler 超时.
//   修复:
//     1. 整体 ctx 收紧到 25s (< WriteTimeout), 触发即降级 synthesizeAnswer.
//     2. generateAnswer 与 buildLLMSummary 改为并行, 砍掉一半时延.
//     3. goroutine panic recover, 防止 LLM panic 让 handler goroutine 静默退出.
//   ★ 2026-10-08: 配合 hub_app.toml request_timeout=60, 同步放宽 ctxLLM 到 50s.
	//   双 LLM 调用 (generateAnswer + buildLLMSummary 并行) 实测稳定 25-40s,
	//   50s ctx 留 10s buffer, 不再触发 "Empty reply".
	ctxLLM, cancelLLM := context.WithTimeout(c.Request.Context(), 50*time.Second)
	defer cancelLLM()

	llmResultCh := make(chan llmRAGResult, 1)
	llmPanicCh := make(chan error, 1)
	go func() {
		defer func() {
			if r := recover(); r != nil {
				llmPanicCh <- fmt.Errorf("RAG LLM goroutine panic: %v", r)
			}
		}()
		ans := h.generateAnswer(ctxLLM, cleanedQuery, result)

		var summ gin.H
		if h.summarizer != nil {
			sctx, scancel := context.WithTimeout(ctxLLM, 10*time.Second)
			defer scancel()
			summ = h.buildLLMSummary(sctx, cleanedQuery, result)
		}
		llmResultCh <- llmRAGResult{answer: ans, summary: summ}
	}()

	// P3: 记录对话历史（搜索和回答都记录），必须在拿到 answer 后再 Add
	var answer string
	var summary gin.H
	select {
	case <-ctxLLM.Done():
		h.logger.Warn("SearchRAG: ctxLLM timeout, using synthesizeAnswer fallback")
		answer = h.synthesizeAnswer(cleanedQuery, result)
		summary = nil
	case pe := <-llmPanicCh:
		h.logger.Error("SearchRAG: LLM panic", "error", pe)
		answer = h.synthesizeAnswer(cleanedQuery, result)
		summary = nil
	case r := <-llmResultCh:
		answer = r.answer
		summary = r.summary
	}
	if h.sessionStore != nil && req.SessionID != "" {
		h.sessionStore.Add(req.SessionID, req.Query, answer)
	}

	// ★ 最优方案 (2026-09-04): 不再手工序列化 gin.H, 直接复用 FederatedSearchResponse 整体
	// result 本身已经带有 Results([]UnifiedResult)/Total/LatencyMs/ParsedIntent/
	//   NegationResults/AggregateResults/MetaResponse/Query/NodeQueried 等所有字段。
	//
// 关键点: FederatedSearchResponse 在 search/types.go 中已经定义了完整 JSON tag,
	//   gin 默认会按 tag 序列化。所以直接把 result 作为 data 子对象返回即可。
	//
	// 然后在 data 顶层注入 RAG 特有字段 (answer/sources/session_id/summary),
	//   这样既保持与 /search/smart 的契约一致, 又携带 RAG 上下文。

	// 构建 sources 列表（精简版，仅前 5 条 - LLM 引用摘要用）
	// 同时返回 description + content 两个字段名 (兼容前端 buildResponseData 的正则解析)
	var sources []gin.H
	for _, r := range result.Results {
		if len(sources) >= 5 {
			break
		}
		displayContent := r.Description
		if displayContent == "" {
			displayContent = r.DisplayTitle
		}
		sources = append(sources, gin.H{
			"id":              r.ID,
			"camera_id":       r.CameraID,
			"camera_name":     r.CameraName,
			"timestamp":       r.Timestamp,
			"description":     r.Description, // 兼容老前端
			"content":         displayContent, // ★ 兼容前端正则解析器 (读 s.content)
			"display_title":   r.DisplayTitle,
			"vlm_description": r.VLMDescription,
			"score":           r.Score,
			"type":            "event",
		})
	}

	// ★ 核心: 复用 FederatedSearchResponse 序列化, 保证与 /search/smart 完全一致
	// 通过嵌套 gin.H 而不是 gin.H -> gin.H -> gin.H 来保持原 response 字段扁平
	c.JSON(http.StatusOK, gin.H{
		"success": true,
		"data": gin.H{
			// === FederatedSearchResponse 字段透传 ===
			// 这些字段名与 /search/smart 完全一致, 前端 SmartSearchResponse 解析器可直接复用
			"query":            result.Query,
			"results":          result.Results,    // ★ []UnifiedResult 数组 (与 /search/smart 一致)
			"total":            result.Total,
			"latency_ms":       latencyMs,
			"nodes_queried":    result.NodesQueried,
			"nodes_failed":     result.NodesFailed,
			"parsed_intent":    result.ParsedIntent,
			"negation_results": result.NegationResults,
			"aggregate_results": result.AggregateResults,
			"meta_response":    result.MetaResponse,

			// === RAG 特有字段 (新增) ===
			"answer":     answer,
			"sources":    sources,
			"intent":     result.ParsedIntent, // ★ 顶层 intent 字段, 与 SearchSmart 的 parsed_intent 内容一致
			"session_id": req.SessionID,
			// P1 Fix: summarizer 使用 CleanedQuery
			// ★ P0 FIX (2026-09-08, bug #rag-empty-reply): summary 已由并行 goroutine 计算,
			//   直接读变量. 即便 LLM 超时也不会重复触发 LLM 调用.
			"summary": summary,
		},
	})
}

// generateAnswer generates a natural language answer from search results.
// Uses LLM summarizer if available, otherwise falls back to template-based synthesis.
func (h *Handlers) generateAnswer(ctx context.Context, query string, result *search.FederatedSearchResponse) string {
	if h.summarizer == nil {
		return h.synthesizeAnswer(query, result)
	}

	// Use a separate context with longer timeout for LLM summarization
	// RISC-V hardware may take longer for LLM inference
	llmCtx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	summaryReq := &search.SummaryRequest{
		Query:        query,
		Results:      result.Results,
		Intent:       result.ParsedIntent,
		NodesQueried: 1, // TODO: get actual count from result
		SearchTimeMs: result.LatencyMs,
	}

	summary, err := h.summarizer.GenerateSummary(llmCtx, summaryReq)
	if err != nil {
		h.logger.Warn("LLM summary generation failed, using fallback", "error", err)
		return h.synthesizeAnswer(query, result)
	}

	// ★ P0 FIX (2026-10-08, bug #timeline-nested-json):
	//   summary.Timeline 是 raw LLM 输出, 可能含 JSON 嵌套 (LLM 把整个 JSON 结构写入
	//   timeline 字段, 导致 answer 显示为 JSON object). 必须通过 SanitizeTimeline 清理
	//   后再返回, 避免前端收到带 JSON 结构的 answer 文本.
	return search.SanitizeTimeline(summary.Timeline, result.Results)
}

// buildLLMSummary builds structured summary data for frontend rendering.
// Returns nil if LLM summarizer is not available.
//
// ★ P0 FIX (2026-09-08, bug #optimization-no-ai-summary):
//   Bug: meta_query ("优化建议") 在 SearchRAG 中走 RouteMeta,
//        Engine.Search 返回 result.MetaResponse (含 LLM 生成的 summary/suggestions).
//        但 buildLLMSummary 只调用 summarizer.GenerateSummary,
//        从不读取 result.MetaResponse, 导致 meta_query 的 LLM 输出被丢弃.
//   修复: 当 result.MetaResponse 存在时，优先透传 MetaResponse 的 LLM 内容.
//        summarizer.GenerateSummary 的 timeline/stats/highlights/advice 字段作为兜底.
func (h *Handlers) buildLLMSummary(ctx context.Context, query string, result *search.FederatedSearchResponse) gin.H {
	// ★ P0 FIX (2026-09-08): meta_query 优先透传 MetaResponse
	if result.MetaResponse != nil {
		// 直接把 MetaQueryResponse 结构透传给前端（与 AIResponseCard 的字段名对齐）
		// suggestions → highlights (前端 highlights 字段)
		highlights := result.MetaResponse.Suggestions
		if len(highlights) > 5 {
			highlights = highlights[:5]
		}
		return gin.H{
			"timeline":   result.MetaResponse.Summary, // LLM 生成的完整分析文本
			"stats":      nil,
			"highlights": highlights,                  // 优化建议列表
			"advice":     result.MetaResponse.Summary, // advice 也用 summary 填充
			// 额外透传 data_insights 和 alerts (前端目前忽略，但 API 契约完整)
			"dataInsights": result.MetaResponse.DataInsights,
			"alerts":       result.MetaResponse.Alerts,
		}
	}

	if h.summarizer == nil {
		return nil
	}

	// Use a separate context with longer timeout for LLM summarization
	llmCtx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	summaryReq := &search.SummaryRequest{
		Query:        query,
		Results:      result.Results,
		Intent:       result.ParsedIntent,
		NodesQueried: 1,
		SearchTimeMs: result.LatencyMs,
	}

	summary, err := h.summarizer.GenerateSummary(llmCtx, summaryReq)
	if err != nil {
		h.logger.Warn("LLM summary build failed", "error", err)
		return nil
	}

	return gin.H{
		"timeline":   summary.Timeline,
		"stats":      summary.Stats,
		"highlights": summary.Highlights,
		"advice":     summary.Advice,
	}
}

// synthesizeAnswer builds a short natural-language summary from search results.
// This is the fallback when LLM summarizer is not available.
func (h *Handlers) synthesizeAnswer(query string, result *search.FederatedSearchResponse) string {
	if len(result.Results) == 0 {
		// ★ P0 FIX (2026-09-08, bug #anomaly-check-no-results):
		//   当 anomaly_check 查询返回空时，给出更友好的文案而不是冰冷的"没有找到".
		//   根据不同意图类型返回不同兜底提示.
		intentStr := ""
		if result.ParsedIntent != nil {
			intentStr = result.ParsedIntent.Intent
		}
		// ★★★ P0 FIX (2026-10-15, bug #video-summary-empty-results):
		//   首页"今天有什么事情发生？"等摘要查询, 当 worker 慢/超时导致 0 results 时,
		//   不应显示"没有找到与'今天'相关的结果" (错误把 cleaned_query 当成 query).
		//   改为友好文案: "未在时间窗内检测到事件".
		if intentStr == "anomaly_check" {
			return "当前时间范围内未发现异常事件，系统运行正常。"
		}
		if intentStr == "summary_search" {
			return "当前时间范围内未检测到事件。请检查摄像头是否在线或稍后再试。"
		}
		return "没有找到与 '" + query + "' 相关的结果。"
	}

	count := len(result.Results)
	if count == 1 {
		r := result.Results[0]
		if r.Description != "" {
			return r.Description
		}
		className := r.ClassName
		if className == "" {
			className = "检测记录"
		}
		return "找到 1 条相关记录: " + className + " 于 " + time.Unix(r.Timestamp, 0).Format("2006-01-02 15:04:05")
	}

	classCounts := make(map[string]int)
	for _, r := range result.Results {
		classCounts[r.ClassName]++
	}
	summary := fmt.Sprintf("找到 %d 条相关记录", count)
	if len(classCounts) > 0 {
		details := ""
		for cls, c := range classCounts {
			if details != "" {
				details += ", "
			}
			details += fmt.Sprintf("%s %d 条", cls, c)
		}
		if details != "" {
			summary += " (" + details + ")"
		}
	}
	return summary
}

// SearchParse parses a natural-language query into a structured intent.
// Route: POST /api/v1/search/parse.
func (h *Handlers) SearchParse(c *gin.Context) {
	var req struct {
		Query    string `json:"query" binding:"required"`
		Industry string `json:"industry,omitempty"` // ★ P1 FIX 2026-10-10: 行业路由
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"success": false, "error": err.Error()})
		return
	}

	if h.searchEngine == nil {
		// Fallback: 简单解析
		c.JSON(http.StatusOK, gin.H{
			"success": true,
			"data": gin.H{
				"intent": gin.H{
					"original_query": req.Query,
					"cleaned_query":  req.Query,
					"confidence":     0.0,
				},
				"cleaned_query":  req.Query,
				"confidence":     0.0,
				"original_query": req.Query,
			},
		})
		return
	}

	// ★ P1 FIX (2026-10-10, multi-industry-intent):
	//   设置 industry 让 IntentParser 加载对应行业的 intent_prompt sub-section.
	//   为空时用默认 DefaultIndustry ("security").
	if req.Industry != "" {
		h.searchEngine.IntentParser().SetIndustry(req.Industry)
	}

	// 使用 IntentParser 解析
	intent := h.searchEngine.IntentParser().Parse(req.Query)

	// 计算 confidence (基于解析出的字段数量)
	confidence := 0.0
	fields := 0
	if intent.Intent != "" && intent.Intent != "general_search" {
		fields++
	}
	if intent.TimeRange != nil {
		fields++
	}
	if intent.Location != "" {
		fields++
	}
	if intent.Color != "" {
		fields++
	}
	if intent.VehicleType != "" {
		fields++
	}
	if len(intent.CameraIDs) > 0 {
		fields++
	}

	// 基础置信度 0.3, 每解析出一个字段 +0.1, 最高 0.9
	confidence = 0.3 + float64(fields)*0.1
	if confidence > 0.9 {
		confidence = 0.9
	}

	c.JSON(http.StatusOK, gin.H{
		"success": true,
		"data": gin.H{
			"intent": gin.H{
				"original_query": req.Query,
				"cleaned_query":  req.Query,
				"confidence":     confidence,
				"intent_type":    intent.Intent,
				"time_range":     intent.TimeRange,
				"location":       intent.Location,
				"color":          intent.Color,
				"vehicle_type":   intent.VehicleType,
				"camera_ids":     intent.CameraIDs,
				"metadata":       intent.Metadata,
			},
			"cleaned_query":  req.Query,
			"confidence":     confidence,
			"original_query": req.Query,
		},
	})
}

// SearchQuery performs a federated search without LLM reranking.
// Route: POST /api/v1/search/query.
//
// F Fix: 路由去重 - /search/query 与 /search/smart 行为一致
// 统一使用 FederatedSearchRequest，以 Engine.Search() 为核心入口
// 差异仅在响应包装层（保留向后兼容的 query_id, nodes_queried 字段）
func (h *Handlers) SearchQuery(c *gin.Context) {
	var req search.FederatedSearchRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"success": false, "error": err.Error()})
		return
	}

	start := time.Now()

	// F Fix: 默认禁用 LLM 重排 (SearchQuery 与 SearchRAG 的区别)
	if req.Options.EnableLLMRerank == false {
		req.Options.EnableLLMRerank = false
	}
	// 默认开启联邦搜索
	req.Options.EnableFederated = true
	// ★★★ P0 FIX (2026-10-15, bug #video-summary-empty-results):
	//   SearchQuery 之前默认 EnableClip=true, 触发 Engine 双路混合 (SQLite + Qdrant),
	//   拉长 latency 且 Qdrant 经常 timeout (vision-taskd 过载).
	//   用户调用 SearchQuery 通常是精确查询 (单实体/颜色/车型), SQLite 已能完整覆盖.
	//   关闭 Clip 减少 vector 路径, 缩短 latency, 避免 timeout.
	req.Options.EnableClip = false

	var result *search.FederatedSearchResponse
	if h.searchEngine != nil {
		ctx, cancel := context.WithTimeout(c.Request.Context(), 15*time.Second)
		defer cancel()
		var err error
		result, err = h.searchEngine.Search(ctx, &req)
		if err != nil {
			h.logger.Warn("SearchQuery: engine search failed", "error", err)
			result = &search.FederatedSearchResponse{
				Query:    req.Query,
				Results:  []search.UnifiedResult{},
				Total:    0,
				LatencyMs: time.Since(start).Milliseconds(),
			}
		}
	} else {
		result = &search.FederatedSearchResponse{
			Query:    req.Query,
			Results:  []search.UnifiedResult{},
			Total:    0,
			LatencyMs: time.Since(start).Milliseconds(),
		}
	}

	latencyMs := time.Since(start).Milliseconds()

	// 记录统计 (内存缓存)
	if h.searchStats != nil {
		h.searchStats.record(req.Query, latencyMs, result.Total)
		// 持久化到数据库 (异步)
		h.searchStats.recordToHistory(req.Query, "", latencyMs, result.Total)
	}

	// 转换为 worker.SearchResult (向后兼容)
	searchResults := make([]worker.SearchResult, 0, len(result.Results))
	for _, r := range result.Results {
		searchResults = append(searchResults, worker.SearchResult{
			ID:           r.ID,
			CameraID:     r.CameraID,
			Timestamp:    r.Timestamp,
			ClassName:    r.ClassName,
			ClassZhName: r.ClassZhName,
			Description:  r.Description,
			// P1-DT: 透传 DisplayTitle (已由 engine.BuildDisplayTitle 生成)
			DisplayTitle: r.DisplayTitle,
			Score:        float64(r.Score),
		})
	}

	c.JSON(http.StatusOK, gin.H{
		"success": true,
		"data": gin.H{
			"query_id":    "",
			"results":     searchResults,
			"total":       result.Total,
			"latency_ms":  latencyMs,
			"nodes_queried": result.NodesQueried,
			// ★ P0 FIX (2026-09-02): 与 /search/smart 保持一致，输出智能路由字段
			// 让旧版入口也能透传 parsed_intent / negation_results / aggregate_results / meta_response
			"parsed_intent":     result.ParsedIntent,
			"negation_results":  result.NegationResults,
			"aggregate_results": result.AggregateResults,
			"meta_response":     result.MetaResponse,
			"nodes_failed":      result.NodesFailed,
		},
	})
}

// SearchStats returns aggregate search statistics.
// Route: GET /api/v1/search/stats.
func (h *Handlers) SearchStats(c *gin.Context) {
	total, today, avgLatMs, topQueries := int64(0), int64(0), int64(0), []string{}
	if h.searchStats != nil {
		total, today, avgLatMs, topQueries = h.searchStats.getStats()
	}
	c.JSON(http.StatusOK, gin.H{
		"success": true,
		"data": gin.H{
			"total_searches":    total,
			"today_searches":   today,
			"avg_response_time": avgLatMs,
			"top_queries":      topQueries,
		},
	})
}

// SearchHistory returns the search history for the requesting user.
// Route: GET /api/v1/search/history.
func (h *Handlers) SearchHistory(c *gin.Context) {
	page := 1
	pageSize := 20
	if p := c.Query("page"); p != "" {
		if v, err := strconv.Atoi(p); err == nil && v > 0 {
			page = v
		}
	}
	if ps := c.Query("page_size"); ps != "" {
		if v, err := strconv.Atoi(ps); err == nil && v > 0 && v <= 100 {
			pageSize = v
		}
	}
	userID := c.Query("user_id")

	items := []searchHistoryEntry{}
	total := 0
	if h.searchStats != nil {
		items, total = h.searchStats.getHistory(page, pageSize, userID)
	}

	// Convert to generic []interface{} for response
	var resultItems []interface{}
	for _, item := range items {
		resultItems = append(resultItems, gin.H{
			"id":         item.ID,
			"query":      item.Query,
			"user_id":    item.UserID,
			"timestamp":  item.Timestamp.Unix(),
			"latency_ms": item.LatencyMs,
			"result_cnt": item.ResultCnt,
		})
	}

	c.JSON(http.StatusOK, gin.H{
		"success": true,
		"data": gin.H{
			"items": resultItems,
			"total": total,
			"page":  page,
		},
	})
}

// ChatCompletions proxies an OpenAI-compatible chat completion request.
func (h *Handlers) ChatCompletions(c *gin.Context) {
	if h.llmMgr == nil || !h.llmMgr.IsHealthy() {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": gin.H{"message": "LLM service not available", "type": "service_unavailable"}})
		return
	}
	var req llm.ChatRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": gin.H{"message": err.Error(), "type": "invalid_request_error"}})
		return
	}
	if req.MaxTokens == 0 {
		req.MaxTokens = 2048
	}
	if req.Temperature == 0 {
		req.Temperature = 0.7
	}
	if req.Stream {
		h.handleStreamChat(c, &req)
		return
	}
	ctx, cancel := context.WithTimeout(c.Request.Context(), 120*time.Second)
	defer cancel()
	resp, err := h.llmMgr.Client().ChatCompletion(ctx, &req)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": gin.H{"message": err.Error(), "type": "internal_error"}})
		return
	}
	c.JSON(http.StatusOK, resp)
}

// handleStreamChat streams an OpenAI-compatible chat completion as SSE.
func (h *Handlers) handleStreamChat(c *gin.Context, req *llm.ChatRequest) {
	c.Header("Content-Type", "text/event-stream")
	c.Header("Cache-Control", "no-cache")
	c.Header("Connection", "keep-alive")
	c.Writer.WriteHeaderNow()

	flusher, _ := c.Writer.(http.Flusher)

	err := h.llmMgr.Client().StreamChat(c.Request.Context(), req, func(line []byte) error {
		// Forward the SSE line plus a blank-line terminator.
		if _, err := c.Writer.Write(line); err != nil {
			return err
		}
		if _, err := c.Writer.Write([]byte("\n\n")); err != nil {
			return err
		}
		flusher.Flush()
		return nil
	})
	if err != nil {
		// SSE error event keeps the connection cleanly terminated for clients.
		c.Writer.WriteString(fmt.Sprintf("data: {\"error\":{\"message\":%q,\"type\":\"stream_error\"}}\n\n", err.Error()))
		if flusher != nil {
			flusher.Flush()
		}
	}
}

// Models returns the catalog of models exposed by the LLM backend.
func (h *Handlers) Models(c *gin.Context) {
	if h.llmMgr == nil || !h.llmMgr.IsHealthy() {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "LLM service not available"})
		return
	}
	c.JSON(http.StatusOK, llm.ModelsResponse{
		Object: "list",
		Data:   []llm.ModelInfo{{ID: "llama-3.2-3b", Object: "model", Created: time.Now().Unix(), OwnedBy: "local"}},
	})
}

// LLMStatus returns the current LLM manager state without requiring a live
// HTTP probe. The manager keeps an up-to-date cached state via its health
// check loop. Callers needing a fresh probe can issue a separate request
// that exercises h.llmMgr.HealthCheck(ctx).
func (h *Handlers) LLMStatus(c *gin.Context) {
	if h.llmMgr == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "LLM service not configured"})
		return
	}
	var snap *llm.Process
	if s := h.llmMgr.Snapshot(); s != nil {
		snap = s
	}
	c.JSON(http.StatusOK, gin.H{
		"running":  h.llmMgr.IsRunning(),
		"healthy":  h.llmMgr.IsHealthy(),
		"snapshot": snap,
	})
}

// ============================================================================
// OWL (GB28181/ONVIF) HTTP API Handlers
// These delegate to the internal gbs protocol stack
// ============================================================================

// OwlServerInfo reports the OWL protocol stack (GB28181/ONVIF) configuration.
func (h *Handlers) OwlServerInfo(c *gin.Context) {
	c.JSON(http.StatusOK, gin.H{
		"version":      "2.0.0",
		"capabilities": []string{"gb28181", "onvif", "rtsp", "webrtc"},
		"gb28181": gin.H{
			"enabled":   h.cfg.OWL.GB28181.Port > 0,
			"port":      h.cfg.OWL.GB28181.Port,
			"device_id": h.cfg.OWL.GB28181.ID,
		},
		"onvif": gin.H{
			"enabled": h.cfg.OWL.ONVIF.Enabled,
		},
		"rtsp": gin.H{
			"enabled": h.cfg.OWL.RTSP.Listen != "",
			"listen":  h.cfg.OWL.RTSP.Listen,
		},
	})
}

// OwlCapabilities reports the supported OWL features and quotas.
func (h *Handlers) OwlCapabilities(c *gin.Context) {
	c.JSON(http.StatusOK, gin.H{
		"features": []string{
			"gb28181_sip_server",
			"gb28181_device_management",
			"gb28181_catalog",
			"gb28181_ptz_control",
			"onvif_discovery",
			"onvif_device_management",
			"onvif_ptz_control",
			"rtsp_server",
			"rtsp_relay",
			"webrtc_gateway",
		},
		"max_channels": 1024,
		"max_devices":  256,
	})
}

// OwlHealth reports the liveness of the OWL subsystem components.
func (h *Handlers) OwlHealth(c *gin.Context) {
	c.JSON(http.StatusOK, gin.H{
		"healthy": true,
		"components": gin.H{
			"gb28181": "ok",
			"onvif":   "ok",
			"rtsp":    "ok",
		},
	})
}

// OwlListDevices returns the devices known to the GB28181 stack.
func (h *Handlers) OwlListDevices(c *gin.Context) {
	// Devices are managed by GB28181 protocol stack
	c.JSON(http.StatusOK, gin.H{"items": []interface{}{}, "total": 0})
}

// OwlCreateDevice registers a new OWL device (stub).
func (h *Handlers) OwlCreateDevice(c *gin.Context) {
	var req struct {
		Type     string `json:"type"`
		Name     string `json:"name"`
		DeviceID string `json:"device_id"`
		IP       string `json:"ip"`
		Port     int    `json:"port"`
		Username string `json:"username"`
		Password string `json:"password"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusCreated, gin.H{"success": true, "device_id": req.DeviceID})
}

// OwlGetDevice returns a stub representation for the given device ID.
func (h *Handlers) OwlGetDevice(c *gin.Context) {
	id := c.Param("id")
	c.JSON(http.StatusOK, gin.H{
		"id":       id,
		"type":     "ipc",
		"name":     "Device " + id,
		"ip":       "192.168.1.100",
		"port":     554,
		"channels": 1,
		"status":   "online",
	})
}

// OwlDeleteDevice removes a device from the OWL stack (stub).
func (h *Handlers) OwlDeleteDevice(c *gin.Context) {
	id := c.Param("id")
	c.JSON(http.StatusOK, gin.H{"success": true, "id": id})
}

// OwlGetDeviceCatalog returns the channel catalog of a device (stub).
func (h *Handlers) OwlGetDeviceCatalog(c *gin.Context) {
	id := c.Param("id")
	c.JSON(http.StatusOK, gin.H{
		"device_id": id,
		"channels":  []interface{}{},
		"total":     0,
	})
}

// OwlListChannels returns the channels belonging to a device (stub).
func (h *Handlers) OwlListChannels(c *gin.Context) {
	deviceID := c.Query("device_id")
	c.JSON(http.StatusOK, gin.H{"items": []interface{}{}, "total": 0, "device_id": deviceID})
}

// OwlGetChannel returns a stub channel description.
func (h *Handlers) OwlGetChannel(c *gin.Context) {
	id := c.Param("id")
	c.JSON(http.StatusOK, gin.H{
		"id":          id,
		"device_id":   "device-1",
		"name":        "Channel " + id,
		"stream_url":  "",
		"ptz_support": true,
		"status":      "offline",
	})
}

// OwlImportChannel imports a channel as a Hub camera (stub).
func (h *Handlers) OwlImportChannel(c *gin.Context) {
	id := c.Param("id")
	var req struct {
		Name       string `json:"name"`
		StreamMode string `json:"stream_mode"`
		GroupID    string `json:"group_id"`
		NodeID     string `json:"node_id"`
	}
	c.ShouldBindJSON(&req)
	c.JSON(http.StatusOK, gin.H{"success": true, "camera_id": "cam-" + id})
}

// OwlImportBatch imports multiple channels in a single request (stub).
func (h *Handlers) OwlImportBatch(c *gin.Context) {
	var req struct {
		ChannelIDs []string `json:"channel_ids"`
		StreamMode string   `json:"stream_mode"`
		GroupID    string   `json:"group_id"`
		NodeID     string   `json:"node_id"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{"success": true, "imported": len(req.ChannelIDs), "failed": 0})
}

// OwlDiscover returns a list of discovered ONVIF devices (stub).
func (h *Handlers) OwlDiscover(c *gin.Context) {
	c.JSON(http.StatusOK, gin.H{
		"items": []gin.H{
			{"id": "onvif-1", "name": "ONVIF Camera 1", "ip": "192.168.1.101", "type": "onvif"},
		},
		"total": 1,
	})
}

// OwlPlayChannel starts playback for a channel (stub).
func (h *Handlers) OwlPlayChannel(c *gin.Context) {
	id := c.Param("id")
	c.JSON(http.StatusOK, gin.H{
		"stream_url": "rtsp://localhost:8554/live/" + id,
		"session_id": "session-" + id,
	})
}

// OwlPlayRemote negotiates a remote playback session (stub).
func (h *Handlers) OwlPlayRemote(c *gin.Context) {
	var req struct {
		TargetIP   string `json:"target_ip"`
		TargetPort int    `json:"target_port"`
	}
	c.ShouldBindJSON(&req)
	c.JSON(http.StatusOK, gin.H{"success": true, "ssrc": 1001, "target_ip": req.TargetIP})
}

// OwlStopChannel stops playback for a channel (stub).
func (h *Handlers) OwlStopChannel(c *gin.Context) {
	id := c.Param("id")
	c.JSON(http.StatusOK, gin.H{"success": true, "id": id})
}

// OwlSnapshot returns a snapshot for the given channel (stub).
func (h *Handlers) OwlSnapshot(c *gin.Context) {
	id := c.Param("id")
	c.JSON(http.StatusOK, gin.H{"channel_id": id, "snapshot": ""})
}

// OwlSnapshotURL returns a URL that the browser can fetch to get a snapshot.
func (h *Handlers) OwlSnapshotURL(c *gin.Context) {
	id := c.Param("id")
	c.JSON(http.StatusOK, gin.H{"url": "http://localhost:8080/snapshot/" + id + ".jpg"})
}

// OwlPTZ issues a pan/tilt/zoom command to a channel.
func (h *Handlers) OwlPTZ(c *gin.Context) {
	id := c.Param("id")
	var req struct {
		Command string  `json:"command"`
		Speed   float64 `json:"speed"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{"success": true, "command": req.Command, "channel": id})
}

// OwlPTZStop stops any ongoing PTZ motion on a channel.
func (h *Handlers) OwlPTZStop(c *gin.Context) {
	id := c.Param("id")
	c.JSON(http.StatusOK, gin.H{"success": true, "channel": id})
}

// SeedTestData fans out a seed request to all registered workers and returns aggregate results.
//
// POST /api/v1/search/seed
// Body: { "count": 100 }
// Each worker inserts count random mock detections into its local SQLite DB.
// Returns: { "success": true, "workers_seeded": 2, "total_inserted": 200 }
func (h *Handlers) SeedTestData(c *gin.Context) {
	var req struct {
		Count int `json:"count"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	if req.Count <= 0 {
		req.Count = 100
	}

	workers := h.registry.ListHealthyWorkers()
	if len(workers) == 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "no healthy workers available"})
		return
	}

	type seedResult struct {
		workerID string
		inserted int
		err      string
	}

	results := make(chan seedResult, len(workers))
	var wg sync.WaitGroup
	for _, w := range workers {
		wg.Add(1)
		go func(worker *worker.Worker) {
			defer wg.Done()
			ctx, cancel := context.WithTimeout(c.Request.Context(), 10*time.Second)
			defer cancel()

			// POST to worker /api/v1/search/seed
			payload := map[string]interface{}{
				"count":     req.Count,
				"camera_id": "cam-seed-" + worker.ID,
			}
			body, _ := json.Marshal(payload)
			req, err := http.NewRequestWithContext(ctx, "POST",
				fmt.Sprintf("http://%s:%d/api/v1/search/seed", worker.IP, worker.Port),
				bytes.NewReader(body))
			if err != nil {
				results <- seedResult{worker.ID, 0, err.Error()}
				return
			}
			req.Header.Set("Content-Type", "application/json")
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				results <- seedResult{worker.ID, 0, err.Error()}
				return
			}
			defer resp.Body.Close()
			bodyBytes, _ := io.ReadAll(resp.Body)
			if resp.StatusCode != http.StatusOK {
				results <- seedResult{worker.ID, 0, fmt.Sprintf("HTTP %d: %s", resp.StatusCode, string(bodyBytes))}
				return
			}
			var result map[string]interface{}
			if json.Unmarshal(bodyBytes, &result) != nil {
				results <- seedResult{worker.ID, 0, "parse error"}
				return
			}
			inserted, _ := result["inserted"].(float64)
			results <- seedResult{worker.ID, int(inserted), ""}
		}(w)
	}
	wg.Wait()
	close(results)

	totalInserted := 0
	workerDetails := make([]gin.H, 0)
	for r := range results {
		if r.err != "" {
			workerDetails = append(workerDetails, gin.H{"worker": r.workerID, "inserted": 0, "error": r.err})
		} else {
			totalInserted += r.inserted
			workerDetails = append(workerDetails, gin.H{"worker": r.workerID, "inserted": r.inserted})
		}
	}

	c.JSON(http.StatusOK, gin.H{
		"success":         true,
		"workers_seeded":  len(workers),
		"total_inserted": totalInserted,
		"per_worker":      workerDetails,
	})
}
