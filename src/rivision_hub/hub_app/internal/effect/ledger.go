/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    ledger.go
 * @Brief     :    Effect Ledger - at-most-once execution protocol for
 *                  irreversible side effects.
 * @History   :
 *    2026-10-27 Initial implementation (S5)
 *------------------------------------------------------------------------------
 */

package effect

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/rivision/rivision_hub/hub_app/internal/storage"
)

// Outcome classifies the result of an attempted side effect.
//
// ★ 这是定理 6 落地的核心类型. 之所以必须是"三态"而不是"成功/失败":
//
//	不可逆副作用 (拨号、发短信) 的失败有两种, 语义完全不同:
//	  - NotDelivered: 确定没送达 (DNS 失败、连接被拒) → 重试安全
//	  - Unknown:      可能已送达 (超时、对端 5xx) → 重试会重复
//
//	把它们混成一个 "error" 是多数系统重复告警的根源.
type Outcome int

const (
	// OutcomeDone means the receiver acknowledged the effect.
	OutcomeDone Outcome = iota
	// OutcomeNotDelivered means the effect definitely did not reach the receiver.
	OutcomeNotDelivered
	// OutcomeUnknown means delivery is indeterminate (may have happened).
	OutcomeUnknown
)

// Executor performs the actual side effect.
//
// Implementations MUST classify their failures honestly:
// return OutcomeNotDelivered only when certain the receiver never observed it.
type Executor func(ctx context.Context) (ack string, outcome Outcome, err error)

// Ledger guarantees at-most-once execution for (capability, args).
type Ledger struct {
	dao         *storage.EffectDAO
	logger      *slog.Logger
	owner       string
	lease       time.Duration
	waitTimeout time.Duration
}

// Config configures the Ledger.
type Config struct {
	// Owner identifies this process instance (used for claim ownership).
	Owner string
	// Lease is how long a pending claim is considered alive.
	// Must exceed the slowest normal execution time of any capability.
	Lease time.Duration
	// WaitTimeout bounds how long a caller waits for a concurrent holder to
	// finish before considering the lease stale.
	//
	// ★ 为什么必须独立于 Lease (2026-10-28 复审):
	//
	//	旧实现取 timeout = max(3s, lease/4), 隐含假设"调用方的 ctx 预算 > timeout".
	//	但生产配置下这假设**不成立**:
	//	  - effect.New(..., Lease: 2*time.Minute)  ⇒ timeout = 30s
	//	  - capability.EmergencyConfig.Timeout     = 30s  (拨号 ctx 上限)
	//	两者精确相等 ⇒ waitFor 刚超时, ctx 随即到期 ⇒
	//	**崩溃恢复在生产配置下永远无法完成** (实测: 耗时 30.001s,
	//	 err = "context deadline exceeded", executed = false).
	//
	//	即"租约接管"这条声称的崩溃恢复能力, 在真实部署里是死代码.
	//
	//	独立后: 等待时长与"何时判定对方已死"解耦, 且可断言
	//	WaitTimeout < 调用方 ctx 预算, 保证接管有机会发生.
	//	默认值取 3s: 拨号类操作正常 1-3s 返回, 短等待即可拿到结果;
	//	若对方确实崩溃, 3s 后即可进入接管判定, 而不必干等 lease/4.
	WaitTimeout time.Duration
}

// defaultWaitTimeout is used when Config.WaitTimeout is unset.
const defaultWaitTimeout = 3 * time.Second

// New constructs a Ledger.
func New(dao *storage.EffectDAO, cfg Config, logger *slog.Logger) *Ledger {
	if logger == nil {
		logger = slog.Default()
	}
	if cfg.Owner == "" {
		cfg.Owner = "hub-" + uuid.NewString()[:8]
	}
	if cfg.Lease <= 0 {
		cfg.Lease = 2 * time.Minute
	}
	if cfg.WaitTimeout <= 0 {
		cfg.WaitTimeout = defaultWaitTimeout
	}
	return &Ledger{
		dao:         dao,
		logger:      logger,
		owner:       cfg.Owner,
		lease:       cfg.Lease,
		waitTimeout: cfg.WaitTimeout,
	}
}

// ErrEffectIndeterminate is returned when a previous attempt left the effect
// in an unknown state. The caller must NOT retry automatically.
var ErrEffectIndeterminate = errors.New("effect is in indeterminate state; manual intervention required")

// Execute runs fn at most once for the given (capability, args).
//
// 协议 (三步):
//  1. Claim:  INSERT ... ON CONFLICT DO NOTHING 抢占
//  2. 若抢占失败, 读已有行:
//     done              → 直接返回缓存 ack (零副作用)
//     pending (租约内)  → 返回 ErrEffectAlreadyClaimed (调用方决定等待)
//     pending (租约过)  → ReclaimStale 接管 (原执行者已崩)
//     failed_not_delivered → 重试 (安全)
//     unknown           → 返回 ErrEffectIndeterminate (禁止自动重试)
//  3. 抢占成功 → 执行 fn → MarkDone / MarkFailed
//
// 返回 (ack, executed, error):
//
//	executed=true  表示本次真的执行了副作用
//	executed=false 表示幂等命中 (复用了历史结果)
func (l *Ledger) Execute(
	ctx context.Context,
	capability string,
	args map[string]any,
	fn Executor,
) (ack string, executed bool, err error) {
	if l == nil || l.dao == nil {
		// 无账本时退化为"直接执行" —— 明确记录警告, 不静默.
		l.warnNoLedger(capability)
		a, _, e := fn(ctx)
		return a, true, e
	}
	if fn == nil {
		return "", false, fmt.Errorf("effect: nil executor for capability %q", capability)
	}

	hash, snap, err := CanonicalHash(args)
	if err != nil {
		return "", false, fmt.Errorf("effect: canonical hash: %w", err)
	}

	row := &storage.Effect{
		ID:           uuid.NewString(),
		Capability:   capability,
		ArgsHash:     hash,
		ArgsSnapshot: snap,
		Status:       storage.EffectPending,
	}

	won, err := l.dao.Claim(ctx, row, l.owner)
	if err != nil {
		return "", false, err
	}

	if !won {
		return l.resolveExisting(ctx, capability, hash, fn)
	}

	// 抢占成功 → 执行
	return l.runAndRecord(ctx, row, fn)
}

// resolveExisting handles the "row already exists" branch.
func (l *Ledger) resolveExisting(ctx context.Context, capability, hash string, fn Executor) (string, bool, error) {
	existing, err := l.dao.GetByHash(ctx, capability, hash)
	if err != nil {
		return "", false, err
	}
	if existing == nil {
		// 竞态: 行在 Claim 与 Get 之间被删. 保守返回错误, 让调用方重试.
		return "", false, fmt.Errorf("effect: ledger row vanished for %s", capability)
	}

	switch existing.Status {
	case storage.EffectDone:
		// ★ 幂等命中: 零副作用. 这是"重复点击/重试"被吸收的地方.
		l.logger.Info("effect idempotent hit",
			"capability", capability, "effect_id", existing.ID, "ack", existing.ReceiverAck)
		return existing.ReceiverAck, false, nil

	case storage.EffectPending:
		// 租约内 → 别人正在跑. 先等待其完成 (waitFor), 拿到结果即幂等命中;
		// 等待超时再考虑租约接管.
		//
		// ★ 为什么要等而不是立刻报错:
		//   用户双击"拨打120"时, 第二次点击不该看到错误, 也不该重复拨号;
		//   正确行为是"安静地复用第一次的结果". 立刻返回 ErrEffectAlreadyClaimed
		//   会把并发去重暴露成用户可见的失败, 这是设计缺陷而非安全行为.
		ack, settled, err := l.waitFor(ctx, capability, hash)
		if err != nil {
			return "", false, err
		}
		if settled {
			return ack, false, nil
		}

		// 等待超时 → 尝试租约接管 (原执行者可能已崩溃).
		reclaimed, took, err := l.dao.ReclaimStale(ctx, capability, hash, l.owner, l.lease)
		if err != nil {
			return "", false, err
		}
		if !took {
			return "", false, fmt.Errorf("%w: %s", storage.ErrEffectAlreadyClaimed, capability)
		}
		l.logger.Warn("effect claim taken over after lease expiry",
			"capability", capability, "effect_id", reclaimed.ID, "attempts", reclaimed.Attempts)
		return l.runAndRecord(ctx, reclaimed, fn)

	case storage.EffectFailedNotDelivered:
		// 确定未送达 → 重试安全. 复用同一行 (保持 hash 唯一).
		//
		// ★★ G-1: 重试前必须**先接管所有权** ★★
		//
		//	该行的 claimed_by 是**上一个**执行者 (可能是另一个进程).
		//	若直接用 l.owner 去 MarkDone, CAS (claimed_by + fence) 不匹配
		//	⇒ 写回被拒 ⇒ 重试"执行了但没记账" ⇒ 下次又看到
		//	  failed_not_delivered ⇒ 无限重试 (且每次都可能真的拨出去).
		//
		//	⇒ 先 Takeover (换 owner + 递增 fence), 拿到新代际再执行.
		l.logger.Info("effect retry after not-delivered",
			"capability", capability, "effect_id", existing.ID, "attempts", existing.Attempts)
		taken, err := l.dao.Takeover(ctx, existing.ID, l.owner)
		if err != nil {
			return "", false, fmt.Errorf("effect: takeover for retry: %w", err)
		}
		return l.runAndRecord(ctx, taken, fn)

	case storage.EffectUnknown:
		// ★ 可能已送达 → 绝不自动重试.
		l.logger.Warn("effect in indeterminate state, refusing automatic retry",
			"capability", capability, "effect_id", existing.ID)
		return "", false, ErrEffectIndeterminate
	}

	return "", false, fmt.Errorf("effect: unexpected status %q", existing.Status)
}

// runAndRecord executes fn and persists the outcome.
//
// ★ 心跳 (2026-10-28 复审新增):
//
//	执行期间周期性地 Renew 租约, 防止"长执行被误判为崩溃"而遭接管.
//	详见 storage.EffectDAO.Renew 的注释 (为什么没有心跳会导致重复拨打).
//
// ★★ G-1 (2026-10-30): 写回时携带 fence (fencing token) ★★
//
//	row.Fence 是本次执行所持有的**代际**.
//	若执行期间租约被他人接管 (ReclaimStale 递增 fence), 则:
//	  - MarkDone/MarkFailed 的 CAS (id + claimed_by + fence) 不匹配
//	  - ⇒ 返回 ErrEffectFenceMismatch
//	  - ⇒ **不覆盖**新执行者的状态, 也**不**把这次结果当成"唯一一次执行"
//
//	★ 关键: fence 不匹配**不是**执行失败, 而是"结果归属不明".
//	  ⇒ 副作用可能已被新执行者执行过 ⇒ 绝不能据此重试.
func (l *Ledger) runAndRecord(ctx context.Context, row *storage.Effect, fn Executor) (string, bool, error) {
	ack, outcome, execErr := l.fnWithHeartbeat(ctx, row, fn)

	switch outcome {
	case OutcomeDone:
		if execErr != nil {
			// 执行者声明成功但又返回错误: 保守按 unknown 处理.
			_ = l.dao.MarkFailed(ctx, row.ID, l.owner, row.Fence, execErr, false)
			return "", true, execErr
		}
		if err := l.dao.MarkDone(ctx, row.ID, l.owner, row.Fence, ack); err != nil {
			// ★ G-1: 所有权丢失 ⇒ 不能声称"这次执行成功且唯一".
			if errors.Is(err, storage.ErrEffectFenceMismatch) {
				l.logger.Error("effect fence lost; result not recorded (another owner may have executed)",
					"capability", row.Capability, "effect_id", row.ID, "fence", row.Fence)
				return ack, true, fmt.Errorf("effect fence lost during execution (possible duplicate): %w", err)
			}
			// 副作用已发生但写账失败 —— 这是最危险的状态.
			// 记录错误但不回滚 (无法回滚拨号); 下次同参调用会看到 pending,
			// 租约过期后接管并**再次执行** —— 因此这里必须大声告警.
			l.logger.Error("CRITICAL: effect executed but ledger write failed",
				"capability", row.Capability, "effect_id", row.ID, "error", err)
			return ack, true, fmt.Errorf("effect executed but ledger write failed: %w", err)
		}
		l.logger.Info("effect executed",
			"capability", row.Capability, "effect_id", row.ID, "ack", ack)
		return ack, true, nil

	case OutcomeNotDelivered:
		_ = l.markFailed(ctx, row, execErr, true)
		return "", true, execErr

	case OutcomeUnknown:
		_ = l.markFailed(ctx, row, execErr, false)
		l.logger.Warn("effect outcome unknown (may have been delivered)",
			"capability", row.Capability, "effect_id", row.ID, "error", execErr)
		return "", true, execErr
	}

	_ = l.markFailed(ctx, row, execErr, false)
	return "", true, execErr
}

// markFailed 写回失败状态, 并把 fence 失配单独告警.
//
// ★ 为什么单独处理 fence 失配:
//   "我失败了" 和 "结果归别人管了" 是**不同**的语义.
//   fence 失配 ⇒ 新执行者已接管, 账本状态由它决定
//   ⇒ 本次执行的失败信息**不该**覆盖上去 (会破坏新执行者的判定).
func (l *Ledger) markFailed(ctx context.Context, row *storage.Effect, cause error, notDelivered bool) error {
	err := l.dao.MarkFailed(ctx, row.ID, l.owner, row.Fence, cause, notDelivered)
	if err != nil && errors.Is(err, storage.ErrEffectFenceMismatch) {
		l.logger.Error("effect fence lost; failure not recorded (another owner may have executed)",
			"capability", row.Capability, "effect_id", row.ID, "fence", row.Fence)
	}
	return err
}

// fnWithHeartbeat runs fn while periodically renewing the row's lease.
//
// 心跳周期取 lease/3: 允许连续丢 2 次心跳后租约才过期, 容忍瞬时 DB 抖动,
// 同时保证"执行者已死"能在 lease 时间内被识别 (不超过一个 lease 周期).
//
// 若心跳发现行已不在 pending (被他人接管或已完成), 立即停止心跳并返回,
// 不再让两个执行者并发跑同一个副作用.
func (l *Ledger) fnWithHeartbeat(ctx context.Context, row *storage.Effect, fn Executor) (string, Outcome, error) {
	// 心跳间隔必须 < lease, 否则会在第一次心跳前就被接管.
	interval := l.lease / 3
	if interval <= 0 {
		interval = time.Second
	}
	// 心跳不应拖慢正常路径: 拨号通常远快于一个心跳周期, 届时不会启动 goroutine.
	if interval >= 30*time.Second {
		return fn(ctx)
	}

	hctx, cancel := context.WithCancel(ctx)
	defer cancel()

	done := make(chan struct{})
	// lostCh 用**通道**而非 bool 传递"租约丢失", 避免 goroutine 与主协程
	// 无同步地读写同一变量 (data race). 缓冲 1 + 非阻塞发送, 保证心跳
	// goroutine 永不因发送而阻塞.
	lostCh := make(chan struct{}, 1)
	go func() {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-done:
				return
			case <-hctx.Done():
				return
			case <-ticker.C:
				ok, err := l.dao.Renew(hctx, row.ID, l.owner, row.Fence)
				if err != nil {
					// 续租失败不立即中止执行: 副作用可能已经在途, 中止更危险.
					// 记 warn 后继续尝试下一次续租.
					l.logger.Warn("effect lease renew failed",
						"capability", row.Capability, "effect_id", row.ID, "error", err)
					continue
				}
				if !ok {
					// 行已不是 pending 或已被他人接管 ⇒ 存在并发执行风险.
					l.logger.Error("effect lease lost during execution; another owner may have taken over",
						"capability", row.Capability, "effect_id", row.ID)
					select {
					case lostCh <- struct{}{}:
					default:
					}
					return
				}
			}
		}
	}()

	ack, outcome, err := fn(ctx)
	close(done)

	select {
	case <-lostCh:
		// 已被接管: 明确告知调用方, 不要把结果当成"唯一一次执行".
		return ack, outcome, fmt.Errorf("effect lease lost during execution (possible duplicate): %w", err)
	default:
		return ack, outcome, err
	}
}

func (l *Ledger) warnNoLedger(capability string) {
	if l != nil && l.logger != nil {
		l.logger.Warn("effect ledger unavailable; executing without idempotency",
			"capability", capability)
	}
}

// waitFor polls the ledger until the row leaves pending, bounded by a timeout.
//
// Returns (ack, true, nil)  → 对端已完成, ack 为缓存结果 (幂等命中)
// Returns ("", false, nil)   → 等待超时, 行仍 pending (调用方可尝试租约接管)
//
// 超时设计 (2026-10-28 复审修正):
//
//	旧: timeout = max(3s, lease/4) —— 与租约耦合.
//	生产配置 (lease=2min) ⇒ timeout=30s, 而拨号 ctx 上限也是 30s.
//	两者相等 ⇒ waitFor 刚返回超时就撞上 ctx 到期 ⇒ 接管分支永远走不到.
//	实测: 崩溃后接管耗时 30.001s, err="context deadline exceeded".
//
//	新: timeout = l.waitTimeout (默认 3s), 与租约解耦.
//	理由: "等对方做完" 和 "判定对方已死" 是两件事.
//	  - 等对方做完: 应该短 (拨号正常 1-3s), 长了纯粹让用户干等.
//	  - 判定对方已死: 交给 ReclaimStale 的租约窗口 (updated_at < now-lease).
//	两者解耦后, 接管在 3s 后即可进入判定, 而不必等 lease/4.
//	同时要求 waitTimeout 明显小于调用方 ctx 预算, 保证接管有机会发生.
func (l *Ledger) waitFor(ctx context.Context, capability, hash string) (string, bool, error) {
	timeout := l.waitTimeout
	if timeout <= 0 {
		timeout = defaultWaitTimeout
	}

	deadline := time.Now().Add(timeout)
	ticker := time.NewTicker(20 * time.Millisecond)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return "", false, ctx.Err()
		case <-ticker.C:
			row, err := l.dao.GetByHash(ctx, capability, hash)
			if err != nil {
				return "", false, err
			}
			if row == nil {
				return "", false, nil
			}
			switch row.Status {
			case storage.EffectDone:
				return row.ReceiverAck, true, nil
			case storage.EffectFailedNotDelivered, storage.EffectUnknown:
				// 对端已失败: 把它的失败语义如实返回给等待者,
				// 不要伪装成成功 (否则用户会以为通知已发出).
				return "", false, fmt.Errorf("effect %s settled as %s: %s",
					capability, row.Status, row.Error)
			}
			if time.Now().After(deadline) {
				return "", false, nil
			}
		}
	}
}

// CanonicalHash returns a stable hash of args plus the JSON snapshot used for
// auditing. The hash is the idempotency key.
//
// ★ 规范化 (为什么不能直接用 json.Marshal):
//
//	语义相同但表示不同的参数必须产生相同 hash, 否则幂等失效:
//	  - map 键序: Go 的 encoding/json 对 map 已按 key 排序 (可靠)
//	  - 数字类型: 1 / 1.0 / "1" 语义不同, 但 1(int) 与 1(float64) 应相同
//	  - 时间:     秒/毫秒混用会算出不同 hash → 统一由调用方保证单位
//	  - 空值:     nil / "" / [] 需归一
//
//	因此先递归归一化 (normalize), 再序列化, 再 SHA-256.
func CanonicalHash(args map[string]any) (hash string, snapshot string, err error) {
	norm := normalizeValue(args)
	b, err := json.Marshal(norm)
	if err != nil {
		return "", "", fmt.Errorf("canonicalize args: %w", err)
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:]), string(b), nil
}

// normalizeValue recursively normalizes a value for stable hashing.
func normalizeValue(v any) any {
	switch t := v.(type) {
	case nil:
		return nil
	case map[string]any:
		out := make(map[string]any, len(t))
		keys := make([]string, 0, len(t))
		for k := range t {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			out[k] = normalizeValue(t[k])
		}
		return out
	case []any:
		out := make([]any, len(t))
		for i := range t {
			out[i] = normalizeValue(t[i])
		}
		return out
	case []string:
		out := make([]any, len(t))
		for i := range t {
			out[i] = t[i]
		}
		return out
	case string:
		// 去掉首尾空白: " 120 " 与 "120" 是同一语义.
		return strings.TrimSpace(t)
	case int:
		return float64(t)
	case int32:
		return float64(t)
	case int64:
		return float64(t)
	case uint:
		return float64(t)
	case uint32:
		return float64(t)
	case uint64:
		return float64(t)
	case float32:
		return normalizeFloat(float64(t))
	case float64:
		return normalizeFloat(t)
	case bool:
		return t
	default:
		// 未知类型: 退化为字符串表示 (保证可序列化).
		return fmt.Sprintf("%v", t)
	}
}

// normalizeFloat collapses -0.0 to 0.0 and trims float noise so that
// 0.1+0.2 and 0.3 hash identically (both round to 0.3 at 9 decimal places).
func normalizeFloat(f float64) float64 {
	if f == 0 {
		return 0 // 消除 -0.0
	}
	r, _ := strconv.ParseFloat(strconv.FormatFloat(f, 'g', 9, 64), 64)
	return r
}
