/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    tool.go
 * @Brief     :    Tool description (LLM 视角). 把 Agent 包装为 OpenAI
 *                  tool_calls 协议格式, 让任意 OpenAI 兼容 LLM 都能决策调用哪个 Agent.
 * @History   :
 *    2026-10-10 Initial: 1:1 mapping to OpenAI function calling spec
 *------------------------------------------------------------------------------
 */

package agent

import "encoding/json"

// Tool 是 LLM 视角的 Agent 描述.
//
// 1:1 映射到 OpenAI tool_calls 协议 (https://platform.openai.com/docs/guides/function-calling).
// 实际上 spec.md §4.2 已设计, 此处补完并提供便捷转换函数.
//
// 协议示例 (发给 LLM 的 tools 字段):
//
//	[
//	  {
//	    "type": "function",
//	    "function": {
//	      "name": "search_events",
//	      "description": "在历史视频中搜索...",
//	      "parameters": { "type": "object", "properties": {...}, "required": [...] }
//	    }
//	  }
//	]
type Tool struct {
	Type        string          `json:"type"`        // 固定 "function"
	Name        string          `json:"name"`        // Agent.Name()
	Description string          `json:"description"` // Agent.Description()
	Parameters  json.RawMessage `json:"parameters"`  // Agent.Parameters() (JSON Schema)
}

// ToolFromAgent 从 Agent 构造 Tool.
//
// 这是 Agent → LLM 的转换入口. ChatRouter 在每次决策前调用此函数
// 把所有已注册 Agent 转换为 LLM 可识别的 tool_calls 格式.
func ToolFromAgent(a Agent) Tool {
	return Tool{
		Type:        "function",
		Name:        a.Name(),
		Description: a.Description(),
		Parameters:  a.Parameters(),
	}
}

// ToolsFromAgents 批量转换.
//
// 性能优化: 可以在启动时一次性计算所有 Agent 的 Tool 列表并缓存,
// 避免每次 ChatRouter 决策时重复构造.
func ToolsFromAgents(agents []Agent) []Tool {
	tools := make([]Tool, 0, len(agents))
	for _, a := range agents {
		tools = append(tools, ToolFromAgent(a))
	}
	return tools
}
