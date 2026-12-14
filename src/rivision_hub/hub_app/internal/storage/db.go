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
	"crypto/rand"
	"database/sql"
	"fmt"
	"log/slog"
	"strings"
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

	// ============================================================
	// 空间层级 (Site → Zone → Camera) — 2026-11-04
	//
	// ★ 为什么现在才建:
	//   docs/knowledge-graph-design.md 早就定义了 Site → Zone → Camera,
	//   但 zones/sites 表**从未实现** ⇒ 空间语义只剩 cameras.location
	//   这个自由文本字段 ⇒ 无法表达层级、无法运维别名、
	//   无法在历史事件里还原当时的区域归属.
	//
	// ★ 为什么 zones.parent_id 存在 (而不是只有 site_id):
	//   真实空间层级不止两层 (园区→厂房→车间→通道→摄像头)
	//   ⇒ site_id 表达"归属哪个站点", parent_id 表达"在哪个区域内".
	//
	// ★ 为什么 aliases 是 JSON 文本列而不是关联表:
	//   别名是**弱实体** (只随 zone 读写, 独立查询价值极低)
	//   ⇒ 关联表会带来 join 成本却几乎不产生收益.
	//   ⇒ JSON 数组 + 应用层解析, 简单且够用.
	if _, err := db.Exec(`
	CREATE TABLE IF NOT EXISTS sites (
		id TEXT PRIMARY KEY,
		name TEXT NOT NULL,
		description TEXT DEFAULT '',
		created_at INTEGER NOT NULL,
		updated_at INTEGER NOT NULL
	);
	`); err != nil {
		return fmt.Errorf("migrate sites: %w", err)
	}

	if _, err := db.Exec(`
	CREATE TABLE IF NOT EXISTS zones (
		id TEXT PRIMARY KEY,
		site_id TEXT DEFAULT '',
		parent_id TEXT DEFAULT '',
		name TEXT NOT NULL,
		zone_type TEXT DEFAULT '',
		description TEXT DEFAULT '',
		aliases TEXT DEFAULT '[]',
		created_at INTEGER NOT NULL,
		updated_at INTEGER NOT NULL
	);
	`); err != nil {
		return fmt.Errorf("migrate zones: %w", err)
	}

	// ★ 摄像头 → 区域的归属 (外键语义, 但不加 FOREIGN KEY 约束).
	//
	//   为什么不用 FOREIGN KEY 约束:
	//     SQLite 的 FK 约束默认**不启用** (PRAGMA foreign_keys=OFF),
	//     写了也不生效, 反而给人"有约束"的错觉.
	//     ⇒ 显式不加, 用应用层保证一致性.
	//
	//   为什么叫 camera_zone_id 而不是 zone_id:
	//     与已有的 cameras.group_id / cameras.node_id 命名保持一致,
	//     且明确表达"这是摄像头**自身**的区域快照", 区别于 zone 的 site_id.
	//
	//   ★ 为什么保留 cameras.location 不动:
	//     location 已被**大量**消费方使用 (IntentParser 地点映射 /
	//     reranker / LLM prompt / 前端筛选器).
	//     直接删除会造成大范围回归.
	//     ⇒ 降级为"兼容用的自由文本别名", 权威归属改由 camera_zone_id 承担.
	if _, err := db.Exec(`ALTER TABLE cameras ADD COLUMN camera_zone_id TEXT`); err != nil {
		db.logger.Warn("incremental migration: add cameras.camera_zone_id failed (likely already applied)", "error", err)
	}

	if _, err := db.Exec(`CREATE INDEX IF NOT EXISTS idx_cameras_zone ON cameras(camera_zone_id)`); err != nil {
		db.logger.Warn("create index idx_cameras_zone failed", "error", err)
	}
	if _, err := db.Exec(`CREATE INDEX IF NOT EXISTS idx_zones_site ON zones(site_id)`); err != nil {
		db.logger.Warn("create index idx_zones_site failed", "error", err)
	}
	if _, err := db.Exec(`CREATE INDEX IF NOT EXISTS idx_zones_parent ON zones(parent_id)`); err != nil {
		db.logger.Warn("create index idx_zones_parent failed", "error", err)
	}

	// ★ 迁移遗留数据: 把现有 cameras.location **物化成 zones 行**.
	//
	//   为什么必须做:
	//     线上已有 1 个摄像头, location="东门".
	//     若 zones 表为空 ⇒ camera_zone_id 无从指向 ⇒ 新链路无法工作,
	//     只能退回旧的 location 字符串 ⇒ 等于这次改造没生效.
	//
	//   为什么按 location 值去重建 zone:
	//     location 就是**当前**唯一的区域语义 ⇒ 直接把它变成一个 zone,
	//     名称保持一致 ⇒ 老查询路径 (location 字符串匹配) 继续有效,
	//     新路径 (zone_id) 同时可用 ⇒ 平滑迁移, 零回归.
	//
	//   为什么幂等:
	//     用 "按 site_id+name 查, 存在则跳过" 的方式,
	//     重复执行不会产生重复 zone.
	if err := db.backfillZonesFromCameraLocations(); err != nil {
		// 回填失败**不阻断启动**: 空间层级是增强能力,
		// 缺失时 Episode 仍可退回 camera_location 路径.
		db.logger.Warn("backfill zones from camera locations failed", "error", err)
	}

	db.logger.Info("database migration completed")
	return nil
}

// backfillZonesFromCameraLocations 把 cameras.location 物化成 zones 行并回填 camera_zone_id.
//
// ★ 为什么这是**幂等**的:
//
//	每次启动都会执行 ⇒ 必须可重复执行且结果一致.
//	⇒ 先按 (site_id, name) 查, 命中则复用, 未命中才创建.
//
// ★ 为什么用默认站点 (site_id=''):
//
//	现有系统没有站点概念 ⇒ 强行创建一个"默认站点"会让 UI 里出现
//	一个用户从没创建过的实体.
//	⇒ 用空 site_id 表示"未归属站点", 后续运维可自行归类.
func (db *DB) backfillZonesFromCameraLocations() error {
	rows, err := db.Query(`
		SELECT DISTINCT location FROM cameras
		WHERE location IS NOT NULL AND TRIM(location) <> ''`)
	if err != nil {
		return fmt.Errorf("query distinct camera locations: %w", err)
	}
	var locations []string
	for rows.Next() {
		var loc string
		if err := rows.Scan(&loc); err != nil {
			rows.Close()
			return fmt.Errorf("scan location: %w", err)
		}
		locations = append(locations, strings.TrimSpace(loc))
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return fmt.Errorf("iterate locations: %w", err)
	}
	if len(locations) == 0 {
		return nil
	}

	dao := NewSpatialDAO(db)
	now := time.Now().Unix()

	for _, loc := range locations {
		if loc == "" {
			continue
		}
		zone, err := dao.FindZoneByNameAnySite(loc)
		if err != nil {
			return err
		}
		if zone == nil {
			zone = &Zone{
				ID:   generateSpatialID("zone"),
				Name: loc,
				// ★ site_id 留空: 表示"未归属站点" (见函数说明).
				SiteID:   "",
				ParentID: "",
				ZoneType: "",
				// ★ 自动补上口语别名:
				//   与 search/location_alias.go 的规则保持一致,
				//   使数据层与代码层的别名行为一致 (避免两处行为分叉).
				Aliases:  defaultZoneAliasesFor(loc),
				CreatedAt: now,
				UpdatedAt: now,
			}
			if err := dao.CreateZone(zone); err != nil {
				return err
			}
			db.logger.Info("backfilled zone from camera location",
				"zone_id", zone.ID, "name", loc)
		}
	}

	// 回填 camera_zone_id.
	_, err = db.Exec(`
		UPDATE cameras
		SET camera_zone_id = (
			SELECT z.id FROM zones z
			WHERE z.name = cameras.location
			ORDER BY z.site_id ASC, z.id ASC LIMIT 1
		)
		WHERE camera_zone_id IS NULL OR camera_zone_id = ''
		  AND location IS NOT NULL AND TRIM(location) <> ''`)
	if err != nil {
		return fmt.Errorf("backfill cameras.camera_zone_id: %w", err)
	}
	return nil
}

// defaultZoneAliasesFor 生成区域的默认口语别名.
//
// ★ 为什么这里要复刻 search/location_alias.go 的规则:
//
//	数据层与检索层对"东门 ⇒ 门口"的认知必须一致,
//	否则会出现"检索层认为是别名、数据层不是" ⇒ 别名失效.
//
// ★ 为什么集中在**数据**里而不在代码里:
//
//	运维加别名应当是数据操作 (UPDATE), 而不是改代码 + 重编译 + 重部署.
//	⇒ 代码里的规则只作为**首次物化**时的默认值.
func defaultZoneAliasesFor(name string) []string {
	out := []string{}
	if strings.HasSuffix(name, "门") &&
		!strings.HasSuffix(name, "门厅") &&
		!strings.HasSuffix(name, "门岗") &&
		name != "热门" {
		out = append(out, "门口", "门前", "门口附近")
	}
	return out
}

// generateSpatialID 生成空间层级实体的 ID.
//
// ★ 为什么不用 UUID:
//
//	与 cameras 的 ID 风格保持一致 (cam-<hex>), 便于人工识别.
func generateSpatialID(prefix string) string {
	b := make([]byte, 8)
	if _, err := rand.Read(b); err != nil {
		// crypto/rand 失败是**极端异常** (内核熵池故障).
		// 用时间戳兜底, 保证 ID 唯一性优先于随机性.
		return fmt.Sprintf("%s-%x", prefix, time.Now().UnixNano())
	}
	return fmt.Sprintf("%s-%x", prefix, b)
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
