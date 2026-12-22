/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    session_store.go
 * @Brief     :    In-memory session history store for multi-turn conversation support.
 * @History   :
 *    2026-09-02 实现对话历史管理 (Phase 3)
 *------------------------------------------------------------------------------
 */

package search

import (
	"container/list"
	"fmt"
	"sync"
	"time"
)

// SessionEntry represents a single entry in the conversation history.
type SessionEntry struct {
	Query     string    `json:"query"`
	Answer    string    `json:"answer,omitempty"`
	Timestamp time.Time `json:"timestamp"`
}

// SessionHistory holds the conversation history for a single session.
type SessionHistory struct {
	SessionID string
	Entries   *list.List // list.Element value is *SessionEntry
	mu        sync.RWMutex
	createdAt time.Time
	lastSeen  time.Time
}

// newSessionHistory creates a new session history.
func newSessionHistory(sessionID string) *SessionHistory {
	now := time.Now()
	return &SessionHistory{
		SessionID: sessionID,
		Entries:   list.New(),
		createdAt: now,
		lastSeen:  now,
	}
}

// Add adds a new entry to the session history.
func (s *SessionHistory) Add(query, answer string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.Entries.PushBack(&SessionEntry{
		Query:     query,
		Answer:    answer,
		Timestamp: time.Now(),
	})
	s.lastSeen = time.Now()
}

// GetRecent returns the most recent n entries (oldest first for chronological order).
func (s *SessionHistory) GetRecent(n int) []*SessionEntry {
	s.mu.RLock()
	defer s.mu.RUnlock()

	if n <= 0 {
		n = 5
	}

	length := s.Entries.Len()
	if length == 0 {
		return nil
	}

	if n > length {
		n = length
	}

	// Get the last n elements (most recent)
	result := make([]*SessionEntry, 0, n)
	elem := s.Entries.Back()
	for i := 0; i < n && elem != nil; i++ {
		if entry, ok := elem.Value.(*SessionEntry); ok {
			result = append(result, entry)
		}
		elem = elem.Prev()
	}

	// Reverse to get chronological order (oldest first)
	for i, j := 0, len(result)-1; i < j; i, j = i+1, j-1 {
		result[i], result[j] = result[j], result[i]
	}
	return result
}

// SessionHistoryStore is a thread-safe, LRU-style session history store.
type SessionHistoryStore struct {
	mu       sync.RWMutex
	sessions map[string]*SessionHistory
	maxAge   time.Duration
	maxEntries int // max entries per session

	// Cleanup goroutine
	stopCleanup chan struct{}
}

// NewSessionHistoryStore creates a new session history store.
//
// maxAge: sessions older than this are evicted (default: 1 hour)
// maxEntries: max entries per session (default: 20)
func NewSessionHistoryStore(maxAge time.Duration, maxEntries int) *SessionHistoryStore {
	if maxAge <= 0 {
		maxAge = 1 * time.Hour
	}
	if maxEntries <= 0 {
		maxEntries = 20
	}

	store := &SessionHistoryStore{
		sessions:    make(map[string]*SessionHistory),
		maxAge:      maxAge,
		maxEntries:  maxEntries,
		stopCleanup: make(chan struct{}),
	}

	// Start background cleanup goroutine
	go store.cleanupLoop()

	return store
}

// GetOrCreate returns an existing session or creates a new one.
func (s *SessionHistoryStore) GetOrCreate(sessionID string) *SessionHistory {
	s.mu.Lock()
	defer s.mu.Unlock()

	if session, ok := s.sessions[sessionID]; ok {
		// P2 FIX: lastSeen 写操作需要 session.mu 保护，避免与 Add 中的读写 race
		session.mu.Lock()
		session.lastSeen = time.Now()
		session.mu.Unlock()
		return session
	}

	session := newSessionHistory(sessionID)
	s.sessions[sessionID] = session
	return session
}

// Add adds a query-answer pair to the session history.
func (s *SessionHistoryStore) Add(sessionID, query, answer string) {
	session := s.GetOrCreate(sessionID)

	// P0 FIX: 避免死锁 —— enforceMaxEntries 需要 s.mu 锁，
	// 但 Add 已持有 s.mu（通过 GetOrCreate）。改为:
	// 1. 先释放 session.mu（Add 内部会解锁）
	// 2. 再检查并截断（仅需 session.mu）
	needsTruncate := false
	{
		session.mu.Lock()
		session.Entries.PushBack(&SessionEntry{
			Query:     query,
			Answer:    answer,
			Timestamp: time.Now(),
		})
		session.lastSeen = time.Now()
		needsTruncate = session.Entries.Len() > s.maxEntries
		session.mu.Unlock()
	}

	// enforceMaxEntries 只锁 session，不锁 s（避免与 GetOrCreate 死锁）
	if needsTruncate {
		s.enforceMaxEntries(sessionID)
	}
}

// GetRecent returns the most recent n entries for the session.
func (s *SessionHistoryStore) GetRecent(sessionID string, n int) []*SessionEntry {
	session := s.GetOrCreate(sessionID)
	return session.GetRecent(n)
}

// GetContextStrings returns recent entries formatted as conversation context strings.
func (s *SessionHistoryStore) GetContextStrings(sessionID string, n int) []string {
	entries := s.GetRecent(sessionID, n)
	result := make([]string, 0, len(entries))
	for _, e := range entries {
		ctx := fmt.Sprintf("用户问: %s", e.Query)
		if e.Answer != "" {
			ctx += fmt.Sprintf("\n助手答: %s", e.Answer)
		}
		result = append(result, ctx)
	}
	return result
}

// enforceMaxEntries removes oldest entries if session exceeds max entries.
func (s *SessionHistoryStore) enforceMaxEntries(sessionID string) {
	s.mu.Lock()
	defer s.mu.Unlock()

	session, ok := s.sessions[sessionID]
	if !ok {
		return
	}

	session.mu.Lock()
	defer session.mu.Unlock()

	for session.Entries.Len() > s.maxEntries {
		session.Entries.Remove(session.Entries.Front())
	}
}

// cleanupLoop periodically removes expired sessions.
func (s *SessionHistoryStore) cleanupLoop() {
	ticker := time.NewTicker(5 * time.Minute)
	defer ticker.Stop()

	for {
		select {
		case <-s.stopCleanup:
			return
		case <-ticker.C:
			s.cleanupExpired()
		}
	}
}

// cleanupExpired removes sessions older than maxAge.
func (s *SessionHistoryStore) cleanupExpired() {
	s.mu.Lock()
	defer s.mu.Unlock()

	now := time.Now()
	for id, session := range s.sessions {
		session.mu.RLock()
		age := now.Sub(session.lastSeen)
		session.mu.RUnlock()

		if age > s.maxAge {
			delete(s.sessions, id)
		}
	}
}

// Stop stops the background cleanup goroutine.
// Safe to call multiple times (idempotent).
func (s *SessionHistoryStore) Stop() {
	select {
	case <-s.stopCleanup:
		// Already closed
	default:
		close(s.stopCleanup)
	}
}

// Len returns the number of active sessions (for monitoring).
func (s *SessionHistoryStore) Len() int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return len(s.sessions)
}
