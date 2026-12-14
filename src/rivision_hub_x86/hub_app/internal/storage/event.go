/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    event.go
 * @Brief     :    Event storage access object over SQLite.
 * @History   :
 *    2026-08-10 注释补全
 *------------------------------------------------------------------------------
 */

package storage

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"time"
)

// Event represents an event in the system
type Event struct {
	ID        string                 `json:"id"`
	Type      string                 `json:"type"`
	CameraID  string                 `json:"camera_id"`
	NodeID    string                 `json:"node_id"`
	Timestamp int64                  `json:"timestamp"`
	Thumbnail string                 `json:"thumbnail"`
	Metadata  map[string]interface{} `json:"metadata"`
	CreatedAt int64                  `json:"created_at"`
}

// EventDAO handles event database operations
type EventDAO struct {
	db *DB
}

// NewEventDAO creates a new EventDAO
func NewEventDAO(db *DB) *EventDAO {
	return &EventDAO{db: db}
}

// Init creates the events table
func (d *EventDAO) Init() error {
	_, err := d.db.Exec(`
		CREATE TABLE IF NOT EXISTS events (
			id TEXT PRIMARY KEY,
			type TEXT NOT NULL,
			camera_id TEXT,
			node_id TEXT,
			timestamp INTEGER NOT NULL,
			thumbnail TEXT,
			metadata TEXT DEFAULT '{}',
			created_at INTEGER NOT NULL
		)`)
	if err != nil {
		return fmt.Errorf("create events table: %w", err)
	}

	_, err = d.db.Exec(`CREATE INDEX IF NOT EXISTS idx_events_type ON events(type)`)
	_, err = d.db.Exec(`CREATE INDEX IF NOT EXISTS idx_events_camera ON events(camera_id)`)
	_, err = d.db.Exec(`CREATE INDEX IF NOT EXISTS idx_events_timestamp ON events(timestamp)`)

	return nil
}

func (d *EventDAO) scanEvent(scanner interface{ Scan(...interface{}) error }) (*Event, error) {
	var e Event
	var metadataJSON sql.NullString
	var cameraID, nodeID, thumbnail sql.NullString
	// P0-FIX (2026-09-03): camera_id/node_id/thumbnail/metadata 允许 NULL, 用 sql.NullString 接收
	err := scanner.Scan(&e.ID, &e.Type, &cameraID, &nodeID, &e.Timestamp, &thumbnail, &metadataJSON, &e.CreatedAt)
	if err != nil {
		return nil, err
	}
	e.CameraID = cameraID.String
	e.NodeID = nodeID.String
	e.Thumbnail = thumbnail.String
	if metadataJSON.Valid && metadataJSON.String != "" {
		_ = json.Unmarshal([]byte(metadataJSON.String), &e.Metadata)
	} else {
		e.Metadata = make(map[string]interface{})
	}
	return &e, nil
}

// List returns events with filtering
func (d *EventDAO) List(cameraID, eventType string, limit, offset int) ([]*Event, int, error) {
	query := "SELECT id, type, camera_id, node_id, timestamp, thumbnail, metadata, created_at FROM events WHERE 1=1"
	countQuery := "SELECT COUNT(*) FROM events WHERE 1=1"
	args := []interface{}{}

	if cameraID != "" {
		query += " AND camera_id = ?"
		countQuery += " AND camera_id = ?"
		args = append(args, cameraID)
	}
	if eventType != "" {
		query += " AND type = ?"
		countQuery += " AND type = ?"
		args = append(args, eventType)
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

	var events []*Event
	for rows.Next() {
		e, err := d.scanEvent(rows)
		if err != nil {
			return nil, 0, err
		}
		events = append(events, e)
	}

	return events, total, nil
}

// Get returns an event by ID
func (d *EventDAO) Get(id string) (*Event, error) {
	row := d.db.QueryRow("SELECT id, type, camera_id, node_id, timestamp, thumbnail, metadata, created_at FROM events WHERE id = ?", id)
	e, err := d.scanEvent(row)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	return e, err
}

// Create creates a new event
func (d *EventDAO) Create(e *Event) error {
	now := time.Now().Unix()
	e.CreatedAt = now
	if e.Timestamp == 0 {
		e.Timestamp = now
	}
	if e.Metadata == nil {
		e.Metadata = make(map[string]interface{})
	}
	metadataJSON, _ := json.Marshal(e.Metadata)

	_, err := d.db.Exec(`
		INSERT INTO events (id, type, camera_id, node_id, timestamp, thumbnail, metadata, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		e.ID, e.Type, e.CameraID, e.NodeID, e.Timestamp, e.Thumbnail, string(metadataJSON), e.CreatedAt)
	return err
}

// Delete deletes old events
func (d *EventDAO) Delete(olderThanDays int) (int64, error) {
	cutoff := time.Now().AddDate(0, 0, -olderThanDays).Unix()
	result, err := d.db.Exec("DELETE FROM events WHERE timestamp < ?", cutoff)
	if err != nil {
		return 0, err
	}
	return result.RowsAffected()
}
