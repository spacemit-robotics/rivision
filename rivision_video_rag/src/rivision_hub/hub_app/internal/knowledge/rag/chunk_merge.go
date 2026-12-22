/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    chunk_merge.go
 * @Package   :    rag
 * @Brief     :    detection 与 episode chunk 的均衡配额合并 (2026-11-03)
 * @Component :    RAG Retrieval Adapter
 *------------------------------------------------------------------------------
 */

package rag

import "sort"

// MergeEpisodeChunks 把 detection chunk 与 episode chunk 按**配额**合并.
//
// ★ 2026-11-03 (bug #rag-topk-not-applied-and-stars-episode):
//
//	问题链:
//	  1. RAGPipeline.GenerateFromChunks **不调用** filterChunks
//	     ⇒ ragCfg.TopK (生产=8) 从未生效
//	     ⇒ 实测 28 chunks 全进 prompt (2698 tokens, 推理 19.3s)
//	     ⇒ 超过 25s 的 ctx 上限, RAG 生成超时 ⇒ 静默回退到非 RAG 路径
//	     (实测日志: "RAG generation failed, falling back",
//	       "context deadline exceeded")
//
//	  2. 若简单地按分数取前 TopK:
//	     detection 归一化分数 ∈ [0.65, 1.0], episode ∈ [0.16, 0.5]
//	     ⇒ 前 8 条**全是** detection ⇒ Episode 被完全挤出
//	     ⇒ 行为语义再次丢失 (这正是 (b) 要解决的问题).
//
//	⇒ 必须实现**分层配额**: 明确为两类各保留名额.
//
// ★ 为什么配额比例是 2:1:
//
//	1. Episode 是**行为语义的唯一载体** (detections.description 非空率 1.53%),
//	   必须保证它一定进入 prompt.
//	2. detection 是**画面级事实** (谁/在哪/长什么样), 数量多、精确.
//	3. 2:1 ⇒ topK=8 时 detection 5 条 + episode 3 条.
//	   ⇒ 既保证 Episode 必进, 又不让它淹没画面证据.
//
//	★ 为什么不用"分数排序后取 topK 再补 Episode":
//	  那样 Episode 是**补丁** (数量不定), 而非**一等公民**.
//	  分层配额使两类在每次请求中的占比稳定 ⇒ 行为可预测、可测试.
//
// ★ 排序规则:
//
//	- 每类内部: 按分数降序 (detection 用 RRF 分, episode 用衰减相对分)
//	- 合并后: 保持 "detection 段 → episode 段" 的稳定顺序
//	  ⇒ 不做全局分数排序, 避免两类交错后 LLM 难以分辨哪些是事件、哪些是帧.
//
//	★ 边界:
//
//	- 某类不足配额时, 剩余名额让给另一类 (不浪费上下文预算).
//	- topK <= 0 时返回全部 (调用方显式要求不过滤).
func MergeEpisodeChunks(detection, episode []Chunk, topK int) []Chunk {
	if len(detection) == 0 && len(episode) == 0 {
		return nil
	}
	if topK <= 0 {
		out := make([]Chunk, 0, len(detection)+len(episode))
		out = append(out, detection...)
		out = append(out, episode...)
		return out
	}

	// 各类内部按分数降序 (稳定排序: 同分保持原顺序 = 时间倒序).
	det := make([]Chunk, len(detection))
	copy(det, detection)
	sort.SliceStable(det, func(i, j int) bool { return det[i].Score > det[j].Score })

	eps := make([]Chunk, len(episode))
	copy(eps, episode)
	sort.SliceStable(eps, func(i, j int) bool { return eps[i].Score > eps[j].Score })

	// ★ 配额: episode 至少占 1/3 (向上取整), 且至少 1 条 (若存在).
	epQuota := (topK + 2) / 3 // ceil(topK/3)
	if epQuota < 1 && len(eps) > 0 {
		epQuota = 1
	}
	if epQuota > len(eps) {
		epQuota = len(eps)
	}

	detQuota := topK - epQuota
	if detQuota < 0 {
		detQuota = 0
	}
	if detQuota > len(det) {
		detQuota = len(det)
	}

	// 某类不足时, 剩余名额让给另一类.
	remain := topK - detQuota - epQuota
	if remain > 0 {
		if extra := len(det) - detQuota; extra > 0 {
			take := extra
			if take > remain {
				take = remain
			}
			detQuota += take
			remain -= take
		}
		if remain > 0 {
			if extra := len(eps) - epQuota; extra > 0 {
				take := extra
				if take > remain {
					take = remain
				}
				epQuota += take
			}
		}
	}

	out := make([]Chunk, 0, detQuota+epQuota)
	out = append(out, det[:detQuota]...)
	out = append(out, eps[:epQuota]...)
	return out
}
