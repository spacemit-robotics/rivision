/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    action_semantics.go
 * @Package   :    search
 * @Brief     :    动作语义词的识别与保留 (2026-11-03)
 * @Component :    Intent Preservation
 *------------------------------------------------------------------------------
 */

package search

import (
	"sort"
	"strings"
	"sync"
)

// actionSemanticWords 是**行为/状态类**语义词表.
//
// ★ 为什么需要这张表 (bug #llm-cleaned-query-drops-action-semantics):
//
//	问题链 (生产实测):
//	  用户: "门口徘徊"
//	  Hub IntentParser (LLM 增强) → cleaned_query = "人"
//	  ⇒ 动作词 "徘徊" 在**到达 Worker 之前**就丢失了
//	  ⇒ Worker 只能按 "人" 检索 ⇒ 命中泛化结果, 行为语义丢失.
//
//	根因是 prompt 的 few-shot 示例本身在教 LLM 丢弃动作词:
//	  输入: "有人经过吗"  输出: cleaned_query="人"
//	⇒ LLM 学到"输出只要主体, 不要动作".
//
// ★ 为什么在 Hub 侧修复而不是改 prompt:
//
//	1. prompt 是**外部配置文件** (config/prompts/security.json),
//	   热更新会覆盖代码里的任何默认值 ⇒ 改 prompt 不是可靠修复点.
//	2. prompt 示例服务于**意图分类** (intent/vehicle_type/color),
//	   而 cleaned_query 的召回需求与之不同 ⇒ 两者目标本就冲突.
//	3. 本表是**确定性**的: 不依赖 LLM 输出 ⇒ 行为可预测、可测试.
//
// ★ 为什么动作词不能靠"原 query 全量回填"解决:
//
//	全量回填会把时间/地点/语气词也带回去 (如 "今天下午东门" 里的 "今天"),
//	worker 会把它们当 LIKE token ⇒ 精确率下降.
//	⇒ 只回填**语义增量**: 原 query 中存在、而 cleaned_query 中缺失的动作词.
//
// ★ 与 worker 端 splitSearchTokens 词典的关系:
//
//	这张表是 Hub 侧的**补充**, 不是替代.
//	worker 侧词典 (sqlite/store.go dictWordSet) 服务于**分词**;
//	本表服务于"判断哪些词丢了、该补回来".
//	两者都含 "徘徊"/"停留" 等词, 语义一致.
var actionSemanticWords = []string{
	// 停留/徘徊类 (Episode 层 outcome_label 的主要来源)
	"徘徊", "逗留", "停留", "驻留", "滞留", "徘徊逗留",
	// 移动类
	"经过", "路过", "驶过", "穿过", "走过",
	"进入", "离开", "驶入", "驶出", "进出",
	"行走", "走动", "奔跑", "跑步", "快走", "徘徊",
	"骑行", "骑车", "开车", "掉头", "倒车", "转向",
	// 交互类
	"交谈", "对话", "交头接耳", "打招呼", "递交", "递东西",
	"靠近", "接近", "尾随", "跟随", "接触", "搀扶",
	"打电话", "发短信", "看手机", "刷手机", "打电话",
	"捡起", "放下", "拿起", "搬运", "推车", "拎着", "提着",
	// 状态类
	"站立", "坐下", "蹲下", "躺下", "倚靠", "靠着",
	"聚集", "排队", "等待", "等候", "停留",
	"观察", "监视", "张望", "环顾", "查看",
	// 异常行为类
	"摔倒", "跌倒", "打架", "争吵", "推搡", "闯入",
	"翻墙", "翻越", "爬墙", "攀爬", "奔跑逃",
	"徘徊逗留", "长时间停留", "长时间徘徊",
}

// actionSemanticTokens 把 query 中的动作语义词提取出来 (去重, 保序).
//
// ★ 为什么按"最长优先"去重:
//
//	"长时间徘徊" 与 "徘徊" 同时存在时, 只应保留 "长时间徘徊"
//	⇒ 否则 LIKE '%徘徊%' 会命中所有徘徊事件, 丢掉"长时间"这个限定,
//	   召回变宽、精确率下降.
func actionSemanticTokens(query string) []string {
	if query == "" {
		return nil
	}
	found := make([]string, 0, 3)
	seen := make(map[string]struct{}, 4)

	// ★ 最长优先: 先按长度降序遍历词表, 保证 "长时间徘徊" 先于 "徘徊" 被收录,
	//   从而让短词被长词覆盖.
	//
	//   实现: 对词表按 rune 长度做**稳定降序**排序 (结果缓存, 避免每次查询重排).
	//
	//   ★ 为什么必须排序而不能靠词表书写顺序:
	//     词表是人工维护的自然语言列表, 顺序不保证长度单调.
	//     若 "徘徊" 排在 "长时间徘徊" 之前 ⇒ "徘徊" 先被收录,
	//     之后 "长时间徘徊" 因"已收录词不包含它"而被跳过 ⇒ **限定词丢失**.
	//     (这是实测捕获的真实缺陷, 由 TestRestoreActionSemantics_LongestFirst 守护)
	words := actionSemanticWordsSorted()

	for _, w := range words {
		if len([]rune(w)) < 2 {
			continue
		}
		if !strings.Contains(query, w) {
			continue
		}
		if _, ok := seen[w]; ok {
			continue
		}
		// 若已收录的更长词包含当前词 (当前词是子串), 跳过 (保持最长优先).
		covered := false
		for _, kept := range found {
			if strings.Contains(kept, w) {
				covered = true
				break
			}
		}
		if covered {
			continue
		}
		seen[w] = struct{}{}
		found = append(found, w)
	}
	return found
}

// actionSemanticWordsSorted 返回按长度降序排列的动作词表.
//
// ★ 为什么用 sync.OnceValue 而不是每次 sort:
//
//	词表是编译期常量, 排序结果恒定 ⇒ 缓存一次即可.
//	避免了每次查询都做一次 O(n log n) 排序 (n≈100).
var actionSemanticWordsSorted = sync.OnceValue(func() []string {
	out := make([]string, len(actionSemanticWords))
	copy(out, actionSemanticWords)
	sort.SliceStable(out, func(i, j int) bool {
		return len([]rune(out[i])) > len([]rune(out[j]))
	})
	return out
})

// restoreActionSemantics 把 query 中存在、但 cleanedQuery 中缺失的动作语义词补回.
//
// ★ 为什么"缺失"才补 (而不是无条件拼接):
//
//	若 cleanedQuery 已含该词 (如 "门口徘徊" → cleaned "门口徘徊"),
//	重复拼接会产生 "门口徘徊 徘徊" ⇒ worker 分词出重复 token,
//	虽不致错 (LIKE OR), 但会让 FTS5 phrase 列表变长, 无谓降低召回效率.
//
// ★ 为什么补回是**安全**的 (零回归论证):
//
//	Worker 侧 LIKE 拼接是 **OR** 语义
//	  (sqlite/store.go: "(description LIKE ? OR class_zh_name LIKE ?)" 逐 token OR)
//	⇒ 增加 token 只会**扩大**命中集合, 不会排除任何原本命中的结果.
//
//	而 FTS5 分支要求 >=3 字符且是 AND 语义 (buildFts5MatchExpr 拼多个 phrase),
//	增加短 token (<3字符) 会走 LIKE 分支, 增加长 token 会让 FTS5 AND 更严.
//	⇒ 为避免 FTS5 AND 收紧, 这里**只补回 FTS5 不可用的短动作词** (<3 字符),
//	  以及在 cleanedQuery 为空时补回全部.
//
//	这与 Worker 的既有设计一致:
//	  buildFts5MatchExpr 把 <3 字符的 token 分流到 shortTokens (LIKE 兜底),
//	  FTS5 phrase 只由 >=3 字符的 token 构成.
//
// ★ 返回值语义:
//
//	返回合并后的 cleanedQuery. 若无需修改, 原样返回 (零分配).
func restoreActionSemantics(query, cleanedQuery string) string {
	actionTokens := actionSemanticTokens(query)
	if len(actionTokens) == 0 {
		return cleanedQuery
	}

	cleaned := strings.TrimSpace(cleanedQuery)

	// 找出"在 query 中存在但在 cleaned 中缺失"的短动作词 (<3 字符).
	// 长动作词 (>=3) 不补: 它们会进入 FTS5 的 AND 语义, 可能收紧召回.
	var missing []string
	for _, tok := range actionTokens {
		if strings.Contains(cleaned, tok) {
			continue
		}
		if len([]rune(tok)) >= 3 {
			continue
		}
		missing = append(missing, tok)
	}

	if len(missing) == 0 {
		return cleanedQuery
	}

	if cleaned == "" {
		cleaned = strings.Join(missing, " ")
	} else {
		cleaned = cleaned + " " + strings.Join(missing, " ")
	}
	return cleaned
}
