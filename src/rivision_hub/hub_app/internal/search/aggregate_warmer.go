/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    aggregate_warmer.go
 * @Brief     :    Background pre-warm of the aggregate cache.
 * @History   :
 *    2026-10-27 Initial implementation (S1 follow-up)
 *------------------------------------------------------------------------------
 */

package search

import (
	"context"
	"log/slog"
	"time"
)

// AggregateWarmer periodically refreshes the aggregate cache in the background.
//
// ★ 为什么需要 (生产实测, 2026-10-27):
//
//	7 天窗口的聚合查询在生产上是 **118 秒**. 即使加了 TTL 缓存,
//	**第一个用户**仍然要面对 118s 的冷启动 (或 15s 超时 + 失败).
//
//	而 MetaQuery 的语义是"系统级统计建议" —— 它不要求毫秒级新鲜,
//	只要求"反映最近的大致状况". 因此最优策略是:
//
//	  后台按周期预热 ⇒ 用户请求永远命中热缓存 ⇒ 感知延迟 ≈ 0
//
//	预热周期必须 > 上游耗时, 否则会持续堆积 in-flight 请求.
//	默认 10 分钟 > 118s, 有充足余量.
//
// ★ 预热失败不致命: 下个周期会重试; 且用户请求走 singleflight,
//
//	即使预热正在进行, 用户请求也会加入同一次上游调用而不是叠加.
type AggregateWarmer struct {
	engine *Engine
	period time.Duration
	logger *slog.Logger

	// lead 是"提前量": 在桶边界之前多久启动预热.
	// 取自实测上游耗时, 默认按默认周期的一半估算 (5min/2=2.5min > 123s).
	lead time.Duration
}

// DefaultAggregateWarmPeriod is the default refresh interval.
//
// ★ 为什么是 5 分钟 (与 DefaultAggregateCacheBucket 必须相等):
//
//	缓存 key 的时间窗按 bucket 对齐. 只有当"预热周期 == 桶粒度"时,
//	每个桶恰好被预热一次, 用户请求与该桶的预热结果 key 相同 ⇒ 命中.
//	若周期 > 桶粒度, 中间的桶从未被预热, 用户请求仍要等 118s.
//
//	周期必须 > 上游耗时 (118s), 否则预热开始下一轮时上一轮还没跑完.
//	5 分钟 ≫ 118s, 有充足余量, 也不会堆积 in-flight.
const DefaultAggregateWarmPeriod = 5 * time.Minute

// NewAggregateWarmer constructs a warmer.
func NewAggregateWarmer(engine *Engine, period time.Duration, logger *slog.Logger) *AggregateWarmer {
	if logger == nil {
		logger = slog.Default()
	}
	if period <= 0 {
		period = DefaultAggregateWarmPeriod
	}
	// lead 必须 > 实测上游耗时 (123s), 否则预热来不及在桶开始前完成.
	// 取 period/2: 对 5min 周期 = 2.5min, 给了 ~50% 余量.
	lead := period / 2
	if lead <= 0 {
		lead = time.Minute
	}
	return &AggregateWarmer{engine: engine, period: period, logger: logger, lead: lead}
}

// Start launches the warming loop. It returns immediately.
//
// ★ 调度模型 (本轮实测缺陷修正, 2026-10-27):
//
//	用户请求的对齐 end E = ceil(now, period) —— 即 E 是落在"当前桶"
//	之后最近的那个桶边界. 落在区间 (E-period, E] 内的所有请求共用 E.
//
//	聚合实测耗时 ~123s, 桶宽 5min. 若在桶开始时才动手, 桶前 123s 的
//	请求全部 miss (实测就是如此: warmer 记录 warmed=13725225, 但紧接着
//	同一时间窗的用户请求仍要 128s).
//
//	因此预热**超前一个桶**: 在 E-lead 时刻预热"服务于 E+period 那个桶"
//	的结果, 使 E 开始时结果已就绪. lead 取 period/2 = 2.5min > 123s.
//
//	触发时刻序列: E0-lead, E0+period-lead, E0+2*period-lead, ...
//	严格等间隔 period, 且始终相对桶边界固定相位 ⇒ 不会漂移、不会空转.
func (w *AggregateWarmer) Start(ctx context.Context) {
	if w == nil || w.engine == nil {
		return
	}
	go func() {
		w.logger.Info("aggregate warmer started",
			"period", w.period.String(),
			"lead", w.lead.String(),
			"aligned_to_bucket", true)

		// 首次触发点: 下一个桶边界 - lead. 若已过, 顺延一个周期.
		first := nextBucketBoundary(time.Now(), w.period).Add(-w.lead)
		if !first.After(time.Now()) {
			first = first.Add(w.period)
		}
		next := first

		for {
			if wait := time.Until(next); wait > 0 {
				timer := time.NewTimer(wait)
				select {
				case <-ctx.Done():
					timer.Stop()
					w.logger.Info("aggregate warmer stopped")
					return
				case <-timer.C:
				}
			}

			w.warmOnce(ctx)
			next = next.Add(w.period)
			// 若因上游耗时过长而落后, 跳到下一个未来触发点 (不追赶补跑).
			for !next.After(time.Now()) {
				next = next.Add(w.period)
			}
		}
	}()
}

// nextBucketBoundary returns the next instant strictly after now that is
// aligned to the given bucket size (measured from the Unix epoch, same as
// aggregateCache.alignWindow).
func nextBucketBoundary(now time.Time, bucket time.Duration) time.Time {
	sec := int64(bucket / time.Second)
	if sec <= 0 {
		return now.Add(bucket)
	}
	ts := now.Unix()
	next := (ts/sec + 1) * sec
	return time.Unix(next, 0)
}

// warmOnce performs one warm-up cycle.
//
// ★ 预热的 end 必须等于"用户请求在目标桶内会算出的对齐 end".
//
//	定义 (见 alignWindow): 用户请求时刻 t 的对齐 end = ceil_strict(t, period)
//	= 严格大于 t 的最近桶边界.
//
//	调度在 E-lead 触发 (见 Start), 此时 now ≈ E-lead, ceil_strict(now)=E.
//	但我们要预热的是**接下来那个完整桶** [E, E+period) —— 该桶内请求的
//	对齐 end 恒为 E+period.
//
//	因此预热 end = ceil_strict(now) + period = E + period.
//	这样预热在 E-lead+123s ≈ E-27s 完成, 整个桶 [E, E+period) 全程命中.
//
//	反例 (旧实现, 实测): end 取 now ⇒ 服务的是"已被走过一半的当前桶",
//	命中窗口只剩几十秒, 表现为"warmer 记录 warmed total=13725225,
//	但紧接着的用户请求仍 128s".
func (w *AggregateWarmer) warmOnce(ctx context.Context) {
	start := time.Now()

	now := time.Now()
	// 目标桶的对齐 end = 严格下一个桶边界 + 一个周期.
	bucketEnd := nextBucketBoundary(now, w.period).Add(w.period)

	// 窗口宽度: 7 天 (与 MetaQuery 的默认窗口一致).
	width := int64(7 * 24 * time.Hour / time.Second)

	req := &AggregateRequest{
		TimeStart: bucketEnd.Unix() - width,
		TimeEnd:   bucketEnd.Unix(),
	}
	// ★ 走与用户请求完全相同的 canonical 归一化 (TopN 缺省值等),
	//   否则预热写入的 key 与用户请求算出的 key 不同, 预热完全无效.
	req = canonicalizeAggregateRequest(req)

	// 独立超时: 必须覆盖实测 123s 上游耗时, 给足余量.
	// 注意不能太短: 设 15s 会让预热永远失败, 缓存永远填不上.
	warmCtx, cancel := context.WithTimeout(ctx, w.period)
	defer cancel()

	resp, err := w.engine.Aggregate(warmCtx, req)
	if err != nil {
		w.logger.Warn("aggregate warm-up failed", "error", err, "elapsed", time.Since(start))
		return
	}
	w.logger.Info("aggregate cache warmed",
		"total", resp.Total,
		"cameras", len(resp.ByCamera),
		"elapsed_ms", time.Since(start).Milliseconds())
}
