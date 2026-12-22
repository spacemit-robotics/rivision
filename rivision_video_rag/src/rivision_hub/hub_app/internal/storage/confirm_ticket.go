/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    confirm_ticket.go
 * @Brief     :    确认票据的 SQLite 持久化 DAO (G-19).
 *
 * @为什么需要 (G-19) ★
 *
 *	原实现是**纯进程内** map (chat.ConfirmTicketStore). 后果:
 *	  1. Hub 重启 ⇒ 所有在途票据丢失 ⇒ 用户点"确认"收到"确认凭证无效".
 *	  2. 多副本部署 ⇒ 签票与消费落在不同实例 ⇒ 确认 100% 失败.
 *
 *	⇒ 落库. 与 Effect Ledger 同构 (后者本来就落 SQLite).
 *
 * @一次性语义的实现 ★
 *
 *	Consume 用**单条 UPDATE** 完成"校验 + 标记已消费":
 *
 *	  UPDATE confirm_tickets SET consumed = 1
//	  WHERE token = ? AND consumed = 0 AND expires_at > ?
//
//	⇒ RowsAffected == 1 ⇒ 消费成功; == 0 ⇒ 已被消费 / 不存在 / 已过期.
//	⇒ SQLite 的 UPDATE 是原子的 ⇒ 两个并发请求只有一个能成功.
//	⇒ **不需要**额外的锁或事务.
//
//	★ 这是比"先 SELECT 再 UPDATE"更安全的写法:
//	  后者存在 TOCTOU 窗口 (两个请求都读到 consumed=0 ⇒ 都通过).
//----------------------------------------------------------------------------
*/

package storage

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/rivision/rivision_hub/hub_app/internal/chat"
)

// ConfirmTicketDAO 是 confirm_tickets 表的 DAO.
type ConfirmTicketDAO struct {
	db     *DB
	logger *slog.Logger
}

// NewConfirmTicketDAO 构造 ConfirmTicketDAO.
func NewConfirmTicketDAO(db *DB, logger *slog.Logger) *ConfirmTicketDAO {
	if logger == nil {
		logger = slog.Default()
	}
	return &ConfirmTicketDAO{db: db, logger: logger}
}

// Init 创建 confirm_tickets 表 (幂等).
func (d *ConfirmTicketDAO) Init() error {
	if _, err := d.db.Exec(`
	CREATE TABLE IF NOT EXISTS confirm_tickets (
		token       TEXT PRIMARY KEY,
		agent       TEXT NOT NULL,
		args_hash   TEXT NOT NULL,
		session_id  TEXT NOT NULL DEFAULT '',
		user_id     TEXT NOT NULL DEFAULT '',
		expires_at  INTEGER NOT NULL,
		consumed    INTEGER NOT NULL DEFAULT 0,
		created_at  INTEGER NOT NULL
	);
	`); err != nil {
		return fmt.Errorf("create confirm_tickets table: %w", err)
	}
	// ★ 清理用索引: 按过期时间扫描.
	if _, err := d.db.Exec(
		`CREATE INDEX IF NOT EXISTS idx_confirm_tickets_expires ON confirm_tickets(expires_at)`); err != nil {
		d.logger.Warn("create index failed", "error", err)
	}
	d.logger.Info("confirm_tickets table initialized")
	return nil
}

// Issue 持久化一张新票据 (幂等).
func (d *ConfirmTicketDAO) Issue(ctx context.Context, t *chat.ConfirmTicket) error {
	if t == nil || t.Token == "" {
		return errors.New("issue ticket: empty token")
	}
	_, err := d.db.ExecContext(ctx, `
	INSERT INTO confirm_tickets
		(token, agent, args_hash, session_id, user_id, expires_at, consumed, created_at)
	VALUES (?, ?, ?, ?, ?, ?, 0, ?)
	ON CONFLICT(token) DO NOTHING
	`,
		t.Token,
		t.Agent,
		t.ArgsHash,
		t.SessionID,
		t.UserID,
		t.ExpiresAt.Unix(),
		t.CreatedAt.Unix(),
	)
	if err != nil {
		return fmt.Errorf("issue ticket: %w", err)
	}
	return nil
}

// Get 读取票据 (不消费).
func (d *ConfirmTicketDAO) Get(ctx context.Context, token string) (*chat.ConfirmTicket, error) {
	if token == "" {
		return nil, nil
	}
	row := d.db.QueryRowContext(ctx, `
	SELECT token, agent, args_hash, session_id, user_id, expires_at, consumed, created_at
	FROM confirm_tickets WHERE token = ?
	`, token)

	var t chat.ConfirmTicket
	var expiresAt, createdAt int64
	var consumed int
	err := row.Scan(&t.Token, &t.Agent, &t.ArgsHash, &t.SessionID, &t.UserID,
		&expiresAt, &consumed, &createdAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("get ticket: %w", err)
	}
	t.ExpiresAt = time.Unix(expiresAt, 0)
	t.CreatedAt = time.Unix(createdAt, 0)
	t.Consumed = consumed != 0
	return &t, nil
}

// Consume **原子地**校验并消费票据.
//
// ★ 原子性来源: 单条 UPDATE 的 WHERE 条件包含 consumed = 0.
//
//	SQLite 保证 UPDATE 的原子性 ⇒ 两个并发请求只有一个 RowsAffected==1.
func (d *ConfirmTicketDAO) Consume(ctx context.Context, req chat.TicketConsumeRequest) (*chat.ConfirmTicket, error) {
	if req.Token == "" {
		return nil, chat.ErrTicketNotFound
	}

	// ---- 步骤 1: 读取当前状态 (用于区分"不存在/已消费/已过期/不匹配") ----
	//
	// ★ 注意: 这一步**不是**安全边界, 只是为了给出精确的错误类型.
	//   真正的原子性在步骤 2.
	t, err := d.Get(ctx, req.Token)
	if err != nil {
		// ★ fail-closed: 查询出错 ⇒ 拒绝 (不能因为读不到就放行).
		return nil, fmt.Errorf("consume ticket: %w", err)
	}
	if t == nil {
		return nil, chat.ErrTicketNotFound
	}
	if t.Consumed {
		return nil, chat.ErrTicketConsumed
	}
	if req.Now.After(t.ExpiresAt) {
		return nil, chat.ErrTicketExpired
	}
	if t.Agent != req.Agent {
		return nil, fmt.Errorf("%w: agent=%q want=%q", chat.ErrTicketArgsMismatch, req.Agent, t.Agent)
	}
	if t.ArgsHash != req.ArgsHash {
		return nil, chat.ErrTicketArgsMismatch
	}
	if !chat.TicketScopeMatches(t.SessionID, t.UserID, req.SessionID, req.UserID) {
		return nil, chat.ErrTicketScopeMismatch
	}

	// ---- 步骤 2: 原子消费 ----
	//
	// ★ WHERE 里带上 consumed = 0 与 expires_at > now:
	//   - consumed = 0 ⇒ 并发时只有一个能成功
	//   - expires_at > now ⇒ 过期票据即便被并发读到也消费不掉
	res, err := d.db.ExecContext(ctx, `
	UPDATE confirm_tickets SET consumed = 1
	WHERE token = ? AND consumed = 0 AND expires_at > ?
	`, req.Token, req.Now.Unix())
	if err != nil {
		return nil, fmt.Errorf("consume ticket update: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return nil, fmt.Errorf("consume ticket rows: %w", err)
	}
	if n == 0 {
		// ★ 并发下另一个请求抢先消费了 (或票据刚好过期).
		return nil, chat.ErrTicketConsumed
	}
	return t, nil
}

// GC 清理过期票据.
func (d *ConfirmTicketDAO) GC(ctx context.Context, now time.Time) (int64, error) {
	res, err := d.db.ExecContext(ctx,
		`DELETE FROM confirm_tickets WHERE expires_at < ?`, now.Unix())
	if err != nil {
		return 0, fmt.Errorf("gc tickets: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("gc tickets rows: %w", err)
	}
	return n, nil
}

// compile-time: 确认实现了接口.
var _ chat.TicketDAO = (*ConfirmTicketDAO)(nil)
