/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    alert.go
 * @Brief     :    Alert storage access object over SQLite.
 * @History   :
 *    2026-09-01 P0-FIX: 加 alarm_id 字段支持 upsert
 *------------------------------------------------------------------------------
 */

package storage

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"time"
)

// Alert represents an alert in the system
type Alert struct {
	ID         string                 `json:"id"`
	AlarmID    string                 `json:"alarm_id"` // vision-taskd 业务幂等键，用于 upsert
	Type       string                 `json:"type"`
	Level      string                 `json:"level"`
	Status     string                 `json:"status"`
	Title      string                 `json:"title"`
	Message    string                 `json:"message"`
	CameraID   string                 `json:"camera_id"`
	NodeID     string                 `json:"node_id"`
	RuleID     string                 `json:"rule_id"`
	Thumbnail  string                 `json:"thumbnail"`
	Metadata   map[string]interface{} `json:"metadata"`
	Timestamp  int64                  `json:"timestamp"`
	AckedBy   string                 `json:"acked_by"`
	AckedAt   int64                  `json:"acked_at"`
	ResolvedBy string                `json:"resolved_by"`
	ResolvedAt int64                 `json:"resolved_at"`
	Resolution string               `json:"resolution"`
	CreatedAt  int64                  `json:"created_at"`
}

// AlertStats represents alert statistics
type AlertStats struct {
	Total     int            `json:"total"`
	Unresolved int            `json:"unresolved"`
	Today     int            `json:"today"`
	ByLevel   map[string]int `json:"by_level"`
	ByStatus  map[string]int `json:"by_status"`
}

// AlertTrend represents alert trend data
type AlertTrend struct {
	Date  string `json:"date"`
	Count int    `json:"count"`
	Level string `json:"level"`
}

// AlertDAO handles alert database operations
type AlertDAO struct {
	db *DB
}

// NewAlertDAO creates a new AlertDAO
func NewAlertDAO(db *DB) *AlertDAO {
	return &AlertDAO{db: db}
}

// Init creates the alerts table
func (d *AlertDAO) Init() error {
	_, err := d.db.Exec(`
		CREATE TABLE IF NOT EXISTS alerts (
			id TEXT PRIMARY KEY,
			alarm_id TEXT,
			type TEXT NOT NULL,
			level TEXT DEFAULT 'info',
			status TEXT DEFAULT 'pending',
			title TEXT NOT NULL,
			message TEXT,
			camera_id TEXT,
			node_id TEXT,
			rule_id TEXT,
			thumbnail TEXT,
			metadata TEXT DEFAULT '{}',
			timestamp INTEGER NOT NULL,
			acked_by TEXT,
			acked_at INTEGER DEFAULT 0,
			resolved_by TEXT,
			resolved_at INTEGER DEFAULT 0,
			resolution TEXT,
			created_at INTEGER NOT NULL
		)`)
	if err != nil {
		return fmt.Errorf("create alerts table: %w", err)
	}

	// P0-FIX: 迁移已存在的表（已有表无 alarm_id 列）
	d.db.Exec(`ALTER TABLE alerts ADD COLUMN alarm_id TEXT`)

	_, err = d.db.Exec(`CREATE INDEX IF NOT EXISTS idx_alerts_status ON alerts(status)`)
	_, err = d.db.Exec(`CREATE INDEX IF NOT EXISTS idx_alerts_camera ON alerts(camera_id)`)
	_, err = d.db.Exec(`CREATE INDEX IF NOT EXISTS idx_alerts_timestamp ON alerts(timestamp)`)
	_, err = d.db.Exec(`CREATE INDEX IF NOT EXISTS idx_alerts_level ON alerts(level)`)
	_, err = d.db.Exec(`CREATE INDEX IF NOT EXISTS idx_alerts_cam_level_time ON alerts(camera_id, level, timestamp DESC)`)
	// P0-FIX: 按 alarm_id 快速查询（用于 upsert 存在性判断）
	_, _ = d.db.Exec(`CREATE INDEX IF NOT EXISTS idx_alerts_alarm_id ON alerts(alarm_id)`)

	// P1-FIX: alarm_id UNIQUE 约束（防止同一告警重复插入）
	//   vision-taskd 重发 / reconnect 重放 / worker 重启 可能导致同一 alarm_id 的告警重复上报。
	//   有 UNIQUE 约束后，即使 UpsertByAlarmID 的 SELECT→INSERT 两步之间有并发，
	//   也不会产生重复记录。SQLite 允许多个 NULL alarm_id（不强制唯一性）。
	_, _ = d.db.Exec(`CREATE UNIQUE INDEX IF NOT EXISTS idx_alerts_alarm_id_unique ON alerts(alarm_id)`)

	return nil
}

func (d *AlertDAO) scanAlert(scanner interface{ Scan(...interface{}) error }) (*Alert, error) {
	var a Alert
	var metadataJSON sql.NullString
	// P0-FIX (2026-09-03, bug #alerts-list-NULL-scan):
	//   alerts 表中以下 TEXT 列允许 NULL：
	//     alarm_id, message, camera_id, node_id, rule_id, thumbnail, metadata,
	//     acked_by, resolved_by, resolution
	//   原代码全部用 string 接收, NULL 会导致 Scan 失败, 整个 List 查询 500.
	//   修复: 全部改用 sql.NullString, 之后转换到 string 字段.
	var alarmID, msg, cameraID, nodeID, ruleID, thumbnail, ackedBy, resolvedBy, resolution sql.NullString
	var title string
	err := scanner.Scan(
		&a.ID, &alarmID, &a.Type, &a.Level, &a.Status, &title, &msg,
		&cameraID, &nodeID, &ruleID, &thumbnail, &metadataJSON,
		&a.Timestamp, &ackedBy, &a.AckedAt, &resolvedBy, &a.ResolvedAt, &resolution, &a.CreatedAt,
	)
	if err != nil {
		return nil, err
	}
	// 转换 NULL 字符串
	a.AlarmID = alarmID.String
	a.Title = title
	a.Message = msg.String
	a.CameraID = cameraID.String
	a.NodeID = nodeID.String
	a.RuleID = ruleID.String
	a.Thumbnail = thumbnail.String
	a.AckedBy = ackedBy.String
	a.ResolvedBy = resolvedBy.String
	a.Resolution = resolution.String
	// 处理 metadata JSON
	if metadataJSON.Valid && metadataJSON.String != "" {
		_ = json.Unmarshal([]byte(metadataJSON.String), &a.Metadata)
	} else {
		a.Metadata = make(map[string]interface{})
	}
	return &a, nil
}

// List returns alerts with filtering
func (d *AlertDAO) List(status, level, cameraID, keyword string, limit, offset int, timeStart, timeEnd int64) ([]*Alert, int, error) {
	query := "SELECT id, alarm_id, type, level, status, title, message, camera_id, node_id, rule_id, thumbnail, metadata, timestamp, acked_by, acked_at, resolved_by, resolved_at, resolution, created_at FROM alerts WHERE 1=1"
	countQuery := "SELECT COUNT(*) FROM alerts WHERE 1=1"
	args := []interface{}{}

	if status != "" {
		query += " AND status = ?"
		countQuery += " AND status = ?"
		args = append(args, status)
	}
	if level != "" {
		query += " AND level = ?"
		countQuery += " AND level = ?"
		args = append(args, level)
	}
	if cameraID != "" {
		query += " AND camera_id = ?"
		countQuery += " AND camera_id = ?"
		args = append(args, cameraID)
	}
	if keyword != "" {
		query += " AND (title LIKE ? OR message LIKE ?)"
		countQuery += " AND (title LIKE ? OR message LIKE ?)"
		args = append(args, "%"+keyword+"%", "%"+keyword+"%")
	}
	if timeStart > 0 {
		query += " AND timestamp >= ?"
		countQuery += " AND timestamp >= ?"
		args = append(args, timeStart)
	}
	if timeEnd > 0 {
		query += " AND timestamp <= ?"
		countQuery += " AND timestamp <= ?"
		args = append(args, timeEnd)
	}

	var total int
	if err := d.db.QueryRow(countQuery, args...).Scan(&total); err != nil {
		return nil, 0, err
	}

	query += " ORDER BY timestamp DESC LIMIT ? OFFSET ?"
	args = append(args, limit, offset)

	rows, err := d.db.Query(query, args...)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()

	var alerts []*Alert
	for rows.Next() {
		a, err := d.scanAlert(rows)
		if err != nil {
			return nil, 0, err
		}
		alerts = append(alerts, a)
	}

	return alerts, total, nil
}

// Get returns an alert by ID
func (d *AlertDAO) Get(id string) (*Alert, error) {
	row := d.db.QueryRow("SELECT id, alarm_id, type, level, status, title, message, camera_id, node_id, rule_id, thumbnail, metadata, timestamp, acked_by, acked_at, resolved_by, resolved_at, resolution, created_at FROM alerts WHERE id = ?", id)
	a, err := d.scanAlert(row)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	return a, err
}

// Create creates a new alert
func (d *AlertDAO) Create(a *Alert) error {
	now := time.Now().Unix()
	a.CreatedAt = now
	if a.Timestamp == 0 {
		a.Timestamp = now
	}
	if a.Metadata == nil {
		a.Metadata = make(map[string]interface{})
	}
	metadataJSON, _ := json.Marshal(a.Metadata)

	_, err := d.db.Exec(`
		INSERT INTO alerts (id, alarm_id, type, level, status, title, message, camera_id, node_id, rule_id, thumbnail, metadata, timestamp, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		a.ID, a.AlarmID, a.Type, a.Level, a.Status, a.Title, a.Message, a.CameraID, a.NodeID, a.RuleID, a.Thumbnail, string(metadataJSON), a.Timestamp, a.CreatedAt)
	return err
}

// P0-FIX: UpsertByAlarmID - 按 alarm_id 存在则更新（message/status），不存在则创建
// 复用已有 record 的 id（避免新 uuid 导致前端出现两条告警卡片）
func (d *AlertDAO) UpsertByAlarmID(a *Alert) error {
	now := time.Now().Unix()
	a.CreatedAt = now
	if a.Timestamp == 0 {
		a.Timestamp = now
	}
	if a.Metadata == nil {
		a.Metadata = make(map[string]interface{})
	}
	metadataJSON, _ := json.Marshal(a.Metadata)

	// 先按 alarm_id 查找已有记录
	var existingID string
	err := d.db.QueryRow("SELECT id FROM alerts WHERE alarm_id = ?", a.AlarmID).Scan(&existingID)
	if err == sql.ErrNoRows {
		// 不存在 → 新建
		return d.Create(a)
	}
	if err != nil {
		return fmt.Errorf("upsert check: %w", err)
	}

// P1-FIX (2026-09-07, bug #vlm-desc-overwritten):
//   VLM 队列满时, alarm.enriched 会带 status=dropped 且 message="" 上报.
//   如果之前有一次 VLM completed 的报告 (message 有值), drop 的空 message 不应覆盖已有描述.
//   修复: 仅当新 message 非空时才覆盖.
//
//   vision-taskd alarm_id 唯一, 不会有两个不同的 completed alarm_id.
//   因此 "仅新 message 非空时覆盖" 不会丢失有效信息.
	_, err = d.db.Exec(`
		UPDATE alerts SET
			type=?, level=?, status=?, title=?,
			camera_id=?, node_id=?, rule_id=?, thumbnail=?,
			metadata=?, timestamp=?
		WHERE alarm_id=?`,
		a.Type, a.Level, a.Status, a.Title,
		a.CameraID, a.NodeID, a.RuleID, a.Thumbnail,
		string(metadataJSON), a.Timestamp,
		a.AlarmID)
	if err != nil {
		return fmt.Errorf("upsert update: %w", err)
	}
	// message 单独更新: 仅当新 message 非空时才覆盖, 保留已有描述.
	if a.Message != "" {
		_, _ = d.db.Exec(`UPDATE alerts SET message=? WHERE alarm_id=?`, a.Message, a.AlarmID)
	}
	a.ID = existingID // 回填 id，供调用方获知最终 id
	return nil
}

// Acknowledge acknowledges an alert
func (d *AlertDAO) Acknowledge(id, ackedBy, comment string) error {
	_, err := d.db.Exec("UPDATE alerts SET status='acknowledged', acked_by=?, acked_at=? WHERE id=?", ackedBy, time.Now().Unix(), id)
	return err
}

// Resolve resolves an alert
func (d *AlertDAO) Resolve(id, resolvedBy, resolution string) error {
	_, err := d.db.Exec("UPDATE alerts SET status='resolved', resolved_by=?, resolved_at=?, resolution=? WHERE id=?", resolvedBy, time.Now().Unix(), resolution, id)
	return err
}

// Delete deletes an alert
func (d *AlertDAO) Delete(id string) error {
	_, err := d.db.Exec("DELETE FROM alerts WHERE id=?", id)
	return err
}

// GetStats returns alert statistics
func (d *AlertDAO) GetStats() (*AlertStats, error) {
	stats := &AlertStats{
		ByLevel:  make(map[string]int),
		ByStatus: make(map[string]int),
	}

	d.db.QueryRow("SELECT COUNT(*) FROM alerts").Scan(&stats.Total)
	d.db.QueryRow("SELECT COUNT(*) FROM alerts WHERE status != 'resolved'").Scan(&stats.Unresolved)

	today := time.Now().Truncate(24 * time.Hour).Unix()
	d.db.QueryRow("SELECT COUNT(*) FROM alerts WHERE timestamp >= ?", today).Scan(&stats.Today)

	rows, _ := d.db.Query("SELECT level, COUNT(*) FROM alerts GROUP BY level")
	for rows.Next() {
		var level string
		var count int
		rows.Scan(&level, &count)
		stats.ByLevel[level] = count
	}
	rows.Close()

	rows, _ = d.db.Query("SELECT status, COUNT(*) FROM alerts GROUP BY status")
	for rows.Next() {
		var status string
		var count int
		rows.Scan(&status, &count)
		stats.ByStatus[status] = count
	}
	rows.Close()

	return stats, nil
}

// GetTrend returns alert trend data
func (d *AlertDAO) GetTrend(days int) ([]AlertTrend, error) {
	startDate := time.Now().AddDate(0, 0, -days).Truncate(24 * time.Hour)

	rows, err := d.db.Query(`
		SELECT date(timestamp, 'unixepoch') as date, COUNT(*) as count
		FROM alerts
		WHERE timestamp >= ?
		GROUP BY date
		ORDER BY date`, startDate.Unix())
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var trends []AlertTrend
	for rows.Next() {
		var t AlertTrend
		rows.Scan(&t.Date, &t.Count)
		trends = append(trends, t)
	}

	return trends, nil
}

// BatchAcknowledge acknowledges multiple alerts
func (d *AlertDAO) BatchAcknowledge(ids []string, ackedBy string) error {
	if len(ids) == 0 {
		return nil
	}
	placeholders := ""
	args := []interface{}{ackedBy, time.Now().Unix()}
	for i, id := range ids {
		if i > 0 {
			placeholders += ","
		}
		placeholders += "?"
		args = append(args, id)
	}
	_, err := d.db.Exec(fmt.Sprintf("UPDATE alerts SET status='acknowledged', acked_by=?, acked_at=? WHERE id IN (%s)", placeholders), args...)
	return err
}

// GetVideoInfo returns video clip info for an alert
func (d *AlertDAO) GetVideoInfo(id string) (map[string]interface{}, error) {
	a, err := d.Get(id)
	if err != nil || a == nil {
		return nil, err
	}

	clipStart := a.Timestamp - 10
	clipEnd := a.Timestamp + 30

	return map[string]interface{}{
		"alert_id":    a.ID,
		"camera_id":   a.CameraID,
		"clip_start":  clipStart,
		"clip_end":    clipEnd,
		"preview_url": fmt.Sprintf("/api/v1/alerts/%s/video/preview", a.ID),
	}, nil
}
