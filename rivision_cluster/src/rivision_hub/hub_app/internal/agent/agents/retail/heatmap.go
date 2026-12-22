/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    heatmap.go
 * @Brief     :    Real attention heatmap derived from detection bboxes and
 *                  aggregate hour buckets (no mock data).
 * @History   :
 *    2026-10-27 Initial implementation (S7: remove mock heatmap)
 *------------------------------------------------------------------------------
 */

package retail

import (
	"context"
	"fmt"
	"log/slog"
	"math"
	"sort"

	"github.com/rivision/rivision_hub/hub_app/internal/search"
)

// HeatmapGrid is the resolution of the spatial occupancy grid.
// 8x8 = 64 cells is a deliberate choice: it is coarse enough to be stable
// with a few hundred detections, and fine enough to show zones.
const HeatmapGrid = 8

// HeatmapObjectType is the COCO class the heatmap counts.
//
// ★ S-E (2026-10-28, bug #heatmap-metric-mismatch):
//
//	空间维度与时间维度**必须同源**, 否则两个数字不可比.
//	空间维度只数 person 的 bbox (见 sampleBBoxCenters 的注释), 因此
//	时间维度也必须只数 person —— 由 ObjectTypes 传给 worker 的 class_name 过滤.
//
//	单一常量避免两处各写一个字符串而漂移 (那正是本缺陷的成因之一).
const HeatmapObjectType = "person"

// HeatmapBuilder derives a heatmap from real detection data.
//
// ★ 为什么改造 (F16):
//
//	修复前: generateMockHeatmap / generateHeatmapFromSearch 都返回**硬编码**
//	        的 3 个热点 ("入口区"/"电子产品区"/"配件区") 和固定高峰时段,
//	        无论摄像头、无论时间范围、无论有没有数据, 输出完全一样.
//	        这比"没有功能"更危险 —— 用户/客户会据此做经营决策.
//
//	修复策略 (分两级, 逐级降级但都基于真实数据):
//	  1. 空间热点: 用 detections 的 bbox 中心点做 occupancy 累加.
//	     返回归一化坐标 (x,y ∈ [0,1]) + 真实样本数.
//	  2. 时间分布: 用搜索聚合的 by_hour 真实计数.
//
//	若某一级拿不到数据, 该级**明确标记为 unavailable**, 不编造.
type HeatmapBuilder struct {
	engine *search.Engine
	logger *slog.Logger
}

// NewHeatmapBuilder constructs a builder.
func NewHeatmapBuilder(engine *search.Engine, logger *slog.Logger) *HeatmapBuilder {
	if logger == nil {
		logger = slog.Default()
	}
	return &HeatmapBuilder{engine: engine, logger: logger}
}

// Heatmap is the produced result.
type Heatmap struct {
	CameraID string
	// Hotspots are derived from real bbox centers, sorted by intensity desc.
	Hotspots []Hotspot
	// PeakHours are derived from real per-hour aggregates.
	PeakHours []HourCount
	// SampleSize is how many detections contributed to the spatial grid.
	SampleSize int
	// SpatialAvailable is false when no bbox data was found.
	SpatialAvailable bool
	// TemporalAvailable is false when no aggregate data was found.
	TemporalAvailable bool
	// Note explains any degradation (surfaced to the user, never hidden).
	Note string
}

// Hotspot is one attention cell.
type Hotspot struct {
	// X, Y are normalized cell centers in [0,1].
	X float64 `json:"x"`
	Y float64 `json:"y"`
	// Intensity is the share of samples in this cell, in [0,1].
	Intensity float64 `json:"intensity"`
	// Count is the raw number of detections in this cell.
	Count int `json:"count"`
	// Label is a coarse human description of the cell position.
	Label string `json:"label"`
}

// HourCount is a real per-hour detection count.
type HourCount struct {
	Hour  string `json:"hour"`
	Count int    `json:"count"`
}

// Build produces the heatmap for a camera and time window.
func (b *HeatmapBuilder) Build(ctx context.Context, cameraID string, timeStart, timeEnd int64, topN int) *Heatmap {
	hm := &Heatmap{CameraID: cameraID}
	if topN <= 0 {
		topN = 5
	}
	if b.engine == nil {
		hm.Note = "搜索服务不可用, 无法生成热力图"
		return hm
	}

	// --- 时间维度: 真实按小时聚合 ---
	//
	// ★ S-E (2026-10-28, bug #heatmap-metric-mismatch): 类别过滤, 与空间维度**同源**.
	//
	// 问题: 空间维度走 Search + ObjectTypes=person (只数 person 的 bbox),
	//       时间维度走 Aggregate, 之前**不分类别** (数全部检测).
	//       实测 (2026-10-28 线上): sample_size=1000 而 peak_hours count=179526.
	//       用户看到"1000 个目标"和"179526 次"会以为矛盾, 且无从判断口径.
	//
	// 修法: 传 ObjectTypes=person, 让两个维度都只数 person.
	//       修复后两个数字同源可比, 卡片上也会分别标注口径.
	agg, err := b.engine.Aggregate(ctx, &search.AggregateRequest{
		TimeStart:   timeStart,
		TimeEnd:     timeEnd,
		CameraIDs:   []string{cameraID},
		ObjectTypes: []string{HeatmapObjectType},
	})
	if err != nil {
		b.logger.Warn("heatmap: aggregate failed", "camera", cameraID, "error", err)
		hm.Note = fmt.Sprintf("时间分布获取失败: %v", err)
	} else if agg != nil && len(agg.ByHour) > 0 {
		hours := make([]HourCount, 0, len(agg.ByHour))
		for _, h := range agg.ByHour {
			hours = append(hours, HourCount{Hour: h.Hour, Count: h.Count})
		}
		sort.SliceStable(hours, func(i, j int) bool { return hours[i].Count > hours[j].Count })
		if len(hours) > topN {
			hours = hours[:topN]
		}
		hm.PeakHours = hours
		hm.TemporalAvailable = true
	}

	// --- 空间维度: 真实 bbox 中心点分布 ---
	//
	// 说明: 这一步需要逐条读取 bbox, 与 Aggregate (纯 COUNT) 是不同量级的查询.
	// 因此限制时间窗口内最多采样 MaxSpatialSamples 条, 保证响应时间可控.
	const maxSpatialSamples = 2000

	points, err := b.sampleBBoxCenters(ctx, cameraID, timeStart, timeEnd, maxSpatialSamples)
	if err != nil {
		b.logger.Warn("heatmap: bbox sampling failed", "camera", cameraID, "error", err)
		if hm.Note == "" {
			hm.Note = fmt.Sprintf("空间分布获取失败: %v", err)
		}
	}

	if len(points) > 0 {
		hm.Hotspots = gridHotspots(points, topN)
		hm.SampleSize = len(points)
		hm.SpatialAvailable = true
	} else if hm.Note == "" {
		hm.Note = "该时段内没有可用于空间分布的目标检测数据"
	}

	return hm
}

// bboxCenter is a normalized point.
type bboxCenter struct{ X, Y float64 }

// sampleBBoxCenters fetches person detections and normalizes their bbox centers.
//
// ★ 为什么用 person 类别:
//
//	"关注度"在零售语境下的主体是**人**. 把 car/dog 等也计入会污染热力图.
//	这是业务语义选择, 而非技术限制 (类名可配置化留作后续扩展).
func (b *HeatmapBuilder) sampleBBoxCenters(ctx context.Context, cameraID string, timeStart, timeEnd int64, limit int) ([]bboxCenter, error) {
	resp, err := b.engine.Search(ctx, &search.FederatedSearchRequest{
		Query:       "person",
		Type:        "text",
		CameraIDs:   []string{cameraID},
		TimeStart:   timeStart,
		TimeEnd:     timeEnd,
		Limit:       limit,
		ObjectTypes: []string{"person"},
	})
	if err != nil {
		return nil, err
	}
	if resp == nil {
		return nil, nil
	}

	points := make([]bboxCenter, 0, len(resp.Results))
	for _, r := range resp.Results {
		// bbox 是归一化坐标 (0..1), 由 worker 从 detections 表透传.
		// 宽或高为 0 说明该条没有有效 bbox, 跳过 (不能当作 (0,0) 的一个点).
		w := r.BBoxX2 - r.BBoxX1
		h := r.BBoxY2 - r.BBoxY1
		if w <= 0 || h <= 0 {
			continue
		}
		cx := r.BBoxX1 + w/2
		cy := r.BBoxY1 + h/2
		// 越界保护: 上游偶有像素坐标混入, 剔除而不做裁剪 (裁剪会伪造位置).
		if cx < 0 || cx > 1 || cy < 0 || cy > 1 {
			continue
		}
		points = append(points, bboxCenter{X: cx, Y: cy})
	}
	return points, nil
}

// gridHotspots bins points into a HeatmapGrid x HeatmapGrid grid.
func gridHotspots(points []bboxCenter, topN int) []Hotspot {
	if len(points) == 0 {
		return nil
	}
	bins := make([]int, HeatmapGrid*HeatmapGrid)
	for _, p := range points {
		gx := int(math.Floor(p.X * HeatmapGrid))
		gy := int(math.Floor(p.Y * HeatmapGrid))
		// X==1.0 会落进 HeatmapGrid, 钳到最后一格.
		if gx >= HeatmapGrid {
			gx = HeatmapGrid - 1
		}
		if gy >= HeatmapGrid {
			gy = HeatmapGrid - 1
		}
		if gx < 0 {
			gx = 0
		}
		if gy < 0 {
			gy = 0
		}
		bins[gy*HeatmapGrid+gx]++
	}

	total := float64(len(points))
	spots := make([]Hotspot, 0, len(bins))
	for gy := 0; gy < HeatmapGrid; gy++ {
		for gx := 0; gx < HeatmapGrid; gx++ {
			c := bins[gy*HeatmapGrid+gx]
			if c == 0 {
				continue
			}
			spots = append(spots, Hotspot{
				X:         (float64(gx) + 0.5) / HeatmapGrid,
				Y:         (float64(gy) + 0.5) / HeatmapGrid,
				Intensity: float64(c) / total,
				Count:     c,
				Label:     cellLabel(gx, gy),
			})
		}
	}

	sort.SliceStable(spots, func(i, j int) bool {
		if spots[i].Count != spots[j].Count {
			return spots[i].Count > spots[j].Count
		}
		return spots[i].X < spots[j].X // 稳定排序, 避免同分随机抖动
	})
	if len(spots) > topN {
		spots = spots[:topN]
	}
	return spots
}

// cellLabel converts grid coordinates to a coarse human-readable region.
//
// 这是**基于画面方位**的描述 (左上/中部/右下), 不是业务区域名.
// 业务区域名需要区域标注 (polygon), 当前数据模型没有, 因此不编造.
//
// ★ S-E (2026-10-28, bug #heatmap-duplicate-label): 保证标签**唯一**.
//
// 旧实现的问题: 8×8 网格用 3×3 分区描述 ⇒ 最多 4 个格子共用 "下中区域".
// 实测 (2026-10-28 线上) 前 3 个热点是:
//  1. 下中区域 — 25.5% (0.5625, 0.6875)
//  2. 下左区域 — 19.6% (0.0625, 0.6875)
//  3. 下中区域 — 18.3% (0.4375, 0.6875)
//
// 两条 "下中区域" 在列表里无法区分, 用户不知道是同一处还是两处.
//
// 修法: 九宫格方位标签**保持不变** (它是用户能理解的主信息),
//
//	再补一个**细分方位** (行/列细分) 作为区分后缀.
//	细分用 8×8 网格的行列号直接表达, 不引入新的语义层级.
//
//	"下中区域 (第6列)" 之类 —— 保持可读, 同时保证 64 个格子两两不同.
func cellLabel(gx, gy int) string {
	horiz := "中"
	switch {
	case gx < HeatmapGrid/3:
		horiz = "左"
	case gx >= HeatmapGrid*2/3:
		horiz = "右"
	}
	vert := "中"
	switch {
	case gy < HeatmapGrid/3:
		vert = "上"
	case gy >= HeatmapGrid*2/3:
		vert = "下"
	}
	// ★ 细分后缀: 列/行号 (1-based), 保证 8×8 网格内标签唯一.
	return fmt.Sprintf("%s%s区域 (第%d列第%d行)", vert, horiz, gx+1, gy+1)
}
