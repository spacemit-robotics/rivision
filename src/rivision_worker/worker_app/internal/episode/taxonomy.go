/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    taxonomy.go
 * @Brief     :    可交互语义的**外部可扩展分类体系** (2026-11-02).
 * @History   :
 *    2026-11-02 Initial
 *------------------------------------------------------------------------------
 */

package episode

import (
	"sort"
	"strings"
)

// TaxonomyGroup 是"人可操作物"的一个**语义类目**.
//
// ★ 为什么是"类目"而不是"类名列表":
//
//	上一版的问题 (bug #semantic-taxonomy-not-extensible):
//	交互性由代码里的五张硬编码表 (载具/容器/家具/设备/动物) 决定.
//	新增品类 ⇒ 改代码 + 重编译 + 重部署.
//	而运维只有两个**整体**开关 (AllowExtraClasses / DisableSemantic),
//	**没有**"扩展语义类别"的手段.
//
//	⇒ 本设计把"类目"提升为**一等配置对象**:
//
//	  interactive:
//	    categories:
//	      - name: 载具
//	        classes: [bicycle, motorcycle, ...]
//	      - name: 包装物
//	        classes: [pallet, carton_large, ...]   # ← 运维自加, 不用改码
//	      - name: 固定设施
//	        fixed: true                            # ← 显式排除
//
//	每个类目可**独立**开关 (enabled), 可**独立**增删类,
//	⇒ 运维可以在不改码的前提下:
//	  - 新增一个业务类目 (如"载具"之外的"工程器具")
//	  - 把某个类目从允许改为排除 (如"货架在零售算交互, 在安防不算")
//	  - 灰度 (只对部分类目启用新语义)
type TaxonomyGroup struct {
	// Name 是类目名 (如 "载具"/"包装物"/"固定设施").
	//
	// ★ 为什么要求唯一:
	//	类目名是运维配置的主键 (要能按名字灰度/关闭),
	//	重名会导致"关掉 A 却影响了 B" ⇒ 必须唯一.
	Name string
	// Classes 是该类目下的类名 (小写精确匹配).
	Classes []string
	// Prefixes 是该类目下的类名前缀 (前缀匹配).
	//
	// ★ 为什么类目也要支持前缀:
	//	类名常有变体 ("cart" / "shopping_cart" / "cart_large"),
	//	逐个列举会漏. 前缀能覆盖一族.
	Prefixes []string
	// Enabled 是否启用该类目.
	//
	// ★ 默认语义: 由 Builtin 标记的类目默认启用;
	//	外部新增的类目默认**启用** (运维写它就是为了用).
	//	⇒ 这里用 *bool, nil 表示"按 builtin 规则取默认".
	Enabled *bool
	// Fixed 为 true 表示这是**排除类目** (固定设施 —— 人只是经过).
	//
	// ★ 为什么要"排除类目"这个概念:
	//	排除是**语义**决策 ("人站在红绿灯旁 ≠ 与红绿灯交互"),
	//	和"允许某个类目"是同一层级的概念.
	//	把它做成类目 (而不是一张散落的 deny list),
	//	才能让运维用**同一套机制**扩展排除项
	//	(如"厂区配电柜 = 固定设施, 不算交互").
	Fixed bool
	// Builtin 表示这是代码内置的默认类目.
	//
	// ★ 为什么要标记:
	//	运维配置需要能"覆盖"内置类目 (如把内置"家具"整体关掉),
	//	又不能"删除"它 (删了会导致语义漂移 ⇒ 不可复算).
	//	⇒ 内置类目只能被 enable/disable + 增补, 不能被真正移除.
	Builtin bool
}

// SemanticTaxonomy 是可交互语义的完整分类体系.
//
// ★ 与旧设计的区别 (这是本次修复的核心):
//
//	旧: 五张硬编码 map + 两个布尔开关.
//	    扩展能力 = 0 (要么整体放宽, 要么整体关闭).
//	新: 有序的类目列表, 每个类目可增删类/启停/标记为排除.
//	    扩展能力 = 运维可在配置里定义任意类目, 无需改码.
//
// ★ 为什么类目是**有序**的:
//
//	判定需要**确定性** (Tier 0 可复算的硬要求).
//	有序 + 显式优先级规则 ⇒ 同一输入永远得同一结果.
type SemanticTaxonomy struct {
	// Groups 是类目列表 (顺序 = 判定优先级).
	Groups []TaxonomyGroup
}

// DefaultTaxonomy 返回内置的默认语义体系.
//
// ★ 为什么保留内置表作为默认:
//	零配置部署必须开箱可用 (与旧行为完全一致),
//	否则升级即行为变更 ⇒ 破坏 Tier 0 的可复算性契约.
//
// ★ 内置类目的划分依据 (COCO 语义 + 通用视觉常识):
//
//	"人可操作物" (人拿/推/骑/坐/用的东西):
//	  - 载具:   bicycle, motorcycle, scooter, cart, stroller, ...
//	  - 容器:   backpack, suitcase, handbag, box, package, basket, ...
//	  - 家具:   chair, bench, table, desk, shelf, counter, ...
//	  - 设备:   umbrella, laptop, phone, camera, ...
//	  - 动物:   dog, cat, bird, horse (宠物互动)
//
//	"固定设施" (人只是**经过**, 不构成交互):
//	  - traffic light, stop sign, fire hydrant, parking meter, ...
//	  - 建筑构件: door, window, sign
func DefaultTaxonomy() SemanticTaxonomy {
	return SemanticTaxonomy{
		Groups: []TaxonomyGroup{
			{
				Name: "固定设施", Builtin: true, Fixed: true,
				Classes: []string{
					"traffic light", "stop sign", "fire hydrant",
					"parking meter", "alarm", "street sign",
					"door", "window", "sign", "pole",
					"tree", "potted plant", "bench sign",
				},
			},
			{
				Name: "载具", Builtin: true,
				Classes: []string{
					"bicycle", "motorcycle", "motorbike", "scooter",
					"tricycle", "cart", "trolley", "stroller",
					"skateboard", "sled", "wagon",
					"shopping cart", "shopping_cart", "wheelbarrow",
				},
			},
			{
				Name: "容器", Builtin: true,
				Classes: []string{
					"backpack", "suitcase", "handbag", "luggage",
					"box", "carton", "package", "basket",
					"bag", "baggage", "briefcase",
					"crate", "container", "bucket", "tote",
				},
			},
			{
				Name: "家具", Builtin: true,
				Classes: []string{
					"chair", "bench", "table", "desk",
					"shelf", "bookshelf", "counter", "reception",
					"checkout", "cashier", "sofa", "couch",
					"stool", "dining table", "tv",
				},
			},
			{
				Name: "设备", Builtin: true,
				Classes: []string{
					"umbrella", "laptop", "cell phone", "mobile phone",
					"phone", "camera", "teddy bear",
					"kite", "baseball bat", "tennis racket", "surfboard",
					"skis", "snowboard", "bottle",
				},
			},
			{
				Name: "动物", Builtin: true,
				Classes: []string{
					"dog", "cat", "bird", "horse", "sheep",
					"cow", "elephant", "bear", "zebra", "giraffe",
				},
			},
		},
	}
}

// groupEnabled 取类目的启用状态 (nil ⇒ 内置默认启用, 外部默认启用).
func (g TaxonomyGroup) groupEnabled() bool {
	if g.Enabled == nil {
		return true
	}
	return *g.Enabled
}

// Merge 把外部配置的类目并入体系.
//
// ★ 合并规则 (决定性, 可复算):
//
//	1. 内置类目先出现, 按 DefaultTaxonomy 的顺序;
//	2. 外部类目按**名字**与内置类目对齐:
//	   - 同名 ⇒ **合并** (外部的 classes/prefixes 追加到内置类目),
//	     并以外部的 enabled 覆盖内置的启用状态;
//	   - 不同名 ⇒ 作为**新类目**追加到末尾;
//	3. 外部类目若标 fixed ⇒ 覆盖内置同名的 fixed 标记.
//
// ★ 为什么按"名字"对齐而不是"类名"对齐:
//
//	运维的心智模型是"我要改**载具**这一类" —— 而不是
//	"我要改 bicycle, motorcycle, scooter 这三个类".
//	按类目名对齐 ⇒ 运维只需知道类目名, 且改一个类目不会漏改同类目下的其他类.
//
// ★ 为什么外部的 classes 是**追加**而不是替换:
//
//	替换会让运维"加一个类"时意外丢掉内置的其它类
//	(如只写 [pallet] ⇒ bicycle/motorcycle 都不再算交互)
//	⇒ 除非显式声明, 否则追加更安全.
//
// ★ 为什么内置类目不能被删除:
//
//	删除 ⇒ 语义随配置漂移 ⇒ 同样的视频在不同时间得到不同结论,
//	破坏 Tier 0 可复算性. 禁用 (enabled=false) 才是正确的"关闭"方式.
func (t SemanticTaxonomy) Merge(extra []TaxonomyGroup) SemanticTaxonomy {
	out := SemanticTaxonomy{Groups: make([]TaxonomyGroup, 0, len(t.Groups)+len(extra))}
	// 1) 内置类目 (深拷贝, 避免改动原切片).
	byName := map[string]int{}
	for _, g := range t.Groups {
		g.Classes = append([]string(nil), g.Classes...)
		g.Prefixes = append([]string(nil), g.Prefixes...)
		byName[strings.ToLower(strings.TrimSpace(g.Name))] = len(out.Groups)
		out.Groups = append(out.Groups, g)
	}
	// 2) 外部类目.
	for _, eg := range extra {
		name := strings.ToLower(strings.TrimSpace(eg.Name))
		if name == "" {
			continue
		}
		if idx, ok := byName[name]; ok {
			// 同名 ⇒ 合并.
			g := &out.Groups[idx]
			g.Classes = append(g.Classes, eg.Classes...)
			g.Prefixes = append(g.Prefixes, eg.Prefixes...)
			if eg.Enabled != nil {
				g.Enabled = eg.Enabled
			}
			if eg.Fixed {
				g.Fixed = true
			}
			continue
		}
		// 不同名 ⇒ 新类目.
		eg.Classes = append([]string(nil), eg.Classes...)
		eg.Prefixes = append([]string(nil), eg.Prefixes...)
		byName[name] = len(out.Groups)
		out.Groups = append(out.Groups, eg)
	}
	return out
}

// IsInteractiveClass 判断某类别是否属于"人可操作物".
//
// ★ 判定规则 (与旧版语义完全兼容, 但可扩展):
//
//	1. 命中**排除类目** (fixed) ⇒ 永远不是 (最高优先级);
//	2. 命中任何**启用的允许类目** ⇒ 是;
//	3. 否则 ⇒ 否.
//
// ★ 为什么排除优先于允许:
//
//	一个类可能同时出现在"允许类目"和"排除类目"里
//	(如 "bench" 既在家具里, 又可能被人视为固定设施).
//	⇒ 排除优先是**安全侧**的选择: 宁可漏判一次交互, 也不要凭空造出交互.
func (t SemanticTaxonomy) IsInteractiveClass(class string) bool {
	c := strings.ToLower(strings.TrimSpace(class))
	if c == "" {
		return false
	}
	// 1) 排除类目 (最高优先级).
	for _, g := range t.Groups {
		if !g.Fixed || !g.groupEnabled() {
			continue
		}
		if g.matches(c) {
			return false
		}
	}
	// 2) 允许类目.
	for _, g := range t.Groups {
		if g.Fixed || !g.groupEnabled() {
			continue
		}
		if g.matches(c) {
			return true
		}
	}
	return false
}

// matches 判断类名是否命中该类目 (精确或前缀).
func (g TaxonomyGroup) matches(class string) bool {
	for _, x := range g.Classes {
		if strings.ToLower(strings.TrimSpace(x)) == class {
			return true
		}
	}
	for _, pre := range g.Prefixes {
		pre = strings.ToLower(strings.TrimSpace(pre))
		if pre != "" && strings.HasPrefix(class, pre) {
			return true
		}
	}
	return false
}

// IsFixedClass 判断某类别是否属于**排除类目** (固定设施 —— 人只是经过).
//
// ★ 为什么与 IsInteractiveClass 分开:
//
//	InteractivePolicy.IsInteractiveClass 的判定顺序是
//	"排除优先于允许" ⇒ 对固定设施类, 最终结果恒为 false.
//
//	但**显式配置** (p.Classes) 是运维的最高优先级信号:
//	业务可能确实要把 "traffic light" 当成交互对象 (例如测试交通灯互动).
//	⇒ 需要一个"只查排除表"的入口, 供 IsInteractiveClass 内部使用,
//	  同时保证排除的语义边界清晰.
func (t SemanticTaxonomy) IsFixedClass(class string) bool {
	c := strings.ToLower(strings.TrimSpace(class))
	if c == "" {
		return false
	}
	for _, g := range t.Groups {
		if !g.Fixed || !g.groupEnabled() {
			continue
		}
		if g.matches(c) {
			return true
		}
	}
	return false
}

// ClassNames 返回体系内所有允许类的类名 (排序后, 供日志/诊断).
func (t SemanticTaxonomy) ClassNames() []string {
	set := map[string]bool{}
	for _, g := range t.Groups {
		if g.Fixed || !g.groupEnabled() {
			continue
		}
		for _, c := range g.Classes {
			set[strings.ToLower(strings.TrimSpace(c))] = true
		}
	}
	out := make([]string, 0, len(set))
	for k := range set {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
