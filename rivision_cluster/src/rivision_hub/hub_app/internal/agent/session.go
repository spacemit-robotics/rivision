/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    session.go
 * @Brief     :    Agent 层 Session 抽象 - 跨 Agent 的上下文传递.
 * @History   :
 *    2026-10-10 Initial
 *------------------------------------------------------------------------------
 */

package agent

import (
	"sync"
	"time"
)

// Session 是 Agent 层跨调用的上下文传递载体.
//
// 与 Chat 层 Session (internal/chat/session.go) 的关系:
//   - Chat Session: 多轮对话历史 + LLM messages + 持久化
//   - Agent Session: 单次 ChatRouter 流程内的跨 Agent 状态 (轻量, 不持久化)
//
// Agent 间的数据传递 (例如 search_events → summarize_events) 通过 Metadata 字段.
type Session struct {
	ID        string         // Chat Session ID (外键)
	UserID    string         // 用户 ID
	UserRole  string         // P0: 用户角色 (admin/operator/viewer), 由 ChatRouter 注入
	CameraIDs []string       // 当前关注的摄像头列表 (从 Chat 上下文继承)
	TimeRange *TimeRange     // 当前关注的时间范围
	Metadata  map[string]any // Agent 间共享状态 (e.g., search_events 结果给 summarize_events)
	mu        sync.RWMutex   // 保护 Metadata 并发访问

	// 统计字段 (由 ChatRouter 维护)
	StartedAt time.Time
}

// TimeRange 时间范围.
type TimeRange struct {
	Start int64 `json:"start"` // Unix seconds
	End   int64 `json:"end"`
}

// NewSession 构造 Agent Session.
func NewSession(chatSessionID, userID string) *Session {
	return &Session{
		ID:        chatSessionID,
		UserID:    userID,
		Metadata:  make(map[string]any),
		StartedAt: time.Now().UTC(),
	}
}

// SetMetadata 线程安全地设置共享元数据.
//
// 典型用法:
//
//	// search_events Agent 写入
//	session.SetMetadata("search_results", results)
//
//	// summarize_events Agent 读取
//	results, _ := session.GetMetadata("search_results")
func (s *Session) SetMetadata(key string, value any) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.Metadata == nil {
		s.Metadata = make(map[string]any)
	}
	s.Metadata[key] = value
}

// GetMetadata 线程安全地获取共享元数据.
func (s *Session) GetMetadata(key string) (any, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	v, ok := s.Metadata[key]
	return v, ok
}

// GetStringMetadata 便捷方法: 获取字符串类型元数据.
func (s *Session) GetStringMetadata(key string) string {
	v, ok := s.GetMetadata(key)
	if !ok {
		return ""
	}
	if str, ok := v.(string); ok {
		return str
	}
	return ""
}
