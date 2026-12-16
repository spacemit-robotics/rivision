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
	"strconv"
	"strings"
	"time"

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
	colorRe     *regexp.Regexp
	vehicleRe   *regexp.Regexp
	locationRe  *regexp.Regexp
	timeRe      *regexp.Regexp
	llmClient   *llm.Client // optional LLM client for enhanced parsing

	// ★ P0 FIX (2026-10-10, refactor #intent-prompt-externalize):
	//   解析 prompt 从 config/prompts/intent_<industry>.json 加载, 支持热加载.
	//   如果 promptManager == nil, 退回硬编码 fallback prompt (行为不变).
	promptManager *PromptManager

	// industry 是当前请求的行业 ID (P1 FIX 2026-10-10, multi-industry-intent).
	//   通过 SetIndustry() 临时设置, ParseWithLLM 优先用它选 intent_prompt sub-section.
	//   为空时用 DefaultIndustry ("security").
	industry string

	// 预编译的 VehicleType → COCO 类名映射
	vehicleToClassMap map[string]string
}

// NewIntentParser creates an IntentParser.
// If llmClient is nil, regex-only parsing is used; otherwise LLM enhancement
// is attempted first with fallback to regex rules.
func NewIntentParser(llmClient *llm.Client) *IntentParser {
	// 预编译时间词正则
	timePatterns := []string{
		`今天`, `昨天`, `前天`, `现在`, `刚才`,
		`\d+小时前`, `\d+分钟前`, `\d+天前`,
		`过去\s*\d+\s*小时`, `最近\s*\d+\s*分钟`,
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
		"摩托": "motorcycle", "摩托车": "motorcycle",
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
		"sheep": "sheep",
		"airplane": "airplane", "train": "train",
		"boat": "boat",
		"traffic light": "traffic light",
		"fire hydrant": "fire hydrant", "stop sign": "stop sign",
	}

	return &IntentParser{
		colorRe:           regexp.MustCompile(`(黑色|白色|红色|蓝色|灰色|黄色|绿色|银色|金色|黑|白|红|蓝|灰|黄|绿|银|金)`),
		// P0 FIX (2026-09-02): 必须包含完整的 COCO 英文类名 (bicycle/motorcycle/bus/person)
		// 长词必须放在短词前面，否则短词会优先匹配（如 "bike" 在 "bicycle" 之前匹配）
		// 历史问题: regex 没有 bicycle/person → "bicycle" / "person" 查询无法被识别为 vehicle 类型，
		//          只能依赖 LLM，导致 LLM 把 "car" 误配成 "bicycle"
		// 包含的 COCO 类: bicycle, motorcycle, bus, truck, person, car, dog, cat, bird, horse, cow, sheep
		vehicleRe: regexp.MustCompile(`(法拉利|特斯拉|比亚迪|蔚来|小鹏|宝马|奔驰|奥迪|大众|丰田|本田|日产|现代|兰博基尼|保时捷|玛莎拉蒂|五菱宏光|公交车|大巴|校车|中巴|渣土车|大货车|厢式货车|三轮车|面包车|越野车|SUV|MPV|商务车|共享单车|山地车|公路车|变速车|自行车|摩托车|电瓶车|电摩|电动车|卡车|货车|汽车|轿车|特斯拉|比亚迪|蔚来|小鹏|大巴|摩托|车|bicycle|motorcycle|person|truck|bus|dog|cat|bird|horse|cow|sheep|car|bike|train|airplane|boat|人|人员|行人|狗|猫|鸟|马|牛|船|火车)`),
		locationRe: regexp.MustCompile(`(东门附近|西门附近|南门附近|北门附近|东门|西门|南门|北门|大门|后门|前门|侧门|停车场|停车库|车库|地下停车场|地上停车场|马路边|马路边上|路边|道路|街道|马路|人行道|斑马线|路口|岔路口|天桥|地下通道|地下停车场入口|地下停车场出口|出口|入口|A出口|B出口|C出口|D出口|1号门|2号门|3号门|4号门|正门|边门|厂区|车间|仓库|办公楼|宿舍|食堂|大门岗|小门岗|桥洞|涵洞|隧道|岗亭|树下|树荫|草丛|角落|拐角|围墙|墙边|门厅|楼梯|电梯|走廊|过道|天桥上|天桥下|停车场内|停车位|地下车库|地上车库|车棚|车棚内|花坛|花园|广场|休息区|等候区|等候厅|接待厅|前台|大堂|营业厅|柜台|收银台|货架|货架旁|货架区|仓库内|仓库里|过道旁|通道内|走道|连廊)`),
		timeRe:            combinedTimeRe,
		llmClient:        llmClient,
		vehicleToClassMap: vehicleToClass,
	}
}

// SetPromptManager injects the prompt manager for externalized intent prompt.
//
// 用途: 把 IntentParser 与 PromptManager 关联, 让 ParseWithLLM 从
//       config/prompts/intent_<industry>.json 加载 prompt (支持 fsnotify 热加载).
//       行为兼容: 如果 pm == nil, ParseWithLLM 自动回退到硬编码 fallback prompt.
func (p *IntentParser) SetPromptManager(pm *PromptManager) {
	p.promptManager = pm
}

// SetIndustry 临时设置当前请求的行业 ID.
//
// 用途: Engine.Search 在调用 IntentParser.Parse 前用 req.Industry 设置,
//       ParseWithLLM 会用这个 industry 选 config/prompts/<industry>.json 的
//       intent_prompt sub-section. 解析后会自动 reset 为空 (并发安全由调用方保证).
//
// 行业 ID: security | manufacturing | retail | agriculture | healthcare
func (p *IntentParser) SetIndustry(industry string) {
	p.industry = industry
}

// Parse extracts a ParsedIntent from the user query.
//
// When an LLM client is configured, LLM-enhanced parsing is used first; on
// failure the function falls back to regex-based parsing.
//
// 修复 (2026-09-03): 加 5s 超时, 避免 llama-server 卡死导致搜索请求永久阻塞.
// 失败自动 fallback 到 regex 路径 (已有).
//
// P0 FIX (2026-10-10, bug #complex-entity-llm-parse-timeout):
//   原问题: complex_entity_query 走 LLM 解析, 单次调用 2-4s, 但 llama-server
//           在并发请求下可能慢到 5-8s, 导致 ParseWithLLM 5s 超时失败 → fallback regex
//           → cleaned_query 退化为 "人" → 0 结果 → complex_entity_query 的多实体过滤
//           实际跑了但 candidates=[], 用户看到 0 结果.
//   修复: 5s → 15s, 失败仍 fallback regex (行为兼容).
func (p *IntentParser) Parse(query string) *ParsedIntent {
	if p.llmClient != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		result, err := p.ParseWithLLM(ctx, query)
		if err == nil && result != nil {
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
	if match := p.colorRe.FindString(q); match != "" {
		intent.Color = match
		intent.Metadata["color"] = match
	}

	// 车辆类型 + ObjectTypes 推导
	if match := p.vehicleRe.FindString(q); match != "" {
		intent.VehicleType = match
		intent.Metadata["vehicle_type"] = match
		// P0 Fix: 从 VehicleType 推导 ObjectTypes (COCO 类名)
		if className := p.vehicleToClassMap[match]; className != "" {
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
		intent.CleanedQuery = extractComplexEntityKeyTokens(q)
	}

	return intent
}

// buildCleanedQuery 从原始查询中移除时间/地点/颜色等噪声词，生成清理后的语义查询
//
// P0 Fix (2026-10-09, bug #search-text-weak):
//   原问题: "有车经过" → 移除"车"(被vehicleRe提取) → "有经过" → 空语义 → SQLite 0 结果
//   修复策略:
//     1. 保留颜色词 — 用于 SQLite LIKE 匹配 alarm vlm_description ("黑色宝马从东门驶入")
//     2. 移除vehicleRe已提取的词，避免重复噪音
//     3. 移除语气词/量词/行为词，保留核心语义词
//     4. 显式提取 VehicleType 追加回 cleaned query
//   例: "今天下午东门有辆黑色宝马经过" → "黑色 宝马"
//       "有特斯拉出现" → "特斯拉"
//       "门口有人闯入" → "人 闯入"
func (p *IntentParser) buildCleanedQuery(q string, intent *ParsedIntent) string {
	cleaned := q

	// 1. 移除时间词
	timePatterns := []string{
		`今天`, `昨天`, `前天`, `现在`, `刚才`,
		`\d+小时前`, `\d+分钟前`, `最近\s*\d+\s*分钟`,
		`过去\s*\d+\s*小时`, `\d+天前`,
		`上午`, `下午`, `早上`, `晚上`, `中午`, `时`,
	}
	for _, pat := range timePatterns {
		cleaned = regexp.MustCompile(pat).ReplaceAllString(cleaned, " ")
	}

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
	noisePatterns := []string {
		`有没有`, `查找`, `搜索`, `找`, `看看`,
		`附近`, `周围`,
		`辆`, `台`, `部`, `个`, `次`, `趟`,
		`有`, `没有`, `没`,
		`经过`, `出现`, `出现`, `看到`, `发现`, `检测`,
		`看到`, `看见`,
		`闯入`, `翻越`, `翻墙`, `爬墙`,
		`驶入`, `驶出`, `进入`, `出去`, `出来`,
		`在`, `的`, `了`, `着`, `过`,
		`一下`, `看看`, `瞧瞧`, `找找`,
	}
	for _, pat := range noisePatterns {
		cleaned = regexp.MustCompile(pat).ReplaceAllString(cleaned, " ")
	}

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

// classifyIntent 根据查询内容和提取的参数确定意图类型.
//
// 优先级: 异常检查 > 摘要查询 > 否定查询 > 聚合查询 > 元查询 >
//         跨摄像头 > 行为分析 > 车辆搜索 > 颜色搜索 > 告警搜索 > 默认
//
// P0 FIX (2026-09-02): 异常检查优先于摘要查询，避免误判。
// P0 FIX (2026-09-03): 摘要查询关键词表已补齐"事情发生"等口语化表达,
//   "今天有什么事情发生" 现在能正确归类为 summary_search。
func classifyIntent(query string, intent *ParsedIntent) string {
	// ★ P0 FIX (2026-09-02): 优先级修正
	// Bug: "今天有哪些异常事件" 被归为 summary_search, 因为 isSummaryQuery 优先级最高
	// 修正: isAnomalyQuery 优先检测 "异常/可疑" 关键词, 早于 isSummaryQuery
	// 原因: "有什么异常" 类查询有明确语义(检查异常), 不应降级为摘要
	if isAnomalyQuery(query) {
		return "anomaly_check"
	}
	if isSummaryQuery(query) {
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
	crossCamKeywords := []string{"从", "到", "经过", "哪些画面", "所有摄像头",
		"出现在", "出现过", "追踪", "轨迹", "跨摄像头"}
	hasCrossCamKw := false
	for _, kw := range crossCamKeywords {
		if strings.Contains(query, kw) {
			hasCrossCamKw = true
			break
		}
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
	return "general_search"
}

// isSummaryQuery 检测是否属于"今天发生了什么 / 视频摘要"类查询
//
// 典型 query: "今天发生了什么", "今天有什么事", "昨天有什么情况", "有什么异常",
// "今天有什么活动", "昨天都发生了什么", "今天有什么事情发生".
//
// 不包含具体目标 (color/vehicle_type) 也不包含具体 location,
// 仅询问某时间段内发生的所有事件 -> 摘要意图.
func isSummaryQuery(q string) bool {
	// ★ P0 FIX (2026-09-03): 补齐用户口语化表达
	// Bug: "今天有什么事情发生" 不在关键词表中 → 降级为 general_search → 0 结果
	// 修复: 加入 "事情发生"、"情况发生"、"发生过什么"、"事件" 等开放式事件询问词
	summaryKeywords := []string{
		"发生了什么", "发生了什么事", "有什么情况", "有什么活动",
		"有什么事", "都有些什么", "有什么事情", "有什么动静",
		"情况如何", "情况怎样",
		// ★ P0 FIX (2026-09-03): 补齐"事情发生"等常见口语表述
		"事情发生", "事情发生了", "情况发生", "发生过什么",
		"什么事件", "有什么事件", "事件发生", "发生了什么事件",
	}
	for _, kw := range summaryKeywords {
		if strings.Contains(q, kw) {
			return true
		}
	}
	return false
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
//   原问题: 用户查询 "一名身穿白色衣服的女士和一名身穿红色衣服的男子，在机场候机楼内，
//           一名穿黑色衣服，手拿行李箱，向出口走去" → 当前 pipeline 只能匹配
//           description 中的 token，无法理解"多实体-多属性-多动作"组合语义.
//   修复: isComplexEntityQuery 检测这类查询, 标记为 complex_entity_query,
//         由 Hub 端 LLMSemanticFilter 用 LLM 对每个候选帧做多条件评分.
//   触发条件 (同时满足):
//     1. 至少 2 个不同颜色词 (白色+红色+黑色+...)
//     2. 至少 2 个不同实体词 (女士/男子/人/孩子/老人/车/...)
//     3. 至少 1 个动作/状态词 (走/拿/坐/跑/打电话/...)
//   例: "白色衣服的女士 + 红色衣服的男子 + 穿黑色 + 手拿行李箱 + 向出口走去"
type EntityAttribute struct {
	Type   string   `json:"type"`   // "person" | "car" | ...
	Color  string   `json:"color"`  // "白色" | "红色" | ...
	Action string   `json:"action"` // "走向出口" | "手拿行李箱" | ...
	Clues  []string `json:"clues"`  // 其它辅助线索 ("女士" | "男子" | ...)
}

// isComplexEntityQuery 检测"多实体多属性组合"查询.
//
// P0 FIX (2026-10-10): 当 query 同时含 ≥2 个不同颜色 + ≥2 个不同实体词 +
//                      ≥1 个动作/状态词, 视为复杂多实体查询.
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
//   → "白色 红色 机场 行李箱"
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
//   → ["白色衣服的女士", "红色衣服的男子在机场", "黑衣拿行李箱走向出口"]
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

输入: "%s"
输出:`

// ParseWithLLM uses the configured LLM to perform richer intent extraction
// for complex queries.
//
// If no LLM client is configured it falls back to Parse.
func (p *IntentParser) ParseWithLLM(ctx context.Context, query string) (*ParsedIntent, error) {
	if p.llmClient == nil {
		return p.Parse(query), nil
	}

	// ★ P0 FIX (2026-10-10, refactor #intent-prompt-externalize):
	//   解析 prompt 从 Go 字符串字面量搬到 config/prompts/intent_<industry>.json,
	//   复用 PromptManager 的热加载能力, 改 prompt 不再需要重编 hub_app.
	//
	// 优先级:
	//   1. promptManager.GetIntentPrompt(industry, query)  — 配置化, 支持热加载
	//   2. 硬编码 fallbackFewShotPrompt                       — 兜底, 行为兼容
	var llmSystemPrompt string
	if p.promptManager != nil {
		industry := p.industry
		if industry == "" {
			industry = DefaultIndustry // 默认 security
		}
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
		TimeStart       int64    `json:"time_start"`
		TimeEnd         int64    `json:"time_end"`
		Location        string   `json:"location"`
		Color           string   `json:"color"`
		VehicleType     string   `json:"vehicle_type"`
		ObjectTypes     []string `json:"object_types"`
		Activity        string   `json:"activity"`
		Intent          string   `json:"intent"`
		CleanedQuery   string   `json:"cleaned_query"`
		Confidence      float64  `json:"confidence"`
		SpatialContext  string   `json:"spatial_context"`
		FromLocation   string   `json:"from_location"`  // 跨摄像头起始点
		ToLocation      string   `json:"to_location"`    // 跨摄像头目标点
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
			Query:        query,
			Color:       llmResult.Color,
			VehicleType: llmResult.VehicleType,
			ObjectTypes: llmResult.ObjectTypes,
			Metadata:    make(map[string]interface{}),
		})
	}
	intent := &ParsedIntent{
		Query:        query,
		Intent:       intentName,
		CleanedQuery: llmResult.CleanedQuery,
		Confidence:    llmResult.Confidence,
		Color:         llmResult.Color,
		VehicleType:   llmResult.VehicleType,
		ObjectTypes:   llmResult.ObjectTypes,
		Activity:      llmResult.Activity,
		SpatialContext: llmResult.SpatialContext,
		Metadata: map[string]interface{}{
			"llm_enhanced": true,
			"confidence":   llmResult.Confidence,
			"from_location": llmResult.FromLocation,
			"to_location":  llmResult.ToLocation,
		},
	}

	// ObjectTypes fallback: LLM 返回空数组但 regex 找到 VehicleType 时补充
	if (intent.ObjectTypes == nil || len(intent.ObjectTypes) == 0) && intent.VehicleType != "" {
		if className := p.vehicleToClassMap[intent.VehicleType]; className != "" {
			intent.ObjectTypes = []string{className}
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
	//     1. LLM 返回了有效 intent (非空) → 信任 LLM, 不再 classifyIntent 覆盖
	//     2. LLM 返回 intent="" → 走 classifyIntent fallback (regex 接管)
	//   行为兼容: LLM 空 intent 时与原行为一致.
	if intentName == "" {
		intentName = classifyIntent(query, intent)
	}
	intent.Intent = intentName

	return intent, nil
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
func (p *IntentParser) parseTimeRange(query string) *TimeRange {
	now := time.Now().In(localLoc)

	// 1. HH:MM-HH:MM 显式时段 (如 "今天15:30-17:00")
	if m := clockRangeRe.FindStringSubmatch(query); m != nil {
		sh, _ := strconv.Atoi(m[1])
		sm, _ := strconv.Atoi(m[2])
		eh, _ := strconv.Atoi(m[3])
		em, _ := strconv.Atoi(m[4])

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

	// 5. 过去 N 小时 / 分钟
	if m := hoursAgoRe.FindStringSubmatch(query); m != nil {
		hours, _ := strconv.Atoi(m[1])
		if hours > 0 {
			return &TimeRange{
				Start: now.Add(-time.Duration(hours) * time.Hour).Unix(),
				End:   now.Unix(),
			}
		}
	}
	if m := minutesAgoRe.FindStringSubmatch(query); m != nil {
		minutes, _ := strconv.Atoi(m[1])
		if minutes > 0 {
			return &TimeRange{
				Start: now.Add(-time.Duration(minutes) * time.Minute).Unix(),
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
	// 计算当前是星期几 (0=Monday)
	currentWeekday := int(now.Weekday())
	if currentWeekday == 0 {
		currentWeekday = 7 // 将 Sunday 从 0 转为 7，方便计算
	}

	// 计算目标星期在本周的偏移
	weekdayIdx := weekday
	if weekdayIdx == 6 { // Sunday
		weekdayIdx = 7
	}

	// 计算相差天数
	daysDiff := weekdayIdx - currentWeekday

	// 加上周偏移
	daysDiff += weekOffset * 7

	return startOfDay(now).Add(time.Duration(daysDiff) * 24 * time.Hour)
}

// 预编译正则 (避免重复 regexp.MustCompile)
var (
	clockRangeRe   = regexp.MustCompile(`(今天|昨天|前天)?\s*(\d{1,2}):(\d{2})\s*[-到至~]\s*(\d{1,2}):(\d{2})`)
	dateTimeRe     = regexp.MustCompile(`(今天|昨天|前天)\s*(\d{1,2})\s*[时点:]?\s*(\d{0,2})\s*分?`)
	hoursAgoRe     = regexp.MustCompile(`过去\s*(\d+)\s*小时`)
	minutesAgoRe   = regexp.MustCompile(`最近\s*(\d+)\s*分钟`)

	// 增强时间表达式正则 (新增)
	weekdayRe      = regexp.MustCompile(`(上周|这周|上上周|上上)?([一二三四五六日])`)          // 上周五/这周三
	relativeDayRe  = regexp.MustCompile(`(\d+)\s*(天|日|周|月)前`)                                                          // 3天前/1周前
	weekdayRangeRe = regexp.MustCompile(`(周一|周二|周三|周四|周五|周六|周日)(?:到|-|至)(周一|周二|周三|周四|周五|周六|周日)`) // 周一到周五
	monthRe        = regexp.MustCompile(`(上个月|这个月|本月|上月|本月)`)                                                          // 上个月/这个月
)
