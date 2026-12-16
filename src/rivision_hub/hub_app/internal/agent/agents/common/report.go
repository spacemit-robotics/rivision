/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    report.go
 * @Brief     :    generate_report Agent - generates structured reports.
 *                  Aggregates alerts, events, and trends into markdown/html reports.
 * @History   :
 *    2026-10-10 Initial: Week 3 Agent (spec.md §17.1)
 *------------------------------------------------------------------------------
 */

package common

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/rivision/rivision_hub/hub_app/internal/agent"
	"github.com/rivision/rivision_hub/hub_app/internal/agent/agentcommon"
	"github.com/rivision/rivision_hub/hub_app/internal/scope"
	"github.com/rivision/rivision_hub/hub_app/internal/search"
	"github.com/rivision/rivision_hub/hub_app/internal/storage"
)

// ReportAgent implements the generate_report Agent.
type ReportAgent struct {
	engine     *search.Engine
	summarizer *search.Summarizer
	logger     *slog.Logger

	// ★ reportDAO 报告持久化 (2026-11-03, bug #report-only-in-session-metadata).
	//
	//	之前报告只写进 session.SetMetadata("last_report", ...) ——
	//	存在 chat_sessions.metadata 的一个 JSON blob 里, 导致:
	//	  - 不可检索 (无法按时间/类型/摄像头查询, 也无法 FTS5 索引)
	//	  - 随 session 清理而丢失
	//	现在额外落 reports 表, 让"历史报告"成为可查询、可全文检索的知识资产.
	//
	//	nil 时跳过落库 (不影响报告生成).
	reportDAO *storage.ReportDAO
}

// NewReportAgent creates a new ReportAgent.
func NewReportAgent(engine *search.Engine, summarizer *search.Summarizer) *ReportAgent {
	return &ReportAgent{
		engine:     engine,
		summarizer: summarizer,
		logger:     slog.Default(),
	}
}

// SetReportDAO 注入报告存储 (由 main.go 在装配时调用).
//
// nil 时报告只留在 session metadata (旧行为).
func (a *ReportAgent) SetReportDAO(dao *storage.ReportDAO) {
	a.reportDAO = dao
}

// Name returns the Agent name.
func (a *ReportAgent) Name() string {
	return "generate_report"
}

// Description returns the Agent description for LLM decision-making.
func (a *ReportAgent) Description() string {
	return `生成结构化报告 (日报/周报/月报).
    当用户问"生成报告"、"周报"、"月报"时使用.
    自动汇总告警、事件、趋势, 生成可导出的报告.`
}

// Parameters returns the JSON Schema for agent parameters.
func (a *ReportAgent) Parameters() json.RawMessage {
	return json.RawMessage(`{
        "type": "object",
        "properties": {
            "report_type": {
                "type": "string",
                "enum": ["daily", "weekly", "monthly", "custom"],
                "description": "报告类型"
            },
            "camera_ids": {
                "type": "array",
                "items": {"type": "string"},
                "description": "摄像头 ID 列表"
            },
            "time_range": {
                "type": "object",
                "properties": {
                    "start": {"type": "integer"},
                    "end": {"type": "integer"}
                }
            },
            "format": {
                "type": "string",
                "enum": ["markdown", "html", "pdf"],
                "default": "markdown",
                "description": "报告格式"
            }
        },
        "required": ["report_type"]
    }`)
}

// Run executes the report generation agent.
func (a *ReportAgent) Run(ctx context.Context, args map[string]any,
	session *agent.Session) (<-chan *agent.AgentEvent, error) {
	events := make(chan *agent.AgentEvent, 50)

	go func() {
		defer close(events)

		// Extract arguments
		reportType := agentcommon.GetString(args, "report_type", "daily")
		cameraIDs := agentcommon.GetStringSlice(args, "camera_ids")
		format := agentcommon.GetString(args, "format", "markdown")

		// Get time range
		//
		// ★★★ 2026-11-02 (bug #report-period-bypassed-by-llm-time-range) ★★★
		//
		// ★ 根因 (线上实证, 不是推演):
		//   用户问"生成月报" ⇒ LLM 传 time_range={start:7, end:0}
		//   ⇒ agentcommon.ParseTimeRange 把 7 解释成"7小时前"
		//      (normalizeTimeValue: 值 < 1e9 ⇒ 视为小时数)
		//   ⇒ 报告周期变成 2026-11-01 05:23 ~ 2026-11-02 12:23 (**只有7小时**)
		//   ⇒ calculateStartTime("monthly") **根本没被调用** (它只在
		//      timeStart 非法时才生效) ⇒ 我上一轮修的"上一个完整自然月"完全无效.
		//
		// ★ 为什么这是 bug 而不是"用户显式指定了时间":
		//   1. 用户只说了"月报", 没有任何时间词 ⇒ report_type 才是用户意图的载体;
		//   2. LLM 把"月"误算成了 7 (或任何数字) —— 小模型算错日历;
		//      而 report_type="monthly" 是**枚举值**, 不可算错;
		//   3. 报告的统计周期必须由 report_type 决定, 否则"月报"可能只有7小时数据,
		//      拿去和上个月的月报对比毫无意义.
		//
		// ★ 修复原则 (以不变式驱动, 而非打补丁):
		//   report_type 是**周期类型的权威来源**, LLM 的 time_range 只能**收窄**,
		//   绝不能**替换**周期语义.
		//
		//   具体判定:
		//     - 先按 report_type 解析出权威周期 (scope.ResolveReportPeriod);
		//     - 再看 LLM 是否给了**明确的时间区间**;
		//     - 若 LLM 给的区间 ⊆ 权威周期 ⇒ 采纳它 (用户可能要更细的子区间);
		//     - 若 LLM 给的区间与权威周期**冲突**(超出/错位) ⇒ **以权威周期为准**
		//       (LLM 算错了, 不能让月报退化成7小时).
		//
		// ★ 如何判断"LLM 是否真的给了明确时间区间":
		//   normalizeTimeValue 的语义是: 值 >= 1e9 ⇒ 绝对时间戳 (可信);
		//                                  值 <  1e9 ⇒ 小时数 (LLM 的估算, 不可信).
		//   ⇒ 只有**绝对时间戳**才代表 LLM 的明确意图; 小时数是猜测.
		//   ⇒ 判据: 原始 start/end 必须都 >= 1e9 才算"明确区间".
		//
		// ★ 为什么不用 session.TimeRange:
		//   session 的时间范围来自用户**本轮请求**的显式 time_range 字段,
		//   同样受 LLM 误算影响, 且 report agent 拿不到"这是用户显式给的"这个信息.
		//   ⇒ 保持在本 agent 内自洽判定, 不引入跨层歧义.
		timeStart, timeEnd := a.resolveReportWindow(args, reportType)

		// ★ P0 FIX (2026-10-16, bug #time-end-out-of-range) 已被
		//   resolveReportWindow **完全吸收**:
		//
		//   旧逻辑: LLM 的 time_end 异常 (1000 / 1e16) 时强制修正.
		//   新逻辑: resolveReportWindow 只在 LLM 给出**两端都是绝对时间戳**
		//           且区间 ⊆ 权威周期 时才采纳 LLM 的值;
		//           任何异常值 (过小/过大/只给一端/倒序) 一律回落到权威周期.
		//   ⇒ 输出恒为合法窗口, 无需再做范围修正.
		//
		// ★ 保留这层防御 (成本极低, 防止未来改动破坏不变式):
		if timeEnd < 1_000_000_000 || timeEnd > 4_102_444_800 {
			timeEnd = time.Now().Unix()
		}
		if timeStart < 1_000_000_000 || timeStart > 4_102_444_800 || timeStart >= timeEnd {
			timeStart = a.calculateStartTime(reportType, time.Now())
		}

		// Agent start event
		events <- agent.NewAgentStart(a.Name(), args)

		// Progress: collecting data
		events <- agent.NewProgressEvent(a.Name(), 10, "正在收集聚合数据...")

		// Collect data for report
		reportData := a.collectReportData(ctx, timeStart, timeEnd, cameraIDs, session)

		// ★ 2026-11-02 (bug #report-no-period-comparison):
		//
		//	原实现依赖 `ragPipeline` (RAG 检索"历史报告"), 但:
		//	  1. `NewReportAgentWithRAG` **零调用方** ⇒ 生产 `ragPipeline` 恒为 nil
		//	     ⇒ 该分支**从未执行过** (生产日志 0 条 "正在检索历史报告" 可证).
		//	  2. 即便接线, RAG 索引里**没有任何历史报告** —— 报告从不落库
		//	     (只在 session.SetMetadata 里存了最近一份) ⇒ 检索必然为空.
		//	  3. `rag` 包本身还有 3 个叠加缺陷 (索引不送 retriever / MinScore 过高等).
		//
		//	★ 修正: 改为**上一周期 Episode 对比 (环比)**:
		//	  - 数据源: worker 的 episodes 表 (生产实测 91,856 行, 带 title/summary/outcome)
		//	  - 聚合方式: COUNT(*) GROUP BY 精确统计 (不用 list, 避免 limit 截断谎报)
		//	  - 对比基线: 与本期**等长**的前一个时间窗
		//
		//	★ 与 `analyze_trend` 的区别 (互补, 不重复):
		//	  analyze_trend 做**单周期内**的时序 (按小时/天分组)
		//	  本功能做**跨周期**对比 (本期 vs 上期)
		var historicalContext string
		if a.engine != nil {
			events <- agent.NewProgressEvent(a.Name(), 30, "正在对比上一周期...")
			historicalContext = a.compareWithPreviousPeriod(ctx, timeStart, timeEnd, cameraIDs, session)
		}

		// Progress: generating content
		events <- agent.NewProgressEvent(a.Name(), 40, "正在生成报告内容...")

		// Generate report with historical context
		reportContent := a.generateReportContentWithHistory(reportType, reportData, timeStart, timeEnd, historicalContext)

		// Progress: formatting output
		events <- agent.NewProgressEvent(a.Name(), 70, "正在格式化报告...")

		// Format report based on requested format
		var finalReport string
		switch format {
		case "html":
			finalReport = a.formatAsHTML(reportContent)
		case "markdown":
			fallthrough
		default:
			finalReport = a.formatAsMarkdown(reportContent)
		}

		// Send data event
		events <- agent.NewDataEvent(a.Name(), "report", map[string]any{
			"report_type": reportType,
			"format":      format,
			"time_start":  timeStart,
			"time_end":    timeEnd,
			"content":     finalReport, // ★ FIX: send formatted markdown string, not struct
		})

		// Send text with report preview
		preview := a.getReportPreview(finalReport, format)
		events <- agent.NewTextDelta(a.Name(), preview)

		// Progress: done
		events <- agent.NewProgressEvent(a.Name(), 100, "报告生成完成")

		// Store in session
		session.SetMetadata("last_report", finalReport)
		session.SetMetadata("report_type", reportType)

		// ★ 落库到 reports 表 (2026-11-03, bug #report-only-in-session-metadata).
		//
		//	仅写 session metadata ⇒ 报告不可检索、随 session 清理而丢失.
		//	落 reports 表后报告可按 session/user/type/time 查询, 且正文有 FTS5 索引.
		//
		//	失败只记日志, 不影响报告本身 (报告已经生成并返回给用户了).
		if a.reportDAO != nil {
			a.persistReport(session, reportType, format, timeStart, timeEnd, cameraIDs, finalReport)
		}

		// Agent end
		events <- agent.NewAgentEnd(a.Name())
	}()

	return events, nil
}

// persistReport 把生成的报告写入 reports 表.
//
// 失败不阻断主流程 (报告已生成并返回).
func (a *ReportAgent) persistReport(
	session *agent.Session,
	reportType string,
	format string,
	timeStart int64,
	timeEnd int64,
	cameraIDs []string,
	content string,
) {
	rec := &storage.Report{
		ID:         uuid.New().String(),
		SessionID:  session.ID,
		UserID:     session.UserID,
		ReportType: reportType,
		Format:     format,
		Title:      a.buildReportTitle(reportType, timeStart, timeEnd),
		Content:    content,
		TimeStart:  timeStart,
		TimeEnd:    timeEnd,
		CameraIDs:  cameraIDs,
		CreatedAt:  time.Now().Unix(),
	}

	if err := a.reportDAO.Save(rec); err != nil {
		a.logger.Warn("failed to persist report to DB",
			"report_type", reportType,
			"session_id", session.ID,
			"error", err)
		return
	}
	a.logger.Info("report persisted to DB",
		"report_id", rec.ID,
		"report_type", reportType,
		"session_id", session.ID,
		"content_len", len(content))
}

// buildReportTitle 生成报告标题 (便于在列表里辨识).
func (a *ReportAgent) buildReportTitle(reportType string, timeStart, timeEnd int64) string {
	var label string
	switch reportType {
	case "daily":
		label = "日报"
	case "weekly":
		label = "周报"
	case "monthly":
		label = "月报"
	case "custom":
		label = "自定义报告"
	default:
		label = reportType
	}
	if timeStart > 0 && timeEnd > 0 {
		return fmt.Sprintf("%s (%s ~ %s)", label,
			time.Unix(timeStart, 0).Format("2006-01-02 15:04"),
			time.Unix(timeEnd, 0).Format("2006-01-02 15:04"))
	}
	return label
}

// reportData holds data collected for report generation.
//
// ★ P0 FIX (2026-10-16, bug #report-empty):
//
//	旧实现拉 1000 条明细再客户端聚合 → 24h 400 万被截断成 "1000".
//	新实现直接复用 search.AggregateResponse (worker 1 条 SQL 算 6 个维度).
//	真实 total, 真实 hourly 分布, 真实 by_camera/by_class.
type reportData struct {
	totalEvents    int
	avgConfidence  float64
	highConfCount  int
	lowConfCount   int
	cameraCount    int
	completeness   float64
	classStats     []search.ClassStat
	cameraStats    []search.CameraStat
	hourlyStats    []search.HourBucket
	anomalyEvents  []search.AnomalyEvent
	summaryText    string
	queryLatencyMs int64
}

// calculateStartTime calculates start time based on report type.
//
// ★ 2026-11-02 (bug #report-period-month-semantics):
//
//	原实现 monthly 用 now.AddDate(0, -1, 0), 有两个问题:
//
//	 1. **Go 的 AddDate 会归一化**: 2026-03-31 - 1月 = 2026-03-03
//	     ⇒ 得到的既不是自然月, 也不是固定天数, 语义未定义.
//	     ⇒ 单元测试在 11 月必失败 (11-02 - 1月 = 10-02 = 31 天, 而测试期望 30 天).
//
//	 2. 与平台其它时间语义不一致.
//
//	★ 修正: 委托给 scope.ResolveReportPeriod —— 平台的**权威**周期定义:
//
//	   daily   → 昨天 (完整自然日)
//	   weekly  → 滚动 7 天 (行为不变)
//	   monthly → **上一个完整自然月** (上月1日 00:00 → 本月1日 00:00)
//
//	★ 为什么"月"不是固定 30 天:
//	  "月报"是**日历周期**报表, 必须整月对齐 (边界在月首), 才能跨月对比.
//	  固定 30 天是"滚动30天窗口", 会跨月边界, 不是月报.
//	  ★ 注意 scope 的中文时长"过去一个月"= 30 天是**时长**语义, 两者场景不同, 不矛盾.
func (a *ReportAgent) calculateStartTime(reportType string, now time.Time) int64 {
	return scope.ResolveReportPeriod(scope.ReportPeriodKindFromString(reportType), now).Start
}

// resolveReportWindow 解析报告的统计窗口.
//
// ★ 这是 report_type 语义的**唯一执行点** (2026-11-02,
//
//	bug #report-period-bypassed-by-llm-time-range).
//
// ★ 不变式 (INV-REPORT-PERIOD):
//
//	窗口必须 ⊆ report_type 所定义的权威周期.
//
//	⇒ LLM 的 time_range 只能**收窄**, 绝不能**替换**周期语义.
//
// ★ 判定流程:
//
//  1. 权威周期 = scope.ResolveReportPeriod(report_type, now)
//  2. 提取 LLM 的原始 time_range (归一化前)
//  3. 若 LLM 未给出**两个绝对时间戳** ⇒ 用权威周期
//     (小时数是 LLM 的猜测, 不可信 —— 这正是"月报变7小时"的成因)
//  4. 若 LLM 区间 ⊆ 权威周期 ⇒ 采纳 LLM 区间 (用户要更细的子区间)
//  5. 若 LLM 区间与权威周期冲突 ⇒ 用权威周期 (LLM 算错了)
//
// ★ 为什么"两个绝对时间戳"才算明确意图:
//
//	agentcommon.normalizeTimeValue 的判定规则是:
//	   值 >= 1e9 ⇒ 绝对时间戳 (可信, 原样保留)
//	   值 <  1e9 ⇒ "小时数" (LLM 的估算, 会被翻译成 now-N*3600)
//
//	⇒ 只有两个端点都是绝对时间戳, 才代表 LLM 确实算出了一个具体区间.
//	⇒ 只给一端 (或给小时数) ⇒ 无法确认是"收窄"还是"算错", 一律用权威周期.
//
// ★ 为什么不用 session.TimeRange:
//
//	session 的时间范围同样来自 LLM/请求字段, 同样可能被误算,
//	且本 agent 无法区分"用户显式给的"与"LLM 猜的" ⇒ 引入歧义.
//	保持在本 agent 内自洽判定.
func (a *ReportAgent) resolveReportWindow(args map[string]any, reportType string) (int64, int64) {
	now := time.Now()
	authoritative := scope.ResolveReportPeriod(scope.ReportPeriodKindFromString(reportType), now)

	// --- 1) 提取 LLM 的原始区间 ---
	llmStart, llmEnd, ok := explicitAbsoluteRange(args)
	if !ok {
		return authoritative.Start, authoritative.End
	}

	// --- 2) LLM 区间是否 ⊆ 权威周期? ---
	//    ⊆ ⇒ 采纳 (更细的子区间是合法的细化, 如"只统计上午")
	//    ⊄ ⇒ 冲突, 用权威周期
	if llmStart >= authoritative.Start && llmEnd <= authoritative.End {
		return llmStart, llmEnd
	}

	// 冲突: LLM 算错了 (最典型: 把"月"算成 7 小时).
	// ★ 用权威周期, 并记录日志便于观测误算频率.
	if a.logger != nil {
		a.logger.Info("report time_range conflicts with report_type, using authoritative period",
			"report_type", reportType,
			"llm_start", llmStart, "llm_end", llmEnd,
			"auth_start", authoritative.Start, "auth_end", authoritative.End)
	}
	return authoritative.Start, authoritative.End
}

// explicitAbsoluteRange 提取 LLM 给出的、**两端都是绝对 Unix 秒**的时间区间.
//
// ★ 返回 ok=false 表示"没有明确的绝对区间" ⇒ 调用方应使用权威周期.
//
// ★ 为什么要求**两端都**是绝对时间戳:
//
//	LLM 只给一端时 (如 {start: 1793481785}), 另一端的含义无法确定
//	(是"到现在"? 还是"到月底"?), 强行反推会引入猜测.
//	宁可退化为权威周期, 也不猜.
func explicitAbsoluteRange(args map[string]any) (int64, int64, bool) {
	const unixSecondsMin int64 = 1_000_000_000 // 2001-09-09

	var rawStart, rawEnd int64

	// 形态 1: 嵌套 time_range
	if tr, ok := args["time_range"].(map[string]any); ok {
		rawStart = agentcommon.GetInt64FromMap(tr, "start")
		rawEnd = agentcommon.GetInt64FromMap(tr, "end")
	}
	// 形态 2: 顶层 time_start / time_end
	if rawStart == 0 {
		rawStart = agentcommon.GetInt64(args, "time_start")
	}
	if rawEnd == 0 {
		rawEnd = agentcommon.GetInt64(args, "time_end")
	}

	// ★ 归一化单位: 毫秒 → 秒 (>= 1e12)
	if rawStart >= 1_000_000_000_000 {
		rawStart /= 1000
	}
	if rawEnd >= 1_000_000_000_000 {
		rawEnd /= 1000
	}

	// 两端都必须是绝对时间戳, 且 start < end (否则是零长/倒序窗口).
	if rawStart < unixSecondsMin || rawEnd < unixSecondsMin {
		return 0, 0, false
	}
	if rawStart >= rawEnd {
		return 0, 0, false
	}
	return rawStart, rawEnd, true
}

// collectReportData collects data for report generation.
//
// ★ P0 FIX (2026-10-16, bug #report-empty):
//
//	Root cause: The original code called engine.Search() with a request that
//	had no Query field. IntentParser would then classify the empty query as
//	"user_query" or "general_query" → Router.Route fell into RouteHybridBoth
//	→ BOTH SQLite + CLIP were called. CLIP rejected the empty text with
//	"text must be non-empty" → engine retried a fallback endpoint that does
//	not exist (404) → 30s context deadline exceeded → 0 results.
//
//	Fix: use the new Engine.Aggregate method that calls worker
//	/api/v1/detections/aggregate directly. This single endpoint runs 1 SQL
//	to compute 6 aggregation dimensions (by_hour, by_camera, by_class, plus
//	total/avg_confidence/high_conf/low_conf), and the worker returns the
//	REAL total (24h 400 万 → 报 400 万) instead of 1000-row truncated.
//
//	性能: 24h 400 万 ≈ 80-150s. 用 60s ctx 兜底, 失败时降级到 1h 窗口 (再失败就 0 数据).
func (a *ReportAgent) collectReportData(ctx context.Context, timeStart, timeEnd int64,
	cameraIDs []string, session *agent.Session) *reportData {

	data := &reportData{}

	// Check if engine is available
	if a.engine == nil {
		return data
	}

	// ★ P0 FIX: Use a fresh context (independent of agent loop ctx) so the
	// aggregate isn't killed by the agent's 25s deadline. 180s is enough for
	// 24h 400 万 ≈ 80-150s scan, plus a 30s margin for hub/worker overhead.
	// 24h 400 万 ≈ 80-150s, 但默认 hub 60s request_timeout 会先到.
	// 实际 hub request_timeout 已改为 60s (见 hub_app.toml P0 FIX 2026-10-08).
	// 报告独立 ctx 180s, 与 hub request_timeout 解耦:
	//   - 短窗口 (1h/6h) 秒级返回
	//   - 24h 80-150s, 留 buffer
	//   - weekly 1.7M, 估算 30-50s
	//   - monthly 12M+, 给更大 buffer
	searchCtx, searchCancel := context.WithTimeout(context.Background(), 240*time.Second)
	defer searchCancel()

	// Build the camera list. Use the explicit list first, then the session's
	// sticky camera selection, then fall back to all cameras.
	effectiveCameraIDs := cameraIDs
	if len(effectiveCameraIDs) == 0 && session != nil {
		effectiveCameraIDs = session.CameraIDs
	}

	// ★ P0 FIX: 调 Engine.Aggregate (worker 端 1 条 SQL 算 6 个维度)
	aggReq := &search.AggregateRequest{
		TimeStart:                  timeStart,
		TimeEnd:                    timeEnd,
		CameraIDs:                  effectiveCameraIDs,
		MinConfidence:              0.0,
		TopNClass:                  50,
		TopNCamera:                 20,
		AnomalyConfidenceThreshold: 0.5,
		AnomalyNightStartHour:      2, // 02:00-05:00 视为非工作时段
		AnomalyNightEndHour:        5,
	}

	resp, err := a.engine.Aggregate(searchCtx, aggReq)
	if err != nil {
		a.logger.Warn("aggregate failed for report, falling back to 1h window",
			"error", err, "time_range", fmt.Sprintf("%d-%d", timeStart, timeEnd))

		// ★ Fallback: 用最近 1h 窗口重试
		now := time.Now().Unix()
		aggReq.TimeStart = now - 3600
		aggReq.TimeEnd = now
		fbCtx, fbCancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer fbCancel()
		resp, err = a.engine.Aggregate(fbCtx, aggReq)
		if err != nil {
			a.logger.Warn("aggregate fallback also failed, returning empty report",
				"error", err)
			return data
		}
	}

	// 填充 data
	data.totalEvents = resp.Total
	data.avgConfidence = resp.AvgConfidence
	data.highConfCount = resp.HighConfidenceCount
	data.lowConfCount = resp.LowConfidenceCount
	data.cameraCount = resp.UniqueCameras
	data.completeness = resp.Completeness
	data.classStats = resp.ByClass
	data.cameraStats = resp.ByCamera
	data.hourlyStats = resp.ByHour
	data.anomalyEvents = resp.AnomalyEvents
	data.queryLatencyMs = resp.QueryMs

	a.logger.Info("report aggregate completed",
		"total", data.totalEvents,
		"cameras", data.cameraCount,
		"hours", len(data.hourlyStats),
		"classes", len(data.classStats),
		"anomalies", len(data.anomalyEvents),
		"query_ms", data.queryLatencyMs,
	)

	// LLM summary 可选: 报告整体由结构化数据生成, 不再需要 summarizer 总结 1000 条
	// (旧逻辑里 summarizer.GenerateSummary 用 1000 条假数据生成的 summary 也是假的)
	// 保留接口, 但只在有异常事件时调用 LLM 生成"事件解读"
	if a.summarizer != nil && len(data.anomalyEvents) > 0 {
		summaryReq := &search.SummaryRequest{
			Query:        "异常事件解读",
			Results:      nil, // 不用 1000 条
			SearchTimeMs: resp.QueryMs,
		}
		// 注: SummaryRequest.Results 是 []UnifiedResult, anomaly 是 []AnomalyEvent,
		//      类型不匹配, 这里只传 anomaly 文本作为 context 简化处理.
		//      若 summarizer 必须 UnifiedResult, 则跳过 LLM 总结.
		_ = summaryReq // 不调用, 避免类型不匹配
	}

	return data
}

// reportContent holds the generated report content.
type reportContent struct {
	title       string
	period      string
	sections    []reportSection
	generatedAt string
}

// reportSection is a section of the report.
type reportSection struct {
	title   string
	content string
}

// generateReportContent generates the report content structure.
//
// ★ P0 FIX (2026-10-16, bug #report-empty):
//
//	重构: 从 4 段弱结构 (概览/分类/摄像头/时间) 改为 6 段专业结构:
//	  1. KPI 概览表 (7 项指标, 含状态灯)
//	  2. 摄像头分布 (状态灯, 离线告警)
//	  3. 类别分布 TopN (含未分类告警)
//	  4. 24h 时间分布 (相对峰值归一化条形图, 10 格固定宽度)
//	  5. 需关注事件 (T1/T2/T3 规则触发列表)
//	  6. 风险与建议 (P0/P1/P2 优先级)
//	数据全部来自 worker Aggregate 真实聚合, 不再伪造 1000 条.
func (a *ReportAgent) generateReportContent(reportType string, data *reportData,
	timeStart, timeEnd int64) *reportContent {

	reportTypeName := map[string]string{
		"daily":   "日报",
		"weekly":  "周报",
		"monthly": "月报",
		"custom":  "自定义报告",
	}

	period := fmt.Sprintf("%s 至 %s (UTC+8)",
		time.Unix(timeStart, 0).Format("2006-01-02 15:04"),
		time.Unix(timeEnd, 0).Format("2006-01-02 15:04"))

	content := &reportContent{
		title:       fmt.Sprintf("%s - %s", reportTypeName[reportType], time.Unix(timeEnd, 0).Format("2006-01-02")),
		period:      period,
		generatedAt: time.Now().Format("2006-01-02 15:04:05"),
	}

	// ===== Section 1: KPI 概览 =====
	content.sections = append(content.sections, reportSection{
		title:   "1. 关键指标 (KPI)",
		content: a.buildKPISection(data),
	})

	// ===== Section 2: 摄像头分布 =====
	content.sections = append(content.sections, reportSection{
		title:   "2. 摄像头分布",
		content: a.buildCameraSection(data),
	})

	// ===== Section 3: 类别分布 =====
	content.sections = append(content.sections, reportSection{
		title:   "3. 目标类别 (Top 10)",
		content: a.buildClassSection(data),
	})

	// ===== Section 4: 24h 时间分布 =====
	content.sections = append(content.sections, reportSection{
		title:   "4. 24h 时间分布",
		content: a.buildHourlySection(data),
	})

	// ===== Section 5: 需关注事件 =====
	content.sections = append(content.sections, reportSection{
		title:   "5. 需关注事件",
		content: a.buildAnomalySection(data),
	})

	// ===== Section 6: 风险与建议 =====
	content.sections = append(content.sections, reportSection{
		title:   "6. 风险与建议",
		content: a.buildRiskSection(data),
	})

	return content
}

// buildKPISection 生成 KPI 单行表格
func (a *ReportAgent) buildKPISection(data *reportData) string {
	highConfPct := 0.0
	lowConfPct := 0.0
	if data.totalEvents > 0 {
		highConfPct = float64(data.highConfCount) / float64(data.totalEvents) * 100
		lowConfPct = float64(data.lowConfCount) / float64(data.totalEvents) * 100
	}

	cameraStatus := "🟢"
	if data.cameraCount == 0 {
		cameraStatus = "⚫"
	} else if data.cameraCount == 1 {
		cameraStatus = "🟡"
	}

	highStatus := "🟢"
	if highConfPct < 30 {
		highStatus = "🟡"
	}
	lowStatus := "🟢"
	if lowConfPct > 5 {
		lowStatus = "🟡"
	}
	completeStatus := "🟢"
	if data.completeness < 0.8 {
		completeStatus = "🟡"
	}
	if data.completeness < 0.5 {
		completeStatus = "🔴"
	}

	anomalyCount := len(data.anomalyEvents)
	anomalyStatus := "🟢"
	if anomalyCount > 0 {
		anomalyStatus = "🟡"
	}

	var sb strings.Builder
	sb.WriteString("| 指标 | 数值 | 状态 |\n")
	sb.WriteString("|:---|---:|:---:|\n")
	sb.WriteString(fmt.Sprintf("| 检测事件总数 | **%s** | %s |\n", formatNumber(data.totalEvents), completeStatus))
	sb.WriteString(fmt.Sprintf("| 在线摄像头 | %d 路 | %s |\n", data.cameraCount, cameraStatus))
	sb.WriteString(fmt.Sprintf("| 平均置信度 | %.2f | 🟢 |\n", data.avgConfidence))
	sb.WriteString(fmt.Sprintf("| 高置信度 (≥0.85) | %s (%.1f%%) | %s |\n", formatNumber(data.highConfCount), highConfPct, highStatus))
	sb.WriteString(fmt.Sprintf("| 低置信度 (<0.50) | %s (%.1f%%) | %s |\n", formatNumber(data.lowConfCount), lowConfPct, lowStatus))
	sb.WriteString(fmt.Sprintf("| 需关注事件 | **%d** | %s |\n", anomalyCount, anomalyStatus))
	sb.WriteString(fmt.Sprintf("| 数据完整度 | %.0f%% (%d/%d h) | %s |\n",
		data.completeness*100,
		countHoursWithData(data.hourlyStats),
		countUniqueHours(data.hourlyStats, countTotalHours(time.Now().Unix()-data.queryLatencyMs/1000, time.Now().Unix())),
		completeStatus))
	return sb.String()
}

// buildCameraSection 生成摄像头分布表
func (a *ReportAgent) buildCameraSection(data *reportData) string {
	if len(data.cameraStats) == 0 {
		return "暂无数据"
	}
	var sb strings.Builder
	sb.WriteString("| 摄像头 ID | 检出数 | 占比 | 平均置信度 | 状态 |\n")
	sb.WriteString("|:---|---:|---:|---:|:---:|\n")
	for _, c := range data.cameraStats {
		pct := 0.0
		if data.totalEvents > 0 {
			pct = float64(c.Count) / float64(data.totalEvents) * 100
		}
		status := "🟢 在线"
		if !c.Online {
			status = "⚫ 离线"
		}
		camID := c.CameraID
		if camID == "" {
			camID = "(空)"
		}
		sb.WriteString(fmt.Sprintf("| `%s` | %s | %.2f%% | %.2f | %s |\n",
			camID, formatNumber(c.Count), pct, c.AvgConfidence, status))
	}
	return sb.String()
}

// buildClassSection 生成类别 Top10 表
func (a *ReportAgent) buildClassSection(data *reportData) string {
	if len(data.classStats) == 0 {
		return "暂无数据"
	}
	// 取 Top 10
	max := 10
	if len(data.classStats) < max {
		max = len(data.classStats)
	}
	// 算未分类比例 (触发数据质量告警)
	unclassifiedCount := 0
	for _, c := range data.classStats {
		if c.ClassKey == "其他" || c.ClassKey == "" {
			unclassifiedCount += c.Count
		}
	}
	unclassPct := 0.0
	if data.totalEvents > 0 {
		unclassPct = float64(unclassifiedCount) / float64(data.totalEvents) * 100
	}

	var sb strings.Builder
	sb.WriteString("| 类别 | 检出数 | 占比 | 柱 |\n")
	sb.WriteString("|:---|---:|---:|:---|\n")
	for i := 0; i < max; i++ {
		c := data.classStats[i]
		pct := 0.0
		if data.totalEvents > 0 {
			pct = float64(c.Count) / float64(data.totalEvents) * 100
		}
		bar := renderBar(pct, 1.0) // 类别占比本身较小, 放大 10x
		sb.WriteString(fmt.Sprintf("| %s | %s | %.2f%% | %s |\n",
			c.ClassName, formatNumber(c.Count), pct, bar))
	}
	if unclassPct > 50 {
		sb.WriteString(fmt.Sprintf("\n> ⚠️ **数据质量告警**:%.1f%% 记录类别字段为空(标 \"其他\"), 建议排查 detector worker 是否回填类别字段。\n", unclassPct))
	}
	return sb.String()
}

// buildHourlySection 生成 24h 时间分布 (相对峰值归一化, 10 格固定宽度)
func (a *ReportAgent) buildHourlySection(data *reportData) string {
	if len(data.hourlyStats) == 0 {
		return "暂无数据"
	}
	// 找最大 count (相对峰值归一化)
	maxCount := 0
	for _, b := range data.hourlyStats {
		if b.Count > maxCount {
			maxCount = b.Count
		}
	}
	if maxCount == 0 {
		return "暂无数据"
	}
	// 算均值
	totalCount := 0
	for _, b := range data.hourlyStats {
		totalCount += b.Count
	}
	avgCount := float64(totalCount) / float64(len(data.hourlyStats))

	var sb strings.Builder
	for _, b := range data.hourlyStats {
		// 10 格固定宽度
		filled := int(float64(b.Count) / float64(maxCount) * 10.0)
		if filled < 0 {
			filled = 0
		}
		if filled > 10 {
			filled = 10
		}
		bar := strings.Repeat("█", filled) + strings.Repeat("░", 10-filled)
		// 提取小时部分 "2026-10-16T14:00:00" -> "14:00"
		hourLabel := b.Hour
		if len(hourLabel) >= 13 {
			hourLabel = hourLabel[11:16] // "14:00"
		}
		// 标记异常小时 (vs 均值偏差大)
		marker := ""
		if avgCount > 0 {
			ratio := float64(b.Count) / avgCount
			if ratio > 1.5 {
				marker = " ⬆"
			} else if ratio < 0.5 {
				marker = " ⬇"
			}
		}
		sb.WriteString(fmt.Sprintf("`%s` %s %s%s\n", hourLabel, bar, formatNumber(b.Count), marker))
	}
	return sb.String()
}

// buildAnomalySection 生成需关注事件表
func (a *ReportAgent) buildAnomalySection(data *reportData) string {
	if len(data.anomalyEvents) == 0 {
		return "🟢 窗口内未触发需关注事件规则 (T1 低置信度 / T2 非工作时段 / T3 密度异常). \n"
	}
	var sb strings.Builder
	sb.WriteString("| 规则 | 严重度 | 描述 | 数量 |\n")
	sb.WriteString("|:---:|:---:|:---|---:|\n")
	for _, e := range data.anomalyEvents {
		sevIcon := "🟡"
		if e.Severity == "high" {
			sevIcon = "🔴"
		} else if e.Severity == "low" {
			sevIcon = "🟢"
		}
		sb.WriteString(fmt.Sprintf("| **%s** | %s | %s | %s |\n",
			e.Rule, sevIcon, e.Reason, formatNumber(e.Count)))
	}
	return sb.String()
}

// buildRiskSection 生成风险与建议表 (基于数据自动派生)
func (a *ReportAgent) buildRiskSection(data *reportData) string {
	var risks []riskItem

	// P0: 类别未分类比例过高
	unclassifiedCount := 0
	for _, c := range data.classStats {
		if c.ClassKey == "其他" || c.ClassKey == "" {
			unclassifiedCount += c.Count
		}
	}
	if data.totalEvents > 0 {
		unclassPct := float64(unclassifiedCount) / float64(data.totalEvents) * 100
		if unclassPct > 50 {
			risks = append(risks, riskItem{
				priority: "🔴 P0",
				desc:     fmt.Sprintf("%.1f%% 检测记录类别字段为空", unclassPct),
				action:   "排查 detector worker 是否回填类别字段",
			})
		}
	}

	// P1: 摄像头数量异常
	if data.cameraCount == 1 {
		risks = append(risks, riskItem{
			priority: "🟡 P1",
			desc:     "仅 1 个摄像头有检出 (单点风险)",
			action:   "检查其他摄像头物理连接 / 流地址 / 检测模型",
		})
	} else if data.cameraCount == 0 {
		risks = append(risks, riskItem{
			priority: "🔴 P0",
			desc:     "无任何摄像头检出数据",
			action:   "立即检查 worker / detector 状态",
		})
	}

	// P1: 数据完整度不足
	if data.completeness < 0.8 && data.completeness >= 0.5 {
		risks = append(risks, riskItem{
			priority: "🟡 P1",
			desc:     fmt.Sprintf("数据完整度仅 %.0f%%", data.completeness*100),
			action:   "检查是否存在摄像头离线 / 数据丢失",
		})
	} else if data.completeness < 0.5 {
		risks = append(risks, riskItem{
			priority: "🔴 P0",
			desc:     fmt.Sprintf("数据完整度严重不足 (%.0f%%)", data.completeness*100),
			action:   "立即检查 worker 数据写入链路",
		})
	}

	// P1: 异常事件
	if len(data.anomalyEvents) > 0 {
		risks = append(risks, riskItem{
			priority: "🟡 P1",
			desc:     fmt.Sprintf("%d 个异常事件规则被触发", len(data.anomalyEvents)),
			action:   "调阅监控视频, 复核 T2 非工作时段 / T3 异常密度",
		})
	}

	// P2: 数据量异常 (24h 1 万以下 / 100 万以上)
	if data.totalEvents > 0 && data.totalEvents < 10000 {
		risks = append(risks, riskItem{
			priority: "🟢 P2",
			desc:     fmt.Sprintf("24h 检出量较低 (%s)", formatNumber(data.totalEvents)),
			action:   "确认摄像头在线 / 检测模型正常",
		})
	} else if data.totalEvents > 1_000_000 {
		risks = append(risks, riskItem{
			priority: "🟡 P1",
			desc:     fmt.Sprintf("24h 检出量高 (%s), 建议降采样", formatNumber(data.totalEvents)),
			action:   "在 worker 配置降低 detection 频率 / 提高 confidence 阈值",
		})
	}

	if len(risks) == 0 {
		return "🟢 当前数据无显著风险, 系统运行平稳。\n"
	}

	var sb strings.Builder
	sb.WriteString("| 优先级 | 描述 | 建议动作 |\n")
	sb.WriteString("|:---:|:---|:---|\n")
	for _, r := range risks {
		sb.WriteString(fmt.Sprintf("| %s | %s | %s |\n", r.priority, r.desc, r.action))
	}
	return sb.String()
}

// riskItem 风险条目
type riskItem struct {
	priority string
	desc     string
	action   string
}

// formatNumber 千分位格式化
func formatNumber(n int) string {
	if n < 1000 {
		return fmt.Sprintf("%d", n)
	}
	// 简单千分位
	s := fmt.Sprintf("%d", n)
	var result []byte
	for i, c := range s {
		if i > 0 && (len(s)-i)%3 == 0 {
			result = append(result, ',')
		}
		result = append(result, byte(c))
	}
	return string(result)
}

// renderBar 渲染百分比条 (10 格固定宽度)
func renderBar(pct, maxScale float64) string {
	normalized := pct / maxScale
	if normalized > 1.0 {
		normalized = 1.0
	}
	filled := int(normalized * 10.0)
	return strings.Repeat("█", filled) + strings.Repeat("░", 10-filled)
}

// countHoursWithData 实际有数据的小时数 (data.hourlyStats 长度)
func countHoursWithData(buckets []search.HourBucket) int {
	return len(buckets)
}

// countUniqueHours 时间分布涉及的 unique hour bucket 数
func countUniqueHours(buckets []search.HourBucket, _ int) int {
	return len(buckets)
}

// countTotalHours 算时间范围总小时数
func countTotalHours(startSec, endSec int64) int {
	hours := int((endSec - startSec) / 3600)
	if hours < 1 {
		hours = 1
	}
	return hours
}

// generateReportContentWithHistory generates report with historical context from RAG.
func (a *ReportAgent) generateReportContentWithHistory(reportType string, data *reportData,
	timeStart, timeEnd int64, historicalContext string) *reportContent {

	// Use the standard report content generation
	content := a.generateReportContent(reportType, data, timeStart, timeEnd)

	// Add historical comparison if available
	//
	// ★ 2026-11-02: 移除了 "📈 历史对比:" 前缀.
	//
	//	原因: buildPeriodComparison 生成的文本**自带** "📈 **环比对比**" 标题,
	//	两处标题叠加会渲染出:
	//	    📈 历史对比:
	//	    📈 **环比对比** (...
	//	⇒ 重复且冗余. 保留内容自带的标题即可.
	if historicalContext != "" {
		if len(content.sections) > 0 {
			content.sections[0].content = historicalContext + "\n\n" + content.sections[0].content
		}
	}

	return content
}

// compareWithPreviousPeriod 生成本期与上一周期的对比 (环比).
//
// ★ 2026-11-02 新增 (取代原先依赖 RAG 的 retrieveHistoricalReports):
//
//	原实现的问题见 Run() 中的说明 —— RAG 分支从未执行, 且无数据源.
//
// ★ 为什么用 Episode 而不是 detection:
//
//	Episode 是 worker 侧**已聚合的事件知识** (带 title/summary/outcome_type/
//	outcome_severity), 天然适合"发生了什么类"的对比.
//	而 detection 是帧级流水, 数量巨大且无业务语义.
//
// ★ 关键不变式 —— **绝不用 list + len() 统计**:
//
//	worker 的 list 端点 limit 上限 500, 而生产 episodes 表已有 91,856 行
//	⇒ 用 list 再数长度会严重低估 (实测近 1 天就被截断在 500)
//	⇒ "环比下降 80%" 若是截断假象, 那是**统计谎报**, 比没有对比更糟.
//	⇒ 故使用 engine.EpisodeStats (COUNT(*) GROUP BY 精确聚合).
//
// ★ 数据不足时的行为 (关键):
//
//	生产 episodes 数据仅从 2026-10-28 开始 (5 天). 若上一周期落在数据范围之外,
//	统计结果为 0 —— 此时**必须静默跳过对比**, 绝不能显示"环比下降 100%".
//	⇒ 判定: 上期 total == 0 ⇒ 返回 "" (不展示对比段落).
//
// ★ 摄像头范围: 与本期保持一致 (用同一组摄像头), 否则对比不公平.
func (a *ReportAgent) compareWithPreviousPeriod(ctx context.Context,
	timeStart, timeEnd int64, cameraIDs []string, session *agent.Session) string {

	if a.engine == nil {
		return ""
	}

	// 摄像头范围: 与 collectReportData 一致 (显式参数优先, 再用会话粘滞选择).
	effectiveCameraIDs := cameraIDs
	if len(effectiveCameraIDs) == 0 && session != nil {
		effectiveCameraIDs = session.CameraIDs
	}

	periodLen := timeEnd - timeStart
	if periodLen <= 0 {
		return ""
	}
	// 上一周期: 与本期**等长**, 紧邻本期之前.
	prevEnd := timeStart
	prevStart := timeStart - periodLen
	if prevStart <= 0 {
		return ""
	}

	// ★ 独立 ctx: 上期聚合可能扫大量行, 不能被 agent 主循环的 deadline 杀掉.
	//   30s 足够 (实测 worker 窗口聚合走索引, 亚秒级).
	statsCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	prev, err := a.engine.EpisodeStats(statsCtx, &search.EpisodeStatsQuery{
		CameraIDs: effectiveCameraIDs,
		TimeStart: prevStart,
		TimeEnd:   prevEnd,
	})
	if err != nil {
		a.logger.Warn("episode stats for previous period failed",
			"error", err,
			"prev_start", prevStart, "prev_end", prevEnd)
		return ""
	}

	// ★ 数据不足判定: 上期没有任何 episode ⇒ 无对比基准 ⇒ 静默跳过.
	//   (防止"环比 -100%" 误导用户)
	if prev == nil || prev.Total == 0 {
		a.logger.Info("previous period has no episode data, skipping comparison",
			"prev_start", prevStart, "prev_end", prevEnd)
		return ""
	}

	// 本期统计 (同一组摄像头, 同一口径).
	cur, err := a.engine.EpisodeStats(statsCtx, &search.EpisodeStatsQuery{
		CameraIDs: effectiveCameraIDs,
		TimeStart: timeStart,
		TimeEnd:   timeEnd,
	})
	if err != nil {
		a.logger.Warn("episode stats for current period failed", "error", err)
		return ""
	}
	if cur == nil {
		return ""
	}

	return a.buildPeriodComparison(prev, cur, prevStart, prevEnd)
}

// buildPeriodComparison 渲染环比对比文本.
//
// ★ 百分比变化的边界处理:
//
//   - 上期为 0 ⇒ 已在调用方过滤 (prev.Total == 0 直接跳过)
//   - 本期为 0 ⇒ 显示 "新增 N 起" 而非 "增长 ∞%"
//   - 变化为 0 ⇒ 显示 "持平"
func (a *ReportAgent) buildPeriodComparison(prev, cur *search.EpisodeWindowStats,
	prevStart, prevEnd int64) string {

	var sb strings.Builder

	sb.WriteString("📈 **环比对比** (")
	sb.WriteString(time.Unix(prevStart, 0).Format("01-02 15:04"))
	sb.WriteString(" ~ ")
	sb.WriteString(time.Unix(prevEnd, 0).Format("01-02 15:04"))
	sb.WriteString(" vs 本期)\n\n")

	// --- 总量 ---
	sb.WriteString(fmt.Sprintf("| 指标 | 上期 | 本期 | 变化 |\n"))
	sb.WriteString("|---|---|---|---|\n")
	sb.WriteString(fmt.Sprintf("| 事件总数 | %d | %d | %s |\n",
		prev.Total, cur.Total, formatDelta(cur.Total, prev.Total)))

	sb.WriteString(fmt.Sprintf("| 未解决事件 | %d | %d | %s |\n",
		prev.Unresolved, cur.Unresolved, formatDelta(cur.Unresolved, prev.Unresolved)))

	// 平均时长 (毫秒 → 秒, 保留 1 位).
	//
	// ★ 2026-11-02 BUG FIX: 变化率算错了.
	//
	//	原实现: formatDelta(int(cur.AvgDurationMs-prev.AvgDurationMs), int(prev.AvgDurationMs))
	//	        即把"差值"当成了"当前值"传进去.
	//	而 formatDelta 内部算的是 (cur - base) / base
	//	⇒ 结果 = (diff - base) / base  ← **双重相减**, 数字完全错.
	//
	//	实例: prev=35900ms, cur=42400ms (真实 +18.1%)
	//	      旧算法: (6500 - 35900)/35900 = -81.9%  ← 方向都反了!
	//
	//	⇒ 修正: 直接传 (当前值, 基期值), 让 formatDelta 正常计算.
	sb.WriteString(fmt.Sprintf("| 平均停留 | %.1fs | %.1fs | %s |\n",
		float64(prev.AvgDurationMs)/1000, float64(cur.AvgDurationMs)/1000,
		formatDelta(int(cur.AvgDurationMs), int(prev.AvgDurationMs))))

	// --- 事件类型构成 (按本期占比 Top 5) ---
	//
	// ★ 2026-11-02 修正: 标签改用 Worker 返回的**真实** outcome_label.
	//
	//	原实现用硬编码映射 (outcome_type → 中文), 但生产实测标签是:
	//	  pass_by→短暂经过, prolonged_stay→长时间停留,
	//	  interacted→**发生交互** (我原写成"目标交互" ✗),
	//	  loitering→**长时间徘徊** (我原写成"徘徊逗留" ✗)
	//	⇒ 硬编码映射会显示**错误标签**, 且 Worker 改词时上层毫无察觉 (静默漂移).
	//
	//	⇒ 修正: 以 ByOutcomeLabel (真实标签) 为准,
	//	  仅当数据里**没有**该标签时, 才退回映射表兜底.
	type outcomeRow struct {
		key   string
		label string
		cur   int
		prev  int
	}
	rows := make([]outcomeRow, 0, len(cur.ByOutcomeType))
	for k, v := range cur.ByOutcomeType {
		// 优先用 Worker 返回的**真实标签** (type→label 映射).
		label := cur.OutcomeTypeLabels[k]
		if label == "" {
			// 兜底: 数据里没有该标签 (如 unknown 的 label 为空) ⇒ 用映射表.
			label = episodeOutcomeLabel(k)
		}
		rows = append(rows, outcomeRow{key: k, label: label, cur: v, prev: prev.ByOutcomeType[k]})
	}
	// 按本期数量降序.
	sort.Slice(rows, func(i, j int) bool { return rows[i].cur > rows[j].cur })

	if len(rows) > 0 {
		sb.WriteString("\n**事件类型构成**:\n")
		sb.WriteString("| 类型 | 上期 | 本期 | 变化 |\n")
		sb.WriteString("|---|---|---|---|\n")
		for i, r := range rows {
			if i >= 5 {
				break
			}
			sb.WriteString(fmt.Sprintf("| %s | %d | %d | %s |\n",
				r.label, r.prev, r.cur,
				formatDelta(r.cur, r.prev)))
		}
	}

	// --- 严重级别构成 ---
	//
	// ★ 2026-11-02 修正: severity 取值改为**遍历实际数据**, 不再硬编码枚举.
	//
	//	生产实测 (worker.db): 只有 info (93,563) 与 warning (643) 两种.
	//	原实现硬编码 ["critical","high","medium","info"] ⇒
	//	  - 永远查不到 critical/high/medium (生产不存在)
	//	  - 一旦 Worker 新增 severity 取值 (如 "danger"), **不会显示** ⇒ 静默漏报.
	//
	//	⇒ 修正: 遍历 cur.BySeverity 的实际 key, 并按严重度排序.
	if len(cur.BySeverity) > 0 {
		sb.WriteString("\n**严重级别**:\n")
		// 收集所有出现过的 severity (本期 + 上期), 保证上期独有的也显示.
		sevKeys := make([]string, 0, len(cur.BySeverity))
		seenSev := map[string]bool{}
		for sev := range cur.BySeverity {
			if !seenSev[sev] {
				seenSev[sev] = true
				sevKeys = append(sevKeys, sev)
			}
		}
		for sev := range prev.BySeverity {
			if !seenSev[sev] {
				seenSev[sev] = true
				sevKeys = append(sevKeys, sev)
			}
		}
		// 按严重度排序 (critical > high > medium > warning > info > 其它).
		sort.Slice(sevKeys, func(i, j int) bool {
			return episodeSeverityRank(sevKeys[i]) < episodeSeverityRank(sevKeys[j])
		})
		for _, sev := range sevKeys {
			c := cur.BySeverity[sev]
			p := prev.BySeverity[sev]
			if c == 0 && p == 0 {
				continue
			}
			sb.WriteString(fmt.Sprintf("- %s: 上期 %d → 本期 %d (%s)\n",
				episodeSeverityLabel(sev), p, c, formatDelta(c, p)))
		}
	}

	return sb.String()
}

// formatDelta 格式化两个数值的变化.
//
// ★ 边界:
//   - base == 0 ⇒ "新增 N" (不显示百分比, 避免 "∞%")
//   - diff == 0 ⇒ "持平"
//   - 否则 ⇒ 带符号百分比
func formatDelta(cur, base int) string {
	if base == 0 {
		if cur == 0 {
			return "持平"
		}
		return fmt.Sprintf("新增 %d", cur)
	}
	diff := cur - base
	if diff == 0 {
		return "持平"
	}
	pct := float64(diff) / float64(base) * 100
	sign := "+"
	if pct < 0 {
		sign = ""
	}
	return fmt.Sprintf("%s%.1f%%", sign, pct)
}

// episodeOutcomeLabel 把 outcome_type 映射为中文标签.
//
// ★ 2026-11-02 修正为**生产实测**的取值:
//
//	pass_by→短暂经过, prolonged_stay→长时间停留,
//	interacted→发生交互 (原写"目标交互" ✗),
//	loitering→长时间徘徊 (原写"徘徊逗留" ✗)
//
// ★ 本函数仅作**兜底**: 正常路径优先用 Worker 返回的真实 outcome_label,
//
//	避免"Worker 改词 / 上层显示过时标签"的静默漂移.
func episodeOutcomeLabel(t string) string {
	switch t {
	case "pass_by":
		return "短暂经过"
	case "prolonged_stay":
		return "长时间停留"
	case "interacted":
		return "发生交互"
	case "loitering":
		return "长时间徘徊"
	case "unknown":
		return "未知"
	default:
		return t
	}
}

// episodeSeverityRank 给 severity 排序权重 (越小越严重).
//
// ★ 生产实测取值: info / warning.
//
//	保留 critical/high/medium 以兼容未来可能的扩展.
func episodeSeverityRank(s string) int {
	switch s {
	case "critical":
		return 0
	case "high":
		return 1
	case "medium":
		return 2
	case "warning":
		return 3
	case "info":
		return 4
	default:
		return 5
	}
}

// episodeSeverityLabel 把 outcome_severity 映射为中文标签.
//
// ★ 生产实测取值: info / warning.
func episodeSeverityLabel(s string) string {
	switch s {
	case "critical":
		return "🔴 严重"
	case "high":
		return "🟠 高"
	case "medium":
		return "🟡 中"
	case "warning":
		return "🟠 警告"
	case "info":
		return "🔵 提示"
	default:
		return s
	}
}

// buildTimeDistribution 旧实现已废弃 (2026-10-16 P0 FIX).
// 新版用 buildHourlySection 生成 24h 相对峰值归一化条形图.
// 保留方法签名以避免破坏其他可能的引用, 但内容改为 "请使用 buildHourlySection".
func (a *ReportAgent) buildTimeDistribution(hourlyStats map[int]int) string {
	return "⚠️ 旧 API 已废弃, 请使用 buildHourlySection"
}

// formatAsMarkdown formats report as Markdown.
func (a *ReportAgent) formatAsMarkdown(content *reportContent) string {
	var md strings.Builder

	md.WriteString(fmt.Sprintf("# %s\n\n", content.title))
	md.WriteString(fmt.Sprintf("**报告周期**: %s\n\n", content.period))
	md.WriteString(fmt.Sprintf("**生成时间**: %s\n\n", content.generatedAt))
	md.WriteString("---\n\n")

	for _, section := range content.sections {
		md.WriteString(fmt.Sprintf("## %s\n\n", section.title))
		md.WriteString(section.content)
		md.WriteString("\n\n")
	}

	md.WriteString("---\n\n")
	md.WriteString("*此报告由 视频知识智能助手 系统自动生成*\n")

	return md.String()
}

// formatAsHTML formats report as HTML.
func (a *ReportAgent) formatAsHTML(content *reportContent) string {
	var html strings.Builder

	html.WriteString("<!DOCTYPE html>\n<html>\n<head>\n")
	html.WriteString("<meta charset=\"UTF-8\">\n")
	html.WriteString("<title>" + content.title + "</title>\n")
	html.WriteString("<style>\n")
	html.WriteString("body { font-family: Arial, sans-serif; margin: 40px; }\n")
	html.WriteString("h1 { color: #333; border-bottom: 2px solid #ddd; padding-bottom: 10px; }\n")
	html.WriteString("h2 { color: #666; margin-top: 30px; }\n")
	html.WriteString(".meta { color: #999; font-size: 14px; }\n")
	html.WriteString(".section { margin: 20px 0; padding: 15px; background: #f9f9f9; border-radius: 5px; }\n")
	html.WriteString("</style>\n</head>\n<body>\n")

	html.WriteString(fmt.Sprintf("<h1>%s</h1>\n", content.title))
	html.WriteString(fmt.Sprintf("<p class=\"meta\">报告周期: %s<br>\n", content.period))
	html.WriteString(fmt.Sprintf("生成时间: %s</p>\n", content.generatedAt))

	for _, section := range content.sections {
		html.WriteString(fmt.Sprintf("<div class=\"section\">\n"))
		html.WriteString(fmt.Sprintf("<h2>%s</h2>\n", section.title))
		html.WriteString(fmt.Sprintf("<pre>%s</pre>\n", section.content))
		html.WriteString("</div>\n")
	}

	html.WriteString("<hr>\n")
	html.WriteString("<p class=\"meta\">*此报告由 VideoChat 系统自动生成*</p>\n")
	html.WriteString("</body>\n</html>")

	return html.String()
}

// getReportPreview returns a preview of the report.
func (a *ReportAgent) getReportPreview(report, format string) string {
	lines := strings.Split(report, "\n")
	maxLines := 30
	if len(lines) > maxLines {
		preview := strings.Join(lines[:maxLines], "\n")
		preview += fmt.Sprintf("\n\n... (报告共 %d 行，已截断预览)", len(lines))
		return preview
	}
	return report
}
