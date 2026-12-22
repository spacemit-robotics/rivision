/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    sqlstore.go
 * @Brief     :    编排层的 SQLite 持久化 (契约 §5.1 / §5.2 冻结 DDL).
 * @History   :
 *    2026-10-28 Initial: Phase 2
 *------------------------------------------------------------------------------
 */

package orchestration

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"
	"time"
)

// SQLStore 是基于 SQLite 的 Store 实现.
//
// ★ DDL 逐字段对齐契约 §5.1 (recipes / recipe_steps / recipe_versions)
//
//	与 §5.2 (goals / tasks / task_checkpoints / task_step_runs / task_approvals).
type SQLStore struct {
	db  *sql.DB
	now func() time.Time
}

// NewSQLStore 创建 SQL Store.
func NewSQLStore(db *sql.DB) *SQLStore {
	return &SQLStore{db: db, now: time.Now}
}

// Init 建表 (契约 §5.1 / §5.2).
//
// ★ 全部 CREATE TABLE/INDEX IF NOT EXISTS ⇒ 幂等.
func (s *SQLStore) Init(ctx context.Context) error {
	stmts := []string{
		// ── §5.1 Recipe 侧 ──
		`CREATE TABLE IF NOT EXISTS recipes (
    id           TEXT PRIMARY KEY,
    name         TEXT NOT NULL,
    slug         TEXT NOT NULL,
    version      INTEGER NOT NULL DEFAULT 1,
    description  TEXT NOT NULL DEFAULT '',
    industry     TEXT NOT NULL DEFAULT '',
    trigger      TEXT NOT NULL DEFAULT '{}',
    inputs       TEXT NOT NULL DEFAULT '[]',
    outputs      TEXT NOT NULL DEFAULT '[]',
    sop          TEXT NOT NULL DEFAULT '{}',
    permissions  TEXT NOT NULL DEFAULT '{}',
    success      TEXT NOT NULL DEFAULT '',
    state        TEXT NOT NULL DEFAULT 'draft',
    tags         TEXT DEFAULT '[]',
    trace_id     TEXT DEFAULT '',
    created_by   TEXT NOT NULL DEFAULT '',
    created_at   INTEGER NOT NULL,
    updated_at   INTEGER NOT NULL,
    published_at INTEGER NOT NULL DEFAULT 0
)`,
		`CREATE UNIQUE INDEX IF NOT EXISTS idx_recipes_slug_ver ON recipes(slug, version)`,
		`CREATE INDEX IF NOT EXISTS idx_recipes_state    ON recipes(state, updated_at DESC)`,
		`CREATE INDEX IF NOT EXISTS idx_recipes_industry ON recipes(industry, state)`,

		`CREATE TABLE IF NOT EXISTS recipe_steps (
    id                 TEXT PRIMARY KEY,
    recipe_id          TEXT NOT NULL,
    version            INTEGER NOT NULL,
    step_key           TEXT NOT NULL,
    seq                INTEGER NOT NULL DEFAULT 0,
    name               TEXT NOT NULL DEFAULT '',
    kind               TEXT NOT NULL DEFAULT 'agent',
    agent_name         TEXT NOT NULL DEFAULT '',
    capability         TEXT NOT NULL DEFAULT '',
    args               TEXT NOT NULL DEFAULT '{}',
    depends_on         TEXT NOT NULL DEFAULT '[]',
    condition          TEXT NOT NULL DEFAULT '',
    timeout_ms         INTEGER NOT NULL DEFAULT 30000,
    retries            INTEGER NOT NULL DEFAULT 0,
    optional           INTEGER NOT NULL DEFAULT 0,
    continue_on_error  INTEGER NOT NULL DEFAULT 0,
    user_hint          TEXT NOT NULL DEFAULT '',
    position           TEXT NOT NULL DEFAULT '{}'
)`,
		`CREATE UNIQUE INDEX IF NOT EXISTS idx_recipe_steps_key
    ON recipe_steps(recipe_id, version, step_key)`,
		`CREATE INDEX IF NOT EXISTS idx_recipe_steps_recipe
    ON recipe_steps(recipe_id, version, seq)`,

		`CREATE TABLE IF NOT EXISTS recipe_versions (
    recipe_id    TEXT NOT NULL,
    version      INTEGER NOT NULL,
    snapshot     TEXT NOT NULL,
    published_by TEXT NOT NULL DEFAULT '',
    published_at INTEGER NOT NULL,
    note         TEXT NOT NULL DEFAULT '',
    PRIMARY KEY (recipe_id, version)
)`,

		// ── §5.2 Goal / Task 侧 ──
		`CREATE TABLE IF NOT EXISTS goals (
    id           TEXT PRIMARY KEY,
    user_id      TEXT NOT NULL,
    session_id   TEXT NOT NULL DEFAULT '',
    raw_text     TEXT NOT NULL,
    recipe_id    TEXT NOT NULL DEFAULT '',
    recipe_version INTEGER NOT NULL DEFAULT 0,
    inputs       TEXT NOT NULL DEFAULT '{}',
    missing      TEXT DEFAULT '[]',
    confidence   REAL NOT NULL DEFAULT 0,
    source       TEXT NOT NULL DEFAULT 'user_nl',
    alternatives TEXT DEFAULT '[]',
    task_id      TEXT NOT NULL DEFAULT '',
    trace_id     TEXT DEFAULT '',
    created_at   INTEGER NOT NULL
)`,
		`CREATE INDEX IF NOT EXISTS idx_goals_user   ON goals(user_id, created_at DESC)`,
		`CREATE INDEX IF NOT EXISTS idx_goals_session ON goals(session_id)`,
		`CREATE INDEX IF NOT EXISTS idx_goals_recipe  ON goals(recipe_id, created_at DESC)`,

		`CREATE TABLE IF NOT EXISTS tasks (
    id              TEXT PRIMARY KEY,
    goal_id         TEXT NOT NULL DEFAULT '',
    recipe_id       TEXT NOT NULL,
    recipe_version  INTEGER NOT NULL DEFAULT 1,
    user_id         TEXT NOT NULL,
    session_id      TEXT NOT NULL DEFAULT '',
    status          TEXT NOT NULL DEFAULT 'pending',
    current_steps   TEXT DEFAULT '[]',
    inputs          TEXT NOT NULL DEFAULT '{}',
    outputs         TEXT NOT NULL DEFAULT '{}',
    error           TEXT NOT NULL DEFAULT '',
    paused_reason   TEXT NOT NULL DEFAULT '',
    trigger_type    TEXT NOT NULL DEFAULT 'manual',
    correlation_id  TEXT DEFAULT '',
    started_at      INTEGER NOT NULL DEFAULT 0,
    ended_at        INTEGER NOT NULL DEFAULT 0,
    expires_at      INTEGER NOT NULL DEFAULT 0,
    created_at      INTEGER NOT NULL,
    updated_at      INTEGER NOT NULL
)`,
		`CREATE INDEX IF NOT EXISTS idx_tasks_user   ON tasks(user_id, created_at DESC)`,
		`CREATE INDEX IF NOT EXISTS idx_tasks_status ON tasks(status, updated_at DESC)`,
		`CREATE INDEX IF NOT EXISTS idx_tasks_recipe ON tasks(recipe_id, created_at DESC)`,
		`CREATE INDEX IF NOT EXISTS idx_tasks_corr   ON tasks(correlation_id)`,

		// ── v2.0 WP0/WP2: 范围契约 / 预算 / 意图幂等 ──
		//
		// ★ 迁移用 ALTER TABLE ADD COLUMN (SQLite 无 IF NOT EXISTS),
		//   幂等性由 Init 里的 ensureColumn 判定 (见 migrateTasksV2).
		`CREATE INDEX IF NOT EXISTS idx_tasks_status_created ON tasks(status, created_at)`,

		// Checkpoint: append-only, 等价于 LangGraph Checkpointer.
		`CREATE TABLE IF NOT EXISTS task_checkpoints (
    id          INTEGER PRIMARY KEY AUTOINCREMENT,
    task_id     TEXT NOT NULL,
    seq         INTEGER NOT NULL,
    step_id     TEXT NOT NULL DEFAULT '',
    state       TEXT NOT NULL DEFAULT '{}',
    state_bytes INTEGER NOT NULL DEFAULT 0,
    event       TEXT NOT NULL DEFAULT '',
    trace_id    TEXT DEFAULT '',
    created_at  INTEGER NOT NULL
)`,
		`CREATE UNIQUE INDEX IF NOT EXISTS idx_task_ckpt_seq
    ON task_checkpoints(task_id, seq)`,
		`CREATE INDEX IF NOT EXISTS idx_task_ckpt_task
    ON task_checkpoints(task_id, id DESC)`,

		// 每步执行明细.
		`CREATE TABLE IF NOT EXISTS task_step_runs (
    id           TEXT PRIMARY KEY,
    task_id      TEXT NOT NULL,
    step_id      TEXT NOT NULL,
    attempt      INTEGER NOT NULL DEFAULT 1,
    status       TEXT NOT NULL DEFAULT 'running',
    input        TEXT DEFAULT '{}',
    output       TEXT DEFAULT '{}',
    error        TEXT NOT NULL DEFAULT '',
    duration_ms  INTEGER NOT NULL DEFAULT 0,
    started_at   INTEGER NOT NULL,
    ended_at     INTEGER NOT NULL DEFAULT 0
)`,
		`CREATE INDEX IF NOT EXISTS idx_step_runs_task ON task_step_runs(task_id, started_at)`,

		// HITL 审批.
		`CREATE TABLE IF NOT EXISTS task_approvals (
    id         TEXT PRIMARY KEY,
    task_id    TEXT NOT NULL,
    step_id    TEXT NOT NULL DEFAULT '',
    kind       TEXT NOT NULL DEFAULT 'confirm',
    prompt     TEXT NOT NULL DEFAULT '',
    options    TEXT DEFAULT '[]',
    token      TEXT NOT NULL,
    status     TEXT NOT NULL DEFAULT 'pending',
    decided_by TEXT NOT NULL DEFAULT '',
    decided_at INTEGER NOT NULL DEFAULT 0,
    comment    TEXT NOT NULL DEFAULT '',
    created_at INTEGER NOT NULL
)`,
		`CREATE INDEX IF NOT EXISTS idx_approvals_task   ON task_approvals(task_id)`,
		`CREATE INDEX IF NOT EXISTS idx_approvals_status ON task_approvals(status, created_at DESC)`,

		// ── 补偿台账 (Phase 2 新增) ──
		`CREATE TABLE IF NOT EXISTS task_compensations (
    id             TEXT PRIMARY KEY,
    task_id        TEXT NOT NULL,
    step_id        TEXT NOT NULL DEFAULT '',
    seq            INTEGER NOT NULL DEFAULT 0,
    effect_key     TEXT NOT NULL DEFAULT '',
    action         TEXT NOT NULL DEFAULT '',
    payload        TEXT NOT NULL DEFAULT '{}',
    status         TEXT NOT NULL DEFAULT 'pending',
    reversible     INTEGER NOT NULL DEFAULT 1,
    error          TEXT NOT NULL DEFAULT '',
    created_at     INTEGER NOT NULL DEFAULT 0,
    compensated_at INTEGER NOT NULL DEFAULT 0
)`,
		`CREATE UNIQUE INDEX IF NOT EXISTS idx_comp_task_seq ON task_compensations(task_id, seq)`,
		`CREATE INDEX IF NOT EXISTS idx_comp_status ON task_compensations(status, created_at DESC)`,

		// ── 投递记录 (Phase 4 新增) ──
		//
		// 为什么要独立表 (而不是塞进 tasks):
		//   "任务成功但投递失败" 在 tasks 表里**无法表达** ——
		//   投递状态与任务执行状态是正交的两个维度.
		//   独立表还承载幂等键 (idempotency_key 唯一索引) ——
		//   这是"同任务同渠道只投一次"的**数据库级保证**,
		//   即使进程重启也不会重复投递.
		`CREATE TABLE IF NOT EXISTS task_deliveries (
    idempotency_key TEXT PRIMARY KEY,
    task_id         TEXT NOT NULL,
    channel         TEXT NOT NULL,
    recipients      TEXT NOT NULL DEFAULT '[]',
    status          TEXT NOT NULL DEFAULT 'pending',
    ack             TEXT NOT NULL DEFAULT '',
    error           TEXT NOT NULL DEFAULT '',
    created_at      INTEGER NOT NULL DEFAULT 0,
    delivered_at    INTEGER NOT NULL DEFAULT 0
)`,
		`CREATE INDEX IF NOT EXISTS idx_deliveries_task ON task_deliveries(task_id)`,
		`CREATE INDEX IF NOT EXISTS idx_deliveries_status ON task_deliveries(status, created_at DESC)`,
	}
	for _, stmt := range stmts {
		if _, err := s.db.ExecContext(ctx, stmt); err != nil {
			return fmt.Errorf("orchestration: init schema (%s): %w", firstLine(stmt), err)
		}
	}
	// ★ v2.0 WP0/WP2: tasks 表的**增量列**迁移.
	//
	//	为什么必须单独做: SQLite 的 ALTER TABLE ADD COLUMN **没有 IF NOT EXISTS**,
	//	直接写在 stmts 里会导致第二次启动报 "duplicate column name" ⇒ 服务起不来.
	//	用 PRAGMA table_info 判存在性 ⇒ 幂等.
	if err := s.migrateTasksV2(ctx); err != nil {
		return fmt.Errorf("orchestration: migrate tasks v2: %w", err)
	}
	return nil
}

// migrateTasksV2 为 tasks 表补齐 v2.0 的三个列 (幂等).
//
// ★ 幂等策略: 用 PRAGMA table_info 判列是否存在, 存在则跳过.
//
//	为什么必须幂等: Init 每次启动都会跑. 若用"ALTER TABLE 盲加列",
//	第二次启动会因 duplicate column name 失败 ⇒ 整个 Hub 起不来.
//	(与 worker 侧 ensureTrackIDColumn 同策略, 见
//	 worker_app/internal/store/sqlite/episode_store.go:44)
func (s *SQLStore) migrateTasksV2(ctx context.Context) error {
	cols, err := s.tableColumns(ctx, "tasks")
	if err != nil {
		return err
	}
	has := func(name string) bool {
		for _, c := range cols {
			if c == name {
				return true
			}
		}
		return false
	}
	adds := []struct {
		name string
		ddl  string
	}{
		{"intent_key", `ALTER TABLE tasks ADD COLUMN intent_key TEXT NOT NULL DEFAULT ''`},
		{"scope_json", `ALTER TABLE tasks ADD COLUMN scope_json TEXT NOT NULL DEFAULT '{}'`},
		{"budget_json", `ALTER TABLE tasks ADD COLUMN budget_json TEXT NOT NULL DEFAULT '{}'`},
	}
	for _, a := range adds {
		if has(a.name) {
			continue
		}
		if _, err := s.db.ExecContext(ctx, a.ddl); err != nil {
			return fmt.Errorf("add column %s: %w", a.name, err)
		}
	}
	// 意图幂等键必须唯一 (空串不参与唯一性).
	//
	// ★ 为什么要 UNIQUE: 同一句话编译两次必须命中同一个 Task.
	//   没有唯一约束, 并发编译仍可能各插一行 ⇒ 跑两遍 + 投两次.
	if _, err := s.db.ExecContext(ctx,
		`CREATE UNIQUE INDEX IF NOT EXISTS idx_tasks_intent ON tasks(intent_key) WHERE intent_key <> ''`); err != nil {
		return fmt.Errorf("create idx_tasks_intent: %w", err)
	}
	return nil
}

// tableColumns 返回表的列名列表.
func (s *SQLStore) tableColumns(ctx context.Context, table string) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, "PRAGMA table_info("+table+")")
	if err != nil {
		return nil, fmt.Errorf("pragma table_info(%s): %w", table, err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var cid int
		var name, typ string
		var notnull int
		var dflt any
		var pk int
		if err := rows.Scan(&cid, &name, &typ, &notnull, &dflt, &pk); err != nil {
			return nil, err
		}
		out = append(out, name)
	}
	return out, rows.Err()
}

// firstLine 取 SQL 首行 (用于错误信息).
func firstLine(s string) string {
	if i := strings.IndexByte(s, '\n'); i > 0 {
		return strings.TrimSpace(s[:i])
	}
	return strings.TrimSpace(s)
}

// ── Recipe ────────────────────────────────────────────────────────────────

// SaveRecipe 实现 Store.
func (s *SQLStore) SaveRecipe(ctx context.Context, r *Recipe) error {
	if r == nil {
		return fmt.Errorf("orchestration: nil recipe")
	}
	trigger, _ := json.Marshal(r.Trigger)
	inputs, _ := json.Marshal(r.Inputs)
	outputs, _ := json.Marshal(r.Outputs)
	sop, _ := json.Marshal(r.SOP)
	perms, _ := json.Marshal(r.Permissions)
	tags, _ := json.Marshal(r.Tags)

	_, err := s.db.ExecContext(ctx, `
INSERT OR REPLACE INTO recipes (
  id, name, slug, version, description, industry,
  trigger, inputs, outputs, sop, permissions, success, state, tags,
  created_by, created_at, updated_at, published_at
) VALUES (?,?,?,?,?,?, ?,?,?,?,?,?,?,?, ?,?,?,?)`,
		r.ID, r.Name, r.Slug, r.Version, r.Description, r.Industry,
		string(trigger), string(inputs), string(outputs), string(sop),
		string(perms), r.Success, string(r.State), string(tags),
		r.CreatedBy, r.CreatedAt, r.UpdatedAt, r.PublishedAt)
	if err != nil {
		return fmt.Errorf("save recipe %s: %w", r.ID, err)
	}
	return s.saveSteps(ctx, r)
}

// saveSteps 保存 Recipe 的步骤 (先删后写, 保证与 recipe 一致).
func (s *SQLStore) saveSteps(ctx context.Context, r *Recipe) error {
	if _, err := s.db.ExecContext(ctx,
		`DELETE FROM recipe_steps WHERE recipe_id = ? AND version = ?`,
		r.ID, r.Version); err != nil {
		return fmt.Errorf("delete steps of %s: %w", r.ID, err)
	}
	for i, st := range r.Steps {
		args, _ := json.Marshal(st.Args)
		deps, _ := json.Marshal(st.DependsOn)
		_, err := s.db.ExecContext(ctx, `
INSERT OR REPLACE INTO recipe_steps (
  id, recipe_id, version, step_key, seq, name, kind, agent_name, capability,
  args, depends_on, condition, timeout_ms, retries, optional,
  continue_on_error, user_hint, position
) VALUES (?,?,?,?,?,?,?,?,?, ?,?,?,?,?,?, ?,?,?)`,
			fmt.Sprintf("%s-v%d-%s", r.ID, r.Version, st.ID), r.ID, r.Version, st.ID, i,
			st.Name, string(st.Kind), st.AgentName, st.Capability,
			string(args), string(deps), st.Condition, st.TimeoutMs, st.Retries,
			boolToInt(st.Optional), boolToInt(st.ContinueOnError), st.UserHint, "{}")
		if err != nil {
			return fmt.Errorf("save step %s: %w", st.ID, err)
		}
	}
	return nil
}

// GetRecipe 实现 Store.
//
// ★★★ G-17 收尾 (2026-10-30, bug #task-failed-recipe-not-found-actually-version-skew):
//
//	★ 现象 (线上实测):
//	  Hub 日志唯一一条 error:
//	    "claimed task has no recipe; failing it, task_id=task-e8daf47d, recipe_id=r-visit"
//	  乍看像"Recipe 被删了", 但查库证明 Recipe **根本没被删**:
//
//	    recipes:        r-visit | retail-visit-coach | version=3 | published
//	    task:           recipe_id=r-visit, recipe_version=1
//	    recipe_steps:   version ∈ {1, 2, 3} 各 3 步 (历史版本**完整保留**)
//	    recipe_versions: **0 行** (快照表从未写入!)
//
//	★ 真正的根因: **版本钉死 (version pinning) 的读取路径缺失**.
//
//	  recipes 表只有**一行** (id 为主键), publish 时是
//	    UPDATE recipes SET version = version+1
//	  ⇒ 旧版本的那一行**被原地覆盖**掉了, 只剩 version=3.
//
//	  而 Task 冻结的是创建时刻的版本 (契约: "冻结版本, Recipe 改版不影响在跑任务"),
//	  task-e8daf47d 钉的是 version=1.
//
//	  旧实现 GetRecipe(id, version=1) 的 SQL 是:
//	    SELECT ... FROM recipes WHERE id=? AND version=?
//	  ⇒ recipes 表里根本没有 version=1 这一行 ⇒ 返回 nil
//	  ⇒ Runner 判定"recipe 不存在" ⇒ 把任务标成 failed.
//
//	★ 所以那条 error 日志**本身是正确的断路保护** (没有无限重试),
//	  但它**掩盖了真实原因** (不是被删, 是版本钉死读不到),
//	  并且让一个**本可正常执行**的任务 (v1 与 v3 的 steps 完全相同,
//	  都是 search_events → summarize_events → generate_advice) 永久失败.
//
//	★ 修复: 版本钉死必须能读到**历史版本**.
//	  数据上历史 steps 一直在 (recipe_steps 按 version 分行存),
//	  缺的只是 recipes 表的**元信息快照** (name/inputs/sop/...).
//	  因此这里改为:
//	    1. 先按 (id, version) 精确命中 recipes 行 ⇒ 走原路径;
//	    2. 未命中 ⇒ 回落到 recipe_versions 快照表 (若非空);
//	    3. 仍未命中 ⇒ 用 recipes 当前行的元信息 + recipe_steps 的历史
//	       steps **合成**出版本化副本.
//	  ⇒ 三步都拿不到才返回 nil (此时才是真的"recipe 不存在").
//
//	★ 为什么 (3) 合成是安全的:
//	  recipe_steps 按 version 完整保留了历史步骤, 而 recipes 行的
//	  name/slug/industry/permissions 等元信息对**所有版本一致**
//	  (publish 只改 version/state/时间戳, 见 PublishRecipe).
//	  ⇒ 用当前元信息 + 历史 steps 合成, 语义上就是"那一版的配方".
//	  ⇒ 契约要求的"改版不影响在跑任务"得到满足.
func (s *SQLStore) GetRecipe(ctx context.Context, id string, version int) (*Recipe, error) {
	// ---- 路径 1: 精确命中 (id, version) —— 最新版本走这条 ----
	q := `SELECT id, name, slug, version, description, industry,
	  trigger, inputs, outputs, sop, permissions, success, state, tags,
	  created_by, created_at, updated_at, published_at
	  FROM recipes WHERE id = ?`
	args := []any{id}
	if version > 0 {
		q += ` AND version = ?`
		args = append(args, version)
	}
	row := s.db.QueryRowContext(ctx, q, args...)
	r, err := scanRecipe(row)
	if err == nil {
		if err := s.loadSteps(ctx, r); err != nil {
			return nil, err
		}
		return r, nil
	}
	if err != sql.ErrNoRows {
		return nil, fmt.Errorf("get recipe %s: %w", id, err)
	}

	// ---- 路径 2: 版本钉死但 recipes 行已被覆盖 ⇒ 走快照表 ----
	if version > 0 {
		if snap, serr := s.loadRecipeVersionSnapshot(ctx, id, version); serr == nil && snap != nil {
			return snap, nil
		} else if serr != nil {
			return nil, serr
		}
	}

	// ---- 路径 3: 合成 (当前元信息 + 历史 steps) ----
	//
	// ★ 只在 version>0 时尝试: version<=0 语义是"取最新", 上面路径 1 已覆盖.
	if version > 0 {
		cur, cerr := s.GetRecipe(ctx, id, 0)
		if cerr != nil {
			return nil, cerr
		}
		if cur == nil {
			return nil, nil
		}
		hist, herr := s.loadStepsOfVersion(ctx, id, version)
		if herr != nil {
			return nil, herr
		}
		if len(hist) == 0 {
			// 该版本确实没有任何步骤 ⇒ 没有可用配方.
			return nil, nil
		}
		// 用当前元信息 + 历史 steps 合成出版本化副本.
		out := *cur
		out.Version = version
		out.Steps = hist
		// state 置为 published: 该版本曾经发布过 (否则不会有 steps).
		out.State = RecipePublished
		return &out, nil
	}

	// version<=0 且未命中 ⇒ recipe 真的不存在.
	return nil, nil
}

// loadRecipeVersionSnapshot 从 recipe_versions 快照表取某一版.
//
// ★ 快照是 publish 时写入的 JSON (整个 Recipe).
//   recipe_versions 表在生产上是空的 (种子走 SaveRecipe 而非 PublishRecipe),
//   所以这条路径只是**兜底**, 真正的历史版本读取靠路径 3.
func (s *SQLStore) loadRecipeVersionSnapshot(
	ctx context.Context, recipeID string, version int,
) (*Recipe, error) {
	var raw string
	err := s.db.QueryRowContext(ctx,
		`SELECT snapshot FROM recipe_versions WHERE recipe_id = ? AND version = ?`,
		recipeID, version).Scan(&raw)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("load recipe snapshot %s v%d: %w", recipeID, version, err)
	}
	var r Recipe
	if err := json.Unmarshal([]byte(raw), &r); err != nil {
		return nil, fmt.Errorf("unmarshal recipe snapshot %s v%d: %w", recipeID, version, err)
	}
	return &r, nil
}

// loadStepsOfVersion 读取指定版本的步骤 (不经 loadSteps, 避免版本耦合).
func (s *SQLStore) loadStepsOfVersion(
	ctx context.Context, recipeID string, version int,
) ([]RecipeStep, error) {
	rows, err := s.db.QueryContext(ctx, `
SELECT step_key, name, kind, agent_name, capability, args, depends_on,
       condition, timeout_ms, retries, optional, continue_on_error, user_hint
FROM recipe_steps WHERE recipe_id = ? AND version = ? ORDER BY seq`,
		recipeID, version)
	if err != nil {
		return nil, fmt.Errorf("load steps of %s v%d: %w", recipeID, version, err)
	}
	defer rows.Close()
	var steps []RecipeStep
	for rows.Next() {
		var st RecipeStep
		var kind, args, deps string
		if err := rows.Scan(&st.ID, &st.Name, &kind, &st.AgentName, &st.Capability,
			&args, &deps, &st.Condition, &st.TimeoutMs, &st.Retries,
			&st.Optional, &st.ContinueOnError, &st.UserHint); err != nil {
			return nil, fmt.Errorf("scan step of %s v%d: %w", recipeID, version, err)
		}
		st.Kind = RecipeStepKind(kind)
		_ = json.Unmarshal([]byte(args), &st.Args)
		_ = json.Unmarshal([]byte(deps), &st.DependsOn)
		steps = append(steps, st)
	}
	return steps, rows.Err()
}

// GetRecipeBySlug 实现 Store (取最新 published).
func (s *SQLStore) GetRecipeBySlug(ctx context.Context, slug string) (*Recipe, error) {
	row := s.db.QueryRowContext(ctx, `
SELECT id, name, slug, version, description, industry,
  trigger, inputs, outputs, sop, permissions, success, state, tags,
  created_by, created_at, updated_at, published_at
FROM recipes WHERE slug = ? AND state = 'published'
ORDER BY version DESC LIMIT 1`, slug)
	r, err := scanRecipe(row)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("get recipe by slug %s: %w", slug, err)
	}
	if err := s.loadSteps(ctx, r); err != nil {
		return nil, err
	}
	return r, nil
}

// scanRecipe 从一行扫描 Recipe.
func scanRecipe(row *sql.Row) (*Recipe, error) {
	var r Recipe
	var trigger, inputs, outputs, sop, perms, tags string
	var state string
	err := row.Scan(&r.ID, &r.Name, &r.Slug, &r.Version, &r.Description, &r.Industry,
		&trigger, &inputs, &outputs, &sop, &perms, &r.Success, &state, &tags,
		&r.CreatedBy, &r.CreatedAt, &r.UpdatedAt, &r.PublishedAt)
	if err != nil {
		return nil, err
	}
	_ = json.Unmarshal([]byte(trigger), &r.Trigger)
	_ = json.Unmarshal([]byte(inputs), &r.Inputs)
	_ = json.Unmarshal([]byte(outputs), &r.Outputs)
	_ = json.Unmarshal([]byte(sop), &r.SOP)
	_ = json.Unmarshal([]byte(perms), &r.Permissions)
	_ = json.Unmarshal([]byte(tags), &r.Tags)
	r.State = RecipeState(state)
	return &r, nil
}

// loadSteps 载入 Recipe 的步骤.
func (s *SQLStore) loadSteps(ctx context.Context, r *Recipe) error {
	rows, err := s.db.QueryContext(ctx, `
SELECT step_key, name, kind, agent_name, capability, args, depends_on,
       condition, timeout_ms, retries, optional, continue_on_error, user_hint
FROM recipe_steps WHERE recipe_id = ? AND version = ? ORDER BY seq`,
		r.ID, r.Version)
	if err != nil {
		return fmt.Errorf("load steps of %s: %w", r.ID, err)
	}
	defer rows.Close()
	r.Steps = nil
	for rows.Next() {
		var st RecipeStep
		var kind, args, deps string
		if err := rows.Scan(&st.ID, &st.Name, &kind, &st.AgentName, &st.Capability,
			&args, &deps, &st.Condition, &st.TimeoutMs, &st.Retries,
			&st.Optional, &st.ContinueOnError, &st.UserHint); err != nil {
			return fmt.Errorf("scan step: %w", err)
		}
		st.Kind = RecipeStepKind(kind)
		_ = json.Unmarshal([]byte(args), &st.Args)
		_ = json.Unmarshal([]byte(deps), &st.DependsOn)
		r.Steps = append(r.Steps, st)
	}
	return rows.Err()
}

// ListRecipes 实现 Store.
func (s *SQLStore) ListRecipes(ctx context.Context, f RecipeFilter) ([]*Recipe, int, error) {
	where := []string{"1=1"}
	args := []any{}
	if f.State != "" {
		where = append(where, "state = ?")
		args = append(args, f.State)
	}
	if f.Industry != "" {
		where = append(where, "industry = ?")
		args = append(args, f.Industry)
	}
	if f.Keyword != "" {
		where = append(where, "(name LIKE ? OR description LIKE ?)")
		like := "%" + f.Keyword + "%"
		args = append(args, like, like)
	}
	cond := strings.Join(where, " AND ")

	var total int
	if err := s.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM recipes WHERE `+cond, args...).Scan(&total); err != nil {
		return nil, 0, fmt.Errorf("count recipes: %w", err)
	}

	limit := f.Limit
	if limit <= 0 {
		limit = 50
	}
	offset := f.Offset
	if offset < 0 {
		offset = 0
	}
	rows, err := s.db.QueryContext(ctx, `
SELECT id, name, slug, version, description, industry,
  trigger, inputs, outputs, sop, permissions, success, state, tags,
  created_by, created_at, updated_at, published_at
FROM recipes WHERE `+cond+` ORDER BY updated_at DESC LIMIT ? OFFSET ?`,
		append(args, limit, offset)...)
	if err != nil {
		return nil, 0, fmt.Errorf("list recipes: %w", err)
	}
	defer rows.Close()
	var out []*Recipe
	for rows.Next() {
		var r Recipe
		var trigger, inputs, outputs, sop, perms, tags, state string
		if err := rows.Scan(&r.ID, &r.Name, &r.Slug, &r.Version, &r.Description, &r.Industry,
			&trigger, &inputs, &outputs, &sop, &perms, &r.Success, &state, &tags,
			&r.CreatedBy, &r.CreatedAt, &r.UpdatedAt, &r.PublishedAt); err != nil {
			return nil, 0, fmt.Errorf("scan recipe: %w", err)
		}
		_ = json.Unmarshal([]byte(trigger), &r.Trigger)
		_ = json.Unmarshal([]byte(inputs), &r.Inputs)
		_ = json.Unmarshal([]byte(outputs), &r.Outputs)
		_ = json.Unmarshal([]byte(sop), &r.SOP)
		_ = json.Unmarshal([]byte(perms), &r.Permissions)
		_ = json.Unmarshal([]byte(tags), &r.Tags)
		r.State = RecipeState(state)
		out = append(out, &r)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, err
	}

	// ★ P0 FIX (2026-10-30, bug #list-recipes-missing-steps):
	//   list 端点之前**从不加载 steps**, 于是 API 返回的 Recipe 里
	//   Steps 恒为 nil (JSON 表现为 "steps": null).
	//
	//   后果: 前端拿到的流程定义**没有机器执行面**, 无法渲染/编辑 DAG,
	//         也无法在 UI 上校验 SOP 与步骤的对应关系.
	//   讽刺的是 GetRecipeBySlug / GetRecipe 是加载了的 —— 同一份数据
	//   在"取单个"和"取列表"两条路径上表现不一致, 属于典型的"半实现".
	//
	//   修复: 列表也补齐 steps (用已有的 loadSteps, 不重复实现).
	//   代价: 每条 recipe 多一次查询 —— recipe 数量是运营级 (几十条),
	//         可接受; 且带 idx_recipe_steps_recipe 索引, 单次 < 1ms.
	for _, r := range out {
		if err := s.loadSteps(ctx, r); err != nil {
			return nil, 0, err
		}
	}
	return out, total, nil
}

// PublishRecipe 实现 Store (版本+1 + 写快照).
func (s *SQLStore) PublishRecipe(ctx context.Context, r *Recipe, publishedBy, note string) error {
	if r == nil {
		return fmt.Errorf("orchestration: nil recipe")
	}
	// 快照 (含 steps + sop) —— 保证可回溯.
	snap, err := json.Marshal(r)
	if err != nil {
		return fmt.Errorf("marshal recipe snapshot: %w", err)
	}
	now := s.now().Unix()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	// 版本 +1: 同 slug 的旧版本保留 (唯一索引是 (slug, version)).
	newVer := r.Version + 1
	// ★ oldVer 不再使用: 旧版本的 steps **不再被删除** (见下方说明).
	//   保留它是为了让"旧版本的步骤仍在库里"这一事实可被断言/审计.

	if _, err := tx.ExecContext(ctx,
		`UPDATE recipes SET version = ?, state = ?, published_at = ?, updated_at = ? WHERE id = ?`,
		newVer, string(RecipePublished), now, now, r.ID); err != nil {
		return fmt.Errorf("publish recipe %s: %w", r.ID, err)
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT OR REPLACE INTO recipe_versions (recipe_id, version, snapshot, published_by, published_at, note)
		 VALUES (?,?,?,?,?,?)`,
		r.ID, newVer, string(snap), publishedBy, now, note); err != nil {
		return fmt.Errorf("write recipe version snapshot: %w", err)
	}
	// 步骤随版本迁移 (写新版本的步骤).
	//
	// ★★★ P0 FIX (2026-10-30, bug #task-failed-recipe-not-found-actually-version-skew):
	//
	//	★ 旧实现在这里 **DELETE 掉旧版本的 steps**:
	//
	//	  DELETE FROM recipe_steps WHERE recipe_id = ? AND version = ?  -- oldVer
	//
	//	⇒ 旧版本的步骤被**物理删除** ⇒ 历史版本彻底不可恢复.
	//
	//	★ 这才是"版本钉死"失效的**最深层根因**:
	//	  recipes 表本来就只存一行 (publish 原地 UPDATE version),
	//	  recipe_steps 本来是**唯一**能还原历史版本的地方,
	//	  偏偏 publish 时把它删了 ⇒ 历史版本的数据**双重消失**.
	//
	//	★ 与契约直接冲突 (contract-freeze §5.2):
	//	  RecipeVer int `json:"recipe_version"`  // 冻结版本, Recipe 改版不影响在跑任务
	//	  即"改版"必须**保留**旧版可执行, 而不是毁掉它.
	//
	//	★ 为什么现在可以安全地不删:
	//	  recipe_steps 的主键是 `{recipe_id}-v{version}-{step_id}` —— **带版本**,
	//	  不同版本的同名字段 step_key 落在**不同的行**, 主键不冲突.
	//	  (另有 idx_recipe_steps_key 唯一索引 (recipe_id, version, step_key) 也带 version.)
	//	  ⇒ 保留旧版本的行既安全又不冲突.
	//
	//	★ 与 SaveRecipe 的区别 (不要混淆):
	//	  saveSteps 的 DELETE 是"重写**同一个版本**" (删掉该版本的旧行再写新的),
	//	  语义正确, 必须保留.
	//	  而这里的 DELETE 删的是**另一个版本** (oldVer), 语义错误, 必须去掉.
	for i, st := range r.Steps {
		args, _ := json.Marshal(st.Args)
		deps, _ := json.Marshal(st.DependsOn)
		if _, err := tx.ExecContext(ctx, `
INSERT OR REPLACE INTO recipe_steps (
  id, recipe_id, version, step_key, seq, name, kind, agent_name, capability,
  args, depends_on, condition, timeout_ms, retries, optional,
  continue_on_error, user_hint, position
) VALUES (?,?,?,?,?,?,?,?,?, ?,?,?,?,?,?, ?,?,?)`,
			fmt.Sprintf("%s-v%d-%s", r.ID, newVer, st.ID), r.ID, newVer, st.ID, i,
			st.Name, string(st.Kind), st.AgentName, st.Capability,
			string(args), string(deps), st.Condition, st.TimeoutMs, st.Retries,
			boolToInt(st.Optional), boolToInt(st.ContinueOnError), st.UserHint, "{}"); err != nil {
			return fmt.Errorf("publish step %s: %w", st.ID, err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit publish: %w", err)
	}
	r.Version = newVer
	r.State = RecipePublished
	r.PublishedAt = now
	r.UpdatedAt = now
	return nil
}

// ArchiveRecipe 实现 Store.
func (s *SQLStore) ArchiveRecipe(ctx context.Context, id string) error {
	_, err := s.db.ExecContext(ctx,
		`UPDATE recipes SET state = ?, updated_at = ? WHERE id = ?`,
		string(RecipeArchived), s.now().Unix(), id)
	if err != nil {
		return fmt.Errorf("archive recipe %s: %w", id, err)
	}
	return nil
}

// ── Task ──────────────────────────────────────────────────────────────────

// SaveTask 实现 Store.
func (s *SQLStore) SaveTask(ctx context.Context, t *Task) error {
	if t == nil {
		return fmt.Errorf("orchestration: nil task")
	}
	cur, _ := json.Marshal(t.CurrentSteps)
	inputs, _ := json.Marshal(t.Inputs)
	outputs, _ := json.Marshal(t.Outputs)
	// ★ v2.0: 范围 / 预算 / 意图键一起持久化.
	scopeJSON, _ := json.Marshal(t.Scope)
	budgetJSON, _ := json.Marshal(t.Budget)
	_, err := s.db.ExecContext(ctx, `
INSERT OR REPLACE INTO tasks (
  id, goal_id, recipe_id, recipe_version, user_id, session_id, status,
  current_steps, inputs, outputs, error, paused_reason,
  trigger_type, correlation_id,
  intent_key, scope_json, budget_json,
  started_at, ended_at, expires_at, created_at, updated_at
) VALUES (?,?,?,?,?,?,?, ?,?,?,?,?, ?,?, ?,?,?, ?,?,?,?,?)`,
		t.ID, t.GoalID, t.RecipeID, t.RecipeVer, t.UserID, t.SessionID, string(t.Status),
		string(cur), string(inputs), string(outputs), t.Error, t.PausedReason,
		t.TriggerType, t.CorrelationID,
		t.IntentKey, string(scopeJSON), string(budgetJSON),
		t.StartedAt, t.EndedAt, t.ExpiresAt, t.CreatedAt, t.UpdatedAt)
	if err != nil {
		return fmt.Errorf("save task %s: %w", t.ID, err)
	}
	return nil
}

// GetTask 实现 Store.
func (s *SQLStore) GetTask(ctx context.Context, id string) (*Task, error) {
	row := s.db.QueryRowContext(ctx, `
SELECT id, goal_id, recipe_id, recipe_version, user_id, session_id, status,
       current_steps, inputs, outputs, error, paused_reason,
       trigger_type, correlation_id,
       intent_key, scope_json, budget_json,
       started_at, ended_at, expires_at, created_at, updated_at
FROM tasks WHERE id = ?`, id)
	t, err := scanTask(row)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("get task %s: %w", id, err)
	}
	return t, nil
}

// rowScanner 抽象 *sql.Row 与 *sql.Rows 的公共扫描能力.
//
// 为什么要抽象: scanTask 既要用于单行查询 (*sql.Row), 也要用于
// 多行查询的循环体 (*sql.Rows). 二者的 Scan 签名相同, 但类型不同.
type rowScanner interface {
	Scan(dest ...any) error
}

// scanTask 从一行扫描 Task.
func scanTask(row rowScanner) (*Task, error) {
	var t Task
	var status, cur, inputs, outputs string
	var intentKey, scopeJSON, budgetJSON string
	err := row.Scan(&t.ID, &t.GoalID, &t.RecipeID, &t.RecipeVer, &t.UserID, &t.SessionID,
		&status, &cur, &inputs, &outputs, &t.Error, &t.PausedReason,
		&t.TriggerType, &t.CorrelationID,
		&intentKey, &scopeJSON, &budgetJSON,
		&t.StartedAt, &t.EndedAt, &t.ExpiresAt, &t.CreatedAt, &t.UpdatedAt)
	if err != nil {
		return nil, err
	}
	t.Status = TaskStatus(status)
	_ = json.Unmarshal([]byte(cur), &t.CurrentSteps)
	_ = json.Unmarshal([]byte(inputs), &t.Inputs)
	_ = json.Unmarshal([]byte(outputs), &t.Outputs)
	// ★ v2.0: 恢复范围 / 预算 / 意图键.
	//   反序列化失败不阻断 (旧数据没有这三列时是零值, 引擎会走兜底预算).
	t.IntentKey = intentKey
	_ = json.Unmarshal([]byte(scopeJSON), &t.Scope)
	_ = json.Unmarshal([]byte(budgetJSON), &t.Budget)
	return &t, nil
}

// FindTaskByIntentKey 实现 Store.
func (s *SQLStore) FindTaskByIntentKey(ctx context.Context, intentKey string) (*Task, error) {
	if intentKey == "" {
		return nil, nil
	}
	row := s.db.QueryRowContext(ctx, `
SELECT id, goal_id, recipe_id, recipe_version, user_id, session_id, status,
       current_steps, inputs, outputs, error, paused_reason,
       trigger_type, correlation_id,
       intent_key, scope_json, budget_json,
       started_at, ended_at, expires_at, created_at, updated_at
FROM tasks WHERE intent_key = ? LIMIT 1`, intentKey)
	t, err := scanTask(row)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("find task by intent key: %w", err)
	}
	return t, nil
}

// ClaimNextPendingTask 实现 Store.
//
// ★ 原子性: 在**单个事务**内完成 "选最早 pending → 置 running → 读回".
//
//	多个 Hub 实例并发时, SQLite 的写锁保证只有一个事务能完成置位,
//	其它事务读到的 status 已不是 pending ⇒ 不会重复领取.
//
// ★ 为什么必须置为 running 而不是保持 pending:
//
//	若保持 pending, 另一个实例会立刻领走同一个 Task ⇒ 并发执行 ⇒
//	重复 LLM 调用 + 重复投递.
func (s *SQLStore) ClaimNextPendingTask(ctx context.Context, now int64) (*Task, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("claim task begin tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var id string
	err = tx.QueryRowContext(ctx,
		`SELECT id FROM tasks WHERE status = ? ORDER BY created_at ASC LIMIT 1`,
		string(TaskPending)).Scan(&id)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("claim task select: %w", err)
	}
	res, err := tx.ExecContext(ctx,
		`UPDATE tasks SET status = ?, started_at = ?, updated_at = ? WHERE id = ? AND status = ?`,
		string(TaskRunning), now, now, id, string(TaskPending))
	if err != nil {
		return nil, fmt.Errorf("claim task update: %w", err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		// 被别人抢走了 (status 已变) ⇒ 本次放弃.
		return nil, nil
	}
	row := tx.QueryRowContext(ctx, `
SELECT id, goal_id, recipe_id, recipe_version, user_id, session_id, status,
       current_steps, inputs, outputs, error, paused_reason,
       trigger_type, correlation_id,
       intent_key, scope_json, budget_json,
       started_at, ended_at, expires_at, created_at, updated_at
FROM tasks WHERE id = ?`, id)
	t, err := scanTask(row)
	if err != nil {
		return nil, fmt.Errorf("claim task scan: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("claim task commit: %w", err)
	}
	return t, nil
}

// ListTasks 实现 Store.
func (s *SQLStore) ListTasks(ctx context.Context, f TaskFilter) ([]*Task, int, error) {
	where := []string{"1=1"}
	args := []any{}
	if f.UserID != "" {
		where = append(where, "user_id = ?")
		args = append(args, f.UserID)
	}
	if f.Status != "" {
		where = append(where, "status = ?")
		args = append(args, f.Status)
	}
	if f.RecipeID != "" {
		where = append(where, "recipe_id = ?")
		args = append(args, f.RecipeID)
	}
	if f.CorrelationID != "" {
		where = append(where, "correlation_id = ?")
		args = append(args, f.CorrelationID)
	}
	if f.Start > 0 {
		where = append(where, "created_at >= ?")
		args = append(args, f.Start)
	}
	if f.End > 0 {
		where = append(where, "created_at <= ?")
		args = append(args, f.End)
	}
	cond := strings.Join(where, " AND ")

	var total int
	if err := s.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM tasks WHERE `+cond, args...).Scan(&total); err != nil {
		return nil, 0, fmt.Errorf("count tasks: %w", err)
	}
	limit := f.Limit
	if limit <= 0 {
		limit = 50
	}
	offset := f.Offset
	if offset < 0 {
		offset = 0
	}
	rows, err := s.db.QueryContext(ctx, `
SELECT id, goal_id, recipe_id, recipe_version, user_id, session_id, status,
       current_steps, inputs, outputs, error, paused_reason,
       trigger_type, correlation_id,
       intent_key, scope_json, budget_json,
       started_at, ended_at, expires_at, created_at, updated_at
FROM tasks WHERE `+cond+` ORDER BY created_at DESC LIMIT ? OFFSET ?`,
		append(args, limit, offset)...)
	if err != nil {
		return nil, 0, fmt.Errorf("list tasks: %w", err)
	}
	defer rows.Close()
	var out []*Task
	for rows.Next() {
		t, err := scanTask(rows)
		if err != nil {
			return nil, 0, fmt.Errorf("scan task: %w", err)
		}
		out = append(out, t)
	}
	return out, total, rows.Err()
}

// UpdateTaskStatus 实现 Store.
func (s *SQLStore) UpdateTaskStatus(ctx context.Context, id string, status TaskStatus, errMsg, paused string) error {
	now := s.now().Unix()
	_, err := s.db.ExecContext(ctx, `
UPDATE tasks SET status = ?, error = ?, paused_reason = ?, updated_at = ?,
  ended_at = CASE WHEN ? IN ('succeeded','failed','cancelled','expired') THEN ? ELSE ended_at END
WHERE id = ?`,
		string(status), errMsg, paused, now, string(status), now, id)
	if err != nil {
		return fmt.Errorf("update task status %s: %w", id, err)
	}
	return nil
}

// ── Checkpoint ────────────────────────────────────────────────────────────

// AppendCheckpoint 实现 Store (append-only).
func (s *SQLStore) AppendCheckpoint(ctx context.Context, cp *TaskCheckpoint) (*TaskCheckpoint, error) {
	if cp == nil {
		return nil, fmt.Errorf("orchestration: nil checkpoint")
	}
	seq := cp.Seq
	if seq <= 0 {
		next, err := s.NextCheckpointSeq(ctx, cp.TaskID)
		if err != nil {
			return nil, err
		}
		seq = next
	}
	if cp.CreatedAt == 0 {
		cp.CreatedAt = s.now().Unix()
	}
	cp.StateBytes = len(cp.State)
	res, err := s.db.ExecContext(ctx, `
INSERT INTO task_checkpoints (task_id, seq, step_id, state, state_bytes, event, trace_id, created_at)
VALUES (?,?,?,?,?,?,?,?)`,
		cp.TaskID, seq, cp.StepID, cp.State, cp.StateBytes, cp.Event, cp.TraceID, cp.CreatedAt)
	if err != nil {
		return nil, fmt.Errorf("append checkpoint for task %s: %w", cp.TaskID, err)
	}
	if id, err := res.LastInsertId(); err == nil {
		cp.ID = id
	}
	cp.Seq = seq
	return cp, nil
}

// ListCheckpoints 实现 Store.
func (s *SQLStore) ListCheckpoints(ctx context.Context, taskID string, fromSeq, limit int) ([]*TaskCheckpoint, error) {
	q := `SELECT id, task_id, seq, step_id, state, state_bytes, event, trace_id, created_at
FROM task_checkpoints WHERE task_id = ?`
	args := []any{taskID}
	if fromSeq > 0 {
		// ★ 严格大于 (2026-10-28 线上实测暴露的重复推送 bug):
		//
		//	原实现是 `seq >= ?` ⇒ fromSeq 那一行**每次都被重复返回**.
		//	SSE 消费端把 fromSeq 记为"最后推送的 seq", 下次又拿到同一行
		//	⇒ 同一个事件被无限重复推送 (实测: seq=1 的 step_start
		//	被连续推了 6 次).
		//
		//	语义澄清: fromSeq 是**已推送**的 seq (exclusive 下界),
		//	即"从 fromSeq 之后开始". fromSeq=0 ⇒ 从头开始 (不过滤).
		q += ` AND seq > ?`
		args = append(args, fromSeq)
	}
	q += ` ORDER BY seq ASC`
	if limit > 0 {
		q += ` LIMIT ?`
		args = append(args, limit)
	}
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("list checkpoints of %s: %w", taskID, err)
	}
	defer rows.Close()
	var out []*TaskCheckpoint
	for rows.Next() {
		var cp TaskCheckpoint
		if err := rows.Scan(&cp.ID, &cp.TaskID, &cp.Seq, &cp.StepID, &cp.State,
			&cp.StateBytes, &cp.Event, &cp.TraceID, &cp.CreatedAt); err != nil {
			return nil, fmt.Errorf("scan checkpoint: %w", err)
		}
		out = append(out, &cp)
	}
	return out, rows.Err()
}

// NextCheckpointSeq 实现 Store.
func (s *SQLStore) NextCheckpointSeq(ctx context.Context, taskID string) (int, error) {
	var maxSeq sql.NullInt64
	if err := s.db.QueryRowContext(ctx,
		`SELECT MAX(seq) FROM task_checkpoints WHERE task_id = ?`, taskID).Scan(&maxSeq); err != nil {
		return 0, fmt.Errorf("max checkpoint seq of %s: %w", taskID, err)
	}
	if !maxSeq.Valid {
		return 1, nil
	}
	return int(maxSeq.Int64) + 1, nil
}

// SaveRunState 实现 Store.
//
// ★ 状态存在 checkpoint 的 state 字段里 (最后一个 checkpoint 的快照),
//
//	而不是单独建表 —— 这样"状态"与"状态产生的事件"天然同源,
//	不会出现"状态落后于事件"的不一致.
func (s *SQLStore) SaveRunState(ctx context.Context, taskID string, state *RunState) error {
	if state == nil {
		return nil
	}
	blob, err := json.Marshal(state)
	if err != nil {
		return fmt.Errorf("marshal run state: %w", err)
	}
	cp := &TaskCheckpoint{
		TaskID: taskID,
		StepID: "",
		State:  string(blob),
		Event:  CkptCheckpoint,
	}
	_, err = s.AppendCheckpoint(ctx, cp)
	return err
}

// LoadRunState 实现 Store.
func (s *SQLStore) LoadRunState(ctx context.Context, taskID string) (*RunState, error) {
	var state string
	err := s.db.QueryRowContext(ctx,
		`SELECT state FROM task_checkpoints WHERE task_id = ? AND event = ?
		 ORDER BY seq DESC LIMIT 1`, taskID, CkptCheckpoint).Scan(&state)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("load run state of %s: %w", taskID, err)
	}
	var rs RunState
	if err := json.Unmarshal([]byte(state), &rs); err != nil {
		return nil, fmt.Errorf("unmarshal run state of %s: %w", taskID, err)
	}
	return &rs, nil
}

// SaveStepRun 实现 Store.
func (s *SQLStore) SaveStepRun(ctx context.Context, r *TaskStepRun) error {
	if r == nil {
		return fmt.Errorf("orchestration: nil step run")
	}
	input, _ := json.Marshal(r.Input)
	output, _ := json.Marshal(r.Output)
	_, err := s.db.ExecContext(ctx, `
INSERT OR REPLACE INTO task_step_runs (
  id, task_id, step_id, attempt, status, input, output, error,
  duration_ms, started_at, ended_at
) VALUES (?,?,?,?,?,?,?,?,?,?,?)`,
		r.ID, r.TaskID, r.StepID, r.Attempt, r.Status,
		string(input), string(output), r.Error,
		r.DurationMs, r.StartedAt, r.EndedAt)
	if err != nil {
		return fmt.Errorf("save step run %s: %w", r.ID, err)
	}
	return nil
}

// ListStepRuns 实现 Store.
func (s *SQLStore) ListStepRuns(ctx context.Context, taskID string) ([]*TaskStepRun, error) {
	rows, err := s.db.QueryContext(ctx, `
SELECT id, task_id, step_id, attempt, status, input, output, error,
       duration_ms, started_at, ended_at
FROM task_step_runs WHERE task_id = ? ORDER BY started_at ASC`, taskID)
	if err != nil {
		return nil, fmt.Errorf("list step runs of %s: %w", taskID, err)
	}
	defer rows.Close()
	var out []*TaskStepRun
	for rows.Next() {
		var r TaskStepRun
		var input, output string
		if err := rows.Scan(&r.ID, &r.TaskID, &r.StepID, &r.Attempt, &r.Status,
			&input, &output, &r.Error, &r.DurationMs, &r.StartedAt, &r.EndedAt); err != nil {
			return nil, fmt.Errorf("scan step run: %w", err)
		}
		_ = json.Unmarshal([]byte(input), &r.Input)
		_ = json.Unmarshal([]byte(output), &r.Output)
		out = append(out, &r)
	}
	return out, rows.Err()
}

// ── Approval ──────────────────────────────────────────────────────────────

// CreateApproval 实现 Store.
func (s *SQLStore) CreateApproval(ctx context.Context, a *TaskApproval) error {
	if a == nil {
		return fmt.Errorf("orchestration: nil approval")
	}
	options, _ := json.Marshal(a.Options)
	if a.CreatedAt == 0 {
		a.CreatedAt = s.now().Unix()
	}
	_, err := s.db.ExecContext(ctx, `
INSERT OR REPLACE INTO task_approvals (
  id, task_id, step_id, kind, prompt, options, token,
  status, decided_by, decided_at, comment, created_at
) VALUES (?,?,?,?,?,?,?, ?,?,?,?,?)`,
		a.ID, a.TaskID, a.StepID, a.Kind, a.Prompt, string(options), a.Token,
		a.Status, a.DecidedBy, a.DecidedAt, a.Comment, a.CreatedAt)
	if err != nil {
		return fmt.Errorf("create approval %s: %w", a.ID, err)
	}
	return nil
}

// GetApproval 实现 Store.
func (s *SQLStore) GetApproval(ctx context.Context, id string) (*TaskApproval, error) {
	row := s.db.QueryRowContext(ctx, `
SELECT id, task_id, step_id, kind, prompt, options, token,
       status, decided_by, decided_at, comment, created_at
FROM task_approvals WHERE id = ?`, id)
	var a TaskApproval
	var options string
	err := row.Scan(&a.ID, &a.TaskID, &a.StepID, &a.Kind, &a.Prompt, &options, &a.Token,
		&a.Status, &a.DecidedBy, &a.DecidedAt, &a.Comment, &a.CreatedAt)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("get approval %s: %w", id, err)
	}
	_ = json.Unmarshal([]byte(options), &a.Options)
	return &a, nil
}

// ListApprovals 实现 Store.
func (s *SQLStore) ListApprovals(ctx context.Context, taskID, status string, limit int) ([]*TaskApproval, error) {
	q := `SELECT id, task_id, step_id, kind, prompt, options, token,
       status, decided_by, decided_at, comment, created_at
FROM task_approvals WHERE 1=1`
	args := []any{}
	if taskID != "" {
		q += ` AND task_id = ?`
		args = append(args, taskID)
	}
	if status != "" {
		q += ` AND status = ?`
		args = append(args, status)
	}
	q += ` ORDER BY created_at ASC`
	if limit > 0 {
		q += ` LIMIT ?`
		args = append(args, limit)
	}
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("list approvals: %w", err)
	}
	defer rows.Close()
	var out []*TaskApproval
	for rows.Next() {
		var a TaskApproval
		var options string
		if err := rows.Scan(&a.ID, &a.TaskID, &a.StepID, &a.Kind, &a.Prompt, &options, &a.Token,
			&a.Status, &a.DecidedBy, &a.DecidedAt, &a.Comment, &a.CreatedAt); err != nil {
			return nil, fmt.Errorf("scan approval: %w", err)
		}
		_ = json.Unmarshal([]byte(options), &a.Options)
		out = append(out, &a)
	}
	return out, rows.Err()
}

// DecideApproval 实现 Store (幂等).
func (s *SQLStore) DecideApproval(ctx context.Context, id, decision, decidedBy, comment string) (*TaskApproval, error) {
	cur, err := s.GetApproval(ctx, id)
	if err != nil {
		return nil, err
	}
	if cur == nil {
		return nil, fmt.Errorf("orchestration: approval %s not found", id)
	}
	// 幂等: 已决策 ⇒ 直接返回.
	if cur.Status != ApprovalPending {
		return cur, nil
	}
	var newStatus string
	switch decision {
	case "approve", "approved":
		newStatus = ApprovalApproved
	case "reject", "rejected":
		newStatus = ApprovalRejected
	default:
		return nil, fmt.Errorf("orchestration: unknown decision %q", decision)
	}
	now := s.now().Unix()
	// 条件更新保证并发下只有一个决策生效.
	res, err := s.db.ExecContext(ctx, `
UPDATE task_approvals SET status = ?, decided_by = ?, decided_at = ?, comment = ?
WHERE id = ? AND status = ?`,
		newStatus, decidedBy, now, comment, id, ApprovalPending)
	if err != nil {
		return nil, fmt.Errorf("decide approval %s: %w", id, err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		// 并发下已被他人决策 ⇒ 返回最新状态.
		return s.GetApproval(ctx, id)
	}
	cur.Status = newStatus
	cur.DecidedBy = decidedBy
	cur.DecidedAt = now
	cur.Comment = comment
	return cur, nil
}

// ── 补偿台账 ──────────────────────────────────────────────────────────────

// RecordCompensation 实现 Store (幂等).
func (s *SQLStore) RecordCompensation(ctx context.Context, c *Compensation) error {
	if c == nil {
		return fmt.Errorf("orchestration: nil compensation")
	}
	payload, _ := json.Marshal(c.Payload)
	if c.CreatedAt == 0 {
		c.CreatedAt = s.now().Unix()
	}
	_, err := s.db.ExecContext(ctx, `
INSERT OR IGNORE INTO task_compensations (
  id, task_id, step_id, seq, effect_key, action, payload,
  status, reversible, error, created_at, compensated_at
) VALUES (?,?,?,?,?,?,?, ?,?,?,?,?)`,
		c.ID, c.TaskID, c.StepID, c.Seq, c.EffectKey, c.Action, string(payload),
		c.Status, boolToInt(c.Reversible), c.Error, c.CreatedAt, c.CompensatedAt)
	if err != nil {
		return fmt.Errorf("record compensation %s: %w", c.ID, err)
	}
	return nil
}

// ListCompensations 实现 Store.
func (s *SQLStore) ListCompensations(ctx context.Context, taskID string) ([]*Compensation, error) {
	rows, err := s.db.QueryContext(ctx, `
SELECT id, task_id, step_id, seq, effect_key, action, payload,
       status, reversible, error, created_at, compensated_at
FROM task_compensations WHERE task_id = ? ORDER BY seq ASC`, taskID)
	if err != nil {
		return nil, fmt.Errorf("list compensations of %s: %w", taskID, err)
	}
	defer rows.Close()
	var out []*Compensation
	for rows.Next() {
		var c Compensation
		var payload string
		var reversible int
		if err := rows.Scan(&c.ID, &c.TaskID, &c.StepID, &c.Seq, &c.EffectKey, &c.Action,
			&payload, &c.Status, &reversible, &c.Error, &c.CreatedAt, &c.CompensatedAt); err != nil {
			return nil, fmt.Errorf("scan compensation: %w", err)
		}
		_ = json.Unmarshal([]byte(payload), &c.Payload)
		c.Reversible = reversible != 0
		out = append(out, &c)
	}
	return out, rows.Err()
}

// UpdateCompensationStatus 实现 Store.
func (s *SQLStore) UpdateCompensationStatus(ctx context.Context, id, status, errMsg string, at int64) error {
	_, err := s.db.ExecContext(ctx,
		`UPDATE task_compensations SET status = ?, error = ?, compensated_at = ? WHERE id = ?`,
		status, errMsg, at, id)
	if err != nil {
		return fmt.Errorf("update compensation %s: %w", id, err)
	}
	return nil
}

// SaveGoal 实现 Store (upsert).
func (s *SQLStore) SaveGoal(ctx context.Context, g *Goal) error {
	if g == nil {
		return fmt.Errorf("nil goal")
	}
	if g.CreatedAt == 0 {
		g.CreatedAt = s.now().Unix()
	}
	inputs, _ := json.Marshal(g.Inputs)
	if string(inputs) == "null" {
		inputs = []byte("{}")
	}
	missing, _ := json.Marshal(g.Missing)
	if string(missing) == "null" {
		missing = []byte("[]")
	}
	alts, _ := json.Marshal(g.Alternatives)
	if string(alts) == "null" {
		alts = []byte("[]")
	}
	_, err := s.db.ExecContext(ctx, `
INSERT INTO goals (id, user_id, session_id, raw_text, recipe_id, recipe_version,
  inputs, missing, confidence, source, alternatives, task_id, created_at)
VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?)
ON CONFLICT(id) DO UPDATE SET
  recipe_id=excluded.recipe_id,
  recipe_version=excluded.recipe_version, inputs=excluded.inputs,
  missing=excluded.missing, confidence=excluded.confidence,
  source=excluded.source, alternatives=excluded.alternatives,
  task_id=excluded.task_id`,
		g.ID, g.UserID, g.SessionID, g.RawText, g.RecipeID, g.RecipeVer,
		string(inputs), string(missing), g.Confidence, string(g.Source),
		string(alts), g.TaskID, g.CreatedAt)
	if err != nil {
		return fmt.Errorf("save goal %s: %w", g.ID, err)
	}
	return nil
}

// GetGoal 实现 Store.
func (s *SQLStore) GetGoal(ctx context.Context, id string) (*Goal, error) {
	var g Goal
	var inputs, missing, alts, source string
	err := s.db.QueryRowContext(ctx, `
SELECT id, user_id, session_id, raw_text, recipe_id, recipe_version,
  inputs, missing, confidence, source, alternatives, task_id, created_at
FROM goals WHERE id = ?`, id).Scan(
		&g.ID, &g.UserID, &g.SessionID, &g.RawText, &g.RecipeID, &g.RecipeVer,
		&inputs, &missing, &g.Confidence, &source, &alts, &g.TaskID, &g.CreatedAt)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("get goal %s: %w", id, err)
	}
	g.Source = GoalSource(source)
	_ = json.Unmarshal([]byte(inputs), &g.Inputs)
	if g.Inputs == nil {
		g.Inputs = map[string]any{}
	}
	_ = json.Unmarshal([]byte(missing), &g.Missing)
	_ = json.Unmarshal([]byte(alts), &g.Alternatives)
	return &g, nil
}

// ListGoals 实现 Store.
func (s *SQLStore) ListGoals(ctx context.Context, userID, sessionID string, limit int) ([]*Goal, error) {
	if limit <= 0 {
		limit = 50
	}
	q := `SELECT id, user_id, session_id, raw_text, recipe_id, recipe_version,
  inputs, missing, confidence, source, alternatives, task_id, created_at
FROM goals WHERE 1=1`
	var args []any
	if userID != "" {
		q += ` AND user_id = ?`
		args = append(args, userID)
	}
	if sessionID != "" {
		q += ` AND session_id = ?`
		args = append(args, sessionID)
	}
	q += ` ORDER BY created_at DESC LIMIT ?`
	args = append(args, limit)
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("list goals: %w", err)
	}
	defer rows.Close()
	var out []*Goal
	for rows.Next() {
		var g Goal
		var inputs, missing, alts, source string
		if err := rows.Scan(&g.ID, &g.UserID, &g.SessionID, &g.RawText,
			&g.RecipeID, &g.RecipeVer, &inputs, &missing, &g.Confidence,
			&source, &alts, &g.TaskID, &g.CreatedAt); err != nil {
			return nil, fmt.Errorf("scan goal: %w", err)
		}
		g.Source = GoalSource(source)
		_ = json.Unmarshal([]byte(inputs), &g.Inputs)
		if g.Inputs == nil {
			g.Inputs = map[string]any{}
		}
		_ = json.Unmarshal([]byte(missing), &g.Missing)
		_ = json.Unmarshal([]byte(alts), &g.Alternatives)
		out = append(out, &g)
	}
	return out, rows.Err()
}

// boolToInt 把 bool 转 0/1.
func boolToInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

// ── 投递记录 (Phase 4) ────────────────────────────────────────────────────

// RecordDelivery 实现 DeliveryStore (upsert by idempotency_key).
func (s *SQLStore) RecordDelivery(ctx context.Context, d *DeliveryRecord) error {
	if d == nil {
		return fmt.Errorf("orchestration: nil delivery record")
	}
	recipients, _ := json.Marshal(d.Recipients)
	if d.CreatedAt == 0 {
		d.CreatedAt = s.now().Unix()
	}
	_, err := s.db.ExecContext(ctx, `
INSERT OR REPLACE INTO task_deliveries (
  idempotency_key, task_id, channel, recipients, status, ack, error,
  created_at, delivered_at
) VALUES (?,?,?,?,?,?,?,?,?)`,
		d.IdempotencyKey, d.TaskID, string(d.Channel), string(recipients),
		d.Status, d.Ack, d.Error, d.CreatedAt, d.DeliveredAt)
	if err != nil {
		return fmt.Errorf("record delivery %s: %w", d.IdempotencyKey, err)
	}
	return nil
}

// GetDelivery 实现 DeliveryStore.
func (s *SQLStore) GetDelivery(ctx context.Context, key string) (*DeliveryRecord, error) {
	row := s.db.QueryRowContext(ctx, `
SELECT idempotency_key, task_id, channel, recipients, status, ack, error,
       created_at, delivered_at
FROM task_deliveries WHERE idempotency_key = ?`, key)
	var d DeliveryRecord
	var channel, recipients string
	err := row.Scan(&d.IdempotencyKey, &d.TaskID, &channel, &recipients,
		&d.Status, &d.Ack, &d.Error, &d.CreatedAt, &d.DeliveredAt)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("get delivery %s: %w", key, err)
	}
	d.Channel = DeliveryChannel(channel)
	_ = json.Unmarshal([]byte(recipients), &d.Recipients)
	return &d, nil
}

// ListDeliveries 实现 DeliveryStore.
func (s *SQLStore) ListDeliveries(ctx context.Context, taskID string) ([]*DeliveryRecord, error) {
	rows, err := s.db.QueryContext(ctx, `
SELECT idempotency_key, task_id, channel, recipients, status, ack, error,
       created_at, delivered_at
FROM task_deliveries WHERE task_id = ? ORDER BY created_at ASC`, taskID)
	if err != nil {
		return nil, fmt.Errorf("list deliveries of %s: %w", taskID, err)
	}
	defer rows.Close()
	var out []*DeliveryRecord
	for rows.Next() {
		var d DeliveryRecord
		var channel, recipients string
		if err := rows.Scan(&d.IdempotencyKey, &d.TaskID, &channel, &recipients,
			&d.Status, &d.Ack, &d.Error, &d.CreatedAt, &d.DeliveredAt); err != nil {
			return nil, fmt.Errorf("scan delivery: %w", err)
		}
		d.Channel = DeliveryChannel(channel)
		_ = json.Unmarshal([]byte(recipients), &d.Recipients)
		out = append(out, &d)
	}
	return out, rows.Err()
}
