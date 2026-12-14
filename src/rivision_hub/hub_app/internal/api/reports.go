/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    reports.go
 * @Package   :    api
 * @Brief     :    历史报告查询与检索 API.
 *
 * @Why (2026-11-03):
 *	报告落 reports 表后, 需要提供访问入口, 否则"持久化"没有实际价值.
 *	三个端点:
 *	  GET /api/v1/reports        列出报告 (可按 session/user/type/时间过滤)
 *	  GET /api/v1/reports/search FTS5 全文检索报告正文
 *	  GET /api/v1/reports/:id    取单份报告详情
 *
 * @Note:
 *	这些端点走标准鉴权中间件 (与其它 /api/v1 端点一致).
 *------------------------------------------------------------------------------
 */

package api

import (
	"database/sql"
	"net/http"
	"strconv"

	"github.com/gin-gonic/gin"
	"github.com/rivision/rivision_hub/hub_app/internal/storage"
)

// ListReports 列出历史报告.
//
// GET /api/v1/reports
//   ?session_id=  按会话过滤
//   ?user_id=     按用户过滤
//   ?report_type= 按类型过滤 (daily/weekly/monthly/custom)
//   ?since=       起始 unix 秒
//   ?until=       结束 unix 秒
//   ?limit=       条数上限 (默认 50, 最大 500)
//   ?offset=      偏移
func (h *Handlers) ListReports(c *gin.Context) {
	if h.reportDAO == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{
			"success": false,
			"error":   "report storage not available",
		})
		return
	}

	// 报告含用户会话、摄像头与分析数据, 必须按归属过滤:
	// 管理员可看全部, 其余只能看自己的; user_id 查询参数不再被信任.
	scope := reportScopeOf(c)

	opts := storage.ListOptions{
		SessionID:  c.Query("session_id"),
		UserID:     c.Query("user_id"),
		ReportType: c.Query("report_type"),
		Limit:      parseIntQuery(c, "limit", 50),
		Offset:     parseIntQuery(c, "offset", 0),
	}
	if !scope.All {
		// 非管理员: 忽略 user_id 参数, 强制为自己的报告.
		opts.UserID = scope.UserID
	}
	if v := c.Query("since"); v != "" {
		opts.Since = parseInt64Query(c, "since")
	}
	if v := c.Query("until"); v != "" {
		opts.Until = parseInt64Query(c, "until")
	}

	reports, err := h.reportDAO.List(opts, scope)
	if err != nil {
		h.logger.Error("ListReports failed", "error", err)
		c.JSON(http.StatusInternalServerError, gin.H{
			"success": false,
			"error":   err.Error(),
		})
		return
	}

	if reports == nil {
		reports = []*storage.Report{}
	}
	c.JSON(http.StatusOK, gin.H{
		"success": true,
		"data": gin.H{
			"reports": reports,
			"total":   len(reports),
		},
	})
}

// SearchReports 用 FTS5 全文检索报告正文.
//
// GET /api/v1/reports/search?q=人员 徘徊&limit=20
//
// 这是"报告 → 知识"闭环的关键: 报告正文可被语义检索,
// 与 Worker 侧的 detections_fts / episodes_fts / scene_descriptions 构成完整知识层.
func (h *Handlers) SearchReports(c *gin.Context) {
	if h.reportDAO == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{
			"success": false,
			"error":   "report storage not available",
		})
		return
	}

	q := c.Query("q")
	if q == "" {
		c.JSON(http.StatusBadRequest, gin.H{
			"success": false,
			"error":   "query parameter 'q' is required",
		})
		return
	}

	limit := parseIntQuery(c, "limit", 20)
	reports, err := h.reportDAO.Search(q, limit, reportScopeOf(c))
	if err != nil {
		// FTS5 语法错误 (如不平衡引号) 也走这里 —— 返回 400 更贴切.
		h.logger.Warn("SearchReports failed", "query", q, "error", err)
		c.JSON(http.StatusBadRequest, gin.H{
			"success": false,
			"error":   err.Error(),
		})
		return
	}

	if reports == nil {
		reports = []*storage.Report{}
	}
	c.JSON(http.StatusOK, gin.H{
		"success": true,
		"data": gin.H{
			"reports": reports,
			"total":   len(reports),
			"query":   q,
		},
	})
}

// GetReport 取单份报告详情.
//
// GET /api/v1/reports/:id
func (h *Handlers) GetReport(c *gin.Context) {
	if h.reportDAO == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{
			"success": false,
			"error":   "report storage not available",
		})
		return
	}

	id := c.Param("id")
	report, err := h.reportDAO.Get(id, reportScopeOf(c))
	if err != nil {
		if err == sql.ErrNoRows {
			c.JSON(http.StatusNotFound, gin.H{
				"success": false,
				"error":   "report not found",
			})
			return
		}
		h.logger.Error("GetReport failed", "id", id, "error", err)
		c.JSON(http.StatusInternalServerError, gin.H{
			"success": false,
			"error":   err.Error(),
		})
		return
	}

	c.JSON(http.StatusOK, gin.H{
		"success": true,
		"data":    report,
	})
}

// reportScopeOf 由认证上下文构造报告可见范围.
//
// 管理员不限归属; 普通用户仅限自己的报告; 未鉴权时 UserID 为空,
// DAO 会因此返回空结果 (而不是全部).
//
// ★ 这里刻意不用 userIDOf: 它在无认证时返回 "anonymous",
//   会让匿名请求命中 user_id="anonymous" 的报告.
func reportScopeOf(c *gin.Context) storage.ReportScope {
	if isAdmin(c) {
		return storage.ReportScope{All: true}
	}
	uid, _ := subjectOf(c)
	return storage.ReportScope{UserID: uid}
}

// parseIntQuery 解析整数 query 参数, 缺省用 def, 非法值也用 def.
func parseIntQuery(c *gin.Context, key string, def int) int {
	v := c.Query(key)
	if v == "" {
		return def
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		return def
	}
	return n
}

// parseInt64Query 解析 int64 query 参数.
func parseInt64Query(c *gin.Context, key string) int64 {
	v := c.Query(key)
	if v == "" {
		return 0
	}
	n, err := strconv.ParseInt(v, 10, 64)
	if err != nil {
		return 0
	}
	return n
}
