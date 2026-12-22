/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    search_retriever.go
 * @Package   :    rag
 * @Brief     :    把 Hub 的 search.Engine 适配为 RAG 的 Retriever.
 *
 * @Why:
 *	knowledge/rag 包的算法 (BM25/RRF/Embedder/Retriever/Generator) 是完整的,
 *	但从未被生产代码调用 (NewRAGPipeline 的生产调用点 = 0).
 *	原因是没有真实知识源:
 *	  - RAG 的 VectorRetriever 需要 Embedder;
 *	  - 而线上 llama-server **不支持 embeddings** (返回 501
 *	    "This server does not support embeddings. Start it with `--embeddings`"),
 *	    Hub 侧没有任何可用的向量嵌入后端;
 *	  - 于是只剩 SimpleRetriever (纯关键词匹配), 它需要**预先把全部文档
 *	    塞进内存 chunks** —— 而知识源在 Worker 的 SQLite/Qdrant 里,
 *	    不在 Hub 进程内存中.
 *
 *	⇒ 结果: RAG 包是一套"没有数据源的完整引擎".
 *
 * @Solution:
 *	真正的检索能力**已经在 Worker 侧实现了**:
 *	  - internal/search/hybrid.go: HybridSearch
 *	    = SQLite FTS5 (detections_fts / episodes_fts) + Qdrant 向量 + RRF 融合
 *	  - scene_descriptions 通过触发器同步进 detections_fts
 *	Hub 的 search.Engine 正是联邦调用 Worker 的这套能力.
 *
 *	本适配器把 search.Engine 包装成 rag.Retriever:
 *	  - 知识源 = 真实的 Worker 检索结果 (FTS5 + 向量 + RRF), 不是内存空切片;
 *	  - 不需要 Hub 侧有 embedding 后端 (向量化在 Worker 侧用 CLIP 完成,
 *	    与图像向量同空间);
 *	  - RAG 的 ContextualRerank / Citation / MinScore 逻辑得以真正生效.
 *
 * @Note:
 *	这是**适配器模式**: knowledge/rag 保持零依赖 (不 import internal/search),
 *	依赖方向为 rag ← search_retriever (同包) → internal/search,
 *	不会引入循环依赖 (internal/search 不 import internal/knowledge).
 *------------------------------------------------------------------------------
 */

package rag

import (
	"context"
	"fmt"
	"log"
	"strings"
	"time"

	"github.com/rivision/rivision_hub/hub_app/internal/search"
)

// SearchEngineRetriever 基于 Hub search.Engine 的 RAG 检索器.
//
// 与 RAG 包内其他 Retriever 的区别:
//   - VectorRetriever / SimpleRetriever / HybridRetriever 都是**离线索引**型:
//     文档必须先 Index 进内存, 才能检索;
//   - 本适配器是**在线查询**型: 每次 Retrieve 都实时走 Worker 的
//     FTS5 + Qdrant + RRF 链路, 永远返回最新数据.
type SearchEngineRetriever struct {
	engine *search.Engine
	// cameraIDs 限定检索范围 (nil = 全部摄像头).
	cameraIDs []string
	// industry 意图解析所用的行业 (影响 Worker 侧的 intent 解析).
	industry string
	// timeout 单次检索超时.
	timeout time.Duration
	// enableLLMRerank 是否让 Worker 侧做 LLM 重排.
	//
	// 默认关闭: RAG 流程自己会做一次带对话历史的 ContextualRerank,
	// 若 Worker 侧也做一次就是重复的 LLM 调用 (双倍延迟 + 双倍成本).
	enableLLMRerank bool

	// ★ episodeFusion 控制 Episode (事件级知识) 的检索与融合.
	//
	// ★ 为什么必须接入 Episode (2026-11-03):
	//
	//	生产实测的事实:
	//	  detections 表 1905 万行, description 非空仅 29.1 万行 (1.53%),
	//	  且这些非空描述**全部来自 alarm 路径** (VLM 富化).
	//	  RAG 检索到的 20 条结果 description **全为空** ⇒ 只能回退到
	//	  DisplayTitle ("东门A - 人") ⇒ LLM 收到 20 条重复标题,
	//	  必然回答"根据提供的信息无法回答这个问题".
	//
	//	而 Episode 层:
	//	  12.2 万条, 带 title/summary/outcome_label,
	//	  且 detections.description LIKE '%徘徊%' = 0 / '%停留%' = 0,
	//	  而 episodes.outcome_label "长时间徘徊" = 942 条.
	//	  ⇒ **行为语义只存在于 Episode 层**, 是 RAG 行为问答的唯一数据源.
	//
	//	⇒ 不接入 Episode, RAG 只能回答"画面里有什么", 无法回答"发生了什么".
	episodeFusion EpisodeFusionConfig
}

// SearchEngineRetrieverOption 配置选项.
type SearchEngineRetrieverOption func(*SearchEngineRetriever)

// WithCameraIDs 限定检索的摄像头范围.
func WithCameraIDs(ids []string) SearchEngineRetrieverOption {
	return func(r *SearchEngineRetriever) { r.cameraIDs = ids }
}

// WithIndustry 指定行业 (影响意图解析).
func WithIndustry(industry string) SearchEngineRetrieverOption {
	return func(r *SearchEngineRetriever) { r.industry = industry }
}

// WithTimeout 设置单次检索超时.
func WithTimeout(d time.Duration) SearchEngineRetrieverOption {
	return func(r *SearchEngineRetriever) { r.timeout = d }
}

// WithLLMRerank 开启 Worker 侧 LLM 重排.
func WithLLMRerank(enabled bool) SearchEngineRetrieverOption {
	return func(r *SearchEngineRetriever) { r.enableLLMRerank = enabled }
}

// WithEpisodeFusion 配置 Episode 检索与融合.
//
// disabled = true 时完全跳过 Episode 检索 (零额外开销).
func WithEpisodeFusion(cfg EpisodeFusionConfig) SearchEngineRetrieverOption {
	return func(r *SearchEngineRetriever) {
		r.episodeFusion = cfg
		if !cfg.Enabled {
			r.episodeFusion.Enabled = false
		}
	}
}

// NewSearchEngineRetriever 创建基于 search.Engine 的检索器.
//
// engine 为 nil 时返回 nil (调用方需判空).
func NewSearchEngineRetriever(engine *search.Engine, opts ...SearchEngineRetrieverOption) *SearchEngineRetriever {
	if engine == nil {
		return nil
	}
	r := &SearchEngineRetriever{
		engine:   engine,
		timeout:  60 * time.Second,
		industry: "security",
	}
	for _, opt := range opts {
		opt(r)
	}
	return r
}

// Retrieve 执行检索, 返回 RAG Chunk 列表.
//
// ★ 2026-11-03 (bug #rag-never-sees-episodes):
//
//	本方法现在**并行**检索两个语义层并融合:
//
//	  1. detection 层 (Engine.Search): FTS5 + 向量 + RRF
//	     ⇒ 提供"谁/在哪/长什么样"的**画面级事实**
//	  2. episode 层   (Engine.SearchEpisodes): 事件聚合
//	     ⇒ 提供"发生了什么/持续多久"的**行为语义**
//
//	★ 为什么必须并行而不是串行:
//
//	两者都是跨 worker 的联邦 HTTP 往返. 串行 ⇒ 延迟相加;
//	并行 ⇒ 延迟取 max. RAG 的上游 ctx 只有 25s (handlers.go),
//	串行两次联邦往返有撞超时线的风险.
//
//	★ 为什么 Episode 失败**不**让整个检索失败:
//
//	Episode 是**增强**而非**必需** ——
//	没有 Episode 时退化为原有的 detection-only RAG (行为不变),
//	有 Episode 时才获得行为语义.
//	⇒ 单点故障降级, 不放大故障.
func (r *SearchEngineRetriever) Retrieve(ctx context.Context, query string, topK int) ([]Chunk, error) {
	if r == nil || r.engine == nil {
		return nil, fmt.Errorf("search engine retriever not initialized")
	}
	if strings.TrimSpace(query) == "" {
		return nil, fmt.Errorf("empty query")
	}
	if topK <= 0 {
		topK = 5
	}

	cctx, cancel := context.WithTimeout(ctx, r.timeout)
	defer cancel()

	req := &search.FederatedSearchRequest{
		Query:     query,
		Type:      "smart",
		CameraIDs: r.cameraIDs,
		Limit:     topK,
		Industry:  r.industry,
		Options: search.Options{
			EnableClip:      true,
			EnableLLMRerank: r.enableLLMRerank,
			EnableFederated: true,
		},
	}

	// ★ 并行执行两个语义层的检索.
	type searchOutcome struct {
		resp *search.FederatedSearchResponse
		err  error
	}
	detCh := make(chan searchOutcome, 1)
	go func() {
		resp, err := r.engine.Search(cctx, req)
		detCh <- searchOutcome{resp: resp, err: err}
	}()

	var eps []search.Episode
	var epErr error
	epCh := make(chan struct{}, 1)
	if r.episodeFusion.Enabled {
		go func() {
			eps, epErr = r.retrieveEpisodes(cctx, query)
			epCh <- struct{}{}
		}()
	}

	// detection 层是**必需**的: 失败则整个检索失败.
	outcome := <-detCh
	if outcome.err != nil {
		return nil, fmt.Errorf("federated search failed: %w", outcome.err)
	}

	// episode 层是**可选**的: 等待完成但不因失败中止.
	if r.episodeFusion.Enabled {
		<-epCh
		if epErr != nil {
			// 降级: 记日志, 继续用 detection-only 结果.
			log.Printf("[rag] episode retrieval failed, degrading to detection-only: %v", epErr)
		}
	}

	chunks := make([]Chunk, 0, len(outcome.resp.Results)+len(eps))
	if outcome.resp != nil {
		for _, res := range outcome.resp.Results {
			content := res.VLMDescription
			if content == "" {
				content = res.Description
			}
			if content == "" {
				content = res.DisplayTitle
			}
			// 内容完全为空的结果对 RAG 无意义 (LLM 没有可依据的上下文),
			// 直接跳过, 而不是塞一个空 chunk 占用 topK 名额.
			if strings.TrimSpace(content) == "" {
				continue
			}

			chunks = append(chunks, Chunk{
				ID:      res.ID,
				Content: content,
				Score:   float64(res.Score),
				Metadata: map[string]any{
					"detection_id":  res.DetectionID,
					"camera_id":     res.CameraID,
					"camera_name":   res.CameraName,
					"stream_id":     res.StreamID,
					"timestamp":     res.Timestamp,
					"class_name":    res.ClassName,
					"class_zh_name": res.ClassZhName,
					"display_title": res.DisplayTitle,
					"thumbnail_url": res.ThumbnailURL,
					"source_node":   res.SourceNode,
					"rule_name":     res.RuleName,
					"rule_level":    res.RuleLevel,
					"search_paths":  res.SearchPaths,
					"source_type":   "detection",
				},
			})
		}
	}

	// ★ 融合 Episode 结果.
	//
	//   注意顺序: 必须**先**完成 detection 分数缩放 (fuseEpisodes 内部),
	//   **再**把 Episode chunk 追加进来.
	//   fuseEpisodes 通过 slice 共享底层数组修改 existing 的元素分数,
	//   因此必须在 append 之前完成 (append 可能触发重新分配).
	if len(eps) > 0 {
		epChunks := r.fuseEpisodes(eps, chunks)
		chunks = append(chunks, epChunks...)
	}

	return chunks, nil
}

// retrieveEpisodes 检索 Episode (事件级知识).
//
// ★ 为什么用**原始 query** 而不是 CleanedQuery:
//
//	Hub 的意图解析会把 "门口徘徊" 清洗成 "人" (丢掉动作词).
//	但 Episode 层的文本 (title/summary/outcome_label) 恰恰以动作词为核心
//	("人徘徊 3分17秒" / "长时间徘徊").
//	⇒ 若用 CleanedQuery 检索, 行为语义**永远搜不到**.
//
//	★ 这与 detection 层用 CleanedQuery 并不矛盾:
//
//	detection 层的 description 是**自然语言叙述**
//	("一名男子身穿绿色军用背心站在一辆停泊的军用车辆旁"),
//	  主体词 ("人"/"男子") 是它的主要匹配特征;
//	Episode 层的 title/summary 是**结构化事件标签**
//	("人徘徊 3分17秒"), 动作词才是它的主要匹配特征.
//
//	⇒ 两层用不同的查询形态, 是由各自语料的**本质差异**决定的, 不是不一致.
func (r *SearchEngineRetriever) retrieveEpisodes(ctx context.Context, query string) ([]search.Episode, error) {
	cfg := r.episodeFusion
	if cfg.TopK <= 0 {
		cfg.TopK = 8
	}

	ectx, cancel := context.WithTimeout(ctx, cfg.Timeout)
	defer cancel()

	eps, err := r.engine.SearchEpisodes(ectx, &search.EpisodeQuery{
		Q:         query,
		CameraIDs: r.cameraIDs,
		Limit:     cfg.TopK,
	})
	if err != nil {
		return nil, fmt.Errorf("episode search failed: %w", err)
	}
	return eps, nil
}

// fuseEpisodes 把 Episode 投影为 Chunk 并与已有 chunk 融合.
//
// ★ 分数策略 (分层, 见 EpisodeRelativeScores 的说明):
//
//	- Episode 内部: 指数衰减相对分 (最近的事件最高)
//	- 两层之间: 用 Weight 做**分量级缩放**
//
//	★ 为什么不做全局归一化:
//
//	detection 的分数是 RRF 融合分 (跨节点跨索引, 量级 0.01~0.03),
//	Episode 的分数是单节点时间序 (量级 0~1).
//	两者不同质 ⇒ 归一化到同一绝对尺度没有理论依据.
//
//	★ 缩放后的量级:
//
//	detection: maxScore 归一化后 ∈ [0,1], 再乘 (1-Weight)
//	episode:   相对分 ∈ (0,1], 再乘 Weight
//	⇒ 两层可比, 且任一层单独存在时行为合理.
func (r *SearchEngineRetriever) fuseEpisodes(eps []search.Episode, existing []Chunk) []Chunk {
	cfg := r.episodeFusion
	if len(eps) == 0 {
		return nil
	}

	weight := cfg.Weight
	if weight <= 0 || weight > 1 {
		weight = DefaultEpisodeFusionConfig().Weight
	}

	// detection 侧的最大分 (用于把 detection 分数压到 [0, 1-weight] 区间).
	maxDet := 0.0
	for _, c := range existing {
		if c.Score > maxDet {
			maxDet = c.Score
		}
	}

	// Episode 相对分 (按 Worker 返回的顺序, 即时间倒序).
	relScores := EpisodeRelativeScores(len(eps))

	// ★ 缩放 detection 侧分数到 [0, 1-weight].
	//
	//   detection 原始分是 RRF 融合分 (量级 0.01~0.03, 跨节点跨索引),
	//   Episode 侧是 [0, weight] 区间.
	//   ⇒ 若不缩放, detection 的 0.03 会被 Episode 的 0.5 完全压制,
	//     排序结果变成"Episode 全部在前, detection 全部在后" ⇒ 失去融合意义.
	//
	//   归一化方式: score / maxDet * (1-weight)
	//   ⇒ 最高分的 detection 恰好达到 (1-weight), 与 Episode 的最高分 weight 同阶.
	if maxDet > 0 && weight < 1 {
		for i := range existing {
			existing[i].Score = existing[i].Score / maxDet * (1 - weight)
		}
	}

	out := make([]Chunk, 0, len(eps))
	for i, ep := range eps {
		score := relScores[i] * weight
		out = append(out, EpisodeToChunk(ep, score, ep.CameraName))
	}

	return out
}