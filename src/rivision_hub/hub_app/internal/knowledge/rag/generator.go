/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    generator.go
 * @Brief     :    Generator for RAG answer synthesis.
 * @History   :
 *    2026-10-10 Initial: Phase 2 Week 14 RAG System
 *------------------------------------------------------------------------------
 */

package rag

import (
	"context"
	"fmt"
	"strings"

	"github.com/rivision/rivision_hub/hub_app/pkg/llm"
)

// Generator generates answers from retrieved context.
type Generator interface {
	// Generate generates an answer from retrieved chunks.
	Generate(ctx context.Context, query string, chunks []Chunk) (*GeneratedAnswer, error)
}

// GeneratedAnswer represents a generated answer with citations.
type GeneratedAnswer struct {
	Content  string
	Citations []Citation
	Metadata map[string]any
}

// Citation references a source chunk.
type Citation struct {
	ChunkID string
	Content string
	Score   float64
}

// LLMGenerator uses an LLM for answer generation.
type LLMGenerator struct {
	provider llm.Provider
	template string
	model   string
}

// NewLLMGenerator creates a new LLM-based generator.
//
// ★ 2026-11-03 (bug #rag-refuses-valid-episode-context):
//
//	原模板的第二句是:
//	  "如果参考信息不足以回答问题，请说明\"根据提供的信息无法回答这个问题\"。"
//
//	实测 (Qwen3-0.6B, 生产模型):
//	  给它**完全正确**的 Episode 上下文
//	  ("事件类型: 长时间徘徊 | 人徘徊 3分29秒 | 人在07:30停留3分29秒…"),
//	  它回答 "根据提供的信息，无法回答这个问题。"
//
//	  而**同一模型**、**同一上下文**, 只要去掉这句拒答指令,
//	  它就能正确回答:
//	  "根据提供的参考信息，"门口徘徊"的情况是**3分29秒**…"
//	  "根据信息，有一个人在徘徊，停留了3分29秒。"
//
//	⇒ 这不是检索问题, 也不是模型能力问题 ——
//	  是**小模型对"允许拒答"指令的过度服从**:
//	  0.6B 模型看到"请说明无法回答"这句, 把它理解成"期望的输出格式",
//	  而非"仅在信息不足时的兜底".
//
//	★ 修复: 把"允许拒答"改成**明确的条件句 + 优先使用参考信息**,
//	  并给出具体的拒答条件 (而非鼓励拒答).
//
//	★ 为什么不是简单删掉这句:
//
//	删掉后, 真正无结果时 LLM 会**幻觉**(如"没有人徘徊"或编造时间),
//	这比拒答更危险 —— 用户会据此做出错误判断.
//	⇒ 保留拒答能力, 但把它降级为**最后手段**, 且要求先尝试使用参考信息.
func NewLLMGenerator(provider llm.Provider, model string) *LLMGenerator {
	template := `你是一个知识库问答助手。请根据以下参考信息回答问题。

回答要求:
1. 优先使用参考信息中的事实来回答问题, 并标注来源编号 [1] [2] 等。
2. 参考信息中包含事件类型、发生时间、持续时长、参与者等信息, 请充分利用这些细节。
3. 只有当参考信息中确实找不到与问题相关的内容时, 才回答"根据提供的信息无法回答这个问题"。

参考信息:
%s

问题: %s

请给出回答并标注来源。`

	return &LLMGenerator{
		provider: provider,
		template: template,
		model:   model,
	}
}

// SetTemplate sets a custom prompt template.
func (g *LLMGenerator) SetTemplate(template string) {
	g.template = template
}

// Generate creates an answer from retrieved chunks.
func (g *LLMGenerator) Generate(ctx context.Context, query string, chunks []Chunk) (*GeneratedAnswer, error) {
	if len(chunks) == 0 {
		return &GeneratedAnswer{
			Content:  "没有找到相关的参考信息。",
			Citations: []Citation{},
			Metadata:  map[string]any{"chunks_used": 0},
		}, nil
	}

	// Build context from chunks
	contextParts := make([]string, 0, len(chunks))
	citations := make([]Citation, 0, len(chunks))

	for i, c := range chunks {
		contextParts = append(contextParts, fmt.Sprintf("[%d] %s", i+1, c.Content))
		citations = append(citations, Citation{
			ChunkID: c.ID,
			Content: truncate(c.Content, 200),
			Score:   c.Score,
		})
	}

	context := strings.Join(contextParts, "\n\n")
	prompt := fmt.Sprintf(g.template, context, query)

	// Call LLM
	req := &llm.Request{
		Model: g.model,
		Messages: []llm.Message{
			{Role: "user", Content: prompt},
		},
		MaxTokens:   2048,
		Temperature: 0.7,
	}

	resp, err := g.provider.Chat(ctx, req)
	if err != nil {
		return nil, fmt.Errorf("LLM call failed: %w", err)
	}

	return &GeneratedAnswer{
		Content:   resp.Content,
		Citations: citations,
		Metadata: map[string]any{
			"chunks_used":    len(chunks),
			"model":          resp.Model,
			"prompt_tokens":  resp.Usage.PromptTokens,
			"completion_tokens": resp.Usage.CompletionTokens,
		},
	}, nil
}

// StreamChunk represents a streaming chunk.
type StreamChunk struct {
	DeltaContent string
	Done        bool
}

// StreamGenerate generates an answer with streaming response.
func (g *LLMGenerator) StreamGenerate(ctx context.Context, query string, chunks []Chunk) (<-chan *StreamChunk, error) {
	if len(chunks) == 0 {
		ch := make(chan *StreamChunk, 1)
		ch <- &StreamChunk{
			DeltaContent: "没有找到相关的参考信息。",
			Done:         true,
		}
		close(ch)
		return ch, nil
	}

	contextParts := make([]string, 0, len(chunks))
	for i, c := range chunks {
		contextParts = append(contextParts, fmt.Sprintf("[%d] %s", i+1, c.Content))
	}

	context := strings.Join(contextParts, "\n\n")
	prompt := fmt.Sprintf(g.template, context, query)

	req := &llm.Request{
		Model: g.model,
		Messages: []llm.Message{
			{Role: "user", Content: prompt},
		},
		MaxTokens:   2048,
		Temperature: 0.7,
	}

	llmCh, err := g.provider.Stream(ctx, req)
	if err != nil {
		return nil, err
	}

	ch := make(chan *StreamChunk, 100)
	go func() {
		defer close(ch)
		for chunk := range llmCh {
			streamChunk := &StreamChunk{
				DeltaContent: chunk.DeltaContent,
				Done:         chunk.Done,
			}
			select {
			case ch <- streamChunk:
			case <-ctx.Done():
				return
			}
		}
	}()

	return ch, nil
}

// SimpleGenerator generates answers without LLM (template-based).
type SimpleGenerator struct{}

// NewSimpleGenerator creates a simple template-based generator.
func NewSimpleGenerator() *SimpleGenerator {
	return &SimpleGenerator{}
}

// Generate creates a simple answer from chunks.
func (g *SimpleGenerator) Generate(ctx context.Context, query string, chunks []Chunk) (*GeneratedAnswer, error) {
	if len(chunks) == 0 {
		return &GeneratedAnswer{
			Content:  "没有找到相关的参考信息。",
			Citations: []Citation{},
		}, nil
	}

	// Simple concatenation with citations
	var builder strings.Builder
	builder.WriteString("根据检索到的信息:\n\n")

	citations := make([]Citation, 0, len(chunks))
	for i, c := range chunks {
		builder.WriteString(fmt.Sprintf("[%d] %s\n\n", i+1, c.Content))
		citations = append(citations, Citation{
			ChunkID: c.ID,
			Content: truncate(c.Content, 200),
			Score:   c.Score,
		})
	}

	return &GeneratedAnswer{
		Content:   builder.String(),
		Citations: citations,
		Metadata:  map[string]any{"chunks_used": len(chunks)},
	}, nil
}

// truncate shortens text to maxLen characters.
func truncate(text string, maxLen int) string {
	if len(text) <= maxLen {
		return text
	}
	return text[:maxLen] + "..."
}

// PromptTemplate defines a customizable prompt template.
type PromptTemplate struct {
	template string
}

// NewPromptTemplate creates a new prompt template.
func NewPromptTemplate(template string) *PromptTemplate {
	return &PromptTemplate{template: template}
}

// Render renders the template with variables.
func (t *PromptTemplate) Render(vars map[string]string) string {
	result := t.template
	for k, v := range vars {
		result = strings.ReplaceAll(result, "{{"+k+"}}", v)
	}
	return result
}

// DefaultRAGPrompt returns the default RAG prompt template.
func DefaultRAGPrompt() string {
	return `你是一个专业的知识库问答助手。请根据以下参考信息回答用户的问题。

要求:
1. 只基于提供的参考信息回答，不要编造信息
2. 如果参考信息不足以回答，请明确说明
3. 回答要清晰、准确、专业
4. 在回答末尾，可以标注参考来源

参考信息:
{{context}}

问题: {{question}}

回答:`
}

// ContextAssembler assembles context from chunks.
type ContextAssembler struct {
	maxChunks    int
	maxChunkLen  int
	separator    string
}

// NewContextAssembler creates a new context assembler.
func NewContextAssembler(maxChunks, maxChunkLen int, separator string) *ContextAssembler {
	if maxChunks <= 0 {
		maxChunks = 10
	}
	if maxChunkLen <= 0 {
		maxChunkLen = 1000
	}
	if separator == "" {
		separator = "\n\n---\n\n"
	}
	return &ContextAssembler{
		maxChunks:   maxChunks,
		maxChunkLen: maxChunkLen,
		separator:  separator,
	}
}

// Assemble combines chunks into context string.
func (a *ContextAssembler) Assemble(chunks []Chunk) string {
	if len(chunks) == 0 {
		return ""
	}

	parts := make([]string, 0, len(chunks))
	for i := 0; i < len(chunks) && i < a.maxChunks; i++ {
		c := chunks[i]
		content := c.Content
		if len(content) > a.maxChunkLen {
			content = content[:a.maxChunkLen] + "..."
		}
		parts = append(parts, fmt.Sprintf("[来源 %d]\n%s", i+1, content))
	}

	return strings.Join(parts, a.separator)
}
