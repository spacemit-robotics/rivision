/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    llm_provider.go
 * @Package   :    rag
 * @Brief     :    把 llm.Client 适配为 llm.Provider, 供 LLMGenerator 使用.
 *
 * @Why:
 *	rag.LLMGenerator 依赖 llm.Provider 接口 (Chat/Stream/Name/...),
 *	而 Hub 主代码路径用的是 llm.LLMManager.Client() (*llm.Client),
 *	后者暴露的是 ChatCompletion(ctx, *ChatRequest) (*ChatResponse, error).
 *
 *	两者数据格式一致 (都是 OpenAI chat.completions 格式), 只是方法名与
 *	包裹类型不同 ⇒ 用一个薄适配器连接, 而不是改 LLMGenerator 的签名
 *	(那会牵动 knowledge 包与 pkg/llm 的依赖方向).
 *
 *	注意 llm.Client.ChatCompletion 内部会做 fixProtocolViolations
 *	(修正 role=assistant 无 content/tool_calls 导致的 llama-server 400),
 *	这正是我们要复用的 —— 所以必须走 ChatCompletion 而不是自己发 HTTP.
 *------------------------------------------------------------------------------
 */

package rag

import (
	"context"
	"fmt"

	"github.com/rivision/rivision_hub/hub_app/pkg/llm"
)

// clientProvider 把 *llm.Client 适配成 llm.Provider.
type clientProvider struct {
	client *llm.Client
}

// NewLLMProvider 用 *llm.Client 构造一个 llm.Provider.
//
// client 为 nil 时返回 nil (调用方需判空).
func NewLLMProvider(client *llm.Client) llm.Provider {
	if client == nil {
		return nil
	}
	return &clientProvider{client: client}
}

// Name 实现 llm.Provider.
func (p *clientProvider) Name() string { return "hub_llm" }

// Type 实现 llm.Provider.
//
// 归类为 ProviderTypeLocal: Hub 的 llm.Client 连的是本地 hub_ai (llama-server),
// 数据不出设备 ⇒ 属于本地 provider 的路由语义.
func (p *clientProvider) Type() llm.ProviderType { return llm.ProviderTypeLocal }

// Available 实现 llm.Provider.
func (p *clientProvider) Available(ctx context.Context) bool {
	if p == nil || p.client == nil {
		return false
	}
	// Client 本身没有健康检查; 用一次轻量的模型列表探测过于昂贵,
	// 这里以 client 非空 + ctx 未取消作为可用性判断.
	// 真正的失败会在 Chat 时返回错误, 由上层降级处理.
	return ctx.Err() == nil
}

// Chat 实现 llm.Provider: 同步生成.
func (p *clientProvider) Chat(ctx context.Context, req *llm.Request) (*llm.Response, error) {
	if p == nil || p.client == nil {
		return nil, fmt.Errorf("llm provider not initialized")
	}

	chatReq := &llm.ChatRequest{
		Model:       req.Model,
		Stream:      false,
		MaxTokens:   req.MaxTokens,
		Temperature: req.Temperature,
		TopP:        req.TopP,
		Stop:        req.Stop,
		Tools:       req.Tools,
		Messages:    make([]llm.ChatMessage, 0, len(req.Messages)),
	}

	for _, m := range req.Messages {
		chatReq.Messages = append(chatReq.Messages, llm.ChatMessage{
			Role:    m.Role,
			Content: m.Content,
		})
	}

	resp, err := p.client.ChatCompletion(ctx, chatReq)
	if err != nil {
		return nil, fmt.Errorf("chat completion failed: %w", err)
	}
	if resp == nil {
		return nil, fmt.Errorf("empty chat response")
	}

	// 取第一个 choice 的内容.
	content := ""
	finishReason := ""
	if len(resp.Choices) > 0 {
		content = resp.Choices[0].Message.Content
		finishReason = resp.Choices[0].FinishReason
	}

	return &llm.Response{
		ID:           resp.ID,
		Model:        resp.Model,
		Content:      content,
		FinishReason: finishReason,
		Usage:        resp.Usage,
	}, nil
}

// Stream 实现 llm.Provider: 流式生成.
//
// RAG 的 Generate 只用 Chat (非流式), 但 Provider 接口要求实现 Stream.
// 这里做完整实现以备将来接入流式 RAG 回答.
func (p *clientProvider) Stream(ctx context.Context, req *llm.Request) (<-chan *llm.Chunk, error) {
	if p == nil || p.client == nil {
		return nil, fmt.Errorf("llm provider not initialized")
	}

	chatReq := &llm.ChatRequest{
		Model:       req.Model,
		Stream:      true,
		MaxTokens:   req.MaxTokens,
		Temperature: req.Temperature,
		TopP:        req.TopP,
		Stop:        req.Stop,
		Tools:       req.Tools,
		Messages:    make([]llm.ChatMessage, 0, len(req.Messages)),
	}
	for _, m := range req.Messages {
		chatReq.Messages = append(chatReq.Messages, llm.ChatMessage{
			Role:    m.Role,
			Content: m.Content,
		})
	}

	out := make(chan *llm.Chunk, 32)
	errCh := make(chan error, 1)

	go func() {
		defer close(out)
		err := p.client.StreamChat(ctx, chatReq, func(line []byte) error {
			chunk := &llm.Chunk{DeltaContent: string(line)}
			select {
			case out <- chunk:
			case <-ctx.Done():
				return ctx.Err()
			}
			return nil
		})
		if err != nil {
			errCh <- err
		}
	}()

	return out, nil
}
