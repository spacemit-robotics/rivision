/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    policy_config.go
 * @Brief     :    交互性策略 / 空间门控的**运行时配置**接线 (2026-11-02).
 * @History   :
 *    2026-11-02 Initial
 *------------------------------------------------------------------------------
 */

package episode

// PolicyOptions 是"从外部配置构造交互策略"的入参.
//
// ★ 为什么需要这个适配层 (bug #interactive-classes-hardcoded):
//
//	原先 InteractivePolicy 与 MaxInteractDist 只能通过改代码 +
//	重编译 + 重部署 来调整 —— 场景演进 (新增品类 / 换阈值) 的成本极高.
//
//	⇒ 这里定义一个与 pkg/config 解耦的最小结构,
//	  由 cmd/main.go 把 yaml 配置翻译过来.
//	⇒ episode 包**不反向依赖** pkg/config (避免包依赖倒置/循环).
type PolicyOptions struct {
	// MaxInteractDist 空间距离上限 (归一化中心距).
	//	nil ⇒ 未配置 ⇒ 使用 DefaultConfig() 的默认值 (0.25).
	//	&0  ⇒ 显式关闭空间门控 (纯时间判定).
	MaxInteractDist *float64
	// Classes 显式可交互类 (精确匹配).
	Classes []string
	// Prefixes 显式可交互类前缀.
	Prefixes []string
	// AllowExtraClasses 宽松模式.
	AllowExtraClasses bool
	// DisableSemantic 关闭语义类别层.
	DisableSemantic bool
	// HasMaxInteractDist 表示 MaxInteractDist 是否被显式配置.
	//
	// ★ 为什么需要这个标志 (而不是用 0 表示"未配置"):
	//	0 是一个**合法取值** (关闭空间门控) 与"未配置"必须能区分,
	//	否则运维想关闭门控却无法表达.
	HasMaxInteractDist bool
	// AspectRatio 画面宽高比 (W/H), 供合并层与叙事层做各向异性修正.
	//
	//	nil 或 <=0 ⇒ 使用 DefaultAspectRatio (16/9).
	AspectRatio *float64
	// Categories 外部定义的语义类目 (可扩展"人可操作物"这一属性).
	//
	//	nil / 空 ⇒ 完全使用内置体系 (与旧行为逐位一致).
	//	非空 ⇒ 与内置体系**合并** (见 SemanticTaxonomy.Merge).
	Categories []TaxonomyGroup
}

// ApplyPolicy 把外部配置翻译成 (Config, NarratorConfig).
//
// ★ 不变式:
//
//	两个返回值的 Interactive 策略**完全一致**.
//
//	为什么必须一致 (与 pipeline.go NewPipeline 的理由相同):
//	  合并层用策略判"是否合并", 叙事层用策略判"动作客体".
//	  两者不一致 ⇒ 数据自相矛盾
//	  (合并了但 Object 为空 / 没合并却出现 interact).
//
// ★ 为什么 MaxInteractDist 现在**同时**落在合并层与叙事层:
//
//	原设计 (2026-11-02 早) 把它当作"只属于合并层"的理由是:
//	"一旦 Episode 合并成功, 它的帧集合就已经通过了空间门控,
//	 叙事层再判一次距离是**冗余**的".
//
//	★ 该理由经 2026-11-02 的代码级复核后**判定为不成立**, 理由有三:
//
//	1) **粒度不匹配**:
//	   合并层的门控回答的是"这两个 Episode **要不要合并**" (配对判定),
//	   叙事层的 interact 回答的是"这个人**做了什么**" (动作判定).
//	   前者是布尔的前置条件, 后者是需要带证据的语义断言.
//	   ⇒ 前者通过, 推不出后者成立.
//
//	2) **合并不蕴含全部成立**:
//	   一个合并后的 Episode 可能含**多对**人-物.
//	   合并层只需"至少有一对够近"即可合并 (它用的是 min 判据),
//	   ⇒ 其余的人-物对可以离得很远.
//	   ⇒ 合并层通过后, 叙事层若不复核, 就会为**远处**的那对人-物
//	     也产出一个 interact 动作 —— 这正是"空间语义不对称"的实质.
//
//	3) **可复算性反而要求叙事层复核**:
//	   动作若不带空间证据, 落库后无法解释"为什么这是 interact".
//	   ⇒ 让叙事层用**同一阈值、同一宽高比**复算, 并把距离写进 Action,
//	     是让动作可审计的唯一办法.
//
//	⇒ 修正后: 阈值同时落在两层, 值相同, 宽高比相同.
//	  合并层用 min 判据决定"能否合并", 叙事层用 min 判据决定"动作是否可信"
//	  (不通过时降权而非丢弃), 两侧算出的距离**逐位一致** ⇒ 可对拍.
//
// ★ 零值安全:
//
//	未配置 (HasMaxInteractDist=false 且三类列表皆空且两个开关皆 false)
//	⇒ 完全等价于 DefaultConfig() / DefaultNarratorConfig().
//
// ★ DisableSemantic 的特殊处理:
//
//	若只设 DisableSemantic=true 而 Classes/Prefixes 为空,
//	则策略变为"什么都不算可交互" (保守).
//	这是运维显式的意图, **不**回退到语义默认值 ——
//	否则"关闭语义层"这个开关将永远无效.
func ApplyPolicy(opts PolicyOptions) (Config, NarratorConfig) {
	cfg := DefaultConfig()
	narr := DefaultNarratorConfig()

	// ── 空间门控阈值 (合并层 + 叙事层共用) ──
	//
	// ★ 为什么现在**同时**落在叙事层 (2026-11-02 修正):
	//
	//	上一版把阈值只放在合并层, 理由是"合并成功后帧集已过门控, 再判冗余".
	//	这个理由**不成立**:
	//	  1) 合并层的门控是**配对判定** (这一对要不要合并), 不是**动作判定**
	//	     ⇒ 它从不产出 interact, 也从不告诉任何人"到底离多远";
	//	  2) 一个合并后的 Episode 可能含**多个**人-物组合,
	//	     合并层只需保证"至少有一对够近" ⇒ 通过合并 ≠ 每一对都够近;
	//	  3) 叙事层的 interact 是按**类名**产的 (与距离无关)
	//	     ⇒ 合并层的空间过滤在动作层被完全丢弃.
	//	⇒ 结论: 阈值必须**同时**落在两层, 且用同一份值.
	if opts.HasMaxInteractDist && opts.MaxInteractDist != nil {
		cfg.MaxInteractDist = *opts.MaxInteractDist
		narr.MaxInteractDist = *opts.MaxInteractDist
	}

	// ── 宽高比 (各向异性修正) ──
	//
	// ★ 为什么合并层与叙事层必须用**同一份**:
	//	否则两侧算出的"距离"不是同一个量 ⇒ 合并层放行、叙事层否决 (或反之),
	//	⇒ 动作与门控结果自相矛盾.
	ar := DefaultAspectRatio
	if opts.AspectRatio != nil && *opts.AspectRatio > 0 {
		ar = *opts.AspectRatio
	}
	cfg.AspectRatio = ar
	narr.AspectRatio = ar

	// ── 交互性策略 (合并层 + 叙事层共用) ──
	// 判断是否"完全未配置": 三类列表皆空 + 两个开关皆 false + 无外部类目.
	explicit := len(opts.Classes) > 0 || len(opts.Prefixes) > 0 ||
		opts.AllowExtraClasses || opts.DisableSemantic || len(opts.Categories) > 0
	if explicit {
		pol := InteractivePolicy{
			Classes:           opts.Classes,
			Prefixes:          opts.Prefixes,
			AllowExtraClasses: opts.AllowExtraClasses,
			DisableSemantic:   opts.DisableSemantic,
		}
		// 外部类目 ⇒ 与内置体系合并 (见 SemanticTaxonomy.Merge).
		//
		// ★ 为什么合并而不是替换:
		//	运维只想"加一个类目", 若替换内置体系 ⇒ 内置的载具/家具等
		//	全部失效 ⇒ 交互量断崖下跌 ⇒ 事故.
		//	⇒ 合并 ⇒ 运维的意图是**增量**, 内置语义保持.
		if len(opts.Categories) > 0 {
			tax := DefaultTaxonomy().Merge(opts.Categories)
			pol.Taxonomy = &tax
		}
		cfg.Interactive = pol
		narr.Interactive = pol
	} else {
		// 未配置 ⇒ 语义类别策略 (DefaultInteractivePolicy).
		def := DefaultInteractivePolicy()
		cfg.Interactive = def
		narr.Interactive = def
	}

	return cfg, narr
}
