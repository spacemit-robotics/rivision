/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    rag.go
 * @Brief     :    RAG Pipeline - main RAG orchestration.
 * @History   :
 *    2026-10-10 Initial: Phase 2 Week 14 RAG System
 *    2026-11-02 保留为算法库: 业务报表已改走 Episode 联邦检索, 本包暂未接线.
 *------------------------------------------------------------------------------
 */

// ★★★ 接线状态说明 (2026-11-02) ★★★
//
//	【现状】本包**未接入生产业务链路**, 是一个保留的**算法库**.
//
//	【为什么保留】本包沉淀了三类可复用资产, 与业务解耦后依然有独立价值:
//	  1. BM25 稀疏检索 (retriever.go)
//	  2. RRF (Reciprocal Rank Fusion) 融合 (retriever.go)
//	  3. 上下文组装 / 预算裁剪 (generator.go)
//	  4. 确定性哈希嵌入 (embedder.go) — CJK bigram 加权, 零外部依赖
//
//	【已解耦的业务】原先 report.go / advice.go 通过
//	`NewReportAgentWithRAG` / `NewAdviceAgentWithRAG` 依赖本包.
//	但这两个构造函数**零调用方** ⇒ 生产 ragPipeline 恒为 nil ⇒
//	那个"检索历史报告"分支**从未执行过**; 且报告从不落库,
//	即使接线也检索不到任何东西.
//
//	⇒ 现已移除对业务层的依赖, 改用 **Worker Episode 联邦检索**
//	  (见 internal/search/engine.go 的 Engine.EpisodeStats 与
//	   internal/agent/agents/common/report.go 的 compareWithPreviousPeriod).
//
//	【何时该接线】若将来要做"报告正文语义检索"或"知识库问答",
//	建议按下述顺序接入 (不要直接把 RAG 挂回 report.go):
//	  1. 先确定**知识从哪来**: 报告必须先落库 (当前只在 session metadata
//	     里保留最近一份), 否则索引为空.
//	  2. 实现 KnowledgeStore 接口 (见下方), 建议直接复用
//	     Worker 侧 episodes 表 (已有 FTS5 + 结构化字段), 不要另建向量库.
//	  3. 注意 pipeline.Index() 必须把 chunk 复制给 retriever 自身的 slice,
//	     否则检索恒为空 (这正是旧实现静默失效的原因之一).
//	  4. 注意 DefaultConfig().MinScore = 0.5, 对哈希嵌入偏严,
//	     接入时需按实际相似度分布标定, 否则结果被全部过滤.
//
//	【如何自检】go test ./internal/knowledge/rag/ -v

package rag

import (
	"context"
	"fmt"
	"log/slog"
	"sync"
)

// Config holds RAG pipeline configuration.
type Config struct {
	TopK          int     // Number of chunks to retrieve
	MinScore      float64 // Minimum similarity score threshold
	MaxContextLen int     // Maximum context length
	HybridSearch  bool    // Enable hybrid (keyword + vector) search
	EnableRerank  bool    // Enable reranking of results

	// ★ ScoreFilterMode 分数过滤模式 (2026-11-03).
	//
	//	为什么需要:
	//	  不同 Retriever 的 Score 尺度完全不同:
	//	    - VectorRetriever (余弦相似度): 0~1, 语义相似, 0.5 是合理阈值
	//	    - SimpleRetriever  (命中词数): 0~N, 与阈值不可比
	//	    - SearchEngineRetriever (Worker RRF 融合分): **0.01~0.03**
	//	      (RRF = Σ w/(k+rank), k≈60 ⇒ 单条最高约 0.0167)
	//	  ⇒ 用统一的 MinScore=0.5 过滤, 会把 RRF 分数的结果**全部滤掉**,
	//	    RAG 永远返回"没有找到相关参考信息".
	//
	//	模式:
	//	  ScoreFilterAbsolute: 按 Score >= MinScore 过滤 (向量检索适用)
	//	  ScoreFilterRank:     忽略 MinScore, 只保留 top-K (RRF/关键词适用)
	//	  ScoreFilterRelative: 按相对分数过滤 (Score >= MinScore * maxScore)
	ScoreFilterMode ScoreFilterMode
}

// ScoreFilterMode 分数过滤模式.
type ScoreFilterMode int

const (
	// ScoreFilterAbsolute 按绝对分数阈值过滤.
	ScoreFilterAbsolute ScoreFilterMode = iota
	// ScoreFilterRank 只按排名取 top-K, 不做分数阈值过滤.
	//
	// 用于 RRF / 关键词检索: 这些检索器的分数尺度与向量余弦相似度不可比.
	ScoreFilterRank
	// ScoreFilterRelative 按相对分数过滤 (相对本次结果集的最大分).
	ScoreFilterRelative
)

// DefaultConfig returns the default RAG configuration.
func DefaultConfig() *Config {
	return &Config{
		TopK:          5,
		MinScore:      0.5,
		MaxContextLen: 4000,
		HybridSearch:  true,
		EnableRerank:  false,
		// 默认绝对过滤 (保持既有行为, VectorRetriever 场景正确).
		ScoreFilterMode: ScoreFilterAbsolute,
	}
}

// Document represents a document for indexing.
type Document struct {
	ID       string
	Content  string
	Metadata map[string]any
}

// KnowledgeStore provides access to indexed documents.
type KnowledgeStore interface {
	// Search searches for relevant documents.
	Search(ctx context.Context, query string, topK int) ([]Chunk, error)

	// Index adds a document to the store.
	Index(ctx context.Context, doc Document) error

	// Get retrieves a document by ID.
	Get(ctx context.Context, id string) (*Document, error)
}

// RAGPipeline is the main RAG orchestration pipeline.
type RAGPipeline struct {
	config         *Config
	retriever      Retriever
	generator      Generator
	embedder       Embedder
	knowledgeStore KnowledgeStore
	logger         *slog.Logger

	mu     sync.RWMutex
	chunks []Chunk
}

// NewRAGPipeline creates a new RAG pipeline.
func NewRAGPipeline(
	config *Config,
	retriever Retriever,
	generator Generator,
	embedder Embedder,
	logger *slog.Logger,
) *RAGPipeline {
	if config == nil {
		config = DefaultConfig()
	}
	if logger == nil {
		logger = slog.Default()
	}
	return &RAGPipeline{
		config:    config,
		retriever: retriever,
		generator: generator,
		embedder:  embedder,
		logger:    logger,
	}
}

// SetKnowledgeStore sets the knowledge store.
func (p *RAGPipeline) SetKnowledgeStore(store KnowledgeStore) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.knowledgeStore = store
}

// Index adds documents to the RAG index.
func (p *RAGPipeline) Index(ctx context.Context, documents []Document) error {
	p.mu.Lock()
	defer p.mu.Unlock()

	for _, doc := range documents {
		chunk := Chunk{
			ID:       doc.ID,
			Content:  doc.Content,
			Metadata: doc.Metadata,
		}
		p.chunks = append(p.chunks, chunk)
	}

	// Rebuild retriever index if using vector retrieval
	if vr, ok := p.retriever.(*VectorRetriever); ok {
		if err := vr.Index(ctx); err != nil {
			return fmt.Errorf("failed to index: %w", err)
		}
	}

	if hr, ok := p.retriever.(*HybridRetriever); ok {
		if err := hr.Index(ctx); err != nil {
			return fmt.Errorf("failed to index hybrid: %w", err)
		}
	}

	p.logger.Info("indexed documents",
		"count", len(documents),
		"total_chunks", len(p.chunks),
	)

	return nil
}

// Query processes a query and returns a generated answer.
func (p *RAGPipeline) Query(ctx context.Context, query string) (*GeneratedAnswer, error) {
	// 1. Retrieve relevant chunks
	chunks, err := p.retriever.Retrieve(ctx, query, p.config.TopK)
	if err != nil {
		return nil, fmt.Errorf("retrieval failed: %w", err)
	}

	// Filter by minimum score
	//
	// ★ ScoreFilterMode (2026-11-03): 不同 Retriever 的分数尺度不可比,
	//   详见 Config.ScoreFilterMode 的说明.
	filteredChunks := p.filterChunks(chunks)

	if len(filteredChunks) == 0 {
		p.logger.Info("no relevant chunks found", "query", query)
		return &GeneratedAnswer{
			Content:   "没有找到与您的问题相关的参考信息。",
			Citations: []Citation{},
		}, nil
	}

	// 2. Generate answer
	answer, err := p.generator.Generate(ctx, query, filteredChunks)
	if err != nil {
		return nil, fmt.Errorf("generation failed: %w", err)
	}

	return answer, nil
}

// QueryWithSources returns chunks without generation (for debugging/display).
func (p *RAGPipeline) QueryWithSources(ctx context.Context, query string) ([]Chunk, error) {
	return p.retriever.Retrieve(ctx, query, p.config.TopK)
}

// GenerateFromChunks 基于**已检索好的** chunks 生成答案.
//
// ★ 为什么需要这个方法 (2026-11-03):
//
//	Query() 内部会自己调 retriever.Retrieve, 于是会产生**两次检索**
//	(一次给业务取 sources, 一次给 RAG 生成上下文).
//	对联邦检索来说这意味着**两次完整的 Worker 往返** (FTS5 + Qdrant + RRF),
//	延迟直接翻倍 —— 而 Hub 的 WriteTimeout 只有 30s, RAG 已经贴着超时线.
//
//	本方法让调用方把**已经检索到的结果**直接交给 RAG 生成,
//	从而做到: 检索一次, RAG 负责生成 (含 Citation / 上下文截断 / prompt 模板).
//
//	注意: 过滤规则 (ScoreFilterMode) 在这里**不再执行** ——
//	过滤已由调用方在检索后应用过, 重复应用会导致结果被二次裁剪.
func (p *RAGPipeline) GenerateFromChunks(ctx context.Context, query string, chunks []Chunk) (*GeneratedAnswer, error) {
	if len(chunks) == 0 {
		return &GeneratedAnswer{
			Content:   "没有找到与您的问题相关的参考信息。",
			Citations: []Citation{},
			Metadata:  map[string]any{"chunks_used": 0},
		}, nil
	}

	// 截断上下文到 MaxContextLen, 避免超出 LLM 上下文窗口.
	truncated, truncatedCount := p.truncateChunks(chunks)
	if truncatedCount > 0 {
		p.logger.Info("truncated RAG context",
			"original", len(chunks),
			"kept", len(truncated),
			"max_context_len", p.config.MaxContextLen,
		)
	}

	answer, err := p.generator.Generate(ctx, query, truncated)
	if err != nil {
		return nil, fmt.Errorf("generation failed: %w", err)
	}
	if answer == nil {
		return nil, fmt.Errorf("generator returned nil answer")
	}
	if answer.Metadata == nil {
		answer.Metadata = map[string]any{}
	}
	answer.Metadata["chunks_truncated"] = truncatedCount
	answer.Metadata["retriever"] = "search.Engine/Worker FTS5+vector RRF"

	return answer, nil
}

// truncateChunks 按 MaxContextLen 截断 chunk 内容, 返回保留的 chunks 与被截断数.
func (p *RAGPipeline) truncateChunks(chunks []Chunk) ([]Chunk, int) {
	maxLen := p.config.MaxContextLen
	if maxLen <= 0 {
		return chunks, 0
	}

	total := 0
	for _, c := range chunks {
		total += len(c.Content)
	}
	if total <= maxLen {
		return chunks, 0
	}

	// 逐条保留, 直到超出预算.
	out := make([]Chunk, 0, len(chunks))
	used := 0
	for _, c := range chunks {
		if used+len(c.Content) > maxLen {
			break
		}
		out = append(out, c)
		used += len(c.Content)
	}
	if len(out) == 0 {
		// 至少保留第一条 (否则 LLM 没有任何上下文).
		out = chunks[:1]
	}
	return out, len(chunks) - len(out)
}

// filterChunks 按配置的分数过滤模式筛选 chunks.
func (p *RAGPipeline) filterChunks(chunks []Chunk) []Chunk {
	if len(chunks) == 0 {
		return nil
	}

	switch p.config.ScoreFilterMode {
	case ScoreFilterRank:
		// 只取 top-K, 不看绝对分数 (RRF/关键词检索用).
		if len(chunks) > p.config.TopK {
			chunks = chunks[:p.config.TopK]
		}
		return chunks

	case ScoreFilterRelative:
		// 相对本次结果集的最大分过滤.
		maxScore := 0.0
		for _, c := range chunks {
			if c.Score > maxScore {
				maxScore = c.Score
			}
		}
		if maxScore == 0 {
			return chunks
		}
		threshold := p.config.MinScore * maxScore
		var out []Chunk
		for _, c := range chunks {
			if c.Score >= threshold {
				out = append(out, c)
			}
		}
		return out

	default:
		// ScoreFilterAbsolute: 原有行为.
		var out []Chunk
		for _, c := range chunks {
			if c.Score >= p.config.MinScore {
				out = append(out, c)
			}
		}
		return out
	}
}

// AddChunk adds a single chunk to the index.
func (p *RAGPipeline) AddChunk(ctx context.Context, chunk Chunk) error {
	p.mu.Lock()
	defer p.mu.Unlock()

	// Add to chunks slice
	p.chunks = append(p.chunks, chunk)

	// Update retriever index
	if vr, ok := p.retriever.(*VectorRetriever); ok {
		vec, err := p.embedder.EmbedQuery(ctx, chunk.Content)
		if err != nil {
			return fmt.Errorf("embedding failed: %w", err)
		}
		vr.chunks = append(vr.chunks, chunk)
		vr.index[chunk.ID] = vec
	}

	return nil
}

// RemoveChunk removes a chunk from the index.
func (p *RAGPipeline) RemoveChunk(id string) error {
	p.mu.Lock()
	defer p.mu.Unlock()

	for i, c := range p.chunks {
		if c.ID == id {
			p.chunks = append(p.chunks[:i], p.chunks[i+1:]...)
			break
		}
	}

	return nil
}

// GetChunks returns all indexed chunks.
func (p *RAGPipeline) GetChunks() []Chunk {
	p.mu.RLock()
	defer p.mu.RUnlock()

	result := make([]Chunk, len(p.chunks))
	copy(result, p.chunks)
	return result
}

// Clear removes all chunks from the index.
func (p *RAGPipeline) Clear() error {
	p.mu.Lock()
	defer p.mu.Unlock()

	p.chunks = nil
	return nil
}

// Stats returns pipeline statistics.
func (p *RAGPipeline) Stats() map[string]any {
	p.mu.RLock()
	defer p.mu.RUnlock()

	return map[string]any{
		"total_chunks":  len(p.chunks),
		"config":        p.config,
		"embedder_name": p.embedder.Name(),
		"embedder_dims": p.embedder.Dims(),
	}
}

// MultiSourceRAGPipeline supports multiple knowledge sources.
type MultiSourceRAGPipeline struct {
	*RAGPipeline
	sources map[string]*RAGPipeline
	mu      sync.RWMutex
}

// NewMultiSourceRAGPipeline creates a multi-source RAG pipeline.
func NewMultiSourceRAGPipeline(config *Config, retriever Retriever, generator Generator, embedder Embedder, logger *slog.Logger) *MultiSourceRAGPipeline {
	return &MultiSourceRAGPipeline{
		RAGPipeline: NewRAGPipeline(config, retriever, generator, embedder, logger),
		sources:     make(map[string]*RAGPipeline),
	}
}

// AddSource adds a named knowledge source.
func (p *MultiSourceRAGPipeline) AddSource(name string, pipeline *RAGPipeline) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.sources[name] = pipeline
}

// QuerySource queries a specific source.
func (p *MultiSourceRAGPipeline) QuerySource(ctx context.Context, source string, query string) (*GeneratedAnswer, error) {
	p.mu.RLock()
	pipeline, ok := p.sources[source]
	p.mu.RUnlock()

	if !ok {
		return nil, fmt.Errorf("unknown source: %s", source)
	}

	return pipeline.Query(ctx, query)
}

// QueryAll queries all sources and combines results.
func (p *MultiSourceRAGPipeline) QueryAll(ctx context.Context, query string) (*GeneratedAnswer, error) {
	p.mu.RLock()
	var pipelines []*RAGPipeline
	for _, pipeline := range p.sources {
		pipelines = append(pipelines, pipeline)
	}
	p.mu.RUnlock()

	var allChunks []Chunk
	for _, pipeline := range pipelines {
		chunks, err := pipeline.QueryWithSources(ctx, query)
		if err != nil {
			continue
		}
		// Add source name to metadata
		for i := range chunks {
			if chunks[i].Metadata == nil {
				chunks[i].Metadata = make(map[string]any)
			}
		}
		allChunks = append(allChunks, chunks...)
	}

	if len(allChunks) == 0 {
		return &GeneratedAnswer{
			Content:   "没有找到相关的参考信息。",
			Citations: []Citation{},
		}, nil
	}

	// Generate from combined chunks
	return p.generator.Generate(ctx, query, allChunks)
}

// ListSources returns available source names.
func (p *MultiSourceRAGPipeline) ListSources() []string {
	p.mu.RLock()
	defer p.mu.RUnlock()

	names := make([]string, 0, len(p.sources))
	for name := range p.sources {
		names = append(names, name)
	}
	return names
}

// HybridSearchPipeline combines structured DB and vector search.
type HybridSearchPipeline struct {
	*RAGPipeline
	dbSearcher func(ctx context.Context, query string, topK int) ([]Chunk, error)
}

// NewHybridSearchPipeline creates a hybrid search pipeline.
func NewHybridSearchPipeline(
	config *Config,
	retriever Retriever,
	generator Generator,
	embedder Embedder,
	dbSearcher func(ctx context.Context, query string, topK int) ([]Chunk, error),
	logger *slog.Logger,
) *HybridSearchPipeline {
	if logger == nil {
		logger = slog.Default()
	}
	return &HybridSearchPipeline{
		RAGPipeline: NewRAGPipeline(config, retriever, generator, embedder, logger),
		dbSearcher:  dbSearcher,
	}
}

// QueryHybrid combines vector and structured DB search.
func (p *HybridSearchPipeline) QueryHybrid(ctx context.Context, query string) (*GeneratedAnswer, error) {
	var allChunks []Chunk

	// Vector search
	vectorChunks, err := p.retriever.Retrieve(ctx, query, p.config.TopK)
	if err == nil {
		allChunks = append(allChunks, vectorChunks...)
	}

	// DB search
	if p.dbSearcher != nil {
		dbChunks, err := p.dbSearcher(ctx, query, p.config.TopK)
		if err == nil {
			allChunks = append(allChunks, dbChunks...)
		}
	}

	if len(allChunks) == 0 {
		return &GeneratedAnswer{
			Content:   "没有找到相关的参考信息。",
			Citations: []Citation{},
		}, nil
	}

	// Deduplicate by ID
	seen := make(map[string]bool)
	uniqueChunks := make([]Chunk, 0, len(allChunks))
	for _, c := range allChunks {
		if !seen[c.ID] {
			seen[c.ID] = true
			uniqueChunks = append(uniqueChunks, c)
		}
	}

	return p.generator.Generate(ctx, query, uniqueChunks)
}
