/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    alerts.go
 * @Brief     :    Provides HTTP handlers for alert lifecycle management.
 * @History   :
 *    2026-08-10 注释补全
 *------------------------------------------------------------------------------
 */

package api

import (
	"fmt"
	"io"
	"net/http"
	"strconv"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/rivision/rivision_hub/hub_app/internal/conf"
	"github.com/rivision/rivision_hub/hub_app/internal/storage"
	"github.com/rivision/rivision_hub/hub_app/pkg/worker"
)

// AlertHandlers exposes CRUD endpoints for alerts.
type AlertHandlers struct {
	cfg      *conf.Config
	alertDAO *storage.AlertDAO
	wsHub    *WSHub
	registry *worker.Registry // P3-FIX: 用于 thumbnail 代理查找 worker 端点
}

// NewAlertHandlers constructs AlertHandlers with the given dependencies.
func NewAlertHandlers(cfg *conf.Config, alertDAO *storage.AlertDAO, wsHub *WSHub) *AlertHandlers {
	return &AlertHandlers{cfg: cfg, alertDAO: alertDAO, wsHub: wsHub}
}

// SetRegistry injects worker.Registry dependency (avoids circular init order).
func (h *AlertHandlers) SetRegistry(r *worker.Registry) {
	h.registry = r
}

// List returns paginated list of alerts.
func (h *AlertHandlers) List(c *gin.Context) {
	status := c.Query("status")
	level := c.Query("level")
	cameraID := c.Query("camera_id")
	keyword := c.Query("keyword")
	limit, _ := strconv.Atoi(c.DefaultQuery("limit", "50"))
	offset, _ := strconv.Atoi(c.DefaultQuery("offset", "0"))

	// P0-FIX: 支持 time_start 和 time_end 参数用于时间范围过滤
	timeStartStr := c.Query("time_start")
	timeEndStr := c.Query("time_end")

	var timeStart, timeEnd int64
	if timeStartStr != "" {
		if ts, err := strconv.ParseInt(timeStartStr, 10, 64); err == nil {
			timeStart = ts
		}
	}
	if timeEndStr != "" {
		if ts, err := strconv.ParseInt(timeEndStr, 10, 64); err == nil {
			timeEnd = ts
		}
	}

	if limit > 100 {
		limit = 100
	}

	alerts, total, err := h.alertDAO.List(status, level, cameraID, keyword, limit, offset, timeStart, timeEnd)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}

	c.JSON(http.StatusOK, gin.H{
		"items":      alerts,
		"total":      total,
		"limit":      limit,
		"offset":     offset,
	})
}

// Get returns a single alert.
func (h *AlertHandlers) Get(c *gin.Context) {
	id := c.Param("id")
	alert, err := h.alertDAO.Get(id)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	if alert == nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "alert not found"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"alert": alert})
}

// Create creates a new alert (typically called by workers).
func (h *AlertHandlers) Create(c *gin.Context) {
	var req struct {
		Type      string                 `json:"type" binding:"required"`
		Level     string                 `json:"level"`
		Title     string                 `json:"title" binding:"required"`
		Message   string                 `json:"message"`
		CameraID  string                 `json:"camera_id"`
		NodeID    string                 `json:"node_id"`
		RuleID    string                 `json:"rule_id"`
		Thumbnail string                 `json:"thumbnail"`
		Metadata  map[string]interface{} `json:"metadata"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}

	alert := &storage.Alert{
		ID:        uuid.New().String(),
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
		Timestamp: time.Now().Unix(),
	}

	if alert.Level == "" {
		alert.Level = "info"
	}

	if err := h.alertDAO.Create(alert); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}

	// Broadcast to WebSocket clients
	if h.wsHub != nil {
		h.wsHub.Broadcast(EventTypeAlert, map[string]interface{}{
			"alert": alert,
		})
	}

	c.JSON(http.StatusCreated, gin.H{"success": true, "alert": alert})
}

// Acknowledge acknowledges an alert.
func (h *AlertHandlers) Acknowledge(c *gin.Context) {
	id := c.Param("id")
	var req struct {
		AckedBy string `json:"acked_by"`
		Comment string `json:"comment"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		req.AckedBy = "unknown"
	}

	if err := h.alertDAO.Acknowledge(id, req.AckedBy, req.Comment); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}

	// Broadcast update
	if h.wsHub != nil {
		h.wsHub.Broadcast(EventTypeAlert, map[string]interface{}{
			"action":    "acknowledged",
			"alert_id":  id,
			"acked_by":  req.AckedBy,
		})
	}

	c.JSON(http.StatusOK, gin.H{"success": true})
}

// Resolve resolves an alert.
func (h *AlertHandlers) Resolve(c *gin.Context) {
	id := c.Param("id")
	var req struct {
		ResolvedBy string `json:"resolved_by"`
		Resolution string `json:"resolution"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		req.ResolvedBy = "unknown"
	}

	if err := h.alertDAO.Resolve(id, req.ResolvedBy, req.Resolution); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}

	// Broadcast update
	if h.wsHub != nil {
		h.wsHub.Broadcast(EventTypeAlert, map[string]interface{}{
			"action":      "resolved",
			"alert_id":    id,
			"resolved_by": req.ResolvedBy,
		})
	}

	c.JSON(http.StatusOK, gin.H{"success": true})
}

// Delete deletes an alert.
func (h *AlertHandlers) Delete(c *gin.Context) {
	id := c.Param("id")
	if err := h.alertDAO.Delete(id); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{"success": true})
}

// GetStats returns alert statistics.
func (h *AlertHandlers) GetStats(c *gin.Context) {
	stats, err := h.alertDAO.GetStats()
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, stats)
}

// GetTrend returns alert trend data.
func (h *AlertHandlers) GetTrend(c *gin.Context) {
	days, _ := strconv.Atoi(c.DefaultQuery("days", "7"))
	if days > 90 {
		days = 90
	}

	trends, err := h.alertDAO.GetTrend(days)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{"trends": trends})
}

// BatchAcknowledge acknowledges multiple alerts.
func (h *AlertHandlers) BatchAcknowledge(c *gin.Context) {
	var req struct {
		IDs      []string `json:"ids" binding:"required"`
		AckedBy  string   `json:"acked_by"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}

	if err := h.alertDAO.BatchAcknowledge(req.IDs, req.AckedBy); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}

	c.JSON(http.StatusOK, gin.H{"success": true, "count": len(req.IDs)})
}

// GetVideo returns video clip info for an alert.
func (h *AlertHandlers) GetVideo(c *gin.Context) {
	id := c.Param("id")
	info, err := h.alertDAO.GetVideoInfo(id)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, info)
}

// GetThumbnail proxies a worker-local thumbnail image through the Hub.
// P3-FIX: Worker thumbnail is a local path (e.g. /var/lib/vision-taskd/alarms/...),
// not an HTTP URL, so the browser cannot fetch it directly. This endpoint:
//   1. Looks up the alert's thumbnail path and node_id
//   2. Looks up the worker endpoint via registry
//   3. Forwards request to worker /api/v1/thumbnail?path=<local_path>
//   4. Streams the image bytes back to the client
//
// Route: GET /api/v1/alerts/:id/thumbnail
func (h *AlertHandlers) GetThumbnail(c *gin.Context) {
	id := c.Param("id")
	a, err := h.alertDAO.Get(id)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	if a == nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "alert not found"})
		return
	}
	if a.Thumbnail == "" {
		c.JSON(http.StatusNotFound, gin.H{"error": "no thumbnail"})
		return
	}

	// 1) 兜底: 如果 thumbnail 已经是 HTTP URL（如某些 metadata 注入的）直接 302
	if len(a.Thumbnail) > 7 && (a.Thumbnail[:7] == "http://" || a.Thumbnail[:8] == "https://") {
		c.Redirect(http.StatusFound, a.Thumbnail)
		return
	}

	// 2) 查找 worker 端点
	if h.registry == nil || a.NodeID == "" {
		c.JSON(http.StatusServiceUnavailable, gin.H{
			"error":     "registry not available or alert has no node_id",
			"thumbnail": a.Thumbnail,
		})
		return
	}
	w, err := h.registry.GetWorker(a.NodeID)
	if err != nil {
		c.JSON(http.StatusNotFound, gin.H{
			"error":     "worker not registered",
			"node_id":   a.NodeID,
			"thumbnail": a.Thumbnail,
		})
		return
	}

	// 3) 转发到 worker HTTP 端点 /api/v1/thumbnail?path=<local_path>
	workerURL := fmt.Sprintf("http://%s:%d/api/v1/thumbnail?path=%s",
		w.IP, w.Port, a.Thumbnail)

	client := &http.Client{Timeout: 10 * time.Second}
	resp, err := client.Get(workerURL)
	if err != nil {
		c.JSON(http.StatusBadGateway, gin.H{
			"error":       "failed to fetch from worker",
			"worker_url":  workerURL,
			"detail":      err.Error(),
		})
		return
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		c.JSON(http.StatusBadGateway, gin.H{
			"error":      "worker returned non-200",
			"status":     resp.StatusCode,
			"worker_url": workerURL,
		})
		return
	}

	// 4) 透传图片字节流
	contentType := resp.Header.Get("Content-Type")
	if contentType == "" {
		contentType = "image/jpeg"
	}
	c.Header("Content-Type", contentType)
	c.Header("Cache-Control", "public, max-age=60")
	c.Status(http.StatusOK)
	if _, err := io.Copy(c.Writer, resp.Body); err != nil {
		// 客户端断开等错误，无需特殊处理
		return
	}
}
