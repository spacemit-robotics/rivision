/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    seed.go
 * @Brief     :    内置 Recipe 种子 —— 让 GoalCompiler 在空库上也能命中.
 * @History   :
 *    2026-10-28 Initial: Phase 3 (线上 recipes 表为空 ⇒ 编译恒 no_match)
    10| *------------------------------------------------------------------------------
*/

package orchestration

import (
	"context"
	"fmt"
	"time"
)

// SeedRecipe 是内置的种子 Recipe.
//
// ★ 为什么必须有种子 (2026-10-28 生产实测):
//
//	线上 `rivision-hub.db` 的 recipes 表是**空的** —— 因为 Recipe 原本靠
//	运营在 UI 上手工创建, 没有任何自动化路径。于是:
//	  - GoalCompiler 拿到空候选集 ⇒ 恒返回 `no_match`;
//	  - 编排层的 DAG 引擎 / HITL / 补偿台账**永远不会被触发**;
//	  - 契约 §8「联调第一课」(POST /goals ⇒ status=ready) **无法验收**.
//
//	这不是 bug, 是**冷启动缺口**: 编排层需要"出厂自带"的流程.
//
// ★ 幂等性:
//
//	种子按 **slug + version** 幂等 (与 recipes 表的 UNIQUE(slug,version)
//	一致). 已存在的种子**不覆盖** —— 运营在 UI 上改过的内容不能被
//	启动流程冲掉. 缺哪些补哪些.
type SeedRecipe struct {
	// Slug 是唯一标识 (与 recipes.slug 一致).
	Slug string
	// Recipe 是要写入的 Recipe.
	Recipe *Recipe
}

// BuiltinSeedRecipes 返回内置的种子 Recipe 列表.
//
// ★ 覆盖设计 (对应契约 §4 场景):
//
//  1. retail-visit-coach —— 零售"进店顾客跟进": 查事件 → 摘要 → 生成话术.
//
//  2. retail-churn-review —— 零售"顾客流失复盘": 查事件 → 趋势 → 建议.
//
//  3. security-night-patrol —— 安防"夜间巡查": 查事件 → 告警 → 人工确认投递.
//
//  4. industrial-equipment-check —— 工业"设备点检": 查事件 → 报告 → 人工确认.
//
//     每个 recipe 的 steps 都是**真实可执行**的 (调用已注册的 Agent),
//     不是占位符 —— 否则"种子可编译但一执行就失败", 反而更难排查.
// SeedVersion 是内置种子 Recipe 的版本号.
//
// ★ 版本语义 (与 EnsureSeedRecipes 的升级规则配套):
//
//	种子内容**发生实质变更**时必须 +1, 因为 EnsureSeedRecipes 的规则是
//	"已有种子版本 < 种子版本 ⇒ 允许覆盖升级; 否则跳过".
//	因此若改了种子却忘了升版本, 线上永远用旧种子 (静默失效).
//
//	历史:
//	  v1 - 初版.
//	  v2 - 修正参数声明为 camera_id[] / time_range (P0-1 Scope 契约).
//	       ★ 本次把 v2 的 steps args 改成引用 {{input.camera_ids}},
//	         与 inputs 声明对齐 —— 这是**破坏性变更**, 故升到 v3.
//	  v3 - inputs/steps 统一为 camera_ids + time_range, 与 scope.Scope 契约一致.
const SeedVersion = 3

func BuiltinSeedRecipes() []SeedRecipe {
	now := time.Now().Unix()
	base := func(id, name, slug, desc, industry string, tags []string,
		inputs []RecipeInput, steps []RecipeStep, outputs []RecipeOutput,
		sop RecipeSOP) *Recipe {
		return &Recipe{
			ID: id, Name: name, Slug: slug, Version: SeedVersion,
			Description: desc, Industry: industry,
			Inputs: inputs, Steps: steps, Outputs: outputs,
			SOP:     sop,
			State:   RecipePublished,
			Tags:    tags,
			Trigger: RecipeTrigger{Mode: "manual"},
			Permissions: RecipePermissions{
				RequiredRoles:   []string{"sales_rep", "store_manager", "security_guard", "engineer"},
				ConfirmRequired: false,
				Scopes:          []string{"cameras:read", "events:read"},
			},
			CreatedBy: "system", CreatedAt: now, UpdatedAt: now, PublishedAt: now,
		}
	}

	return []SeedRecipe{
		// ── 1. 零售: 进店顾客跟进 ──
		{
			Slug: "retail-visit-coach",
			Recipe: base("r-visit", "进店顾客跟进", "retail-visit-coach",
				"分析进店顾客行为, 生成销售话术与跟进清单", "retail",
				[]string{"进店", "顾客", "销售", "话术", "跟进", "零售"},
				[]RecipeInput{
					{Key: "camera_ids", Type: "camera_id[]", Required: true,
						Description: "店内摄像头", Inferred: true},
					{Key: "time_range", Type: "time_range", Required: false,
						Description: "统计时间窗", Default: "1h", Inferred: true},
				},
				[]RecipeStep{
					{ID: "s1", Name: "查询进店事件", Kind: StepAgent,
						AgentName: "search_events", TimeoutMs: 60000,
						Args: map[string]string{
							"query":      "进店顾客 停留 浏览",
							"camera_ids": "{{input.camera_ids}}",
							"time_range": "{{input.time_range}}",
						}},
					{ID: "s2", Name: "汇总顾客行为", Kind: StepAgent,
						AgentName: "summarize_events", DependsOn: []string{"s1"},
						TimeoutMs: 60000,
						Args: map[string]string{
							"query":   "{{steps.s1.output.text}}",
							"summary": "{{steps.s1.output.text}}",
						}},
					{ID: "s3", Name: "生成销售话术", Kind: StepAgent,
						AgentName: "generate_advice", DependsOn: []string{"s2"},
						TimeoutMs: 60000,
						Args: map[string]string{
							"query":    "{{steps.s2.output.text}}",
							"question": "如何跟进这批进店顾客? 给出一套销售话术",
						}},
				},
				[]RecipeOutput{
					{Key: "advice", From: "{{steps.s3.output.text}}"},
					{Key: "events", From: "{{steps.s1.output.text}}"},
				},
				RecipeSOP{
					Summary: "查询进店顾客行为并生成跟进话术",
					Prereq:  []string{"摄像头在线", "近 1 小时有检测数据"},
					Roles:   []string{"sales_rep"},
					Steps: []RecipeSOPStep{
						{No: 1, Title: "查进店顾客", Detail: "调取指定摄像头近 1 小时的进店顾客检测事件",
							OwnerRole: "sales_rep", DurationS: 30, LinkedStepID: "s1",
							TalkTrack: "刚才有几位顾客进店, 我先帮您看下他们关注了哪些商品。"},
						{No: 2, Title: "汇总行为", Detail: "把进店顾客的行为归纳成一段小结",
							OwnerRole: "sales_rep", DurationS: 30, LinkedStepID: "s2"},
						{No: 3, Title: "给销售话术", Detail: "根据顾客行为生成可直接使用的沟通话术",
							OwnerRole: "sales_rep", DurationS: 30, LinkedStepID: "s3",
							TalkTrack: "您好, 看您刚才在货架前停留了一会儿, 这款是我们本周热销的, 需要我帮您介绍一下吗?"},
					},
					Escalation: "顾客明确拒绝或要求找店长时升级给店长",
					Checklist:  []string{"已确认话术中的商品与实际在架一致", "已按客户等级调整语气"},
				}),
		},
		// ── 2. 零售: 顾客流失复盘 ──
		{
			Slug: "retail-churn-review",
			Recipe: base("r-churn", "顾客流失复盘", "retail-churn-review",
				"复盘流失顾客的行为轨迹, 定位流失原因", "retail",
				[]string{"流失", "复盘", "顾客", "零售", "留存"},
				[]RecipeInput{
					{Key: "camera_ids", Type: "camera_id[]", Required: true,
						Description: "店内摄像头", Inferred: true},
					{Key: "time_range", Type: "time_range", Required: false,
						Description: "统计时间窗", Default: "1h", Inferred: true},
				},
				[]RecipeStep{
					{ID: "s1", Name: "查询流失顾客", Kind: StepAgent,
						AgentName: "search_events", TimeoutMs: 60000,
						Args: map[string]string{
							"query":      "进店顾客 未购买 离开",
							"camera_ids": "{{input.camera_ids}}",
							"time_range": "{{input.time_range}}",
						}},
					{ID: "s2", Name: "分析趋势", Kind: StepAgent,
						AgentName: "analyze_trend", DependsOn: []string{"s1"},
						TimeoutMs: 60000,
						Args: map[string]string{
							"query": "{{steps.s1.output.text}}",
						}},
					{ID: "s3", Name: "给出留存建议", Kind: StepAgent,
						AgentName: "generate_advice", DependsOn: []string{"s2"},
						TimeoutMs: 60000,
						Args: map[string]string{
							"query":    "{{steps.s2.output.text}}",
							"question": "针对这批流失顾客, 给出留存策略建议",
						}},
				},
				[]RecipeOutput{
					{Key: "advice", From: "{{steps.s3.output.text}}"},
				},
				RecipeSOP{
					Summary: "复盘流失顾客行为并给出留存策略",
					Prereq:  []string{"摄像头在线"},
					Roles:   []string{"store_manager"},
					Steps: []RecipeSOPStep{
						{No: 1, Title: "查流失顾客", Detail: "调取进店后未购买的顾客事件",
							OwnerRole: "store_manager", DurationS: 30, LinkedStepID: "s1"},
						{No: 2, Title: "看趋势", Detail: "分析流失顾客的停留时长与时段分布",
							OwnerRole: "store_manager", DurationS: 30, LinkedStepID: "s2"},
						{No: 3, Title: "定留存策略", Detail: "输出可执行的留存动作清单",
							OwnerRole: "store_manager", DurationS: 30, LinkedStepID: "s3",
							TalkTrack: "针对这批顾客, 建议在离店 24 小时内做一次关怀触达。"},
					},
					Escalation: "流失率连续两天超 10% 升级给区域经理",
					Checklist:  []string{"已确认统计口径", "已与店员对齐在架商品"},
				}),
		},
		// ── 3. 安防: 夜间巡查 ──
		{
			Slug: "security-night-patrol",
			Recipe: base("r-patrol", "夜间巡查", "security-night-patrol",
				"巡查夜间异常, 生成巡查报告并经人工确认后投递", "security",
				[]string{"夜间", "巡查", "安防", "巡逻", "异常", "门口", "门", "昨晚", "晚上", "昨天", "查", "查询", "人", "人员", "看看"},
				[]RecipeInput{
					{Key: "camera_ids", Type: "camera_id[]", Required: true,
						Description: "巡查摄像头", Inferred: true},
					{Key: "time_range", Type: "time_range", Required: false,
						Description: "巡查时间窗", Default: "8h", Inferred: true},
				},
				[]RecipeStep{
					{ID: "s1", Name: "查询夜间异常", Kind: StepAgent,
						AgentName: "search_events", TimeoutMs: 60000,
						Args: map[string]string{
							"query":      "夜间 异常 徘徊 入侵",
							"camera_ids": "{{input.camera_ids}}",
							"time_range": "{{input.time_range}}",
						}},
					{ID: "s2", Name: "生成巡查报告", Kind: StepAgent,
						AgentName: "generate_report", DependsOn: []string{"s1"},
						TimeoutMs: 120000,
						Args: map[string]string{
							"query": "{{steps.s1.output.text}}",
						}},
					// ★ HITL: 报告先给人看, 确认后才允许投递.
					{ID: "s3", Name: "值班长确认报告", Kind: StepHuman,
						DependsOn: []string{"s2"}, TimeoutMs: 0,
						UserHint: "请值班长确认巡查报告内容, 确认后系统才会投递给值班人员"},
				},
				[]RecipeOutput{
					{Key: "report", From: "{{steps.s2.output.text}}"},
				},
				RecipeSOP{
					Summary: "夜间异常巡查, 出报告并经值班长确认后投递",
					Prereq:  []string{"摄像头在线", "值班长在岗"},
					Roles:   []string{"security_guard"},
					Steps: []RecipeSOPStep{
						{No: 1, Title: "查夜间异常", Detail: "调取夜间时段的异常检测事件",
							OwnerRole: "security_guard", DurationS: 60, LinkedStepID: "s1"},
						{No: 2, Title: "出巡查报告", Detail: "把异常事件整理成可读的巡查报告",
							OwnerRole: "security_guard", DurationS: 60, LinkedStepID: "s2"},
						{No: 3, Title: "值班长确认", Detail: "值班长核对报告无误后确认投递",
							OwnerRole: "security_guard", DurationS: 60, LinkedStepID: "s3"},
					},
					Escalation: "确认超时 10 分钟未处理则升级给安保主管",
					Checklist:  []string{"已核对摄像头编号", "已确认无重复告警"},
				}),
		},
		// ── 4. 工业: 设备点检 ──
		{
			Slug: "industrial-equipment-check",
			Recipe: base("r-equip", "设备点检", "industrial-equipment-check",
				"巡检设备状态, 生成点检报告并经工程师确认后归档", "industrial",
				[]string{"设备", "点检", "巡检", "工业", "工厂"},
				[]RecipeInput{
					{Key: "camera_ids", Type: "camera_id[]", Required: true,
						Description: "设备摄像头", Inferred: true},
					{Key: "time_range", Type: "time_range", Required: false,
						Description: "点检时间窗", Default: "24h", Inferred: true},
				},
				[]RecipeStep{
					{ID: "s1", Name: "查询设备状态", Kind: StepAgent,
						AgentName: "search_events", TimeoutMs: 60000,
						Args: map[string]string{
							"query":      "设备 运转 异常 停机",
							"camera_ids": "{{input.camera_ids}}",
							"time_range": "{{input.time_range}}",
						}},
					{ID: "s2", Name: "生成点检报告", Kind: StepAgent,
						AgentName: "generate_report", DependsOn: []string{"s1"},
						TimeoutMs: 120000,
						Args: map[string]string{
							"query": "{{steps.s1.output.text}}",
						}},
					{ID: "s3", Name: "工程师确认归档", Kind: StepHuman,
						DependsOn: []string{"s2"}, TimeoutMs: 0,
						UserHint: "请工程师确认点检报告, 确认后归档并通知设备管理方"},
				},
				[]RecipeOutput{
					{Key: "report", From: "{{steps.s2.output.text}}"},
				},
				RecipeSOP{
					Summary: "设备状态点检, 出报告并经工程师确认后归档",
					Prereq:  []string{"设备摄像头在线", "点检表已就位"},
					Roles:   []string{"engineer"},
					Steps: []RecipeSOPStep{
						{No: 1, Title: "查设备状态", Detail: "调取设备相关的检测与告警事件",
							OwnerRole: "engineer", DurationS: 60, LinkedStepID: "s1"},
						{No: 2, Title: "出点检报告", Detail: "整理成标准点检报告",
							OwnerRole: "engineer", DurationS: 60, LinkedStepID: "s2"},
						{No: 3, Title: "工程师确认", Detail: "工程师签字确认后归档",
							OwnerRole: "engineer", DurationS: 60, LinkedStepID: "s3"},
					},
					Escalation: "发现停机或安全风险立即升级给设备主管",
					Checklist:  []string{"已核对设备编号", "已记录异常等级"},
				}),
		},
	}
}

// EnsureSeedRecipes 把内置种子写入 Store.
//
// ★ 幂等: 按 slug 判重 —— 已存在且版本 >= 种子版本则跳过, **不覆盖运营手工改版**.
//
//	系统种子升级: 同 ID 且种子版本更大时允许覆盖 (关键词/流程升级).
//
// 返回写入的条数与跳过的条数.
func EnsureSeedRecipes(ctx context.Context, s Store) (seeded, skipped int, err error) {
	if s == nil {
		return 0, 0, fmt.Errorf("orchestration: nil store")
	}
	for _, sr := range BuiltinSeedRecipes() {
		if sr.Recipe == nil {
			continue
		}
		existing, gerr := s.GetRecipeBySlug(ctx, sr.Slug)
		if gerr != nil {
			return seeded, skipped, fmt.Errorf("orchestration: check seed %s: %w", sr.Slug, gerr)
		}
		if existing != nil {
			// 系统种子升级: 同 ID 且种子版本更大时允许覆盖 (关键词/流程升级).
			// 运营手工改的 (ID 不同) 永不覆盖.
			if existing.ID != sr.Recipe.ID || existing.Version >= sr.Recipe.Version {
				skipped++
				continue
			}
		}
		if serr := s.SaveRecipe(ctx, sr.Recipe); serr != nil {
			return seeded, skipped, fmt.Errorf("orchestration: save seed %s: %w", sr.Slug, serr)
		}
		seeded++
	}
	return seeded, skipped, nil
}
