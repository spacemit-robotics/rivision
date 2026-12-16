/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    report.go
 * @Package   :    storage
 * @Brief     :    报告持久化存储访问对象 (reports).
 *
 * @Why (2026-11-03, bug #report-only-in-session-metadata):
 *	ReportAgent 生成的历史报告只写进 chat_sessions.metadata
 *	("last_report" / "report_type"), 存在两个问题:
 *	  1. **不可检索**: metadata 是单个 JSON blob, 无法按时间/类型/摄像头做查询,
 *	     也无法被 FTS5 全文索引 ⇒ "历史报告"这个能力实际上不存在;
 *	  2. **易丢失**: session 一清理报告就没了; 多用户场景下报告混在会话里,
 *	     无法作为组织级知识资产沉淀.
 *
 *	新增 reports 表后:
 *	  - 报告成为一等公民 (独立表, 可按 session/user/type/time 查询);
 *	  - 提供 FTS5 全文索引, 报告正文可被语义检索 (与 Worker 的
 *	    detections_fts / episodes_fts 形成完整知识层);
 *	  - 后续可以接 Hub 侧 RAG 的 KnowledgeStore, 让"报告→知识"闭环成立.
 *
 * @Note:
 *	保留 chat_sessions.metadata 的写入 (向后兼容: 前端仍从那里读最近一份),
 *	本表是**追加**的持久化副本, 不改变现有读取路径.
 *------------------------------------------------------------------------------
 */

package storage

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"
	"time"
)

// jsonMarshal 是 json.Marshal 的薄封装 (便于集中处理错误).
func jsonMarshal(v any) ([]byte, error) {
	return json.Marshal(v)
}

// scanner 抽象 *sql.Row 与 *sql.Rows 的公共扫描能力.
type scanner interface {
	Scan(dest ...any) error
}

// scanReport 从一行结果扫描出 Report.
func scanReport(s scanner) (*Report, error) {
	var (
		r         Report
		cameraIDs string
	)
	err := s.Scan(&r.ID, &r.SessionID, &r.UserID, &r.ReportType, &r.Format, &r.Title,
		&r.Content, &r.TimeStart, &r.TimeEnd, &cameraIDs, &r.CreatedAt)
	if err != nil {
		if err == sql.ErrNoRows {
			return nil, err
		}
		return nil, fmt.Errorf("scan report: %w", err)
	}
	if cameraIDs != "" {
		_ = json.Unmarshal([]byte(cameraIDs), &r.CameraIDs)
	}
	return &r, nil
}

// Report 报告记录.
type Report struct {
	ID        string `json:"id"`
	SessionID string `json:"session_id"`
	UserID    string `json:"user_id"`
	// ReportType 报告类型 (daily / weekly / custom / incident ...).
	ReportType string `json:"report_type"`
	// Format 输出格式 (markdown / html).
	Format string `json:"format"`
	// Title 报告标题.
	Title string `json:"title"`
	// Content 报告正文 (markdown/html).
	Content string `json:"content"`
	// TimeStart / TimeEnd 报告覆盖的数据时间范围 (unix 秒).
	TimeStart int64 `json:"time_start"`
	TimeEnd   int64 `json:"time_end"`
	// CameraIDs 报告涉及的摄像头.
	CameraIDs []string `json:"camera_ids,omitempty"`
	// CreatedAt 生成时间 (unix 秒).
	CreatedAt int64 `json:"created_at"`
}

// ReportDAO 报告存储访问对象.
type ReportDAO struct {
	db *DB
}

// NewReportDAO 创建 ReportDAO.
func NewReportDAO(db *DB) *ReportDAO {
	return &ReportDAO{db: db}
}

// Init 创建 reports 表 + FTS5 索引.
//
// FTS5 索引用 external content 模式, 与 reports 表共享数据,
// 避免双写不一致 (SQLite 的标准做法).
func (d *ReportDAO) Init() error {
	_, err := d.db.Exec(`
		CREATE TABLE IF NOT EXISTS reports (
			id          TEXT PRIMARY KEY,
			session_id  TEXT NOT NULL DEFAULT '',
			user_id     TEXT NOT NULL DEFAULT '',
			report_type TEXT NOT NULL DEFAULT '',
			format      TEXT NOT NULL DEFAULT 'markdown',
			title       TEXT NOT NULL DEFAULT '',
			content     TEXT NOT NULL DEFAULT '',
			time_start  INTEGER NOT NULL DEFAULT 0,
			time_end    INTEGER NOT NULL DEFAULT 0,
			camera_ids  TEXT NOT NULL DEFAULT '[]',
			created_at  INTEGER NOT NULL DEFAULT 0
		)`)
	if err != nil {
		return fmt.Errorf("create reports table: %w", err)
	}

	_, err = d.db.Exec(`CREATE INDEX IF NOT EXISTS idx_reports_session ON reports(session_id)`)
	if err != nil {
		return fmt.Errorf("create idx_reports_session: %w", err)
	}
	_, err = d.db.Exec(`CREATE INDEX IF NOT EXISTS idx_reports_created ON reports(created_at DESC)`)
	if err != nil {
		return fmt.Errorf("create idx_reports_created: %w", err)
	}
	_, err = d.db.Exec(`CREATE INDEX IF NOT EXISTS idx_reports_type ON reports(report_type)`)
	if err != nil {
		return fmt.Errorf("create idx_reports_type: %w", err)
	}

	// FTS5 全文索引 (报告正文可被检索).
	//
	// 用 content= 外部内容表 + triggers 同步, 保证 reports 与 reports_fts 一致.
	//
	// ★ tokenize = "trigram" (2026-11-03):
	//
	//	FTS5 默认的 unicode61 分词器把**连续中文当作一个词**,
	//	所以搜 "徘徊" 无法命中 "一名人员在门口徘徊" —— 中文检索直接失效.
	//	trigram 分词器按 3 字符切分, 对中文子串检索有效.
	//
	//	与 Worker 侧保持一致:
	//	  - detections_fts: tokenize = "trigram"
	//	  - episodes_fts:   tokenize = 'trigram'
	//	保证 Hub 与 Worker 的中文检索语义相同.
	_, err = d.db.Exec(`
		CREATE VIRTUAL TABLE IF NOT EXISTS reports_fts USING fts5(
			title, content, report_type,
			content='reports', content_rowid='rowid',
			tokenize = "trigram"
		)`)
	if err != nil {
		return fmt.Errorf("create reports_fts: %w", err)
	}

	_, err = d.db.Exec(`
		CREATE TRIGGER IF NOT EXISTS reports_ai_fts AFTER INSERT ON reports BEGIN
			INSERT INTO reports_fts(rowid, title, content, report_type)
			VALUES (new.rowid, new.title, new.content, new.report_type);
		END`)
	if err != nil {
		return fmt.Errorf("create reports_ai_fts: %w", err)
	}

	_, err = d.db.Exec(`
		CREATE TRIGGER IF NOT EXISTS reports_ad_fts AFTER DELETE ON reports BEGIN
			INSERT INTO reports_fts(reports_fts, rowid, title, content, report_type)
			VALUES ('delete', old.rowid, old.title, old.content, old.report_type);
		END`)
	if err != nil {
		return fmt.Errorf("create reports_ad_fts: %w", err)
	}

	_, err = d.db.Exec(`
		CREATE TRIGGER IF NOT EXISTS reports_au_fts AFTER UPDATE ON reports BEGIN
			INSERT INTO reports_fts(reports_fts, rowid, title, content, report_type)
			VALUES ('delete', old.rowid, old.title, old.content, old.report_type);
			INSERT INTO reports_fts(rowid, title, content, report_type)
			VALUES (new.rowid, new.title, new.content, new.report_type);
		END`)
	if err != nil {
		return fmt.Errorf("create reports_au_fts: %w", err)
	}

	return nil
}

// Save 插入或更新一份报告 (按 id upsert).
func (d *ReportDAO) Save(r *Report) error {
	if r == nil {
		return fmt.Errorf("nil report")
	}
	if r.CreatedAt == 0 {
		r.CreatedAt = time.Now().Unix()
	}
	cameraIDs := "[]"
	if len(r.CameraIDs) > 0 {
		b, err := jsonMarshal(r.CameraIDs)
		if err != nil {
			return fmt.Errorf("marshal camera_ids: %w", err)
		}
		cameraIDs = string(b)
	}

	_, err := d.db.Exec(`
		INSERT INTO reports (id, session_id, user_id, report_type, format, title, content,
		                     time_start, time_end, camera_ids, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(id) DO UPDATE SET
			session_id  = excluded.session_id,
			user_id     = excluded.user_id,
			report_type = excluded.report_type,
			format      = excluded.format,
			title       = excluded.title,
			content     = excluded.content,
			time_start  = excluded.time_start,
			time_end    = excluded.time_end,
			camera_ids  = excluded.camera_ids,
			created_at  = excluded.created_at`,
		r.ID, r.SessionID, r.UserID, r.ReportType, r.Format, r.Title, r.Content,
		r.TimeStart, r.TimeEnd, cameraIDs, r.CreatedAt)
	if err != nil {
		return fmt.Errorf("save report: %w", err)
	}
	return nil
}

// Get 按 id 取一份报告 (带归属校验).
//
// 越权时返回 sql.ErrNoRows, 与 "不存在" 不可区分, 避免泄漏 ID 是否有效.
func (d *ReportDAO) Get(id string, scope ReportScope) (*Report, error) {
	sc, sargs := scope.scopeCond("reports")
	args := append([]any{id}, sargs...)
	row := d.db.QueryRow(`
		SELECT id, session_id, user_id, report_type, format, title, content,
		       time_start, time_end, camera_ids, created_at
		FROM reports WHERE id = ?`+sc, args...)

	r, err := scanReport(row)
	if err != nil {
		return nil, err
	}
	return r, nil
}

// ListOptions 报告列表查询选项.
type ListOptions struct {
	SessionID  string
	UserID     string
	ReportType string
	// Since / Until 为 unix 秒; 0 表示不限.
	Since int64
	Until int64
	Limit  int
	Offset int
}

// ReportScope 限定报告查询的可见范围.
//
// 报告含用户会话关联信息、摄像头与分析数据, 属敏感数据, 因此归属限制由
// DAO 层统一执行, 而不是依赖调用方记得加过滤条件.
//
//   - All=true      : 管理员, 不限归属
//   - 否则 UserID 非空: 仅可见该用户的报告
//   - 否则           : 什么都看不到 (未鉴权/无归属)
type ReportScope struct {
	UserID string
	All    bool
}

// scopeCond 生成归属过滤 SQL 片段 (含前导 AND).
func (s ReportScope) scopeCond(alias string) (string, []any) {
	if s.All {
		return "", nil
	}
	if s.UserID == "" {
		// 无归属 ⇒ 恒假, 杜绝"忘记传 scope 就全量泄漏".
		return " AND 1=0", nil
	}
	return fmt.Sprintf(" AND %s.user_id = ?", alias), []any{s.UserID}
}

// List 按条件列出报告 (按创建时间倒序).
func (d *ReportDAO) List(opts ListOptions, scope ReportScope) ([]*Report, error) {
	query := `SELECT id, session_id, user_id, report_type, format, title, content,
	                 time_start, time_end, camera_ids, created_at
	          FROM reports WHERE 1=1`
	var args []any

	if opts.SessionID != "" {
		query += ` AND session_id = ?`
		args = append(args, opts.SessionID)
	}
	if opts.UserID != "" {
		query += ` AND user_id = ?`
		args = append(args, opts.UserID)
	}
	if opts.ReportType != "" {
		query += ` AND report_type = ?`
		args = append(args, opts.ReportType)
	}
	if opts.Since > 0 {
		query += ` AND created_at >= ?`
		args = append(args, opts.Since)
	}
	if opts.Until > 0 {
		query += ` AND created_at <= ?`
		args = append(args, opts.Until)
	}

	// 归属限制 (必须最后拼接, 保证对任何调用方都生效).
	sc, sargs := scope.scopeCond("reports")
	query += sc
	args = append(args, sargs...)

	query += ` ORDER BY created_at DESC`

	limit := opts.Limit
	if limit <= 0 {
		limit = 50
	}
	if limit > 500 {
		limit = 500
	}
	query += ` LIMIT ? OFFSET ?`
	args = append(args, limit, opts.Offset)

	rows, err := d.db.Query(query, args...)
	if err != nil {
		return nil, fmt.Errorf("list reports: %w", err)
	}
	defer rows.Close()

	var out []*Report
	for rows.Next() {
		r, err := scanReport(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// Search 用 FTS5 全文检索报告正文.
//
// query 为自然语言查询串 (内部会切词并构造 FTS5 MATCH 表达式).
//
// ★ 中文检索策略 (2026-11-03), 与 Worker 侧保持一致:
//
//	FTS5 的 trigram 分词器要求查询词 **>= 3 个字符** (rune),
//	2 个字的查询词 (如 "徘徊") 无法命中.
//	Worker 的做法 (internal/store/sqlite/store.go buildFts5MatchExpr):
//	  - >= 3 字符的词 → FTS5 MATCH (加引号做 phrase 精确匹配)
//	  - < 3 字符的词 → LIKE 兜底
//	Hub 侧采用同一策略, 保证两边检索语义一致.
func (d *ReportDAO) Search(query string, limit int, scope ReportScope) ([]*Report, error) {
	if limit <= 0 {
		limit = 20
	}

	matchExpr, shortTokens := buildFts5MatchExpr(query)

	// 全部词都 < 3 字符 ⇒ FTS5 不可用, 全走 LIKE.
	if matchExpr == "" {
		return d.searchByLike(query, shortTokens, limit, scope)
	}

	sc, sargs := scope.scopeCond("r")
	ftsArgs := []any{matchExpr}
	ftsArgs = append(ftsArgs, sargs...)
	ftsArgs = append(ftsArgs, limit)

	rows, err := d.db.Query(`
		SELECT r.id, r.session_id, r.user_id, r.report_type, r.format, r.title, r.content,
		       r.time_start, r.time_end, r.camera_ids, r.created_at
		FROM reports_fts f
		JOIN reports r ON r.rowid = f.rowid
		WHERE reports_fts MATCH ?`+sc+`
		ORDER BY bm25(reports_fts)
		LIMIT ?`, ftsArgs...)
	if err != nil {
		return nil, fmt.Errorf("search reports: %w", err)
	}
	defer rows.Close()

	out := make([]*Report, 0, limit)
	for rows.Next() {
		r, err := scanReport(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	// FTS5 命中不足时, 用短词 LIKE 补齐 (与 Worker 的"命中即返回, 否则 LIKE 兜底"一致).
	//
	// ★ 注意: 短词结果不与 FTS5 结果做 OR 合并, 而是**仅在 FTS5 完全没有命中时**
	//   才使用. 原因: 短词是逐字拆的 (如 "周报" → "周"+"报"),
	//   与长词的 AND 语义无法混用, 强行合并会引入误召回.
	if len(out) == 0 && len(shortTokens) > 0 {
		extra, err := d.searchByLike(query, shortTokens, limit, scope)
		if err != nil {
			return out, nil // 兜底失败不影响已有结果
		}
		out = append(out, extra...)
	}

	return out, nil
}

// searchByLike 用 LIKE 做子串匹配 (FTS5 trigram 无法处理的短词兜底).
//
// ★ 多个短词之间是 AND 语义 (2026-11-03):
//
//	查询 "周报" 被拆成 "周" + "报", 若用 OR 则 "门口徘徊**日报**" 也会命中
//	(实测误召回) ⇒ 改为 AND: 只有同时含"周"和"报"的报告才命中, 精度正确.
//
//	为什么需要这个兜底:
//	  FTS5 trigram 要求查询词 >= 3 rune, 2 字中文词无法走 FTS5;
//	  LIKE 虽慢, 但报告表规模小 (每日/每周几条), 完全可接受.
func (d *ReportDAO) searchByLike(query string, tokens []string, limit int, scope ReportScope) ([]*Report, error) {
	if limit <= 0 || len(tokens) == 0 {
		return nil, nil
	}

	// 每个 token 都必须出现 (AND 语义).
	conds := make([]string, 0, len(tokens))
	args := make([]any, 0, len(tokens)*2+2)
	for _, t := range tokens {
		conds = append(conds, "(r.title LIKE ? OR r.content LIKE ?)")
		args = append(args, "%"+t+"%", "%"+t+"%")
	}
	// 归属限制.
	if sc, sargs := scope.scopeCond("r"); sc != "" {
		conds = append(conds, strings.TrimPrefix(sc, " AND "))
		args = append(args, sargs...)
	}
	args = append(args, limit)

	querySQL := fmt.Sprintf(`
		SELECT r.id, r.session_id, r.user_id, r.report_type, r.format, r.title, r.content,
		       r.time_start, r.time_end, r.camera_ids, r.created_at
		FROM reports r
		WHERE %s
		ORDER BY r.created_at DESC
		LIMIT ?`, strings.Join(conds, " AND "))

	rows, err := d.db.Query(querySQL, args...)
	if err != nil {
		return nil, fmt.Errorf("search reports by like: %w", err)
	}
	defer rows.Close()

	out := make([]*Report, 0, limit)
	for rows.Next() {
		r, err := scanReport(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// buildFts5MatchExpr 把自然语言查询串转成 FTS5 MATCH 表达式.
//
// 返回 (matchExpr, shortTokens):
//   - matchExpr 非空 ⇒ 可用 FTS5 检索 (只含 >= 3 rune 的词, 用引号做 phrase)
//   - shortTokens 是 < 3 rune 的词, 需走 LIKE 兜底
//
// 与 Worker 的 buildFts5MatchExpr 同策略.
func buildFts5MatchExpr(q string) (string, []string) {
	tokens := splitReportSearchTokens(q)
	if len(tokens) == 0 {
		return "", nil
	}

	var ftsTokens []string
	var shortTokens []string
	seen := make(map[string]struct{}, len(tokens))

	for _, tok := range tokens {
		t := strings.TrimSpace(tok)
		if t == "" {
			continue
		}
		if _, ok := seen[t]; ok {
			continue
		}
		seen[t] = struct{}{}

		// 转义 FTS5 特殊字符 (双引号会破坏 phrase 语法).
		t = strings.ReplaceAll(t, `"`, `""`)

		// rune 数 >= 3 才能用 trigram.
		if len([]rune(t)) >= 3 {
			ftsTokens = append(ftsTokens, t)
		} else {
			shortTokens = append(shortTokens, t)
		}
	}

	if len(ftsTokens) == 0 {
		return "", shortTokens
	}

	// trigram 语法: 多个 phrase 隐含 AND 语义 (倒排索引交集).
	parts := make([]string, 0, len(ftsTokens))
	for _, t := range ftsTokens {
		parts = append(parts, `"`+t+`"`)
	}
	return strings.Join(parts, " "), shortTokens
}

// splitReportSearchTokens 把查询串切成检索词.
//
// 中文没有空格分隔, 处理策略 (与 Worker 保持一致的语义):
//   - 纯 ASCII 词 (英文/数字): 整体保留;
//   - 含中文的词:
//     * >= 3 rune → 整体保留 (走 FTS5 trigram, 短语精确匹配);
//     * < 3 rune → **逐 rune 拆开**, 让 2 字词也能被 LIKE 命中.
//
// ★ 为什么不是"所有中文都逐字拆开":
//
//	那样 "周报" 会变成 "周" + "报", 于是任何含"周"或"报"的报告都会命中
//	(实测 "周报" 命中 2 条, 且不相关内容也命中) ⇒ 精度崩坏.
//	只有真正过短的词才需要拆分, 因为 trigram 无法索引 < 3 字符的词.
func splitReportSearchTokens(q string) []string {
	fields := strings.Fields(q)
	var out []string
	for _, f := range fields {
		if f == "" {
			continue
		}
		if isASCII(f) {
			out = append(out, f)
			continue
		}
		runes := []rune(f)
		if len(runes) >= 3 {
			// >= 3 rune: 整体作为短语 (FTS5 trigram 可精确匹配子串).
			out = append(out, f)
			continue
		}
		// < 3 rune (如 "徘徊"): 逐字拆开, 每个字都能被 LIKE 命中.
		for _, r := range runes {
			out = append(out, string(r))
		}
	}
	return out
}

// isASCII 判断字符串是否全部是 ASCII 字符.
func isASCII(s string) bool {
	for _, r := range s {
		if r > 127 {
			return false
		}
	}
	return true
}

// Delete 按 id 删除报告.
func (d *ReportDAO) Delete(id string) error {
	_, err := d.db.Exec(`DELETE FROM reports WHERE id = ?`, id)
	if err != nil {
		return fmt.Errorf("delete report: %w", err)
	}
	return nil
}
