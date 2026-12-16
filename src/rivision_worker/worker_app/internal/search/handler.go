/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    handler.go
 * @Package   :    node
 *------------------------------------------------------------------------------
 */
package search

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/rivision/rivision_worker/worker_app/internal/store/sqlite"
	"github.com/rivision/rivision_worker/worker_app/internal/vector"
	"github.com/rivision/rivision_worker/worker_app/internal/visiontask"
	"github.com/rivision/rivision_worker/worker_app/pkg/logger"
)

// Handler 搜索处理器
type Handler struct {
	dbStore   *sqlite.Store
	vectorMgr *vector.Manager
	vtClient  *visiontask.Client
	// P2 (2026-10-13): 关键词+向量混合搜索器
	// main 包通过 SetHybridSearch 注入, 导出字段让 main 包可访问
	HybridSearch *HybridSearch
	// 向量数据库 collection 名称（由 main.go 在 NewHandler 后注入，确保与 main.go EnsureCollection 一致）
	// P1 Fix: 修复硬编码 "alarms" 与 EnsureCollection("rivision") 不一致的问题
	vectorCollection string

	// previewProvider 提供流播放 URL（mp4/hls/flv/ws）,
	// 由 main.go 在 NewHandler 后注入 streamMgr.GetStreamPlaybackURLs,
	// 用于 GET /api/v1/search/video-preview/:id 返回 detection 对应 stream 的预览 URL.
	// 注入式接口而非直接依赖 stream 包,避免 import 循环.
	previewProvider PreviewURLProvider
}

// PreviewURLProvider 是获取流播放 URL 的最小接口（由 stream.Manager 实现）。
type PreviewURLProvider interface {
	GetStreamPlaybackURLs(streamID string) map[string]string
}

// NewHandler 创建搜索处理器
func NewHandler(dbStore *sqlite.Store, vectorMgr *vector.Manager, vtClient *visiontask.Client) *Handler {
	return &Handler{
		dbStore:          dbStore,
		vectorMgr:        vectorMgr,
		vtClient:         vtClient,
		vectorCollection: "alarms", // 默认值，待 main.go 注入
	}
}

// SetVectorCollection 由 main.go 注入配置的 collection 名称，确保搜索与 upsert 使用同一 collection
func (h *Handler) SetVectorCollection(collection string) {
	h.vectorCollection = collection
}

// SetHybridSearch 由 main.go 注入混合搜索器 (P2, 2026-10-13)
// 注入后 /api/v1/search/hybrid 路由生效，支持关键词+向量混合自然语言搜索
func (h *Handler) SetHybridSearch(hs *HybridSearch) {
	h.HybridSearch = hs
}

// SetPreviewProvider 由 main.go 注入 streamMgr,使 HandleVideoPreview 能查询 playback URLs.
// 不注入时 HandleVideoPreview 仍返回 200 + 空 preview_url,但前端能识别 fallback 标识.
func (h *Handler) SetPreviewProvider(p PreviewURLProvider) {
	h.previewProvider = p
}

// SearchRequest 搜索请求
// P0 Fix: 扩展字段支持 Hub 意图解析结果的透传
// - CleanedQuery: 清理后的语义查询（去除了时间/地点/颜色等噪声词）
// - ObjectTypes: COCO 类名数组，用于精确 SQL 过滤
// - VehicleType: 单一车辆类型（兼容旧接口）
// - AfterTimestamp: 游标分页时间戳（替代 Offset，解决 OFFSET 性能问题）
type SearchRequest struct {
	Query          string   `json:"query"`                     // 原始查询（向后兼容）
	CleanedQuery   string   `json:"cleaned_query,omitempty"`   // 清理后的语义查询
	CameraIDs      []string `json:"camera_ids"`                // 摄像头过滤
	ObjectTypes    []string `json:"object_types,omitempty"`    // COCO 类名精确过滤
	VehicleType    string   `json:"vehicle_type,omitempty"`    // 单一车辆类型
	TimeStart      int64    `json:"time_start"`                // 时间范围开始
	TimeEnd        int64    `json:"time_end"`                  // 时间范围结束
	Limit          int      `json:"limit"`                     // 返回数量限制
	Offset         int      `json:"offset"`                    // 旧版分页偏移（向后兼容）
	AfterTimestamp int64    `json:"after_timestamp,omitempty"` // 游标分页：上一页最后一条的时间戳
	// ★ P0 FIX (2026-09-02): Hub 透传的查询意图类型，用于 Worker 端路由分发
	IntentType string `json:"intent_type,omitempty"`
	// ★ P0 FIX (2026-10-23, bug #at-mention-intent-responsibility 收尾):
	//
	//	显式指示"本次查询不应做任何文本过滤" (只按时间/摄像头/类别筛).
	//
	//	为何必须有这个字段 (而不能只靠 cleaned_query 为空):
	//	  本文件下面的 Search() 逻辑是:
	//	      queryText := req.CleanedQuery
	//	      if queryText == "" && req.Query != "" { queryText = req.Query }
	//	  即 CleanedQuery 为空时会**回退到原始 Query**.
	//	  于是 Hub 侧 Route().ForceNoText=true (summary_search / anomaly_check)
	//	  明明想关闭文本过滤, 却被这个回退逻辑绕过:
	//	  query="执行" → LIKE '%执行%' → 0 结果.
	//
	//	NoTextFilter=true 时, **不回退**, 彻底关闭文本过滤.
	//
	//	默认 false = 保持既有行为 (向后兼容, 零回归).
	NoTextFilter bool `json:"no_text_filter,omitempty"`
}

// SearchResponse 搜索响应 (P0 FIX 2026-09-02)
//
//	支持 negation_query / aggregate_query 复用本端点，
//	NegationResults / AggregateResults 字段用于携带非 UnifiedResult 的补充结果
type SearchResponse struct {
	Results          []sqlite.SearchResult    `json:"results"`
	Total            int                      `json:"total"`
	NegationResults  []sqlite.NegationResult  `json:"negation_results,omitempty"`
	AggregateResults []sqlite.AggregateResult `json:"aggregate_results,omitempty"`

	// ★ 新增 (2026-10-26): Source 标明本次结果的**数据来源**, 供 Hub 摘要与前端区分口径.
	//
	//	取值:
	//	  "alerts"     — 来自 alerts 表 (VLM 富化的告警事件, 有截图+语义描述).
	//	                 此时 len(Results) 语义 = **事件数**.
	//	  "detections" — 来自 detections 表 (YOLO 检测帧, 无截图无语义).
	//	                 此时 len(Results) 语义 = **检出次数/检测框数**, 不是事件数.
	//
	//	为什么必须区分: 旧代码下游直接拿 len(Results) 当 total_events 展示,
	//	  在 detections 路径下会把"一帧里的多个检测框"说成"多个事件"
	//	  (实测 10 条结果 timestamp 完全相同), 造成数字虚高与语义误导.
	Source string `json:"source,omitempty"`
}

// VectorSearchRequest 向量搜索请求
type VectorSearchRequest struct {
	// 搜索类型: "text" (以文搜图) 或 "image" (以图搜图)
	Type string `json:"type" binding:"required,oneof=text image"`

	// 当 Type=text 时使用
	Query string `json:"query,omitempty"`

	// ★ P1 FIX (2026-09-02, bug #cliptext-missing):
	//   ClipText: Hub 端 LLM 生成的 CLIP 友好描述
	//   优先级: ClipText > Query (ClipText 已经过 LLM 转写, 更适合 cn-clip 空间)
	//   用于处理 "今天有什么事情发生" 这类 Hub LLM 转 "场景中活动的人" 后
	//   调用 clip_text 编码, 与 Qdrant 中 vision 向量互检索
	ClipText string `json:"clip_text,omitempty"`

	// 当 Type=image 时使用 (base64 编码的图片)
	ImageBase64 string `json:"image_base64,omitempty"`

	// 可选: 指定摄像头过滤
	CameraIDs []string `json:"camera_ids,omitempty"`

	// ★ P0 FIX (2026-09-02): 排除类名过滤
	// 场景: "有车但没有人" → ClassNames=["car"], ExcludeClasses=["person"]
	//       "排除停车场区域的白色车辆" → ClassNames=["car"], ExcludeClasses=[], CameraIDs 排除
	// 对应 Qdrant must_not filter, 排除特定 class_name 的结果
	ExcludeClasses []string `json:"exclude_classes,omitempty"`

	// 时间范围 (Unix 时间戳，毫秒)
	TimeStartMs int64 `json:"time_start_ms,omitempty"`
	TimeEndMs   int64 `json:"time_end_ms,omitempty"`

	// 返回数量限制
	Limit int `json:"limit"`

	// CLIP 模型引用
	Model visiontask.ModelRef `json:"model,omitempty"`

	// 是否返回向量
	IncludeVector bool `json:"include_vector,omitempty"`
}

// VectorSearchResponse 向量搜索响应
type VectorSearchResponse struct {
	Results []VectorSearchResult `json:"results"`
	Total   int                  `json:"total"`
	Query   string               `json:"query,omitempty"`
}

// VectorSearchResult 向量搜索结果
type VectorSearchResult struct {
	ID                string                 `json:"id"`
	Score             float64                `json:"score"`
	CameraID          string                 `json:"camera_id"`
	StreamID          string                 `json:"stream_id"`
	TimestampMs       int64                  `json:"timestamp_ms"`
	ClassName         string                 `json:"class_name"`
	Description       string                 `json:"description"`
	VLMDescription    string                 `json:"vlm_description"`    // VLM 富化描述
	RuleName          string                 `json:"rule_name"`          // 告警规则名称
	RuleLevel         string                 `json:"rule_level"`         // 告警级别
	ClassNames        []string               `json:"class_names"`        // 检测类别列表
	CleanSnapshot     string                 `json:"clean_snapshot"`     // 原始告警图片
	AnnotatedSnapshot string                 `json:"annotated_snapshot"` // 标注告警图片
	ThumbnailURL      string                 `json:"thumbnail_url"`
	Vector            []float32              `json:"vector,omitempty"`
	Payload           map[string]interface{} `json:"payload,omitempty"`

	// ★ P0 FIX (2026-10-27, bug #heatmap-no-bbox): 向量检索也要返回 bbox.
	//   Hub 的搜索主路径是向量检索, 若这里不返回, 即便 detections 表与
	//   Qdrant payload 都有 bbox, Hub 仍然拿不到 ⇒ 热力图空间维度恒空.
	BBoxX1 float64 `json:"bbox_x1,omitempty"`
	BBoxY1 float64 `json:"bbox_y1,omitempty"`
	BBoxX2 float64 `json:"bbox_x2,omitempty"`
	BBoxY2 float64 `json:"bbox_y2,omitempty"`
}

// SimilarImagesRequest 相似图片搜索请求
type SimilarImagesRequest struct {
	// 查询图片 (base64 编码)
	ImageBase64 string `json:"image_base64" binding:"required"`

	// 可选: 指定摄像头过滤
	CameraIDs []string `json:"camera_ids,omitempty"`

	// 时间范围
	TimeStartMs int64 `json:"time_start_ms,omitempty"`
	TimeEndMs   int64 `json:"time_end_ms,omitempty"`

	// 返回数量限制
	Limit int `json:"limit"`

	// CLIP 模型引用
	Model visiontask.ModelRef `json:"model,omitempty"`
}

// SimilarImagesResponse 相似图片搜索响应
type SimilarImagesResponse struct {
	Results []SimilarImageResult `json:"results"`
	Total   int                  `json:"total"`
}

// SimilarImageResult 相似图片结果
type SimilarImageResult struct {
	ID           string  `json:"id"`
	Score        float64 `json:"score"`
	CameraID     string  `json:"camera_id"`
	StreamID     string  `json:"stream_id"`
	TimestampMs  int64   `json:"timestamp_ms"`
	ThumbnailURL string  `json:"thumbnail_url"`
}

// 默认 CLIP 模型
var defaultClipModel = visiontask.ModelRef{
	ModelID: "cn-clip-k3",
	Version: "local-1",
}

// NegationSearchRequest 否定查询请求 (P0 FIX 2026-09-02)
//
// 场景: "今天哪个摄像头没有检测到人" / "没有车经过的时段"
// NegTarget: "camera" 或 "time_bucket"
// NegSubject: 否定的主体类名（COCO 英文）
// NegQualifier: 限定的类名（如"只有人"时为 "person"）
// BucketMinutes: time_bucket 模式下每桶分钟数，默认 60
type NegationSearchRequest struct {
	NegTarget     string   `json:"neg_target"`               // "camera" | "time_bucket"
	NegSubject    string   `json:"neg_subject,omitempty"`    // COCO 英文类名
	NegQualifier  string   `json:"neg_qualifier,omitempty"`  // 限定的类名
	TimeStartMs   int64    `json:"time_start_ms,omitempty"`  // 时间范围开始 (毫秒)
	TimeEndMs     int64    `json:"time_end_ms,omitempty"`    // 时间范围结束 (毫秒)
	CameraIDs     []string `json:"camera_ids,omitempty"`     // 摄像头过滤
	BucketMinutes int      `json:"bucket_minutes,omitempty"` // 时间桶分钟数，默认 60
	Limit         int      `json:"limit,omitempty"`          // 返回数量限制
}

// NegationSearchResponse 否定查询响应
type NegationSearchResponse struct {
	Results []sqlite.NegationResult `json:"results"`
	Total   int                     `json:"total"`
}

// AggregateSearchRequest 聚合统计请求 (P0 FIX 2026-09-02)
//
// 场景: "过去一周每小时人流量" / "哪个区域告警最多" / "每天检测数量"
// GroupBy: "hour" | "day" | "camera" | "class"
type AggregateSearchRequest struct {
	GroupBy     string   `json:"group_by"`                // "hour" | "day" | "camera" | "class"
	TimeStartMs int64    `json:"time_start_ms,omitempty"` // 时间范围开始 (毫秒)
	TimeEndMs   int64    `json:"time_end_ms,omitempty"`   // 时间范围结束 (毫秒)
	ClassNames  []string `json:"class_names,omitempty"`   // COCO 英文类名过滤
	CameraIDs   []string `json:"camera_ids,omitempty"`    // 摄像头过滤
	Limit       int      `json:"limit,omitempty"`         // TOP-K 返回数量
}

// AggregateSearchResponse 聚合统计响应
type AggregateSearchResponse struct {
	Results []sqlite.AggregateResult `json:"results"`
	Total   int                      `json:"total"`
}

// HandleSearch 处理 FTS 搜索请求
//
// ★ P0 FIX (2026-09-02, bug #negation-aggregate-unreachable):
//
//	negation_query / aggregate_query 在 Hub 端 resolveEndpoint 路由到 /api/v1/search/query,
//	但之前 Worker 端 HandleSearch 只走 SQLite LIKE 搜索，不处理 negation/aggregate 语义.
//	修复: HandleSearch 接收 IntentType 字段，根据类型分发到对应后端方法.
func (h *Handler) HandleSearch(c *gin.Context) {
	var req SearchRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(400, gin.H{"error": err.Error()})
		return
	}

	if req.Limit <= 0 {
		req.Limit = 20
	}
	// ★ P0 FIX (2026-10-15, bug #search-result-cap-too-low):
	//   旧值 100 太低, 1h 时间窗下 person/car 类目动辄 5万+ 条检测, 全部被压成同一秒.
	//   提到 1000 给后续时间分布去重留余量, 同时避免 N+1 JOIN 把 worker 拖到 5s+ 上限.
	if req.Limit > 1000 {
		req.Limit = 1000
	}

	ctx := c.Request.Context()

	// ★ P0 FIX: 根据 IntentType 分发到专用后端
	switch req.IntentType {
	case "negation_query":
		// 否定查询: "没有人的摄像头" / "没有车的时段"
		negResults, err := h.HandleNegationSearchInline(ctx, &req)
		if err != nil {
			c.JSON(500, gin.H{"error": err.Error()})
			return
		}
		c.JSON(200, SearchResponse{
			NegationResults: negResults,
			Total:           len(negResults),
		})
		return

	case "aggregate_query":
		// 聚合查询: "过去一周每小时人流量" / "最多告警的摄像头"
		aggResults, _, err := h.HandleAggregateSearchInline(ctx, &req)
		if err != nil {
			c.JSON(500, gin.H{"error": err.Error()})
			return
		}
		c.JSON(200, SearchResponse{
			AggregateResults: aggResults,
			Total:            len(aggResults),
		})
		return

	default:
		// ★ 新增 (2026-10-26): 语义类查询 → 优先查 alerts (有图 + 有 VLM 描述).
		//
		// 依据 (生产实测):
		//   detections 是 YOLO 帧: thumbnail_url/description 恒空, 同帧多类拆成多行.
		//     旧路径返回的 10 条结果 timestamp 完全相同、缩略图全空 → 前端"查看"必然禁用.
		//   alerts 有 VLM 富化: 20 万条中 99.9% 带截图, 54.7% 带自然语言描述.
		//
		// 策略: alerts 有结果就返回 alerts, **不回退 detections**.
		//   诚实返回空 (见下) 优于用无语义的检测框冒充"事件" ——
		//   后者正是"用户看到 10 条却什么都看不出来"的病根.
		//
		// 排除: negation/aggregate 已在上面的 case 分支返回; 其余 (含 general/alert/
		//   occurrence 等) 都按语义查询处理.
		if alertResults, aerr := h.SearchAlertsWithFallback(ctx, &req); aerr != nil {
			// alerts 查询本身失败 (非"0 结果") → 记录并回退到原路径, 保证可用性
			logger.Warn().Err(aerr).Str("query", req.Query).
				Msg("HandleSearch: alerts path failed, falling back to detections")
		} else if len(alertResults) > 0 {
			c.JSON(200, SearchResponse{
				Results: alertResults,
				Total:   len(alertResults),
				Source:  "alerts",
			})
			return
		} else if h.preferAlertsOnly(&req) {
			// 语义类查询且 alerts 无命中 → 明确返回空, 不拿 detections 充数
			c.JSON(200, SearchResponse{
				Results: nil,
				Total:   0,
				Source:  "alerts",
			})
			return
		}

		// 标准搜索: SQLite LIKE 或 SQLite FTS
		results, err := h.Search(ctx, &req)
		if err != nil {
			c.JSON(500, gin.H{"error": err.Error()})
			return
		}
		c.JSON(200, SearchResponse{
			Results: results,
			Total:   len(results),
			Source:  "detections",
		})
		return
	}
}

// preferAlertsOnly 判断该查询是否应当"只认 alerts, 不回退 detections".
//
// ★ 新增 (2026-10-26).
//
// 返回 true 的情形: 纯语义/事件类查询 —— 用户问的是"发生了什么",
//
//	答案只能来自 VLM 富化的告警. 此时返回 detections (YOLO 帧, 无图无语义)
//	等于欺骗用户: 界面显示有结果, 点开什么都没有.
//
// 返回 false 的情形: 需要检测框粒度的查询 —— 如按具体类别枚举
//
//	("所有车"), 这类查询 detections 是更完整的数据源 (含 confidence/bbox).
func (h *Handler) preferAlertsOnly(req *SearchRequest) bool {
	// 有类别过滤时, detections 的 bbox/confidence 更精确, 允许回退.
	// (注: alerts.title 也能按类别过滤, 但粒度粗且无置信度)
	if len(req.ObjectTypes) > 0 {
		return false
	}
	// 事件/告警/通用语义查询 → 只认 alerts
	switch req.IntentType {
	case "occurrence_query", "alert_search", "summary_search",
		"anomaly_check", "behavior_analysis", "general_search", "":
		return true
	}
	return true
}

// SearchAlertsWithFallback 执行告警搜索, 并做入参适配.
//
// ★ 新增 (2026-10-26): 把 SearchRequest 的字段映射到 sqlite.SearchQuery.
// 单独抽出的原因: 便于单测, 也便于后续 occurrence_query 直接复用.
func (h *Handler) SearchAlertsWithFallback(ctx context.Context, req *SearchRequest) ([]sqlite.SearchResult, error) {
	if h.dbStore == nil {
		return nil, nil
	}
	q := &sqlite.SearchQuery{
		Query:          "",
		CameraIDs:      req.CameraIDs,
		ClassNames:     req.ObjectTypes,
		TimeStart:      req.TimeStart,
		TimeEnd:        req.TimeEnd,
		Limit:          req.Limit,
		Offset:         req.Offset,
		AfterTimestamp: req.AfterTimestamp,
	}
	// 事件查询不做文本过滤: 用户问"发生了什么"时不应把告警按关键词筛掉.
	// 但若用户确实带了语义关键词 (如"穿红衣服的人"), 则用关键词过滤 message.
	if !req.NoTextFilter {
		q.Query = req.Query
	}
	return h.dbStore.SearchAlerts(ctx, q)
}

// HandleNegationSearchInline 执行否定查询（HandleSearch 内联版，避免重复路由）
func (h *Handler) HandleNegationSearchInline(ctx context.Context, req *SearchRequest) ([]sqlite.NegationResult, error) {
	// 时间范围: 优先用 req.TimeStart/End，否则降级到 Query 中的时间
	ts, te := req.TimeStart, req.TimeEnd
	if ts == 0 && req.Query != "" {
		// 从查询中提取时间 (复用 IntentParser 解析逻辑)
		// 直接从 req.TimeStart/End 传入即可
	}

	// 解析 NegSubject 和 NegTarget
	negSubject := "person" // 默认
	negTarget := "camera"
	// 如果 req.ObjectTypes 不为空，取第一个作为 negSubject
	if len(req.ObjectTypes) > 0 {
		negSubject = req.ObjectTypes[0]
	}
	// 如果查询中有 "时段" 关键词，设置 negTarget=time_bucket
	// (由 Hub IntentParser 预先提取, 此处按 negSubject 检测)
	if strings.Contains(req.Query, "时段") || strings.Contains(req.Query, "时间") {
		negTarget = "time_bucket"
	}

	return h.dbStore.NegationSearch(ctx, &sqlite.NegQuery{
		NegTarget:     negTarget,
		NegSubject:    negSubject,
		TimeStart:     ts,
		TimeEnd:       te,
		CameraIDs:     req.CameraIDs,
		BucketMinutes: 60,
		Limit:         req.Limit,
	})
}

// HandleAggregateSearchInline 执行聚合查询（HandleSearch 内联版）
func (h *Handler) HandleAggregateSearchInline(ctx context.Context, req *SearchRequest) ([]sqlite.AggregateResult, int, error) {
	groupBy := "hour" // 默认
	if strings.Contains(req.Query, "摄像头") || strings.Contains(req.Query, "区域") {
		groupBy = "camera"
	} else if strings.Contains(req.Query, "每天") || strings.Contains(req.Query, "每日") {
		groupBy = "day"
	} else if strings.Contains(req.Query, "类") || strings.Contains(req.Query, "类型") {
		groupBy = "class"
	}

	return h.dbStore.AggregateSearch(ctx, &sqlite.AggregateQuery{
		GroupBy:    groupBy,
		TimeStart:  req.TimeStart,
		TimeEnd:    req.TimeEnd,
		ClassNames: req.ObjectTypes,
		CameraIDs:  req.CameraIDs,
		Limit:      req.Limit,
	})
}

// Search 执行 FTS 搜索
// P0 Fix: 支持 CleanedQuery/ObjectTypes/VehicleType 精确过滤
// P2 Fix: 支持 AfterTimestamp 游标分页
func (h *Handler) Search(ctx context.Context, req *SearchRequest) ([]sqlite.SearchResult, error) {
	if h.dbStore == nil {
		return nil, nil
	}

	// 优先级: CleanedQuery > Query
	// P0 Fix (2026-10-09, bug #search-text-weak):
	//   Hub 透传的 CleanedQuery 已由 intent.buildCleanedQuery 清理了时间/位置/语气词,
	//   保留了颜色词(如"黑色")和 VehicleType(如"宝马"), 适合 SQLite LIKE 搜索.
	//   当 CleanedQuery 为空时,fallback 到原始 Query(包含颜色等完整语义)继续搜索,
	//   确保用户输入"黑色宝马"时颜色词不会被丢弃.
	// 三个场景:
	//   1. cleaned_query 有值 → 用 cleaned_query (正常意图搜索)
	//   2. cleaned_query="" 且 query="" → 无文本过滤 (summary_search 等)
	//   3. cleaned_query="" 且 query 有值 → fallback 到 query (保留颜色等语义)
	//
	// ★ P0 FIX (2026-10-23, bug #at-mention-intent-responsibility 收尾):
	//   新增第 0 优先级: no_text_filter=true → **不��何文本过滤**.
	//
	//   为何需要: 场景 3 的回退逻辑会把 Hub 侧 ForceNoText=true 的意图
	//   (summary_search / anomaly_check) 悄悄绕过:
	//     Hub: CleanedQuery="" (想关闭文本过滤) + Query="执行"
	//     Worker: 回退到 Query="执行" → LIKE '%执行%' → 0 结果
	//   对 "不添加任何文本条件" 的意图 (摘要/异常检查), 文本过滤本身
	//   就是**错的** —— 摘要要的是时间窗内的全部事件, 不是含"执行"二字的事件.
	//
	//   NoTextFilter 是 Hub 显式下发的契约, 优先级高于上述回退.
	queryText := req.CleanedQuery
	if !req.NoTextFilter && queryText == "" && req.Query != "" {
		// CleanedQuery 为空但原始 query 有值 → fallback 到原始 query
		queryText = req.Query
	}
	if req.NoTextFilter {
		// 显式要求: 不做文本过滤.
		queryText = ""
	}

	// ObjectTypes 与 VehicleType 合并作为精确过滤
	classNames := req.ObjectTypes
	if req.VehicleType != "" && len(classNames) == 0 {
		classNames = []string{req.VehicleType}
	}

	// 时间戳单位转换: Hub 发送秒，SQLite 存储秒
	// 如果 time_start/time_end > 1e12 说明是毫秒，需要转换
	timeStart := req.TimeStart
	timeEnd := req.TimeEnd
	if timeStart > 1e12 {
		timeStart = timeStart / 1000
	}
	if timeEnd > 1e12 {
		timeEnd = timeEnd / 1000
	}

	results, err := h.dbStore.Search(ctx, &sqlite.SearchQuery{
		Query:          queryText,
		CameraIDs:      req.CameraIDs,
		ClassNames:     classNames,
		TimeStart:      timeStart,
		TimeEnd:        timeEnd,
		Limit:          req.Limit,
		Offset:         req.Offset,
		AfterTimestamp: req.AfterTimestamp,
	})
	// ★ P0 FIX (2026-10-10, bug #sqlite-database-malformed):
	//   任意 SQLite 错误都尝试 fallback 到无文本搜索.
	//   场景: worker.db 1.2GB 存在 B-tree 损坏, LIKE 搜索触发,
	//         但 detectSQLiteCorruption 可能漏检 (错误消息变体).
	//   收益: 用户至少拿到时间/类名过滤后的 alarm + detection.
	//   fallback 条件: 有 error 且 queryText 非空 (表示用户发了文本搜索).
	//
	// ★★★ P0 FIX (2026-10-15, bug #fallback-strips-query-text):
	//   旧代码 Query: "" 会让 fallback 变成纯 class_name+time 过滤, 返回最近 100 条
	//                 同一秒的 detection (聚合到 ORDER BY DESC LIMIT 100 末尾).
	//                 当主查询因 ctx cancel/timeout 失败时, 用户从 LIKE 降级反而拿到更差结果.
	//   修复: fallback 保留 queryText 让 store.Search 重试一次 LIKE.
	if err != nil && queryText != "" {
		logger.Warn().Err(err).Str("query", queryText).Msg("sqlite search error, falling back to retry with same query")
		return h.dbStore.Search(ctx, &sqlite.SearchQuery{
			Query:          queryText, // 保留文本, 让 store 走 LIKE 路径重试
			CameraIDs:      req.CameraIDs,
			ClassNames:     classNames,
			TimeStart:      timeStart,
			TimeEnd:        timeEnd,
			Limit:          req.Limit,
			Offset:         req.Offset,
			AfterTimestamp: req.AfterTimestamp,
		})
	}
	return results, err
}

// HandleNegationSearch 处理否定查询请求 (P0 FIX 2026-09-02)
//
// 场景: "今天哪个摄像头没有检测到人" / "没有车经过的时段"
// 路径: POST /api/v1/search/negation
func (h *Handler) HandleNegationSearch(c *gin.Context) {
	var req NegationSearchRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(400, gin.H{"error": err.Error()})
		return
	}

	if req.Limit <= 0 {
		req.Limit = 50
	}
	if req.Limit > 200 {
		req.Limit = 200
	}
	if req.NegTarget == "" {
		req.NegTarget = "camera"
	}
	if req.BucketMinutes <= 0 {
		req.BucketMinutes = 60
	}

	// 时间戳单位转换
	timeStart := req.TimeStartMs
	timeEnd := req.TimeEndMs
	if timeStart > 1e12 {
		timeStart = timeStart / 1000
	}
	if timeEnd > 1e12 {
		timeEnd = timeEnd / 1000
	}

	ctx := c.Request.Context()
	results, err := h.dbStore.NegationSearch(ctx, &sqlite.NegQuery{
		NegTarget:     req.NegTarget,
		NegSubject:    req.NegSubject,
		NegQualifier:  req.NegQualifier,
		TimeStart:     timeStart,
		TimeEnd:       timeEnd,
		CameraIDs:     req.CameraIDs,
		BucketMinutes: req.BucketMinutes,
		Limit:         req.Limit,
	})
	if err != nil {
		c.JSON(500, gin.H{"error": err.Error()})
		return
	}

	c.JSON(200, NegationSearchResponse{
		Results: results,
		Total:   len(results),
	})
}

// HandleAggregateSearch 处理聚合统计请求 (P0 FIX 2026-09-02)
//
// 场景: "过去一周每小时人流量" / "哪个区域告警最多" / "每天检测数量"
func (h *Handler) HandleAggregateSearch(c *gin.Context) {
	var req AggregateSearchRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(400, gin.H{"error": err.Error()})
		return
	}

	if req.Limit <= 0 {
		req.Limit = 50
	}
	if req.Limit > 200 {
		req.Limit = 200
	}

	// 时间戳单位转换
	timeStart := req.TimeStartMs
	timeEnd := req.TimeEndMs
	if timeStart > 1e12 {
		timeStart = timeStart / 1000
	}
	if timeEnd > 1e12 {
		timeEnd = timeEnd / 1000
	}

	ctx := c.Request.Context()
	results, total, err := h.dbStore.AggregateSearch(ctx, &sqlite.AggregateQuery{
		GroupBy:    req.GroupBy,
		TimeStart:  timeStart,
		TimeEnd:    timeEnd,
		ClassNames: req.ClassNames,
		CameraIDs:  req.CameraIDs,
		Limit:      req.Limit,
	})
	if err != nil {
		c.JSON(500, gin.H{"error": err.Error()})
		return
	}

	c.JSON(200, AggregateSearchResponse{
		Results: results,
		Total:   total,
	})
}

// HandleVectorSearch 处理向量搜索请求 (以文搜图/以图搜图)
//  2. 构造 Qdrant filter (camera_id / timestamp_ms), 防止大范围向量召回
func (h *Handler) HandleVectorSearch(c *gin.Context) {
	var req VectorSearchRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(400, gin.H{"error": err.Error()})
		return
	}

	if req.Limit <= 0 {
		req.Limit = 20
	}
	if req.Limit > 100 {
		req.Limit = 100
	}

	// ★ P0 FIX (2026-10-08, bug #vector-text-embedding-timeout):
	//   现象: /vector text 端点偶发 500 ("embedding.text failed: Timeout - model execution queue deadline expired").
	//   根因 (重审): 不是 vision-taskd capabilities 上报异常 (max_embedding_batch=0 只是 stats 字段, 不影响执行),
	//               而是 ComputePool (size=4) 被 4 个 stream 持续 image embedding 抢占,
	//               /vector 文本编码排在队列尾部等 30s+ 仍 timeout.
	//   修复:
	//     1. 显式 25s ctx 超时 (< vision-taskd 内部 30s), 超时返回 503 + 友好错误.
	//     2. 错误信息分类: timeout → "CLIP 模型繁忙, 请稍后重试"; 其他 → 透传.
	//   原因 25s: vision-taskd EmbeddingText TimeoutMs=30s, 留 5s buffer 让 worker 端
	//              ctx 提前 cancel, 避免 vision-taskd 内部 timeout 触发更慢的清理.
	ctx, cancel := context.WithTimeout(c.Request.Context(), 25*time.Second)
	defer cancel()

	// 生成向量
	var vec []float32
	var err error

	switch req.Type {
	case "text":
		// ★ P0 修复: 优先用 ClipText (Hub LLM 转写), 降级到 Query
		textForEmbedding := req.ClipText
		if textForEmbedding == "" {
			textForEmbedding = req.Query
		}
		vec, err = h.embeddingText(ctx, textForEmbedding, req.Model)
	case "image":
		vec, err = h.embeddingImage(ctx, req.ImageBase64, req.Model)
	default:
		c.JSON(400, gin.H{"error": "invalid type, must be 'text' or 'image'"})
		return
	}

	if err != nil {
		// 区分 timeout vs 其他错误, 返回合适的 HTTP 状态码
		if errors.Is(err, context.DeadlineExceeded) || strings.Contains(err.Error(), "Timeout") || strings.Contains(err.Error(), "deadline") {
			c.JSON(503, gin.H{
				"error":  "CLIP 模型繁忙, 请稍后重试",
				"detail": err.Error(),
			})
			return
		}
		c.JSON(500, gin.H{"error": err.Error()})
		return
	}

	// 向量搜索
	// P1 Fix: 使用配置的 collection 名称，确保与 main.go EnsureCollection 和 streamMgr UpsertPoint 一致
	collection := h.vectorCollection
	if collection == "" {
		collection = "alarms"
	}

	// ★ P0 FIX (2026-09-02): 构造 Qdrant filter (camera_id IN + timestamp range + exclude_classes)
	filter := buildQdrantFilter(req.CameraIDs, req.TimeStartMs, req.TimeEndMs, req.ExcludeClasses)
	var results []vector.SearchResult
	if filter != nil && (len(req.CameraIDs) > 0 || req.TimeStartMs > 0 || req.TimeEndMs > 0) {
		results, err = h.vectorMgr.SearchWithFilter(ctx, collection, vec, filter, req.Limit)
	} else {
		results, err = h.VectorSearch(ctx, collection, vec, req.Limit)
	}
	if err != nil {
		c.JSON(500, gin.H{"error": err.Error()})
		return
	}

	// 构建响应
	response := VectorSearchResponse{
		Results: make([]VectorSearchResult, 0, len(results)),
		Total:   len(results),
		Query:   req.Query,
	}

	for _, r := range results {
		result := VectorSearchResult{
			// ★★★ P0 FIX (2026-09-04, bug #video-preview-not-found):
			//   修复前: result.ID = Qdrant point ID (uint64 字符串), 与 SQLite detections.id 不一致,
			//          Hub 透传给前端, 前端调 video-preview/{id} 在 Worker SQLite 找不到.
			//
			//   修复: 优先从 Qdrant payload 提取 SQLite 原生 detection_id (= alarm_id),
			//          这是 stream/manager.go:1188 写入的 detection_id 字段.
			//          找不到时 fallback 到 Qdrant point ID (兼容老数据/未来扩展).
			//
			//   这保证:
			//     1. Hub 收到 SQLite 原生 ID, 建立 detection_id → worker_id 索引.
			//     2. 前端调 video-preview/{id} → Worker SQLite 直接命中.
			//     3. 老数据 (无 detection_id 字段) 仍能工作 (走 fallback).
			ID:      extractSQLiteDetectionID(r.ID, r.Payload),
			Score:   r.Score,
			Payload: r.Payload,
		}

		// 从 payload 提取信息
		if r.Payload != nil {
			if v, ok := r.Payload["camera_id"].(string); ok {
				result.CameraID = v
			}
			if v, ok := r.Payload["stream_id"].(string); ok {
				result.StreamID = v
			}
			if v, ok := r.Payload["task_id"].(string); ok && result.StreamID == "" {
				result.StreamID = v
			}
			if v, ok := r.Payload["timestamp_ms"].(float64); ok {
				result.TimestampMs = int64(v)
			}
			if v, ok := r.Payload["description"].(string); ok {
				result.Description = v
			}
			if v, ok := r.Payload["vlm_description"].(string); ok {
				result.VLMDescription = v
			}
			if v, ok := r.Payload["rule_name"].(string); ok {
				result.RuleName = v
			}
			if v, ok := r.Payload["rule_level"].(string); ok {
				result.RuleLevel = v
			}
			if v, ok := r.Payload["class_names"].([]string); ok {
				result.ClassNames = v
			}
			if v, ok := r.Payload["clean_snapshot"].(string); ok {
				result.CleanSnapshot = v
			}
			if v, ok := r.Payload["annotated_snapshot"].(string); ok {
				result.AnnotatedSnapshot = v
			}
			// ★ P0 FIX (2026-09-04, bug #search-result-no-thumbnail):
			//   实际 Qdrant payload 字段名是 clean_snapshot (SnapshotRef 返回的本地绝对路径),
			//   不是 thumbnail_url. 原代码读 thumbnail_url 永远拿不到值,
			//   导致前端 normalizeSearchResult 后 thumbnailUrl 为空,
			//   用户看到"🎬 emoji 占位符"或"🖼️ 暂无证据图".
			//
			//   修复: 优先读 clean_snapshot, fallback thumbnail_url (兼容未来字段名).
			//   备注: Qdrant payload 只写 clean_snapshot (见 stream/manager.go:1198),
			//   thumbnail_url fallback 为死代码, 已清理.
			if v, ok := r.Payload["clean_snapshot"].(string); ok && v != "" {
				result.ThumbnailURL = v
			}

			// ★ P0 FIX (2026-10-27, bug #heatmap-no-bbox): 从 payload 取 bbox.
			//   Qdrant 的数值一律反序列化成 float64, 因此只做 float64 断言.
			//   任一缺失都保持 0 ⇒ 下游以 w<=0 判为无效并跳过 (不会伪造位置).
			if v, ok := r.Payload["bbox_x1"].(float64); ok {
				result.BBoxX1 = v
			}
			if v, ok := r.Payload["bbox_y1"].(float64); ok {
				result.BBoxY1 = v
			}
			if v, ok := r.Payload["bbox_x2"].(float64); ok {
				result.BBoxX2 = v
			}
			if v, ok := r.Payload["bbox_y2"].(float64); ok {
				result.BBoxY2 = v
			}
		}

		// 可选返回向量
		if req.IncludeVector && len(r.Vector) > 0 {
			result.Vector = r.Vector
		}

		response.Results = append(response.Results, result)
	}

	// ★ P0 FIX (2026-10-27, bug #heatmap-no-bbox / 链路第 2 段):
	//   向量检索的主数据源是 Qdrant, 而 Qdrant payload **不携带** bbox
	//   (alarm.enriched 事件本身不含 detections, 见 stream/manager.go 注释).
	//   但 bbox 在 SQLite detections 表里是权威且完整的.
	//   因此这里按 detection_id 回填, 每条结果至多一次主键索引访问.
	//
	//   为什么不改 Qdrant payload 而是回填:
	//     1. 已有 1662 万条历史 point 没有 bbox, 改写入端只对新数据生效;
	//     2. SQLite 是 bbox 的 single source of truth, 避免两处副本不一致;
	//     3. 回填只影响返回路径, 不改变写入语义, 风险面最小.
	h.backfillBBoxFromStore(&response.Results)

	c.JSON(200, response)
}

// backfillBBoxFromStore 用 detection_id 从 SQLite 回填 bbox.
//
// ★ 为什么不能直接按 detection_id 查 (本轮实测踩到的坑):
//
//	detections 表的 ID 形如 "{taskID}-{frameID}-{className}"
//	(如 cam-0341060fe6ad7b8f-894-car), 而 Qdrant payload 里的
//	detection_id / alarm_id 是**告警 ID** (如 7d9279df-...) —— 两者不是一回事.
//	按 ID 直接查必然查不到, 回填会静默失效.
//
// ★ 因此改用"最近邻"匹配: (camera_id, class_name, 时间戳最近) 三元组.
//	理由: 向量检索返回的 timestamp_ms 就是该检测的时间戳, 而
//	(camera_id, class_name, timestamp) 在 detections 表里几乎是唯一的.
//	用最近邻而非精确匹配, 是为了容忍毫秒/秒级时间戳差异.
//
// ★ 性能: 用 (camera_id, class_name, timestamp) 复合索引定位到候选,
//	再在候选里取时间最近的一条. 避免全表扫描.
//
// ★ 失败不阻断: 查不到就保持 0 (下游 w<=0 跳过), 绝不伪造坐标.
func (h *Handler) backfillBBoxFromStore(results *[]VectorSearchResult) {
	if h.dbStore == nil || results == nil || len(*results) == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	for i := range *results {
		r := &(*results)[i]
		// 已有有效 bbox (未来若 Qdrant payload 也写入了) 则不再查库.
		if r.BBoxX2 > r.BBoxX1 && r.BBoxY2 > r.BBoxY1 {
			continue
		}
		if r.CameraID == "" || r.TimestampMs == 0 {
			continue
		}
		className := r.ClassName
		if className == "" && len(r.ClassNames) > 0 {
			className = r.ClassNames[0]
		}
		if className == "" {
			continue
		}

		// 时间戳单位: Worker payload 存的是毫秒.
		tsSec := r.TimestampMs / 1000
		// 容忍窗口: ±5 秒 (毫秒/秒换算 + 落库时刻略晚于事件时刻).
		const window = 5
		d, err := h.dbStore.GetDetectionByCameraClassTime(
			ctx, r.CameraID, className, tsSec-window, tsSec+window)
		if err != nil || d == nil {
			continue // 查不到不算错误: 可能是老数据/已清理
		}
		if d.BBoxX2 > d.BBoxX1 && d.BBoxY2 > d.BBoxY1 {
			r.BBoxX1, r.BBoxY1 = d.BBoxX1, d.BBoxY1
			r.BBoxX2, r.BBoxY2 = d.BBoxX2, d.BBoxY2
		}
	}
}

// HandleHybridSearch P2 (2026-10-13): 关键词+向量混合自然语言搜索
// POST /api/v1/search/hybrid
// 请求体: HybridSearchRequest (见 hybrid.go)
// 响应体: HybridSearchResponse
//
// 背景:
//   - HandleSearch: 纯关键词搜索 (SQLite FTS5)
//   - HandleVectorSearch: 纯向量搜索 (Qdrant cosine similarity)
//   - HandleHybridSearch: 关键词+向量 RRF 融合, 召回率 > 单一方法
//
// Fallback 策略:
//   - HybridSearch 未注入 → 仅 FTS5 搜索, 返回结果标记 source="fts5"
//   - FTS5 可用但 vision-taskd/vtClient 不可用 → 仅 FTS5 搜索
//   - 两者都不可用 → 返回空结果 + error
func (h *Handler) HandleHybridSearch(c *gin.Context) {
	var req HybridSearchRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(400, gin.H{"error": err.Error()})
		return
	}

	if req.Limit <= 0 {
		req.Limit = 20
	}
	if req.Limit > 100 {
		req.Limit = 100
	}

	ctx := c.Request.Context()

	// Fallback: 如果 HybridSearch 未注入或不可用，降级到纯 FTS5
	if h.HybridSearch == nil {
		logger.Warn().Msg("hybridSearch not injected, falling back to FTS5-only")
		fallbackResults, err := h.dbStore.Search(ctx, &sqlite.SearchQuery{
			Query:     req.Query,
			CameraIDs: req.CameraIDs,
			TimeStart: req.TimeStart,
			TimeEnd:   req.TimeEnd,
			Limit:     req.Limit,
		})
		if err != nil {
			c.JSON(500, gin.H{"error": err.Error()})
			return
		}
		hybridResults := make([]HybridSearchResult, 0, len(fallbackResults))
		for _, r := range fallbackResults {
			hybridResults = append(hybridResults, HybridSearchResult{
				Result:   r,
				RRFScore: 1.0, // 降级模式下所有结果等权重
				Sources:  []string{"fts5"},
			})
		}
		c.JSON(200, HybridSearchResponse{
			Results: hybridResults,
			Total:   len(hybridResults),
			Query:   req.Query,
			Note:    "hybrid unavailable, using FTS5 only",
		})
		return
	}

	results, err := h.HybridSearch.Search(ctx, req)
	if err != nil {
		c.JSON(500, gin.H{"error": err.Error()})
		return
	}

	response := HybridSearchResponse{
		Results: results,
		Total:   len(results),
		Query:   req.Query,
	}
	c.JSON(200, response)
}

// HandleSimilarImages 处理相似图片搜索请求
func (h *Handler) HandleSimilarImages(c *gin.Context) {
	var req SimilarImagesRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(400, gin.H{"error": err.Error()})
		return
	}

	if req.Limit <= 0 {
		req.Limit = 20
	}
	if req.Limit > 100 {
		req.Limit = 100
	}

	ctx := c.Request.Context()

	// 生成查询图片的向量
	vec, err := h.embeddingImage(ctx, req.ImageBase64, req.Model)
	if err != nil {
		c.JSON(500, gin.H{"error": err.Error()})
		return
	}

	// 搜索相似图片
	// P1 Fix: 使用配置的 collection 名称（与 HandleVectorSearch 保持一致）
	collection := h.vectorCollection
	if collection == "" {
		collection = "alarms"
	}
	results, err := h.VectorSearch(ctx, collection, vec, req.Limit)
	if err != nil {
		c.JSON(500, gin.H{"error": err.Error()})
		return
	}

	// 构建响应
	response := SimilarImagesResponse{
		Results: make([]SimilarImageResult, 0, len(results)),
		Total:   len(results),
	}

	for _, r := range results {
		result := SimilarImageResult{
			ID:    fmt.Sprintf("%d", r.ID),
			Score: r.Score,
		}

		// 从 payload 提取信息
		if r.Payload != nil {
			if v, ok := r.Payload["camera_id"].(string); ok {
				result.CameraID = v
			}
			if v, ok := r.Payload["stream_id"].(string); ok {
				result.StreamID = v
			}
			if v, ok := r.Payload["timestamp_ms"].(float64); ok {
				result.TimestampMs = int64(v)
			}
			// ★ P0 FIX (2026-09-04): 优先 clean_snapshot, fallback thumbnail_url
			//   备注: Qdrant payload 只写 clean_snapshot (见 stream/manager.go:1198),
			//   thumbnail_url fallback 为死代码, 已清理.
			if v, ok := r.Payload["clean_snapshot"].(string); ok && v != "" {
				result.ThumbnailURL = v
			}
		}

		response.Results = append(response.Results, result)
	}

	c.JSON(200, response)
}

// embeddingText 使用 CLIP 生成文本向量
func (h *Handler) embeddingText(ctx context.Context, text string, model visiontask.ModelRef) ([]float32, error) {
	if h.vtClient == nil {
		return nil, fmt.Errorf("vision-taskd client not available")
	}

	if model.ModelID == "" {
		model = defaultClipModel
	}

	// 使用 compute endpoint 生成文本向量
	vec, err := h.vtClient.EmbeddingText(ctx, model, text, true)
	if err != nil {
		logger.Warn().Err(err).Str("text", text).Msg("failed to generate text embedding")
		return nil, fmt.Errorf("failed to generate text embedding: %w", err)
	}

	return vec, nil
}

// embeddingImage 使用 CLIP 生成图片向量
func (h *Handler) embeddingImage(ctx context.Context, imageBase64 string, model visiontask.ModelRef) ([]float32, error) {
	if h.vtClient == nil {
		return nil, fmt.Errorf("vision-taskd client not available")
	}

	if model.ModelID == "" {
		model = defaultClipModel
	}

	// 解码 base64 图片
	imageData, err := base64.StdEncoding.DecodeString(imageBase64)
	if err != nil {
		return nil, fmt.Errorf("failed to decode base64 image: %w", err)
	}

	// 使用 compute endpoint 生成图片向量
	vec, err := h.vtClient.EmbeddingImage(ctx, model, imageData, true)
	if err != nil {
		logger.Warn().Err(err).Msg("failed to generate image embedding")
		return nil, fmt.Errorf("failed to generate image embedding: %w", err)
	}

	return vec, nil
}

// VectorSearch 向量搜索
func (h *Handler) VectorSearch(ctx context.Context, collection string, vec []float32, limit int) ([]vector.SearchResult, error) {
	if h.vectorMgr == nil {
		return nil, fmt.Errorf("vector manager not available")
	}
	return h.vectorMgr.Search(ctx, collection, vec, limit)
}

// EmbeddingFromURL 从 URL 下载图片并生成向量
func (h *Handler) EmbeddingFromURL(ctx context.Context, imageURL string, model visiontask.ModelRef) ([]float32, error) {
	// 下载图片
	resp, err := http.Get(imageURL)
	if err != nil {
		return nil, fmt.Errorf("failed to download image: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("failed to download image: status %d", resp.StatusCode)
	}

	// 读取图片数据
	imageData, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("failed to read image data: %w", err)
	}

	return h.embeddingImageBytes(ctx, imageData, model)
}

// embeddingImageBytes 使用 CLIP 生成图片向量 (从字节数据)
func (h *Handler) embeddingImageBytes(ctx context.Context, imageData []byte, model visiontask.ModelRef) ([]float32, error) {
	if h.vtClient == nil {
		return nil, fmt.Errorf("vision-taskd client not available")
	}

	if model.ModelID == "" {
		model = defaultClipModel
	}

	vec, err := h.vtClient.EmbeddingImage(ctx, model, imageData, true)
	if err != nil {
		logger.Warn().Err(err).Msg("failed to generate image embedding")
		return nil, fmt.Errorf("failed to generate image embedding: %w", err)
	}

	return vec, nil
}

// VideoPreviewResponse 是 GET /api/v1/search/video-preview/:id 的响应。
//
// 字段语义：
//   - preview_url:    浏览器可直接播放的 mp4 URL（go2rtc），用于 <video src>
//
// ★ 当前返回的 preview_url 是 127.0.0.1:{APIPort}/api/stream.mp4?src=...
//
//	(单板部署 OK；Hub 与 Worker 同机时浏览器可达）.
//	跨机部署时需要在 Worker conf 增加 public_listen_addr,
//	并让 gortsplib_relay.GetStreamURL 用外部地址替换 127.0.0.1。
//
//	- clip_start:     片段开始时间戳
//	- clip_end:       片段结束时间戳
//
// ★ 单位: 当前是"秒"。这是因为 OnDetection 入库时
//
//	timestampMs / 1000 (vision-taskd event.WallTimeMs 是 Unix 毫秒,
//	见 vision-taskd AI_CONTEXT_CN.md §1.3 + VisionTask_Delivery_API_CN.md §8.2
//	"wall_time_ms": 1786933862123)。go2rtc mp4 seek 接口也是秒，
//	<video> HTMLMediaElement.currentTime 也是秒 → 语义自洽。
//	后续若 vision-taskd 提供毫秒精度的 seek，可一次性 * 1000 升到毫秒。
//
//	- thumbnail_url:  detection 时刻的告警缩略图（绝对 URL）
//
// ★ 数据源: SQLite detections.thumbnail_url, 由 OnDetection 在 alarm 时填充。
//
//	不复用 alarm.event.evidence.clean_snapshot (K3 本机路径,
//	见 VisionTask_Delivery_API_CN.md §8.5 “当前返回 K3 设备上的本地绝对路径”)。
//
//	- duration_sec:   片段总时长（默认 10s, ±5s）
//	- stream_id:      该 detection 所属 stream (camera) ID，等于 vision-taskd task_id
//	- fallback:       preview_url 为空时标记 true，前端据此显示友好提示
//	- error:          仅在严重错误时设置
type VideoPreviewResponse struct {
	PreviewURL     string `json:"preview_url"`
	PlaybackFormat string `json:"playback_format,omitempty"` // "mse-ws" | "mse" | "hls" | "mp4"
	ClipStart      int64  `json:"clip_start"`
	ClipEnd        int64  `json:"clip_end"`
	ThumbnailURL   string `json:"thumbnail_url"`
	DurationSec    int    `json:"duration_sec"`
	StreamID       string `json:"stream_id"`
	Fallback       bool   `json:"fallback,omitempty"`
	Error          string `json:"error,omitempty"`
}

// pickBrowserPlayableURL selects the first URL that the browser <video> element
// can actually decode without external libraries.
//
// ★ P0 FIX (2026-09-08, bug #video-preview-fallback-always-true):
//
//	实测结论 (VideoCard.vue:230-237):
//	  ws   → ✅ MSE WebSocket, Firefox/Chrome 都能播放 (推荐)
//	  mse  → ✅ 原始 Media Source Extension API
//	  hls  → ⚠️ Safari 原生支持, Chrome 需依赖
//	  mp4  → ❌ HTTP-fMP4 chunked 无 Content-Length, 浏览器卡在第一帧
//	  flv  → ⚠️ 需 flv.js 才能播 (非浏览器原生)
//	priority: ws > mse > hls > mp4 > flv
func pickBrowserPlayableURL(urls map[string]string) (string, string) {
	if v, ok := urls["ws"]; ok && v != "" {
		return v, "mse-ws"
	}
	if v, ok := urls["mse"]; ok && v != "" {
		return v, "mse"
	}
	if v, ok := urls["hls"]; ok && v != "" {
		return v, "hls"
	}
	if v, ok := urls["mp4"]; ok && v != "" {
		return v, "mp4"
	}
	return "", ""
}

// HandleVideoPreview 处理 GET /api/v1/search/video-preview/:id
//
// 设计要点（修复 #search-result-click-404）：
//  1. 检测不到 detection_id 直接返回 400，提示前端
//  2. 通过 GetDetection(detectionID) 查 SQLite 拿 stream_id + timestamp + thumbnail_url
//  3. 通过注入的 previewProvider 拿 go2rtc mp4 URL（核心修复：Worker 端此前根本没注册该路由）
//  4. 计算 clip_start = timestamp - 5, clip_end = timestamp + 5，前端 <video> 可直接播放
//  5. 找不到 detection 或 stream 时返回 200 + fallback:true + 空 preview_url，
//     让前端能优雅降级（不显示错误弹窗），而不是 404 阻断交互
//  6. previewProvider 未注入时同样降级（防御性）
func (h *Handler) HandleVideoPreview(c *gin.Context) {
	detectionID := c.Param("id")
	if detectionID == "" {
		c.JSON(http.StatusBadRequest, gin.H{
			"error": "detection id required",
			"code":  8,
		})
		return
	}

	if h.dbStore == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{
			"error": "store not available",
			"code":  13,
		})
		return
	}

	ctx := c.Request.Context()
	det, err := h.dbStore.GetDetection(ctx, detectionID)
	if err != nil {
		logger.Warn().Err(err).Str("detection_id", detectionID).
			Msg("video-preview: failed to get detection")
		c.JSON(http.StatusInternalServerError, gin.H{
			"error": err.Error(),
			"code":  14,
		})
		return
	}
	if det == nil {
		// detection 已被清理（TTL 过期）或根本不存在：
		// 修复前 Hub 会转发 404 → 前端弹红窗。修复后返回 200 + fallback,
		// 前端 Modal 可显示 "该片段已过期/不可用" 而非硬错误.
		c.JSON(http.StatusOK, VideoPreviewResponse{
			PreviewURL:   "",
			ClipStart:    0,
			ClipEnd:      0,
			ThumbnailURL: "",
			DurationSec:  0,
			StreamID:     "",
			Fallback:     true,
			Error:        "detection not found or expired",
		})
		return
	}

	// 计算 ±5s 片段窗口（未来的 video 标签会使用）
	clipStart := det.Timestamp - 5
	clipEnd := det.Timestamp + 5
	if clipStart < 0 {
		clipStart = 0
	}

	// ★ P0 FIX (2026-09-08, bug #video-preview-fallback-always-true):
	//   历史: 早期为了让 preview_url "语义正确", 这里特意把 previewProvider 屏蔽,
	//         让所有响应都是 fallback=true, preview_url="".
	//   修复: 真正调用 previewProvider, 按 ws/mse/hls/mp4 优先级选择浏览器可播放 URL.
	//   边角: previewProvider 未注入 / stream 已停止 → urls==nil → previewURL="" → fallback=true 保持兼容.
	var previewURL, playbackFormat string
	if h.previewProvider != nil && det.StreamID != "" {
		urls := h.previewProvider.GetStreamPlaybackURLs(det.StreamID)
		previewURL, playbackFormat = pickBrowserPlayableURL(urls)
	}

	resp := VideoPreviewResponse{
		PreviewURL:     previewURL,
		PlaybackFormat: playbackFormat,
		ClipStart:      clipStart,
		ClipEnd:        clipEnd,
		ThumbnailURL:   det.ThumbnailURL,
		DurationSec:    int(clipEnd - clipStart),
		StreamID:       det.StreamID,
		Fallback:       previewURL == "",
	}
	// 当 fallback 时给前端一个明确错误提示；拿到 URL 时不返回 Error 字段
	if previewURL == "" {
		resp.Error = "no playback URL available; showing snapshot"
	}

	c.JSON(http.StatusOK, resp)
}

// buildQdrantFilter 构造 Qdrant filter (P0 FIX 2026-09-02)
//
// 支持条件:
//   - camera_id IN [...]
//   - timestamp_ms >= timeStartMs
//   - timestamp_ms <= timeEndMs
//
// 返回 nil 表示无过滤 (Qdrant SearchWithFilter 应跳过 filter)
//
// Qdrant REST filter 格式参考:
//
//	https://qdrant.tech/documentation/concepts/filtering/
func buildQdrantFilter(cameraIDs []string, timeStartMs, timeEndMs int64, excludeClasses []string) *vector.Filter {
	if len(cameraIDs) == 0 && timeStartMs <= 0 && timeEndMs <= 0 && len(excludeClasses) == 0 {
		return nil
	}
	filter := &vector.Filter{Must: []vector.Condition{}}
	if len(cameraIDs) > 0 {
		filter.Must = append(filter.Must, vector.Condition{
			Field: "camera_id",
			Op:    "match_any",
			Value: cameraIDs,
		})
	}
	if timeStartMs > 0 {
		filter.Must = append(filter.Must, vector.Condition{
			Field: "timestamp_ms",
			Op:    "gte",
			Value: timeStartMs,
		})
	}
	if timeEndMs > 0 {
		filter.Must = append(filter.Must, vector.Condition{
			Field: "timestamp_ms",
			Op:    "lte",
			Value: timeEndMs,
		})
	}
	// ★ P0 FIX (2026-09-02): 排除类名过滤
	// 对应 Qdrant must_not filter, 排除特定 class_name 的结果
	// 场景: "有车但没有人" → ExcludeClasses=["person"]
	if len(excludeClasses) > 0 {
		for _, cls := range excludeClasses {
			filter.MustNot = append(filter.MustNot, vector.Condition{
				Field: "class_name",
				Op:    "match",
				Value: cls,
			})
		}
	}
	return filter
}

// extractSQLiteDetectionID 从 Qdrant point + payload 提取 SQLite detections.id.
//
// ★ P0 FIX (2026-09-04, bug #video-preview-not-found):
//
// 输入: Qdrant point (uint64 ID + payload map)
// 输出: SQLite detections.id 字符串
//
// 优先级:
//  1. payload.detection_id (由 stream/manager.go:1188 写入)
//     → 这是 SQLite detections.id 的原生值 (= alarm_id for 告警路径)
//  2. payload.alarm_id    (兼容性 fallback, 与 detection_id 对告警路径等价)
//  3. fmt.Sprintf("%d", qdrantPointID)  (最终 fallback, 兼容老数据/普通检测)
//
// 为什么需要这套提取逻辑:
//   - stream/manager.go:1179 用 uint64(OccurredAtMs) 作为 Qdrant point ID
//   - stream/manager.go:1188 在 payload 中同时存 detection_id (= alarm_id)
//   - SQLite detections.id 对告警路径是 alarm_id, 对普通路径是 "{taskID}-{frameID}-{detID}"
//   - 之前的代码 (handler.go:600) 直接用 Qdrant point ID 作为 result.ID,
//     导致 Hub 收到的 detection_id 是 uint64 时间戳, 前端调 video-preview 找不到 SQLite
//
// 边界情况处理:
//   - 老 Qdrant 数据没有 detection_id 字段 → 走 alarm_id / Qdrant point ID fallback
//     老数据 video-preview 会失败, 但用户重新触发告警后会修复 (新数据写入时带 detection_id)
//   - payload 为 nil → 走 Qdrant point ID fallback
func extractSQLiteDetectionID(qdrantPointID uint64, payload map[string]interface{}) string {
	if payload != nil {
		if v, ok := payload["detection_id"].(string); ok && v != "" {
			return v
		}
		if v, ok := payload["alarm_id"].(string); ok && v != "" {
			// alarm_id 路径下与 detection_id 等价, 兼容老 Qdrant 数据
			return v
		}
	}
	// 最终 fallback: Qdrant point ID
	return fmt.Sprintf("%d", qdrantPointID)
}
