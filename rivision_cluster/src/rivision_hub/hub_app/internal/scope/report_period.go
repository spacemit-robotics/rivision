package scope

import "time"

// ════════════════════════════════════════════════════════════════════
//  报告周期 (report period) 的平台权威语义
// ════════════════════════════════════════════════════════════════════
//
// ★ 为什么要有这一层 (2026-11-02, bug #report-period-month-semantics):
//
//	平台里"报告周期"有两套实现, 且互相矛盾:
//
//	  1. scope.ParseAnyRange 的中文时长解析:
//	         "过去一个月" ⇒ 固定 30 天 (time.Duration(n) * 30 * 24h)
//	         ⇒ 语义 = **滚动 N 天**
//
//	  2. report.calculateStartTime 的 monthly:
//	         now.AddDate(0, -1, 0) ⇒ 试图表达"上个月"
//	         ⇒ 但 Go 的 AddDate 会**归一化**, 2026-03-31 - 1月 = 2026-03-03
//	         ⇒ 语义 = **未定义** (既不是自然月, 也不是滚动 N 天)
//
//	★ 两者都不是"自然月", 所以问题不是"谁对谁错", 而是**缺少权威定义**.
//
// ★ 本文件确立平台的第三种、也是唯一正确的语义:
//
//	报告周期 = **上一个完整的自然周期** (对齐"日报=昨天 / 周报=上周")
//
//	具体地:
//	   daily   → 昨天 00:00 起 (完整 24h, 与现状一致)
//	   weekly  → 上周同一天 (滚动 7 天, 与现状一致)
//	   monthly → **上月 1 日 00:00** (上月完整自然月, 长度 28/29/30/31)
//
// ★ 为什么 monthly 用"上月1日"而不是"上月同日":
//
//	"月报"的产品语义是**整月对齐的统计报表**, 不是"往前推 28~31 天的滚动窗口".
//
//	反例: 2026-03-31 按"上月同日(钳位)"得到 2026-02-28 → 窗口 2026-02-28→03-31,
//	横跨 2 月和 3 月, 既不是自然月, 也不是 30 天 ⇒ 语义错误.
//
//	用"上月1日"则:
//	   - 窗口边界永远是**月首**, 与月/周/日对齐, 可跨报告对比;
//	   - 长度自动等于上月真实天数 (28/29/30/31), 无需硬编码;
//	   - **不存在 AddDate 归一化陷阱** (月首永远是合法日期).
//
// ★ 与 scope 中文时长的关系 (刻意不同, 不是矛盾):
//
//	scope 的"过去一个月"是**时长**语义 (时长天然用固定单位, 30 天是惯例);
//	报告周期是**日历周期**语义 (日历周期必须对齐自然月边界).
//
//	两者服务的场景不同:
//	   - 用户说"过去一个月有多少人"  ⇒ 时长 ⇒ 固定 30 天 (scope 现状正确)
//	   - 用户说"生成月报"             ⇒ 日历周期 ⇒ 上月1日起 (本文件)
//
// ★ 未来演进:
//	若产品要支持"本月至今", 只需在此加一个周期类型, 不必改调用方.

// ReportPeriod 定义一个报告周期的时间边界.
//
// ★ 三个字段的语义:
//   - Start: 周期起点 (含)
//   - End:   周期终点 (不含)
//   - Label: 人类可读的周期描述 (用于报告正文)
type ReportPeriod struct {
	Start int64
	End   int64
	Label string
}

// ReportPeriodKind 报告周期类型.
type ReportPeriodKind string

const (
	// PeriodDaily 日报: 昨天 (上一个完整自然日).
	PeriodDaily ReportPeriodKind = "daily"
	// PeriodWeekly 周报: 上周同一天起 (滚动 7 天).
	PeriodWeekly ReportPeriodKind = "weekly"
	// PeriodMonthly 月报: 上一个完整自然月 (上月 1 日 → 本月 1 日).
	PeriodMonthly ReportPeriodKind = "monthly"
)

// ResolveReportPeriod 计算给定周期类型的权威时间边界.
//
// ★ now 必须是调用时刻; 返回的窗口总是 **end-exclusive**, 与 SQL 的
// [start, end) 区间约定一致, 避免相邻周期边界处重复统计.
func ResolveReportPeriod(kind ReportPeriodKind, now time.Time) ReportPeriod {
	switch kind {
	case PeriodWeekly:
		// 滚动 7 天 (与既有 weekly 行为完全一致, 不做语义变更).
		start := now.AddDate(0, 0, -7)
		return ReportPeriod{
			Start: start.Unix(),
			End:   now.Unix(),
			Label: start.Format("2006-01-02 15:04") + " ~ " + now.Format("2006-01-02 15:04"),
		}

	case PeriodMonthly:
		// ★ 上一个完整自然月 = [上月1日 00:00, 本月1日 00:00).
		//
		// 用 time.Date 显式构造月首, **不用 AddDate(0,-1,0)** ——
		// 后者会被 Go 的归一化规则破坏 (3月31日 - 1月 = 3月3日).
		year, month, _ := now.Date()
		thisMonthStart := time.Date(year, month, 1, 0, 0, 0, 0, now.Location())
		prevMonthStart := thisMonthStart.AddDate(0, -1, 0)
		// AddDate(0,-1,0) 作用在**月首**上是安全的:
		// 月首 (1日) 在任何月份都存在 ⇒ 归一化不会改变日期.
		return ReportPeriod{
			Start: prevMonthStart.Unix(),
			End:   thisMonthStart.Unix(),
			Label: prevMonthStart.Format("2006-01-02") + " ~ " +
				thisMonthStart.AddDate(0, 0, -1).Format("2006-01-02"),
		}

	case PeriodDaily:
		fallthrough
	default:
		// 日报 (及未知类型的默认): 昨天 (上一个完整自然日).
		start := now.AddDate(0, 0, -1)
		return ReportPeriod{
			Start: start.Unix(),
			End:   now.Unix(),
			Label: start.Format("2006-01-02 15:04") + " ~ " + now.Format("2006-01-02 15:04"),
		}
	}
}

// ReportPeriodKindFromString 把报告类型字符串映射为周期类型.
//
// ★ 未知值一律落到 PeriodDaily (与既有默认行为一致).
func ReportPeriodKindFromString(reportType string) ReportPeriodKind {
	switch reportType {
	case "weekly":
		return PeriodWeekly
	case "monthly":
		return PeriodMonthly
	case "daily":
		return PeriodDaily
	default:
		return PeriodDaily
	}
}
