/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    hub_ai_provider.go
 * @Brief     :    HubAIProvider wraps HubAIManager to implement the llm.Provider
 *                  interface for VideoChat's LLM abstraction layer.
 * @History   :
 *    2026-10-10 Initial: wraps HubAIManager.Client() for Chat/Stream
 *------------------------------------------------------------------------------
 */

package llm

import (
	"context"
	"errors"
	"fmt"
)

// HubAIProvider implements llm.Provider by wrapping HubAIManager.
type HubAIProvider struct {
	mgr *HubAIManager
}

// NewHubAIProvider creates a HubAIProvider wrapping the given HubAIManager.
func NewHubAIProvider(mgr *HubAIManager) *HubAIProvider {
	return &HubAIProvider{mgr: mgr}
}

// Name returns the provider identifier.
func (p *HubAIProvider) Name() string {
	return "hub_ai"
}

// Type returns ProviderTypeLocal (local llama-server).
func (p *HubAIProvider) Type() ProviderType {
	return ProviderTypeLocal
}

// Available checks if hub_ai is reachable.
func (p *HubAIProvider) Available(ctx context.Context) bool {
	return p.mgr.IsHealthy()
}

// Chat implements llm.Provider.Chat by delegating to Client.ChatCompletion.
func (p *HubAIProvider) Chat(ctx context.Context, req *Request) (*Response, error) {
	client := p.mgr.Client()
	chatReq := &ChatRequest{
		Model:       req.Model,
		MaxTokens:   req.MaxTokens,
		Temperature: req.Temperature,
		TopP:        req.TopP,
		Stop:        req.Stop,
	}
// P1: 透传 MultiContent (含 image_url)
	// hub_ai 是 local llama-server, 不支持 image 输入, 自动降级到 markdown URL 形式
	//
	// ★ P0 FIX (2026-10-23): 必须走 toChatMessages, 否则又丢掉
	//   tool_calls / tool_call_id / name (与 Stream 路径同一个 bug).
	chatReq.Messages = toChatMessages(req.Messages)
	resp, err := client.ChatCompletion(ctx, chatReq)
	if err != nil {
		return nil, err
	}
	if len(resp.Choices) == 0 {
		return nil, fmt.Errorf("no choices in response")
	}
	choice := resp.Choices[0]
	// Map tool_calls from the request tools (simple passthrough)
	// For Phase 1, we focus on text responses; tool_calls handling is Phase 2
	_ = req.Tools
	return &Response{
		ID:           resp.ID,
		Model:        resp.Model,
		Content:      choice.Message.Content,
		FinishReason: choice.FinishReason,
		ToolCalls:    nil, // Phase 2: parse from response if present
		Usage: Usage{
			PromptTokens:     resp.Usage.PromptTokens,
			CompletionTokens: resp.Usage.CompletionTokens,
			TotalTokens:      resp.Usage.TotalTokens,
		},
	}, nil
}

// toChatMessages 把内部 Message 转成 wire 上的 ChatMessage.
//
// ★★★ P0 FIX (2026-10-23, bug #llm-400-assistant-empty-content) — **类别根因**:
//
//	ChatMessage 现在是 Message 的类型别名 (type ChatMessage = Message),
//	所以这里就是一次整体拷贝, **不可能再漏字段**.
//
//	之前这里是手抄字段, 只抄了 Role/Content, 把 ToolCalls/ToolCallID/Name
//	全丢了 —— 而这正是 400 的根因:
//	  历史里"带 tool_calls 且 content 为空"的 assistant
//	  → 退化成 {"role":"assistant"}
//	  → llama-server 400 "Assistant message must contain either
//	    'content' or 'tool_calls'!"
//
//	⚠️ 请勿"优化"回逐字段手抄 —— 那样会重新引入这个 bug.
//	   若确实需要字段级差异 (如降级 multimodal), 用整体拷贝 + 显式覆盖.
func toChatMessages(msgs []Message) []ChatMessage {
	flattened := FlattenMultimodal(msgs)
	out := make([]ChatMessage, len(flattened))
	copy(out, flattened) // 整体拷贝: 字段永远一致
	return out
}

// Stream implements llm.Provider.Stream by delegating to Client.StreamChat.
func (p *HubAIProvider) Stream(ctx context.Context, req *Request) (<-chan *Chunk, error) {
	client := p.mgr.Client()
	chatReq := &ChatRequest{
		Model:       req.Model,
		MaxTokens:   req.MaxTokens,
		Temperature: req.Temperature,
		TopP:        req.TopP,
		Stop:        req.Stop,
		Stream:      true,
		// ★ P0 FIX (2026-10-15, bug #llm-no-tool-calls):
		// 必须把 req.Tools 传给 chatReq, 否则 tools 列表被静默丢弃.
		Tools: req.Tools,
	}
	// P1: 同样降级 multimodal
	//
	// ★★★ P0 FIX (2026-10-23, bug #llm-400-assistant-empty-content):
	//   这里**必须**透传 tool-calling 三件套, 否则见 toChatMessages 的注释.
	chatReq.Messages = toChatMessages(req.Messages)
	ch := make(chan *Chunk, 100)
	go func() {
		defer close(ch)
		// ★ P0 FIX (2026-10-15, bug #stitched-tool-call):
		// 按 index 合并 streaming tool_calls, 与 wrapper.go 的 parseChunk 行为一致.
		state := &parseState{toolCallsByIndex: make(map[int]*ToolCall)}
		err := client.StreamChat(ctx, chatReq, func(line []byte) error {
			chunk := parseChunk(line, state)
			if chunk == nil {
				return nil
			}
			select {
			case ch <- chunk:
			case <-ctx.Done():
				return ctx.Err()
			}
			return nil
		})
		// ★★★ P0 FIX (2026-11-03, bug #llm-ctx-cancel-error-swallowed):
		//
		//   现象: 一次 LLM 调用被 ctx 取消 (超时/客户端断开) 后,
		//         上层收到的是"流正常结束、没有任何内容",
		//         最终只报一句 "llm returned empty response without error"
		//         ⇒ 用户看到的是"我没理解你的意思", 而不是"超时了".
		//
		//   根因: 下面这个 `ctx.Err() == nil` 的守卫.
		//   它的本意是"ctx 已取消时不要重复报错"(避免客户端已走还刷一堆噪音).
		//   但它把**两类完全不同的失败**混为一谈:
		//     a) 客户端主动断开 ⇒ ctx.Canceled ⇒ 确实不必上报;
		//     b) 上游超时/网络故障 ⇒ ctx 也可能是 DeadlineExceeded,
		//        或者错误本身就是真实故障 (如 HTTP 502 / 连接被拒),
		//        此时错误必须上报, 否则上层无法区分"用户没要了"和"系统坏了".
		//
		//   实证 (2026-11-03 生产): 请求耗时 63.5s, nginx 掐断连接后
		//   hub_app 记的是 status=200 + "llm returned empty response without error",
		//   而**没有任何** error 事件 —— 因为真实错误被这里吞掉了.
		//
		//   修复: 只在"纯客户端取消"时静默, 其余情况一律上报.
		//   注意 DeadlineExceeded 也可能是 ctx 超时导致的, 同样要上报 ——
		//   用户需要知道"超时", 而不是"我没懂".
		//
		//   为何这里用 errors.Is 而不是 ==:
		//     ctx.Err() 返回的是标准哨兵 (context.Canceled / DeadlineExceeded),
		//     errors.Is 对包装过的 error 同样成立, 更稳.
		if err != nil && !IsSilentCancel(ctx.Err()) {
			ch <- &Chunk{Error: err}
		}
	}()
	return ch, nil
}

// IsSilentCancel 判断"这次失败是否应该对上层静默".
//
// ★ 契约 (2026-11-03, bug #llm-ctx-cancel-error-swallowed):
//
//	只有**客户端主动取消** (context.Canceled) 才静默;
//	超时 (context.DeadlineExceeded) 与其它一切真实故障都必须上报.
//
//	为什么: 客户端已经走了, 再报一遍错只是噪音;
//	但超时/故障被吞掉后, 上层只能看到"流正常结束、无内容",
//	最终报 "llm returned empty response without error"
//	⇒ 用户看到"我没有理解你的意思", 而不是"超时了" —— 完全误导.
//
//	导出成包级函数是为了让这条**判定规则本身**可被单元测试直接覆盖
//	(见 hub_ai_provider_test.go), 而不是只能靠端到端碰运气.
func IsSilentCancel(ctxErr error) bool {
	return errors.Is(ctxErr, context.Canceled)
}
