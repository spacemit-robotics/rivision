/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    effect.go
 * @Brief     :    Effect Ledger DAO - at-most-once execution of irreversible
 *                  side effects (emergency dispatch, SMS, outbound calls).
 * @History   :
 *    2026-10-27 Initial implementation (S5)
 *------------------------------------------------------------------------------
 */

package storage

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"time"
)

// Effect status values.
const (
	// EffectPending means a worker claimed the effect but has not finished.
	EffectPending = "pending"
	// EffectDone means the effect was executed and acknowledged.
	EffectDone = "done"
	// EffectFailedNotDelivered means execution failed BEFORE reaching the
	// receiver. Retrying is safe (at-least-once is acceptable here because
	// the receiver never observed the effect).
	EffectFailedNotDelivered = "failed_not_delivered"
	// EffectUnknown means we do not know whether the receiver observed the
	// effect (e.g. timeout after the request was sent). Retrying risks a
	// duplicate; the safe default is to NOT retry automatically.
	EffectUnknown = "unknown"
)

// Effect is one row of the effect ledger.
type Effect struct {
	ID           string
	Capability   string
	ArgsHash     string
	ArgsSnapshot string
	Status       string
	ReceiverAck  string
	Error        string
	Attempts     int
	CreatedAt    int64
	UpdatedAt    int64
	ClaimedBy    string
	// Fence is the fencing token of the current ownership generation.
	//
	// ★★ G-1 (2026-10-30): 每次**所有权变更** (Claim / ReclaimStale) 递增.
	//
	//	为什么需要 (这是 fencing token 的标准用法):
	//	  原实现 MarkDone/MarkFailed 只按 id 无条件 UPDATE.
	//	  ⇒ 租约过期的"僵尸执行者" (慢但没死的进程) 在新执行者接管后
	//	    **仍能**写回结果, 覆盖新执行者的正确状态.
	//	  ⇒ 极端情况: 新执行者刚 MarkDone(成功), 僵尸随后 MarkFailed
	//	    ⇒ 账本从 done 退回 unknown ⇒ 下次同参调用被判为"不可判定"
	//	    ⇒ 紧急拨号被永久卡死 (或反之, done 被覆盖成可重试 ⇒ 重复拨打).
	//
	//	⇒ MarkDone/MarkFailed 必须**同时**匹配 claimed_by 与 fence,
	//	  僵尸的写回因 fence 不匹配而失败 (RowsAffected=0).
	//
	//	★ 为什么不是只用 claimed_by: owner 名可能被复用/串号,
	//	  且 ReclaimStale 不换 id. fence 提供**单调递增**的代际标识,
	//	  僵尸持有的是**旧代** ⇒ 必然不匹配.
	Fence int64
}

// EffectDAO persists the effect ledger.
type EffectDAO struct {
	db     *DB
	logger *slog.Logger
}

// NewEffectDAO constructs an EffectDAO.
func NewEffectDAO(db *DB, logger *slog.Logger) *EffectDAO {
	if logger == nil {
		logger = slog.Default()
	}
	return &EffectDAO{db: db, logger: logger}
}

// Init creates the effect_ledger table.
//
// 设计要点:
//   - UNIQUE(capability, args_hash) 是幂等的**唯一**保证点.
//     注意: 它只防"重复插入", 不能防"插入后执行成功但写回前崩溃" ——
//     那种情况会留下 status=pending 的行, 需要 Claim 的租约语义处理
//     (见 ClaimOrTakeOver).
//   - args_snapshot 保存原始参数, 便于事后审计"到底对谁打了电话".
//   - attempts 记录尝试次数, 用于识别反复失败的通道.
//   - fence 是 G-1 引入的**fencing token**: 每次所有权变更递增,
//     MarkDone/MarkFailed 必须匹配它, 防止僵尸执行者覆盖新执行者的结果.
func (d *EffectDAO) Init() error {
	_, err := d.db.Exec(`
		CREATE TABLE IF NOT EXISTS effect_ledger (
			id             TEXT PRIMARY KEY,
			capability     TEXT NOT NULL,
			args_hash      TEXT NOT NULL,
			args_snapshot  TEXT NOT NULL DEFAULT '{}',
			status         TEXT NOT NULL DEFAULT 'pending',
			receiver_ack   TEXT NOT NULL DEFAULT '',
			error          TEXT NOT NULL DEFAULT '',
			attempts       INTEGER NOT NULL DEFAULT 0,
			claimed_by     TEXT NOT NULL DEFAULT '',
			fence          INTEGER NOT NULL DEFAULT 1,
			created_at     INTEGER NOT NULL,
			updated_at     INTEGER NOT NULL,
			UNIQUE(capability, args_hash)
		);
		CREATE INDEX IF NOT EXISTS idx_effect_status ON effect_ledger(status, updated_at);
	`)
	if err != nil {
		return fmt.Errorf("create effect_ledger: %w", err)
	}
	// ★ G-1 增量迁移: 给已存在的表补 fence 列.
	//
	//   SQLite 的 ALTER TABLE ADD COLUMN 不支持 IF NOT EXISTS, 重复执行会报
	//   "duplicate column name" —— 这是**幂等**的, 按仓库既有惯例忽略即可.
	//
	//   ★ 默认值必须是 1 而不是 0:
	//     已有行的 fence=0, 而新 Claim 走 INSERT 时 fence=1.
	//     若默认值是 0, 老行在第一次被接管后 fence 递增为 1, 而持有老行的
	//     僵尸执行者手上是 0 ⇒ 不匹配 ⇒ 正确被拒. (两种默认值都能工作,
	//     但 1 更贴近"第一代所有权"的语义.)
	if _, err := d.db.Exec(`ALTER TABLE effect_ledger ADD COLUMN fence INTEGER NOT NULL DEFAULT 1`); err != nil {
		d.logger.Warn("effect_ledger fence migration skipped (likely already applied)",
			"error", err)
	}
	return nil
}

// ErrEffectAlreadyClaimed is returned when another owner holds the claim.
var ErrEffectAlreadyClaimed = errors.New("effect already claimed by another owner")

// Claim atomically inserts a new ledger row in pending state.
//
// Returns (won=true) if this caller created the row and therefore owns
// execution. Returns (won=false) if the row already exists.
//
// ★ G-1: 新行 fence=1 (第一代所有权).
func (d *EffectDAO) Claim(ctx context.Context, e *Effect, owner string) (bool, error) {
	now := time.Now().Unix()
	e.Fence = 1
	res, err := d.db.ExecContext(ctx, `
		INSERT INTO effect_ledger
			(id, capability, args_hash, args_snapshot, status, attempts, claimed_by, fence, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, 1, ?, 1, ?, ?)
		ON CONFLICT(capability, args_hash) DO NOTHING
	`, e.ID, e.Capability, e.ArgsHash, e.ArgsSnapshot, EffectPending, owner, now, now)
	if err != nil {
		return false, fmt.Errorf("claim effect: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	return n == 1, nil
}

// GetByHash loads a ledger row by (capability, args_hash).
func (d *EffectDAO) GetByHash(ctx context.Context, capability, argsHash string) (*Effect, error) {
	row := d.db.QueryRowContext(ctx, `
		SELECT id, capability, args_hash, args_snapshot, status, receiver_ack,
		       error, attempts, claimed_by, fence, created_at, updated_at
		FROM effect_ledger
		WHERE capability = ? AND args_hash = ?
	`, capability, argsHash)

	var e Effect
	err := row.Scan(&e.ID, &e.Capability, &e.ArgsHash, &e.ArgsSnapshot, &e.Status,
		&e.ReceiverAck, &e.Error, &e.Attempts, &e.ClaimedBy, &e.Fence,
		&e.CreatedAt, &e.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("get effect by hash: %w", err)
	}
	return &e, nil
}

// ErrEffectFenceMismatch is returned when a write is rejected because the
// caller no longer owns the effect (lease was taken over by someone else).
//
// ★ G-1: 这是 fencing token 的**正常**结果, 不是 bug.
//
//	⇒ 调用方**不要**重试写回, 更不要据此重试副作用.
//	⇒ 副作用可能已经被新执行者执行过了.
var ErrEffectFenceMismatch = errors.New("effect fence mismatch: ownership was lost")

// MarkDone records successful execution with the receiver's ack.
//
// ★★ G-1 (2026-10-30): CAS + fencing token ★★
//
//	原实现只按 id 无条件 UPDATE ⇒ 任何拿到 id 的人都能改写状态.
//	危险场景 (租约过期后被接管):
//
//	  T0: 执行者 A Claim (owner=A, fence=1), 开始拨号 (很慢)
//	  T1: A 的租约过期; B 调用 ReclaimStale ⇒ owner=B, fence=2, B 开始拨号
//	  T2: B 拨号成功 ⇒ MarkDone(owner=B, fence=2) ⇒ status=done ✅
//	  T3: A 的拨号**也**返回了 ⇒ MarkDone(owner=A, fence=1)
//	      ⇒ 若无条件 UPDATE, status 会被 A 覆盖成 done/done (ack 也被覆盖)
//	      ⇒ 若 A 是失败路径, done 会被覆盖成 unknown ⇒ 紧急拨号被永久卡死
//
//	⇒ 现在必须**同时**匹配 id + claimed_by + fence:
//	  A 的写回因 fence(1) ≠ 当前 fence(2) 而被拒 ⇒ RowsAffected=0
//	  ⇒ 状态只能由**当前所有者**写入 ⇒ 不会出现"僵尸覆盖新主".
//
// 返回值:
//   - nil: 写回成功.
//   - ErrEffectFenceMismatch: 所有权已丢失 (正常情况, 不要重试副作用).
func (d *EffectDAO) MarkDone(ctx context.Context, id, owner string, fence int64, ack string) error {
	res, err := d.db.ExecContext(ctx, `
		UPDATE effect_ledger
		SET status = ?, receiver_ack = ?, error = '', updated_at = ?
		WHERE id = ? AND claimed_by = ? AND fence = ?
	`, EffectDone, ack, time.Now().Unix(), id, owner, fence)
	if err != nil {
		return fmt.Errorf("mark effect done: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return fmt.Errorf("%w: effect %s (owner=%s fence=%d)", ErrEffectFenceMismatch, id, owner, fence)
	}
	return nil
}

// MarkFailed records a failed attempt.
//
// ★ 关键区分 (定理 6 的核心):
//
//	notDelivered=true  → status=failed_not_delivered, 可安全重试
//	notDelivered=false → status=unknown, **禁止自动重试**
//	                      (请求可能已到达对端, 重试会造成重复拨打/重复短信)
//
//	调用方必须显式表态. 这是把"不可判定"变成"必须选择"的接口设计:
//	无法判断时选 unknown, 宁可漏一次也不重复一次 (安全侧默认).
//
// ★★ G-1 (2026-10-30): 与 MarkDone 一样, 采用 CAS + fencing token ★★
//
//	僵尸执行者 (租约已过期) 的失败写回**必须**被拒:
//	  若允许覆盖, 僵尸的 "unknown" 会覆盖新执行者的 "done"
//	  ⇒ 一次**已经成功送达**的紧急拨号被判为不可判定
//	  ⇒ 后续重试被永久禁止 (漏拨) 或被误判为可重试 (重复拨打).
//
//	⇒ 所有权丢失时返回 ErrEffectFenceMismatch, 调用方应把它当作
//	  "结果由别人负责", 而**不是** "我失败了".
func (d *EffectDAO) MarkFailed(ctx context.Context, id, owner string, fence int64, cause error, notDelivered bool) error {
	status := EffectUnknown
	if notDelivered {
		status = EffectFailedNotDelivered
	}
	msg := ""
	if cause != nil {
		msg = cause.Error()
	}
	res, err := d.db.ExecContext(ctx, `
		UPDATE effect_ledger
		SET status = ?, error = ?, attempts = attempts + 1, updated_at = ?
		WHERE id = ? AND claimed_by = ? AND fence = ?
	`, status, msg, time.Now().Unix(), id, owner, fence)
	if err != nil {
		return fmt.Errorf("mark effect failed: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return fmt.Errorf("%w: effect %s (owner=%s fence=%d)", ErrEffectFenceMismatch, id, owner, fence)
	}
	return nil
}

// ReclaimStale takes over rows stuck in pending beyond the lease window.
//
// 为什么需要: 进程在"已 Claim、未 MarkDone"之间崩溃时, 行会永久停在 pending.
// 租约 (lease) 让后续调用者可以接管, 同时避免两个实例同时执行.
//
// 注意: 接管本身有风险 —— 原执行者可能只是慢, 并未崩溃.
// 因此租约必须显著大于该 capability 的正常执行时长 (由调用方保证).
func (d *EffectDAO) ReclaimStale(ctx context.Context, capability, argsHash, owner string, lease time.Duration) (*Effect, bool, error) {
	now := time.Now().Unix()
	// ★ 精度保护 (2026-10-28 复审):
	//   updated_at 是**秒级** INTEGER. 若 lease < 1s, int64(lease.Seconds())
	//   会截断为 0 ⇒ cutoff == now ⇒ 条件 "updated_at < now" 对同一秒内
	//   写入的行为假 ⇒ **该行永远无法被接管** (崩溃恢复失效).
	//   故 lease 至少按 1s 计算, 保证 cutoff 严格小于 now.
	leaseSec := int64(lease.Seconds())
	if leaseSec < 1 {
		leaseSec = 1
	}
	cutoff := now - leaseSec
	// ★ G-1: fence = fence + 1 —— 接管即换代.
	//
	//   接管 = 所有权代际切换 ⇒ 必须递增 fence.
	//   这让原执行者 (持有旧 fence) 之后的写回被 CAS 拒绝
	//   ⇒ 僵尸不能覆盖新执行者的结果 (见 MarkDone/MarkFailed).
	res, err := d.db.ExecContext(ctx, `
		UPDATE effect_ledger
		SET claimed_by = ?, fence = fence + 1, attempts = attempts + 1, updated_at = ?
		WHERE capability = ? AND args_hash = ? AND status = ? AND updated_at < ?
	`, owner, now, capability, argsHash, EffectPending, cutoff)
	if err != nil {
		return nil, false, fmt.Errorf("reclaim stale: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return nil, false, err
	}
	if n != 1 {
		return nil, false, nil
	}
	e, err := d.GetByHash(ctx, capability, argsHash)
	if err != nil {
		return nil, false, err
	}
	return e, true, nil
}

// Takeover transfers ownership of a row to a new owner and bumps the fence.
//
// ★★ G-1 (2026-10-30): 这是"非租约路径"的所有权切换 ★★
//
//	与 ReclaimStale 的区别:
//	  - ReclaimStale: 接管 **pending 且租约过期** 的行 (原执行者可能已崩溃).
//	  - Takeover:      接管 **failed_not_delivered** 的行 (原执行者明确失败,
//	                   确定未送达, 可以安全重试).
//
//	为什么需要它:
//	  failed_not_delivered 的行, claimed_by 是上一个执行者.
//	  重试方必须先换 owner + 递增 fence, 才能用自己的 CAS 写回结果.
//	  否则写回被拒 ⇒ "执行了但没记账" ⇒ 状态停在 failed_not_delivered
//	  ⇒ 下次调用又重试 ⇒ 每次都可能真的拨出去 (无限重试 + 重复拨打).
//
//	★ 条件里限定 status=failed_not_delivered:
//	  只有"确定未送达"才允许重试接管.
//	  pending 只能由 ReclaimStale 按租约接管 (否则会与活跃执行者打架).
//	  done / unknown 绝不可接管 (幂等 / 不可判定).
func (d *EffectDAO) Takeover(ctx context.Context, id, owner string) (*Effect, error) {
	res, err := d.db.ExecContext(ctx, `
		UPDATE effect_ledger
		SET claimed_by = ?, fence = fence + 1, status = ?, updated_at = ?
		WHERE id = ? AND status = ?
	`, owner, EffectPending, time.Now().Unix(), id, EffectFailedNotDelivered)
	if err != nil {
		return nil, fmt.Errorf("takeover effect: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return nil, err
	}
	if n != 1 {
		return nil, fmt.Errorf("effect %s: %w (status must be %s)",
			id, ErrEffectAlreadyClaimed, EffectFailedNotDelivered)
	}
	// 取回最新行 (含新 fence).
	var e Effect
	row := d.db.QueryRowContext(ctx, `
		SELECT id, capability, args_hash, args_snapshot, status, receiver_ack,
		       error, attempts, claimed_by, fence, created_at, updated_at
		FROM effect_ledger WHERE id = ?
	`, id)
	err = row.Scan(&e.ID, &e.Capability, &e.ArgsHash, &e.ArgsSnapshot, &e.Status,
		&e.ReceiverAck, &e.Error, &e.Attempts, &e.ClaimedBy, &e.Fence,
		&e.CreatedAt, &e.UpdatedAt)
	if err != nil {
		return nil, fmt.Errorf("takeover effect: reload: %w", err)
	}
	return &e, nil
}

// Renew extends the lease of a pending row owned by owner.
//
// ★ 为什么需要 (2026-10-28 复审):
//
//	ReclaimStale 的接管条件是 "status=pending AND updated_at < now-lease".
//	而 updated_at 只在 Claim / MarkDone / MarkFailed 时被写.
//	⇒ 一次**长时间执行** (拨号网关慢、短信网关排队) 期间, updated_at 不会推进.
//	⇒ 若执行时长 > lease, 另一实例会判定本行 stale 并接管 → **重复执行**
//	  (对拨号场景 = 重复拨打 120), 这正是 Effect Ledger 要杜绝的事.
//
//	心跳把"执行者还活着"这个事实编码进 updated_at, 使接管条件只对
//	**真的崩溃**的执行者成立.
//
//	安全性: 进程崩溃 ⇒ 心跳停止 ⇒ updated_at 不再前进 ⇒ 租约自然过期,
//	故心跳不会把崩溃的行永久钉住.
//
//	返回值: affected=0 表示行已不是 pending 或已被他人接管 (心跳应停止).
//
// ★★ G-1 (2026-10-30): 续租必须**匹配 fence** ★★
//
//	原实现条件是 "id AND status=pending AND claimed_by=owner".
//	但 owner 名可能被复用 (同进程重启后 owner 相同) 或串号, 且 ReclaimStale
//	不换行 id ⇒ 僵尸执行者可能在**已被接管之后**继续续租, 把新执行者的
//	租约刷新掉, 造成"谁都在跑、谁都不认账"的混乱.
//
//	⇒ 加上 fence 匹配: 接管后 fence 递增, 僵尸的续租必然不匹配 ⇒ 立即停止.
//	⇒ 心跳一旦检测到失配, 调用方应立刻停止执行 (fnWithHeartbeat 已处理).
func (d *EffectDAO) Renew(ctx context.Context, id, owner string, fence int64) (bool, error) {
	res, err := d.db.ExecContext(ctx, `
		UPDATE effect_ledger
		SET updated_at = ?
		WHERE id = ? AND status = ? AND claimed_by = ? AND fence = ?
	`, time.Now().Unix(), id, EffectPending, owner, fence)
	if err != nil {
		return false, fmt.Errorf("renew effect lease: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	return n == 1, nil
}

// ListAll returns ledger rows across all statuses, newest-updated first.
//
// ★ 为什么需要 (2026-10-30) ★
//
//	ListByStatus 只支持按状态查, 而运维看板需要**总览**
//	("最近执行了哪些不可逆动作?").
//	ListByStatus 的注释明写 "for ops dashboards" 却零生产调用者 ——
//	说明缺的正是这个出口.
func (d *EffectDAO) ListAll(ctx context.Context, limit, offset int) ([]*Effect, error) {
	if limit <= 0 {
		limit = 100
	}
	if offset < 0 {
		offset = 0
	}
	rows, err := d.db.QueryContext(ctx, `
		SELECT id, capability, args_hash, args_snapshot, status, receiver_ack,
		       error, attempts, claimed_by, fence, created_at, updated_at
		FROM effect_ledger
		ORDER BY updated_at DESC
		LIMIT ? OFFSET ?
	`, limit, offset)
	if err != nil {
		return nil, fmt.Errorf("list all effects: %w", err)
	}
	defer rows.Close()

	var out []*Effect
	for rows.Next() {
		var e Effect
		if err := rows.Scan(&e.ID, &e.Capability, &e.ArgsHash, &e.ArgsSnapshot, &e.Status,
			&e.ReceiverAck, &e.Error, &e.Attempts, &e.ClaimedBy, &e.Fence,
			&e.CreatedAt, &e.UpdatedAt); err != nil {
			return nil, err
		}
		out = append(out, &e)
	}
	return out, rows.Err()
}

// ListByStatus returns ledger rows in the given status (for ops dashboards).
func (d *EffectDAO) ListByStatus(ctx context.Context, status string, limit int) ([]*Effect, error) {
	if limit <= 0 {
		limit = 100
	}
	rows, err := d.db.QueryContext(ctx, `
		SELECT id, capability, args_hash, args_snapshot, status, receiver_ack,
		       error, attempts, claimed_by, fence, created_at, updated_at
		FROM effect_ledger
		WHERE status = ?
		ORDER BY updated_at DESC
		LIMIT ?
	`, status, limit)
	if err != nil {
		return nil, fmt.Errorf("list effects: %w", err)
	}
	defer rows.Close()

	var out []*Effect
	for rows.Next() {
		var e Effect
		if err := rows.Scan(&e.ID, &e.Capability, &e.ArgsHash, &e.ArgsSnapshot, &e.Status,
			&e.ReceiverAck, &e.Error, &e.Attempts, &e.ClaimedBy, &e.Fence,
			&e.CreatedAt, &e.UpdatedAt); err != nil {
			return nil, err
		}
		out = append(out, &e)
	}
	return out, rows.Err()
}
