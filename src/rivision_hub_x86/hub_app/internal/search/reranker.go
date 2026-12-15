/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    reranker.go
 * @Brief     :    LLM-based reranker for the top-K federated search results.
 * @History   :
 *    2026-08-10 注释补全
 *------------------------------------------------------------------------------
 */

package search

import (
	"context"
	"fmt"
	"log/slog"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/rivision/rivision_hub/hub_app/pkg/llm"
)

const (
	// RerankTopK is the number of top results that are reranked by the LLM.
	RerankTopK     = 20  // 从 Top-K 中重排（避免过度消耗 LLM token）
	// RerankMaxTokens caps the LLM response length when collecting scores.
	RerankMaxTokens = 512
)

// CameraMetadata stores metadata about a camera used for contextual reranking.
type CameraMetadata struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Location    string `json:"location"`
	GroupID     string `json:"group_id"`
	Description string `json:"description"`
}

// RerankContext aggregates the context used by the contextual reranker.
type RerankContext struct {
	// Query 用户查询
	Query string
	// CameraMeta 摄像头元数据映射 (camera_id → CameraMetadata)
	CameraMeta map[string]*CameraMetadata
	// UserHistory 用户历史查询 (最近 5 条)
	UserHistory []string
	// TimeContext 时间上下文: "工作日" / "周末" / "节假日"
	TimeContext string
	// SessionContext 多轮对话上下文 (最近 3 轮)
	SessionContext []string
}

// LLMReranker reranks the top-K federated search results using a Hub-side
// llama-server text-only LLM.
type LLMReranker struct {
	llmClient *llm.Client
	logger    *slog.Logger
	// RRF vs LLM blending weights, defaults to RRF=0.6, LLM=0.4
	rrfWeight float32
	llmWeight float32
}

// NewLLMReranker creates an LLMReranker.
//
// llmClient is normally obtained from hub_llm.Manager.Client(); passing nil
// enables graceful degradation (skipping rerank).
func NewLLMReranker(llmClient *llm.Client) *LLMReranker {
	return &LLMReranker{
		llmClient: llmClient,
		logger:    slog.Default(),
		rrfWeight: 0.6,
		llmWeight: 0.4,
	}
}

// LLMClient returns the underlying LLM client (may be nil).
func (r *LLMReranker) LLMClient() *llm.Client {
	return r.llmClient
}

// SetWeights configures the RRF vs LLM blending ratio.
func (r *LLMReranker) SetWeights(w RerankWeights) {
	rrf := w.RRFWeight
	llm := w.LLMWeight
	if rrf < 0 {
		rrf = 0
	}
	if llm < 0 {
		llm = 0
	}
	total := rrf + llm
	if total > 0 {
		r.rrfWeight = rrf / total
		r.llmWeight = llm / total
	} else {
		r.rrfWeight = 0.6
		r.llmWeight = 0.4
	}
}

// Rerank reranks the top-K results using the LLM.
//
// It takes the top-K items, prompts the LLM for relevance scores, merges
// them with the RRF scores, and returns the reordered results. If the
// LLM call fails, the original order is returned.
//
// The RRF vs LLM blending ratio defaults to RRF=0.6, LLM=0.4.
// Configure via NewLLMReranker + SetWeights, or via EngineOption WithRerankWeights.
//
// 修复 (2026-09-03): 加 10s 硬超时, 防止上游传 context.Background() 导致
// llama-server 卡死时搜索请求永久阻塞.
func (r *LLMReranker) Rerank(ctx context.Context, query string, results []UnifiedResult) []UnifiedResult {
	if r.llmClient == nil {
		return results
	}
	if len(results) == 0 {
		return results
	}

	// 兜底超时: 即使 ctx 是 background 也给一个硬上限.
	rctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()

	// 取 Top-K
	k := RerankTopK
	if len(results) < k {
		k = len(results)
	}
	topK := results[:k]
	remaining := results[k:]

	// 构建 prompt
	prompt := r.buildPrompt(query, topK)
	scores, err := r.callLLM(rctx, prompt)
	if err != nil {
		r.logger.Warn("LLM rerank failed, returning original order",
			"query", query, "error", err)
		return results
	}

	// 合并分数并 resort
	combined := r.mergeScores(topK, scores, remaining)
	return combined
}

// buildPrompt constructs the prompt sent to the LLM for relevance scoring.
//
// The results are grouped by detection class (person, vehicle, ...) so the
// LLM can reason about the result distribution.
func (r *LLMReranker) buildPrompt(query string, results []UnifiedResult) string {
	var sb strings.Builder

	// 角色设定
	sb.WriteString("你是一个视频搜索相关性评估助手。\n")
	sb.WriteString("给定查询: ")
	sb.WriteString(query)
	sb.WriteString("\n\n请评估每个结果与查询的相关性,返回 0-10 的分数:\n\n")

	// 按类别分组，便于 LLM 理解结果分布
	// 分类: person, vehicle, animal, fire, other
	typeGroup := make(map[string][]string)
	groupOrder := []string{"person", "vehicle", "animal", "fire", "other"}

	for i, res := range results {
		desc := res.Description
		if desc == "" {
			desc = res.ClassName
			if res.ClassZhName != "" {
				desc += " " + res.ClassZhName
			}
		}

		camera := res.CameraName
		if camera == "" {
			camera = res.CameraID
		}

		// 构建详细描述（含元数据）
		metaParts := []string{desc}
		if res.Score > 0 {
			metaParts = append(metaParts, fmt.Sprintf("置信度%.2f", res.Score))
		}
		if res.Timestamp > 0 {
			t := time.Unix(res.Timestamp, 0).Format("15:04:05")
			metaParts = append(metaParts, fmt.Sprintf("时间%s", t))
		}
		meta := strings.Join(metaParts, " | ")

		line := fmt.Sprintf("%d. [%s] %s", i+1, camera, meta)

		// 按类别分组
		class := classifyResult(res)
		if _, ok := typeGroup[class]; !ok {
			typeGroup[class] = []string{}
		}
		typeGroup[class] = append(typeGroup[class], line)
	}

	// 按类别顺序输出
	for _, class := range groupOrder {
		if lines, ok := typeGroup[class]; ok && len(lines) > 0 {
			label := map[string]string{
				"person":  "👤 人物检测",
				"vehicle": "🚗 车辆检测",
				"animal":  "🐾 动物检测",
				"fire":    "🔥 火焰检测",
				"other":   "📦 其他检测",
			}[class]
			sb.WriteString(label + ":\n")
			for _, line := range lines {
				sb.WriteString(line + "\n")
			}
			sb.WriteString("\n")
		}
	}

	sb.WriteString("只返回分数,格式: 分数1,分数2,... (用逗号分隔,无空格)")
	return sb.String()
}

// classifyResult maps a UnifiedResult to one of the predefined reranking
// categories: person, vehicle, animal, fire, or other.
func classifyResult(res UnifiedResult) string {
	class := strings.ToLower(res.ClassName)
	zhName := strings.ToLower(res.ClassZhName)

	// 人物
	if slices.Contains([]string{"person", "people", "human"}, class) ||
		slices.Contains([]string{"人", "行人", "人物"}, zhName) {
		return "person"
	}
	// 车辆
	if slices.Contains([]string{"car", "truck", "bus", "motorbike", "bicycle", "vehicle"}, class) ||
		slices.Contains([]string{"车", "汽车", "卡车", "公交", "摩托", "自行车"}, zhName) {
		return "vehicle"
	}
	// 动物
	if slices.Contains([]string{"dog", "cat", "bird", "animal"}, class) ||
		slices.Contains([]string{"狗", "猫", "鸟", "动物"}, zhName) {
		return "animal"
	}
	// 火焰
	if slices.Contains([]string{"fire", "smoke"}, class) ||
		slices.Contains([]string{"火", "火焰", "烟"}, zhName) {
		return "fire"
	}
	return "other"
}

// callLLM invokes the LLM to obtain relevance scores for the given prompt.
//
// It uses a two-turn format with a system prompt that defines the scoring
// scale and a user prompt that lists the query and results.
func (r *LLMReranker) callLLM(ctx context.Context, prompt string) ([]float32, error) {
	systemPrompt := `你是一个视频搜索相关性评估助手。

## 你的任务
根据用户查询，评估每个视频片段结果与查询的相关程度，返回 0-10 的评分。

## 评分量表（严格按此标准）

| 分数 | 含义 |
|------|------|
| 0-1  | 完全不相关，结果与查询毫无关系 |
| 2-3  | 弱相关，结果与查询有表面联系但语义不符 |
| 4-5  | 中等相关，结果部分匹配查询意图 |
| 6-7  | 强相关，结果基本符合查询，但有轻微不匹配 |
| 8-9  | 高度相关，结果准确匹配查询核心意图 |
| 10   | 完美匹配，结果完全符合查询的视觉/语义要求 |

## 评分维度（按权重）

1. **对象匹配** (权重最高): 结果中的物体/人物是否与查询指定的对象一致
   - "黑色汽车" 查询 → 检测到黑色车辆 → 高分
   - "行人" 查询 → 检测到车辆 → 低分

2. **颜色/特征匹配**: 查询指定的颜色或外观特征是否在结果中出现
   - "穿红衣服的人" → 结果中是蓝衣服 → 扣分

3. **位置/时间上下文**: 查询中指定的摄像头位置或时间段是否匹配
   - "东门" 查询 → 结果摄像头是东门 → 加分

4. **意图一致性**: 结果是否符合查询的隐含意图
   - "违停" → 静止车辆 → 高分；同一地点的正常行驶车辆 → 低分

## 输出格式
严格只返回分数，用逗号分隔，顺序与结果列表一一对应。
例如：7,8,5,9,6,3
不要输出任何解释、序号、换行或多余文字。`

	userPrompt := fmt.Sprintf(`## 用户查询
%s

## 待评估结果（按编号顺序）
%s

请根据评分量表输出分数（0-10整数或一位小数），只返回分数：`, extractQueryFromPrompt(prompt), extractResultsFromPrompt(prompt))

	req := &llm.ChatRequest{
		MaxTokens:   RerankMaxTokens,
		Temperature: 0.05, // 降低 temperature 提高一致性
		Messages: []llm.ChatMessage{
			{Role: "system", Content: systemPrompt},
			{Role: "user", Content: userPrompt},
		},
	}

	resp, err := r.llmClient.ChatCompletion(ctx, req)
	if err != nil {
		return nil, fmt.Errorf("llm call: %w", err)
	}
	if len(resp.Choices) == 0 {
		return nil, fmt.Errorf("no choices returned")
	}

	content := resp.Choices[0].Message.Content
	return r.parseScores(content, 0)
}

// extractQueryFromPrompt extracts the user query from a previously-built
// ranking prompt.
func extractQueryFromPrompt(prompt string) string {
	// prompt 格式: "你是一个视频搜索相关性评估助手。\n给定查询: xxx\n\n..."
	prefix := "给定查询: "
	if idx := strings.Index(prompt, prefix); idx >= 0 {
		start := idx + len(prefix)
		end := strings.Index(prompt[start:], "\n")
		if end > 0 {
			return strings.TrimSpace(prompt[start : start+end])
		}
		return strings.TrimSpace(prompt[start:])
	}
	return ""
}

// extractResultsFromPrompt extracts the result list portion of a
// previously-built ranking prompt.
func extractResultsFromPrompt(prompt string) string {
	// 跳过前两行（角色设定 + 查询），从第三行开始就是结果列表
	// 去掉末尾的"只返回分数"指令
	lines := strings.Split(prompt, "\n")
	var out []string
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			continue
		}
		// 跳过前两行非结果行
		if strings.HasPrefix(trimmed, "你是一个") ||
			strings.HasPrefix(trimmed, "给定查询:") ||
			strings.HasPrefix(trimmed, "请评估") ||
			strings.HasPrefix(trimmed, "只返回分数") {
			continue
		}
		out = append(out, trimmed)
	}
	return strings.Join(out, "\n")
}

// parseScores extracts a list of float scores from the LLM output.
//
// It tolerates extra leading characters, ensures each score is clamped to
// [0, 10], and returns one score per parsed token.
//
// 修复 (2026-09-03): 之前手写解析器存在两个 bug:
//   1. dot=false 在计数一位小数后立即置零, 导致只能存一位小数 (且 frac>0{} 是空块,
//      小数部分从未被加到 score). "7.5" → 解析为 7.
//   2. 开头 ReplaceAll("\n", "") 会把所有换行吃掉, 然后按 "," 切仍只有 1 段,
//      按 "\n" 切也只 1 段. 换行分隔的 LLM 输出永远被合并成 1 个 score.
// 修复: 用 strconv.ParseFloat 替换手写逻辑; 切分策略按 "," 优先, 失败再按
// 多种空白字符切.
func (r *LLMReranker) parseScores(content string, expected int) ([]float32, error) {
	// 切分: 优先按逗号, 然后按换行. 不要像之前那样把换行全部吃掉.
	parts := strings.Split(content, ",")
	if len(parts) == 1 {
		// 按换行/CR 切, 兼容 \n 和 \r\n
		parts = strings.FieldsFunc(content, func(r rune) bool {
			return r == '\n' || r == '\r'
		})
		if len(parts) == 1 {
			// 最后尝试按空白字符切
			parts = strings.Fields(content)
		}
	}

	scores := make([]float32, 0, len(parts))
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		// 去掉非数字前缀 (如 "1. 7.5" → "7.5" - 但要注意这本身格式已不规范,
		// 这里只截取连续数字/小数点/负号片段)
		p = extractFirstNumber(p)
		if p == "" {
			continue
		}
		// 用 strconv 解析浮点数, 正确处理小数和负数
		f, err := strconv.ParseFloat(p, 32)
		if err != nil {
			scores = append(scores, 0)
			continue
		}
		score := float32(f)
		// 截断到 [0, 10]
		if score > 10 {
			score = 10
		}
		if score < 0 {
			score = 0
		}
		scores = append(scores, score)
	}
	return scores, nil
}

// extractFirstNumber 从字符串中提取第一个连续的数字片段 (支持负号和小数点).
// 注意: "1.5" 中的小数点会与"1. 7.5"中的编号+点号混淆. 这里采用保守策略:
//   - 如果字符串是"数字+小数点" 形式 (如 "1.5"), 整个串就是数字
//   - 如果字符串是"数字+点号+空格+数字"形式 (如 "1. 7.5"), 编号不视为数字, 提取后半段
// 实现: 先去掉"纯数字+点号"作为编号前缀, 再提取剩余部分首个连续数字.
func extractFirstNumber(s string) string {
	s = strings.TrimSpace(s)
	// 去掉行首的编号前缀: "1. 7.5" → "7.5", "2. 8" → "8"
	// 编号格式: 1个或多个数字, 紧跟一个点号, 再紧跟空白字符.
	if i := strings.Index(s, "."); i > 0 && i < len(s)-1 && s[i+1] == ' ' {
		prefix := s[:i]
		if isAllDigits(prefix) {
			s = strings.TrimSpace(s[i+1:])
		}
	}
	// 提取连续的数字/小数点/负号
	var sb strings.Builder
	started := false
	for i, c := range s {
		if (c >= '0' && c <= '9') || c == '.' {
			if !started {
				started = true
			}
			sb.WriteRune(c)
		} else if c == '-' && !started && i+1 < len(s) && s[i+1] >= '0' && s[i+1] <= '9' {
			sb.WriteRune(c)
			started = true
		} else if started {
			break
		}
	}
	return sb.String()
}

// isAllDigits 检查字符串是否全为数字字符.
func isAllDigits(s string) bool {
	if s == "" {
		return false
	}
	for _, c := range s {
		if c < '0' || c > '9' {
			return false
		}
	}
	return true
}

// mergeScores combines RRF and LLM scores and returns the reordered results.
//
// The merged score is 0.6 * normalized_RRF + 0.4 * (LLM_score / 10).
func (r *LLMReranker) mergeScores(topK []UnifiedResult, llmScores []float32, remaining []UnifiedResult) []UnifiedResult {
	// 找 RRF 最大值 (用于归一化)
	var maxRRF float32
	for _, r := range topK {
		if r.Score > maxRRF {
			maxRRF = r.Score
		}
	}
	if maxRRF == 0 {
		maxRRF = 1
	}

	// 计算 Top-K 合并分数
	type scored struct {
		result  UnifiedResult
		score   float32
	}
	scoredResults := make([]scored, 0, len(topK))

	nScores := len(llmScores)
	for i, ur := range topK {
		normRRF := ur.Score / maxRRF
		var llmScore float32
		if i < nScores {
			llmScore = llmScores[i] / 10.0 // 归一化到 [0,1]
		}
		combined := r.rrfWeight*normRRF + r.llmWeight*llmScore

		ur.Score = combined
		scoredResults = append(scoredResults, scored{result: ur, score: combined})
	}

	// 从大到小排序
	for i := 0; i < len(scoredResults)-1; i++ {
		for j := i + 1; j < len(scoredResults); j++ {
			if scoredResults[j].score > scoredResults[i].score {
				scoredResults[i], scoredResults[j] = scoredResults[j], scoredResults[i]
			}
		}
	}

	// 重建结果
	out := make([]UnifiedResult, 0, len(topK)+len(remaining))
	for _, s := range scoredResults {
		out = append(out, s.result)
	}
	// 剩余结果追加 (保持原分数)
	out = append(out, remaining...)
	return out
}

// ContextualRerank reranks results using additional context such as camera
// metadata, user history, time context, and the session conversation.
//
// It falls back to the plain Rerank pipeline when the LLM call fails.
//
// 修复 (2026-09-03): 10s 硬超时兜底, 防止上游 context 缺失时阻塞.
func (r *LLMReranker) ContextualRerank(ctx context.Context, rerankCtx *RerankContext, results []UnifiedResult) []UnifiedResult {
	if r.llmClient == nil || len(results) == 0 {
		return results
	}

	// 兜底超时
	rctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()

	// 取 Top-K
	k := RerankTopK
	if len(results) < k {
		k = len(results)
	}
	topK := results[:k]
	remaining := results[k:]

	// 构建增强 prompt
	prompt := r.buildContextualPrompt(rerankCtx, topK)
	scores, err := r.callLLM(rctx, prompt)
	if err != nil {
		r.logger.Warn("contextual rerank failed, falling back to Rerank",
			"query", rerankCtx.Query, "error", err)
		return r.Rerank(ctx, rerankCtx.Query, results)
	}

	// 合并分数并 resort
	combined := r.mergeScores(topK, scores, remaining)
	return combined
}

// buildContextualPrompt constructs an enhanced prompt that includes camera
// metadata, user history, time context, and session context.
func (r *LLMReranker) buildContextualPrompt(ctx *RerankContext, results []UnifiedResult) string {
	var sb strings.Builder

	// 角色设定
	sb.WriteString("你是一个视频搜索相关性评估助手。\n\n")

	// 用户查询
	sb.WriteString("用户查询: ")
	sb.WriteString(ctx.Query)
	sb.WriteString("\n\n")

	// 时间上下文
	if ctx.TimeContext != "" {
		sb.WriteString("当前时间上下文: ")
		sb.WriteString(ctx.TimeContext)
		sb.WriteString("\n")
	}

	// 用户历史偏好
	if len(ctx.UserHistory) > 0 {
		sb.WriteString("用户历史查询偏好:\n")
		for i, h := range ctx.UserHistory {
			sb.WriteString(fmt.Sprintf("  %d. %s\n", i+1, h))
		}
		sb.WriteString("\n")
	}

	// 摄像头上下文
	if len(ctx.CameraMeta) > 0 {
		sb.WriteString("摄像头元数据:\n")
		for _, meta := range ctx.CameraMeta {
			if meta != nil {
				desc := meta.Description
				if desc == "" {
					desc = "无描述"
				}
				sb.WriteString(fmt.Sprintf("  [%s] %s - %s (%s)\n",
					meta.ID, meta.Name, meta.Location, desc))
			}
		}
		sb.WriteString("\n")
	}

	// 多轮对话上下文
	if len(ctx.SessionContext) > 0 {
		sb.WriteString("对话上下文 (最近对话):\n")
		for i, s := range ctx.SessionContext {
			sb.WriteString(fmt.Sprintf("  %d. %s\n", i+1, s))
		}
		sb.WriteString("\n")
	}

	// 待评估结果
	sb.WriteString("请评估每个结果与查询的相关性,考虑上述上下文信息。返回 0-10 的分数:\n\n")
	for i, result := range results {
		desc := result.Description
		if desc == "" {
			desc = result.ClassName
			if result.ClassZhName != "" {
				desc += " " + result.ClassZhName
			}
		}

		camera := result.CameraName
		if camera == "" {
			camera = result.CameraID
		}

		// 附加摄像头上下文
		cameraCtx := ""
		if ctx.CameraMeta != nil {
			if meta, ok := ctx.CameraMeta[result.CameraID]; ok && meta != nil {
				if meta.Location != "" {
					cameraCtx = fmt.Sprintf(" (位于%s)", meta.Location)
				}
			}
		}

		sb.WriteString(fmt.Sprintf("%d. [%s%s] %s\n", i+1, camera, cameraCtx, desc))
	}

	sb.WriteString("\n只返回分数,格式: 分数1,分数2,... (用逗号分隔,无空格)")
	return sb.String()
}

// InferTimeContext returns "周末" if the given time is a weekend, otherwise
// "工作日".
func InferTimeContext(t time.Time) string {
	weekday := t.Weekday()
	if weekday == time.Saturday || weekday == time.Sunday {
		return "周末"
	}
	return "工作日"
}

// GetUserHistory returns the most recent entries from the user's query
// history, up to the configured limit.
func GetUserHistory(history []string, limit int) []string {
	if len(history) <= limit {
		return history
	}
	return history[len(history)-limit:]
}
