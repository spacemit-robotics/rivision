/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    db.go
 * @Brief     :    SQLite database wrapper, migration and time formatting helpers.
 * @History   :
 *    2026-08-10 注释补全
 *------------------------------------------------------------------------------
 */

package storage

import (
	"database/sql"
	"fmt"
	"log/slog"
	"time"

	_ "github.com/mattn/go-sqlite3"
)

// DB wraps the SQLite database connection
type DB struct {
	*sql.DB
	logger *slog.Logger
}

// Config holds database configuration
type Config struct {
	DSN             string
	MaxOpenConns    int
	MaxIdleConns    int
	ConnMaxLifetime time.Duration
	Debug           bool
}

// New creates a new database connection
func New(cfg Config, logger *slog.Logger) (*DB, error) {
	db, err := sql.Open("sqlite3", cfg.DSN+"?_journal_mode=WAL&_busy_timeout=5000")
	if err != nil {
		return nil, fmt.Errorf("open database: %w", err)
	}

	db.SetMaxOpenConns(cfg.MaxOpenConns)
	db.SetMaxIdleConns(cfg.MaxIdleConns)
	db.SetConnMaxLifetime(cfg.ConnMaxLifetime)

	// Test connection
	if err := db.Ping(); err != nil {
		return nil, fmt.Errorf("ping database: %w", err)
	}

	return &DB{DB: db, logger: logger}, nil
}

// Migrate runs database migrations.
//
// 设计:
//  1. CREATE TABLE IF NOT EXISTS - 新部署直接创建, 旧部署 (v2 数据库) 跳过
//  2. ALTER TABLE ADD COLUMN - 给 v2 已存在的表添加 v3 需要的列
//     SQLite 不支持 IF NOT EXISTS for ADD COLUMN, 因此用容错方式:
//     "duplicate column name" 视为成功 (幂等), 其它错误仅记录
//  3. CREATE INDEX IF NOT EXISTS - 在确保列存在后再建索引
func (db *DB) Migrate() error {
	// Cameras table - schema is shared with v2; v3 adds node_id for worker affinity
	if _, err := db.Exec(`
	CREATE TABLE IF NOT EXISTS cameras (
		id TEXT PRIMARY KEY,
		name TEXT NOT NULL,
		url TEXT,
		protocol TEXT DEFAULT 'rtsp',
		node_id TEXT,
		group_id TEXT,
		location TEXT,
		description TEXT,
		enabled INTEGER DEFAULT 1,
		status TEXT DEFAULT 'offline',
		config TEXT DEFAULT '{}',
		created_at INTEGER NOT NULL,
		updated_at INTEGER NOT NULL
	);
	`); err != nil {
		return fmt.Errorf("migrate cameras: %w", err)
	}

	// Camera groups table
	if _, err := db.Exec(`
	CREATE TABLE IF NOT EXISTS camera_groups (
		id TEXT PRIMARY KEY,
		name TEXT NOT NULL,
		description TEXT,
		created_at INTEGER NOT NULL,
		updated_at INTEGER NOT NULL
	);
	`); err != nil {
		return fmt.Errorf("migrate camera_groups: %w", err)
	}

	// Node groups table (worker node grouping)
	if _, err := db.Exec(`
	CREATE TABLE IF NOT EXISTS node_groups (
		id TEXT PRIMARY KEY,
		name TEXT NOT NULL,
		description TEXT DEFAULT '',
		icon TEXT DEFAULT '�',
		color TEXT DEFAULT 'default',
		location TEXT DEFAULT '',
		"order" INTEGER DEFAULT 0,
		node_ids TEXT DEFAULT '[]',
		created_at INTEGER NOT NULL,
		updated_at INTEGER NOT NULL
	);
	`); err != nil {
		return fmt.Errorf("migrate node_groups: %w", err)
	}

	// Incremental column migrations (v2 -> v3):
	// v2 cameras/camera_groups 表可能已存在但缺少 v3 需要的列.
	// 对已存在的表, ALTER TABLE 添加缺失列 (幂等, 失败被忽略).
	incrementalAlters := []string{
		`ALTER TABLE cameras ADD COLUMN node_id TEXT`,
		`ALTER TABLE cameras ADD COLUMN group_id TEXT`,
		`ALTER TABLE cameras ADD COLUMN location TEXT`,
		`ALTER TABLE cameras ADD COLUMN description TEXT`,
		`ALTER TABLE cameras ADD COLUMN config TEXT DEFAULT '{}'`,
		`ALTER TABLE camera_groups ADD COLUMN description TEXT`,
	}
	for _, stmt := range incrementalAlters {
		if _, err := db.Exec(stmt); err != nil {
			db.logger.Warn("incremental migration step failed (likely already applied)",
				"stmt", stmt, "error", err)
		}
	}

	// Indexes - 在已添加缺失列后再建, 避免 "no such column"
	if _, err := db.Exec(`CREATE INDEX IF NOT EXISTS idx_cameras_node ON cameras(node_id)`); err != nil {
		db.logger.Warn("create index idx_cameras_node failed", "error", err)
	}
	if _, err := db.Exec(`CREATE INDEX IF NOT EXISTS idx_cameras_group ON cameras(group_id)`); err != nil {
		db.logger.Warn("create index idx_cameras_group failed", "error", err)
	}
	if _, err := db.Exec(`CREATE INDEX IF NOT EXISTS idx_cameras_status ON cameras(status)`); err != nil {
		db.logger.Warn("create index idx_cameras_status failed", "error", err)
	}

	// P0 FIX: 同 RTSP URL 的摄像头在业务上是同一物理源，必须全局唯一。
	// 唯一索引（部分索引）只对非空 URL 生效，避免 GB28181 等无 URL 记录被全局唯一约束。
	// 不带 enabled 条件：禁用状态也唯一，防止"禁用 cam-A → 创建 cam-B → 启用 cam-A"
	// 的两轮切换导致两个 enabled 同 URL 的记录。
	// 注意: 若库中已存在重复 URL，索引会失败 → 记录 warn，迁移不阻塞启动。
	// 用户需手动清理重复后重启才生效（保留期望的、删除多余的）。
	if _, err := db.Exec(`CREATE UNIQUE INDEX IF NOT EXISTS idx_cameras_url_unique ON cameras(url) WHERE url != ''`); err != nil {
		db.logger.Warn("create unique index idx_cameras_url_unique failed (likely duplicates exist; clean up manually)", "error", err)
	}

	db.logger.Info("database migration completed")
	return nil
}

// Close closes the database connection
func (db *DB) Close() error {
	return db.DB.Close()
}

// FormatUnixTime formats Unix timestamp to ISO 8601 string
func FormatUnixTime(ts int64) string {
	if ts == 0 {
		return ""
	}
	return time.Unix(ts, 0).UTC().Format("2006-01-02T15:04:05Z")
}
