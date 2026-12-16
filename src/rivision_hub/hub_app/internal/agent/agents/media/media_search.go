/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    media_search.go
 * @Brief     :    media_search Agent - searches personal media (photos/videos).
 *                  Part of Week 19-20 ToC Media scenario (spec.md §17.3).
 *                  Supports natural language search, face recognition, event search.
 * @History   :
 *    2026-10-12 Initial: Phase 3 ToC Media Agent
 *------------------------------------------------------------------------------
 */

package media

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/rivision/rivision_hub/hub_app/internal/agent"
	"github.com/rivision/rivision_hub/hub_app/internal/agent/agentcommon"
	"github.com/rivision/rivision_hub/hub_app/internal/search"
)

// MediaSearchAgent implements the media_search Agent.
type MediaSearchAgent struct {
	agentcommon.BaseAgent
	searchEngine *search.Engine
	logger       *slog.Logger
}

// mediaSearchValidActions P0 FIX (2026-11-05): 用于 agentcommon.EmitUnknownActionError
//
//	与 schema enum 保持一致.
var mediaSearchValidActions = []string{
	"search", "timeline", "by_person", "by_location", "by_event", "favorites",
}

// NewMediaSearchAgent creates a new MediaSearchAgent.
func NewMediaSearchAgent(searchEngine *search.Engine) *MediaSearchAgent {
	return &MediaSearchAgent{
		BaseAgent:    *agentcommon.NewBaseAgent(),
		searchEngine: searchEngine,
		logger:       slog.Default(),
	}
}

// Name returns the Agent name.
func (a *MediaSearchAgent) Name() string {
	return "media_search"
}

// Description returns the Agent description for LLM decision-making.
func (a *MediaSearchAgent) Description() string {
	return `个人媒体智能搜索: 自然语言搜个人视频/图片, 找特定场景/人物/事件.
    当用户问"找宝宝第一次走路的视频"、"找出海的照片"、"找去年生日派对"时使用.
    支持按时间/地点/人物/事件搜索, 返回匹配的媒体片段.`
}

// Parameters returns the JSON Schema for agent parameters.
func (a *MediaSearchAgent) Parameters() json.RawMessage {
	return json.RawMessage(`{
        "type": "object",
        "properties": {
            "action": {
                "type": "string",
                "enum": ["search", "timeline", "by_person", "by_location", "by_event", "favorites"],
                "description": "操作类型: search=自然语言搜索, timeline=时间线浏览, by_person=按人物搜索, by_location=按地点搜索, by_event=按事件搜索, favorites=收藏的媒体"
            },
            "query": {
                "type": "string",
                "description": "搜索查询 (自然语言)"
            },
            "person": {
                "type": "string",
                "description": "人物名称"
            },
            "location": {
                "type": "string",
                "description": "地点"
            },
            "event": {
                "type": "string",
                "description": "事件名称"
            },
            "time_range": {
                "type": "object",
                "properties": {
                    "start": {"type": "integer"},
                    "end": {"type": "integer"}
                }
            },
            "media_type": {
                "type": "string",
                "enum": ["photo", "video", "all"],
                "description": "媒体类型: photo=图片, video=视频, all=全部"
            },
            "limit": {
                "type": "integer",
                "default": 20,
                "description": "返回数量限制"
            }
        },
        "required": ["action"]
    }`)
}

// Run executes the media search agent.
func (a *MediaSearchAgent) Run(ctx context.Context, args map[string]any,
	session *agent.Session) (<-chan *agent.AgentEvent, error) {
	events := make(chan *agent.AgentEvent, 50)

	go func() {
		defer close(events)

		// Extract arguments
		action := agentcommon.GetString(args, "action", "search")
		query := agentcommon.GetString(args, "query", "")
		person := agentcommon.GetString(args, "person", "")
		location := agentcommon.GetString(args, "location", "")
		eventName := agentcommon.GetString(args, "event", "")
		mediaType := agentcommon.GetString(args, "media_type", "all")
		limit := agentcommon.GetInt(args, "limit", 20)

		// Get time range
		timeStart, timeEnd := agentcommon.ParseTimeRange(args)

		// Agent start event
		a.EmitAgentStart(events, a.Name(), args)

		// Dispatch based on action
		switch action {
		case "search":
			a.handleSearch(ctx, events, query, mediaType, timeStart, timeEnd, limit)
		case "timeline":
			a.handleTimeline(ctx, events, timeStart, timeEnd, limit)
		case "by_person":
			a.handleByPerson(ctx, events, person, mediaType, limit)
		case "by_location":
			a.handleByLocation(ctx, events, location, mediaType, limit)
		case "by_event":
			a.handleByEvent(ctx, events, eventName, mediaType, limit)
		case "favorites":
			a.handleFavorites(ctx, events, limit)
		default:
			agentcommon.EmitUnknownActionError(events, a.Name(), action, mediaSearchValidActions)
		}

		// Agent end
		a.EmitAgentEnd(events, a.Name())
	}()

	return events, nil
}

// handleSearch handles natural language search.
func (a *MediaSearchAgent) handleSearch(ctx context.Context, events chan<- *agent.AgentEvent,
	query, mediaType string, timeStart, timeEnd int64, limit int) {

	a.EmitProgress(events, a.Name(), 20, "正在搜索媒体...")

	// Parse natural language query
	parsedQuery := a.parseNaturalLanguageQuery(query)

	// Build search request
	req := &search.FederatedSearchRequest{
		Query:     parsedQuery,
		TimeStart: timeStart,
		TimeEnd:   timeEnd,
		Limit:     limit,
	}

	// Add media type filter
	if mediaType == "photo" {
		req.Query = parsedQuery + " photo 图片"
	} else if mediaType == "video" {
		req.Query = parsedQuery + " video 视频"
	}

	// Search
	var results []map[string]any
	if a.searchEngine != nil {
		resp, err := a.searchEngine.Search(ctx, req)
		if err == nil {
			results = a.convertToMediaResults(resp.Results)
		}
	}

	a.EmitProgress(events, a.Name(), 60, "整理搜索结果...")

	// Group by date
	groupedResults := a.groupByDate(results)

	// Build result
	result := map[string]any{
		"query":        query,
		"parsed_query": parsedQuery,
		"media_type":   mediaType,
		"total":        len(results),
		"results":      groupedResults,
	}

	// Send data event
	a.EmitData(events, a.Name(), "media_search_results", result)

	// Send text summary
	text := a.formatSearchSummary(result)
	a.EmitText(events, a.Name(), text)

	// Send action button
	if len(results) > 0 {
		a.EmitAction(events, a.Name(), "查看全部", "view_all_results", map[string]any{
			"query": query,
		})
	}

	a.EmitProgress(events, a.Name(), 100, "搜索完成")
}

// handleTimeline handles timeline browsing.
func (a *MediaSearchAgent) handleTimeline(ctx context.Context, events chan<- *agent.AgentEvent,
	timeStart, timeEnd int64, limit int) {

	a.EmitProgress(events, a.Name(), 20, "正在获取时间线...")

	// Default: last 30 days
	now := time.Now().Unix()
	if timeStart == 0 {
		timeStart = now - 30*86400
	}
	if timeEnd == 0 {
		timeEnd = now
	}

	// Search for media
	var allMedia []map[string]any
	if a.searchEngine != nil {
		resp, err := a.searchEngine.Search(ctx, &search.FederatedSearchRequest{
			Query:     "photo video media 图片 视频",
			TimeStart: timeStart,
			TimeEnd:   timeEnd,
			Limit:     200,
		})
		if err == nil {
			allMedia = a.convertToMediaResults(resp.Results)
		}
	}

	// Build timeline
	timeline := a.buildMediaTimeline(allMedia, timeStart, timeEnd)

	result := map[string]any{
		"time_start": timeStart,
		"time_end":   timeEnd,
		"total":      len(allMedia),
		"timeline":   timeline,
	}

	a.EmitProgress(events, a.Name(), 60, "整理时间线...")

	// Send data event
	a.EmitData(events, a.Name(), "media_timeline", result)

	// Send text summary
	text := a.formatTimelineSummary(result)
	a.EmitText(events, a.Name(), text)

	a.EmitProgress(events, a.Name(), 100, "时间线加载完成")
}

// handleByPerson handles search by person.
func (a *MediaSearchAgent) handleByPerson(ctx context.Context, events chan<- *agent.AgentEvent,
	person, mediaType string, limit int) {

	a.EmitProgress(events, a.Name(), 20, fmt.Sprintf("正在搜索 %s 的照片...", person))

	// Build query
	query := person
	if mediaType == "photo" {
		query += " photo"
	} else if mediaType == "video" {
		query += " video"
	}

	// Search
	var results []map[string]any
	if a.searchEngine != nil {
		resp, err := a.searchEngine.Search(ctx, &search.FederatedSearchRequest{
			Query: query,
			Limit: limit,
		})
		if err == nil {
			results = a.convertToMediaResults(resp.Results)
		}
	}

	result := map[string]any{
		"person":     person,
		"media_type": mediaType,
		"total":      len(results),
		"results":    results,
	}

	a.EmitProgress(events, a.Name(), 60, "整理结果...")

	// Send data event
	a.EmitData(events, a.Name(), "media_by_person", result)

	// Send text summary
	text := a.formatPersonSummary(result)
	a.EmitText(events, a.Name(), text)

	a.EmitProgress(events, a.Name(), 100, "搜索完成")
}

// handleByLocation handles search by location.
func (a *MediaSearchAgent) handleByLocation(ctx context.Context, events chan<- *agent.AgentEvent,
	location, mediaType string, limit int) {

	a.EmitProgress(events, a.Name(), 20, fmt.Sprintf("正在搜索 %s 的照片...", location))

	// Build query
	query := location
	if mediaType == "photo" {
		query += " photo"
	} else if mediaType == "video" {
		query += " video"
	}

	// Search
	var results []map[string]any
	if a.searchEngine != nil {
		resp, err := a.searchEngine.Search(ctx, &search.FederatedSearchRequest{
			Query: query,
			Limit: limit,
		})
		if err == nil {
			results = a.convertToMediaResults(resp.Results)
		}
	}

	result := map[string]any{
		"location":   location,
		"media_type": mediaType,
		"total":      len(results),
		"results":    results,
	}

	a.EmitProgress(events, a.Name(), 60, "整理结果...")

	// Send data event
	a.EmitData(events, a.Name(), "media_by_location", result)

	// Send text summary
	text := a.formatLocationSummary(result)
	a.EmitText(events, a.Name(), text)

	a.EmitProgress(events, a.Name(), 100, "搜索完成")
}

// handleByEvent handles search by event.
func (a *MediaSearchAgent) handleByEvent(ctx context.Context, events chan<- *agent.AgentEvent,
	eventName, mediaType string, limit int) {

	a.EmitProgress(events, a.Name(), 20, fmt.Sprintf("正在搜索 %s ...", eventName))

	// Build query
	query := eventName
	if mediaType == "photo" {
		query += " photo"
	} else if mediaType == "video" {
		query += " video"
	}

	// Search
	var results []map[string]any
	if a.searchEngine != nil {
		resp, err := a.searchEngine.Search(ctx, &search.FederatedSearchRequest{
			Query: query,
			Limit: limit,
		})
		if err == nil {
			results = a.convertToMediaResults(resp.Results)
		}
	}

	result := map[string]any{
		"event":      eventName,
		"media_type": mediaType,
		"total":      len(results),
		"results":    results,
	}

	a.EmitProgress(events, a.Name(), 60, "整理结果...")

	// Send data event
	a.EmitData(events, a.Name(), "media_by_event", result)

	// Send text summary
	text := a.formatEventSummary(result)
	a.EmitText(events, a.Name(), text)

	a.EmitProgress(events, a.Name(), 100, "搜索完成")
}

// handleFavorites handles favorites.
func (a *MediaSearchAgent) handleFavorites(ctx context.Context, events chan<- *agent.AgentEvent, limit int) {
	a.EmitProgress(events, a.Name(), 20, "正在获取收藏...")

	// In real implementation, would query favorites from storage
	// For now, return empty
	result := map[string]any{
		"total":   0,
		"results": []map[string]any{},
	}

	// Send data event
	a.EmitData(events, a.Name(), "media_favorites", result)

	// Send text
	text := "📁 收藏夹\n\n暂无收藏的媒体。"
	a.EmitText(events, a.Name(), text)

	a.EmitProgress(events, a.Name(), 100, "获取完成")
}

// =============================================================================
// Helper Functions
// =============================================================================

// parseNaturalLanguageQuery parses natural language to search query.
func (a *MediaSearchAgent) parseNaturalLanguageQuery(query string) string {
	// Common patterns to extract
	query = strings.ToLower(query)

	// Time patterns
	timePatterns := map[string]string{
		"今天":   "today",
		"昨天":   "yesterday",
		"上周":   "last week",
		"上个月":  "last month",
		"去年":   "last year",
		"生日":   "birthday",
		"周年纪念": "anniversary",
	}

	for cn, en := range timePatterns {
		query = strings.ReplaceAll(query, cn, en)
	}

	// Person patterns
	personPatterns := map[string]string{
		"宝宝": "baby",
		"孩子": "child",
		"爸爸": "father dad",
		"妈妈": "mother mom",
		"爷爷": "grandfather",
		"奶奶": "grandmother",
		"老婆": "wife",
		"老公": "husband",
	}

	for cn, en := range personPatterns {
		query = strings.ReplaceAll(query, cn, en)
	}

	// Event patterns
	eventPatterns := map[string]string{
		"第一次走路": "first steps",
		"生日派对":  "birthday party",
		"毕业":    "graduation",
		"婚礼":    "wedding",
		"旅行":    "travel trip",
		"出海":    "boat sea ocean",
		"爬山":    "hiking mountain",
	}

	for cn, en := range eventPatterns {
		query = strings.ReplaceAll(query, cn, en)
	}

	return query
}

// convertToMediaResults converts search results to media format.
func (a *MediaSearchAgent) convertToMediaResults(results []search.UnifiedResult) []map[string]any {
	var media []map[string]any

	for _, r := range results {
		media = append(media, map[string]any{
			"id":          r.ID,
			"timestamp":   r.Timestamp,
			"time_str":    agentcommon.FormatTimestamp(r.Timestamp),
			"date":        time.Unix(r.Timestamp, 0).Format("2006-01-02"),
			"camera_name": r.CameraName,
			"thumbnail":   r.ThumbnailURL,
			"description": r.Description,
			"type":        a.determineMediaType(r),
			"score":       r.Score,
		})
	}

	return media
}

// determineMediaType determines if result is photo or video.
func (a *MediaSearchAgent) determineMediaType(r search.UnifiedResult) string {
	desc := strings.ToLower(r.Description + " " + r.ClassName)

	if strings.Contains(desc, "video") || strings.Contains(desc, "视频") {
		return "video"
	}
	return "photo"
}

// groupByDate groups results by date.
func (a *MediaSearchAgent) groupByDate(results []map[string]any) []map[string]any {
	// Group by date
	grouped := make(map[string][]map[string]any)

	for _, result := range results {
		date, _ := result["date"].(string)
		grouped[date] = append(grouped[date], result)
	}

	// Convert to list
	var dates []string
	for date := range grouped {
		dates = append(dates, date)
	}

	// Sort dates descending
	a.sortDates(dates)

	// Build result
	var result []map[string]any
	for _, date := range dates {
		result = append(result, map[string]any{
			"date":  date,
			"items": grouped[date],
			"count": len(grouped[date]),
		})
	}

	return result
}

// buildMediaTimeline builds media timeline.
func (a *MediaSearchAgent) buildMediaTimeline(media []map[string]any, timeStart, timeEnd int64) []map[string]any {
	// Group by month
	monthly := make(map[string][]map[string]any)

	for _, item := range media {
		ts, ok := item["timestamp"].(int64)
		if !ok {
			continue
		}
		month := time.Unix(ts, 0).Format("2006-01")
		monthly[month] = append(monthly[month], item)
	}

	// Convert to list
	var months []string
	for month := range monthly {
		months = append(months, month)
	}

	// Sort months descending
	a.sortStrings(months)

	// Build timeline
	var timeline []map[string]any
	for _, month := range months {
		items := monthly[month]
		// Get latest item date
		var latestDate string
		var totalCount int
		var photoCount int
		var videoCount int

		for _, item := range items {
			date, _ := item["date"].(string)
			if date > latestDate {
				latestDate = date
			}
			totalCount++
			itemType, _ := item["type"].(string)
			if itemType == "photo" {
				photoCount++
			} else {
				videoCount++
			}
		}

		timeline = append(timeline, map[string]any{
			"month":       month,
			"month_str":   time.Unix(0, 0).AddDate(0, 0, 1).Format("2006年01月"),
			"count":       totalCount,
			"photo_count": photoCount,
			"video_count": videoCount,
			"latest_date": latestDate,
		})
	}

	return timeline
}

// sortDates sorts dates descending.
func (a *MediaSearchAgent) sortDates(dates []string) {
	for i := 0; i < len(dates); i++ {
		for j := i + 1; j < len(dates); j++ {
			if dates[i] < dates[j] {
				dates[i], dates[j] = dates[j], dates[i]
			}
		}
	}
}

// sortStrings sorts strings.
func (a *MediaSearchAgent) sortStrings(strs []string) {
	for i := 0; i < len(strs); i++ {
		for j := i + 1; j < len(strs); j++ {
			if strs[i] < strs[j] {
				strs[i], strs[j] = strs[j], strs[i]
			}
		}
	}
}

// =============================================================================
// Text Formatters
// =============================================================================

// formatSearchSummary formats search summary.
func (a *MediaSearchAgent) formatSearchSummary(result map[string]any) string {
	total := result["total"].(int)
	query := result["query"].(string)

	if total == 0 {
		return fmt.Sprintf("🔍 搜索「%s」\n\n未找到相关媒体。", query)
	}

	text := fmt.Sprintf("🔍 搜索「%s」\n\n", query)
	text += fmt.Sprintf("📷 找到 %d 个结果\n", total)

	return text
}

// formatTimelineSummary formats timeline summary.
func (a *MediaSearchAgent) formatTimelineSummary(result map[string]any) string {
	total := result["total"].(int)

	text := "📅 媒体时间线\n\n"
	text += fmt.Sprintf("共 %d 个媒体文件\n", total)

	return text
}

// formatPersonSummary formats person search summary.
func (a *MediaSearchAgent) formatPersonSummary(result map[string]any) string {
	person := result["person"].(string)
	total := result["total"].(int)

	text := fmt.Sprintf("👤 %s 的照片\n\n", person)
	if total == 0 {
		text += "未找到相关照片。"
	} else {
		text += fmt.Sprintf("📷 共 %d 张照片", total)
	}

	return text
}

// formatLocationSummary formats location search summary.
func (a *MediaSearchAgent) formatLocationSummary(result map[string]any) string {
	location := result["location"].(string)
	total := result["total"].(int)

	text := fmt.Sprintf("📍 %s\n\n", location)
	if total == 0 {
		text += "未找到相关照片。"
	} else {
		text += fmt.Sprintf("📷 共 %d 个媒体文件", total)
	}

	return text
}

// formatEventSummary formats event search summary.
func (a *MediaSearchAgent) formatEventSummary(result map[string]any) string {
	event := result["event"].(string)
	total := result["total"].(int)

	text := fmt.Sprintf("🎉 %s\n\n", event)
	if total == 0 {
		text += "未找到相关照片。"
	} else {
		text += fmt.Sprintf("📷 共 %d 个媒体文件", total)
	}

	return text
}
