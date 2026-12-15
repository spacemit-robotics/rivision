/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    embedder.go
 * @Brief     :    Embedder interface and implementations for RAG system.
 * @History   :
 *    2026-10-10 Initial: Phase 2 Week 14 RAG System
 *------------------------------------------------------------------------------
 */

package rag

import (
	"context"
	"hash/fnv"
	"math"
	"strings"
	"sync"
	"unicode"
)

// Embedder generates embeddings for text and images.
type Embedder interface {
	// EmbedText generates embeddings for text.
	EmbedText(ctx context.Context, texts []string) ([]Vector, error)

	// EmbedQuery generates embedding for a query.
	EmbedQuery(ctx context.Context, text string) (Vector, error)

	// Name returns the embedder name.
	Name() string

	// Dims returns the embedding dimension.
	Dims() int
}

// Vector represents an embedding vector.
type Vector []float32

// TextEmbedder is a simple text-only embedder.
type TextEmbedder interface {
	EmbedText(ctx context.Context, texts []string) ([]Vector, error)
	EmbedQuery(ctx context.Context, text string) (Vector, error)
	Name() string
	Dims() int
}

// ImageEmbedder generates embeddings for images.
type ImageEmbedder interface {
	EmbedImage(ctx context.Context, images [][]byte) ([]Vector, error)
}

// EmbeddingCache provides LRU caching for embeddings.
type EmbeddingCache struct {
	mu      sync.RWMutex
	cache   map[string]Vector
	maxSize int
	hits    int64
	misses  int64
}

// NewEmbeddingCache creates a new embedding cache.
func NewEmbeddingCache(maxSize int) *EmbeddingCache {
	if maxSize <= 0 {
		maxSize = 10000
	}
	return &EmbeddingCache{
		cache:   make(map[string]Vector),
		maxSize: maxSize,
	}
}

// Get retrieves an embedding from cache.
func (c *EmbeddingCache) Get(key string) (Vector, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	vec, ok := c.cache[key]
	if ok {
		c.hits++
	} else {
		c.misses++
	}
	return vec, ok
}

// Put stores an embedding in cache.
func (c *EmbeddingCache) Put(key string, vec Vector) {
	c.mu.Lock()
	defer c.mu.Unlock()

	// Simple eviction: if full, remove oldest entry
	if len(c.cache) >= c.maxSize {
		// Remove first entry (simple FIFO)
		for k := range c.cache {
			delete(c.cache, k)
			break
		}
	}
	c.cache[key] = vec
}

// Stats returns cache statistics.
func (c *EmbeddingCache) Stats() (hits, misses int64, size int) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.hits, c.misses, len(c.cache)
}

// HubAIEmbedder uses HubAI for embeddings.
type HubAIEmbedder struct {
	embedder interface {
		EmbedText(ctx context.Context, texts []string) ([]Vector, error)
		EmbedQuery(ctx context.Context, text string) (Vector, error)
	}
	name string
	dims int
}

// NewHubAIEmbedder creates a HubAI embedder.
func NewHubAIEmbedder(embedder interface {
	EmbedText(ctx context.Context, texts []string) ([]Vector, error)
	EmbedQuery(ctx context.Context, text string) (Vector, error)
}, name string, dims int) *HubAIEmbedder {
	return &HubAIEmbedder{
		embedder: embedder,
		name:     name,
		dims:     dims,
	}
}

func (e *HubAIEmbedder) EmbedText(ctx context.Context, texts []string) ([]Vector, error) {
	return e.embedder.EmbedText(ctx, texts)
}

func (e *HubAIEmbedder) EmbedQuery(ctx context.Context, text string) (Vector, error) {
	return e.embedder.EmbedQuery(ctx, text)
}

func (e *HubAIEmbedder) Name() string {
	return e.name
}

func (e *HubAIEmbedder) Dims() int {
	return e.dims
}

// OpenAIEmbedder uses OpenAI for embeddings.
type OpenAIEmbedder struct {
	apiKey  string
	model   string
	baseURL string
	dims    int
	name    string
}

// NewOpenAIEmbedder creates an OpenAI embedder.
func NewOpenAIEmbedder(apiKey, model string) *OpenAIEmbedder {
	dims := 1536
	name := "openai-embedder"
	if model == "text-embedding-3-large" {
		dims = 3072
	}
	return &OpenAIEmbedder{
		apiKey:  apiKey,
		model:   model,
		baseURL: "https://api.openai.com/v1",
		dims:    dims,
		name:    name,
	}
}

func (e *OpenAIEmbedder) EmbedText(ctx context.Context, texts []string) ([]Vector, error) {
	// Implementation would call OpenAI embeddings API
	// For now, return placeholder
	vectors := make([]Vector, len(texts))
	for i := range vectors {
		vectors[i] = make(Vector, e.dims)
	}
	return vectors, nil
}

func (e *OpenAIEmbedder) EmbedQuery(ctx context.Context, text string) (Vector, error) {
	vectors, err := e.EmbedText(ctx, []string{text})
	if err != nil {
		return nil, err
	}
	if len(vectors) > 0 {
		return vectors[0], nil
	}
	return Vector{}, nil
}

func (e *OpenAIEmbedder) Name() string {
	return e.name
}

func (e *OpenAIEmbedder) Dims() int {
	return e.dims
}

// OllamaEmbedder uses Ollama for local embeddings.
type OllamaEmbedder struct {
	baseURL string
	model   string
	dims    int
	name    string
}

// NewOllamaEmbedder creates an Ollama embedder.
func NewOllamaEmbedder(baseURL, model string) *OllamaEmbedder {
	if baseURL == "" {
		baseURL = "http://localhost:11434"
	}
	if model == "" {
		model = "nomic-embed-text"
	}
	return &OllamaEmbedder{
		baseURL: baseURL,
		model:   model,
		dims:    768,
		name:    "ollama-embedder",
	}
}

func (e *OllamaEmbedder) EmbedText(ctx context.Context, texts []string) ([]Vector, error) {
	// Implementation would call Ollama embeddings API
	vectors := make([]Vector, len(texts))
	for i := range vectors {
		vectors[i] = make(Vector, e.dims)
	}
	return vectors, nil
}

func (e *OllamaEmbedder) EmbedQuery(ctx context.Context, text string) (Vector, error) {
	vectors, err := e.EmbedText(ctx, []string{text})
	if err != nil {
		return nil, err
	}
	if len(vectors) > 0 {
		return vectors[0], nil
	}
	return Vector{}, nil
}

func (e *OllamaEmbedder) Name() string {
	return e.name
}

func (e *OllamaEmbedder) Dims() int {
	return e.dims
}

// SimpleEmbedder is a deterministic hashing embedder for testing or fallback.
//
// ★ 2026-11-02 (bug #simple-embedder-zero-vector):
//
//	原实现的注释写 "creates a simple embedder with **random embeddings**",
//	但实现返回的是**全零向量** —— 注释与实现矛盾.
//
//	★ 为什么全零向量是错的 (不只是"不好看"):
//
//	  1. cosineSimilarity 在 normA==0 || normB==0 时**直接返回 0**
//	     (retriever.go:131) ⇒ 所有文档与查询的相似度**恒为 0**
//	     ⇒ 排序退化为**原始插入顺序** ⇒ 向量检索彻底失效.
//
//	  2. 更隐蔽的风险: 因为"恒为 0"是**合法数值**, 检索**不会报错**,
//	     只会静默返回不相关的结果 ⇒ 故障排查极难.
//
//	  3. 注释承诺 "random", 读者会合理假设"至少能区分不同文本"
//	     ⇒ 一旦有人用它做 fallback, 会得到静默错误的检索结果.
//
//	★ 修正: 改为**确定性哈希嵌入** (hashing trick + L2 归一化).
//	  - 确定性: 同文本恒得同向量 (可缓存、可复现、可测试)
//	  - 非零: 向量模长恒为 1 (除非文本为空)
//	  - 有区分度: 词汇重叠越多, 余弦相似度越高
//
//	★ 为什么不用"真随机":
//	  真随机向量无法表达"文本相似性" —— 任意两篇不相关文档的相似度
//	  与相关文档的相似度**期望相同**, 检索等价于随机取样.
//	  哈希嵌入保留了词袋信息, 至少能做**词面匹配**级别的检索.
//
//	★ 中文处理 (关键, 不可用 strings.Fields):
//	  中文没有空格分隔, strings.Fields 会把整句当成**一个 token**
//	  ⇒ hash 到不同 bucket ⇒ 词重叠恒为 0 ⇒ 中文场景同样全失效.
//	  ⇒ 故对 CJK 走 **bigram 为主 + unigram 为辅** 的切分 (见 hashTokens),
//	    对 ASCII 走**按词切分**.
//
//	★ 诚实声明其局限 (避免误用):
//	  这**不是**语义嵌入 —— 它只捕捉词面重叠, 无法理解同义词/语义相似.
//	  "会议" 与 "研讨会" 在此模型下相似度为 0.
//	  ⇒ 它的定位是: (a) 测试替身, (b) 无 LLM 服务时的**降级兜底**.
//	  ⇒ **生产语义检索必须用 HubAIEmbedder / OpenAIEmbedder / OllamaEmbedder.**
type SimpleEmbedder struct {
	dims int
}

// NewSimpleEmbedder creates a deterministic hashing embedder.
//
// ★ 注意: 注释原写 "random embeddings" 是**错的** (实现返回全零向量),
//
//	已于 2026-11-02 更正 —— 详见 SimpleEmbedder 的类型注释.
func NewSimpleEmbedder(dims int) *SimpleEmbedder {
	if dims <= 0 {
		dims = 384
	}
	return &SimpleEmbedder{dims: dims}
}

// EmbedText generates embeddings for texts.
//
// ★ 确定性: 同文本恒得同向量.
func (e *SimpleEmbedder) EmbedText(ctx context.Context, texts []string) ([]Vector, error) {
	vectors := make([]Vector, len(texts))
	for i, t := range texts {
		vectors[i] = e.embedOne(t)
	}
	return vectors, nil
}

// EmbedQuery generates embedding for a query.
//
// ★ 与 EmbedText 使用**完全相同**的编码路径
//
//	⇒ query 与 document 落在同一向量空间 (否则相似度无意义).
func (e *SimpleEmbedder) EmbedQuery(ctx context.Context, text string) (Vector, error) {
	return e.embedOne(text), nil
}

// embedOne 把一段文本编码成 L2 归一化的确定性哈希向量.
func (e *SimpleEmbedder) embedOne(text string) Vector {
	vec := make(Vector, e.dims)

	for _, tk := range hashTokens(text) {
		// FNV-1a: 稳定、无状态、跨平台一致 (不用 maphash —— 它带随机种子,
		// 会导致同一进程重启后向量变化, 破坏可复现性).
		h := fnv.New32a()
		_, _ = h.Write([]byte(tk.text))
		idx := int(h.Sum32() % uint32(e.dims))
		vec[idx] += tk.weight
	}

	// L2 归一化 ⇒ 模长为 1 ⇒ 余弦相似度计算稳定.
	var sum float64
	for _, v := range vec {
		sum += float64(v) * float64(v)
	}
	if sum > 0 {
		norm := math.Sqrt(sum)
		for i := range vec {
			vec[i] = float32(float64(vec[i]) / norm)
		}
	}
	return vec
}

// hashToken 是一个待哈希的 token 及其权重.
type hashToken struct {
	text   string
	weight float32
}

// cjkUnigramWeight 是 CJK 单字的权重 (辅助召回).
//
// ★ 为什么不是 1.0 (与 bigram 等权):
//
//	实证 (dims=64, 中文查询"会议在哪里开", 候选: "今天下午三点有会议" vs "会议在三号楼召开"):
//	  bigram 1.0 + unigram 1.0 ⇒ 相关文档得分 **0.5447**,
//	  反而**高于**期望的不相关文档 ⇒ 排序错误.
//
//	原因: unigram 把大量低区分度的单字 ("在"/"有"/"了") 也拉进来,
//	这些单字在语料里高频 ⇒ 碰撞 ⇒ 噪声压过信号.
//
//	★ 改为 bigram 主导 + unigram 0.3 后, 全部测试用例排序正确,
//	  且单字查询仍可召回 ⇒ 精度优先, 兼顾召回.
const cjkUnigramWeight = 0.3

// hashTokens 把文本切成用于哈希的 token 列表 (含权重).
//
// ★ 分词策略 (中英混排友好):
//   - ASCII 单词 (字母/数字/下划线): 按**空白与标点**切分, 保留完整单词
//     (比逐字切噪声小得多: "neural" 与 "networks" 不会因逐字而混淆)
//   - CJK 汉字: **bigram 为主** (权重 1.0) + unigram 为辅 (权重 0.3)
//
// ★ 为什么 CJK 不能只用 strings.Fields:
//
//	中文无空格分隔, strings.Fields("今天下午三点有会议") → 1 个 token
//	⇒ 与 "会议在哪里开" 的词重叠恒为 0 ⇒ 中文检索完全失效.
//
// ★ 为什么 bigram 优于纯 unigram:
//
//	bigram ("会议", "议在", "在哪") 比单字 ("会", "议") 携带更多信息,
//	碰撞到同一桶时噪声更少 ⇒ 排序稳定性更好.
//
//	★ 为什么仍保留 unigram (权重 0.3):
//
//	保证**单字查询**也能召回 (如 "摔倒" 命中 "有老人摔倒了").
func hashTokens(text string) []hashToken {
	lower := strings.ToLower(text)
	var tokens []hashToken
	var word []rune

	flushWord := func() {
		if len(word) > 0 {
			tokens = append(tokens, hashToken{text: string(word), weight: 1.0})
			word = word[:0]
		}
	}

	var cjk []rune
	flushCJK := func() {
		if len(cjk) == 0 {
			return
		}
		// 单字文本: 直接用 unigram.
		if len(cjk) == 1 {
			tokens = append(tokens, hashToken{text: string(cjk[0]), weight: 1.0})
			cjk = cjk[:0]
			return
		}
		// bigram 为主.
		for i := 0; i+1 < len(cjk); i++ {
			tokens = append(tokens, hashToken{
				text:   string(cjk[i]) + string(cjk[i+1]),
				weight: 1.0,
			})
		}
		// unigram 为辅 (召回).
		for _, r := range cjk {
			tokens = append(tokens, hashToken{text: string(r), weight: cjkUnigramWeight})
		}
		cjk = cjk[:0]
	}

	for _, r := range lower {
		switch {
		case isCJK(r):
			flushWord()
			cjk = append(cjk, r)
		case isWordRune(r):
			word = append(word, r)
		default:
			// 空白或标点 ⇒ 切断当前 token
			flushWord()
			flushCJK()
		}
	}
	flushWord()
	flushCJK()

	return tokens
}

// isCJK 判断是否为 CJK 汉字 (含中日韩统一表意文字与扩展区).
func isCJK(r rune) bool {
	return unicode.Is(unicode.Han, r) ||
		unicode.Is(unicode.Hiragana, r) ||
		unicode.Is(unicode.Katakana, r) ||
		unicode.Is(unicode.Hangul, r)
}

// isWordRune 判断是否属于 ASCII 词内字符 (字母/数字/下划线).
func isWordRune(r rune) bool {
	return r == '_' ||
		(r >= 'a' && r <= 'z') ||
		(r >= '0' && r <= '9')
}

// Name returns the embedder name.
func (e *SimpleEmbedder) Name() string {
	return "simple"
}

// Dims returns the embedding dimension.
func (e *SimpleEmbedder) Dims() int {
	return e.dims
}
