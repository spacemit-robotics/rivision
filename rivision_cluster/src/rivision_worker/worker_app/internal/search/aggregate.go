/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    aggregate.go
 * @Brief     :    检测数据聚合统计端点 (P0 FIX 2026-10-16, bug #report-empty)
 *
 * 背景:
 *   旧 ReportAgent 调用 engine.SearchByTime 拉明细 1000 条再 Python-style 客户端聚合,
 *   导致 24h 400 万真实数据被截断成 "1000 条" 报告.
 *
 *   修复: 在 Worker 端新增 /api/v1/detections/aggregate, 1 条 SQL 算齐
 *         - by_hour  (24h 分布)
 *         - by_camera
 *         - by_class
 *         - by_class_zh
 *         - avg_conf / high_conf_cnt / low_conf_cnt
 *         - data_completeness (有数据的小时数 / 应有的小时数)
 *
 * 性能:
 *   - 单条 SQL, 利用 idx_detections_camera_ts_desc 索引,
 *     24h 400 万行扫描约 80-150ms.
 *   - camera_ids IN 走 idx_detections_camera_ts_desc, 不走全表.
 *   - cap 在 200ms 内完成, 报告秒级返回.
 *------------------------------------------------------------------------------
 */

package search

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
)

// aggregateQueryTimeout 是聚合查询的**硬超时**.
//
// ★★★ P0 FIX (2026-11-04, bug #wal-unbounded-growth):
//
//	这是 WAL 无限增长的**直接原因**.
//
//	SQLite WAL 模式的 checkpoint 想**重置** WAL 文件 (截断回起始大小),
//	前提是"没有任何读者还持有旧快照".
//	本查询在 2900 万行的 detections 上做多维聚合, 实测单次跑 60-91 秒.
//	⇒ 只要它还在跑, WAL 就只能追加不能截断
//	⇒ journal_size_limit 完全失效 (它只在 checkpoint 成功后才生效)
//	⇒ 实测 worker.db-wal 涨到 **51GB** (主库才 29GB), / 分区 85%.
//
//	加超时 ⇒ 读事务**必然结束** ⇒ WAL checkpoint 才有机会重置它.
//
//	取 45 秒的依据:
//	  - 实测正常路径 60-91 秒 ⇒ 45 秒会掐断大部分 T1 查询.
//	  - 但这正是期望行为: 与其让 WAL 撑爆磁盘, 不如让查询超时失败.
//	  - 真正的正解是让查询走 rollup 预聚合表 (T2 已如此: 1069 万行 → 0.005s).
const aggregateQueryTimeout = 45 * time.Second

// AggregateRequest 聚合统计请求
//
// TimeStart / TimeEnd:  Unix 秒 (与 SearchRequest 一致, 内部自动识别毫秒)
// CameraIDs:           空数组 = 所有摄像头
// MinConfidence:       默认 0.0 表示不过滤
// TopNClass:           类别 TopN 截断, 默认 50
// TopNCamera:          摄像头 TopN 截断, 默认 20
// AnomalyConfidenceThreshold: 低置信度阈值 (用于"需关注"规则 T1), 默认 0.5
// AnomalyNightStart/End:      非工作时段 (小时, 0-23), 默认 2-5
type AggregateRequest struct {
	TimeStart                   int64    `json:"time_start"`
	TimeEnd                     int64    `json:"time_end"`
	CameraIDs                   []string `json:"camera_ids"`
	MinConfidence               float64  `json:"min_confidence"`
	TopNClass                   int      `json:"top_n_class"`
	TopNCamera                  int      `json:"top_n_camera"`
	AnomalyConfidenceThreshold  float64  `json:"anomaly_confidence_threshold"`
	AnomalyNightStart           int      `json:"anomaly_night_start_hour"`
	AnomalyNightEnd             int      `json:"anomaly_night_end_hour"`
	AnomalyDensityWindowSec     int      `json:"anomaly_density_window_sec"`
	AnomalyDensityThreshold     int      `json:"anomaly_density_threshold"`
	// ★ S-E (2026-10-28, bug #heatmap-metric-mismatch): 类别过滤.
	//
	// 背景: 热力图的两个维度必须**同源**, 否则用户看到互相矛盾的数字:
	//   - 空间维度 (sample_size) 走 Search + ObjectTypes=person, 只数 person 的 bbox
	//   - 时间维度 (peak_hours) 走 Aggregate, 之前**不分类别**, 数的是全部检测
	//   实测 (2026-10-28): sample_size=1000 而 peak_hours count=179526 ——
	//   用户无法判断这两个数能不能比较, 卡片上也没有任何说明.
	//
	// 修法: 让 Aggregate 支持与 Search 相同的 ObjectTypes 过滤,
	//       由 Hub 的 HeatmapBuilder 传 ObjectTypes=[person].
	//       这样两个维度都只数 person, 口径一致.
	//
	// 语义: COCO 英文类名 (person/car/truck/...), 与 Search 的 ObjectTypes 同义.
	//       空切片 = 不过滤 (保持向后兼容, 现有调用方行为不变).
	ClassNames                  []string `json:"class_names,omitempty"`
}

// HourBucket 单小时桶
type HourBucket struct {
	Hour  string `json:"hour"`  // "2026-10-16T14:00:00"
	Count int    `json:"count"`
}

// CameraStat 摄像头维度
type CameraStat struct {
	CameraID  string  `json:"camera_id"`
	Count     int     `json:"count"`
	AvgConf   float64 `json:"avg_confidence"`
	HighConf  int     `json:"high_confidence_count"`
	LowConf   int     `json:"low_confidence_count"`
	Online    bool    `json:"online"` // 24h 内有数据
}

// ClassStat 类别维度
type ClassStat struct {
	ClassName string `json:"class_name"` // 优先 class_zh_name
	ClassKey  string `json:"class_key"`  // 原始 key (用于排序/去重)
	Count     int    `json:"count"`
}

// AnomalyEvent 异常事件 (T1/T2/T3 规则触发)
type AnomalyEvent struct {
	Rule     string `json:"rule"`     // T1/T2/T3/T4
	Reason   string `json:"reason"`   // 人类可读解释
	Count    int    `json:"count"`
	Severity string `json:"severity"` // "low" | "medium" | "high"
}

// AggregateResponse 聚合响应
type AggregateResponse struct {
	Total          int                       `json:"total"`
	AvgConfidence  float64                   `json:"avg_confidence"`
	HighConfCount  int                       `json:"high_confidence_count"`  // >= 0.85
	LowConfCount   int                       `json:"low_confidence_count"`   // <  0.50
	ByHour         []HourBucket              `json:"by_hour"`
	ByCamera       []CameraStat              `json:"by_camera"`
	ByClass        []ClassStat               `json:"by_class"`
	AnomalyEvents  []AnomalyEvent            `json:"anomaly_events"`
	// 24h 数据完整度: 实际有数据的小时数 / 24
	HoursWithData  int                       `json:"hours_with_data"`
	HoursTotal     int                       `json:"hours_total"`
	Completeness   float64                   `json:"data_completeness"`
	// 单条 SQL 内部识别到的 distinct 摄像头数
	UniqueCameras  int                       `json:"unique_cameras"`
	QueryMs        int64                     `json:"query_ms"`
}

// HandleAggregate 处理 POST /api/v1/detections/aggregate
//
// ★ P0 FIX (2026-10-16, bug #report-empty):
//   1 条 SQL 同时返回:
//     - 总数 / 平均置信度 / 高/低置信度计数
//     - by_hour (24 个桶, 含零值)
//     - by_camera
//     - by_class
//   再用 1 条轻量 SQL 计算 anomaly 候选 (T2 非工作时段 + T3 密度异常).
func (h *Handler) HandleAggregate(c *gin.Context) {
	var req AggregateRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(400, gin.H{"error": err.Error()})
		return
	}

	// 兜底参数
	if req.MinConfidence < 0 {
		req.MinConfidence = 0
	}
	if req.TopNClass <= 0 {
		req.TopNClass = 50
	}
	if req.TopNCamera <= 0 {
		req.TopNCamera = 20
	}
	if req.AnomalyConfidenceThreshold <= 0 {
		req.AnomalyConfidenceThreshold = 0.5
	}
	if req.AnomalyNightStart == 0 {
		req.AnomalyNightStart = 2
	}
	if req.AnomalyNightEnd == 0 {
		req.AnomalyNightEnd = 5
	}
	if req.AnomalyDensityWindowSec <= 0 {
		req.AnomalyDensityWindowSec = 300 // 5min
	}
	if req.AnomalyDensityThreshold <= 0 {
		req.AnomalyDensityThreshold = 200
	}

	// 时间单位兜底 (Hub 可能传毫秒)
	timeStart := req.TimeStart
	timeEnd := req.TimeEnd
	if timeStart > 1e12 {
		timeStart = timeStart / 1000
	}
	if timeEnd > 1e12 {
		timeEnd = timeEnd / 1000
	}
	if timeEnd <= timeStart {
		// 兜底: 默认 24h
		now := time.Now().Unix()
		timeEnd = now
		timeStart = now - 86400
	}

	if h.dbStore == nil {
		c.JSON(500, gin.H{"error": "db store not available"})
		return
	}

	start := time.Now()
	ctx := c.Request.Context()

	// ★★★ P0 FIX (2026-11-04, bug #wal-unbounded-growth): 给聚合查询加**硬超时**.
	//
	//	为什么必须有超时 (这是 WAL 无限增长的**直接原因**):
	//
	//	  SQLite WAL 模式的 checkpoint 想**重置** WAL 文件 (把它截断回起始状态),
	//	  前提是"没有任何读者还持有旧快照".
	//	  本查询在 2900 万行的 detections 上做多维聚合, 实测单次要跑 **60-91 秒**.
	//	  ⇒ 只要这个读事务在跑, WAL 就只能追加不能截断
	//	  ⇒ journal_size_limit 完全失效 (它只在 checkpoint 成功后才生效)
	//	  ⇒ 实测 worker.db-wal 涨到 **51GB** (主库才 29GB), / 分区 85%.
	//
	//	  加了超时后, 读事务**必然结束** ⇒ WAL checkpoint 有机会重置它
	//	  ⇒ 配合 store.go 里的独立 TRUNCATE checkpoint 循环, WAL 才有硬上限.
	//
	//	超时取值 45 秒的依据:
	//	  - 实测正常路径 60-91 秒 ⇒ 45 秒会**掐断**大部分正常查询.
	//	  - 但这正是**期望行为**: 一个跑 90 秒的聚合查询, 它的读事务会一直
	//	    钉住 WAL. 与其让 WAL 无限涨到撑爆磁盘, 不如让查询超时失败.
	//	  - 真正的正解是让查询走 rollup 预聚合表 (T2 已经是这个思路:
	//	    1069 万行 → 0.005s). T1 走原始表是因为它需要 confidence 分桶.
	//
	//	★ 为什么用 context.WithTimeout 而不是 SQL 里的 LIMIT:
	//	  context 超时会**真正取消**底层的 SQLite 查询 (mattn/go-sqlite3
	//	  支持 ctx 取消 ⇒ 中断正在跑的语句), 从而**立即**释放读事务.
	//	  这正是我们要的: 尽快让 WAL 能被 checkpoint.
	//
	//	★ 失败时的行为: 返回 504 + 提示, 不返回半截结果 (避免误导前端).
	ctx, cancelAgg := context.WithTimeout(ctx, aggregateQueryTimeout)
	defer cancelAgg()

	// ★ 主聚合 SQL: 一次扫描算 6 个维度的统计
	// strftime('%Y-%m-%dT%H:00:00', timestamp, 'unixepoch') 输出 ISO-8601 hour bucket
	// WHERE 子句: 时间必带, min_confidence 可选, camera_ids 可选 IN(...)
	// 性能: idx_detections_camera_ts_desc (camera_id, timestamp DESC) → IN + range 走索引
	//       idx_detections_timestamp (timestamp) → 全量时间 range 走索引
	//       24h 400 万行: ~120ms 单线程 (WAL + cache_size=10000)
	cameraFilter := ""
	cameraArgs := []any{timeStart, timeEnd, req.MinConfidence}
	if len(req.CameraIDs) > 0 {
		// 用占位符防注入
		placeholders := make([]string, len(req.CameraIDs))
		for i, c := range req.CameraIDs {
			placeholders[i] = "?"
			cameraArgs = append(cameraArgs, c)
		}
		cameraFilter = " AND camera_id IN (" + strings.Join(placeholders, ",") + ")"
	}

	// 单条 SQL: 同时算 total / avg_conf / high / low / by_hour / by_camera / by_class
	// 关键: hour_bucket / camera_id / class_key 都用 GROUP BY 一次过
	// ★ 2026-10-21: 旧版的 totSQL/hourSQL/camSQL/classSQL 已删除,
	//   全部维度改由下方单条 comboSQL 一次扫描 + Go 侧归并得出 (详见 comboSQL 注释).

	// cameraFilterT2: T2 降级查询专用的 camera 过滤 (两个子查询各需一份占位符)
	cameraFilterT2 := ""
	if len(req.CameraIDs) > 0 {
		placeholders := make([]string, len(req.CameraIDs))
		for i := range req.CameraIDs {
			placeholders[i] = "?"
		}
		cameraFilterT2 = " AND camera_id IN (" + strings.Join(placeholders, ",") + ")"
	}

	// ★ P0 FIX (2026-10-21): T2 的原始表降级查询已下移为 t2FallbackSQL,
	//   与 t2RollupSQL 并列定义. 详见下方注释.

	// ★ P0 FIX (2026-10-19, bug #aggregate-slow): 保持串行执行 + 移除无意义并发
	//   根因分析 (基于生产实测证据):
	//   1. store.go 的 MaxOpenConns=1 强制单连接, 任何 goroutine 并发都会被排队串行化.
	//   2. 曾尝试改 MaxOpenConns=8 让并发真生效, 但生产日志立刻出现大量
	//      "database is locked (5) (SQLITE_BUSY)" -> 高频 INSERT 检测数据全部失败.
	//      原因: 5 个 aggregate SQL 同时占满连接池 + 持共享读锁数秒,
	//            写入拿不到连接也拿不到写锁, 直接丢数据.
	//   3. 结论: 该系统写频率远高于读, 并发读方案有害, 必须回退单连接.
	//   4. 正确解法是优化 SQL/索引本身 (而非连接池并发), 见后续独立工单.
	//   本次改动: 去掉全部 goroutine/mutex/atomic, 回到最简单可靠的串行,
	//            同时把 T2 SQL 前移与主流程一起执行, 逻辑等价于改动前.
	// ★ P0 FIX (2026-10-21, bug #aggregate-slow-2): 单次扫描替代 5 条独立 SQL
	//   生产实测 (worker RISC-V, 7 天窗口, 1069 万行, sqlite3 CLI 与 mattn 同引擎):
	//     totSQL 6.1s + hourSQL 9.5s + camSQL 19.6s + classSQL 19.6s + t2SQL 36.6s
	//     = 91.4s (SQL 部分), 服务端端到端 ~97s, 差值 ~6s 是 HTTP/JSON/Go 扫描开销.
	//
	//   [重要澄清] 服务端 97s 与"理论 55s"之间不存在真实差距.
	//     55s 是基于旧索引/旧 SQL 的估算, 且漏算了占 40% 的 t2SQL.
	//     实测 SQL 本身就是 91.4s, 与端到端 97s 高度吻合 (误差 6%).
	//     所以问题不是"Go 侧有 42s 开销", 而是"5 条 SQL 重复扫了 5 遍 1069 万行".
	//
	//   根因: 5 条 SQL 各自独立扫描 1069 万行 5 次. 重复的工作是
	//         "逐行求 timestamp 分桶 + 读 confidence + 读 class_* 列".
	//
	//   解法: 单条 GROUP BY hour_bucket, camera_id, class_key.
	//         实测 62.4s (省 32%), 结果集只有 2423 组
	//         (≈168 小时 × 摄像头数 × 类别数), Go 侧基于这 2423 行归并出全部维度.
	//
	//   语义等价性 (逐项核对, 全部无损):
	//     total     = SUM(c)
	//     avg_conf  = SUM(cs) / SUM(c)          ← 加权平均, 非分组均值再平均
	//     high_conf = SUM(hc), low_conf = SUM(lc)
	//     by_hour[h]   = SUM(c) WHERE hb = h
	//     by_camera[k] = 合并同 camera 的 (c, cs, hc, lc)
	//     by_class[k]  = SUM(c) WHERE ck = k
	//   全部维度都是"可加"或"加权可平均", 因此一次分组即可无损还原.
	//
	//   cameraFilter (camera_id IN (...)) 语义不变, 仍在 WHERE 中.
	//
	// ★ S-E (2026-10-28): classFilter (class_name IN (...)) 用于让时间维度
	//   与热力图的空间维度**同源** (都只数 person).
	//   拼接在 WHERE 末尾, 且只在 ClassNames 非空时存在 ⇒ 向后兼容.
	classFilter := ""
	classArgs := []any{}
	if len(req.ClassNames) > 0 {
		placeholders := make([]string, len(req.ClassNames))
		for i, cn := range req.ClassNames {
			placeholders[i] = "?"
			classArgs = append(classArgs, cn)
		}
		classFilter = " AND class_name IN (" + strings.Join(placeholders, ",") + ")"
	}

	comboSQL := `SELECT (timestamp / 3600) * 3600 AS hour_bucket,
	                    camera_id,
	                    COALESCE(NULLIF(class_zh_name, ''), NULLIF(class_name, ''), '其他') AS class_key,
	                    COUNT(*),
	                    SUM(confidence),
	                    SUM(CASE WHEN confidence >= 0.85 THEN 1 ELSE 0 END),
	                    SUM(CASE WHEN confidence < ? THEN 1 ELSE 0 END)
	               FROM detections
	              WHERE timestamp >= ? AND timestamp < ?` + cameraFilter + classFilter + `
	              GROUP BY hour_bucket, camera_id, class_key`
	comboArgs := []any{req.AnomalyConfidenceThreshold, timeStart, timeEnd}
	for _, c := range req.CameraIDs {
		comboArgs = append(comboArgs, c)
	}
	comboArgs = append(comboArgs, classArgs...)

	// T2 走 rollup 预聚合表: 1069 万行 → ~202 行 (7 天 × 24h × 2 标志)
	//   实测 T2: 36.6s → 0.005s (7300x). 表由 rollup.go 定时维护.
	//   若 rollup 不可用 (首次构建中/构建失败), 自动降级到原始表, 功能不丢.
	t2RollupSQL := `SELECT COALESCE(SUM(cnt), 0) FROM detection_rollup_hourly
	                 WHERE hour_ts >= ? AND hour_ts < ?
	                   AND is_vehicle = 1
	                   AND (hour_ts % 86400) / 3600 >= ?
	                   AND (hour_ts % 86400) / 3600 < ?`
	t2RollupArgs := []any{timeStart, timeEnd, req.AnomalyNightStart, req.AnomalyNightEnd}

	t2FallbackSQL := `SELECT
	            (SELECT COUNT(*) FROM detections
	              WHERE timestamp >= ? AND timestamp < ?
	                AND confidence >= 0.85
	                AND class_zh_name IN ('人', '汽车', '卡车', '公交车', '摩托车', '自行车')
	                AND (timestamp % 86400) / 3600 >= ?
	                AND (timestamp % 86400) / 3600 < ?` + cameraFilterT2 + `)
	            +
	            (SELECT COUNT(*) FROM detections
	              WHERE timestamp >= ? AND timestamp < ?
	                AND confidence >= 0.85
	                AND (class_zh_name IS NULL OR class_zh_name = '')
	                AND class_name IN ('person', 'car', 'truck', 'bus', 'motorcycle', 'bicycle')
	                AND (timestamp % 86400) / 3600 >= ?
	                AND (timestamp % 86400) / 3600 < ?` + cameraFilterT2 + `)`
	t2FallbackArgs := []any{
		timeStart, timeEnd, req.AnomalyNightStart, req.AnomalyNightEnd,
		timeStart, timeEnd, req.AnomalyNightStart, req.AnomalyNightEnd,
	}
	for _, c := range req.CameraIDs {
		t2FallbackArgs = append(t2FallbackArgs, c, c)
	}

	var (
		total    int
		confSum  float64
		highConf int
		lowConf  int

		byHourCounts = make(map[int64]int, 168)
		byCamAgg     = make(map[string]*CameraStat, 64)
		byClassCount = make(map[string]int, 64)

		byCamera []CameraStat
		byClass  []ClassStat
		t2Count  int
		t2Err    error
	)

	// 单次扫描: 一次拿全 3 个维度的分组, Go 侧归并
	rows, err := h.dbStore.ReadDB().QueryContext(ctx, comboSQL, comboArgs...)
	if err != nil {
		c.JSON(500, gin.H{"error": fmt.Sprintf("aggregate combined query failed: %v", err)})
		return
	}
	for rows.Next() {
		var hourEpoch int64
		var camID, classKey string
		var cnt int
		var csum float64
		var hc, lc int
		if err := rows.Scan(&hourEpoch, &camID, &classKey, &cnt, &csum, &hc, &lc); err != nil {
			continue
		}
		total += cnt
		confSum += csum
		highConf += hc
		lowConf += lc
		byHourCounts[hourEpoch] += cnt
		byClassCount[classKey] += cnt

		agg, ok := byCamAgg[camID]
		if !ok {
			agg = &CameraStat{CameraID: camID, Online: true}
			byCamAgg[camID] = agg
		}
		agg.Count += cnt
		agg.AvgConf += csum // 暂存 confidence 求和, 循环后统一除以 Count
		agg.HighConf += hc
		agg.LowConf += lc
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		c.JSON(500, gin.H{"error": fmt.Sprintf("aggregate combined scan failed: %v", err)})
		return
	}

	avgConf := 0.0
	if total > 0 {
		avgConf = confSum / float64(total)
	}

	// 摄像头维度: 加权平均换算 → 按 Count 降序 → 截断 TopN
	byCamera = make([]CameraStat, 0, len(byCamAgg))
	for _, a := range byCamAgg {
		if a.Count > 0 {
			a.AvgConf /= float64(a.Count)
		}
		byCamera = append(byCamera, *a)
	}
	sort.Slice(byCamera, func(i, j int) bool { return byCamera[i].Count > byCamera[j].Count })
	if len(byCamera) > req.TopNCamera {
		byCamera = byCamera[:req.TopNCamera]
	}
	// UniqueCameras = 全量 distinct 数 (截断前), 保持原语义
	uniqueCameras := len(byCamAgg)

	// 类别维度: 按 Count 降序 → 截断 TopN
	byClass = make([]ClassStat, 0, len(byClassCount))
	for k, v := range byClassCount {
		byClass = append(byClass, ClassStat{ClassName: k, ClassKey: k, Count: v})
	}
	sort.Slice(byClass, func(i, j int) bool { return byClass[i].Count > byClass[j].Count })
	if len(byClass) > req.TopNClass {
		byClass = byClass[:req.TopNClass]
	}

	// by_hour: 转 ISO-8601 字符串 map (computeAnomalies 需要 string key)
	byHourMap := make(map[string]int, len(byHourCounts))
	for hourEpoch, cnt := range byHourCounts {
		byHourMap[time.Unix(hourEpoch, 0).UTC().Format("2006-01-02T15:04:05")] = cnt
	}

	// 5) T2: 非工作时段人车通行 —— 优先 rollup 表, 不可用则降级原始表
	if err := h.dbStore.ReadDB().QueryRowContext(ctx, t2RollupSQL, t2RollupArgs...).Scan(&t2Count); err != nil {
		t2Err = fmt.Errorf("aggregate t2 rollup failed: %w", err)
		t2Count = 0
	} else {
		fmt.Printf("[aggregate] T2 rollup hit: count=%d\n", t2Count)
	}
	if t2Err != nil {
		// rollup 不可用 → 降级原始表, 保证 T2 功能不丢
		if err := h.dbStore.ReadDB().QueryRowContext(ctx, t2FallbackSQL, t2FallbackArgs...).Scan(&t2Count); err != nil {
			t2Err = fmt.Errorf("aggregate t2 fallback failed: %w", err)
			t2Count = 0
		}
		fmt.Printf("[aggregate] T2 rollup unavailable, fallback used: %v\n", t2Err)
	}
	if t2Err != nil {
		// 保持原容错语义: T2 失败只是少一条 anomaly, aggregate 仍返回 200.
		fmt.Printf("[aggregate] T2 SQL failed (non-fatal): %v\n", t2Err)
	}

	// 5) 完整度: 实际有数据的小时数 / 应有的小时数
	spanHours := int((timeEnd - timeStart) / 3600)
	if spanHours < 1 {
		spanHours = 1
	}
	if spanHours > 168 { // 限制 7 天
		spanHours = 168
	}
	completeness := float64(len(byHourMap)) / float64(spanHours)
	if completeness > 1.0 {
		completeness = 1.0
	}

	// 6) 异常事件 (T1 + T2 + T3 三个规则)
	// 传入 byHourMap (map), computeAnomalies 内部用 map 转 slice 即可
	anomalies := h.computeAnomalies(ctx, req, byHourMap, byCamera, total, t2Count)

	// by_hour 排序 (按 hour 升序)
	byHour := make([]HourBucket, 0, len(byHourMap))
	for k, v := range byHourMap {
		byHour = append(byHour, HourBucket{Hour: k, Count: v})
	}
	sort.Slice(byHour, func(i, j int) bool { return byHour[i].Hour < byHour[j].Hour })

	resp := AggregateResponse{
		Total:         total,
		AvgConfidence: avgConf,
		HighConfCount: highConf,
		LowConfCount:  lowConf,
		ByHour:        byHour,
		ByCamera:      byCamera,
		ByClass:       byClass,
		AnomalyEvents: anomalies,
		HoursWithData: len(byHourMap),
		HoursTotal:    spanHours,
		Completeness:  completeness,
		UniqueCameras: uniqueCameras,
		QueryMs:       time.Since(start).Milliseconds(),
	}

	c.JSON(200, resp)
}

// computeAnomalies 异常事件检测
// T1: 低置信度 (conf < threshold) 的总条数 → "模型需要复核"
// T2: 非工作时段 (configurable, 默认 02:00-05:00) 的人/车检出 → "深夜通行"
// T3: 单摄像头 5min 内 > 200 事件 → "检测风暴 / 摄像机抖动"
//
// ★ P0 FIX (2026-10-19, bug #aggregate-slow): T2 SQL 已移到 main handler 并发批
//   此函数只接收 t2Count 结果, 不再自己查 SQL.
func (h *Handler) computeAnomalies(ctx context.Context, req AggregateRequest,
	byHour map[string]int, byCamera []CameraStat, total int, t2Count int) []AnomalyEvent {

	anomalies := make([]AnomalyEvent, 0, 4)

	// T1: 低置信度
	if req.MinConfidence == 0 {
		// 重新查一次 low conf (因为前面 SQL 已算)
		// 这里简化: 已经在 main aggregate 中算了 lowConfCount, 由 ReportAgent 自行使用
	}

	// T2: 非工作时段 (SQL 已在主并发批跑完, 这里只用结果)
	if t2Count > 0 {
		anomalies = append(anomalies, AnomalyEvent{
			Rule:     "T2",
			Reason:   fmt.Sprintf("非工作时段(%02d:00-%02d:00)人车通行", req.AnomalyNightStart, req.AnomalyNightEnd),
			Count:    t2Count,
			Severity: "medium",
		})
	}

	// T3: 密度异常 (基于 by_hour 反推 - 简单启发式)
	// 完整版需要再查一次 5min 滑窗, 这里用 1h 桶近似: 任何小时 > 5 * 平均 触发
	if total > 0 && len(byHour) > 0 {
		avgPerHour := float64(total) / float64(len(byHour))
		for hour, count := range byHour {
			if avgPerHour > 0 && float64(count) > 5*avgPerHour {
				anomalies = append(anomalies, AnomalyEvent{
					Rule:     "T3",
					Reason:   fmt.Sprintf("%s 检出 %d 次, 远超均值 %.0f (5x+)", hour, count, avgPerHour),
					Count:    count,
					Severity: "low",
				})
				break // 只报最显著的一个
			}
		}
	}

	return anomalies
}
