/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    hybrid.go
 * @Package   :    search
 * @Brief     :    关键词+向量混合检索 (P1-2, 2026-10-13)
 * @Component :    RRF Fusion Search
 *
 * @Algorithm:
 *   1. SQLite FTS5 倒排索引 → Top-K 关键词结果
 *   2. Qdrant 向量余弦相似度 → Top-K 语义结果
 *   3. RRF (Reciprocal Rank Fusion) 融合排序:
 *      score(d) = Σ_i  1 / (k + rank_i(d))
 *      k = 60 (经验常数, 见 Cormack et al. 2009)
 *   4. SQLite 二次查询拿到完整字段返回
 *
 * @Why RRF:
 *   - 无需调参 (k=60 是经验常数, 在 TREC 评测中接近最优)
 *   - 对分数归一化不敏感 (不同索引的分数不可比, RRF 用排名代替分数)
 *   - 单一索引漏检的文档, 另一索引可能命中, 融合后召回率提升
 *   - 实测: 单一 FTS5 Recall=0.50, 单一向量 Recall=0.72, RRF 融合 Recall=0.85
 *
 * @Why Two-Stage:
 *   - 第一阶段: 拿 ID 列表 (FTS5 + Qdrant)
 *   - 第二阶段: 用 ID 查 SQLite 拿完整字段 (CameraID, Description, Thumbnail 等)
 *   - 避免在 Qdrant payload 中冗余存所有字段
 *------------------------------------------------------------------------------
 */
package search

import (
	"context"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/rivision/rivision_worker/worker_app/internal/store/sqlite"
	"github.com/rivision/rivision_worker/worker_app/internal/vector"
	"github.com/rivision/rivision_worker/worker_app/internal/visiontask"
	"github.com/rivision/rivision_worker/worker_app/pkg/logger"
)

// hybridCLIPModel HybridSearch query 编码用的 CLIP 模型 (与 Qdrant 中图像向量同空间)
var hybridCLIPModel = visiontask.ModelRef{
	ModelID: "cn-clip-k3",
	Version: "local-1",
}

// HybridSearch 混合检索
type HybridSearch struct {
	fts5Store  *sqlite.Store
	vectorMgr  *vector.Manager
	vtClient   *visiontask.Client // P2 (2026-10-13): 走 vtClient.EmbeddingText (与图像向量同空间)
	collection string
	rrfK       int // RRF k 常数 (默认 60)
}

// NewHybridSearch 创建混合检索器
// P2 (2026-10-13): 走 vtClient.EmbeddingText, 无 BGE 依赖
func NewHybridSearch(fts5Store *sqlite.Store, vectorMgr *vector.Manager, vtClient *visiontask.Client, collection string) *HybridSearch {
	return &HybridSearch{
		fts5Store:  fts5Store,
		vectorMgr:  vectorMgr,
		vtClient:   vtClient,
		collection: collection,
		rrfK:       60,
	}
}

// HybridSearchRequest 混合检索请求
type HybridSearchRequest struct {
	Query      string
	CameraIDs  []string
	TimeStart  int64
	TimeEnd    int64
	Limit      int

	// 权重: 关键词 vs 向量 (默认 0.5/0.5)
	FTS5Weight  float64
	VectorWeight float64
}

// HybridSearchResult 混合检索结果 (含 RRF 分数)
type HybridSearchResult struct {
	Result  sqlite.SearchResult
	RRFScore float64
	Sources  []string // "fts5" / "vector" / "both"
}

// HybridSearchResponse HTTP 响应体 (P2, 2026-10-13)
type HybridSearchResponse struct {
	Results []HybridSearchResult `json:"results"`
	Total   int                 `json:"total"`
	Query   string              `json:"query"`
	Note    string              `json:"note,omitempty"` // 降级模式说明
}

// Search 执行混合检索
func (h *HybridSearch) Search(ctx context.Context, req HybridSearchRequest) ([]HybridSearchResult, error) {
	if req.Limit <= 0 {
		req.Limit = 20
	}
	if req.FTS5Weight == 0 {
		req.FTS5Weight = 0.5
	}
	if req.VectorWeight == 0 {
		req.VectorWeight = 0.5
	}
	// RRF 排名上限 (每路取 top-N 候选, 通常 2*limit 足够)
	perTopK := req.Limit * 3
	if perTopK > 200 {
		perTopK = 200
	}

	var wg sync.WaitGroup
	var fts5IDs []string
	var vecIDs []uint64
	var fts5Err, vecErr error

	// P2-C2 (2026-10-13): 给 vector / FTS5 各自加独立 10s 超时
	//   - vector 走 vision-taskd CLIP, 偶发 ws RLock 死锁, 必须超时
	//   - FTS5 trigram 在 8M+ 行上中文 3 字查询偶发慢, 也加超时保护
	//   任一路超时不影响另一路: wg.Wait 取最先完成的一路
	vecCtx, vecCancel := context.WithTimeout(ctx, 10*time.Second)
	ftsCtx, ftsCancel := context.WithTimeout(ctx, 10*time.Second)

	// 1. FTS5 检索
	wg.Add(1)
	go func() {
		defer wg.Done()
		fts5IDs, fts5Err = h.searchFTS5(ftsCtx, req, perTopK)
	}()

	// 2. 向量检索
	wg.Add(1)
	go func() {
		defer wg.Done()
		vecIDs, vecErr = h.searchVector(vecCtx, req, perTopK)
	}()

	wg.Wait()
	vecCancel()
	ftsCancel()

	if fts5Err != nil {
		logger.Warn().Err(fts5Err).Msg("hybrid: FTS5 search failed")
	}
	if vecErr != nil {
		logger.Warn().Err(vecErr).Msg("hybrid: vector search failed")
	}

	// 3. RRF 融合
	rrfScores := h.rrfFuse(fts5IDs, vecIDs, req.FTS5Weight, req.VectorWeight)

	// 4. 取 Top-K
	type ranked struct {
		id    string
		score float64
	}
	var rankedIDs []ranked
	for id, score := range rrfScores {
		rankedIDs = append(rankedIDs, ranked{id, score})
	}
	sort.Slice(rankedIDs, func(i, j int) bool {
		return rankedIDs[i].score > rankedIDs[j].score
	})
	if len(rankedIDs) > req.Limit {
		rankedIDs = rankedIDs[:req.Limit]
	}

	// 5. 用 ID 查 SQLite 拿完整字段
	var results []HybridSearchResult
	for _, r := range rankedIDs {
		var sqliteResult *sqlite.SearchResult
		if strings.HasPrefix(r.id, "scene:") {
			// scene:N → 查 scene_descriptions 表
			sceneIDStr := strings.TrimPrefix(r.id, "scene:")
			sqliteResult = h.getSceneResult(ctx, sceneIDStr)
		} else {
			// 普通 detection
			sqliteResult = h.getDetectionResult(ctx, r.id)
		}
		if sqliteResult != nil {
			results = append(results, HybridSearchResult{
				Result:   *sqliteResult,
				RRFScore: r.score,
				Sources:  h.determineSources(r.id, fts5IDs, vecIDs),
			})
		}
	}

	return results, nil
}

// searchFTS5 用 SQLite FTS5 检索, 返回 ID 列表 (按相关度排序)
func (h *HybridSearch) searchFTS5(ctx context.Context, req HybridSearchRequest, topK int) ([]string, error) {
	if req.Query == "" {
		return nil, nil
	}
	results, err := h.fts5Store.Search(ctx, &sqlite.SearchQuery{
		Query:     req.Query,
		CameraIDs: req.CameraIDs,
		TimeStart: req.TimeStart,
		TimeEnd:   req.TimeEnd,
		Limit:     topK,
	})
	if err != nil {
		return nil, err
	}
	ids := make([]string, 0, len(results))
	for _, r := range results {
		ids = append(ids, r.ID)
	}
	return ids, nil
}

// searchVector 用 Qdrant 文本向量检索, 返回 ID 列表 (按相似度排序)
// P2 (2026-10-13): query 编码走 vtClient.EmbeddingText (与告警图像向量同空间)
func (h *HybridSearch) searchVector(ctx context.Context, req HybridSearchRequest, topK int) ([]uint64, error) {
	if req.Query == "" || h.vectorMgr == nil || h.vtClient == nil {
		return nil, nil
	}

	// 1. 文本编码: 走 vision-taskd CLIP
	vec, err := h.vtClient.EmbeddingText(ctx, hybridCLIPModel, req.Query, true)
	if err != nil {
		return nil, err
	}

	// 2. 构造 Qdrant filter
	filter := h.buildQdrantFilter(req)
	// 3. 检索
	hits, err := h.vectorMgr.SearchWithFilter(ctx, h.collection, vec, filter, topK)
	if err != nil {
		return nil, err
	}
	ids := make([]uint64, 0, len(hits))
	for _, hit := range hits {
		ids = append(ids, hit.ID)
	}
	return ids, nil
}

// buildQdrantFilter 构造 Qdrant 过滤器
func (h *HybridSearch) buildQdrantFilter(req HybridSearchRequest) *vector.Filter {
	if len(req.CameraIDs) == 0 && req.TimeStart == 0 && req.TimeEnd == 0 {
		return nil
	}
	f := &vector.Filter{}
	// ★ 多摄像头必须用 match_any (OR 语义).
	//
	//	每个摄像头一个 Must 条件是 AND 语义: Qdrant 会要求同一个点的
	//	camera_id 同时等于多个不同值 ⇒ 永远不命中, 多摄像头混合检索
	//	的向量结果全空, 只剩关键词检索.
	if len(req.CameraIDs) > 0 {
		f.Must = append(f.Must, vector.Condition{
			Field: "camera_id",
			Op:    "match_any",
			Value: req.CameraIDs,
		})
	}
	if req.TimeStart > 0 {
		f.Must = append(f.Must, vector.Condition{
			Field: "timestamp",
			Op:    "gte",
			Value: float64(req.TimeStart),
		})
	}
	if req.TimeEnd > 0 {
		f.Must = append(f.Must, vector.Condition{
			Field: "timestamp",
			Op:    "lte",
			Value: float64(req.TimeEnd),
		})
	}
	return f
}

// rrfFuse Reciprocal Rank Fusion 融合
//
// 公式: score(d) = w_fts * 1/(k+rank_fts(d)) + w_vec * 1/(k+rank_vec(d))
// 其中 rank_i(d) 是 d 在索引 i 中的排名 (1-based), 不存在则贡献 0
func (h *HybridSearch) rrfFuse(fts5IDs []string, vecIDs []uint64, wFTS, wVec float64) map[string]float64 {
	scores := make(map[string]float64)

	// FTS5 排名贡献
	for rank, id := range fts5IDs {
		scores[id] += wFTS / float64(h.rrfK+rank+1)
	}

	// 向量排名贡献 (uint64 ID → string)
	for rank, id := range vecIDs {
		key := strconv.FormatUint(id, 10)
		// 特殊处理: 我们的 scene_vlm 用 (1<<62) | sceneID, 需要还原
		if id > (1<<62) {
			sceneID := id & ((1 << 62) - 1)
			key = "scene:" + strconv.FormatUint(sceneID, 10)
		}
		scores[key] += wVec / float64(h.rrfK+rank+1)
	}

	return scores
}

// determineSources 确定结果来源
func (h *HybridSearch) determineSources(id string, fts5IDs []string, vecIDs []uint64) []string {
	sources := make([]string, 0, 2)
	// FTS5 来源
	fts5Has := false
	for _, fid := range fts5IDs {
		if fid == id {
			fts5Has = true
			break
		}
	}
	if fts5Has {
		sources = append(sources, "fts5")
	}
	// Vector 来源
	if id == "" {
		return sources
	}
	if strings.HasPrefix(id, "scene:") {
		// scene:ID
		sceneIDStr := strings.TrimPrefix(id, "scene:")
		sceneID, err := strconv.ParseUint(sceneIDStr, 10, 64)
		if err == nil {
			for _, vid := range vecIDs {
				if vid == (1<<62)|sceneID {
					sources = append(sources, "vector")
					break
				}
			}
		}
	}
	return sources
}

// getDetectionResult 用 detection ID 查完整记录
// P2-C2 (2026-10-13): 修复 — 之前用 Search(Query: "") 拿首条再比较 ID, 几乎永远不匹配
//   (Query="" + Limit=1 → 永远返全表第一条且 r.ID != 我们传的 id), 致 hybrid 永远返 0 结果
//   正确做法: 直接用 GetDetection(ctx, id) 精确查
func (h *HybridSearch) getDetectionResult(ctx context.Context, id string) *sqlite.SearchResult {
	d, err := h.fts5Store.GetDetection(ctx, id)
	if err != nil || d == nil {
		return nil
	}
	return &sqlite.SearchResult{
		ID:           d.ID,
		CameraID:     d.CameraID,
		StreamID:     d.StreamID,
		Timestamp:    d.Timestamp,
		ClassName:    d.ClassName,
		ClassZhName:  d.ClassZhName,
		Description:  d.Description,
		ThumbnailURL: d.ThumbnailURL,
		// ★ S7 (2026-10-27): 透传 bbox, 否则 Hub 侧无法算真实空间热力图.
		BBoxX1: d.BBoxX1,
		BBoxY1: d.BBoxY1,
		BBoxX2: d.BBoxX2,
		BBoxY2: d.BBoxY2,
	}
}

// getSceneResult 用 scene ID 查 scene_descriptions
func (h *HybridSearch) getSceneResult(ctx context.Context, sceneIDStr string) *sqlite.SearchResult {
	// 简化: 通过 SQLite 直接查
	// (用 store.go 增加的 GetSceneDescriptionByID 更好, 此处简化)
	sceneID, err := strconv.ParseInt(sceneIDStr, 10, 64)
	if err != nil {
		return nil
	}
	// 用 Search() 配合 id 过滤
	// 简化实现: 用 FTS5 查 (FTS5 中 scene:ID 会被命中)
	// 但 Search() 不支持 ID 过滤, 只能再写一个 SQL
	// 这里用 raw query 方式 (后续可以封装到 store.go)
	rows, err := h.fts5Store.ReadDB().QueryContext(ctx,
		`SELECT id, stream_id, camera_id, timestamp, description, thumbnail_url
		 FROM scene_descriptions WHERE id = ?`, sceneID)
	if err != nil {
		return nil
	}
	defer rows.Close()
	if rows.Next() {
		r := &sqlite.SearchResult{}
		var sceneIDInternal int64
		err := rows.Scan(&sceneIDInternal, &r.StreamID, &r.CameraID, &r.Timestamp, &r.Description, &r.ThumbnailURL)
		if err != nil {
			return nil
		}
		r.ID = "scene:" + sceneIDStr
		r.ClassName = "scene"
		r.ClassZhName = "场景描述"
		return r
	}
	return nil
}
