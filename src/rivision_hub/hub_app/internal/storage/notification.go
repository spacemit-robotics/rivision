/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    notification.go
 * @Brief     :    Notification storage DAO over SQLite.
 * @History   :
 *    2026-10-10 Initial implementation for Week 7 Notification Engine
 *------------------------------------------------------------------------------
 */

package storage

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"time"
)

// Notification represents a stored notification record.
type Notification struct {
	ID        string                 `json:"id"`
	UserID    string                 `json:"user_id"`
	Title     string                 `json:"title"`
	Body      string                 `json:"body"`
	Data      map[string]interface{} `json:"data,omitempty"`
	Channel   string                 `json:"channel"`
	Priority  string                 `json:"priority"`
	Status    string                 `json:"status"`
	SentAt    int64                  `json:"sent_at,omitempty"`
	CreatedAt int64                  `json:"created_at"`
	UpdatedAt int64                  `json:"updated_at,omitempty"`
}

// NotificationStats represents notification statistics.
type NotificationStats struct {
	Total      int            `json:"total"`
	Sent       int            `json:"sent"`
	Failed     int            `json:"failed"`
	Pending    int            `json:"pending"`
	ByPriority map[string]int `json:"by_priority"`
	ByChannel  map[string]int `json:"by_channel"`
}

// NotificationDAO handles notification database operations.
type NotificationDAO struct {
	db *DB
}

// NewNotificationDAO creates a new NotificationDAO.
func NewNotificationDAO(db *DB) *NotificationDAO {
	return &NotificationDAO{db: db}
}

// Init creates the notifications table and indexes.
func (d *NotificationDAO) Init() error {
	_, err := d.db.Exec(`
		CREATE TABLE IF NOT EXISTS notifications (
			id TEXT PRIMARY KEY,
			user_id TEXT NOT NULL,
			title TEXT NOT NULL,
			body TEXT,
			data TEXT DEFAULT '{}',
			channel TEXT NOT NULL,
			priority TEXT DEFAULT 'medium',
			status TEXT DEFAULT 'pending',
			sent_at INTEGER DEFAULT 0,
			created_at INTEGER NOT NULL,
			updated_at INTEGER DEFAULT 0
		)`)
	if err != nil {
		return fmt.Errorf("create notifications table: %w", err)
	}

	// Create indexes for common queries
	_, err = d.db.Exec(`CREATE INDEX IF NOT EXISTS idx_notifications_user ON notifications(user_id)`)
	if err != nil {
		return fmt.Errorf("create index idx_notifications_user: %w", err)
	}

	_, err = d.db.Exec(`CREATE INDEX IF NOT EXISTS idx_notifications_status ON notifications(status)`)
	if err != nil {
		return fmt.Errorf("create index idx_notifications_status: %w", err)
	}

	_, err = d.db.Exec(`CREATE INDEX IF NOT EXISTS idx_notifications_created ON notifications(created_at DESC)`)
	if err != nil {
		return fmt.Errorf("create index idx_notifications_created: %w", err)
	}

	_, err = d.db.Exec(`CREATE INDEX IF NOT EXISTS idx_notifications_channel ON notifications(channel)`)
	if err != nil {
		return fmt.Errorf("create index idx_notifications_channel: %w", err)
	}

	return nil
}

// scanNotification scans a notification from a row.
func (d *NotificationDAO) scanNotification(scanner interface{ Scan(...interface{}) error }) (*Notification, error) {
	var n Notification
	var dataJSON sql.NullString

	err := scanner.Scan(
		&n.ID, &n.UserID, &n.Title, &n.Body, &dataJSON,
		&n.Channel, &n.Priority, &n.Status, &n.SentAt,
		&n.CreatedAt, &n.UpdatedAt,
	)
	if err != nil {
		return nil, err
	}

	// Parse data JSON
	if dataJSON.Valid && dataJSON.String != "" {
		_ = json.Unmarshal([]byte(dataJSON.String), &n.Data)
	} else {
		n.Data = make(map[string]interface{})
	}

	return &n, nil
}

// List returns notifications with optional filtering.
func (d *NotificationDAO) List(userID, status, channel string, limit, offset int) ([]*Notification, int, error) {
	query := "SELECT id, user_id, title, body, data, channel, priority, status, sent_at, created_at, updated_at FROM notifications WHERE 1=1"
	countQuery := "SELECT COUNT(*) FROM notifications WHERE 1=1"
	args := []interface{}{}

	if userID != "" {
		query += " AND user_id = ?"
		countQuery += " AND user_id = ?"
		args = append(args, userID)
	}
	if status != "" {
		query += " AND status = ?"
		countQuery += " AND status = ?"
		args = append(args, status)
	}
	if channel != "" {
		query += " AND channel = ?"
		countQuery += " AND channel = ?"
		args = append(args, channel)
	}

	// Get total count
	var total int
	if err := d.db.QueryRow(countQuery, args...).Scan(&total); err != nil {
		return nil, 0, err
	}

	// Apply pagination and ordering
	query += " ORDER BY created_at DESC LIMIT ? OFFSET ?"
	args = append(args, limit, offset)

	rows, err := d.db.Query(query, args...)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()

	var notifications []*Notification
	for rows.Next() {
		n, err := d.scanNotification(rows)
		if err != nil {
			return nil, 0, err
		}
		notifications = append(notifications, n)
	}

	return notifications, total, nil
}

// Get returns a notification by ID.
func (d *NotificationDAO) Get(id string) (*Notification, error) {
	row := d.db.QueryRow(
		"SELECT id, user_id, title, body, data, channel, priority, status, sent_at, created_at, updated_at FROM notifications WHERE id = ?",
		id,
	)
	n, err := d.scanNotification(row)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	return n, err
}

// Create inserts a new notification.
func (d *NotificationDAO) Create(n *Notification) error {
	now := time.Now().Unix()
	n.CreatedAt = now
	n.UpdatedAt = now

	dataJSON, _ := json.Marshal(n.Data)
	if n.Data == nil {
		dataJSON = []byte("{}")
	}

	_, err := d.db.Exec(`
		INSERT INTO notifications (id, user_id, title, body, data, channel, priority, status, sent_at, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		n.ID, n.UserID, n.Title, n.Body, string(dataJSON),
		n.Channel, n.Priority, n.Status, n.SentAt, n.CreatedAt, n.UpdatedAt,
	)
	return err
}

// Update updates an existing notification.
func (d *NotificationDAO) Update(n *Notification) error {
	now := time.Now().Unix()
	n.UpdatedAt = now

	dataJSON, _ := json.Marshal(n.Data)
	if n.Data == nil {
		dataJSON = []byte("{}")
	}

	_, err := d.db.Exec(`
		UPDATE notifications SET
			user_id = ?, title = ?, body = ?, data = ?,
			channel = ?, priority = ?, status = ?,
			sent_at = ?, updated_at = ?
		WHERE id = ?`,
		n.UserID, n.Title, n.Body, string(dataJSON),
		n.Channel, n.Priority, n.Status, n.SentAt, n.UpdatedAt, n.ID,
	)
	return err
}

// Delete removes a notification by ID.
func (d *NotificationDAO) Delete(id string) error {
	_, err := d.db.Exec("DELETE FROM notifications WHERE id = ?", id)
	return err
}

// DeleteByUser deletes all notifications for a user.
func (d *NotificationDAO) DeleteByUser(userID string) error {
	_, err := d.db.Exec("DELETE FROM notifications WHERE user_id = ?", userID)
	return err
}

// MarkSent marks a notification as sent.
func (d *NotificationDAO) MarkSent(id string) error {
	now := time.Now().Unix()
	_, err := d.db.Exec(
		"UPDATE notifications SET status = 'sent', sent_at = ?, updated_at = ? WHERE id = ?",
		now, now, id,
	)
	return err
}

// MarkFailed marks a notification as failed.
func (d *NotificationDAO) MarkFailed(id string, errMsg string) error {
	now := time.Now().Unix()
	_, err := d.db.Exec(
		"UPDATE notifications SET status = 'failed', updated_at = ? WHERE id = ?",
		now, id,
	)
	return err
}

// GetStats returns notification statistics.
func (d *NotificationDAO) GetStats() (*NotificationStats, error) {
	stats := &NotificationStats{
		ByPriority: make(map[string]int),
		ByChannel:  make(map[string]int),
	}

	// Total count
	d.db.QueryRow("SELECT COUNT(*) FROM notifications").Scan(&stats.Total)

	// Count by status
	d.db.QueryRow("SELECT COUNT(*) FROM notifications WHERE status = 'sent'").Scan(&stats.Sent)
	d.db.QueryRow("SELECT COUNT(*) FROM notifications WHERE status = 'failed'").Scan(&stats.Failed)
	d.db.QueryRow("SELECT COUNT(*) FROM notifications WHERE status = 'pending'").Scan(&stats.Pending)

	// Count by priority
	rows, _ := d.db.Query("SELECT priority, COUNT(*) FROM notifications GROUP BY priority")
	for rows.Next() {
		var priority string
		var count int
		if err := rows.Scan(&priority, &count); err == nil {
			stats.ByPriority[priority] = count
		}
	}
	rows.Close()

	// Count by channel
	rows, _ = d.db.Query("SELECT channel, COUNT(*) FROM notifications GROUP BY channel")
	for rows.Next() {
		var channel string
		var count int
		if err := rows.Scan(&channel, &count); err == nil {
			stats.ByChannel[channel] = count
		}
	}
	rows.Close()

	return stats, nil
}

// Cleanup removes notifications older than the specified duration.
func (d *NotificationDAO) Cleanup(olderThan time.Duration) (int, error) {
	cutoff := time.Now().Add(-olderThan).Unix()
	result, err := d.db.Exec(
		"DELETE FROM notifications WHERE created_at < ?",
		cutoff,
	)
	if err != nil {
		return 0, err
	}

	rowsAffected, _ := result.RowsAffected()
	return int(rowsAffected), nil
}

// GetRecentByUser returns the most recent notifications for a user.
func (d *NotificationDAO) GetRecentByUser(userID string, limit int) ([]*Notification, error) {
	rows, err := d.db.Query(`
		SELECT id, user_id, title, body, data, channel, priority, status, sent_at, created_at, updated_at
		FROM notifications
		WHERE user_id = ?
		ORDER BY created_at DESC
		LIMIT ?`,
		userID, limit,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var notifications []*Notification
	for rows.Next() {
		n, err := d.scanNotification(rows)
		if err != nil {
			return nil, err
		}
		notifications = append(notifications, n)
	}

	return notifications, nil
}

// CountByStatus returns the count of notifications by status for a user.
func (d *NotificationDAO) CountByStatus(userID string) (map[string]int, error) {
	counts := make(map[string]int)

	rows, err := d.db.Query(
		"SELECT status, COUNT(*) FROM notifications WHERE user_id = ? GROUP BY status",
		userID,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	for rows.Next() {
		var status string
		var count int
		if err := rows.Scan(&status, &count); err == nil {
			counts[status] = count
		}
	}

	return counts, nil
}
