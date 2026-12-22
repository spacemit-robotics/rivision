/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    chat_session.go
 * @Brief     :    ChatSession DAO - SQLite persistence for chat sessions.
 *                  Data model aligned with spec.md §12.1 and §7.3.
 * @History   :
 *    2026-10-10 Initial: Week 2 chat session DAO
 *------------------------------------------------------------------------------
 */

package storage

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"log/slog"
	"time"

	"github.com/rivision/rivision_hub/hub_app/internal/chat"
)

// ChatSessionDAO 是 chat_sessions 表的 DAO.
type ChatSessionDAO struct {
	db     *DB
	logger *slog.Logger
}

// NewChatSessionDAO 构造 ChatSessionDAO.
func NewChatSessionDAO(db *DB, logger *slog.Logger) *ChatSessionDAO {
	if logger == nil {
		logger = slog.Default()
	}
	return &ChatSessionDAO{
		db:     db,
		logger: logger,
	}
}

// Init 创建 chat_sessions 表 (幂等).
func (d *ChatSessionDAO) Init() error {
	// 创建表
	if _, err := d.db.Exec(`
	CREATE TABLE IF NOT EXISTS chat_sessions (
		id          TEXT PRIMARY KEY,
		user_id     TEXT NOT NULL,
		camera_ids  TEXT,
		time_range  TEXT,
		messages    TEXT,
		metadata    TEXT,
		created_at  INTEGER NOT NULL,
		updated_at  INTEGER NOT NULL
	);
	`); err != nil {
		return fmt.Errorf("create chat_sessions table: %w", err)
	}

	// 创建索引
	indexes := []string{
		`CREATE INDEX IF NOT EXISTS idx_chat_sessions_user_id ON chat_sessions(user_id)`,
		`CREATE INDEX IF NOT EXISTS idx_chat_sessions_updated_at ON chat_sessions(updated_at)`,
	}
	for _, idx := range indexes {
		if _, err := d.db.Exec(idx); err != nil {
			d.logger.Warn("create index failed", "error", err)
		}
	}

	d.logger.Info("chat_sessions table initialized")
	return nil
}

// Create 插入新 Session.
func (d *ChatSessionDAO) Create(sess *chat.Session) error {
	cameraIDsJSON, _ := json.Marshal(sess.CameraIDs)
	timeRangeJSON, _ := json.Marshal(sess.TimeRange)
	messagesJSON, _ := json.Marshal(sess.Messages)
	metadataJSON, _ := json.Marshal(sess.Metadata)

	_, err := d.db.Exec(`
	INSERT INTO chat_sessions (id, user_id, camera_ids, time_range, messages, metadata, created_at, updated_at)
	VALUES (?, ?, ?, ?, ?, ?, ?, ?)
	`,
		sess.ID,
		sess.UserID,
		string(cameraIDsJSON),
		string(timeRangeJSON),
		string(messagesJSON),
		string(metadataJSON),
		sess.CreatedAt.Unix(),
		sess.UpdatedAt.Unix(),
	)
	if err != nil {
		return fmt.Errorf("insert session: %w", err)
	}

	return nil
}

// Get 根据 ID 获取 Session.
func (d *ChatSessionDAO) Get(id string) (*chat.Session, error) {
	row := d.db.QueryRow(`
	SELECT id, user_id, camera_ids, time_range, messages, metadata, created_at, updated_at
	FROM chat_sessions WHERE id = ?
	`, id)

	return d.scanSession(row)
}

// GetByUser 根据用户 ID 获取所有 Session.
func (d *ChatSessionDAO) GetByUser(userID string, limit, offset int) ([]*chat.Session, error) {
	rows, err := d.db.Query(`
	SELECT id, user_id, camera_ids, time_range, messages, metadata, created_at, updated_at
	FROM chat_sessions
	WHERE user_id = ?
	ORDER BY updated_at DESC
	LIMIT ? OFFSET ?
	`, userID, limit, offset)
	if err != nil {
		return nil, fmt.Errorf("query sessions: %w", err)
	}
	defer rows.Close()

	var sessions []*chat.Session
	for rows.Next() {
		sess, err := d.scanSessionFromRows(rows)
		if err != nil {
			return nil, err
		}
		sessions = append(sessions, sess)
	}

	return sessions, nil
}

// Update 更新 Session.
func (d *ChatSessionDAO) Update(sess *chat.Session) error {
	cameraIDsJSON, _ := json.Marshal(sess.CameraIDs)
	timeRangeJSON, _ := json.Marshal(sess.TimeRange)
	messagesJSON, _ := json.Marshal(sess.Messages)
	metadataJSON, _ := json.Marshal(sess.Metadata)

	result, err := d.db.Exec(`
	UPDATE chat_sessions
	SET user_id = ?, camera_ids = ?, time_range = ?, messages = ?, metadata = ?, updated_at = ?
	WHERE id = ?
	`,
		sess.UserID,
		string(cameraIDsJSON),
		string(timeRangeJSON),
		string(messagesJSON),
		string(metadataJSON),
		time.Now().Unix(),
		sess.ID,
	)
	if err != nil {
		return fmt.Errorf("update session: %w", err)
	}

	rows, _ := result.RowsAffected()
	if rows == 0 {
		return fmt.Errorf("session not found: %s", sess.ID)
	}

	return nil
}

// Delete 删除 Session.
func (d *ChatSessionDAO) Delete(id string) error {
	result, err := d.db.Exec(`DELETE FROM chat_sessions WHERE id = ?`, id)
	if err != nil {
		return fmt.Errorf("delete session: %w", err)
	}

	rows, _ := result.RowsAffected()
	if rows == 0 {
		return fmt.Errorf("session not found: %s", id)
	}

	return nil
}

// DeleteByUser 删除用户的所有 Session.
func (d *ChatSessionDAO) DeleteByUser(userID string) (int64, error) {
	result, err := d.db.Exec(`DELETE FROM chat_sessions WHERE user_id = ?`, userID)
	if err != nil {
		return 0, fmt.Errorf("delete user sessions: %w", err)
	}

	return result.RowsAffected()
}

// Count 返回用户 Session 总数.
func (d *ChatSessionDAO) Count(userID string) (int, error) {
	var count int
	err := d.db.QueryRow(`SELECT COUNT(*) FROM chat_sessions WHERE user_id = ?`, userID).Scan(&count)
	if err != nil {
		return 0, fmt.Errorf("count sessions: %w", err)
	}
	return count, nil
}

// DeleteExpired 删除过期 Session.
func (d *ChatSessionDAO) DeleteExpired(ttl time.Duration) (int64, error) {
	cutoff := time.Now().Add(-ttl).Unix()
	result, err := d.db.Exec(`DELETE FROM chat_sessions WHERE updated_at < ?`, cutoff)
	if err != nil {
		return 0, fmt.Errorf("delete expired sessions: %w", err)
	}

	return result.RowsAffected()
}

// === 辅助方法 ===

// scanSession 扫描单行结果.
func (d *ChatSessionDAO) scanSession(row *sql.Row) (*chat.Session, error) {
	var id, userID string
	var cameraIDsStr, timeRangeStr, messagesStr, metadataStr string
	var createdAt, updatedAt int64

	err := row.Scan(&id, &userID, &cameraIDsStr, &timeRangeStr, &messagesStr, &metadataStr, &createdAt, &updatedAt)
	if err != nil {
		if err == sql.ErrNoRows {
			return nil, nil
		}
		return nil, fmt.Errorf("scan session: %w", err)
	}

	return d.parseSession(id, userID, cameraIDsStr, timeRangeStr, messagesStr, metadataStr, createdAt, updatedAt)
}

// scanSessionFromRows 扫描多行结果.
func (d *ChatSessionDAO) scanSessionFromRows(rows *sql.Rows) (*chat.Session, error) {
	var id, userID string
	var cameraIDsStr, timeRangeStr, messagesStr, metadataStr string
	var createdAt, updatedAt int64

	err := rows.Scan(&id, &userID, &cameraIDsStr, &timeRangeStr, &messagesStr, &metadataStr, &createdAt, &updatedAt)
	if err != nil {
		return nil, fmt.Errorf("scan session: %w", err)
	}

	return d.parseSession(id, userID, cameraIDsStr, timeRangeStr, messagesStr, metadataStr, createdAt, updatedAt)
}

// parseSession 解析 Session.
func (d *ChatSessionDAO) parseSession(
	id, userID string,
	cameraIDsStr, timeRangeStr, messagesStr, metadataStr string,
	createdAt, updatedAt int64,
) (*chat.Session, error) {
	sess := &chat.Session{
		ID:        id,
		UserID:    userID,
		CreatedAt: time.Unix(createdAt, 0).UTC(),
		UpdatedAt: time.Unix(updatedAt, 0).UTC(),
	}

	// 解析 camera_ids
	if cameraIDsStr != "" {
		if err := json.Unmarshal([]byte(cameraIDsStr), &sess.CameraIDs); err != nil {
			d.logger.Warn("parse camera_ids failed", "error", err)
		}
	}

	// 解析 time_range
	if timeRangeStr != "" {
		var tr chat.TimeRange
		if err := json.Unmarshal([]byte(timeRangeStr), &tr); err != nil {
			d.logger.Warn("parse time_range failed", "error", err)
		} else {
			sess.TimeRange = &tr
		}
	}

	// 解析 messages
	if messagesStr != "" {
		if err := json.Unmarshal([]byte(messagesStr), &sess.Messages); err != nil {
			d.logger.Warn("parse messages failed", "error", err)
		}
	}

	// 解析 metadata
	if metadataStr != "" {
		if err := json.Unmarshal([]byte(metadataStr), &sess.Metadata); err != nil {
			d.logger.Warn("parse metadata failed", "error", err)
		}
	}

	return sess, nil
}

// === 异步保存 (用于 ChatRouter) ===

// SaveAsync 异步保存 Session.
func (d *ChatSessionDAO) SaveAsync(ctx context.Context, sess *chat.Session, logger *slog.Logger) {
	go func() {
		if err := d.Upsert(sess); err != nil {
			if logger != nil {
				logger.Error("save session failed", "session_id", sess.ID, "error", err)
			}
		}
	}()
}

// Upsert 插入或更新 Session.
//
// ★★★ 原子性修复 (2026-10-30, G-19 配套) ★★★
//
//	★ 原实现的问题 (Update → Create 两步):
//	  两个并发调用同一个 session 时:
//	    1) 两者 Update 都返回 "session not found" (行不存在)
//	    2) 两者都走 Create
//	    3) 第二个撞 UNIQUE 约束 ⇒ "UNIQUE constraint failed: chat_sessions.id"
//	  ⇒ 并发下必然有请求失败.
//
//	★ 为什么这个竞态以前没暴露:
//	  以前 Upsert 只在 chat 路径末尾 (defer saveSession) 被调用, 时序上很少并发.
//	  G-19 修复后, **签票前**必须落库 session ⇒ 直调路径也调用 Upsert
//	  ⇒ 竞态被**激活** (实测 16 并发 ⇒ 1 个失败).
//
//	★ 修复: 用**单条 INSERT ... ON CONFLICT DO UPDATE** 实现真正的原子 upsert.
//
//	★ 为什么不用 "先 INSERT, 冲突再 UPDATE":
//	   那仍是两步, 只是把竞态换了个方向 (先写后改).
//	   单条语句由 SQLite 保证原子性 ⇒ 无 TOCTOU 窗口.
func (d *ChatSessionDAO) Upsert(sess *chat.Session) error {
	if sess == nil {
		return fmt.Errorf("upsert session: nil session")
	}
	cameraIDsJSON, _ := json.Marshal(sess.CameraIDs)
	timeRangeJSON, _ := json.Marshal(sess.TimeRange)
	messagesJSON, _ := json.Marshal(sess.Messages)
	metadataJSON, _ := json.Marshal(sess.Metadata)

	// ★ 单条语句: 插入或更新, 二选一, 由 SQLite 保证原子性.
	_, err := d.db.Exec(`
	INSERT INTO chat_sessions (id, user_id, camera_ids, time_range, messages, metadata, created_at, updated_at)
	VALUES (?, ?, ?, ?, ?, ?, ?, ?)
	ON CONFLICT(id) DO UPDATE SET
		user_id    = excluded.user_id,
		camera_ids = excluded.camera_ids,
		time_range = excluded.time_range,
		messages   = excluded.messages,
		metadata   = excluded.metadata,
		updated_at = excluded.updated_at
	`,
		sess.ID,
		sess.UserID,
		string(cameraIDsJSON),
		string(timeRangeJSON),
		string(messagesJSON),
		string(metadataJSON),
		sess.CreatedAt.Unix(),
		time.Now().Unix(),
	)
	if err != nil {
		return fmt.Errorf("upsert session: %w", err)
	}
	return nil
}
