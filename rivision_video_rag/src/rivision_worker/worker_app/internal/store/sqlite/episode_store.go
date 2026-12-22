/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    episode_store.go
 * @Brief     :    Episode 知识层的 SQLite 存储 (契约 §3.1-§3.5 冻结 DDL).
 * @History   :
 *    2026-10-28 Initial: Phase 1
 *
 * ★ 本文件的 DDL **必须**与 docs/contract-freeze-B-episode-C-orchestration-v1.md
 *   §3.1 (episodes) / §3.2 (episode_actors) / §3.3 (episode_actions) /
 *   §3.4 (cases) / §3.5 (episodes_fts) **逐字段一致**.
 *   契约是冻结的: 任何偏离都会让后续 Phase 的迁移成本从"零"变成"全量重建".
 *------------------------------------------------------------------------------
 */

package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/rivision/rivision_worker/worker_app/pkg/logger"
)

// trackIDColumn 是 detections 表新增的轨迹列.
const trackIDColumn = "track_id"

// ensureTrackIDColumn 幂等地给 detections 表加 track_id 列.
//
// 幂等的必要性: migrate() 每次启动都跑, 不幂等则第二次启动会因
// "duplicate column name" 让整个迁移失败 ⇒ Worker 起不来.
//
// 为什么需要这一列 (Phase 1 Go/No-Go 门禁实测):
//
//	detections 表**从来没有** track_id / alarm_id 列.
//	detections.id 两种形态: "cam-{camera}-{frameIdx}-{class}" (frameIdx 是帧号)
//	与 "{uuid}-{class}" (实测同 uuid 只跨 1 个时间戳 ⇒ **单帧**).
//	即库里不存在任何等价的 track 载体 ⇒ 必须端侧 tracking, 并把结果落库.
func (s *Store) ensureTrackIDColumn(ctx context.Context) error {
	has, err := s.hasColumn(ctx, "detections", trackIDColumn)
	if err != nil {
		return err
	}
	if has {
		return nil
	}
	// 已有行 track_id 置空: 语义是"尚未关联到任何轨迹".
	if _, err := s.db.ExecContext(ctx,
		`ALTER TABLE detections ADD COLUMN track_id TEXT DEFAULT ''`); err != nil {
		return fmt.Errorf("add track_id column: %w", err)
	}
	return nil
}

// hasColumn 判断表是否已有指定列.
func (s *Store) hasColumn(ctx context.Context, table, column string) (bool, error) {
	rows, err := s.db.QueryContext(ctx, fmt.Sprintf("PRAGMA table_info(%s)", table))
	if err != nil {
		return false, fmt.Errorf("pragma table_info(%s): %w", table, err)
	}
	defer rows.Close()
	for rows.Next() {
		var cid int
		var name, ctype string
		var notnull int
		var dflt sql.NullString
		var pk int
		if err := rows.Scan(&cid, &name, &ctype, &notnull, &dflt, &pk); err != nil {
			return false, fmt.Errorf("scan pragma: %w", err)
		}
		if name == column {
			return true, nil
		}
	}
	return false, rows.Err()
}

// episodeMigrations 是 Episode 层的建表语句 (契约 §3.1-§3.5).
//
// 全部 CREATE ... IF NOT EXISTS ⇒ 幂等.
// FTS5 虚表与触发器用单独的错误处理 (虚表在无 fts5 的构建里会失败,
// 此时整个 Episode 层降级为"无全文检索", 但表本身仍可用).
var episodeMigrations = []string{
	// ── §3.1 episodes ──
	`CREATE TABLE IF NOT EXISTS episodes (
    id                TEXT PRIMARY KEY,
    camera_id         TEXT NOT NULL,
    node_id           TEXT,
    site_id           TEXT,
    zone              TEXT,

    -- ★ 2026-11-04 (bug #episode-zone-always-empty):
    --   结构化空间列. **必须写进 CREATE TABLE**, 否则新装的库
    --   (episodes 表还不存在) 会在 migrateEpisodeSpatial 里 ALTER 一个
    --   不存在的表而失败 ⇒ Worker 启动即崩.
    --   存量库由 migrateEpisodeSpatial 的 ALTER TABLE ADD COLUMN 补齐.
    zone_id           TEXT,
    site_name         TEXT DEFAULT '',
    zone_path         TEXT DEFAULT '',

    started_at        INTEGER NOT NULL,
    ended_at          INTEGER NOT NULL,
    duration_ms       INTEGER NOT NULL DEFAULT 0,

    title             TEXT NOT NULL DEFAULT '',
    summary           TEXT NOT NULL DEFAULT '',
    outcome_type      TEXT NOT NULL DEFAULT 'unknown',
    outcome_label     TEXT NOT NULL DEFAULT '',
    outcome_severity  TEXT NOT NULL DEFAULT 'info',
    outcome_resolved  INTEGER NOT NULL DEFAULT 0,
    outcome_score     REAL NOT NULL DEFAULT 0,

    sop_recipe_id     TEXT,
    sop_step_key      TEXT,

    tags              TEXT DEFAULT '[]',
    evidence_ids      TEXT DEFAULT '[]',
    case_ids          TEXT DEFAULT '[]',

    embedding_status  TEXT NOT NULL DEFAULT 'none',

    quality           TEXT DEFAULT '{}',
    status            TEXT NOT NULL DEFAULT 'draft',
    supersedes_id     TEXT,
    superseded_by_id  TEXT,

    expires_at        INTEGER NOT NULL DEFAULT 0,

    created_at        INTEGER NOT NULL,
    updated_at        INTEGER NOT NULL
)`,
	`CREATE INDEX IF NOT EXISTS idx_episodes_camera_time ON episodes(camera_id, started_at DESC)`,
	`CREATE INDEX IF NOT EXISTS idx_episodes_node_time ON episodes(node_id, started_at DESC)`,
	`CREATE INDEX IF NOT EXISTS idx_episodes_started ON episodes(started_at DESC)`,
	`CREATE INDEX IF NOT EXISTS idx_episodes_status ON episodes(status)`,
	`CREATE INDEX IF NOT EXISTS idx_episodes_outcome_type ON episodes(outcome_type)`,
	`CREATE INDEX IF NOT EXISTS idx_episodes_outcome_sev ON episodes(outcome_severity, started_at DESC)`,
	`CREATE INDEX IF NOT EXISTS idx_episodes_supersedes ON episodes(supersedes_id)`,
	`CREATE INDEX IF NOT EXISTS idx_episodes_expires ON episodes(expires_at) WHERE expires_at > 0`,
	`CREATE INDEX IF NOT EXISTS idx_episodes_embedding ON episodes(embedding_status)`,
	// ★ 2026-11-03 (bug #episode-location-search-timeout):
	//
	//	zone 索引 —— 让"按位置检索 Episode"走索引而非全表扫描.
	//
	//	★ 为什么必需:
	//	  `zone LIKE '%东门%'` 无法用 B-tree 索引 (前导通配符)
	//	  ⇒ 实测 EXPLAIN: `SCAN episodes USING INDEX idx_episodes_started` (全扫 126k 行)
	//	  ⇒ 单次查询 >30s ⇒ Hub 侧必然 "context deadline exceeded"
	//	  ⇒ Episode 检索永远失败 ⇒ episode_chunks 恒为 0.
	//
	//	★ 索引列顺序 (zone, started_at DESC) 的理由:
	//	  ① zone 等值查询用首列定位 ⇒ 走索引.
	//	  ② 同一 zone 下按时间倒序取 ⇒ 第二列免排序.
	//	  ⇒ 覆盖"某位置最近的事件"这一主查询形态.
	//
	//	★ 为什么不需要覆盖索引:
	//	  查询还要回表取 title/summary 等 ⇒ 覆盖收益有限,
	//	  而索引体积会显著膨胀 (126k 行 × 多列) ⇒ 不划算.
	`CREATE INDEX IF NOT EXISTS idx_episodes_zone ON episodes(zone, started_at DESC)`,

	// ── 2026-11-04: 结构化空间索引 ──
	//
	//   ★ 为什么需要 (与 idx_episodes_zone 的区别):
	//
	//     idx_episodes_zone   : (zone 文本, started_at)  —— 支持自由文本 LIKE 的**前缀**
	//     idx_episodes_zone_id: (zone_id 标识, started_at) —— 支持**精确等值**过滤
	//
	//   ★ 为什么 zone_id 索引是"精确过滤"的正解:
	//
	//     用户问 "东门" 时, 权威答案是 zone_id='zone-xxx' (一个确定的值).
	//     用等值查询走 B-tree ⇒ 无论表有 12 万还是 1200 万行都是毫秒级.
	//     而自由文本 LIKE '%东门%' 永远只能全表扫 (前导通配符).
	//
	//   ★ 列顺序 (zone_id, started_at DESC) 的理由:
	//     ① zone_id 等值定位 (首列) ⇒ 走索引定位
	//     ② 同区域按时间倒序 ⇒ 第二列免排序
	//     ⇒ 覆盖"某区域最近的事件"这一主查询形态.
	//
	//   ★ site_id 索引: 支持"某站点发生过什么"的跨区域聚合.
	`CREATE INDEX IF NOT EXISTS idx_episodes_zone_id ON episodes(zone_id, started_at DESC)`,
	`CREATE INDEX IF NOT EXISTS idx_episodes_site_id ON episodes(site_id, started_at DESC)`,

	// ── §3.2 episode_actors ──
	`CREATE TABLE IF NOT EXISTS episode_actors (
    id            INTEGER PRIMARY KEY AUTOINCREMENT,
    episode_id    TEXT NOT NULL,
    track_id      INTEGER NOT NULL DEFAULT -1,
    class_name    TEXT NOT NULL DEFAULT '',
    class_zh_name TEXT NOT NULL DEFAULT '',
    role          TEXT NOT NULL DEFAULT 'unknown',
    first_seen    INTEGER NOT NULL,
    last_seen     INTEGER NOT NULL,
    appear_count  INTEGER NOT NULL DEFAULT 0,
    appearance    TEXT NOT NULL DEFAULT '',
    confidence    REAL NOT NULL DEFAULT 0,
    FOREIGN KEY (episode_id) REFERENCES episodes(id) ON DELETE CASCADE
)`,
	`CREATE INDEX IF NOT EXISTS idx_ep_actors_episode ON episode_actors(episode_id)`,
	`CREATE INDEX IF NOT EXISTS idx_ep_actors_zh_time ON episode_actors(class_zh_name, first_seen DESC)`,
	`CREATE INDEX IF NOT EXISTS idx_ep_actors_track ON episode_actors(track_id)`,
	`CREATE INDEX IF NOT EXISTS idx_ep_actors_role ON episode_actors(role)`,

	// ── §3.3 episode_actions ──
	`CREATE TABLE IF NOT EXISTS episode_actions (
    id           INTEGER PRIMARY KEY AUTOINCREMENT,
    episode_id   TEXT NOT NULL,
    seq          INTEGER NOT NULL DEFAULT 0,
    verb         TEXT NOT NULL DEFAULT '',
    subject      TEXT NOT NULL DEFAULT '',
    object       TEXT NOT NULL DEFAULT '',
    direction    TEXT NOT NULL DEFAULT 'static',
    count        INTEGER NOT NULL DEFAULT 1,
    confidence   REAL NOT NULL DEFAULT 0,
    at_offset_ms INTEGER NOT NULL DEFAULT 0,
    FOREIGN KEY (episode_id) REFERENCES episodes(id) ON DELETE CASCADE
)`,
	`CREATE INDEX IF NOT EXISTS idx_ep_actions_episode ON episode_actions(episode_id, seq)`,
	`CREATE INDEX IF NOT EXISTS idx_ep_actions_verb ON episode_actions(verb)`,
	`CREATE INDEX IF NOT EXISTS idx_ep_actions_object ON episode_actions(object)`,

	// ── §3.4 cases ──
	`CREATE TABLE IF NOT EXISTS cases (
    id          TEXT PRIMARY KEY,
    kind        TEXT NOT NULL DEFAULT 'resolution',
    title       TEXT NOT NULL,
    context     TEXT NOT NULL DEFAULT '',
    resolution  TEXT NOT NULL DEFAULT '',
    steps       TEXT DEFAULT '[]',
    talk_track  TEXT NOT NULL DEFAULT '',
    tags        TEXT DEFAULT '[]',
    episode_ids TEXT DEFAULT '[]',
    alert_ids   TEXT DEFAULT '[]',
    recipe_id   TEXT,
    source      TEXT NOT NULL DEFAULT 'human',
    use_count   INTEGER NOT NULL DEFAULT 0,
    hit_rate    REAL NOT NULL DEFAULT 0,
    created_by  TEXT NOT NULL DEFAULT '',
    created_at  INTEGER NOT NULL,
    updated_at  INTEGER NOT NULL
)`,
	`CREATE INDEX IF NOT EXISTS idx_cases_kind ON cases(kind, updated_at DESC)`,
	`CREATE INDEX IF NOT EXISTS idx_cases_source ON cases(source)`,
	`CREATE INDEX IF NOT EXISTS idx_cases_recipe ON cases(recipe_id)`,

	// ── Phase 1 增量水位 (契约 §1.2 增量语义) ──
	//   记录每个 (camera, class) 已处理到的最大 detection (ts, id),
	//   使 consolidator 每次只处理新增数据, 而不是全量重跑.
	`CREATE TABLE IF NOT EXISTS episode_meta (
    key                TEXT PRIMARY KEY,
    last_detection_ts  INTEGER NOT NULL DEFAULT 0,
    last_detection_id  TEXT NOT NULL DEFAULT '',
    updated_at         INTEGER NOT NULL DEFAULT 0
)`,
}

// episodeFTSMigration 是 episodes_fts 虚表与触发器 (契约 §3.5).
//
// 单独处理的原因: FTS5 虚表在**未启用 fts5 build tag** 的构建里会失败.
// 生产构建带 fts5 tag, 但测试/降级构建可能没有 ⇒ 失败时降级为
// "Episode 可写可查, 但无全文检索", 而不是让整个 migrate 失败导致 Worker 起不来.
func (s *Store) initEpisodeFTS(ctx context.Context) error {
	stmts := []string{
		`CREATE VIRTUAL TABLE IF NOT EXISTS episodes_fts USING fts5(
    title,
    summary,
    outcome_label,
    actors,
    actions,
    zone,
    content='',
    tokenize='trigram'
)`,
		`CREATE TRIGGER IF NOT EXISTS episodes_ai AFTER INSERT ON episodes BEGIN
    INSERT INTO episodes_fts(rowid, title, summary, outcome_label, actors, actions, zone)
    SELECT new.rowid, new.title, new.summary, new.outcome_label,
           (SELECT group_concat(class_zh_name || ' ' || COALESCE(appearance,''), ' ')
              FROM episode_actors WHERE episode_id = new.id),
           (SELECT group_concat(verb || ' ' || object, ' ')
              FROM episode_actions WHERE episode_id = new.id),
           COALESCE(new.zone, '');
END`,
		`CREATE TRIGGER IF NOT EXISTS episodes_ad AFTER DELETE ON episodes BEGIN
    INSERT INTO episodes_fts(episodes_fts, rowid, title, summary, outcome_label, actors, actions, zone)
    VALUES ('delete', old.rowid, old.title, old.summary, old.outcome_label, '', '', '');
END`,
		`CREATE TRIGGER IF NOT EXISTS episodes_au AFTER UPDATE ON episodes BEGIN
    INSERT INTO episodes_fts(episodes_fts, rowid, title, summary, outcome_label, actors, actions, zone)
    VALUES ('delete', old.rowid, old.title, old.summary, old.outcome_label, '', '', '');
    INSERT INTO episodes_fts(rowid, title, summary, outcome_label, actors, actions, zone)
    SELECT new.rowid, new.title, new.summary, new.outcome_label,
           (SELECT group_concat(class_zh_name || ' ' || COALESCE(appearance,''), ' ')
              FROM episode_actors WHERE episode_id = new.id),
           (SELECT group_concat(verb || ' ' || object, ' ')
              FROM episode_actions WHERE episode_id = new.id),
           COALESCE(new.zone, '');
END`,
	}
	for _, stmt := range stmts {
		if _, err := s.db.ExecContext(ctx, stmt); err != nil {
			return err
		}
	}
	return nil
}

// episodeSchemaSpec 描述契约 §3.1-§3.4 的期望结构.
//
// 用途: **检测**线上表结构是否与契约一致. 只有"表存在且缺列"才需要迁移.
var episodeSchemaSpec = map[string][]string{
	"episodes": {
		"id", "camera_id", "node_id", "site_id", "zone",
		"started_at", "ended_at", "duration_ms",
		"title", "summary", "outcome_type", "outcome_label", "outcome_severity",
		"outcome_resolved", "outcome_score",
		"sop_recipe_id", "sop_step_key",
		"tags", "evidence_ids", "case_ids",
		"embedding_status", "quality", "status",
		"supersedes_id", "superseded_by_id",
		"expires_at", "created_at", "updated_at",
	},
	"episode_actors": {
		"id", "episode_id", "track_id", "class_name", "class_zh_name", "role",
		"first_seen", "last_seen", "appear_count", "appearance", "confidence",
	},
	"episode_actions": {
		"id", "episode_id", "seq", "verb", "subject", "object",
		"direction", "count", "confidence", "at_offset_ms",
	},
	"cases": {
		"id", "kind", "title", "context", "resolution", "steps", "talk_track",
		"tags", "episode_ids", "alert_ids", "recipe_id", "source",
		"use_count", "hit_rate", "created_by", "created_at", "updated_at",
	},
}

// migrateEpisodeSchema 检测并修正 Episode 层表结构.
//
// 策略 (按数据风险从低到高):
//  1. 表不存在 ⇒ 直接建 (由后续 CREATE TABLE IF NOT EXISTS 完成).
//  2. 表存在且列**完全匹配** ⇒ 不动.
//  3. 表存在但缺列 ⇒ 若表**有数据**, 先把数据归档到 `<table>_legacy_<ts>`,
//     再重建空表 (契约 DDL 是权威, 旧简化结构的数据无法无损映射).
//  4. 表存在但列**不匹配且有数据** ⇒ 同上处理.
//
// 为什么"有数据就归档重建"而不是"逐列 ALTER":
//
//	旧简化 schema 的语义与契约**不同构** (如 start_ts vs started_at 的语义
//	相同, 但 track_id/class_name 在契约里被移到了 episode_actors;
//	duration_s vs duration_ms 单位不同). 逐列 ALTER 会产出**语义混乱**的表
//	—— 能查, 但数据是错的. 契约 DDL 是权威, 宁可归档旧数据也不留错数据.
//	且实测旧表 **0 行**, 归档成本为零.
//
// 为什么归档而不是直接 DROP:
//
//	生产库不能假设"一定是空的". 归档保留了可追溯性,
//	且不违反"绝不用 rsync/不可逆操作"的工程纪律.
func (s *Store) migrateEpisodeSchema(ctx context.Context) error {
	for table, wantCols := range episodeSchemaSpec {
		exists, err := s.tableExists(ctx, table)
		if err != nil {
			return fmt.Errorf("check table %s: %w", table, err)
		}
		if !exists {
			// 不存在 ⇒ 交给 CREATE TABLE IF NOT EXISTS 建.
			continue
		}
		haveCols, err := s.tableColumns(ctx, table)
		if err != nil {
			return fmt.Errorf("read columns of %s: %w", table, err)
		}
		if hasAllColumns(haveCols, wantCols) {
			continue
		}

		// 结构不符 ⇒ 检查是否有数据.
		hasData, err := s.tableHasRows(ctx, table)
		if err != nil {
			return fmt.Errorf("check rows of %s: %w", table, err)
		}
		missing := missingColumns(haveCols, wantCols)

		if hasData {
			archive := fmt.Sprintf("%s_legacy_%d", table, time.Now().Unix())
			logger.Warn().
				Str("table", table).
				Str("archive", archive).
				Int("rows", 1).
				Strs("missing_columns", missing).
				Msg("episode table schema mismatch with contract; archiving old table and recreating")
			if _, err := s.db.ExecContext(ctx,
				fmt.Sprintf("ALTER TABLE %s RENAME TO %s", table, archive)); err != nil {
				return fmt.Errorf("archive table %s: %w", table, err)
			}
			// ★ 归档后必须删除归档表上的旧索引 (2026-10-28 缺陷修复).
			//
			// 为什么: ALTER TABLE ... RENAME TO 会把索引**一起带到归档表**.
			// 若旧索引名与新表要建的索引同名 (如 idx_episodes_camera_time),
			// 后续 CREATE INDEX IF NOT EXISTS 会按**全局名**判重 ⇒ 静默跳过 ⇒
			// 新表**缺索引** ⇒ 生产库查询退化为全表扫 (1600 万行, 性能灾难).
			//
			// 归档表是取证用的, 不需要索引 ⇒ 直接删, 把名字让给新表.
			// (sqlite_autoindex_* 是 PK/UNIQUE 的隐式索引, 不能删也不用删 ——
			// 新表建表时会自动生成自己的, 名字不冲突.)
			if err := s.dropIndexesOf(ctx, archive); err != nil {
				return err
			}
		} else {
			logger.Warn().
				Str("table", table).
				Strs("missing_columns", missing).
				Msg("episode table schema mismatch with contract; recreating empty table")
			if _, err := s.db.ExecContext(ctx,
				fmt.Sprintf("DROP TABLE %s", table)); err != nil {
				return fmt.Errorf("drop table %s: %w", table, err)
			}
		}
	}
	return nil
}

// dropIndexesOf 删除某表上的全部非自动索引.
//
// 用途: 归档表 (RENAME 产物) 上的旧索引会占用索引名,
// 必须清除, 否则新表的同名索引建不出来 (CREATE INDEX IF NOT EXISTS 按名判重).
func (s *Store) dropIndexesOf(ctx context.Context, table string) error {
	rows, err := s.db.QueryContext(ctx,
		`SELECT name FROM sqlite_master WHERE type='index' AND tbl_name = ?`, table)
	if err != nil {
		return fmt.Errorf("list indexes of %s: %w", table, err)
	}
	var names []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			rows.Close()
			return fmt.Errorf("scan index: %w", err)
		}
		names = append(names, name)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, name := range names {
		// 自动索引 (sqlite_autoindex_*) 由 UNIQUE/PK 隐式创建, 不能删.
		if isAutoIndex(name) {
			continue
		}
		logger.Warn().
			Str("table", table).
			Str("index", name).
			Msg("dropping archived table index to free the name for the new table")
		if _, err := s.db.ExecContext(ctx,
			fmt.Sprintf("DROP INDEX IF EXISTS %s", name)); err != nil {
			return fmt.Errorf("drop index %s: %w", name, err)
		}
	}
	return nil
}

// tableExists 判断表是否存在.
func (s *Store) tableExists(ctx context.Context, table string) (bool, error) {
	var name string
	err := s.db.QueryRowContext(ctx,
		`SELECT name FROM sqlite_master WHERE type='table' AND name = ?`, table).Scan(&name)
	if err == sql.ErrNoRows {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, nil
}

// tableColumns 列出表的全部列名.
func (s *Store) tableColumns(ctx context.Context, table string) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, fmt.Sprintf("PRAGMA table_info(%s)", table))
	if err != nil {
		return nil, fmt.Errorf("pragma table_info(%s): %w", table, err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var cid int
		var name, ctype string
		var notnull int
		var dflt sql.NullString
		var pk int
		if err := rows.Scan(&cid, &name, &ctype, &notnull, &dflt, &pk); err != nil {
			return nil, fmt.Errorf("scan pragma: %w", err)
		}
		out = append(out, name)
	}
	return out, rows.Err()
}

// tableHasRows 判断表是否有数据.
func (s *Store) tableHasRows(ctx context.Context, table string) (bool, error) {
	var n int
	// 表名来自内部常量 (episodeSchemaSpec 的 key), 不是用户输入 ⇒ 无注入风险.
	if err := s.db.QueryRowContext(ctx,
		fmt.Sprintf("SELECT COUNT(*) FROM %s", table)).Scan(&n); err != nil {
		return false, fmt.Errorf("count %s: %w", table, err)
	}
	return n > 0, nil
}

// hasAllColumns 判断是否包含全部期望列.
func hasAllColumns(have, want []string) bool {
	for _, w := range want {
		if !containsString(have, w) {
			return false
		}
	}
	return true
}

// missingColumns 返回缺失的列.
func missingColumns(have, want []string) []string {
	var out []string
	for _, w := range want {
		if !containsString(have, w) {
			out = append(out, w)
		}
	}
	return out
}

// isAutoIndex 判断是否为 SQLite 隐式自动索引.
//
// sqlite_autoindex_<table>_<seq> 由 PRIMARY KEY / UNIQUE 约束隐式创建,
// 不可 DROP (会报 "index associated with UNIQUE or PRIMARY KEY
// constraint cannot be dropped"), 且无需 DROP —— 新表建表时会自动
// 生成自己的同类索引, 名字不冲突 (表名不同).
func isAutoIndex(name string) bool {
	const prefix = "sqlite_autoindex_"
	return len(name) >= len(prefix) && name[:len(prefix)] == prefix
}

// containsString 判断切片是否含某字符串.
func containsString(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

// migrateEpisodeSpatial 为 episodes 表**原地**追加结构化空间列.
//
// ★ 2026-11-04 (bug #episode-zone-always-empty 的上游根因修复):
//
//	★ 为什么需要 (而不是继续用自由文本 zone):
//
//	  episodes.zone 是自由文本, 存在三个**原理性**缺陷:
//	    ① 无法表达层级 —— 不知道 "东门" 属于哪个园区/厂房.
//	    ② 无法精确过滤 —— `zone LIKE '%东门%'` 走不了 B-tree 索引,
//	       实测 126k 行全表扫描 >30s ⇒ Hub 侧必然 "context deadline exceeded".
//	    ③ 无法区分同名区域 —— 两个园区都有 "东门" 时无法区分.
//
//	  ⇒ 新增 zone_id (权威标识, 可走索引) + site_id (站点聚合)
//	    + site_name / zone_path (可读层级, 进入语义层).
//
//	★ 为什么**不**并入 episodeSchemaSpec:
//
//	  episodeSchemaSpec 的缺列策略是"归档旧表 + 重建空表"
//	  (见 migrateEpisodeSchema 的说明).
//	  ⇒ 把新列写进 spec 会让生产库的 12 万+ 条 Episode 被归档,
//	    业务数据全部丢失 —— 这是不可接受的.
//
//	  新增列是**纯增量**语义: 不改变任何既有列的含义, 不需要重写数据.
//	  ⇒ 正确做法是 ALTER TABLE ADD COLUMN (SQLite 原生支持, 原地).
//	    重复执行会报 "duplicate column name" ⇒ 视为成功 (幂等).
//
//	★ 为什么 site_name 用 DEFAULT '' 而 site_id 不给默认值:
//
//	  site_id 与既有列 site_id 语义一致 (同一列, 不重复建),
//	  site_name 是**新增的可读名**, 需要 DEFAULT '' 以兼容旧行.
//	  ⇒ 旧行读取时 site_name='' ⇒ 应用层可回退到 site_id.
func (s *Store) migrateEpisodeSpatial(ctx context.Context) error {
	// ★★★ P0 FIX (2026-11-04): 表不存在时**直接返回**, 不能 ALTER.
	//
	//	踩坑经过 (新装环境 Worker 启动即崩):
	//	  migrateEpisodeSpatial 在 episodeMigrations **之前**执行
	//	  (因为索引依赖 zone_id 列存在).
	//	  而 episodes 表本身是由 episodeMigrations 的 CREATE TABLE 建的!
	//	  ⇒ 新库上 episodes 还不存在 ⇒ ALTER TABLE episodes ADD COLUMN
	//	    报 "no such table: episodes" ⇒ NewStore 失败 ⇒ Worker 起不来.
	//
	//	修复 (双保险):
	//	  1) CREATE TABLE episodes 里**已包含** zone_id/site_name/zone_path
	//	     ⇒ 新库不需要 ALTER.
	//	  2) 这里再判一次"表不存在 ⇒ 跳过" ⇒ 无论 CREATE 是否带上这些列,
	//	     新库都不会因为 ALTER 而失败.
	exists, err := s.tableExists(ctx, "episodes")
	if err != nil {
		return fmt.Errorf("check table episodes: %w", err)
	}
	if !exists {
		// 表还不存在 ⇒ 由 episodeMigrations 的 CREATE TABLE 创建
		// (已包含这些列) ⇒ 无需 ALTER.
		logger.Info().
			Msg("episodes table not created yet; skipping spatial column migration (handled by CREATE TABLE)")
		return nil
	}

	// 幂等: 逐列检查, 缺才加.
	//
	//   为什么不用 "ALTER 失败即忽略":
	//     "duplicate column name" 是幂等成功, 但 "database is locked" /
	//     "no such table" 是真错误 ⇒ 不能一并吞掉.
	addCols := []struct {
		name string
		ddl  string
	}{
		{"zone_id", `ALTER TABLE episodes ADD COLUMN zone_id TEXT`},
		{"site_name", `ALTER TABLE episodes ADD COLUMN site_name TEXT DEFAULT ''`},
		{"zone_path", `ALTER TABLE episodes ADD COLUMN zone_path TEXT DEFAULT ''`},
	}
	for _, c := range addCols {
		has, err := s.hasColumn(ctx, "episodes", c.name)
		if err != nil {
			return fmt.Errorf("check episodes.%s: %w", c.name, err)
		}
		if has {
			continue
		}
		if _, err := s.db.ExecContext(ctx, c.ddl); err != nil {
			// 竞态: 另一个实例刚加好 ⇒ duplicate column name 视为成功.
			if strings.Contains(err.Error(), "duplicate column name") {
				continue
			}
			return fmt.Errorf("add episodes.%s: %w", c.name, err)
		}
		logger.Info().Str("column", c.name).Msg("episodes spatial column added")
	}
	return nil
}

// backfillEpisodeSpatial 从 streams 表回填历史 Episode 的空间快照.
//
// ★ 数据流: streams.camera_zone_id / camera_zone_name / camera_site_id /
// camera_site_name / camera_zone_path → episodes.zone_id / site_id /
// site_name / zone_path / zone.
//
// ★ 为什么以 streams 为源:
//
//	streams 是 Hub 下发给 Worker 的**摄像头权威快照** (含空间上下文).
//	episodes.camera_id 与 streams.camera_id 一一对应 ⇒ 可以直接 JOIN.
//
// ★ 为什么回填 zone (文本) 而不是只有 zone_id:
//
//	zone 文本被 FTS5 索引, 且被 RAG 直接消费 (地点锚点).
//	历史 Episode 若只填 zone_id, FTS 检索"东门"仍命中不了它们.
func (s *Store) backfillEpisodeSpatial(ctx context.Context) error {
	// ★ 只回填"缺位置"的行 ⇒ 幂等, 且不覆盖已有的正确值.
	//
	//   条件: episodes.zone_id 为空 ⇒ 尚未被结构化回填过.
	//   (同时覆盖 zone 为空的情况 —— 那正是"从未赋值"的行.)
	if _, err := s.db.ExecContext(ctx, `
		UPDATE episodes SET
			zone_id   = COALESCE(NULLIF((SELECT st.camera_zone_id   FROM streams st WHERE st.camera_id = episodes.camera_id LIMIT 1), ''), zone_id),
			zone      = COALESCE(NULLIF((SELECT st.camera_zone_name  FROM streams st WHERE st.camera_id = episodes.camera_id LIMIT 1), ''),
			                      NULLIF((SELECT st.camera_location   FROM streams st WHERE st.camera_id = episodes.camera_id LIMIT 1), ''), zone),
			site_id   = COALESCE(NULLIF((SELECT st.camera_site_id   FROM streams st WHERE st.camera_id = episodes.camera_id LIMIT 1), ''), site_id),
			site_name = COALESCE(NULLIF((SELECT st.camera_site_name  FROM streams st WHERE st.camera_id = episodes.camera_id LIMIT 1), ''), site_name),
			zone_path = COALESCE(NULLIF((SELECT st.camera_zone_path  FROM streams st WHERE st.camera_id = episodes.camera_id LIMIT 1), ''), zone_path)
		WHERE COALESCE(zone_id, '') = ''
		  AND EXISTS (SELECT 1 FROM streams st WHERE st.camera_id = episodes.camera_id
		                AND (COALESCE(st.camera_zone_id,'')  <> ''
		                  OR COALESCE(st.camera_zone_name,'') <> ''
		                  OR COALESCE(st.camera_location,'')  <> ''))`); err != nil {
		return fmt.Errorf("backfill episodes spatial: %w", err)
	}
	return nil
}

// initEpisodeTables 建 Episode 层表 (幂等).
func (s *Store) initEpisodeTables(ctx context.Context) error {
	// ★ 先做 schema 版本校验与迁移 (2026-10-28 生产事故修复).
	//
	// 为什么必须有这一步: `CREATE TABLE IF NOT EXISTS` 只在表**不存在**时建表,
	// 对**已存在但结构不符**的表**完全无效** ⇒ 旧结构会静默留存,
	// 后续任何引用新列的索引/DDL 都会报 "no such column".
	//
	// 生产实证 (2026-10-28): 第一版部署用简化 schema 建了 episodes/
	// episode_actors/episode_actions; 第二版按契约 §3.1 重建时,
	// CREATE TABLE IF NOT EXISTS 全部跳过, 随后建 idx_episodes_camera_time
	// 报 "no such column: started_at" ⇒ Worker 启动崩溃, 反复重启失败.
	//
	// 教训: 幂等 ≠ 兼容. 幂等只保证"重复执行不报错",
	// 不保证"旧结构被升级". 结构演进必须**显式检测 + 显式迁移**.
	if err := s.migrateEpisodeSchema(ctx); err != nil {
		return fmt.Errorf("migrate episode schema: %w", err)
	}
	// ★ 2026-11-04: 结构化空间列的非破坏性迁移.
	//
	//   必须**在** episodeMigrations **之前**执行:
	//     episodeMigrations 里的索引依赖 zone_id/site_id 列存在.
	//
	//   为什么用独立的 ALTER 而**不**加进 episodeSchemaSpec:
	//     episodeSchemaSpec 缺列 ⇒ 走"归档旧表 + 重建空表"路径
	//     ⇒ 生产库里 12 万+ 条 Episode 会被归档成 legacy 表, 业务数据全丢.
	//     新增列是**纯增量**语义, 不改变既有列的含义
	//     ⇒ 必须用 ALTER TABLE ADD COLUMN (原地加列, 零数据风险).
	if err := s.migrateEpisodeSpatial(ctx); err != nil {
		return fmt.Errorf("migrate episode spatial columns: %w", err)
	}
	for _, stmt := range episodeMigrations {
		if _, err := s.db.ExecContext(ctx, stmt); err != nil {
			return fmt.Errorf("episode migration: %w", err)
		}
	}
	// ★ 2026-11-03: 先检测 episodes_fts 结构是否需要升级 (加 zone 列).
	//
	//   必须在 initEpisodeFTS **之前** 调用:
	//     initEpisodeFTS 对已存在的表是 no-op (IF NOT EXISTS),
	//     ⇒ 旧库不会自动获得 zone 列 ⇒ 必须先重建.
	if err := s.ensureEpisodeFTSColumns(ctx); err != nil {
		// 不阻断: 降级为无 zone 全文检索, Episode 读写仍正常.
		logger.Warn().Err(err).Msg("episodes_fts zone upgrade failed; location search degraded")
	}
	// FTS 失败不阻断: 记录警告, 降级为无全文检索.
	if err := s.initEpisodeFTS(ctx); err != nil {
		logger.Warn().Err(err).Msg("episodes_fts init failed; episode layer degraded to no-full-text-search")
	}
	// ★ 2026-11-04: 回填**历史** Episode 的空间快照.
	//
	//	★ 为什么必须放在 FTS 初始化**之后**:
	//
	//	  episodes_fts 是 external-content 虚表, 其内容由 episodes 表 + 触发器维护.
	//	  回填执行的是 `UPDATE episodes SET zone=...`
	//	  ⇒ 只有触发器已存在时, 该 UPDATE 才会同步刷新 FTS 索引.
	//	  ⇒ 若在 initEpisodeFTS 之前回填 ⇒ 历史行的 zone 进不了全文索引
	//	    ⇒ 用户搜"东门"仍命中不了历史事件 (表面修好了, 实际没修).
	//
	//	★ 为什么必须回填 (而不是只靠新 Episode 慢慢填):
	//
	//	  修复前 episodes.zone 列**从未被赋值** ⇒ 生产库里 12 万+ 条历史
	//	  Episode 的 zone 全空 ⇒ 用户问"东门发生过什么"召回的是**零历史**.
	//	  ⇒ 若不回填, 这个修复只对"部署之后新产生的事件"有效,
	//	    而用户关心的恰恰是历史.
	//
	//	★ 为什么用 SQL UPDATE 而不是逐条 Go 循环:
	//	  12 万行逐条 UPDATE = 12 万次事务 ⇒ 分钟级.
	//	  单条 UPDATE (相关子查询) 是单语句批量更新 ⇒ 秒级.
	//
	//	★ 为什么只在 zone_id 为空时才写:
	//	  幂等 + 不覆盖已有值 (避免重跑覆盖人工修正).
	//
	//	★ 为什么回填失败不阻断启动:
	//	  这是**增强**, 不是必需 ⇒ 失败只记警告.
	if err := s.backfillEpisodeSpatial(ctx); err != nil {
		logger.Warn().Err(err).Msg("episodes spatial backfill failed; historical episodes keep empty zone")
	}
	return nil
}

// ensureEpisodeFTSColumns 检查 episodes_fts 是否包含 zone 列, 缺失则**重建**.
//
// ★ 2026-11-03 (bug #episode-zone-not-searchable):
//
//	为什么需要重建 (而不是 ALTER):
//	  FTS5 虚表**不支持 ALTER TABLE ADD COLUMN**.
//	  且 `CREATE VIRTUAL TABLE IF NOT EXISTS` 对**已存在**的表完全无效
//	  ⇒ 旧库的 episodes_fts 会永久停留在"无 zone 列"结构
//	  ⇒ 即使代码里写了 zone, 也插不进去 (INSERT ... zone 会报 "no such column")
//	  ⇒ 触发器也会因列数不匹配而静默失效.
//
//	★ 为什么必须重建而不是"放弃 zone 索引":
//	  zone 是 Episode 的位置语义. 用户搜 "东门" 应能命中该区域的事件.
//	  没有 zone 索引 ⇒ 地点检索对 Episode 完全失效
//	  (实测: episodes/search?q=东门A区 返回 0 条, 而表里有 1168 条 zone='东门A区').
//
//	★ 为什么重建是安全的:
//	  episodes_fts 是**派生索引** (content='' 外部内容表模式),
//	  不含权威数据 ⇒ 删掉重建不会丢任何信息.
//	  ⇒ 重建后立即从 episodes 全量回填.
//
//	★ 为什么幂等:
//	  每次启动都检查一次; 已含 zone 列则直接返回 (不重建, 避免无谓的全量回填).
func (s *Store) ensureEpisodeFTSColumns(ctx context.Context) error {
	// 查 episodes_fts 的列定义.
	var sqlText string
	err := s.readDBOrMain().QueryRowContext(ctx,
		`SELECT COALESCE(sql, '') FROM sqlite_master WHERE type='table' AND name='episodes_fts'`).Scan(&sqlText)
	if err != nil {
		// 表不存在 ⇒ initEpisodeFTS 会创建, 无需重建.
		return nil
	}
	if strings.Contains(sqlText, "zone") {
		return nil // 已有 zone 列
	}

	logger.Info().Msg("episodes_fts missing zone column; rebuilding derived index")
	// 删除旧触发器与虚表 (均为派生数据).
	for _, stmt := range []string{
		`DROP TRIGGER IF EXISTS episodes_ai`,
		`DROP TRIGGER IF EXISTS episodes_ad`,
		`DROP TRIGGER IF EXISTS episodes_au`,
		`DROP TABLE IF EXISTS episodes_fts`,
	} {
		if _, err := s.db.ExecContext(ctx, stmt); err != nil {
			return fmt.Errorf("drop old episodes_fts: %w", err)
		}
	}
	// 重新建 (含 zone 列).
	if err := s.initEpisodeFTS(ctx); err != nil {
		return fmt.Errorf("recreate episodes_fts: %w", err)
	}
	// 全量回填.
	if _, err := s.db.ExecContext(ctx,
		`INSERT INTO episodes_fts(rowid, title, summary, outcome_label, actors, actions, zone)
		 SELECT e.rowid, COALESCE(e.title,''), COALESCE(e.summary,''), COALESCE(e.outcome_label,''),
		        (SELECT group_concat(class_zh_name || ' ' || COALESCE(appearance,''), ' ')
		           FROM episode_actors WHERE episode_id = e.id),
		        (SELECT group_concat(verb || ' ' || object, ' ')
		           FROM episode_actions WHERE episode_id = e.id),
		        COALESCE(e.zone,'')
		 FROM episodes e`); err != nil {
		return fmt.Errorf("backfill episodes_fts: %w", err)
	}
	logger.Info().Msg("episodes_fts rebuilt with zone column")
	return nil
}

// EpisodeRecord 是 episodes 表的一行 (契约 §3.1 字段).
type EpisodeRecord struct {
	ID       string `json:"id"`
	CameraID string `json:"camera_id"`
	NodeID   string `json:"node_id,omitempty"`
	SiteID   string `json:"site_id,omitempty"`
	Zone     string `json:"zone,omitempty"`

	// ★ 2026-11-04: 结构化空间快照.
	//
	//	ZoneID 是区域**权威标识** (指向 Hub 的 zones 表).
	//	与 Zone (自由文本) 的区别:
	//	  Zone  = 人可读的名字, 会分裂 ("东门" / "东门A区")
	//	  ZoneID = 稳定标识, 精确过滤的唯一正解
	//
	//	★ 为什么是**快照**而不是 JOIN:
	//	  区域归属会变 (摄像头被移到别的区).
	//	  历史 Episode 必须保留**事件发生当时**的归属
	//	  ⇒ 快照写入, 而不是查询时 JOIN 现值.
	ZoneID string `json:"zone_id,omitempty"`
	// SiteName 是站点名 (人类可读), 用于展示与语义层.
	SiteName string `json:"site_name,omitempty"`
	// ZonePath 是层级路径 ("园区A/1 号厂房/东门"), 用于语义层与去歧义.
	ZonePath string `json:"zone_path,omitempty"`

	StartedAt  int64 `json:"started_at"`
	EndedAt    int64 `json:"ended_at"`
	DurationMs int64 `json:"duration_ms"`

	Title           string  `json:"title"`
	Summary         string  `json:"summary"`
	OutcomeType     string  `json:"outcome_type"`
	OutcomeLabel    string  `json:"outcome_label"`
	OutcomeSeverity string  `json:"outcome_severity"`
	OutcomeResolved int     `json:"outcome_resolved"`
	OutcomeScore    float64 `json:"outcome_score"`

	SOPRecipeID string `json:"sop_recipe_id,omitempty"`
	SOPStepKey  string `json:"sop_step_key,omitempty"`

	Tags        []string `json:"tags"`
	EvidenceIDs []string `json:"evidence_ids"`
	CaseIDs     []string `json:"case_ids"`

	EmbeddingStatus string `json:"embedding_status"`

	Quality map[string]any `json:"quality"`
	Status  string         `json:"status"`

	SupersedesID   string `json:"supersedes_id,omitempty"`
	SupersededByID string `json:"superseded_by_id,omitempty"`

	ExpiresAt int64 `json:"expires_at"`
	CreatedAt int64 `json:"created_at"`
	UpdatedAt int64 `json:"updated_at"`
}

// EpisodeActor 是 episode_actors 表的一行 (契约 §3.2).
type EpisodeActor struct {
	EpisodeID   string  `json:"episode_id"`
	TrackID     int64   `json:"track_id"`
	ClassName   string  `json:"class_name"`
	ClassZhName string  `json:"class_zh_name"`
	Role        string  `json:"role"`
	FirstSeen   int64   `json:"first_seen"`
	LastSeen    int64   `json:"last_seen"`
	AppearCount int     `json:"appear_count"`
	Appearance  string  `json:"appearance"`
	Confidence  float64 `json:"confidence"`
}

// EpisodeAction 是 episode_actions 表的一行 (契约 §3.3).
type EpisodeAction struct {
	EpisodeID  string  `json:"episode_id"`
	Seq        int     `json:"seq"`
	Verb       string  `json:"verb"`
	Subject    string  `json:"subject"`
	Object     string  `json:"object"`
	Direction  string  `json:"direction"`
	Count      int     `json:"count"`
	Confidence float64 `json:"confidence"`
	AtOffsetMs int64   `json:"at_offset_ms"`
}

// outcomeLabelValues 是 Episode 的规范事件标签全集.
//
// ★ 2026-11-03: 用于精确匹配判定 (见 SearchEpisodes 的 exactLabel).
//
//	★ 为什么需要"全集"而不是只判断查询串是否等于某个已知值:
//
//	  排序策略是 "outcome_label 精确匹配的记录优先".
//	  若不识别出"用户查的就是一个规范标签", 就无法区分:
//	    q="长时间停留" → 想找"长时间停留"类事件
//	    q="徘徊"       → 想找所有与徘徊相关的
//	  ⇒ 必须知道全集才能判定.
var outcomeLabelValues = []string{
	"短暂经过",
	"长时间停留",
	"长时间徘徊",
	"发生交互",
}

// UpsertEpisode 写入/更新一条 Episode.
//
// 幂等: Episode ID 是确定性派生的, 重复写走 INSERT OR REPLACE ⇒
// 增量重跑不产生重复行 (这是"可对拍"性质的存储层前提).
func (s *Store) UpsertEpisode(ctx context.Context, e *EpisodeRecord) error {
	if e == nil {
		return fmt.Errorf("nil episode")
	}
	if e.CreatedAt == 0 {
		e.CreatedAt = time.Now().Unix()
	}
	e.UpdatedAt = time.Now().Unix()
	if e.Status == "" {
		e.Status = "draft"
	}
	if e.OutcomeType == "" {
		e.OutcomeType = "unknown"
	}
	if e.OutcomeSeverity == "" {
		e.OutcomeSeverity = "info"
	}
	if e.EmbeddingStatus == "" {
		e.EmbeddingStatus = "none"
	}
	if e.Quality == nil {
		e.Quality = map[string]any{}
	}

	tags, _ := json.Marshal(orEmptyStrings(e.Tags))
	evidence, _ := json.Marshal(orEmptyStrings(e.EvidenceIDs))
	cases, _ := json.Marshal(orEmptyStrings(e.CaseIDs))
	quality, _ := json.Marshal(e.Quality)

	_, err := s.db.ExecContext(ctx, `INSERT OR REPLACE INTO episodes (
		id, camera_id, node_id, site_id, zone, zone_id, site_name, zone_path,
		started_at, ended_at, duration_ms,
		title, summary, outcome_type, outcome_label, outcome_severity,
		outcome_resolved, outcome_score,
		sop_recipe_id, sop_step_key,
		tags, evidence_ids, case_ids,
		embedding_status, quality, status,
		supersedes_id, superseded_by_id,
		expires_at, created_at, updated_at
	) VALUES (?,?,?,?,?,?,?,?, ?,?,?, ?,?,?,?,?, ?,?, ?,?, ?,?,?, ?,?,?, ?,?, ?,?,?)`,
		e.ID, e.CameraID, nullIfEmpty(e.NodeID), nullIfEmpty(e.SiteID), nullIfEmpty(e.Zone),
		nullIfEmpty(e.ZoneID), nullIfEmpty(e.SiteName), nullIfEmpty(e.ZonePath),
		e.StartedAt, e.EndedAt, e.DurationMs,
		e.Title, e.Summary, e.OutcomeType, e.OutcomeLabel, e.OutcomeSeverity,
		e.OutcomeResolved, e.OutcomeScore,
		nullIfEmpty(e.SOPRecipeID), nullIfEmpty(e.SOPStepKey),
		string(tags), string(evidence), string(cases),
		e.EmbeddingStatus, string(quality), e.Status,
		nullIfEmpty(e.SupersedesID), nullIfEmpty(e.SupersededByID),
		e.ExpiresAt, e.CreatedAt, e.UpdatedAt)
	if err != nil {
		return fmt.Errorf("upsert episode %s: %w", e.ID, err)
	}
	return nil
}

// UpsertEpisodeActor 写入/更新一个 actor.
func (s *Store) UpsertEpisodeActor(ctx context.Context, a *EpisodeActor) error {
	if a == nil {
		return fmt.Errorf("nil actor")
	}
	_, err := s.db.ExecContext(ctx, `INSERT INTO episode_actors (
		episode_id, track_id, class_name, class_zh_name, role,
		first_seen, last_seen, appear_count, appearance, confidence
	) VALUES (?,?,?,?,?,?,?,?,?,?)`,
		a.EpisodeID, a.TrackID, a.ClassName, a.ClassZhName, a.Role,
		a.FirstSeen, a.LastSeen, a.AppearCount, a.Appearance, a.Confidence)
	if err != nil {
		return fmt.Errorf("upsert actor for %s: %w", a.EpisodeID, err)
	}
	return nil
}

// ClearEpisodeActions 清空某 Episode 的 actions (重写前先清).
//
// ★ 与 ClearEpisodeActors 同构: Episode 是"先写壳, 后补子表"的两阶段流程,
//
//	直接追加会在重跑时累积重复 action.
func (s *Store) ClearEpisodeActions(ctx context.Context, episodeID string) error {
	_, err := s.db.ExecContext(ctx,
		`DELETE FROM episode_actions WHERE episode_id = ?`, episodeID)
	if err != nil {
		return fmt.Errorf("clear actions for %s: %w", episodeID, err)
	}
	return nil
}

// UpsertEpisodeAction 写入一个 action.
//
// ★ 为什么 actions 要落库 (v2.0 WP1-b):
//
//	没有 actions, Episode 只能回答"谁在场", 不能回答"做了什么".
//	而"做了什么"正是 LLM 回答"顾客是否取货"这类问题的唯一依据.
func (s *Store) UpsertEpisodeAction(ctx context.Context, a *EpisodeAction) error {
	if a == nil {
		return fmt.Errorf("nil action")
	}
	_, err := s.db.ExecContext(ctx, `INSERT INTO episode_actions (
		episode_id, seq, verb, subject, object, direction, count, confidence, at_offset_ms
	) VALUES (?,?,?,?,?,?,?,?,?)`,
		a.EpisodeID, a.Seq, a.Verb, a.Subject, a.Object, a.Direction, a.Count,
		a.Confidence, a.AtOffsetMs)
	if err != nil {
		return fmt.Errorf("upsert action for %s: %w", a.EpisodeID, err)
	}
	return nil
}

// ListEpisodeActions 列出某 Episode 的 actions (按 seq 升序).
func (s *Store) ListEpisodeActions(ctx context.Context, episodeID string) ([]*EpisodeAction, error) {
	rows, err := s.readDBOrMain().QueryContext(ctx, `
SELECT episode_id, seq, verb, subject, object, direction, count, confidence, at_offset_ms
FROM episode_actions WHERE episode_id = ? ORDER BY seq ASC, at_offset_ms ASC`, episodeID)
	if err != nil {
		return nil, fmt.Errorf("list actions for %s: %w", episodeID, err)
	}
	defer rows.Close()
	var out []*EpisodeAction
	for rows.Next() {
		var a EpisodeAction
		if err := rows.Scan(&a.EpisodeID, &a.Seq, &a.Verb, &a.Subject, &a.Object,
			&a.Direction, &a.Count, &a.Confidence, &a.AtOffsetMs); err != nil {
			return nil, fmt.Errorf("scan action: %w", err)
		}
		out = append(out, &a)
	}
	return out, rows.Err()
}

// TouchEpisode 触发一次 episodes 行的 UPDATE, 使 FTS 触发器重算索引.
//
// ★ 这是 P0 正确性修复 (审计断点 F1 的 FTS 写序问题) 的核心:
//
//	episodes_ai 触发器在 INSERT **当时**计算 actors/actions 聚合,
//	但 Pipeline 的写入顺序是:
//
//	    UpsertEpisode          → 触发 episodes_ai (此时 actors/actions 为空!)
//	    ClearEpisodeActors
//	    UpsertEpisodeActor     → actors 有了, 但 FTS 已是旧值
//
//	⇒ 首轮 FTS 索引里 actors/actions 永远是空, 直到下一次 UPDATE 触发
//	  episodes_au 才会重算 —— 即"滞后一轮".
//
//	episodes_au 触发器本身是**正确**的 (先 delete 后 insert, 重新聚合),
//	所以修复只需在 actors/actions 写完后补一次 UPDATE.
//
//	★ 为什么用 updated_at 作为触发字段:
//	  episodes_au 是 AFTER UPDATE (不限列), 任何列变化都会触发.
//	  updated_at 语义上就是"这条记录变了", 由它承载触发是自然的.
func (s *Store) TouchEpisode(ctx context.Context, episodeID string, now int64) error {
	_, err := s.db.ExecContext(ctx,
		`UPDATE episodes SET updated_at = ? WHERE id = ?`, now, episodeID)
	if err != nil {
		return fmt.Errorf("touch episode %s: %w", episodeID, err)
	}
	return nil
}

// BackfillEpisodeStatus 回填历史 Episode 的 status 字段.
//
// ★ P0 FIX (2026-10-30, bug #episode-status-always-draft):
//
//	★ 缺陷:
//	  status 语义修复前, 线上 3425 条 Episode 中有 599 条 status='draft'.
//	  其中 473 条其实**叙事完整** (title + summary + actions 齐全,
//	  outcome_type 也不是 unknown) —— 它们只是**在修复前生成**的.
//
//	★ 为什么必须回填 (原理):
//	  status 的语义是"这条 Episode 是否通过了完整性判定".
//	  判定规则 (narrator.go) 只依赖 Episode 自身的数据, **不依赖生成时间**.
//	  ⇒ 对同一份数据, 新旧 Episode 的 status 应当一致.
//	  ⇒ 存量 draft 是一个**状态漂移**, 不是真实的数据缺陷.
//
//	★ 为什么不能靠"重跑管线"来修:
//	  重跑只能覆盖最近的时间窗 (lookback 10 分钟),
//	  599 条历史数据跨越数小时, 重跑代价高且不保证覆盖.
//
//	★ 判定规则 (与 narrator.go 的规则**严格一致**):
//	  - outcome_type NOT IN ('unknown', '')  ← 证据充分
//	  - title <> '' AND summary <> ''        ← 叙事完成
//	  - EXISTS(episode_actions)              ← 有动作
//	  ⇒ 三者同时满足 ⇒ status='verified', 否则保持 'draft'.
//
//	★ 幂等:
//	  只 UPDATE 满足条件的行, 重复执行不会产生额外影响.
//
// ★ 返回实际更新的行数 (便于日志观测).
func (s *Store) BackfillEpisodeStatus(ctx context.Context) (int64, error) {
	res, err := s.db.ExecContext(ctx, `
		UPDATE episodes
		SET status = 'verified'
		WHERE status = 'draft'
			AND outcome_type IS NOT NULL AND outcome_type NOT IN ('', 'unknown')
			AND title IS NOT NULL AND title <> ''
			AND summary IS NOT NULL AND summary <> ''
			AND EXISTS (SELECT 1 FROM episode_actions a WHERE a.episode_id = episodes.id)
	`)
	if err != nil {
		return 0, fmt.Errorf("backfill episode status: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, nil // 某些驱动不返回 RowsAffected, 不算错误
	}
	return n, nil
}

// ClearEpisodeActors 清空某 Episode 的 actors (重写前先清).
//
// 为什么需要: Episode 是"先写壳, 后补 actors"的两阶段流程.
// 若直接追加, 重跑会累积重复 actor.
func (s *Store) ClearEpisodeActors(ctx context.Context, episodeID string) error {
	_, err := s.db.ExecContext(ctx,
		`DELETE FROM episode_actors WHERE episode_id = ?`, episodeID)
	if err != nil {
		return fmt.Errorf("clear actors for %s: %w", episodeID, err)
	}
	return nil
}

// DetectionPageQuery 是游标分页查询参数 (契约 §9.5.1).
type DetectionPageQuery struct {
	// CameraIDs 空 = 全部摄像头.
	CameraIDs []string
	// StartMS / EndMS 时间窗 (毫秒, 闭区间); 0 = 不限.
	StartMS int64
	EndMS   int64
	// CursorTS / CursorID 是游标位置 (keyset pagination).
	//
	// ★ 语义: 取 (timestamp > CursorTS) OR
	//	(timestamp == CursorTS AND id > CursorID) 的记录.
	//	⇒ 排序键唯一 ⇒ 不漏行不重复.
	CursorTS int64
	CursorID string
	// Limit 是最大返回条数.
	Limit int
}

// PageDetections 按游标分页拉取 detection.
//
// ★ 排序固定 `timestamp ASC, id ASC` (契约 §9.5.1).
//
//	★ 为什么用 keyset 而不是 OFFSET:
//	  OFFSET N 在**并发写入**下会漏行/重复行.
//	  detection 是持续写入的 (视频流), Hub 拉取期间新数据不断进来.
//	  keyset 定位到具体位置 ⇒ 与写入无关 ⇒ 稳定.
func (s *Store) PageDetections(ctx context.Context, q DetectionPageQuery) ([]*Detection, error) {
	// ★ P0 FIX (2026-11-04, bug #shutdown-timeout-restart-loop):
	//   绑定 lifecycleCtx ⇒ 关停时立即中止, 不拖垮 HTTP 关停.
	//   (该端点历史上是"全表扫"重灾区, 见上方注释)
	ctx, cancel := withReadTimeout(ctx, s.lifecycleCtx)
	defer cancel()

	if q.Limit <= 0 {
		q.Limit = 1000
	}
	sqlStr := `
SELECT id, camera_id, stream_id, timestamp, class_id, class_name, class_zh_name,
       confidence, bbox_x1, bbox_y1, bbox_x2, bbox_y2,
       COALESCE(description,''), COALESCE(thumbnail_url,''), video_clip_url,
       created_at, expires_at, COALESCE(track_id, '')
FROM detections
WHERE 1=1`
	args := []any{}
	if len(q.CameraIDs) > 0 {
		sqlStr += ` AND camera_id IN (` + placeholders(len(q.CameraIDs)) + `)`
		for _, c := range q.CameraIDs {
			args = append(args, c)
		}
	}
	if q.StartMS > 0 {
		sqlStr += ` AND timestamp >= ?`
		args = append(args, q.StartMS)
	}
	if q.EndMS > 0 {
		sqlStr += ` AND timestamp <= ?`
		args = append(args, q.EndMS)
	}
	// ★ 游标条件: **行值比较** (timestamp, id) > (?, ?).
	//
	//	★★★ 为什么用行值比较而不是 OR 展开 (2026-10-30 线上事故的直接教训):
	//
	//	  OR 展开形式:
	//	    WHERE timestamp > ? OR (timestamp = ? AND id > ?)
	//
	//	  SQLite 的查询规划器**无法**把它优化成对 (timestamp, id) 复合索引的
	//	  range scan ⇒ 它退化成全表扫描 ⇒ 在 20G / 1660 万行的表上
	//	  一次请求把内存打满 512MB 上限 ⇒ **进程被 OOM-kill**
	//	  ⇒ 服务进入重启循环 (端口不监听) ⇒ 整个 Worker 不可用.
	//
	//	  行值比较形式:
	//	    WHERE (timestamp, id) > (?, ?)
	//
	//	  SQLite 3.15+ 会把它**直接**映射为索引的 range scan
	//	  (SQLite 3.46.1 实测支持) ⇒ 只扫描游标之后的部分 ⇒ 内存有界.
	//
	//	★ 语义等价性证明:
	//	  (t1,i1) > (t2,i2) 在字典序下 ⟺
	//	    t1 > t2 OR (t1 = t2 AND i1 > i2)
	//	  ⇒ 与 OR 展开**完全等价**, 但前者可被索引优化.
	//
	//	★ 前置条件: 需要 (timestamp, id) 复合索引.
	//	  若索引不存在, 行值比较依然**语义正确** (只是慢),
	//	  ⇒ 正确性不依赖索引 (fail-safe).
	if q.CursorID != "" {
		sqlStr += ` AND (timestamp, id) > (?, ?)`
		args = append(args, q.CursorTS, q.CursorID)
	}
	// ★ 排序键 (timestamp, id) 必须与游标语义**完全一致**, 否则翻页会漏行/重复.
	//
	//	★ 索引利用 (性能):
	//	  idx_detections_ts_id (timestamp, id) 完全覆盖此 ORDER BY
	//	  ⇒ 无需 TEMP B-TREE, 且 LIMIT 可提前终止扫描.
	sqlStr += ` ORDER BY timestamp ASC, id ASC LIMIT ?`
	args = append(args, q.Limit)

	rows, err := s.readDBOrMain().QueryContext(ctx, sqlStr, args...)
	if err != nil {
		return nil, fmt.Errorf("page detections: %w", err)
	}
	defer rows.Close()
	var out []*Detection
	for rows.Next() {
		d, err := scanDetectionPage(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

// scanDetectionPage 扫描一行 detection.
//
// ★ created_at 是 INTEGER (Unix 秒) —— 与 detections 表的 DDL 一致:
//
//	`created_at INTEGER DEFAULT (strftime('%s', 'now'))`.
//	⚠️ 不要扫进 time.Time —— SQLite driver 不做类型转换, 会报
//	"unsupported Scan, storing driver.Value type int64 into type *time.Time".
func scanDetectionPage(rows *sql.Rows) (*Detection, error) {
	var d Detection
	var desc, thumb sql.NullString
	var clip sql.NullString
	var createdAt int64
	if err := rows.Scan(&d.ID, &d.CameraID, &d.StreamID, &d.Timestamp, &d.ClassID,
		&d.ClassName, &d.ClassZhName, &d.Confidence,
		&d.BBoxX1, &d.BBoxY1, &d.BBoxX2, &d.BBoxY2,
		&desc, &thumb, &clip, &createdAt, &d.ExpiresAt, &d.TrackID); err != nil {
		return nil, fmt.Errorf("scan detection page: %w", err)
	}
	d.Description = desc.String
	d.ThumbnailURL = thumb.String
	if clip.Valid {
		v := clip.String
		d.VideoClipURL = &v
	}
	d.CreatedAt = time.Unix(createdAt, 0)
	return &d, nil
}

// placeholders 生成 "?,?,?" 形式的占位符.
// (store.go 里已有同名实现, 此处不再重复定义.)

// SetEpisodeTrackIDs 批量把 track_id 回写到 detections.
//
// 为什么用参数化批量 UPDATE 而不是拼接 SQL:
//   - 拼接会有注入风险 (即便 id 来自内部, 也不应依赖"来源可信"的假设);
//   - 批量事务比逐条 UPDATE 快几个数量级 (回填量级是十万级).
//
// 为什么分批: SQLite 单事务持有的写锁有限, 一次更新十万行会长时间阻塞读.
// 分批提交让读请求能穿插进来.
func (s *Store) SetEpisodeTrackIDs(ctx context.Context, pairs map[string]string, batchSize int) (int, error) {
	if len(pairs) == 0 {
		return 0, nil
	}
	if batchSize <= 0 {
		batchSize = 500
	}
	// 先物化成切片: map 的迭代顺序随机, 直接按 map 分批会得到**不确定的**
	// 分批边界 (虽然 UPDATE 本身幂等, 但不确定性会让"哪一批失败"不可复现).
	batch := make([][2]string, 0, len(pairs))
	for detID, trackID := range pairs {
		batch = append(batch, [2]string{detID, trackID})
	}
	// 排序: 让分批边界确定 ⇒ 失败可复现、可续跑.
	sort.Slice(batch, func(i, j int) bool { return batch[i][0] < batch[j][0] })

	updated := 0
	for done := 0; done < len(batch); done += batchSize {
		end := done + batchSize
		if end > len(batch) {
			end = len(batch)
		}
		n, err := s.execTrackIDBatch(ctx, batch[done:end])
		if err != nil {
			return updated, err
		}
		updated += n
	}
	return updated, nil
}

// execTrackIDBatch 在单个事务里写一批 track_id.
func (s *Store) execTrackIDBatch(ctx context.Context, batch [][2]string) (int, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, fmt.Errorf("begin tx: %w", err)
	}
	stmt, err := tx.PrepareContext(ctx, `UPDATE detections SET track_id = ? WHERE id = ?`)
	if err != nil {
		_ = tx.Rollback()
		return 0, fmt.Errorf("prepare update: %w", err)
	}
	defer stmt.Close()
	updated := 0
	for _, p := range batch {
		res, err := stmt.ExecContext(ctx, p[1], p[0])
		if err != nil {
			_ = tx.Rollback()
			return updated, fmt.Errorf("update track_id for %s: %w", p[0], err)
		}
		if n, err := res.RowsAffected(); err == nil {
			updated += int(n)
		}
	}
	if err := tx.Commit(); err != nil {
		return updated, fmt.Errorf("commit batch: %w", err)
	}
	return updated, nil
}

// GetEpisode 取单条 Episode.
func (s *Store) GetEpisode(ctx context.Context, id string) (*EpisodeRecord, error) {
	row := s.readDBOrMain().QueryRowContext(ctx, episodeSelect+` WHERE id = ?`, id)
	e, err := scanEpisode(row)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return e, nil
}

// episodeSelect 是 episodes 的统一 SELECT 列表 (避免各处列序漂移).
const episodeSelect = `SELECT
	id, camera_id, COALESCE(node_id,''), COALESCE(site_id,''), COALESCE(zone,''),
	COALESCE(zone_id,''), COALESCE(site_name,''), COALESCE(zone_path,''),
	started_at, ended_at, duration_ms,
	title, summary, outcome_type, outcome_label, outcome_severity,
	outcome_resolved, outcome_score,
	COALESCE(sop_recipe_id,''), COALESCE(sop_step_key,''),
	COALESCE(tags,'[]'), COALESCE(evidence_ids,'[]'), COALESCE(case_ids,'[]'),
	embedding_status, COALESCE(quality,'{}'), status,
	COALESCE(supersedes_id,''), COALESCE(superseded_by_id,''),
	expires_at, created_at, updated_at FROM episodes`

// episodeSelectColumns 是 episodes 的列列表 (带表别名 e).
//
// ★ 为什么与 episodeSelect 分开:
//
//	episodeSelect 自带 "SELECT ... FROM episodes" 且**不带别名**;
//	SearchEpisodes 需要 join FTS 子查询, 必须用别名 e.*,
//	且列顺序必须与 scanEpisode 完全一致 ⇒ 集中定义避免漂移.
const episodeSelectColumns = `e.id, e.camera_id, COALESCE(e.node_id,''), COALESCE(e.site_id,''),
	COALESCE(e.zone,''),
	COALESCE(e.zone_id,''), COALESCE(e.site_name,''), COALESCE(e.zone_path,''),
	e.started_at, e.ended_at, e.duration_ms,
	e.title, e.summary, e.outcome_type, e.outcome_label, e.outcome_severity,
	e.outcome_resolved, e.outcome_score,
	COALESCE(e.sop_recipe_id,''), COALESCE(e.sop_step_key,''),
	COALESCE(e.tags,'[]'), COALESCE(e.evidence_ids,'[]'), COALESCE(e.case_ids,'[]'),
	e.embedding_status, COALESCE(e.quality,'{}'), e.status,
	COALESCE(e.supersedes_id,''), COALESCE(e.superseded_by_id,''),
	e.expires_at, e.created_at, e.updated_at`

// ListEpisodes 按摄像头与时间窗列出 Episode.
//
// 时间条件用**相交**语义 (end_ts >= time_start AND start_ts <= time_end):
// Episode 是区间对象, 跨窗口的 Episode 也应被召回.

// SearchEpisodes 按关键词全文检索 Episode (v2.0 WP1-d).
//
// ★ 为什么必须做"短词 LIKE 降级":
//
//	episodes_fts 用 trigram 分词器 (见建表语句 tokenize='trigram').
//	trigram 要求**至少 3 个字符**才能构成一个 token, 于是:
//
//	    MATCH "顾客"    → 0 命中 (2 字)
//	    MATCH "顾客在"  → 1 命中 (3 字)
//	    MATCH "货架"    → 0 命中
//	    MATCH "长时间停留" → 1 命中
//
//	⇒ 中文 2 字词 (绝大多数业务关键词: 顾客/货架/跌倒/徘徊) 在 FTS 里
//	  **完全查不到**. 若只提供 MATCH 接口, 用户搜"顾客"会得到空结果,
//	  于是"知识层"实际上不可用.
//
//	降级策略:
//	  - token 长度 ≥ 3 ⇒ 用 FTS MATCH (快, 有分词语义);
//	  - token 长度 < 3 ⇒ 用 LIKE '%token%' (慢, 但能召回).
//
//	★ 为什么 LIKE 降级是可接受的:
//	  它只用于**短词**, 且短词的选择性很低, 配合其它条件 (camera/time)
//	  与 limit, 代价可控. 而"查不到"是不可接受的 —— 那是功能缺失.
//
//	★ 为什么保留 MATCH 作为主路径:
//	  LIKE 不分词, "长时间停留"这种长查询用 LIKE 会漏召回
//	  (存的是"停留2分钟"之类), 而 MATCH 能处理.
func (s *Store) SearchEpisodes(ctx context.Context, keyword, cameraID string,
	start, end int64, limit int) ([]*EpisodeRecord, error) {
	cameras := []string{}
	if cameraID != "" {
		cameras = append(cameras, cameraID)
	}
	return s.SearchEpisodesByCameras(ctx, keyword, cameras, start, end, limit)
}

// SearchEpisodesByCameras 按**多个**摄像头检索 Episode.
//
// ★ P0 FIX (2026-10-30, bug #episode-query-single-camera-only):
//
//	★ 缺陷:
//	  原实现只接受单个 cameraID, 且是**精确等值**过滤.
//	  ⇒ Hub 侧传 camera_ids 数组时 (前端允许多选),
//	    要么只能取第一个 (范围过窄), 要么传空 (范围过宽, 越权返回别的摄像头).
//
//	★ 为什么必须支持多摄像头 (原理):
//	  用户的自然查询是"**这些**摄像头里刚才发生了什么",
//	  范围是一个集合. 单摄像头 API 迫使上层做 N 次查询再合并,
//	  既慢又容易漏 (合并逻辑分散在调用方).
//
//	★ 语义 (与单摄像头保持一致):
//	  - cameraIDs 为空 ⇒ 不限摄像头
//	  - 非空 ⇒ IN 语义 (交集), 不是并集
//
//	★ 安全性:
//	  IN 列表用参数占位符绑定, **不**做字符串拼接 ⇒ 无注入风险.
func (s *Store) SearchEpisodesByCameras(ctx context.Context, keyword string, cameraIDs []string,
	start, end int64, limit int) ([]*EpisodeRecord, error) {
	if limit <= 0 {
		limit = 50
	}
	if limit > 500 {
		limit = 500
	}
	kw := strings.TrimSpace(keyword)
	if kw == "" {
		return s.ListEpisodesByCameras(ctx, cameraIDs, start, end, limit)
	}

	// ★ 2026-11-03 (bug #episode-search-no-cjk-tokenization):
	//
	//	原实现用 tokenizeQuery (只按标点/空白切分, **不做中文分词**),
	//	导致 "门口徘徊" 被当成**单个 4 字 token**:
	//	  → len(runes)>=3 成立 ⇒ 走 episodes_fts trigram 分支
	//	  → trigram 要求字面 3-gram 子串, "门口徘徊" 在 title/summary 中不存在
	//	  ⇒ 命中 0, 且**永不到 LIKE 分支** (因为 len>=3 已决定走 FTS).
	//
	//	生产实测 (2026-11-03):
	//	  episodes_fts MATCH '徘徊'   => 0      (trigram 不支持 2 字)
	//	  episodes_fts MATCH '人经过' => 107750 (3 字可命中)
	//	  LIKE '%徘徊%'               => 942    (数据确实存在!)
	//	  Worker 端点 q='徘徊'    => 3 条 ("人徘徊 3分17秒")
	//	  Worker 端点 q='门口徘徊'=> 0 条   ← 用户最自然的查询形态失效
	//
	//	★ 修复: 复用 detection 侧**同一套**分词器 splitSearchTokens
	//	  (内部有中文词典最长匹配, 词典含 "徘徊"/"门口"/"停留"),
	//	  并保留 tokenizeQuery 作为兜底 (纯英文/数字场景).
	//
	//	★ 为什么必须同源而不是各写一套:
	//	  两层的检索语义必须一致 —— 否则用户搜同一个词,
	//	  detection 层能召回而 episode 层不能, 表现为"知识层数据在但搜不到",
	//	  是最难排查的一类不一致.
	//	  (detection 侧: store.go splitSearchTokens + dictWordSet)
	tokens := splitSearchTokens(kw)
	if len(tokens) == 0 {
		tokens = tokenizeQuery(kw)
	}
	if len(tokens) == 0 {
		return s.ListEpisodesByCameras(ctx, cameraIDs, start, end, limit)
	}

	// ★ 2026-11-03 (bug #episode-outcome-label-not-prioritized):
	//
	//	计算"精确的 outcome_label" (若查询词本身就是一个规范事件标签).
	//
	//	用于 ORDER BY 的优先级判定:
	//	  outcome_label 精确匹配 ⇒ 该记录是用户所问事件的**权威样本**
	//	  ⇒ 排在最前.
	//
	//	★ 判定方式: 查询串**去空格后**等于某个规范标签.
	//	  不用 token 匹配, 因为 "长时间停留" 会被切成 ["长时间停留","停留"],
	//	  需用**原串**才能识别出用户问的是整个标签.
	//
	//	★ 规范标签全集 (与 Episode 生成端保持一致):
	//	  见 outcomeLabelValues.
	exactLabel := ""
	trimmed := strings.TrimSpace(kw)
	for _, lbl := range outcomeLabelValues {
		if trimmed == lbl {
			exactLabel = lbl
			break
		}
	}

	// 每个 token 独立匹配: 长 token 走 FTS, 短 token 走 LIKE.
	// ★ 用 OR 语义: 任一 token 命中即返回 (召回优先, 排序交给上层).
	//
	// ★ 2026-11-03 (bug #episode-fts-no-like-fallback):
	//
	//	原实现: len(runes)>=3 的 token **只**走 FTS, 短 token 才走 LIKE.
	//	⇒ 一旦某个长 token 在 episodes_fts 里字面不存在 (trigram 要求 3-gram 子串),
	//	  该 token 的召回**恒为 0**, 且**没有任何降级路径**.
	//	⇒ 表现为"知识层数据确实在库里, 但这个查询就是搜不到".
	//
	//	★ 修复: 对**所有** token 都附加 LIKE 子句, 与 FTS 子句 OR 组合.
	//
	//	★ 为什么 FTS 与 LIKE 可以 OR 而不冲突:
	//	  trigram MATCH '"abc"' 的语义 ≈ 子串包含 (abc 需 >=3 字符);
	//	  LIKE '%abc%' 是子串包含.
	//	  ⇒ 两者谓词语义一致, OR 之后只是**放宽了长度下限**, 不引入假阳性
	//	     (LIKE 仍是精确子串匹配, 不是分词模糊匹配).
	//
	//	★ 为什么不用"先查 FTS, 0 结果再查 LIKE"两次查询:
	//	  两次往返 = 2 倍延迟; 单条 SQL 一次扫描完成, 语义等价.
	//	  episodes 表当前 ~12 万行, LIKE 扫描代价可接受.
	//
	//	★ 性能护栏: LIKE 只作用在 title/summary/outcome_label 三个**文本列**上,
	//	  不涉及 19M 行的 detections 表.
	clauses := make([]string, 0, len(tokens))
	args := []any{}
	for _, tok := range tokens {
		like := "%" + tok + "%"
		if len([]rune(tok)) >= 3 {
			// FTS 分支 (快, 且支持 bm25 排序) — token 需转义 FTS5 特殊字符.
			//
			// ★ 转义是必需的: 未转义时, 含 `"` `(` `)` `*` `:` 等字符的
			//   查询会让 episodes_fts MATCH 抛语法错误,
			//   而整个搜索是**一条 SQL** ⇒ 语法错误会连带整条查询失败,
			//   表现为"一个特殊字符就让整个搜索 500/空", 而不是"该 token 无结果".
			ftsTok := strings.NewReplacer(`"`, `""`, `(`, `(`, `)`, `)`).Replace(tok)
			clauses = append(clauses,
				`e.rowid IN (SELECT rowid FROM episodes_fts WHERE episodes_fts MATCH ?)`)
			args = append(args, `"`+ftsTok+`"`)
			// LIKE 兜底分支 (与 FTS OR 组合)
			//
			// ★ 2026-11-03 (bug #episode-zone-not-searchable):
			//   加 e.zone ⇒ 地点词 ("东门") 也能命中该区域的事件.
			//   依据: zone 是 Episode 的位置语义, 用户按地点检索是核心用例.
			clauses = append(clauses,
				`(e.title LIKE ? OR e.summary LIKE ? OR e.outcome_label LIKE ? OR e.zone LIKE ?)`)
			args = append(args, like, like, like, like)
		} else {
			// LIKE 降级: 在 title/summary/outcome_label/zone 上做子串匹配.
			clauses = append(clauses,
				`(e.title LIKE ? OR e.summary LIKE ? OR e.outcome_label LIKE ? OR e.zone LIKE ?)`)
			args = append(args, like, like, like, like)
		}
	}

	q := `SELECT ` + episodeSelectColumns + ` FROM episodes e WHERE (` +
		strings.Join(clauses, " OR ") + `)`
	if len(cameraIDs) > 0 {
		// ★ 参数化 IN: 占位符数量与元素个数严格一致.
		ph := make([]string, 0, len(cameraIDs))
		for _, cid := range cameraIDs {
			if cid == "" {
				continue
			}
			ph = append(ph, "?")
			args = append(args, cid)
		}
		if len(ph) > 0 {
			q += ` AND e.camera_id IN (` + strings.Join(ph, ",") + `)`
		}
	}
	if start > 0 {
		q += ` AND e.ended_at >= ?`
		args = append(args, start)
	}
	if end > 0 {
		q += ` AND e.started_at <= ?`
		args = append(args, end)
	}
	// ★ 2026-11-03 (bug #episode-outcome-label-not-prioritized):
	//
	//	排序: outcome_label **精确匹配**的记录优先, 其次按时间倒序.
	//
	//	★ 为什么必须这样排序 (生产实测):
	//
	//	  查询 "长时间停留":
	//	    episodes 表真实分布: 短暂经过 93888 / 长时间停留 26515 / 长时间徘徊 1140
	//	    即"长时间停留"有 2.6 万条真实记录.
	//
	//	  但纯按时间倒序返回的是:
	//	    短暂经过 | 公交车经过 5秒
	//	    短暂经过 | 汽车经过 5秒
	//	    ...
	//	  ⇒ **一条"长时间停留"都没返回**, 全部是"短暂经过".
	//
	//	★ 原理:
	//	  检索是 OR 语义 (任一 token 命中即返回), 且 summary 里
	//	  "…停留5秒…" 这类措辞使"短暂经过"类记录同样命中 "停留" token.
	//	  ⇒ 命中集合里混入了**语义相反**的记录.
	//	  ⇒ 仅靠时间排序无法保证相关性 —— 必须显式提升 outcome_label 的精确匹配.
	//
	//	★ 为什么用 outcome_label 而不是 title/summary:
	//	  outcome_label 是 Episode 层的**规范化事件标签**
	//	  ("长时间停留"/"短暂经过"/"长时间徘徊"/"发生交互"),
	//	  是系统对事件性质的权威判定.
	//	  用户查 "长时间停留" 就是要这个标签 ⇒ 精确命中它即最高相关.
	//
	//	★ 为什么不用 bm25 排序:
	//	  FTS5 的 bm25 需要 MATCH 表达式与查询完全一致,
	//	  而这里是 OR 多 token + LIKE 混合查询 ⇒ 无法用单一 bm25 表达.
	//	  ⇒ 用可判定的 ORDER BY 表达式 (CASE WHEN) 实现.
	//
	//	实现: 用 CASE WHEN 表达"精确命中优先", 再按时间倒序.
	//	  SQLite 的 ORDER BY 支持标量表达式, 且可用参数占位符.
	q += ` ORDER BY CASE WHEN e.outcome_label = ? THEN 0 ELSE 1 END, e.started_at DESC LIMIT ?`
	args = append(args, exactLabel, limit)

	rows, err := s.readDBOrMain().QueryContext(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("search episodes: %w", err)
	}
	defer rows.Close()
	var out []*EpisodeRecord
	for rows.Next() {
		e, err := scanEpisode(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// tokenizeQuery 把查询串切成 token.
//
// ★ 中文没有空格分词, 这里的切分策略:
//
//   - 按空白切 (英文/数字);
//
//   - 中文整段保留为一个 token (交给 MATCH 的 trigram 或 LIKE 处理).
//
//     为什么不用 n-gram 切分:
//     那会让 LIKE 分支对每个 n-gram 都做一次全表扫描, 代价过高;
//     且长 token 的召回由 MATCH 负责, 不需要 n-gram.
func tokenizeQuery(q string) []string {
	fields := strings.FieldsFunc(q, func(r rune) bool {
		return r == ' ' || r == '\t' || r == '\n' || r == ',' || r == '，' ||
			r == ';' || r == '；' || r == '|' || r == '、'
	})
	out := make([]string, 0, len(fields))
	for _, f := range fields {
		f = strings.TrimSpace(f)
		if f != "" {
			out = append(out, f)
		}
	}
	return out
}

func (s *Store) ListEpisodes(ctx context.Context, cameraID string, start, end int64, limit int) ([]*EpisodeRecord, error) {
	cameras := []string{}
	if cameraID != "" {
		cameras = append(cameras, cameraID)
	}
	return s.ListEpisodesByCameras(ctx, cameras, start, end, limit)
}

// EpisodeWindowStats 是一个时间窗内的 Episode 聚合统计.
//
// ★ 为什么需要独立聚合方法 (而不是列出来数):
//
//	ListEpisodesByCameras 的 limit 上限是 500, 而生产 episodes 表已有
//	**91,856 行** (5 天数据量) ⇒ 用 list 再 len() 统计会**严重低估**
//	(实测近 1 天就有 500+ 条被 limit 截断).
//
//	⇒ 环比统计必须走 **COUNT(*) GROUP BY** 的 SQL 聚合, 一次扫描精确计数.
type EpisodeWindowStats struct {
	// Total 是窗口内 Episode 总数 (精确值, 不受 limit 截断).
	Total int `json:"total"`
	// ByOutcomeType 按 outcome_type 分组计数.
	ByOutcomeType map[string]int `json:"by_outcome_type"`
	// ByOutcomeLabel 按 outcome_label (中文标签) 分组计数.
	//
	// ★ 2026-11-02 新增: 为什么必须返回**真实 label** 而不是让上层映射:
	//
	//	生产实测的 outcome_label 取值 (worker.db):
	//	  pass_by→短暂经过, prolonged_stay→长时间停留,
	//	  interacted→发生交互, loitering→长时间徘徊, unknown→(空)
	//
	//	若上层硬编码映射 (outcome_type → 中文), 一旦 Worker 侧改词,
	//	上层就会显示**错误或过时的标签** —— 且无法察觉 (静默漂移).
	//	⇒ 直接返回真实 label, 让标签的正确性由**数据源头**保证.
	ByOutcomeLabel map[string]int `json:"by_outcome_label"`
	// OutcomeTypeLabels 是 outcome_type → 真实中文标签 的映射.
	//
	// ★ 为什么不能只给 ByOutcomeLabel (按 label 聚合的计数):
	//
	//	那样会**丢失** type→label 的对应关系, 上层无法把
	//	"本期 pass_by 的计数" 关联到 "短暂经过" 这个标签.
	//	⇒ 故额外提供 type→label 映射.
	OutcomeTypeLabels map[string]string `json:"outcome_type_labels"`
	// BySeverity 按 outcome_severity 分组计数.
	BySeverity map[string]int `json:"by_severity"`
	// ByCamera 按 camera_id 分组计数 (Top N).
	ByCamera map[string]int `json:"by_camera"`
	// Unresolved 是尚未解决 (outcome_resolved=0) 的数量.
	Unresolved int `json:"unresolved"`
	// AvgDurationMs 是平均持续时长 (毫秒).
	AvgDurationMs int64 `json:"avg_duration_ms"`
}

// CountEpisodesInWindow 按时间窗聚合统计 Episode.
//
// ★ 时间窗口语义 (与 ListEpisodesByCameras **完全一致**):
//
//	ended_at >= start AND started_at <= end   (相交语义)
//
// ★ cameraIDs 为空 ⇒ 不限摄像头 (与 list 语义一致).
//
// ★ 性能: 单条 SQL, 走 (camera_id, started_at) 索引 ⇒ 亚秒级.
func (s *Store) CountEpisodesInWindow(ctx context.Context, cameraIDs []string, start, end int64) (*EpisodeWindowStats, error) {
	stats := &EpisodeWindowStats{
		ByOutcomeType:     map[string]int{},
		ByOutcomeLabel:    map[string]int{},
		OutcomeTypeLabels: map[string]string{},
		BySeverity:        map[string]int{},
		ByCamera:          map[string]int{},
	}

	// 构造摄像头 IN 过滤 (参数化, 无注入风险).
	ph := make([]string, 0, len(cameraIDs))
	args := []any{}
	for _, cid := range cameraIDs {
		if cid == "" {
			continue
		}
		ph = append(ph, "?")
		args = append(args, cid)
	}
	filter := ""
	if len(ph) > 0 {
		filter = ` AND camera_id IN (` + strings.Join(ph, ",") + `)`
	}

	// --- 1) 总数 + 未解决数 + 平均时长 ---
	sumArgs := append([]any{}, args...)
	sumQ := `SELECT COUNT(*), COALESCE(SUM(CASE WHEN outcome_resolved=0 THEN 1 ELSE 0 END),0),
		COALESCE(AVG(duration_ms),0) FROM episodes WHERE 1=1` + filter
	if start > 0 {
		sumQ += ` AND ended_at >= ?`
		sumArgs = append(sumArgs, start)
	}
	if end > 0 {
		sumQ += ` AND started_at <= ?`
		sumArgs = append(sumArgs, end)
	}
	var unresolved sql.NullInt64
	// ★ AVG(duration_ms) 在 SQLite 里返回 **float64**, 必须扫进 float64,
	//   否则会报 "converting driver.Value type float64 to a int64: invalid syntax".
	var avgDur sql.NullFloat64
	if err := s.readDBOrMain().QueryRowContext(ctx, sumQ, sumArgs...).
		Scan(&stats.Total, &unresolved, &avgDur); err != nil {
		return nil, fmt.Errorf("count episodes in window: %w", err)
	}
	stats.Unresolved = int(unresolved.Int64)
	stats.AvgDurationMs = int64(avgDur.Float64)

	// --- 2) 按 outcome_type 分组 ---
	groupQ := `SELECT COALESCE(outcome_type,''), COUNT(*) FROM episodes WHERE 1=1` + filter
	groupArgs := append([]any{}, args...)
	if start > 0 {
		groupQ += ` AND ended_at >= ?`
		groupArgs = append(groupArgs, start)
	}
	if end > 0 {
		groupQ += ` AND started_at <= ?`
		groupArgs = append(groupArgs, end)
	}
	groupQ += ` GROUP BY outcome_type`
	rows, err := s.readDBOrMain().QueryContext(ctx, groupQ, groupArgs...)
	if err != nil {
		return nil, fmt.Errorf("group episodes by outcome_type: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var k string
		var n int
		if err := rows.Scan(&k, &n); err != nil {
			return nil, err
		}
		stats.ByOutcomeType[k] = n
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	// --- 3) 按 outcome_label (真实中文标签) 分组 ---
	//
	// ★ 返回真实 label 而非让上层映射 outcome_type ——
	//   杜绝"Worker 改词 / 上层显示过时标签"的静默漂移.
	labelQ := `SELECT COALESCE(outcome_label,''), COUNT(*) FROM episodes WHERE 1=1` + filter
	labelArgs := append([]any{}, args...)
	if start > 0 {
		labelQ += ` AND ended_at >= ?`
		labelArgs = append(labelArgs, start)
	}
	if end > 0 {
		labelQ += ` AND started_at <= ?`
		labelArgs = append(labelArgs, end)
	}
	labelQ += ` GROUP BY outcome_label`
	labelRows, err := s.readDBOrMain().QueryContext(ctx, labelQ, labelArgs...)
	if err != nil {
		return nil, fmt.Errorf("group episodes by outcome_label: %w", err)
	}
	defer labelRows.Close()
	for labelRows.Next() {
		var k string
		var n int
		if err := labelRows.Scan(&k, &n); err != nil {
			return nil, err
		}
		stats.ByOutcomeLabel[k] = n
	}
	if err := labelRows.Err(); err != nil {
		return nil, err
	}

	// --- 3) 建立 outcome_type → 真实 label 映射 ---
	//
	// ★ 用 GROUP BY outcome_type, outcome_label 取实际对应关系.
	//	同一 type 可能对应多个 label (历史改词), 取**数量最多**的那个,
	//	保证与 ByOutcomeType 的计数口径一致.
	mapQ := `SELECT COALESCE(outcome_type,''), COALESCE(outcome_label,''), COUNT(*)
		FROM episodes WHERE 1=1` + filter
	mapArgs := append([]any{}, args...)
	if start > 0 {
		mapQ += ` AND ended_at >= ?`
		mapArgs = append(mapArgs, start)
	}
	if end > 0 {
		mapQ += ` AND started_at <= ?`
		mapArgs = append(mapArgs, end)
	}
	mapQ += ` GROUP BY outcome_type, outcome_label`
	mapRows, err := s.readDBOrMain().QueryContext(ctx, mapQ, mapArgs...)
	if err != nil {
		return nil, fmt.Errorf("map outcome_type to label: %w", err)
	}
	defer mapRows.Close()
	type typeLabelCount struct {
		label string
		count int
	}
	best := map[string]typeLabelCount{}
	for mapRows.Next() {
		var typ, lbl string
		var n int
		if err := mapRows.Scan(&typ, &lbl, &n); err != nil {
			return nil, err
		}
		if lbl == "" {
			continue
		}
		if cur, ok := best[typ]; !ok || n > cur.count {
			best[typ] = typeLabelCount{label: lbl, count: n}
		}
	}
	if err := mapRows.Err(); err != nil {
		return nil, err
	}
	for typ, v := range best {
		stats.OutcomeTypeLabels[typ] = v.label
	}

	// --- 4) 按 severity 分组 ---
	sevQ := `SELECT COALESCE(outcome_severity,''), COUNT(*) FROM episodes WHERE 1=1` + filter
	sevArgs := append([]any{}, args...)
	if start > 0 {
		sevQ += ` AND ended_at >= ?`
		sevArgs = append(sevArgs, start)
	}
	if end > 0 {
		sevQ += ` AND started_at <= ?`
		sevArgs = append(sevArgs, end)
	}
	sevQ += ` GROUP BY outcome_severity`
	sevRows, err := s.readDBOrMain().QueryContext(ctx, sevQ, sevArgs...)
	if err != nil {
		return nil, fmt.Errorf("group episodes by severity: %w", err)
	}
	defer sevRows.Close()
	for sevRows.Next() {
		var k string
		var n int
		if err := sevRows.Scan(&k, &n); err != nil {
			return nil, err
		}
		stats.BySeverity[k] = n
	}
	if err := sevRows.Err(); err != nil {
		return nil, err
	}

	// --- 4) 按 camera 分组 (Top 20) ---
	camQ := `SELECT camera_id, COUNT(*) FROM episodes WHERE 1=1` + filter
	camArgs := append([]any{}, args...)
	if start > 0 {
		camQ += ` AND ended_at >= ?`
		camArgs = append(camArgs, start)
	}
	if end > 0 {
		camQ += ` AND started_at <= ?`
		camArgs = append(camArgs, end)
	}
	camQ += ` GROUP BY camera_id ORDER BY 2 DESC LIMIT 20`
	camRows, err := s.readDBOrMain().QueryContext(ctx, camQ, camArgs...)
	if err != nil {
		return nil, fmt.Errorf("group episodes by camera: %w", err)
	}
	defer camRows.Close()
	for camRows.Next() {
		var k string
		var n int
		if err := camRows.Scan(&k, &n); err != nil {
			return nil, err
		}
		stats.ByCamera[k] = n
	}
	if err := camRows.Err(); err != nil {
		return nil, err
	}

	return stats, nil
}

// ListEpisodesByCameras 按**多个**摄像头列出 Episode.
//
// ★ P0 FIX (2026-10-30, bug #episode-query-single-camera-only):
//
//	见 SearchEpisodesByCameras 的说明 —— 多摄像头语义必须是集合 (交集).
//
// SearchEpisodesByZoneIDs 按**区域 ID 集合**检索 Episode.
//
// ★ 2026-11-04 (bug #episode-zone-always-empty 的上游根因修复):
//
//	★ 为什么这是"精确过滤"的**唯一正解**:
//
//	  episodes.zone 是**自由文本**, 用户说的地点词与它只有**子串关系**:
//
//	    用户说 "东门"  →  zone 可能是 "东门" / "东门A区" / "东门B区"
//	    ⇒ LIKE '%东门%' → 走不了 B-tree 索引 → 全表扫描 126k 行 >30s
//	      (实测 EXPLAIN: SCAN episodes USING INDEX idx_episodes_started)
//	    ⇒ Hub 侧必然 "context deadline exceeded" ⇒ Episode 检索永远超时.
//
//	  而 zone_id 是**权威标识** (指向 Hub 的 zones 表):
//
//	    Hub 的 SpatialResolver 把用户地点词 ("门口") 解析成确定的 zone_id 集合
//	    ⇒ Worker 用 `zone_id IN (...)` 等值过滤 → **走 idx_episodes_zone_id**
//	    ⇒ 无论表有 12 万还是 1200 万行都是毫秒级.
//
//	★ 为什么这是"上游最优设计"的落点:
//
//	  用户地点词 → 区域标识 的映射**必须**由拥有 zones 表的 Hub 完成
//	  (Worker 没有 zones 表, 也无法区分同名区域).
//	  ⇒ Hub 解析 → 下发 zone_ids → Worker 精确过滤.
//	  这条链路把"区域"从**猜测 (LIKE)** 升级为**解析 (resolve)**.
//
//	★ 为什么保留文本 LIKE 路径:
//
//	  ① 旧版 Hub 不下发 zone_ids ⇒ 必须仍能按文本搜 (向后兼容).
//	  ② 用户可能说子串 ("门" 命中 "东门A区") ⇒ 文本路径是模糊兜底.
//
//	★ 语义: zone_ids 之间是**并集** (OR).
//	  原因: Hub 展开层级后给出的是"该区域及其所有子孙",
//	  ⇒ 命中其中任一即为答案.
func (s *Store) SearchEpisodesByZoneIDs(ctx context.Context, zoneIDs []string, cameraIDs []string, start, end int64, limit int) ([]*EpisodeRecord, error) {
	if limit <= 0 {
		limit = 50
	}
	ph := make([]string, 0, len(zoneIDs))
	args := []any{}
	for _, zid := range zoneIDs {
		if zid == "" {
			continue
		}
		ph = append(ph, "?")
		args = append(args, zid)
	}
	if len(ph) == 0 {
		return nil, nil
	}

	q := episodeSelect + ` WHERE zone_id IN (` + strings.Join(ph, ",") + `)`
	camPh := make([]string, 0, len(cameraIDs))
	for _, cid := range cameraIDs {
		if cid == "" {
			continue
		}
		camPh = append(camPh, "?")
		args = append(args, cid)
	}
	if len(camPh) > 0 {
		q += ` AND camera_id IN (` + strings.Join(camPh, ",") + `)`
	}
	if start > 0 {
		q += ` AND ended_at >= ?`
		args = append(args, start)
	}
	if end > 0 {
		q += ` AND started_at <= ?`
		args = append(args, end)
	}
	q += ` ORDER BY started_at DESC LIMIT ?`
	args = append(args, limit)

	rows, err := s.readDBOrMain().QueryContext(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("search episodes by zone_ids: %w", err)
	}
	defer rows.Close()

	var out []*EpisodeRecord
	for rows.Next() {
		e, err := scanEpisode(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// SearchEpisodesByLocation 按**位置语义** (zone) 检索 Episode.
//
// ★ 2026-11-03 (bug #episode-location-search-unreachable):
//
//	为什么要独立的方法 (而不是复用 SearchEpisodesByCameras 的 keyword):
//
//	  keyword 走**全文索引** (FTS5 trigram + LIKE), 匹配的是 Episode 的
//	  **文本内容** (title/summary/outcome_label/zone).
//	  而 Hub 下发的用户原始查询 ("东门A区发生过什么") 并不是 Episode 的文本
//	  ⇒ 全文匹配必然 0 命中.
//
//	  实测 (生产):
//	    q="东门A区"        ⇒ total=5   ✓ (zone 已被 FTS 索引)
//	    q="东门A区发生过什么" ⇒ total=0   ✗ (整句不是 Episode 的文本)
//
//	  ⇒ 地点必须走**结构化字段过滤** (zone 列), 与文本检索是两条正交的路径.
//
//	★ 匹配语义: zone **包含** location (子串).
//	  原因: 用户说 "东门" 应命中 zone='东门A区' / '东门B区';
//	        用户说 "东门A区" 应命中 zone='东门A区'.
//	  ⇒ 子串包含同时满足两种粒度, 且不依赖"完全相等"的苛刻假设.
//
//	★ 为什么不用 FTS 走 zone:
//	  FTS 的 trigram 分词对中文地点名 ("东门A区") 的切分不稳定,
//	  且需要精确 token 匹配; 结构化 LIKE 更直接、更可预测.
//
//	★ 为什么不 JOIN detections:
//	  detections 有 1900 万行, JOIN 成本极高;
//	  且位置是**摄像头属性**, 已在 episodes.zone 上冗余存储.
func (s *Store) SearchEpisodesByLocation(ctx context.Context, location string, cameraIDs []string, start, end int64, limit int) ([]*EpisodeRecord, error) {
	location = strings.TrimSpace(location)
	if location == "" {
		return nil, nil
	}
	if limit <= 0 {
		limit = 50
	}

	// ★ 2026-11-03 (bug #episode-location-search-timeout):
	//
	//	两阶段匹配: **精确优先** (走索引, 毫秒级), 模糊兜底 (限扫描量).
	//
	//	★ 为什么必须精确优先:
	//	  `zone LIKE '%东门%'` 无法使用 B-tree 索引 ⇒ 全表扫描 126k 行
	//	  ⇒ 实测单次 >30s ⇒ Hub 侧 "context deadline exceeded"
	//	  ⇒ Episode 检索**永远超时** ⇒ episode_chunks 恒为 0.
	//	  (实测 EXPLAIN: `SCAN episodes USING INDEX idx_episodes_started` —— 全扫)
	//
	//	★ 为什么精确匹配能覆盖主场景:
	//	  zone 的取值来自摄像头配置的 location, 是**有限枚举**
	//	  (生产: 只有 "东门"/"东门A区" 等少数几个).
	//	  ⇒ 用户说的地点, 若能被 Hub 解析成规范 location, 就能精确命中.
	//	  (Hub 侧已实现 location 别名映射: "门口" → "东门")
	//
	//	★ 为什么保留模糊兜底:
	//	  用户可能说 location 的**子串** ("门" 命中 "东门A区"),
	//	  或 Hub 未解析出规范 location (只传了原始词).
	//	  ⇒ 兜底用 LIKE, 但**限制扫描量** (见下方), 避免超时.
	//
	//	★ 模糊兜底为什么限制扫描量:
	//	  用子查询限制候选集大小: 先按 started_at 取最近 N 条再过滤.
	//	  ⇒ 代价与 N 成正比而非与全表行数成正比.
	//	  ⇒ 超时风险从"必然"降为"小概率".

	// --- 阶段 1: 精确匹配 (走 idx_episodes_zone 索引) ---
	if eps, err := s.searchEpisodesByZoneEq(ctx, location, cameraIDs, start, end, limit); err == nil && len(eps) > 0 {
		return eps, nil
	}

	// --- 阶段 2: 模糊兜底 (LIMIT 扫描窗口) ---
	return s.searchEpisodesByZoneLike(ctx, location, cameraIDs, start, end, limit)
}

// searchEpisodesByZoneEq 精确匹配 zone (走索引).
func (s *Store) searchEpisodesByZoneEq(ctx context.Context, zone string, cameraIDs []string, start, end int64, limit int) ([]*EpisodeRecord, error) {
	q := episodeSelect + ` WHERE zone = ?`
	args := []any{zone}

	ph := make([]string, 0, len(cameraIDs))
	for _, cid := range cameraIDs {
		if cid == "" {
			continue
		}
		ph = append(ph, "?")
		args = append(args, cid)
	}
	if len(ph) > 0 {
		q += ` AND camera_id IN (` + strings.Join(ph, ",") + `)`
	}
	if start > 0 {
		q += ` AND ended_at >= ?`
		args = append(args, start)
	}
	if end > 0 {
		q += ` AND started_at <= ?`
		args = append(args, end)
	}
	q += ` ORDER BY started_at DESC LIMIT ?`
	args = append(args, limit)

	rows, err := s.readDBOrMain().QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []*EpisodeRecord
	for rows.Next() {
		e, err := scanEpisode(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// searchEpisodesByZoneLike 模糊匹配 zone (LIKE + 扫描窗口限制).
//
//	★ 为什么限制扫描窗口:
//
//	  全表 LIKE 扫描 126k 行实测 >30s ⇒ Hub 侧必然超时.
//	  ⇒ 先用 idx_episodes_started 按时间倒序取最近 N 行候选,
//	    再在**候选集内**做 LIKE 过滤.
//	  ⇒ 代价与 N 成正比, 与全表行数无关.
//
//	★ 为什么 N 取 20000:
//
//	  足够覆盖"最近的事件"这一实际需求 (用户问的通常是很近期的事),
//	  同时把最坏扫描量控制在可接受范围 (实测 <2s).
const zoneLikeScanWindow = 20000

func (s *Store) searchEpisodesByZoneLike(ctx context.Context, location string, cameraIDs []string, start, end int64, limit int) ([]*EpisodeRecord, error) {
	// 内层: 取最近 N 行候选 (走 started_at 索引, 有界).
	//
	// ★ 只 select id:
	//   外层用 `e.id IN (...)` 做关联, IN 的子查询**必须只返回 1 列**
	//   (SQLite: "sub-select returns 3 columns - expected 1").
	//   过滤条件写在 WHERE 里, 不需要额外输出列.
	inner := `SELECT id FROM episodes`
	innerArgs := []any{}

	ph := make([]string, 0, len(cameraIDs))
	for _, cid := range cameraIDs {
		if cid == "" {
			continue
		}
		ph = append(ph, "?")
		innerArgs = append(innerArgs, cid)
	}
	if len(ph) > 0 {
		inner += ` WHERE camera_id IN (` + strings.Join(ph, ",") + `)`
	}
	if start > 0 {
		if len(ph) > 0 {
			inner += ` AND`
		} else {
			inner += ` WHERE`
		}
		inner += ` ended_at >= ?`
		innerArgs = append(innerArgs, start)
	}
	if end > 0 {
		if len(ph) > 0 || start > 0 {
			inner += ` AND`
		} else {
			inner += ` WHERE`
		}
		inner += ` started_at <= ?`
		innerArgs = append(innerArgs, end)
	}
	// ★ LIMIT 必须放在 WHERE 之后 (SQL 语法), 故在此追加.
	inner += ` ORDER BY started_at DESC LIMIT ?`
	innerArgs = append(innerArgs, zoneLikeScanWindow)

	// 外层: 在候选集内做 LIKE 过滤.
	q := `SELECT ` + episodeSelectColumns + ` FROM episodes e
		WHERE e.id IN (` + inner + `)
		  AND COALESCE(e.zone,'') LIKE ? ESCAPE '\'
		ORDER BY e.started_at DESC LIMIT ?`
	args := append([]any{}, innerArgs...)
	// ★ 转义 LIKE 通配符: 否则用户输入的 "%" 会匹配全部.
	args = append(args, "%"+escapeLikePattern(location)+"%", limit)

	rows, err := s.readDBOrMain().QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []*EpisodeRecord
	for rows.Next() {
		e, err := scanEpisode(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// escapeLikePattern 转义 LIKE 查询里的通配符 (% 与 _).
//
//	★ 为什么不转义:
//	  用户输入 "%" 会匹配**所有** zone ⇒ 检索范围意外放大,
//	  且 "东门_" 会匹配 "东门A区"/"东门B区" (与用户意图不符).
//
//	★ 转义方式: 用 ESCAPE 子句显式指定转义符 (SQLite 默认无转义符).
func escapeLikePattern(s string) string {
	r := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)
	return r.Replace(s)
}

func (s *Store) ListEpisodesByCameras(ctx context.Context, cameraIDs []string, start, end int64, limit int) ([]*EpisodeRecord, error) {
	if limit <= 0 {
		limit = 50
	}
	q := episodeSelect + ` WHERE 1=1`
	args := []any{}
	// ★ 参数化 IN: 占位符数量与元素个数严格一致 (无注入风险).
	ph := make([]string, 0, len(cameraIDs))
	for _, cid := range cameraIDs {
		if cid == "" {
			continue
		}
		ph = append(ph, "?")
		args = append(args, cid)
	}
	if len(ph) > 0 {
		q += ` AND camera_id IN (` + strings.Join(ph, ",") + `)`
	}
	if start > 0 {
		q += ` AND ended_at >= ?`
		args = append(args, start)
	}
	if end > 0 {
		q += ` AND started_at <= ?`
		args = append(args, end)
	}
	q += ` ORDER BY started_at DESC LIMIT ?`
	args = append(args, limit)

	rows, err := s.readDBOrMain().QueryContext(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("list episodes: %w", err)
	}
	defer rows.Close()
	var out []*EpisodeRecord
	for rows.Next() {
		e, err := scanEpisode(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// ListEpisodeActors 取某 Episode 的 actors.
func (s *Store) ListEpisodeActors(ctx context.Context, episodeID string) ([]*EpisodeActor, error) {
	rows, err := s.readDBOrMain().QueryContext(ctx, `SELECT
		episode_id, track_id, class_name, class_zh_name, role,
		first_seen, last_seen, appear_count, appearance, confidence
		FROM episode_actors WHERE episode_id = ? ORDER BY first_seen`, episodeID)
	if err != nil {
		return nil, fmt.Errorf("list actors: %w", err)
	}
	defer rows.Close()
	var out []*EpisodeActor
	for rows.Next() {
		var a EpisodeActor
		if err := rows.Scan(&a.EpisodeID, &a.TrackID, &a.ClassName, &a.ClassZhName,
			&a.Role, &a.FirstSeen, &a.LastSeen, &a.AppearCount, &a.Appearance, &a.Confidence); err != nil {
			return nil, err
		}
		out = append(out, &a)
	}
	return out, rows.Err()
}

// ListEpisodeActorsFor 取多个 Episode 的 actors (批量, 避免 N+1).
//
// ★ P0 FIX (2026-10-30, bug #search-n-plus-one):
//
//	/episodes/search 之前对每个 episode 单独查 actors+actions,
//	50 条结果 = 101 次查询, 在单连接池上把检测写入挤爆.
//	改为一次 IN 查询, 查询数从 1+2N 降到 1+2.
func (s *Store) ListEpisodeActorsFor(ctx context.Context, episodeIDs []string) (map[string][]*EpisodeActor, error) {
	out := map[string][]*EpisodeActor{}
	if len(episodeIDs) == 0 {
		return out, nil
	}
	q := `SELECT episode_id, track_id, class_name, class_zh_name, role,
		first_seen, last_seen, appear_count, appearance, confidence
		FROM episode_actors WHERE episode_id IN (` + placeholders(len(episodeIDs)) + `)
		ORDER BY episode_id, first_seen`
	args := make([]any, len(episodeIDs))
	for i, id := range episodeIDs {
		args[i] = id
	}
	rows, err := s.readDBOrMain().QueryContext(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("list actors for batch: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var a EpisodeActor
		if err := rows.Scan(&a.EpisodeID, &a.TrackID, &a.ClassName, &a.ClassZhName,
			&a.Role, &a.FirstSeen, &a.LastSeen, &a.AppearCount, &a.Appearance, &a.Confidence); err != nil {
			return nil, err
		}
		out[a.EpisodeID] = append(out[a.EpisodeID], &a)
	}
	return out, rows.Err()
}

// ListEpisodeActionsFor 取多个 Episode 的 actions (批量, 避免 N+1).
func (s *Store) ListEpisodeActionsFor(ctx context.Context, episodeIDs []string) (map[string][]*EpisodeAction, error) {
	out := map[string][]*EpisodeAction{}
	if len(episodeIDs) == 0 {
		return out, nil
	}
	q := `SELECT episode_id, seq, verb, subject, object, direction, count, confidence, at_offset_ms
		FROM episode_actions WHERE episode_id IN (` + placeholders(len(episodeIDs)) + `)
		ORDER BY episode_id, seq ASC, at_offset_ms ASC`
	args := make([]any, len(episodeIDs))
	for i, id := range episodeIDs {
		args[i] = id
	}
	rows, err := s.readDBOrMain().QueryContext(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("list actions for batch: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var a EpisodeAction
		if err := rows.Scan(&a.EpisodeID, &a.Seq, &a.Verb, &a.Subject, &a.Object,
			&a.Direction, &a.Count, &a.Confidence, &a.AtOffsetMs); err != nil {
			return nil, err
		}
		out[a.EpisodeID] = append(out[a.EpisodeID], &a)
	}
	return out, rows.Err()
}

// CountEpisodesByStatus 统计各状态的 Episode 数量 (运维/验收用).
func (s *Store) CountEpisodesByStatus(ctx context.Context) (map[string]int, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT status, COUNT(*) FROM episodes GROUP BY status`)
	if err != nil {
		return nil, fmt.Errorf("count episodes: %w", err)
	}
	defer rows.Close()
	out := map[string]int{}
	for rows.Next() {
		var st string
		var n int
		if err := rows.Scan(&st, &n); err != nil {
			return nil, err
		}
		out[st] = n
	}
	return out, rows.Err()
}

// scanner 兼容 *sql.Row 与 *sql.Rows.
type scanner interface {
	Scan(dest ...any) error
}

// scanEpisode 扫描一行 Episode.
func scanEpisode(sc scanner) (*EpisodeRecord, error) {
	var e EpisodeRecord
	var tags, evidence, cases, quality string
	if err := sc.Scan(&e.ID, &e.CameraID, &e.NodeID, &e.SiteID, &e.Zone,
		&e.ZoneID, &e.SiteName, &e.ZonePath,
		&e.StartedAt, &e.EndedAt, &e.DurationMs,
		&e.Title, &e.Summary, &e.OutcomeType, &e.OutcomeLabel, &e.OutcomeSeverity,
		&e.OutcomeResolved, &e.OutcomeScore,
		&e.SOPRecipeID, &e.SOPStepKey,
		&tags, &evidence, &cases,
		&e.EmbeddingStatus, &quality, &e.Status,
		&e.SupersedesID, &e.SupersededByID,
		&e.ExpiresAt, &e.CreatedAt, &e.UpdatedAt); err != nil {
		return nil, err
	}
	e.Tags = decodeStringSlice(tags)
	e.EvidenceIDs = decodeStringSlice(evidence)
	e.CaseIDs = decodeStringSlice(cases)
	if quality != "" {
		if err := json.Unmarshal([]byte(quality), &e.Quality); err != nil {
			e.Quality = map[string]any{}
		}
	}
	if e.Quality == nil {
		e.Quality = map[string]any{}
	}
	return &e, nil
}

// decodeStringSlice 解 JSON 数组, 损坏时返回空 (不让整条记录读不出来).
func decodeStringSlice(s string) []string {
	if s == "" {
		return []string{}
	}
	var out []string
	if err := json.Unmarshal([]byte(s), &out); err != nil {
		return []string{}
	}
	if out == nil {
		return []string{}
	}
	return out
}

// orEmptyStrings 保证 nil 序列化为 "[]" 而非 "null".
func orEmptyStrings(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}

// nullIfEmpty 把空串转成 SQL NULL (契约里 node_id/site_id 等是可为 NULL 的).
func nullIfEmpty(s string) any {
	if s == "" {
		return nil
	}
	return s
}

// DetectionFrame 是参与 tracking 的检测帧 (只取关联必需的字段).
type DetectionFrame struct {
	ID        string
	CameraID  string
	ClassName string
	ClassZh   string
	Timestamp int64
	BBoxX1    float64
	BBoxY1    float64
	BBoxX2    float64
	BBoxY2    float64
	// Description 是 VLM 富化的场景描述 (可空).
	//
	// ★ P0 FIX (2026-10-30, bug #episode-actor-appearance-always-empty):
	//
	//	原实现**不取** description, 导致:
	//	  - episode_actors.appearance 恒为空 (consolidator 硬编码 "")
	//	  - Episode 叙事缺少"穿什么衣服 / 骑什么车 / 手里拿什么"这类信息
	//	    ⇒ 对话层无法回答"穿红衣的人"这类问题.
	//
	//	★ 为什么放在这里而不是事后 JOIN:
	//	  帧级加载已经扫过这些行, 多取一列几乎没有额外 IO
	//	  (同一行的同一页); 事后 JOIN 会再扫一遍 1700 万行.
	//
	//	★ 代价控制:
	//	  description 是长文本 (VLM 输出, 平均 50-200 字符).
	//	  一次 tick 加载 3 万帧 ⇒ 最坏 ~6MB 内存增量, 可接受.
	//	  且只在本进程内使用, 不落库 ⇒ 无写放大.
	Description string
}

// LoadTrackingFrames 加载 [tsStart, tsEnd] 时间窗内、**有有效 bbox** 的检测帧.
//
// 为什么只取有有效 bbox 的帧:
//
//	生产库实测 84% 的行 bbox 为 0 (2026-10-27 修复前写入的历史数据).
//	这些行**没有空间信息**, 参与 IoU 关联只会连出假轨迹.
//	过滤在 SQL 层做 —— 16M 行的表, 少读 79% 是巨大差异.
//
// 排序: (camera_id, class_name, timestamp, id) —— 确定性, 且与
// track.Associate 的内部排序一致 ⇒ 关联结果可复现.
func (s *Store) LoadTrackingFrames(ctx context.Context, tsStart, tsEnd int64, limit int) ([]DetectionFrame, error) {
	if limit <= 0 {
		limit = 200000
	}
	rows, err := s.db.QueryContext(ctx, `SELECT id, camera_id, class_name,
			COALESCE(class_zh_name,''), timestamp,
			COALESCE(bbox_x1, 0), COALESCE(bbox_y1, 0),
			COALESCE(bbox_x2, 0), COALESCE(bbox_y2, 0),
			COALESCE(description, '')
		FROM detections
		WHERE timestamp >= ? AND timestamp <= ?
			AND bbox_x1 IS NOT NULL AND bbox_y1 IS NOT NULL
			AND bbox_x2 IS NOT NULL AND bbox_y2 IS NOT NULL
			AND bbox_x2 > bbox_x1 AND bbox_y2 > bbox_y1
			AND bbox_x1 >= 0 AND bbox_y1 >= 0
			AND bbox_x2 <= 1.0000001 AND bbox_y2 <= 1.0000001
		ORDER BY camera_id, class_name, timestamp, id
		LIMIT ?`, tsStart, tsEnd, limit)
	if err != nil {
		return nil, fmt.Errorf("load tracking frames: %w", err)
	}
	defer rows.Close()
	var out []DetectionFrame
	for rows.Next() {
		var f DetectionFrame
		if err := rows.Scan(&f.ID, &f.CameraID, &f.ClassName, &f.ClassZh, &f.Timestamp,
			&f.BBoxX1, &f.BBoxY1, &f.BBoxX2, &f.BBoxY2, &f.Description); err != nil {
			return nil, fmt.Errorf("scan tracking frame: %w", err)
		}
		out = append(out, f)
	}
	return out, rows.Err()
}

// CountDetectionsInWindow 统计时间窗内的检测总数与有效 bbox 数.
func (s *Store) CountDetectionsInWindow(ctx context.Context, tsStart, tsEnd int64) (total, withBBox int, err error) {
	row := s.db.QueryRowContext(ctx, `SELECT
			COUNT(*),
			SUM(CASE WHEN bbox_x2 > bbox_x1 AND bbox_y2 > bbox_y1 THEN 1 ELSE 0 END)
		FROM detections WHERE timestamp >= ? AND timestamp <= ?`, tsStart, tsEnd)
	if err := row.Scan(&total, &withBBox); err != nil {
		return 0, 0, fmt.Errorf("count detections: %w", err)
	}
	return total, withBBox, nil
}

// CountTrackIDFilled 统计已有 track_id 的行数 (回填进度).
func (s *Store) CountTrackIDFilled(ctx context.Context) (filled, total int, err error) {
	row := s.db.QueryRowContext(ctx, `SELECT
		COUNT(*),
		SUM(CASE WHEN track_id IS NOT NULL AND track_id != '' THEN 1 ELSE 0 END)
		FROM detections`)
	if err := row.Scan(&total, &filled); err != nil {
		return 0, 0, fmt.Errorf("count track_id: %w", err)
	}
	return filled, total, nil
}

// EpisodeMeta 是增量处理的水位记录 (契约 §1.2 增量语义).
type EpisodeMeta struct {
	Key             string
	LastDetectionTS int64
	LastDetectionID string
	UpdatedAt       int64
}

// GetEpisodeMeta 读取增量水位.
func (s *Store) GetEpisodeMeta(ctx context.Context, key string) (*EpisodeMeta, error) {
	row := s.db.QueryRowContext(ctx, `SELECT key, last_detection_ts, last_detection_id, updated_at
		FROM episode_meta WHERE key = ?`, key)
	var m EpisodeMeta
	err := row.Scan(&m.Key, &m.LastDetectionTS, &m.LastDetectionID, &m.UpdatedAt)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("get episode meta: %w", err)
	}
	return &m, nil
}

// SetEpisodeMeta 写回增量水位.
func (s *Store) SetEpisodeMeta(ctx context.Context, m *EpisodeMeta) error {
	if m == nil {
		return fmt.Errorf("nil meta")
	}
	if m.UpdatedAt == 0 {
		m.UpdatedAt = time.Now().Unix()
	}
	_, err := s.db.ExecContext(ctx, `INSERT OR REPLACE INTO episode_meta
		(key, last_detection_ts, last_detection_id, updated_at) VALUES (?,?,?,?)`,
		m.Key, m.LastDetectionTS, m.LastDetectionID, m.UpdatedAt)
	if err != nil {
		return fmt.Errorf("set episode meta: %w", err)
	}
	return nil
}
