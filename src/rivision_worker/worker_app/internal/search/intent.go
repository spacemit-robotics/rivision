/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    intent.go
 * @Package   :    search
 * @Brief     :    搜索意图解析器，支持自然语言查询解析
 * @Component :    Search Engine
 *
 * @Features:
 *   - 正则模式匹配用户查询
 *   - 时间范围提取 (今天、昨天、最近一周等)
 *   - 摄像头 ID 过滤
 *   - 类别名称提取
 *
 * @Patterns:
 *   - 时间模式: 今天/昨天/最近N天/指定日期
 *   - 摄像头模式: camera_xxx
 *   - 类别模式: 车辆/行人/自行车等
 *
 * @See Also:
 *   - Engine: internal/search/engine.go
 *------------------------------------------------------------------------------
 */

package search

import (
	"regexp"
	"strconv"
	"strings"
	"time"
)

// IntentParser 意图解析器
type IntentParser struct {
	patterns []*IntentPattern
}

type IntentPattern struct {
	Regex   *regexp.Regexp
	Intent  string
	Extract func(matches []string) map[string]interface{}
}

type ParsedIntent struct {
	Query       string
	Intent      string
	TimeRange   *TimeRange
	CameraIDs   []string
	Color       string
	VehicleType string
	Location    string
	Metadata    map[string]interface{}
}

type TimeRange struct {
	Start int64
	End   int64
}

func NewIntentParser() *IntentParser {
	return &IntentParser{
		patterns: []*IntentPattern{
			// 时间模式 - 支持小时级精度
			// "今天15:00-17:00", "昨天15:00", "前天14点30分"
			{
				Regex:  regexp.MustCompile(`(今天|昨天|前天)(\d{1,2})[时点:]?:?(\d{1,2})?分?`),
				Intent: "time_range",
			},
			// HH:MM-HH:MM 范围 (例如 "15:00-17:30")
			{
				Regex:  regexp.MustCompile(`(\d{1,2}):(\d{2})\s*[-到至~]\s*(\d{1,2}):(\d{2})`),
				Intent: "time_clock_range",
			},
			// 日期
			{
				Regex:  regexp.MustCompile(`(\d{4}[-/]\d{1,2}[-/]\d{1,2})`),
				Intent: "date",
			},
			// 颜色模式
			{
				Regex:  regexp.MustCompile(`(黑色|白色|红色|蓝色|绿色|黄色|银色|灰色|金色)[\s]*(.*?)(汽车|车|轿车|SUV|卡车|摩托车)?`),
				Intent: "color_vehicle",
			},
			// 位置模式
			{
				Regex:  regexp.MustCompile(`(在|从|到)(.+?)(路口|门口|入口|出口|停车场|东门|西门|南门|北门|大厅|走廊)`),
				Intent: "location",
			},
		},
	}
}

// ParseContext 请求上下文，用于分层解析策略
type ParseContext struct {
	TimeStart  int64
	TimeEnd    int64
	CameraIDs  []string
}

// Parse 解析查询意图 (基础版本 - 向后兼容)
//
// 等价于 ParseWithContext(query, nil)，即不传递请求上下文，
// 时间范围和摄像头列表完全从查询文本解析。
func (p *IntentParser) Parse(query string) (*ParsedIntent, error) {
	return p.ParseWithContext(query, nil)
}

// ParseWithContext 解析查询意图 (增强版 - 支持分层解析策略)
//
// 分层解析策略:
//   - 时间范围: 请求上下文 > 查询文本 > 默认最近24小时
//   - 摄像头列表: 请求上下文 > 查询文本 > 空列表(搜索全部)
//   - 颜色/车辆类型/位置: 仅从查询文本解析
//
// ctx 参数:
//   - nil: 使用旧行为，完全依赖查询文本解析
//   - 非nil: ctx.TimeStart/TimeEnd/CameraIDs 优先于文本解析
//
// 使用场景:
//   - Hub → Worker 联邦搜索时，Worker 应传入 Hub 传递的请求参数
//   - 独立搜索时，ctx 传 nil 使用文本解析
func (p *IntentParser) ParseWithContext(query string, ctx *ParseContext) (*ParsedIntent, error) {
	intent := &ParsedIntent{
		Query:    query,
		Metadata: make(map[string]interface{}),
	}

	query = strings.TrimSpace(query)

	// ========== 时间范围分层解析 ==========
	// 优先级: 请求上下文 > 查询文本 > 默认值
	if ctx != nil && (ctx.TimeStart > 0 || ctx.TimeEnd > 0) {
		intent.TimeRange = &TimeRange{
			Start: ctx.TimeStart,
			End:   ctx.TimeEnd,
		}
		intent.Metadata["time_source"] = "request"
	} else {
		intent.TimeRange = p.extractTimeRange(query)
		intent.Metadata["time_source"] = "query"
	}

	// ========== 摄像头列表分层解析 ==========
	// 优先级: 请求上下文 > 查询文本 > 空列表
	if ctx != nil && len(ctx.CameraIDs) > 0 {
		intent.CameraIDs = ctx.CameraIDs
		intent.Metadata["camera_source"] = "request"
	} else {
		intent.CameraIDs = p.extractCameraIDs(query)
		intent.Metadata["camera_source"] = "query"
	}

	// ========== 其他属性 (仅从文本解析) ==========
	// 检测意图类型
	for _, pattern := range p.patterns {
		matches := pattern.Regex.FindStringSubmatch(query)
		if len(matches) > 0 {
			intent.Intent = pattern.Intent
			intent.Metadata["matches"] = matches

			switch pattern.Intent {
			case "color_vehicle":
				if len(matches) >= 2 {
					intent.Color = matches[1]
				}
				if len(matches) >= 4 {
					intent.VehicleType = matches[3]
				}
			case "location":
				if len(matches) >= 3 {
					intent.Location = matches[2] + matches[3]
				}
			}
		}
	}

	if intent.Intent == "" {
		intent.Intent = "general"
	}

	return intent, nil
}

// extractCameraIDs 从查询文本中提取摄像头 ID
func (p *IntentParser) extractCameraIDs(query string) []string {
	var cameraIDs []string

	cameraPatterns := []string{
		`camera[_-]?(\w+)`,
		`cam[_-]?(\w+)`,
	}

	for _, pattern := range cameraPatterns {
		re := regexp.MustCompile(`(?i)` + pattern)
		matches := re.FindAllStringSubmatch(query, -1)
		for _, m := range matches {
			if len(m) >= 2 && m[1] != "" {
				cameraIDs = append(cameraIDs, m[1])
			}
		}
	}

	return cameraIDs
}

// extractTimeRange 提取时间范围
//
// 支持的格式 (按优先级):
//   1. 显式时间范围: "15:00-17:30" → 当天 15:00-17:30
//   2. 相对日期+小时: "今天15:00", "昨天14点", "前天9:30"
//   3. 相对日期: "今天", "昨天", "前天"
//   4. 默认: 最近 24 小时
func (p *IntentParser) extractTimeRange(query string) *TimeRange {
	now := timeNow()
	nowUnix := now.Unix()

	tr := &TimeRange{Start: 0, End: 0}

	// 1. 优先匹配 HH:MM-HH:MM 显式时间范围
	if clockRange := matchClockRange(query); clockRange != nil {
		dayStart := startOfDay(now)
		tr.Start = dayStart + int64(clockRange[0])*3600 + int64(clockRange[1])*60
		tr.End = dayStart + int64(clockRange[2])*3600 + int64(clockRange[3])*60
		return tr
	}

	// 2. 匹配 "今天HH:MM", "昨天HH点", "前天HH:MM分" 等带小时的格式
	if _, hour, minute, ok := matchDateWithTime(query); ok {
		dayStart := startOfDay(now)
		// 根据相对日期向前偏移
		if strings.Contains(query, "昨天") {
			dayStart -= 86400
		} else if strings.Contains(query, "前天") {
			dayStart -= 2 * 86400
		}
		tr.Start = dayStart + int64(hour)*3600 + int64(minute)*60
		// 结束时间: 默认该小时末尾
		if minute > 0 {
			tr.End = dayStart + int64(hour+1)*3600
		} else {
			tr.End = dayStart + int64(hour)*3600 + 3600
		}
		return tr
	}

	// 3. 仅相对日期 (无具体小时)
	switch {
	case strings.Contains(query, "前天"):
		dayStart := startOfDay(now) - 2*86400
		tr.Start = dayStart
		tr.End = dayStart + 86400
	case strings.Contains(query, "昨天"):
		dayStart := startOfDay(now) - 86400
		tr.Start = dayStart
		tr.End = dayStart + 86400
	case strings.Contains(query, "今天"):
		dayStart := startOfDay(now)
		tr.Start = dayStart
		tr.End = nowUnix
	default:
		// 默认: 最近 24 小时
		tr.Start = nowUnix - 86400
		tr.End = nowUnix
	}

	return tr
}

// matchClockRange 匹配 "15:00-17:30" 格式, 返回 [startH, startM, endH, endM]
func matchClockRange(query string) []int {
	re := regexp.MustCompile(`(\d{1,2}):(\d{2})\s*[-到至~]\s*(\d{1,2}):(\d{2})`)
	m := re.FindStringSubmatch(query)
	if len(m) < 5 {
		return nil
	}
	sh, _ := strconv.Atoi(m[1])
	sm, _ := strconv.Atoi(m[2])
	eh, _ := strconv.Atoi(m[3])
	em, _ := strconv.Atoi(m[4])
	if sh < 0 || sh > 23 || eh < 0 || eh > 23 || sm < 0 || sm > 59 || em < 0 || em > 59 {
		return nil
	}
	return []int{sh, sm, eh, em}
}

// matchDateWithTime 匹配 "今天15:00", "昨天14点30分" 格式
// 返回 (dayStart, hour, minute, ok)
func matchDateWithTime(query string) (int64, int, int, bool) {
	re := regexp.MustCompile(`(今天|昨天|前天)\s*(\d{1,2})[时点:]?:?(\d{1,2})?分?`)
	m := re.FindStringSubmatch(query)
	if len(m) < 3 {
		return 0, 0, 0, false
	}
	hour, _ := strconv.Atoi(m[2])
	if hour < 0 || hour > 23 {
		return 0, 0, 0, false
	}
	minute := 0
	if len(m) >= 4 && m[3] != "" {
		minute, _ = strconv.Atoi(m[3])
		if minute < 0 || minute > 59 {
			minute = 0
		}
	}
	return 0, hour, minute, true
}

// startOfDay 返回今天 00:00:00 的 Unix 时间戳 (本地时区)
func startOfDay(t time.Time) int64 {
	return time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, t.Location()).Unix()
}

// timeNow 是一个可被测试覆盖的可变量, 默认调用 time.Now
var timeNow = time.Now

// ExtractKeywords 提取关键词
func (p *IntentParser) ExtractKeywords(query string) []string {
	// 移除停用词
	stopWords := []string{"的", "了", "在", "和", "是", "有", "我", "你", "他", "她", "它"}
	
	words := strings.Fields(query)
	var keywords []string
	
	for _, word := range words {
		isStopWord := false
		for _, stop := range stopWords {
			if word == stop {
				isStopWord = true
				break
			}
		}
		if !isStopWord {
			keywords = append(keywords, word)
		}
	}
	
	return keywords
}
