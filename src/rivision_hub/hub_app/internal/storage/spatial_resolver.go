/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    spatial_resolver.go
 * @Package   :    storage
 * @Brief     :    空间解析器: 用户说的地点词 → 区域层级 → 摄像头集合.
 *
 * @Architecture:
 *   query ("门口" / "东门" / "2 号厂房")
 *        │
 *        ▼
 *   SpatialResolver.Resolve
 *        │
 *        ├─ ① 精确匹配 zone.name
 *        ├─ ② 匹配 zone.aliases (口语别名, 数据可运维)
 *        ├─ ③ 匹配 site.name (站点级查询 ⇒ 展开该站点下所有 zone)
 *        └─ ④ 前缀匹配 (兜底, 边界严格)
 *        │
 *        ▼
 *   ResolvedSpace { ZoneIDs, SiteID, CameraIDs, CanonicalName }
 *
 * @Brief:
 *   ★ 为什么这个解析器是**整个空间方案的枢纽**:
 *
 *	   上游: Hub 拥有空间层级的权威数据 (sites/zones/cameras.camera_zone_id)
 *	   下游: 检索层按区域召回 Episode (Worker 侧 episodes.zone_id 过滤)
 *
 *	   ⇒ 没有这一步, "用户说的地点" 与 "数据里的区域" 之间就没有确定的映射,
 *	     整条链路只能退化成 LIKE 猜测 (原实现) ⇒ 这正是 bug #episode-zone-always-empty
 *	     的**真正上游根因**: 不是 zone 列没被填, 而是"区域"这个概念
 *	     在系统里**从来就不是一等公民**.
 *
 *	★ 设计原则: **确定性优先, 零假匹配**
 *
 *	   解析顺序严格从精确到模糊:
 *	     精确 name → alias → site → 前缀
 *	   ⇒ 每次都能给出确定的匹配集合, 且不引入"看起来像"的错误匹配.
 *	   ⇒ "查不到"是合法结果 (返回空), 而不是"猜一个".
 *------------------------------------------------------------------------------
 */

package storage

import (
	"strings"
)

// ResolvedSpace 是一次空间解析的结果.
type ResolvedSpace struct {
	// ZoneIDs 是命中的区域 ID 集合 (含层级展开后的子孙区域).
	ZoneIDs []string
	// SiteID 是命中的站点 ID (站点级查询时非空).
	SiteID string
	// CameraIDs 是命中的摄像头 ID 集合.
	CameraIDs []string
	// CanonicalName 是**规范地点名** (命中的 zone.name 或 site.name).
	//
	// ★ 为什么需要它:
	//   用户说 "门口", 数据里叫 "东门".
	//   ⇒ LLM 拿到 "门口 (对应摄像头位置: 东门)" 才能建立对应关系;
	//     若只给 "门口", LLM 会判定"未被提及"而拒答 (实测过的失败).
	CanonicalName string
	// Matched 标记是否命中 (未命中时上面所有字段为空).
	Matched bool
	// MatchKind 记录命中方式: "zone" / "alias" / "site" / "prefix".
	MatchKind string
}

// SpatialResolver 解析用户地点词.
type SpatialResolver struct {
	spatial *SpatialDAO
	cameras *CameraDAO
}

// NewSpatialResolver 构造 SpatialResolver.
func NewSpatialResolver(spatial *SpatialDAO, cameras *CameraDAO) *SpatialResolver {
	return &SpatialResolver{spatial: spatial, cameras: cameras}
}

// Resolve 解析用户地点词 → 区域 + 摄像头.
//
// ★ 为什么分级匹配 (而不是一次性模糊搜索):
//
//	安防场景里"检索到错误地点的数据"比"检索不到"危害更大.
//	⇒ 严格分级, 每级都可解释、可审计.
//
// ★ 为什么别名优先于前缀:
//
//	"门口" 是 "东门" 的口语说法 (精确同义) —— 置信度最高.
//	"门" 是所有含门区域的公共前缀 —— 置信度最低.
//	⇒ 别名在前缀之前.
func (r *SpatialResolver) Resolve(query string) (*ResolvedSpace, error) {
	q := strings.TrimSpace(query)
	if q == "" || r.spatial == nil {
		return &ResolvedSpace{}, nil
	}

	zones, err := r.spatial.ListZones("")
	if err != nil {
		return nil, err
	}
	sites, err := r.spatial.ListSites()
	if err != nil {
		return nil, err
	}

	// --- ① 精确匹配 zone.name ---
	for _, z := range zones {
		if z.Name == q {
			return r.buildResult(zones, sites, []string{z.ID}, z.Name, "zone")
		}
	}

	// --- ② 匹配 zone.aliases (口语别名) ---
	for _, z := range zones {
		for _, a := range z.Aliases {
			if strings.TrimSpace(a) == q {
				return r.buildResult(zones, sites, []string{z.ID}, z.Name, "alias")
			}
		}
	}

	// --- ③ 精确匹配 site.name (站点级) ---
	//
	//   命中站点 ⇒ 该站点下的**所有** zone 都是答案.
	//   ⇒ 这就是"问园区 A 发生过什么"能完整召回的原理.
	for _, s := range sites {
		if s.Name == q {
			zoneIDs := make([]string, 0, len(zones))
			for _, z := range zones {
				if z.SiteID == s.ID {
					zoneIDs = append(zoneIDs, z.ID)
				}
			}
			return r.buildResult(zones, sites, zoneIDs, s.Name, "site")
		}
	}

	// --- ④ 前缀匹配 (兜底) ---
	//
	//   ★ 为什么只允许**前缀**而不允许任意子串:
	//     子串匹配会把 "门" 命中 "小门岗"/"热门" ⇒ 假匹配.
	//     前缀匹配 ("东门" 命中 "东门A区") 方向明确, 符合"用户说大区域、
	//     数据是小区域"的常见语义.
	for _, z := range zones {
		if strings.HasPrefix(z.Name, q) {
			return r.buildResult(zones, sites, []string{z.ID}, z.Name, "prefix")
		}
	}

	return &ResolvedSpace{}, nil
}

// buildResult 组装解析结果: 展开层级 + 查摄像头.
func (r *SpatialResolver) buildResult(zones []*Zone, sites []*Site, zoneIDs []string, canonical, kind string) (*ResolvedSpace, error) {
	// ★ 层级展开: 把 zoneIDs 里的每个 zone 递归展开为 {自身 + 全部子孙}.
	//
	//   为什么必须展开:
	//     用户问 "1 号厂房" (父区域) ⇒ 其下的 "东门"/"3 号车间" 都要召回.
	//     只查 camera_zone_id = 父ID 会漏掉所有子区域的摄像头.
	expanded := expandZoneDescendants(zones, zoneIDs)

	cameraIDs, err := r.cameras.ListByCameraZoneIDs(expanded)
	if err != nil {
		return nil, err
	}

	res := &ResolvedSpace{
		ZoneIDs:       expanded,
		CameraIDs:     cameraIDs,
		CanonicalName: canonical,
		Matched:       true,
		MatchKind:     kind,
	}
	if kind == "site" {
		for _, s := range sites {
			if s.Name == canonical {
				res.SiteID = s.ID
				break
			}
		}
	}
	return res, nil
}

// expandZoneDescendants 把 zoneIDs 展开为 {自身 + 全部子孙 zone}.
//
// ★ 为什么需要递归:
//
//	zones.parent_id 表达的是**树** (园区→厂房→车间→通道).
//	⇒ "某区域下的事件" 必须包含所有子孙区域的事件.
//
// ★ 为什么用迭代而非递归:
//
//	树深度不可控 (用户可以造环) ⇒ 递归可能栈溢出.
//	⇒ 迭代 + visited 集合 ⇒ 环也安全 (且不死循环).
func expandZoneDescendants(zones []*Zone, zoneIDs []string) []string {
	if len(zoneIDs) == 0 {
		return nil
	}
	// 建立 parent → children 索引.
	childrenOf := make(map[string][]string, len(zones))
	for _, z := range zones {
		childrenOf[z.ParentID] = append(childrenOf[z.ParentID], z.ID)
	}

	visited := make(map[string]struct{}, len(zoneIDs))
	out := make([]string, 0, len(zoneIDs))
	stack := append([]string{}, zoneIDs...)

	for len(stack) > 0 {
		id := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		if id == "" {
			continue
		}
		if _, seen := visited[id]; seen {
			// 已访问 ⇒ 跳过 (天然防环).
			continue
		}
		visited[id] = struct{}{}
		out = append(out, id)
		stack = append(stack, childrenOf[id]...)
	}
	return out
}
