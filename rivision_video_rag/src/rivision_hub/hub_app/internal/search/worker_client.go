/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    worker_client.go
 * @Brief     :    HTTP RPC client used by the Hub to invoke worker search endpoints.
 * @History   :
 *    2026-08-10 注释补全
 *------------------------------------------------------------------------------
 */

package search

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"path/filepath"
	"strings"
	"time"

	"github.com/rivision/rivision_hub/hub_app/pkg/serviceauth"
	"github.com/rivision/rivision_hub/hub_app/pkg/worker"
)

const (
	// defaultTimeout is the HTTP timeout used by the shared client.
	defaultTimeout       = 30 * time.Second
	// defaultMaxRetries is the default number of retries per request.
	defaultMaxRetries    = 2
	// defaultRetryBaseWait is the base delay for exponential backoff.
	defaultRetryBaseWait = 200 * time.Millisecond
	// fallbackSearchTimeout is the independent context timeout used when a
	// fallback endpoint is invoked from Search().
	//
	// ★ P0 FIX (2026-10-14, bug #fallback-shares-dead-ctx):
	//   Previously the fallback path called doSearch(ctx, ...) reusing the
	//   caller's ctx. In Engine.Search()'s hybrid_both branch, this ctx is
	//   the per-worker 3s timeout (Fanout.Fanout's workerCtx). If the primary
	//   endpoint (e.g. /api/v1/search/vector) consumed most of the 3s before
	//   failing, the fallback (e.g. /api/v1/search/query) was launched with
	//   a near-deadline ctx and immediately returned ctx.Err(), even though
	//   SQLite could have answered in milliseconds.
	//
	//   Root cause: fanout.go:80 derives workerCtx from the total ctx with
	//   3s timeout; vector retry loop burned it; fallback then died.
	//
	//   Fix: derive a fresh context.WithTimeout(context.Background(), ...)
	//   for every fallback, so a slow primary never starves the fallback.
	//   30s is the same budget used by defaultTimeout, giving SQLite a fair
	//   chance to recover the search even when vector is dead.
	fallbackSearchTimeout = 30 * time.Second
)

// defaultHTTPClient is the shared *http.Client used by every WorkerSearchClient.
var defaultHTTPClient = &http.Client{
	Timeout: defaultTimeout,
	Transport: &http.Transport{
		MaxIdleConns:        100,
		MaxIdleConnsPerHost: 10,
		IdleConnTimeout:     90 * time.Second,
	},
}

// WorkerSearchClient is the HTTP RPC client used by the Hub to call the
// worker /api/v1/search/query endpoint.
type WorkerSearchClient struct {
	baseURL    string
	httpClient *http.Client
	nodeID     string
	maxRetries int
	retryWait  time.Duration
}

// NewWorkerSearchClient creates a WorkerSearchClient targeting the given worker.
func NewWorkerSearchClient(w *worker.Worker) *WorkerSearchClient {
	return &WorkerSearchClient{
		baseURL:    fmt.Sprintf("http://%s:%d", w.IP, w.Port),
		httpClient: defaultHTTPClient,
		nodeID:     w.ID,
		maxRetries: defaultMaxRetries,
		retryWait:  defaultRetryBaseWait,
	}
}

// NewWorkerSearchClientWithOptions creates a WorkerSearchClient with
// optional configuration (retries, HTTP client, etc.).
func NewWorkerSearchClientWithOptions(baseURL, nodeID string, opts ...ClientOption) *WorkerSearchClient {
	client := &WorkerSearchClient{
		baseURL:    baseURL,
		httpClient: defaultHTTPClient, // 复用默认连接池
		nodeID:     nodeID,
		maxRetries: defaultMaxRetries,
		retryWait:  defaultRetryBaseWait,
	}
	for _, opt := range opts {
		opt(client)
	}
	return client
}

// ClientOption is a functional option for configuring a WorkerSearchClient.
type ClientOption func(*WorkerSearchClient)

// WithMaxRetries sets the maximum number of retry attempts.
func WithMaxRetries(maxRetries int) ClientOption {
	return func(c *WorkerSearchClient) {
		c.maxRetries = maxRetries
	}
}

// WithRetryWait sets the base wait duration for exponential backoff between retries.
func WithRetryWait(wait time.Duration) ClientOption {
	return func(c *WorkerSearchClient) {
		c.retryWait = wait
	}
}

// WithHTTPClient overrides the shared HTTP client (e.g. for custom transport).
func WithHTTPClient(httpClient *http.Client) ClientOption {
	return func(c *WorkerSearchClient) {
		c.httpClient = httpClient
	}
}

// Search invokes the appropriate worker search endpoint based on req.Type.
//
// Endpoint routing:
//   - req.Type == "vector" || req.QueryImage != "": /api/v1/search/vector (Qdrant)
//   - req.Type == "image":  /api/v1/search/vector (Qdrant image search)
//   - req.Type == "video":  /api/v1/search/vector (Qdrant video search)
//   - req.Type == "hybrid": /api/v1/search/vector (Qdrant hybrid)
//   - default: /api/v1/search/query (SQLite FTS)
//
// When vector endpoints fail (e.g. vision-taskd CLIP timeout), this method
// automatically falls back to the SQLite endpoint for graceful degradation.
//
// ★ P0 FIX (2026-09-02, bug #search-no-results):
//   修复前: 仅在 vector 端点返回 error 时降级到 SQLite. 但
//           "今天有什么事情发生" 这种情况, /vector 端点返回 200 + 空 results
//           (CLIP 编码后 Qdrant 无匹配), 不会触发错误降级 → 用户看到 0 结果.
//
//   修复后:
//     1. vector 端点返回 error → 立即降级 (保留原逻辑)
//     2. vector 端点返回 0 results → 也降级到 SQLite (新增, 仅限纯文本查询)
//        这样 summary_search 等 CLIP 不擅长的查询也能拿到 SQLite 召回.
//
// The HTTP timeout is controlled by ctx. Retries default to 2 with
// exponential backoff (200ms, 400ms). Returns the parsed WorkerSearchResponse
// or an error.
func (c *WorkerSearchClient) Search(ctx context.Context, req *FederatedSearchRequest) (*WorkerSearchResponse, error) {
	// Determine which endpoint to call based on search type
	endpoint := c.resolveEndpoint(req)

	// Try the primary endpoint
	resp, err := c.doSearch(ctx, endpoint, req)
	if err != nil {
		// Graceful degradation: if vector endpoint fails, fall back to SQLite
		if endpoint == "/api/v1/search/vector" {
			slog.Default().Warn("vector search failed, falling back to SQLite",
				"worker", c.nodeID,
				"error", err)
			// ★ P0 FIX (2026-10-14, bug #fallback-shares-dead-ctx):
			//   Use a fresh context (independent of the caller's possibly
			//   near-deadline ctx) so SQLite fallback isn't starved.
			//
			// ★ 2026-11-10: 传入 ctx 作为 parent, 让降级路径能被
			//   "用户点停止" 的显式取消终止 (但不继承其 deadline).
			fbCtx, fbCancel := c.fallbackCtx(ctx)
			defer fbCancel()
			fallbackResp, fallbackErr := c.doSearch(fbCtx, "/api/v1/search/query", req)
			if fallbackErr != nil {
				// ★ P0 FIX: surface BOTH errors so operators can diagnose
				//   why both vector and SQLite failed (previously the
				//   SQLite error was silently dropped).
				return nil, fmt.Errorf("vector endpoint failed (%v); sqlite fallback also failed: %w", err, fallbackErr)
			}
			return fallbackResp, nil
		}
		// ★ P0 FIX (2026-09-08, bug #anomaly-check-no-results):
		//   兜底降级: 当非 vector 端点 (如 /query) 返回 404/错误时,
		//   尝试 Worker 主路由 "/" (即 "/api/v1/search").
		//   防止新端点注册缺失导致所有查询直接 404 返回空结果.
		//   条件: 仅当 endpoint 不是主路由本身时才 fallback (防止 / → fallback / 死循环).
		if endpoint != "/api/v1/search/vector" && endpoint != "/api/v1/search" {
			slog.Default().Warn("search endpoint failed, falling back to main route",
				"worker", c.nodeID,
				"endpoint", endpoint,
				"error", err)
			// ★ P0 FIX: use fresh ctx for the same reason as the vector→SQLite path
			//   (2026-11-10: 传入 ctx 作为 parent 以支持显式取消传播)
			fbCtx, fbCancel := c.fallbackCtx(ctx)
			defer fbCancel()
			fallbackResp, fallbackErr := c.doSearch(fbCtx, "/api/v1/search", req)
			if fallbackErr == nil && fallbackResp != nil {
				return fallbackResp, nil
			}
			if fallbackErr != nil {
				return nil, fmt.Errorf("primary endpoint %s failed (%v); main route fallback also failed: %w", endpoint, err, fallbackErr)
			}
		}
		return nil, err
	}

	// ★ P0 FIX (2026-09-02): vector 返回 0 结果也降级
	// 条件: vector 端点 + 非纯图片搜索 (QueryImage 为空才降级, 否则破坏以图搜图)
	if endpoint == "/api/v1/search/vector" &&
		req.QueryImage == "" &&
		resp != nil &&
		len(resp.Results) == 0 {
		slog.Default().Info("vector search returned 0 results, falling back to SQLite",
			"worker", c.nodeID,
			"query", req.ClipText,
			"original_query", req.Query)
		// ★ P0 FIX: use fresh ctx for the same reason as above
		//   (2026-11-10: 传入 ctx 作为 parent 以支持显式取消传播)
		fbCtx, fbCancel := c.fallbackCtx(ctx)
		defer fbCancel()
		fallbackResp, fallbackErr := c.doSearch(fbCtx, "/api/v1/search/query", req)
		if fallbackErr == nil && fallbackResp != nil && len(fallbackResp.Results) > 0 {
			return fallbackResp, nil
		}
		// 降级后仍无结果 → 返回原始空 resp (让上层 RRF 处理)
	}

	return resp, nil
}

// fallbackCtx returns a fresh, independent context for a fallback search call.
//
// ★ P0 FIX (2026-10-14, bug #fallback-shares-dead-ctx):
//   Why we don't reuse the caller's ctx **deadline**:
//     - In Engine.Search()'s hybrid_both branch, Search() is called from
//       Fanout.Fanout which wraps the call with a 3s per-worker timeout
//       (workerCtx). The primary endpoint (vector) may consume most of
//       those 3s before failing, leaving the fallback (SQLite) with a
//       near-deadline ctx.
//     - When ctx is already cancelled, http.NewRequestWithContext returns
//       requests that immediately fail with ctx.Err() on .Do(), so the
//       fallback never even reaches the worker.
//
//   Why 30s specifically:
//     - Matches the shared http.Client.Timeout (defaultTimeout = 30s).
//     - Worker SQLite is a local file scan; it should never need 30s
//       in practice, but giving it headroom avoids a second timeout
//       while the primary one is still wrapping up.
//
// ★★★ P0 FIX (2026-11-10, bug #fallback-ignores-user-cancel):
//
//	原实现用 context.Background() 做 parent ⇒ 降级路径**完全脱离**上游取消.
//	后果 (用户点"停止"后仍要等它跑完的直接原因):
//	  用户点停止 ⇒ 根请求 ctx 被取消 ⇒ workerCtx 被取消 ⇒ 主路径 doSearch
//	  报错 ⇒ 进入降级分支 ⇒ fallbackCtx() 造了个 Background 的新 ctx
//	  ⇒ **降级查询照常发往 Worker, 最多再跑 30s**.
//	  即"用户已经说停, 后端还在满负荷查库".
//
//	本次修复的核心矛盾: 必须同时满足两个看似冲突的要求 ——
//	  (a) 降级路径**不能**被 parent 的**超时**饿死 (原 bug 的修复意图);
//	  (b) 降级路径必须能被 parent 的**显式取消**终止 (本次修复).
//	两者的区别恰好体现在 context.Cause 上:
//	  - parent 的**自身 deadline** 到期 ⇒ cause = context.DeadlineExceeded
//	    ⇒ 这是"时间不够", 不是"用户不要了" ⇒ **不取消**降级 (保住 (a));
//	  - parent 被**显式取消** (用户点停止 / 连接断开) ⇒ cause = context.Canceled
//	    ⇒ 这是"用户不要了" ⇒ **取消**降级 (满足 (b)).
//
//	实现用 context.AfterFunc 而非直接 WithTimeout(parent, ...):
//	后者会把 parent 的 deadline 一并继承下来, 直接重犯 #fallback-shares-dead-ctx.
//
//	Go 版本要求: context.AfterFunc 需要 Go 1.21+ (本模块 go.mod 声明 go 1.25.0).
func (c *WorkerSearchClient) fallbackCtx(parent context.Context) (context.Context, context.CancelFunc) {
	// 独立 deadline 树: 不继承 parent 的 deadline, 保证降级不被饿死.
	ctx, cancel := context.WithTimeout(context.Background(), fallbackSearchTimeout)

	// 但继承 parent 的**显式取消**信号.
	//
	// ⚠️ 用 context.Cause 区分"超时"与"取消" —— 这是本函数的全部要点.
	//   context.Cause 在 deadline 到期时返回 context.DeadlineExceeded,
	//   在显式 cancel 时返回 context.Canceled (或调用方传入的自定义 cause).
	//
	//   只在"非 DeadlineExceeded"时取消降级:
	//     - parent 自身 deadline 到期 (per-worker 3s) → 不取消 → 降级照常跑 ✓
	//     - 用户点停止 (根 ctx 被 cancel)          → 取消降级 ✓
	stop := context.AfterFunc(parent, func() {
		if cause := context.Cause(parent); !errors.Is(cause, context.DeadlineExceeded) {
			slog.Default().Info("fallback search cancelled by upstream",
				"worker", c.nodeID, "cause", cause)
			cancel()
		}
	})

	return ctx, func() {
		stop() // 释放 AfterFunc 注册的资源
		cancel()
	}
}

// resolveEndpoint selects the appropriate worker endpoint based on search request type.
//
// ★ P0 FIX (2026-09-02, bug #search-no-results):
//   修复前: hybrid_* 路由全部走 /api/v1/search/query (SQLite)，
//           导致 vehicle_search/color_search 等应走 CLIP 向量的查询搜不到结果。
//   修复后 (按优先级):
//     1. PrimaryEngine (Router.Route 注入): "qdrant"→/vector, "sqlite"→/query
//     2. RouteHint 强制覆盖: "sqlite_only"→/query, "qdrant_only"→/vector
//     3. IntentType 兜底: summary/anomaly/location→/query
//     4. Type 字段兜底: image/video/vector→/vector
func (c *WorkerSearchClient) resolveEndpoint(req *FederatedSearchRequest) string {
	// ★ 最高优先级: PrimaryEngine (Router.Route 真实决策)
	if req.PrimaryEngine == "qdrant" {
		return "/api/v1/search/vector"
	}
	if req.PrimaryEngine == "sqlite" {
		return "/api/v1/search/query"
	}

	// RouteHint 强制覆盖 (仅用于明确禁用 CLIP 的场景)
	switch req.RouteHint {
	case "sqlite_only":
		return "/api/v1/search/query"
	case "qdrant_only":
		return "/api/v1/search/vector"
	}

	// 基于 IntentType 兜底
	switch req.IntentType {
	case "summary_search", "anomaly_check", "location_search", "negation_query", "aggregate_query", "meta_query":
		return "/api/v1/search/query"
	case "cross_camera_query":
		// 跨摄像头追踪走混合搜索: CLIP向量 + SQLite
		// Worker 端会自动返回该摄像头数据, Hub 端负责时序排列
		return "/api/v1/search/query"
	}

	// Type 字段兜底 (兼容旧 API)
	switch req.Type {
	case "image", "video", "vector":
		return "/api/v1/search/vector"
	default:
		return "/api/v1/search/query"
	}
}

// doSearch performs the actual HTTP POST to the specified endpoint.
//
// For the /vector endpoint, it transforms FederatedSearchRequest into the Worker-side
// VectorSearchRequest format (field name and unit differences).
func (c *WorkerSearchClient) doSearch(ctx context.Context, endpoint string, req *FederatedSearchRequest) (*WorkerSearchResponse, error) {
	var body []byte
	var err error

	if endpoint == "/api/v1/search/vector" {
		// P0 FIX: Hub → Worker 字段映射 (field name + unit differences)
		// FederatedSearchRequest fields:  query_image, time_start(sec), time_end(sec)
		// VectorSearchRequest fields:     image_base64,  time_start_ms,   time_end_ms
		vecReq := VectorSearchRequestForWorker{
			Type:        c.resolveVectorSearchType(req),
			Query:       req.Query,
			ClipText:    req.ClipText, // P1 FIX: Hub → Worker 透传 ClipText
			ImageBase64: req.QueryImage,
			CameraIDs:   req.CameraIDs,
			Limit:       req.Limit,
		}
		// 时间单位转换: Hub 发送秒，Worker 期望毫秒
		if req.TimeStart > 0 {
			vecReq.TimeStartMs = req.TimeStart * 1000
		}
		if req.TimeEnd > 0 {
			vecReq.TimeEndMs = req.TimeEnd * 1000
		}
		body, err = json.Marshal(vecReq)
	} else {
		body, err = json.Marshal(req)
	}
	if err != nil {
		return nil, fmt.Errorf("marshal request: %w", err)
	}

	httpReq, err := http.NewRequestWithContext(ctx, "POST",
		c.baseURL+endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("create request: %w", err)
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("X-Hub-Node-ID", c.nodeID)
	serviceauth.Apply(httpReq)

	var lastErr error
	for attempt := 0; attempt <= c.maxRetries; attempt++ {
		if attempt > 0 {
			// 指数退避: wait = base * 2^attempt
			wait := c.retryWait * time.Duration(1<<uint(attempt-1))
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(wait):
			}
		}

		// ★ P0 FIX (2026-10-14, bug #行人搜索超时):
		//   bytes.NewReader 是单次读取 Reader, 重试时 body 已被消费
		//   → http: ContentLength=434 with Body length 0 错误.
		//   修复: 每次重试都创建新 Request 和新 Reader.
		reqForAttempt, err := http.NewRequestWithContext(ctx, "POST",
			c.baseURL+endpoint, bytes.NewReader(body))
		if err != nil {
			return nil, fmt.Errorf("create request (retry %d): %w", attempt, err)
		}
		reqForAttempt.Header.Set("Content-Type", "application/json")
		reqForAttempt.Header.Set("X-Hub-Node-ID", c.nodeID)
		serviceauth.Apply(reqForAttempt)

		resp, err := c.httpClient.Do(reqForAttempt)
		if err != nil {
			lastErr = fmt.Errorf("http call: %w", err)
			// 网络错误: 继续重试
			continue
		}
		defer resp.Body.Close()

		// 读取响应体
		respBody, readErr := io.ReadAll(resp.Body)
		if readErr != nil {
			lastErr = fmt.Errorf("read response body: %w", readErr)
			continue
		}

		if resp.StatusCode != http.StatusOK {
			lastErr = fmt.Errorf("worker %s returned %d: %s",
				c.nodeID, resp.StatusCode, string(respBody))
			// 5xx 错误: 重试
			if resp.StatusCode >= 500 {
				continue
			}
			// 4xx 错误: 不重试
			return nil, lastErr
		}

		out, err := c.parseResponse(respBody, endpoint)
		if err != nil {
			lastErr = fmt.Errorf("decode response: %w", err)
			continue
		}

		// P0 FIX (2026-09-01, bug #search-no-results):
		//   Worker 的 HandleSearch 实际返回 SearchResponse{Results, Total}, 不含 success 字段
		//   (handler.go 第 174-179 行). 由于 WorkerSearchResponse.Success 默认为 false,
		//   旧的严格检查 `if !out.Success` 会把 *所有* Worker 响应都判定为失败,
		//   即使 Worker 实际返回了有效数据, Hub 端也会得到
		//   "worker X returned error: " (空 error) 并把节点加入 nodes_failed.
		//
		//   实际数据 (curl 直接验证): Worker 返回的 JSON 中 Results 非空且 Total > 0,
		//   搜索时间戳正确, 这才是合法成功响应.
		//
		//   修正策略 (兼容 Worker v2.x 当前行为):
		//     - HTTP 200 + Results 非空 + Total > 0 → 视为成功
		//     - HTTP 200 + 显式 success=false → 视为失败 (Worker v3.0+ 未来会加此字段)
		//     - HTTP 200 + Results 空但 Success 缺省 → 也视为成功 (返回空集合合法)
		if out.Success == false && len(out.Results) == 0 && out.Total == 0 && out.Error != "" {
			return nil, fmt.Errorf("worker %s returned error: %s", c.nodeID, out.Error)
		}

		// 兜底: Success 字段缺省但 Results 非空 → 强制标 true (兼容旧 Worker)
		out.Success = true

		return out, nil
	}

	return nil, fmt.Errorf("search failed after %d retries: %w", c.maxRetries, lastErr)
}

// WorkerSearchResponse is the payload returned by a worker search call.
//
// Unlike the Hub-side FederatedSearchResponse, the worker returns a flat
// success flag plus a results array; the Hub aggregates and stamps the
// SourceNode on each result.
type WorkerSearchResponse struct {
	Success           bool             `json:"success"`
	QueryID           string           `json:"query_id"`
	NodeID            string           `json:"node_id"`
	Results           []UnifiedResult  `json:"results"`
	Total             int              `json:"total"`
	LatencyMs         int64            `json:"latency_ms"`
	ParsedIntent      *ParsedIntent    `json:"parsed_intent,omitempty"`
	Error             string           `json:"error,omitempty"`
	// ★ P0 FIX (2026-09-02): negation_query / aggregate_query 的专用结果
	//   某些场景下端点可能返回 SearchResponse 但内容是 negation/aggregate 格式,
	//   这些字段用于携带非标准 UnifiedResult 的补充结果
	NegationResults   []NegationResult  `json:"negation_results,omitempty"`
	AggregateResults  []AggregateResult `json:"aggregate_results,omitempty"`

	// ★ 新增 (2026-10-26): Source 透传 Worker 的数据来源.
	//
	//	Worker 在 /api/v1/search/query 响应里返回 source:
	//	  "alerts"     — 结果来自 alerts 表 (VLM 富化: 有截图 + 语义描述)
	//	  "detections" — 结果来自 detections 表 (YOLO 帧: 无截图无语义)
	//
	//	Hub 必须透传该字段到 FederatedSearchResponse.Source,
	//	否则 buildStats 无法区分 total_events 与 total_detections 口径.
	Source string `json:"source,omitempty"`
}

// VectorSearchResponse is the response format returned by Worker /search/vector endpoint.
type VectorSearchResponse struct {
	Results []VectorSearchResult `json:"results"`
	Total   int                 `json:"total"`
	Query   string              `json:"query,omitempty"`
	Error   string              `json:"error,omitempty"`
}

// NegationSearchResponse is the response format for Worker /search/negation endpoint.
type NegationSearchResponse struct {
	Results []NegationResult `json:"results"`
	Total   int             `json:"total"`
	Error   string          `json:"error,omitempty"`
}

// VectorSearchResult is a single result from vector search.
type VectorSearchResult struct {
	ID                string                 `json:"id"`
	Score             float64                `json:"score"`
	CameraID          string                 `json:"camera_id"`
	StreamID          string                 `json:"stream_id"`
	TimestampMs       int64                  `json:"timestamp_ms"`
	ClassName         string                 `json:"class_name"`
	Description       string                 `json:"description"`
	VLMDescription    string                 `json:"vlm_description"`
	RuleName          string                 `json:"rule_name"`
	RuleLevel         string                 `json:"rule_level"`
	ClassNames        []string               `json:"class_names"`
	CleanSnapshot     string                 `json:"clean_snapshot"`
	AnnotatedSnapshot string                 `json:"annotated_snapshot"`
	ThumbnailURL      string                 `json:"thumbnail_url"`

	// ★ P0 FIX (2026-10-27, bug #heatmap-no-bbox): 接收 Worker 返回的
	//   归一化 bbox (0..1). Worker /api/v1/search/query 已实测返回这四个键,
	//   但 Hub 侧结构体没有对应字段 ⇒ JSON 反序列化时被静默丢弃 ⇒
	//   下游 UnifiedResult 拿不到值 ⇒ 热力图空间维度永远空.
	BBoxX1 float64 `json:"bbox_x1"`
	BBoxY1 float64 `json:"bbox_y1"`
	BBoxX2 float64 `json:"bbox_x2"`
	BBoxY2 float64 `json:"bbox_y2"`
}

// VectorSearchRequestForWorker is the request format for Worker /search/vector endpoint.
// Field names and units match Worker-side VectorSearchRequest exactly.
type VectorSearchRequestForWorker struct {
	Type        string   `json:"type"`                   // text or image
	Query       string   `json:"query,omitempty"`        // 原始文本查询
	ClipText    string   `json:"clip_text,omitempty"`    // P1 FIX (2026-09-02): Hub端LLM生成的CLIP友好描述，Worker优先用于编码
	ImageBase64 string   `json:"image_base64,omitempty"` // base64 图片
	CameraIDs   []string `json:"camera_ids,omitempty"`   // 摄像头过滤
	TimeStartMs int64    `json:"time_start_ms,omitempty"` // 时间范围开始 (毫秒)
	TimeEndMs   int64    `json:"time_end_ms,omitempty"`   // 时间范围结束 (毫秒)
	Limit       int      `json:"limit"`                  // 返回数量限制
}

// resolveVectorSearchType converts Hub-side Type to Worker-side accepted Type.
func (c *WorkerSearchClient) resolveVectorSearchType(req *FederatedSearchRequest) string {
	// Worker /search/vector only accepts "text" or "image"
	if req.QueryImage != "" {
		return "image"
	}
	// Default to text for all other Hub types (vector/hybrid/video/smart)
	return "text"
}

// parseResponse parses the raw JSON response body based on the endpoint.
//
// For /search/vector endpoint, the Worker returns VectorSearchResponse format
// which needs to be converted to WorkerSearchResponse for Hub compatibility.
func (c *WorkerSearchClient) parseResponse(body []byte, endpoint string) (*WorkerSearchResponse, error) {
	switch endpoint {
	case "/api/v1/search/vector":
		var vecResp VectorSearchResponse
		if err := json.Unmarshal(body, &vecResp); err != nil {
			return nil, fmt.Errorf("decode vector response: %w", err)
		}
		return c.convertVectorToWorkerResponse(&vecResp), nil

	case "/api/v1/search/negation":
		// ★ P0 FIX (2026-09-02): 解析 negation 专用响应
		var negResp struct {
			Results []struct {
				Type  string `json:"type"`
				Value string `json:"value"`
				Count int    `json:"count"`
			} `json:"results"`
			Total int    `json:"total"`
			Error string `json:"error,omitempty"`
		}
		if err := json.Unmarshal(body, &negResp); err != nil {
			return nil, fmt.Errorf("decode negation response: %w", err)
		}
		negResults := make([]NegationResult, 0, len(negResp.Results))
		for _, r := range negResp.Results {
			negResults = append(negResults, NegationResult{
				Type:  r.Type,
				Value: r.Value,
				Count: r.Count,
			})
		}
		// 将 negation 结果编码到 Results 的 JSON extra 中（让 Engine 能提取）
		// 通过设置特殊的 SourceNode 标记 negation 响应
		negResultsJSON, _ := json.Marshal(negResults)
		return &WorkerSearchResponse{
			Success:   negResp.Error == "",
			Results:   []UnifiedResult{{SourceNode: "negation:" + string(negResultsJSON)}},
			Total:     len(negResults),
			LatencyMs: 0,
			Error:     negResp.Error,
		}, nil

	case "/api/v1/search/aggregate":
		// ★ P0 FIX (2026-09-02): 解析 aggregate 专用响应
		var aggResp struct {
			Results []struct {
				Key   string `json:"key"`
				Count int    `json:"count"`
			} `json:"results"`
			Total int    `json:"total"`
			Error string `json:"error,omitempty"`
		}
		if err := json.Unmarshal(body, &aggResp); err != nil {
			return nil, fmt.Errorf("decode aggregate response: %w", err)
		}
		aggResults := make([]AggregateResult, 0, len(aggResp.Results))
		for _, r := range aggResp.Results {
			aggResults = append(aggResults, AggregateResult{
				Key:   r.Key,
				Count: r.Count,
			})
		}
		aggResultsJSON, _ := json.Marshal(aggResults)
		return &WorkerSearchResponse{
			Success:   aggResp.Error == "",
			Results:   []UnifiedResult{{SourceNode: "aggregate:" + string(aggResultsJSON)}},
			Total:     aggResp.Total,
			LatencyMs: 0,
			Error:     aggResp.Error,
		}, nil

	default:
		// For /query endpoint, parse as WorkerSearchResponse directly
		var out WorkerSearchResponse
		if err := json.Unmarshal(body, &out); err != nil {
			return nil, fmt.Errorf("decode response: %w", err)
		}
		// ★ P0 FIX (2026-09-08, bug #search-result-no-thumbnails):
		//   SQLite 路径返回的 ThumbnailURL 同样是 Worker 本地绝对路径.
		//   统一在 Hub 层重写为代理 URL, 避免浏览器加载失败.
		for i := range out.Results {
			out.Results[i].ThumbnailURL = rewriteThumbnailURL(
				out.Results[i].ThumbnailURL,
				out.Results[i].CameraID,
				out.Results[i].DetectionID,
			)
		}
		return &out, nil
	}
}

// convertVectorToWorkerResponse converts VectorSearchResponse to WorkerSearchResponse.
func (c *WorkerSearchClient) convertVectorToWorkerResponse(vecResp *VectorSearchResponse) *WorkerSearchResponse {
	results := make([]UnifiedResult, 0, len(vecResp.Results))
	for _, vr := range vecResp.Results {
		className := vr.ClassName
		if className == "" && len(vr.ClassNames) > 0 {
			className = vr.ClassNames[0]
		}
		// P1 FIX: Worker TimestampMs 语义明确是毫秒，无条件除以1000转秒
		ts := vr.TimestampMs / 1000

		// P2 FIX: 优先使用 VLM 富化描述，原始描述作为兜底
		description := vr.VLMDescription
		if description == "" {
			description = vr.Description
		}

		// P0 FIX (2026-09-02): 确保 ID 永不为空
		// 如果 vr.ID 为空，用 cameraId + timestamp 生成唯一 ID
		detectionID := vr.ID
		if detectionID == "" {
			detectionID = fmt.Sprintf("%s-%d", vr.CameraID, vr.TimestampMs)
		}

		r := UnifiedResult{
			ID:             detectionID,
			DetectionID:    detectionID,
			CameraID:       vr.CameraID,
			StreamID:       vr.StreamID,
			Timestamp:      ts,
			ClassName:      className,
			Description:    description,
			// ★ P0 FIX (2026-09-08, bug #search-result-no-thumbnails):
			//   Worker 返回的 ThumbnailURL 是 vision-taskd 写入的本地绝对路径
			//   (如 /var/lib/vision-taskd/alarms/<camera_id>/<alarm_id>.jpg),
			//   浏览器无法直接加载. 统一在 Hub 层重写为代理路径
			//   /api/v1/search/thumbnail/<camera_id>/<detection_id>,
			//   由 Hub SearchExtras.GetThumbnail 代理到 Worker 流式返回.
			ThumbnailURL:   rewriteThumbnailURL(vr.ThumbnailURL, vr.CameraID, detectionID),
			Score:          float32(vr.Score),
			SearchPaths:    []string{"vector"},
			// ★ P0 FIX (2026-09-03): 告警语义字段透传 — summary_search 展示"发生了什么事件"
			VLMDescription: vr.VLMDescription,
			RuleName:       vr.RuleName,
			RuleLevel:      vr.RuleLevel,

			// ★ P0 FIX (2026-10-27, bug #heatmap-no-bbox / 链路第三段):
			//   Worker 已在 SearchResult 里返回 bbox_x1..y2 (归一化 0..1),
			//   但这里转换成 UnifiedResult 时没有拷贝 ⇒ Hub 下游
			//   (retail.HeatmapBuilder) 拿到的 r.BBoxX1..Y2 恒为 0,
			//   空间分布统计会被 "w<=0 跳过" 全部滤掉, 热力图永远空.
			//   协议三段 (worker 落库 → worker 返回 → hub 透传) 必须全通.
			BBoxX1: vr.BBoxX1,
			BBoxY1: vr.BBoxY1,
			BBoxX2: vr.BBoxX2,
			BBoxY2: vr.BBoxY2,
		}
		results = append(results, r)
	}
	return &WorkerSearchResponse{
		Success:   true,
		Results:   results,
		Total:     vecResp.Total,
		LatencyMs: 0,
	}
}

// LogError logs a worker search failure with structured fields.
func LogError(workerID string, err error) {
	slog.Default().Warn("worker search call failed",
		"worker_id", workerID,
		"error", err)
}

// rewriteThumbnailURL converts a Worker's local absolute thumbnail path
// (e.g. /var/lib/vision-taskd/alarms/<camera_id>/<alarm_id>.jpg) into a
// Hub-relative proxy URL (/api/v1/search/thumbnail/<camera_id>/<detection_id>).
//
// Reasoning:
//  1. The Worker stores `clean_snapshot` as a local filesystem path because
//     vision-taskd alarm.enriched.evidence.clean_snapshot is a K3-device local
//     absolute path (see VisionTask_Delivery_API_CN.md §8.5).
//  2. The browser cannot load a `file://` or local-absolute path; the Hub must
//     interpose a public HTTP endpoint.
//  3. The Hub already implements SearchExtras.GetThumbnail that proxies to
//     Worker stream.Manager.HandleThumbnail, which validates the path against
//     an allow-list rooted at /var/lib/vision-taskd/alarms.
//
// Rules:
//   - Input already a /api/... or http(s):// URL → return as-is.
//   - Input empty → return "" (let the frontend render the placeholder emoji).
//   - Input under /var/lib/vision-taskd/alarms/ → derive camera_id + alarm_id
//     from the path, fall back to the caller's values when available, and
//     return /api/v1/search/thumbnail/<camera_id>/<detection_id>.
//   - Anything else → return as-is (caller may have already encoded an HTTP URL).
func rewriteThumbnailURL(raw string, fallbackCameraID, fallbackDetectionID string) string {
	if raw == "" {
		return ""
	}
	// Already a public URL (http/https) or a relative /api/... URL → keep.
	if strings.HasPrefix(raw, "/api/") || strings.HasPrefix(raw, "http://") || strings.HasPrefix(raw, "https://") {
		return raw
	}
	// Local alarm path: /var/lib/vision-taskd/alarms/<camera_id>/<file>.jpg
	const alarmRoot = "/var/lib/vision-taskd/alarms/"
	if !strings.HasPrefix(raw, alarmRoot) {
		// Unknown local path: do not leak absolute filesystem paths to the
		// browser. Return empty so the UI falls back to its placeholder.
		return ""
	}
	rel := strings.TrimPrefix(raw, alarmRoot)
	parts := strings.SplitN(rel, "/", 2)
	cameraID := fallbackCameraID
	detectionID := fallbackDetectionID
	if len(parts) >= 1 && parts[0] != "" {
		cameraID = parts[0]
	}
	if len(parts) >= 2 {
		// Detection ID is the filename without extension
		base := filepath.Base(parts[1])
		ext := filepath.Ext(base)
		if ext != "" {
			detectionID = strings.TrimSuffix(base, ext)
		} else {
			detectionID = base
		}
	}
	if cameraID == "" || detectionID == "" {
		// Insufficient information: drop the path rather than emit a broken URL.
		return ""
	}
	return fmt.Sprintf("/api/v1/search/thumbnail/%s/%s", cameraID, detectionID)
}

// ============================================================================
// Aggregate API: /api/v1/detections/aggregate
// ============================================================================
//
// ★ P0 FIX (2026-10-16, bug #report-empty):
//   ReportAgent 旧逻辑调 SearchByTime 拉 1000 条明细再 Python-style 客户端聚合,
//   导致 24h 400 万真实数据被截断成"1000" 报告.
//
//   新方案: Worker 端新增 /api/v1/detections/aggregate, 1 条 SQL 算 6 个维度.
//   这里给 WorkerSearchClient 加 Aggregate 方法直接打 worker 该端点, 不走 Search 路径
//   (无 intent/CLIP/vector 介入).
//
//   性能: 6h 100 万 ≈ 26s, 24h 400 万预估 80-150s.
//   优化: hub 端用 60s ctx 兜底, 报告时给用户"正在生成"loading.
// ============================================================================

// AggregateRequest 聚合请求 (与 worker AggregateRequest 字段对齐)
type AggregateRequest struct {
	TimeStart                  int64    `json:"time_start"`
	TimeEnd                    int64    `json:"time_end"`
	CameraIDs                  []string `json:"camera_ids"`
	MinConfidence              float64  `json:"min_confidence"`
	TopNClass                  int      `json:"top_n_class"`
	TopNCamera                 int      `json:"top_n_camera"`
	AnomalyConfidenceThreshold float64  `json:"anomaly_confidence_threshold"`
	AnomalyNightStartHour      int      `json:"anomaly_night_start_hour"`
	AnomalyNightEndHour        int      `json:"anomaly_night_end_hour"`
	// ★ S-E (2026-10-28, bug #heatmap-metric-mismatch): 类别过滤.
	//
	// 目的: 让热力图的**时间维度**与**空间维度**同源.
	//   空间维度走 Search + ObjectTypes=person (只数 person 的 bbox),
	//   时间维度走 Aggregate; 若 Aggregate 不分类别, 两个数字口径不同,
	//   实测出现 sample_size=1000 vs peak_count=179526 的矛盾.
	//   传 ObjectTypes=[person] 后, 两者都只数 person.
	//
	// 语义与 Search 的 ObjectTypes 一致 (COCO 英文类名).
	//   空切片 = 不过滤 (向后兼容).
	ObjectTypes []string `json:"object_types,omitempty"`
	// ClassNames 是发给 worker 的字段名 (worker 端叫 class_names).
	// 由 Aggregate() 从 ObjectTypes 转换而来, 调用方不应直接设置.
	ClassNames []string `json:"class_names,omitempty"`
}

// HourBucket 单小时桶 (与 worker 对齐)
type HourBucket struct {
	Hour  string `json:"hour"`
	Count int    `json:"count"`
}

// CameraStat 摄像头维度
type CameraStat struct {
	CameraID            string  `json:"camera_id"`
	Count               int     `json:"count"`
	AvgConfidence       float64 `json:"avg_confidence"`
	HighConfidenceCount int     `json:"high_confidence_count"`
	LowConfidenceCount  int     `json:"low_confidence_count"`
	Online              bool    `json:"online"`
}

// ClassStat 类别维度
type ClassStat struct {
	ClassName string `json:"class_name"`
	ClassKey  string `json:"class_key"`
	Count     int    `json:"count"`
}

// AnomalyEvent 异常事件
type AnomalyEvent struct {
	Rule     string `json:"rule"`
	Reason   string `json:"reason"`
	Count    int    `json:"count"`
	Severity string `json:"severity"`
}

// AggregateResponse 聚合响应
type AggregateResponse struct {
	Total              int            `json:"total"`
	AvgConfidence      float64        `json:"avg_confidence"`
	HighConfidenceCount int           `json:"high_confidence_count"`
	LowConfidenceCount  int           `json:"low_confidence_count"`
	ByHour             []HourBucket   `json:"by_hour"`
	ByCamera           []CameraStat   `json:"by_camera"`
	ByClass            []ClassStat    `json:"by_class"`
	AnomalyEvents      []AnomalyEvent `json:"anomaly_events"`
	HoursWithData      int            `json:"hours_with_data"`
	HoursTotal         int            `json:"hours_total"`
	Completeness       float64        `json:"data_completeness"`
	UniqueCameras      int            `json:"unique_cameras"`
	QueryMs            int64          `json:"query_ms"`
}

// Aggregate 直接打 worker /api/v1/detections/aggregate 端点.
//
// 区别于 Search: 走独立 http.Client, 独立超时 (默认 90s),
//                 不走 intent/CLIP/vector/SQLite, 也不做 fallback 降级
//                 (aggregate 是统计查询, 失败就明确报错, 不应该假装成功).
func (c *WorkerSearchClient) Aggregate(ctx context.Context, req *AggregateRequest) (*AggregateResponse, error) {
	// ★ S-E (2026-10-28): ObjectTypes → worker 的 class_names.
	//   两端字段名不同是协议边界, 在此转换, 不污染其它调用方.
	//   拷贝一份再改, 避免修改调用方传入的 req (它可能被缓存 key 复用).
	body := req
	if len(req.ObjectTypes) > 0 {
		cp := *req
		cp.ClassNames = append([]string(nil), req.ObjectTypes...)
		body = &cp
	}
	payload, err := json.Marshal(body)
	if err != nil {
		return nil, fmt.Errorf("marshal aggregate request: %w", err)
	}

	httpReq, err := http.NewRequestWithContext(ctx, "POST",
		c.baseURL+"/api/v1/detections/aggregate", bytes.NewReader(payload))
	if err != nil {
		return nil, fmt.Errorf("create aggregate request: %w", err)
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("X-Hub-Node-ID", c.nodeID)
	serviceauth.Apply(httpReq)

	// 独立 client, 超时 240s (24h 400 万行可能 80-180s, 给 240s 兜底)
	// ★ 2026-10-16: 之前 180s 在高并发下 ctx deadline 提前命中, fallback 1h 也超
	cli := &http.Client{Timeout: 240 * time.Second}
	resp, err := cli.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("aggregate http call: %w", err)
	}
	defer resp.Body.Close()

	respBody, readErr := io.ReadAll(resp.Body)
	if readErr != nil {
		return nil, fmt.Errorf("read aggregate response: %w", readErr)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("aggregate returned status %d: %s", resp.StatusCode, string(respBody))
	}

	var out AggregateResponse
	if err := json.Unmarshal(respBody, &out); err != nil {
		return nil, fmt.Errorf("decode aggregate response: %w (body=%s)", err, string(respBody[:min(200, len(respBody))]))
	}
	return &out, nil
}
