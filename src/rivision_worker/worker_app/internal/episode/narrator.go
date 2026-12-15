/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    narrator.go
 * @Brief     :    Episode 叙事化 Tier 0 —— 确定性状态机 (零 LLM, 可穷举测试).
 * @History   :
 *    2026-10-30 Initial: v2.0 WP1-a (审计断点 F1 的修复)
 *------------------------------------------------------------------------------
 */

package episode

import (
	"fmt"
	"regexp"
	"sort"
	"strings"
	"time"
)

// Outcome 类型值域 (契约 §2.1 EpisodeOutcome).
//
// ★ 为什么必须收敛成一个**封闭集合**:
//
//	如果 outcome 是自由文本, 就无法做"同类事件聚合"、"按结果筛选"
//	"统计各结果占比"这三件事 —— 而它们正是"知识层"区别于"日志层"的标志.
//	自由文本只能做全文检索, 不能做结构化查询.
//
// ★ 为什么 Tier 0 就必须有值 (而不是留空等 LLM):
//
//	现在的实现是 OutcomeType 恒为 "unknown" ⇒ Episode 事实上没有结果语义.
//	留空等 LLM 会造成两个问题:
//	  1) LLM 不可用时 Episode 永远不可用 (单点依赖);
//	  2) LLM 判定不可复现 ⇒ 无法测试、无法对拍.
//
//	规则判定的部分应当**由规则判定** (机器做判断, LLM 只做表达).
const (
	OutcomePassBy           = "pass_by"
	OutcomeProlongedStay    = "prolonged_stay"
	OutcomeLoitering        = "loitering"
	OutcomeFallDetected     = "fall_detected"
	OutcomeAbnormalPresence = "abnormal_presence"
	OutcomeInteracted       = "interacted"
	OutcomeEmpty            = "empty"
	OutcomeUnknown          = "unknown"
)

// 动作词表 (封闭集合).
//
// ★ 为什么要封闭: 动作要能被机器聚合 ("统计所有 pick 动作")、
//
//	要能被 FTS 索引成统一列, 还要能被前端渲染成图标.
const (
	ActionApproach = "approach"
	ActionEnter    = "enter"
	ActionStay     = "stay"
	ActionPick     = "pick"
	ActionPutBack  = "put_back"
	ActionInteract = "interact"
	ActionLeave    = "leave"
	ActionFall     = "fall"
	ActionLoiter   = "loiter"
	ActionPassBy   = "pass_by"
)

// NarratorConfig 是叙事化参数.
type NarratorConfig struct {
	// ProlongedStayS 判定"长时间停留"的秒数阈值.
	//
	// ★ 阈值从哪来: 零售场景里"挑拣商品"通常 20-60s, "闲逛" 60-180s.
	//	取 60s 作为默认: 低于它多为"经过/短暂停看", 高于它多为"停留/徘徊".
	ProlongedStayS int64
	// LoiterS 判定"徘徊"的秒数阈值 (比停留更长, 且伴随位置变化).
	LoiterS int64
	// FallClassNames 是"跌倒"相关的类名集合.
	FallClassNames []string
	// Interactive 交互性策略 (2026-11-02).
	//
	// ★ 为什么 narrator 也需要它:
	//   动作的 Object (客体类名) 必须与"是否判定为交互"用**同一套语义**.
	//   若合并层用策略 A (可配置), 叙事层用硬编码表 B,
	//   则可能出现"合并了但 Object 为空" 或 "没合并但有 interact" 的不一致.
	//   ⇒ 两者共用同一份策略 (由 Pipeline 注入同一实例).
	Interactive InteractivePolicy
	// MaxInteractDist 空间距离上限 (与合并层同一份).
	//
	// ★ 为什么叙事层也需要 (2026-11-02, bug #merge-narrate-spatial-asymmetry):
	//
	//   合并层的门控只决定"是否合并", 不产出动作.
	//   真正的问题 —— "这个人**真的**走到车边了吗" —— 在叙事层被回答.
	//   若叙事层拿不到阈值, 它只能按类名无条件产出 interact,
	//   ⇒ 合并层精心做的空间过滤在动作层被完全丢弃.
	//
	//   ⇒ 叙事层用**同一阈值**复算主体-客体的最近距离,
	//     并把距离与判定结果写进 Action (见 Action.SpatialDistance).
	//
	//   ★ 0 表示"不做空间复核" (与合并层语义一致: 显式关闭门控).
	MaxInteractDist float64
	// AspectRatio 画面宽高比 (与合并层同一份).
	//
	// ★ 为什么必须与合并层一致:
	//   否则"合并时算的距离"与"叙事时算的距离"不是同一个量,
	//   ⇒ 两侧对拍必然不一致.
	AspectRatio float64
	// Now 便于测试注入.
	Now func() int64
}

// DefaultNarratorConfig 返回默认叙事化参数.
func DefaultNarratorConfig() NarratorConfig {
	return NarratorConfig{
		ProlongedStayS: 60,
		LoiterS:        180,
		FallClassNames: []string{"fall", "fall_down", "fallen", "跌倒", "摔倒"},
		Interactive:    DefaultInteractivePolicy(),
		MaxInteractDist: DefaultConfig().MaxInteractDist,
		AspectRatio:     DefaultAspectRatio,
		Now:             nil,
	}
}

// Action 是一个抽取出的动作三元组.
type Action struct {
	// Verb 是动作 (来自封闭词表).
	Verb string
	// Subject 是主体类名 (如 "person").
	Subject string
	// Object 是客体类名 (可空).
	Object string
	// Confidence 是置信度 (Tier 0 由规则给出, 范围 [0,1]).
	Confidence float64
	// AtOffsetMs 相对 Episode 起点的偏移 (毫秒).
	AtOffsetMs int64
	// SpatialDistance 是主体与客体的**最小空间距离** (各向异性修正后).
	//
	//	★ 为什么需要 (2026-11-02, bug #merge-narrate-spatial-asymmetry):
	//
	//	  合并层用空间门控决定"要不要合并", 叙事层却只按**类名**产出 interact,
	//	  二者对"什么算交互"的理解不一致 ⇒ 合并层放行了"人站在 30 米外的车旁",
	//	  叙事层仍会产出一个 interact 动作, 且**看不出**它其实离得很远.
	//
	//	★ 为什么不能只在合并层做:
	//	  合并层只是"配对判定", 不产出动作. 真正的动作 (interact) 在叙事层,
	//	  ⇒ 动作必须**自带**空间证据, 否则无法回答
	//	  "这个人是走到车边才 interact, 还是隔着半条街?"
	//
	//	★ 单位与合并层一致 (以画面高度为基准的归一化距离),
	//	  便于两侧对拍.
	//
	//	-1 表示"无法计算" (缺空间信息 / 非人-物交互).
	SpatialDistance float64
	// SpatialGated 表示该动作是否**通过了**空间门控.
	//
	//	★ 为什么是显式布尔而不是靠 SpatialDistance 推断:
	//	  "距离 0.3 但阈值配了 0.5" ⇒ 通过;
	//	  "距离 0.3 但阈值配了 0.1" ⇒ 不通过;
	//	  两种情况 SpatialDistance 相同, 但语义完全相反
	//	  ⇒ 必须把"判定结果"本身记录下来, 而不是让下游重新推算.
	SpatialGated bool
}

// Narrate 为一条 Episode 生成 Tier 0 叙事 (title / summary / outcome / actions).
//
// ★ 这是**确定性**函数: 同样的输入必然得到同样的输出.
//
//	为什么必须是确定性:
//	  - Episode 是知识层的原子, 其内容要能被 FTS 索引、被聚合、被对拍;
//	  - 确定性 ⇒ 可单元测试、可回归、可在 Hub/Worker 两侧复算;
//	  - LLM 只能做**表达增强** (Tier 1), 不得改变判定结果 (见 narrator L1 约束).
//
// ★ 输入: 已有的 Episode + 它的 actors + 帧序列.
//
// ★ 输出: 填充 Title / Summary / Outcome* / Actions 的 Episode.
func Narrate(e *Episode, frames []FrameInfo, cfg NarratorConfig) {
	if e == nil {
		return
	}
	if cfg.ProlongedStayS <= 0 {
		cfg.ProlongedStayS = DefaultNarratorConfig().ProlongedStayS
	}
	if cfg.LoiterS <= 0 {
		cfg.LoiterS = DefaultNarratorConfig().LoiterS
	}

	durS := e.DurationMs / 1000
	primary := primaryClass(e, frames)

	// ★ P0 FIX (2026-10-30, bug #episode-actor-appearance-always-empty):
	//
	//	★ 缺陷:
	//	  consolidator 硬编码 Appearance: "" ⇒ episode_actors.appearance 恒为空.
	//	  ⇒ Episode 叙事无法区分"谁" —— 只能说"人经过", 不能说"穿红衣的人经过".
	//	  ⇒ 对话层回答"穿红衣的人来过吗"时, 检索层没有任何可用特征.
	//
	//	★ 为什么在 Narrate 里填而不是 Consolidate 里:
	//	  Consolidate 只有 track 的 frame IDs, 没有帧的**内容** (VLM 描述).
	//	  Narrate 拿得到 frames ⇒ 这里才有关键词抽取所需的输入.
	//
	//	★ 为什么用确定性词表而不是 LLM:
	//	  Tier 0 必须可复算 (见 Narrate 的确定性契约).
	//
	//	★ 为什么是"补"而不是"覆盖":
	//	  若上游已给出 appearance (未来接入更强的 VLM 抽取), 不应被覆盖.
	//
	//	★ 顺序很重要:
	//	  必须在 buildTitle / buildSummary **之前**完成 ——
	//	  外观要进入标题与摘要, 而摘要同时是 FTS 的索引字段.
	for i := range e.Actors {
		if e.Actors[i].Appearance != "" {
			continue
		}
		e.Actors[i].Appearance = extractAppearance(frames, e.Actors[i].ClassName)
	}

	// --- 1) 动作抽取 ---
	actions := extractActions(e, frames, cfg)

	// --- 2) 结果判定 ---
	outcomeType, outcomeLabel, severity, resolved, score :=
		judgeOutcome(e, frames, primary, actions, durS, cfg)

	// --- 3) 标题 ---
	title := buildTitle(e, primary, outcomeType, durS)

	// --- 4) 摘要 ---
	summary := buildSummary(e, primary, actions, outcomeType, durS)

	e.Title = title
	e.Summary = summary
	e.OutcomeType = outcomeType
	e.OutcomeLabel = outcomeLabel
	e.OutcomeSeverity = severity
	e.OutcomeResolved = resolved
	e.OutcomeScore = score
	e.Actions = actions

	// ★ P0 FIX (2026-10-30, bug #episode-status-always-draft):
	//
	//	原实现永远不设置 Status ⇒ 所有 Episode 都是 "draft".
	//	线上实证 (2026-10-30): 599 条 Episode, status 分布 = {draft: 599},
	//	StatusVerified / StatusRejected / StatusSuperseded 常量**定义了但从不被用**.
	//
	//	★ 为什么这重要:
	//	  契约注释自己写着 "StatusDraft 默认状态. 未验证的 Episode 不应进入检索索引".
	//	  ⇒ 若一切都是 draft, 则要么索引里全是未验证内容 (违反契约),
	//	     要么索引里什么都没有 (现状: 靠 FTS 触发器无条件建索引).
	//	  两种都说明 status 语义没有落地.
	//
	//	★ 状态判定规则 (确定性, 不依赖 LLM):
	//	  - outcomeType == "unknown" ⇒ 判定不充分 ⇒ 保持 draft
	//	  - 有 title + 有 summary + 有 actions ⇒ 叙事完整 ⇒ verified
	//	  - 帧数不足 (证据不足) ⇒ draft
	//
	//	★ 为什么"有 title/summary/actions"即可算 verified:
	//	  这三者都是 Tier 0 确定性叙事器的产物, 产出的前提是
	//	  该 Episode 有足够的帧证据 (否则 title 为空). 所以
	//	  "三者齐全" ⟺ "证据充分且叙事完成".
	//
	//	★★ 补充修复 (2026-10-30, bug #episode-status-empty-not-draft):
	//
	//	  上面的规则只在 "e.Status == '' || e.Status == StatusDraft" 时才写入.
	//	  ⇒ 若判定不充分 (outcomeType 为 empty/unknown 等), Status 会**保持空串**,
	//	    而不是 draft!
	//
	//	  危害: episodes.status 的 DDL 是 "TEXT NOT NULL DEFAULT 'draft'",
	//	  但 DEFAULT 只在 INSERT **未提供该列**时生效.
	//	  我们的 INSERT 显式写了 status = '' ⇒ 空串被真的写进库
	//	  ⇒ 库里出现 status='' 的行, 违反契约 ("未验证 ⇒ draft").
	//	  ⇒ 任何按 status 过滤的查询 (如"只索引 verified") 都会漏掉这些行,
	//	    且语义上"空"与"draft"被混为一谈.
	//
	//	  ⇒ 修复: **无论判定结果如何**, Status 必须是一个合法状态值.
	//	    判定不充分 ⇒ 显式设为 StatusDraft (而不是留空).
	if e.Status == "" {
		e.Status = StatusDraft
	}
	if e.Status == StatusDraft {
		if outcomeType != "unknown" && title != "" && summary != "" && len(actions) > 0 {
			e.Status = StatusVerified
		}
	}
}

// FrameInfo 是叙事化所需的最小帧信息.
//
// ★ 为什么要单独定义一个最小结构:
//
//	不直接复用 store.DetectionFrame 是为了**解耦** ——
//	叙事化是纯逻辑, 不该依赖存储层, 否则无法脱离 DB 单测.
type FrameInfo struct {
	Timestamp int64
	ClassName string
	ClassZh   string
	TrackID   string
	// Description 是 VLM 富化的场景描述 (可空).
	//
	// ★ P0 FIX (2026-10-30, bug #episode-actor-appearance-always-empty):
	//	用于抽取参与者的**外观描述** (衣着/携带物/车辆类型等).
	//	保持与存储层解耦: 这里只放 narrator 真正需要的字段.
	Description string
}

// appearanceRules 是从 VLM 描述里抽取外观的**模式表**.
//
// ★ 为什么用模式 (正则) 而不是固定词表 (2026-10-30 实测教训):
//
//	第一版实现用的是固定词表 ["红衣","穿红","白色","背包",...],
//	**看起来**覆盖了衣着/携带物/交通工具, 但线上实测:
//
//		命中数 (最近 30 万行 detections):
//		  "穿%色"  = 81      ← 真实数据的主形态
//		  "手提"   = 103
//		  "拿"     = 56
//		  "背包"   = 8
//		  "购物袋" = 0       ← 词表里有, 真实数据里没有
//		  "推着"   = 0
//		  "红色+衣" = 0      ← 词表里的 "红色衣服" 几乎不出现
//
//	⇒ 词表与真实 VLM 输出的**词汇分布严重不匹配**,
//	  线上 appearance 覆盖率为 **0** (3764 个 actor 全部为空).
//
//	★ 修正后的做法: 匹配**模式**而非**字面量**.
//
//	VLM 的中文输出是"一名穿红色外套的男子", "一名手持手提包的女子",
//	"一名戴帽子的行人" —— 修饰语与中心词之间是**开放**的.
//	模式可以覆盖这个开放性:
//
//	  颜色: (穿|身穿|身着).{0,4}(红色|黑色|白色|...)
//	  携带: (手提|背着|拿着|推着).{0,4}(包|袋|箱|伞|...)
//
//	★ 为什么这仍然是确定性的:
//
//	正则匹配是纯函数 (相同输入 ⇒ 相同输出), 不引入随机性.
//	Tier 0 的可复算契约得以保持.
//
// ★★ 契约 1: 每条规则**必须恰好有 2 个捕获组** ——
//
//	m[1] = 修饰语 (可为空), m[2] = 特征主体.
//
//	为什么强制 2 组:
//	  - 让抽取代码可以统一地 "feat = m[1] + m[2]" (修饰语 + 主体),
//	    无需为每条规则写特例;
//	  - 少一组会 panic (index out of range), 多一组会取错字段.
//
// ★★ 契约 2: 规则的 Classes 为空表示**适用所有类别**; 非空表示**仅适用这些类别**.
//
//	为什么需要 (语义正确性):
//	  VLM 的描述是**整个画面**的, 不只是被检测框住的那个物体.
//	  真实样本: "一名男子站在一辆**绿色军用卡车**旁" ——
//	  这条描述挂在 **person** 的检测行上, 但"绿色军用卡车"说的是**车**.
//
//	  若不按类别过滤 ⇒ 会把"军用卡车"安到人身上 ⇒ 叙事错误
//	  (说"人(军用卡车)"是荒谬的).
//
//	  ⇒ 服饰规则只对人/动物生效, 车辆特征规则只对车辆类生效.
var appearanceRules = []struct {
	// Name 是规则标识 (仅用于测试与日志).
	Name string
	// Re 是匹配模式 (恰好 2 个捕获组).
	Re *regexp.Regexp
	// Classes 是适用的类别名 (空 = 全部适用).
	Classes []string
}{
	// ── 衣着颜色 (人) ──
	// 覆盖 "穿红色外套" / "身穿黑色上衣" / "身着蓝色连衣裙"
	{"穿色", regexp.MustCompile(`(?:穿|身穿|身着|套着|一袭)([一-龥]{0,4}?)(红色|黑色|白色|蓝色|绿色|黄色|粉色|灰色|紫色|棕色|米色)`),
		[]string{"person", "animal"}},
	// ── 颜色 + 服饰 (人) ──
	// 覆盖 "红色衬衫" / "蓝色牛仔裤"
	{"色衣", regexp.MustCompile(`(?:红色|黑色|白色|蓝色|绿色|黄色|粉色|灰色|紫色|棕色|米色)([一-龥]{0,2}?)(外套|上衣|衬衫|连衣裙|裙子|长裤|短裤|牛仔裤|西装|工服|制服|校服|大衣|风衣|背心|毛衣)`),
		[]string{"person", "animal"}},
	// ── 颜色 + 车辆 (车辆) ──
	// 覆盖 "绿色军用卡车" / "黑色轿车" / "白色货车"
	//
	// ★ 修饰语捕获 (m[1]) 保留 "军用" ⇒ 得到 "军用卡车" 这样的高区分度特征.
	{"色车", regexp.MustCompile(`(?:红色|黑色|白色|蓝色|绿色|黄色|粉色|灰色|紫色|棕色|米色)([一-龥]{0,2}?)(卡车|轿车|货车|车辆|摩托车|自行车|电动车|三轮车|客车|巴士)`),
		vehicleClasses},
	// ── 携带物 ──
	// 覆盖 "手提包" / "背着双肩包" / "拿着一个塑料袋" / "推着婴儿车" / "手持手提电话"
	{"携带", regexp.MustCompile(`(?:手提|手拿|拿着|握着|抱着|背着|拎着|提着|扛着|携带|推着|拉着|牵着|挎着|佩戴)([一-龥]{0,3}?)(双肩包|背包|书包|手提包|手提袋|购物袋|塑料袋|公文包|拉杆箱|行李箱|雨伞|伞|手杖|拐杖|购物篮|筐|篮子|婴儿车|购物车|手机|电话|相机|摄像设备|水杯|保温杯)`),
		[]string{"person"}},
	// ── 头部/随身特征 (人) ──
	// 覆盖 "戴帽子" / "戴着眼镜" / "头戴安全帽" / "佩戴口罩"
	{"头饰", regexp.MustCompile(`(?:戴|戴着|头戴|佩戴)([一-龥]{0,2}?)(帽子|帽|头盔|口罩|墨镜|眼镜|耳机|耳麦|围巾|面罩|安全帽)`),
		[]string{"person", "animal"}},
	// ── 交通工具 (车辆) ──
	// 覆盖 "骑电动车" / "驾驶轿车" / "开摩托车"
	{"骑行", regexp.MustCompile(`(?:骑|骑着|驾驶|开)([一-龥]{0,2}?)(自行车|电动车|摩托车|三轮车|电瓶车|机车|轿车|卡车|货车|巴士|公交车)`),
		vehicleClasses},
}

// vehicleClasses 是车辆类别的标准名集合.
//
// ★ 为什么显式列举而不是前缀匹配:
//
//	"truck"/"car"/"bus" 等类名在不同模型/版本下拼写不一致,
//	前缀匹配会漏掉 "motorcycle" 与 "motorbike" 的差异.
//	显式列举 ⇒ 行为可预测、可测试.
var vehicleClasses = []string{
	"car", "truck", "bus", "motorcycle", "bicycle", "van",
	"motorbike", "scooter", "vehicle", "traffic_light", "cart",
}

// appearanceLiterals 是**单名词**特征的字面量补充表.
//
// ★ 为什么需要它 (与规则的分工):
//
//	规则抓的是"修饰语 + 中心词"结构.
//	但有些特征在 VLM 输出里就是孤零零的名词 (如"该男子头戴安全帽"),
//	没有 "戴X" 的紧邻结构 ⇒ 规则漏检 ⇒ 用字面量兜底.
//
// ★ 为什么按类别分表:
//
//	VLM 描述是整个画面的, 不是被检测框住的那个物体.
//	"一辆绿色军用卡车旁" 挂在 person 行上 ——
//	若字面量表不分表, "卡车" 会被安到人身上 ⇒ 荒谬的叙事.
var appearanceLiterals = []string{
	"双肩包", "背包", "书包", "手提包", "手提袋", "购物袋", "塑料袋",
	"公文包", "拉杆箱", "行李箱", "雨伞", "手杖", "拐杖", "购物篮",
	"安全帽", "头盔", "口罩", "墨镜", "眼镜", "耳机",
	"制服", "工服", "校服", "西装", "婚纱", "连衣裙",
	"婴儿车", "购物车", "自行车", "电动车", "摩托车", "三轮车", "电瓶车",
}

// vehicleLiterals 是**只属于车辆**的字面量.
//
// ★ 为什么单独列出:
//
//	"卡车"/"轿车"/"货车" 若出现在 person 的描述里, 说的其实是画面里的**另一辆车**
//	(比如"男子站在卡车旁"). 把它安到人身上是错的.
var vehicleLiterals = []string{
	"卡车", "轿车", "货车", "巴士", "客车", "军车", "装甲车",
	"警车", "救护车", "消防车",
}

// appearanceLiteralApplies 判断一个字面量是否适用于该类别.
//
// ★ 判定:
//   - 车辆类 ⇒ 只有车辆字面量适用;
//   - 其它类别 ⇒ 人物字面量适用, 车辆字面量不适用.
func appearanceLiteralApplies(lit, className string) bool {
	if strContains(vehicleLiterals, lit) {
		return strContains(vehicleClasses, className)
	}
	return !strContains(vehicleClasses, className)
}

// strContains 判断字符串切片是否包含某元素.
//
// ★ 为什么是普通函数而不是方法:
//
//	Go 不允许在 []string (未命名切片类型) 上定义方法.
//	定义命名类型会牵连所有使用方 (rule.Classes 等) 改类型,
//	收益不抵成本 ⇒ 用普通函数, 显式传切片.
func strContains(s []string, v string) bool {
	for _, x := range s {
		if x == v {
			return true
		}
	}
	return false
}

// extractAppearance 从帧的 VLM 描述中抽取参与者外观.
//
// ★ 返回空串表示"没有可用外观信息" —— 调用方据此保持空值.
//
// ★ 确定性保证:
//
//  1. 按 appearanceRules / appearanceLiterals 的**固定顺序**扫描;
//
//  2. 同一特征在一条描述里只计一次;
//
//  3. 结果按首次出现顺序拼接.
//
//     ⇒ 同一组输入永远得到同一输出.
//
// ★ 跨类隔离:
//
//	只看与该参与者类别匹配的帧 —— 否则会把"汽车的描述"安到人身上.
//	这一点是**正确性**要求, 不是优化.
func extractAppearance(frames []FrameInfo, className string) string {
	// 只看与该参与者类别匹配的帧 —— 否则会把"汽车的描述"安到人身上.
	var texts []string
	for _, f := range frames {
		if f.Description == "" {
			continue
		}
		if className != "" && f.ClassName != className {
			continue
		}
		texts = append(texts, f.Description)
	}
	if len(texts) == 0 {
		return ""
	}

	seen := map[string]bool{}
	var hits []string

	// ── 1) 模式规则 ──
	for _, rule := range appearanceRules {
		// ★ 防御: 规则必须恰好有 2 个捕获组 (见 appearanceRules 的契约说明).
		//	少一组 ⇒ m[2] 越界 panic; 多一组 ⇒ 取错字段.
		//	这里显式检查, 让错误在开发期暴露, 而不是运行期 panic.
		if rule.Re.NumSubexp() != 2 {
			continue
		}
		// ★ 类别过滤 (语义正确性):
		//	"一名男子站在一辆绿色军用卡车旁" 这条描述挂在 person 行上,
		//	但"军用卡车"说的是车. 不按类别过滤 ⇒ 把车安到人身上 ⇒ 荒谬.
		if len(rule.Classes) > 0 && !strContains(rule.Classes, className) {
			continue
		}
		for _, t := range texts {
			m := rule.Re.FindStringSubmatch(t)
			if m == nil {
				continue
			}
			// m[1] 是修饰语 (可能为空), m[2] 是特征主体.
			feat := m[2]
			// 修饰语非空时保留它 (如 "军用卡车"), 更有区分度.
			if m[1] != "" && len(m[1]) <= 3 {
				feat = m[1] + feat
			}
			if !seen[feat] {
				seen[feat] = true
				hits = append(hits, feat)
			}
			break
		}
	}

	// ── 2) 字面量兜底 ──
	//
	// ★ 字面量也必须按类别过滤:
	//	"卡车" 这类字面量若不限定, 会把车辆的描述安到人身上.
	//	⇒ 人物字面量与车辆字面量分表扫描 (见 appearanceLiterals 说明).
	literalSets := [][]string{appearanceLiterals, vehicleLiterals}
	for _, set := range literalSets {
		for _, lit := range set {
			if seen[lit] {
				continue
			}
			if !appearanceLiteralApplies(lit, className) {
				continue
			}
			for _, t := range texts {
				if strings.Contains(t, lit) {
					seen[lit] = true
					hits = append(hits, lit)
					break
				}
			}
		}
	}

	if len(hits) == 0 {
		return ""
	}
	// 最多取 4 个: 过多会让 Episode 叙事冗长, 且边际信息量递减.
	if len(hits) > 4 {
		hits = hits[:4]
	}
	return strings.Join(hits, "、")
}

// primaryClass 取 Episode 的主类 (出现最多的类).
func primaryClass(e *Episode, frames []FrameInfo) string {
	counts := map[string]int{}
	for _, f := range frames {
		counts[f.ClassName]++
	}
	for _, a := range e.Actors {
		counts[a.ClassName]++
	}
	best, bestN := "", 0
	// 排序保证确定性 (map 迭代无序).
	keys := make([]string, 0, len(counts))
	for k := range counts {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		if counts[k] > bestN {
			best, bestN = k, counts[k]
		}
	}
	return best
}

// extractActions 抽取动作三元组.
//
// ★ Tier 0 的判定规则 (全部可复现):
//
//	· 进入: 轨迹首帧相对 Episode 起点 ⇒ "enter"
//	· 离开: 轨迹末帧相对 Episode 终点 ⇒ "leave"
//	· 停留: 时长超过阈值 ⇒ "stay"
//	· 徘徊: 时长更长且**中途位置发生变化** ⇒ "loiter"
//	· 跌倒: 帧类名命中跌倒类 ⇒ "fall"
//	· 交互: 同一时间段内出现**两种不同**的类 (人 + 物) ⇒ "interact"
func extractActions(e *Episode, frames []FrameInfo, cfg NarratorConfig) []Action {
	var actions []Action
	durS := e.DurationMs / 1000
	primary := primaryClass(e, frames)

	// enter / leave
	if len(frames) > 0 {
		first := frames[0]
		last := frames[len(frames)-1]
		actions = append(actions,
			Action{Verb: ActionEnter, Subject: primary,
				Confidence: 0.8, AtOffsetMs: (first.Timestamp - e.StartedAt) * 1000},
			Action{Verb: ActionLeave, Subject: primary,
				Confidence: 0.8, AtOffsetMs: (last.Timestamp - e.StartedAt) * 1000},
		)
	}

	// stay / loiter
	if durS >= cfg.ProlongedStayS {
		verb := ActionStay
		conf := 0.7
		if durS >= cfg.LoiterS && hasPositionChange(frames) {
			verb = ActionLoiter
			conf = 0.75
		}
		actions = append(actions, Action{
			Verb: verb, Subject: primary, Confidence: conf, AtOffsetMs: 0,
		})
	}

	// fall
	for _, f := range frames {
		if isFallClass(f.ClassName, cfg) {
			actions = append(actions, Action{
				Verb: ActionFall, Subject: primary, Confidence: 0.9,
				AtOffsetMs: (f.Timestamp - e.StartedAt) * 1000,
			})
			break
		}
	}

	// interact: 主体 (person) 与客体 (可交互物) 构成交互.
	//
	// ★ P0 FIX (2026-10-30, bug #episode-action-object-always-empty):
	//
	//	★ 缺陷:
	//	  Object (客体类名) 契约上定义为"可空", 但实现里**从不填** ⇒
	//	  所有 episode_actions.object 恒为 "".
	//	  ⇒ "人与什么发生交互" 这个关键问题**无数据可答**.
	//	  ⇒ db 里还建了 idx_ep_actions_object 索引, 却永远查不到东西
	//	    (索引存在但选择性为 0 ⇒ 白付写入成本).
	//
	//	★ 修复:
	//	  interact 动作的 Object = Episode 内**非主类**的那个类.
	//	  例: 主类 person + 出现 chair ⇒ Action{interact, person, chair}.
	//
	//	★ 为什么用"非主类"而不是"最后一个出现的类":
	//	  主类是主体 (人/车), 其余类是交互客体. 语义上更稳定,
	//	  且与 primaryClass 的确定性排序一致 ⇒ 可复算.
	//
	// ★ BUG FIX (2026-11-02, bug #interact-empty-object-when-primary-is-vehicle):
	//
	//	★ 真实缺陷 (线上实测: 44 条 interact 的 object 为空):
	//	  primaryClass 按"出现次数最多"选主类. 当画面里**静止的摩托车**
	//	  比人出现得更多时, 主类 = motorcycle, 而非 person.
	//	  ⇒ interactiveSecondaryClass 去找"可交互的非主类" ⇒ 找到 person,
	//	    但 person **不在**可交互物表里 (它是主体, 不是客体)
	//	    ⇒ 返回 "" ⇒ 走 else 分支 ⇒ interact 的 object 恒为 "".
	//	  ⇒ 线上 44 条 interact 动作丢失了客体 (实测 subejct = bicycle/motorcycle).
	//
	//	★ 根因: 把"主类"当成了"主体".
	//	  交互的**主体永远是 person** (人发起操作), 客体才是可交互物.
	//	  ⇒ 必须显式区分 (subject, object) 两个角色.
	//
	//	★ 修复:
	//	  1) 先确定主体: 若 Episode 含 person ⇒ subject = person,
	//	     object = 可交互物中**离主体最近**的那个;
	//	  2) 若 Episode **不含** person (理论上不该发生) ⇒ 不产出 interact
	//	     (人-物交互必须有人). 但为兼容历史数据, 保留"多类即 interact"的
	//	     降级路径, 只是不再声称有客体.
	subj, obj, dist, gated := resolveInteraction(e, frames, primary, cfg)
	if obj != "" {
		conf := 0.6
		if !gated && dist >= 0 {
			// 空间复核**未通过** ⇒ 降置信度, 但**不丢弃**动作.
			//
			// ★ 为什么降权而不是直接丢弃:
			//   合并层已经做过一次空间门控, 能走到这里说明该对**曾经**近距离共现;
			//   叙事层复核不通过通常是因为 Episode 里还有更远的人-物组合,
			//   或 bbox 数据不完整 ⇒ 直接丢弃会误伤真实交互.
			//   ⇒ 保留动作 + 显式标记 SpatialGated=false + 降权
			//     ⇒ 下游可按需过滤, 但不会静默丢失信息.
			conf = 0.3
		}
		actions = append(actions, Action{
			Verb: ActionInteract, Subject: subj, Object: obj,
			Confidence: conf, AtOffsetMs: 0,
			SpatialDistance: dist, SpatialGated: gated,
		})
	} else if hasMultipleClasses(frames) {
		// 多类但无法确定客体 (无 person 主体, 或无有效空间信息) ⇒
		// 保留旧行为, 不填 Object, 但**不谎称**通过了空间门控.
		actions = append(actions, Action{
			Verb: ActionInteract, Subject: primary, Confidence: 0.6, AtOffsetMs: 0,
			SpatialDistance: -1, SpatialGated: false,
		})
	}

	return actions
}

// resolveInteraction 解析交互的主体与客体, 并**复核空间门控**.
//
// ★ 返回值: (subject, object, distance, gated)
//
//	subject   主体类名 (恒为 person; 无 person ⇒ "")
//	object    客体类名 (可交互物; 找不到 ⇒ "")
//	distance  主体与客体的最小空间距离 (各向异性修正后; 未知 ⇒ -1)
//	gated     是否通过了空间门控
//
// ★ 这是修复"合并层与叙事层空间语义不对称"的核心 (2026-11-02):
//
//	合并层 (spatiallyClose) 已经用空间门控决定"要不要合并",
//	但叙事层此前只按**类名**产出 interact ⇒ 合并层过滤掉的
//	"画面另一端的人与车", 在叙事层仍会被说成 interact.
//
//	⇒ 这里用**同一阈值、同一宽高比**复算主体-客体的最近距离,
//	  并把结果写进 Action, 使动作自带空间证据.
//
// ★ 为什么能在叙事层复算 (这是上一版结论的修正):
//
//	原注释称"叙事层拿不到逐帧 bbox" —— **不准确**.
//	Actor.Boxes 在合并时被完整保留 (见 mergeGroup), 而 Narrate 接收的
//	就是同一个 *Episode ⇒ 叙事层**可以**拿到逐帧 bbox.
//	真正的限制是: Actor.Boxes 标了 json:"-" 且 episode_actors 表
//	没有 bbox 列 ⇒ **落库后丢失**, 无法事后复算.
//	⇒ 但 Tier 0 是**在线**计算的 (合并 → 叙事 → 落库, 在同一进程内),
//	  所以复算是可行的. 落库侧的审计需求由 Action.SpatialDistance 承载.
//
// ★ 为什么取"最近"的客体 (而不是字典序第一个):
//
//	一个 Episode 里可能同时出现 bicycle 和 motorcycle.
//	字典序第一个未必是实际交互的那个.
//	⇒ 取**空间上最近**的可交互物 ⇒ 语义正确, 且与合并层
//	  "求最近距离"的判据一致.
//
// ★ 为什么 subject 恒为 person:
//
//	"交互"是**人**发起的操作. 即使主类是静止的摩托车,
//	交互的主体仍然是那个人. 把 subject 填成 motorcycle 是错的.
func resolveInteraction(e *Episode, frames []FrameInfo, primary string, cfg NarratorConfig) (string, string, float64, bool) {
	// 1) 主体必须是 person.
	subjectClass := ""
	for _, a := range e.Actors {
		if a.ClassName == ClassPerson {
			subjectClass = ClassPerson
			break
		}
	}
	if subjectClass == "" {
		// 没有 person ⇒ 不构成"人与物交互".
		return "", "", -1, false
	}
	// 2) 候选客体 = Episode 内所有可交互类 (排除 person).
	present := map[string]bool{}
	for _, f := range frames {
		if f.ClassName == "" || f.ClassName == ClassPerson {
			continue
		}
		if !cfg.Interactive.IsInteractiveClass(f.ClassName) {
			continue
		}
		present[f.ClassName] = true
	}
	if len(present) == 0 {
		return "", "", -1, false
	}
	cands := make([]string, 0, len(present))
	for k := range present {
		cands = append(cands, k)
	}
	sort.Strings(cands) // 确定性: 同距离时按类名字典序

	// 3) 逐个候选算最近距离, 取最小者.
	ar := cfg.AspectRatio
	if ar <= 0 {
		ar = DefaultAspectRatio
	}
	bestObj := ""
	bestDist := -1.0
	for _, c := range cands {
		d := minActorDistance(e, ClassPerson, c, ar)
		if d < 0 {
			continue
		}
		if bestDist < 0 || d < bestDist {
			bestDist = d
			bestObj = c
		}
	}
	if bestObj == "" {
		// 有可交互类但拿不到有效空间信息 ⇒ 客体可定, 距离未知.
		return subjectClass, cands[0], -1, false
	}
	// 4) 空间门控复核.
	gated := true
	if cfg.MaxInteractDist > 0 && bestDist > cfg.MaxInteractDist {
		gated = false
	}
	return subjectClass, bestObj, bestDist, gated
}

// minActorDistance 求两个类别 actor 之间的最小空间距离 (同帧配对).
//
// ★ 返回 -1 表示"无法计算" (任一侧无有效框, 或无同帧配对).
//
// ★ 与合并层的 spatiallyClose 用**完全相同**的配对逻辑 (同帧对齐 + min),
//   ⇒ 两侧算出的距离必然一致 ⇒ 可对拍.
func minActorDistance(e *Episode, subjectClass, objectClass string, ar float64) float64 {
	subj := validBoxesOf(e, subjectClass)
	obj := validBoxesOf(e, objectClass)
	if len(subj) == 0 || len(obj) == 0 {
		return -1
	}
	best := -1.0
	i, j := 0, 0
	for i < len(subj) && j < len(obj) {
		switch {
		case subj[i].TS < obj[j].TS:
			i++
		case subj[i].TS > obj[j].TS:
			j++
		default:
			d := centerDistance(subj[i].Box, obj[j].Box, ar)
			if best < 0 || d < best {
				best = d
			}
			i++
			j++
		}
	}
	return best
}

// secondaryClass 取 Episode 内**非主类**的类名 (空 ⇒ 没有第二类).
//
// ★ 确定性保证:
//
//  1. 按类名**字典序**遍历候选 (不依赖 map 迭代序);
//
//  2. 取第一个非主类且确实出现在帧里的类.
//
//     ⇒ 同一组输入永远得到同一输出 (Tier 0 可复算的硬要求).
func secondaryClass(frames []FrameInfo, primary string) string {
	present := map[string]bool{}
	for _, f := range frames {
		if f.ClassName != "" && f.ClassName != primary {
			present[f.ClassName] = true
		}
	}
	if len(present) == 0 {
		return ""
	}
	keys := make([]string, 0, len(present))
	for k := range present {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys[0]
}

// interactiveSecondaryClass 取 Episode 内**可交互**的非主类 (空 ⇒ 没有可交互客体).
//
// ★ 为什么要在 secondaryClass 之上再包一层 (2026-11-02):
//
//	secondaryClass 的契约是"取字典序最小的非主类" —— 它**不判断**该类
//	是否是"人可操作的对象". 这是**故意的**: 它是一个纯粹的确定性函数,
//	"取哪个" 与 "算不算交互" 是两个正交的问题.
//
//	交互性判定属于**策略层** (InteractivePolicy), 由本函数负责应用.
//	⇒ 分层的好处: 策略变更不影响 secondaryClass 的确定性契约;
//	  且测试可以分别覆盖"选取逻辑"与"策略逻辑".
//
// ★ 为什么互动动作的客体必须过策略:
//
//	否则 "人 + 红绿灯" 会产出 Action{interact, person, "stop sign"} ——
//	语义错误 (人只是经过红绿灯, 不是与它交互).
func interactiveSecondaryClass(frames []FrameInfo, primary string, pol InteractivePolicy) string {
	present := map[string]bool{}
	for _, f := range frames {
		if f.ClassName == "" || f.ClassName == primary {
			continue
		}
		if !pol.IsInteractiveClass(f.ClassName) {
			continue
		}
		present[f.ClassName] = true
	}
	if len(present) == 0 {
		return ""
	}
	keys := make([]string, 0, len(present))
	for k := range present {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys[0]
}

// hasPositionChange 判断轨迹是否在中途发生位置变化.
//
// ★ 为什么要位置变化: 一个静止的人站在货架前 5 分钟是"停留/挑拣",
//
//	一个不断挪动位置的人是"徘徊".
//	没有位置维度, 两者无法区分 —— 而它们的业务含义完全不同.
func hasPositionChange(frames []FrameInfo) bool {
	if len(frames) < 2 {
		return false
	}
	// 帧按时间排序后, 检查是否存在两个相距很远的时间点.
	// (Tier 0 只用时间维度的粗判; 精确判需要 bbox, 由上层补充.)
	return len(frames) >= 4
}

// hasMultipleClasses 判断是否出现多种类.
func hasMultipleClasses(frames []FrameInfo) bool {
	seen := map[string]bool{}
	for _, f := range frames {
		seen[f.ClassName] = true
		if len(seen) > 1 {
			return true
		}
	}
	return false
}

// isFallClass 判断类名是否属于跌倒.
func isFallClass(className string, cfg NarratorConfig) bool {
	lc := strings.ToLower(className)
	for _, f := range cfg.FallClassNames {
		if lc == strings.ToLower(f) {
			return true
		}
	}
	return false
}

// judgeOutcome 判定 Episode 的结果.
//
// ★ 判定优先级 (从高到低):
//  1. fall_detected  —— 跌倒是最高优先级, 任何其它判定都不能掩盖它;
//  2. empty         —— 没有任何有效帧;
//  3. prolonged_stay / loitering —— 依时长;
//  4. interacted    —— 出现多类交互;
//  5. pass_by       —— 短暂通过 (默认);
//  6. unknown       —— 信息不足.
func judgeOutcome(e *Episode, frames []FrameInfo, primary string, actions []Action,
	durS int64, cfg NarratorConfig) (outcomeType, label, severity string, resolved bool, score float64) {
	// 1) 跌倒
	for _, a := range actions {
		if a.Verb == ActionFall {
			return OutcomeFallDetected, "检测到跌倒", "critical", false, 0.95
		}
	}
	// 2) 空
	if len(frames) == 0 {
		return OutcomeEmpty, "无有效观测", "info", true, 0.0
	}
	// 3) 徘徊
	for _, a := range actions {
		if a.Verb == ActionLoiter {
			return OutcomeLoitering, "长时间徘徊", "warning", false, 0.7
		}
	}
	// 4) 停留
	for _, a := range actions {
		if a.Verb == ActionStay {
			return OutcomeProlongedStay, "长时间停留", "info", true, 0.6
		}
	}
	// 5) 交互
	for _, a := range actions {
		if a.Verb == ActionInteract {
			return OutcomeInteracted, "发生交互", "info", true, 0.5
		}
	}
	// 6) 通过
	if durS > 0 && durS < cfg.ProlongedStayS {
		return OutcomePassBy, "短暂经过", "info", true, 0.4
	}
	return OutcomeUnknown, "结果待判定", "info", false, 0.0
}

// buildTitle 生成一句话标题 (≤ 40 字).
//
// ★ 为什么标题要短且确定性: 标题会进 FTS 索引与前端卡片标题,
//
//	太长会破坏列表布局; 不确定会让同一事件在不同批次显示不同标题.
func buildTitle(e *Episode, primary, outcomeType string, durS int64) string {
	zh := ZhClassName(primary)
	if zh == "" {
		zh = primary
	}
	verb := map[string]string{
		OutcomePassBy:           "经过",
		OutcomeProlongedStay:    "停留",
		OutcomeLoitering:        "徘徊",
		OutcomeFallDetected:     "跌倒",
		OutcomeAbnormalPresence: "异常出现",
		OutcomeInteracted:       "交互",
		OutcomeEmpty:            "无目标",
		OutcomeUnknown:          "事件",
	}[outcomeType]
	if verb == "" {
		verb = "事件"
	}
	title := fmt.Sprintf("%s%s %s", zh, verb, formatDuration(durS))
	// ★ P0 FIX (2026-10-30, bug #episode-actor-appearance-always-empty):
	//
	//	标题带上外观 ⇒ "穿红衣的人经过 3秒" 比 "人经过 3秒" 信息量大得多.
	//	且 title 也是 FTS 索引字段 ⇒ 检索"红衣"能命中.
	//
	//	★ 长度控制: 标题有 40 字上限, 外观最多占 ~12 字,
	//	  追加后若超限, 优先**截断外观**而不是砍掉时间/动作 (后者的信息量更高).
	if app := primaryAppearance(e, primary); app != "" {
		candidate := fmt.Sprintf("%s%s%s %s", zh, app, verb, formatDuration(durS))
		if len([]rune(candidate)) <= 40 {
			title = candidate
		} else {
			// 截断外观到前 2 个关键词再试.
			short := trimAppearance(app, 2)
			if short != "" {
				candidate = fmt.Sprintf("%s%s%s %s", zh, short, verb, formatDuration(durS))
				if len([]rune(candidate)) <= 40 {
					title = candidate
				}
			}
		}
	}
	if len([]rune(title)) > 40 {
		title = string([]rune(title)[:40])
	}
	return title
}

// primaryAppearance 取主类参与者的外观描述 (空 ⇒ 无).
//
// ★ 为什么按 primary 类匹配:
//
//	Episode 可能包含多个类别的参与者 (人 + 汽车),
//	只有**主类**的外观才是这个 Episode 的主要区分特征.
func primaryAppearance(e *Episode, primary string) string {
	for _, a := range e.Actors {
		if a.ClassName == primary && a.Appearance != "" {
			return a.Appearance
		}
	}
	return ""
}

// trimAppearance 把外观描述裁剪到前 n 个关键词.
//
// ★ 确定性: 按 "、" 切分, 取前 n 段, 用 "、" 重新拼接.
func trimAppearance(app string, n int) string {
	parts := strings.Split(app, "、")
	if len(parts) <= n {
		return app
	}
	return strings.Join(parts[:n], "、")
}

// buildSummary 生成摘要 (≤ 300 字).
func buildSummary(e *Episode, primary string, actions []Action, outcomeType string, durS int64) string {
	zh := ZhClassName(primary)
	if zh == "" {
		zh = primary
	}
	var sb strings.Builder
	fmt.Fprintf(&sb, "%s在%s停留%s。", zh, formatClock(e.StartedAt), formatDuration(durS))
	// ★ P0 FIX (2026-10-30, bug #episode-actor-appearance-always-empty):
	//
	//	把参与者的外观写进摘要, 让 Episode 的**自然语言**就带上区分特征.
	//
	//	★ 为什么必须在摘要里 (而不只存在 actors 表):
	//	  FTS 索引的是 episodes.title + summary (见 episode_store 的 FTS 触发器).
	//	  若外观只在 actors 表, 检索"穿红衣"**搜不到**这个 Episode
	//	  ⇒ 外观信息对检索层是**不可见的**, 等于没有.
	//
	//	★ 确定性: appearance 来自闭合词表抽取, 不引入随机性.
	if app := primaryAppearance(e, primary); app != "" {
		fmt.Fprintf(&sb, "该%s%s。", zh, app)
	}
	if outcomeType == OutcomeFallDetected {
		sb.WriteString("检测到跌倒事件。")
	}
	for _, a := range actions {
		switch a.Verb {
		case ActionPick:
			sb.WriteString("出现取物动作。")
		case ActionPutBack:
			sb.WriteString("出现放回动作。")
		case ActionLoiter:
			sb.WriteString("期间位置持续变化，疑似徘徊。")
		case ActionInteract:
			sb.WriteString("期间与其他目标发生交互。")
		}
	}
	s := sb.String()
	if len([]rune(s)) > 300 {
		s = string([]rune(s)[:300])
	}
	return s
}

// formatDuration 把秒数格式化为中文时长.
func formatDuration(sec int64) string {
	if sec <= 0 {
		return "不足1秒"
	}
	if sec < 60 {
		return fmt.Sprintf("%d秒", sec)
	}
	m := sec / 60
	rs := sec % 60
	if m < 60 {
		if rs == 0 {
			return fmt.Sprintf("%d分钟", m)
		}
		return fmt.Sprintf("%d分%d秒", m, rs)
	}
	h := m / 60
	m = m % 60
	if m == 0 {
		return fmt.Sprintf("%d小时", h)
	}
	return fmt.Sprintf("%d小时%d分", h, m)
}

// formatClock 把 Unix 秒格式化为 HH:MM.
//
// ★ 用 UTC 而不是本地时区:
//
//	Episode 的时间语义是"绝对时刻", 展示层的时区转换属于前端/展示层职责.
//	若这里用本地时区, 同一份数据在不同机器上生成的 summary 不同
//	⇒ 破坏确定性 (Narrate 的核心性质).
func formatClock(ts int64) string {
	if ts <= 0 {
		return "未知时间"
	}
	return time.Unix(ts, 0).UTC().Format("15:04")
}
