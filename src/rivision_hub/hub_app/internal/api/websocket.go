/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    websocket.go
 * @Brief     :    Provides the WebSocket hub, client connections and HTTP upgrade endpoints.
 * @History   :
 *    2026-08-10 注释补全
 *------------------------------------------------------------------------------
 */

package api

import (
	"encoding/json"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
)

// upgrader configures the gorilla/websocket upgrader used to promote HTTP
// requests to WebSocket connections. CheckOrigin allows any origin for now.
var upgrader = websocket.Upgrader{
	ReadBufferSize:  1024,
	WriteBufferSize: 1024,
	CheckOrigin: func(r *http.Request) bool {
		return true // Allow all origins for now
	},
}

// EventType represents the type of WebSocket event.
type EventType string

const (
	EventTypeDetection EventType = "detection"
	EventTypeAlert     EventType = "alert"
	EventTypeCamera    EventType = "camera_status"
	EventTypeNode      EventType = "node_status"
	EventTypeModel     EventType = "model_status"
	EventTypeStream    EventType = "stream_status"
	EventTypeSystem    EventType = "system"
	// EventTypeCameraList 表示"摄像头列表本身发生了增删改".
	//
	// ★ 2026-11-05: 与 EventTypeCamera (摄像头**状态**变化) 严格区分.
	//   - camera_status: 某个摄像头的 online/offline 状态变了 (内容不变, 集合不变)
	//   - camera_list  : 摄像头**集合**变了 (新增/删除/改名/改 URL)
	//   前端两者处理方式不同: 前者只改单条状态, 后者必须重拉全表.
	EventTypeCameraList EventType = "camera_list"
)

// WSClient represents a WebSocket client connection.
type WSClient struct {
	ID     string
	Type   string // "frontend" or "worker"
	Conn   *websocket.Conn
	Send   chan []byte
	mu     sync.Mutex
	Logger *slog.Logger
}

// WSMessage represents a WebSocket message envelope sent to clients.
type WSMessage struct {
	Type      EventType              `json:"type"`
	Data      map[string]interface{} `json:"data"`
	Timestamp int64                  `json:"timestamp"`
}

// WSHub manages all WebSocket connections.
type WSHub struct {
	clients    map[*WSClient]bool
	broadcast  chan []byte
	register   chan *WSClient
	unregister chan *WSClient
	mu         sync.RWMutex
	logger     *slog.Logger
}

// NewWSHub constructs a hub and starts its dispatcher goroutine.
func NewWSHub(logger *slog.Logger) *WSHub {
	hub := &WSHub{
		clients:    make(map[*WSClient]bool),
		broadcast:  make(chan []byte, 256),
		register:   make(chan *WSClient),
		unregister: make(chan *WSClient),
		logger:     logger,
	}
	go hub.run()
	return hub
}

// run is the dispatcher loop handling register/unregister/broadcast events.
func (h *WSHub) run() {
	for {
		select {
		case client := <-h.register:
			h.mu.Lock()
			h.clients[client] = true
			h.mu.Unlock()
			h.logger.Info("websocket client connected", "id", client.ID, "type", client.Type, "total", len(h.clients))

		case client := <-h.unregister:
			h.mu.Lock()
			if _, ok := h.clients[client]; ok {
				delete(h.clients, client)
				close(client.Send)
			}
			h.mu.Unlock()
			h.logger.Info("websocket client disconnected", "id", client.ID, "total", len(h.clients))

		case message := <-h.broadcast:
			h.mu.RLock()
			for client := range h.clients {
				select {
				case client.Send <- message:
				default:
					close(client.Send)
					delete(h.clients, client)
				}
			}
			h.mu.RUnlock()
		}
	}
}

// Broadcast sends a message of the given event type to all connected clients.
func (h *WSHub) Broadcast(eventType EventType, data map[string]interface{}) {
	h.BroadcastEvent(string(eventType), data)
}

// BroadcastEvent is the string-typed variant of Broadcast.
//
// ★ 2026-10-27: 新增, 用于把 api.WSHub 适配进 notify 包的 ChannelBroadcaster
// 接口 (该接口只依赖 string, 不引入 api 包的 EventType 具名类型).
// 见 internal/notify/hub_bridge.go 的说明: 方法签名参数类型不同 (EventType
// vs string) 会导致接口不匹配, 这是 notify engine 长期无法实例化的根因.
func (h *WSHub) BroadcastEvent(eventType string, data map[string]interface{}) {
	msg := WSMessage{
		Type:      EventType(eventType),
		Data:      data,
		Timestamp: time.Now().Unix(),
	}
	jsonData, err := json.Marshal(msg)
	if err != nil {
		h.logger.Error("failed to marshal websocket message", "error", err)
		return
	}
	h.broadcast <- jsonData
}

// BroadcastToType sends a message only to clients of the given type
// (for example "frontend" or "worker").
func (h *WSHub) BroadcastToType(clientType string, eventType EventType, data map[string]interface{}) {
	msg := WSMessage{
		Type:      eventType,
		Data:      data,
		Timestamp: time.Now().Unix(),
	}
	jsonData, err := json.Marshal(msg)
	if err != nil {
		return
	}

	h.mu.RLock()
	defer h.mu.RUnlock()

	for client := range h.clients {
		if client.Type == clientType {
			select {
			case client.Send <- jsonData:
			default:
			}
		}
	}
}

// SendToClient sends a message to the client identified by clientID, if connected.
func (h *WSHub) SendToClient(clientID string, eventType EventType, data map[string]interface{}) {
	msg := WSMessage{
		Type:      eventType,
		Data:      data,
		Timestamp: time.Now().Unix(),
	}
	jsonData, err := json.Marshal(msg)
	if err != nil {
		return
	}

	h.mu.RLock()
	defer h.mu.RUnlock()

	for client := range h.clients {
		if client.ID == clientID {
			select {
			case client.Send <- jsonData:
			default:
			}
			return
		}
	}
}

// ClientCount returns the number of currently connected clients.
func (h *WSHub) ClientCount() int {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return len(h.clients)
}

// ClientStats returns aggregate statistics grouped by client type.
func (h *WSHub) ClientStats() map[string]interface{} {
	h.mu.RLock()
	defer h.mu.RUnlock()

	stats := map[string]interface{}{
		"total":   len(h.clients),
		"by_type": make(map[string]int),
	}
	byType := stats["by_type"].(map[string]int)
	for client := range h.clients {
		byType[client.Type]++
	}
	return stats
}

// readPump reads messages from the client connection and dispatches control
// frames such as ping/pong and subscribe/unsubscribe requests.
func (c *WSClient) readPump() {
	defer c.Conn.Close()

	c.Conn.SetReadLimit(512 * 1024)
	c.Conn.SetReadDeadline(time.Now().Add(60 * time.Second))
	c.Conn.SetPongHandler(func(string) error {
		c.Conn.SetReadDeadline(time.Now().Add(60 * time.Second))
		return nil
	})

	for {
		_, message, err := c.Conn.ReadMessage()
		if err != nil {
			if websocket.IsUnexpectedCloseError(err, websocket.CloseGoingAway, websocket.CloseAbnormalClosure) {
				c.Logger.Debug("websocket read error", "error", err)
			}
			break
		}

		// Handle incoming messages (ping/pong, subscribe/unsubscribe, etc.)
		var msg map[string]interface{}
		if err := json.Unmarshal(message, &msg); err != nil {
			continue
		}

		if msgType, ok := msg["type"].(string); ok {
			switch msgType {
			case "ping":
				c.Send <- []byte(`{"type":"pong","timestamp":` + json.Number(`"`+string(rune(time.Now().Unix()))+`"`).String() + `}`)
			case "subscribe":
				// Handle subscription to specific event types
			case "unsubscribe":
				// Handle unsubscription
			}
		}
	}
}

// writePump forwards queued messages to the client and emits periodic pings.
func (c *WSClient) writePump() {
	ticker := time.NewTicker(30 * time.Second)
	defer func() {
		ticker.Stop()
		c.Conn.Close()
	}()

	for {
		select {
		case message, ok := <-c.Send:
			c.Conn.SetWriteDeadline(time.Now().Add(10 * time.Second))
			if !ok {
				c.Conn.WriteMessage(websocket.CloseMessage, []byte{})
				return
			}

			c.mu.Lock()
			err := c.Conn.WriteMessage(websocket.TextMessage, message)
			c.mu.Unlock()
			if err != nil {
				return
			}

		case <-ticker.C:
			c.Conn.SetWriteDeadline(time.Now().Add(10 * time.Second))
			if err := c.Conn.WriteMessage(websocket.PingMessage, nil); err != nil {
				return
			}
		}
	}
}

// WSHandler handles WebSocket upgrade and control endpoints.
type WSHandler struct {
	hub *WSHub
}

// NewWSHandler constructs a WSHandler bound to the given hub.
func NewWSHandler(hub *WSHub) *WSHandler {
	return &WSHandler{hub: hub}
}

// HandleEvents upgrades an HTTP request to a frontend WebSocket connection.
func (h *WSHandler) HandleEvents(c *gin.Context) {
	conn, err := upgrader.Upgrade(c.Writer, c.Request, nil)
	if err != nil {
		h.hub.logger.Error("websocket upgrade failed", "error", err)
		return
	}

	client := &WSClient{
		ID:     c.Query("client_id"),
		Type:   "frontend",
		Conn:   conn,
		Send:   make(chan []byte, 256),
		Logger: h.hub.logger,
	}
	if client.ID == "" {
		client.ID = "frontend-" + time.Now().Format("20060102150405")
	}

	h.hub.register <- client

	go client.writePump()
	go client.readPump()
}

// HandleWorker upgrades an HTTP request to a worker WebSocket connection.
func (h *WSHandler) HandleWorker(c *gin.Context) {
	conn, err := upgrader.Upgrade(c.Writer, c.Request, nil)
	if err != nil {
		h.hub.logger.Error("websocket upgrade failed", "error", err)
		return
	}

	client := &WSClient{
		ID:     c.Query("node_id"),
		Type:   "worker",
		Conn:   conn,
		Send:   make(chan []byte, 256),
		Logger: h.hub.logger,
	}
	if client.ID == "" {
		client.ID = "worker-" + time.Now().Format("20060102150405")
	}

	h.hub.register <- client

	go client.writePump()
	go client.readPump()
}

// GetStats returns the current WebSocket connection statistics.
func (h *WSHandler) GetStats(c *gin.Context) {
	c.JSON(http.StatusOK, h.hub.ClientStats())
}

// Broadcast sends a broadcast message (intended for testing/admin use).
func (h *WSHandler) Broadcast(c *gin.Context) {
	var req struct {
		Type EventType              `json:"type" binding:"required"`
		Data map[string]interface{} `json:"data"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}

	h.hub.Broadcast(req.Type, req.Data)
	c.JSON(http.StatusOK, gin.H{"success": true, "clients": h.hub.ClientCount()})
}
