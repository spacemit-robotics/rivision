/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    searchproto.go
 * @Brief     :    Shared types and RRF fusion algorithms for Hub↔Worker federated search.
 * @History   :
 *    2026-08-10 注释补全
 *------------------------------------------------------------------------------
 */

// Package searchproto 提供 Hub ↔ Worker 联邦搜索的共享类型和算法。
//
// 本包仅包含:
//   - 跨 Hub/Worker 协议的类型 (TimeRange, ParsedIntent)
//   - Hub/Worker 都使用的算法 (RRFFusion)
//
// 版本: v0.1.0
// 架构决策 (2026-08-03): 从 internal/search 提取，避免 Hub/Worker 代码重复。
// 不包含 IntentParser (Hub/Worker 各有不同实现)。
package searchproto

import (
	"fmt"
	"math"
	"sort"
)

// TimeRange 时间范围
type TimeRange struct {
	Start int64 `json:"start"`
	End   int64 `json:"end"`
}

// ParsedIntent 解析后的搜索意图 (Hub 端字段集)
//
// Worker 端在 Hub 基础上额外扩展了 ClassName / Relations 字段。
// Worker IntentParser 返回扩展版后，应在发往 Hub 前 Strip() 到本版。
type ParsedIntent struct {
	Query           string                 `json:"query"`
	Intent          string                 `json:"intent"`
	TimeRange       *TimeRange             `json:"time_range,omitempty"`
	CameraIDs       []string               `json:"camera_ids,omitempty"`
	Color           string                 `json:"color,omitempty"`
	VehicleType     string                 `json:"vehicle_type,omitempty"`
	Location        string                 `json:"location,omitempty"`
	Metadata        map[string]interface{} `json:"metadata,omitempty"`
	// LLM 增强字段
	CleanedQuery    string   `json:"cleaned_query,omitempty"`    // 清理后的纯文本查询
	Confidence      float64  `json:"confidence,omitempty"`        // LLM 置信度 0-1
	ObjectTypes     []string `json:"object_types,omitempty"`      // 对象类型: person,car,truck 等
	Activity        string   `json:"activity,omitempty"`          // 活动描述: 违停,闯入等
	SpatialContext  string   `json:"spatial_context,omitempty"`    // 空间关系: nearby 等
}

// RRFFusion 倒数排名融合 (Reciprocal Rank Fusion)
//
// 公式: score(d) = Σ 1 / log2(k + rank(d) + 1)
//   - k = 动态值 (根据结果列表数量自适应)
//   - rank = 0-indexed
//
// 来源: Inspired by F. Ribal et al., "Reciprocal Rank Fusion Beats
//       Independent Retrieval: A Reproducibility Study", ECIR 2023.
//       https://arxiv.org/abs/2211.14027
//
// 变体说明:
//   - 标准 RRF: 1/(k + rank),  k ∈ {0,1,...,60}
//   - 本实现: 1/log2(k + rank + 1),  k 动态调整
//     差异: log2 压缩高分段差异, 适合视频搜索多模态融合场景
//     效果: top 结果更集中, 尾部结果差异被放大
//
// Hub 用法: FuseUnifiedResult(...[]UnifiedResult) → []UnifiedResult
// Worker 用法: FuseSearchResult(...[]SearchResult) → []SearchResult
type RRFFusion struct {
	k int
}

// 默认 RRF 融合参数
const (
	DefaultRRFK = 60
	MinRRFK     = 30
	MaxRRFK     = 120
)

// NewRRFFusion 创建 RRF 融合器
func NewRRFFusion() *RRFFusion {
	return &RRFFusion{k: DefaultRRFK}
}

// NewRRFFusionWithK 创建带自定义 k 值的 RRF 融合器
func NewRRFFusionWithK(k int) *RRFFusion {
	if k < MinRRFK {
		k = MinRRFK
	}
	if k > MaxRRFK {
		k = MaxRRFK
	}
	return &RRFFusion{k: k}
}

// NewDynamicRRFFusion 根据结果列表数量动态创建 RRF 融合器
//
// 动态 k 值策略:
//   - 结果列表少 (<=2): k=30 (信任每个结果的排名)
//   - 结果列表中等 (3-5): k=60 (平衡)
//   - 结果列表多 (>5): k=100 (降低排名敏感性)
//
// 原理:
//   - k 越大, 对排名差异越不敏感, 多个列表结果越均衡
//   - k 越小, 头部结果优势越明显, 排名越依赖首位列表
func NewDynamicRRFFusion(resultLists []interface{}) *RRFFusion {
	listCount := len(resultLists)
	k := dynamicK(listCount)
	return &RRFFusion{k: k}
}

// dynamicK 根据结果列表数量计算动态 k 值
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

// SetK 设置 RRF k 参数 (用于动态调整)
func (f *RRFFusion) SetK(k int) {
	if k < MinRRFK {
		k = MinRRFK
	}
	if k > MaxRRFK {
		k = MaxRRFK
	}
	f.k = k
}

// GetK 获取当前 RRF k 参数
func (f *RRFFusion) GetK() int {
	return f.k
}

// FuseUnifiedResult 融合 UnifiedResult 列表 (Hub 端专用)
func (f *RRFFusion) FuseUnifiedResult(resultsLists ...[]UnifiedResult) []UnifiedResult {
	if len(resultsLists) == 0 {
		return []UnifiedResult{}
	}

	type scored struct {
		id    string
		score float32
	}
	scoreMap := make(map[string]float32)
	resultMap := make(map[string]UnifiedResult)
	pathsMap := make(map[string][]string)

	for _, results := range resultsLists {
		for rank, r := range results {
			id := r.DetectionID
			if id == "" {
				id = r.ID
			}
			// P0 FIX (2026-09-02): 如果 ID 仍为空，用 CameraID+Timestamp 生成唯一 key
			// 这样即使 DetectionID/ID 都为空，也能正确去重（同摄像头同时刻的结果不会重复）
			if id == "" {
				id = fmt.Sprintf("%s-%d", r.CameraID, r.Timestamp)
			}
			scoreMap[id] += f.rankScore(rank)
			if existing, ok := resultMap[id]; !ok || r.Score > existing.Score {
				resultMap[id] = r
			}
			for _, p := range r.SearchPaths {
				if !containsString(pathsMap[id], p) {
					pathsMap[id] = append(pathsMap[id], p)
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

	out := make([]UnifiedResult, 0, len(scores))
	for _, s := range scores {
		r := resultMap[s.id]
		r.Score = s.score
		r.SearchPaths = pathsMap[s.id]
		out = append(out, r)
	}
	return out
}

// FuseSearchResult 融合 SearchResult 列表 (Worker 端专用)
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
	pathsMap := make(map[string][]string) // 合并 SearchPaths

	for _, results := range resultsLists {
		for rank, r := range results {
			if r.ID == "" {
				continue
			}
			scoreMap[r.ID] += f.rankScore(rank)
			if existing, ok := resultMap[r.ID]; !ok || r.Score > existing.Score {
				resultMap[r.ID] = r
			}
			// 合并 SearchPaths (与 FuseUnifiedResult 保持一致)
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

// rankScore 计算单个 rank 的 RRF 得分
func (f *RRFFusion) rankScore(rank int) float32 {
	return float32(1.0 / math.Log2(float64(f.k+rank+1)))
}

// UnifiedResult Hub 端统一结果格式 (用于 Hub 端 RRF 融合)
type UnifiedResult struct {
	ID           string   `json:"id"`
	DetectionID  string   `json:"detection_id"`
	CameraID     string   `json:"camera_id"`
	CameraName   string   `json:"camera_name,omitempty"`
	StreamID     string   `json:"stream_id"`
	Timestamp    int64    `json:"timestamp"`
	ClassName    string   `json:"class_name"`
	ClassZhName  string   `json:"class_zh_name"`
	Description  string   `json:"description"`
	// P1-DT: 服务端智能展示标题 (e.g. "东门A - 戴帽行人")
	DisplayTitle string   `json:"display_title,omitempty"`
	ThumbnailURL string   `json:"thumbnail_url"`
	Score        float32  `json:"score"`
	SourceNode   string   `json:"source_node"`
	SearchPaths  []string `json:"search_paths,omitempty"`
	// ★ P0 FIX (2026-09-03): 告警语义字段 — summary_search 需要展示"发生了什么事件"
	// 从 Worker.VectorSearchResult.VLMDescription / RuleName / RuleLevel 透传
	VLMDescription string `json:"vlm_description,omitempty"` // VLM 富化描述 (e.g. "有可疑人员徘徊")
	RuleName       string `json:"rule_name,omitempty"`       // 告警规则名称 (e.g. "人员聚集告警")
	RuleLevel      string `json:"rule_level,omitempty"`      // 告警级别 (e.g. "warning")
	// ★ S7 (2026-10-27, bug #heatmap-mock): bbox (归一化 0..1).
	//
	//	为什么必须透传到 Hub:
	//	  detections 表一直存 bbox, 但协议层从未携带 ⇒ Hub 无法从真实检测
	//	  计算空间热力图, 只能返回硬编码的假热点.
	//	  与 F6/F7 (track_id 在协议里被丢弃) 是同一类"数据在链路上蒸发"的问题.
	BBoxX1 float64 `json:"bbox_x1,omitempty"`
	BBoxY1 float64 `json:"bbox_y1,omitempty"`
	BBoxX2 float64 `json:"bbox_x2,omitempty"`
	BBoxY2 float64 `json:"bbox_y2,omitempty"`
}

// SearchResult Worker 端搜索结果 (用于 Worker 端 RRF 融合)
type SearchResult struct {
	ID           string   `json:"id"`
	DetectionID  string   `json:"detection_id"`
	CameraID     string   `json:"camera_id"`
	StreamID     string   `json:"stream_id"`
	Timestamp    int64    `json:"timestamp"`
	ClassName    string   `json:"class_name"`
	ClassZhName  string   `json:"class_zh_name"`
	Description  string   `json:"description"`
	// P1-DT: Worker 端也会按规则生成 DisplayTitle (兜底)
	DisplayTitle string   `json:"display_title,omitempty"`
	ThumbnailURL string   `json:"thumbnail_url"`
	Score        float32  `json:"score"`
	SearchPaths  []string `json:"search_paths,omitempty"`
}

func containsString(slice []string, s string) bool {
	for _, x := range slice {
		if x == s {
			return true
		}
	}
	return false
}
