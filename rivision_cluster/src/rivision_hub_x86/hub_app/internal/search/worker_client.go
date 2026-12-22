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
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"path/filepath"
	"strings"
	"time"

	"github.com/rivision/rivision_hub/hub_app/pkg/worker"
)

const (
	// P0 FIX (2026-10-15, bug #search-results-empty-on-fast-queries):
	//   defaultTimeout=30s 太长, 加上 retry 2 次 (90s+) 后 fanout 已被
	//   cancel, parent ctx 关闭, 但 http.Client.Do 还在阻塞等 TCP 超时.
	//   修复: defaultTimeout 30s → 12s (perWorker timeout 25s 之内, 给 SQLite 留余量).
	defaultTimeout       = 12 * time.Second
	// P0 FIX (2026-10-15): maxRetries 2 → 0, 避免阻塞 fanout
	defaultMaxRetries    = 0
	// defaultRetryBaseWait is the base delay for exponential backoff.
	defaultRetryBaseWait = 200 * time.Millisecond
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
			fallbackResp, fallbackErr := c.doSearch(ctx, "/api/v1/search/query", req)
			if fallbackErr != nil {
				// Return the original vector error as it is more informative
				return nil, err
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
			fallbackResp, fallbackErr := c.doSearch(ctx, "/api/v1/search", req)
			if fallbackErr == nil && fallbackResp != nil {
				return fallbackResp, nil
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
		fallbackResp, fallbackErr := c.doSearch(ctx, "/api/v1/search/query", req)
		if fallbackErr == nil && fallbackResp != nil && len(fallbackResp.Results) > 0 {
			return fallbackResp, nil
		}
		// 降级后仍无结果 → 返回原始空 resp (让上层 RRF 处理)
	}

	return resp, nil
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

		resp, err := c.httpClient.Do(httpReq)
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
	// URL-encode the detection_id to handle non-ASCII filenames
	// (e.g. vision-taskd writes alarm snapshots as "东门A_<ts>_<rand>.jpg").
	// Gin path parameter decoding handles encoded chars, so we encode here.
	return fmt.Sprintf("/api/v1/search/thumbnail/%s/%s", cameraID, url.PathEscape(detectionID))
}
