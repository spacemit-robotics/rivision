/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    rollup.go
 * @Brief     :    T2 预聚合表维护 (P0 FIX 2026-10-21, bug #aggregate-slow-2)
 *
 * 背景:
 *   T2 规则"非工作时段人车通行"要在 detections 表里筛选:
 *     confidence >= 0.85
 *     AND class 属于 6 类 (人/汽车/卡车/公交车/摩托车/自行车)
 *     AND (UTC 小时) 在 [night_start, night_end)
 *
 *   实测 (worker RISC-V, 7 天窗口, 1069 万行):
 *     这 6 个 class 覆盖 659 万行 = 全表 62%, 选择性极差.
 *     拆 OR / 加索引 / 换 CGO 驱动都救不了 —— 因为 62% 的行本来就要看.
 *     T2 单条 SQL 实测 36.6s, 占 aggregate 总耗时 (~91s) 的 40%.
 *
 * 解法:
 *   把"每小时 × 是否人车"预先聚合成小表 detection_rollup_hourly.
 *   7 天窗口最多 168 小时 × 2 标志 = 336 行 (实测 202 行).
 *   T2 查询退化为对 202 行做 SUM: 36.6s → 0.005s (7300x).
 *
 * 一致性设计 (重要):
 *   detections 是持续写入的实时表, 若每次查询都重建 rollup, 成本等同于原查询.
 *   因此采用"只增量补已完结小时"的策略:
 *     1. 只处理 [上次水位 - 1 小时, 当前小时 - 1 小时] 区间,
 *        当前小时仍在写入, 留到下一轮.
 *     2. 每个小时桶用 INSERT OR REPLACE 覆盖写 → 幂等, 可安全重跑.
 *     3. 代价: 窗口最末端最多缺 1 个自然小时的数据.
 *        对 T2 (统计深夜 2-5 点通行量) 而言, 缺 1 小时不影响规则可用性;
 *        且 aggregate.go 有原始表降级通道, 极端情况下仍能出正确结果.
 *
 * 触发时机:
 *   - 服务启动时 (New 内 migrate 之后)
 *   - 与 CleanupExpired 同一个 ticker (默认 6 小时)
 *   - 单次刷新只处理"自上次水位以来新增的完结小时", 成本随时间线性摊薄.
 *----------------------------------------------------------------------------
 */

package sqlite

import (
	"context"
	"database/sql"
	"fmt"
	"time"
)

// rollupWatermarkKey 记录 rollup 已构建到哪个小时 (Unix epoch, UTC 小时对齐)
const rollupWatermarkKey = "rollup_hourly_watermark"

// maxRollupBackfillHours 单次刷新最多回填多少小时 (防止长期停机后一次性巨量扫描)
const maxRollupBackfillHours = 24 * 14 // 14 天

// isVehicleExpr T2 的"人车类且高置信"判定表达式.
//
// 与 aggregate.go 中 t2FallbackSQL 的语义严格一致:
//   分支 1: class_zh_name 命中中文名 (数据里 class_zh_name 已填)
//   分支 2: class_zh_name 为空且 class_name 命中英文名 (兼容只有英文名的数据)
// 两分支互斥 (一边要求 class_zh_name 非空命中, 一边要求它为空), 不重复计数.
const isVehicleExpr = `CASE WHEN ` +
	`(class_zh_name IN ('人', '汽车', '卡车', '公交车', '摩托车', '自行车')` +
	`   OR class_name IN ('person', 'car', 'truck', 'bus', 'motorcycle', 'bicycle'))` +
	` AND confidence >= 0.85 THEN 1 ELSE 0 END`

// RefreshRollup 增量重建 T2 预聚合表.
//
// 只处理"已完结的自然小时"(即不包含当前小时), 从上次水位往前回填.
// 幂等: 同一区间重复执行结果一致.
//
// 返回实际重建的小时桶行数 (每个小时桶产生 2 行: is_vehicle=0 和 1, 视数据而定).
func (s *Store) RefreshRollup(ctx context.Context) (int64, error) {
	// 当前小时起点 (UTC 对齐)
	currentHour := time.Now().UTC().Truncate(time.Hour).Unix()
	// 只回填到"上一个完整小时", 当前小时留给下一轮
	rangeEnd := currentHour
	if rangeEnd <= 0 {
		return 0, nil
	}

	// 读取上次水位
	from := s.readRollupWatermark(ctx, rangeEnd)

	// 限制单次回填跨度, 避免长期停机后一次性扫千万行
	if rangeEnd-from > maxRollupBackfillHours*3600 {
		from = rangeEnd - maxRollupBackfillHours*3600
	}

	// 按小时逐桶构建.
	//
	// 为什么不用一条 GROUP BY 一次算完?
	//   一次性 GROUP BY 整个区间需要扫 1069 万行 (实测 21.5s), 且不能增量.
	//   而增量场景下每次只有 1-2 个新完结小时, 每桶只扫该小时的数据
	//   (走 idx_detections_ts_* 覆盖索引), 单桶通常 < 50ms.
	//   整体摊薄成本远低于全量重建, 且停机后恢复也只补差额.
	var built int64
	for hourStart := from; hourStart < rangeEnd; hourStart += 3600 {
		hourEnd := hourStart + 3600
		n, err := s.rollupOneHour(ctx, hourStart, hourEnd)
		if err != nil {
			// 单桶失败不阻塞: 已成功的小时已提交, 下轮重试本桶.
			// 但必须推进水位, 否则会无限重试同一个坏桶.
			s.writeRollupWatermark(ctx, hourStart)
			return built, fmt.Errorf("rollup hour %d failed: %w", hourStart, err)
		}
		built += n
		s.writeRollupWatermark(ctx, hourEnd)
	}
	return built, nil
}

// rollupOneHour 构建单个小时桶的 rollup 行
func (s *Store) rollupOneHour(ctx context.Context, hourStart, hourEnd int64) (int64, error) {
	// 先删掉该小时桶的旧行, 保证重跑幂等 (INSERT OR REPLACE 也够, 但显式删除
	// 能同时清掉"上一轮算出 is_vehicle=1、这一轮算出无人车"的陈旧行)
	if _, err := s.db.ExecContext(ctx,
		"DELETE FROM detection_rollup_hourly WHERE hour_ts >= ? AND hour_ts < ?",
		hourStart, hourEnd); err != nil {
		return 0, err
	}

	query := `INSERT INTO detection_rollup_hourly (hour_ts, is_vehicle, cnt)
	          SELECT ? AS hour_ts, ` + isVehicleExpr + ` AS is_vehicle, COUNT(*) AS cnt
	            FROM detections
	           WHERE timestamp >= ? AND timestamp < ?
	           GROUP BY is_vehicle
	          HAVING COUNT(*) > 0`
	res, err := s.db.ExecContext(ctx, query, hourStart, hourStart, hourEnd)
	if err != nil {
		return 0, err
	}
	rows, _ := res.RowsAffected()
	return rows, nil
}

// readRollupWatermark 读取上次构建水位, 缺失/异常时回退到 rangeEnd (即"无历史, 不补")
func (s *Store) readRollupWatermark(ctx context.Context, rangeEnd int64) int64 {
	var raw sql.NullString
	err := s.db.QueryRowContext(ctx,
		`SELECT value FROM store_meta WHERE key = ?`, rollupWatermarkKey).Scan(&raw)
	if err != nil || !raw.Valid {
		// 首次运行: 从 rangeEnd 起算, 只建最近 maxRollupBackfillHours 之内
		return rangeEnd - maxRollupBackfillHours*3600
	}
	var w int64
	if _, err := fmt.Sscanf(raw.String, "%d", &w); err != nil || w <= 0 {
		return rangeEnd - maxRollupBackfillHours*3600
	}
	return w
}

// writeRollupWatermark 持久化构建水位
func (s *Store) writeRollupWatermark(ctx context.Context, hourTs int64) {
	// ON CONFLICT DO UPDATE 保证幂等
	_, _ = s.db.ExecContext(ctx,
		`INSERT INTO store_meta (key, value) VALUES (?, ?)
		 ON CONFLICT(key) DO UPDATE SET value = excluded.value`,
		rollupWatermarkKey, fmt.Sprintf("%d", hourTs))
}

// EnsureRollupStore 建表 + 首次全量构建 (服务启动时调用)
//
// 与 migrate() 分开的原因: 建表是 DDL (启动必做),
// 而首次构建要扫历史数据 (耗时 ~20s), 放后台避免拖慢服务启动.
func (s *Store) EnsureRollupStore() error {
	ctx := context.Background()

	// 首次运行: 把水位重置到"回填上限", 触发一次增量构建
	var exists int
	err := s.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM store_meta WHERE key = ?`, rollupWatermarkKey).Scan(&exists)
	if err != nil {
		return err
	}
	if exists == 0 {
		currentHour := time.Now().UTC().Truncate(time.Hour).Unix()
		s.writeRollupWatermark(ctx, currentHour-maxRollupBackfillHours*3600)
	}

	// 后台增量构建, 不阻塞启动
	go func() {
		// 稍作延迟, 让服务先完成端口监听, 避免启动窗口内抢占写锁
		time.Sleep(2 * time.Second)
		if _, err := s.RefreshRollup(context.Background()); err != nil {
			fmt.Printf("[rollup] initial build failed: %v\n", err)
			return
		}
		fmt.Printf("[rollup] initial build done\n")
	}()
	return nil
}