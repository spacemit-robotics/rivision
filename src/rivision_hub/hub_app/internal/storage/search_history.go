/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    search_history.go
 * @Brief     :    Search history and statistics storage access object.
 * @History   :
 *    2026-08-10 注释补全
 *------------------------------------------------------------------------------
 */

package storage

import (
	"fmt"
	"log/slog"
	"time"
)

// SearchHistory represents a search history entry
type SearchHistory struct {
	ID        string `json:"id"`
	Query     string `json:"query"`
	UserID    string `json:"user_id"`
	Timestamp int64  `json:"timestamp"`
	LatencyMs int64  `json:"latency_ms"`
	ResultCnt int    `json:"result_count"`
}

// SearchStats represents search statistics
type SearchStats struct {
	Total      int64            `json:"total"`
	Today      int64            `json:"today"`
	AvgLatMs   int64            `json:"avg_lat_ms"`
	TopQueries []string         `json:"top_queries"`
	ByQuery    map[string]int64 `json:"by_query"`
}

// SearchHistoryDAO handles search history database operations
type SearchHistoryDAO struct {
	db *DB
}

// NewSearchHistoryDAO creates a new SearchHistoryDAO
func NewSearchHistoryDAO(db *DB) *SearchHistoryDAO {
	return &SearchHistoryDAO{db: db}
}

// Init creates the search_history table and indexes
func (d *SearchHistoryDAO) Init() error {
	_, err := d.db.Exec(`
		CREATE TABLE IF NOT EXISTS search_history (
			id TEXT PRIMARY KEY,
			query TEXT NOT NULL,
			user_id TEXT,
			timestamp INTEGER NOT NULL,
			latency_ms INTEGER DEFAULT 0,
			result_cnt INTEGER DEFAULT 0
		)`)
	if err != nil {
		return fmt.Errorf("create search_history table: %w", err)
	}

	_, err = d.db.Exec(`CREATE INDEX IF NOT EXISTS idx_search_history_user ON search_history(user_id)`)
	_, err = d.db.Exec(`CREATE INDEX IF NOT EXISTS idx_search_history_timestamp ON search_history(timestamp)`)
	_, err = d.db.Exec(`CREATE INDEX IF NOT EXISTS idx_search_history_query ON search_history(query)`)

	return nil
}

// Create inserts a new search history entry
func (d *SearchHistoryDAO) Create(h *SearchHistory) error {
	_, err := d.db.Exec(`
		INSERT INTO search_history (id, query, user_id, timestamp, latency_ms, result_cnt)
		VALUES (?, ?, ?, ?, ?, ?)`,
		h.ID, h.Query, h.UserID, h.Timestamp, h.LatencyMs, h.ResultCnt)
	return err
}

// List returns search history with pagination
func (d *SearchHistoryDAO) List(userID string, limit, offset int) ([]*SearchHistory, int, error) {
	var countQuery, dataQuery string
	var args []interface{}

	if userID != "" {
		countQuery = "SELECT COUNT(*) FROM search_history WHERE user_id = ?"
		dataQuery = "SELECT id, query, user_id, timestamp, latency_ms, result_cnt FROM search_history WHERE user_id = ? ORDER BY timestamp DESC LIMIT ? OFFSET ?"
		args = []interface{}{userID, limit, offset}
	} else {
		countQuery = "SELECT COUNT(*) FROM search_history"
		dataQuery = "SELECT id, query, user_id, timestamp, latency_ms, result_cnt FROM search_history ORDER BY timestamp DESC LIMIT ? OFFSET ?"
		args = []interface{}{limit, offset}
	}

	var total int
	if err := d.db.QueryRow(countQuery, userID).Scan(&total); err != nil {
		return nil, 0, err
	}

	rows, err := d.db.Query(dataQuery, args...)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()

	var history []*SearchHistory
	for rows.Next() {
		h := &SearchHistory{}
		if err := rows.Scan(&h.ID, &h.Query, &h.UserID, &h.Timestamp, &h.LatencyMs, &h.ResultCnt); err != nil {
			return nil, 0, err
		}
		history = append(history, h)
	}

	return history, total, nil
}

// GetStats returns aggregated search statistics
func (d *SearchHistoryDAO) GetStats() (*SearchStats, error) {
	stats := &SearchStats{
		TopQueries: make([]string, 0, 5),
		ByQuery:    make(map[string]int64),
	}

	row := d.db.QueryRow("SELECT COUNT(*) FROM search_history")
	if err := row.Scan(&stats.Total); err != nil {
		return nil, err
	}

	today := time.Now().Truncate(24 * time.Hour).Unix()
	row = d.db.QueryRow("SELECT COUNT(*) FROM search_history WHERE timestamp >= ?", today)
	if err := row.Scan(&stats.Today); err != nil {
		return nil, err
	}

	row = d.db.QueryRow("SELECT COALESCE(AVG(latency_ms), 0) FROM search_history")
	if err := row.Scan(&stats.AvgLatMs); err != nil {
		return nil, err
	}

	rows, err := d.db.Query(`
		SELECT query, COUNT(*) as cnt 
		FROM search_history 
		GROUP BY query 
		ORDER BY cnt DESC 
		LIMIT 5`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	for rows.Next() {
		var query string
		var cnt int64
		if err := rows.Scan(&query, &cnt); err != nil {
			return nil, err
		}
		stats.TopQueries = append(stats.TopQueries, query)
		stats.ByQuery[query] = cnt
	}

	return stats, nil
}

// DeleteOlderThan deletes records older than the specified number of days
func (d *SearchHistoryDAO) DeleteOlderThan(days int) (int64, error) {
	if days <= 0 {
		days = 15
	}
	cutoff := time.Now().AddDate(0, 0, -days).Unix()
	result, err := d.db.Exec("DELETE FROM search_history WHERE timestamp < ?", cutoff)
	if err != nil {
		return 0, err
	}
	return result.RowsAffected()
}

// CleanupStart starts a background goroutine that periodically cleans old records
func (d *SearchHistoryDAO) CleanupStart(interval time.Duration) {
	if interval == 0 {
		interval = 1 * time.Hour
	}
	go func() {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for range ticker.C {
			deleted, err := d.DeleteOlderThan(15)
			if err == nil && deleted > 0 {
				slog.Default().Info("search history cleanup completed", "deleted", deleted)
			}
		}
	}()
}
