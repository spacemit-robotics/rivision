/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    searchproto.go
 * @Package   :    searchproto
 * @Brief     :    Worker 搜索结果类型定义和 RRF 融合算法
 * @Component :    Search Protocol
 *
 * @Components:
 *   - SearchResult : Worker 搜索结果格式
 *   - RRFFusion   : Reciprocal Rank Fusion 多模态融合算法
 *
 * @RRF Algorithm:
 *   - 接收多个结果列表
 *   - 根据排名计算 RRF score
 *   - 合并去重并排序输出
 *
 * @Note:
 *   - 与 Hub 完全解耦
 *   - Hub 使用 UnifiedResult 和 FuseUnifiedResult
 *
 * @See Also:
 *   - Hub Search Proto: rivision_hub/hub_app/pkg/searchproto/
 *------------------------------------------------------------------------------
 */

// Package searchproto 提供 Worker 搜索结果的类型定义和融合算法。
//
// 本包仅包含 Worker 端专用的:
//   - SearchResult (搜索结果格式)
//   - RRFFusion (多模态融合算法)
//
// 与 Hub 完全解耦，Hub 使用 UnifiedResult 和 FuseUnifiedResult。
package searchproto

import (
	"math"
	"sort"
)

// SearchResult Worker 搜索结果格式
type SearchResult struct {
	ID           string   `json:"id"`
	DetectionID  string   `json:"detection_id"`
	CameraID     string   `json:"camera_id"`
	StreamID     string   `json:"stream_id"`
	Timestamp    int64    `json:"timestamp"`
	ClassName    string   `json:"class_name"`
	ClassZhName  string   `json:"class_zh_name"`
	Description  string   `json:"description"`
	ThumbnailURL string   `json:"thumbnail_url"`
	Score        float32  `json:"score"`
	SearchPaths  []string `json:"search_paths,omitempty"`
	// ★ S7 (2026-10-27): bbox 透传 (归一化 0..1), 供 Hub 计算真实空间热力图.
	BBoxX1 float64 `json:"bbox_x1,omitempty"`
	BBoxY1 float64 `json:"bbox_y1,omitempty"`
	BBoxX2 float64 `json:"bbox_x2,omitempty"`
	BBoxY2 float64 `json:"bbox_y2,omitempty"`
}

// RRFFusion 倒数排名融合 (Reciprocal Rank Fusion)
//
// 公式: score(d) = Σ 1 / log2(k + rank(d) + 1)
//   - k = 60 (默认融合参数, 越大对排名差异越不敏感)
//   - rank = 0-indexed
type RRFFusion struct {
	k int
}

// NewRRFFusion 创建 RRF 融合器
func NewRRFFusion() *RRFFusion {
	return &RRFFusion{k: 60}
}

// FuseSearchResult 融合 SearchResult 列表 (多模态融合)
func (f *RRFFusion) FuseSearchResult(resultsLists ...[]SearchResult) []SearchResult {
	if len(resultsLists) == 0 {
		return []SearchResult{}
	}

	type scored struct {
		id    string
		score float32
	}
	scoreMap := make(map[string]float32)
	resultMap := make(map[string]SearchResult)
	pathsMap := make(map[string][]string)

	for _, results := range resultsLists {
		for rank, r := range results {
			if r.ID == "" {
				continue
			}
			scoreMap[r.ID] += f.rankScore(rank)
			if existing, ok := resultMap[r.ID]; !ok || r.Score > existing.Score {
				resultMap[r.ID] = r
			}
			for _, p := range r.SearchPaths {
				if !containsString(pathsMap[r.ID], p) {
					pathsMap[r.ID] = append(pathsMap[r.ID], p)
				}
			}
		}
	}

	scores := make([]scored, 0, len(scoreMap))
	for id, s := range scoreMap {
		scores = append(scores, scored{id, s})
	}
	sort.Slice(scores, func(i, j int) bool {
		return scores[i].score > scores[j].score
	})

	out := make([]SearchResult, 0, len(scores))
	for _, s := range scores {
		r := resultMap[s.id]
		r.Score = s.score
		r.SearchPaths = pathsMap[s.id]
		out = append(out, r)
	}
	return out
}

func (f *RRFFusion) rankScore(rank int) float32 {
	return float32(1.0 / math.Log2(float64(f.k+rank+1)))
}

func containsString(slice []string, s string) bool {
	for _, x := range slice {
		if x == s {
			return true
		}
	}
	return false
}
