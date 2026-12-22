/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    associate.go
 * @Brief     :    轻量 IoU 跨帧关联 —— 为 detections 表回填 track_id.
 *                  Phase 1 Go/No-Go 门禁实测结论: detections 表**不存在**
 *                  alarm_id / track_id 列, 且 uuid 形态的 id 是**单帧**
 *                  (一帧多类), 不能当 track 用 ⇒ 必须先做端侧 tracking.
 * @History   :
 *    2026-10-28 Initial: Phase 1 §1.1b 轻量 IoU 关联
 *------------------------------------------------------------------------------
 */

// Package track 提供跨帧目标关联能力.
//
// 设计约束 (与契约 §1.1b 一致):
//   - 只做**关联**, 不做**检测**: 输入是已检测出的帧与 bbox, 输出是帧的分组.
//   - 不引入 ReID: 单固定摄像头场景下, IoU 关联精度已足够支撑 Episode 切分.
//     ReID 是 Phase 1+ 的优化项, 不是门槛.
//   - 完全确定性: 相同输入必得相同输出 (无随机数, 无模型).
//
// 关联规则 (三闸门全过才算同一条轨迹):
//  1. 同一 camera_id (跨摄像头无法用 IoU 关联)
//  2. 同一 class_name (不同类不可能是同一目标)
//  3. 时间隙 ≤ MaxGap, 且空间 IoU ≥ MinIoU
package track

import (
	"fmt"
	"sort"
)

// Frame 是参与关联的最小单元 (一条 detection).
type Frame struct {
	// ID 是 detections.id, 关联结果按它回写.
	ID string
	// CameraID 摄像头 ID.
	CameraID string
	// ClassName 目标类名 (COCO 英文).
	ClassName string
	// Timestamp Unix 秒.
	Timestamp int64
	// BBox 归一化框 [0,1]: X1,Y1 左上, X2,Y2 右下.
	BBox Box
}

// Box 是归一化的轴对齐包围盒.
type Box struct {
	X1, Y1, X2, Y2 float64
}

// Valid 判断框是否携带有效空间信息.
//
// 判定: 右下角必须严格大于左上角 (面积为正), 且坐标落在 [0,1].
// 面积退化的框 (x2==x1) 视为无效 —— 它没有空间信息, 参与 IoU 会污染关联.
//
// 依据: 生产库实测 84% 的行 bbox 为零, 那是 2026-10-27 修复前的历史数据
// (manager.go 补齐 bbox 透传之前). 这些行**不能**参与关联, 否则会把
// 空间上无关的帧连成一条假轨迹.
func (b Box) Valid() bool {
	return b.X2 > b.X1 && b.Y2 > b.Y1 &&
		b.X1 >= 0 && b.Y1 >= 0 && b.X2 <= 1.0000001 && b.Y2 <= 1.0000001
}

// Area 返回框面积.
func (b Box) Area() float64 {
	return (b.X2 - b.X1) * (b.Y2 - b.Y1)
}

// IoU 计算两框交并比.
//
// 返回 0 当任一框无效或不相交.
// 无效框返回 0 而不是 panic: 调用方据此判定"不可关联".
func IoU(a, b Box) float64 {
	if !a.Valid() || !b.Valid() {
		return 0
	}
	inter := interArea(a, b)
	if inter <= 0 {
		return 0
	}
	union := a.Area() + b.Area() - inter
	if union <= 0 {
		return 0
	}
	return inter / union
}

// interArea 计算两框交集面积.
func interArea(a, b Box) float64 {
	w := min(a.X2, b.X2) - max(a.X1, b.X1)
	h := min(a.Y2, b.Y2) - max(a.Y1, b.Y1)
	if w <= 0 || h <= 0 {
		return 0
	}
	return w * h
}

func min(a, b float64) float64 {
	if a < b {
		return a
	}
	return b
}

func max(a, b float64) float64 {
	if a > b {
		return a
	}
	return b
}

// Config 是关联参数.
type Config struct {
	// MinIoU 是判定同轨迹的空间门槛. 门禁实测 (person, 6h 窗口):
	// IoU>0.3 可链接 110038/186608 = 59.0% ⇒ 0.3 是有实测支撑的取值.
	MinIoU float64
	// MaxGap 是允许的最大时间隙 (秒).
	//
	// ★ 不变式 (2026-10-28, Phase 1 实测后确立):
	//   **track.MaxGap >= episode.MaxGapS**.
	//
	//   为什么: 关联层负责"把同一目标的帧接起来", 叙事层负责"这还是
	//   同一次出现吗". 允许接上的间隙必须**覆盖**叙事层认为"还是同一次"
	//   的间隙, 否则关联层会先断开, 叙事层的切分规则就永远触发不了
	//   (死规则), 且会丢失"同一次出现中间短暂遮挡/离开再回来"的情况.
	//
	//   实测支撑 (2026-10-28, 生产库 2h 窗口 20 万有效帧):
	//     MaxGap= 2s ⇒ 94.7% 帧被链接, 10581 条轨迹
	//     MaxGap= 5s ⇒ 95.5% 帧被链接,  9056 条轨迹
	//     MaxGap=30s ⇒ 96.2% 帧被链接,  7646 条轨迹
	//   链接率对 MaxGap 不敏感 (2s→30s 仅 +1.5%), 说明**帧间隔本身很短**
	//   (实测: 94% 的相邻帧间隔 ≤ 1s), MaxGap 不是链接率的主要瓶颈.
	//   ⇒ 取 30s 与 Episode 层对齐, 换取"叙事层规则可达", 代价极小.
	MaxGap int64
}

// DefaultConfig 返回实测支撑的默认参数.
//
// 注意: 这里**没有** "最少帧数" 过滤参数 —— 那是 Episode 层的叙事策略
// (契约 §1.2: 时长 < 3s 丢弃), 不属于"关联"这一职责.
// 关联层只回答"哪些帧是同一个目标", 不回答"这条轨迹值不值得讲".
func DefaultConfig() Config {
	return Config{
		MinIoU: 0.3,
		// 30s: 与 episode.DefaultConfig().MaxGapS 对齐 (不变式
		// track.MaxGap >= episode.MaxGapS), 使 Episode 层的切分规则可达.
		MaxGap: 30,
	}
}

// Track 是一条关联出的轨迹.
type Track struct {
	// TrackID 轨迹 ID (确定性派生, 见 MakeTrackID).
	TrackID string
	// CameraID 摄像头 ID.
	CameraID string
	// ClassName 目标类名.
	ClassName string
	// FrameIDs 组成该轨迹的帧 ID (按时间升序).
	FrameIDs []string
	// FrameTimes 与 FrameIDs 一一对应的逐帧时间戳 (Unix 秒).
	//
	// 为什么必须逐帧保留时间戳: Episode 层的切分规则是"时间隙 > 30s 则切分"
	// (契约 §1.2), 这是逐帧判断, 只知道轨迹首尾时间无法切分.
	// 两组数据必须同长同序 (由 Associate 保证).
	FrameTimes []int64
	// FrameBoxes 与 FrameIDs 一一对应的逐帧包围盒 (归一化 [0,1]).
	//
	// ★ 为什么必须逐帧保留 (2026-11-02, bug #interact-ignores-spatial-distance):
	//
	//	Episode 层的"人与物交互"判定需要**空间距离**.
	//	只有轨迹首尾两个框不够 —— 中间某帧人与车可能贴得极近,
	//	而首尾可能很远 ⇒ 取首尾会漏判真实交互.
	//	⇒ 必须逐帧保留, 供上层求"轨迹内最小/平均空间距离".
	//
	//	无效框 (面积为零) 用 Box{} 表示 (Valid() 返回 false),
	//	上层据此知道"这一帧没有空间信息", 不会拿它算距离.
	FrameBoxes []Box
	// StartTS / EndTS 轨迹时间范围.
	StartTS int64
	EndTS   int64
}

// Duration 返回轨迹时长 (秒).
func (t *Track) Duration() int64 {
	return t.EndTS - t.StartTS
}

// Associate 对帧序列做关联, 返回轨迹列表.
//
// 算法 (确定性贪心, 与 SORT 同族的"就近匹配"策略):
//  1. 按 (camera_id, class_name) 分组 —— 跨组不可能同轨迹.
//  2. 组内按 (timestamp, id) 排序 —— 保证结果与输入顺序无关.
//  3. 逐帧与**已激活轨迹的最后一帧**比较, 取 IoU 最大且过门槛的轨迹接入;
//     都没有则开新轨迹.
//
// 为什么用"最后一帧"而不是全局最优匹配:
//
//	单固定摄像头 + 稀疏目标场景下, 一个目标同时只应匹配一条轨迹.
//	全局最优匹配 (匈牙利算法) 在这里收益极小, 复杂度代价高,
//	且"最后帧"策略的失败模式 (两条轨迹交叉时可能接错) 在固定机位下罕见.
//
// 复杂度: O(n log n) 排序 + O(n·k) 匹配 (k 为同时激活的轨迹数).
func Associate(frames []Frame, cfg Config) []Track {
	if len(frames) == 0 {
		return nil
	}
	if cfg.MinIoU <= 0 {
		cfg.MinIoU = DefaultConfig().MinIoU
	}
	if cfg.MaxGap <= 0 {
		cfg.MaxGap = DefaultConfig().MaxGap
	}

	// 1) 分组
	groups := map[string][]Frame{}
	for _, f := range frames {
		key := f.CameraID + "\x00" + f.ClassName
		groups[key] = append(groups[key], f)
	}

	// 2) 确定性遍历顺序: 按 group key 排序, 避免 map 迭代顺序随机.
	keys := make([]string, 0, len(groups))
	for k := range groups {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	var tracks []Track
	for _, k := range keys {
		g := groups[k]
		sort.Slice(g, func(i, j int) bool {
			if g[i].Timestamp != g[j].Timestamp {
				return g[i].Timestamp < g[j].Timestamp
			}
			return g[i].ID < g[j].ID
		})
		tracks = append(tracks, associateGroup(g, cfg)...)
	}

	// 3) 赋确定性 ID.
	//    注意: 这里**不过滤**短轨迹 —— 过滤是 Episode 层的叙事策略
	//    (契约 §1.2: 时长 < 3s 丢弃), 关联层保留它们, 由上层决定去留.
	//    这样分层后, "哪些帧同目标" 与 "哪些目标值得叙述" 两个问题解耦.
	out := make([]Track, 0, len(tracks))
	out = append(out, tracks...)
	sort.Slice(out, func(i, j int) bool {
		if out[i].CameraID != out[j].CameraID {
			return out[i].CameraID < out[j].CameraID
		}
		if out[i].ClassName != out[j].ClassName {
			return out[i].ClassName < out[j].ClassName
		}
		return out[i].StartTS < out[j].StartTS
	})
	// 赋 ID 必须在排序之后: 同 camera+class+startTS 的多条轨迹
	// (同帧多实例) 需要稳定的序号消歧, 序号依赖全局遍历顺序.
	seq := map[string]int{}
	for i := range out {
		base := MakeTrackID(out[i].CameraID, out[i].ClassName, out[i].StartTS)
		n := seq[base]
		seq[base] = n + 1
		out[i].TrackID = base
		if n > 0 {
			out[i].TrackID = fmt.Sprintf("%s#%d", base, n)
		}
	}
	return out
}

// associateGroup 对单个 (camera, class) 组做关联.
func associateGroup(frames []Frame, cfg Config) []Track {
	var tracks []Track
	// active 记录"仍有可能被新帧接上"的轨迹最后一帧状态.
	// 超过 MaxGap 的条目必被剪除 —— 组内按时间升序处理, 一旦落后超过
	// MaxGap, 它与后续所有帧的时间隙都更大, 永远不可能再匹配.
	// 不剪枝会让 active 随帧数线性增长, 匹配变成 O(n²).
	type act struct {
		box Box
		ts  int64
	}
	active := make([]act, 0, 16)
	// trackIdx 与 active 一一对应 (指向 tracks 的下标).
	trackIdx := make([]int, 0, 16)

	for _, f := range frames {
		// 剪枝: 移除时间上已不可能再匹配的条目.
		keepA := active[:0]
		keepT := trackIdx[:0]
		for i, a := range active {
			if f.Timestamp-a.ts > cfg.MaxGap {
				continue
			}
			keepA = append(keepA, a)
			keepT = append(keepT, trackIdx[i])
		}
		active = keepA
		trackIdx = keepT

		best := -1
		bestIoU := 0.0
		for i, a := range active {
			gap := f.Timestamp - a.ts
			if gap < 0 || gap > cfg.MaxGap {
				continue
			}
			v := IoU(a.box, f.BBox)
			if v > bestIoU {
				bestIoU = v
				best = i
			}
		}

		if best >= 0 && bestIoU >= cfg.MinIoU {
			ti := trackIdx[best]
			tracks[ti].FrameIDs = append(tracks[ti].FrameIDs, f.ID)
			tracks[ti].FrameTimes = append(tracks[ti].FrameTimes, f.Timestamp)
			// ★ 逐帧保留包围盒 (2026-11-02): 供上层算空间距离.
			tracks[ti].FrameBoxes = append(tracks[ti].FrameBoxes, f.BBox)
			tracks[ti].EndTS = f.Timestamp
			active[best] = act{box: f.BBox, ts: f.Timestamp}
			continue
		}

		// 开新轨迹
		tracks = append(tracks, Track{
			CameraID:   f.CameraID,
			ClassName:  f.ClassName,
			FrameIDs:   []string{f.ID},
			FrameTimes: []int64{f.Timestamp},
			FrameBoxes: []Box{f.BBox},
			StartTS:    f.Timestamp,
			EndTS:      f.Timestamp,
		})
		active = append(active, act{box: f.BBox, ts: f.Timestamp})
		trackIdx = append(trackIdx, len(tracks)-1)
	}

	return tracks
}

// MakeTrackID 派生确定性的轨迹 ID.
//
// 格式: "{camera_id}:{class_name}:{start_ts}"
//
// 为什么用 start_ts 而不是随机 UUID:
//   - 确定性: 同一段数据重复跑得到同一批 ID ⇒ 可增量重跑, 可对拍.
//   - 可读: 肉眼即可判断轨迹归属与起点.
//   - 唯一性: 同一 camera+class 下, 同一秒开始的轨迹可能重复
//     (同帧多个实例). 因此追加序号消歧 (见 Associate 的调用方).
func MakeTrackID(cameraID, className string, startTS int64) string {
	return fmt.Sprintf("%s:%s:%d", cameraID, className, startTS)
}
