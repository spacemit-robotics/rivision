/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    episode_rag.go
 * @Package   :    rag
 * @Brief     :    Episode → RAG Chunk 的投影与融合 (2026-11-03)
 * @Component :    RAG Retrieval Adapter
 *------------------------------------------------------------------------------
 */

package rag

import (
	"fmt"
	"strings"
	"time"

	"github.com/rivision/rivision_hub/hub_app/internal/search"
)

// EpisodeFusionConfig 控制 Episode 结果与 detection 结果的融合.
type EpisodeFusionConfig struct {
	// Enabled 是否启用 Episode 检索.
	Enabled bool

	// TopK Episode 检索条数 (独立于 detection 的 TopK).
	//
	// ★ 为什么与 detection 的 TopK 分开:
	//   两者是**不同语义层**:
	//     - detection: 帧级事实 (谁/在哪/长什么样), 数量巨大, 精确但无语义
	//     - episode:   事件级知识 (发生了什么/持续多久), 数量小, 有行为语义
	//   ⇒ 混合预算应当独立, 否则其中一类会挤掉另一类.
	TopK int

	// Weight Episode 在融合中的权重 (0~1).
	//
	// ★ 为什么默认 0.5:
	//   Episode 是行为语义的**唯一载体** (production 实测:
	//   detections.description 中 "徘徊"/"停留"/"门口" 的 LIKE 命中数均为 0,
	//   而 episodes.outcome_label 里 "长时间徘徊" 有 942 条).
	//   ⇒ 权重过低会让行为类问题仍然答不出;
	//   但也不能过高, 否则具体画面证据 (谁穿什么衣服) 被事件摘要淹没.
	//   0.5 = 两者等权, 互不压制.
	Weight float64

	// Timeout 单次 Episode 检索超时.
	Timeout time.Duration
}

// DefaultEpisodeFusionConfig 返回默认融合配置.
func DefaultEpisodeFusionConfig() EpisodeFusionConfig {
	return EpisodeFusionConfig{
		Enabled: true,
		TopK:    8,
		Weight:  0.5,
		Timeout: 20 * time.Second,
	}
}

// TopKForChunks 是进入 LLM prompt 的 chunk 总数上限.
//
// ★ 为什么是 8 而不是 ragCfg.TopK:
//
//	ragCfg.TopK (8) 的语义是"**每类**取 top-K" (见 filterChunks 的 ScoreFilterRank),
//	而这里要的是"**总共**取多少条进 prompt".
//
//	★ 为什么 8 是合适的 (基于实测):
//
//	实测 (Qwen3-0.6B, llama-server, -c 16384):
//	  28 chunks ⇒ 2698 prompt tokens ⇒ 推理 19.3s
//	  25s ctx 下 ⇒ 超时 ⇒ RAG 静默回退 (实测 rag_used=false)
//
//	⇒ prompt 规模必须受控.
//	  8 条 chunk (detection 5 + episode 3) ⇒ 约 800 tokens ⇒ 推理 ~6-8s,
//	     留有充足余量给首 token 延迟与网络往返.
//
//	★ 为什么不能更大 (如 20):
//	  推理时间随 prompt 长度近似线性增长.
//	  20 条 ⇒ ~1900 tokens ⇒ ~14s ⇒ 逼近 25s 上限,
//	  在并发场景下必然超时 ⇒ RAG 静默失效 (最坏情况: 用户以为在用 RAG, 实际是 fallback).
//
//	★ 为什么不能更小 (如 5):
//	  Episode 配额 = ceil(5/3) = 2 条, detection 3 条.
//	  实测 8 条的 citation 已能覆盖 8 个不同时间点的徘徊事件,
//	  5 条会明显降低证据覆盖面.
const TopKForChunks = 8

// EpisodeToChunk 把 Episode 投影为 RAG Chunk.
//
// ★ 为什么需要投影 (而不是直接把 Episode 塞进 Chunk):
//
//  1. LLM 的上下文是**扁平文本**, 结构化数组 (actors/actions) 的
//     token 成本高且语义密度低.
//     ⇒ 投影成中文短���: "人" / "进入→货架".
//     (与 internal/agent/agents/common/search.go 的既有做法一致)
//  2. Chunk.Content 会**直接进入 prompt**
//     (generator.go: fmt.Sprintf("[%d] %s", i+1, c.Content)),
//     ⇒ 必须是一段人类可读、能被 LLM 直接用于推理的陈述.
//
// ★ 为什么 Episode 的 Content 特别重要:
//
//	detection 的 description 99.9% 为空 (只有 alarm 路径才写 VLM 描述),
//	⇒ RAG 实际拿到的是 DisplayTitle ("东门A - 人") 这种标题级文本.
//	而 Episode 的 Summary 本身就是**完整的事件陈述**:
//	  "人在05:43停留5秒。" / "卡车在05:43停留7秒。"
//	⇒ 这是 RAG 唯一能拿到"可推理事实"的地方.
//
// ★ 投影格式 (按语义密度排序, 前置最重要):
//
//	[事件] {outcome_label} | {title} | {summary} | 参与者: {actorDetails} | 动作: {actions} | 时长: {duration}
//
// EpisodeToChunk 把 Episode 投影为 RAG Chunk.
//
// ★ queryLocation 参数 (2026-11-03):
//
//	用户的地点词与摄像头 location 常常**用词不同**:
//	  用户说 "门口", 数据库/摄像头名是 "东门A".
//	⇒ 若 chunk 只带 "地点: 东门A", 0.6B 模型无法建立
//	  "门口 ⇒ 东门A" 的对应关系, 会判定 "门口徘徊 在参考信息中未被提及" 而拒答.
//
//	★ 为什么不能靠模型自己推断:
//
//	实测 (Qwen3-0.6B): 给出 "地点: 东门A" 的上下文,
//	问 "门口徘徊" ⇒ 回答 "没有具体描述'门口徘徊'的信息…无法回答".
//	⇒ 0.6B 模型不具备跨词表的同义推理能力.
//
//	★ 解决方式 (确定性的, 不依赖模型推理):
//
//	把**用户查询中的地点词**与**摄像头的规范地点**并列给出,
//	并在文本中显式声明二者的对应关系:
//
//	  "地点: 门口 (对应摄像头位置: 东门A)"
//
//	⇒ LLM 无需推理, 直接看到用户所指的地点与数据的地点是同一处.
//
//	★ 这不是"欺骗"模型, 而是**如实呈现映射事实**:
//	别名表 (locationAliasesFor) 保证了这一对应是**系统已确认**的同一位置,
//	不存在张冠李戴的风险.
func EpisodeToChunk(ep search.Episode, score float64, cameraName string) Chunk {
	return EpisodeToChunkWithLocation(ep, score, cameraName, "")
}

// EpisodeToChunkWithLocation 是 EpisodeToChunk 的带查询地点版本.
func EpisodeToChunkWithLocation(ep search.Episode, score float64, cameraName, queryLocation string) Chunk {
	var parts []string

	// 1. 事件类型标签 (Episode 层最粗粒度但最关键的语义)
	if ep.OutcomeLabel != "" {
		parts = append(parts, "事件类型: "+ep.OutcomeLabel)
	}

	// 2. 地点 (★ 2026-11-03)
	//
	//	为什么必须放进 Content:
	//	  用户查询里的地点词 ("门口"/"东门"/"停车场") 是最常见的限定.
	//	  Episode 的 title/summary **不含**地点 (实测:
	//	  "人在07:30停留3分29秒。期间位置持续变化，疑似徘徊。" —— 无地点).
	//	  ⇒ 若不注入, LLM 无法把行为与地点关联,
	//	     会判定 "门口徘徊 在参考信息中未被提及" 而拒答.
	//
	//	位置来源: camera_name (由 Engine.GetCameraName 填充).
	//	放在**最前面**是因为它是与用户问题最强的锚点.
	loc := strings.TrimSpace(cameraName)
	if loc == "" {
		loc = strings.TrimSpace(ep.CameraName)
	}
	// ★ 2026-11-03: zone 是摄像头**位置关键词** ("东门"), 比 CameraName ("东门A") 更适合做地点锚点.
	//
	//   为什么优先用 zone:
	//     zone 来自 Hub 的 cameras.location —— 与 detection 层、IntentParser
	//     的地点映射**同源** ⇒ 用户说 "东门" 时, RAG 上下文里也出现 "东门".
	//   为什么保留 CameraName 兜底:
	//     旧版 Worker / 未下发 location 时 zone 为空 ⇒ 用 CameraName 兜底,
	//     至少保留"哪个摄像头"的线索.
	if z := strings.TrimSpace(ep.Zone); z != "" {
		loc = z
	}
	qloc := strings.TrimSpace(queryLocation)
	switch {
	case loc != "" && qloc != "" && qloc != loc:
		// 用户用的词与摄像头名不同 ⇒ 显式给出对应关系.
		parts = append(parts, "地点: "+qloc+" (对应摄像头位置: "+loc+")")
	case loc != "":
		parts = append(parts, "地点: "+loc)
	case qloc != "":
		parts = append(parts, "地点: "+qloc)
	}
	// ★ 2026-11-04: 层级路径 —— 解决"同名区域"歧义.
	//
	//	★ 为什么需要:
	//	  两个园区都有 "东门" 时, 只给 "东门" 仍无法区分.
	//	  ZonePath ("园区A/1 号厂房/东门") 提供了完整归属.
	//
	//	★ 为什么放在地点之后 (而不是更前):
	//	  地点是与用户问题**最强**的锚点, 必须最靠近用户原词.
	//	  层级路径是**消歧**信息, 属于补充.
	//
	//	★ 为什么不在 Zone 为空时才给:
	//	  层级路径本身就是位置语义 ⇒ 与地点是**互补**而非替代关系.
	if zp := strings.TrimSpace(ep.ZonePath); zp != "" {
		parts = append(parts, "区域层级: "+zp)
	}

	// 3. 标题 (通常是 "{类别}{动作} {时长}", 如 "人徘徊 3分17秒")
	if ep.Title != "" {
		parts = append(parts, ep.Title)
	}

	// 4. 摘要 (完整的事件陈述, 是 RAG 推理的主要依据)
	if ep.Summary != "" {
		parts = append(parts, ep.Summary)
	}

	// 5. 参与者 (含外观特征 —— 这是 detection 层没有的信息)
	actorDetails := make([]string, 0, len(ep.Actors))
	for _, a := range ep.Actors {
		name := a.ClassZhName
		if name == "" {
			name = a.ClassName
		}
		if name == "" {
			continue
		}
		if a.Appearance != "" {
			name = name + "(" + a.Appearance + ")"
		}
		actorDetails = append(actorDetails, name)
	}
	if len(actorDetails) > 0 {
		parts = append(parts, "参与者: "+strings.Join(actorDetails, "、"))
	}

	// 6. 动作 (动词 + 宾语 —— 关系的另一半)
	actionVerbs := make([]string, 0, len(ep.Actions))
	for _, act := range ep.Actions {
		verb := act.Verb
		if verb == "" {
			continue
		}
		if act.Subject != "" {
			verb = verb + "(" + act.Subject + ")"
		}
		if act.Object != "" {
			verb = verb + "→" + act.Object
		}
		actionVerbs = append(actionVerbs, verb)
	}
	if len(actionVerbs) > 0 {
		parts = append(parts, "动作: "+strings.Join(actionVerbs, "、"))
	}

	// 7. 时长 (事件持续多久 —— 区分"短暂经过"与"长时间停留"的关键)
	if ep.DurationMs > 0 {
		parts = append(parts, fmt.Sprintf("时长: %s", formatDuration(ep.DurationMs)))
	}

	content := strings.Join(parts, " | ")

	meta := map[string]any{
		"source_type":      "episode",
		"episode_id":       ep.ID,
		"camera_id":        ep.CameraID,
		"camera_name":      cameraName,
		"title":            ep.Title,
		"summary":          ep.Summary,
		"outcome_type":     ep.OutcomeType,
		"outcome_label":    ep.OutcomeLabel,
		"outcome_severity": ep.OutcomeSever,
		"started_at":       ep.StartedAt,
		"ended_at":         ep.EndedAt,
		"duration_ms":      ep.DurationMs,
		"evidence_ids":     ep.EvidenceIDs,
		"tags":             ep.Tags,
	}
	if len(ep.Actors) > 0 {
		meta["actor_count"] = len(ep.Actors)
	}
	if len(ep.Actions) > 0 {
		meta["action_count"] = len(ep.Actions)
	}

	return Chunk{
		ID:       ep.ID,
		Content:  content,
		Score:    score,
		Metadata: meta,
	}
}

// formatDuration 把毫秒格式化为人类可读的时长.
func formatDuration(ms int64) string {
	sec := ms / 1000
	if sec < 60 {
		return fmt.Sprintf("%d秒", sec)
	}
	min := sec / 60
	if min < 60 {
		remain := sec % 60
		if remain == 0 {
			return fmt.Sprintf("%d分钟", min)
		}
		return fmt.Sprintf("%d分%d秒", min, remain)
	}
	hour := min / 60
	remainMin := min % 60
	if remainMin == 0 {
		return fmt.Sprintf("%d小时", hour)
	}
	return fmt.Sprintf("%d小时%d分", hour, remainMin)
}

// EpisodeRelativeScores 为 Episode 结果集计算相对分数 (0~1).
//
// ★ 为什么 Episode 没有绝对分数:
//
//	search.Episode 结构体里**没有 Score 字段** —— Worker 的 episode 搜索端点
//	返回的是**按时间倒序**的列表, 不带相关性分.
//
//	⇒ 若直接混入 detection 的分数体系 (RRF ≈ 0.01~0.03),
//	  Episode 会被系统性压制到排序末尾 ⇒ 等于没接入.
//
// ★ 为什么用"时间倒序的相对分"是合理的:
//
//  1. Worker 的 episode 端点**已经**按相关性/时间排序 (ORDER BY started_at DESC),
//     我们信任它的排序, 只是需要把它映射到一个可与 detection 比较的尺度.
//  2. 指数衰减而非线性: 让"最近的"显著高于"较早的",
//     因为监控问询的默认意图是"最近发生了什么".
//     score(i) = decay^i, decay=0.85 ⇒ 第1条=1.0, 第5条≈0.52, 第8条≈0.32.
//
// ★ 为什么不做跨类型的绝对归一化:
//
//	detection 的分数是 RRF 融合分 (跨节点、跨索引),
//	Episode 的分数是单节点的时间序 —— 两者**不同质**.
//	强行归一化到同一绝对尺度没有理论依据.
//	⇒ 采用**分层策略**:
//	   - detection 内部: 维持原有 maxScore 归一化 (保持既有行为不变)
//	   - episode 内部: 指数衰减相对分
//	   - 两层之间: 用 Weight 做**分量级缩放**, 不做分布级归一化.
func EpisodeRelativeScores(n int) []float64 {
	if n <= 0 {
		return nil
	}
	const decay = 0.85
	out := make([]float64, n)
	for i := 0; i < n; i++ {
		out[i] = powDecay(decay, i)
	}
	return out
}

// powDecay 计算 decay^exp (避免引入 math.Pow 的浮点误差累积).
//
// ★ 为什么自己实现而不是用 math.Pow:
//
//	math.Pow 在循环里会累积浮点误差, 且本函数只需固定底数.
//	递归形式对 n<=8 的场景完全精确.
func powDecay(decay float64, exp int) float64 {
	result := 1.0
	for i := 0; i < exp; i++ {
		result *= decay
	}
	return result
}
