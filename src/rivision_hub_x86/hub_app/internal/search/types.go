/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    types.go
 * @Brief     :    Defines the public request, response, and option types for Hub federated search.
 * @History   :
 *    2026-08-10 注释补全
 *------------------------------------------------------------------------------
 */

package search

import "github.com/rivision/rivision_hub/hub_app/pkg/searchproto"

// Re-exported shared types from pkg/searchproto.
type (
	TimeRange     = searchproto.TimeRange
	ParsedIntent  = searchproto.ParsedIntent
	UnifiedResult = searchproto.UnifiedResult
)

// FederatedSearchRequest is the Hub-side request payload for federated search.
//
// P0 Fix: 新增 CleanedQuery/ObjectTypes/VehicleType 字段，用于透传给 Worker 做精确 SQL 过滤。
// P2 Fix: 新增 AfterTimestamp 字段，支持游标分页（替代 OFFSET 避免性能问题）。
type FederatedSearchRequest struct {
	Query         string   `json:"query"`           // 原始查询
	Type          string   `json:"type"`             // smart/text/vector/hybrid
	QueryImage    string   `json:"query_image"`      // base64 图像
	CameraIDs     []string `json:"camera_ids"`        // 摄像头过滤
	TimeStart     int64    `json:"time_start"`       // 时间范围开始
	TimeEnd       int64    `json:"time_end"`         // 时间范围结束
	Limit         int      `json:"limit"`            // 返回数量限制
	Offset        int      `json:"offset"`            // 旧版分页偏移（向后兼容）
	AfterTimestamp int64    `json:"after_timestamp,omitempty"` // P2 Fix: 游标分页时间戳
	Options       Options  `json:"options"`           // 搜索选项
	// P0 Fix: 从 Hub LLM 意图解析透传的结构化信息
	// CleanedQuery: 清理后的纯语义查询（去掉时间/地点/颜色等噪声词）
	CleanedQuery string `json:"cleaned_query,omitempty"`
	// ObjectTypes: 对象类型数组（COCO 类名），用于 SQL 精确过滤
	// 示例: ["bicycle"] → WHERE class_name IN ('bicycle')
	ObjectTypes []string `json:"object_types,omitempty"`
	// VehicleType: 车辆/物品类型（单值），用于 fallback
	// 示例: "bicycle", "car", "person"
	VehicleType string `json:"vehicle_type,omitempty"`
	// ClipText: 经 LLM 转写/规则兜底后用于 CLIP 编码的友好描述 (P0 FIX 2026-09-02)
	// 用于解决 "今天有什么事情发生" 等 CLIP 不擅长的查询, 经 LLM 转为
	// "场景画面描述" 后走 clip_text 编码, 与 Qdrant 中 vision 向量互检索
	ClipText string `json:"clip_text,omitempty"`
	// RouteHint: Router.Route() 决策出的搜索路径 (P0 FIX 2026-09-02)
	// Worker 端 worker_client.resolveEndpoint 读取该字段决定调哪个端点.
	// 可选值: "sqlite_only" / "hybrid_clip_text_first" /
	//        "hybrid_sqlite_first" / "hybrid_both"
	RouteHint string `json:"route_hint,omitempty"`
	// PrimaryEngine: Router.Route() 决策的主搜索引擎 (P0 FIX 2026-09-02)
	// resolveEndpoint 优先于 RouteHint 读取此字段来决定端点:
	//   - "qdrant": 走 /api/v1/search/vector (CLIP 文本/图片向量搜索)
	//   - "sqlite": 走 /api/v1/search/query (SQLite LIKE 搜索)
	PrimaryEngine string `json:"primary_engine,omitempty"`
	// IntentType: 透传的 Intent 分类 (P0 FIX 2026-09-02)
	// 可选值: "summary_search" / "anomaly_check" / "vehicle_search" / ...
	// Worker 端读取后可用于日志/本地策略
	IntentType string `json:"intent_type,omitempty"`
	// Industry: 调用方指定的行业 ID (P1 FIX 2026-09-02)
	// 用于切换 PromptManager 使用的行业模板: security/healthcare/agriculture/
	// manufacturing/retail. 空值使用默认 industry (security).
	Industry string `json:"industry,omitempty"`
}

// Options configures the Hub-side federated search pipeline.
//
// EnableLLMRerank runs only on the Hub side, reusing the Hub's existing LLM
// infrastructure (intent parsing, RAG, video summary).
type Options struct {
	EnableClip           bool `json:"enable_clip"`
	EnableLLMRerank      bool `json:"enable_llm_rerank"`
	EnableFederated      bool `json:"enable_federated"`
	// ★ P0 FIX (2026-09-02): LLM 语义二判开关
	// 启用后，对 CLIP 召回的候选帧进行 Qwen-VL 多模态 LLM 二判，
	// 过滤抽象语义（如"争吵/可疑"），提升准确率
	// 注意: 需要部署 Qwen-VL 多模态模型，当前仅支持 OpenAI-compatible API
	EnableLLMSemanticFilter bool `json:"enable_llm_semantic_filter"`
}

// FederatedSearchResponse is the Hub-side aggregated response for federated search.
type FederatedSearchResponse struct {
	Query        string          `json:"query"`
	Results      []UnifiedResult `json:"results"`
	Total        int             `json:"total"`
	LatencyMs    int64           `json:"latency_ms"`
	NodesQueried int             `json:"nodes_queried"`
	NodesFailed  []string        `json:"nodes_failed,omitempty"`
	ParsedIntent *ParsedIntent   `json:"parsed_intent,omitempty"`
	// ★ P0 FIX (2026-09-02): negation_query / aggregate_query 的专用响应
	// 当 IntentType 为 "negation_query" 时，Results=[]，NegationResults 非空
	NegationResults []NegationResult `json:"negation_results,omitempty"`
	// 当 IntentType 为 "aggregate_query" 时，Results=[]，AggregateResults 非空
	AggregateResults []AggregateResult `json:"aggregate_results,omitempty"`
	// 当 IntentType 为 "meta_query" 时，Results=[]，MetaResponse 非空
	MetaResponse *MetaQueryResponse `json:"meta_response,omitempty"`
}

// MetaQueryResponse Meta 查询响应 (P0 FIX 2026-09-02)
//
// 场景: "有什么优化建议" / "最近有什么问题" / "如何改进"
// 由 LLM Agent 分析历史数据后生成结构化建议
type MetaQueryResponse struct {
	Summary      string         `json:"summary"`                // 总结
	Suggestions  []string      `json:"suggestions"`           // 优化建议列表
	DataInsights []DataInsight  `json:"data_insights,omitempty"` // 数据洞察
	Alerts       []string      `json:"alerts,omitempty"`      // 发现的告警/异常
}

// DataInsight 数据洞察
type DataInsight struct {
	Metric  string `json:"metric"`   // 指标名
	Value   string `json:"value"`   // 指标值
	Insight string `json:"insight"` // 解读
}

// NegationResult 否定查询结果 (P0 FIX 2026-09-02)
type NegationResult struct {
	Type  string `json:"type"`  // "camera" | "time_bucket"
	Value string `json:"value"` // camera_id 或 "YYYY-MM-DD HH:00"
	Count int    `json:"count"` // 该摄像头/时段的检测记录总数
}

// AggregateResult 聚合统计结果 (P0 FIX 2026-09-02)
type AggregateResult struct {
	Key   string `json:"key"`   // 分组键: "2026-09-02 14:00" / "cam-001" / "person"
	Count int    `json:"count"` // 该分组的记录数
}

// MultiModalQuery is a multi-modal query combining text, image, and video.
//
// P1-OPT: 新增 CleanedQuery/ObjectTypes/VehicleType 字段。
type MultiModalQuery struct {
	TextQuery   string    `json:"text_query"`   // 文本查询
	ImageBase64 string    `json:"image_base64"` // 可选: base64 图片
	VideoBase64 string    `json:"video_base64"` // 可选: base64 视频
	Weights     Weights   `json:"weights"`      // 各模态权重
	Options     Options   `json:"options"`      // 搜索选项 (EnableLLMRerank 等)
	CameraIDs   []string  `json:"camera_ids"`
	TimeStart   int64     `json:"time_start"`
	TimeEnd     int64     `json:"time_end"`
	Limit       int       `json:"limit"`
	// P1-OPT: 透传给 Worker 的精确过滤信息
	CleanedQuery  string   `json:"cleaned_query,omitempty"`
	ObjectTypes   []string `json:"object_types,omitempty"`
	VehicleType   string   `json:"vehicle_type,omitempty"`
}

// Weights represent the relative weights of each modality in a multi-modal search.
//
// Default weights are Text=0.3, Image=0.4, Video=0.3. The total does not
// need to equal 1.0 because Normalize will rescale.
type Weights struct {
	TextWeight   float64 `json:"text_weight"`   // 文本权重, 默认 0.3
	ImageWeight  float64 `json:"image_weight"`  // 图片权重, 默认 0.4
	VideoWeight  float64 `json:"video_weight"`  // 视频权重, 默认 0.3
}

// DefaultWeights returns the default modality weights (Text=0.3, Image=0.4, Video=0.3).
func DefaultWeights() Weights {
	return Weights{
		TextWeight:   0.3,
		ImageWeight:  0.4,
		VideoWeight:  0.3,
	}
}

// Normalize returns a copy of w with weights rescaled so that their sum is 1.0.
func (w Weights) Normalize() Weights {
	total := w.TextWeight + w.ImageWeight + w.VideoWeight
	if total <= 0 {
		return DefaultWeights()
	}
	return Weights{
		TextWeight:  w.TextWeight / total,
		ImageWeight: w.ImageWeight / total,
		VideoWeight: w.VideoWeight / total,
	}
}

// MultiModalSearchRequest is the Hub-side request for multi-modal search.
//
// ⚠️ 不可同时嵌入 FederatedSearchRequest 与 MultiModalQuery: 两者在同层
// 含有同名 JSON 字段 (options/camera_ids/time_start/time_end/limit/
// cleaned_query/object_types/vehicle_type), encoding/json 会把这些字段
// 整体静默丢弃, 导致 wire 行为不可预期.
//
// 这里保留 FederatedSearchRequest 作为基底 (它已包含上述全部同名字段),
// 只显式补出 MultiModalQuery 独有的多模态字段。
type MultiModalSearchRequest struct {
	FederatedSearchRequest
	TextQuery   string  `json:"text_query"`
	ImageBase64 string  `json:"image_base64"`
	VideoBase64 string  `json:"video_base64"`
	Weights     Weights `json:"weights"`
}

// MultiModalSearchResponse is the Hub-side response for multi-modal search.
type MultiModalSearchResponse struct {
	FederatedSearchResponse
	WeightsUsed Weights `json:"weights_used"`
}

// SearchType enumerates the supported search types.
type SearchType string

const (
	SearchTypeSmart   SearchType = "smart"
	SearchTypeText    SearchType = "text"
	SearchTypeImage   SearchType = "image"
	SearchTypeVideo   SearchType = "video"
	SearchTypeHybrid  SearchType = "hybrid"
	SearchTypeMulti   SearchType = "multi" // 多模态融合搜索
)
