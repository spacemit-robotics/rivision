/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    smart_tip.go
 * @Brief     :    SmartTip storage DAO over SQLite.
 *                  P1 (2026-10-21): 把 smart_tip 从内存 ring buffer 升级为持久化,
 *                  解决 hub 重启后 tips 全丢的问题.
 * @History   :
 *    2026-10-21 Initial implementation for P1 tips persistence
 *------------------------------------------------------------------------------
 */

package storage

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"log/slog"
	"time"
)

// SmartTipRecord 持久化的智能提示 (表 smart_tips).
//
// 设计要点: **内容全局 + 状态 per-user**.
//   - smart_tips: tip 本身 (告警是全局事件, 所有用户看到同一条)
//   - smart_tip_states: 每个用户对每条 tip 的消费状态 (已读/已处理/忽略)
//
// 为什么不用单表存 status:
//
//	单表的话, A 用户点了"已读"会把 status 改成 read, B 用户就再也看不到这条
//	告警了 —— 落库后这会从"内存临时现象"升级为"永久数据 bug".
//	分表后 status 是 (tip_id, user_id) 维度的, 互不干扰.
type SmartTipRecord struct {
	ID            string                 `json:"id"`
	Type          string                 `json:"type"`
	Level         string                 `json:"level"`
	Title         string                 `json:"title"`
	Body          string                 `json:"body"`
	Payload       map[string]interface{} `json:"payload"`
	Source        string                 `json:"source"`
	ActionURL     string                 `json:"action_url"`
	ActionQuery   string                 `json:"action_query"`
	ActionContext string                 `json:"action_context"`
	CreatedAt     int64                  `json:"created_at"`
}

// SmartTipState 某个用户对某条 tip 的消费状态 (表 smart_tip_states).
type SmartTipState struct {
	TipID   string `json:"tip_id"`
	UserID  string `json:"user_id"`
	Status  string `json:"status"` // unread / read / acted / dismissed
	ReadAt  int64  `json:"read_at"`
	ActedAt int64  `json:"acted_at"`
}

// SmartTipDAO 负责 smart_tips + smart_tip_states 两张表.
type SmartTipDAO struct {
	db     *DB
	logger *slog.Logger
}

// NewSmartTipDAO constructs a SmartTipDAO.
func NewSmartTipDAO(db *DB, logger *slog.Logger) *SmartTipDAO {
	if logger == nil {
		logger = slog.Default()
	}
	return &SmartTipDAO{db: db, logger: logger}
}

// Init 建表 (幂等).
func (d *SmartTipDAO) Init() error {
	if _, err := d.db.Exec(`
	CREATE TABLE IF NOT EXISTS smart_tips (
		id             TEXT PRIMARY KEY,
		type           TEXT NOT NULL DEFAULT 'system',
		level          TEXT NOT NULL DEFAULT 'info',
		title          TEXT NOT NULL DEFAULT '',
		body           TEXT NOT NULL DEFAULT '',
		payload        TEXT DEFAULT '{}',
		source         TEXT NOT NULL DEFAULT '',
		action_url     TEXT NOT NULL DEFAULT '',
		action_query   TEXT NOT NULL DEFAULT '',
		action_context TEXT NOT NULL DEFAULT '',
		created_at     INTEGER NOT NULL
	);
	`); err != nil {
		return fmt.Errorf("create smart_tips table: %w", err)
	}

	if _, err := d.db.Exec(`
	CREATE TABLE IF NOT EXISTS smart_tip_states (
		tip_id   TEXT NOT NULL,
		user_id  TEXT NOT NULL,
		status   TEXT NOT NULL DEFAULT 'unread',
		read_at  INTEGER NOT NULL DEFAULT 0,
		acted_at INTEGER NOT NULL DEFAULT 0,
		PRIMARY KEY (tip_id, user_id)
	);
	`); err != nil {
		return fmt.Errorf("create smart_tip_states table: %w", err)
	}

	// 索引: 按创建时间倒序拉历史 (PULL 模式主查询路径)
	if _, err := d.db.Exec(`CREATE INDEX IF NOT EXISTS idx_smart_tips_created ON smart_tips(created_at DESC)`); err != nil {
		d.logger.Warn("create index idx_smart_tips_created failed", "error", err)
	}
	// 索引: 按 user_id 查该用户的所有状态
	if _, err := d.db.Exec(`CREATE INDEX IF NOT EXISTS idx_smart_tip_states_user ON smart_tip_states(user_id)`); err != nil {
		d.logger.Warn("create index idx_smart_tip_states_user failed", "error", err)
	}

	d.logger.Info("smart_tips tables initialized")
	return nil
}

// Save 插入或更新一条 tip (幂等, 同 ID 覆盖).
func (d *SmartTipDAO) Save(tip *SmartTipRecord) error {
	if tip == nil {
		return fmt.Errorf("save smart tip: nil record")
	}
	payload := "{}"
	if len(tip.Payload) > 0 {
		b, err := json.Marshal(tip.Payload)
		if err != nil {
			return fmt.Errorf("marshal smart tip payload: %w", err)
		}
		payload = string(b)
	}
	_, err := d.db.Exec(`
	INSERT INTO smart_tips (id, type, level, title, body, payload, source,
	                        action_url, action_query, action_context, created_at)
	VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	ON CONFLICT(id) DO UPDATE SET
		type           = excluded.type,
		level          = excluded.level,
		title          = excluded.title,
		body           = excluded.body,
		payload        = excluded.payload,
		source         = excluded.source,
		action_url     = excluded.action_url,
		action_query   = excluded.action_query,
		action_context = excluded.action_context
	`, tip.ID, tip.Type, tip.Level, tip.Title, tip.Body, payload, tip.Source,
		tip.ActionURL, tip.ActionQuery, tip.ActionContext, tip.CreatedAt)
	if err != nil {
		return fmt.Errorf("upsert smart tip: %w", err)
	}
	return nil
}

// ListWithStatus 拉取 tip 列表 + 每个 tip 对该用户的状态.
//
// tip 内容是全局的, 状态是 per-user 的 —— 用 LEFT JOIN 一次查完.
// unreadOnly 只保留"该用户尚未消费"的 tip (状态表里无记录, 或 status='unread').
// limit/offset 用于分页 (前端 loadMore).
func (d *SmartTipDAO) ListWithStatus(userID string, unreadOnly bool, limit, offset int) ([]*SmartTipRecord, map[string]string, error) {
	query := `
	SELECT t.id, t.type, t.level, t.title, t.body, t.payload, t.source,
	       t.action_url, t.action_query, t.action_context, t.created_at,
	       COALESCE(s.status, 'unread')
	FROM smart_tips t
	LEFT JOIN smart_tip_states s ON s.tip_id = t.id AND s.user_id = ?
	`
	args := []interface{}{userID}
	if unreadOnly {
		query += ` WHERE COALESCE(s.status, 'unread') = 'unread'`
	}
	query += ` ORDER BY t.created_at DESC LIMIT ? OFFSET ?`
	args = append(args, limit, offset)

	rows, err := d.db.Query(query, args...)
	if err != nil {
		return nil, nil, fmt.Errorf("list smart tips with status: %w", err)
	}
	defer rows.Close()

	out := make([]*SmartTipRecord, 0, limit)
	statuses := make(map[string]string)
	for rows.Next() {
		rec, status, err := d.scanTip(rows)
		if err != nil {
			return nil, nil, err
		}
		out = append(out, rec)
		statuses[rec.ID] = status
	}
	return out, statuses, rows.Err()
}

// scanTip 扫一行 smart_tips (含 join 出的 status 列).
func (d *SmartTipDAO) scanTip(scanner interface{ Scan(...interface{}) error }) (*SmartTipRecord, string, error) {
	var rec SmartTipRecord
	var payloadJSON string
	var status string

	err := scanner.Scan(
		&rec.ID, &rec.Type, &rec.Level, &rec.Title, &rec.Body, &payloadJSON,
		&rec.Source, &rec.ActionURL, &rec.ActionQuery, &rec.ActionContext,
		&rec.CreatedAt, &status,
	)
	if err != nil {
		return nil, "", err
	}
	if payloadJSON != "" {
		_ = json.Unmarshal([]byte(payloadJSON), &rec.Payload)
	}
	if rec.Payload == nil {
		rec.Payload = make(map[string]interface{})
	}
	return &rec, status, nil
}

// Count 统计符合条件的 tip 数量 (供前端 hasMore 判断).
func (d *SmartTipDAO) Count(userID string, unreadOnly bool) (int, error) {
	query := `
	SELECT COUNT(*) FROM smart_tips t
	LEFT JOIN smart_tip_states s ON s.tip_id = t.id AND s.user_id = ?
	`
	args := []interface{}{userID}
	if unreadOnly {
		query += ` WHERE COALESCE(s.status, 'unread') = 'unread'`
	}
	var n int
	if err := d.db.QueryRow(query, args...).Scan(&n); err != nil {
		return 0, fmt.Errorf("count smart tips: %w", err)
	}
	return n, nil
}

// SetState 设置某用户对某条 tip 的状态.
//
// 时间戳语义与内存版 tipsStore.updateStatus 保持一致:
//   - status='read'      → 首次设置时写 read_at
//   - status='acted'     → 首次设置时写 acted_at
//   - status='dismissed' → read_at 也写 (关闭也算"已看到")
func (d *SmartTipDAO) SetState(tipID, userID, status string) error {
	now := time.Now().Unix()
	_, err := d.db.Exec(`
	INSERT INTO smart_tip_states (tip_id, user_id, status, read_at, acted_at)
	VALUES (?, ?, ?, ?, ?)
	ON CONFLICT(tip_id, user_id) DO UPDATE SET
		status = excluded.status,
		read_at = CASE
			WHEN excluded.status IN ('read', 'dismissed') AND smart_tip_states.read_at = 0
			THEN excluded.read_at ELSE smart_tip_states.read_at END,
		acted_at = CASE
			WHEN excluded.status = 'acted' AND smart_tip_states.acted_at = 0
			THEN excluded.acted_at ELSE smart_tip_states.acted_at END
	`, tipID, userID, status, now, now)
	if err != nil {
		return fmt.Errorf("set smart tip state: %w", err)
	}
	return nil
}

// GetState 读取某用户对某条 tip 的状态, 不存在时返回 "unread".
func (d *SmartTipDAO) GetState(tipID, userID string) (string, error) {
	var status string
	err := d.db.QueryRow(
		`SELECT status FROM smart_tip_states WHERE tip_id = ? AND user_id = ?`,
		tipID, userID).Scan(&status)
	if err == sql.ErrNoRows {
		return "unread", nil
	}
	if err != nil {
		return "", fmt.Errorf("get smart tip state: %w", err)
	}
	return status, nil
}

// DeleteOlderThan 删除早于 cutoff 的 tip 及其状态 (定期清理, 防止无限增长).
func (d *SmartTipDAO) DeleteOlderThan(cutoff int64) (int64, error) {
	res, err := d.db.Exec(`DELETE FROM smart_tip_states WHERE tip_id IN (SELECT id FROM smart_tips WHERE created_at < ?)`, cutoff)
	if err != nil {
		return 0, fmt.Errorf("delete old smart tip states: %w", err)
	}
	statesDeleted, _ := res.RowsAffected()

	res2, err := d.db.Exec(`DELETE FROM smart_tips WHERE created_at < ?`, cutoff)
	if err != nil {
		return statesDeleted, fmt.Errorf("delete old smart tips: %w", err)
	}
	tipsDeleted, _ := res2.RowsAffected()
	return tipsDeleted, nil
}
