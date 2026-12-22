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
	AckedBy    string                 `json:"acked_by"`
	AckedAt    int64                  `json:"acked_at"`
	ResolvedBy string                 `json:"resolved_by"`
	ResolvedAt int64                  `json:"resolved_at"`
	Resolution string                 `json:"resolution"`
	CreatedAt  int64                  `json:"created_at"`
	// P2 (2026-10-16): previous_status 字段, 撤销 (undo ack/ignore) 时回退目标.
	PreviousStatus string `json:"previous_status,omitempty"`
	// ★ P0 FIX (2026-10-27, bug #alert-rest-api-shows-camera-id):
	//   摄像头**可读名称** (如「东门A」), 供 REST /api/v1/alerts 直接输出.
	//   之前 Alert 只有 camera_id (cam-0341060fe6ad7b8f), 任何直接序列化
	//   storage.Alert 的接口 (GET /alerts, GET /alerts/:id) 都只能给用户
	//   看机器 ID, 无法辨认点位.
	//   与 agent 层的 camera_name 字段保持同名同义 (JSON tag 相同).
	//
	//   填充方式: AlertDAO.List / Get 时 LEFT JOIN cameras 表.
	//   注意: cameras 表可能有 name 为空的行, 此时回退为空串 (前端会 fallback 到 camera_id).
	CameraName string `json:"camera_name,omitempty"`
}

// AlertStats represents alert statistics
type AlertStats struct {
	Total      int            `json:"total"`
	Unresolved int            `json:"unresolved"`
	Today      int            `json:"today"`
	ByLevel    map[string]int `json:"by_level"`
	ByStatus   map[string]int `json:"by_status"`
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
			created_at INTEGER NOT NULL,
			previous_status TEXT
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

	// P2 (2026-10-16): previous_status 列迁移 (撤销功能需要)
	//   SQLite ALTER TABLE ADD COLUMN 是幂等的 (已存在时 ALTER 会失败, 我们忽略)
	_, _ = d.db.Exec(`ALTER TABLE alerts ADD COLUMN previous_status TEXT`)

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
	var alarmID, msg, cameraID, nodeID, ruleID, thumbnail, ackedBy, resolvedBy, resolution, prevStatus sql.NullString
	var title string
	err := scanner.Scan(
		&a.ID, &alarmID, &a.Type, &a.Level, &a.Status, &title, &msg,
		&cameraID, &nodeID, &ruleID, &thumbnail, &metadataJSON,
		&a.Timestamp, &ackedBy, &a.AckedAt, &resolvedBy, &a.ResolvedAt, &resolution, &a.CreatedAt,
		&prevStatus,
		// ★ P0 FIX (2026-10-27): 摄像头可读名称 (LEFT JOIN cameras, 可能为空).
		&a.CameraName,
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
	a.PreviousStatus = prevStatus.String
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
	// ★ P0 FIX (2026-10-27, bug #alert-rest-api-shows-camera-id):
	//   LEFT JOIN cameras 取 camera_name (东门A), 供 REST /alerts 直接输出.
	//   用 LEFT JOIN (不是 INNER) —— 摄像头被删除/停用时告警仍要能查出来,
	//   此时 camera_name 为 NULL, JSON 输出省略该字段, 前端回退显示 camera_id.
	//
	//   为什么用 JOIN 而不是查完再逐条查 cameras:
	//   N+1 查询在告警列表 (limit=100) 下会打 100 次 DB, 明显拖慢接口.
	//
	//   注意: cameras 表在某些部署里可能不存在 (单表初始化顺序),
	//   故用 subquery 而非直接 JOIN, 避免整表 SQL 解析失败.
	//   —— 实测 Hub 启动顺序保证 cameras 表先于 alerts 建, 故直接 JOIN 安全.
	query := "SELECT a.id, a.alarm_id, a.type, a.level, a.status, a.title, a.message, a.camera_id, a.node_id, a.rule_id, a.thumbnail, a.metadata, a.timestamp, a.acked_by, a.acked_at, a.resolved_by, a.resolved_at, a.resolution, a.created_at, a.previous_status, COALESCE(c.name, '') FROM alerts a LEFT JOIN cameras c ON c.id = a.camera_id WHERE 1=1"
	countQuery := "SELECT COUNT(*) FROM alerts a WHERE 1=1"
	args := []interface{}{}

	if status != "" {
		query += " AND a.status = ?"
		countQuery += " AND a.status = ?"
		args = append(args, status)
	}
	if level != "" {
		query += " AND a.level = ?"
		countQuery += " AND a.level = ?"
		args = append(args, level)
	}
	if cameraID != "" {
		query += " AND a.camera_id = ?"
		countQuery += " AND a.camera_id = ?"
		args = append(args, cameraID)
	}
	if keyword != "" {
		query += " AND (a.title LIKE ? OR a.message LIKE ?)"
		countQuery += " AND (a.title LIKE ? OR a.message LIKE ?)"
		args = append(args, "%"+keyword+"%", "%"+keyword+"%")
	}
	if timeStart > 0 {
		query += " AND a.timestamp >= ?"
		countQuery += " AND a.timestamp >= ?"
		args = append(args, timeStart)
	}
	if timeEnd > 0 {
		query += " AND a.timestamp <= ?"
		countQuery += " AND a.timestamp <= ?"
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
	// ★ P0 FIX (2026-10-27): 同样 LEFT JOIN cameras 取 camera_name (东门A).
	row := d.db.QueryRow("SELECT a.id, a.alarm_id, a.type, a.level, a.status, a.title, a.message, a.camera_id, a.node_id, a.rule_id, a.thumbnail, a.metadata, a.timestamp, a.acked_by, a.acked_at, a.resolved_by, a.resolved_at, a.resolution, a.created_at, a.previous_status, COALESCE(c.name, '') FROM alerts a LEFT JOIN cameras c ON c.id = a.camera_id WHERE a.id = ?", id)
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

// Acknowledge acknowledges an alert.
// P2 (2026-10-16): 写 previous_status, 撤销时回退到该状态.
func (d *AlertDAO) Acknowledge(id, ackedBy, comment string) error {
	_, err := d.db.Exec(`UPDATE alerts SET previous_status=status, status='acknowledged', acked_by=?, acked_at=? WHERE id=?`, ackedBy, time.Now().Unix(), id)
	return err
}

// Resolve resolves an alert.
// P2 (2026-10-16): 写 previous_status, 撤销时回退到该状态.
func (d *AlertDAO) Resolve(id, resolvedBy, resolution string) error {
	_, err := d.db.Exec(`UPDATE alerts SET previous_status=status, status='resolved', resolved_by=?, resolved_at=?, resolution=? WHERE id=?`, resolvedBy, time.Now().Unix(), resolution, id)
	return err
}

// P2 (2026-10-16, bug #alert-undo-no-path):
//   ack/escalate/ignore UI 显示 [↩ 撤销] 按钮, 但后端无真撤销路径.
//   方案: 加 previous_status 字段 (status state machine) + undo_history (审计).
//   约束:
//     - escalate 不动 status, 只写 metadata.escalations, 撤销 = 弹最后一项
//     - push 不可撤销 (外部通道已发, 撤销无意义, 永远返回 error)
//     - 时间窗: 5 分钟内 (P2 简化, 防"误删后第二天想恢复")
//     - 跨用户: admin 可撤任何人, operator 只能撤自己

// UndoAcknowledge 把 acknowledged 状态回滚到 previous_status (通常是 pending).
// 客观依据: 撤销要保留 original status 以便精准回退, 不能假设一定是 pending
//
//	(未来 P3 引入 "in_review" 状态时, 撤销要回到 in_review).
func (d *AlertDAO) UndoAcknowledge(id, actorUserID, actorRole string) (string, error) {
	now := time.Now().Unix()
	a, err := d.Get(id)
	if err != nil {
		return "", err
	}
	if a == nil {
		return "", fmt.Errorf("alert not found: %s", id)
	}
	if a.Status != "acknowledged" {
		return "", fmt.Errorf("alert %s is not in acknowledged state (current: %s)", id, a.Status)
	}
	// 时间窗: 5 分钟内
	if now-a.AckedAt > 300 {
		return "", fmt.Errorf("undo window expired (>5min), please re-acknowledge if needed")
	}
	// 跨用户: operator 只能撤自己
	if actorRole != "admin" && a.AckedBy != actorUserID {
		return "", fmt.Errorf("permission denied: operator can only undo own operations")
	}
	// 写 undo_history
	undoEntry := map[string]any{
		"action":        "undo_acknowledge",
		"by":            actorUserID,
		"at":            now,
		"prev_acked":    a.AckedBy,
		"prev_acked_at": a.AckedAt,
	}
	if err := d.appendUndoHistory(a, undoEntry); err != nil {
		return "", err
	}
	// 回退: status → previous_status (默认 pending), 清空 ack 字段
	prev := a.PreviousStatus
	if prev == "" {
		prev = "pending"
	}
	_, err = d.db.Exec(`UPDATE alerts SET status=?, previous_status=?, acked_by='', acked_at=0, metadata=? WHERE id=?`,
		prev, a.Status, string(mustMarshal(a.Metadata)), id)
	return prev, err
}

// UndoIgnore 把 resolved (by ignore) 状态回滚到 previous_status.
// 客观依据: ignore = resolve(false_positive). 撤销 = 恢复 status + 清空 resolution.
func (d *AlertDAO) UndoIgnore(id, actorUserID, actorRole string) (string, error) {
	now := time.Now().Unix()
	a, err := d.Get(id)
	if err != nil {
		return "", err
	}
	if a == nil {
		return "", fmt.Errorf("alert not found: %s", id)
	}
	if a.Status != "resolved" {
		return "", fmt.Errorf("alert %s is not in resolved state (current: %s)", id, a.Status)
	}
	// 时间窗
	if now-a.ResolvedAt > 300 {
		return "", fmt.Errorf("undo window expired (>5min)")
	}
	// 跨用户
	if actorRole != "admin" && a.ResolvedBy != actorUserID {
		return "", fmt.Errorf("permission denied: operator can only undo own operations")
	}
	// 写 undo_history
	undoEntry := map[string]any{
		"action":           "undo_ignore",
		"by":               actorUserID,
		"at":               now,
		"prev_resolved":    a.ResolvedBy,
		"prev_resolved_at": a.ResolvedAt,
		"prev_resolution":  a.Resolution,
	}
	if err := d.appendUndoHistory(a, undoEntry); err != nil {
		return "", err
	}
	prev := a.PreviousStatus
	if prev == "" {
		prev = "pending"
	}
	_, err = d.db.Exec(`UPDATE alerts SET status=?, previous_status=?, resolved_by='', resolved_at=0, resolution='', metadata=? WHERE id=?`,
		prev, a.Status, string(mustMarshal(a.Metadata)), id)
	return prev, err
}

// UndoEscalate 弹出 metadata.escalations 数组最后一项.
// 客观依据: escalate 不动 status, 所以撤销不需要回退 status, 只回退 metadata.
func (d *AlertDAO) UndoEscalate(id, actorUserID, actorRole string) (int, error) {
	now := time.Now().Unix()
	a, err := d.Get(id)
	if err != nil {
		return 0, err
	}
	if a == nil {
		return 0, fmt.Errorf("alert not found: %s", id)
	}
	v, ok := a.Metadata["escalations"]
	if !ok {
		return 0, fmt.Errorf("no escalations to undo")
	}
	list, ok := v.([]interface{})
	if !ok || len(list) == 0 {
		return 0, fmt.Errorf("no escalations to undo")
	}
	// 弹最后一项, 检查时间窗 (基于 last_escalation_at)
	lastAt, _ := a.Metadata["last_escalation_at"].(int64)
	if now-int64(lastAt) > 300 {
		return 0, fmt.Errorf("undo window expired (>5min)")
	}
	last := list[len(list)-1]
	lastMap, _ := last.(map[string]interface{})
	if actorRole != "admin" {
		if by, _ := lastMap["by"].(string); by != actorUserID {
			return 0, fmt.Errorf("permission denied: operator can only undo own escalations")
		}
	}
	// 写 undo_history, 弹数组
	newList := list[:len(list)-1]
	a.Metadata["escalations"] = newList
	if len(newList) == 0 {
		delete(a.Metadata, "last_escalation_at")
	} else {
		// 更新 last_escalation_at 为新的最后一项
		if last, ok := newList[len(newList)-1].(map[string]interface{}); ok {
			if at, ok := last["at"].(int64); ok {
				a.Metadata["last_escalation_at"] = at
			}
		}
	}
	undoEntry := map[string]any{
		"action":      "undo_escalate",
		"by":          actorUserID,
		"at":          now,
		"prev_esc_by": lastMap["by"],
		"prev_esc_at": lastMap["at"],
	}
	a.Metadata["undo_history"] = append(asInterfaceList(a.Metadata["undo_history"]), undoEntry)
	_, err = d.db.Exec(`UPDATE alerts SET metadata=? WHERE id=?`, string(mustMarshal(a.Metadata)), id)
	return len(newList), err
}

// appendUndoHistory 把 undo_entry 追加到 metadata.undo_history.
func (d *AlertDAO) appendUndoHistory(a *Alert, entry map[string]any) error {
	a.Metadata["undo_history"] = append(asInterfaceList(a.Metadata["undo_history"]), entry)
	return nil
}

// mustMarshal 序列化失败则返回 "{}" (绝不会失败, JSON 不会拒绝 map).
func mustMarshal(v interface{}) []byte {
	b, err := json.Marshal(v)
	if err != nil {
		return []byte("{}")
	}
	return b
}

func asInterfaceList(v interface{}) []interface{} {
	if list, ok := v.([]interface{}); ok {
		return list
	}
	return nil
}

// P0-A (2026-10-16, bug #escalate-misuses-resolve):
//
//	原 escalate action = Resolve() 直接把告警标记为 "resolved" (已解决),
//	与 "升级到主管" 完全无关, 告警被升级后立刻从列表消失, 主管根本看不到.
//	修复: 新增 MarkEscalated, 仅写 metadata 升级记录, 保留 status='pending'.
//
//	升级记录存放在 metadata JSON 字段, key="escalations" (数组).
//	每条: { by, at, reason, channels:[...] }
//
//	这样 status 仍然 pending → 主管在列表里能看到 → push 通道把他/她叫到.
func (d *AlertDAO) MarkEscalated(id, by, reason string, channels []string) error {
	now := time.Now().Unix()
	a, err := d.Get(id)
	if err != nil {
		return err
	}
	if a == nil {
		return fmt.Errorf("alert not found: %s", id)
	}
	esc := map[string]any{
		"by":       by,
		"at":       now,
		"reason":   reason,
		"channels": channels,
	}
	// 读取已有 escalations 数组
	var escList []map[string]any
	if v, ok := a.Metadata["escalations"]; ok {
		if list, ok := v.([]interface{}); ok {
			for _, e := range list {
				if m, ok := e.(map[string]interface{}); ok {
					escList = append(escList, m)
				}
			}
		}
	}
	escList = append(escList, esc)
	a.Metadata["escalations"] = escList
	a.Metadata["last_escalation_at"] = now
	metaJSON, _ := json.Marshal(a.Metadata)
	_, err = d.db.Exec(`UPDATE alerts SET metadata=? WHERE id=?`, string(metaJSON), id)
	return err
}

// ListEscalations 返回告警的所有升级记录 (从 metadata JSON 读).
func (d *AlertDAO) ListEscalations(id string) ([]map[string]any, error) {
	a, err := d.Get(id)
	if err != nil || a == nil {
		return nil, err
	}
	v, ok := a.Metadata["escalations"]
	if !ok {
		return nil, nil
	}
	if list, ok := v.([]interface{}); ok {
		out := make([]map[string]any, 0, len(list))
		for _, e := range list {
			if m, ok := e.(map[string]interface{}); ok {
				out = append(out, m)
			}
		}
		return out, nil
	}
	return nil, nil
}

// Delete deletes an alert
func (d *AlertDAO) Delete(id string) error {
	_, err := d.db.Exec("DELETE FROM alerts WHERE id=?", id)
	return err
}

// ClearDanglingThumbnail 清空指定告警的 thumbnail 引用.
//
// ★★★ 2026-11-09 (bug #dangling-thumbnail-references) —— 悬空引用惰性修正.
//
// 【为什么需要】
//
//	Hub 的 alerts.thumbnail 存的是 **worker 本地路径**
//	(如 /var/lib/vision-taskd/alarms/<cam_id>/<file>.jpg).
//	该文件由 vision-taskd 管理, 可能在 task.delete 时被 remove_all 抹掉.
//
//	⇒ Hub 的 DB 里就留下了指向已不存在文件的**悬空引用**.
//	⇒ 告警页渲染缩略图时, Hub 代理到 worker 得到 404
//	⇒ 前端显示"截图不可用"占位.
//
// 【为什么是"清空指针"而不是"删告警"]
//
//	告警是**审计数据** (代码注释明确: "用户可能回溯'上周发生了什么'").
//	删掉告警 = 丢失审计记录, 代价远大于"少一张图".
//	⇒ 只清 thumbnail, 保留告警本体 (时间/级别/标题/描述/确认状态).
//
// 【为什么在代理 404 时才做 (惰性)】
//
//	Hub **无法**直接 stat worker 本地文件 (文件在 worker 机器上).
//	唯一的权威信号就是 worker 返回 404.
//	⇒ 以 404 为触发点, 顺带修正 DB.
//	⇒ 这是**零额外开销**的: 只有真正取不到图时才触发一次 UPDATE.
func (d *AlertDAO) ClearDanglingThumbnail(id string) error {
	_, err := d.db.Exec("UPDATE alerts SET thumbnail = '' WHERE id = ?", id)
	return err
}

// GetStats returns alert statistics
func (d *AlertDAO) GetStats() (*AlertStats, error) {
	return d.GetStatsInRange(0, 0)
}

// GetStatsInRange 统计指定时间窗口内的告警分布.
//
// ★ P0 FIX (2026-10-26, bug #alert-summary-total-mismatch):
//
//	历史: naturalLanguageSummary 把 List() 的 total (受 timeStart/timeEnd 限制)
//	      与 GetStats() 的 ByLevel (全表, 无时间过滤) 拼在同一句里, 产生
//	      "过去 1 小时共 24 条告警，其中 1803 条高/紧急待处理" 这种自相矛盾的文案
//	      (1803 > 24, 用户一眼就能看出是 bug).
//	修复: 提供同口径的按时间窗口统计; timeStart/timeEnd 为 0 时退化为全表
//	      (= 原 GetStats 行为, 保持向后兼容).
func (d *AlertDAO) GetStatsInRange(timeStart, timeEnd int64) (*AlertStats, error) {
	stats := &AlertStats{
		ByLevel:  make(map[string]int),
		ByStatus: make(map[string]int),
	}

	// 时间窗口条件 (与 List 的语义保持一致: >0 才生效)
	where := " WHERE 1=1"
	args := []interface{}{}
	if timeStart > 0 {
		where += " AND timestamp >= ?"
		args = append(args, timeStart)
	}
	if timeEnd > 0 {
		where += " AND timestamp <= ?"
		args = append(args, timeEnd)
	}

	d.db.QueryRow("SELECT COUNT(*) FROM alerts"+where, args...).Scan(&stats.Total)
	d.db.QueryRow("SELECT COUNT(*) FROM alerts"+where+" AND status != 'resolved'", args...).Scan(&stats.Unresolved)

	today := time.Now().Truncate(24 * time.Hour).Unix()
	d.db.QueryRow("SELECT COUNT(*) FROM alerts"+where+" AND timestamp >= ?", append(append([]interface{}{}, args...), today)...).Scan(&stats.Today)

	rows, _ := d.db.Query("SELECT level, COUNT(*) FROM alerts"+where+" GROUP BY level", args...)
	for rows.Next() {
		var level string
		var count int
		rows.Scan(&level, &count)
		stats.ByLevel[level] = count
	}
	rows.Close()

	rows, _ = d.db.Query("SELECT status, COUNT(*) FROM alerts"+where+" GROUP BY status", args...)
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

// BatchAckItem 是单条告警的批量确认结果 (供前端逐条展示).
type BatchAckItem struct {
	AlertID string `json:"alert_id"`
	// Status: acknowledged | already_acknowledged | not_found | failed
	Status string `json:"status"`
	Detail string `json:"detail,omitempty"`
}

// BatchAcknowledgeDetailed 批量确认并逐条返回结果.
//
// ★ P0 FIX (2026-10-22, bug #alert-group-ack-dead):
//
//	旧 BatchAcknowledge 有一条 SQL UPDATE ... WHERE id IN (...), 有 3 个缺陷,
//	整组确认 (AlertGroupCard 的「整组确认」) 走它时全部暴露:
//	  1. 不写 previous_status → 整组确认后**无法撤销** (UndoAcknowledge 回退到
//	     空 previous_status, 只能 fallback 到 pending, 丢失原始状态).
//	     单条 Acknowledge() 有写, 批量没有, 两条路径语义不一致.
//	  2. 不知道哪些 ID 不存在 / 已确认 → 前端只能显示一个假 count,
//	     用户以为全成功, 实际可能漏掉一部分 (告警漏确认 = 安全漏报).
//	  3. 无事务, 中途出错时部分已写部分未写, 状态不可知.
//
// 改为: 逐条处理 + 显式分类结果, 语义与 handleAcknowledge 的幂等逻辑对齐
// (已 acknowledged 的跳过而非覆盖 acked_by, 保住原始处理人).
func (d *AlertDAO) BatchAcknowledgeDetailed(ids []string, ackedBy string) ([]BatchAckItem, error) {
	results := make([]BatchAckItem, 0, len(ids))
	if len(ids) == 0 {
		return results, nil
	}

	now := time.Now().Unix()
	for _, id := range ids {
		item := BatchAckItem{AlertID: id}

		a, err := d.Get(id)
		if err != nil {
			item.Status = "failed"
			item.Detail = err.Error()
			results = append(results, item)
			continue
		}
		if a == nil {
			item.Status = "not_found"
			results = append(results, item)
			continue
		}
		// 幂等: 已确认的不覆盖 (保住原始 acked_by / acked_at)
		if a.Status == "acknowledged" {
			item.Status = "already_acknowledged"
			item.Detail = a.AckedBy
			results = append(results, item)
			continue
		}
		// 与单条 Acknowledge 对齐: 写 previous_status 以支持撤销
		_, err = d.db.Exec(
			`UPDATE alerts SET previous_status=status, status='acknowledged', acked_by=?, acked_at=? WHERE id=?`,
			ackedBy, now, id)
		if err != nil {
			item.Status = "failed"
			item.Detail = err.Error()
		} else {
			item.Status = "acknowledged"
		}
		results = append(results, item)
	}

	return results, nil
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
