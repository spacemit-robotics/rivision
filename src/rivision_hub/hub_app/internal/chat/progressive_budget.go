/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    progressive_budget.go
 * @Brief     :    Phase 3 §3.2 渐进披露的长度预算与 JSON 安全截断.
 *
 * 契约:
 *   1. load_agent_detail 的 tool 结果**必须始终是合法 JSON**;
 *   2. 且不超过 buildMessages 给 loader 的额度 (maxLoaderToolMessageChars);
 *   3. 任何裁剪都要**显式标记**, 让 LLM 知道看到的是裁剪版.
 *
 * 为什么不能直接复用 router 里的 truncHelper (头 + 标记 + 尾):
 *   它会把截断标记插进 JSON 字符串**中间**, 产出非法 JSON ——
 *   llm 侧解析失败后, 残片可能被当成"看起来像指令"的文本.
 *   所以这里按"可解析性优先"的顺序降级.
 * @History   :
 *    2026-10-28 Initial: Phase 3 §3.2.
 *------------------------------------------------------------------------------
 */

package chat

import (
	"bytes"
	"encoding/json"
	"sort"
	"strings"
	"unicode/utf8"
)

// loaderPayloadBudget 是 load_agent_detail 结果 payload 的字符预算.
//
// 必须严格小于 maxLoaderToolMessageChars —— buildMessages 那一层还有一次
// 兜底截断, 两层预算要留出余量, 否则兜底截断会从中间切断 JSON.
const loaderPayloadBudget = maxLoaderToolMessageChars - 512

// detailTruncMarker 是详情被裁剪时插入的标记.
const detailTruncMarker = "\n\n[... 详情过长已截断 ...]\n\n"

// marshalJSONCompact 序列化 JSON, 但**不转义** HTML 字符.
//
// json.Marshal 默认把 < > & 转成 < / > / & (每个 6 字符),
// 既不可读又放大体积 —— 第三方描述里这两种字符非常常见.
func marshalJSONCompact(v any) string {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return "{}"
	}
	return strings.TrimRight(buf.String(), "\n")
}

// truncateRunesKeepEnds 保留头尾的字符级截断 (与 router 的 truncHelper 同语义).
//
// limit 是**正文**保留的字符数, 截断标记额外占用.
// 不切断 UTF-8 多字节字符.
func truncateRunesKeepEnds(runes []rune, limit int) string {
	if limit >= len(runes) {
		return string(runes)
	}
	if limit <= 0 {
		return ""
	}
	head := limit / 2
	tail := limit - head
	return string(runes[:head]) + detailTruncMarker + string(runes[len(runes)-tail:])
}

// fitTextToLimit 在 limit 字符内找出 s 的最长可用截断版本.
//
// mk 把候选截断结果渲染成最终输出; 输出长度对 limit **单调**
// (保留得越多输出越长), 所以二分可以 O(log n) 次序列化收敛.
//
// 返回的是 mk(最佳截断) 的结果 (不是截断片段本身) —— 调用方要的是最终产物.
func fitTextToLimit(s string, limit int, mk func(string) string) (string, bool) {
	runes := []rune(s)
	lo, hi := 0, len(runes)
	best := ""
	found := false
	for lo <= hi {
		mid := (lo + hi) / 2
		cand := truncateRunesKeepEnds(runes, mid)
		out := mk(cand)
		if utf8.RuneCountInString(out) <= limit {
			best = out
			found = true
			lo = mid + 1
		} else {
			hi = mid - 1
		}
	}
	return best, found
}

// cloneJSONMap 浅拷贝一个 JSON object.
func cloneJSONMap(m map[string]any) map[string]any {
	out := make(map[string]any, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

// jsonStringFieldsByLengthDesc 列出 object 里的字符串字段, 长的排前面.
//
// 裁剪长字段比裁剪短字段划算 —— 先削最长的能最快把整体塞回预算.
func jsonStringFieldsByLengthDesc(m map[string]any) []string {
	keys := make([]string, 0, len(m))
	for k, v := range m {
		if _, isStr := v.(string); isStr {
			keys = append(keys, k)
		}
	}
	sort.Slice(keys, func(i, j int) bool {
		li := len(m[keys[i]].(string))
		lj := len(m[keys[j]].(string))
		if li != lj {
			return li > lj
		}
		return keys[i] < keys[j]
	})
	return keys
}

// wrapInvalidJSONPayload 把**非 JSON object** 的内容包成合法 JSON.
//
// 场景: 历史污染 / 手工注入 / 上游 agent 返回了纯文本或数组.
// 直接把半个 JSON 送进 LLM 会让 llm 侧解析失败, 残片可能被当成
// "看起来像指令"的文本 —— 所以必须包成结构化错误信封.
//
// 信封本身也要满足 limit, 所以按**序列化后的真实长度**二分收敛
// (JSON 转义会让 raw 膨胀, 不能按 raw 长度预留固定余量).
func wrapInvalidJSONPayload(raw string, limit int) string {
	mk := func(s string) string {
		return marshalJSONCompact(map[string]any{
			"loaded": false,
			"error":  "agent_detail_payload_invalid",
			"raw":    s,
		})
	}
	if out, ok := fitTextToLimit(raw, limit, mk); ok {
		return out
	}
	// 连信封都放不下: 逐级退化为最短的合法 JSON object.
	for _, s := range []string{
		`{"error":"agent_detail_payload_invalid","loaded":false}`,
		`{"error":"invalid_payload"}`,
		`{}`,
	} {
		if utf8.RuneCountInString(s) <= limit {
			return s
		}
	}
	return "{}"
}

// truncateJSONToLimit 把一段 JSON 压缩到 limit 字符以内, **保证输出仍是合法 JSON object**.
//
// 契约: 任何输入 (含空串 / 非 JSON / 数组 / 数字 / null) 都返回
//
//	(a) 合法 JSON, (b) 顶层是 object, (c) rune 长度 <= limit.
//
// 降级顺序 (信息损失从小到大):
//  1. 裁剪 detail —— 纯散文部分, 完整 schema 保留;
//  2. 丢弃 parameters —— 完整 schema 仍能在下一轮的工具定义里拿到;
//  3. 只保留关键字段, 再逐个裁剪剩下的字符串字段;
//  4. 退化为最小对象.
func truncateJSONToLimit(content string, limit int) string {
	var obj map[string]any
	if err := json.Unmarshal([]byte(content), &obj); err != nil || obj == nil {
		// 非法 JSON / 数组 / 数字 / null —— 都不是 object.
		return wrapInvalidJSONPayload(content, limit)
	}

	if utf8.RuneCountInString(content) <= limit {
		return content
	}

	// 1) 裁剪 detail.
	if d, ok := obj["detail"].(string); ok {
		if out, ok := fitTextToLimit(d, limit, func(cand string) string {
			o := cloneJSONMap(obj)
			o["detail"] = cand
			return marshalJSONCompact(o)
		}); ok {
			return out
		}
	}

	// 2) 丢弃 parameters (完整 schema 见下一轮的工具定义).
	work := cloneJSONMap(obj)
	if _, has := work["parameters"]; has {
		delete(work, "parameters")
		work["parameters_simplified"] = true
		work["parameters_note"] = "参数 schema 过大已省略; 完整 schema 见该 agent 的工具定义."
		if out := marshalJSONCompact(work); utf8.RuneCountInString(out) <= limit {
			return out
		}
		obj = work
	}

	// 3) 只保留关键字段 (detail / summary / 标识类), 其余整块丢掉.
	keep := map[string]any{}
	for _, k := range []string{
		"agent_name", "source", "loaded", "summary", "detail",
		"note", "error", "parameters_simplified", "parameters_note", "detail_truncated",
	} {
		if v, ok := obj[k]; ok {
			keep[k] = v
		}
	}
	keep["truncated"] = true
	if _, ok := keep["note"]; !ok {
		keep["note"] = "详情过长已裁剪; 请依赖工具定义中的完整 schema."
	}
	obj = keep

	// 4) 逐个裁剪剩余字符串字段 (长的优先), 裁剪结果累积生效.
	for {
		progress := false
		for _, k := range jsonStringFieldsByLengthDesc(obj) {
			s := obj[k].(string)
			if out, ok := fitTextToLimit(s, limit, func(cand string) string {
				o := cloneJSONMap(obj)
				o[k] = cand
				return marshalJSONCompact(o)
			}); ok {
				return out
			}
			// 该字段裁到空都装不下 —— 整个删掉再试.
			o := cloneJSONMap(obj)
			delete(o, k)
			if utf8.RuneCountInString(marshalJSONCompact(o)) <= limit {
				obj = o
				progress = true
				break
			}
		}
		if !progress {
			break
		}
	}

	// 5) 硬兜底: 最小合法 object.
	return `{}`
}
