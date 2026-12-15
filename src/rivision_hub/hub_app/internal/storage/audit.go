/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    audit.go
 * @Brief     :    Audit Log DAO - records all dangerous/sensitive operations
 *                  (post-execute waterfall). Aligned with DSH "audit" core.
 * @History   :
 *    2026-10-13 Initial: P1 audit log persistence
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

// AuditEntry 是 audit_log 表的字段.
type AuditEntry struct {
	ID         int64          `json:"id"`
	UserID     string         `json:"user_id"`
	Username   string         `json:"username,omitempty"`
	Action     string         `json:"action"`      // e.g. "manage_agents.disable", "manage_users.delete"
	TargetType string         `json:"target_type"` // "agent" | "user" | "camera" | "alert"
	TargetID   string         `json:"target_id,omitempty"`
	Args       map[string]any `json:"args,omitempty"`
	Result     string         `json:"result"` // "success" | "failure" | "blocked"
	ErrorMsg   string         `json:"error_msg,omitempty"`
	IPAddress  string         `json:"ip_address,omitempty"`
	UserAgent  string         `json:"user_agent,omitempty"`
	Timestamp  time.Time      `json:"timestamp"`
	Extra      map[string]any `json:"extra,omitempty"`
}

// AuditDAO 是 audit_log 表的 DAO.
type AuditDAO struct {
	db     *DB
	logger *slog.Logger
}

// NewAuditDAO 构造 AuditDAO.
func NewAuditDAO(db *DB, logger *slog.Logger) *AuditDAO {
	if logger == nil {
		logger = slog.Default()
	}
	return &AuditDAO{db: db, logger: logger}
}

// Init 创建 audit_log 表 (幂等).
func (d *AuditDAO) Init() error {
	if _, err := d.db.Exec(`
	CREATE TABLE IF NOT EXISTS audit_log (
		id          INTEGER PRIMARY KEY AUTOINCREMENT,
		user_id     TEXT NOT NULL,
		username    TEXT,
		action      TEXT NOT NULL,
		target_type TEXT,
		target_id   TEXT,
		args        TEXT,
		result      TEXT NOT NULL DEFAULT 'success',
		error_msg   TEXT,
		ip_address  TEXT,
		user_agent  TEXT,
		ts          INTEGER NOT NULL
	);
	`); err != nil {
		return fmt.Errorf("create audit_log table: %w", err)
	}

	indexes := []string{
		`CREATE INDEX IF NOT EXISTS idx_audit_user ON audit_log(user_id, ts)`,
		`CREATE INDEX IF NOT EXISTS idx_audit_action ON audit_log(action, ts)`,
		`CREATE INDEX IF NOT EXISTS idx_audit_target ON audit_log(target_type, target_id, ts)`,
		`CREATE INDEX IF NOT EXISTS idx_audit_ts ON audit_log(ts)`,
	}
	for _, idx := range indexes {
		if _, err := d.db.Exec(idx); err != nil {
			d.logger.Warn("create audit index failed", "error", err)
		}
	}

	d.logger.Info("audit_log table initialized")
	return nil
}

// Insert 写入一条审计日志.
func (d *AuditDAO) Insert(e *AuditEntry) error {
	if e.Timestamp.IsZero() {
		e.Timestamp = time.Now().UTC()
	}
	argsJSON, _ := json.Marshal(e.Args)
	_, err := d.db.Exec(`
	INSERT INTO audit_log (user_id, username, action, target_type, target_id, args, result, error_msg, ip_address, user_agent, ts)
	VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	`,
		e.UserID, e.Username, e.Action, e.TargetType, e.TargetID, argsJSON,
		e.Result, e.ErrorMsg, e.IPAddress, e.UserAgent, e.Timestamp.Unix(),
	)
	if err != nil {
		return fmt.Errorf("insert audit log: %w", err)
	}
	return nil
}

// ListByUser 列出某用户的审计日志.
func (d *AuditDAO) ListByUser(userID string, limit, offset int) ([]*AuditEntry, error) {
	rows, err := d.db.Query(`
	SELECT id, user_id, username, action, target_type, target_id, args, result, error_msg, ip_address, user_agent, ts
	FROM audit_log WHERE user_id = ? ORDER BY ts DESC LIMIT ? OFFSET ?
	`, userID, limit, offset)
	if err != nil {
		return nil, fmt.Errorf("list audit: %w", err)
	}
	defer rows.Close()
	return d.scanRows(rows)
}

// ListByAction 列出某 action 的审计日志.
func (d *AuditDAO) ListByAction(action string, limit, offset int) ([]*AuditEntry, error) {
	rows, err := d.db.Query(`
	SELECT id, user_id, username, action, target_type, target_id, args, result, error_msg, ip_address, user_agent, ts
	FROM audit_log WHERE action = ? ORDER BY ts DESC LIMIT ? OFFSET ?
	`, action, limit, offset)
	if err != nil {
		return nil, fmt.Errorf("list audit by action: %w", err)
	}
	defer rows.Close()
	return d.scanRows(rows)
}

// ListAll 列出所有审计日志 (admin only).
func (d *AuditDAO) ListAll(limit, offset int) ([]*AuditEntry, error) {
	rows, err := d.db.Query(`
	SELECT id, user_id, username, action, target_type, target_id, args, result, error_msg, ip_address, user_agent, ts
	FROM audit_log ORDER BY ts DESC LIMIT ? OFFSET ?
	`, limit, offset)
	if err != nil {
		return nil, fmt.Errorf("list all audit: %w", err)
	}
	defer rows.Close()
	return d.scanRows(rows)
}

// CountByUser 统计某用户的审计日志条数.
func (d *AuditDAO) CountByUser(userID string) (int, error) {
	var n int
	err := d.db.QueryRow(`SELECT COUNT(*) FROM audit_log WHERE user_id = ?`, userID).Scan(&n)
	return n, err
}

// DeleteExpired 删除超过 retentionDays 天的旧日志.
func (d *AuditDAO) DeleteExpired(retentionDays int) (int64, error) {
	cutoff := time.Now().AddDate(0, 0, -retentionDays).Unix()
	result, err := d.db.Exec(`DELETE FROM audit_log WHERE ts < ?`, cutoff)
	if err != nil {
		return 0, err
	}
	return result.RowsAffected()
}

// scanRows 扫描多行结果.
func (d *AuditDAO) scanRows(rows *sql.Rows) ([]*AuditEntry, error) {
	var entries []*AuditEntry
	for rows.Next() {
		e := &AuditEntry{}
		var argsJSON, errMsg, ip, ua, username sql.NullString
		var targetType, targetID sql.NullString
		var tsUnix int64
		err := rows.Scan(&e.ID, &e.UserID, &username, &e.Action, &targetType, &targetID,
			&argsJSON, &e.Result, &errMsg, &ip, &ua, &tsUnix)
		if err != nil {
			return nil, err
		}
		e.Username = username.String
		e.TargetType = targetType.String
		e.TargetID = targetID.String
		e.ErrorMsg = errMsg.String
		e.IPAddress = ip.String
		e.UserAgent = ua.String
		e.Timestamp = time.Unix(tsUnix, 0).UTC()
		if argsJSON.Valid && argsJSON.String != "" {
			_ = json.Unmarshal([]byte(argsJSON.String), &e.Args)
		}
		entries = append(entries, e)
	}
	return entries, nil
}

// InsertAsync 异步写入审计日志 (用于 hot path).
func (d *AuditDAO) InsertAsync(ctx context.Context, e *AuditEntry) {
	go func() {
		if err := d.Insert(e); err != nil {
			d.logger.Error("async audit insert failed", "error", err, "action", e.Action)
		}
	}()
}

// Record implements the chat.AuditRecorder interface.
// Translates a chat.AuditEntry to the storage AuditEntry and persists it.
func (d *AuditDAO) Record(entry *chat.AuditEntry) error {
	if entry == nil {
		return nil
	}
	storageEntry := &AuditEntry{
		UserID:     entry.UserID,
		Action:     entry.Action,
		TargetType: entry.TargetType,
		TargetID:   entry.TargetID,
		Args:       entry.Args,
		Result:     entry.Result,
		Timestamp:  entry.Ts,
	}
	if storageEntry.Timestamp.IsZero() {
		storageEntry.Timestamp = time.Now().UTC()
	}
	return d.Insert(storageEntry)
}
