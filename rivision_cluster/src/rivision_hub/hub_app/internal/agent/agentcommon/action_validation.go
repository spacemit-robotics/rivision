/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    action_validation.go
 * @Brief     :    统一 action 校验 + 纠错建议 (P0-13 修复, 2026-10-16).
 *
 *                  历史问题:
 *                    - 每个 agent 自己写 "unknown action: %s" 错误, 12 个 agent 12 种格式
 *                    - alert.go 的 suggestAction 没排除已知合法值, 误把 "query" 当拼写错误
 *
 *                  统一方案:
 *                    - SuggestAction 集中 (合法值直接返回空, 走正常 switch)
 *                    - EmitUnknownActionError 统一错误格式 + 调用 SuggestAction
 *                    - 12 个 agent 接入, 行为一致
 *------------------------------------------------------------------------------
 */

package agentcommon

import (
	"fmt"
	"strings"

	"github.com/rivision/rivision_hub/hub_app/internal/agent"
)

// SuggestAction 返回最接近 known 的纠错建议.
//
//	规则:
//	  - 输入是 known 中某项: 返回 "" (合法值不纠错, 走 switch case)
//	  - 距离已知最近 ≤ 2: 返回该项 (拼写纠错)
//	  - 距离 > 2: 返回 "" (太离谱, 让上层报 unknown 错误)
//
//	修复: 之前 alert.go 漏掉"已知合法值"分支, 导致 action="query" 也被纠错.
func SuggestAction(bad string, known []string) string {
	bad = strings.ToLower(strings.TrimSpace(bad))
	if bad == "" {
		return ""
	}
	// 1) 已知合法值: 不纠错
	for _, k := range known {
		if bad == strings.ToLower(k) {
			return ""
		}
	}
	// 2) 找 Levenshtein 距离最近的
	best, bestDist := "", 999
	for _, k := range known {
		d := levenshtein(bad, k)
		if d < bestDist {
			best, bestDist = k, d
		}
	}
	// 3) 距离 ≤ 2 才给建议, 远距离保持空
	if bestDist <= 2 {
		return best
	}
	return ""
}

// EmitUnknownActionError 统一 emit 未知 action 错误事件.
//
//	行为:
//	  - 自动调用 SuggestAction 算拼写建议
//	  - 有建议: 错误信息含建议 (e.g. "未知 action 'qery', 你是不是想 'query'?")
//	  - 无建议: 错误信息含合法值列表 (e.g. "未知 action 'bogus', 可用: query/analyze/...")
//	  - 统一中文, 统一格式
//
//	接入方式 (替换 agent 里的 12 处):
//	  before:
//	    events <- agent.NewAgentError(a.Name(), fmt.Errorf("unknown action: %s", action))
//	  after:
//	    agentcommon.EmitUnknownActionError(events, a.Name(), action, []string{"query", "analyze", ...})
func EmitUnknownActionError(events chan<- *agent.AgentEvent, agentName, action string, known []string) {
	if suggestion := SuggestAction(action, known); suggestion != "" {
		events <- agent.NewAgentError(agentName,
			fmt.Errorf("未知 action %q, 你是不是想 %q?", action, suggestion))
		return
	}
	// 远距离拼错, 列出全部合法值
	events <- agent.NewAgentError(agentName,
		fmt.Errorf("未知 action %q, 可用: %s", action, strings.Join(known, "/")))
}

// levenshtein 简单实现, 仅用于 action 纠错建议.
func levenshtein(a, b string) int {
	la, lb := len(a), len(b)
	if la == 0 {
		return lb
	}
	if lb == 0 {
		return la
	}
	// 滚动数组优化
	prev := make([]int, lb+1)
	curr := make([]int, lb+1)
	for j := 0; j <= lb; j++ {
		prev[j] = j
	}
	for i := 1; i <= la; i++ {
		curr[0] = i
		for j := 1; j <= lb; j++ {
			cost := 1
			if a[i-1] == b[j-1] {
				cost = 0
			}
			curr[j] = min3(curr[j-1]+1, prev[j]+1, prev[j-1]+cost)
		}
		prev, curr = curr, prev
	}
	return prev[lb]
}

func min3(a, b, c int) int {
	m := a
	if b < m {
		m = b
	}
	if c < m {
		m = c
	}
	return m
}
