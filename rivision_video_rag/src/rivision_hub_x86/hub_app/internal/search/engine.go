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
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"math/rand"
	"net/http"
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
	registry          *worker.Registry
	intentParser      *IntentParser
	rrf               *RRFFusion
	fanout            *Fanout
	reranker          *LLMReranker
	promptManager     *PromptManager // 提示词管理器
	locationToCameraIDs map[string][]string // location → camera_ids 映射表 (动态加载)
	cameraDAO          interface{ ListByLocation(location string) ([]string, error) } // 相机DAO (可选)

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
func WithCameraDAO(dao interface{ ListByLocation(location string) ([]string, error); ListDistinctLocations() ([]string, error) }) EngineOption {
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
		}
	}

	return nil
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
		// P0 FIX (2026-10-15, bug #search-results-empty-on-fast-queries):
		//   现象: "行人"/"汽车" 实际 Worker 端 2.7-5.4s 即可返回大量结果,
		//         但 Hub 因 total=12s 太短, 一旦 Qdrant 路径 (vision-taskd CLIP) 超时,
		//         cancel() 关闭 parent ctx, 导致并行的 SQLite 路径也收到 context canceled,
		//         allResults=[], 前端看到 "暂无数据".
		//   根因: 8s perWorker 太短, 12s total 也不够:
		//         - hybrid_both 双路: SQLite 5s + Qdrant 30s (CLIP 排队) + retry backoff
		//         - 一旦 12s 触发 cancel, 父 ctx 取消, 正在进行的 SQLite 请求也失败
		//   修复: 延长 timeout, 让 SQLite 路径有足够时间完成 (实测 5s 内可返回).
		//         - perWorker: 8s → 25s (足够 SQLite + 1次 Qdrant 尝试)
		//         - total:     12s → 35s (覆盖一次 vector retry + SQLite 完整)
		fanout:       NewFanout(25*time.Second, 35*time.Second),
		reranker:     reranker,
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
	// ★ P1 FIX (2026-10-10, multi-industry-intent):
	//   把请求的 industry 注入 IntentParser, 让 ParseWithLLM 选对应行业的 intent_prompt.
	//   如果 req.Industry 为空, IntentParser 会用 DefaultIndustry ("security").
	//   注意: IntentParser.industry 是共享字段, 这里用完不 reset,
	//         因为 Search() 本身就是串行调用 IntentParser, 后续请求会覆盖.
	//         如果未来 Search() 改成并发, 需要在 Parse() 前 mu.Lock.
	if req.Industry != "" {
		e.intentParser.SetIndustry(req.Industry)
	}
	intent := e.intentParser.Parse(req.Query)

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
	} else if req.CleanedQuery == "" {
		req.CleanedQuery = intent.CleanedQuery
	}

	// ★ 接入已实现但从未被调用的 PromptManager.GenerateClipText
	// 仅当 UseLLMForClip=true 时调用, 避免对 summary/anomaly 等不必要的 LLM 开销
	if decision.UseLLMForClip && e.promptManager != nil && req.QueryImage == "" {
		// P1 FIX (2026-09-02): 切换行业 (如请求指定 industry)
		// 前端可按业务类型选择 security/healthcare/agriculture/manufacturing/retail,
		// 切换后再调用 GenerateClipText, 让 LLM 走对应行业 prompt_template.
		// 注意: 切换有锁开销, 但 PromptManager.SetCurrentIndustry 内部用 RWMutex,
		//       多次请求间有竞态: A 请求切到 healthcare 后 B 请求切到 security 之前,
		//       A 的 LLM 调用可能拿到 security 模板 (极少发生).
		if req.Industry != "" {
			if err := e.promptManager.SetCurrentIndustry(req.Industry); err != nil {
				slog.Default().Warn("failed to set industry, keep default",
					"industry", req.Industry, "error", err)
			}
		}
		// 仅对文本查询生成 CLIP 描述 (QueryImage 为空的纯图片搜索不需要)
		clipText := e.promptManager.GenerateClipText(intent)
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

	// P4: 填充 CameraName
	for i := range allResults {
		if allResults[i].CameraName == "" {
			allResults[i].CameraName = e.GetCameraName(allResults[i].CameraID)
		}
	}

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
	if !isHybridRoute {
		fanoutNegResults = fanoutResult.NegationResults
		fanoutAggResults = fanoutResult.AggregateResults
		fanoutFailed = fanoutResult.Failed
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
				Results:  []UnifiedResult{},
				Total:    0,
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

	// P4: 填充 CameraName (从缓存获取)
	for i := range merged {
		if merged[i].CameraName == "" {
			merged[i].CameraName = e.GetCameraName(merged[i].CameraID)
		}
	}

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
		Query:       req.TextQuery,
		Type:        "text",
		CameraIDs:   req.CameraIDs,
		TimeStart:   req.TimeStart,
		TimeEnd:     req.TimeEnd,
		Limit:       req.Limit,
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
		keywords []string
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
//  1. 调用 AggregateSearch 获取历史统计数据 (过去 N 天)
//  2. 调用 LLM Agent 分析数据，生成结构化建议
//
// 返回 MetaQueryResponse，包含 Summary / Suggestions / DataInsights
func (e *Engine) MetaQuery(ctx context.Context, req *FederatedSearchRequest) (*MetaQueryResponse, error) {
	// 1. 先获取聚合数据 (过去7天)
	//    按摄像头统计检测数量
	aggByCamera, _, err := e.fanoutAggregate(ctx, req, "camera", 50)
	if err != nil {
		slog.Default().Warn("meta query: aggregate by camera failed", "error", err)
		aggByCamera = nil
	}
	//    按小时统计检测数量
	aggByHour, _, err := e.fanoutAggregate(ctx, req, "hour", 168) // 7天*24小时
	if err != nil {
		slog.Default().Warn("meta query: aggregate by hour failed", "error", err)
		aggByHour = nil
	}
	//    按类名统计
	aggByClass, _, err := e.fanoutAggregate(ctx, req, "class", 20)
	if err != nil {
		slog.Default().Warn("meta query: aggregate by class failed", "error", err)
		aggByClass = nil
	}

	// 2. 构建 LLM Prompt
	prompt := e.buildMetaQueryPrompt(req.Query, aggByCamera, aggByHour, aggByClass)

	// 3. 调用 LLM (结构化 JSON 输出)
	var summary string
	var suggestions []string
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
  "suggestions": ["建议1（具体、可执行，如：建议在cam-001北门区域增加摄像头覆盖）", "建议2", "建议3"],
  "data_insights": ["数据洞察1（如：上午9点是检测高峰）", "数据洞察2"],
  "alerts": ["告警1（如：cam-002夜视质量下降）", "告警2"]
}`},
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
			var llmResult struct {
				Summary     string   `json:"summary"`
				Suggestions []string `json:"suggestions"`
			}
			if err2 := json.Unmarshal([]byte(jsonStr), &llmResult); err2 == nil {
				summary = llmResult.Summary
				if len(llmResult.Suggestions) > 0 {
					suggestions = llmResult.Suggestions
				}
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

	if summary == "" {
		summary = "无法获取分析数据，请检查系统状态。"
	}
	// dataInsights 由 buildDataInsights 基于真实聚合数据生成（与 LLM 输出无关）
	dataInsights := buildDataInsights(aggByCamera, aggByHour, aggByClass)

	return &MetaQueryResponse{
		Summary:      summary,
		Suggestions:  suggestions,
		DataInsights: dataInsights,
	}, nil
}

func min(a, b int) int {
	if a < b {
		return a
	}
	return b
}

// fanoutAggregate 调用所有 Worker 执行聚合查询并合并结果
func (e *Engine) fanoutAggregate(ctx context.Context, req *FederatedSearchRequest, groupBy string, limit int) ([]AggregateResult, int, error) {
	workers := e.registry.ListHealthyWorkers()
	if len(workers) == 0 {
		return nil, 0, fmt.Errorf("no healthy workers")
	}

	// 构建聚合请求 (复用 /aggregate 端点)
	aggReq := &AggregateSearchRequestForWorker{
		GroupBy: groupBy,
		Limit:   limit,
	}
	// 时间范围: 默认过去7天
	now := time.Now()
	sevenDaysAgo := now.AddDate(0, 0, -7)
	aggReq.TimeStart = sevenDaysAgo.Unix()
	aggReq.TimeEnd = now.Unix()
	// 透传 ObjectTypes / CameraIDs / TimeRange
	if req != nil {
		if len(req.ObjectTypes) > 0 {
			aggReq.ClassNames = req.ObjectTypes
		}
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

	var allResults []AggregateResult
	total := 0

	// 并行调用所有 Worker
	type workerAggResult struct {
		results []AggregateResult
		total   int
		err    error
	}
	resultsCh := make(chan workerAggResult, len(workers))
	var wg sync.WaitGroup
	for _, w := range workers {
		wg.Add(1)
		go func(worker *worker.Worker) {
			defer wg.Done()
			result, err := e.callWorkerAggregate(ctx, worker, aggReq)
			resultsCh <- workerAggResult{results: result, total: len(result), err: err}
		}(w)
	}
	go func() {
		wg.Wait()
		close(resultsCh)
	}()

	for r := range resultsCh {
		if r.err == nil {
			allResults = append(allResults, r.results...)
			total += r.total
		}
	}

	// 简单聚合: 按 key 合并 (同类相加)
	merged := mergeAggregateResults(allResults)
	// 排序取 TOP-K
	sort.Slice(merged, func(i, j int) bool {
		return merged[i].Count > merged[j].Count
	})
	if len(merged) > limit {
		merged = merged[:limit]
	}

	return merged, total, nil
}

// callWorkerAggregate 调用单个 Worker 的 /aggregate 端点
func (e *Engine) callWorkerAggregate(ctx context.Context, w *worker.Worker, req *AggregateSearchRequestForWorker) ([]AggregateResult, error) {
	body, err := json.Marshal(req)
	if err != nil {
		return nil, err
	}
	url := fmt.Sprintf("http://%s:%d/api/v1/search/aggregate", w.IP, w.Port)
	httpReq, err := http.NewRequestWithContext(ctx, "POST", url, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	httpReq.Header.Set("Content-Type", "application/json")

	client := &http.Client{Timeout: 10 * time.Second}
	resp, err := client.Do(httpReq)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("worker %s returned %d", w.ID, resp.StatusCode)
	}
	var aggResp struct {
		Results []AggregateResult `json:"results"`
		Total   int             `json:"total"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&aggResp); err != nil {
		return nil, err
	}
	return aggResp.Results, nil
}

// AggregateSearchRequestForWorker 是 Hub→Worker /aggregate 端点的请求格式
type AggregateSearchRequestForWorker struct {
	GroupBy    string   `json:"group_by"`
	TimeStart  int64    `json:"time_start,omitempty"`
	TimeEnd    int64    `json:"time_end,omitempty"`
	ClassNames []string `json:"class_names,omitempty"`
	CameraIDs  []string `json:"camera_ids,omitempty"`
	Limit      int      `json:"limit,omitempty"`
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

// mergeAggregateResults 合并同类聚合结果
func mergeAggregateResults(results []AggregateResult) []AggregateResult {
	if len(results) == 0 {
		return nil
	}
	// 按 Key 分组求和
	merged := make(map[string]int)
	for _, r := range results {
		merged[r.Key] += r.Count
	}
	out := make([]AggregateResult, 0, len(merged))
	for k, v := range merged {
		out = append(out, AggregateResult{Key: k, Count: v})
	}
	return out
}

// extractSuggestions 从 LLM 输出中提取建议列表
//
// ★ P0 FIX (2026-09-08, bug #optimization-redundant-text):
//   修复前: 只要行含 "建议"/"优化"/"应该" 就提取为 suggestion.
//           导致 LLM 返回的 prompt 元信息行也被提取 (如 "请基于以上数据给出系统优化建议。")
//           前端渲染成 5-7 条冗余的废话.
//   修复:
//     1. 过滤系统 prompt 元信息行 (以 "请基于" / "根据数据" / "请根据" 开头)
//     2. 过滤过短行 (<10 字符, 无实际内容)
//     3. 过滤数字-only 行 (如 "1.", "2." 编号)
//     4. 按内容去重 (相似内容仅保留一条)
//     5. ★ P0 FIX (2026-09-08, bug #meta-suggestion-prefix-noise):
//        修复前: LLM 按 prompt 返回 "1. 总结：xxx" / "2. 优化建议：xxx" 这种
//              编号+标题+内容混合行, 整行被当作一条建议, 包含"总结"/"数据洞察"/"告警"
//              等无关内容. 用户看到 4 条废话, 没有实际可落地的优化建议.
//        修复: 两遍扫描策略 —
//          1) 第一遍: 找 "优化建议：" / "建议如下：" / "建议：" 等标题行,
//             进入建议采集模式, 后续 N 行编号子项全部收集 (不要求子项含"建议"关键词).
//          2) 第二遍: 普通模式, 对单行含"建议/优化/应该"的行, 剥离"编号+标题"前缀,
//             若剩余内容是"总结/数据洞察/告警"等标题, 跳过; 否则保留.
//             同时过滤以 "1. 总结：" / "2. 优化建议：" 编号+标题开头的混合行.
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
//  - "behavior" (默认): 二分类 YES/NO/UNCERTAIN, 用于 behavior_analysis / anomaly_check
//  - "complex_entity":  0-10 评分, 用于 complex_entity_query, 多实体多属性组合判断
//
// 注意: 当前使用文本描述 (description) 做二判，
//       Qwen-VL 多模态图片理解需要扩展 llm.ChatMessage 支持图片 URL。
//       如需图片级二判，需: 1) 扩展 llm.ChatMessage 支持图文混合内容
//                          2) 在 UnifiedResult 中传递 ThumbnailURL
//                          3) 构建 [{"type":"text","text":"..."},{"type":"image_url","url":"..."}] 请求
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
