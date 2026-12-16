/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    intent.go
 * @Brief     :    Parses natural language queries into a structured ParsedIntent.
 *
 * @Search    :
 *    Hub 直接将用户查询转发给 Worker，Worker 使用 FTS5 搜索。
 *    FTS5 同时索引 class_name (英文) 和 class_zh_name (中文)，
 *    因此 "自行车" 和 "bicycle" 都能匹配。
 *
 * @History   :
 *    2026-08-10 注释补全
 *    2026-08-13 简化: 移除 Hub 映射，FTS5 直接搜索中文
 *------------------------------------------------------------------------------
 */

package search

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/rivision/rivision_hub/hub_app/pkg/llm"
)

// Package-level explicit local timezone loader.
// Uses Asia/Shanghai to ensure consistent "today" calculation regardless of
// system TZ environment variable or systemd service configuration.
var localLoc = func() *time.Location {
	loc, err := time.LoadLocation("Asia/Shanghai")
	if err != nil {
		// Fallback to local timezone if loading fails
		return time.Local
	}
	return loc
}()

// IntentParser extracts time ranges, colors, vehicle types, and locations
// from the user's natural language query.
type IntentParser struct {
	colorRe    *regexp.Regexp
	vehicleRe  *regexp.Regexp
	locationRe *regexp.Regexp
	timeRe     *regexp.Regexp
	llmClient  *llm.Client // optional LLM client for enhanced parsing

	// ★ P0 FIX (2026-10-10, refactor #intent-prompt-externalize):
	//   解析 prompt 从 config/prompts/intent_<industry>.json 加载, 支持热加载.
	//   如果 promptManager == nil, 退回硬编码 fallback prompt (行为不变).
	promptManager *PromptManager

	// ★ G-16 FIX (2026-10-28, bug #intent-parser-shared-industry-data-race):
	//   原实现用 `industry string` 共享字段 + SetIndustry() 临时设置,
	//   在 Engine.Search / Handlers.SearchParse 中被并发请求互相覆盖.
	//
	//   根因: IntentParser 是**进程内单例** (Engine 持有唯一实例), 而 HTTP
	//   请求是并发的. 请求 A SetIndustry("retail") 之后、解析之前, 请求 B
	//   SetIndustry("manufacturing") 会把 A 的行业覆盖掉 ⇒ A 的 query 用错了
	//   行业的 intent_prompt ⇒ 意图分类被系统性污染 (且是 data race).
	//
	//   修复: industry 改为**请求级参数**, 沿调用链显式传递, 不再存共享状态.
	//   Parse/ParseWithLLM/ParseWithForcedIntent 保留为"默认行业"包装,
	//   新的 *WithIndustry 变体接受显式 industry.

	// 预编译的 VehicleType → COCO 类名映射
	vehicleToClassMap map[string]string

	// now reads the current time. It is a field so a reference run can pin
	// the clock: a parser whose output depends on the wall clock cannot be
	// compared against another implementation, because the comparison would
	// be a race rather than a test. It defaults to `time.Now`.
	now func() time.Time
}

// NewIntentParser creates an IntentParser.
// If llmClient is nil, regex-only parsing is used; otherwise LLM enhancement
// is attempted first with fallback to regex rules.
func NewIntentParser(llmClient *llm.Client) *IntentParser {
	// 预编译时间词正则
	//
	// ★ 2026-10-26: 相对时间窗口统一用 relativeWindowExpr, 与 parseTimeRange /
	//   buildCleanedQuery 共用同一表达式. 此前这里只写 `过去\s*\d+\s*小时`,
	//   既漏中文数字也漏"半", 与解析侧不一致 (三处各写一份是历史 bug 的根因).
	timePatterns := []string{
		`今天`, `昨天`, `前天`, `现在`, `刚才`,
		`\d+小时前`, `\d+分钟前`, `\d+天前`,
		relativeWindowExpr,
		`上午`, `下午`, `早上`, `晚上`, `中午`,
	}
	combinedTimeRe := regexp.MustCompile(strings.Join(timePatterns, `|`))

	// VehicleType → COCO 类名映射（用于 regex 路径生成 ObjectTypes）
	// P0 FIX (2026-09-02): 必须包含完整的 COCO 英文类名，否则 regex 路径会漏匹配
	// 历史问题: "bicycle" 不在正则中导致 regex 路径完全无法识别，只能依赖 LLM,
	//          而 Qwen3-0.6B 又会把 "car" 错配成 "bicycle"，造成严重误分类.
	vehicleToClass := map[string]string{
		// 中文 → COCO
		"汽车": "car", "轿车": "car", "车": "car",
		"特斯拉": "car", "比亚迪": "car", "蔚来": "car", "小鹏": "car",
		"宝马": "car", "奔驰": "car", "奥迪": "car", "大众": "car",
		"丰田": "car", "本田": "car", "日产": "car", "现代": "car",
		"SUV": "car", "MPV": "car", "越野车": "car", "商务车": "car",
		"面包车": "car", "厢式货车": "truck",
		"卡车": "truck", "货车": "truck", "渣土车": "truck", "大货车": "truck",
		"三轮车": "truck",
		"摩托":  "motorcycle", "摩托车": "motorcycle",
		"电动车": "motorcycle", "电瓶车": "motorcycle", "电摩": "motorcycle",
		"自行车": "bicycle", "单车": "bicycle", "山地车": "bicycle",
		"公路车": "bicycle", "变速车": "bicycle", "共享单车": "bicycle",
		"公交车": "bus", "大巴": "bus", "中巴": "bus", "校车": "bus",
		"人": "person", "人员": "person", "行人": "person",
		"狗": "dog", "猫": "cat",
		// 英文 COCO 类名 → COCO（直传）
		"car": "car", "truck": "truck", "motorcycle": "motorcycle",
		"bicycle": "bicycle", "bus": "bus", "person": "person",
		"dog": "dog", "cat": "cat",
		// 英文别名 → COCO
		"bike": "bicycle", "bikes": "bicycle",
		"cars": "car", "trucks": "truck",
		"motorbike": "motorcycle", "scooter": "motorcycle",
		"people": "person", "pedestrian": "person",
		// 扩展 COCO 类
		"bird": "bird", "birds": "bird",
		"horse": "horse", "horses": "horse",
		"cow": "cow", "cows": "cow",
		"sheep":    "sheep",
		"airplane": "airplane", "train": "train",
		"boat":          "boat",
		"traffic light": "traffic light",
		"fire hydrant":  "fire hydrant", "stop sign": "stop sign",
	}

	return &IntentParser{
		colorRe: regexp.MustCompile(`(黑色|白色|红色|蓝色|灰色|黄色|绿色|银色|金色|黑|白|红|蓝|灰|黄|绿|银|金)`),
		// P0 FIX (2026-09-02): 必须包含完整的 COCO 英文类名 (bicycle/motorcycle/bus/person)
		// 长词必须放在短词前面，否则短词会优先匹配（如 "bike" 在 "bicycle" 之前匹配）
		// 历史问题: regex 没有 bicycle/person → "bicycle" / "person" 查询无法被识别为 vehicle 类型，
		//          只能依赖 LLM，导致 LLM 把 "car" 误配成 "bicycle"
		// 包含的 COCO 类: bicycle, motorcycle, bus, truck, person, car, dog, cat, bird, horse, cow, sheep
		vehicleRe:         regexp.MustCompile(`(法拉利|特斯拉|比亚迪|蔚来|小鹏|宝马|奔驰|奥迪|大众|丰田|本田|日产|现代|兰博基尼|保时捷|玛莎拉蒂|五菱宏光|公交车|大巴|校车|中巴|渣土车|大货车|厢式货车|三轮车|面包车|越野车|SUV|MPV|商务车|共享单车|山地车|公路车|变速车|自行车|摩托车|电瓶车|电摩|电动车|卡车|货车|汽车|轿车|特斯拉|比亚迪|蔚来|小鹏|大巴|摩托|车|bicycle|motorcycle|person|truck|bus|dog|cat|bird|horse|cow|sheep|car|bike|train|airplane|boat|人|人员|行人|狗|猫|鸟|马|牛|船|火车)`),
		locationRe:        locationWordMatcher,
		timeRe:            combinedTimeRe,
		llmClient:         llmClient,
		vehicleToClassMap: vehicleToClass,
		now:               time.Now,
	}
}

// SetClock pins the parser's clock.
//
// The parser's time-range output depends on the current time, so two
// implementations cannot be compared against each other without pinning it —
// the comparison would be a race rather than a test.
//
// @param now - the clock to use, or nil to restore the wall clock.
func (p *IntentParser) SetClock(now func() time.Time) {
	if now == nil {
		p.now = time.Now
		return
	}
	p.now = now
}

// SetPromptManager injects the prompt manager for externalized intent prompt.
//
// 用途: 把 IntentParser 与 PromptManager 关联, 让 ParseWithLLM 从
//
//	config/prompts/intent_<industry>.json 加载 prompt (支持 fsnotify 热加载).
//	行为兼容: 如果 pm == nil, ParseWithLLM 自动回退到硬编码 fallback prompt.
func (p *IntentParser) SetPromptManager(pm *PromptManager) {
	p.promptManager = pm
}

// SetIndustry 保留为**已废弃**的兼容入口.
//
// ★ G-16 FIX (2026-10-28, bug #intent-parser-shared-industry-data-race):
//
//	该方法写入 IntentParser 的**共享字段**, 而 IntentParser 是进程内单例,
//	并发请求会互相覆盖 industry ⇒ 请求用错行业的 intent_prompt, 且触发
//	data race.
//
//	新代码**必须**使用 ParseWithIndustry / ParseWithForcedIntentIndustry /
//	ParseWithLLMIndustry 显式传入 industry. 本方法仅保留给尚未迁移的调用方,
//	调用后 industry 立即失效 (不再参与任何解析), 因此不会再产生跨请求污染.
func (p *IntentParser) SetIndustry(industry string) {
	slog.Default().Warn("IntentParser.SetIndustry is deprecated and has no effect; "+
		"use ParseWithIndustry/ParseWithLLMIndustry with an explicit industry",
		"industry", industry)
}

// resolveIndustry 把调用方传入的 industry 归一化为有效的行业 ID.
//
//	空值 / 纯空白 → DefaultIndustry ("security").
//	带首尾空白 → 去掉空白后返回 (否则 " retail " 匹配不到配置).
func resolveIndustry(industry string) string {
	industry = strings.TrimSpace(industry)
	if industry == "" {
		return DefaultIndustry
	}
	return industry
}

// ParseWithIndustry 在**请求级**指定行业的情况下解析 query.
//
// ★ G-16 FIX (2026-10-28): industry 不再存于 IntentParser 的共享字段,
// 而是沿调用链显式传递. 这样 IntentParser 保持**并发安全**: 多个请求可以
// 同时用不同 industry 解析, 互不干扰.
//
// industry 为空时使用 DefaultIndustry ("security").
func (p *IntentParser) ParseWithIndustry(query, industry string) *ParsedIntent {
	if p.llmClient != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		result, err := p.ParseWithLLMIndustry(ctx, query, industry)
		if err == nil && result != nil {
			// ★ 2026-11-03 (bug #llm-cleaned-query-drops-action-semantics):
			//
			//	LLM 的 cleaned_query 会**丢弃动作语义词**.
			//	生产实测: "门口徘徊" → cleaned_query="人" (动作词 "徘徊" 丢失).
			//
			//	根因是 prompt 的 few-shot 示例本身在教 LLM 丢弃动作词:
			//	  输入: "有人经过吗"  输出: {"cleaned_query":"人"}
			//
			//	★ 为什么在这里修 (而不是改 prompt):
			//	  1. prompt 是**外部配置文件** (config/prompts/*.json), 热更新会覆盖
			//	     代码里的任何默认值 ⇒ 改 prompt 不是可靠修复点.
			//	  2. prompt 示例服务于**意图分类**, 而召回需要的是**完整语义增量**,
			//	     两者目标本就冲突.
			//	  3. 本修复是**确定性**的: 不依赖 LLM 输出 ⇒ 可预测、可测试.
			//
			//	★ 为什么只补**短**动作词 (<3 字符):
			//	  Worker 的 FTS5 分支要求 >=3 字符且多 phrase 是 **AND** 语义
			//	  (buildFts5MatchExpr 拼接多个 phrase) ⇒ 补长词会**收紧**召回.
			//	  短词 (<3 字符) 在 worker 侧走 LIKE 兜底 (OR 语义) ⇒ 只增不减.
			//	详见 restoreActionSemantics 的零回归论证.
			originalCleaned := result.CleanedQuery
			result.CleanedQuery = restoreActionSemantics(query, result.CleanedQuery)
			if result.CleanedQuery != originalCleaned {
				slog.Default().Info("restored action semantics into cleaned_query",
					"query", query,
					"cleaned_query_before", originalCleaned,
					"cleaned_query_after", result.CleanedQuery)
			}
			slog.Default().Info("intent parsed by LLM",
				"query", query, "cleaned_query", result.CleanedQuery,
				"intent", result.Intent)
			// ★ P0 FIX (2026-10-10, bug #complex-entity-cleaned-query-collapse):
			//   原问题: complex_entity_query 的 LLM prompt 让 LLM 把 cleaned_query
			//           简化为 "人" (只留核心主体), 但我们的 SQL 召回要靠完整 query
			//           才能命中 VLM 描述中的所有 token. 直接用完整 query 也不行,
			//           因为 worker 端 SQLite LIKE 整串 40字+ 1.2GB db 8s 内跑不完.
			//   修复: 对 complex_entity_query, 强制 cleaned_query = 提取的关键 tokens
			//         (颜色 + 位置 + 实体词, 2-4 个), 保持召回效率.
			//         LLM SemanticFilter 仍基于完整 query 评分.
			if result.Intent == "complex_entity_query" {
				// ★★★ P1 FIX (2026-10-15, bug #llm-misclassify-complex-entity):
				//   Qwen3-0.6B 小模型常把 "行人"/"汽车" 这种单类目查询误判为 complex_entity_query
				//   (模仿 few-shot 中 person+color+airport 例子), 触发 LLMSemanticFilter LLM 二判,
				//   1 个候选帧描述被评 1 次, 阈值 7, 多被过滤掉. 实测 "行人" 5w 条变 1 条.
				//   修复: 用 isComplexEntityQuery (regex 多实体/多颜色/多动作词) 二次校验,
				//         LLM 判了 complex_entity 但 regex 不认 → 降级为 vehicle_search / person_search.
				reallyComplex, _ := isComplexEntityQuery(query)
				if !reallyComplex {
					slog.Default().Info("LLM classified as complex_entity_query but regex disagrees, downgrading",
						"query", query)
					// 智能降级: 有 VehicleType → vehicle_search, 有 Color → color_search, 其他 → general_search
					// 注: router.go 没有 person_search case, "行人" 在 vehicle_search 路径也能正确查 person class.
					if result.VehicleType != "" {
						result.Intent = "vehicle_search"
					} else if result.Color != "" {
						result.Intent = "color_search"
					} else {
						result.Intent = "general_search"
					}
				}
				result.CleanedQuery = extractComplexEntityKeyTokens(query)
			}
			return result
		}
		slog.Default().Warn("LLM intent parse failed, fallback to regex",
			"query", query, "error", err)
	}

	intent := &ParsedIntent{
		Query:    query,
		Intent:   "general_search",
		Metadata: make(map[string]interface{}),
	}

	q := strings.TrimSpace(query)
	if q == "" {
		return intent
	}

	// 时间范围 (优先级: HH:MM-HH:MM > 今天HH:MM > 今天/昨天/前天 > 过去N小时/分钟 > 默认)
	intent.TimeRange = p.parseTimeRange(q)

	// 颜色
	// ★ P0 FIX (2026-10-27, bug #color-single-char-in-location):
	//   同 Parse() —— 在"位置词已遮蔽"的文本上提取, 避免 "收银台" 的"银".
	if match := p.extractColor(q); match != "" {
		intent.Color = match
		intent.Metadata["color"] = match
	}

	// 车辆类型 + ObjectTypes 推导
	// ★ P0 FIX (2026-10-27, bug #location-words-misread-as-vehicle):
	//   同 Parse() —— 在"位置词已遮蔽"的文本上提取实体, 避免
	//   "停车场"/"车库"/"人行道" 里的单字被当成真实车辆/人员.
	if vt, className := p.extractVehicle(q); vt != "" {
		intent.VehicleType = vt
		intent.Metadata["vehicle_type"] = vt
		if className != "" {
			intent.ObjectTypes = []string{className}
		}
	}

	// 位置
	if match := p.locationRe.FindString(q); match != "" {
		intent.Location = match
		intent.Metadata["location"] = match
	}

	// P0 Fix: regex 路径生成 CleanedQuery
	intent.CleanedQuery = p.buildCleanedQuery(q, intent)

	// 总体意图分类
	intent.Intent = classifyIntent(q, intent)

	// ★ P0 FIX (2026-10-10, bug #complex-entity-cleaned-query-collapse):
	//   同 LLM 路径处理: regex 路径对 complex_entity_query 也用 key tokens.
	if intent.Intent == "complex_entity_query" {
		intent.CleanedQuery = extractComplexEntityKeyTokens(query)
	}

	// ★ 2026-11-03 (bug #llm-cleaned-query-drops-action-semantics):
	//   同 LLM 路径: 恢复被清洗掉的动作语义词 (短词优先, 见 restoreActionSemantics).
	//   必须放在 complex_entity_query 分支**之后** ——
	//   因为 extractComplexEntityKeyTokens 会把 cleaned 重置成纯实体词,
	//   若在其之前恢复会被覆盖.
	intent.CleanedQuery = restoreActionSemantics(query, intent.CleanedQuery)

	return intent
}

// ParseWithForcedIntent 在"用户已通过 @mention 显式指定 agent"时使用.
//
// ★★★ 架构原则 (2026-10-23, bug #at-mention-intent-responsibility):
//
//	意图被解析了两次. 第一次是用户用 @mention 表达的 (强约束, 明确),
//	第二次是 Parse() 对残句重新猜测 (弱约束, 易错).
//
//	根因链 (每一环都已实测确认):
//	  1. extractMentions() 只把 @事件摘要 写进 req.AgentNames,
//	     **从不**从 req.Query 里剥离 "@事件摘要" —— 见 router.go:54-100.
//	  2. forceAgentMode=true, 所以 buildTools() 只下发 1 个 tool, prompt 也变短.
//	     看起来"@ 已经生效了".
//	  3. 但真正传给 agent 的 query 仍由 **0.6B LLM** 决定.
//	     system prompt 只有一句软约束 (router.go:1837):
//	       "Always PASS the user's query (without the @ prefix) as the tool's query argument."
//	     对 Qwen3-0.6B 而言这不是保证, 只是建议.
//	  4. LLM 交出的 query (可能是 "执行"/"总结", 也可能仍含 "@事件摘要")
//	     才是 agent 的检索输入 —— 它会被 Parse() 再猜一次意图.
//	  5. 猜错 → general_search → ForceNoText=false
//	     → cleaned_query="执行" 去做 description LIKE '%执行%' → 0 行.
//
//	关键洞察: **@mention 是确定性信号, LLM 是概率性信号.
//	当确定性信号存在时, 绝不能让概率性信号重新解释它.**
//
//	本方法让"@事件摘要" 直接决定检索意图, 完全跳过 classifyIntent,
//	于是 forceAgentMode 这条硬路径才真正贯通到检索层.
//
//	安全设计:
//	  - forcedIntent 只接受**白名单**内的值 (见 ValidForcedIntents), 防止外部注入.
//	  - 即使强制了 summary_search, 实体解析 (Color/VehicleType/TimeRange/Location)
//	    仍然照常执行 —— 只锁"意图类型", 不锁"检索条件".
//	    这很关键: "@事件摘要 最近有黑色车吗" 仍会正确保留颜色+时间过滤.
//	  - forcedIntent 不可见时静默回退到正常解析 (fail-open, 不引入新故障).
func (p *IntentParser) ParseWithForcedIntent(query, forcedIntent string) *ParsedIntent {
	return p.ParseWithForcedIntentIndustry(query, forcedIntent, "")
}

// ParseWithForcedIntentIndustry 是 ParseWithForcedIntent 的**请求级 industry** 版本.
//
// ★ G-16 FIX (2026-10-28): forced intent 不直接使用 LLM, 但当 forcedIntent
// 不在白名单时会回退到正常解析 —— 该回退路径必须继续携带**本请求**的
// industry, 否则会退回默认行业 prompt, 造成请求间行业上下文污染.
//
// industry 为空时使用 DefaultIndustry ("security").
func (p *IntentParser) ParseWithForcedIntentIndustry(query, forcedIntent, industry string) *ParsedIntent {
	// 1) 白名单校验: 不认识就不强制, 走正常解析 (fail-open)
	if !ValidForcedIntent(forcedIntent) {
		slog.Default().Warn("forced intent not in whitelist, falling back to normal parse",
			"forced_intent", forcedIntent, "query", query)
		return p.ParseWithIndustry(query, industry)
	}

	q := strings.TrimSpace(query)
	intent := &ParsedIntent{
		Query:    q,
		Intent:   forcedIntent,
		Metadata: make(map[string]interface{}),
	}
	// 标记来源, 供 Route()/Worker 侧审计与排障.
	intent.Metadata["forced_intent"] = forcedIntent
	intent.Metadata["intent_source"] = "mention"

	if q == "" {
		// 空 query 也强制意图: summary_search 的语义就是"时间窗内全部事件",
		// 不需要任何 query 文本. 这正是 "@事件摘要 执行" 被剥成空串后的情形.
		return intent
	}

	// 2) 实体/时间解析照常执行 —— 只锁意图, 不锁检索条件
	intent.TimeRange = p.parseTimeRange(q)

	// ★ P0 FIX (2026-10-27, bug #color-single-char-in-location):
	//   颜色必须在"位置词已遮蔽"的文本上提取, 否则 "收银台"/"银行"
	//   里的 "银" 会被当成颜色 → color_search. 见 extractColor 注释.
	if match := p.extractColor(q); match != "" {
		intent.Color = match
		intent.Metadata["color"] = match
	}
	// ★ P0 FIX (2026-10-27, bug #location-words-misread-as-vehicle):
	//   车辆/人员实体必须在"位置词已遮蔽"的文本上提取 —— 否则
	//   "停车场"/"车库"/"人行道" 里的单字 "车"/"人" 会被当成真实实体.
	//   详见 stripLocationWords 的注释.
	if vt, className := p.extractVehicle(q); vt != "" {
		intent.VehicleType = vt
		intent.Metadata["vehicle_type"] = vt
		if className != "" {
			intent.ObjectTypes = []string{className}
		}
	}
	if match := p.locationRe.FindString(q); match != "" {
		intent.Location = match
		intent.Metadata["location"] = match
	}

	// 3) CleanedQuery 照常清洗 —— Route() 依据 intent 决定是否使用它
	//    (summary_search → ForceNoText=true, 该字段会被忽略)
	intent.CleanedQuery = p.buildCleanedQuery(q, intent)

	// 4) ★★★ P0 FIX (2026-11-10, bug #search-events-forced-general-search-0-results):
	//
	//	问题: @事件搜索 被强制成 general_search, 而 general_search 的
	//	  Route() 是 ForceNoText=false ⇒ Worker 拿 query 做 description LIKE
	//	  ⇒ 指令式查询 ("最近1小时发生了什么") 必然 0 命中.
	//
	//	根因: general_search 是 classifyIntent 的**兜底值**, 含义是
	//	  "没找到更具体的意图", 而**不是**"禁止更具体的意图".
	//	  把它当作 @mention 的强制目标, 等于用兜底值覆盖掉解析器的正确结论.
	//
	//	实测 (2026-11-10, 生产 10.5.90.127) 对照实验:
	//	  同一 query "最近1小时发生了什么" + 同一时间窗 + 同样未选摄像头:
	//	    @事件搜索   (forced=general_search)   → 0 条  ❌
	//	    @事件摘要   (forced=summary_search)   → 50 条 ✅
	//
	//	修复: 强制意图是**兜底类** (general_search) 时, 允许已校准的
	//	  确定性规则把它细化到更具体的意图; 强制意图是**具体类**时
	//	  保持不变 (确定性信号 > 概率性信号 的原意不受影响).
	//
	//	为何只允许确定性规则细化:
	//	  - 细化的结果必须**可预测、可测试** ⇒ 只用 isDeterministicIntent 那套
	//	    经过数月真实 bug 校准的 regex 阶梯, 不用 LLM.
	//	  - summary_search 虽是兜底类但**不**参与细化 —— 它的关键词表很宽
	//	    ("总结/执行/运行/..."), 命中不等于"用户想要摘要".
	//
	//	零回归论证:
	//	  - 非兜底类强制意图 (summary_search / alert_search / ...) 完全不受影响.
	//	  - general_search 强制 + 查询命中确定性规则 ⇒ 结果**更准确**
	//	    (occurrence_query/anomaly_check 等的 ForceNoText=true 语义本就正确).
	//	  - general_search 强制 + 查询无确定性规则 ⇒ 保持 general_search, 行为不变.
	intent.Intent = p.refineGenericForcedIntent(q, intent, forcedIntent)

	// 5) 关键: **不调用 classifyIntent 来替换具体意图**
	//    上面的细化只处理"兜底类 → 更具体类"这一个方向,
	//    这就是本方法与 Parse() 的本质差异, 也是 bug 的根治点.

	slog.Default().Info("intent forced by @mention, skipping re-classification",
		"query", q, "forced_intent", forcedIntent,
		"resolved_intent", intent.Intent,
		"cleaned_query", intent.CleanedQuery)
	return intent
}

// refineGenericForcedIntent 把"兜底类"强制意图细化为更具体的确定性意图.
//
//	详见 ParseWithForcedIntentIndustry 中第 4 步的完整说明.
//
//	返回 refinedIntent —— 若无需细化则原样返回 forcedIntent.
func (p *IntentParser) refineGenericForcedIntent(
	q string,
	intent *ParsedIntent,
	forcedIntent string,
) string {
	// 只有 general_search 是"兜底值"语义, 才允许被细化.
	// 其余强制意图都是**具体语义** (用户 @ 的那个 agent 的真实含义),
	// 细化它们等于违背 @mention 的确定性信号.
	if forcedIntent != "general_search" {
		return forcedIntent
	}

	regexIntent := classifyIntent(q, intent)
	// classifyIntent 的兜底返回值也是 general_search ⇒ 无可细化.
	if regexIntent == "general_search" {
		return forcedIntent
	}
	// 只接受**确定性命中**的意图 (isDeterministicIntent 白名单).
	// summary_search 不在其中 —— 它的关键词表过宽, 命中不等于语义正确.
	if !isDeterministicIntent(regexIntent) {
		return forcedIntent
	}

	slog.Default().Info("generic forced intent refined by deterministic rule",
		"query", q, "forced_intent", forcedIntent, "refined_intent", regexIntent)
	return regexIntent
}

// ValidForcedIntents 是允许被 @mention 强制的检索意图白名单.
//
//	为何需要白名单 (而非直接信任调用方):
//	  - forcedIntent 可能来自 HTTP 请求体 (外部输入), 必须是枚举值.
//	  - 非白名单值一律 fail-open 回退 Parse(), 保证行为退化而非报错.
//	  - 语义上必须是"检索意图" —— 通用意图 (chat/meta) 不适用.
var ValidForcedIntents = map[string]bool{
	"summary_search":       true, // summarize_events
	"general_search":       true, // search_events (不锁, 仅显式化)
	"vehicle_search":       true,
	"color_search":         true,
	"behavior_analysis":    true,
	"alert_search":         true,
	"anomaly_check":        true,
	"aggregate_query":      true,
	"location_search":      true,
	"cross_camera_query":   true,
	"negation_query":       true,
	"complex_entity_query": true,
	// ★ 新增 (2026-10-26): 事件查询 —— "发生了什么" / "有什么异常" / "有哪些告警".
	// 路由到 alerts 表 (VLM 描述 + 截图), 而非 detections (YOLO 帧, 无图无语义).
	"occurrence_query": true,
}

// KnownSearchIntents 是 LLM 解析结果允许的**全部**检索意图.
//
// ★ P0 FIX (2026-10-27, bug #llm-returns-unknown-intent):
//
//	现象: LLM (Qwen3-0.6B) 对 "不存在的词zzz" 返回 intent="unknown_word",
//	  该字符串在源码中**不存在** —— 路由表无对应 case → 落入 defaultRoute()
//	  (RouteHybridBoth, 双路并发) → 同时打 SQLite + Qdrant(CLIP),
//	  既慢 (实测 9-38s) 又拿到了 0 条 (语义上本就该 0 条).
//
//	更严重的连带影响:
//	  1. 未走 negation_query 分支 → Worker 端不做"查空"语义;
//	  2. defaultRoute 的 ForceNoText=false → Worker 用原始 query 做 LIKE,
//	     本来应该"快进快出"的负向查询反而走了全量语义检索路径.
//
//	根因: ParseWithLLM 里 "LLM 返回了有效 intent (非空) → 信任 LLM",
//	  但**非空不等于合法** —— 小模型会自由发挥出白名单外的名字.
//
//	修复: LLM 返回的 intent 必须在本白名单内才被采纳;
//	  不在白名单 → 视同空值, 交由 classifyIntent (regex) 接管.
//	  fail-safe: regex 至少能给出确定性且已校准的意图.
//
//	为何不用 ValidForcedIntents 作白名单:
//	  两者语义不同 —— 前者是"可被 @mention 强制"的子集 (不含 complex_entity_query
//	  等由 regex 独占判定的意图), 后者是"LLM 合法输出的全集".
//	  用错会导致 LLM 返回 complex_entity_query 时被误判为非法.
//
//	注: 本白名单必须与 router.go 的 switch case 集合保持一致 ——
//	  新增 router case 时必须同步在此登记, 否则该意图会被静默丢弃.
var KnownSearchIntents = map[string]bool{
	"summary_search":       true,
	"anomaly_check":        true,
	"location_search":      true,
	"vehicle_search":       true,
	"color_search":         true,
	"alert_search":         true,
	"occurrence_query":     true,
	"behavior_analysis":    true,
	"general_search":       true,
	"negation_query":       true,
	"aggregate_query":      true,
	"meta_query":           true,
	"cross_camera_query":   true,
	"complex_entity_query": true,
}

// IsKnownSearchIntent 判断某个意图名是否为 LLM 可用的合法检索意图.
func IsKnownSearchIntent(s string) bool { return KnownSearchIntents[s] }

// stripLocationWords 从 q 中抹掉**位置词**，返回剩余的文本.
//
// ★ P0 FIX (2026-10-27, bug #location-words-misread-as-vehicle):
//
//	现象 (实测, NewIntentParser(nil).Parse()):
//	  "东门停车场"    → location="东门"   vehicle="车"  objects=[car]  cleaned="车"
//	  "停车场"        → location="停车场"  vehicle="车"  objects=[car]  cleaned="车"
//	  "地下车库"      → location="地下车库" vehicle="车"  objects=[car]  cleaned="车"
//	  "车库里的情况"   → location="车库"   vehicle="车"  objects=[car]  cleaned="里 情况 车"
//	  "停车场有人吗"   → location="停车场"  vehicle="车"  objects=[car]  cleaned="人吗 车"
//
//	根因:
//	  vehicleRe 含**单字** "车"/"马"/"人", 而 locationRe 的 96 个位置词里
//	  有 19 个**包含**这些单字:
//	    含"车": 停车场/停车库/车库/地下停车场/地上停车场/地下停车场入口/
//	            地下停车场出口/车间/停车场内/停车位/地下车库/地上车库/车棚/车棚内  (14 个)
//	    含"马": 马路边/马路边上/马路/斑马线                                              (4 个)
//	    含"人": 人行道                                                                  (1 个)
//	  regex 的 FindString 会在这些位置词内部命中单字, 把"停车场"的"车"当成车辆实体.
//
//	危害 (不是"标签不美观", 而是**检索结果错位**):
//	  1. "停车场有人吗" —— 用户问**人**, 被塞进 object_types=[car] → SQL 只查车,
//	     返回的全是"汽车/人"或"车", 人的问题没被回答.
//	  2. "车库里的情况" —— 用户问"情况"(开放式), 被强制成"只看车".
//	  3. cleaned_query 残留 "车"/"里 情况 车" → Worker 拿它做 LIKE 文本过滤,
//	     进一步把结果筛窄 (vehicle_search 的 ForceNoText=false).
//	  4. 意图被误判: vehicle_search 抢走了 location 语义 (路由器走 CLIP 双路,
//	     而非 location 的纯 SQLite 摄像头过滤).
//
//	为什么不能简单地把 "车"/"马"/"人" 从 vehicleRe 删掉:
//	  单字是用户的真实用法 —— "有车经过吗" / "看到人了吗" 必须能识别.
//	  删掉会让大量正常查询失去实体提取.
//
//	★ 修复思路 (位置优先于实体的局部遮蔽):
//	  位置词是**多字、低歧义**的 ("停车场" 必定是地名, 不会是"停着的车场"),
//	  而实体单字是**高歧义**的. 故: 先把位置词从文本里抹成等长空白
//	  (保持其他词的相对位置不变), 再在这个"位置词已被遮蔽"的文本上跑
//	  vehicleRe/colorRe. 这样:
//	    - "东门停车场"   → 遮蔽后 "东门    " → 无 vehicle 命中 ✓
//	    - "停车场"+人    → "停车场有人吗" 遮蔽后 "     有人吗" → vehicle="人" ✓ (正确!)
//	    - "红色车"       → 无位置词 → "红色车" → vehicle="车" ✓ (正常路径不变)
//	    - "车库里的汽车"  → 遮蔽后 "    里的汽车" → vehicle="汽车" ✓ (真车仍识别)
//
//	为什么用"等长空白"而不是删除:
//	  vehicleRe/colorRe 本身不依赖位置, 但保持长度可避免误拼接出跨边界的新词
//	  (例: "东门"+"车" 若直接删"东门"会变成 "车", 仍误命中 —— 见旧 cleaned_query
//	   的 "门附近 车" 这类拼接残留).
//
//	为什么只遮蔽"包含实体单字"的位置词:
//	  不必要地遮蔽全部位置词会让 "车库里的汽车" 里的"汽车"也被吞
//	  (若整个"车库"→空白则没问题, 但若某位置词与实体词重叠就会误伤).
//	  本实现遮蔽 **所有** locationRe 命中 —— 因为 locationRe 的词都是纯地名,
//	  不含真实车辆/人员实体; 而真正的实体词 ("汽车"/"卡车") 不在 locationRe 内,
//	  不会被误抹. 这一点已由上方 "车库里的汽车" 用例验证.
func (p *IntentParser) stripLocationWords(q string) string {
	if q == "" || p.locationRe == nil {
		return q
	}
	return p.locationRe.ReplaceAllStringFunc(q, func(m string) string {
		// 用等长空白替换, 保持字节/字符位置, 避免跨边界拼接出新词.
		// 中文字符是多字节, 用 []rune 保证替换长度按**字符**对齐.
		r := []rune(m)
		for i := range r {
			r[i] = ' '
		}
		return string(r)
	})
}

// extractVehicle 在"位置词已遮蔽"的文本上提取车辆/人员实体.
//
// 返回 (vehicleType, cocoClassName). vehicleType 为空表示未识别到实体.
//
// ★ 抽成独立方法的原因 (2026-10-27): 三个解析入口
//
//	(Parse / ParseMention / ParseWithLLM) 都要做"先遮蔽位置词再提实体",
//	若各自复制一份, 未来必然漂移. 集中一处, 改一处生效三处.
func (p *IntentParser) extractVehicle(q string) (string, string) {
	masked := p.stripLocationWords(q)
	match := p.vehicleRe.FindString(masked)
	if match == "" {
		return "", ""
	}
	return match, p.vehicleToClassMap[match]
}

// extractColor 在"位置词已遮蔽"的文本上提取颜色.
//
// ★ P0 FIX (2026-10-27, bug #color-single-char-in-location):
//
//	colorRe 含**单字** "银"/"金"/"灰"/"白"/"红"/"蓝"/"绿"/"黄"/"黑" 等
//	(为了识别 "红灯"/"银车" 这类简写), 但这些字也是**普通名词的构词成分**:
//	    收银台  → "银" 命中 → color_search ✗   (位置词, 已由遮蔽解决)
//	    银行    → "银" 命中 → color_search ✗   (不在位置词表)
//	    银河    → "银" 命中 → color_search ✗
//	    白宫    → "白" 命中 → color_search ✗
//	    黄金    → "金" 命中 → color_search ✗
//	实测: "收银台" 被判 color_search (用户完全没提颜色).
//
//	与 bug #location-words-misread-as-vehicle 同源: 单字关键字在复合词内部
//	误命中. 但**位置词遮蔽只能解决其中一部分** —— "银行"/"银河" 不是位置,
//	必须用更本质的判据:
//
//	★ 判据: 单字颜色必须**独立**出现, 即它后面不能紧跟另一个汉字
//	  (汉字紧邻说明该字是某个词的一部分, 而非独立的颜色修饰语).
//	     "红色车"/"红车"  → "红" 后接 "色"(非汉字? 是汉字) hmm
//
//	  更精确的规则 (见 isStandaloneColorChar):
//	    - 多字颜色词 ("红色"/"金色"/"银色") 一律可信 —— 无歧义
//	    - 单字颜色只在它**不是某个已知复合词的一部分**时才可信
//	      (已知复合词: 银行/银河/收银/黄金/白银/白宫/灰色地带…)
//
//	实现: 先用色词表取出命中, 若是单字, 再检查它在**未遮蔽文本**中的
//	  右邻字符: 若构成已登记的复合词前缀, 则丢弃该命中并继续找下一个.
func (p *IntentParser) extractColor(q string) string {
	// 在"位置词已遮蔽"的文本上扫描 (两者等长, 索引与原文一一对应).
	masked := p.stripLocationWords(q)
	for _, loc := range p.colorRe.FindAllStringIndex(masked, -1) {
		tok := masked[loc[0]:loc[1]]
		if utf8.RuneCountInString(tok) > 1 {
			// 多字颜色词 ("红色"/"金色"/"银色") → 无歧义, 可信
			return tok
		}
		// 单字: 需确认它不是某个复合词 (银行/银河/黄金…) 的构词成分
		if !isStandaloneColorChar(q, tok, loc[0]) {
			continue
		}
		return tok
	}
	return ""
}

// colorCompoundWords 收录"以颜色字开头但**不是颜色**"的常见复合词.
//
// ★ 为什么需要这张表 (2026-10-27, bug #color-single-char-in-location):
//
//	单字颜色 ("银"/"金"/"白"/"黄"...) 既是颜色, 也是大量普通名词的构词成分.
//	纯正则无法区分 "银色的车" 与 "银行门口" 里的 "银".
//
//	判定方式: 若单字颜色在文本中的**后续字符**能拼成下表里的词,
//	  则认为它是复合词的一部分, 不是颜色限定.
//
//	维护说明: 这张表是**启发式补丁**, 不可能穷举中文. 但它的失效方式是
//	  "保守" —— 漏掉的复合词会让颜色被误提取 (老 bug), 而不会误删真实颜色.
//	  真正彻底的解法是分词 (需引入 jieba 等依赖, 收益/成本比不佳);
//	  对安防检索场景, 本表已覆盖实际出现的高频词.
var colorCompoundWords = []string{
	"银行", "银河", "收银", "白银",
	"黄金", "金属", "金库", "基金", "资金",
	"白宫", "白天", "白菜", "蛋白",
	"黑名单", "黑社会",
	"红线", "红头文件",
	"蓝图", "篮球",
	"绿化", "绿灯", // "绿灯" 在交通场景确实指信号灯, 非颜色修饰
	"黄页", "黄河",
	"灰名单",
}

// isStandaloneColorChar 判断单字颜色 tok 在原文中是否为独立颜色修饰语.
//
//	original : 原始查询 (masked 与其**等长**, 故 offset 可复用)
//	tok      : 命中的单字颜色
//	idx      : tok 在原文中的字节偏移
//
// 判定: 从该位置起的后续文本若能与 colorCompoundWords 中某词前缀匹配,
// 说明 tok 是那个复合词的构词成分, 不是独立颜色.
func isStandaloneColorChar(original, tok string, idx int) bool {
	if idx < 0 || idx >= len(original) {
		return true
	}
	rest := original[idx:]
	for _, cw := range colorCompoundWords {
		if strings.HasPrefix(rest, cw) {
			return false
		}
	}
	return true
}

// validCOCOClasses 是 Worker/SQLite 侧**真实存在**的 class_name 取值集合.
//
// ★ P0 FIX (2026-10-27, bug #llm-object-types-not-validated):
//
//	LLM 会把握到的任意名词塞进 object_types (实测 "东门停车场" → ["停车场"]).
//	非法类名会被原样透传到 Worker 的 SQL: class_name IN ('停车场') → 永远 0 行,
//	且**不报错** —— 属静默错误结果, 比报错更危险.
//
//	本集合必须与 Worker 端 detections.class_name 的实际取值一致
//	(COCO 80 类中本系统会用到的子集 + 通用类别).
//	扩展时两边要同步, 否则新增类名会被这里误判为非法而丢弃.
var validCOCOClasses = map[string]bool{
	// 人车类 (本系统主力)
	"person": true,
	"car":    true, "truck": true, "bus": true,
	"motorcycle": true, "bicycle": true,
	// 动物类
	"dog": true, "cat": true, "bird": true, "horse": true,
	"cow": true, "sheep": true,
	// 交通/载具类
	"train": true, "airplane": true, "boat": true,
	// 常见物品类 (COCO)
	"backpack": true, "umbrella": true, "handbag": true, "suitcase": true,
	"bottle": true, "chair": true, "bench": true,
	// 工业/安防专有类 (非 COCO, 但本系统规则会产出)
	"fire": true, "smoke": true,
}

// isValidCOCOClass 判断某类名是否为 Worker 侧真实存在的 class_name.
func isValidCOCOClass(s string) bool { return validCOCOClasses[s] }

// isLocationQuery 判断查询是否**只**在问某个位置 (纯位置查询).
//
// ★ 引入原因 (2026-10-27, bug #location-search-dead-code):
//
//	router.go 的 `case "location_search"` 早就是正确实现
//	(RouteSQLiteOnly + ForceNoText + camera_id 精确过滤), 但
//	classifyIntent 从未返回过该意图 → 该 case 不可达, 纯位置查询
//	全部落到 general_search / vehicle_search, 走全摄像头扫描或 CLIP 噪声路径.
//
// 判定 (4 个条件必须同时成立):
//
//  1. 有位置词            —— 没有位置就谈不上位置查询
//  2. 无视觉实体          —— VehicleType/ObjectTypes 为空
//     ("东门有黑色宝马" 是 vehicle_search, 不是 location)
//  3. 无颜色限定          —— ("东门的红车" 需要颜色语义, 交给 color_search)
//  4. 无行为语义          —— Activity 为空
//     ("东门有人打架" 是 behavior_analysis)
//
// 为什么"无实体"这一条是关键:
//
//	"位置" 只决定**在哪看** (camera_id), 不决定**看什么** (class/CLIP).
//	一旦用户说了"看什么", 就必须带上该语义去检索; 只有当用户**只说了在哪**时,
//	"把该位置的所有内容拿出来" 才是唯一正确解 —— 这正是 location_search 的语义,
//	也正是 RouteSQLiteOnly + ForceNoText 的语义 (不做文本过滤, 全量返回).
func isLocationQuery(query string, intent *ParsedIntent) bool {
	if intent == nil || intent.Location == "" {
		return false
	}
	// 2. 有视觉实体 → 不是纯位置查询
	if intent.VehicleType != "" || len(intent.ObjectTypes) > 0 {
		return false
	}
	// 3. 有颜色 → 需要颜色语义
	if intent.Color != "" {
		return false
	}
	// 4. 有行为/动作 → 交给 behavior_analysis
	if intent.Activity != "" {
		return false
	}
	// 额外的保守检查: 查询里不能带"人/车/物"等实体单字说明用户其实在问对象.
	// 注: 这里**不能**用 vehicleRe 判断, 因为它会命中位置词内部 (见
	// stripLocationWords); 必须先遮蔽位置词再加判断.
	if rest := locationWordMatcher.ReplaceAllString(query, ""); rest != "" {
		// 遮蔽位置词后仍含实体单字 → 用户在问具体对象, 不是纯位置.
		for _, ent := range []string{"人", "车", "狗", "猫", "物", "谁"} {
			if strings.Contains(rest, ent) {
				return false
			}
		}
	}
	return true
}

// hasTrajectoryPattern 判断是否为**跨摄像头轨迹**句式: "从X到Y" / "从X经过Y".
//
// ★ 取代裸单字判定 (2026-10-27, bug #cross-camera-single-char-keyword):
//
//	原实现用 strings.Contains(query, "从") || strings.Contains(query, "到"),
//	导致 "停车场"(含"到") / "到货区" 全被判成跨摄像头.
//
//	本函数要求真正出现 "从...到..." / "从...经过..." 的**成对结构**,
//	且两端至少有一个是已知位置词, 才算轨迹查询:
//	  "从东门到南门"        → true  (两端都是位置词)
//	  "这辆车从东门到南门"    → true
//	  "从早上到中午"        → false (两端非位置词, 是时间)
//	  "东门停车场"          → false (无成对结构)
//	  "到货区有人吗"        → false
func hasTrajectoryPattern(query string) bool {
	if !strings.Contains(query, "从") {
		return false
	}
	// "从X到Y" / "从X经过Y" —— X/Y 为中间段, 允许空 (但至少有一端是位置词)
	re := trajectoryRe
	if re == nil {
		return false
	}
	m := re.FindStringSubmatch(query)
	if m == nil {
		return false
	}
	from, to := m[1], m[2]
	// 至少一端是已知位置词, 否则可能是时间/其他表达 ("从早上到中午")
	return locationWordMatcher.MatchString(from) || locationWordMatcher.MatchString(to)
}

// buildLongestFirstPattern 把 `(a|b|c)` 形式的交替正则重排为**按字符长度降序**.
//
// ★ 为什么必须做 (2026-10-27, bug #location-regex-short-before-long):
//
//	Go regexp (RE2) 的交替 `a|b` 是**最左优先**, 语义上等价于 "先试 a, 成了就停",
//	不做最长匹配. 所以 `(停车场|地下停车场入口)` 匹配 "地下停车场入口" 时
//	只拿到 "停车场"... 准确说是按位置扫描到 "地下停车场入口" 的第 3 个字符起
//	命中 "停车场", 后面的 "入口" 被丢弃.
//
//	实测: 96 个位置词里有 24 组这种"短词吃掉长词", 直接导致
//	  locationToCameraIDs 查表失败 → 摄像头过滤静默失效 (退化成全域搜索).
//
//	本函数按 rune 长度降序重排, 保证长词先试. 同长度保持原有相对顺序
//	(用稳定排序), 避免改变语义等价词之间的既有行为.
//
// 输入约定: 形如 `(a|b|c)` (外层带括号); 也容忍不带括号的 `a|b|c`.
func buildLongestFirstPattern(pattern string) string {
	inner := strings.TrimSpace(pattern)
	// 去外层括号 (只在整体被一对括号包裹时)
	if strings.HasPrefix(inner, "(") && strings.HasSuffix(inner, ")") {
		inner = inner[1 : len(inner)-1]
	}
	parts := strings.Split(inner, "|")

	// 稳定排序: 长度降序, 同长度保持原序
	sort.SliceStable(parts, func(i, j int) bool {
		// 按 rune 数比较 (中文一个词 = 多个 rune, 不能用 len 字节数,
		// 虽然降序结果通常一致, 但按字符数语义更正确)
		return utf8.RuneCountInString(parts[i]) > utf8.RuneCountInString(parts[j])
	})
	return "(" + strings.Join(parts, "|") + ")"
}

// isLocationWordNoise 判断 vehicleType 是否只是位置词内部的噪声单字.
//
// 例: query="车库里的情况", vehicleType="车" (来自"车库")
//
//	→ "车库" 是位置词且包含 "车" → 该 "车" 是噪声, 应清空.
//
// 判定 (两者同时成立才算噪声):
//
//	a) 位置词命中位置词表
//	b) vehicleType 是该位置词的**真子串**且长度更短 (即"车" ⊂ "车库")
//
// 反例 (不应清空):
//
//	query="车库里的汽车", vehicleType="汽车" → "汽车" 不是 "车库" 的子串 → 保留 ✓
//	query="东门有车吗",   vehicleType="车"   → 无位置词包含"车"(东门不含车) → 保留 ✓
func isLocationWordNoise(query, vehicleType string) bool {
	if vehicleType == "" {
		return false
	}
	// 复用 locationRe 的匹配: 找出 query 里所有位置词, 看是否有词包含 vehicleType
	p := locationWordMatcher
	if p == nil {
		return false
	}
	for _, loc := range p.FindAllString(query, -1) {
		if loc != vehicleType && strings.Contains(loc, vehicleType) {
			return true
		}
	}
	return false
}

// isDeterministicIntent 判断某意图是否属于"确定性命中"——
// 即 regex 能凭**明确的关键词/结构特征**确定该意图, 而非仅靠兜底.
//
// ★ 为什么必须区分"确定性命中"与"兜底值" (2026-10-27):
//
//	classifyIntent 的返回值分两类:
//	  (a) 确定性命中: anomaly_check / negation_query / aggregate_query /
//	      meta_query / cross_camera_query / behavior_analysis /
//	      vehicle_search / color_search / alert_search /
//	      complex_entity_query / occurrence_query / location_search
//	      —— 有**具体且无歧义**的触发特征 (否定词/聚合词/颜色/行为词/...),
//	         命中即代表该查询的语义就是它, LLM 判成别的就是错.
//
//	  (b) 兜底值: general_search / summary_search
//	      —— regex 只是"没找到更具体的匹配"才落到这里.
//	         summary_search 尤其危险: 它的关键词表很宽 ("总结/执行/运行/..."),
//	         加上泛问句表 ("有什么事情/有些什么/..."), 命中并不意味着
//	         "用户想要摘要" —— 例如 "过去一周每小时人流量" 虽不含摘要词,
//	         但 LLM 误判为 summary_search 时, regex 判 aggregate_query,
//	         此时应以 regex 为准.
//
//	★ 注意 (a) 类中的 summary 例外:
//	  "今天发生了什么" 同时命中 isSummaryQuery 与 isOccurrenceQuery.
//	  classifyIntent 里 isSummaryQuery **优先**于 occurrence_query, 故 regex 会
//	  返回 summary_search —— 这是**兜底类**意图, 不覆盖 LLM.
//	  但那样 "发生了什么" 又会退回 detections (无语义/无截图).
//	  ⇒ occurrence_query 必须在 isSummaryQuery **之前**判定.
//	  故本函数把 occurrence_query 列入确定性类, 同时把 classifyIntent 里的
//	  判定顺序前移 (见 classifyIntent 中 isOccurrenceQuery 的位置说明).
func isDeterministicIntent(s string) bool {
	switch s {
	case "anomaly_check", "negation_query", "aggregate_query", "meta_query",
		"cross_camera_query", "behavior_analysis", "vehicle_search",
		"color_search", "alert_search", "complex_entity_query",
		"occurrence_query", "location_search":
		return true
	}
	return false
}

// ValidForcedIntent 判断给定意图是否在白名单内.
func ValidForcedIntent(s string) bool { return ValidForcedIntents[s] }

// Parse extracts a ParsedIntent from the user query using the default industry.
//
// ★ G-16 FIX (2026-10-28, bug #intent-parser-shared-industry-data-race):
//
//	Parse 不再读取任何共享可变状态, 直接委托给 ParseWithIndustry(query, "").
//
// When an LLM client is configured, LLM-enhanced parsing is used first; on
// failure the function falls back to regex-based parsing.
//
// 修复 (2026-09-03): 加 5s 超时, 避免 llama-server 卡死导致搜索请求永久阻塞.
// 失败自动 fallback 到 regex 路径 (已有).
//
// P0 FIX (2026-10-10, bug #complex-entity-llm-parse-timeout):
//
//	原问题: complex_entity_query 走 LLM 解析, 单次调用 2-4s, 但 llama-server
//	        在并发请求下可能慢到 5-8s, 导致 ParseWithLLM 5s 超时失败 → fallback regex
//	        → cleaned_query 退化为 "人" → 0 结果 → complex_entity_query 的多实体过滤
//	        实际跑了但 candidates=[], 用户看到 0 结果.
//	修复: 5s → 15s, 失败仍 fallback regex (行为兼容).
func (p *IntentParser) Parse(query string) *ParsedIntent {
	return p.ParseWithIndustry(query, "")
}

// buildCleanedQuery 从原始查询中移除时间/地点/颜色等噪声词，生成清理后的语义查询
//
// P0 Fix (2026-10-09, bug #search-text-weak):
//
//	原问题: "有车经过" → 移除"车"(被vehicleRe提取) → "有经过" → 空语义 → SQLite 0 结果
//	修复策略:
//	  1. 保留颜色词 — 用于 SQLite LIKE 匹配 alarm vlm_description ("黑色宝马从东门驶入")
//	  2. 移除vehicleRe已提取的词，避免重复噪音
//	  3. 移除语气词/量词/行为词，保留核心语义词
//	  4. 显式提取 VehicleType 追加回 cleaned query
//	例: "今天下午东门有辆黑色宝马经过" → "黑色 宝马"
//	    "有特斯拉出现" → "特斯拉"
//	    "门口有人闯入" → "人 闯入"
func (p *IntentParser) buildCleanedQuery(q string, intent *ParsedIntent) string {
	cleaned := q

	// 1. 移除时间词
	//
	// ★ P0 FIX (2026-10-22, bug #at-summarize-execute-no-events):
	//   (a) 补齐 `过去\s*\d+\s*(分钟|小时|天)` —— 之前只有"小时",
	//       导致官方 defaultQuery "请总结过去30分钟内发生的重要事件"
	//       的时间部分没被剥掉.
	//   (b) 时间词必须**先于**下面的 noisePatterns 处理, 否则 noisePatterns 里的
	//       单字 `过` 会先把 "过去" 拆成 "去" (ReplaceAllString 逐项执行, 不可逆):
	//           "过去30分钟" --noise`过`--> " 去30分钟"
	//           " 去30分钟" --time`过去\d+分钟`(已匹配不上)--> 保持不变
	//       最终 cleaned_query 残留 "去30分钟" 这种语法不通的碎片,
	//       会被 worker 当作 LIKE token → 无意义过滤.
	//
	//   修复 (b) 的方式: 把"过去/最近 + 数量 + 单位"整体列在前面,
	//   且删除噪声表里的裸 `过` (它几乎没有单独过滤价值, 却会破坏"经过"以外的词).
	cleaned = stripTimeWords(cleaned)

	// 2. 移除位置词 (位置用于 camera_id 映射，不传给 SQLite)
	cleaned = p.locationRe.ReplaceAllString(cleaned, " ")

	// 3. 【关键修复】移除 vehicleRe 已提取的词 (避免"有车经过"→"有经过")
	// 但如果 VehicleType 不在原始查询中（通过其他方式识别），则保留
	if intent.VehicleType != "" && strings.Contains(q, intent.VehicleType) {
		// 提取词在查询中，移除以避免重复噪音
		cleaned = strings.ReplaceAll(cleaned, intent.VehicleType, " ")
		// 去掉变体（如"汽车"被提取，"轿车"也应该去掉）
		for k, v := range p.vehicleToClassMap {
			if v == p.vehicleToClassMap[intent.VehicleType] && k != intent.VehicleType {
				cleaned = strings.ReplaceAll(cleaned, k, " ")
			}
		}
	}

	// 4. 移除语气词、量词、行为词、助词
	// ★★★ P0 FIX (2026-10-10, bug #search-text-weak-or-match):
	//   严禁在本列表加入"颜色词/服装词/物品词/车辆词/停泊词/打电话"等核心语义词!
	//   这些词是 alarm.description 召回的关键 token, 移除将直接导致
	//   worker SQLite OR-LIKE 0 结果.
	//   已实测: noisePatterns 当前不包含任何核心词, 保持现状.
	//   核心词列表 (worker 端 splitSearchTokens 词典):
	//     颜色: 黑色/白色/红色/...
	//     服装: 黑色衣服/牛仔裤/黑色长袍/...
	//     行为: 打电话/观察/停泊/靠近/...
	//     物品: 手提电话/袋子/...
	//     位置: 街道/走廊/...
	//     交通: 汽车/货车/车辆/...
	//
	// ★ P0 FIX (2026-10-22, bug #at-summarize-execute-no-events):
	//   本表已移除裸单字 `过`. 之前它会把 "过去30分钟" 拆成 " 去30分钟"
	//   (噪声表在时间表之后执行, ReplaceAllString 不可逆),
	//   残留碎片 "去30分钟" 被 worker 当作 LIKE token → 无意义过滤.
	//   "经过" 作为完整行为噪声词保留在下方.
	cleaned = stripNoiseWords(cleaned)

	// 5. 压缩多余空白
	cleaned = strings.TrimSpace(cleaned)
	cleaned = regexp.MustCompile(`\s+`).ReplaceAllString(cleaned, " ")

	// 6. 【关键修复】追加 VehicleType 到 cleaned query
	// 确保即使所有语气词被移除，车辆类型仍然存在
	if intent.VehicleType != "" && !strings.Contains(cleaned, intent.VehicleType) {
		cleaned = strings.TrimSpace(cleaned + " " + intent.VehicleType)
	}

	// 7. 如果清理后为空但有 ObjectTypes，用 ObjectTypes[0] 兜底
	if cleaned == "" && len(intent.ObjectTypes) > 0 {
		cleaned = intent.ObjectTypes[0]
	}

	return cleaned
}

// isTimeOnlyQuery 判断查询是否**只由时间词构成** (无任何语义内容).
//
// ★ P0 FIX (2026-11-10, bug #time-only-query-text-filter-0-results):
//
//	问题: LLM 在 forceAgent 路径把 "最近1小时发生了什么" 的 query 参数
//	  截断成 "最近1小时" (丢掉了 "发生了什么"), 而 @事件搜索 的
//	  forced intent = general_search ⇒ Route().ForceNoText = false
//	  ⇒ Worker 用 cleaned_query 做 description LIKE '%最近1小时%'
//	  ⇒ VLM 自然语言描述不可能含 "最近1小时" ⇒ 必然 0 结果.
//
//	为何不能靠 cleaned_query 为空来判定:
//	  buildCleanedQuery 会剥离时间词, 所以 "最近1小时" 的 cleaned_query = "",
//	  但 cleaned_query="" 还可能是**空查询**或**噪声词被剥光**两种情况,
//	  语义不同. 且 engine.go 的回退逻辑 (CleanedQuery 为空 → 回退用 Query)
//	  会让 "最近1小时" 重新变成 LIKE 条件.
//
//	本函数的判定口径: 用**与 buildCleanedQuery 相同的表达式**剥掉时间词后,
//	  若剩余文本为空 ⇒ 该查询没有语义内容, 只表达了时间范围.
//
//	⚠️ 单一真值源: 必须复用 buildCleanedQuery 的时间表达式, 否则会出现
//	  "解析识别了时间但没剥离干净" 的不对称 (历史 bug 的成因).
//	  故这里直接复用 buildCleanedQuery 的实现路径, 不另写一份正则.
//
//	返回 true 的典型 query:
//	  "最近1小时" / "过去30分钟" / "今天" / "最近一小时" / "最近2天"
//
//	返回 false 的典型 query (含语义内容):
//	  "最近1小时发生了什么" / "最近1小时的黑色车" / "今天的告警"
//
//	⚠️ 必须**同时**满足两个条件:
//	  (a) 含有时间表达 (containsTimeExpression)
//	  (b) 剥离时间词 + 噪声词后为空
//	只有 (b) 不够: 纯噪声查询 (如 "找") 剥离后也为空, 但它没有时间语义,
//	  不该被当作"纯时间查询"处理.
func isTimeOnlyQuery(query string) bool {
	q := strings.TrimSpace(query)
	if q == "" {
		return false
	}
	// (a) 必须真的有时间表达 —— 否则只是"恰好被剥光"的噪声残句.
	if !containsTimeExpression(q) {
		return false
	}
	// (b) 用与 buildCleanedQuery **完全相同**的时间词表 + 噪声词表剥离,
	// 保证"解析识别了时间"与"判定为纯时间查询"严格对称.
	//
	// ⚠️ 刻意**不**剥离位置词 (locationRe) 与车辆词:
	//   "最近1小时东门" / "最近1小时的车" 含语义内容, 不该被判为纯时间查询.
	cleaned := stripNoiseWords(stripTimeWords(q))

	// (c) 剥离**查询动词碎片** (仅本函数内剥离, 不改全局噪声表).
	//
	//	为何需要: 全局噪声表里有 "搜索"/"查找"/"找"/"看看", 但**没有**裸单字
	//	  "查"/"搜" —— 因为裸 "查" 会误伤 "查看"/"调查"/"检查"
	//	  (剥离后变成 "看"/"询"/"验"), 属静默损坏用户输入.
	//	  但在**纯时间查询**的判定场景里, "查最近1小时" 的残留 "查" 是
	//	  查询动词而非检索语义 (用户要的是"这1小时的东西", 不是"查这个动作").
	//	  故在**局部**剥离, 不影响全局召回行为.
	//
	//	⚠️ 长词优先: "查询" 必须先于 "查" 剥离, 否则 "查询数据库" → "询数据库".
	//	  (虽然本函数只关心残余是否为空, 但保持顺序正确便于后续维护.)
	cleaned = stripQueryVerbFragments(cleaned)

	cleaned = strings.TrimSpace(cleaned)
	cleaned = regexp.MustCompile(`\s+`).ReplaceAllString(cleaned, " ")
	return cleaned == ""
}

// stripQueryVerbFragments 剥离查询动词碎片 (仅用于纯时间查询判定).
//
//	⚠️ 刻意**不**加入全局噪声表 (stripNoiseWords):
//	  裸单字 "查"/"搜" 会误伤 "查看"/"调查"/"检查"/"搜索结果展示" 等词,
//	  把它们撕成残片后送进 SQL LIKE ⇒ 静默损坏召回.
//
//	这里是**局部**使用: 只在"判定查询是否只含时间"时剥离,
//	  此时残留的查询动词确实不携带检索语义.
//
//	顺序要求: 长词必须在前 ("查询"/"检索"/"搜索"/"查找" 先于 "查"/"搜").
func stripQueryVerbFragments(s string) string {
	verbs := []string{
		`查询`, `检索`, `搜索`, `查找`, `看看`, `瞧瞧`, `找找`,
		`查`, `搜`, `找`, `看`,
	}
	for _, pat := range verbs {
		s = regexp.MustCompile(pat).ReplaceAllString(s, " ")
	}
	return s
}

// containsTimeExpression 判断文本是否含有时间表达.
//
//	⚠️ 单一真值源: 与 stripTimeWords 使用**同一组**表达式 (仅去掉裸单字 `时`,
//	  因为它太容易误伤普通词, 且不构成独立时间表达).
func containsTimeExpression(s string) bool {
	timePatterns := []string{
		relativeWindowExpr,
		`\d+\s*(?:小时|分钟|秒)前`,
		`\d+天前`,
		`今天`, `昨天`, `前天`, `现在`, `刚才`,
		`上午`, `下午`, `早上`, `晚上`, `中午`,
		`今日`, `昨日`, `本日`, `当天`,
	}
	for _, pat := range timePatterns {
		if regexp.MustCompile(pat).MatchString(s) {
			return true
		}
	}
	return false
}

// IsTimeOnlyQuery 是 isTimeOnlyQuery 的导出包装 (供 chat 层使用).
//
//	用途: chat 层需要判断"LLM 给的 query 参数是否只剩时间词" ——
//	  2026-11-10 生产实测: LLM 在 forceAgent 路径把 "最近1小时发生了什么"
//	  截断成 "最近1小时", 丢掉语义部分 ⇒ 检索层按 "最近1小时" 做文本过滤
//	  ⇒ 必然 0 结果. chat 层据此恢复完整原文.
//
//	见 isTimeOnlyQuery 的完整判定口径说明.
func IsTimeOnlyQuery(query string) bool {
	return isTimeOnlyQuery(query)
}

// stripTimeWords 从文本中剥离时间词.
//
// ★ 单一真值源 (2026-11-10):
//
//	本函数是 buildCleanedQuery 与 isTimeOnlyQuery **共用**的时间词表.
//	历史 bug 的成因正是"解析识别了时间但没剥离干净" (两处各写一份正则,
//	  改了一处忘了另一处). 故时间词表只在此定义一次.
//
//	⚠️ 顺序要求: 时间词必须**先于**噪声词处理, 否则噪声表里的单字 `过`
//	  会先把 "过去" 拆成 "去" (ReplaceAllString 逐项执行, 不可逆):
//	    "过去30分钟" --noise`过`--> " 去30分钟"
//	    " 去30分钟" --time`过去\d+分钟`(已匹配不上)--> 保持不变
//	  最终残留 "去30分钟" 这种语法不通的碎片, 会被 worker 当作 LIKE token.
//
//	⚠️ 相对时间窗口直接复用 relativeWindowExpr, 与 parseTimeRange 共用同一表达式
//	  —— 解析与剥离天然对称, 不会再出现 "识别了一小时/一小时半, 但残片留在
//	  cleaned_query 里进 SQL LIKE" 的情况 (历史实测: cleaned_query=
//	  "过去一 半小 发生 什么" → 必然 0 命中).
func stripTimeWords(s string) string {
	timePatterns := []string{
		// 相对时间窗口 (必须最先处理, 见函数说明)
		relativeWindowExpr,
		`\d+\s*(?:小时|分钟|秒)前`,
		`\d+天前`,
		// 绝对日期词
		`今天`, `昨天`, `前天`, `现在`, `刚才`,
		`上午`, `下午`, `早上`, `晚上`, `中午`,
		`今日`, `昨日`, `本日`, `当天`,
		// 单字时间单位 (放最后, 避免误伤"小时/分钟"整体)
		`时`,
	}
	for _, pat := range timePatterns {
		s = regexp.MustCompile(pat).ReplaceAllString(s, " ")
	}
	return s
}

// stripNoiseWords 从文本中剥离语气词/量词/行为词/助词.
//
// ★★★ P0 FIX (2026-10-10, bug #search-text-weak-or-match):
//
//	严禁在本列表加入"颜色词/服装词/物品词/车辆词/停泊词/打电话"等核心语义词!
//	这些词是 alarm.description 召回的关键 token, 移除将直接导致
//	worker SQLite OR-LIKE 0 结果.
//	已实测: noisePatterns 当前不包含任何核心词, 保持现状.
//	核心词列表 (worker 端 splitSearchTokens 词典):
//	  颜色: 黑色/白色/红色/...
//	  服装: 黑色衣服/牛仔裤/黑色长袍/...
//	  行为: 打电话/观察/停泊/靠近/...
//	  物品: 手提电话/袋子/...
//	  位置: 街道/走廊/...
//	  交通: 汽车/货车/车辆/...
//
// ★ P0 FIX (2026-10-22, bug #at-summarize-execute-no-events):
//	本表已移除裸单字 `过`. 之前它会把 "过去30分钟" 拆成 " 去30分钟"
//	  (噪声表在时间表之后执行, ReplaceAllString 不可逆),
//	  残留碎片 "去30分钟" 被 worker 当作 LIKE token → 无意义过滤.
//	  "经过" 作为完整行为噪声词保留在下方.
func stripNoiseWords(s string) string {
	noisePatterns := []string{
		`有没有`, `查找`, `搜索`, `找`, `看看`,
		`附近`, `周围`,
		`辆`, `台`, `部`, `个`, `次`, `趟`,
		`有`, `没有`, `没`,
		`经过`, `出现`, `看到`, `发现`, `检测`,
		`看见`,
		`闯入`, `翻越`, `翻墙`, `爬墙`,
		`驶入`, `驶出`, `进入`, `出去`, `出来`,
		`在`, `的`, `了`, `着`,
		`一下`, `瞧瞧`, `找找`,
	}
	for _, pat := range noisePatterns {
		s = regexp.MustCompile(pat).ReplaceAllString(s, " ")
	}
	return s
}

// classifyIntent 根据查询内容和提取的参数确定意图类型.
//
// 优先级: 异常检查 > 摘要查询 > 否定查询 > 聚合查询 > 元查询 >
//
//	跨摄像头 > 行为分析 > 车辆搜索 > 颜色搜索 > 告警搜索 > 默认
//
// P0 FIX (2026-09-02): 异常检查优先于摘要查询，避免误判。
// P0 FIX (2026-09-03): 摘要查询关键词表已补齐"事情发生"等口语化表达,
//
//	"今天有什么事情发生" 现在能正确归类为 summary_search。
func classifyIntent(query string, intent *ParsedIntent) string {
	// ★ P0 FIX (2026-10-27, bug #occurrence-query-unreachable):
	//   isOccurrenceQuery 必须**前移**到 isSummaryQuery 之前.
	//
	//	原顺序 (isAnomaly → isSummary → ... → isOccurrence):
	//	  "今天发生了什么" → isSummaryQuery 命中 ("发生了什么" 在其疑问句表里)
	//	  → 返回 summary_search → **isOccurrenceQuery 永远走不到**.
	//	  而 summary_search 的路由是 detections 表 (YOLO 帧: 无截图/无描述),
	//	  → 用户看到结果却点不开, 且没有 VLM 语义描述.
	//	  occurrence_query 的路由才是 alerts 表 (VLM 富化: 有截图 + 有描述).
	//
	//	为什么前移是安全的:
	//	  isOccurrenceQuery 的判定本身就很**收敛** —— 它要求
	//	  "含发生/情况/事件/动静等询问词" 且 "**不含**具体对象或动作词"
	//	  (见 isOccurrenceQuery 的实现). 即"只问发生了什么, 没说是什么".
	//	  这类查询的答案**只能**来自 VLM 富化的 alerts, 语义上无歧义.
	//	  相比之下 isSummaryQuery 的关键词表很宽 (含"总结/执行/运行"等命令词),
	//	  覆盖面远大于 isOccurrenceQuery, 故前者让位给后者不会丢覆盖.
	//
	//	例:
	//	  "今天发生了什么"            → occurrence_query ✓ (alerts, 有截图有描述)
	//	  "过去一小时有什么事情发生"     → occurrence_query ✓
	//	  "总结一下今天的异常"          → isAnomalyQuery 先命中 → anomaly_check ✓
	//	  "运行车辆检测"               → 无发生/情况词 → 不受本改动影响 ✓
	if isOccurrenceQuery(query) {
		return "occurrence_query"
	}
	// ★ P0 FIX (2026-09-02): 优先级修正
	// Bug: "今天有哪些异常事件" 被归为 summary_search, 因为 isSummaryQuery 优先级最高
	// 修正: isAnomalyQuery 优先检测 "异常/可疑" 关键词, 早于 isSummaryQuery
	// 原因: "有什么异常" 类查询有明确语义(检查异常), 不应降级为摘要
	if isAnomalyQuery(query) {
		return "anomaly_check"
	}
	if isSummaryQuery(query, intent) {
		return "summary_search"
	}
	// ★ P0 FIX (2026-10-10, bug #multi-entity-and-unreachable):
	//   检测"多实体多属性组合"查询: 同时含 ≥2 个不同颜色 + ≥2 个不同实体词 + ≥1 个动作词.
	//   例: "一名身穿白色衣服的女士和一名身穿红色衣服的男子，在机场候机楼内，
	//        一名穿黑色衣服，手拿行李箱，向出口走去"
	//   走 complex_entity_query → Hub LLMSemanticFilter 多条件评分.
	//   优先级: 放在 summary 之后 (摘要无实体概念, 不冲突), 否定/聚合/meta 之前
	//           (这类查询一般是具体事件, 不是统计/优化建议).
	if isComplex, attrs := isComplexEntityQuery(query); isComplex {
		// ★ 阶段 8: 把提取的实体属性存到 Metadata, 供 LLMSemanticFilter 使用
		// 注意: 这里 intent 是函数参数 (指针), classifyIntent 调用前已分配
		intent.Metadata["complex_entities"] = attrs
		intent.Metadata["complex_query"] = true
		return "complex_entity_query"
	}
	// ★ P0 FIX (2026-09-16, bug #negation-query-误判):
	//   修复前: negationKeywords 包含 "没有", 会匹配 "有没有" (字符串包含).
	//   Bug: "附近有没有看到不认识的车辆" → 包含 "没有" → negation_query
	//        → 走否定查询(查空摄像头) → 结果无数据 → 空响应.
	//   修复:
	//     1. 优先检测 "有没有" - 这是询问/搜索模式, 不是否定.
	//        "有没有看到/有没有检测到/有没有发现/有没有出现"
	//        → 应归为 general_search 或 summary_search, 走正常检索.
	//     2. 仅当 "有没有" 不成立时, 才检测 "没有/未/无" 等真正的否定词.
	//        "没有检测到人/未处理/无记录/不在"
	//        → 归为 negation_query, 走查空逻辑.
	//   区分原则:
	//     - "有没有" = 询问, 期望有/无结果都正常展示
	//     - "没有" / "未" / "无" = 否定, 期望找"空"结果
	// 检测 "有没有" 询问模式 (优先级高于否定词, 排除误判)
	if strings.Contains(query, "有没有") {
		// "有没有看到/有没有检测到/有没有发现/有没有出现" → 询问, 不是否定
		// 不归为 negation_query, 交给后续的 general_search / summary_search 处理
	} else {
		// 真正的否定词 (不含 "有没有" 前缀)
		negationKeywords := []string{
			"没有", "未", "无", "不在", "缺席", "不存在",
			"没检测到", "未检测到", "查不到",
			// 事件缺失类表达
			"被偷", "丢了", "不见了", "消失了", "不在了",
			"缺失", "空缺", "空", "没来", "没出现",
		}
		for _, kw := range negationKeywords {
			if strings.Contains(query, kw) {
				return "negation_query"
			}
		}
	}
	// ★ P0 FIX (2026-09-02): 聚合/统计查询检测
	// 场景: "过去一周每小时人流量" / "每天检测数量" / "哪个摄像头告警最多"
	// 检测: 频率词(hour/day/每周/每月) + 统计词(数量/流量/统计/最多/最少/排名)
	// → aggregate_query → Router → RouteAggregate → SQLite GROUP BY
	aggregateKeywords := []string{"每小时", "每天", "每周", "每月", "每时", "每刻钟",
		"数量", "流量", "统计", "分布", "最多", "最少", "排名", "聚合"}
	hasAggregateKw := false
	for _, kw := range aggregateKeywords {
		if strings.Contains(query, kw) {
			hasAggregateKw = true
			break
		}
	}
	if hasAggregateKw {
		return "aggregate_query"
	}
	// ★ P0 FIX (2026-09-02): Meta 查询（系统建议/分析类）
	// 场景: "有什么优化建议" / "最近有什么问题" / "如何改进" / "有什么规律"
	// 这类查询不走检索流程，而是调用 LLM Agent 分析历史数据后给出建议
	// → meta_query → Router.RouteMeta → LLM Agent (不调用 CLIP/SQLite)
	metaKeywords := []string{"优化建议", "如何改进", "有什么问题", "分析建议",
		"如何优化", "有什么规律", "趋势如何", "建议是"}
	for _, kw := range metaKeywords {
		if strings.Contains(query, kw) {
			return "meta_query"
		}
	}
	// ★ P0 FIX (2026-09-02): 跨摄像头追踪查询
	// 场景: "这辆车从东门到南门" / "这个人在哪些画面中出现过" / "经过哪些摄像头"
	// 检测: 跨摄像头关键词 (从...到... / 经过 / 哪些画面 / 所有摄像头)
	// → cross_camera_query → Router.RouteCrossCamera → 多摄像头关联搜索
	// ★ P0 FIX (2026-10-27, bug #location-search-dead-code):
	//
	//	背景: router.go 早就有 `case "location_search"` (走 RouteSQLiteOnly +
	//	  ForceNoText, 纯 camera_id 过滤 —— 完全正确的路由), 但
	//	  classifyIntent **从来没有过任何分支返回 "location_search"**,
	//	  该 case 是**不可达代码** (dead code).
	//
	//	后果 (不是"无害的死代码", 而是**错误的路由**):
	//	  "东门停车场" / "仓库" / "收银台" 这类**纯位置查询**,
	//	  原先全部落到 general_search 或 vehicle_search:
	//	    - general_search → 无 camera_id 限定 + 走文本检索 → 全摄像头扫描,
	//	      既慢又答非所问 (用户只想看某位置).
	//	    - vehicle_search → 走 CLIP 双路 (qdrant + sqlite), 对一个
	//	      根本没有视觉描述的查询, CLIP 结果是噪声.
	//	  正确行为: location → locationToCameraIDs → camera_ids → SQL 精确过滤,
	//	  零 CLIP 开销. 这条路径早就写好了, 只是没有任何意图能走进来.
	//
	//	判定条件 (必须**同时**成立, 避免抢走别的意图):
	//	  a) 解析出 location (位置词命中)
	//	  b) **没有**具体视觉实体 (VehicleType 空 / ObjectTypes 空 / 无颜色)
	//	     —— "东门有黑色宝马" 有实体, 必须走 vehicle_search, 不能是 location.
	//	  c) 没有行为/动作语义 (Activity 空)
	//	     —— "东门有人打架" 有行为, 交给 behavior_analysis.
	//	  d) 不是疑问/事件类 (已被上面 occurrence/summary/anomaly 拦掉)
	//
	//	为何放在 cross_camera **之前**:
	//	  "东门停车场" 含"到"字 (见下方 bug), 若 cross_camera 先判会抢走.
	//	  而真正的跨摄像头查询 ("从东门到南门的车") 一定**带实体**(车/人),
	//	  会被条件 (b) 排除, 仍能走到 cross_camera. 两者不冲突.
	if isLocationQuery(query, intent) {
		return "location_search"
	}

	// ★ P0 FIX (2026-10-27, bug #cross-camera-single-char-keyword):
	//
	//	原实现的关键词表含**单字** "从" 和 "到":
	//	    []string{"从", "到", "经过", "哪些画面", ...}
	//	  strings.Contains(query, "从"/"到") 会命中**任何**含这两个字的词:
	//	    "东门停车场"    → "停车场" 含"到" → cross_camera_query ✗
	//	    "到货区有人吗"   → "到货" 含"到"  → cross_camera_query ✗
	//	    "南门到货"      → 同上
	//	实测 (修复前): "到货区有人吗" → cross_camera_query (用户只是问某区域有没有人).
	//
	//	危害: cross_camera_query 走多摄像头时序关联, 对一条"某区域有人吗"
	//	  的查询, 既慢又给出完全无关的结果.
	//
	//	修复原则: 跨摄像头追踪必须由**明确的追踪语义**触发, 不能由单字偶然命中.
	//	  → 移除裸 "从"/"到"; 改用能表达轨迹的多字模式 (从A到B / 从…经过…).
	//	  → 保留 "哪些画面/所有摄像头/出现在/出现过/追踪/轨迹/跨摄像头"
	//	    这些本身就没有歧义的词.
	//
	// ★ P0 FIX (2026-10-27, bug #bare-jingguo-is-not-cross-camera):
	//
	//	上一版仍把裸 "经过" 留在无歧义关键词表里, 这**同样是错的**, 只是
	//	错得更隐蔽. 实测:
	//	    "有人经过吗"   → cross_camera_query ✗  (只是问"有没有人路过")
	//	    "有车经过吗"   → cross_camera_query ✗
	//	    "经过"         → cross_camera_query ✗  (单个词, 语义都不成立)
	//	    "经过时有人吗"  → cross_camera_query ✗
	//
	//	原理: "经过" 是**普通动词** (路过), 与"跨摄像头追踪"没有必然关系.
	//	  一个只在单摄像头内发生的"有人经过"完全成立 —— 事实上绝大多数
	//	  "有人经过吗" 问的就是**某个位置**有没有人路过.
	//	  跨摄像头语义必须来自**明确的跨镜头指代**:
	//	    - "经过**哪些摄像头**" / "经过**哪些画面**"  (显式要求多个镜头)
	//	    - "**从A到B**" (起止点, 轨迹)               (见 hasTrajectoryPattern)
	//	    - "**所有摄像头**" / "**出现在**" / "**追踪**" / "**轨迹**"
	//	  即: "经过" 只是轨迹句式的**可选连接词**, 不能单独作为触发条件.
	//
	//	修复: 从无歧义关键词表移除裸 "经过", 改为
	//	  (a) 保留 "经过哪些摄像头/画面" 这类**显式跨镜头**短语;
	//	  (b) 裸 "经过" 只有在**同时**出现跨镜头指代时才由下方
	//	      hasTrajectoryPattern / crossCameraExplicitRef 判定.
	crossCamKeywords := []string{"哪些画面", "哪些摄像头", "所有摄像头",
		"出现在", "出现过", "追踪", "轨迹", "跨摄像头"}
	hasCrossCamKw := false
	for _, kw := range crossCamKeywords {
		if strings.Contains(query, kw) {
			hasCrossCamKw = true
			break
		}
	}
	// 追踪轨迹句式: "从X到Y" / "从X经过Y" —— 必须**同时**有起点和终点词,
	// 而不是裸的"从"/"到". 用 locationRe 确认 X/Y 是真实位置词,
	// 避免 "从早上到中午" 这类时间表达被误判.
	if !hasCrossCamKw && hasTrajectoryPattern(query) {
		hasCrossCamKw = true
	}
	if hasCrossCamKw {
		return "cross_camera_query"
	}
	// ★ P0 FIX (2026-09-02): 排除纯"人"的 VehicleType 触发 vehicle_search
	// Bug: "打电话的人" 中 vehicleRe 匹配"人"→VehicleType="人"→vehicle_search
	// 修正: VehicleType 为纯"人/人员"时降级, 交给 color_search / general_search
	isPurePerson := intent.VehicleType == "人" || intent.VehicleType == "人员" ||
		intent.VehicleType == "person" || intent.VehicleType == "people"
	// ★ P0 FIX (2026-09-02): 排除歧义词的 VehicleType 触发 vehicle_search
	// Bug: "马路边" → vehicleRe 匹配"马" → VehicleType="马" → vehicle_search
	// 修正: "马" 作为 VehicleType 视为 location 上下文中的歧义词
	isAmbiguousVehicle := intent.VehicleType == "马" || intent.VehicleType == "牛" ||
		intent.VehicleType == "鸟"
	if intent.VehicleType != "" && !isPurePerson && !isAmbiguousVehicle {
		return "vehicle_search"
	}
	if intent.Color != "" {
		return "color_search"
	}
	if strings.Contains(query, "告警") || strings.Contains(query, "报警") {
		return "alert_search"
	}
	// P-Fix Fix: 行为/事件分析放在异常检查之后，避免 "异常行为" 误判为 anomaly_check
	// ★ P0 FIX (2026-09-02): 增加 isPurePerson 排除，防止纯人查询误触发
	// Bug: "戴帽子的人" 包含"人"字符，被 strings.Contains(query, "行为/分析/事件") 误判
	// 修正: 只有非纯"人"查询才检查行为关键词
	// ★ P0 FIX (2026-09-02): 扩展行为关键词表，覆盖更多口语化表达
	//   站立/坐下/徘徊/打电话/招手/摔倒/打架/争吵 等都属行为特征
	// ★ P0 FIX (2026-09-02): 取消 isPurePerson 限制 — "打电话的人" 应触发 behavior
	//   之前因 isPurePerson=true 而跳过, 错误降级到 general_search
	behaviorKeywords := []string{
		"行为", "分析", "事件", "活动",
		"站立", "坐下", "蹲", "躺",
		"徘徊", "停留", "逗留", "走动", "穿行",
		"打电话", "招手", "挥手", "摔倒", "晕倒",
		"打架", "争吵", "推搡", "追赶", "奔跑",
		"翻越", "攀爬", "破坏", "破坏性", "异常行为",
		// ★ P0 FIX (2026-09-02): 补充行为关键词
		// Bug: "凌晨3:00北门有人溜迈" (ASR误识别"溜达"→"溜迈") 未命中behavior
		// Bug: "衣服上有HDL字符打球的人" 中 "打球" 是明确行为
		"溜达", "溜迈", "溜弯", "溜进", "溜出", "溜",
		"打球", "踢球", "跑步", "慢跑",
		"闯入", "翻墙", "爬墙",
	}
	for _, kw := range behaviorKeywords {
		if strings.Contains(query, kw) {
			return "behavior_analysis"
		}
	}

	// ★ 新增 (2026-10-26): 事件查询识别 (兜底于具体意图之后).
	//
	// 场景: "发生了什么" / "有什么情况" / "有哪些事件".
	// 这类问题答案只能是 VLM 富化的 alerts (有图 + 有语义), 而非 YOLO 检测框
	// (detections 的 thumbnail_url/description 恒空, 同帧多类拆成多行).
	//
	// ★ P0 FIX (2026-10-27): 本判定已**前移**到 classifyIntent 开头
	//   (见函数首部注释) —— 否则会被 isSummaryQuery 抢先命中,
	//   导致 occurrence_query 永远不可达.
	//   保留此处作为二次兜底 (若将来有人调整了前置位置, 这里仍能兜住).
	if isOccurrenceQuery(query) {
		return "occurrence_query"
	}

	return "general_search"
}

// isOccurrenceQuery 检测"列举发生了什么"类宽泛事件查询.
//
// ★ 新增 (2026-10-26).
//
// 判定标准: 含"发生/情况/事件/动静/事"等询问词, 且**不含**具体对象或动作词.
//
//	"今天发生了什么"        → true
//	"有什么情况"            → true
//	"刚才发生了什么"        → true
//	"有人打架"              → false (具体行为, 应归 behavior_analysis)
//	"有多少车"              → false (具体对象, 归 vehicle/aggregate)
//
// 保守设计: 只匹配明确的"事件询问"表述. 宁可漏判 (落到 general_search)
// 也不要错判 (把具体查询吞成宽泛事件列举).
func isOccurrenceQuery(query string) bool {
	if query == "" {
		return false
	}
	// 必须有"询问发生了什么"的语义
	triggers := []string{
		"发生了什么", "发生什么", "有什么事", "有什么事情",
		"有什么情况", "什么情况", "有哪些事件", "有什么事件",
		"有什么动静", "有无异常情况", "看过什么",
	}
	hit := false
	for _, t := range triggers {
		if strings.Contains(query, t) {
			hit = true
			break
		}
	}
	if !hit {
		return false
	}
	// 排除含具体对象词的查询 (那些由更具体的 intent 处理)
	objectWords := []string{
		"车", "人", "狗", "猫", "自行车", "摩托", "卡车", "公交", "飞机", "船",
	}
	for _, w := range objectWords {
		if strings.Contains(query, w) {
			return false
		}
	}
	return true
}

// isSummaryQuery 检测是否属于"今天发生了什么 / 视频摘要"类查询
//
// 典型 query: "今天发生了什么", "今天有什么事", "昨天有什么情况", "有什么异常",
// "今天有什么活动", "昨天都发生了什么", "今天有什么事情发生".
//
// 不包含具体目标 (color/vehicle_type) 也不包含具体 location,
// 仅询问某时间段内发生的所有事件 -> 摘要意图.
//
// ★ P0 FIX (2026-10-22, bug #at-summarize-execute-no-events):
//
//	必须同时识别**祈使句/命令式**输入, 不能只认"开放式疑问句".
//
//	背景: 用户 @ 了 summarize_events 之后, 语义是"执行摘要这个 agent",
//	      所以输入天然是命令而不是提问:
//	          "@事件摘要 执行"    → query="执行"
//	          "@事件摘要 总结一下"  → query="总结一下"
//
//	之前本表**全是疑问句模板** ("发生了什么"/"有什么事件"/...), 不含任何命令词,
//	  → intent=general_search → ForceNoText=false
//	  → cleaned_query="执行" 被 worker 当作 LIKE 条件
//	  → alarm.description 无"执行"二字 → 0 行
//	  → 前端: "在指定时间范围内未找到与 '执行' 相关的事件。"
//
//	修复: 补齐命令式关键词 → summary_search → ForceNoText=true
//	      → SQL 只按时间窗查, 正是"摘要"的语义.
//
//	注意: 优先级上 anomaly_check 仍高于本函数 (见 classifyIntent),
//	      所以 "总结一下今天的异常" 仍正确归为 anomaly_check.
//
// ⚠️★ 2026-10-22 修正 (实测发现的精度回归, 方案1 首版):
//
//	首版直接用 strings.Contains 匹配上表, 结果**过宽**, 把带实体的
//	精确检索查询也劫持成了摘要:
//
//	    "运行车辆检测"        → summary_search (错! 应为 vehicle_search)
//	                           ForceNoText=true 会把 VehicleType="车" 的过滤丢掉,
//	                           返回全时间窗事件 → 既慢又不准.
//	    "执行一下行人搜索"     → summary_search (错! 同上)
//	    "总结一下最近有黑色车经过吗" → summary_search (可疑, 有明确视觉目标)
//
//	根因: 本函数的契约是"**不含**具体目标 (color/vehicle_type) 的开放式时间窗询问",
//	命令式关键词破坏了这个契约 —— 因为 "运行/执行" 本身完全不含实体,
//	它是否该走摘要**取决于句子里有没有实体**, 而不是有没有命令词.
//
//	修复: 加实体守卫 (hasConcreteEntity) —— 命令式关键词**仅在句中没有具体
//	颜色/车辆/对象时**才判定为摘要. 有实体时交回后面的 vehicle/color search 规则.
//	注意: 疑问句关键词表保持原样不加守卫 (它们自带"有什么…"这类明确开放式标记).
func isSummaryQuery(q string, intent *ParsedIntent) bool {
	// ★ P0 FIX (2026-09-03): 补齐用户口语化表达
	// Bug: "今天有什么事情发生" 不在关键词表中 → 降级为 general_search → 0 结果
	// 修复: 加入 "事情发生"、"情况发生"、"发生过什么"、"事件" 等开放式事件询问词
	questionKeywords := []string{
		"发生了什么", "发生了什么事", "有什么情况", "有什么活动",
		"有什么事", "都有些什么", "有什么事情", "有什么动静",
		"情况如何", "情况怎样",
		// ★ P0 FIX (2026-09-03): 补齐"事情发生"等常见口语表述
		"事情发生", "事情发生了", "情况发生", "发生过什么",
		"什么事件", "有什么事件", "事件发生", "发生了什么事件",
	}
	for _, kw := range questionKeywords {
		if strings.Contains(q, kw) {
			return true
		}
	}

	// ★ P0 FIX (2026-10-22): 祈使句/命令式 — 仅当**没有具体实体**时生效.
	//
	//   背景: 用户 @ 了 summarize_events 后语义是"执行摘要这个 agent",
	//   输入天然是命令而非提问 ("@事件摘要 执行" → query="执行").
	//   旧表全是疑问句模板 → 命中不了 → general_search → ForceNoText=false
	//   → cleaned_query="执行" 被 worker 当 LIKE 条件 → 0 行.
	//
	//   ⚠️ 刻意**不**加入 "生成": 报告类由后续规则处理 (见下方说明).
	imperativeKeywords := []string{
		"总结", "汇总", "概括", "梳理", "摘要", "简报",
		"执行", "运行", "跑一下", "跑个", "来一份", "给我一份",
		"来一个", "回顾",
	}
	for _, kw := range imperativeKeywords {
		if strings.Contains(q, kw) {
			// 实体守卫: 句子里有明确视觉目标时, 那是"找特定目标"而非"总结所有".
			// 例如 "运行车辆检测" 应走 vehicle_search, "执行一下行人搜索" 同理.
			if hasConcreteEntity(intent) {
				return false
			}
			return true
		}
	}
	return false
}

// hasConcreteEntity 判断 intent 是否解析出了具体视觉目标 (颜色 / 车辆 / 对象类型).
//
// 用于守卫 isSummaryQuery 的命令式分支: 摘要 = 时间窗内**全部**事件,
// 不应该被某个具体实体限定; 一旦有实体, 用户要的就是"精确检索"而非"全量摘要".
func hasConcreteEntity(intent *ParsedIntent) bool {
	if intent == nil {
		return false
	}
	if intent.Color != "" || intent.VehicleType != "" {
		return true
	}
	return len(intent.ObjectTypes) > 0
}

// isAnomalyQuery 检测是否属于"异常检查"类查询.
//
// P-Fix Fix: 移除 "异常行为"、"异常事件" 关键词。
// 这两个词属于"行为/事件分析"语义，不属于"检查是否有异常"语义。
// 例如 "门口的异常行为" → 应归类为 behavior_analysis (分析门口的行为模式)
// 例如 "有什么异常" → 应归类为 anomaly_check (询问是否有异常)
func isAnomalyQuery(q string) bool {
	anomalyKeywords := []string{
		"异常情况", "可疑情况", "不安全", "陌生人",
		"有没有异常", "有什么异常", "有哪些异常", "异常吗", "有异常吗",
		// ★ P-Fix 保留: 不加入 "异常行为"/"异常事件" — 它们属于行为/事件分析语义.
		//   例如 "门口的异常行为" → 应归类为 behavior_analysis (行为分析)
		//   例如 "有什么异常" → 应归类为 anomaly_check (检查异常)
		"发现异常", "检测异常", "异常？",
		// ★ P0 FIX (2026-09-08, bug #anomaly-check-no-results):
		//   折衷: 保留 "异常事件" 以支持用户口语化表达 "今天有哪些异常事件"
		//         (用户明确询问"事件列表"语义, 与"门口的异常行为"歧义场景不同).
		"异常事件",
		// ★ P0 FIX (2026-09-08, bug #anomaly-check-no-results):
		//   "异常检测" 是卡片固定文案, 但 isAnomalyQuery 关键词表没有这个组合词.
		//         strings.Contains("异常检测", "检测异常") = false (顺序不对),
		//         导致 "异常检测" 查询被降级为 general_search → 无结果 → 蓝色占位框.
		//   修正: 加入 "异常检测" 精确命中卡片文案查询.
		"异常检测",
	}
	for _, kw := range anomalyKeywords {
		if strings.Contains(q, kw) {
			return true
		}
	}
	return false
}

// EntityAttribute represents one entity and its attributes extracted from
// a complex multi-entity query.
//
// P0 FIX (2026-10-10, bug #multi-entity-and-unreachable):
//
//	原问题: 用户查询 "一名身穿白色衣服的女士和一名身穿红色衣服的男子，在机场候机楼内，
//	        一名穿黑色衣服，手拿行李箱，向出口走去" → 当前 pipeline 只能匹配
//	        description 中的 token，无法理解"多实体-多属性-多动作"组合语义.
//	修复: isComplexEntityQuery 检测这类查询, 标记为 complex_entity_query,
//	      由 Hub 端 LLMSemanticFilter 用 LLM 对每个候选帧做多条件评分.
//	触发条件 (同时满足):
//	  1. 至少 2 个不同颜色词 (白色+红色+黑色+...)
//	  2. 至少 2 个不同实体词 (女士/男子/人/孩子/老人/车/...)
//	  3. 至少 1 个动作/状态词 (走/拿/坐/跑/打电话/...)
//	例: "白色衣服的女士 + 红色衣服的男子 + 穿黑色 + 手拿行李箱 + 向出口走去"
type EntityAttribute struct {
	Type   string   `json:"type"`   // "person" | "car" | ...
	Color  string   `json:"color"`  // "白色" | "红色" | ...
	Action string   `json:"action"` // "走向出口" | "手拿行李箱" | ...
	Clues  []string `json:"clues"`  // 其它辅助线索 ("女士" | "男子" | ...)
}

// isComplexEntityQuery 检测"多实体多属性组合"查询.
//
// P0 FIX (2026-10-10): 当 query 同时含 ≥2 个不同颜色 + ≥2 个不同实体词 +
//
//	≥1 个动作/状态词, 视为复杂多实体查询.
//
// 设计原则: 宁可漏判(降级为 color_search), 不可误判(过 LLM 浪费 token).
func isComplexEntityQuery(q string) (bool, []EntityAttribute) {
	// 颜色词列表 (与 IntentParser.colorRe 保持一致: 黑/白/红/蓝/灰/黄/绿/银/金)
	colorKeywords := []string{
		"黑色", "白色", "红色", "蓝色", "灰色", "黄色", "绿色", "银色", "金色",
		"黑", "白", "红", "蓝", "灰", "黄", "绿", "银", "金",
	}
	// 实体词列表 (人/车/物)
	entityKeywords := []string{
		"女士", "女子", "女孩", "男孩", "男人",
		"老人", "孩子", "小孩", "婴儿",
		"男子", "女生", "男生", "人们", "人群",
		"人", "行人",
		"汽车", "轿车", "车", "货车", "卡车", "大巴", "公交车",
		"摩托", "电动车", "自行车", "单车",
		"行李箱", "箱子", "包", "袋子", "手提包", "手提箱",
		// 服装词 (实体属性类, 用于多实体识别)
		"衣服", "服装", "衬衫", "外套", "长袍", "夹克", "裤子", "裙子", "帽子",
		"牛仔裤", "运动鞋", "鞋子", "眼镜", "口罩",
	}
	// 动作/状态词
	actionKeywords := []string{
		"走", "跑去", "跑去", "走去", "进入", "出去", "出来", "驶入", "驶出",
		"跑", "坐", "站", "蹲", "躺", "打电话", "招手", "挥手",
		"拿", "拿行李", "拿包", "手拿", "手持", "携带", "带着",
		"追赶", "追逐", "打架", "争吵", "摔倒",
	}

	// 统计唯一颜色数 (用长词优先, 避免"黑"匹配"黑色"时双计)
	seenColors := make(map[string]struct{})
	for _, c := range colorKeywords {
		if strings.Contains(q, c) {
			// 长词优先: 若 "黑色" 已匹配, "黑" 不重复计
			alreadyCovered := false
			for existC := range seenColors {
				if strings.Contains(existC, c) {
					alreadyCovered = true
					break
				}
			}
			if !alreadyCovered {
				seenColors[c] = struct{}{}
			}
		}
	}
	// 实体词去重 (优先长词)
	seenEntities := make(map[string]struct{})
	for _, e := range entityKeywords {
		if strings.Contains(q, e) {
			alreadyCovered := false
			for existE := range seenEntities {
				if strings.Contains(existE, e) {
					alreadyCovered = true
					break
				}
			}
			if !alreadyCovered {
				seenEntities[e] = struct{}{}
			}
		}
	}
	// 动作词
	hasAction := false
	for _, a := range actionKeywords {
		if strings.Contains(q, a) {
			hasAction = true
			break
		}
	}

	if len(seenColors) < 2 || len(seenEntities) < 2 || !hasAction {
		return false, nil
	}

	// 构造 EntityAttribute 列表
	attrs := make([]EntityAttribute, 0)
	// 简单启发式: 拆分 query 为子句 (按 "，" 或 "和" 或 "，")
	clauses := splitEntityClauses(q)
	for _, clause := range clauses {
		ea := EntityAttribute{Clues: []string{}}
		// 提取第一个颜色
		for c := range seenColors {
			if strings.Contains(clause, c) {
				ea.Color = c
				break
			}
		}
		// 提取第一个实体
		for e := range seenEntities {
			if strings.Contains(clause, e) {
				ea.Type = e
				ea.Clues = append(ea.Clues, e)
				break
			}
		}
		// 提取第一个动作
		for _, a := range actionKeywords {
			if strings.Contains(clause, a) {
				ea.Action = a
				break
			}
		}
		if ea.Type != "" || ea.Color != "" || ea.Action != "" {
			attrs = append(attrs, ea)
		}
	}

	return true, attrs
}

// extractComplexEntityKeyTokens 从 complex query 提取 2-4 个关键 token
// 用于 SQLite 召回 (避免 40字+ 整串 LIKE 在 1.2GB db 8s 内跑不完).
//
// P0 FIX (2026-10-10): 优先级 颜色 > 位置 > 实体词 > 动作, 最多 4 个.
// 例: "白色衣服的女士和红色衣服的男子在机场候机楼内, 一名穿黑色衣服手拿行李箱向出口走去"
//
//	→ "白色 红色 机场 行李箱"
func extractComplexEntityKeyTokens(query string) string {
	seen := make(map[string]struct{})
	tokens := make([]string, 0, 4)

	addToken := func(s string) bool {
		s = strings.TrimSpace(s)
		if s == "" {
			return false
		}
		if _, ok := seen[s]; ok {
			return false
		}
		seen[s] = struct{}{}
		tokens = append(tokens, s)
		return true
	}

	// 1. 颜色 (优先长词, 黑色 在 黑 之前)
	colorList := []string{"黑色", "白色", "红色", "蓝色", "灰色", "黄色", "绿色", "银色", "金色"}
	for _, c := range colorList {
		if strings.Contains(query, c) {
			if addToken(c) && len(tokens) >= 2 {
				break
			}
		}
	}

	// 2. 位置词 (机场/东门/停车场/...)
	locations := []string{"机场", "候机楼", "东门", "西门", "南门", "北门", "停车场", "地下停车场",
		"马路", "街道", "人行道", "路口", "走廊", "大厅", "前台", "商店", "学校", "医院",
		"办公室", "工厂", "仓库", "停车场入口", "停车场出口"}
	for _, loc := range locations {
		if strings.Contains(query, loc) {
			if addToken(loc) {
				break
			}
		}
	}

	// 3. 关键实体 (行李箱/手提包/车/...)
	items := []string{"行李箱", "手提包", "手提箱", "箱子", "袋子", "包",
		"汽车", "轿车", "车", "货车", "卡车", "大巴", "公交车",
		"摩托", "电动车", "自行车", "单车"}
	for _, it := range items {
		if strings.Contains(query, it) {
			if addToken(it) {
				break
			}
		}
	}

	if len(tokens) == 0 {
		return query // 兜底: 提取不到就返回原 query
	}
	return strings.Join(tokens, " ")
}

// splitEntityClauses 把复杂查询按连词/逗号切分为子句.
//
// 例: "白色衣服的女士和红色衣服的男子在机场, 黑衣拿行李箱走向出口"
//
//	→ ["白色衣服的女士", "红色衣服的男子在机场", "黑衣拿行李箱走向出口"]
func splitEntityClauses(q string) []string {
	// 先按全角逗号/分号/顿号
	re := regexp.MustCompile(`[，,；;、]`)
	parts := re.Split(q, -1)
	// 再按 "和"/"以及" 切分
	result := make([]string, 0)
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		subRe := regexp.MustCompile(`(和|以及)`)
		subs := subRe.Split(p, -1)
		for _, s := range subs {
			s = strings.TrimSpace(s)
			if s != "" {
				result = append(result, s)
			}
		}
	}
	return result
}

// fallbackFewShotPrompt is the hardcoded fallback for ParseWithLLM when
// PromptManager is not configured (e.g. in tests) or fails to load.
//
// 与原 ParseWithLLM 内嵌的 Few-shot prompt 完全一致, 行为兼容.
//
// 正常运行时: 该常量不会被使用 (PromptManager 会从 config/prompts/*.json 加载).
// 仅在 PromptManager == nil 或 config 加载失败时生效.
const fallbackFewShotPrompt = `你是一个视频监控系统意图解析助手。

示例:

输入: "黑色汽车"
输出: {"intent":"vehicle_search","color":"黑色","vehicle_type":"car","object_types":["car"],"cleaned_query":"汽车","from_location":"","to_location":""}

输入: "今天下午东门黑色宝马"
输出: {"intent":"vehicle_search","color":"黑色","vehicle_type":"car","object_types":["car"],"cleaned_query":"宝马","from_location":"","to_location":""}

输入: "一名身穿白色衣服的女士和一名身穿红色衣服的男子，在机场候机楼内，一名穿黑色衣服，手拿行李箱，向出口走去"
输出: {"intent":"complex_entity_query","color":"白色,红色,黑色","vehicle_type":"person","object_types":["person","person"],"cleaned_query":"女士,男子,机场,行李箱,出口","from_location":"","to_location":""}

输入: "有人经过吗"
输出: {"intent":"anomaly_check","color":"","vehicle_type":"person","object_types":["person"],"cleaned_query":"人","from_location":"","to_location":""}

输入: "从东门到南门的车"
输出: {"intent":"cross_camera_query","color":"","vehicle_type":"car","object_types":["car"],"cleaned_query":"车","from_location":"东门","to_location":"南门"}

输入: "昨天发生了哪些异常"
输出: {"intent":"anomaly_check","color":"","vehicle_type":"","object_types":[],"cleaned_query":"异常","from_location":"","to_location":""}

输入: "当前有什么情况"
输出: {"intent":"summary_search","color":"","vehicle_type":"","object_types":[],"cleaned_query":"","from_location":"","to_location":""}

输入: "有什么优化建议"
输出: {"intent":"meta_query","color":"","vehicle_type":"","object_types":[],"cleaned_query":"优化建议","from_location":"","to_location":""}

输入: "如何改进系统运行"
输出: {"intent":"meta_query","color":"","vehicle_type":"","object_types":[],"cleaned_query":"改进","from_location":"","to_location":""}

输入: "有什么改进意见"
输出: {"intent":"meta_query","color":"","vehicle_type":"","object_types":[],"cleaned_query":"改进意见","from_location":"","to_location":""}

输入: "%s"
输出:`

// ParseWithLLM uses the configured LLM to perform richer intent extraction
// for complex queries.
//
// If no LLM client is configured it falls back to Parse.
func (p *IntentParser) ParseWithLLM(ctx context.Context, query string) (*ParsedIntent, error) {
	return p.ParseWithLLMIndustry(ctx, query, "")
}

// ParseWithLLMIndustry is the request-scoped industry variant of ParseWithLLM.
//
// ★ G-16 FIX (2026-10-28, bug #intent-parser-shared-industry-data-race):
//
//	原实现从 IntentParser 的**共享字段** p.industry 读取行业. IntentParser
//	是进程内单例, 并发请求互相覆盖该字段 ⇒ (a) data race,
//	(b) 请求使用了别的请求的行业 intent_prompt.
//
//	现在 industry 由调用方**按请求显式传入**, 解析过程内只使用局部变量.
//
// industry 为空时使用 DefaultIndustry ("security").
func (p *IntentParser) ParseWithLLMIndustry(ctx context.Context, query, industry string) (*ParsedIntent, error) {
	if p.llmClient == nil {
		return p.ParseWithIndustry(query, industry), nil
	}

	industry = resolveIndustry(industry)

	// ★ P0 FIX (2026-10-10, refactor #intent-prompt-externalize):
	//   解析 prompt 从 Go 字符串字面量搬到 config/prompts/intent_<industry>.json,
	//   复用 PromptManager 的热加载能力, 改 prompt 不再需要重编 hub_app.
	//
	// 优先级:
	//   1. promptManager.GetIntentPrompt(industry, query)  — 配置化, 支持热加载
	//   2. 硬编码 fallbackFewShotPrompt                       — 兜底, 行为兼容
	var llmSystemPrompt string
	if p.promptManager != nil {
		prompt, err := p.promptManager.GetIntentPrompt(industry, query)
		if err == nil && prompt != "" {
			llmSystemPrompt = prompt
		} else {
			slog.Default().Warn("promptManager.GetIntentPrompt failed, fallback to hardcoded",
				"industry", industry, "error", err)
		}
	}
	if llmSystemPrompt == "" {
		// 硬编码 fallback: 与原 Few-shot prompt 保持完全一致, 行为不变
		llmSystemPrompt = fallbackFewShotPrompt
	}

	chatReq := &llm.ChatRequest{
		Messages: []llm.ChatMessage{
			{Role: "system", Content: llmSystemPrompt},
			{Role: "user", Content: "用户查询: " + query},
		},
		Temperature: 0.1,
		MaxTokens:   300, // Few-shot prompt token 增多
	}

	resp, err := p.llmClient.ChatCompletion(ctx, chatReq)
	if err != nil {
		return nil, err
	}

	if len(resp.Choices) == 0 {
		return nil, fmt.Errorf("no LLM response choices")
	}

	content := strings.TrimSpace(resp.Choices[0].Message.Content)

	// 提取 JSON (处理可能的 markdown 代码块)
	jsonStr := extractJSON(content)
	if jsonStr == "" {
		return nil, fmt.Errorf("no JSON in LLM response")
	}

	// 解析 LLM 返回的 JSON
	var llmResult struct {
		TimeStart      int64    `json:"time_start"`
		TimeEnd        int64    `json:"time_end"`
		Location       string   `json:"location"`
		Color          string   `json:"color"`
		VehicleType    string   `json:"vehicle_type"`
		ObjectTypes    []string `json:"object_types"`
		Activity       string   `json:"activity"`
		Intent         string   `json:"intent"`
		CleanedQuery   string   `json:"cleaned_query"`
		Confidence     float64  `json:"confidence"`
		SpatialContext string   `json:"spatial_context"`
		FromLocation   string   `json:"from_location"` // 跨摄像头起始点
		ToLocation     string   `json:"to_location"`   // 跨摄像头目标点
	}

	if err := json.Unmarshal([]byte(jsonStr), &llmResult); err != nil {
		return nil, fmt.Errorf("parse LLM JSON: %w", err)
	}

	// 构建 ParsedIntent
	// ★ P0 FIX (2026-10-10, bug #intent-field-empty-fallback):
	//   Qwen3-0.6B 的 JSON 结构化输出不可靠, 有时返回 intent="" (空字符串).
	//   如果 LLM 未返回有效 intent, 用 classifyIntent 做 fallback.
	intentName := llmResult.Intent
	if intentName == "" {
		// LLM 未返回 intent → 用 regex classifyIntent fallback
		// 注意: 这里 intent 是函数参数 (新分配的 ParsedIntent), 不是 result
		intentName = classifyIntent(query, &ParsedIntent{
			Query:       query,
			Color:       llmResult.Color,
			VehicleType: llmResult.VehicleType,
			ObjectTypes: llmResult.ObjectTypes,
			Metadata:    make(map[string]interface{}),
		})
	}
	intent := &ParsedIntent{
		Query:          query,
		Intent:         intentName,
		CleanedQuery:   llmResult.CleanedQuery,
		Confidence:     llmResult.Confidence,
		Color:          llmResult.Color,
		VehicleType:    llmResult.VehicleType,
		ObjectTypes:    llmResult.ObjectTypes,
		Activity:       llmResult.Activity,
		SpatialContext: llmResult.SpatialContext,
		Metadata: map[string]interface{}{
			"llm_enhanced":  true,
			"confidence":    llmResult.Confidence,
			"from_location": llmResult.FromLocation,
			"to_location":   llmResult.ToLocation,
		},
	}

	// ObjectTypes fallback: LLM 返回空数组但 regex 找到 VehicleType 时补充
	if (intent.ObjectTypes == nil || len(intent.ObjectTypes) == 0) && intent.VehicleType != "" {
		if className := p.vehicleToClassMap[intent.VehicleType]; className != "" {
			intent.ObjectTypes = []string{className}
		}
	}

	// ★ P0 FIX (2026-10-27, bug #llm-object-types-not-validated):
	//
	//	现象 (实测): 查询 "东门停车场" → LLM 返回
	//	    vehicle_type="停车场", object_types=["停车场"]
	//	  "停车场" **不是任何 COCO 类名** (合法值只有 person/car/truck/bus/
	//	  motorcycle/bicycle/dog/cat/...). 该值会被原样透传到 Worker:
	//	    SQL: class_name IN ('停车场') → 永远 0 行
	//	  ⇒ 用户得到**空结果**, 且日志里看不出任何异常 (没有报错, 只是"没找到").
	//
	//	根因: L(上方) 的 intent 构造直接信任 llmResult.ObjectTypes, 不校验.
	//	  Qwen3-0.6B 会把握到的**地名/任意名词**塞进 object_types.
	//
	//	危害: 这是**静默的错误结果** —— 比报错更糟. 用户会以为"停车场里没人",
	//	  而实际上查询根本没执行到正确的语义 (应该按 location → camera_ids 查).
	//
	//	修复: 只保留**合法 COCO 类名**. 非法值丢弃 (不是替换成某个默认类,
	//	  那会引入新的错误过滤).
	//	  注意: 丢弃后要**同步清空 VehicleType** —— 否则下游
	//	  classifyIntent 看到非空 VehicleType 会判 vehicle_search,
	//	  带着空 object_types 走 CLIP 路径, 语义仍然错.
	//	  清空后 regex 的 extractVehicle 会在"位置词已遮蔽"文本上重新提取,
	//	  既纠正了 "停车场" 的误读, 又不影响 "车库里的汽车" 这类真车查询.
	if len(intent.ObjectTypes) > 0 {
		valid := make([]string, 0, len(intent.ObjectTypes))
		seen := make(map[string]bool, len(intent.ObjectTypes))
		for _, ot := range intent.ObjectTypes {
			ot = strings.TrimSpace(ot)
			if ot == "" || !isValidCOCOClass(ot) || seen[ot] {
				continue
			}
			seen[ot] = true
			valid = append(valid, ot)
		}
		if len(valid) != len(intent.ObjectTypes) {
			slog.Default().Warn("LLM returned non-COCO object_types, dropped",
				"query", query, "raw", intent.ObjectTypes, "kept", valid)
		}
		intent.ObjectTypes = valid
	}

	// LLM 的 VehicleType 必须在"位置词已遮蔽"文本上复核 ——
	// 若 LLM 的 VehicleType 其实来自位置词 (如 "停车场" 的 "车"),
	// 用 regex 遮蔽后的结果覆盖它.
	if vt, className := p.extractVehicle(query); vt != "" {
		// regex 在遮蔽后仍识别到实体 → 以 regex 为准 (它已排除位置词干扰)
		if intent.VehicleType != vt {
			intent.VehicleType = vt
			if className != "" {
				// 只有当 LLM 没给出合法 object_types 时才用 regex 的类别补充,
				// 避免覆盖 LLM 对多实体场景的组合判断.
				if len(intent.ObjectTypes) == 0 {
					intent.ObjectTypes = []string{className}
				}
			}
		}
	} else if intent.VehicleType != "" {
		// regex 遮蔽后**没有**任何实体 → LLM 的 VehicleType 来自位置词噪声
		// (如 "车库里的情况" → LLM vehicle="car", 但遮蔽"车库"后已无车).
		// 此时必须清空, 否则会错误地加上 class 过滤.
		if _, ok := p.vehicleToClassMap[intent.VehicleType]; !ok || isLocationWordNoise(query, intent.VehicleType) {
			slog.Default().Info("LLM vehicle_type derived from location word, cleared",
				"query", query, "vehicle_type", intent.VehicleType)
			intent.VehicleType = ""
			intent.ObjectTypes = nil
		}
	}

	// CleanedQuery fallback: LLM 返回空但 regex 路径可生成
	if intent.CleanedQuery == "" {
		intent.CleanedQuery = p.buildCleanedQuery(query, intent)
	}

	// Location: LLM 优先，regex 作为 fallback
	if llmResult.Location != "" {
		intent.Location = llmResult.Location
	} else {
		// LLM 未返回 location，使用 regex 解析
		intent.Location = p.locationRe.FindString(query)
	}

	// 设置时间范围 (LLM 优先，regex 作为 fallback)
	if llmResult.TimeStart > 0 || llmResult.TimeEnd > 0 {
		intent.TimeRange = &TimeRange{
			Start: llmResult.TimeStart,
			End:   llmResult.TimeEnd,
		}
	} else {
		// LLM 未返回时间，使用 regex 解析作为 fallback
		intent.TimeRange = p.parseTimeRange(query)
	}

	// 2026-08-13: Qwen3-0.6B 作为 IntentParser 时意图分类极不稳定,
	// 使用统一的 classifyIntent 替代离散的后处理覆盖,
	// 确保 vehicle_search / color_search 等所有分类都被正确修正.
	//
	// ★ P1 FIX (2026-10-10, multi-industry-intent + bug #classifyIntent-overwrite-llm):
	//   旧逻辑: LLM 返回 correct intent 后, classifyIntent 仍会覆盖
	//           (因为 isComplexEntityQuery regex 在短 query 上检测失败)
	//   新逻辑:
	//     1. LLM 返回了**合法** intent (非空且在 KnownSearchIntents 白名单内)
	//        → 信任 LLM, 不再 classifyIntent 覆盖
	//     2. LLM 返回 intent="" 或**白名单外的非法值** → 走 classifyIntent fallback
	//        (regex 接管)
	//   行为兼容: LLM 空 intent 时与原行为一致.
	//
	// ★ P0 FIX (2026-10-27, bug #llm-returns-unknown-intent):
	//   "非空" 不等于 "合法" —— Qwen3-0.6B 会自由发挥出白名单外的 intent
	//   (实测 "不存在的词zzz" → intent="unknown_word"), 该值在路由表无对应 case,
	//   会静默落入 defaultRoute() (双路并发 + 不禁文本过滤), 既慢又错.
	//   故此处必须用白名单校验, 而非仅判空.
	if intentName != "" && !IsKnownSearchIntent(intentName) {
		slog.Default().Warn("LLM returned unknown intent, falling back to regex",
			"query", query, "llm_intent", intentName)
		intentName = ""
	}
	if intentName == "" {
		intentName = classifyIntent(query, intent)
	}

	// ★★★ P0 FIX (2026-10-27, bug #llm-misclassify-deterministic-intents):
	//
	//	现象 (2026-10-27 生产实测, 13 条意图矩阵中 LLM 错 5 条):
	//	  查询                              LLM 判定              regex 判定 (正确)
	//	  "今天所有告警"                   summary_search        alert_search
	//	  "有人打架吗"                     anomaly_check         behavior_analysis
	//	  "今天哪个摄像头没有检测到人"      anomaly_check         negation_query
	//	  "过去一周每小时人流量"            summary_search        aggregate_query
	//	  "东门停车场"                     summary_search        vehicle_search
	//
	//	根因 (与本文件 2026-10-26 的 P1 修复同源, 但那次只修了 anomaly→summary):
	//	  Qwen3-0.6B 的 few-shot 分类在**中文短句**上极不稳定, 且强烈倾向
	//	  把一切归入 "summary_search" / "anomaly_check" 这两个样例最多的类别.
	//	  而 classifyIntent (regex) 是一套经过数月真实 bug 修复校准的
	//	  **确定性优先级阶梯** (anomaly > summary > complex > negation >
	//	  aggregate > meta > cross-camera > behavior > vehicle > color > alert),
	//	  每一级都有对应的历史 bug 注释 (如 negation 的 "有没有" 误判修复).
	//
	//	为什么必须让 regex 优先 (而非继续逐个打补丁):
	//	  1. 逐个降级 (像 10-26 那次 anomaly→summary) 是**打地鼠**:
	//	     0.6B 小模型的错误空间远大于已校准的规则集, 修完一个必然冒出下一个.
	//	  2. 这些错误的代价不是"标签不好看", 而是**检索语义完全错位**:
	//	     - negation → anomaly: 不再查空, 返回一堆不相关告警;
	//	     - aggregate → summary: 不再 GROUP BY, 返回原始明细;
	//	     - alert → summary: ForceNoText 差异导致告警被文本过滤掉.
	//	  3. engine.go 对不同 intent 的处理路径差异极大 (SQL / SQL+CLIP / LLM二判),
	//	     intent 错了 ⇒ 整个下游链路都错, 不是参数微调能弥补的.
	//
	//	为什么不能简单地"永远用 regex, 弃用 LLM":
	//	  regex 无法理解**开放域语义** —— 例如 "有没有穿红衣服的人",
	//	  "那辆带行李箱的车", "穿工服的人" 这类需要组合理解才能提取的查询,
	//	  regex 只能给出 general_search; LLM 的价值恰在于此 (提取
	//	  ObjectTypes / VehicleType / Color / Location 等结构化参数).
	//
	//	★ 修复原则 (确定性与语义的分工):
	//	  - **意图分类** (intent) 是**确定性的**: 有明确的关键词/结构特征,
	//	    应由已校准的 regex 阶梯决定;
	//	  - **参数提取** (object_types / vehicle_type / color / location /
	//	    cleaned_query) 是**语义的**: 应由 LLM 决定.
	//	  故本修复只纠正 intent, 不动 LLM 提取的任何参数.
	//
	//	实现: classifyIntent 返回"确定性命中"时才覆盖 LLM 的 intent.
	//	generic 意图 (general_search / summary_search) 不覆盖 ——
	//	  因为它们是 regex 的**兜底值**, 不足以否定 LLM 的具体判断.
	regexIntent := classifyIntent(query, intent)
	if isDeterministicIntent(regexIntent) && regexIntent != intentName {
		slog.Default().Info("LLM intent overridden by deterministic regex rule",
			"query", query, "llm_intent", intentName, "regex_intent", regexIntent)
		intentName = regexIntent
	}
	intent.Intent = intentName

	// ★ P1 FIX (2026-10-26, bug #llm-misclassify-anomaly-as-summary):
	//   现象: "过去一周发生了什么" / "今天发生了什么" 这类**无任何异常语义**的泛问句,
	//         Qwen3-0.6B 有时返回 intent="anomaly_check".
	//   根因 (两处叠加):
	//     1) fallbackFewShotPrompt 里有 "有人经过吗" → anomaly_check 的例子.
	//        0.6B 小模型对 few-shot 样例的相似度极敏感, 把"泛问句"往 anomaly_check 靠.
	//     2) LLM 返回的 intent 非空时被**无条件信任** (上方 if intentName == ""
	//        才 fallback 到 classifyIntent), 而 classifyIntent 里维护的优先级规则
	//        (isAnomalyQuery 优先于 isSummaryQuery 等) 在 LLM 可用时全被绕过.
	//
	//   为什么必须修 (不是"无害的标签错误"):
	//     engine.go:925 对 anomaly_check **独有**一次 LLM 二判:
	//       for cand := range candidates { LLM 判 "是否存在该行为" }
	//     而 query 是"发生了什么"——根本没有"该行为"可判, 大量候选被判 NO 后丢弃,
	//     结果集被无理由收窄 (最多处理 20 条, 全空时兜底返回全部).
	//     表现为: 结果变少/不稳定 + 多 20 次 LLM 调用.
	//
	//   修复策略 (与上方 complex_entity_query 的降级是同一模式, 保持一致性):
	//     - 只在 **LLM 说 anomaly_check** 且 **regex 明确否定异常语义** 且
	//       **regex 认为是摘要问句** 时, 才降级为 summary_search.
	//     - 单向降级, 不做反向提升; 不触碰其他 intent.
	//     - 三个条件同时成立才动手, 尽量收窄影响面 (宁可漏修不可错修):
	//         a) LLM 判 anomaly_check
	//         b) isAnomalyQuery(query) == false   ← regex 不认为有异常语义
	//         c) isSummaryQuery(query, intent) == true ← regex 认为是摘要问句
	//       "有什么异常" 这类真异常查询 (b=false) 完全不受影响.
	//
	//   注: 此处只改 Intent, 不动 CleanedQuery/TimeRange 等 LLM 已解析字段,
	//       避免牵动其他已校准行为. 必须放在 intent.Intent 赋值之后, 否则会被覆盖.
	if p.shouldDowngradeAnomalyToSummary(query, intent) {
		slog.Default().Info("LLM classified as anomaly_check but regex says summary, downgrading",
			"query", query, "llm_intent", intent.Intent, "new_intent", "summary_search")
		intent.Intent = "summary_search"
	}

	return intent, nil
}

// shouldDowngradeAnomalyToSummary 判定是否应把 LLM 给出的 anomaly_check
// 降级为 summary_search.
//
// ★ 为什么抽成独立函数 (2026-10-26):
//
//	ParseWithLLM 依赖真实 LLM (p.llmClient 是具体类型 *llm.Client, 无法打桩),
//	导致该降级无法单元测试. 抽成纯判断函数后可穷举边界, 保证:
//	  1) 真异常查询 (含 "异常"/"可疑"/"陌生人" 等) 绝不被降级
//	  2) 非 anomaly_check 的意图绝不被触碰
//	  3) 必须三者同时成立才降级
//
// 判定条件 (全部满足才返回 true):
//
//	a) 当前 intent == "anomaly_check"
//	b) regex 不认为有异常语义 (isAnomalyQuery == false)
//	c) regex 认为是摘要型泛问句 (isSummaryQuery == true)
func (p *IntentParser) shouldDowngradeAnomalyToSummary(query string, intent *ParsedIntent) bool {
	if intent == nil || intent.Intent != "anomaly_check" {
		return false
	}
	if isAnomalyQuery(query) {
		return false
	}
	return isSummaryQuery(query, intent)
}

// extractJSON extracts the first JSON object from the given text, handling
// optional markdown code fences.
func extractJSON(text string) string {
	// 去除 markdown 代码块
	text = strings.TrimSpace(text)

	// 处理 ```json ... ``` 格式
	if strings.HasPrefix(text, "```json") {
		text = strings.TrimPrefix(text, "```json")
		text = strings.TrimPrefix(text, "```")
	} else if strings.HasPrefix(text, "```") {
		text = strings.TrimPrefix(text, "```")
	}

	// 找第一个 { 和最后一个 }
	start := strings.Index(text, "{")
	end := strings.LastIndex(text, "}")

	if start == -1 || end == -1 || end < start {
		return ""
	}

	return text[start : end+1]
}

// parseTimeRange parses a time range from the query.
//
// It supports explicit HH:MM-HH:MM ranges, hour-precision queries, day
// keywords (today/yesterday/the day before yesterday), morning/afternoon,
// "N hours/minutes ago", relative weekday expressions, and N days/weeks/
// months ago. The default fallback is the last 24 hours.
//
// The clock is read through {@link IntentParser.now} rather than `time.Now()`
// directly, so a reference run can pin it. A parser whose result depends on
// the wall clock cannot be compared against another implementation — the
// comparison would be a race, not a test.
func (p *IntentParser) parseTimeRange(query string) *TimeRange {
	now := p.now().In(localLoc)

	// 1. HH:MM-HH:MM 显式时段 (如 "今天15:30-17:00")
	if m := clockRangeRe.FindStringSubmatch(query); m != nil {
		// The pattern is `(今天|昨天|前天)?\s*(\d{1,2}):(\d{2})\s*[-到至~]\s*(\d{1,2}):(\d{2})`,
		// so the groups are 1=day, 2=start hour, 3=start minute, 4=end hour,
		// 5=end minute. Reading m[1] as the hour took the **day word** as the
		// hour when the query carried one, and the hour as the minute when it
		// did not — so `15:00-17:30` became 00:15:00–00:17:30.
		sh, _ := strconv.Atoi(m[2])
		sm, _ := strconv.Atoi(m[3])
		eh, _ := strconv.Atoi(m[4])
		em, _ := strconv.Atoi(m[5])

		// 判断是"今天"还是"昨天"/"前天"
		dayOffset := 0
		if strings.Contains(query, "昨天") {
			dayOffset = -1
		} else if strings.Contains(query, "前天") {
			dayOffset = -2
		}

		dayStart := startOfDay(now).Add(time.Duration(dayOffset) * 24 * time.Hour)
		return &TimeRange{
			Start: dayStart.Add(time.Duration(sh)*time.Hour + time.Duration(sm)*time.Minute).Unix(),
			End:   dayStart.Add(time.Duration(eh)*time.Hour + time.Duration(em)*time.Minute).Unix(),
		}
	}

	// 2. "今天15:30", "昨天14点" 精确时间
	if m := dateTimeRe.FindStringSubmatch(query); m != nil {
		hour, _ := strconv.Atoi(m[2])
		minute := 0
		if m[3] != "" {
			minute, _ = strconv.Atoi(m[3])
		}

		dayOffset := 0
		if strings.Contains(query, "昨天") {
			dayOffset = -1
		} else if strings.Contains(query, "前天") {
			dayOffset = -2
		}

		dayStart := startOfDay(now).Add(time.Duration(dayOffset) * 24 * time.Hour)
		start := dayStart.Add(time.Duration(hour)*time.Hour + time.Duration(minute)*time.Minute)
		// 结束时间: 往后 1 小时
		end := start.Add(time.Hour)
		return &TimeRange{Start: start.Unix(), End: end.Unix()}
	}

	// 3. 今天/昨天/前天 (整天)
	switch {
	case strings.Contains(query, "前天"):
		day := startOfDay(now).Add(-48 * time.Hour)
		return &TimeRange{Start: day.Unix(), End: day.Add(24 * time.Hour).Unix()}
	case strings.Contains(query, "昨天"):
		day := startOfDay(now).Add(-24 * time.Hour)
		return &TimeRange{Start: day.Unix(), End: day.Add(24 * time.Hour).Unix()}
	case strings.Contains(query, "今天"):
		day := startOfDay(now)
		return &TimeRange{Start: day.Unix(), End: now.Unix()}
	}

	// 4. 上午/下午 时段
	switch {
	case strings.Contains(query, "今天上午") || strings.Contains(query, "今天下午") ||
		strings.Contains(query, "昨天上午") || strings.Contains(query, "昨天下午") ||
		strings.Contains(query, "前天上午") || strings.Contains(query, "前天下午"):
		isMorning := strings.Contains(query, "上午")
		isYesterday := strings.Contains(query, "昨天")
		isDayBefore := strings.Contains(query, "前天")

		dayOffset := 0
		if isYesterday {
			dayOffset = -1
		} else if isDayBefore {
			dayOffset = -2
		}

		dayStart := startOfDay(now).Add(time.Duration(dayOffset) * 24 * time.Hour)
		if isMorning {
			return &TimeRange{
				Start: dayStart.Add(8 * time.Hour).Unix(),
				End:   dayStart.Add(12 * time.Hour).Unix(),
			}
		}
		// 下午
		return &TimeRange{
			Start: dayStart.Add(14 * time.Hour).Unix(),
			End:   dayStart.Add(18 * time.Hour).Unix(),
		}
	}

	// 5. 过去 N 小时 / 分钟 / 天 / 周 / 月 (含中文数字与"半")
	//
	//   统一由 relativeWindowRe 解析, 不再为 小时/分钟/半小时 各写一个分支.
	//   历史上这些分支是分散的, 导致:
	//     - "过去30分钟" 曾只认"最近30分钟"        (已修, 2026-10-23)
	//     - "一小时半" → 只吃到"一小时", "半" 残留进 cleaned_query
	//     - "一个半小时" → 完全不匹配, 静默落到 24h
	//   合并后 解析/剥离 共用同一表达式, 天然对称.
	//
	//   numFromToken 失败或窗口 <=0 时**不 return**, 继续尝试后面的分支,
	//   全部落空才走 defaultTime —— 避免"解析失败被静默当成 24 小时".
	if m := relativeWindowRe.FindStringSubmatch(query); m != nil {
		// m[1]=数量 m[2]=数量后的"半" m[3]=无数量时的"半" m[4]=单位 m[5]=单位后的"半"
		if secs, ok := relativeWindowSeconds(m[1], m[2], m[3], m[4], m[5]); ok {
			return &TimeRange{
				Start: now.Add(-time.Duration(secs) * time.Second).Unix(),
				End:   now.Unix(),
			}
		}
	}

	// ========== 增强时间解析 (优先级较低) ==========

	// 6. 星期相对: "上周五", "这周三"
	if m := weekdayRe.FindStringSubmatch(query); m != nil {
		weekday := parseWeekday(m[2])
		if weekday < 0 {
			goto defaultTime
		}

		weekOffset := 0
		if strings.Contains(query, "上上周") || strings.Contains(query, "上上") {
			weekOffset = -2
		} else if strings.Contains(query, "上周") {
			weekOffset = -1
		}
		// "这周" 不偏移

		targetDay := getWeekdayDate(now, weekday, weekOffset)
		return &TimeRange{
			Start: targetDay.Unix(),
			End:   targetDay.Add(24 * time.Hour).Unix(),
		}
	}

	// 7. 天/周/月 相对: "3天前", "2周前", "1月前"
	if m := relativeDayRe.FindStringSubmatch(query); m != nil {
		n, _ := strconv.Atoi(m[1])
		unit := m[2]

		var offset time.Duration
		switch unit {
		case "天", "日":
			offset = time.Duration(n) * 24 * time.Hour
		case "周":
			offset = time.Duration(n*7) * 24 * time.Hour
		case "月":
			offset = time.Duration(n*30) * 24 * time.Hour
		default:
			goto defaultTime
		}

		start := now.Add(-offset)
		return &TimeRange{
			Start: startOfDay(start).Unix(),
			End:   now.Unix(),
		}
	}

	// 8. 星期范围: "周一到周五"
	if m := weekdayRangeRe.FindStringSubmatch(query); m != nil {
		startWeekday := parseWeekday(m[1])
		endWeekday := parseWeekday(m[2])
		if startWeekday >= 0 && endWeekday >= 0 {
			// 计算本周的开始(周一)和结束(周日)
			thisWeekStart := getWeekdayDate(now, 0, 0) // 0 = Monday
			targetStart := thisWeekStart.Add(time.Duration(startWeekday) * 24 * time.Hour)
			targetEnd := thisWeekStart.Add(time.Duration(endWeekday+1) * 24 * time.Hour)
			return &TimeRange{
				Start: targetStart.Unix(),
				End:   targetEnd.Unix(),
			}
		}
	}

defaultTime:
	// 9. 默认: 最近 24 小时
	return &TimeRange{
		Start: now.Add(-24 * time.Hour).Unix(),
		End:   now.Unix(),
	}
}

// startOfDay returns the local-time 00:00:00 of the day containing t.
func startOfDay(t time.Time) time.Time {
	return time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, t.Location())
}

// weekdayMap 星期映射表 (time.Weekday 编号: Monday=0, Sunday=6)
var weekdayMap = map[string]int{
	"一": 0, "二": 1, "三": 2, "四": 3, "五": 4, "六": 5, "日": 6,
}

// parseWeekday converts a Chinese weekday character ("一".."日") to a
// time.Weekday-style integer (Monday=0 .. Sunday=6).
//
// It returns -1 for unknown input.
func parseWeekday(s string) int {
	if v, ok := weekdayMap[s]; ok {
		return v
	}
	return -1
}

// getWeekdayDate computes the date of the requested weekday relative to now.
//
// weekday is 0=Monday .. 6=Sunday;
// weekOffset is 0=this week, -1=last week, -2=two weeks ago.
func getWeekdayDate(now time.Time, weekday int, weekOffset int) time.Time {
	// 计算当前是星期几 (1=Monday .. 7=Sunday)
	//
	// ★ BUG FIX (2026-11-06, bug #weekday-off-by-one):
	//
	//	原实现用 `int(now.Weekday())`, 而 Go 的 time.Weekday 是
	//	**Sunday=0 .. Saturday=6**; 但本函数的 weekday 参数用的是
	//	**Monday=0 .. Sunday=6** (见 weekdayMap).
	//	两套编号混用 ⇒ currentWeekday 与 weekdayIdx 不同基准 ⇒
	//	**除周日外每个星期都差一天**.
	//
	//	实测 (2026-11-06 是周五):
	//	  "周三" → 原实现给出 2026-11-02 (周一), 正确应为 2026-11-04 (周三).
	//	  "周一" → 原实现给出 2026-10-26 (上周一), 正确应为 2026-11-02 (本周一).
	//
	//	该 bug 长期未被发现, 因为:
	//	  1. 没有任何测试覆盖 parseTimeRange 的星期分支;
	//	  2. 它只在 query **恰好含单个"一/二/三/四/五/六/日"** 时触发 ——
	//	     "一辆卡车"/"总结一下"/"一个高个子男人" 都含"一",
	//	     于是这些**与星期毫无关系**的查询被当成"本周一",
	//	     落到整天的错误窗口, 而不是默认的最近 24 小时.
	//
	//	修复: 统一到 **Monday=0 .. Sunday=6** 编号.
	currentWeekday := (int(now.Weekday()) + 6) % 7
	// 计算目标星期在本周的偏移
	weekdayIdx := weekday

	// 计算相差天数
	daysDiff := weekdayIdx - currentWeekday

	// 加上周偏移
	daysDiff += weekOffset * 7

	return startOfDay(now).Add(time.Duration(daysDiff) * 24 * time.Hour)
}

// 预编译正则 (避免重复 regexp.MustCompile)
var (
	// locationWordPattern 是**位置词**的正则源串 (单一事实源).
	//
	// ★ P0 FIX (2026-10-27, bug #location-words-misread-as-vehicle):
	//   原先该正则串只内联在 NewIntentParser 里, 而 isLocationWordNoise
	//   需要独立判断"某文本里有哪些位置词". 抽成包级常量后:
	//     - IntentParser.locationRe  (实例字段, 用于提取/遮蔽)
	//     - locationWordMatcher      (包级, 用于无实例场景的判定)
	//   共用**同一个**源串, 不会出现两处词表漂移的经典 bug.
	locationWordPattern = `(东门附近|西门附近|南门附近|北门附近|门口附近|门口|门前|门口外|东门|西门|南门|北门|大门|后门|前门|侧门|停车场|停车库|车库|地下停车场|地上停车场|马路边|马路边上|路边|道路|街道|马路|人行道|斑马线|路口|岔路口|天桥|地下通道|地下停车场入口|地下停车场出口|出口|入口|A出口|B出口|C出口|D出口|1号门|2号门|3号门|4号门|正门|边门|厂区|车间|仓库|办公楼|宿舍|食堂|大门岗|小门岗|桥洞|涵洞|隧道|岗亭|树下|树荫|草丛|角落|拐角|围墙|墙边|门厅|楼梯|电梯|走廊|过道|天桥上|天桥下|停车场内|停车位|地下车库|地上车库|车棚|车棚内|花坛|花园|广场|休息区|等候区|等候厅|接待厅|前台|大堂|营业厅|柜台|收银台|货架|货架旁|货架区|仓库内|仓库里|过道旁|通道内|走道|连廊)`

	// locationWordMatcher 供 isLocationWordNoise 等**无 IntentParser 实例**
	// 的场景复用同一份位置词表 (见上方 locationWordPattern 的说明).
	//
	// ★ P0 FIX (2026-10-27, bug #location-regex-short-before-long):
	//
	//	Go 的 regexp 交替是**最左优先**匹配, 不是最长匹配. 原先词表里短词
	//	排在长词前面, 导致 96 个位置词中有 **24 组**被短词抢先吃掉:
	//	    "地下停车场入口" → 只匹配到 "地下停车场"  (丢掉"入口")
	//	    "A出口"          → 只匹配到 "出口"
	//	    "地下车库"       → 只匹配到 "车库"
	//	    "大门岗"         → 只匹配到 "大门"
	//	    "马路边上"       → 只匹配到 "马路边"
	//	    "仓厍里"         → 只匹配到 "仓库"
	//	    ...
	//	实测影响: "地下停车场入口" 提取为 location="地下停车场",
	//	  随后 engine.locationToCameraIDs["地下停车场"] 查表失败 → 摄像头过滤静默失效,
	//	  退化为**全域时间窗搜索** (用户以为在查入口, 实际查了全天所有摄像头).
	//
	//	修复: 用 sortLongestFirst 在初始化时按**字符长度降序**重排交替项,
	//	  保证长词先被尝试. 这是正则特有的坑 —— 不能靠"把长词写前面"手工维护,
	//	  因为词表会继续增长 (96 个已经很难保证人工有序, 实测就有 24 组错).
	locationWordMatcher = regexp.MustCompile(buildLongestFirstPattern(locationWordPattern))

	// trajectoryRe 匹配跨摄像头轨迹句式的**成对结构**: "从X到Y" / "从X经过Y".
	//
	// ★ 引入原因 (2026-10-27, bug #cross-camera-single-char-keyword):
	//   原实现用裸单字 "从"/"到" 做 Contains 判定, "停车场"(含"到") /
	//   "到货区" 全被误判成跨摄像头. 本正则要求完整的 "从...到..." 结构,
	//   且由 hasTrajectoryPattern 进一步校验两端是否为真实位置词
	//   (排除 "从早上到中午" 这类时间表达).
	trajectoryRe = regexp.MustCompile(`从([^,，。？?\s]{1,8}?)\s*(?:到|至|经过|走向)([^,，。？?\s]{1,8})`)

	clockRangeRe = regexp.MustCompile(`(今天|昨天|前天)?\s*(\d{1,2}):(\d{2})\s*[-到至~]\s*(\d{1,2}):(\d{2})`)
	dateTimeRe   = regexp.MustCompile(`(今天|昨天|前天)\s*(\d{1,2})\s*[时点:]?\s*(\d{0,2})\s*分?`)

	// ★ P0 FIX (2026-10-26, bug #cn-numeral-time-window-silently-24h):
	//   时间窗口正则原本只接受**阿拉伯数字** `\d+`, 中文数字完全匹配不上:
	//     "过去一小时发生什么事情" → 不匹配 → 落到 defaultTime(24h)
	//   实测 (修复前): "过去一小时..." span=86400s(24h), "过去1小时..." span=3600s(1h)
	//   即用户说的"一小时"被静默放大 24 倍, 且无任何日志 —— 属静默错误.
	//
	//   结构: 前缀(过去|最近|近) + [数值][半][单位][半]
	//     - 数值: 阿拉伯数字 或 中文数字 (一/两/十二/二十三), 可缺省 ("半小时")
	//     - "半" 允许出现在单位**前后**: "半小时" / "一小时半" / "一个半小时"
	//     - 允许中间的 "个": "一个小时" / "一个半小时"
	//
	//   ⚠️ 单一真值源: 本表达式同时用于
	//     (a) parseTimeRange 解析时间窗   (b) buildCleanedQuery 剥离时间词
	//   两处若各写一份, 会出现"解析识别了但没剥离干净" (残片进 SQL LIKE → 0 结果)
	//   或反之 (剥离了但没解析 → 变成 24h) 的不对称, 这正是本 bug 的历史成因.
	//
	//   ⚠️ 数量/"半" **不可同时缺省** (曾犯错): 二者都可选时, 裸单位 "周" 也能匹配,
	//     "最近周二发生了什么" 会先剥掉 "最近周" 只剩 "二" → 星期语义被破坏且留残片.
	//     故用 `数量[个][半]?  |  半` 二选一, 保证至少有一个数量词.
	//
	//   捕获组: 1=数量 2=数量后的"半" 3=无数量时的"半" 4=单位 5=单位后的"半"
	relativeWindowExpr = `(?:过去|最近|近)\s*(?:(\d+|[零一二两三四五六七八九十]+)\s*个?\s*(?:(半)\s*个?\s*)?|(半)\s*个?\s*)(小时|钟头|分钟|秒|秒钟|天|日|周|星期|月)\s*(半)?`
	relativeWindowRe   = regexp.MustCompile(relativeWindowExpr)

	// 增强时间表达式正则 (新增)
	// ★ BUG FIX (2026-11-06, bug #weekday-off-by-one, 续):
	//
	//	weekdayRe 原为 `(上周|这周|上上周|上上)?([一二三四五六日])` — **无锚点**,
	//	于是任何含"一/二/三/四/五/六/日"的 query 都会命中, 哪怕它与星期毫无关系:
	//	    "一辆卡车"                     → 命中"一" → 被当作"本周一"
	//	    "总结一下"                     → 命中"一" → 同上
	//	    "找一个穿红衣服的高个子男人"   → 命中"一" → 同上
	//	    "三台设备"                     → 命中"三" → 被当作"本周三"
	//
	//	后果: 这些 query 落到**整天**的错误窗口, 而不是默认的最近 24 小时.
	//	用户问"一辆卡车"却拿到的是某一整天的记录 —— 且**无任何日志提示**.
	//
	//	修复: 要求星期词**前面**有"周"字 (或明确的星期前缀), 即匹配
	//	      "周三" / "星期五" / "上周五" / "这周三" / "上上周日".
	//	      单独一个"一/二/三…"不再算星期.
	weekdayRe      = regexp.MustCompile(`(?:(上周|这周|上上周|上上)\s*)?(?:周|星期|礼拜)\s*([一二三四五六日])`) // 上周五/这周三/周三
	relativeDayRe  = regexp.MustCompile(`(\d+)\s*(天|日|周|月)前`)                                    // 3天前/1周前
	weekdayRangeRe = regexp.MustCompile(`(周一|周二|周三|周四|周五|周六|周日)(?:到|-|至)(周一|周二|周三|周四|周五|周六|周日)`) // 周一到周五
	monthRe        = regexp.MustCompile(`(上个月|这个月|本月|上月|本月)`)                                    // 上个月/这个月
)

// relativeWindowSeconds 把 relativeWindowRe 的捕获组换算成窗口长度 (秒).
//
// 入参对应正则的 5 个捕获组:
//
//	numTok(1) / halfAfterNum(2) / halfOnly(3) / unit(4) / halfAfterUnit(5)
//
// 返回 ok=false 表示该表达无法解析成有效窗口 (>0), 调用方应继续尝试其它分支,
// **不要**静默落到 24h 默认值 —— 静默兜底正是本 bug 的本质.
func relativeWindowSeconds(numTok, halfAfterNum, halfOnly, unit, halfAfterUnit string) (int64, bool) {
	var value float64 // 以"单位"为基准的数量, 支持 0.5

	if numTok != "" {
		n, ok := numFromToken(numTok)
		if !ok {
			return 0, false
		}
		value = float64(n)
	}
	// "半" 的三种位置均算 0.5:
	//   半小时 (halfOnly) / 一个半小时 (halfAfterNum) / 一小时半 (halfAfterUnit)
	if halfAfterNum != "" || halfOnly != "" || halfAfterUnit != "" {
		value += 0.5
	}
	if value <= 0 {
		return 0, false
	}

	var unitSeconds float64
	switch unit {
	case "秒", "秒钟":
		unitSeconds = 1
	case "分钟":
		unitSeconds = 60
	case "小时", "钟头":
		unitSeconds = 3600
	case "天", "日":
		unitSeconds = 86400
	case "周", "星期":
		unitSeconds = 7 * 86400
	case "月":
		unitSeconds = 30 * 86400
	default:
		return 0, false
	}

	secs := int64(value * unitSeconds)
	if secs <= 0 {
		return 0, false
	}
	return secs, true
}

// cnDigits 中文数字字符 → 数值.
var cnDigits = map[rune]int{
	'零': 0, '一': 1, '二': 2, '两': 2, '三': 3, '四': 4,
	'五': 5, '六': 6, '七': 7, '八': 8, '九': 9,
}

// numFromToken 把正则捕获到的数值 token 归一化为整数.
//
// 接受两种形态:
//  1. 阿拉伯数字: "1" / "30"
//  2. 中文数字:   "一" / "两" / "十" / "十二" / "二十三"
//
// 返回 ok=false 表示无法解析 (调用方应视为"未给出时间窗口"并继续走其它分支),
// 而不是静默当成 0 或跳到 defaultTime —— 静默兜底正是本函数要修的问题本身.
func numFromToken(tok string) (int, bool) {
	if tok == "" {
		return 0, false
	}
	// 优先按阿拉伯数字解析
	if n, err := strconv.Atoi(tok); err == nil {
		return n, n > 0
	}

	runes := []rune(tok)

	// "十" 单独出现 = 10. 必须在单字符快速路径**之前**处理,
	// 否则会被当作"未知个位数"直接返回 false ("近十小时" 会静默落到 24h).
	if len(runes) == 1 && runes[0] == '十' {
		return 10, true
	}

	// 纯个位数: 一~九
	if len(runes) == 1 {
		if d, ok := cnDigits[runes[0]]; ok {
			return d, d > 0
		}
		return 0, false
	}

	// 含"十"的组合: 十 / 十一 / 二十 / 二十三
	tenIdx := -1
	for i, r := range runes {
		if r == '十' {
			tenIdx = i
			break
		}
	}
	if tenIdx < 0 {
		return 0, false
	}

	// "十" 前的数字是十位 (缺省为 1: "十二" = 12)
	tens := 1
	if tenIdx > 0 {
		d, ok := cnDigits[runes[tenIdx-1]]
		if !ok {
			return 0, false
		}
		tens = d
	}
	// "十" 后的数字是个位 (可缺省: "二十" = 20)
	ones := 0
	if tenIdx+1 < len(runes) {
		d, ok := cnDigits[runes[tenIdx+1]]
		if !ok {
			return 0, false
		}
		ones = d
	}
	total := tens*10 + ones
	return total, total > 0
}
