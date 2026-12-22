/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    session_api.go
 * @Brief     :    Session API handlers - CRUD operations for chat sessions.
 * @History   :
 *    2026-10-10 Initial: Week 2 session API endpoints
 *------------------------------------------------------------------------------
 */

package api

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/rivision/rivision_hub/hub_app/internal/chat"
	"github.com/rivision/rivision_hub/hub_app/internal/conf"
)

// SessionAPIHandler handles Session API requests.
//
// Endpoints:
//   - GET  /api/v1/sessions          - List all sessions for user
//   - GET  /api/v1/sessions/:id       - Get session details
//   - DELETE /api/v1/sessions/:id     - Delete session
//   - GET  /api/v1/sessions/:id/messages - Get session messages
type SessionAPIHandler struct {
	cfg    *conf.Config
	engine *chat.ChatEngine
	logger *slog.Logger
}

// NewSessionAPIHandler constructs SessionAPIHandler.
func NewSessionAPIHandler(cfg *conf.Config, engine *chat.ChatEngine, logger *slog.Logger) *SessionAPIHandler {
	if logger == nil {
		logger = slog.Default()
	}
	return &SessionAPIHandler{
		cfg:    cfg,
		engine: engine,
		logger: logger,
	}
}

// ListSessions handles GET /api/v1/sessions.
//
// Query params:
//   - limit: Max number of sessions (default 50)
//   - offset: Pagination offset (default 0)
//
// P0: user_id 从 JWT context 取, 不再信任 query 参数 (防伪).
func (h *SessionAPIHandler) ListSessions(c *gin.Context) {
	// Get user ID from auth context (P0: 不再 fallback to "anonymous")
	userIDStr, _ := subjectOf(c)
	if userIDStr == "" {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "user_id required (auth context missing)"})
		return
	}

	// Pagination
	limit := 50
	offset := 0
	if l := c.Query("limit"); l != "" {
		fmt.Sscanf(l, "%d", &limit)
	}
	if o := c.Query("offset"); o != "" {
		fmt.Sscanf(o, "%d", &offset)
	}

	sessions := h.engine.ListSessions(userIDStr)

	// ★★★ G-19 配套修复 (2026-10-30): 过滤**空会话** ★★★
	//
	//	★ 背景:
	//	  票据落库要求 session 与票据"同生共死" ⇒ 签票前必须把 session 落库.
	//	  而**直调路径** (/agents/:name/invoke) 的 session **从不让 Agent 写消息**
	//	  (它是给 agent 用的, 不是对话) ⇒ 落库后就是一条 0 消息的记录.
	//
	//	★ 为什么必须过滤:
	//	  用户侧栏是"对话历史". 0 消息的会话不是对话, 只会显示成"新对话",
	//	  把侧栏塞满无意义的空条目 (每次危险操作确认 ⇒ 多一条).
	//
	//	★ 为什么不会误伤真实对话:
	//	  chat 路径的 session 在用户发第一条消息时就写入消息 ⇒ 消息数 ≥ 1.
	//	  ⇒ "0 消息"精确地等价于"没有真实对话".
	//
	//	★ 注意 total 也要用过滤后的长度, 否则分页会算错.
	sessions = filterEmptySessions(sessions)

	// ★ P0 FIX: 按 updated_at DESC 排序，确保最新对话排在最前
	// - 内存中 map 迭代顺序不确定，必须显式排序
	// - 后端 DAO 层是 updated_at DESC，但 engine.ListSessions 只做了 filter，
	//   没有排序。排序后 slice 再分页，保证返回给前端的顺序正确。
	sort.Slice(sessions, func(i, j int) bool {
		return sessions[i].UpdatedAt.After(sessions[j].UpdatedAt)
	})

	// Apply pagination
	total := len(sessions)
	if offset >= total {
		sessions = []*chat.Session{}
	} else {
		end := offset + limit
		if end > total {
			end = total
		}
		sessions = sessions[offset:end]
	}

	// Format response
	var resp []SessionListItem
	for _, s := range sessions {
		resp = append(resp, SessionListItem{
			ID:        s.ID,
			UserID:    s.UserID,
			Messages:  len(s.Messages),
			Title:     extractSessionTitle(s),
			CreatedAt: s.CreatedAt,
			UpdatedAt: s.UpdatedAt,
		})
	}

	c.JSON(http.StatusOK, gin.H{
		"sessions": resp,
		"total":    total,
		"limit":    limit,
		"offset":   offset,
	})
}

// SessionListItem 是列表项的简化格式.
type SessionListItem struct {
	ID        string    `json:"id"`
	UserID    string    `json:"user_id"`
	Messages  int       `json:"messages"`
	Title     string    `json:"title"` // 首条 user message 前 30 字（无则空）
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

// filterEmptySessions 剔除 0 消息的会话.
//
// ★ G-19 配套 (2026-10-30):
//
//	票据落库要求 session 与票据同生共死 ⇒ 签票前要把 session 落库.
//	直调路径 (/agents/:name/invoke) 的 session 是给 Agent 用的, 从不写消息
//	⇒ 落库后必然是 0 消息 ⇒ 若不过滤, 用户侧栏会被"新对话"塞满.
//
// ★ 判定用 MessageCount() (加锁读) 而非直接读 s.Messages —— 避免 data race.
//
// ★ nil 元素一律剔除 (防御 DAO 返回脏数据).
func filterEmptySessions(sessions []*chat.Session) []*chat.Session {
	out := make([]*chat.Session, 0, len(sessions))
	for _, s := range sessions {
		if s == nil {
			continue
		}
		if s.MessageCount() == 0 {
			continue
		}
		out = append(out, s)
	}
	return out
}

// GetSession handles GET /api/v1/sessions/:id.
func (h *SessionAPIHandler) GetSession(c *gin.Context) {
	sessionID := c.Param("id")
	if sessionID == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "session id required"})
		return
	}

	sess, ok := h.engine.GetSession(sessionID)
	if !ok {
		c.JSON(http.StatusNotFound, gin.H{
			"error": fmt.Sprintf("session %q not found", sessionID),
		})
		return
	}
	// P0: 会话归属校验, 防止跨用户读取.
	if !canAccessSession(c, sess) {
		c.JSON(http.StatusNotFound, gin.H{
			"error": fmt.Sprintf("session %q not found", sessionID),
		})
		return
	}

	c.JSON(http.StatusOK, gin.H{
		"session": sess,
	})
}

// canAccessSession 判断当前请求者是否有权访问该会话.
//
// 规则与 canAccessTask 一致: 管理员可见全部; 其余仅可见 UserID 与自己
// 相同的会话. 无归属的会话只对管理员可见.
//
// 返回 404 而非 403 的调用方可以避免泄漏 "该会话存在" 这一信息.
func canAccessSession(c *gin.Context, s *chat.Session) bool {
	if s == nil {
		return false
	}
	if isAdmin(c) {
		return true
	}
	owner := strings.TrimSpace(s.UserID)
	if owner == "" {
		return false
	}
	return owner == userIDOf(c)
}

// getOwnedSession 取会话并校验归属, 失败时已写好响应.
func (h *SessionAPIHandler) getOwnedSession(c *gin.Context) (*chat.Session, string, bool) {
	sessionID := c.Param("id")
	if sessionID == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "session id required"})
		return nil, "", false
	}
	sess, ok := h.engine.GetSession(sessionID)
	if !ok || !canAccessSession(c, sess) {
		c.JSON(http.StatusNotFound, gin.H{
			"error": fmt.Sprintf("session %q not found", sessionID),
		})
		return nil, "", false
	}
	return sess, sessionID, true
}

// DeleteSession handles DELETE /api/v1/sessions/:id.
func (h *SessionAPIHandler) DeleteSession(c *gin.Context) {
	sess, sessionID, ok := h.getOwnedSession(c)
	if !ok {
		return
	}
	// 归属已校验 (sess 非空), 再执行删除.
	_ = sess

	if ok := h.engine.DeleteSession(sessionID); !ok {
		c.JSON(http.StatusNotFound, gin.H{
			"error": fmt.Sprintf("session %q not found", sessionID),
		})
		return
	}

	c.JSON(http.StatusOK, gin.H{
		"success": true,
		"id":      sessionID,
	})
}

// UpdateSessionRequest 是更新 session 的请求体.
type UpdateSessionRequest struct {
	Title string `json:"title"` // 用户自定义标题，写入 metadata["title"]
}

// UpdateSession handles PATCH /api/v1/sessions/:id (支持重命名会话标题).
// - 前端在侧边栏右键/编辑框中调用
// - 标题写入 sess.Metadata["title"]，extractSessionTitle 优先读取
func (h *SessionAPIHandler) UpdateSession(c *gin.Context) {
	sessionID := c.Param("id")
	if sessionID == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "session id required"})
		return
	}

	var req UpdateSessionRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}

	sess, ok := h.engine.GetSession(sessionID)
	if !ok || !canAccessSession(c, sess) {
		c.JSON(http.StatusNotFound, gin.H{"error": fmt.Sprintf("session %q not found", sessionID)})
		return
	}

	// 设置标题到 metadata["title"]
	sess.SetMetadata("title", strings.TrimSpace(req.Title))

	// 触发持久化 (异步 SaveAsync)
	if dao := h.engine.GetSessionDAO(); dao != nil {
		dao.SaveAsync(c.Request.Context(), sess, h.logger)
	}

	c.JSON(http.StatusOK, gin.H{
		"success": true,
		"id":      sessionID,
		"title":   req.Title,
		"updated": true,
	})
}

// GetSessionMessages handles GET /api/v1/sessions/:id/messages.
func (h *SessionAPIHandler) GetSessionMessages(c *gin.Context) {
	sess, sessionID, ok := h.getOwnedSession(c)
	if !ok {
		return
	}

	// Return messages as array
	messages := make([]map[string]any, len(sess.Messages))
	for i, msg := range sess.Messages {
		m := map[string]any{
			"role":      msg.Role,
			"content":   msg.Content,
			"timestamp": msg.Timestamp,
		}
		if len(msg.ToolCalls) > 0 {
			// Serialize tool calls
			tcJSON, _ := json.Marshal(msg.ToolCalls)
			m["tool_calls"] = string(tcJSON)
		}
		if msg.ToolCallID != "" {
			m["tool_call_id"] = msg.ToolCallID
		}
		if msg.Name != "" {
			m["name"] = msg.Name
		}
		// ★ P0 FIX (2026-10-15, bug #history-missing-plugin):
		//   返回 agent 原始 plugin 数据, 前端 loadSession 会用此渲染 plugin 卡片.
		if len(msg.Plugins) > 0 {
			m["plugins"] = msg.Plugins
		}
		messages[i] = m
	}

	c.JSON(http.StatusOK, gin.H{
		"session_id": sessionID,
		"messages":   messages,
		"total":      len(messages),
	})
}

// GetSessionStats handles GET /api/v1/sessions/:id/stats.
func (h *SessionAPIHandler) GetSessionStats(c *gin.Context) {
	sess, _, ok := h.getOwnedSession(c)
	if !ok {
		return
	}

	// Calculate stats
	userMsgs := 0
	assistantMsgs := 0
	toolCalls := 0
	for _, msg := range sess.Messages {
		switch msg.Role {
		case "user":
			userMsgs++
		case "assistant":
			assistantMsgs++
		case "tool":
			toolCalls++
		}
	}

	stats := SessionStats{
		SessionID:         sess.ID,
		UserID:            sess.UserID,
		TotalMessages:     len(sess.Messages),
		UserMessages:      userMsgs,
		AssistantMessages: assistantMsgs,
		ToolCalls:         toolCalls,
		CameraIDs:         sess.CameraIDs,
		HasTimeRange:      sess.TimeRange != nil,
		CreatedAt:         sess.CreatedAt,
		UpdatedAt:         sess.UpdatedAt,
	}

	c.JSON(http.StatusOK, stats)
}

// SessionStats 是会话统计信息.
type SessionStats struct {
	SessionID         string    `json:"session_id"`
	UserID            string    `json:"user_id"`
	TotalMessages     int       `json:"total_messages"`
	UserMessages      int       `json:"user_messages"`
	AssistantMessages int       `json:"assistant_messages"`
	ToolCalls         int       `json:"tool_calls"`
	CameraIDs         []string  `json:"camera_ids"`
	HasTimeRange      bool      `json:"has_time_range"`
	CreatedAt         time.Time `json:"created_at"`
	UpdatedAt         time.Time `json:"updated_at"`
}

// ClearSession handles POST /api/v1/sessions/:id/clear.
//
// Clears all messages from the session but keeps the session itself.
func (h *SessionAPIHandler) ClearSession(c *gin.Context) {
	sess, sessionID, ok := h.getOwnedSession(c)
	if !ok {
		return
	}

	// Clear messages
	sess.Messages = nil

	c.JSON(http.StatusOK, gin.H{
		"success":    true,
		"session_id": sessionID,
		"cleared":    true,
	})
}

// Engine 返回底层 ChatEngine (for testing).
func (h *SessionAPIHandler) Engine() *chat.ChatEngine {
	return h.engine
}

// extractSessionTitle 从 Session.Messages 中提取首条 user message 的前 N 字符作为 title.
// - 优先 metadata.title (允许用户后续重命名)
// - 回退到 Messages[0].Content (首条 user 消息)
// - 都为空则返回空字符串 (前端兜底显示 "新对话")
const sessionTitleMaxLen = 30

func extractSessionTitle(s *chat.Session) string {
	if s == nil {
		return ""
	}
	// 1) 优先 metadata.title (允许手动重命名, 后续 UI 扩展)
	if s.Metadata != nil {
		if t, ok := s.Metadata["title"].(string); ok && strings.TrimSpace(t) != "" {
			return truncateTitle(strings.TrimSpace(t), sessionTitleMaxLen)
		}
	}
	// 2) 回退到首条 user 消息
	if len(s.Messages) > 0 {
		first := strings.TrimSpace(s.Messages[0].Content)
		if first != "" {
			return truncateTitle(first, sessionTitleMaxLen)
		}
	}
	// 3) 都没有则空, 前端兜底
	return ""
}

// truncateTitle 截断字符串到 maxLen 字符 (按 rune 计算, 避免切碎 UTF-8 汉字)
func truncateTitle(s string, maxLen int) string {
	runes := []rune(s)
	if len(runes) <= maxLen {
		return s
	}
	return string(runes[:maxLen]) + "…"
}
