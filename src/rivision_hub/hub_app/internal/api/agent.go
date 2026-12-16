/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    agent.go
 * @Brief     :    Provides the SSE streaming Agent/Ai assistant HTTP handlers.
 * @History   :
 *    2026-08-10 注释补全
 *------------------------------------------------------------------------------
 */

package api

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/rivision/rivision_hub/hub_app/internal/conf"
)

// AgentHandler handles agent/Ai assistant requests.
type AgentHandler struct {
	cfg *conf.Config
}

// NewAgentHandler constructs a new AgentHandler bound to the given configuration.
func NewAgentHandler(cfg *conf.Config) *AgentHandler {
	return &AgentHandler{cfg: cfg}
}

// StreamEvent represents an SSE event for agent streaming.
type StreamEvent struct {
	EventType   string                 `json:"event_type"`
	SessionID   string                 `json:"session_id,omitempty"`
	Intent      map[string]interface{} `json:"intent,omitempty"`
	Delta       string                 `json:"delta,omitempty"`
	Text        string                 `json:"text,omitempty"`
	Tool        map[string]interface{} `json:"tool,omitempty"`
	Component   map[string]interface{} `json:"component,omitempty"`
	Summary     string                 `json:"summary,omitempty"`
	TotalTimeMs int64                  `json:"total_time_ms,omitempty"`
	Message     string                 `json:"message,omitempty"`
	Code        string                 `json:"code,omitempty"`
}

// AgentStreamRequest represents the request for agent streaming.
type AgentStreamRequest struct {
	Query     string                 `json:"query"`
	CameraIDs []string               `json:"camera_ids"`
	SessionID string                 `json:"session_id"`
	Intent    map[string]interface{} `json:"intent"`
	UserID    string                 `json:"user_id"`
}

// HandleAgentStream handles the SSE streaming endpoint.
func (h *AgentHandler) HandleAgentStream(c *gin.Context) {
	// Set SSE headers
	c.Header("Content-Type", "text/event-stream")
	c.Header("Cache-Control", "no-cache")
	c.Header("Connection", "keep-alive")
	c.Header("X-Accel-Buffering", "no")

	var req AgentStreamRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		h.sendSSEError(c, "invalid_request", "Failed to parse request: "+err.Error())
		return
	}

	// Generate session ID if not provided
	sessionID := req.SessionID
	if sessionID == "" {
		sessionID = fmt.Sprintf("session-%d", time.Now().UnixNano())
	}

	// Send session event
	h.sendSSEEvent(c, StreamEvent{
		EventType: "session",
		SessionID: sessionID,
	})

	// Parse intent (simplified - in production, call LLM or intent parser)
	intent := h.parseIntent(req.Query)
	h.sendSSEEvent(c, StreamEvent{
		EventType: "intent",
		Intent:    intent,
	})

	// Execute search based on intent
	startTime := time.Now()
	results, err := h.executeSearch(req.Query, req.CameraIDs)
	if err != nil {
		h.sendSSEEvent(c, StreamEvent{
			EventType: "error",
			Message:   "Search failed: " + err.Error(),
		})
		return
	}

	// Build response with LLM
	response, err := h.buildLLMResponse(req.Query, results)
	if err != nil {
		h.sendSSEEvent(c, StreamEvent{
			EventType: "error",
			Message:   "LLM response failed: " + err.Error(),
		})
		return
	}

	// Stream the response text
	for _, chunk := range h.chunkText(response) {
		h.sendSSEEvent(c, StreamEvent{
			EventType: "text_delta",
			Delta:     chunk,
		})
	}

	// Send done event
	totalTimeMs := time.Since(startTime).Milliseconds()
	h.sendSSEEvent(c, StreamEvent{
		EventType:   "done",
		Summary:     response,
		TotalTimeMs: totalTimeMs,
	})

	// Flush
	c.Writer.Flush()
}

// HandleAgentChat handles non-streaming agent chat.
func (h *AgentHandler) HandleAgentChat(c *gin.Context) {
	var req AgentStreamRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}

	sessionID := req.SessionID
	if sessionID == "" {
		sessionID = fmt.Sprintf("session-%d", time.Now().UnixNano())
	}

	intent := h.parseIntent(req.Query)
	results, _ := h.executeSearch(req.Query, req.CameraIDs)
	response, _ := h.buildLLMResponse(req.Query, results)

	c.JSON(http.StatusOK, gin.H{
		"session_id":    sessionID,
		"intent":        intent,
		"answer":        response,
		"sources":       results,
		"total_time_ms": time.Now().UnixMilli(),
	})
}

// parseIntent parses user query into structured intent.
func (h *AgentHandler) parseIntent(query string) map[string]interface{} {
	// Simplified intent parsing
	// In production, call LLM or ML model
	intent := map[string]interface{}{
		"query_type":   "general",
		"query":        query,
		"confidence":   0.8,
		"object_types": []string{},
	}

	// Simple keyword detection (case-insensitive)
	lowerQuery := strings.ToLower(query)

	// Detect intent type
	if containsAny(lowerQuery, "who", "person", "people", "man", "woman") {
		intent["query_type"] = "person_search"
		intent["object_types"] = []string{"person"}
	} else if containsAny(lowerQuery, "car", "vehicle", "truck", "bus") {
		intent["query_type"] = "vehicle_search"
		intent["object_types"] = []string{"vehicle"}
	} else if containsAny(lowerQuery, "find", "search", "look for") {
		intent["query_type"] = "search"
	}

	return intent
}

// executeSearch executes search based on query and camera filters.
func (h *AgentHandler) executeSearch(query string, cameraIDs []string) ([]map[string]interface{}, error) {
	// This would call the search service
	// For now, return empty results
	// In production: call search engine with query and cameraIDs
	return []map[string]interface{}{}, nil
}

// buildLLMResponse builds natural language response from search results.
func (h *AgentHandler) buildLLMResponse(query string, results []map[string]interface{}) (string, error) {
	// This would call the LLM service
	// For now, return a simple response
	if len(results) == 0 {
		return fmt.Sprintf("I searched for '%s' but found no matching results. Try adjusting your query or camera filters.", query), nil
	}
	return fmt.Sprintf("I found %d results for '%s'. Here are the top matches...", len(results), query), nil
}

// chunkText splits text into chunks for streaming.
func (h *AgentHandler) chunkText(text string) []string {
	const chunkSize = 20
	if len(text) <= chunkSize {
		return []string{text}
	}

	var chunks []string
	for i := 0; i < len(text); i += chunkSize {
		end := i + chunkSize
		if end > len(text) {
			end = len(text)
		}
		chunks = append(chunks, text[i:end])
	}
	return chunks
}

// sendSSEEvent sends an SSE event.
func (h *AgentHandler) sendSSEEvent(c *gin.Context, event StreamEvent) {
	data, err := json.Marshal(event)
	if err != nil {
		return
	}
	c.Writer.Write([]byte("data: " + string(data) + "\n\n"))
}

// sendSSEError sends an SSE error event.
func (h *AgentHandler) sendSSEError(c *gin.Context, code, message string) {
	h.sendSSEEvent(c, StreamEvent{
		EventType: "error",
		Code:      code,
		Message:   message,
	})
	c.JSON(http.StatusBadRequest, gin.H{"error": message})
}

// containsAny checks if string contains any of the keywords.
func containsAny(s string, keywords ...string) bool {
	for _, kw := range keywords {
		if len(kw) <= len(s) {
			for i := 0; i <= len(s)-len(kw); i++ {
				if s[i:i+len(kw)] == kw {
					return true
				}
			}
		}
	}
	return false
}

// HandleMCPTools returns available MCP tools.
func (h *AgentHandler) HandleMCPTools(c *gin.Context) {
	tools := []map[string]interface{}{
		{
			"name":        "search_cameras",
			"description": "Search cameras by location or status",
			"parameters": map[string]interface{}{
				"type": "object",
				"properties": map[string]interface{}{
					"location": map[string]interface{}{"type": "string"},
					"status":   map[string]interface{}{"type": "string"},
				},
			},
		},
		{
			"name":        "get_alerts",
			"description": "Get recent alerts with optional filters",
			"parameters": map[string]interface{}{
				"type": "object",
				"properties": map[string]interface{}{
					"level":     map[string]interface{}{"type": "string"},
					"camera_id": map[string]interface{}{"type": "string"},
				},
			},
		},
		{
			"name":        "search_events",
			"description": "Search historical events",
			"parameters": map[string]interface{}{
				"type": "object",
				"properties": map[string]interface{}{
					"query":      map[string]interface{}{"type": "string"},
					"camera_ids": map[string]interface{}{"type": "array"},
					"time_start": map[string]interface{}{"type": "number"},
					"time_end":   map[string]interface{}{"type": "number"},
				},
			},
		},
		{
			"name":        "control_ptz",
			"description": "Control camera PTZ (pan/tilt/zoom)",
			"parameters": map[string]interface{}{
				"type": "object",
				"properties": map[string]interface{}{
					"camera_id": map[string]interface{}{"type": "string"},
					"command":   map[string]interface{}{"type": "string"},
					"speed":     map[string]interface{}{"type": "number"},
				},
			},
		},
	}

	c.JSON(http.StatusOK, gin.H{
		"tools": tools,
	})
}

// ProxyToWorker proxies a request to a worker node.
func (h *AgentHandler) ProxyToWorker(workerURL string, path string, body []byte) ([]byte, error) {
	req, err := http.NewRequest("POST", workerURL+path, io.NopCloser(io.NopCloser(io.NopCloser(io.Reader(nil)))))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")

	client := &http.Client{Timeout: 60 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	return io.ReadAll(resp.Body)
}
