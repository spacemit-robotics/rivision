/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    display_title.go
 * @Brief     :    Implements the Hub-side display_title.
 * @History   :
 *------------------------------------------------------------------------------
 */
package search

import (
	"strings"
	"time"
	"unicode/utf8"
)

// P1-DT: 服务端智能展示标题生成 (Hub 端兜底, 即便 VLM 没跑也能生成人话标题)
//
// 模板: "摄像头 - 目标" 或 "摄像头 @ 时间"
// 优先级:
//   1. 若 description 有内容 (VLM 富化后) -> "{cameraName} - {description}"
//   2. 否则用 class_zh_name / class_name -> "{cameraName} - {classZhName}"
//
// 长度上限 80 字符 (前端 CSS ellipsis 已生效, 这里防止 JSON 传输浪费)

// DisplayTitleMaxLen 标题最大长度
const DisplayTitleMaxLen = 80

// BuildDisplayTitle 根据可用字段构造展示标题
//
// 参数:
//   - cameraName  : 摄像头中文名 (可空)
//   - classZhName : 类别中文名 (e.g. "人员")
//   - className   : 类别英文名 (e.g. "person")
//   - description : VLM 富化描述 (可空, e.g. "戴帽的行人")
//   - tsMs        : 时间戳毫秒
//
// 返回:
//   - 安全的人话标题字符串, 长度 <= DisplayTitleMaxLen
func BuildDisplayTitle(cameraName, classZhName, className, description string, tsMs int64) string {
	subject := pickSubject(classZhName, className, description)
	if subject == "" {
		// 没有 category 信息, 退化为时间戳表达 (允许前端 fallback 链兜底)
		if tsMs > 0 {
			return formatRelativeTime(tsMs, time.Now())
		}
		return "检测目标"
	}

	var title string
	camera := strings.TrimSpace(cameraName)
	if camera != "" && !strings.Contains(subject, camera) {
		title = camera + " - " + subject
	} else {
		title = subject
	}

	// 截断 (按 rune 避免截半个汉字)
	if utf8.RuneCountInString(title) > DisplayTitleMaxLen {
		runes := []rune(title)
		title = string(runes[:DisplayTitleMaxLen-1]) + "…"
	}
	return title
}

// pickSubject 选择最有信息量的主体描述
func pickSubject(classZhName, className, description string) string {
	desc := strings.TrimSpace(description)
	if desc != "" {
		return desc
	}
	zh := strings.TrimSpace(classZhName)
	if zh != "" {
		return zh
	}
	en := strings.TrimSpace(className)
	if en != "" {
		return en
	}
	return ""
}

// formatRelativeTime 把 ms 时间戳格式化成相对时间短语 (今天 HH:MM / 3天前 等)
func formatRelativeTime(tsMs int64, now time.Time) string {
	if tsMs <= 0 {
		return ""
	}
	ts := time.Unix(0, tsMs*int64(time.Millisecond))
	diff := now.Sub(ts)
	if diff < 0 {
		diff = -diff
	}
	switch {
	case diff < time.Minute:
		return "刚刚"
	case diff < time.Hour:
		return formatMinutesAgo(diff) + " 前"
	case isSameDay(ts, now):
		return "今天 " + ts.Format("15:04")
	default:
		return ts.Format("01-02 15:04")
	}
}

func formatMinutesAgo(d time.Duration) string {
	mins := int(d / time.Minute)
	if mins <= 0 {
		return "0"
	}
	return itoa(mins)
}

// itoa 简单整数转字符串, 不引入 fmt 开销
func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	neg := false
	if n < 0 {
		neg = true
		n = -n
	}
	var buf [20]byte
	i := len(buf)
	for n > 0 {
		i--
		buf[i] = byte('0' + n%10)
		n /= 10
	}
	if neg {
		i--
		buf[i] = '-'
	}
	return string(buf[i:])
}

func isSameDay(a, b time.Time) bool {
	return a.Year() == b.Year() && a.YearDay() == b.YearDay()
}
