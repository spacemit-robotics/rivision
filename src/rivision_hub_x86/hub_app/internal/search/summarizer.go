/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    summarizer.go
 * @Brief     :    LLM-based search result summarizer for RAG answers.
 *                 Generates natural language summaries from federated search results.
 *                 
 * @Features:
 *   - Timeline generation: chronological event narration
 *   - Statistics aggregation: object type counts
 *   - Anomaly detection: highlights low-confidence or suspicious events
 *   - Smart advice generation: actionable insights from search results
 *
 * @History:
 *    2026-08-12 Created - LLM-enhanced summary generation
 *------------------------------------------------------------------------------
 */
package search

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"time"

	"github.com/rivision/rivision_hub/hub_app/pkg/llm"
)

// Summarizer generates natural language summaries from search results using LLM.
type Summarizer struct {
	llmClient  *llm.Client
	logger     *slog.Logger
	maxResults int // Maximum results to include in prompt
}

// NewSummarizer creates a new Summarizer with the given LLM client.
func NewSummarizer(llmClient *llm.Client) *Summarizer {
	return &Summarizer{
		llmClient:  llmClient,
		logger:     slog.Default(),
		maxResults: 20, // Limit results to keep prompt manageable
	}
}

// SummaryRequest contains the input for generating a summary.
type SummaryRequest struct {
	Query        string
	Results      []UnifiedResult
	Intent       *ParsedIntent
	NodesQueried int
	SearchTimeMs int64
}

// SummaryResponse contains the generated summary.
type SummaryResponse struct {
	Timeline   string            // Timeline narration
	Stats      map[string]int   // Statistics (object type counts)
	Highlights []string          // Highlights/anomalies
	Advice     string            // Actionable advice
	RawLLM     string            // Raw LLM output (for debugging)
}

// GenerateSummary creates a natural language summary from search results.
// Returns error if LLM is unavailable (graceful degradation).
func (s *Summarizer) GenerateSummary(ctx context.Context, req *SummaryRequest) (*SummaryResponse, error) {
	if s.llmClient == nil {
		return nil, fmt.Errorf("LLM client not available")
	}

	if len(req.Results) == 0 {
		// ★★★ P0 FIX (2026-10-15, bug #video-summary-empty-results):
		//   现象: 首页"今天有什么事情发生？" 0 results 时, timeline 显示
		//         "没有找到与 '今天' 相关的结果" — 把 LLM 截断后的 cleaned_query
		//         当成 query 显示, 误导用户.
		//   修复: 根据 intent 给出友好兜底文案, 不再暴露 cleaned_query.
		intentStr := ""
		if req.Intent != nil {
			intentStr = req.Intent.Intent
		}
		var timeline, advice string
		switch intentStr {
		case "summary_search":
			timeline = "当前时间范围内未检测到事件。"
			advice = "请检查摄像头是否在线或稍后再试。"
		case "anomaly_check":
			timeline = "当前时间范围内未发现异常事件，系统运行正常。"
			advice = "建议持续监控关键区域。"
		default:
			timeline = "当前时间范围内未找到相关检测记录。"
			advice = "请尝试调整查询条件或扩大时间范围。"
		}
		return &SummaryResponse{
			Timeline:   timeline,
			Stats:      map[string]int{},
			Highlights: []string{},
			Advice:     advice,
			RawLLM:     "",
		}, nil
	}

	// Build LLM prompt
	prompt := s.buildSummaryPrompt(req)

	// Call LLM. Model field is intentionally left empty so the Client's
	// defaultModel (configured via HubAIManager) fills in. 修复历史: 之前
	// 这里硬编码 "qwen3.5-4b" 是 typo (Qwen3 系列没有 3.5-4b), 会导致
	// llama-server 返回 model_not_found 错误, Summarizer 路径必失败.
		chatReq := &llm.ChatRequest{
		MaxTokens:   600,
		Temperature: 0.3, // Low temperature for stable output
		Messages: []llm.ChatMessage{
			{Role: "system", Content: "你是一个视频分析助手，负责根据视频检测结果生成简洁的中文摘要。\n\n" +
				"严格规则：\n" +
				"1. 必须只输出标准 JSON，不要输出任何 Markdown 代码块包裹 (不要 ```json 包裹)。\n" +
				"2. timeline 必须是纯文本自然语言句子，**禁止**在 timeline 字段里嵌套 JSON。\n" +
				"3. 不要输出解释、备注、标题等额外文字。\n" +
				// ★ P0 FIX (2026-10-08, bug #video-summary-placeholder-leak):
				//   显式禁止 LLM 把 prompt 中的占位示例值当作默认值输出.
				"4. 严禁照抄 prompt 中的占位示例值 (如 \"<填入实际内容>\" / \"3-5 句话\" / \"1-2 句建议\").\n" +
				"   必须根据上方\"## 检测时间线\"和\"## 分类统计\"中的真实数据生成实际内容。\n" +
				"5. 输出形如：{\"timeline\":\"...实际叙述...\",\"stats\":{\"person\": 5, ...},\"highlights\":[\"实际亮点1\",\"实际亮点2\"],\"advice\":\"实际建议\"}"},
			{Role: "user", Content: prompt},
		},
	}

	resp, err := s.llmClient.ChatCompletion(ctx, chatReq)
	if err != nil {
		s.logger.Warn("LLM summarization failed", "error", err)
		return nil, fmt.Errorf("LLM call failed: %w", err)
	}

	if len(resp.Choices) == 0 {
		return nil, fmt.Errorf("no LLM response choices")
	}

	content := resp.Choices[0].Message.Content

	// Parse LLM output
	return s.parseLLMResponse(content, req)
}

// buildSummaryPrompt constructs the prompt for LLM summarization.
func (s *Summarizer) buildSummaryPrompt(req *SummaryRequest) string {
	var sb strings.Builder

	sb.WriteString("## 用户查询\n")
	sb.WriteString(req.Query + "\n\n")

	// Result count summary
	cameraCount := len(uniqueCameras(req.Results))
	sb.WriteString(fmt.Sprintf("## 搜索统计\n"))
	sb.WriteString(fmt.Sprintf("- 共找到 %d 条检测记录\n", len(req.Results)))
	sb.WriteString(fmt.Sprintf("- 覆盖 %d 个摄像头\n", cameraCount))
	sb.WriteString(fmt.Sprintf("- 查询耗时 %dms\n\n", req.SearchTimeMs))

	// Intent info if available
	if req.Intent != nil {
		if req.Intent.Location != "" {
			sb.WriteString(fmt.Sprintf("- 关注区域: %s\n", req.Intent.Location))
		}
		if req.Intent.Intent != "" {
			sb.WriteString(fmt.Sprintf("- 意图类型: %s\n", req.Intent.Intent))
		}
	}
	sb.WriteString("\n")

	// Sort results by timestamp
	sorted := make([]UnifiedResult, len(req.Results))
	copy(sorted, req.Results)
	sort.Slice(sorted, func(i, j int) bool {
		return sorted[i].Timestamp < sorted[j].Timestamp
	})

	// Limit results
	if len(sorted) > s.maxResults {
		sorted = sorted[:s.maxResults]
	}

	sb.WriteString("## 检测时间线\n")
	for i, r := range sorted {
		ts := time.Unix(r.Timestamp, 0).Format("15:04")
		
		camera := r.CameraName
		if camera == "" {
			camera = "摄像头" + shortID(r.CameraID)
		}

		desc := s.getDescription(r)
		
		// Detect anomalies
		alert := ""
		if s.isAnomaly(r) {
			alert = " ⚠️需关注"
		}

		scoreStr := ""
		if r.Score > 0 {
			scoreStr = fmt.Sprintf("(置信度%.0f%%)", r.Score*100)
		}

		sb.WriteString(fmt.Sprintf("%d. [%s] %s - %s%s %s\n",
			i+1, ts, camera, desc, scoreStr, alert))
	}

	if len(req.Results) > s.maxResults {
		sb.WriteString(fmt.Sprintf("... 还有 %d 条记录未显示\n", len(req.Results)-s.maxResults))
	}

	sb.WriteString("\n## 分类统计\n")
	
	// Category statistics
	classCount := make(map[string]int)
	for _, r := range req.Results {
		class := s.getClassName(r)
		classCount[class]++
	}
	
	// Sort by count descending
	type classStat struct {
		name  string
		count int
	}
	var stats []classStat
	for class, count := range classCount {
		stats = append(stats, classStat{name: class, count: count})
	}
	sort.Slice(stats, func(i, j int) bool {
		return stats[i].count > stats[j].count
	})
	
	for _, cs := range stats {
		sb.WriteString(fmt.Sprintf("- %s: %d 条\n", cs.name, cs.count))
	}

	sb.WriteString("\n## 输出要求\n")
	sb.WriteString("请基于上述真实数据生成简洁的中文摘要，按以下 JSON 格式输出。**只输出 JSON**，不要任何 Markdown 包裹，不要任何额外文字：\n\n")
	// ★ P0 FIX (2026-10-08, bug #video-summary-placeholder-leak):
	//   现象: 之前 prompt 用 few-shot 示例 `"timeline":"3-5 句话的时间线叙述"` 等
	//         占位文本作示例值, Qwen 0.6B 在 JSON 模式不稳定时直接照抄示例值,
	//         导致前端 highlight 出现 "3-5 句话的时间线叙述", advice 出现
	//         "1-2 句简洁的建议" 等无效占位文本.
	//   修复: 示例值改为 `<填入实际内容>` 形式的明确占位符,
	//         并在前面加 "禁止照抄示例值" 的硬约束, 减少 LLM 抄模板概率.
	sb.WriteString(`{"timeline":"<2-4 句自然语言, 按时间顺序叙述检测事件>","stats":{"<类别名>": <数量>}, "highlights":["<3-8 个字的亮点, 例: 三个入口均检测到人员>"],"advice":"<1-2 句可操作的建议>"}`)

	return sb.String()
}

// getDescription extracts a readable description from a result.
func (s *Summarizer) getDescription(r UnifiedResult) string {
	if r.Description != "" {
		return r.Description
	}
	if r.ClassZhName != "" {
		return r.ClassZhName
	}
	if r.ClassName != "" {
		return r.ClassName
	}
	return "检测对象"
}

// getClassName extracts the class name for statistics.
func (s *Summarizer) getClassName(r UnifiedResult) string {
	if r.ClassZhName != "" {
		return r.ClassZhName
	}
	if r.ClassName != "" {
		return r.ClassName
	}
	return "其他"
}

// isAnomaly detects if a result is anomalous.
func (s *Summarizer) isAnomaly(r UnifiedResult) bool {
	// Low confidence
	if r.Score > 0 && r.Score < 0.5 {
		return true
	}

	// Suspicious keywords in description
	desc := strings.ToLower(r.Description + " " + r.ClassName + " " + r.ClassZhName)
	suspiciousKeywords := []string{
		"异常", "可疑", "陌生人", "入侵", "闯入", "违停", "违规",
		"anomaly", "stranger", "intrusion", "suspicious", "unknown",
	}
	for _, kw := range suspiciousKeywords {
		if strings.Contains(desc, kw) {
			return true
		}
	}
	return false
}

// shortID returns a shortened ID for display.
func shortID(id string) string {
	if len(id) > 8 {
		return id[:8]
	}
	return id
}

// uniqueCameras returns unique camera IDs from results.
func uniqueCameras(results []UnifiedResult) []string {
	seen := make(map[string]bool)
	var cameras []string
	for _, r := range results {
		if !seen[r.CameraID] {
			seen[r.CameraID] = true
			cameras = append(cameras, r.CameraID)
		}
	}
	return cameras
}

// parseLLMResponse parses the LLM output JSON.
//
// Strategy:
//  1. 先剥除 markdown ```json ... ``` 包裹（Qwen3-0.6B 模型常输出 markdown 代码块）
//  2. 提取第一个 JSON object 解析
//  3. 解析失败时，把原始文本作为 timeline 返回（不嵌套 JSON）
//  4. 当结果为 0 条时，给出明确的"暂无摘要"兜底而非 LLM 自由文本
func (s *Summarizer) parseLLMResponse(content string, req *SummaryRequest) (*SummaryResponse, error) {
	if len(req.Results) == 0 {
		return &SummaryResponse{
			Timeline:   "没有找到与 '" + req.Query + "' 相关的结果。",
			Stats:      map[string]int{},
			Highlights: []string{},
			Advice:     "请尝试调整查询条件或扩大时间范围。",
			RawLLM:     content,
		}, nil
	}

	// 1. 剥离 markdown json 包裹 (Qwen 0.6B 经常输出 ```json {...} ``` 格式)
	cleaned := stripMarkdownJSON(content)

	// 2. 提取 JSON object
	start := strings.Index(cleaned, "{")
	end := strings.LastIndex(cleaned, "}") + 1
	if start == -1 || end == 0 {
		// LLM 没返回 JSON, 用原始 cleaned 文本作为 timeline
		return s.fallbackResponse(cleaned, req), nil
	}

	jsonStr := cleaned[start:end]

	// ★ P0 FIX (2026-10-08, bug #timeline-nested-json):
	//   现象: Qwen 0.6B 在 JSON 模式不稳定时, 会把整个 JSON 结构嵌套进
	//         timeline 字段, 形如: {"timeline": {"timeline": "实际时间线", ...}}
	//         用固定 struct 做 json.Unmarshal 时, timeline 字段是 string 类型,
	//         遇到 object 类型的 JSON 值 → unmarshal 失败 → 整个 raw JSON 文本
	//         传入 sanitizeTimeline → 无限递归.
	//   修复: 第一层改用 map[string]interface{} 做解析 (类型安全),
	//         然后根据各字段的实际类型提取:
	//           timeline 字段类型可能是 string 或 object/array (递归到 sanitizeTimeline)
	//           stats 字段类型可能是 map 或 array (统一 buildStats 兜底)
	//           highlights 字段类型可能是 array 或 string (统一 extractHighlights 兜底)
	//           advice 字段类型可能是 string 或其他
	var outer map[string]interface{}
	if err := json.Unmarshal([]byte(jsonStr), &outer); err != nil {
		s.logger.Warn("Failed to parse LLM JSON response (outer)", "error", err, "content", content)
		return s.fallbackResponse(cleaned, req), nil
	}

	// 提取 timeline: 可能是 string/object/array, 统一传给 sanitizeTimeline 处理
	var rawTimeline string
	if tl, ok := outer["timeline"]; ok && tl != nil {
		switch v := tl.(type) {
		case string:
			rawTimeline = v
		case map[string]interface{}, []interface{}:
			// object/array → 序列化为字符串再处理
			if bytes, err := json.Marshal(v); err == nil {
				rawTimeline = string(bytes)
			}
		default:
			rawTimeline = fmt.Sprintf("%v", v)
		}
	}

	// 提取 stats: 可能是 map 或其他, buildStats 兜底
	var rawStats map[string]interface{}
	if stats, ok := outer["stats"]; ok && stats != nil {
		if m, ok := stats.(map[string]interface{}); ok {
			rawStats = m
		}
	}

	// 提取 highlights: 可能是 array 或 string, extractHighlights 兜底
	var rawHighlights []interface{}
	if hl, ok := outer["highlights"]; ok && hl != nil {
		if arr, ok := hl.([]interface{}); ok {
			rawHighlights = arr
		}
	}

	// 提取 advice
	var rawAdvice string
	if adv, ok := outer["advice"]; ok && adv != nil {
		if s, ok := adv.(string); ok {
			rawAdvice = s
		}
	}

	// sanitizeTimeline 处理嵌套 JSON (string/object/array 都正确处理)
	timeline := sanitizeTimeline(rawTimeline, req)

	// stats: 尝试从 rawStats 构建 map[string]int
	stats := buildStatsFromInterface(rawStats, req.Results)

	// highlights: 提取 string 列表
	highlights := extractHighlightsFromInterface(rawHighlights)

	// advice: 非空则用, 否则兜底
	advice := rawAdvice
	if advice == "" {
		advice = "基于上述检测结果的分析。"
	}

	return &SummaryResponse{
		Timeline:   timeline,
		Stats:      stats,
		Highlights: highlights,
		Advice:     advice,
		RawLLM:     content,
	}, nil
}

// stripMarkdownJSON 去除 LLM 输出中常见的 ```json ... ``` 包裹
func stripMarkdownJSON(s string) string {
	s = strings.TrimSpace(s)

	// 去除前缀 ```json 或 ```
	s = strings.TrimPrefix(s, "```json")
	s = strings.TrimPrefix(s, "```JSON")
	s = strings.TrimPrefix(s, "```")

	// 去除后缀 ```
	if strings.HasSuffix(s, "```") {
		s = strings.TrimSuffix(s, "```")
	}
	return strings.TrimSpace(s)
}

// SanitizeTimeline is the exported version of sanitizeTimeline for use by external callers
// (e.g. handlers.go generateAnswer). See sanitizeTimeline for full documentation.
func SanitizeTimeline(timeline string, results []UnifiedResult) string {
	req := &SummaryRequest{Results: results}
	return sanitizeTimeline(timeline, req)
}

// sanitizeTimeline 防止 timeline 字段被 LLM 错填为 JSON 字符串.
//
// 现象: Qwen3-0.6B 在 JSON 模式不稳定时, 会把整个 JSON 嵌套到 timeline 里,
//       形如: "timeline": "{\"timeline\": \"...实际时间线...\", \"stats\": {...}}"
//       此时 timeline 的值是 JSON 对象的序列化文本 (带双引号和转义).
// 处理策略 (递归 + 多重兜底):
//   1. 递归解析: 若 timeline 字符串本身是 JSON object, unmarshal 提取 nested.timeline.
//   2. 递归解析: 若 nested.timeline 仍是 JSON object (多层嵌套), 继续递归.
//   3. 类型宽松: 若 nested.timeline 拿到了有效文本 (非空, 非纯 JSON), 直接返回.
//   4. 退化兜底: 所有解析失败时用 buildTimelineFromResults 生成结构化时间线.
func sanitizeTimeline(timeline string, req *SummaryRequest) string {
	t := strings.TrimSpace(timeline)
	if t == "" {
		return buildTimelineFromResults(req)
	}

	// 递归剥离嵌套 JSON (最多递归 5 层, 防止极端死循环)
	const maxDepth = 5
	var extract func(s string, depth int) string
	extract = func(s string, depth int) string {
		s = strings.TrimSpace(s)
		if s == "" || depth >= maxDepth {
			return ""
		}

		// Case A: s 是 JSON object
		if strings.HasPrefix(s, "{") && strings.HasSuffix(s, "}") {
			// 优先: 尝试提取 string 类型的 timeline 字段
			var nested struct {
				Timeline string `json:"timeline"`
			}
			if err := json.Unmarshal([]byte(s), &nested); err == nil && nested.Timeline != "" {
				inner := extract(nested.Timeline, depth+1)
				if inner != "" {
					return inner
				}
				return nested.Timeline
			}

			// 兜底: timeline 字段是 object/array (LLM 把整个嵌套 JSON 写入 timeline)
			//       用 map[string]interface{} 提取后再序列化传给 extract
			var obj map[string]interface{}
			if err := json.Unmarshal([]byte(s), &obj); err == nil {
				// 路径 1: obj["data"]["timeline"] (常见 wrapper)
				if d, ok := obj["data"].(map[string]interface{}); ok {
					if t, ok := d["timeline"].(string); ok && t != "" {
						return extract(t, depth+1)
					}
					// 路径 1a: obj["data"]["data"]["timeline"] (双层 wrapper)
					if d2, ok := d["data"].(map[string]interface{}); ok {
						if t, ok := d2["timeline"].(string); ok && t != "" {
							return extract(t, depth+1)
						}
					}
				}
				// 路径 2: obj["timeline"]["timeline"] (双层嵌套)
				if tl, ok := obj["timeline"].(map[string]interface{}); ok {
					if t, ok := tl["timeline"].(string); ok && t != "" {
						return extract(t, depth+1)
					}
				}
				// 路径 3: obj["timeline"] 是 string 但 struct 解析失败了 (特殊格式)
				if t, ok := obj["timeline"].(string); ok && t != "" {
					return extract(t, depth+1)
				}
				// 路径 4: obj["timeline"] 是 array
				if tl, ok := obj["timeline"].([]interface{}); ok {
					var parts []string
					for _, item := range tl {
						if m, ok := item.(map[string]interface{}); ok {
							if t, ok := m["timeline"].(string); ok && t != "" {
								parts = append(parts, t)
							}
						}
					}
					if len(parts) > 0 {
						return strings.Join(parts, "，")
					}
				}
			}
		}

		// Case B: s 是 JSON array (LLM 把多个时间线拼成数组)
		if strings.HasPrefix(s, "[") && strings.HasSuffix(s, "]") {
			var arr []map[string]interface{}
			if err := json.Unmarshal([]byte(s), &arr); err == nil && len(arr) > 0 {
				// 尝试提取每项的 timeline 字段并拼接
				var parts []string
				for _, item := range arr {
					if t2, ok := item["timeline"].(string); ok && t2 != "" {
						parts = append(parts, t2)
					} else if t2, ok := item["time"].(string); ok && t2 != "" {
						parts = append(parts, t2)
					}
				}
				if len(parts) > 0 {
					return strings.Join(parts, "，")
				}
			}
		}

		// Case C: s 是带转义的 JSON 字符串 (LLM 嵌套输出, 带反斜杠转义)
		// e.g. "{\"timeline\": \"...实际内容...\", \"stats\": {...}}"
		// 经过一次 unmarshal 后 nested.Timeline 拿到了这个转义字符串 (包含 \n 和 \"),
		// 需要再次尝试解析
		if strings.Contains(s, "\\n") || strings.Contains(s, "\\\"") {
			var unescaped string
			if err := json.Unmarshal([]byte(s), &unescaped); err == nil && unescaped != "" {
				// unescaped 是原始 JSON object 字符串, 递归处理
				inner := extract(unescaped, depth+1)
				if inner != "" {
					return inner
				}
			}
		}

		return ""
	}

	result := extract(t, 0)
	if result != "" {
		return result
	}

	// 所有递归路径都失败了 -> 用结构化兜底
	return buildTimelineFromResults(req)
}

// buildTimelineFromResults 直接从 results 拼一个简短的 timeline
// (当 LLM 摘要失败时的兜底)
func buildTimelineFromResults(req *SummaryRequest) string {
	if len(req.Results) == 0 {
		return "没有找到相关检测记录。"
	}
	classCount := make(map[string]int)
	for _, r := range req.Results {
		class := r.ClassZhName
		if class == "" {
			class = r.ClassName
		}
		if class == "" {
			class = "其他"
		}
		classCount[class]++
	}
	parts := []string{}
	for class, count := range classCount {
		parts = append(parts, fmt.Sprintf("%s %d 次", class, count))
	}
	return fmt.Sprintf("共 %d 条检测记录，涵盖：%s",
		len(req.Results), strings.Join(parts, "、"))
}

// buildStatsFromInterface 从 map[string]interface{} 构建 map[string]int
// (处理 LLM 输出 stats 字段类型不严格的情况)
func buildStatsFromInterface(m map[string]interface{}, results []UnifiedResult) map[string]int {
	if m == nil || len(m) == 0 {
		return buildStats(results)
	}
	stats := make(map[string]int)
	for k, v := range m {
		switch val := v.(type) {
		case float64:
			// JSON number defaults to float64
			stats[k] = int(val)
		case int:
			stats[k] = val
		case int64:
			stats[k] = int(val)
		case string:
			// LLM 可能把 stats 当成了 highlights 数组的 key
			// 忽略字符串类型的 stats
		default:
			// 忽略其他类型
		}
	}
	if len(stats) == 0 {
		return buildStats(results)
	}
	return stats
}

// extractHighlightsFromInterface 从 []interface{} 提取 []string
// (处理 LLM 输出 highlights 字段类型不严格的情况)
func extractHighlightsFromInterface(arr []interface{}) []string {
	if arr == nil || len(arr) == 0 {
		return nil
	}
	var highlights []string
	for _, v := range arr {
		switch s := v.(type) {
		case string:
			if s != "" {
				highlights = append(highlights, s)
			}
		case float64, int, int64:
			// 忽略数字
		default:
			// 忽略其他
		}
	}
	return highlights
}

// fallbackResponse 返回非 JSON 时的兜底摘要
func (s *Summarizer) fallbackResponse(rawText string, req *SummaryRequest) *SummaryResponse {
	timeline := strings.TrimSpace(rawText)
	// 若 rawText 本身就是 JSON, 进一步剥离
	timeline = stripMarkdownJSON(timeline)
	// 截断过长文本 (防止 LLM 输出超长废话)
	if len(timeline) > 600 {
		timeline = timeline[:600] + "…"
	}
	return &SummaryResponse{
		Timeline:   timeline,
		Stats:      buildStats(req.Results),
		Highlights: extractHighlights(req.Results),
		Advice:     "基于搜索结果的摘要。",
		RawLLM:     rawText,
	}
}

// buildStats builds statistics from results.
func buildStats(results []UnifiedResult) map[string]int {
	stats := make(map[string]int)
	for _, r := range results {
		class := r.ClassZhName
		if class == "" {
			class = r.ClassName
		}
		if class == "" {
			class = "其他"
		}
		stats[class]++
	}
	return stats
}

// extractHighlights extracts notable events from results.
func extractHighlights(results []UnifiedResult) []string {
	var highlights []string
	seen := make(map[string]bool)

	for _, r := range results {
		// Anomaly highlight
		if isAnomalyResult(r) && !seen["anomaly"] {
			highlights = append(highlights, "⚠️ 检测到需关注事件")
			seen["anomaly"] = true
		}
	}

	// Camera coverage
	cameras := make(map[string]bool)
	for _, r := range results {
		cameras[r.CameraID] = true
	}
	if len(cameras) > 1 {
		highlights = append(highlights, fmt.Sprintf("📹 覆盖 %d 个摄像头", len(cameras)))
	}

	return highlights
}

// isAnomalyResult detects if a result is anomalous.
func isAnomalyResult(r UnifiedResult) bool {
	if r.Score > 0 && r.Score < 0.5 {
		return true
	}
	desc := strings.ToLower(r.Description + " " + r.ClassName)
	suspiciousKeywords := []string{"异常", "可疑", "陌生人", "入侵", "违停"}
	for _, kw := range suspiciousKeywords {
		if strings.Contains(desc, kw) {
			return true
		}
	}
	return false
}
