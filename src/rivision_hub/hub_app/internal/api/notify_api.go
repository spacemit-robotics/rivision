/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    notify_api.go
 * @Brief     :    REST API handlers for notification management.
 * @History   :
 *    2026-10-10 Initial implementation for Week 7 Notification Engine
 *------------------------------------------------------------------------------
 */

package api

import (
	"log/slog"
	"net/http"
	"strconv"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/rivision/rivision_hub/hub_app/internal/notify"
	"github.com/rivision/rivision_hub/hub_app/internal/storage"
)

// NotifyAPI handles notification-related API endpoints.
type NotifyAPI struct {
	// engine is the notification engine.
	engine *notify.NotificationEngine
	// dao provides notification storage.
	dao *storage.NotificationDAO
	// logger for structured logging.
	logger *slog.Logger
}

// NewNotifyAPI creates a new NotifyAPI instance.
func NewNotifyAPI(engine *notify.NotificationEngine, dao *storage.NotificationDAO, logger *slog.Logger) *NotifyAPI {
	if logger == nil {
		logger = slog.Default()
	}
	return &NotifyAPI{
		engine: engine,
		dao:    dao,
		logger: logger,
	}
}

// RegisterRoutes registers the notification API routes.
func (api *NotifyAPI) RegisterRoutes(router *gin.RouterGroup) {
	notifications := router.Group("/notifications")
	{
		notifications.POST("", api.CreateNotification)
		notifications.GET("", api.ListNotifications)
		notifications.GET("/stats", api.GetStats)
		notifications.GET("/:id", api.GetNotification)
		notifications.DELETE("/:id", api.DeleteNotification)
	}
}

// SendNotificationRequest represents a notification creation request.
type SendNotificationRequest struct {
	UserID   string                 `json:"user_id" binding:"required"`
	Title    string                 `json:"title" binding:"required"`
	Body     string                 `json:"body"`
	Data     map[string]interface{} `json:"data,omitempty"`
	Channel  string                 `json:"channel" binding:"required"`
	Priority string                 `json:"priority"`
	Async    bool                   `json:"async"`
}

// CreateNotification handles POST /api/v1/notifications
func (api *NotifyAPI) CreateNotification(c *gin.Context) {
	var req SendNotificationRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}

	// Validate channel
	channel := notify.Channel(req.Channel)
	switch channel {
	case notify.ChannelApp, notify.ChannelEmail, notify.ChannelWebhook, notify.ChannelSlack:
		// Valid
	default:
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid channel"})
		return
	}

	// Parse priority
	priority := notify.PriorityMedium
	if req.Priority != "" {
		priority = notify.Priority(req.Priority)
		switch priority {
		case notify.PriorityLow, notify.PriorityMedium, notify.PriorityHigh, notify.PriorityCritical:
			// Valid
		default:
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid priority"})
			return
		}
	}

	// Create notification
	n := &storage.Notification{
		ID:       uuid.New().String(),
		UserID:   req.UserID,
		Title:    req.Title,
		Body:     req.Body,
		Data:     req.Data,
		Channel:  req.Channel,
		Priority: string(priority),
		Status:   string(notify.StatusPending),
	}

	// Store in database
	if err := api.dao.Create(n); err != nil {
		api.logger.Error("failed to store notification", "error", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to store notification"})
		return
	}

	// Create engine notification
	engineN := &notify.Notification{
		ID:       n.ID,
		UserID:   n.UserID,
		Title:    n.Title,
		Body:     n.Body,
		Data:     n.Data,
		Channel:  channel,
		Priority: priority,
		Status:   notify.StatusPending,
	}

	// Send notification
	if req.Async {
		if err := api.engine.Send(engineN); err != nil {
			api.logger.Warn("failed to queue notification", "error", err)
			c.JSON(http.StatusAccepted, gin.H{
				"id":      n.ID,
				"status":  "queued_failed",
				"message": err.Error(),
			})
			return
		}
		c.JSON(http.StatusAccepted, gin.H{
			"id":     n.ID,
			"status": "queued",
		})
		return
	}

	// Send synchronously
	result := api.engine.SendSync(engineN)

	// Update database status
	if result.Success {
		api.dao.MarkSent(n.ID)
		n.Status = string(notify.StatusSent)
		n.SentAt = result.Timestamp
	} else {
		api.dao.MarkFailed(n.ID, result.Message)
		n.Status = string(notify.StatusFailed)
	}

	c.JSON(http.StatusOK, gin.H{
		"id":      n.ID,
		"status":  n.Status,
		"success": result.Success,
		"message": result.Message,
		"channel": result.Channel,
		"sent_at": n.SentAt,
	})
}

// ListNotifications handles GET /api/v1/notifications
func (api *NotifyAPI) ListNotifications(c *gin.Context) {
	userID := c.Query("user_id")
	status := c.Query("status")
	channel := c.Query("channel")

	// Parse pagination
	limit, _ := strconv.Atoi(c.DefaultQuery("limit", "20"))
	offset, _ := strconv.Atoi(c.DefaultQuery("offset", "0"))

	if limit <= 0 || limit > 100 {
		limit = 20
	}
	if offset < 0 {
		offset = 0
	}

	notifications, total, err := api.dao.List(userID, status, channel, limit, offset)
	if err != nil {
		api.logger.Error("failed to list notifications", "error", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to list notifications"})
		return
	}

	c.JSON(http.StatusOK, gin.H{
		"notifications": notifications,
		"total":         total,
		"limit":         limit,
		"offset":        offset,
	})
}

// GetNotification handles GET /api/v1/notifications/:id
func (api *NotifyAPI) GetNotification(c *gin.Context) {
	id := c.Param("id")
	if id == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "notification id required"})
		return
	}

	notification, err := api.dao.Get(id)
	if err != nil {
		api.logger.Error("failed to get notification", "id", id, "error", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to get notification"})
		return
	}

	if notification == nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "notification not found"})
		return
	}

	c.JSON(http.StatusOK, notification)
}

// DeleteNotification handles DELETE /api/v1/notifications/:id
func (api *NotifyAPI) DeleteNotification(c *gin.Context) {
	id := c.Param("id")
	if id == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "notification id required"})
		return
	}

	err := api.dao.Delete(id)
	if err != nil {
		api.logger.Error("failed to delete notification", "id", id, "error", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to delete notification"})
		return
	}

	c.JSON(http.StatusOK, gin.H{"deleted": true, "id": id})
}

// GetStats handles GET /api/v1/notifications/stats
func (api *NotifyAPI) GetStats(c *gin.Context) {
	// Get database stats
	dbStats, err := api.dao.GetStats()
	if err != nil {
		api.logger.Error("failed to get notification stats", "error", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to get stats"})
		return
	}

	// Get engine stats
	engineStats := api.engine.GetStats()

	// Combine stats
	stats := gin.H{
		"database": dbStats,
		"engine":   engineStats,
	}

	c.JSON(http.StatusOK, stats)
}

// RegisterNotifyAPI registers the notification API with the given router group.
func RegisterNotifyAPI(router *gin.RouterGroup, engine *notify.NotificationEngine, dao *storage.NotificationDAO, logger *slog.Logger) *NotifyAPI {
	api := NewNotifyAPI(engine, dao, logger)
	api.RegisterRoutes(router)
	return api
}

// CleanupOldNotifications runs a cleanup job for old notifications.
// This should be called periodically (e.g., via a cron job or background worker).
func (api *NotifyAPI) CleanupOldNotifications(daysOld int) (int, error) {
	duration := time.Duration(daysOld) * 24 * time.Hour
	return api.dao.Cleanup(duration)
}
