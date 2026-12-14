/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    agent_api.go
 * @Brief     :    Agent API handlers - list agents, get agent details, and
 *                  direct agent invocation.
 * @History   :
 *    2026-10-10 Initial: Week 2 agent API endpoints
 *------------------------------------------------------------------------------
 */

package api

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"

	"github.com/gin-gonic/gin"
	"github.com/rivision/rivision_hub/hub_app/internal/agent"
	"github.com/rivision/rivision_hub/hub_app/internal/conf"
)

// AgentAPIHandler handles Agent API requests.
//
// Endpoints:
//   - GET  /api/v1/agents           - List all agents
//   - GET  /api/v1/agents/:name     - Get agent details
//   - POST /api/v1/agents/:name/invoke - Direct invoke
type AgentAPIHandler struct {
	cfg      *conf.Config
	registry *agent.Registry
}

// NewAgentAPIHandler constructs AgentAPIHandler.
func NewAgentAPIHandler(cfg *conf.Config, registry *agent.Registry) *AgentAPIHandler {
	return &AgentAPIHandler{
		cfg:      cfg,
		registry: registry,
	}
}

// ListAgents handles GET /api/v1/agents.
//
// Returns list of all registered agents with metadata.
// 2026-10-14: 支持 per-user enabled — 从 gin context 拿 user_id, 返回该用户视角的 enabled 状态.
func (h *AgentAPIHandler) ListAgents(c *gin.Context) {
	userIDStr, _ := subjectOf(c)
	agents := h.registry.List(userIDStr)
	if len(agents) == 0 {
		slog.Warn("ListAgents: registry is empty (debug)",
			"handler_addr", fmt.Sprintf("%p", h),
			"registry_addr", fmt.Sprintf("%p", h.registry),
		)
	}

	c.JSON(http.StatusOK, gin.H{
		"agents": agents,
		"total":  len(agents),
	})
}

// GetAgent handles GET /api/v1/agents/:name.
//
// Returns detailed information about a specific agent.
func (h *AgentAPIHandler) GetAgent(c *gin.Context) {
	name := c.Param("name")
	if name == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "agent name required"})
		return
	}

	_, ok := h.registry.Get(name)
	if !ok {
		c.JSON(http.StatusNotFound, gin.H{
			"error": fmt.Sprintf("agent %q not found", name),
		})
		return
	}

	// Get agent info from list (per-user enabled)
	userIDStr, _ := subjectOf(c)
	agents := h.registry.List(userIDStr)
	var info *agent.AgentInfo
	for i := range agents {
		if agents[i].Name == name {
			info = &agents[i]
			break
		}
	}

	if info == nil {
		c.JSON(http.StatusNotFound, gin.H{
			"error": fmt.Sprintf("agent %q not found", name),
		})
		return
	}

	c.JSON(http.StatusOK, info)
}

// AgentInfoResponse 是 GET /api/v1/agents/:name 的响应格式.
type AgentInfoResponse struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	Parameters  json.RawMessage `json:"parameters"`
	Enabled     bool            `json:"enabled"`
	Tags        []string        `json:"tags"`
	Examples    []AgentExample  `json:"examples,omitempty"`
}

// AgentExample 是 Agent 的使用示例.
type AgentExample struct {
	Query string         `json:"query"`
	Args  map[string]any `json:"args"`
}

// ListByTag handles GET /api/v1/agents?tag=<tag>.
//
// Returns agents filtered by tag.
func (h *AgentAPIHandler) ListByTag(c *gin.Context) {
	tag := c.Query("tag")
	if tag == "" {
		h.ListAgents(c)
		return
	}

	// system-wide list (admin/stats view, 不用 per-user enabled)
	agents := h.registry.List("")
	var filtered []agent.AgentInfo
	for _, a := range agents {
		for _, t := range a.Tags {
			if t == tag {
				filtered = append(filtered, a)
				break
			}
		}
	}

	c.JSON(http.StatusOK, gin.H{
		"agents": filtered,
		"total":  len(filtered),
		"tag":    tag,
	})
}

// EnableAgent handles POST /api/v1/agents/:name/enable.
// 2026-10-14: 改为 per-user 模式 (写 user_preferences), 不影响其他用户.
func (h *AgentAPIHandler) EnableAgent(c *gin.Context) {
	name := c.Param("name")
	if name == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "agent name required"})
		return
	}
	userIDStr, _ := subjectOf(c)
	if userIDStr == "" {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "user_id required"})
		return
	}

	if ok := h.registry.SetEnabledForUser(name, true, userIDStr); !ok {
		c.JSON(http.StatusNotFound, gin.H{"error": fmt.Sprintf("agent %q not found", name)})
		return
	}

	c.JSON(http.StatusOK, gin.H{"success": true, "agent": name, "enabled": true, "user_id": userIDStr})
}

// DisableAgent handles POST /api/v1/agents/:name/disable.
// 2026-10-14: 改为 per-user 模式 (写 user_preferences), 不影响其他用户.
func (h *AgentAPIHandler) DisableAgent(c *gin.Context) {
	name := c.Param("name")
	if name == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "agent name required"})
		return
	}
	userIDStr, _ := subjectOf(c)
	if userIDStr == "" {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "user_id required"})
		return
	}

	if ok := h.registry.SetEnabledForUser(name, false, userIDStr); !ok {
		c.JSON(http.StatusNotFound, gin.H{"error": fmt.Sprintf("agent %q not found", name)})
		return
	}

	c.JSON(http.StatusOK, gin.H{"success": true, "agent": name, "enabled": false, "user_id": userIDStr})
}

// GetTools handles GET /api/v1/agents/tools.
//
// Returns all agents as LLM tool descriptions.
func (h *AgentAPIHandler) GetTools(c *gin.Context) {
	tools := h.registry.Tools()

	c.JSON(http.StatusOK, gin.H{
		"tools": tools,
		"total": len(tools),
	})
}

// AgentStats holds agent usage statistics.
type AgentStats struct {
	TotalAgents   int            `json:"total_agents"`
	EnabledAgents int            `json:"enabled_agents"`
	ByTag         map[string]int `json:"by_tag"`
	ByCategory    map[string]int `json:"by_category"` // general/security/retail/industrial/home/media
}

// GetStats handles GET /api/v1/agents/stats.
func (h *AgentAPIHandler) GetStats(c *gin.Context) {
	// system-wide list (admin/stats view, 不用 per-user enabled)
	agents := h.registry.List("")

	stats := AgentStats{
		TotalAgents:   len(agents),
		EnabledAgents: 0,
		ByTag:         make(map[string]int),
		ByCategory:    make(map[string]int),
	}

	for _, a := range agents {
		if a.Enabled {
			stats.EnabledAgents++
		}
		for _, tag := range a.Tags {
			stats.ByTag[tag]++
		}
		// Categorize by first tag
		if len(a.Tags) > 0 {
			stats.ByCategory[a.Tags[0]]++
		}
	}

	c.JSON(http.StatusOK, stats)
}

// UpdateRegistry 更新 Agent Registry (用于测试或动态注册).
func (h *AgentAPIHandler) UpdateRegistry(registry *agent.Registry) {
	h.registry = registry
}
