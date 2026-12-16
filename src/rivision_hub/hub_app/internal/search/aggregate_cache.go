/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    aggregate_cache.go
 * @Brief     :    TTL cache with in-flight de-duplication for aggregate queries.
 * @History   :
 *    2026-10-27 Initial implementation (S1 follow-up: aggregate latency)
 *------------------------------------------------------------------------------
 */

package search

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"sync"
	"time"
)

// aggregateCache is a TTL cache that also collapses concurrent identical
// queries into a single upstream call.
//
// ★ 为什么必须有 (生产实测, 2026-10-27):
//
//	修复 F10 (聚合 404) 后, MetaQuery 走 Engine.Aggregate 能拿到真实数据,
//	但生产实测 7 天窗口聚合耗时 **118 秒** (1661 万条 detections).
//	118s 的 chat 交互不可接受 —— 等于把"静默失效"换成了"无法使用".
//
//	根因是聚合是**重查询**: worker 侧要扫 6 小时~7 天的全表做 GROUP BY.
//	而 MetaQuery 的语义是"系统级统计建议", 数据本身是**准静态**的
//	(检测数据按分钟级增长, 分钟级的陈旧完全可接受).
//
//	因此正确解法不是"让聚合变快" (那要改 worker 的索引/物化策略, 成本高),
//	而是**在 Hub 侧缓存结果**:
//	  - TTL 内复用 ⇒ 绝大多数请求 < 1ms
//	  - 缓存失效时, 并发请求**共享同一次上游调用** (singleflight)
//	    ⇒ 不会出现 N 个并发请求打爆 worker (旧代码就是 3N 次!)
//
//	为什么自己实现而不用 golang.org/x/sync/singleflight:
//	  - 本项目无 vendor 目录, 引入新依赖需要 go.mod + go.sum + 离线镜像同步
//	  - 需求简单 (只有聚合一条路径用), 100 行内可实现且行为可控
type aggregateCache struct {
	mu    sync.Mutex
	items map[string]*aggregateCacheEntry

	// inflight 跟踪正在执行的上游调用, 实现并发去重.
	inflight map[string]*aggregateCall

	// ttl 是结果缓存有效期.
	ttl time.Duration

	// maxEntries 限制缓存条目数, 防止参数空间爆炸导致内存增长.
	maxEntries int

	// now 可注入, 便于测试.
	now func() time.Time

	// bucket 是时间窗对齐粒度 (>0 时启用).
	//
	// ★ 为什么必须有 (生产实测缺陷, 2026-10-27):
	//
	//	缓存 key 直接包含 TimeStart/TimeEnd. 但所有真实调用方都用
	//	"滚动时间窗": `now := time.Now(); TimeEnd = now.Unix()`.
	//	=> 每秒 key 都不同 => 命中率恒为 0 (实测两次相同请求各 23.8s).
	//	=> 后台 warmer 预热的 key 也永远对不上真实请求.
	//
	//	这不是缓存"没接上", 而是 key 设计没有消除调用方的时间抖动.
	//	正确做法: 把时间窗向下对齐到固定粒度 (bucket), 使 TTL 内的
	//	滚动窗口映射到同一个 key. 对齐只会轻微**收缩**查询窗口
	//	(向上取整的下界更早, 下界向前对齐), 不会漏数据.
	bucket time.Duration
}

// aggregateCacheEntry is one cached result.
type aggregateCacheEntry struct {
	resp      *AggregateResponse
	expiresAt time.Time
}

// aggregateCall represents one in-flight upstream aggregate request.
type aggregateCall struct {
	done chan struct{}
	resp *AggregateResponse
	err  error
}

// DefaultAggregateCacheTTL is the default cache lifetime.
//
// ★ 为什么是 10 分钟:
//
//   - 必须 > TTL 之外还要覆盖"桶切换": 桶粒度 5 分钟, TTL 10 分钟
//     ⇒ 即便请求落在桶的最后一秒, 条目也还在.
//   - 上界: MetaQuery 语义是"系统级统计建议", 分钟级陈旧完全可接受.
const DefaultAggregateCacheTTL = 10 * time.Minute

// DefaultAggregateCacheBucket is the time-bucket alignment granularity.
//
// ★ 关键约束 (本轮实测缺陷修正, 2026-10-27):
//
//	桶粒度 **必须等于** 后台预热周期 (DefaultAggregateWarmPeriod).
//	原因: 缓存 key 含对齐后的 [start, end]. 若桶粒度 < 预热周期,
//	预热只会填充"预热那个瞬间"的桶, 而用户请求落在后续的桶里 ——
//	key 不同 ⇒ 预热完全无效 (这正是旧实现 10min 周期 vs 秒级 key 的情形).
//
//	桶 = 预热周期 = 5min ⇒ 每个桶内 warmer 预热一次, 用户请求落在
//	同一桶 ⇒ 命中同一 key. 这使"预热"与"用户请求"在数学上必然配对.
//
// ★ 代价 (必须诚实说明):
//
//	每个桶边界后的前 ~118s 是"冷窗口" (预热尚未跑完), 此间首个
//	MetaQuery 会拿到"数据加载中"的明确提示 (而非假数据). 改进幅度:
//	从"每次请求都 118s" 降为"每 5 分钟一次冷窗口".
const DefaultAggregateCacheBucket = 5 * time.Minute

// defaultAggregateCacheMaxEntries bounds memory.
const defaultAggregateCacheMaxEntries = 128

// newAggregateCache constructs a cache.
func newAggregateCache(ttl time.Duration, maxEntries int) *aggregateCache {
	if ttl <= 0 {
		ttl = DefaultAggregateCacheTTL
	}
	if maxEntries <= 0 {
		maxEntries = defaultAggregateCacheMaxEntries
	}
	return &aggregateCache{
		items:      make(map[string]*aggregateCacheEntry),
		inflight:   make(map[string]*aggregateCall),
		ttl:        ttl,
		maxEntries: maxEntries,
		now:        time.Now,
		bucket:     DefaultAggregateCacheBucket,
	}
}

// aggregateCacheKey derives a stable key from the aggregate request.
//
// ★ 只包含影响结果的字段: time_start/time_end/camera_ids/min_confidence/
//	top_n_*. 摄像头列表排序, 使 [a,b] 与 [b,a] 命中同一条目.
//
// ★ 时间窗必须按 c.bucket 对齐 (见 aggregateCache.AlignRequest).
//	调用方传入的滚动窗口 (now-24h, now) 若直接入 key, 每秒都不同.
func (c *aggregateCache) aggregateCacheKey(req *AggregateRequest) string {
	if req == nil {
		return "nil"
	}
	// 就地规范化: 对齐后的请求同时用于缓存 key 和上游查询,
	// 保证"缓存命中返回的数据"和"按 key 算出的数据"语义一致.
	start, end := c.alignWindow(req.TimeStart, req.TimeEnd)
	type keyPart struct {
		Start      int64    `json:"s"`
		End        int64    `json:"e"`
		Cameras    []string `json:"c"`
		MinConf    float64  `json:"m"`
		TopNClass  int      `json:"nc"`
		TopNCamera int      `json:"nv"`
	}
	p := keyPart{
		Start:      start,
		End:        end,
		Cameras:    req.CameraIDs,
		MinConf:    req.MinConfidence,
		TopNClass:  req.TopNClass,
		TopNCamera: req.TopNCamera,
	}
	// 摄像头列表排序 (插入排序, 元素数极小).
	if len(p.Cameras) > 1 {
		for i := 1; i < len(p.Cameras); i++ {
			for j := i; j > 0 && p.Cameras[j] < p.Cameras[j-1]; j-- {
				p.Cameras[j], p.Cameras[j-1] = p.Cameras[j-1], p.Cameras[j]
			}
		}
	}
	b, err := json.Marshal(p)
	if err != nil {
		// 理论上不可达 (结构体都可序列化); 退化成一个必定不命中的 key.
		return "unmarshalable"
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// alignWindow 把 [start, end] 规范化为"以 bucket 对齐的 end + 固定宽度"窗口.
//
// ★ 为什么不是简单的各自向下/向上取整 (本轮被回归测试抓到的错误):
//
//	若 start 向下取整、end 向下取整:
//	  - end 变早 ⇒ **丢掉最新 bucket 内的数据** (用户问"最近怎样", 最不能丢);
//	  - 且 start=(end-W) 取整后可能跨桶 ⇒ 同一桶内的请求仍可能 miss.
//
//	因此采用: **end 向上取整到桶边界, start = alignedEnd - width**.
//	  - 宽度 width = end-start 原样保留 (滚动窗口的宽度恒定);
//	  - alignedEnd 只依赖 end 所在桶 ⇒ 同桶请求 key 必然相同;
//	  - 整窗**整体后移** δ = alignedEnd-end ∈ (0, bucket], 只在最老的一端
//	    少算 δ 秒的数据, 绝不丢最新数据.
//
// ★ δ 的量级: δ < bucket (5min). 这小于缓存本身就容忍的陈旧度 (TTL 10min),
//	对一个 24h / 7d 的"系统级统计建议"而言, 0.05% 的边界差异不影响结论.
func (c *aggregateCache) alignWindow(start, end int64) (int64, int64) {
	if c.bucket <= 0 || start <= 0 || end <= 0 || end <= start {
		return start, end
	}
	sec := int64(c.bucket / time.Second)
	if sec <= 0 {
		sec = 1
	}
	width := end - start

	// end 向上取整到最近的桶边界 (幂等: ceil(ceil(x)) == ceil(x)).
	alignedEnd := ((end + sec - 1) / sec) * sec

	// ★ start 必须由 alignedEnd 反推, 而不是各自取整.
	//
	//	若把 start 也单独取整, 当两次请求的"窗口宽度"相差几秒时
	//	(滚动窗口下 TimeStart = now-W, TimeEnd = now, 宽度其实恒定,
	//	但若调用方给的是相对窗口则可能不同) start 会落到不同桶,
	//	导致同桶请求 key 不同 (本轮回归测试抓到).
	//	用 alignedEnd - width 可保证: 只要宽度相同且 end 同桶, key 必同.
	alignedStart := alignedEnd - width
	if alignedStart <= 0 {
		alignedStart = start
	}
	return alignedStart, alignedEnd
}

// AlignRequest 返回一个时间窗已对齐到 bucket 的请求副本.
//
// ★ 为什么不直接改调用方的 req: 调用方可能复用同一个结构体做别的判断.
//	缓存路径与上游查询都使用这份对齐后的副本, 保证二者一致.
func (c *aggregateCache) AlignRequest(req *AggregateRequest) *AggregateRequest {
	if req == nil || c.bucket <= 0 {
		return req
	}
	cp := *req // 浅拷贝: CameraIDs 切片只读, 无需深拷贝.
	cp.TimeStart, cp.TimeEnd = c.alignWindow(req.TimeStart, req.TimeEnd)
	return &cp
}

// get returns a cached response if present and fresh.
func (c *aggregateCache) get(key string) (*AggregateResponse, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.items[key]
	if !ok {
		return nil, false
	}
	if c.now().After(e.expiresAt) {
		delete(c.items, key)
		return nil, false
	}
	return e.resp, true
}

// put stores a response with the configured TTL.
func (c *aggregateCache) put(key string, resp *AggregateResponse) {
	c.mu.Lock()
	defer c.mu.Unlock()

	// 简单淘汰: 条目数超限时删除最早过期的.
	if len(c.items) >= c.maxEntries {
		var oldestKey string
		var oldestExpiry time.Time
		for k, e := range c.items {
			if oldestKey == "" || e.expiresAt.Before(oldestExpiry) {
				oldestKey = k
				oldestExpiry = e.expiresAt
			}
		}
		if oldestKey != "" {
			delete(c.items, oldestKey)
		}
	}

	c.items[key] = &aggregateCacheEntry{
		resp:      resp,
		expiresAt: c.now().Add(c.ttl),
	}
}

// begin attempts to become the owner of an in-flight call.
//
// Returns:
//
//	(call, true)  → 你是 owner, 应当执行上游查询并调用 finish
//	(call, false) → 已有同 key 的调用在跑, 应当等待 call.done
func (c *aggregateCache) begin(key string) (*aggregateCall, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()

	if call, ok := c.inflight[key]; ok {
		return call, false
	}
	call := &aggregateCall{
		done: make(chan struct{}),
	}
	c.inflight[key] = call
	return call, true
}

// finish publishes the result of an owner call and wakes all waiters.
func (c *aggregateCache) finish(key string, call *aggregateCall, resp *AggregateResponse, err error) {
	c.mu.Lock()
	call.resp = resp
	call.err = err
	delete(c.inflight, key)
	c.mu.Unlock()

	if err == nil && resp != nil {
		c.put(key, resp)
	}
	close(call.done)
}

// wait blocks until the owner completes (or ctx is done).
func (c *aggregateCache) wait(ctx context.Context, call *aggregateCall) (*AggregateResponse, error) {
	select {
	case <-call.done:
		return call.resp, call.err
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}
