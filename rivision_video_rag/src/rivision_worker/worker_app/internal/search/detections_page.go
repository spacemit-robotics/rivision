/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    detections_page.go
 * @Brief     :    POST /api/v1/detections/page —— 游标分页拉取 detection (契约 §9.5.1).
 * @History   :
 *    2026-10-30 Initial: v2.0 WP8 (审计断点 F4 的前置)
 *------------------------------------------------------------------------------
 */

package search

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"

	"github.com/gin-gonic/gin"

	"github.com/rivision/rivision_worker/worker_app/internal/store/sqlite"
)

// DetectionsPageRequest 是分页拉取请求 (契约 §9.5.1).
//
// ★ 时间单位是**毫秒** (与 worker 内部统一) ——
//
//	注意这与 Hub 其它 API 的**秒**约定不同, 契约已明确冻结为 ms.
type DetectionsPageRequest struct {
	// CameraIDs 空 = 全部摄像头.
	CameraIDs []string `json:"camera_ids"`
	// StartMS / EndMS 时间窗 (毫秒, 闭区间).
	StartMS int64 `json:"start_ms"`
	EndMS   int64 `json:"end_ms"`
	// Cursor 是上一页返回的 next_cursor; 空 = 首页.
	//
	// ★ 契约要求: next_cursor 是 base64 编码的 (timestamp_ms, id) 元组,
	//   **不透明**, Hub 不得解析.
	Cursor string `json:"cursor"`
	// Limit 单页条数 (上限 5000).
	Limit int `json:"limit"`
}

// DetectionPageItem 是单条 detection (契约 §9.5.1 响应形状).
type DetectionPageItem struct {
	ID           string  `json:"id"`
	CameraID     string  `json:"camera_id"`
	StreamID     string  `json:"stream_id"`
	TimestampMS  int64   `json:"timestamp_ms"`
	ClassName    string  `json:"class_name"`
	ClassZhName  string  `json:"class_zh_name"`
	Confidence   float64 `json:"confidence"`
	BBox         *BBox   `json:"bbox,omitempty"`
	Description  string  `json:"description"`
	ThumbnailURL string  `json:"thumbnail_url"`
	VideoClipURL string  `json:"video_clip_url,omitempty"`
	// TrackID 是轨迹 ID (契约 §9.5.1 后果 2).
	//
	// ★ 它是 Episode 归并的**主键线索**:
	//	没有它, Hub 只能按"时间邻近"猜哪些 detection 属于同一事件,
	//	而时间邻近在多人场景下会把不同的人混在一起.
	//
	// ★ 空串 = 无轨迹 (单帧检测 / 跟踪中断).
	//	Hub 归并时必须把它当作**独立事件**, 不能与任何轨迹合并.
	TrackID string `json:"track_id"`
}

// BBox 是检测框 (归一化坐标).
type BBox struct {
	X1 float64 `json:"x1"`
	Y1 float64 `json:"y1"`
	X2 float64 `json:"x2"`
	Y2 float64 `json:"y2"`
}

// DetectionsPageResponse 是分页响应 (契约 §9.5.1).
type DetectionsPageResponse struct {
	Detections []DetectionPageItem `json:"detections"`
	// NextCursor 空 = 已到末尾.
	NextCursor string `json:"next_cursor"`
	// HasMore 指示是否还有更多.
	HasMore bool `json:"has_more"`
}

// pageCursor 是游标的内部结构 (对外是不透明的 base64).
//
// ★ 为什么用 (timestamp_ms, id) 而不是 offset:
//
//	offset 在并发写入时会**漏行或重复行** ——
//	检测数据是持续写入的, Hub 拉取期间新数据不断进来.
//	(keyset pagination) 游标定位到**具体位置**, 与写入无关 ⇒ 稳定.
//
//	★ 为什么需要 id 作为第二键:
//	同一毫秒可能有**多条** detection (多路摄像头/多目标).
//	只用 timestamp 会在同一毫秒的记录间丢数据.
type pageCursor struct {
	TimestampMS int64  `json:"ts"`
	ID          string `json:"id"`
}

// encodeCursor 把游标编码成不透明的 base64 字符串.
func encodeCursor(c pageCursor) string {
	b, err := json.Marshal(c)
	if err != nil {
		return ""
	}
	return base64.StdEncoding.EncodeToString(b)
}

// decodeCursor 解析游标.
//
// ★ 解析失败 ⇒ 返回错误 (不静默忽略).
//
//	静默忽略会让 Hub 从头重拉 ⇒ 无限循环.
func decodeCursor(s string) (*pageCursor, error) {
	if s == "" {
		return nil, nil
	}
	b, err := base64.StdEncoding.DecodeString(s)
	if err != nil {
		return nil, fmt.Errorf("invalid cursor: %w", err)
	}
	var c pageCursor
	if err := json.Unmarshal(b, &c); err != nil {
		return nil, fmt.Errorf("invalid cursor: %w", err)
	}
	return &c, nil
}

// HandleDetectionsPage POST /api/v1/detections/page
//
// ★ 契约 §9.5.1: 供 Hub 拉取 detection 以构建 Episode (契约 §9.5 决定 Episode 归 Hub).
//
//	★ 排序固定 `timestamp_ms ASC, id ASC` —— 保证游标稳定.
//	★ 排序**必须**与游标语义一致, 否则翻页会漏行或重复.
//
//	★ 安全 (§9.5.3 选项 A 的实现基础):
//	  本端点继承 worker 既有做法 (无鉴权). 契约 §9.5.3 已把这一点列为
//	  **显式接受的风险** (选项 C: 仅内网部署).
//	  这里不做额外放宽: 只返回 detection 本身, 不返回任何凭据.
func (h *Handler) HandleDetectionsPage(c *gin.Context) {
	if h.dbStore == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "store not ready"})
		return
	}
	var req DetectionsPageRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid request: " + err.Error()})
		return
	}
	// limit 上限 5000 (契约冻结).
	if req.Limit <= 0 {
		req.Limit = 1000
	}
	if req.Limit > 5000 {
		req.Limit = 5000
	}
	if req.StartMS > 0 && req.EndMS > 0 && req.StartMS > req.EndMS {
		c.JSON(http.StatusBadRequest, gin.H{"error": "start_ms must be <= end_ms"})
		return
	}
	cur, err := decodeCursor(req.Cursor)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}

	// 多取一条用于判断 has_more (不多返回).
	rows, err := h.dbStore.PageDetections(c.Request.Context(),
		sqlite.DetectionPageQuery{
			CameraIDs: req.CameraIDs,
			StartMS:   req.StartMS,
			EndMS:     req.EndMS,
			CursorTS:  cursorTS(cur),
			CursorID:  cursorID(cur),
			Limit:     req.Limit + 1,
		})
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}

	hasMore := len(rows) > req.Limit
	if hasMore {
		rows = rows[:req.Limit]
	}
	items := make([]DetectionPageItem, 0, len(rows))
	for _, r := range rows {
		items = append(items, DetectionPageItem{
			ID:           r.ID,
			CameraID:     r.CameraID,
			StreamID:     r.StreamID,
			TimestampMS:  r.Timestamp,
			ClassName:    r.ClassName,
			ClassZhName:  r.ClassZhName,
			Confidence:   r.Confidence,
			BBox:         bboxOf(r),
			Description:  r.Description,
			ThumbnailURL: r.ThumbnailURL,
			VideoClipURL: derefStr(r.VideoClipURL),
			TrackID:      r.TrackID,
		})
	}
	next := ""
	if hasMore && len(rows) > 0 {
		last := rows[len(rows)-1]
		next = encodeCursor(pageCursor{TimestampMS: last.Timestamp, ID: last.ID})
	}
	c.JSON(http.StatusOK, DetectionsPageResponse{
		Detections: items,
		NextCursor: next,
		HasMore:    hasMore,
	})
}

// cursorTS / cursorID 从游标取排序键 (nil ⇒ 无游标约束).
func cursorTS(c *pageCursor) int64 {
	if c == nil {
		return 0
	}
	return c.TimestampMS
}

func cursorID(c *pageCursor) string {
	if c == nil {
		return ""
	}
	return c.ID
}

// bboxOf 把散落的 bbox 字段组装成结构体 (全零 ⇒ nil).
func bboxOf(r *sqlite.Detection) *BBox {
	if r.BBoxX1 == 0 && r.BBoxY1 == 0 && r.BBoxX2 == 0 && r.BBoxY2 == 0 {
		return nil
	}
	return &BBox{X1: r.BBoxX1, Y1: r.BBoxY1, X2: r.BBoxX2, Y2: r.BBoxY2}
}

// derefStr 解引用可空字符串.
func derefStr(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

// 保留 strconv 引用 (供后续分页元信息扩展).
var _ = strconv.Itoa
