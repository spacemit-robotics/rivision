/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    events.go
 * @Brief     :    Provides HTTP handlers for event ingestion and retrieval.
 * @History   :
 *    2026-08-10 注释补全
 *------------------------------------------------------------------------------
 */

package api

import (
	"net/http"
	"strconv"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/rivision/rivision_hub/hub_app/internal/conf"
	"github.com/rivision/rivision_hub/hub_app/internal/storage"
)

// EventHandlers exposes endpoints for events produced by workers.
type EventHandlers struct {
	cfg      *conf.Config
	eventDAO *storage.EventDAO
	wsHub    *WSHub
}

// NewEventHandlers constructs EventHandlers with the given dependencies.
func NewEventHandlers(cfg *conf.Config, eventDAO *storage.EventDAO, wsHub *WSHub) *EventHandlers {
	return &EventHandlers{cfg: cfg, eventDAO: eventDAO, wsHub: wsHub}
}

// List returns paginated list of events.
func (h *EventHandlers) List(c *gin.Context) {
	cameraID := c.Query("camera_id")
	eventType := c.Query("type")
	limit, _ := strconv.Atoi(c.DefaultQuery("limit", "50"))
	offset, _ := strconv.Atoi(c.DefaultQuery("offset", "0"))

	if limit > 100 {
		limit = 100
	}

	events, total, err := h.eventDAO.List(cameraID, eventType, limit, offset)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}

	c.JSON(http.StatusOK, gin.H{
		"items":  events,
		"total":  total,
		"limit":  limit,
		"offset": offset,
	})
}

// Get returns a single event.
func (h *EventHandlers) Get(c *gin.Context) {
	id := c.Param("id")
	event, err := h.eventDAO.Get(id)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	if event == nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "event not found"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"event": event})
}

// Create creates a new event (typically called by workers).
func (h *EventHandlers) Create(c *gin.Context) {
	var req struct {
		Type      string                 `json:"type" binding:"required"`
		CameraID  string                 `json:"camera_id"`
		NodeID    string                 `json:"node_id"`
		Timestamp int64                  `json:"timestamp"`
		Thumbnail string                 `json:"thumbnail"`
		Metadata  map[string]interface{} `json:"metadata"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}

	event := &storage.Event{
		ID:        uuid.New().String(),
		Type:      req.Type,
		CameraID:  req.CameraID,
		NodeID:    req.NodeID,
		Timestamp: req.Timestamp,
		Thumbnail: req.Thumbnail,
		Metadata:  req.Metadata,
	}

	if err := h.eventDAO.Create(event); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}

	// Broadcast to WebSocket clients
	if h.wsHub != nil {
		h.wsHub.Broadcast(EventTypeDetection, map[string]interface{}{
			"event": event,
		})
	}

	c.JSON(http.StatusCreated, gin.H{"success": true, "event": event})
}

// WorkerEvent ingests events from workers with event-type-aware broadcasting.
func (h *EventHandlers) WorkerEvent(c *gin.Context) {
	var req struct {
		Type      string                 `json:"type" binding:"required"`
		CameraID  string                 `json:"camera_id"`
		NodeID    string                 `json:"node_id"`
		Timestamp int64                  `json:"timestamp"`
		Thumbnail string                 `json:"thumbnail"`
		Metadata  map[string]interface{} `json:"metadata"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}

	event := &storage.Event{
		ID:        uuid.New().String(),
		Type:      req.Type,
		CameraID:  req.CameraID,
		NodeID:    req.NodeID,
		Timestamp: req.Timestamp,
		Thumbnail: req.Thumbnail,
		Metadata:  req.Metadata,
	}

	if err := h.eventDAO.Create(event); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}

	// Broadcast to frontend WebSocket clients
	if h.wsHub != nil {
		eventType := EventTypeDetection
		switch req.Type {
		case "camera_status":
			eventType = EventTypeCamera
		case "node_status":
			eventType = EventTypeNode
		case "model_status":
			eventType = EventTypeModel
		}
		h.wsHub.BroadcastToType("frontend", eventType, map[string]interface{}{
			"event": event,
		})
	}

	c.JSON(http.StatusOK, gin.H{"success": true})
}
