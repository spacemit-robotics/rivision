/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    handlers.go
 * @Brief     :    Provides core HTTP handlers for workers, streams, search, LLM and OWL APIs.
 * @History   :
 *    2026-08-10 注释补全
 *------------------------------------------------------------------------------
 */

package api

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/rivision/rivision_hub/hub_app/internal/conf"
	"github.com/rivision/rivision_hub/hub_app/internal/knowledge/rag"
	"github.com/rivision/rivision_hub/hub_app/internal/safe"
	"github.com/rivision/rivision_hub/hub_app/internal/search"
	"github.com/rivision/rivision_hub/hub_app/internal/storage"
	"github.com/rivision/rivision_hub/hub_app/pkg/buildinfo"
	"github.com/rivision/rivision_hub/hub_app/pkg/llm"
	"github.com/rivision/rivision_hub/hub_app/pkg/worker"
)

// Handlers bundles all major HTTP handlers used by the Hub API.
type Handlers struct {
	cfg       *conf.Config
	registry  *worker.Registry
	llmMgr    llm.LLMManager
	wsHub     *WSHub
	alertDAO  *storage.AlertDAO  // A6 新增: 用于 NodeReportAlert 持久化
	cameraDAO *storage.CameraDAO // P0-FIX: worker 注册后自动分派待处理摄像头
	camH      *CameraHandlers    // P0-FIX: NodeRegister 时自动分派无归属摄像头
	logger    *slog.Logger
	// P2: 联邦搜索引擎 (用于 SearchRAG / SearchQuery / SearchParse)
	searchEngine *search.Engine
	// P2: 搜索统计 (持久化到数据库)
	searchStats      *searchStatsStore
	searchHistoryDAO *storage.SearchHistoryDAO
	// 心跳指标实时推送 WebSocket (每 5 秒一次)
	tracker *NodeStatusTracker
	// P3-B (2026-10-16): proactive_alert 节流字典 (key=level, val=last_sent_unix)
	//   节流: high 30s/critical 0s. 防摄像头故障连推 100 次炸前端.
	proactiveThrottle   map[string]int64
	proactiveThrottleMu sync.Mutex
	// Summarizer generates LLM-enhanced search result summaries (2026-08-12)
	summarizer *search.Summarizer

	// P3: Session history store for multi-turn conversation support
	sessionStore *search.SessionHistoryStore
	// P3-B (2026-10-16): 智能提示 store (PULL 模式 + 状态管理, WS PUSH 由 wsHub 直接做)
	tipsStore *tipsStore

	// ★ RAG pipeline (2026-11-03).
	//
	//	knowledge/rag 包的真正入口. nil 时 /search/rag 回退到
	//	"联邦搜索 + LLM 摘要" 的原有实现 (保持向后兼容).
	ragPipeline *rag.RAGPipeline

	// ★ 报告存储 (2026-11-03).
	//
	//	提供 /reports 端点: 查询与全文检索历史报告.
	//	nil 时 /reports 返回 503.
	reportDAO *storage.ReportDAO

	// ★ 2026-11-04 (bug #episode-zone-always-empty 的上游根因修复):
	//
	//	spatialResolver 把**用户地点词**解析成**权威区域集合**.
	//
	//	★ 为什么它是整条空间链路的关键一跳:
	//
	//	  用户说 "门口" / "东门" / "2 号厂房" —— 这些是**口语**, 不是标识符.
	//	  数据里存的是 zone_id (稳定标识) + zone.name (规范名) + aliases (别名).
	//	  ⇒ 只有持有 zones 表的 Hub 能建立 "口语词 → 区域标识" 的确定映射.
	//
	//	★ 没有这一步会怎样 (即当前生产状态):
	//	  下游只能拿自由文本做 LIKE 猜测:
	//	    - `zone LIKE '%东门%'` 走不了索引 ⇒ 126k 行时 >30s 超时
	//	    - 同名区域无法区分 ("A 园区东门" vs "B 园区东门")
	//	    - 子区域查询漏召回 (问父区域不命中子区域的摄像头)
	//
	//	⇒ 有了它, 下游走 `zone_id IN (...)` 精确过滤, 索引可用, 层级正确.
	//
	//	★ nil 时降级 (零回归面):
	//	  db 不可用时 spatialResolver 为 nil ⇒ 退回纯文本 location 路径.
	spatialResolver *storage.SpatialResolver
}

// SetSpatialResolver 注入空间层级解析器.
//
// ★ 2026-11-04: 用于把用户地点词解析成 zone_id 集合 (精确过滤的前提).
//
// nil 时降级为纯文本 location 匹配 (旧行为, 不报错).
func (h *Handlers) SetSpatialResolver(r *storage.SpatialResolver) {
	h.spatialResolver = r
}

// resolveLocationSpace 把用户地点词解析成区域 ID 集合.
//
// ★ 返回 (zoneIDs, canonicalName):
//
//	zoneIDs      = 命中的区域 ID 集合 (含层级展开后的子孙)
//	canonicalName = 规范地点名 (如 "门口" → "东门") ⇒ 用于 RAG 上下文对齐
//
// ★ 解析失败时返回 (nil, "") —— 调用方应退回文本 location 路径.
func (h *Handlers) resolveLocationSpace(location string) ([]string, string) {
	if h.spatialResolver == nil || strings.TrimSpace(location) == "" {
		return nil, ""
	}
	sp, err := h.spatialResolver.Resolve(location)
	if err != nil || sp == nil || !sp.Matched {
		return nil, ""
	}
	return sp.ZoneIDs, sp.CanonicalName
}

// searchStatsStore P2: 搜索统计 (数据库持久化 + 内存缓存).
type searchStatsStore struct {
	mu               sync.RWMutex
	total            int64
	todayCount       int64
	todayDate        string // "2006-01-02"
	totalLatMs       int64
	queryCount       map[string]int64
	searchHistoryDAO *storage.SearchHistoryDAO
}

// searchHistoryEntry is the in-memory representation of a search history row.
type searchHistoryEntry struct {
	ID        string    `json:"id"`
	Query     string    `json:"query"`
	UserID    string    `json:"user_id"`
	Timestamp time.Time `json:"timestamp"`
	LatencyMs int64     `json:"latency_ms"`
	ResultCnt int       `json:"result_count"`
}

// llmRAGResult 装 RAG handler 里 LLM 调用结果 (2026-09-08).
// 用于在 SearchRAG 内部把 generateAnswer 和 buildLLMSummary 的结果打包送回主 goroutine.
type llmRAGResult struct {
	answer  string
	summary gin.H
}

// newSearchStatsStore creates an in-memory search stats store.
func newSearchStatsStore() *searchStatsStore {
	return &searchStatsStore{
		queryCount: make(map[string]int64),
		todayDate:  time.Now().Format("2006-01-02"),
	}
}

// record updates the in-memory counters for a single search query.
func (s *searchStatsStore) record(query string, latencyMs int64, resultCnt int) {
	s.mu.Lock()
	defer s.mu.Unlock()

	now := time.Now()
	today := now.Format("2006-01-02")
	if today != s.todayDate {
		s.todayCount = 0
		s.todayDate = today
	}

	s.total++
	s.todayCount++
	s.totalLatMs += latencyMs
	s.queryCount[query]++
}

// recordToHistory asynchronously persists a search record to the database.
//
// Errors are intentionally ignored to avoid blocking the main request flow.
func (s *searchStatsStore) recordToHistory(query string, userID string, latencyMs int64, resultCnt int) {
	if s.searchHistoryDAO == nil {
		return
	}
	// ★ panic 护栏 (2026-10-30): 后台落库 panic 不应终止进程.
	safe.GoSimple(slog.Default(), "search.recordHistory", func() {
		entry := &storage.SearchHistory{
			ID:        uuid.New().String(),
			Query:     query,
			UserID:    userID,
			Timestamp: time.Now().Unix(),
			LatencyMs: latencyMs,
			ResultCnt: resultCnt,
		}
		// 忽略错误，避免阻塞主流程
		_ = s.searchHistoryDAO.Create(entry)
	})
}

// getStats returns aggregate stats along with the top queries by frequency.
func (s *searchStatsStore) getStats() (total, today int64, avgLatMs int64, topQueries []string) {
	s.mu.Lock()
	defer s.mu.Unlock()

	total = s.total
	today = s.todayCount
	if total > 0 {
		avgLatMs = s.totalLatMs / total
	}

	// Top 5 queries by frequency
	type queryFreq struct {
		query string
		count int64
	}
	var freqs []queryFreq
	for q, c := range s.queryCount {
		freqs = append(freqs, queryFreq{query: q, count: c})
	}
	sort.Slice(freqs, func(i, j int) bool { return freqs[i].count > freqs[j].count })
	limit := 5
	if len(freqs) < limit {
		limit = len(freqs)
	}
	for i := 0; i < limit; i++ {
		topQueries = append(topQueries, freqs[i].query)
	}
	return
}

// getHistory returns a paginated slice of search history entries.
func (s *searchStatsStore) getHistory(page, pageSize int, userID string) ([]searchHistoryEntry, int) {
	if s.searchHistoryDAO == nil {
		return []searchHistoryEntry{}, 0
	}
	offset := (page - 1) * pageSize
	entries, total, err := s.searchHistoryDAO.List(userID, pageSize, offset)
	if err != nil {
		return []searchHistoryEntry{}, 0
	}
	result := make([]searchHistoryEntry, 0, len(entries))
	for _, e := range entries {
		result = append(result, searchHistoryEntry{
			ID:        e.ID,
			Query:     e.Query,
			UserID:    e.UserID,
			Timestamp: time.Unix(e.Timestamp, 0),
			LatencyMs: e.LatencyMs,
			ResultCnt: e.ResultCnt,
		})
	}
	return result, total
}

// NewHandlers constructs the bundle of core HTTP handlers.
func NewHandlers(cfg *conf.Config, registry *worker.Registry, llmMgr llm.LLMManager, wsHub *WSHub, alertDAO *storage.AlertDAO, cameraDAO *storage.CameraDAO, logger *slog.Logger, searchEngine *search.Engine, searchHistoryDAO *storage.SearchHistoryDAO, tracker *NodeStatusTracker) *Handlers {
	// Create LLM-based summarizer for RAG answers
	var summarizer *search.Summarizer
	if llmMgr != nil && llmMgr.Client() != nil {
		summarizer = search.NewSummarizer(llmMgr.Client())
		logger.Info("LLM summarizer initialized for RAG")
	} else {
		logger.Warn("LLM not available, RAG will use fallback template summarization")
	}

	// P3: Create session history store (1 hour TTL, 20 entries per session)
	sessionStore := search.NewSessionHistoryStore(1*time.Hour, 20)
	logger.Info("session history store initialized for multi-turn RAG")

	// ★ RAG pipeline 接线 (2026-11-03, bug #rag-pipeline-never-wired).
	//
	//	之前 internal/knowledge/rag 是一套**完整的引擎但从未被生产代码调用**
	//	(NewRAGPipeline 的生产调用点 = 0) ⇒ RAG 的检索/重排/Citation 逻辑
	//	从未真正生效, /search/rag 实际只是"联邦搜索 + LLM 摘要".
	//
	//	接线的关键约束 (已逐一核实):
	//	  1. 知识源必须是**真实可检索**的: Hub 侧没有可用的 embedding 后端
	//	     (线上 llama-server 返回 501 "does not support embeddings"),
	//	     所以不能走 VectorRetriever;
	//	     ⇒ 改用 SearchEngineRetriever: 把 Hub 的 search.Engine 适配成
	//	        rag.Retriever, 检索落到 Worker 的 FTS5 + Qdrant + RRF (真实数据).
	//	  2. 分数尺度: Worker RRF 分数约 0.01~0.03, 远低于 RAG 默认
	//	     MinScore=0.5 ⇒ 必须用 ScoreFilterRank, 否则结果被全部过滤,
	//	     RAG 永远返回"没有找到相关参考信息".
	//	  3. LLM: llm.Client 与 llm.Provider 接口不同 ⇒ 用 NewLLMProvider 适配.
	//
	//	任一前置条件缺失 (无 searchEngine / 无 LLM) ⇒ ragPipeline 为 nil,
	//	/search/rag 自动回退到原有的联邦搜索 + 摘要路径 (不破坏现有行为).
	var ragPipeline *rag.RAGPipeline
	if searchEngine != nil && llmMgr != nil && llmMgr.Client() != nil {
		retriever := rag.NewSearchEngineRetriever(searchEngine,
			rag.WithTimeout(60*time.Second),
			// ★ 2026-11-03 (bug #rag-never-sees-episodes):
			//   启用 Episode (事件级知识) 检索与融合.
			//
			//   ★ 为什么生产必须开启:
			//     detection 层的 description 生产实测 1905 万行中仅 29.1 万行非空
			//     (1.53%), 且 RAG 实际召回的结果 description 全为空
			//     ⇒ 只能回退到 DisplayTitle ("东门A - 人") ⇒ LLM 无可推理依据.
			//     Episode 层的 summary 是完整事件陈述 ("人在05:43停留5秒"),
			//     且行为词 (徘徊/停留/门口) 只存在于 Episode 层
			//     (detections.description LIKE '%徘徊%' = 0).
			//   ⇒ Episode 是 RAG 行为问答能力的**唯一数据源**.
			rag.WithEpisodeFusion(rag.DefaultEpisodeFusionConfig()),
		)
		generator := rag.NewLLMGenerator(rag.NewLLMProvider(llmMgr.Client()), "")
		ragCfg := rag.DefaultConfig()
		ragCfg.TopK = 8
		ragCfg.ScoreFilterMode = rag.ScoreFilterRank
		ragPipeline = rag.NewRAGPipeline(ragCfg, retriever, generator, nil, logger)
		logger.Info("RAG pipeline initialized (retriever=search.Engine/Worker FTS5+vector RRF, " +
			"generator=hub_ai LLM, score_filter=rank, episode_fusion=on)")
	} else {
		logger.Warn("RAG pipeline NOT initialized (searchEngine or LLM unavailable); " +
			"/search/rag will use federated-search fallback")
	}

	return &Handlers{
		cfg:          cfg,
		registry:     registry,
		llmMgr:       llmMgr,
		wsHub:        wsHub,
		alertDAO:     alertDAO,
		cameraDAO:    cameraDAO,
		logger:       logger,
		searchEngine: searchEngine,
		searchStats:  newSearchStatsStoreWithDAO(searchHistoryDAO),
		tracker:      tracker,
		summarizer:   summarizer,
		sessionStore: sessionStore,
		ragPipeline:  ragPipeline,
		// P3-B (2026-10-16): 初始化 proactive_alert 节流字典
		proactiveThrottle: make(map[string]int64),
		// P3-B (2026-10-16): tipsStore 占位 (Server.NewServer 末尾注入)
		tipsStore: nil,
	}
}

// SetCameraHandlers injects the CameraHandlers dependency after construction
// (avoids circular dependency between Handlers and CameraHandlers).
func (h *Handlers) SetCameraHandlers(camH *CameraHandlers) {
	h.camH = camH
}

// SetReportDAO 注入报告存储 (由 main.go 在装配时调用).
func (h *Handlers) SetReportDAO(dao *storage.ReportDAO) {
	h.reportDAO = dao
}

// AutoDispatchCameras dispatches all cameras assigned to (or unassigned from) the given worker.
// Called from NodeRegister so that:
//
//	(a) Cameras created before the worker started (NodeID="") get assigned
//	(b) Cameras whose worker just restarted get their streams re-established
//	   (worker loses in-memory stream state on restart, but ReceiveStream is
//	   idempotent at go2rtc level so re-dispatch is safe)
func (h *Handlers) AutoDispatchCameras(ctx context.Context, workerID string) {
	if h.camH == nil || h.cameraDAO == nil {
		h.logger.Debug("AutoDispatchCameras: skipped (dependencies not ready)")
		return
	}
	// BUG FIX: limit=0 returns 0 rows. Use 1000 as a reasonable max.
	cameras, _, err := h.cameraDAO.List("", "", "", 1000, 0)
	if err != nil {
		h.logger.Warn("AutoDispatchCameras: List failed", "error", err.Error())
		return
	}
	dispatched := 0
	for _, cam := range cameras {
		// Dispatch if: (a) not assigned to any worker, OR (b) assigned to this worker
		if cam.NodeID != "" && cam.NodeID != workerID {
			continue
		}
		h.camH.DispatchStreamToWorker(ctx, cam, nil, "", 0, "", "")
		dispatched++
	}
	h.logger.Info("AutoDispatchCameras: done", "worker_id", workerID, "dispatched", dispatched)
}

// newSearchStatsStoreWithDAO creates a stats store backed by the given DAO when available.
func newSearchStatsStoreWithDAO(dao *storage.SearchHistoryDAO) *searchStatsStore {
	s := &searchStatsStore{
		queryCount: make(map[string]int64),
		todayDate:  time.Now().Format("2006-01-02"),
	}
	if dao != nil {
		s.searchHistoryDAO = dao
	}
	return s
}

// Health returns the basic service health snapshot.
// =============================================================================
// P3-B (2026-10-16) 智能提示 (Smart Tip) 通用构造函数
// 客观依据: smart_tip 是通用信息推送通道, 告警是其中一个 type="alert" 输入.
//   未来还会有 type="system" (worker offline) / type="business" (库存告急) 等.
//   统一一个构造函数保证字段一致 (id/user_id/type/level/title/body/payload/...).
// =============================================================================

// SmartTip 是通用"智能提示"结构.
//
// 字段说明:
//   - ID/tip_id: 唯一 ID (前端用做 key + 已读标记)
//   - UserID: 目标用户 (留空 = 广播给所有在线用户; 未来支持 user group)
//   - Type: 提示类型 (alert/system/business/task/collab/learning)
//   - Level: 紧急程度 (critical/high/medium/low/info, 同告警 level)
//   - Title: 简短标题 (< 30 字)
//   - Body: 详细描述 (markdown 支持)
//   - Payload: 类型相关数据 (alert_id/report_id/...)
//   - Source: 触发源 (worker/agent/scheduler/...)
//   - Status: 状态 (unread/read/dismissed/acted), 由后端 init 为 unread
//   - ActionURL: 点击跳转 URL (可选)
//   - ActionQuery: 点击触发 chat query (可选, 与 ActionURL 互斥)
//   - ActionContext: 追加给 LLM 的结构化上下文 (可选, ★ 2026-10-21 新增)
type SmartTip struct {
	ID        string         `json:"id"`
	UserID    string         `json:"user_id"`
	Type      string         `json:"type"`
	Level     string         `json:"level"`
	Title     string         `json:"title"`
	Body      string         `json:"body"`
	Payload   map[string]any `json:"payload"`
	Source    string         `json:"source"`
	Status    string         `json:"status"`
	CreatedAt int64          `json:"created_at"`
	// ★ 2026-10-16 fix: 加 ReadAt / ActedAt, 不再借 CreatedAt.
	//   0 表示未读/未处理; 非 0 为 Unix 秒.
	ReadAt      int64  `json:"read_at,omitempty"`
	ActedAt     int64  `json:"acted_at,omitempty"`
	ActionURL   string `json:"action_url,omitempty"`
	ActionQuery string `json:"action_query,omitempty"`
	// ★ P0 FIX (2026-10-21, bug #llm-cannot-extract-alert-id-from-nl-query):
	//   ActionQuery 是**用户可读**的自然语言 (给 UI 显示), 不是给 LLM 的.
	//   LLM (Qwen3-0.6B, 边缘小模型) 从自然语言里抽 alert_id 极不可靠.
	//   ActionContext 承载**结构化 key=value**, 由前端拼到发给 LLM 的 query 尾部,
	//   用户看不到 (前端用 display_text 渲染), 但 LLM 能稳定 key-value 抽取.
	//   例: "alert_id=alert-abc123, camera_id=cam-0341, alert_type=intrusion"
	//   为空时前端降级用 ActionQuery 原文 (兼容旧 tip / 其它类型 tip).
	ActionContext string `json:"action_context,omitempty"`
}

// buildSmartTipFromAlert 把告警转成 smart_tip.
//
// 客观依据: 告警 → 智能提示是一个"适配器"模式, 不绑死实现.
//
//	未来会加 buildSmartTipFromWorkerStatus / buildSmartTipFromReport / ...
//
// ★ 2026-10-16 fix: 增加 cameraDAO 参数, 在 Payload 中填 camera_name.
//
//	原因: 用户要求显示"东门A"而非编码"cam-0341".
//	链路: alert.CameraID → cameraDAO.Get(id).Name → Payload["camera_name"]
//	容错: 查不到时 camera_name = 空字符串 (不阻塞推送, 后端可补充完善摄像头表).
func buildSmartTipFromAlert(alert *storage.Alert, level string, cameraDAO *storage.CameraDAO) *SmartTip {
	now := time.Now().Unix()
	emoji := "⚠️"
	switch level {
	case "critical":
		emoji = "🚨"
	case "high":
		emoji = "🔶"
	case "medium":
		emoji = "📌"
	}
	cameraName := ""
	if cameraDAO != nil && alert.CameraID != "" {
		if cam, err := cameraDAO.Get(alert.CameraID); err == nil && cam != nil {
			cameraName = cam.Name
		}
	}
	return &SmartTip{
		ID:     "tip_alert_" + alert.ID,
		UserID: "", // 广播给所有在线用户
		Type:   "alert",
		Level:  level,
		Title:  fmt.Sprintf("%s %s 级告警", emoji, level),
		Body:   alert.Title + ": " + alert.Message,
		Payload: map[string]any{
			"alert_id":     alert.ID,
			"camera_id":    alert.CameraID,
			"camera_name":  cameraName, // ★ 2026-10-16 fix: 显示"东门A"而非"cam-0341"
			"alert_level":  alert.Level,
			"alert_type":   alert.Type,
			"snapshot_url": fmt.Sprintf("/api/v1/alerts/%s/thumbnail", alert.ID),
		},
		Source:    "worker:" + alert.NodeID,
		Status:    "unread",
		CreatedAt: now,
		// ★ P0 FIX (2026-10-21): 删除 ActionURL.
		//   原因: 前端 SmartTipInbox.vue 按 action_url 优先判断, 导致 ActionQuery 永远是死代码,
		//   /alerts 路由不存在 → 404.
		//   保留 ActionQuery: 让 tip 触发 chat query → LLM 用 action=analyze 做深度分析.
		ActionURL: "",
		// ActionQuery = **用户可读**的自然语言 (显示在 chat 气泡里).
		//   不塞 alert_id: 自然语言里的 ID 对 Qwen3-0.6B 是噪声, 反而降低抽取准确率.
		ActionQuery: fmt.Sprintf("详细分析这条告警（%s · %s，%s级）",
			cameraName, alert.Type, level),
		// ActionContext = **给 LLM** 的结构化上下文, 前端拼到 query 尾部, 用户不可见.
		//   key=value 形式, 小模型能稳定抽取; 对齐 alert agent 的参数名 (alert_id).
		//
		// ★ 2026-10-26: 改为 buildActionContext 构造 —— 值来自 worker 上报
		//   (外部输入), 必须先净化再注入 prompt. 详见 action_context.go.
		ActionContext: buildActionContext(alert.ID, alert.CameraID, alert.Type, level),
	}
}

func (h *Handlers) Health(c *gin.Context) {
	c.JSON(http.StatusOK, gin.H{
		"status":  "ok",
		"service": "rivision_hub",
		// ★ 2026-11-04 (bug #binary-version-cannot-be-verified):
		//   原来是硬编码的 "2.0.0" ⇒ 与实际构建无关 ⇒ 无法用于部署校验.
		//   改为真实的构建身份.
		"version": buildinfo.Version,
		"build":   buildinfo.Get(),
	})
}

// SystemHealth returns the v1-namespaced health endpoint.
//
// 前端 paths.ts:351 期望 /api/v1/system/health，路由在 server.go 注入。
// 字段对齐前端 SYSTEM_PATHS.health/health-badge 消费：status / version / uptime / workers。
func (h *Handlers) SystemHealth(c *gin.Context) {
	workers := h.registry.ListWorkers()
	healthyCount := 0
	for _, w := range workers {
		// Worker status: online/degraded/offline (不是 "healthy")
		if w.Status == worker.StatusOnline || w.Status == worker.StatusDegraded {
			healthyCount++
		}
	}
	c.JSON(http.StatusOK, gin.H{
		"status":          "ok",
		"service":         "rivision_hub",
		"version":         "2.0.0",
		"workers_total":   len(workers),
		"workers_healthy": healthyCount,
		"llm_available":   h.llmMgr != nil && h.llmMgr.IsHealthy(),
	})
}

// SystemVersion returns build/version info for the v1-namespaced endpoint.
//
// ★ 2026-11-04 (bug #binary-version-cannot-be-verified):
//
//	原来是硬编码 "2.0.0" ⇒ 永远"看起来正常" ⇒ 部署了旧二进制也看不出来.
//	⇒ 改为真实构建身份, 并保留 api_version 字段 (前端可能依赖它).
func (h *Handlers) SystemVersion(c *gin.Context) {
	c.JSON(http.StatusOK, gin.H{
		"version":     buildinfo.Version,
		"api_version": "2.0.0",
		"service":     "rivision_hub",
		"build":       buildinfo.Get(),
	})
}

// MetricsProvider 注入, 在 server.go Setup 阶段赋值.
//
//	用途: DebugMetrics / DebugPreRouterMetrics 复用同一个 Provider, 避免每请求重建.
var sharedMetricsProvider *MetricsProvider

// SetSharedMetricsProvider 由 server.go 调用, 注入 provider.
func SetSharedMetricsProvider(p *MetricsProvider) {
	sharedMetricsProvider = p
}

// DebugMetrics GET /api/v1/debug/metrics
//
// ★ P3-H (2026-10-16) 统一可观测性:
//
//	聚合 PreRouter + Chat + Alerts + SmartTips + Sessions 5 维度.
//	性能: 全 atomic + 单次 DAO 查询, < 5ms.
//	用途: 开发调试 / 健康探查 / 替代 Prometheus (单机部署无需引入 Prom server).
func (h *Handlers) DebugMetrics(c *gin.Context) {
	if sharedMetricsProvider == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "metrics provider not initialized"})
		return
	}
	c.JSON(http.StatusOK, sharedMetricsProvider.Snapshot())
}

// DebugPreRouterMetrics GET /api/v1/debug/pre_router_metrics
//
// ★ P3-H (2026-10-16) PreRouter 维度专属端点.
func (h *Handlers) DebugPreRouterMetrics(c *gin.Context) {
	if sharedMetricsProvider == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "metrics provider not initialized"})
		return
	}
	c.JSON(http.StatusOK, sharedMetricsProvider.Snapshot().PreRouter)
}

// Liveness reports whether the process is alive.
func (h *Handlers) Liveness(c *gin.Context) {
	c.JSON(http.StatusOK, gin.H{"status": "ok"})
}

// Readiness reports whether the Hub is ready to serve traffic.
func (h *Handlers) Readiness(c *gin.Context) {
	c.JSON(http.StatusOK, gin.H{
		"status": "ok",
		"checks": gin.H{
			"worker_registry": "ok",
			"llm":             "ok",
		},
	})
}

// NodeRegister registers a worker with the Hub.
func (h *Handlers) NodeRegister(c *gin.Context) {
	var rawBody []byte
	if body, err := io.ReadAll(c.Request.Body); err == nil {
		rawBody = body
	}

	var req worker.RegisterRequest
	// Must bind from rawBody (already read), not c.Request.Body (already exhausted).
	// Use bytes.NewReader so json.Decoder can parse from our buffered copy.
	if err := json.Unmarshal(rawBody, &req); err != nil {
		h.logger.Warn("worker register failed: bind error",
			"client_ip", c.ClientIP(),
			"error", err.Error(),
			"body_preview", string(truncateBody(rawBody)),
			"body_size", len(rawBody),
			"hint", "if error contains 'EOF': worker http client failed to read response body; "+
				"check network connectivity or hub-app crash during registration; "+
				"if error contains 'unknown field': worker sent CapabilitiesV2 fields Gin cannot bind")
		SendInvalidRequest(c, err)
		return
	}
	if req.ID == "" {
		h.logger.Warn("worker register failed: empty node id",
			"client_ip", c.ClientIP(),
			"body_preview", string(truncateBody(rawBody)))
		SendErrorSimple(c, http.StatusBadRequest, ErrInvalidRequest, "id is required")
		return
	}
	// 协议版本检查（向兼容旧 worker）
	// ★ Worker 协议 v2 (2026-11-06): 接受 "v2".
	//
	//   v2 增加的是**规则程序下发** (/api/v1/rules/program) 与
	//   **规则求值** (/api/v1/rules/eval) 两个端点. 它们是**增量**的:
	//   v1 的所有端点在 v2 worker 上原样存在, v1 的注册请求仍然有效.
	//
	//   所以这里不能把 "v2" 当成不兼容版本拒掉 —— 那会让新 worker
	//   完全无法注册, 而它其实完全能跑 v1 的那套端点.
	//
	//   真正的能力协商在端点级别: Hub 下发程序时, 老 worker 会对
	//   /api/v1/rules/program 返回 404, Hub 把这记为"该边缘不支持",
	//   而不是当成一次失败重试.
	if req.ProtocolVersion != "" && req.ProtocolVersion != "v1" && req.ProtocolVersion != "v2" {
		h.logger.Warn("worker register failed: unsupported protocol",
			"client_ip", c.ClientIP(),
			"node_id", req.ID,
			"protocol_version", req.ProtocolVersion)
		SendErrorSimple(c, http.StatusBadRequest, ErrWorkerVersion,
			"unsupported protocol_version: "+req.ProtocolVersion)
		return
	}
	if err := h.registry.Register(&req); err != nil {
		h.logger.Error("worker register failed: registry error",
			"client_ip", c.ClientIP(),
			"node_id", req.ID,
			"error", err.Error())
		SendInternal(c, err)
		return
	}
	h.logger.Info("worker registered",
		"node_id", req.ID,
		"name", req.Name,
		"ip", req.IP,
		"capabilities", req.Capabilities,
		"capabilities_v2", req.CapabilitiesV2,
		"client_ip", c.ClientIP())

	// P0-FIX: worker 上线时自动分派归属摄像头
	// 场景: (a) 摄像头在 worker 上线前创建 → dispatch 失败过 → 这次补上
	//       (b) worker 重启后内存状态丢失 → 重新建立 go2rtc channel
	// 幂等: DispatchStreamToWorker 内部有 request_id 去重，重复调用无副作用
	//
	// ★ P0-C FIX (2026-11-03, bug #hub-register-timeout-due-to-sync-dispatch):
	//
	//   原实现**同步**调用 AutoDispatchCameras (注释: "同步执行确保 response 前完成").
	//   但 AutoDispatchCameras → DispatchStreamToWorker → SendStreamRequest,
	//   而建流请求的最坏耗时是 worker 的 DeleteStream(35s) + CreateStream(120s) ≈ 155s.
	//   ⇒ register 响应被建流阻塞 ⇒ worker 侧 10s 注册超时 ⇒ "context deadline exceeded".
	//
	//   实测: 14:27:53~14:28:46 worker 连续 6 次注册失败, Hub 日志显示 register
	//   请求 latency 恰好 10s (worker 的超时), 而 worker 从未注册成功.
	//
	//   原理: 注册的语义是"我上线了", 建流的语义是"请开始拉流" —— 两者**不应**有
	//   强耦合的时序依赖. 建流是幂等的、可重试的, 应当异步执行.
	//   而且必须用**独立 context**: 若沿用 c.Request.Context(),
	//   worker 断开后请求 context 被取消, 后台建流会半途而废.
	//
	//   修正: 异步 + 独立 context, 不阻塞 register 响应.
	go func() {
		dispatchCtx, cancel := context.WithTimeout(context.Background(), 300*time.Second)
		defer cancel()
		h.AutoDispatchCameras(dispatchCtx, req.ID)
	}()

	c.JSON(http.StatusOK, worker.RegisterResponse{
		Success:          true,
		NodeID:           req.ID,
		AssignedChannels: []string{},
		Config:           &worker.HubConfig{HeartbeatInterval: 30, StreamTimeout: 60},
	})
}

// truncateBody returns at most the first 200 bytes of the body for logging.
func truncateBody(body []byte) []byte {
	if len(body) > 200 {
		return body[:200]
	}
	return body
}

// NodeHeartbeat refreshes a worker's liveness and returns pending tasks.
func (h *Handlers) NodeHeartbeat(c *gin.Context) {
	var req worker.HeartbeatRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		SendInvalidRequest(c, err)
		return
	}
	if req.NodeID == "" {
		SendErrorSimple(c, http.StatusBadRequest, ErrInvalidRequest, "node_id is required")
		return
	}
	if err := h.registry.Heartbeat(&req); err != nil {
		if err == worker.ErrWorkerNotFound {
			SendErrorSimple(c, http.StatusNotFound, ErrWorkerNotFound, "worker not found")
			return
		}
		SendInternal(c, err)
		return
	}

	// 实时推送 CPU/内存/NPU 指标到前端 (WebSocket)
	// worker_app 每 5s 发一次心跳，这里同步推送给所有 WebSocket 客户端
	if req.Metrics != nil && h.tracker != nil {
		var statusStr string
		if w, err := h.registry.GetWorker(req.NodeID); err == nil {
			statusStr = string(w.Status)
		} else {
			statusStr = "online"
		}
		h.tracker.Update(&NodeStatusSnapshot{
			NodeID:        req.NodeID,
			Status:        statusStr,
			CPUPercent:    req.Metrics.CPUPercent,
			MemPercent:    req.Metrics.MemoryPercent,
			NPUPercent:    req.Metrics.NPUPercent,
			ActiveStreams: req.Metrics.ActiveStreams,
			LastHeartbeat: time.Now().UnixMilli(),
		})
	}

	c.JSON(http.StatusOK, worker.HeartbeatResponse{Success: true, PendingTasks: []worker.PendingTask{}})
}

// InferenceReportReq is the body posted by workers when reporting inference results.
//
// P0-4: VLMText and VLMClipEmbDim capture the VLM→CLIP pipeline output.
// P0-5: each InferenceReportDet carries a detection_id so the handler can
// build a detection_id → worker_id index for GetWorkerByDetection.
//
// VLM→CLIP pipeline notes (2026-08-03):
//
//	Worker stream/manager.go:445 implements VLM description generation,
//	CLIP text encoding and Qdrant storage. The fields below let the Hub
//	forward the VLM description to the frontend while raw vectors stay on
//	the worker side in Qdrant.
type InferenceReportReq struct {
	NodeID     string               `json:"node_id"`
	StreamID   string               `json:"stream_id"`
	CameraID   string               `json:"camera_id"`
	Timestamp  int64                `json:"timestamp"`
	Detections []InferenceReportDet `json:"detections"`
	VLMDesc    string               `json:"vlm_description,omitempty"`
	ClipEmbDim int                  `json:"clip_embedding_dim,omitempty"`
	LatencyMs  int64                `json:"latency_ms"`
	// P0-4: VLM→CLIP pipeline description text and its embedding dimension.
	VLMText       string `json:"vlm_text,omitempty"`
	VLMClipEmbDim int    `json:"vlm_clip_embedding_dim,omitempty"`
	// VLMClipVec: VLM description CLIP vector (for cross-worker aggregation
	// at the Hub). Vectors are large (~512-1024 float32 dims) and normally
	// remain on the worker; this field is only populated when Hub-side
	// aggregation is required.
	VLMClipVec []float32              `json:"vlm_clip_vec,omitempty"`
	Metadata   map[string]interface{} `json:"metadata,omitempty"`
}

// InferenceReportDet is one detection entry inside an inference report.
//
// P0-5 full-chain tracing: DetectionID is a UUID v4 generated by the worker.
// The Hub calls registry.IndexDetection to build the detection_id → worker_id
// index so GetWorkerByDetection can correctly locate the owning worker.
type InferenceReportDet struct {
	// DetectionID is the globally unique detection identifier (UUID v4).
	DetectionID string  `json:"detection_id"`
	ClassID     int     `json:"class_id"`
	ClassName   string  `json:"class_name"`
	ClassZhName string  `json:"class_zh_name"` // P0: 透传 worker_ai classes.json
	Confidence  float64 `json:"confidence"`
	BBox        BBox    `json:"bbox"`
}

// BBox is a 2D bounding box.
type BBox struct {
	X1 float64 `json:"x1"`
	Y1 float64 `json:"y1"`
	X2 float64 `json:"x2"`
	Y2 float64 `json:"y2"`
}

// NodeReportInference ingests inference reports posted by a worker.
// Route: POST /api/v1/nodes/inferences.
func (h *Handlers) NodeReportInference(c *gin.Context) {
	var req InferenceReportReq
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"success": false, "error": err.Error()})
		return
	}
	if req.NodeID == "" {
		c.JSON(http.StatusBadRequest, gin.H{"success": false, "error": "node_id is required"})
		return
	}

	// 1. 验证 worker 已注册
	workerInfo, err := h.registry.GetWorker(req.NodeID)
	if err != nil {
		c.JSON(http.StatusNotFound, gin.H{"success": false, "error": "worker not registered"})
		return
	}

	// 2. 更新最后活跃时间 (隐式动作 - 表示 worker 正在运行)
	_ = workerInfo

	// P0-5 全链路追踪: 为每条 detection 建立 detection_id → worker_id 索引
	// 供 GetWorkerByDetection 反查真正持有该 detection 的 worker
	indexedCount := 0
	for _, det := range req.Detections {
		if det.DetectionID != "" {
			h.registry.IndexDetection(det.DetectionID, req.NodeID)
			indexedCount++
		}
	}

	// 3. TODO: 持久化推理结果到 Hub 的事件存储 (供聚合搜索 / 跨 worker 查询使用)
	// 当前 MVP: 仅记录日志, 实际数据已在 worker_app 端持久化到 SQLite

	// 4. 广播到 WebSocket 客户端 (前端实时面板)
	// P0-4: 增加 vlm_text / vlm_clip_embedding_dim 字段同步广播
	// VLMClipVec 仅在需要时广播 (通常为空，避免过大 payload)
	if h.wsHub != nil {
		wsPayload := gin.H{
			"node_id":          req.NodeID,
			"stream_id":        req.StreamID,
			"camera_id":        req.CameraID,
			"timestamp":        req.Timestamp,
			"detections":       req.Detections,
			"vlm_desc":         req.VLMDesc,
			"clip_emb_dim":     req.ClipEmbDim,
			"vlm_text":         req.VLMText,
			"vlm_clip_emb_dim": req.VLMClipEmbDim,
			"indexed_count":    indexedCount,
		}
		// VLMClipVec 可能为空 (默认不传输)，仅在需要时包含
		if len(req.VLMClipVec) > 0 {
			wsPayload["vlm_clip_vec"] = req.VLMClipVec
		}
		h.wsHub.Broadcast("inference", wsPayload)
	}

	c.JSON(http.StatusOK, gin.H{
		"success":   true,
		"node_id":   req.NodeID,
		"received":  len(req.Detections),
		"indexed":   indexedCount,
		"timestamp": time.Now().Unix(),
	})
}

// NodeReportAlert persists and broadcasts alerts reported by a worker.
// Route: POST /api/v1/nodes/alerts. Workers post without a JWT and are
// authenticated by NodeID lookup in the registry.
//
// P0-FIX: 按 alarm_id Upsert，不再每次都 uuid.New() 创建新记录。
// 富化后重新上报时复用已有 id，前端不会收到两条告警卡片。
func (h *Handlers) NodeReportAlert(c *gin.Context) {
	var req struct {
		NodeID    string                 `json:"node_id" binding:"required"`
		CameraID  string                 `json:"camera_id"`
		Type      string                 `json:"type" binding:"required"`
		Level     string                 `json:"level"`
		Title     string                 `json:"title" binding:"required"`
		Message   string                 `json:"message"`
		AlarmID   string                 `json:"alarm_id"` // P0-FIX: Worker 传递 vision-taskd 的 alarm_id
		RuleID    string                 `json:"rule_id"`
		Thumbnail string                 `json:"thumbnail"`
		Metadata  map[string]interface{} `json:"metadata"`
		Timestamp int64                  `json:"timestamp"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"success": false, "error": err.Error()})
		return
	}

	// 1. 验证 worker 已注册
	if _, err := h.registry.GetWorker(req.NodeID); err != nil {
		c.JSON(http.StatusNotFound, gin.H{"success": false, "error": "worker not registered"})
		return
	}

	// 1.1 校验调用身份与上报节点的绑定.
	//
	//   ★ 为什么需要: 服务令牌是全集群共享的, 单凭它无法区分是哪个 Worker.
	//     Worker 在 X-Node-ID 里声明自己的身份 (见 worker_app/internal/node/manager.go),
	//     若它与 body 中的 node_id 不一致, 说明调用方在代表别的节点上报.
	//     不校验的话, 任意一个 Worker 都能伪造其它节点的告警.
	//
	//   ★ 为什么缺失时不拒绝: 旧版 Worker / 运维手工重放可能不带该头,
	//     此时退回"服务令牌 + 已注册节点"两重校验 (向后兼容).
	if claimed := strings.TrimSpace(c.GetHeader("X-Node-ID")); claimed != "" && claimed != req.NodeID {
		c.JSON(http.StatusForbidden, gin.H{
			"success": false,
			"error":   "node_id does not match the calling worker identity",
		})
		return
	}

	// 1.5 P4-FIX: alerts 路径隐式刷新 LastSeen
	//   现象: worker 不发 heartbeat (heartbeat_interval=30s, timeout=90s),
	//         但每 7s 上报一条 alert → cleanup goroutine 90s 后把 worker 标记 offline
	//   修复: alerts 上报同样视作 liveness 信号, 在此处显式刷新 LastSeen + 置 status=online,
	//         这样 GET /api/v1/nodes 不会把"发了 alert 的 worker"显示成 offline。
	//   注意: 调用 Heartbeat 而非直接改字段 — 走 r.mu 锁 + 持久化路径, 与 /heartbeat 完全等价。
	_ = h.registry.Heartbeat(&worker.HeartbeatRequest{
		NodeID:    req.NodeID,
		Status:    worker.StatusOnline,
		Timestamp: time.Now().Unix(),
	})

	if req.Level == "" {
		req.Level = "warning"
	}
	// P0 FIX (2026-10-16, bug #alert-level-all-zero):
	//   spec.md §17.1 规定 level 必须是 low/medium/high/critical,
	//   但 vision-taskd 通过 /api/v1/nodes/alerts 上报的实际是 "warning" 等非标准值
	//   (pkg/searchproto/searchproto.go:279 注释 "e.g. \"warning\"").
	//   归一化保证 DB 永远存 spec 规定的 4 档, Agent 统计正确.
	req.Level = NormalizeLevel(req.Level)
	if req.Timestamp == 0 {
		req.Timestamp = time.Now().Unix()
	}

	alert := &storage.Alert{
		// P0-FIX: 富化前上报无 alarm_id → 新建；富化后上报有 alarm_id → Upsert
		ID:        uuid.New().String(),
		AlarmID:   req.AlarmID,
		Type:      req.Type,
		Level:     req.Level,
		Status:    "pending",
		Title:     req.Title,
		Message:   req.Message,
		CameraID:  req.CameraID,
		NodeID:    req.NodeID,
		RuleID:    req.RuleID,
		Thumbnail: req.Thumbnail,
		Metadata:  req.Metadata,
		Timestamp: req.Timestamp,
	}

	// 2. P0-FIX: 按 alarm_id Upsert（复用已有 id 更新 message，不发两条卡片）
	if h.alertDAO != nil {
		if err := h.alertDAO.UpsertByAlarmID(alert); err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"success": false, "error": err.Error()})
			return
		}
	}

	// 2.5 P0 FIX (2026-09-04, bug #search-video-preview-not-found):
	//   Hub GetWorkerByDetection 依赖 detectionIndex, 但 NodeReportAlert 此前未写索引.
	//   导致 search 页点击 alarm 结果 → Hub 转发 video-preview → 拿不到 worker.
	//   修复: alarm 也写入 detectionIndex, key 用 alarm_id (worker 上报的 alarm_id 字段).
	//   这样 search 前端 getVideoPreview(alarm_id) 能找到对应 worker.
	if req.AlarmID != "" {
		h.registry.IndexDetection(req.AlarmID, req.NodeID)
	}

	// 3. 广播到 WebSocket 客户端 (前端实时面板)
	if h.wsHub != nil {
		h.wsHub.Broadcast("alert", gin.H{
			"alert": alert,
		})

		// P3-B (2026-10-16, bug #critical-alert-passive):
		//   原代码: 告警只在用户问"有什么告警"时才返回. critical 告警需等用户主动查询.
		//   修复: critical / high 走"智能提示" (smart_tip) 通道, 前端收件箱主动弹通知.
		//
		//   客观依据: 这是"智能提示"系统的第一个生产者 (告警是输入之一).
		//     通道名: wsHub.Broadcast("smart_tip", tip), 前端 useSmartTipSocket 订阅.
		//     持久化: 写 tips 表, GET /api/v1/tips 拉历史 (PULL 模式).
		//     节流: critical 立即推, high 30s, medium 5min (P3-B + P3-C 协同).
		//     阶段 2 (P4) 走 notify.NotificationEngine 真发 app push / sms.
		//
		// ★ 2026-10-16 fix (bug #critical-storm):
		//   原节流: h.proactiveThrottle[proactiveLvl] 单 key, critical 全局不节流.
		//   问题: 同摄像头 5 分钟内 10 次徘徊告警 = 10 个 critical tip 风暴.
		//   修复: 复合 key (level, camera_id, alert_type) + critical 加 5s 防抖.
		//     critical 不节流会让"无意义相同告警"挤爆收件箱, 这里收紧到 5s 抗尖峰.
		//     真实去重靠 P3-C 归并, 此处只防"瞬时风暴".
		proactiveLvl := strings.ToLower(strings.TrimSpace(alert.Level))
		if proactiveLvl == "critical" || proactiveLvl == "high" || proactiveLvl == "medium" {
			throttleWindow := int64(30)
			if proactiveLvl == "critical" {
				throttleWindow = 5 // critical 5s 防抖 (原 0 太激进)
			} else if proactiveLvl == "medium" {
				throttleWindow = 300 // medium 5min 节流
			}
			// 复合 key: level + camera + type, 避免同 camera 不同 type 互踩
			throttleKey := proactiveLvl + "|" + alert.CameraID + "|" + alert.Type
			h.proactiveThrottleMu.Lock()
			lastSent, ok := h.proactiveThrottle[throttleKey]
			now := time.Now().Unix()
			if !ok || now-lastSent >= throttleWindow {
				h.proactiveThrottle[throttleKey] = now
				h.proactiveThrottleMu.Unlock()
				// 通用 smart_tip 通道 (告警是输入之一, 不是全部)
				tip := buildSmartTipFromAlert(alert, proactiveLvl, h.cameraDAO)
				// 写内存 store (PULL 模式, 让不在线的用户能拉历史)
				if h.tipsStore != nil {
					h.tipsStore.push(tip)
				}
				// wsHub.Broadcast 期望 map, 这里把 SmartTip 当 map[string]any 传
				h.wsHub.Broadcast("smart_tip", map[string]any{
					"id":           tip.ID,
					"user_id":      tip.UserID,
					"type":         tip.Type,
					"level":        tip.Level,
					"title":        tip.Title,
					"body":         tip.Body,
					"payload":      tip.Payload,
					"source":       tip.Source,
					"status":       tip.Status,
					"created_at":   tip.CreatedAt,
					"read_at":      tip.ReadAt,
					"acted_at":     tip.ActedAt,
					"action_url":   tip.ActionURL,
					"action_query": tip.ActionQuery,
					// ★ P0 FIX (2026-10-21): 补 action_context, 否则 WS 推来的 tip 丢失结构化 ctx.
					//   注意: 这里是手写字段映射, 漏一个字段 WS 推送就丢一个字段.
					"action_context": tip.ActionContext,
				})
			} else {
				h.proactiveThrottleMu.Unlock()
				h.logger.Debug("smart_tip throttled",
					"key", throttleKey, "level", proactiveLvl, "last_sent", lastSent, "now", now)
			}
		}
	}

	c.JSON(http.StatusOK, gin.H{"success": true, "alert_id": alert.ID})
}

// NodeUnregister removes a worker from the registry.
func (h *Handlers) NodeUnregister(c *gin.Context) {
	nodeID := c.Param("id")
	if err := h.registry.Unregister(nodeID); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{"success": true, "node_id": nodeID})
}

// NodeList returns the currently registered workers.
func (h *Handlers) NodeList(c *gin.Context) {
	workers := h.registry.ListWorkers()
	c.JSON(http.StatusOK, gin.H{"nodes": workers, "total": len(workers)})
}

// NodeGet returns a single worker by ID.
func (h *Handlers) NodeGet(c *gin.Context) {
	nodeID := c.Param("id")
	w, err := h.registry.GetWorker(nodeID)
	if err != nil {
		if err == worker.ErrWorkerNotFound {
			c.JSON(http.StatusNotFound, gin.H{"error": "worker not found"})
			return
		}
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{"node": w})
}

// NodeModels returns the actual models currently present on a worker
// (方案 C 的 worker 视角模型清单)。
//
// 数据源：
//  1. Worker.ModelConfigs (来自 RegisterRequest.CapabilitiesV2.ModelConfigs)
//     —— 字段丰富：type/model_id/enabled/threshold/interval...
//  2. 若 ModelConfigs 为空，回退到 Worker.Models ([]string)
//
// 与 /api/v1/models/all (管理员视角) 是两套独立数据；前端 modelStore
// 在 fetchModels() 里把两者 union 起来去重展示。
func (h *Handlers) NodeModels(c *gin.Context) {
	nodeID := c.Param("id")
	w, err := h.registry.GetWorker(nodeID)
	if err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "worker not found"})
		return
	}

	type modelView struct {
		ID          string  `json:"id"`
		Category    string  `json:"category"`
		Enabled     bool    `json:"enabled"`
		Threshold   float64 `json:"threshold,omitempty"`
		IntervalSec int     `json:"interval_seconds,omitempty"`
		TopK        int     `json:"top_k,omitempty"`
		// 来源标记：worker = worker 上报；admin = 管理员手工添加（前端用
		// 此字段去重时区分，避免把同一个模型当作两个）。
		Source string `json:"source"`
	}

	out := make([]modelView, 0)
	seen := make(map[string]bool)

	if len(w.ModelConfigs) > 0 {
		for _, m := range w.ModelConfigs {
			if m.ModelID == "" || seen[m.ModelID] {
				continue
			}
			seen[m.ModelID] = true
			out = append(out, modelView{
				ID:          m.ModelID,
				Category:    m.Type,
				Enabled:     m.Enabled,
				Threshold:   m.Threshold,
				IntervalSec: m.IntervalSeconds,
				TopK:        m.TopK,
				Source:      "worker",
			})
		}
	} else {
		// 老 worker 仅传 Models []string：全部视为 detection 类，enabled=true。
		for _, id := range w.Models {
			if id == "" || seen[id] {
				continue
			}
			seen[id] = true
			out = append(out, modelView{
				ID:       id,
				Category: "detection",
				Enabled:  true,
				Source:   "worker",
			})
		}
	}

	c.JSON(http.StatusOK, gin.H{
		"node_id":   w.ID,
		"node_name": w.Name,
		"models":    out,
		"total":     len(out),
	})
}

// NodeStatus returns the latest status and metrics for a worker.
func (h *Handlers) NodeStatus(c *gin.Context) {
	nodeID := c.Param("id")
	w, err := h.registry.GetWorker(nodeID)
	if err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "worker not found"})
		return
	}

	// 从最近一次心跳中取真实指标；若尚未收到心跳则为零值
	m := w.LatestMetrics
	c.JSON(http.StatusOK, gin.H{
		"id":             w.ID,
		"status":         w.Status,
		"enabled":        true,
		"last_heartbeat": w.LastSeen.Unix(),
		"registered_at":  w.RegisteredAt.Unix(),
		"metrics": gin.H{
			"cpu_percent":    m.CPUPercent,
			"mem_percent":    m.MemoryPercent,
			"npu_percent":    m.NPUPercent,
			"active_streams": m.ActiveStreams,
			"fps_avg":        m.FPSAvg,
		},
		"health": gin.H{
			"heartbeat_age_ms": time.Since(w.LastSeen).Milliseconds(),
			"is_healthy":       w.Status == worker.StatusOnline,
			"cpu_healthy":      m.CPUPercent < 85,
			"mem_healthy":      m.MemoryPercent < 85,
		},
	})
}

// NodeStats returns aggregate statistics across all registered workers.
func (h *Handlers) NodeStats(c *gin.Context) {
	workers := h.registry.ListWorkers()
	healthy := 0
	for _, w := range workers {
		if w.Status == worker.StatusOnline {
			healthy++
		}
	}
	c.JSON(http.StatusOK, gin.H{
		"total_nodes":         len(workers),
		"healthy_nodes":       healthy,
		"degraded_nodes":      0,
		"total_streams":       0,
		"total_cached_events": 0,
		"avg_cpu_percent":     0,
		"avg_mem_percent":     0,
		"avg_disk_percent":    0,
	})
}

// NodeEnable 清除管理员禁用标记, 让节点重新参与新流调度.
func (h *Handlers) NodeEnable(c *gin.Context) {
	h.setNodeDisabled(c, false)
}

// NodeDisable 设置管理员禁用标记, 该节点不再接收新流.
//
// ★ 已在其上运行的流不受影响: 停止正在进行的监控是破坏性操作,
//   应由用户显式停流, 而不是一个"禁用"按钮的副作用.
func (h *Handlers) NodeDisable(c *gin.Context) {
	h.setNodeDisabled(c, true)
}

// setNodeDisabled 是 Enable/Disable 的共同实现.
func (h *Handlers) setNodeDisabled(c *gin.Context, disabled bool) {
	nodeID := c.Param("id")
	if err := h.registry.SetAdminDisabled(nodeID, disabled); err != nil {
		c.JSON(http.StatusNotFound, gin.H{"success": false, "id": nodeID, "error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{"success": true, "id": nodeID, "enabled": !disabled})
}

// NodeRestart 重启节点上的服务.
//
// ★ 当前架构没有实现: Worker 不暴露"重启自身"的端点, Hub 也没有可转发
//   的通道. 旧实现直接返回 200, 让调用方以为重启成功了 (前端刷新后一切照旧),
//   这比明确报错更糟.
//
// ⇒ 明确返回 501, 并给出真正可行的做法.
func (h *Handlers) NodeRestart(c *gin.Context) {
	nodeID := c.Param("id")
	if _, err := h.registry.GetWorker(nodeID); err != nil {
		c.JSON(http.StatusNotFound, gin.H{"success": false, "id": nodeID, "error": err.Error()})
		return
	}
	c.JSON(http.StatusNotImplemented, gin.H{
		"success": false,
		"id":      nodeID,
		"error":   "remote restart is not supported by this architecture",
		"hint":    "restart the worker service on the node: systemctl restart rivision-worker",
	})
}

// StreamReceive assigns a new stream to the least loaded worker.
func (h *Handlers) StreamReceive(c *gin.Context) {
	var req worker.StreamReceiveRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, worker.StreamReceiveResponse{Success: false, Error: err.Error()})
		return
	}
	if req.CameraID == "" || req.RTSPURL == "" {
		c.JSON(http.StatusBadRequest, worker.StreamReceiveResponse{Success: false, Error: "camera_id and rtsp_url required"})
		return
	}

	// Bug #3: 生成 request_id 幂等键 (Hub→Worker H1 端到端)
	if req.RequestID == "" {
		req.RequestID = fmt.Sprintf("hub-%d-%s", time.Now().UnixNano(), req.CameraID)
	}

	w, err := h.registry.SelectLeastLoaded()
	if err != nil {
		c.JSON(http.StatusServiceUnavailable, worker.StreamReceiveResponse{Success: false, Error: "no workers available"})
		return
	}

	// Bug #2: Hub 主动调用 Worker H1 (主动下发流分配)
	// Worker 根据 request_id 去重，避免 Hub 重试导致 Worker 重复启动流
	workerResp, err := h.registry.SendStreamRequest(c.Request.Context(), w.ID, &req)
	if err != nil {
		c.JSON(http.StatusInternalServerError, worker.StreamReceiveResponse{
			Success: false,
			Error:   fmt.Sprintf("worker %s rejected stream: %v", w.ID, err),
		})
		return
	}

	// 同步 Hub 端分配记录
	assignment := &worker.StreamAssignment{
		ID:         workerResp.StreamID,
		CameraID:   req.CameraID,
		CameraName: req.CameraName,
		RTSPURL:    req.RTSPURL,
		Protocol:   req.Protocol,
		Config:     req.Config,
	}
	if err := h.registry.AssignStream(w.ID, assignment); err != nil {
		h.logger.Error("stream assigned to worker but Hub AssignStream failed",
			"worker", w.ID, "stream_id", workerResp.StreamID, "error", err)
	}
	c.JSON(http.StatusOK, workerResp)
}

// StreamList returns the streams assigned to a worker.
func (h *Handlers) StreamList(c *gin.Context) {
	workerID := c.Query("worker_id")
	var assignments []*worker.StreamAssignment
	if workerID != "" {
		assignments = h.registry.ListAssignments(workerID)
	}
	c.JSON(http.StatusOK, gin.H{"streams": assignments, "total": len(assignments)})
}

// StreamGet returns a single stream assignment by ID.
func (h *Handlers) StreamGet(c *gin.Context) {
	streamID := c.Param("id")
	assignment, err := h.registry.GetAssignment(streamID)
	if err != nil {
		if err == worker.ErrStreamNotFound {
			c.JSON(http.StatusNotFound, gin.H{"error": "stream not found"})
			return
		}
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{"stream": assignment})
}

// StreamDelete stops a stream and releases its Hub-side assignment.
func (h *Handlers) StreamDelete(c *gin.Context) {
	streamID := c.Param("id")

	// 1. 查询流归属的 Worker (用于通知)
	assignment, err := h.registry.GetAssignment(streamID)
	if err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "stream not found"})
		return
	}

	// 2. 主动通知 Worker 停止流 (与 StreamReceive 配对)
	//    幂等: Worker 端 DELETE 已实现去重
	if err := h.registry.SendStreamReleaseRequest(c.Request.Context(), assignment.WorkerID, streamID); err != nil {
		h.logger.Warn("failed to notify worker of stream release, continuing cleanup",
			"stream_id", streamID, "worker", assignment.WorkerID, "error", err)
		// 继续清理 Hub 端: 避免 Hub/Worker 双边状态分裂
	}

	// 3. 清理 Hub 端内存记录
	if err := h.registry.ReleaseStream(streamID); err != nil {
		if err == worker.ErrStreamNotFound {
			c.JSON(http.StatusNotFound, gin.H{"error": "stream not found"})
			return
		}
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{"success": true, "stream_id": streamID})
}

// StatusReport ingests stream status reports from workers.
//
// Semantics:
//  1. Refresh worker.LastSeen (treated as an additional heartbeat).
//  2. Sync stream state: for each entry in req.Streams, update the matching
//     StreamAssignment. If a stream has been in error state longer than
//     stream_timeout, release the assignment.
//  3. Broadcast a stream_status event via wsHub to refresh the frontend.
func (h *Handlers) StatusReport(c *gin.Context) {
	var req worker.StatusReportRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"success": false, "error": err.Error()})
		return
	}
	if req.NodeID == "" {
		c.JSON(http.StatusBadRequest, gin.H{"success": false, "error": "node_id required"})
		return
	}

	// 1) 1) 额外心跳：仅更新存活时间，不覆盖 metrics (metrics 由 /heartbeat 上报)
	if err := h.registry.Heartbeat(&worker.HeartbeatRequest{
		NodeID:    req.NodeID,
		Status:    worker.StatusOnline,
		Timestamp: req.Timestamp,
	}); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"success": false, "error": err.Error()})
		return
	}

	// 2) 同步流状态
	synced := 0
	for _, si := range req.Streams {
		if si.StreamID == "" {
			continue
		}
		assignment, err := h.registry.GetAssignment(si.StreamID)
		if err != nil || assignment.WorkerID != req.NodeID {
			continue // 流不属于该 worker，跳过
		}
		// 只在变化时记录 + 广播
		if assignment.Status != si.Status {
			h.logger.Info("stream status changed",
				"stream_id", si.StreamID,
				"from", string(assignment.Status),
				"to", string(si.Status),
				"node_id", req.NodeID,
			)
		}

		// ★★★ 2026-11-09 (bug #hub-instant-delete-on-transient-error) —— **核心修复**.
		//
		//	【原行为】
		//
		//	收到一次 status=error 就立刻 SendStreamReleaseRequest + ReleaseStream.
		//
		//	【为什么危险】
		//
		//	worker 的 error 有大量**瞬态**来源 (vision-taskd 重启 / 事件驱动的 Failed /
		//	go2rtc 短暂不可用), 自愈周期是**秒级** (worker 的就地复活路径也是秒级).
		//
		//	而删除**不可逆**:
		//	  Hub 发 DELETE → worker DeleteStream → task.delete
		//	  → remove_all(storage_root/<task_id>/) → 历史告警截图**全部消失**.
		//
		//	实测铁证 (2026-11-09 10:02, 生产链路):
		//	  10:02:25  hub:  stream status changed from=running to=error
		//	  10:02:30  hub:  DELETE http://10.5.90.47:9181/api/v1/streams/cam-1f5be...
		//	  10:02:30  worker: stream deleted and output port released
		//	  10:02:32  systemd: Stopped vision-taskd.service  ← vt 重启在**之后**
		//	  ⇒ 11768 个历史快照在 vt 重启前就被删光.
		//
		//	【新行为】
		//
		//	进入 error 后**必须持续** StreamErrorGracePeriod (90s) 才判定"真的死了".
		//	期间只更新状态, 不释放 ⇒ 给 worker 的就地复活留出完整周期.
		//
		//	⇒ 瞬态错误自愈 ⇒ 状态回到 running ⇒ 计时清零 ⇒ **证据完整保留**.
		shouldRelease, errorSince := h.registry.UpdateStreamStatus(si.StreamID, si.Status)

		if shouldRelease {
			// 持续 error 超过宽限期 ⇒ 判定流真的死了 ⇒ 释放并通知 worker.
			h.logger.Warn("stream in error state beyond grace period; releasing",
				"stream_id", si.StreamID,
				"node_id", req.NodeID,
				"error_since", errorSince.Format(time.RFC3339),
				"grace_period", worker.StreamErrorGracePeriod.String(),
			)
			if err := h.registry.SendStreamReleaseRequest(c.Request.Context(), assignment.WorkerID, si.StreamID); err != nil {
				h.logger.Warn("StatusReport: failed to notify worker of stream release",
					"stream_id", si.StreamID, "error", err)
			}
			_ = h.registry.ReleaseStream(si.StreamID)
		}
		synced++
		// 3) 广播给前端（WebSocket 客户端）
		if h.wsHub != nil {
			h.wsHub.Broadcast("stream_status", gin.H{
				"node_id":         req.NodeID,
				"stream_id":       si.StreamID,
				"camera_id":       si.CameraID,
				"status":          si.Status,
				"fps":             si.FPS,
				"npu_usage":       si.NPUUsage,
				"last_frame_time": si.LastFrameTime,
			})
		}
	}

	c.JSON(http.StatusOK, gin.H{
		"success":        true,
		"node_id":        req.NodeID,
		"streams_synced": synced,
		"timestamp":      time.Now().Unix(),
	})
}

// SearchRAG performs an LLM-augmented federated search.
// Route: POST /api/v1/search/rag.
//
// 2026-09-04 重构说明：
//
//	原实现重复构造 gin.H 响应（约 60 行），导致与 /search/smart 接口契约不一致：
//	  - data.results 返回 int (Total)，不是数组
//	  - data.intent 字段名带下划线
//	  - 缺少 parsed_intent / negation_results / aggregate_results / meta_response
//	  - 缺少 total 字段名 (results 字段被复用为数量)
//	根因导致 HomeView 卡片 events 永远为空。
//
//	新实现：复用 SearchSmart 的序列化路径 (返回 FederatedSearchResponse 整体)，
//	  仅在最后额外注入 RAG 特有字段 (answer/sources/session_id/summary)。
//	这样:
//	  - /search/rag 完全继承 /search/smart 的 results/total/intent/latency_ms
//	  - 行为一致性得到保证（同一 searchEngine.Search 调用，序列化路径一致）
//	  - 字段名契约与前端 SmartSearchResponse 严格对齐
//	  - 重复代码消失，bug 面缩小
//
// resultsToRAGChunks 把联邦搜索结果转换为 RAG chunk.
//
// ★ 分数处理 (2026-11-03):
//
//	Worker 返回的 Score 是 RRF 融合分 (≈0.01~0.03), 不是余弦相似度.
//	如果直接沿用, RAG 的绝对阈值 MinScore=0.5 会把结果**全部滤掉**.
//	这里归一化到 0~1 (相对最高分), 使其与 RAG 的分数语义兼容,
//	同时保留原始分数到 metadata 供追溯.
func (h *Handlers) resultsToRAGChunks(results []search.UnifiedResult) []rag.Chunk {
	if len(results) == 0 {
		return nil
	}
	maxScore := 0.0
	for _, r := range results {
		if float64(r.Score) > maxScore {
			maxScore = float64(r.Score)
		}
	}

	chunks := make([]rag.Chunk, 0, len(results))
	for _, r := range results {
		content := r.VLMDescription
		if content == "" {
			content = r.Description
		}
		if content == "" {
			content = r.DisplayTitle
		}
		if content == "" {
			continue
		}

		normalized := 0.0
		if maxScore > 0 {
			normalized = float64(r.Score) / maxScore
		}

		chunks = append(chunks, rag.Chunk{
			ID:      r.ID,
			Content: content,
			Score:   normalized,
			Metadata: map[string]any{
				"detection_id":  r.DetectionID,
				"camera_id":     r.CameraID,
				"camera_name":   r.CameraName,
				"stream_id":     r.StreamID,
				"timestamp":     r.Timestamp,
				"class_name":    r.ClassName,
				"class_zh_name": r.ClassZhName,
				"display_title": r.DisplayTitle,
				"thumbnail_url": r.ThumbnailURL,
				"source_node":   r.SourceNode,
				"rule_name":     r.RuleName,
				"rule_level":    r.RuleLevel,
				"search_paths":  r.SearchPaths,
				"raw_rrf_score": float64(r.Score),
			},
		})
	}
	return chunks
}

// retrieveEpisodeChunks 检索 Episode (事件级知识) 并转换为 RAG chunk.
//
// ★ 2026-11-03 (bug #rag-never-sees-episodes):
//
//	★ 为什么必须存在:
//
//	生产实测 (/api/v1/search/rag, rag_used=true):
//	  - 20 条 citation 的 Content **全部**是 DisplayTitle ("东门A - 人")
//	  - 因为 detection 层 description 非空率仅 1.53% (且集中在 alarm 路径),
//	    而 RAG 召回的这些 detection 行恰好 description 为空
//	  ⇒ LLM 收到 20 条几乎重复的标题, 必然回答"根据提供的信息无法回答这个问题"
//
//	★ Episode 层提供了 detection 层**根本没有**的信息:
//
//	  detections.description LIKE '%徘徊%'  => 0
//	  detections.description LIKE '%停留%'  => 0
//	  detections.description LIKE '%门口%'  => 0
//	  episodes.outcome_label '长时间徘徊'   => 942
//	  episodes.outcome_label '长时间停留'   => 25999
//
//	⇒ 行为语义**只存在于 Episode 层**.
//
//	★ 为什么失败时静默降级:
//
//	Episode 是**增强**而非**必需** —— 检索失败时退化为原有的 detection-only RAG,
//	行为不变. 单点故障不应放大成整体不可用.
//
//	★ 为什么用**原始 query**:
//
//	Hub 意图解析会把 "门口徘徊" 清洗成 "人"; 而 Episode 的文本以动作词为核心.
//	⇒ 必须用原始 query 检索 Episode.
func (h *Handlers) retrieveEpisodeChunks(ctx context.Context, query string, cameraIDs []string, queryLocation string) []rag.Chunk {
	if h.searchEngine == nil || strings.TrimSpace(query) == "" {
		return nil
	}

	cfg := rag.DefaultEpisodeFusionConfig()

	ectx, cancel := context.WithTimeout(ctx, cfg.Timeout)
	defer cancel()

	// ★ 2026-11-04 (bug #episode-zone-always-empty 的上游根因修复):
	//
	//	把用户地点词解析成**权威区域 ID 集合** ⇒ 下游走索引精确过滤.
	//
	//	★ 解析结果的两个用途:
	//
	//	  ① ZoneIDs → Worker 的 `zone_id IN (...)` ⇒ 走 idx_episodes_zone_id
	//	     ⇒ 毫秒级, 且表再大也不变 (对比: 文本 LIKE 126k 行 >30s 超时).
	//
	//	  ② CanonicalName → 替换用户口语词, 让 RAG 上下文里的地点
	//	     与 Episode 的 zone 字段**用同一个词** ("门口" ⇒ "东门")
	//	     ⇒ LLM 无需自己做同义推理 (0.6B 模型做不到, 实测会拒答).
	//
	//	★ 为什么保留原始 location 作为兜底:
	//	  解析可能未命中 (zones 表为空 / 词不在别名表) ⇒ 文本路径仍可用.
	zoneIDs, canonical := h.resolveLocationSpace(queryLocation)
	if canonical != "" {
		queryLocation = canonical
	}

	eps, err := h.searchEngine.SearchEpisodes(ectx, &search.EpisodeQuery{
		Q:         query,
		Location:  queryLocation,
		ZoneIDs:   zoneIDs,
		CameraIDs: cameraIDs,
		Limit:     cfg.TopK,
	})
	if err != nil {
		h.logger.Warn("SearchRAG: episode retrieval failed, degrading to detection-only",
			"error", err, "query", query)
		return nil
	}
	if len(eps) == 0 {
		return nil
	}

	// ★ 分数: 指数衰减相对分 * Weight.
	//
	//   detection 侧在 resultsToRAGChunks 里已归一化到 [0,1],
	//   而 Episode 的相对分也在 [0,1] ⇒ 两层同阶, 不需要跨类型再归一化.
	//   Weight (默认 0.5) 让 Episode 不会完全压过 detection, 也不会被淹没.
	relScores := rag.EpisodeRelativeScores(len(eps))
	chunks := make([]rag.Chunk, 0, len(eps))
	for i, ep := range eps {
		// ★ 2026-11-03: 传入 camera_name, 使 chunk 的 Content 携带地点语义.
		//
		//   理由: Episode 的 title/summary 不含地点, 而用户查询最常含地点词
		//   ("门口"/"东门"). 没有地点 ⇒ LLM 无法把行为与地点关联.
		//   Episode.CameraName 已由 Engine.SearchEpisodes 用 GetCameraName 填充.
		chunks = append(chunks, rag.EpisodeToChunkWithLocation(ep, relScores[i]*cfg.Weight, ep.CameraName, queryLocation))
	}
	return chunks
}

// SearchRAG RAG 检索增强问答.
//
// ★ 语义澄清 (2026-11-03, bug #search-rag-not-actually-rag):
//
//	端点名叫 "rag" (Retrieval-Augmented Generation), 但原实现是:
//	  federated search → 手写 prompt 的 generateAnswer → buildLLMSummary
//	完全没有调用 internal/knowledge/rag 包 (该包的生产调用点 = 0),
//	也就没有真正的 RAG 语义: 没有 Citation, 没有上下文截断,
//	没有知识库检索 (只是把搜索结果塞进 prompt).
//
//	现在: 当 ragPipeline 可用时, answer 由 RAG pipeline 生成
//	(检索 → ContextualRerank → LLMGenerator + Citation + 上下文截断).
//	ragPipeline 不可用 (无 searchEngine / 无 LLM) ⇒ 自动回退到原路径.
//
//	响应新增字段 (向后兼容, 老字段全部保留):
//	  - citations: RAG 引用列表 [{chunk_id, content, score}]
//	  - rag_engine: "knowledge/rag" | "fallback"
//	  - rag_used:   是否真的走了 RAG 路径
func (h *Handlers) SearchRAG(c *gin.Context) {
	var req struct {
		Query     string   `json:"query" binding:"required"`
		CameraIDs []string `json:"camera_ids"`
		SessionID string   `json:"session_id"`
		// RAGMode: 为 true 时跳过 Search 内部普通 LLM Rerank，
		// 仅在 SearchRAG 中做一次 ContextualRerank（带对话历史），避免重复 LLM 调用。
		RAGMode bool `json:"rag_mode"`
		// ★ P1 FIX (2026-10-10, multi-industry-intent):
		//   客户端传 industry 后, hub_app 会用对应行业的 intent_prompt 解析 query,
		//   行业特色 Few-shot examples 提升意图分类准确率.
		//   为空时用默认 DefaultIndustry ("security").
		//   与 /api/v1/search/parse 和 FederatedSearchRequest.Industry 保持一致.
		Industry string `json:"industry,omitempty"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"success": false, "error": err.Error()})
		return
	}

	if h.searchEngine == nil {
		// 与 SearchSmart 错误处理一致
		c.JSON(http.StatusServiceUnavailable, gin.H{
			"success": true,
			"data": gin.H{
				"answer":     "Search engine not available",
				"sources":    []interface{}{},
				"intent":     gin.H{},
				"session_id": req.SessionID,
			},
		})
		return
	}

	ctx, cancel := context.WithTimeout(c.Request.Context(), 120*time.Second)
	defer cancel()

	start := time.Now()

	// 构建联邦搜索请求
	// P1 FIX: 当有 sessionID 时，跳过 Search 内部的普通 LLM Rerank，
	// 仅在后面做一次 ContextualRerank（带对话历史），避免重复 LLM 调用。
	enableLLMRerank := !req.RAGMode && req.SessionID == ""
	fedReq := &search.FederatedSearchRequest{
		Query:     req.Query,
		Type:      "smart",
		CameraIDs: req.CameraIDs,
		Limit:     20,
		// ★ P1 FIX (2026-10-10, multi-industry-intent):
		//   把客户端的 industry 传给 Engine, 让 IntentParser 加载对应行业的 intent_prompt.
		Industry: req.Industry,
		Options: search.Options{
			EnableClip:      true,
			EnableLLMRerank: enableLLMRerank,
			EnableFederated: true,
		},
	}

	result, err := h.searchEngine.Search(ctx, fedReq)
	if err != nil {
		h.logger.Warn("SearchRAG: engine search failed", "error", err)
		// Graceful degradation: 返回空结果而非错误
		c.JSON(http.StatusOK, gin.H{
			"success": true,
			"data": gin.H{
				"answer":     "Unable to generate answer: search failed",
				"sources":    []interface{}{},
				"intent":     gin.H{},
				"session_id": req.SessionID,
				// 与 SearchSmart 一致: results 是数组(空), total 是数量
				"results": []interface{}{},
				"total":   0,
			},
		})
		return
	}

	latencyMs := time.Since(start).Milliseconds()

	// ★ RAG pipeline 路径 (2026-11-03, bug #rag-pipeline-never-wired).
	//
	//	当 ragPipeline 可用时, 用 RAG 的检索 + 生成来产出 answer,
	//	而不是原先的"联邦搜索 + generateAnswer(手写 prompt)".
	//
	//	为什么这样切分:
	//	  - 检索仍由 searchEngine 负责 (它已经走完 Worker 联邦检索 + RRF),
	//	    所以**不重复检索** —— 把 result.Results 转成 rag.Chunk,
	//	    交给 pipeline.GenerateFromChunks (它内部不再 Retrieve);
	//	  - 生成由 RAG 的 LLMGenerator 负责 (带 Citation / 上下文截断 / prompt 模板);
	//	  - 分数过滤用 ScoreFilterRank (Worker RRF 分数 0.01~0.03,
	//	    绝对阈值 0.5 会把结果全滤掉).
	//
	//	失败时 (LLM 超时等) 自动回退到原有 generateAnswer 路径, 行为不变.
	var ragAnswer string
	var ragCitations []rag.Citation
	ragUsed := false
	// ★ 2026-11-03 (bug #rag-skipped-when-detection-empty):
	//
	//	原条件是 `len(result.Results) > 0` ⇒ detection 层无结果时**完全跳过 RAG**.
	//
	//	★ 为什么这是错的:
	//	  实测 (q="长时间停留"):
	//	    detection 层: 0 结果 (detections.description LIKE '%长时间停留%' 无命中)
	//	    Episode 层:  3 条结果
	//	  ⇒ 而 "长时间停留" 恰恰是**典型的事件级问题** ——
	//	     检测层没有"停留"这个概念, 只有 Episode 层有.
	//	  ⇒ 原逻辑恰好在最需要 Episode 的场景下把 Episode 也丢掉了.
	//
	//	★ 修复: Episode 检索**无条件执行**, 再与 detection 结果合并判断.
	if h.ragPipeline != nil {
		chunks := h.resultsToRAGChunks(result.Results)
		// ★ 2026-11-03 (bug #rag-never-sees-episodes):
		//
		//	本路径**绕过** SearchEngineRetriever (直接用 result.Results 转 chunk),
		//	⇒ 之前把 Episode 融合只做在 Retriever 里是不够的 —— 这条生产路径拿不到.
		//
		//	★ 为什么必须在这里也合并:
		//	  本 handler 是 /api/v1/search/rag 的**唯一生产入口**
		//	  (生产实测 rag_used=true, 20 条 citation 全部是 DisplayTitle).
		//	  ⇒ 不在此处合并, Episode 就永远不会进入 LLM prompt.
		//
		//	★ 为什么放在这里而不是改用 Retriever.Retrieve:
		//	  Retriever 会**重复检索** (result 已经是一次联邦检索的结果).
		//	  重复检索 ⇒ 双倍延迟 + 双倍 worker 负载.
		//	  ⇒ 复用已有检索结果, 只额外补一次 Episode 检索.
		//
		//	★ queryLocation 的作用 (2026-11-03):
		//	  用户说的地点词 ("门口") 与摄像头 location ("东门") 常不同词.
		//	  Episode 的 title/summary 不含地点 ⇒ LLM 无法自行关联,
		//	  会判定 "门口徘徊 在参考信息中未被提及" 而拒答.
		//	  ⇒ 把 ParsedIntent.Location (用户所指地点) 一并注入 chunk,
		//	     与摄像头位置并列, 让 LLM 无需推理即可对齐.
		queryLocation := ""
		if result.ParsedIntent != nil {
			queryLocation = result.ParsedIntent.Location
			// ★ 2026-11-03: 兜底从 metadata 取.
			//
			//	实测 (LLM 路径): ParsedIntent.Location = "" (空),
			//	但 metadata.from_location = "门口" (LLM 把地点放在 metadata 里).
			//	⇒ 只读 Location 会丢掉用户所指地点,
			//	   LLM 便无法把 "门口" 与 "东门A" 对齐 (实测: 仍判"未被提及").
			//
			//	★ 为什么两个字段都要读:
			//	  Location: regex 路径填充 (from_location/to_location 为空)
			//	  metadata.from_location: LLM 路径填充 (Location 为空)
			//	  ⇒ 两条路径互补, 任一路径都能取到用户地点.
			if queryLocation == "" {
				if from, ok := result.ParsedIntent.Metadata["from_location"].(string); ok && from != "" {
					// ★ 跨摄像头查询的歧义保护:
					//   from != to 时用户问的是**两个**地点,
					//   用 from 作为"唯一地点"会误导 LLM (把 to 的数据说成 from 的).
					//   ⇒ 此时不给 queryLocation, 保持各 chunk 只带自己的摄像头位置.
					if to, ok2 := result.ParsedIntent.Metadata["to_location"].(string); !ok2 || to == "" || to == from {
						queryLocation = from
					}
				}
			}
			if queryLocation == "" {
				if loc, ok := result.ParsedIntent.Metadata["location"].(string); ok {
					queryLocation = loc
				}
			}
		}
		epChunks := h.retrieveEpisodeChunks(c.Request.Context(), req.Query, req.CameraIDs, queryLocation)
		detChunks := chunks

		// ★ 2026-11-03 (bug #rag-topk-not-applied-and-stars-episode):
		//
		//	必须按**分层配额**合并, 不能简单截断:
		//
		//	实测: GenerateFromChunks **不调用** filterChunks ⇒ ragCfg.TopK (8)
		//	      从未生效 ⇒ 28 chunks 全进 prompt (2698 tokens, 推理 19.3s)
		//	      ⇒ 超过 25s ctx ⇒ RAG 超时静默回退 (实测 rag_used=false).
		//
		//	若单纯按分数取前 8: detection ∈ [0.65,1.0] vs episode ∈ [0.16,0.5]
		//	⇒ 前 8 条全是 detection ⇒ Episode 被完全挤出, 行为语义丢失.
		//
		//	⇒ 配额: topK=8 ⇒ detection 5 + episode 3.
		chunks = rag.MergeEpisodeChunks(detChunks, epChunks, rag.TopKForChunks)

		if len(chunks) > 0 {
			// 用与主流程一致的收紧 ctx (25s), 避免触发 HTTP WriteTimeout.
			ragCtx, ragCancel := context.WithTimeout(c.Request.Context(), 25*time.Second)
			ans, rerr := h.ragPipeline.GenerateFromChunks(ragCtx, req.Query, chunks)
			ragCancel()
			if rerr != nil {
				h.logger.Warn("SearchRAG: RAG generation failed, falling back", "error", rerr)
			} else if ans != nil && ans.Content != "" {
				ragAnswer = ans.Content
				ragCitations = ans.Citations
				ragUsed = true
				h.logger.Info("SearchRAG: RAG answer generated",
					"chunks", len(chunks),
					"citations", len(ragCitations),
					"episode_chunks", len(epChunks),
					"latency_ms", time.Since(start).Milliseconds())
			}
		}
	}

	// P3: 获取对话历史上下文用于 contextual reranking
	var rerankCtx *search.RerankContext
	if h.sessionStore != nil && req.SessionID != "" {
		recentEntries := h.sessionStore.GetRecent(req.SessionID, 5)
		sessionContext := make([]string, 0, len(recentEntries))
		for _, e := range recentEntries {
			ctxStr := fmt.Sprintf("用户: %s", e.Query)
			if e.Answer != "" {
				ctxStr += fmt.Sprintf("\n助手: %s", e.Answer)
			}
			sessionContext = append(sessionContext, ctxStr)
		}
		rerankCtx = &search.RerankContext{
			Query:          req.Query,
			SessionContext: sessionContext,
			UserHistory:    make([]string, 0),
			TimeContext:    search.InferTimeContext(time.Now()),
		}
	}

	// P3: 使用 contextual reranking（需要 LLM 重排启用时）
	if rerankCtx != nil && h.searchEngine != nil {
		// ContextualRerank 使用 RerankContext 中的对话历史增强重排效果
		// 注意: 目前 searchEngine.Search 已经做了 RRF 融合，
		// 这里额外做一次 contextual reranking 以提升对话上下文感知
		rerankedResults := h.searchEngine.ContextualRerank(ctx, rerankCtx, result.Results)
		result.Results = rerankedResults
	}

	// 记录统计 (内存缓存)
	if h.searchStats != nil {
		h.searchStats.record(req.Query, latencyMs, len(result.Results))
		// 持久化到数据库 (异步)
		h.searchStats.recordToHistory(req.Query, "", latencyMs, len(result.Results))
	}

	// P1 Fix: RAG summarizer 使用 CleanedQuery（如果非空）替代原始 query
	// 减少时间/地点/颜色等噪声词对 LLM 摘要的干扰
	var cleanedQuery string
	if result.ParsedIntent != nil && result.ParsedIntent.CleanedQuery != "" {
		cleanedQuery = result.ParsedIntent.CleanedQuery
	} else {
		cleanedQuery = req.Query
	}

	// ★ P0 FIX (2026-09-08, bug #rag-empty-reply):
	//   现象: Hub 配置 WriteTimeout=30s (server.go:177 + conf.go:301),
	//         原代码串行跑 generateAnswer + buildLLMSummary 各一次 LLM 调用 (2 × 207ms ~3s),
	//         实测 RAG 稳定 33-40s 后 Empty reply from server, 30s < 40s < 120s 兜底说明
	//         HTTP server 在 WriteTimeout 时强制关闭连接, 不是 handler 超时.
	//   修复:
	//     1. 整体 ctx 收紧到 25s (< WriteTimeout), 触发即降级 synthesizeAnswer.
	//     2. generateAnswer 与 buildLLMSummary 改为并行, 砍掉一半时延.
	//     3. goroutine panic recover, 防止 LLM panic 让 handler goroutine 静默退出.
	//   ★ 2026-10-08: 配合 hub_app.toml request_timeout=60, 同步放宽 ctxLLM 到 50s.
	//   双 LLM 调用 (generateAnswer + buildLLMSummary 并行) 实测稳定 25-40s,
	//   50s ctx 留 10s buffer, 不再触发 "Empty reply".
	ctxLLM, cancelLLM := context.WithTimeout(c.Request.Context(), 50*time.Second)
	defer cancelLLM()

	llmResultCh := make(chan llmRAGResult, 1)
	llmPanicCh := make(chan error, 1)
	go func() {
		defer func() {
			if r := recover(); r != nil {
				llmPanicCh <- fmt.Errorf("RAG LLM goroutine panic: %v", r)
			}
		}()
		// ★ 若 RAG pipeline 已生成答案, 直接用, 不再重复调 LLM.
		//
		//	原实现固定跑两次 LLM (generateAnswer + buildLLMSummary),
		//	实测 25-40s, 贴着 WriteTimeout(30s) 的线.
		//	RAG 路径已经把"检索+生成"做完了, 再跑一遍 generateAnswer
		//	就是纯浪费 ⇒ 跳过.
		if ragUsed {
			llmResultCh <- llmRAGResult{answer: ragAnswer, summary: nil}
			return
		}

		ans := h.generateAnswer(ctxLLM, cleanedQuery, result)

		var summ gin.H
		if h.summarizer != nil {
			sctx, scancel := context.WithTimeout(ctxLLM, 10*time.Second)
			defer scancel()
			summ = h.buildLLMSummary(sctx, cleanedQuery, result)
		}
		llmResultCh <- llmRAGResult{answer: ans, summary: summ}
	}()

	// P3: 记录对话历史（搜索和回答都记录），必须在拿到 answer 后再 Add
	var answer string
	var summary gin.H
	select {
	case <-ctxLLM.Done():
		h.logger.Warn("SearchRAG: ctxLLM timeout, using synthesizeAnswer fallback")
		answer = h.synthesizeAnswer(cleanedQuery, result)
		summary = nil
	case pe := <-llmPanicCh:
		h.logger.Error("SearchRAG: LLM panic", "error", pe)
		answer = h.synthesizeAnswer(cleanedQuery, result)
		summary = nil
	case r := <-llmResultCh:
		answer = r.answer
		summary = r.summary
	}
	if h.sessionStore != nil && req.SessionID != "" {
		h.sessionStore.Add(req.SessionID, req.Query, answer)
	}

	// ★ 最优方案 (2026-09-04): 不再手工序列化 gin.H, 直接复用 FederatedSearchResponse 整体
	// result 本身已经带有 Results([]UnifiedResult)/Total/LatencyMs/ParsedIntent/
	//   NegationResults/AggregateResults/MetaResponse/Query/NodeQueried 等所有字段。
	//
	// 关键点: FederatedSearchResponse 在 search/types.go 中已经定义了完整 JSON tag,
	//   gin 默认会按 tag 序列化。所以直接把 result 作为 data 子对象返回即可。
	//
	// 然后在 data 顶层注入 RAG 特有字段 (answer/sources/session_id/summary),
	//   这样既保持与 /search/smart 的契约一致, 又携带 RAG 上下文。

	// 构建 sources 列表（精简版，仅前 5 条 - LLM 引用摘要用）
	// 同时返回 description + content 两个字段名 (兼容前端 buildResponseData 的正则解析)
	var sources []gin.H
	for _, r := range result.Results {
		if len(sources) >= 5 {
			break
		}
		displayContent := r.Description
		if displayContent == "" {
			displayContent = r.DisplayTitle
		}
		sources = append(sources, gin.H{
			"id":              r.ID,
			"camera_id":       r.CameraID,
			"camera_name":     r.CameraName,
			"timestamp":       r.Timestamp,
			"description":     r.Description,  // 兼容老前端
			"content":         displayContent, // ★ 兼容前端正则解析器 (读 s.content)
			"display_title":   r.DisplayTitle,
			"vlm_description": r.VLMDescription,
			"score":           r.Score,
			"type":            "event",
		})
	}

	// ================================================================
	// RAG 语义字段构造 (2026-11-03)
	//
	//	rag_engine / rag_used 让调用方能明确知道"这次到底走没走 RAG",
	//	避免端点名叫 rag 但实际没走 RAG 的隐性降级.
	// ================================================================
	ragEngineName := "fallback"
	if ragUsed {
		ragEngineName = "knowledge/rag"
	}
	ragCitationsJSON := []gin.H{}
	for _, ct := range ragCitations {
		ragCitationsJSON = append(ragCitationsJSON, gin.H{
			"chunk_id": ct.ChunkID,
			"content":  ct.Content,
			"score":    ct.Score,
		})
	}

	// ★ 核心: 复用 FederatedSearchResponse 序列化, 保证与 /search/smart 完全一致
	// 通过嵌套 gin.H 而不是 gin.H -> gin.H -> gin.H 来保持原 response 字段扁平
	c.JSON(http.StatusOK, gin.H{
		"success": true,
		"data": gin.H{
			// === FederatedSearchResponse 字段透传 ===
			// 这些字段名与 /search/smart 完全一致, 前端 SmartSearchResponse 解析器可直接复用
			"query":             result.Query,
			"results":           result.Results, // ★ []UnifiedResult 数组 (与 /search/smart 一致)
			"total":             result.Total,
			"latency_ms":        latencyMs,
			"nodes_queried":     result.NodesQueried,
			"nodes_failed":      result.NodesFailed,
			"parsed_intent":     result.ParsedIntent,
			"negation_results":  result.NegationResults,
			"aggregate_results": result.AggregateResults,
			"meta_response":     result.MetaResponse,

			// === RAG 特有字段 (新增) ===
			"answer":     answer,
			"sources":    sources,
			"intent":     result.ParsedIntent, // ★ 顶层 intent 字段, 与 SearchSmart 的 parsed_intent 内容一致
			"session_id": req.SessionID,
			// P1 Fix: summarizer 使用 CleanedQuery
			// ★ P0 FIX (2026-09-08, bug #rag-empty-reply): summary 已由并行 goroutine 计算,
			//   直接读变量. 即便 LLM 超时也不会重复触发 LLM 调用.
			"summary": summary,

			// === RAG 语义字段 (2026-11-03) ===
			//
			//	rag_engine: 实际使用的引擎.
			//	  "knowledge/rag" = 真走了 RAG pipeline (检索+生成+引用)
			//	  "fallback"     = RAG 不可用, 走的原路径 (联邦搜索+摘要)
			//	rag_used:  布尔, 便于前端/监控判断 RAG 是否生效.
			//	citations: RAG 引用列表 (chunk_id + content + score).
			"rag_engine": ragEngineName,
			"rag_used":   ragUsed,
			"citations":  ragCitationsJSON,
		},
	})
}

// generateAnswer generates a natural language answer from search results.
// Uses LLM summarizer if available, otherwise falls back to template-based synthesis.
func (h *Handlers) generateAnswer(ctx context.Context, query string, result *search.FederatedSearchResponse) string {
	if h.summarizer == nil {
		return h.synthesizeAnswer(query, result)
	}

	// Use a separate context with longer timeout for LLM summarization
	// RISC-V hardware may take longer for LLM inference
	llmCtx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	summaryReq := &search.SummaryRequest{
		Query:        query,
		Results:      result.Results,
		Intent:       result.ParsedIntent,
		NodesQueried: 1, // TODO: get actual count from result
		SearchTimeMs: result.LatencyMs,
	}

	summary, err := h.summarizer.GenerateSummary(llmCtx, summaryReq)
	if err != nil {
		h.logger.Warn("LLM summary generation failed, using fallback", "error", err)
		return h.synthesizeAnswer(query, result)
	}

	// ★ P0 FIX (2026-10-08, bug #timeline-nested-json):
	//   summary.Timeline 是 raw LLM 输出, 可能含 JSON 嵌套 (LLM 把整个 JSON 结构写入
	//   timeline 字段, 导致 answer 显示为 JSON object). 必须通过 SanitizeTimeline 清理
	//   后再返回, 避免前端收到带 JSON 结构的 answer 文本.
	return search.SanitizeTimeline(summary.Timeline, result.Results)
}

// buildLLMSummary builds structured summary data for frontend rendering.
// Returns nil if LLM summarizer is not available.
//
// ★ P0 FIX (2026-09-08, bug #optimization-no-ai-summary):
//
//	Bug: meta_query ("优化建议") 在 SearchRAG 中走 RouteMeta,
//	     Engine.Search 返回 result.MetaResponse (含 LLM 生成的 summary/suggestions).
//	     但 buildLLMSummary 只调用 summarizer.GenerateSummary,
//	     从不读取 result.MetaResponse, 导致 meta_query 的 LLM 输出被丢弃.
//	修复: 当 result.MetaResponse 存在时，优先透传 MetaResponse 的 LLM 内容.
//	     summarizer.GenerateSummary 的 timeline/stats/highlights/advice 字段作为兜底.
func (h *Handlers) buildLLMSummary(ctx context.Context, query string, result *search.FederatedSearchResponse) gin.H {
	// ★ P0 FIX (2026-09-08): meta_query 优先透传 MetaResponse
	if result.MetaResponse != nil {
		// 直接把 MetaQueryResponse 结构透传给前端（与 AIResponseCard 的字段名对齐）
		// suggestions → highlights (前端 highlights 字段)
		highlights := result.MetaResponse.Suggestions
		if len(highlights) > 5 {
			highlights = highlights[:5]
		}
		return gin.H{
			"timeline":   result.MetaResponse.Summary, // LLM 生成的完整分析文本
			"stats":      nil,
			"highlights": highlights,                  // 优化建议列表
			"advice":     result.MetaResponse.Summary, // advice 也用 summary 填充
			// 额外透传 data_insights 和 alerts (前端目前忽略，但 API 契约完整)
			"dataInsights": result.MetaResponse.DataInsights,
			"alerts":       result.MetaResponse.Alerts,
		}
	}

	if h.summarizer == nil {
		return nil
	}

	// Use a separate context with longer timeout for LLM summarization
	llmCtx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	summaryReq := &search.SummaryRequest{
		Query:        query,
		Results:      result.Results,
		Intent:       result.ParsedIntent,
		NodesQueried: 1,
		SearchTimeMs: result.LatencyMs,
	}

	summary, err := h.summarizer.GenerateSummary(llmCtx, summaryReq)
	if err != nil {
		h.logger.Warn("LLM summary build failed", "error", err)
		return nil
	}

	return gin.H{
		"timeline":   summary.Timeline,
		"stats":      summary.Stats,
		"highlights": summary.Highlights,
		"advice":     summary.Advice,
	}
}

// synthesizeAnswer builds a short natural-language summary from search results.
// This is the fallback when LLM summarizer is not available.
func (h *Handlers) synthesizeAnswer(query string, result *search.FederatedSearchResponse) string {
	if len(result.Results) == 0 {
		// ★ P0 FIX (2026-09-08, bug #anomaly-check-no-results):
		//   当 anomaly_check 查询返回空时，给出更友好的文案而不是冰冷的"没有找到".
		//   根据不同意图类型返回不同兜底提示.
		intentStr := ""
		if result.ParsedIntent != nil {
			intentStr = result.ParsedIntent.Intent
		}
		if intentStr == "anomaly_check" {
			return "当前时间范围内未发现异常事件，系统运行正常。"
		}
		return "没有找到与 '" + query + "' 相关的结果。"
	}

	count := len(result.Results)
	if count == 1 {
		r := result.Results[0]
		if r.Description != "" {
			return r.Description
		}
		className := r.ClassName
		if className == "" {
			className = "检测记录"
		}
		return "找到 1 条相关记录: " + className + " 于 " + time.Unix(r.Timestamp, 0).Format("2006-01-02 15:04:05")
	}

	classCounts := make(map[string]int)
	for _, r := range result.Results {
		classCounts[r.ClassName]++
	}
	summary := fmt.Sprintf("找到 %d 条相关记录", count)
	if len(classCounts) > 0 {
		details := ""
		for cls, c := range classCounts {
			if details != "" {
				details += ", "
			}
			details += fmt.Sprintf("%s %d 条", cls, c)
		}
		if details != "" {
			summary += " (" + details + ")"
		}
	}
	return summary
}

// SearchParse parses a natural-language query into a structured intent.
// Route: POST /api/v1/search/parse.
func (h *Handlers) SearchParse(c *gin.Context) {
	var req struct {
		Query    string `json:"query" binding:"required"`
		Industry string `json:"industry,omitempty"` // ★ P1 FIX 2026-10-10: 行业路由
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"success": false, "error": err.Error()})
		return
	}

	if h.searchEngine == nil {
		// Fallback: 简单解析
		c.JSON(http.StatusOK, gin.H{
			"success": true,
			"data": gin.H{
				"intent": gin.H{
					"original_query": req.Query,
					"cleaned_query":  req.Query,
					"confidence":     0.0,
				},
				"cleaned_query":  req.Query,
				"confidence":     0.0,
				"original_query": req.Query,
			},
		})
		return
	}

	// ★ G-16 FIX (2026-10-28, bug #intent-parser-shared-industry-data-race):
	//   industry 是**请求级参数**, 直接传给 IntentParser.
	//   原实现先 SetIndustry() 写共享字段再 Parse(), 并发请求会互相覆盖行业
	//   ⇒ 请求用错行业的 intent_prompt (同时触发 data race).
	//   req.Industry 为空时由 IntentParser 使用 DefaultIndustry ("security").

	// 使用 IntentParser 解析
	intent := h.searchEngine.IntentParser().ParseWithIndustry(req.Query, req.Industry)

	// 计算 confidence (基于解析出的字段数量)
	confidence := 0.0
	fields := 0
	if intent.Intent != "" && intent.Intent != "general_search" {
		fields++
	}
	if intent.TimeRange != nil {
		fields++
	}
	if intent.Location != "" {
		fields++
	}
	if intent.Color != "" {
		fields++
	}
	if intent.VehicleType != "" {
		fields++
	}
	if len(intent.CameraIDs) > 0 {
		fields++
	}

	// 基础置信度 0.3, 每解析出一个字段 +0.1, 最高 0.9
	confidence = 0.3 + float64(fields)*0.1
	if confidence > 0.9 {
		confidence = 0.9
	}

	// ★ P2 (2026-10-26): 计算"实际执行时"的 cleaned_query 与是否需要文本过滤,
	// 供排障接口如实反映行为 (详见下方响应字段注释).
	// 复用 Route() 同一套决策, 保证与真实搜索路径 (engine.go) 口径一致:
	//   ForceNoText=true  → 下发给 Worker 的 CleanedQuery 为空 + NoTextFilter 标志
	//   ForceNoText=false → 使用 intent.CleanedQuery
	decision := search.Route(intent)
	effectiveCleanedQuery := intent.CleanedQuery
	if decision.ForceNoText {
		effectiveCleanedQuery = ""
	}

	c.JSON(http.StatusOK, gin.H{
		"success": true,
		"data": gin.H{
			"intent": gin.H{
				"original_query": req.Query,
				// ★ P2 FIX (2026-10-26, bug #search-parse-cleaned-query-echo):
				//   原来是 req.Query 直接回显 —— 一个**专门用于排障**的接口却把
				//   "剥离时间词后的 query" 也显示成原文, 任何人用它核对解析结果都会被误导
				//   (例如以为清理没生效). 现返回真正的 intent.CleanedQuery.
				"cleaned_query": intent.CleanedQuery,
				"confidence":    confidence,
				"intent_type":   intent.Intent,
				"time_range":    intent.TimeRange,
				"location":      intent.Location,
				"color":         intent.Color,
				"vehicle_type":  intent.VehicleType,
				"camera_ids":    intent.CameraIDs,
				"metadata":      intent.Metadata,
			},
			"cleaned_query":  intent.CleanedQuery,
			"confidence":     confidence,
			"original_query": req.Query,
			// ★ P2 (2026-10-26): 让排障者能看到"实际执行时会用什么" —
			//   intent.CleanedQuery 是**解析结果**, 但真正下发给 Worker 的值还要过
			//   一层 Route() 的 ForceNoText: summary_search / anomaly_check 等
			//   会把 cleaned_query 清空并置 NoTextFilter, 以避免 description LIKE
			//   命中空字段导致 0 结果.
			//   只返回解析值会让人误以为"会按这个文本过滤", 与实际行为不符;
			//   故额外显式给出 effective / no_text_filter, 消除歧义.
			"effective_cleaned_query": effectiveCleanedQuery,
			"no_text_filter":          decision.ForceNoText,
			"route":                   string(decision.Route),
		},
	})
}

// SearchQuery performs a federated search without LLM reranking.
// Route: POST /api/v1/search/query.
//
// F Fix: 路由去重 - /search/query 与 /search/smart 行为一致
// 统一使用 FederatedSearchRequest，以 Engine.Search() 为核心入口
// 差异仅在响应包装层（保留向后兼容的 query_id, nodes_queried 字段）
func (h *Handlers) SearchQuery(c *gin.Context) {
	var req search.FederatedSearchRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"success": false, "error": err.Error()})
		return
	}

	start := time.Now()

	// F Fix: 默认禁用 LLM 重排 (SearchQuery 与 SearchRAG 的区别)
	if req.Options.EnableLLMRerank == false {
		req.Options.EnableLLMRerank = false
	}
	// 默认开启联邦搜索
	req.Options.EnableFederated = true
	req.Options.EnableClip = true

	var result *search.FederatedSearchResponse
	if h.searchEngine != nil {
		ctx, cancel := context.WithTimeout(c.Request.Context(), 15*time.Second)
		defer cancel()
		var err error
		result, err = h.searchEngine.Search(ctx, &req)
		if err != nil {
			h.logger.Warn("SearchQuery: engine search failed", "error", err)
			result = &search.FederatedSearchResponse{
				Query:     req.Query,
				Results:   []search.UnifiedResult{},
				Total:     0,
				LatencyMs: time.Since(start).Milliseconds(),
			}
		}
	} else {
		result = &search.FederatedSearchResponse{
			Query:     req.Query,
			Results:   []search.UnifiedResult{},
			Total:     0,
			LatencyMs: time.Since(start).Milliseconds(),
		}
	}

	latencyMs := time.Since(start).Milliseconds()

	// 记录统计 (内存缓存)
	if h.searchStats != nil {
		h.searchStats.record(req.Query, latencyMs, result.Total)
		// 持久化到数据库 (异步)
		h.searchStats.recordToHistory(req.Query, "", latencyMs, result.Total)
	}

	// 转换为 worker.SearchResult (向后兼容)
	searchResults := make([]worker.SearchResult, 0, len(result.Results))
	for _, r := range result.Results {
		searchResults = append(searchResults, worker.SearchResult{
			ID:       r.ID,
			CameraID: r.CameraID,
			// ★ P0 FIX (2026-10-27, bug #search-shows-camera-id):
			//   CameraName 必须在这里透传 —— 前端用 `camera_name || camera_id`
			//   渲染摄像头标签, 漏掉就会退化成显示内部编码 cam-xxxx.
			CameraName:  r.CameraName,
			Timestamp:   r.Timestamp,
			ClassName:   r.ClassName,
			ClassZhName: r.ClassZhName,
			Description: r.Description,
			// P1-DT: 透传 DisplayTitle (已由 engine.BuildDisplayTitle 生成)
			DisplayTitle: r.DisplayTitle,
			Score:        float64(r.Score),
			// ★ P0 FIX (2026-10-26, bug #search-thumbnail-empty):
			//   此处遗漏 ThumbnailURL 导致前端所有缩略图为空白.
			//   链路: Worker /search/query 返回本地绝对路径
			//     → search.rewriteThumbnailURL 改写为 /api/v1/search/thumbnail/<cam>/<id>
			//     → 存进 UnifiedResult.ThumbnailURL (正确)
			//     → 这里转 worker.SearchResult 时被丢掉 (bug)
			//     → /api/v1/search/query 响应 thumbnail_url 恒为 ""
			//   注意: 代理端点 /api/v1/search/thumbnail/... 本身是好的 (实测 200 + 42KB JPEG),
			//   纯粹是 URL 没传出去, 前端拿不到可加载的地址.
			ThumbnailURL: r.ThumbnailURL,
			// ★ P0 FIX (2026-10-27, bug #heatmap-no-bbox):
			//   同样地, bbox 也必须在这层手工拷贝过去.
			//   历史教训: 这段"逐字段搬运"已经漏过 ThumbnailURL 一次,
			//   同样的错不能再犯第二次 —— 漏一个字段就静默丢一份数据.
			BBoxX1: r.BBoxX1,
			BBoxY1: r.BBoxY1,
			BBoxX2: r.BBoxX2,
			BBoxY2: r.BBoxY2,
		})
	}

	c.JSON(http.StatusOK, gin.H{
		"success": true,
		"data": gin.H{
			"query_id":      "",
			"results":       searchResults,
			"total":         result.Total,
			"latency_ms":    latencyMs,
			"nodes_queried": result.NodesQueried,
			// ★ P0 FIX (2026-09-02): 与 /search/smart 保持一致，输出智能路由字段
			// 让旧版入口也能透传 parsed_intent / negation_results / aggregate_results / meta_response
			"parsed_intent":     result.ParsedIntent,
			"negation_results":  result.NegationResults,
			"aggregate_results": result.AggregateResults,
			"meta_response":     result.MetaResponse,
			"nodes_failed":      result.NodesFailed,
		},
	})
}

// SearchStats returns aggregate search statistics.
// Route: GET /api/v1/search/stats.
func (h *Handlers) SearchStats(c *gin.Context) {
	total, today, avgLatMs, topQueries := int64(0), int64(0), int64(0), []string{}
	if h.searchStats != nil {
		total, today, avgLatMs, topQueries = h.searchStats.getStats()
	}
	c.JSON(http.StatusOK, gin.H{
		"success": true,
		"data": gin.H{
			"total_searches":    total,
			"today_searches":    today,
			"avg_response_time": avgLatMs,
			"top_queries":       topQueries,
		},
	})
}

// SearchHistory returns the search history for the requesting user.
// Route: GET /api/v1/search/history.
func (h *Handlers) SearchHistory(c *gin.Context) {
	page := 1
	pageSize := 20
	if p := c.Query("page"); p != "" {
		if v, err := strconv.Atoi(p); err == nil && v > 0 {
			page = v
		}
	}
	if ps := c.Query("page_size"); ps != "" {
		if v, err := strconv.Atoi(ps); err == nil && v > 0 && v <= 100 {
			pageSize = v
		}
	}
	userID := c.Query("user_id")

	items := []searchHistoryEntry{}
	total := 0
	if h.searchStats != nil {
		items, total = h.searchStats.getHistory(page, pageSize, userID)
	}

	// Convert to generic []interface{} for response
	var resultItems []interface{}
	for _, item := range items {
		resultItems = append(resultItems, gin.H{
			"id":         item.ID,
			"query":      item.Query,
			"user_id":    item.UserID,
			"timestamp":  item.Timestamp.Unix(),
			"latency_ms": item.LatencyMs,
			"result_cnt": item.ResultCnt,
		})
	}

	c.JSON(http.StatusOK, gin.H{
		"success": true,
		"data": gin.H{
			"items": resultItems,
			"total": total,
			"page":  page,
		},
	})
}

// ChatCompletions proxies an OpenAI-compatible chat completion request.
func (h *Handlers) ChatCompletions(c *gin.Context) {
	if h.llmMgr == nil || !h.llmMgr.IsHealthy() {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": gin.H{"message": "LLM service not available", "type": "service_unavailable"}})
		return
	}
	var req llm.ChatRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": gin.H{"message": err.Error(), "type": "invalid_request_error"}})
		return
	}
	if req.MaxTokens == 0 {
		req.MaxTokens = 2048
	}
	if req.Temperature == 0 {
		req.Temperature = 0.7
	}
	if req.Stream {
		h.handleStreamChat(c, &req)
		return
	}
	ctx, cancel := context.WithTimeout(c.Request.Context(), 120*time.Second)
	defer cancel()
	resp, err := h.llmMgr.Client().ChatCompletion(ctx, &req)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": gin.H{"message": err.Error(), "type": "internal_error"}})
		return
	}
	c.JSON(http.StatusOK, resp)
}

// handleStreamChat streams an OpenAI-compatible chat completion as SSE.
func (h *Handlers) handleStreamChat(c *gin.Context, req *llm.ChatRequest) {
	c.Header("Content-Type", "text/event-stream")
	c.Header("Cache-Control", "no-cache")
	c.Header("Connection", "keep-alive")
	c.Writer.WriteHeaderNow()

	flusher, _ := c.Writer.(http.Flusher)

	err := h.llmMgr.Client().StreamChat(c.Request.Context(), req, func(line []byte) error {
		// Forward the SSE line plus a blank-line terminator.
		if _, err := c.Writer.Write(line); err != nil {
			return err
		}
		if _, err := c.Writer.Write([]byte("\n\n")); err != nil {
			return err
		}
		flusher.Flush()
		return nil
	})
	if err != nil {
		// SSE error event keeps the connection cleanly terminated for clients.
		c.Writer.WriteString(fmt.Sprintf("data: {\"error\":{\"message\":%q,\"type\":\"stream_error\"}}\n\n", err.Error()))
		if flusher != nil {
			flusher.Flush()
		}
	}
}

// Models returns the catalog of models exposed by the LLM backend.
func (h *Handlers) Models(c *gin.Context) {
	if h.llmMgr == nil || !h.llmMgr.IsHealthy() {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "LLM service not available"})
		return
	}
	c.JSON(http.StatusOK, llm.ModelsResponse{
		Object: "list",
		Data:   []llm.ModelInfo{{ID: "llama-3.2-3b", Object: "model", Created: time.Now().Unix(), OwnedBy: "local"}},
	})
}

// LLMStatus returns the current LLM manager state without requiring a live
// HTTP probe. The manager keeps an up-to-date cached state via its health
// check loop. Callers needing a fresh probe can issue a separate request
// that exercises h.llmMgr.HealthCheck(ctx).
func (h *Handlers) LLMStatus(c *gin.Context) {
	if h.llmMgr == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "LLM service not configured"})
		return
	}
	var snap *llm.Process
	if s := h.llmMgr.Snapshot(); s != nil {
		snap = s
	}
	c.JSON(http.StatusOK, gin.H{
		"running":  h.llmMgr.IsRunning(),
		"healthy":  h.llmMgr.IsHealthy(),
		"snapshot": snap,
	})
}

// ============================================================================
// OWL (GB28181/ONVIF) HTTP API Handlers
// These delegate to the internal gbs protocol stack
// ============================================================================

// OwlServerInfo reports the OWL protocol stack (GB28181/ONVIF) configuration.
func (h *Handlers) OwlServerInfo(c *gin.Context) {
	c.JSON(http.StatusOK, gin.H{
		"version":      "2.0.0",
		"capabilities": []string{"gb28181", "onvif", "rtsp", "webrtc"},
		"gb28181": gin.H{
			"enabled":   h.cfg.OWL.GB28181.Port > 0,
			"port":      h.cfg.OWL.GB28181.Port,
			"device_id": h.cfg.OWL.GB28181.ID,
		},
		"onvif": gin.H{
			"enabled": h.cfg.OWL.ONVIF.Enabled,
		},
		"rtsp": gin.H{
			"enabled": h.cfg.OWL.RTSP.Listen != "",
			"listen":  h.cfg.OWL.RTSP.Listen,
		},
	})
}

// OwlCapabilities reports the supported OWL features and quotas.
func (h *Handlers) OwlCapabilities(c *gin.Context) {
	c.JSON(http.StatusOK, gin.H{
		"features": []string{
			"gb28181_sip_server",
			"gb28181_device_management",
			"gb28181_catalog",
			"gb28181_ptz_control",
			"onvif_discovery",
			"onvif_device_management",
			"onvif_ptz_control",
			"rtsp_server",
			"rtsp_relay",
			"webrtc_gateway",
		},
		"max_channels": 1024,
		"max_devices":  256,
	})
}

// OwlHealth reports the liveness of the OWL subsystem components.
func (h *Handlers) OwlHealth(c *gin.Context) {
	c.JSON(http.StatusOK, gin.H{
		"healthy": true,
		"components": gin.H{
			"gb28181": "ok",
			"onvif":   "ok",
			"rtsp":    "ok",
		},
	})
}

// OwlListDevices returns the devices known to the GB28181 stack.
func (h *Handlers) OwlListDevices(c *gin.Context) {
	// Devices are managed by GB28181 protocol stack
	c.JSON(http.StatusOK, gin.H{"items": []interface{}{}, "total": 0})
}

// OwlCreateDevice registers a new OWL device (stub).
func (h *Handlers) OwlCreateDevice(c *gin.Context) {
	var req struct {
		Type     string `json:"type"`
		Name     string `json:"name"`
		DeviceID string `json:"device_id"`
		IP       string `json:"ip"`
		Port     int    `json:"port"`
		Username string `json:"username"`
		Password string `json:"password"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusCreated, gin.H{"success": true, "device_id": req.DeviceID})
}

// OwlGetDevice returns a stub representation for the given device ID.
func (h *Handlers) OwlGetDevice(c *gin.Context) {
	id := c.Param("id")
	c.JSON(http.StatusOK, gin.H{
		"id":       id,
		"type":     "ipc",
		"name":     "Device " + id,
		"ip":       "192.168.1.100",
		"port":     554,
		"channels": 1,
		"status":   "online",
	})
}

// OwlDeleteDevice removes a device from the OWL stack (stub).
func (h *Handlers) OwlDeleteDevice(c *gin.Context) {
	id := c.Param("id")
	c.JSON(http.StatusOK, gin.H{"success": true, "id": id})
}

// OwlGetDeviceCatalog returns the channel catalog of a device (stub).
func (h *Handlers) OwlGetDeviceCatalog(c *gin.Context) {
	id := c.Param("id")
	c.JSON(http.StatusOK, gin.H{
		"device_id": id,
		"channels":  []interface{}{},
		"total":     0,
	})
}

// OwlListChannels returns the channels belonging to a device (stub).
func (h *Handlers) OwlListChannels(c *gin.Context) {
	deviceID := c.Query("device_id")
	c.JSON(http.StatusOK, gin.H{"items": []interface{}{}, "total": 0, "device_id": deviceID})
}

// OwlGetChannel returns a stub channel description.
func (h *Handlers) OwlGetChannel(c *gin.Context) {
	id := c.Param("id")
	c.JSON(http.StatusOK, gin.H{
		"id":          id,
		"device_id":   "device-1",
		"name":        "Channel " + id,
		"stream_url":  "",
		"ptz_support": true,
		"status":      "offline",
	})
}

// OwlImportChannel imports a channel as a Hub camera (stub).
func (h *Handlers) OwlImportChannel(c *gin.Context) {
	id := c.Param("id")
	var req struct {
		Name       string `json:"name"`
		StreamMode string `json:"stream_mode"`
		GroupID    string `json:"group_id"`
		NodeID     string `json:"node_id"`
	}
	c.ShouldBindJSON(&req)
	c.JSON(http.StatusOK, gin.H{"success": true, "camera_id": "cam-" + id})
}

// OwlImportBatch imports multiple channels in a single request (stub).
func (h *Handlers) OwlImportBatch(c *gin.Context) {
	var req struct {
		ChannelIDs []string `json:"channel_ids"`
		StreamMode string   `json:"stream_mode"`
		GroupID    string   `json:"group_id"`
		NodeID     string   `json:"node_id"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{"success": true, "imported": len(req.ChannelIDs), "failed": 0})
}

// OwlDiscover returns a list of discovered ONVIF devices (stub).
func (h *Handlers) OwlDiscover(c *gin.Context) {
	c.JSON(http.StatusOK, gin.H{
		"items": []gin.H{
			{"id": "onvif-1", "name": "ONVIF Camera 1", "ip": "192.168.1.101", "type": "onvif"},
		},
		"total": 1,
	})
}

// OwlPlayChannel starts playback for a channel (stub).
func (h *Handlers) OwlPlayChannel(c *gin.Context) {
	id := c.Param("id")
	c.JSON(http.StatusOK, gin.H{
		"stream_url": "rtsp://localhost:8554/live/" + id,
		"session_id": "session-" + id,
	})
}

// OwlPlayRemote negotiates a remote playback session (stub).
func (h *Handlers) OwlPlayRemote(c *gin.Context) {
	var req struct {
		TargetIP   string `json:"target_ip"`
		TargetPort int    `json:"target_port"`
	}
	c.ShouldBindJSON(&req)
	c.JSON(http.StatusOK, gin.H{"success": true, "ssrc": 1001, "target_ip": req.TargetIP})
}

// OwlStopChannel stops playback for a channel (stub).
func (h *Handlers) OwlStopChannel(c *gin.Context) {
	id := c.Param("id")
	c.JSON(http.StatusOK, gin.H{"success": true, "id": id})
}

// OwlSnapshot returns a snapshot for the given channel (stub).
func (h *Handlers) OwlSnapshot(c *gin.Context) {
	id := c.Param("id")
	c.JSON(http.StatusOK, gin.H{"channel_id": id, "snapshot": ""})
}

// OwlSnapshotURL returns a URL that the browser can fetch to get a snapshot.
func (h *Handlers) OwlSnapshotURL(c *gin.Context) {
	id := c.Param("id")
	c.JSON(http.StatusOK, gin.H{"url": "http://localhost:8080/snapshot/" + id + ".jpg"})
}

// OwlPTZ issues a pan/tilt/zoom command to a channel.
func (h *Handlers) OwlPTZ(c *gin.Context) {
	id := c.Param("id")
	var req struct {
		Command string  `json:"command"`
		Speed   float64 `json:"speed"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{"success": true, "command": req.Command, "channel": id})
}

// OwlPTZStop stops any ongoing PTZ motion on a channel.
func (h *Handlers) OwlPTZStop(c *gin.Context) {
	id := c.Param("id")
	c.JSON(http.StatusOK, gin.H{"success": true, "channel": id})
}

// SeedTestData fans out a seed request to all registered workers and returns aggregate results.
//
// POST /api/v1/search/seed
// Body: { "count": 100 }
// Each worker inserts count random mock detections into its local SQLite DB.
// Returns: { "success": true, "workers_seeded": 2, "total_inserted": 200 }
func (h *Handlers) SeedTestData(c *gin.Context) {
	var req struct {
		Count int `json:"count"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	if req.Count <= 0 {
		req.Count = 100
	}

	workers := h.registry.ListHealthyWorkers()
	if len(workers) == 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "no healthy workers available"})
		return
	}

	type seedResult struct {
		workerID string
		inserted int
		err      string
	}

	results := make(chan seedResult, len(workers))
	var wg sync.WaitGroup
	for _, w := range workers {
		wg.Add(1)
		go func(worker *worker.Worker) {
			defer wg.Done()
			ctx, cancel := context.WithTimeout(c.Request.Context(), 10*time.Second)
			defer cancel()

			// POST to worker /api/v1/search/seed
			payload := map[string]interface{}{
				"count":     req.Count,
				"camera_id": "cam-seed-" + worker.ID,
			}
			body, _ := json.Marshal(payload)
			req, err := http.NewRequestWithContext(ctx, "POST",
				fmt.Sprintf("http://%s:%d/api/v1/search/seed", worker.IP, worker.Port),
				bytes.NewReader(body))
			if err != nil {
				results <- seedResult{worker.ID, 0, err.Error()}
				return
			}
			req.Header.Set("Content-Type", "application/json")
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				results <- seedResult{worker.ID, 0, err.Error()}
				return
			}
			defer resp.Body.Close()
			bodyBytes, _ := io.ReadAll(resp.Body)
			if resp.StatusCode != http.StatusOK {
				results <- seedResult{worker.ID, 0, fmt.Sprintf("HTTP %d: %s", resp.StatusCode, string(bodyBytes))}
				return
			}
			var result map[string]interface{}
			if json.Unmarshal(bodyBytes, &result) != nil {
				results <- seedResult{worker.ID, 0, "parse error"}
				return
			}
			inserted, _ := result["inserted"].(float64)
			results <- seedResult{worker.ID, int(inserted), ""}
		}(w)
	}
	wg.Wait()
	close(results)

	totalInserted := 0
	workerDetails := make([]gin.H, 0)
	for r := range results {
		if r.err != "" {
			workerDetails = append(workerDetails, gin.H{"worker": r.workerID, "inserted": 0, "error": r.err})
		} else {
			totalInserted += r.inserted
			workerDetails = append(workerDetails, gin.H{"worker": r.workerID, "inserted": r.inserted})
		}
	}

	c.JSON(http.StatusOK, gin.H{
		"success":        true,
		"workers_seeded": len(workers),
		"total_inserted": totalInserted,
		"per_worker":     workerDetails,
	})
}
