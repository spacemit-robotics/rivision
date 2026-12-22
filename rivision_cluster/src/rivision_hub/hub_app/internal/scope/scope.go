/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    scope.go
 * @Brief     :    Scope —— 贯穿 L1(感知)→L4(交付) 的范围契约.
 * @History   :
 *    2026-10-30 Initial: v2.0 WP0 (审计断点 F3 的结构性修复)
 *------------------------------------------------------------------------------
 */

// Package scope 定义"范围契约" —— 摄像头/节点/站点/区域/时间的唯一载体.
//
// ★ 为什么需要这个包 (这是审计断点 F3 的结构性修复):
//
//	断点 F3 的现象是"过滤参数被静默丢弃":
//	  - Recipe 传 "camera_id", Agent 读 "camera_ids" ⇒ 摄像头过滤失效;
//	  - Recipe 传 "window",    Agent 读 "time_range" ⇒ 时间过滤失效;
//	  - 结果: Agent 退化为"查全部摄像头" ⇒ 产出一份**范围错误**的报告,
//	    而整个流程状态全绿 (status=succeeded).
//
//	只把 key 名改对只能修**这一例**; "任何新加的过滤参数都可能同样被丢弃"
//	这一**类别**仍然存在.
//
//	结构性修法: 让过滤条件只有**一条**下发路径.
//	  - 声明范围收敛到本包的 Scope;
//	  - 下层请求的 camera/time 只能由 BuildScopedArgs 从 Scope 构造;
//	  - 于是"过滤参数被丢弃"这一失效模式在**语法上不可达**.
//
// ★ 核心不变式 (审计证明 T2):
//
//	ActualScope(下一层) ⊆ DeclaredScope(上一层)
//
//	该不变式可被机器判定 (见 Contains).
package scope

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

// TimeRange 是时间窗 (Unix **秒**).
//
// ★ 单位统一为秒: 与 Hub 既有 FederatedSearchRequest.TimeStart/TimeEnd 一致
//
//	(internal/search/types.go). Worker 内部用毫秒, 在边界处换算, 不混用.
type TimeRange struct {
	Start int64 `json:"start"`
	End   int64 `json:"end"`
}

// IsZero 报告时间窗是否未设置.
func (t TimeRange) IsZero() bool { return t.Start == 0 && t.End == 0 }

// Scope 是范围契约.
//
// ★ 为什么必须有 ExplicitAll:
//
//	没有它, "用户没指定摄像头" 与 "系统忘了传摄像头" 在数据上不可区分.
//	而 FederatedSearchRequest.CameraIDs 为空的语义是"全部摄像头"
//	⇒ 一旦某次调用漏传参数, 就会静默扫描全量并产出一份范围错误的报告.
//
//	显式声明后, 上层可以强制:
//	  - 未声明且非 ExplicitAll ⇒ 拒绝执行 (而不是静默全量);
//	  - 用户确实要"全部" ⇒ 显式置位 ExplicitAll.
type Scope struct {
	CameraIDs []string  `json:"camera_ids"`
	NodeIDs   []string  `json:"node_ids,omitempty"`
	Sites     []string  `json:"sites,omitempty"`
	Zones     []string  `json:"zones,omitempty"`
	Time      TimeRange `json:"time"`
	// ExplicitAll 表示调用方显式声明"不限范围".
	ExplicitAll bool `json:"explicit_all"`
	// TimeExpr 是**声明的时间表达式** (如 "1h" / "90m" / "24h"),
	// 而非解析后的绝对窗口.
	//
	// ★ 为什么需要它 (2026-10-30, bug #intent-key-not-idempotent):
	//
	//	范围被解析成绝对窗口后, "最近1小时" 的 start = now-1h,
	//	**每次求值都不同**. 若幂等键基于绝对窗口:
	//	  同一句话在两秒内提交两次 ⇒ 两个不同哈希 ⇒ 两个任务
	//	  ⇒ 用户视角"说两遍就跑两遍", 幂等承诺失效.
	//
	//	保留声明表达式后, "最近1小时" 无论何时求值都是**同一个字符串**
	//	⇒ 同一意图 ⇒ 同一哈希 ⇒ 幂等成立.
	//
	//	★ 职责分离:
	//	  TimeExpr = 意图标识 (参与幂等键哈希, 保持稳定);
	//	  Time    = 执行参数 (实际查询用, 是绝对窗口).
	//	  二者**不可互换**.
	TimeExpr string `json:"time_expr,omitempty"`
}

// HasCamera 报告是否有摄像头约束.
func (s Scope) HasCamera() bool { return len(s.CameraIDs) > 0 }

// HasTime 报告是否有时间约束.
func (s Scope) HasTime() bool { return !s.Time.IsZero() }

// Empty 报告是否完全未约束 (且未显式声明全量).
//
// ★ 这是"范围诚实性"的判据: Empty ⇒ 必须拒绝执行.
//
// ★ 为什么 ExplicitAll 不算 Empty:
//
//	"显式声明不限范围" 是一个**声明过的**意图 (用户说"看全部"),
//	与"忘了传参数" (未声明) 语义相反.
//	两者混为一谈会让"最贵的操作 (全量扫描)"成为默认行为.
func (s Scope) Empty() bool {
	return !s.HasCamera() && !s.HasTime() && !s.ExplicitAll &&
		len(s.NodeIDs) == 0 && len(s.Sites) == 0 && len(s.Zones) == 0
}

// Declared 报告是否**声明过**任何范围约束.
//
// ★ 与 Empty 的区别:
//
//	Empty() = 没声明任何约束 (可能是忘了);
//	Declared() = 声明过 (包括 ExplicitAll).
//
//	执行前的闸门用 Empty (缺范围 ⇒ 拒绝);
//	范围比较用 Declared (见 Contains).
func (s Scope) Declared() bool {
	return s.HasCamera() || s.HasTime() || s.ExplicitAll ||
		len(s.NodeIDs) > 0 || len(s.Sites) > 0 || len(s.Zones) > 0
}

// Normalize 归一化: 去重 + 排序 + 剔除空串.
//
// ★ 必须归一化: 否则 {cam-A, cam-B} 与 {cam-B, cam-A} 算出不同哈希,
//
//	幂等键与范围比较都会失效.
func (s Scope) Normalize() Scope {
	s.CameraIDs = normList(s.CameraIDs)
	s.NodeIDs = normList(s.NodeIDs)
	s.Sites = normList(s.Sites)
	s.Zones = normList(s.Zones)
	return s
}

func normList(in []string) []string {
	if len(in) == 0 {
		return nil
	}
	seen := make(map[string]bool, len(in))
	out := make([]string, 0, len(in))
	for _, v := range in {
		if v == "" || seen[v] {
			continue
		}
		seen[v] = true
		out = append(out, v)
	}
	sort.Strings(out)
	return out
}

// Contains 报告 other (实际范围) 是否被 s (声明范围) 覆盖.
//
// ★ 用于不变式 I-SCOPE 的机器判定: Actual ⊆ Declared.
//
// ★ 关键语义 (极易写错, 故显式说明):
//
//	"实际范围" 是**下层真正查了什么的范围**, "声明范围" 是上层承诺的范围.
//
//	情形 A: 声明有摄像头约束, 实际**没有**摄像头约束.
//	  ⇒ 实际范围 = 全部 ⊋ 声明范围 ⇒ **越界**.
//	  (这正是审计断点 F3 的事故形态: 声明只查 cam-1, 实际查了全部摄像头.)
//
//	情形 B: 声明无摄像头约束 (ExplicitAll), 实际也无.
//	  ⇒ 相等 ⇒ 通过.
//
//	情形 C: 声明有, 实际是子集 ⇒ 通过.
//
//	⇒ 因此判断规则是: **实际有约束时, 声明必须有对应约束且包含它**;
//	  实际无约束时, 声明也必须无约束 (否则实际范围更大).
func (s Scope) Contains(other Scope) bool {
	// ★ 声明为"显式全量" ⇒ 声明范围是**无界的** ⇒ 任何实际范围都是它的子集.
	//
	//	为什么单列这一支:
	//	  ExplicitAll 的语义是"用户明确要求不限范围" (声明范围 = 全集).
	//	  若不特判, 下面"实际有摄像头约束但声明无摄像头约束 ⇒ 越界"的规则
	//	  会把 ExplicitAll 误判为越界 —— 那是错的: 全集 ⊇ 任意子集.
	if s.ExplicitAll {
		return true
	}

	// 摄像头维度.
	if other.HasCamera() {
		if !s.HasCamera() {
			return false // 声明未约束 ⇒ 实际查了全部 ⇒ 越界.
		}
		for _, c := range other.CameraIDs {
			found := false
			for _, sc := range s.CameraIDs {
				if sc == c {
					found = true
					break
				}
			}
			if !found {
				return false
			}
		}
	} else if s.HasCamera() {
		// 实际未按摄像头过滤, 但声明限定了摄像头 ⇒ 越界.
		return false
	}

	// 时间维度.
	if other.HasTime() {
		if !s.HasTime() {
			return false
		}
		if s.Time.Start > other.Time.Start || s.Time.End < other.Time.End {
			return false
		}
	} else if s.HasTime() {
		// 实际未按时间过滤, 但声明限定了时间 ⇒ 越界.
		return false
	}

	return true
}

// Canonical 返回规范化后的稳定 JSON (用于哈希与比较).
func (s Scope) Canonical() []byte {
	n := s.Normalize()
	b, _ := json.Marshal(n)
	return b
}

// Hash 返回范围的稳定哈希.
func (s Scope) Hash() string {
	sum := sha256.Sum256(s.Canonical())
	return hex.EncodeToString(sum[:])
}

// ParseWindow 把相对时长串 ("1h"/"90m"/"24h"/"7d") 解析为绝对时间窗.
//
// ★ 为什么要有它:
//
//	Recipe 的 window 默认值是 "1h" 这种相对串, 而搜索层只认绝对时间戳.
//	之前的做法是"两个 key 叫不同名" ⇒ 静默丢弃.
//	现在相对串在**编译期**就被解析成绝对区间, 下层只收绝对值.
//
// ★ 失败时返回 ok=false, 调用方**必须**显式处理 (不得静默忽略).
func ParseWindow(w string, now time.Time) (TimeRange, bool) {
	w = strings.TrimSpace(w)
	if w == "" {
		return TimeRange{}, false
	}
	unit := w[len(w)-1]
	n, err := strconv.ParseInt(strings.TrimSpace(w[:len(w)-1]), 10, 64)
	if err != nil || n <= 0 {
		return TimeRange{}, false
	}
	var dur time.Duration
	switch unit {
	case 'h', 'H':
		dur = time.Duration(n) * time.Hour
	case 'm', 'M':
		dur = time.Duration(n) * time.Minute
	case 'd', 'D':
		dur = time.Duration(n) * 24 * time.Hour
	case 's', 'S':
		dur = time.Duration(n) * time.Second
	default:
		return TimeRange{}, false
	}
	end := now.Unix()
	return TimeRange{Start: end - int64(dur.Seconds()), End: end}, true
}

// ParseAbsoluteRange 解析绝对时间窗.
//
// 支持两种写法:
//  1. "start,end"  (逗号分隔的 Unix 秒, 如 "1793000000,1793170000")
//  2. RFC3339 起止, 如 "2026-10-28T20:00:00+08:00,2026-10-28T20:10:00+08:00"
//
// ★ 为什么支持绝对区间: 契约 §6.4 的 goals 端点用 time_range 表达用户请求的
//
//	时间范围, 前后端都用绝对值.
func ParseAbsoluteRange(s string) (TimeRange, bool) {
	s = strings.TrimSpace(s)
	if s == "" {
		return TimeRange{}, false
	}
	// ★ 兼容两种分隔符: "," 与 "-" (2026-11-02).
	//	优先按 "," 切; 切不出 2 段再按 "-" 切 (但要排除 RFC3339,
	//	后者含 "T" 与 ":" ⇒ 由 parseFlexibleTime 处理, 不走这里).
	parts := strings.Split(s, ",")
	if len(parts) != 2 {
		parts = strings.SplitN(s, "-", 2)
		if len(parts) != 2 || strings.Contains(s, "T") {
			return TimeRange{}, false
		}
	}
	a, err1 := strconv.ParseInt(strings.TrimSpace(parts[0]), 10, 64)
	b, err2 := strconv.ParseInt(strings.TrimSpace(parts[1]), 10, 64)
	if err1 == nil && err2 == nil {
		return TimeRange{Start: a, End: b}, true
	}
	// ★ 兼容 "-" 分隔 (2026-11-02): Schema 的绝对区间例子也用 "-".
	//	注意: 只在**逗号切分失败**后尝试, 避免与 RFC3339 的日期 "-" 冲突
	//	(RFC3339 含 "T" 和 ":" ⇒ parseFlexibleTime 优先处理).
	if strings.Count(s, ",") == 0 {
		if dash := strings.SplitN(s, "-", 2); len(dash) == 2 {
			a2, e1 := strconv.ParseInt(strings.TrimSpace(dash[0]), 10, 64)
			b2, e2 := strconv.ParseInt(strings.TrimSpace(dash[1]), 10, 64)
			if e1 == nil && e2 == nil {
				return TimeRange{Start: a2, End: b2}, true
			}
		}
	}
	ta, err1 := time.Parse(time.RFC3339, strings.TrimSpace(parts[0]))
	tb, err2 := time.Parse(time.RFC3339, strings.TrimSpace(parts[1]))
	if err1 == nil && err2 == nil {
		return TimeRange{Start: ta.Unix(), End: tb.Unix()}, true
	}
	return TimeRange{}, false
}

// ParseAnyRange 解析任意形式的时间窗.
//
// ★ 解析顺序 (逐级放宽):
//
//  1. 相对时长串   ("1h" / "90m" / "7d");
//  2. 中文相对表达 ("过去一小时" / "最近30分钟" / "今天早上" / "昨天");
//  3. 绝对区间     ("start,end" / "start-end" / RFC3339 对 / RFC3339 区间).
//
// ★ 为什么合并成一个入口: 调用方 (GoalCompiler / helper) 不应各自实现
//
//	"先试相对、再试绝对" 的分支 —— 那正是"两个 key 名不一致"类缺陷的温床.
//
// ★ 为什么必须支持中文 (2026-11-02):
//
//	GoalAgent 的 JSON Schema 明确声明 time_range 可以是
//	"'昨天' '过去一小时' '今天早上' '2026-10-29T20:00:00~2026-10-30T08:00:00'"，
//	但 ParseAnyRange 原本**只认** "1h"/"90m"/绝对区间 ⇒
//	LLM 按 Schema 抽取中文 → 解析失败 → 时间范围被静默丢弃.
//
//	实测 (2026-11-02, ParseAnyRange 逐项验证):
//	  "昨天"      ok=false   ← Schema 承诺但解析器不支持
//	  "过去一小时"  ok=false   ← 同上
//	  "最近一小时"  ok=false   ← 同上
//
//	⇒ Schema 与解析器**契约不一致** ⇒ LLM 合法输出被判为非法.
//	⇒ 修复: 补齐中文表达解析 (见 ParseChineseRange).
func ParseAnyRange(s string, now time.Time) (TimeRange, bool) {
	if tr, ok := ParseWindow(s, now); ok {
		return tr, true
	}
	if tr, ok := ParseChineseRange(s, now); ok {
		return tr, true
	}
	if tr, ok := ParseAbsoluteRange(s); ok {
		return tr, true
	}
	return ParseAbsoluteInterval(s)
}

// ParseAbsoluteInterval 解析 RFC3339 区间 (用 "~" 分隔).
//
// ★ 为什么需要 (2026-11-02):
//
//	GoalAgent 的 Schema 给出的例子是
//	"2026-10-29T20:00:00~2026-10-30T08:00:00" (波浪号分隔),
//	而 ParseAbsoluteRange 只认**逗号**分隔 ⇒ Schema 例子解析失败.
//
//	⇒ 兼容 "~" / "-" 分隔 (但 "-" 需排除纯数字对, 那是 Unix 秒区间).
func ParseAbsoluteInterval(s string) (TimeRange, bool) {
	s = strings.TrimSpace(s)
	if s == "" {
		return TimeRange{}, false
	}
	// 先按 "~" 切 (RFC3339 区间约定).
	if parts := strings.Split(s, "~"); len(parts) == 2 {
		if tr, ok := parseRFC3339Pair(parts[0], parts[1]); ok {
			return tr, true
		}
	}
	// ★ RFC3339 区间用 "-" 分隔的情况:
	//
	//	难点: RFC3339 **本身**就含 "-" ("2026-10-29T20:00:00-2026-10-30T08:00:00"),
	//	直接 strings.SplitN(s, "-", 2) 会切成
	//	["2026", "10-29T20:00:00-2026-10-30T08:00:00"] ⇒ 解析失败.
	//
	//	⇒ 正确做法: 先按 "~" 试; "~" 不行时, 找到**第二个** "T"
	//	  (第一个 T 属于起始时间戳, 第二个 T 属于结束时间戳),
	//	  在它们之间找分隔符.
	//
	//	实测 (2026-11-02):
	//	  "2026-10-29T20:00:00-2026-10-30T08:00:00" ⇒ 原实现 ok=false.
	if a, b, ok := splitRFC3339PairByT(s); ok {
		if tr, ok2 := parseRFC3339Pair(a, b); ok2 {
			return tr, true
		}
	}
	return TimeRange{}, false
}

// dateTimePattern 一个"日期+时间"片段的形态 (时区可选).
//
// ★ 关键: 必须把日期里的 "-" 与区间分隔符 "-" **区分开** ——
//
//	靠"日期后紧跟 T"这个特征来消歧.
//
// ★ 内部分组必须用**非捕获**形式 "(?:...)":
//
//	否则外层的 m[1]/m[2] 索引会被内部组挤位
//	(实测: b 被取成 ":00" —— 那正是内部 "(:\d{2})" 组).
const dateTimePattern = `\d{4}-\d{2}-\d{2}[T ]\d{2}:\d{2}(?::\d{2})?(?:\.[0-9]+)?(?:Z|[+-]\d{2}:?\d{2})?`

// rfc3339PairRe 匹配 "时间戳 <分隔符> 时间戳".
var rfc3339PairRe = regexp.MustCompile(
	`^\s*(` + dateTimePattern + `)\s*[~,\-]\s*(` + dateTimePattern + `)\s*$`)

// splitRFC3339PairByT 用正则切出两个 RFC3339 时间戳.
//
// ★ 为什么用正则而不是"找第二个 T" (2026-11-02 实测):
//
//	"2026-10-29T20:00:00-2026-10-30T08:00:00" 里:
//	  - 第一个 "T" 之后、第二个 "T" 之前有 3 个 "-"
//	    ("08:00:00-2026-10-30" 中的 "-"、"10-30" 中的 "-")
//	  ⇒ "找第二个 T 前的最后一个 -" 会切成
//	    a="2026-10-29T20:00:00-2026-10", b="30T08:00:00" ⇒ 解析失败.
//
//	⇒ 正则利用"完整日期时间形态"消歧:
//	  分隔符必须是**紧跟在一个完整时间戳之后**的那个字符,
//	  而日期内部的 "-" 后面跟的是 "MM-DD" (不构成完整时间戳).
func splitRFC3339PairByT(s string) (string, string, bool) {
	m := rfc3339PairRe.FindStringSubmatch(s)
	if m == nil {
		return "", "", false
	}
	return m[1], m[2], true
}

// parseRFC3339Pair 解析两个 RFC3339 时间戳.
//
// ★ 容错: 允许**不带时区**的写法 ("2026-10-29T20:00:00").
//
//	为什么: LLM 按 Schema 吐出的时间戳经常省略时区.
//	Go 的 time.RFC3339 布局**要求**时区 ⇒ 直接 Parse 会失败.
//	⇒ 补一层 "RFC3339 无时区" 布局, 按**本地时区**解释.
//
//	实测 (2026-11-02):
//	  "2026-10-29T20:00:00" (无时区) ⇒ 原实现 ok=false, 修复后 ok=true.
func parseRFC3339Pair(a, b string) (TimeRange, bool) {
	ta, ok1 := parseFlexibleTime(a)
	tb, ok2 := parseFlexibleTime(b)
	if !ok1 || !ok2 {
		return TimeRange{}, false
	}
	return TimeRange{Start: ta.Unix(), End: tb.Unix()}, true
}

// rfc3339NoZone 不带时区的 RFC3339 布局.
const rfc3339NoZone = "2006-01-02T15:04:05"

// parseFlexibleTime 解析时间戳, 容忍缺失时区.
//
// ★ 支持的布局 (按顺序尝试):
//  1. RFC3339 (带时区): "2026-10-29T20:00:00Z" / "...+08:00"
//  2. RFC3339 无时区:   "2026-10-29T20:00:00" (按本地时区)
//  3. 空格分隔:         "2026-10-29 20:00:00" (按本地时区)
//  4. 仅日期:           "2026-10-29" (按本地时区当天 00:00)
func parseFlexibleTime(s string) (time.Time, bool) {
	s = strings.TrimSpace(s)
	if s == "" {
		return time.Time{}, false
	}
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		return t, true
	}
	if t, err := time.Parse(rfc3339NoZone, s); err == nil {
		return t.In(time.Local), true
	}
	if t, err := time.Parse("2006-01-02 15:04:05", s); err == nil {
		return t.In(time.Local), true
	}
	if t, err := time.Parse("2006-01-02", s); err == nil {
		return t.In(time.Local), true
	}
	return time.Time{}, false
}

// chineseDurationRe 匹配"中文数字 + 时间单位"的相对时长.
//
// ★ 覆盖: "过去一小时" / "最近30分钟" / "近两天" / "前一周".
var chineseDurationRe = regexp.MustCompile(
	`(过去|最近|近|前)\s*([0-9一二两三四五六七八九十半]+)\s*(小时|钟头|分钟|分|天|周|个?月|秒)`)

// chineseNumMap 中文数字 → 阿拉伯数字.
var chineseNumMap = map[string]int{
	"零": 0, "一": 1, "两": 2, "二": 2, "三": 3, "四": 4, "五": 5,
	"六": 6, "七": 7, "八": 8, "九": 9, "十": 10, "半": 0,
}

// parseChineseNumber 解析中文数字 (支持 1~99 的常见写法).
func parseChineseNumber(s string) (int, bool) {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0, false
	}
	// 纯阿拉伯数字.
	if n, err := strconv.Atoi(s); err == nil {
		return n, true
	}
	// "十" / "十五" / "二十" / "二十三".
	if strings.Contains(s, "十") {
		parts := strings.Split(s, "十")
		var tens, ones int
		var ok bool
		if parts[0] == "" {
			tens, ok = 1, true // 十五 => 十 + 五
		} else {
			tens, ok = chineseNumMap[parts[0]]
		}
		if !ok {
			return 0, false
		}
		if len(parts) > 1 && parts[1] != "" {
			ones, ok = chineseNumMap[parts[1]]
			if !ok {
				return 0, false
			}
		}
		return tens*10 + ones, true
	}
	if v, ok := chineseNumMap[s]; ok {
		return v, true
	}
	return 0, false
}

// ParseChineseRange 解析中文时间表达.
//
// ★ 覆盖的表达 (对齐 GoalAgent Schema 的承诺 + 常见口语):
//
//	相对时长: "过去一小时" / "最近30分钟" / "近三天" / "前一周"
//	日历日:   "今天" / "昨天" / "前天"
//	时段:     "今天上午" / "今天下午" / "今天早上" / "今天晚上"
//	精确:     "今天15:30" / "昨天14点"
//
// ★ 为什么放在 scope 包 (而不是复用 search/intent.go):
//
//	search/intent.go 里有类似逻辑, 但它是**搜索意图**的私有实现,
//	依赖正则表 + 另一套优先级, 且不导出.
//	编排层 (GoalCompiler) 需要的是"把一个时间表达解析成窗口"的**纯函数**.
//	⇒ 在 scope 包实现一份**自足的**中文解析, 避免跨包耦合
//	  (search 依赖 chat/agent 等上层, 反向依赖会形成环).
//
// ★ 语义约定 (与 search 层一致):
//   - "今天" ⇒ [当天 00:00, now]
//   - "昨天" ⇒ [昨天 00:00, 今天 00:00]
//   - "前天" ⇒ [前天 00:00, 昨天 00:00]
//   - "过去N单位" ⇒ [now - N单位, now]
func ParseChineseRange(s string, now time.Time) (TimeRange, bool) {
	s = strings.TrimSpace(s)
	if s == "" {
		return TimeRange{}, false
	}
	// 1) 相对时长 ("过去一小时" / "最近30分钟").
	if m := chineseDurationRe.FindStringSubmatch(s); m != nil {
		n, ok := parseChineseNumber(m[2])
		if !ok || n <= 0 {
			return TimeRange{}, false
		}
		var dur time.Duration
		switch m[3] {
		case "小时", "钟头":
			dur = time.Duration(n) * time.Hour
		case "分钟", "分":
			dur = time.Duration(n) * time.Minute
		case "天":
			dur = time.Duration(n) * 24 * time.Hour
		case "周":
			dur = time.Duration(n) * 7 * 24 * time.Hour
		case "个月", "月":
			dur = time.Duration(n) * 30 * 24 * time.Hour
		case "秒":
			dur = time.Duration(n) * time.Second
		default:
			return TimeRange{}, false
		}
		end := now.Unix()
		return TimeRange{Start: end - int64(dur.Seconds()), End: end}, true
	}
	// 2) 日历日 ("今天" / "昨天" / "前天").
	//
	//	★★ 必须用**互斥匹配**而不是 Contains:
	//	"昨天今天" 这种畸形串, Contains 会先命中"昨天" ⇒ 静默接受垃圾.
	//	⇒ 先剥离时段词 (上午/下午/早上/晚上/凌晨/中午), 再**精确**比对日历词.
	stripped := stripDayPeriodWords(s)
	switch {
	case stripped == "前天":
		day := startOfDay(now).Add(-48 * time.Hour)
		return TimeRange{Start: day.Unix(), End: day.Add(24 * time.Hour).Unix()}, true
	case stripped == "昨天":
		day := startOfDay(now).Add(-24 * time.Hour)
		return TimeRange{Start: day.Unix(), End: day.Add(24 * time.Hour).Unix()}, true
	case stripped == "今天":
		day := startOfDay(now)
		return TimeRange{Start: day.Unix(), End: now.Unix()}, true
	}
	// 3) 精确时刻 ("今天15:30" / "昨天14点").
	if m := chineseClockRe.FindStringSubmatch(s); m != nil {
		hour, err := strconv.Atoi(m[2])
		if err != nil || hour < 0 || hour > 23 {
			return TimeRange{}, false
		}
		minute := 0
		if m[3] != "" {
			minute, err = strconv.Atoi(m[4])
			if err != nil || minute < 0 || minute > 59 {
				return TimeRange{}, false
			}
		}
		offset := 0
		if strings.Contains(s, "昨天") {
			offset = -1
		} else if strings.Contains(s, "前天") {
			offset = -2
		}
		dayStart := startOfDay(now).Add(time.Duration(offset) * 24 * time.Hour)
		start := dayStart.Add(time.Duration(hour)*time.Hour + time.Duration(minute)*time.Minute)
		return TimeRange{Start: start.Unix(), End: start.Add(time.Hour).Unix()}, true
	}
	return TimeRange{}, false
}

// dayPeriodWords 时段词 (剥离后不影响日历日判定).
var dayPeriodWords = []string{"上午", "下午", "早上", "晚上", "凌晨", "中午", "傍晚", "半夜"}

// stripDayPeriodWords 剥离时段词, 只留日历主体.
func stripDayPeriodWords(s string) string {
	out := s
	for _, w := range dayPeriodWords {
		out = strings.ReplaceAll(out, w, "")
	}
	return strings.TrimSpace(out)
}

// chineseClockRe 匹配 "今天15:30" / "昨天14点" 形式.
var chineseClockRe = regexp.MustCompile(`(今天|昨天|前天)\s*([0-9]{1,2})\s*[:：点]\s*([0-9]{1,2})?`)

// startOfDay 返回当天 00:00 (本地时区).
func startOfDay(t time.Time) time.Time {
	return time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, t.Location())
}

// BuildScopedArgs 从 Scope 构造下层请求的过滤参数.
//
// ★ 这是**唯一**允许构造 camera/time 过滤参数的地方 (审计不变式 I-SCOPE):
//
//	func BuildScopedArgs(sc scope.Scope, extra map[string]any) map[string]any
//
//	规则:
//	  1. Scope 有摄像头 ⇒ 下发 camera_ids (复数数组, **不是**单字符串);
//	  2. Scope 有时间窗 ⇒ 下发 time_range {start,end};
//	  3. Scope.ExplicitAll ⇒ 下发 explicit_all=true (让下游知道"这是显式全量",
//	     而不是"参数丢了");
//	  4. extra 里的同名 key 优先 (允许 Recipe 作者**收窄**范围, 但不能放宽).
//
// ★ 关于 extra 的优先权与不变式的关系:
//
//	不变式要求 Actual ⊆ Declared. 若 extra 能**放宽**范围
//	(如 extra 带 camera_ids=[all], 而 Scope 只允许 cam-1),
//	不变式就会被破坏.
//
//	因此本函数**校验** extra 不得放宽:
//	  - extra 的 camera_ids 必须是 Scope.CameraIDs 的子集;
//	  - extra 的 time_range 必须是 Scope.Time 的子区间;
//	  - 违反时**收紧到 Scope** (而不是报错) —— 因为 Recipe 的显式声明
//	    意图是"更精确", 若它比 Scope 更宽, 说明它写错了, 收紧是安全侧.
func BuildScopedArgs(sc Scope, extra map[string]any) map[string]any {
	args := map[string]any{}
	for k, v := range extra {
		args[k] = v
	}
	sc = sc.Normalize()

	// ★ 先处理 extra 里的范围参数: 若它比 Scope 更宽, 收紧到 Scope.
	if ids, ok := args["camera_ids"].([]string); ok && sc.HasCamera() {
		args["camera_ids"] = narrowCameras(sc.CameraIDs, ids)
	}
	if tr, ok := args["time_range"].(map[string]any); ok && sc.HasTime() {
		args["time_range"] = narrowTime(sc.Time, tr)
	}

	if _, ok := args["camera_ids"]; !ok && sc.HasCamera() {
		args["camera_ids"] = sc.CameraIDs
	}
	if _, ok := args["time_range"]; !ok && sc.HasTime() {
		args["time_range"] = map[string]any{
			"start": sc.Time.Start,
			"end":   sc.Time.End,
		}
	}
	if sc.ExplicitAll {
		if _, ok := args["explicit_all"]; !ok {
			args["explicit_all"] = true
		}
	}
	return args
}

// narrowCameras 把 extra 的摄像头列表收紧到 Scope 允许的子集.
//
// ★ 为什么是"收紧"而不是"报错":
//
//	Recipe 是运营配置, 写错一个摄像头 ID 不该让整条链路崩掉;
//	而"放宽"是安全问题. 收紧是安全侧行为 (fail-safe).
//
//	★ 若交集为空 ⇒ 返回 Scope 本身的列表 (而不是空列表):
//	空列表在下游语义是"全部摄像头" (最危险) ⇒ 绝不能产生空列表.
func narrowCameras(allowed, requested []string) []string {
	if len(allowed) == 0 {
		return requested
	}
	set := make(map[string]bool, len(allowed))
	for _, a := range allowed {
		set[a] = true
	}
	out := make([]string, 0, len(requested))
	for _, r := range requested {
		if set[r] {
			out = append(out, r)
		}
	}
	if len(out) == 0 {
		return allowed
	}
	return out
}

// narrowTime 把 extra 的时间窗收紧到 Scope 允许的子区间.
func narrowTime(allowed scopeTime, requested map[string]any) map[string]any {
	rs, rok := toInt64(requested["start"])
	re, eok := toInt64(requested["end"])
	if !rok || !eok {
		return map[string]any{"start": allowed.Start, "end": allowed.End}
	}
	// 取交集.
	s, e := rs, re
	if s < allowed.Start {
		s = allowed.Start
	}
	if e > allowed.End {
		e = allowed.End
	}
	if e < s {
		// 交集为空 ⇒ 用 Scope 的窗口 (安全侧).
		return map[string]any{"start": allowed.Start, "end": allowed.End}
	}
	return map[string]any{"start": s, "end": e}
}

// scopeTime 是 Scope.Time 的别名 (便于签名书写).
type scopeTime = TimeRange

// toInt64 把 any 转为 int64 (兼容 float64/int/int64/string).
func toInt64(v any) (int64, bool) {
	switch t := v.(type) {
	case int64:
		return t, true
	case int:
		return int64(t), true
	case float64:
		return int64(t), true
	case string:
		var n int64
		if _, err := fmt.Sscanf(t, "%d", &n); err == nil {
			return n, true
		}
	}
	return 0, false
}
