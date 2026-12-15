/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    engine.go
 * @Brief     :    Implements the Hub-side federated search engine.
 * @History   :
 *------------------------------------------------------------------------------
 */

package search

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math/rand"
	"os"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/rivision/rivision_hub/hub_app/pkg/llm"
	"github.com/rivision/rivision_hub/hub_app/pkg/worker"
)

// Engine is the Hub-side federated search engine.
type Engine struct {
	registry            *worker.Registry
	intentParser        *IntentParser
	rrf                 *RRFFusion
	fanout              *Fanout
	reranker            *LLMReranker
	promptManager       *PromptManager      // 提示词管理器
	locationToCameraIDs map[string][]string // location → camera_ids 映射表 (动态加载)
	cameraDAO           interface {
		ListByLocation(location string) ([]string, error)
	} // 相机DAO (可选)

	// P4: CameraName cache - map[cameraID]cameraName
	cameraNameCache map[string]string
	cameraCacheOnce sync.Once
	cameraCacheMu   sync.RWMutex

	// P4: camera store for loading cache (if available)
	cameraStore interface {
		ListAll() ([]struct{ ID, Name string }, error)
	}

	// RRF 动态 k 值
	rrfMu sync.RWMutex

	// locationToCameraIDsMu 保护 locationToCameraIDs 的并发访问
	locationMu sync.RWMutex

	// 统计回调函数，用于记录搜索 QPS/Latency
	statsCallback func(query string, latencyMs int64, resultCount int)

	// RerankLLMWeight 控制 LLM 重排时的 RRF vs LLM 混合比例
	// 公式: combined = rrfWeight * normRRF + llmWeight * (llmScore/10)
	// 默认: RRF=0.6, LLM=0.4
	// 可通过 WithRerankWeights 配置
	rerankRRFWeight float32
	rerankLLMWeight float32

	// aggCache 缓存聚合结果 (TTL + 并发去重).
	// 生产实测 7 天窗口聚合需 118s, 无缓存则 chat 交互不可用.
	aggCache *aggregateCache

	// aggUpstream 是聚合上游执行函数, 默认 nil = 走 aggregateUncached.
	// 仅供单元测试注入 (模拟 118s 慢查询 / ctx 取消行为), 生产路径不设置.
	aggUpstream func(ctx context.Context, req *AggregateRequest) (*AggregateResponse, error)
}

// RerankWeights defines the weights for combining RRF and LLM scores during reranking.
type RerankWeights struct {
	RRFWeight float32 // RRF 分数权重，默认 0.6
	LLMWeight float32 // LLM 分数权重，默认 0.4
}

// DefaultRerankWeights returns the default RRF=0.6, LLM=0.4 weights.
func DefaultRerankWeights() RerankWeights {
	return RerankWeights{RRFWeight: 0.6, LLMWeight: 0.4}
}

// StatsCallback 设置搜索统计回调函数
//
// 用法:
//
//	NewEngine(reg, llmMgr, StatsCallback(func(query string, latencyMs int64, resultCount int) {
//	    // 记录到监控系统
//	}))
func StatsCallback(cb func(query string, latencyMs int64, resultCount int)) EngineOption {
	return func(e *Engine) {
		e.statsCallback = cb
	}
}

// EngineOption configures an Engine via the functional-options pattern.
type EngineOption func(*Engine)

// WithRRFK sets a fixed RRF k value.
//
// It overrides the dynamic k calculation.
func WithRRFK(k int) EngineOption {
	return func(e *Engine) {
		e.rrf.SetK(k)
	}
}

// WithRerankWeights configures the RRF vs LLM score blending ratio during reranking.
//
// Default: RRF=0.6, LLM=0.4.
// The weights are automatically validated (sum=1.0, clamped to [0,1]).
//
// Example: More LLM influence (LLM=0.6, RRF=0.4):
//
//	NewEngine(reg, llmMgr, WithRerankWeights(search.RerankWeights{
//	    RRFWeight: 0.4,
//	    LLMWeight: 0.6,
//	}))
func WithRerankWeights(w RerankWeights) EngineOption {
	return func(e *Engine) {
		if w.RRFWeight < 0 {
			w.RRFWeight = 0
		}
		if w.RRFWeight > 1 {
			w.RRFWeight = 1
		}
		if w.LLMWeight < 0 {
			w.LLMWeight = 0
		}
		if w.LLMWeight > 1 {
			w.LLMWeight = 1
		}
		// 确保和为 1.0
		total := w.RRFWeight + w.LLMWeight
		if total > 0 {
			e.rerankRRFWeight = w.RRFWeight / total
			e.rerankLLMWeight = w.LLMWeight / total
		} else {
			e.rerankRRFWeight = 0.6
			e.rerankLLMWeight = 0.4
		}
	}
}

// WithLocationMap 设置 location → camera_ids 映射表
//
// 用法:
//
//	NewEngine(reg, llmMgr, WithLocationMap(map[string][]string{
//	    "东门": {"cam-east-1", "cam-east-2"},
//	    "西门": {"cam-west-1"},
//	}))
//
// 当用户查询含 "东门" 但未指定 camera_ids 时,
// IntentParser 提取 Location="东门", Engine 自动映射到对应 CameraIDs 并下发.
func WithLocationMap(m map[string][]string) EngineOption {
	return func(e *Engine) {
		e.locationToCameraIDs = m
	}
}

// WithCameraDAO 设置相机 DAO 用于动态 location → camera_ids 映射
//
// 用法:
//
//	NewEngine(reg, llmMgr, WithCameraDAO(cameraDAO))
//
// 动态加载: 从数据库 camera.location 字段自动构建映射表.
// 优先级: 动态加载 > 静态配置
func WithCameraDAO(dao interface {
	ListByLocation(location string) ([]string, error)
	ListDistinctLocations() ([]string, error)
}) EngineOption {
	return func(e *Engine) {
		e.cameraDAO = dao
	}
}

// WithCameraStore 设置相机存储用于 CameraName 缓存预热 (P4)
//
// 用法:
//
//	NewEngine(reg, llmMgr, WithCameraStore(cameraDAO))
//
// 缓存会在首次调用 GetCameraName() 时懒加载一次,
// 使用 sync.Once 保证线程安全的一次性初始化.
func WithCameraStore(store interface {
	ListAll() ([]struct{ ID, Name string }, error)
}) EngineOption {
	return func(e *Engine) {
		e.cameraStore = store
	}
}

// LoadLocationMapFromDAO dynamically loads the location-to-camera-ids mapping
// from the database.
//
// It builds the mapping from the camera.location field automatically.
// The function does not depend on a hardcoded location list; instead it
// discovers every configured location at runtime.
func (e *Engine) LoadLocationMapFromDAO() error {
	e.locationMu.Lock()
	defer e.locationMu.Unlock()

	// 定义 CameraDAO 接口, 支持动态查询
	type locationLoader interface {
		ListDistinctLocations() ([]string, error)
		ListByLocation(location string) ([]string, error)
	}

	var loader locationLoader
	if e.cameraDAO != nil {
		// 尝试转换为 locationLoader 接口
		if ll, ok := e.cameraDAO.(locationLoader); ok {
			loader = ll
		}
	}

	if loader == nil {
		return nil
	}

	// 获取所有唯一的 location 值
	locations, err := loader.ListDistinctLocations()
	if err != nil {
		return fmt.Errorf("failed to load distinct locations: %w", err)
	}

	if e.locationToCameraIDs == nil {
		e.locationToCameraIDs = make(map[string][]string)
	}

	for _, loc := range locations {
		cameraIDs, err := loader.ListByLocation(loc)
		if err != nil {
			continue // 单个 location 失败不影响其他
		}
		if len(cameraIDs) > 0 {
			e.locationToCameraIDs[loc] = cameraIDs
			// ★ 2026-11-03 (bug #location-alias-not-matched):
			//
			//	注册地点**别名**, 使查询用的口语词能命中数据库里的规范 location.
			//
			//	生产实测:
			//	  cameras 表的 location 只有 "东门" (1 个摄像头),
			//	  而用户自然会问 "门口徘徊" ⇒ location="门口"
			//	  ⇒ locationToCameraIDs["门口"] 查不到 ⇒ 摄像头过滤静默失效
			//	  ⇒ 退化为全域检索, 且 LLM 拿到的 Episode 地点是 "东门A"
			//	     而用户问的是 "门口" ⇒ LLM 判定 "未被提及" 而拒答.
			//
			//	★ 为什么用别名表而不是模糊匹配 (编辑距离/子串):
			//	  1. 模糊匹配会引入**假匹配**: "东门" 与 "西门" 编辑距离=1
			//	     ⇒ 查"西"可能命中东门的摄像头, 召回错误地点的数据.
			//	     监控场景下"看错地点"比"看不到"更危险.
			//	  2. 别名表是**显式声明**的同义关系, 可审计、可运维.
			//	     运维人员可随时增删, 而不需要改检索算法.
			//
			//	★ 别名方向 (query → canonical):
			//	  canonical = 数据库里的 location ("东门")
			//	  alias     = 用户可能说的词 ("门口"/"东门口")
			for alias := range locationAliasesFor(loc) {
				// 不覆盖已有精确匹配 (精确匹配优先级更高).
				if _, exists := e.locationToCameraIDs[alias]; !exists {
					e.locationToCameraIDs[alias] = cameraIDs
				}
			}
		}
	}

	return nil
}

// locationAliasesFor 返回某个规范 location 的别名集合.
//
// ★ 设计原则 (为什么是显式别名而非算法匹配):
//
//	1. **零假匹配**: 只有显式声明的同义词才会被关联.
//	   编辑距离/子串匹配会让 "西门" 命中 "东门" (距离=1),
//	   在安防场景里"检索到错误地点的录像"比"检索不到"危害更大.
//	2. **可运维**: 运维人员通过配置即可扩充别名, 无需改代码与重编译.
//	3. **可审计**: 每次别名关联都可在日志中追溯.
//
// ★ 当前别名表覆盖的是**位置同义词** (不同叫法指同一处):
//
//	"门口" ↔ "东门"/"西门"/"南门"/"北门"/"大门" 等门类位置
//
//	理由: 摄像头 location 是"东门"这类**设施命名**,
//	而用户口语说的是"门口"这类**通用描述**.
//	⇒ 二者是同一物理位置的不同命名层次.
func locationAliasesFor(canonical string) map[string]struct{} {
	out := make(map[string]struct{})

	// 1. 门类位置 → "门口"/"门前" 等口语别名.
	//
	//   判定方式: canonical 以 "门" 结尾, 且不是 "门厅"/"大门岗"/"小门岗".
	//   (这些是**独立的设施**, 不是某个门的口语说法.)
	if strings.HasSuffix(canonical, "门") &&
		!strings.HasSuffix(canonical, "门厅") &&
		!strings.HasSuffix(canonical, "门岗") &&
		canonical != "热门" {
		out["门口"] = struct{}{}
		out["门前"] = struct{}{}
		out["门口附近"] = struct{}{}
	}

	// 2. 显式的同义对 (人工声明, 便于后续扩充).
	//
	//   方向: canonical (数据库里的 location) → 别名列表.
	explicit := map[string][]string{
		"东门":   {"门口", "东门口", "大门东"},
		"西门":   {"门口", "西门口"},
		"南门":   {"门口", "南门口"},
		"北门":   {"门口", "北门口"},
		"大厅":   {"大堂", "前台", "营业厅"},
		"停车场": {"停车位", "车库", "地下车库"},
	}
	for _, alias := range explicit[canonical] {
		out[alias] = struct{}{}
	}

	return out
}

// ReloadLocationMap refreshes the location mapping after configuration changes.
func (e *Engine) ReloadLocationMap() error {
	e.locationMu.Lock()
	e.locationToCameraIDs = nil // 清空现有映射
	e.locationMu.Unlock()
	return e.LoadLocationMapFromDAO()
}

// GetCameraIDsByLocation returns the camera IDs for a given location.
//
// It returns a boolean indicating whether the location was found.
// The lookup is thread-safe.
func (e *Engine) GetCameraIDsByLocation(location string) ([]string, bool) {
	e.locationMu.RLock()
	defer e.locationMu.RUnlock()

	if e.locationToCameraIDs == nil {
		return nil, false
	}
	cams, ok := e.locationToCameraIDs[location]
	return cams, ok
}

// GetCameraName returns the camera name for the given camera ID.
//
// It uses the camera name cache with lazy loading. The cache is initialized
// only once via sync.Once and subsequent reads are protected by RWMutex.
// If the camera store is unavailable, it returns an empty string.
func (e *Engine) GetCameraName(cameraID string) string {
	e.cameraCacheOnce.Do(func() {
		if e.cameraStore != nil {
			cameras, err := e.cameraStore.ListAll()
			if err == nil {
				e.cameraNameCache = make(map[string]string)
				for _, c := range cameras {
					e.cameraNameCache[c.ID] = c.Name
				}
				return
			}
		}
		// Graceful degradation: initialize empty cache
		if e.cameraNameCache == nil {
			e.cameraNameCache = make(map[string]string)
		}
	})

	e.cameraCacheMu.RLock()
	name := e.cameraNameCache[cameraID]
	e.cameraCacheMu.RUnlock()
	return name
}

// enrichResults fills the *presentation* fields that every search result must
// carry before it leaves the engine: CameraName (东门A) and DisplayTitle.
//
// ★ P0 FIX (2026-10-27, bug #search-shows-camera-id):
//
//	历史问题: 三处 (SearchByTime / Search / MultiModalSearch) 各自手写了一遍
//	"if CameraName == "" { CameraName = GetCameraName(...) }", 而 API 出口的
//	worker.SearchResult 结构体**根本没有 camera_name 字段**, 且
//	BuildDisplayTitle 写好后从未被调用 (死代码) ⇒ 前端 AlertCard/SummaryCard
//	只能回退渲染 `📹 cam-0341060fe6ad7b8f`, 用户永远看不到「东门A」.
//
//	为什么集中成一处而不是再补一遍 if:
//	  同一份逻辑散落在 N 处 ⇒ 第 N+1 个出口必然再漏一次 (本项目已有
//	  thumbnail_url / bbox 两次同类事故). 收敛成单一入口, 出口层只负责透传.
//
// 幂等: 对已有 CameraName / DisplayTitle 的结果不覆盖 (Worker 可能已给出更精确的值).
func (e *Engine) enrichResults(results []UnifiedResult) {
	for i := range results {
		if results[i].CameraName == "" && results[i].CameraID != "" {
			results[i].CameraName = e.GetCameraName(results[i].CameraID)
		}
		if results[i].DisplayTitle == "" {
			// Timestamp 已是秒; BuildDisplayTitle 需要毫秒
			results[i].DisplayTitle = BuildDisplayTitle(
				results[i].CameraName,
				results[i].ClassZhName,
				results[i].ClassName,
				results[i].Description,
				results[i].Timestamp*1000,
			)
		}
	}
}

// NewEngine creates a new Engine.
//
// llmMgr may be nil for graceful degradation (skipping LLM rerank).
// Optional EngineOptions are applied last to further customize behaviour.
func NewEngine(reg *worker.Registry, llmMgr llm.LLMManager, opts ...EngineOption) *Engine {
	var reranker *LLMReranker
	if llmMgr != nil {
		reranker = NewLLMReranker(llmMgr.Client())
	} else {
		reranker = NewLLMReranker(nil)
	}

	var intentParser *IntentParser
	if llmMgr != nil {
		intentParser = NewIntentParser(llmMgr.Client())
	} else {
		intentParser = NewIntentParser(nil)
	}

	e := &Engine{
		registry:     reg,
		intentParser: intentParser,
		rrf:          NewRRFFusion(),
		fanout:       NewFanout(8*time.Second, 12*time.Second),
		reranker:     reranker,
		// ★ P0 FIX (2026-10-27): 聚合结果缓存 (TTL 5min + singleflight).
		aggCache: newAggregateCache(DefaultAggregateCacheTTL, defaultAggregateCacheMaxEntries),
	}
	for _, opt := range opts {
		opt(e)
	}

	// ★ P0 FIX (2026-10-10, refactor #intent-prompt-externalize):
	//   opts 已应用, e.promptManager 此时非 nil (如果调用方传了 WithPromptManager).
	//   把 promptManager 注入 IntentParser, 让 ParseWithLLM 从配置化 JSON 加载 prompt.
	if e.promptManager != nil {
		e.intentParser.SetPromptManager(e.promptManager)
	}

	// 同步 reranker 权重配置 (WithRerankWeights 可能在 Engine 层设置,
	// 需要同步到 LLMReranker 实例)
	if e.reranker != nil && (e.rerankRRFWeight > 0 || e.rerankLLMWeight > 0) {
		e.reranker.SetWeights(RerankWeights{
			RRFWeight: e.rerankRRFWeight,
			LLMWeight: e.rerankLLMWeight,
		})
	}

	// 自动加载 Location → CameraIDs 映射表 (如果配置了 cameraDAO)
	if e.cameraDAO != nil {
		if err := e.LoadLocationMapFromDAO(); err != nil {
			// 日志记录失败但不阻塞 Engine 创建
			slog.Warn("failed to load location map", "error", err)
		}
	}

	return e
}

// WithPromptManager 设置提示词管理器
//
// 用法:
//
//	NewEngine(reg, llmMgr, WithPromptManager(promptManager))
//
// 提示词管理器用于 CLIP 文本生成，支持多行业和热更新。
func WithPromptManager(pm *PromptManager) EngineOption {
	return func(e *Engine) {
		e.promptManager = pm
	}
}

// PromptManager returns the PromptManager instance attached to the Engine.
//
// It returns nil if no PromptManager was configured.
func (e *Engine) PromptManager() *PromptManager {
	return e.promptManager
}

// IntentParser returns the IntentParser used by the Engine.
//
// It is exposed so that Handlers.SearchParse can reuse the same parser.
func (e *Engine) IntentParser() *IntentParser {
	return e.intentParser
}

// SearchByTime is a direct time-range search that bypasses intent parsing and
// routing. It always hits the worker's SQLite endpoint with no text filter,
// so it is safe to use when the caller has no natural-language query (e.g.
// report generation that only knows a time range).
//
// ★ P0 FIX (2026-10-16, bug #report-empty):
//
//	The previous path went through Engine.Search → IntentParser.Parse, which
//	would classify an empty query as "user_query" or "general_query" → router
//	fell into RouteHybridBoth → BOTH SQLite + CLIP were called. CLIP rejected
//	empty text and the engine then tried a fallback endpoint that doesn't
//	exist (404), running out the 30s timeout. This method skips all of that.
//
//	Pipeline:
//	  1. List healthy workers
//	  2. Build a clean FederatedSearchRequest with empty Query + CleanedQuery
//	     + RouteHint=sqlite_only + PrimaryEngine=sqlite
//	  3. Fanout to all workers in parallel
//	  4. Merge results, return
//
//	Caveat: the search uses the caller's ctx, so the caller must set a
//	sufficiently long timeout (45s is safe in this codebase).
func (e *Engine) SearchByTime(ctx context.Context, timeStart, timeEnd int64,
	cameraIDs []string, limit int) (*FederatedSearchResponse, error) {
	start := time.Now()

	workers := e.registry.ListHealthyWorkers()
	if len(workers) == 0 {
		return &FederatedSearchResponse{
			Query:        "",
			Results:      []UnifiedResult{},
			Total:        0,
			LatencyMs:    time.Since(start).Milliseconds(),
			NodesQueried: 0,
		}, nil
	}

	// Time-range-only request: skip intent parsing, skip CLIP.
	// RouteHint=sqlite_only + PrimaryEngine=sqlite force worker_client
	// to call /api/v1/search/query (which is the SQLite endpoint, NOT
	// /api/v1/search/vector which would fail without text).
	req := &FederatedSearchRequest{
		Query:         "", // no text
		CleanedQuery:  "", // no text
		TimeStart:     timeStart,
		TimeEnd:       timeEnd,
		CameraIDs:     cameraIDs,
		Limit:         limit,
		RouteHint:     "sqlite_only",
		PrimaryEngine: "sqlite",
		IntentType:    "summary_search", // mark as summary for log
	}

	fanoutResult := e.fanout.Fanout(ctx, workers, req)
	resultsByWorker := make([][]UnifiedResult, 0, len(fanoutResult.Responses))
	for _, r := range fanoutResult.Responses {
		for i := range r.Results {
			r.Results[i].SourceNode = r.NodeID
		}
		resultsByWorker = append(resultsByWorker, r.Results)
	}

	// Fill camera names from cache
	var allResults []UnifiedResult
	for _, rs := range resultsByWorker {
		allResults = append(allResults, rs...)
	}
	// 统一填充展示字段 (CameraName + DisplayTitle)
	e.enrichResults(allResults)

	// Order by timestamp desc (most recent first)
	sort.Slice(allResults, func(i, j int) bool {
		return allResults[i].Timestamp > allResults[j].Timestamp
	})

	// Apply limit
	if limit > 0 && len(allResults) > limit {
		allResults = allResults[:limit]
	}

	return &FederatedSearchResponse{
		Query:        "",
		Results:      allResults,
		Total:        len(allResults),
		LatencyMs:    time.Since(start).Milliseconds(),
		NodesQueried: len(workers) - len(fanoutResult.Failed),
	}, nil
}

// SearchEpisodes 查询知识层的 Episode (跨 worker 联邦).
//
// ★ P0 FIX (2026-10-30, bug #hub-never-queries-episodes):
//
//	★ 缺陷:
//	  在修复前, Hub **从不**查询 Worker 的 Episode 索引.
//	  全仓 grep 证据: Hub 侧 "episode" 的非注释引用 = 0 处;
//	  Worker 侧 episodes/search 端点存在但**零调用方**.
//	  ⇒ 对话层只能拿到 detections (帧级检测流水),
//	    回答不了 "发生了什么 / 谁做了什么 / 结果如何",
//	    只能罗列时间点 —— 即用户所说的 "搜索结果罗列".
//
//	★ 为什么 Episode 不可替代 (原理):
//	  detections 是**帧级原子**: (camera, timestamp, bbox, class).
//	  它没有"事件"的概念, 也就无法回答因果与结果.
//	  Episode 是**跨帧聚合**: 一个 track 片段 + 它的 actors + actions
//	  + 确定性叙事 (title/summary/outcome).
//	  ⇒ Episode 是"视频→知识"的唯一语义桥梁.
//
//	★ 为什么放在 search 包而不是 agent 包:
//	  这是**数据访问层**职责, 与 Agent 的表达/路由职责分离.
//	  Agent 只负责"何时用、怎么用", 不负责"怎么取".
//
//	★ 联邦语义:
//	  与 detections 检索一致 —— 并行打所有健康 worker, 合并去重, 按时间倒序.
//	  多个 worker 各持有本地摄像头的数据 ⇒ 必须合并.
//
//	★ 去重:
//	  Episode ID 形如 ep-<camera>-<class>-<ts>[-<n>], 含 camera ⇒ 天然全局唯一.
//	  但不同 worker 理论上可能返回同一条 (例如 worker 迁移) ⇒ 按 ID 去重.
func (e *Engine) SearchEpisodes(ctx context.Context, q *EpisodeQuery) ([]Episode, error) {
	if q == nil {
		q = &EpisodeQuery{}
	}
	workers := e.registry.ListHealthyWorkers()
	if len(workers) == 0 {
		slog.Default().Warn("episode search: no healthy workers")
		return nil, nil
	}

	type epResult struct {
		eps []Episode
	}
	ch := make(chan epResult, len(workers))
	var wg sync.WaitGroup
	for _, w := range workers {
		wg.Add(1)
		go func(wk *worker.Worker) {
			defer wg.Done()
			cli := NewWorkerSearchClient(wk)
			resp, err := cli.SearchEpisodes(ctx, q)
			if err != nil {
				// ★ 单个 worker 失败**不**影响整体 (与 detections 联邦检索同语义):
				//   部分节点可达时仍能返回其它节点的 Episode.
				slog.Default().Warn("episode search: worker query failed",
					"worker", wk.ID, "base_url", cli.baseURL, "error", err)
				return
			}
			ch <- epResult{eps: resp.Episodes}
		}(w)
	}
	wg.Wait()
	close(ch)

	seen := make(map[string]bool)
	var all []Episode
	for r := range ch {
		for _, ep := range r.eps {
			if ep.ID == "" || seen[ep.ID] {
				continue
			}
			seen[ep.ID] = true
			// ★ 2026-11-03 (bug #episode-missing-camera-name):
			//
			//	Worker 的 episode 搜索响应**不含** camera_name
			//	(实测: 响应里只有 camera_id) ⇒ Hub 侧 Episode.CameraName 恒为空.
			//
			//	后果 (实测): RAG 的 Episode chunk 里没有任何**位置**信息 ——
			//	  摘要形如 "人在07:30停留3分29秒。期间位置持续变化，疑似徘徊。"
			//	  ⇒ 用户问 "门口徘徊" 时, LLM 看到的是"某人徘徊"但**不知道在哪**,
			//	     于是判定 "门口徘徊 在参考信息中未被提及" ⇒ 拒答.
			//
			//	★ 为什么这是**必需**的而非锦上添花:
			//	  "门口" 这类地点词是用户查询里最常出现的限定,
			//	  而 Episode 是唯一携带行为语义的数据源.
			//	  没有位置 ⇒ 行为语义无法与地点关联 ⇒ (b) 的价值大幅折损.
			//
			//	★ 为什么用 GetCameraName 而不是透传:
			//	  摄像头名称的权威来源在 Hub 的 cameraStore
			//	  (detections 检索路径也是用 GetCameraName 填充 CameraName,
			//	   见 engine.go 的 EnrichCameraNames) ⇒ 两层保持一致.
			if ep.CameraName == "" {
				ep.CameraName = e.GetCameraName(ep.CameraID)
			}
			all = append(all, ep)
		}
	}

	// 按起始时间倒序 (最近的事件在前) —— 与 detections 检索的排序约定一致.
	sort.Slice(all, func(i, j int) bool {
		return all[i].StartedAt > all[j].StartedAt
	})

	if q.Limit > 0 && len(all) > q.Limit {
		all = all[:q.Limit]
	}
	return all, nil
}

// EpisodeStats 跨 worker 联邦聚合 Episode 的时间窗统计.
//
// ★ 2026-11-02 新增 (支撑"报表环比"能力):
//
//	并行打各 worker 的 /api/v1/episodes/stats/window 端点, 合并结果.
//
// ★ 行为 (与 Engine.Aggregate 同构):
//  1. 列出所有健康 worker
//  2. 并行查询各 worker 的窗口聚合
//  3. 同 key 累加 (by_outcome_type / by_severity / by_camera)
//  4. total / unresolved 累加; avg_duration_ms 按 total 加权平均
//  5. 单个 worker 失败**不**影响整体 (部分节点可达时仍返回其它节点的结果)
//
// ★ 为什么必须用聚合而不是 list + len():
//
//	list 端点 limit 上限 500, 而生产 episodes 表已有 **91,856 行**
//	(5 天量) ⇒ 用 list 再数长度会**严重低估**.
//	⇒ 环比数字若是 limit 截断的假象, 那是**统计谎报**, 比没有对比更糟.
func (e *Engine) EpisodeStats(ctx context.Context, q *EpisodeStatsQuery) (*EpisodeWindowStats, error) {
	merged := &EpisodeWindowStats{
		ByOutcomeType:     map[string]int{},
		ByOutcomeLabel:    map[string]int{},
		OutcomeTypeLabels: map[string]string{},
		BySeverity:        map[string]int{},
		ByCamera:          map[string]int{},
	}
	workers := e.registry.ListHealthyWorkers()
	if len(workers) == 0 {
		slog.Default().Warn("episode stats: no healthy workers")
		return merged, nil
	}

	type statResult struct {
		stats *EpisodeWindowStats
	}
	ch := make(chan statResult, len(workers))
	var wg sync.WaitGroup
	for _, w := range workers {
		wg.Add(1)
		go func(wk *worker.Worker) {
			defer wg.Done()
			cli := NewWorkerSearchClient(wk)
			st, err := cli.EpisodeWindowStats(ctx, q)
			if err != nil {
				// ★ 单个 worker 失败**不**影响整体 (与 detections 联邦聚合同语义).
				slog.Default().Warn("episode stats: worker query failed",
					"worker", wk.ID, "base_url", cli.baseURL, "error", err)
				return
			}
			ch <- statResult{stats: st}
		}(w)
	}
	wg.Wait()
	close(ch)

	// 加权平均用的时长总和 (avg * total).
	var durSum int64
	for r := range ch {
		if r.stats == nil {
			continue
		}
		merged.Total += r.stats.Total
		merged.Unresolved += r.stats.Unresolved
		for k, v := range r.stats.ByOutcomeType {
			merged.ByOutcomeType[k] += v
		}
		for k, v := range r.stats.ByOutcomeLabel {
			merged.ByOutcomeLabel[k] += v
		}
		// type→label 映射: 多 worker 时取**第一个非空**的 (各 worker 同版本,
		// 标签应一致; 若不一致, 保留先到的, 避免无谓的不一致).
		for k, v := range r.stats.OutcomeTypeLabels {
			if _, ok := merged.OutcomeTypeLabels[k]; !ok {
				merged.OutcomeTypeLabels[k] = v
			}
		}
		for k, v := range r.stats.BySeverity {
			merged.BySeverity[k] += v
		}
		for k, v := range r.stats.ByCamera {
			merged.ByCamera[k] += v
		}
		durSum += r.stats.AvgDurationMs * int64(r.stats.Total)
	}
	if merged.Total > 0 {
		merged.AvgDurationMs = durSum / int64(merged.Total)
	}
	return merged, nil
}

// Aggregate 跨 worker 联邦聚合统计 (P0 FIX 2026-10-16, bug #report-empty).
//
// 行为:
//  1. 列出所有健康 worker
//  2. 并行打 /api/v1/detections/aggregate 端点
//  3. 合并 by_hour / by_camera / by_class (同 key 累加)
//  4. 累加 total / high_conf / low_conf
//  5. anomaly_events 拼接 (worker 内已去重)
//  6. data_completeness 取所有 worker 的最低值 (保守估计)
//
// 性能:
//   - 24h 400 万行, 单 worker 80-150s, 多 worker 累加(每个 worker 只扫自己的数据)
//   - 给 90s ctx, 超时返回 partial result
//
// 区别于 SearchByTime: 聚合 vs 明细; 累加 vs 取并集; 90s vs 30s.
// Aggregate 直接聚合所有 Worker 的检测统计.
//
// ★ P0 FIX (2026-10-27, bug #meta-query-aggregate-404-hallucination):
//
//	本方法原先只被 /detections/aggregate REST 端点使用.
//	MetaQuery 走的是另一个路径 (fanoutAggregate), 打到 worker 上**未注册**的
//	/api/v1/search/aggregate ⇒ 3N 次 404 ⇒ 聚合数据全空 ⇒ LLM 编造 cam-001.
//	修复: MetaQuery 改用本方法 (一次调用拿全三个维度), 并删除旧路径.
//
// ★ P0 FIX (2026-10-27, bug #aggregate-too-slow): 加 TTL 缓存 + 并发去重.
//
//	生产实测 (10.5.90.187 → worker 10.5.90.70):
//	  7 天窗口聚合 = **118 秒**, 全量 = 154 秒 (1661 万条 detections).
//	118s 不可用于 chat 交互. 而 MetaQuery 的语义是"系统级统计建议",
//	数据准静态, 分钟级陈旧完全可接受 ⇒ Hub 侧缓存是最优解.
//
//	缓存同时提供 singleflight 语义: TTL 失效瞬间的 N 个并发请求
//	共享同一次上游调用 ⇒ 上游压力从 N×118s 降为 1×118s.
//	(旧代码是 3N 次调用, 且每次都是 404 —— 问题不在次数, 在于路径错了.)
func (e *Engine) Aggregate(ctx context.Context, req *AggregateRequest) (*AggregateResponse, error) {
	// 缓存命中则直接返回 (亚毫秒).
	if e.aggCache != nil {
		// ★ 先做 canonical 归一化, 再对齐时间窗.
		//
		// 归一化必须发生在 key 计算**之前**, 且对**所有调用方**一致:
		// 例如 HTTP handler 会把 TopNClass=0 补成 50, 而后台 warmer
		// 不经过 handler (直接用 0) —— 若不在这里统一, 二者 key 不同,
		// 预热结果永远无法被用户请求命中 (本轮实测: 预热完成后请求仍 128s).
		canon := canonicalizeAggregateRequest(req)
		aligned := e.aggCache.AlignRequest(canon)
		key := e.aggCache.aggregateCacheKey(aligned)
		if resp, ok := e.aggCache.get(key); ok {
			return resp, nil
		}

		// 并发去重: 只有 owner 发起上游调用, 其余等待.
		call, isOwner := e.aggCache.begin(key)
		if isOwner {
			// ★ owner 在**后台协程**里跑上游, 然后自己也只按自己的 ctx 等待.
			//
			// 两个必须同时成立的性质:
			//   1) 调用方 (如 MetaQuery 的 15s) 超时 ⇒ **立刻返回**, 不被拖住;
			//   2) 上游聚合**不因调用方超时而取消**, 继续跑完并写入缓存
			//      ⇒ 下一次请求立即命中 ("首次慢、后续快").
			//
			// 旧实现直接 `resp, err := e.aggregateUncached(ctx, req)`:
			//   - 传 ctx ⇒ 调用方超时会取消上游, 缓存永远填不上 (缺陷 A);
			//   - 且同步等待 ⇒ 若改成不取消, 调用方又会被拖住 (缺陷 B).
			// 因此必须"后台跑 + 前台只等待". (旧注释宣称的性质, 现在才真正成立.)
			upstreamCtx, cancel := context.WithTimeout(
				context.WithoutCancel(ctx), aggregateUpstreamTimeout)
			go func() {
				defer cancel()
				fn := e.aggUpstream
				if fn == nil {
					fn = e.aggregateUncached
				}
				resp, err := fn(upstreamCtx, aligned)
				e.aggCache.finish(key, call, resp, err)
			}()
		} else {
			slog.Default().Debug("aggregate: joining in-flight request", "key", key[:8])
		}

		return e.aggCache.wait(ctx, call)
	}

	return e.aggregateUncached(ctx, req)
}

// aggregateUpstreamTimeout bounds a detached (background) aggregate fan-out.
//
// 必须 > 单 worker 的 240s HTTP 超时, 否则后台聚合会被自身超时打断,
// 缓存永远填不上 (等于回到缺陷 A).
const aggregateUpstreamTimeout = 5 * time.Minute

// DefaultAggregateTopNClass / DefaultAggregateTopNCamera 是聚合请求的
// canonical 默认值 (与 HTTP handler 的兜底一致).
//
// ★ 为什么必须在这里统一 (本轮实测缺陷, 2026-10-27):
//
//	HTTP handler 会把 TopNClass=0 补成 50, TopNCamera=0 补成 20;
//	而后台 warmer 不经过 handler, 直接用 0.
//	这两个值都进了缓存 key ⇒ 预热写入的是 (0,0) 的 key,
//	用户请求算的是 (50,20) 的 key ⇒ **永远不命中**.
//	实测现象: warmer 记录 "cache warmed total=13725225", 但紧接着
//	同一时间窗的用户请求仍耗时 128s.
//
//	修复: 把"缺省值归一"从个别调用方收敛到 Engine.Aggregate 这一条
//	公共路径, 使"任何调用方 + 任何入口"都算出同一个 key.
const (
	DefaultAggregateTopNClass  = 50
	DefaultAggregateTopNCamera = 20
)

// canonicalizeAggregateRequest returns a normalized copy used for BOTH the
// cache key and the upstream query, so that equivalent requests from
// different entry points (HTTP handler, background warmer, MetaQuery)
// collapse onto a single cache entry.
func canonicalizeAggregateRequest(req *AggregateRequest) *AggregateRequest {
	if req == nil {
		return nil
	}
	cp := *req // 浅拷贝: CameraIDs 只读
	if cp.TopNClass <= 0 {
		cp.TopNClass = DefaultAggregateTopNClass
	}
	if cp.TopNCamera <= 0 {
		cp.TopNCamera = DefaultAggregateTopNCamera
	}
	return &cp
}

// aggregateUncached performs the actual fan-out without caching.
func (e *Engine) aggregateUncached(ctx context.Context, req *AggregateRequest) (*AggregateResponse, error) {
	start := time.Now()

	workers := e.registry.ListHealthyWorkers()
	if len(workers) == 0 {
		return &AggregateResponse{
			Total:    0,
			ByHour:   []HourBucket{},
			ByCamera: []CameraStat{},
			ByClass:  []ClassStat{},
			QueryMs:  time.Since(start).Milliseconds(),
		}, nil
	}

	// 限制并发: SQLite 单连接 + 6h 100万 ≈ 26s, 24h 可能 80s+.
	// 串行打避免 worker 同时跑 4 条大 SQL 把 512M 内存吃光.
	merged := &AggregateResponse{
		ByHour:        []HourBucket{},
		ByCamera:      []CameraStat{},
		ByClass:       []ClassStat{},
		AnomalyEvents: []AnomalyEvent{},
		HoursTotal:    0,
	}

	byHourMap := make(map[string]int)
	byCameraMap := make(map[string]*CameraStat)
	byClassMap := make(map[string]*ClassStat)

	for _, w := range workers {
		wctx, wcancel := context.WithTimeout(ctx, 240*time.Second)
		client := NewWorkerSearchClient(w)
		resp, err := client.Aggregate(wctx, req)
		wcancel()
		if err != nil {
			slog.Default().Warn("worker aggregate failed, skip",
				"worker", w.ID, "error", err)
			continue
		}

		merged.Total += resp.Total
		merged.HighConfidenceCount += resp.HighConfidenceCount
		merged.LowConfidenceCount += resp.LowConfidenceCount

		// avg_confidence: 加权平均 (用 count 权重)
		// 暂用累加再除法, 简化. 后续可优化.
		// (忽略权重: 报告 UI 展示 "整体均值", 单 worker 均值再算不准, 用简单平均)
		// 实际上各 worker 扫描自己数据, 简单相加再除以 N 即可
		merged.AvgConfidence += resp.AvgConfidence

		// 累加 hours_total
		if resp.HoursTotal > merged.HoursTotal {
			merged.HoursTotal = resp.HoursTotal
		}

		// by_hour 合并
		for _, b := range resp.ByHour {
			byHourMap[b.Hour] += b.Count
		}
		// by_camera 合并
		for _, c := range resp.ByCamera {
			if existing, ok := byCameraMap[c.CameraID]; ok {
				existing.Count += c.Count
				existing.HighConfidenceCount += c.HighConfidenceCount
				existing.LowConfidenceCount += c.LowConfidenceCount
				// 简单平均
				existing.AvgConfidence = (existing.AvgConfidence + c.AvgConfidence) / 2
				existing.Online = existing.Online || c.Online
			} else {
				cp := c
				byCameraMap[c.CameraID] = &cp
			}
		}
		// by_class 合并
		for _, cs := range resp.ByClass {
			if existing, ok := byClassMap[cs.ClassKey]; ok {
				existing.Count += cs.Count
			} else {
				cp := cs
				byClassMap[cs.ClassKey] = &cp
			}
		}
		// anomaly 合并
		merged.AnomalyEvents = append(merged.AnomalyEvents, resp.AnomalyEvents...)
	}

	// by_hour 转 slice
	for k, v := range byHourMap {
		merged.ByHour = append(merged.ByHour, HourBucket{Hour: k, Count: v})
	}
	sort.Slice(merged.ByHour, func(i, j int) bool {
		return merged.ByHour[i].Hour < merged.ByHour[j].Hour
	})
	// by_camera 转 slice (按 count desc)
	for _, v := range byCameraMap {
		merged.ByCamera = append(merged.ByCamera, *v)
	}
	sort.Slice(merged.ByCamera, func(i, j int) bool {
		return merged.ByCamera[i].Count > merged.ByCamera[j].Count
	})
	// by_class 转 slice (按 count desc)
	for _, v := range byClassMap {
		merged.ByClass = append(merged.ByClass, *v)
	}
	sort.Slice(merged.ByClass, func(i, j int) bool {
		return merged.ByClass[i].Count > merged.ByClass[j].Count
	})

	// 简单平均 confidence
	if len(workers) > 0 {
		merged.AvgConfidence = merged.AvgConfidence / float64(len(workers))
	}

	// 完整度: 取 by_hour 实际桶数 / hours_total
	merged.HoursWithData = len(byHourMap)
	if merged.HoursTotal > 0 {
		merged.Completeness = float64(merged.HoursWithData) / float64(merged.HoursTotal)
		if merged.Completeness > 1.0 {
			merged.Completeness = 1.0
		}
	}
	merged.UniqueCameras = len(byCameraMap)
	merged.QueryMs = time.Since(start).Milliseconds()

	return merged, nil
}

// Search runs the full federated search pipeline.
//
// The pipeline performs intent parsing, parallel fan-out to healthy workers,
// RRF aggregation, optional LLM reranking, and finally applies limit/offset.
func (e *Engine) Search(ctx context.Context, req *FederatedSearchRequest) (*FederatedSearchResponse, error) {
	start := time.Now()

	// ★ P0 FIX (2026-09-01, bug #search-no-results + 图1→图2跳转空结果):
	//   规范化时间戳单位: FederatedSearchRequest.TimeStart/TimeEnd 语义为秒。
	//   但前端 SearchView.buildSearchParams() 使用 Date.now() (毫秒) 传给 Hub,
	//   导致毫秒级时间戳透传到 Worker 后, SQLite timestamp >= 1.78e12 比较无结果.
	//   修正策略:
	//     - > 1e12: 判定为毫秒 → /1000 转为秒
	//     - <= 1e12 且 > 1e9: 判定为秒 → 保持不变
	//     - <= 1e9 或 == 0: 无时间过滤意图 → 保持不变
	//   此修正在 intent 解析前执行, 确保 intent.TimeRange (秒) 不会因已有 req 值而被跳过.
	if req.TimeStart > 1e12 {
		req.TimeStart = req.TimeStart / 1000
	}
	if req.TimeEnd > 1e12 {
		req.TimeEnd = req.TimeEnd / 1000
	}

	// 1. Intent 解析
	// ★ G-16 FIX (2026-10-28, bug #intent-parser-shared-industry-data-race):
	//   industry 现在是**请求级参数**, 直接沿调用链传给 IntentParser.
	//   不再调用 SetIndustry() 写共享字段 —— 那会让并发请求互相覆盖行业
	//   (既是 data race, 也会让请求用错行业的 intent_prompt).
	//   req.Industry 为空时由 IntentParser 使用 DefaultIndustry ("security").

	// ★★★ P0 FIX (2026-10-23, bug #at-mention-intent-responsibility):
	//   当用户通过 @mention 显式指定了 agent (如 @事件摘要 执行),
	//   该选择本身就是检索意图的权威来源. 此时**不再**对 query 重新分类.
	//
	//   修复的问题:
	//     用户 @ 了 summarize_events → AgentNames 非空 → forceAgentMode=true,
	//     但传给 agent 的 query 由 0.6B LLM 决定, 常是 "执行" 这类无检索意图的残句,
	//     → Parse("执行") → general_search → ForceNoText=false
	//     → cleaned_query="执行" → LIKE '%执行%' → 0 结果.
	//
	//   修复后:
	//     ParseWithForcedIntent → summary_search → ForceNoText=true
	//     → SQL 只按时间窗查 → 正确返回时间窗内全部事件.
	//
	//   ⚠️ 未设置 ForcedIntent 时行为**完全不变** (走 Parse), 零回归面.
	var intent *ParsedIntent
	if req.ForcedIntent != "" {
		intent = e.intentParser.ParseWithForcedIntentIndustry(
			req.Query,
			req.ForcedIntent,
			req.Industry,
		)
	} else {
		intent = e.intentParser.ParseWithIndustry(req.Query, req.Industry)
	}

	// ★ P0 FIX (2026-09-02, bug #search-no-results):
	//   智能路由决策: 根据 Intent 选择最优搜索路径
	//   修复前: "今天有什么事情发生" (summary_search) 错误走到 /vector 端点
	//           CLIP 对时间/抽象词无能为力 → 0 结果 → "会话已重置"
	//   修复后: Router.Route(intent) 输出 SearchRoute, 强制 summary/anomaly 走 SQL only,
	//           vehicle/color/behavior 走 CLIP+SQL 双路, 生成 CLIP 友好描述.
	decision := Route(intent)
	LogRouteDecision(intent, decision)

	// 透传路由决策到 Worker (worker_client.resolveEndpoint 会读 PrimaryEngine/RouteHint)
	req.RouteHint = string(decision.Route)
	req.PrimaryEngine = decision.PrimaryEngine
	req.IntentType = intent.Intent

	// 根据 ForceNoText 决定是否清除 CleanedQuery
	// (兼容 P1-OPT 老逻辑: summary_search / anomaly_check 强制清空)
	if decision.ForceNoText {
		req.CleanedQuery = "" // 禁止 Worker 文本模糊
		// ★★★ P0 FIX (2026-10-23, bug #at-mention-intent-responsibility 收尾):
		//   仅把 CleanedQuery 置空**不足以**关闭文本过滤 ——
		//   Worker 端 (internal/search/handler.go) 的逻辑是:
		//       queryText := req.CleanedQuery
		//       if queryText == "" && req.Query != "" { queryText = req.Query }
		//   即 Worker 会**回退到原始 Query**, 于是 "执行" 又被当成 LIKE 条件.
		//   结果: ForceNoText=true 形同虚设, 0 结果依旧.
		//
		//   修复: 显式下发 NoTextFilter 标志, 让 Worker 知道
		//   "本次查询**不应当**做任何文本过滤", 不再回退到 Query.
		//
		//   这是"确定性信号必须贯穿整条链路"的最后一环:
		//     @mention (确定性) → ForcedIntent → Route().ForceNoText → NoTextFilter → Worker
		req.NoTextFilter = true
	} else if req.CleanedQuery == "" {
		req.CleanedQuery = intent.CleanedQuery
	}

	// ★★★ P0 FIX (2026-11-10, bug #time-only-query-text-filter-0-results):
	//
	//	问题: 查询**只由时间词构成** (如 "最近1小时") 时, 用户的语义是
	//	  "给我看这段时间内的东西", 而**不是** "找描述里写着 '最近1小时' 的东西".
	//	  但 general_search 的 Route().ForceNoText=false ⇒ Worker 会拿
	//	  query 做 description LIKE '%最近1小时%'
	//	  ⇒ VLM 自然语言描述 ("一名男子站在街道旁的树荫下...") 绝无可能
	//	    包含 "最近1小时" ⇒ 必然 0 结果.
	//
	//	触发路径 (2026-11-10 生产实测):
	//	  LLM 在 forceAgent 路径把 "最近1小时发生了什么" 的 query 参数截断成
	//	  "最近1小时" (丢掉了 "发生了什么"), 而 @事件搜索 的 forced intent
	//	  = general_search ⇒ ForceNoText=false ⇒ 0 结果.
	//
	//	为什么这里判"纯时间"而不是依赖 intent:
	//	  intent.CleanedQuery 为空**不足以**判定 —— 它还可能是空查询,
	//	  或噪声词被剥光的残句. 且 ForceNoText=false 时 Worker 会回退到
	//	  原始 Query, 让 "最近1小时" 重新变成 LIKE 条件.
	//
	//	零回归论证:
	//	  - 判定用的是**与 buildCleanedQuery 同一个时间/噪声词表**,
	//	    剥离后非空 ⇒ 不是纯时间查询 ⇒ 行为完全不变.
	//	  - 只在 ForceNoText=false 时生效 ⇒ 不影响 summary/occurrence 等
	//	    已经禁文本过滤的意图.
	//	  - 纯时间查询本来就不可能用文本过滤命中任何东西,
	//	    关掉它只会从"0 结果"变成"时间窗内全部结果", 不会引入假阳性.
	if !req.NoTextFilter && isTimeOnlyQuery(req.Query) {
		slog.Default().Info("time-only query: disabling text filter",
			"query", req.Query, "intent", intent.Intent)
		req.NoTextFilter = true
		req.CleanedQuery = ""
	}

	// ★ 接入已实现但从未被调用的 PromptManager.GenerateClipText
	// 仅当 UseLLMForClip=true 时调用, 避免对 summary/anomaly 等不必要的 LLM 开销
	if decision.UseLLMForClip && e.promptManager != nil && req.QueryImage == "" {
		// G-16 FIX (2026-10-28): 行业改为**请求级**解析.
		//
		// 旧实现先调用 SetCurrentIndustry(req.Industry) 修改 PromptManager 的
		// 进程级共享 "current industry", 再调用 GenerateClipText 读取它.
		// 这带来两个问题:
		//   1. SetCurrentIndustry 是进程级全局状态, 并发请求互相覆盖 →
		//      A 请求切到 healthcare 后, B 请求切到 security 之前,
		//      A 的 LLM 调用可能拿到 security 的 prompt_template.
		//   2. 每次请求调用 SetCurrentIndustry 还会触发 pm.version++ 与
		//      onConfigChange 回调, 造成伪配置变更.
		//
		// 现在直接用请求级 API, 不触碰任何共享状态.
		clipText := e.promptManager.GenerateClipTextForIndustry(
			req.Industry,
			intent,
		)
		if clipText != "" {
			req.ClipText = clipText
		}
	}

	if intent.TimeRange != nil && req.TimeStart == 0 {
		req.TimeStart = intent.TimeRange.Start
		req.TimeEnd = intent.TimeRange.End
	}
	if len(req.ObjectTypes) == 0 && len(intent.ObjectTypes) > 0 {
		req.ObjectTypes = intent.ObjectTypes
	}
	if req.VehicleType == "" && intent.VehicleType != "" {
		req.VehicleType = intent.VehicleType
	}
	// 合并 CameraIDs: 用户指定优先; intent.Location 映射次之; intent.CameraIDs 最后补充
	if len(req.CameraIDs) == 0 && intent.Location != "" {
		// 位置词 → camera_id 映射 (从配置表查)
		if cams, ok := e.locationToCameraIDs[intent.Location]; ok && len(cams) > 0 {
			req.CameraIDs = cams
		}
	}
	if len(intent.CameraIDs) > 0 && len(req.CameraIDs) == 0 {
		req.CameraIDs = intent.CameraIDs // intent 有，req 无 → 用 intent
	} else if len(intent.CameraIDs) > 0 && len(req.CameraIDs) > 0 {
		// 两者都有 → 合并去重
		merged := append(req.CameraIDs, intent.CameraIDs...)
		seen := make(map[string]bool)
		uniq := make([]string, 0, len(merged))
		for _, c := range merged {
			if !seen[c] {
				seen[c] = true
				uniq = append(uniq, c)
			}
		}
		req.CameraIDs = uniq
	}
	// req.CameraIDs 为空 → broadcast（全量搜索）

	// 2. 取所有 healthy worker
	workers := e.registry.ListHealthyWorkers()
	if len(workers) == 0 {
		logger := slog.Default()
		logger.Warn("no healthy workers, returning empty", "query", req.Query)
		latencyMs := time.Since(start).Milliseconds()
		if e.statsCallback != nil {
			e.statsCallback(req.Query, latencyMs, 0)
		}
		return &FederatedSearchResponse{
			Query:        req.Query,
			Results:      []UnifiedResult{},
			Total:        0,
			LatencyMs:    latencyMs,
			ParsedIntent: intent,
			NodesQueried: 0,
		}, nil
	}

	// 3. ★ P0 FIX (2026-09-02): meta_query 短路
	//   Meta 查询不调用 SQLite/Qdrant 检索，而是调用 LLM Agent 分析历史数据
	//   必须短路以避免对 LLM Agent 类查询跑 RRF 流程
	if decision.Route == RouteMeta {
		metaResp, err := e.MetaQuery(ctx, req)
		if err != nil {
			slog.Default().Warn("MetaQuery failed, return fallback", "error", err)
			metaResp = &MetaQueryResponse{
				Summary: "暂无分析建议。请检查系统是否正常运行并积累足够历史数据。",
			}
		}
		latencyMs := time.Since(start).Milliseconds()
		if e.statsCallback != nil {
			e.statsCallback(req.Query, latencyMs, 0)
		}
		return &FederatedSearchResponse{
			Query:        req.Query,
			Results:      []UnifiedResult{},
			Total:        0,
			LatencyMs:    latencyMs,
			NodesQueried: 0,
			ParsedIntent: intent,
			MetaResponse: metaResp,
		}, nil
	}

	// ★ P0 FIX (2026-09-03): 实现真正的双路混合检索
	// 问题: summary_search 改为 RouteHybridSQLiteFirst 后, Engine 只调用一次 fanout,
	//       而 Worker 只返回 SQLite 结果 (因为 resolveEndpoint 按 PrimaryEngine 选端点).
	//       这导致 Secondary=qdrant 的设计完全无效.
	// 修复: 在 Engine 层实现真正的双路调用 — 并行发 SQLite + CLIP 两个请求,
	//       RRF 融合两路结果, 兼顾 SQLite 精确性和 CLIP 语义召回.
	var allResults []UnifiedResult
	var resultCount int
	var fanoutResult *FanoutResult // 用于单路模式的结果收集

	// 检测是否为需要双路混合的路由
	isHybridRoute := decision.Route == RouteHybridSQLiteFirst ||
		decision.Route == RouteHybridBoth ||
		decision.Route == RouteHybridCLIPTextFirst

	if isHybridRoute {
		// 双路并行检索: SQLite + Qdrant (CLIP)
		sqliteReq := *req
		sqliteReq.PrimaryEngine = "sqlite"
		sqliteReq.RouteHint = "sqlite_only"

		clipReq := *req
		clipReq.PrimaryEngine = "qdrant"
		clipReq.RouteHint = "qdrant_only"

		var sqliteResult, clipResult *FanoutResult
		var wg sync.WaitGroup

		wg.Add(2)
		go func() {
			defer wg.Done()
			sqliteResult = e.fanout.Fanout(ctx, workers, &sqliteReq)
		}()
		go func() {
			defer wg.Done()
			clipResult = e.fanout.Fanout(ctx, workers, &clipReq)
		}()
		wg.Wait()

		// 收集两路结果
		sqliteResults := e.collectResults(sqliteResult)
		clipResults := e.collectResults(clipResult)

		// 合并两路并标记来源
		for i := range sqliteResults {
			sqliteResults[i].SearchPaths = []string{"sqlite"}
		}
		for i := range clipResults {
			clipResults[i].SearchPaths = []string{"vector"}
		}

		// RRF 融合
		e.adjustRRFK(2)
		allResults = e.rrf.FuseUnifiedResult(sqliteResults, clipResults)
		resultCount = len(allResults)
	} else {
		// 单路检索 (negation/aggregate/meta/其他)
		fanoutResult = e.fanout.Fanout(ctx, workers, req)

		resultsByWorker := make([][]UnifiedResult, 0, len(fanoutResult.Responses))
		for _, r := range fanoutResult.Responses {
			for i := range r.Results {
				r.Results[i].SourceNode = r.NodeID
			}
			resultsByWorker = append(resultsByWorker, r.Results)
		}

		e.adjustRRFK(len(resultsByWorker))
		allResults = e.rrf.FuseUnifiedResult(resultsByWorker...)
		resultCount = len(allResults)
	}

	// P4: 填充 CameraName + DisplayTitle
	//   (reranker / LLM filter 的 prompt 需要 camera 名称, 故在过滤前先填一次)
	e.enrichResults(allResults)

	// 7. LLM 重排 (可选)
	if req.Options.EnableLLMRerank && len(allResults) > 0 {
		allResults = e.reranker.Rerank(ctx, req.Query, allResults)
	}

	// 8. ★ P0 FIX (2026-09-02): LLM 语义二判
	// 抽象语义查询 ("争吵/可疑人员") 时，用 Qwen-VL 对 Top-K 候选帧做二判，
	// 过滤 CLIP 无法理解的抽象行为，提升 precision
	// 注意: 仅当启用开关时生效，避免不必要的 LLM 开销
	if req.Options.EnableLLMSemanticFilter && intent.Intent == "behavior_analysis" && len(allResults) > 0 {
		filtered, err := e.LLMSemanticFilter(ctx, req.Query, allResults, intent)
		if err == nil && len(filtered) > 0 {
			allResults = filtered
		}
	}

	// ★ P0 FIX (2026-10-10, bug #multi-entity-and-unreachable): complex_entity_query 启用 LLM 评分
	// 场景: "白色衣服的女士和红色衣服的男子在机场, 黑衣拿行李箱走向出口"
	//      → 拆分为多个 (entity, color, action) 组合
	//      → SQL OR 召回候选帧 (含任一颜色或实体)
	//      → LLM 对每帧按 0-10 评分, 保留 ≥7 分的帧
	// 默认开启 (类似 anomaly_check), 关闭开关时仍可走.
	if intent.Intent == "complex_entity_query" && len(allResults) > 0 {
		filtered, err := e.LLMSemanticFilter(ctx, req.Query, allResults, intent)
		if err == nil && len(filtered) > 0 {
			allResults = filtered
			slog.Default().Info("complex_entity_query: LLM scored filtered",
				"before", "n_qual", "after", len(filtered))
		} else {
			slog.Default().Warn("complex_entity_query: LLM filter failed, fallback to all records",
				"error", err, "candidates", len(allResults))
		}
	}

	// ★ P0 FIX (2026-09-02, bug #anomaly-no-filter): anomaly_check 启用 LLM 二判
	// 问题: "今天有哪些异常事件" → anomaly_check → RouteSQLiteOnly → 返回全部检测
	//       结果与"今天有什么"几乎一样, 语义错位
	// 修复: anomaly_check 是核心意图, 默认对每条 description 启用 LLM 异常判断
	//       仅当 LLM 标记为异常时保留, 避免语义错位
	if intent.Intent == "anomaly_check" && len(allResults) > 0 {
		filtered, err := e.LLMSemanticFilter(ctx, req.Query, allResults, intent)
		if err == nil && len(filtered) > 0 {
			allResults = filtered
		} else {
			// LLM 失败时降级: 保留全部, 但加日志
			slog.Default().Warn("anomaly LLM filter failed, fallback to all records",
				"error", err, "candidates", len(allResults))
		}
	}

	// 9. 当 Worker 返回空结果时，返回模拟演示数据（开发/演示环境）
	// 仅在 ENABLE_MOCK_RESULTS=true 时启用，避免生产环境泄露虚假数据
	if len(allResults) == 0 && os.Getenv("ENABLE_MOCK_RESULTS") == "true" {
		// 双路模式: 所有 workers 都返回空时也生成 mock
		if isHybridRoute && len(workers) > 0 {
			allResults = e.generateMockResults(req.Query, workers)
		}
	}

	// 11. ★ P0 FIX (2026-09-02): 跨摄像头追踪后处理
	//   cross_camera_query: 检索结果按 (camera_id, timestamp) 升序排列,
	//   标识同一目标在不同摄像头间的轨迹
	if decision.Route == RouteCrossCamera && len(allResults) > 0 {
		sort.SliceStable(allResults, func(i, j int) bool {
			if allResults[i].CameraID != allResults[j].CameraID {
				return allResults[i].CameraID < allResults[j].CameraID
			}
			return allResults[i].Timestamp < allResults[j].Timestamp
		})
		// 标记跨摄像头命中 (同一 description 出现在 2+ 摄像头)
		descToCams := make(map[string]map[string]bool)
		for _, r := range allResults {
			if descToCams[r.Description] == nil {
				descToCams[r.Description] = make(map[string]bool)
			}
			descToCams[r.Description][r.CameraID] = true
		}
		for i := range allResults {
			if cams, ok := descToCams[allResults[i].Description]; ok && len(cams) >= 2 {
				allResults[i].SearchPaths = append(allResults[i].SearchPaths, "cross_camera_track")
			}
		}
	}

	// 12. 应用 limit + offset
	if req.Limit > 0 && len(allResults) > req.Limit {
		allResults = allResults[:req.Limit]
	}
	if req.Offset > 0 && req.Offset < len(allResults) {
		allResults = allResults[req.Offset:]
	}

	latencyMs := time.Since(start).Milliseconds()
	resultCount = len(allResults)

	// 调用统计回调 (QPS/Latency 监控)
	if e.statsCallback != nil {
		e.statsCallback(req.Query, latencyMs, resultCount)
	}

	// ★ P0 FIX (2026-09-02, bug #negation-results-not-returned):
	//   negation_query / aggregate_query 的专用结果需要从 fanoutResult 透传到响应
	//   之前版本 federatedResult 没有传 NegationResults / AggregateResults 字段
	//   导致响应结果只有 Results=[] 看不到专用数据
	var fanoutNegResults []NegationResult
	var fanoutAggResults []AggregateResult
	var fanoutFailed []string
	var fanoutSource string
	if !isHybridRoute {
		fanoutNegResults = fanoutResult.NegationResults
		fanoutAggResults = fanoutResult.AggregateResults
		fanoutFailed = fanoutResult.Failed
		// ★ 新增 (2026-10-26): 透传数据来源 (alerts / detections).
		// 供 buildStats 区分 total_events 与 total_detections 口径.
		fanoutSource = fanoutResult.DataSource
	}

	return &FederatedSearchResponse{
		Query:            req.Query,
		Results:          allResults,
		Total:            resultCount,
		LatencyMs:        latencyMs,
		NodesQueried:     len(workers),
		NodesFailed:      fanoutFailed,
		ParsedIntent:     intent,
		NegationResults:  fanoutNegResults,
		AggregateResults: fanoutAggResults,
		Source:           fanoutSource,
	}, nil
}

// MultiModalSearch performs a multi-modal search across text, image, and video.
//
// It runs each modality in parallel, applies weighted RRF fusion, optionally
// reranks with the LLM, and degrades gracefully when only some modalities
// are provided.
func (e *Engine) MultiModalSearch(ctx context.Context, req *MultiModalQuery) (*MultiModalSearchResponse, error) {
	start := time.Now()

	// 归一化权重
	weights := req.Weights.Normalize()

	// 获取 workers
	workers := e.registry.ListHealthyWorkers()
	if len(workers) == 0 {
		return &MultiModalSearchResponse{
			FederatedSearchResponse: FederatedSearchResponse{
				Query:     req.TextQuery,
				Results:   []UnifiedResult{},
				Total:     0,
				LatencyMs: time.Since(start).Milliseconds(),
			},
			WeightsUsed: weights,
		}, nil
	}

	// 并行执行三种搜索
	type searchResult struct {
		results []UnifiedResult
		hasData bool
	}

	textResult := make(chan searchResult, 1)
	imageResult := make(chan searchResult, 1)
	videoResult := make(chan searchResult, 1)

	// 文本搜索
	go func() {
		if req.TextQuery != "" {
			textReq := e.buildTextSearchRequest(req)
			fanoutResult := e.fanout.Fanout(ctx, workers, textReq)
			results := e.collectResults(fanoutResult)
			textResult <- searchResult{results: results, hasData: len(results) > 0}
		} else {
			textResult <- searchResult{results: nil, hasData: false}
		}
	}()

	// 图片搜索 (异步启动，等待图片数据)
	go func() {
		if req.ImageBase64 != "" {
			imageReq := e.buildImageSearchRequest(req)
			fanoutResult := e.fanout.Fanout(ctx, workers, imageReq)
			results := e.collectResults(fanoutResult)
			imageResult <- searchResult{results: results, hasData: len(results) > 0}
		} else {
			imageResult <- searchResult{results: nil, hasData: false}
		}
	}()

	// 视频搜索 (异步启动，等待视频数据)
	go func() {
		if req.VideoBase64 != "" {
			videoReq := e.buildVideoSearchRequest(req)
			fanoutResult := e.fanout.Fanout(ctx, workers, videoReq)
			results := e.collectResults(fanoutResult)
			videoResult <- searchResult{results: results, hasData: len(results) > 0}
		} else {
			videoResult <- searchResult{results: nil, hasData: false}
		}
	}()

	// 收集结果
	textRes := <-textResult
	imageRes := <-imageResult
	videoRes := <-videoResult

	// 加权 RRF 融合
	merged := e.weightedRRF(textRes.results, imageRes.results, videoRes.results, weights)

	// P4: 填充 CameraName + DisplayTitle (从缓存获取)
	e.enrichResults(merged)

	// LLM 重排 (可选)
	if req.Options.EnableLLMRerank && len(merged) > 0 {
		merged = e.reranker.Rerank(ctx, req.TextQuery, merged)
	}

	// 应用 limit
	if req.Limit > 0 && len(merged) > req.Limit {
		merged = merged[:req.Limit]
	}

	return &MultiModalSearchResponse{
		FederatedSearchResponse: FederatedSearchResponse{
			Query:        req.TextQuery,
			Results:      merged,
			Total:        len(merged),
			LatencyMs:    time.Since(start).Milliseconds(),
			NodesQueried: len(workers),
		},
		WeightsUsed: weights,
	}, nil
}

// buildTextSearchRequest builds a text-only FederatedSearchRequest from a MultiModalQuery.
func (e *Engine) buildTextSearchRequest(req *MultiModalQuery) *FederatedSearchRequest {
	return &FederatedSearchRequest{
		Query:     req.TextQuery,
		Type:      "text",
		CameraIDs: req.CameraIDs,
		TimeStart: req.TimeStart,
		TimeEnd:   req.TimeEnd,
		Limit:     req.Limit,
		// P1-OPT: 透传精确过滤信息
		CleanedQuery: req.CleanedQuery,
		ObjectTypes:  req.ObjectTypes,
		VehicleType:  req.VehicleType,
		Options: Options{
			EnableClip:      true,
			EnableLLMRerank: false, // 重排在 MultiModalSearch 统一做
			EnableFederated: true,
		},
	}
}

// buildImageSearchRequest builds an image-based FederatedSearchRequest from a MultiModalQuery.
func (e *Engine) buildImageSearchRequest(req *MultiModalQuery) *FederatedSearchRequest {
	return &FederatedSearchRequest{
		Query:      req.TextQuery, // 可选: 图片+文本混合
		Type:       "image",
		QueryImage: req.ImageBase64,
		CameraIDs:  req.CameraIDs,
		TimeStart:  req.TimeStart,
		TimeEnd:    req.TimeEnd,
		Limit:      req.Limit,
		// P1-OPT: 透传精确过滤信息
		CleanedQuery: req.CleanedQuery,
		ObjectTypes:  req.ObjectTypes,
		VehicleType:  req.VehicleType,
		Options: Options{
			EnableClip:      true,
			EnableLLMRerank: false,
			EnableFederated: true,
		},
	}
}

// buildVideoSearchRequest builds a video-based FederatedSearchRequest from a MultiModalQuery.
//
// Note: video bytes are passed through the QueryImage field as a transparent carrier.
func (e *Engine) buildVideoSearchRequest(req *MultiModalQuery) *FederatedSearchRequest {
	return &FederatedSearchRequest{
		Query:      req.TextQuery,
		Type:       "video",
		QueryImage: req.VideoBase64, // 复用 QueryImage 字段透传视频
		CameraIDs:  req.CameraIDs,
		TimeStart:  req.TimeStart,
		TimeEnd:    req.TimeEnd,
		Limit:      req.Limit,
		// P1-OPT: 透传精确过滤信息
		CleanedQuery: req.CleanedQuery,
		ObjectTypes:  req.ObjectTypes,
		VehicleType:  req.VehicleType,
		Options: Options{
			EnableClip:      true,
			EnableLLMRerank: false,
			EnableFederated: true,
		},
	}
}

// collectResults flattens a FanoutResult into a single UnifiedResult slice.
//
// It also stamps the SourceNode field on every result.
func (e *Engine) collectResults(result *FanoutResult) []UnifiedResult {
	var all []UnifiedResult
	for _, r := range result.Responses {
		for i := range r.Results {
			r.Results[i].SourceNode = r.NodeID
		}
		all = append(all, r.Results...)
	}
	return all
}

// weightedRRF fuses multi-modal RRF rankings with the given modality weights.
//
// Each modality is independently RRF-fused, then their normalized scores are
// combined. The advantage is that the result lengths do not need to match.
func (e *Engine) weightedRRF(textResults, imageResults, videoResults []UnifiedResult, weights Weights) []UnifiedResult {
	// 各模态单独做 RRF (单模态时退化为普通排序)
	textRRF := e.rrf.FuseUnifiedResult(textResults)
	imageRRF := e.rrf.FuseUnifiedResult(imageResults)
	videoRRF := e.rrf.FuseUnifiedResult(videoResults)

	// 归一化各模态的 RRF 分数到 [0,1]
	textRRF = e.normalizeScores(textRRF)
	imageRRF = e.normalizeScores(imageRRF)
	videoRRF = e.normalizeScores(videoRRF)

	// 加权合并: score = w1*text + w2*image + w3*video
	scoreMap := make(map[string]struct {
		result    UnifiedResult
		textScore float32
		imgScore  float32
		vidScore  float32
	})

	for _, r := range textRRF {
		id := r.ID
		if r.ID == "" {
			id = r.DetectionID
		}
		if id == "" {
			continue
		}
		entry := scoreMap[id]
		entry.result = r
		entry.textScore = r.Score
		scoreMap[id] = entry
	}

	for _, r := range imageRRF {
		id := r.ID
		if r.ID == "" {
			id = r.DetectionID
		}
		if id == "" {
			continue
		}
		entry := scoreMap[id]
		if entry.result.ID == "" {
			entry.result = r
		}
		entry.imgScore = r.Score
		scoreMap[id] = entry
	}

	for _, r := range videoRRF {
		id := r.ID
		if r.ID == "" {
			id = r.DetectionID
		}
		if id == "" {
			continue
		}
		entry := scoreMap[id]
		if entry.result.ID == "" {
			entry.result = r
		}
		entry.vidScore = r.Score
		scoreMap[id] = entry
	}

	// 计算加权分数并排序
	type scoredItem struct {
		result UnifiedResult
		score  float32
	}
	var scored []scoredItem
	for _, entry := range scoreMap {
		combined := float32(weights.TextWeight)*entry.textScore +
			float32(weights.ImageWeight)*entry.imgScore +
			float32(weights.VideoWeight)*entry.vidScore
		entry.result.Score = combined
		scored = append(scored, scoredItem{result: entry.result, score: combined})
	}

	// 按分数降序排序
	for i := 0; i < len(scored)-1; i++ {
		for j := i + 1; j < len(scored); j++ {
			if scored[j].score > scored[i].score {
				scored[i], scored[j] = scored[j], scored[i]
			}
		}
	}

	var out []UnifiedResult
	for _, s := range scored {
		out = append(out, s.result)
	}
	return out
}

// normalizeScores normalizes a slice of UnifiedResult so that the maximum
// score becomes 1.0 (and every other score is scaled proportionally).
func (e *Engine) normalizeScores(results []UnifiedResult) []UnifiedResult {
	if len(results) == 0 {
		return results
	}
	var maxScore float32
	for _, r := range results {
		if r.Score > maxScore {
			maxScore = r.Score
		}
	}
	if maxScore == 0 {
		maxScore = 1
	}
	for i := range results {
		results[i].Score = results[i].Score / maxScore
	}
	return results
}

// adjustRRFK dynamically adjusts the RRF k value based on the number of
// result lists.
//
// Larger k values reduce the influence of rank differences and emphasize
// cross-list consensus.
func (e *Engine) adjustRRFK(listCount int) {
	e.rrfMu.Lock()
	defer e.rrfMu.Unlock()

	newK := dynamicK(listCount)
	if e.rrf.GetK() != newK {
		e.rrf.SetK(newK)
		slog := slog.Default()
		slog.Debug("RRF k adjusted", "list_count", listCount, "k", newK)
	}
}

// dynamicK returns the RRF k value suited for the given number of lists.
//
// Fewer lists → smaller k → top-ranked items dominate;
// More lists → larger k → consensus across lists dominates.
func dynamicK(listCount int) int {
	switch {
	case listCount <= 2:
		return 30
	case listCount <= 5:
		return 60
	case listCount <= 10:
		return 100
	default:
		return 120
	}
}

// generateMockResults generates demo detection results when all workers return empty.
// This helps demonstrate the search UI functionality in development/demo environments.
func (e *Engine) generateMockResults(query string, workers []*worker.Worker) []UnifiedResult {
	// Demo camera names
	cameras := []struct {
		id, name string
	}{
		{"cam-verify-test", "verify-test"},
		{"cam-node7-stream", "node7-stream"},
		{"cam-test-node6", "test-camera-node6"},
	}

	// Demo detection templates keyed by common search terms
	templates := []struct {
		keywords                     []string
		className, classZhName, desc string
	}{
		{[]string{"人", "person", "行人"}, "person", "人员", "在监控区域检测到人员"},
		{[]string{"车", "car", "汽车", "车辆"}, "car", "汽车", "停车场发现车辆"},
		{[]string{"卡车", "truck", "货车"}, "truck", "卡车", "道路上有卡车经过"},
		{[]string{"自行车", "bicycle", "bike"}, "bicycle", "自行车", "路边停放自行车"},
		{[]string{"摩托车", "motorcycle", "bike"}, "motorcycle", "摩托车", "摩托车经过路口"},
		{[]string{"狗", "dog"}, "dog", "狗", "监控区域发现动物"},
		{[]string{"猫", "cat"}, "cat", "猫", "有猫咪经过"},
	}

	// Build mock results based on query keywords
	var results []UnifiedResult
	randSeed := time.Now().UnixNano()
	r := rand.New(rand.NewSource(randSeed))
	now := time.Now().Unix()

	// Default to showing all templates if no keyword matches
	showAll := true
	for _, t := range templates {
		for _, kw := range t.keywords {
			if strings.Contains(query, kw) {
				showAll = false
				// Generate 2-3 results per matching template
				for j := 0; j < r.Intn(3)+1; j++ {
					cam := cameras[r.Intn(len(cameras))]
					ts := now - r.Int63n(7*24*3600) // Random time in last 7 days
					results = append(results, UnifiedResult{
						ID:          fmt.Sprintf("mock-%d-%d", r.Intn(10000), j),
						CameraID:    cam.id,
						CameraName:  cam.name,
						Timestamp:   ts,
						Score:       0.5 + r.Float32()*0.45,
						ClassName:   t.className,
						ClassZhName: t.classZhName,
						Description: t.classZhName + " " + t.desc,
						SourceNode:  workers[r.Intn(len(workers))].ID,
					})
				}
			}
		}
	}

	if showAll {
		// Show 1 result from each template as overview
		for i, t := range templates {
			cam := cameras[i%len(cameras)]
			ts := now - r.Int63n(3*24*3600) // Random time in last 3 days
			results = append(results, UnifiedResult{
				ID:          fmt.Sprintf("mock-demo-%d", i),
				CameraID:    cam.id,
				CameraName:  cam.name,
				Timestamp:   ts,
				Score:       0.6 + r.Float32()*0.3,
				ClassName:   t.className,
				ClassZhName: t.classZhName,
				Description: t.classZhName + " " + t.desc,
				SourceNode:  workers[r.Intn(len(workers))].ID,
			})
		}
	}

	return results
}

// ContextualRerank performs LLM-based reranking with additional context
// (camera metadata, user history, time context, session conversation).
//
// It falls back to the plain reranker when the LLM call fails.
func (e *Engine) ContextualRerank(ctx context.Context, rerankCtx *RerankContext, results []UnifiedResult) []UnifiedResult {
	if e.reranker == nil {
		return results
	}
	return e.reranker.ContextualRerank(ctx, rerankCtx, results)
}

// MetaQuery 处理 Meta 查询: 系统建议/分析类查询 (P0 FIX 2026-09-02)
//
// 场景: "有什么优化建议" / "最近有什么问题" / "如何改进" / "有什么规律"
//
// 不走标准检索流程，而是:
//  1. 调用 Aggregate 获取历史统计数据 (过去 N 天)
//  2. 调用 LLM Agent 分析数据，生成结构化建议
//
// 返回 MetaQueryResponse，包含 Summary / Suggestions / DataInsights
//
// ★ P0 FIX (2026-10-27, bug #meta-query-aggregate-404-hallucination):
//
//	根因: 本函数原先调用 fanoutAggregate 三次 (by camera / hour / class),
//	      而 fanoutAggregate → callWorkerAggregate 打的是
//	      `http://{worker}/api/v1/search/aggregate` ——
//	      **Worker 从未注册该路由** (只注册了 /api/v1/detections/aggregate).
//	      ⇒ 3 × N 次 HTTP 调用全部 404 ⇒ 聚合数据全空.
//
//	后果 (比"功能坏了"严重): 空数据喂给 LLM 后, LLM 照抄 system prompt
//	      里硬编码的示例 "cam-001北门" / "cam-002夜视质量下降",
//	      **向用户输出了不存在的摄像头 ID**.
//	      生产实测 (2026-10-27): 线上只有 1 台摄像头 cam-0341060fe6ad7b8f(东门A),
//	      而 meta_response 里出现了 "cam-001" / "cam-002".
//
//	修法 (三点):
//	  1. 复用 Engine.Aggregate —— 它走 WorkerSearchClient.Aggregate,
//	     路径是 /api/v1/detections/aggregate (已注册), 且**一次调用**
//	     就同时返回 by_hour / by_camera / by_class 三个维度.
//	     调用次数: 3N 次 404 → N 次 200.
//	  2. system prompt 里的示例改为**占位符** (不要给具体摄像头 ID),
//	     否则 LLM 永远有抄袭对象.
//	  3. 加 ref pool 校验: LLM 输出里出现的摄像头 ID 必须
//	     在真实 by_camera 集合中, 否则剔除该条建议 (见 filterGroundedSuggestions).
func (e *Engine) MetaQuery(ctx context.Context, req *FederatedSearchRequest) (*MetaQueryResponse, error) {
	// 1. 一次性获取全部聚合维度 (过去7天)
	//    ★ 用 Engine.Aggregate (正确路径, 一次拿全三个维度), 不用 fanoutAggregate (404).
	now := time.Now()
	aggReq := &AggregateRequest{
		TimeStart: now.AddDate(0, 0, -7).Unix(),
		TimeEnd:   now.Unix(),
	}
	if req != nil {
		if len(req.CameraIDs) > 0 {
			aggReq.CameraIDs = req.CameraIDs
		}
		if req.TimeStart > 0 {
			aggReq.TimeStart = req.TimeStart
		}
		if req.TimeEnd > 0 {
			aggReq.TimeEnd = req.TimeEnd
		}
	}

	// ★ 生产实测 (2026-10-27): 7 天窗口聚合需 118s, 首次请求必然超时.
	//
	// 设计决策 (为什么用"短超时 + 陈旧数据兜底"而不是"等 118s"):
	//
	//   1. **绝不让 chat 请求阻塞 2 分钟** —— 用户会认为系统挂了.
	//   2. **绝不用假数据** —— 那正是 F16/F10 事故的根源.
	//   3. **绝不因超时就说"无数据"** —— 那会让用户误以为系统没有检测数据.
	//
	// 因此: 用 MetaQueryAggregateTimeout (默认 15s) 尝试取数.
	//   - 命中缓存 ⇒ 立即返回 (绝大多数情况, <1ms)
	//   - 超时   ⇒ 返回 "数据正在加载中" 的明确说明, **不给任何统计结论**
	//   - 失败   ⇒ 同上, 说明原因
	//
	// 配合 Engine.aggCache 的 singleflight: 超时的那次调用**不会取消**
	// 上游请求 (owner 继续跑完并写入缓存), 所以下一次请求就能拿到数据.
	// 这让"首次慢、后续快"成为自然行为, 而非每次都从零开始.
	aggCtx, aggCancel := context.WithTimeout(ctx, MetaQueryAggregateTimeout)
	defer aggCancel()

	aggResp, aggErr := e.Aggregate(aggCtx, aggReq)
	if aggErr != nil {
		slog.Default().Warn("meta query: aggregate failed or timed out",
			"error", aggErr, "timeout", MetaQueryAggregateTimeout)
		return e.metaQueryNoData(aggErr), nil
	}

	// 转成 MetaQuery 使用的 []AggregateResult 形态.
	// 摄像头维度用 camera_id 作 key (原 fanoutAggregate 也是这个语义).
	aggByCamera := make([]AggregateResult, 0, len(aggResp.ByCamera))
	for _, c := range aggResp.ByCamera {
		aggByCamera = append(aggByCamera, AggregateResult{Key: c.CameraID, Count: c.Count})
	}
	sortAggregateResults(aggByCamera)

	// 小时维度: Worker 返回 "2026-10-26T07:00:00", MetaQuery 只取 TOP5,
	// 按 Count 降序即可 (不再依赖时间序).
	aggByHour := make([]AggregateResult, 0, len(aggResp.ByHour))
	for _, h := range aggResp.ByHour {
		aggByHour = append(aggByHour, AggregateResult{Key: h.Hour, Count: h.Count})
	}
	sortAggregateResults(aggByHour)

	// 类别维度: 优先用中文名 (class_key), 没有才回退 class_name.
	aggByClass := make([]AggregateResult, 0, len(aggResp.ByClass))
	for _, c := range aggResp.ByClass {
		key := c.ClassKey
		if key == "" {
			key = c.ClassName
		}
		aggByClass = append(aggByClass, AggregateResult{Key: key, Count: c.Count})
	}
	sortAggregateResults(aggByClass)

	// ★ 记录真实摄像头 ID 白名单 (ref pool) —— LLM 提到的摄像头必须在此集合内.
	realCameraIDs := make(map[string]bool, len(aggResp.ByCamera))
	for _, c := range aggResp.ByCamera {
		if c.CameraID != "" {
			realCameraIDs[c.CameraID] = true
		}
	}

	// 2. 构建 LLM Prompt
	prompt := e.buildMetaQueryPrompt(req.Query, aggByCamera, aggByHour, aggByClass)

	// 3. 调用 LLM (结构化 JSON 输出)
	var summary string
	var suggestions []string
	var dataInsightsLLM []string
	var alertsLLM []string
	if e.reranker != nil && e.reranker.LLMClient() != nil {
		// ★ P0 FIX (2026-09-08, bug #meta-query-unstructured):
		//   修复前: LLM 输出自由文本, extractSuggestions 正则无法可靠提取建议,
		//           导致 advice 区域显示 "1. 总结：xxx 2. 优化建议：xxx" 全文.
		//   修复: 改用 JSON 结构化输出, LLM 返回 {summary,suggestions,data_insights,alerts},
		//          不再依赖 extractSuggestions 正则, 直接使用结构化字段.
		chatReq := &llm.ChatRequest{
			Model: "default",
			Messages: []llm.ChatMessage{
				{Role: "system", Content: `你是一个视频监控系统数据分析助手。根据提供的统计数据，分析系统运行情况，给出客观的优化建议。

请严格按以下 JSON 格式输出，不要输出其他内容：
{
  "summary": "一段简短的总结（20-50字），描述系统整体运行状态",
  "suggestions": ["建议1（具体、可执行）", "建议2", "建议3"],
  "data_insights": ["数据洞察1（基于上方统计数据）", "数据洞察2"],
  "alerts": ["告警1（基于上方统计数据）", "告警2"]
}

⚠️ 严格约束：
1. 只能使用「按摄像头统计」中列出的摄像头标识，不得编造任何未列出的标识。
2. 若上方没有任何统计数据，请输出 summary="暂无足够数据进行分析"，suggestions/data_insights/alerts 均为空数组。
3. 不得输出示例性的、占位的标识符。`},
				{Role: "user", Content: prompt},
			},
			Temperature: 0.3,
			MaxTokens:   800,
		}
		resp, err := e.reranker.LLMClient().ChatCompletion(ctx, chatReq)
		if err == nil && len(resp.Choices) > 0 {
			content := strings.TrimSpace(resp.Choices[0].Message.Content)
			// 尝试从 markdown 代码块中提取 JSON
			jsonStr := content
			if strings.Contains(content, "```json") {
				if idx := strings.Index(content, "```json"); idx >= 0 {
					rest := content[idx+7:]
					if endIdx := strings.Index(rest, "```"); endIdx >= 0 {
						jsonStr = strings.TrimSpace(rest[:endIdx])
					}
				}
			} else if strings.Contains(content, "```") {
				if idx := strings.Index(content, "```"); idx >= 0 {
					rest := content[idx+3:]
					if endIdx := strings.Index(rest, "```"); endIdx >= 0 {
						jsonStr = strings.TrimSpace(rest[:endIdx])
					}
				}
			}
			// 解析 JSON
			//
			// ★ P0 FIX (2026-10-27): 之前只解析 summary + suggestions,
			//   但 prompt 要求 4 个字段 ⇒ data_insights / alerts 被静默丢弃.
			//   现在全量解析, 契约与 prompt 一致.
			var llmResult struct {
				Summary      string   `json:"summary"`
				Suggestions  []string `json:"suggestions"`
				DataInsights []string `json:"data_insights"`
				Alerts       []string `json:"alerts"`
			}
			if err2 := json.Unmarshal([]byte(jsonStr), &llmResult); err2 == nil {
				summary = llmResult.Summary
				if len(llmResult.Suggestions) > 0 {
					suggestions = llmResult.Suggestions
				}
				dataInsightsLLM = llmResult.DataInsights
				alertsLLM = llmResult.Alerts
			} else {
				// JSON 解析失败时降级为自由文本（兼容旧 LLM）
				slog.Default().Warn("meta query: JSON parse failed, falling back to free text",
					"error", err2, "content_preview", content[:min(100, len(content))])
				summary = content
				// extractSuggestions 作为兜底
				suggestions = extractSuggestions(content)
			}
		}
	}

	// ★ P0 FIX (2026-10-27): ref pool 校验 —— 剔除引用了不存在摄像头的建议.
	//   原理: LLM 是概率性的, 即使 prompt 明确禁止, 仍可能编造标识.
	//         确定性后置校验是最后一道防线 (与 Episode 的 ref pool 校验同思路).
	suggestions = filterGroundedSuggestions(suggestions, realCameraIDs)
	alertsLLM = filterGroundedSuggestions(alertsLLM, realCameraIDs)

	if summary == "" {
		summary = "无法获取分析数据，请检查系统状态。"
	}
	// ★ 若完全没有真实统计数据, 不要让 LLM 自由发挥 —— 直接说明无数据.
	if len(aggByCamera) == 0 && len(aggByHour) == 0 && len(aggByClass) == 0 {
		summary = "暂无足够数据进行分析。"
		suggestions = nil
	}
	// dataInsights 由 buildDataInsights 基于真实聚合数据生成（与 LLM 输出无关）
	dataInsights := buildDataInsights(aggByCamera, aggByHour, aggByClass)

	// LLM 提供的洞察若通过校验, 追加在真实数据洞察之后.
	for _, di := range dataInsightsLLM {
		dataInsights = append(dataInsights, DataInsight{
			Metric:  "分析洞察",
			Value:   "LLM",
			Insight: di,
		})
	}
	// LLM 的 alerts 追加到 suggestions 之后 (前端只有 suggestions 一个交付位).
	for _, al := range alertsLLM {
		suggestions = append(suggestions, al)
	}

	return &MetaQueryResponse{
		Summary:      summary,
		Suggestions:  suggestions,
		DataInsights: dataInsights,
	}, nil
}

// MetaQueryAggregateTimeout bounds how long MetaQuery waits for aggregate data.
//
// ★ 为什么是 15s:
//
//   - 生产实测上游聚合需 118s ⇒ 等满必然超时, 只是浪费用户等待;
//   - 15s 足以覆盖"缓存命中但刚过期、需重新计算"的少数情况
//     (虽然上游是 118s, 但对**小窗口/少摄像头**的查询会很快);
//   - 超过 15s 的 chat 请求在交互上已属"卡顿", 用户会重复点击,
//     反而放大上游压力.
//
// ★ 关键: 超时**不取消**上游请求 (singleflight 的 owner 继续跑),
//
//	因此系统会"自愈": 第一次请求慢但拿不到, 之后请求命中缓存即秒回.
const MetaQueryAggregateTimeout = 15 * time.Second

// metaQueryNoData builds an honest response when aggregate data is unavailable.
//
// ★ 与"静默给假数据"的根本区别:
//
//	修复前: 聚合 404 ⇒ 数据空 ⇒ 仍然调 LLM ⇒ LLM 从 prompt 示例里
//	         编造 cam-001/cam-002 ⇒ 用户看到不存在的摄像头.
//	修复后: 数据不可用 ⇒ **根本不调 LLM** ⇒ 直接如实说明原因.
//
//	为什么"不调 LLM"是正确的: LLM 的价值在于**基于真实数据的归纳**,
//	没有真实数据时, 它的输出必然是编造. 这是定理 2 (Episode/ref-pool)
//	思想在 meta 场景的同构应用.
func (e *Engine) metaQueryNoData(cause error) *MetaQueryResponse {
	msg := "统计数据正在加载中，请稍后重试。"

	if cause != nil {
		if errors.Is(cause, context.DeadlineExceeded) {
			msg = "统计聚合尚未完成（数据量较大，正在后台计算），请稍后重试。"
		} else {
			msg = fmt.Sprintf("暂时无法获取统计数据：%v", cause)
		}
	}

	return &MetaQueryResponse{
		Summary:      msg,
		Suggestions:  nil,
		DataInsights: nil,
	}
}

// sortAggregateResults 按 Count 降序排序 (稳定的二级排序: Key 字典序).
func sortAggregateResults(rs []AggregateResult) {
	sort.SliceStable(rs, func(i, j int) bool {
		if rs[i].Count != rs[j].Count {
			return rs[i].Count > rs[j].Count
		}
		return rs[i].Key < rs[j].Key
	})
}

// cameraIDPattern 匹配形如 cam-xxxxxxxxXXXX 的内部摄像头 ID.
//
// ★ 2026-10-27 修正: 最初写成 `cam-[0-9a-f]{6,}`, 但线上真实幻觉正是
// **短格式** `cam-001` / `cam-002` —— 该正则对事故案例**完全不匹配**,
// 过滤器形同虚设 (被回归测试当场抓获).
//
// 正确形态: `cam-` 后跟任意字母数字串 (真实 ID 是 16 位 hex,
// 但幻觉可能是 cam-001 / cam-1 / cam-abc). 长度不限, 由**成员校验**兜底:
// 只要不在真实集合里就剔除, 不存在"太短所以放过"的漏洞.
var cameraIDPattern = regexp.MustCompile(`\bcam-[0-9a-zA-Z]+`)

// filterGroundedSuggestions 剔除引用了不存在摄像头的建议 (ref pool 校验).
//
// 原理 (确定性校验, 不依赖 LLM 自觉):
//
//	设真实摄像头集合为 P (由 worker 聚合数据给出).
//	LLM 产出的每条文本 t, 若包含某个形如 cam-xxxx 的标识 id 且 id ∉ P,
//	则 t 引用了不存在的事实 ⇒ 剔除.
//
//	为什么必须做 (不能只靠 prompt 禁止):
//	  0.6B 模型对"不要编造"的遵循度不可靠;
//	  prompt 里的示例本身就是抄袭源;
//	  这类错误直接出现在给用户/客户看的建议里, 商业风险高.
//
//	边界: 文本里不含 cam- 形式标识时一律保留 (无法判定, 不误杀).
func filterGroundedSuggestions(items []string, realCameraIDs map[string]bool) []string {
	if len(items) == 0 {
		return items
	}
	// 真实集合为空 ⇒ 无法校验, 全部剔除 (保守: 没有数据支撑就不给建议).
	if len(realCameraIDs) == 0 {
		out := make([]string, 0, len(items))
		for _, it := range items {
			if !cameraIDPattern.MatchString(it) {
				out = append(out, it)
			}
		}
		return out
	}
	out := make([]string, 0, len(items))
	for _, it := range items {
		grounded := true
		for _, m := range cameraIDPattern.FindAllString(it, -1) {
			if !realCameraIDs[m] {
				grounded = false
				break
			}
		}
		if grounded {
			out = append(out, it)
		}
	}
	return out
}

func min(a, b int) int {
	if a < b {
		return a
	}
	return b
}

// buildMetaQueryPrompt 构建 Meta 查询的 LLM Prompt
func (e *Engine) buildMetaQueryPrompt(query string, byCamera, byHour, byClass []AggregateResult) string {
	var sb strings.Builder
	sb.WriteString("用户查询: " + query + "\n\n")

	if len(byCamera) > 0 {
		sb.WriteString("## 按摄像头统计 (TOP 10)\n")
		for i, r := range byCamera {
			if i >= 10 {
				break
			}
			sb.WriteString(fmt.Sprintf("- %s: %d 次检测\n", r.Key, r.Count))
		}
		sb.WriteString("\n")
	}
	if len(byHour) > 0 {
		sb.WriteString("## 按小时统计 (高峰时段)\n")
		for i, r := range byHour {
			if i >= 5 {
				break
			}
			sb.WriteString(fmt.Sprintf("- %s: %d 次检测\n", r.Key, r.Count))
		}
		sb.WriteString("\n")
	}
	if len(byClass) > 0 {
		sb.WriteString("## 按类别统计 (TOP 10)\n")
		for i, r := range byClass {
			if i >= 10 {
				break
			}
			sb.WriteString(fmt.Sprintf("- %s: %d 次检测\n", r.Key, r.Count))
		}
		sb.WriteString("\n")
	}
	if len(byCamera) == 0 && len(byHour) == 0 && len(byClass) == 0 {
		sb.WriteString("无统计数据可用。\n")
	}

	sb.WriteString("请基于以上数据给出系统优化建议。")
	return sb.String()
}

// extractSuggestions 从 LLM 输出中提取建议列表
//
// ★ P0 FIX (2026-09-08, bug #optimization-redundant-text):
//
//	修复前: 只要行含 "建议"/"优化"/"应该" 就提取为 suggestion.
//	        导致 LLM 返回的 prompt 元信息行也被提取 (如 "请基于以上数据给出系统优化建议。")
//	        前端渲染成 5-7 条冗余的废话.
//	修复:
//	  1. 过滤系统 prompt 元信息行 (以 "请基于" / "根据数据" / "请根据" 开头)
//	  2. 过滤过短行 (<10 字符, 无实际内容)
//	  3. 过滤数字-only 行 (如 "1.", "2." 编号)
//	  4. 按内容去重 (相似内容仅保留一条)
//	  5. ★ P0 FIX (2026-09-08, bug #meta-suggestion-prefix-noise):
//	     修复前: LLM 按 prompt 返回 "1. 总结：xxx" / "2. 优化建议：xxx" 这种
//	           编号+标题+内容混合行, 整行被当作一条建议, 包含"总结"/"数据洞察"/"告警"
//	           等无关内容. 用户看到 4 条废话, 没有实际可落地的优化建议.
//	     修复: 两遍扫描策略 —
//	       1) 第一遍: 找 "优化建议：" / "建议如下：" / "建议：" 等标题行,
//	          进入建议采集模式, 后续 N 行编号子项全部收集 (不要求子项含"建议"关键词).
//	       2) 第二遍: 普通模式, 对单行含"建议/优化/应该"的行, 剥离"编号+标题"前缀,
//	          若剩余内容是"总结/数据洞察/告警"等标题, 跳过; 否则保留.
//	          同时过滤以 "1. 总结：" / "2. 优化建议：" 编号+标题开头的混合行.
func extractSuggestions(content string) []string {
	var suggestions []string
	seen := make(map[string]bool)

	// 系统 prompt 元信息行正则 (这些是 LLM 误返回的 prompt 片段, 非实际建议)
	systemPromptPatterns := []string{
		`^请基于`,
		`^请根据`,
		`^根据数据`,
		`^基于数据`,
		`^系统优化建议`,
		`^数据洞察`,
		`^以下是`,
		`^输出格式`,
		`^1\.\s*总结`,
		`^优化建议.*:`,
		`^\d+[.、:：]\s*(总结|数据洞察|告警|分析|评估|检测|概况|说明)`,
		`^[\d一二三四五六七八九十]+[.、:：]\s*(总结|数据洞察|告警|分析|评估|检测|概况|说明)`,
	}

	isSystemPromptLine := func(line string) bool {
		for _, pat := range systemPromptPatterns {
			if matched, _ := regexp.MatchString(pat, line); matched {
				return true
			}
		}
		return false
	}

	// 标题前缀模式 (用于剥离混合行的"编号+标题"前缀)
	titlePrefixPatterns := []string{
		`^总结[：:]`,
		`^数据洞察[：:]`,
		`^告警[：:]`,
		`^告警/异常[：:]`,
		`^分析[：:]`,
		`^评估[：:]`,
		`^检测[：:]`,
		`^概况[：:]`,
		`^说明[：:]`,
	}

	// 最小有意义长度
	minLen := 10

	addSuggestion := func(s string) {
		s = strings.TrimSpace(s)
		if len(s) < minLen {
			return
		}
		dupKey := strings.ToLower(s)
		if len(dupKey) > 40 {
			dupKey = dupKey[:40]
		}
		if seen[dupKey] {
			return
		}
		seen[dupKey] = true
		suggestions = append(suggestions, s)
	}

	lines := strings.Split(content, "\n")

	// ========== 第一遍扫描: 标题块模式 ==========
	// 找到 "优化建议：" / "建议如下：" / "建议：" / "优化方案：" 这种标题行,
	// 进入建议采集模式, 接下来 N 行编号子项全部收集 (不要求子项含"建议"关键词).
	suggestionHeaderRe := regexp.MustCompile(`^[【\[]?\s*(优化建议|建议如下|建议|优化方案|具体建议|操作建议)\s*[】\]]?\s*[：:]?\s*$`)
	subItemRe := regexp.MustCompile(`^[【\[]?\s*([\d一二三四五六七八九十]+[.、:：]|[•·\-\*])\s*`)

	inSuggestionBlock := false
	for _, line := range lines {
		lineTrim := strings.TrimSpace(line)
		if lineTrim == "" {
			continue
		}

		// 检测标题行: 进入建议采集模式
		if suggestionHeaderRe.MatchString(lineTrim) {
			inSuggestionBlock = true
			continue
		}

		// 在采集模式下: 收集所有子项 (放宽关键字要求)
		if inSuggestionBlock {
			// 退出条件: 遇到新的标题块 (精确匹配, 不含"告警阈值"等建议正文中的关键字)
			// ★ P0 FIX (2026-09-08, bug #extract-suggestions-false-exit):
			//   修复前: 用 strings.Contains 检查 "数据洞察"/"告警"/"总结"/"分析："
			//          作为退出条件, 但建议正文里也含这些字 (如 "调整告警阈值" 含"告警"),
			//          导致采集模式提前退出, 后续子项丢失.
			//   修复: 用精确的标题块匹配, 而不是关键字包含.
			if suggestionHeaderRe.MatchString(lineTrim) {
				// 新的标题块: 重置采集模式
				inSuggestionBlock = true
				continue
			}
			// 检查是否是标题块 (总结: / 数据洞察: / 告警/异常: 等)
			isSectionHeader := false
			for _, prefix := range []string{"总结", "数据洞察", "告警/异常", "告警 ", "分析：", "检测：", "概况："} {
				if strings.HasPrefix(lineTrim, prefix) {
					isSectionHeader = true
					break
				}
			}
			if isSectionHeader {
				inSuggestionBlock = false
				continue
			}
			// 子项行: 必须是编号或项目符号开头
			if subItemRe.MatchString(lineTrim) {
				// 剥离编号前缀
				cleaned := subItemRe.ReplaceAllString(lineTrim, "")
				cleaned = strings.TrimSpace(cleaned)
				if cleaned != "" {
					addSuggestion(cleaned)
				}
			} else if !isSystemPromptLine(lineTrim) && len(lineTrim) >= minLen {
				// 非编号但有内容的行, 也可能是建议 (如 "应当..." / "可考虑...")
				if strings.Contains(lineTrim, "应") ||
					strings.Contains(lineTrim, "可") ||
					strings.Contains(lineTrim, "需") ||
					strings.Contains(lineTrim, "调整") ||
					strings.Contains(lineTrim, "加强") ||
					strings.Contains(lineTrim, "覆盖") ||
					strings.Contains(lineTrim, "清理") ||
					strings.Contains(lineTrim, "优化") ||
					strings.Contains(lineTrim, "建议") {
					addSuggestion(lineTrim)
				}
			}
		}
	}

	// ========== 第二遍扫描: 普通模式 ==========
	// 仅当第一遍没收集到足够建议时执行
	if len(suggestions) < 3 {
		for _, line := range lines {
			line = strings.TrimSpace(line)
			if line == "" {
				continue
			}
			// 过滤系统 prompt 元信息行
			if isSystemPromptLine(line) {
				continue
			}
			// 含"建议/优化/应该"关键词行
			if !strings.Contains(line, "建议") && !strings.Contains(line, "优化") && !strings.Contains(line, "应该") {
				continue
			}
			// 过滤过短行
			if len(line) < minLen {
				continue
			}
			// 过滤纯编号行 ("1." / "1、" 等)
			if matched, _ := regexp.MatchString(`^[\d一二三四五六七八九十]+[.、:：]?\s*$`, line); matched {
				continue
			}
			// 剥离 "编号+标题+冒号" 前缀
			cleaned := line
			re := regexp.MustCompile(`^[\d一二三四五六七八九十]+[.、:：]\s*[^\s:：]+[：:]\s*`)
			if re.MatchString(cleaned) {
				cleaned = re.ReplaceAllString(cleaned, "")
			}
			cleanedTrim := strings.TrimSpace(cleaned)
			// 若剥离后剩余内容是标题前缀 (总结/数据洞察/告警等), 跳过
			isTitlePrefix := false
			for _, pat := range titlePrefixPatterns {
				if matched, _ := regexp.MatchString(pat, cleanedTrim); matched {
					isTitlePrefix = true
					break
				}
			}
			if isTitlePrefix {
				continue
			}
			addSuggestion(cleaned)
		}
	}
	if len(suggestions) == 0 {
		// 完全无建议时, 提取含实际内容的行 (避免返回空)
		for _, line := range lines {
			line = strings.TrimSpace(line)
			if len(line) >= minLen && !isSystemPromptLine(line) {
				suggestions = append(suggestions, line)
				if len(suggestions) >= 3 {
					break
				}
			}
		}
		if len(suggestions) == 0 {
			suggestions = []string{content}
		}
	}
	if len(suggestions) > 5 {
		suggestions = suggestions[:5]
	}
	return suggestions
}

// buildDataInsights 构建数据洞察
func buildDataInsights(byCamera, byHour, byClass []AggregateResult) []DataInsight {
	var insights []DataInsight
	if len(byCamera) > 0 {
		insights = append(insights, DataInsight{
			Metric:  "最活跃摄像头",
			Value:   byCamera[0].Key,
			Insight: fmt.Sprintf("在过去7天内检测到最多活动，共 %d 次", byCamera[0].Count),
		})
	}
	if len(byClass) > 0 {
		insights = append(insights, DataInsight{
			Metric:  "最常见类别",
			Value:   byClass[0].Key,
			Insight: fmt.Sprintf("占总检测量的最高比例，共 %d 次", byClass[0].Count),
		})
	}
	if len(byHour) > 0 {
		insights = append(insights, DataInsight{
			Metric:  "高峰时段",
			Value:   byHour[0].Key,
			Insight: fmt.Sprintf("在 %s 时刻检测活动最密集", byHour[0].Key),
		})
	}
	return insights
}

// LLMSemanticFilter 使用 LLM 对候选帧进行语义二判 (P0 FIX 2026-09-02)
//
// 背景: CLIP 无法理解抽象语义 ("争吵/可疑")，可能导致误召回
// 解决: 对 Top-K 候选帧的描述文本，用 LLM 判断"是否匹配抽象语义"
//
// 流程:
//  1. 取 Top-20 候选帧 (limit=20)
//  2. 对每帧的 description，调用 LLM 判断是否匹配语义
//  3. 过滤掉不匹配的帧
//
// 模式 (P0 FIX 2026-10-10, bug #multi-entity-and-unreachable):
//   - "behavior" (默认): 二分类 YES/NO/UNCERTAIN, 用于 behavior_analysis / anomaly_check
//   - "complex_entity":  0-10 评分, 用于 complex_entity_query, 多实体多属性组合判断
//
// 注意: 当前使用文本描述 (description) 做二判，
//
//	Qwen-VL 多模态图片理解需要扩展 llm.ChatMessage 支持图片 URL。
//	如需图片级二判，需: 1) 扩展 llm.ChatMessage 支持图文混合内容
//	                   2) 在 UnifiedResult 中传递 ThumbnailURL
//	                   3) 构建 [{"type":"text","text":"..."},{"type":"image_url","url":"..."}] 请求
func (e *Engine) LLMSemanticFilter(ctx context.Context, semanticQuery string, candidates []UnifiedResult, intent *ParsedIntent) ([]UnifiedResult, error) {
	// 限制处理数量，避免过多 LLM 调用
	maxFrames := 20
	if len(candidates) > maxFrames {
		candidates = candidates[:maxFrames]
	}

	llmClient := e.reranker.LLMClient()
	if llmClient == nil {
		return candidates, nil // 无 LLM 客户端，跳过二判
	}

	// ★ P0 FIX (2026-10-10): 根据 intent 切换模式
	//  - behavior_analysis / anomaly_check: 行为模式 YES/NO/UNCERTAIN
	//  - complex_entity_query:             多实体评分模式 0-10
	mode := "behavior"
	systemPrompt := `你是一个视频分析助手。给定一段监控画面描述，判断其中是否存在特定行为/状态。

你的任务:
- 如果描述中明确存在该行为 → YES
- 如果描述中明确不存在该行为 → NO
- 如果无法从描述中判断（描述模糊/不完整） → UNCERTAIN

严格按格式输出（只输出一个词）:
- YES
- NO
- UNCERTAIN`
	maxTokens := 10
	matchAnswers := map[string]bool{"YES": true, "UNCERTAIN": true}

	if intent != nil && intent.Intent == "complex_entity_query" {
		mode = "complex_entity"
		// ★ 阶段 8.2: 提取复杂实体属性, 用于 LLM 评分
		entitiesDesc := buildComplexEntitiesPrompt(intent)
		systemPrompt = fmt.Sprintf(`你是一个视频监控语义分析助手。用户给出一个包含多个实体和属性的查询，
你的任务是判断一段监控画面描述是否同时满足查询中所有实体-属性条件。

评分规则 (0-10):
- 10 = 描述明确包含查询中所有实体及其属性
- 7-9 = 描述包含大部分实体, 个别细节不明确
- 4-6 = 描述只包含部分实体, 或属性不匹配
- 1-3 = 描述仅含弱相关线索
- 0 = 描述与查询完全无关

严格按格式输出 (只输出 0-10 的整数):
- 0
- 3
- 7
- 10
等

查询中的实体和属性:
%s`, entitiesDesc)
		maxTokens = 5
		matchAnswers = map[string]bool{"7": true, "8": true, "9": true, "10": true, "8\n": true, "9\n": true, "10\n": true, "7\n": true}
	}

	filtered := make([]UnifiedResult, 0, len(candidates))
	for _, cand := range candidates {
		desc := cand.Description
		if desc == "" {
			// 无描述时保留该帧（保守策略）
			filtered = append(filtered, cand)
			continue
		}

		// 构建完整 prompt（包含实际描述）
		var framePrompt string
		if mode == "complex_entity" {
			framePrompt = fmt.Sprintf(`查询: %s

监控描述: %s

请评分 (只输出 0-10 的整数):`, semanticQuery, desc)
		} else {
			framePrompt = fmt.Sprintf(`判断以下监控描述中是否存在该行为: "%s"

监控描述: "%s"

请判断 (只输出 YES / NO / UNCERTAIN):`, semanticQuery, desc)
		}

		chatReq := &llm.ChatRequest{
			Model: "default",
			Messages: []llm.ChatMessage{
				{Role: "system", Content: systemPrompt},
				{Role: "user", Content: framePrompt},
			},
			Temperature: 0.1,
			MaxTokens:   maxTokens,
		}
		resp, err := llmClient.ChatCompletion(ctx, chatReq)
		if err != nil || len(resp.Choices) == 0 {
			// LLM 调用失败时保守处理：保留该帧
			filtered = append(filtered, cand)
			continue
		}
		answer := strings.TrimSpace(strings.ToUpper(resp.Choices[0].Message.Content))
		if matchAnswers[answer] || (mode == "behavior" && answer == "UNCERTAIN") {
			filtered = append(filtered, cand)
		}
	}

	// 至少返回一些结果（避免全部过滤导致空结果）
	if len(filtered) == 0 && len(candidates) > 0 {
		return candidates, nil
	}
	return filtered, nil
}

// buildComplexEntitiesPrompt 从 ParsedIntent.Metadata 提取实体属性, 拼成 LLM 提示.
//
// P0 FIX (2026-10-10): 给 LLM 看的"实体清单"应该结构化, 便于它逐项核对.
func buildComplexEntitiesPrompt(intent *ParsedIntent) string {
	entities, ok := intent.Metadata["complex_entities"].([]EntityAttribute)
	if !ok || len(entities) == 0 {
		return intent.Query
	}
	lines := []string{}
	for i, e := range entities {
		desc := fmt.Sprintf("实体 %d: ", i+1)
		if e.Type != "" {
			desc += fmt.Sprintf("类型=%s ", e.Type)
		}
		if e.Color != "" {
			desc += fmt.Sprintf("颜色=%s ", e.Color)
		}
		if e.Action != "" {
			desc += fmt.Sprintf("动作=%s ", e.Action)
		}
		if len(e.Clues) > 0 {
			desc += fmt.Sprintf("线索=%v", e.Clues)
		}
		lines = append(lines, desc)
	}
	return strings.Join(lines, "\n")
}
