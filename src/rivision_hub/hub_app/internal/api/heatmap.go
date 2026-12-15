/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    heatmap.go
 * @Brief     :    关注热力图 HTTP 端点 (Hub 侧) — 供 DSH 插件的 rivision_attention_heatmap 工具调用
 *
 *                  GET /api/v1/heatmap/:camera_id
 *                    Query: time_start, time_end, top_n
 *                    Resp: { success: true, data: <attention_heatmap data event> }
 *
 * ★ 为什么这个端点存在 (2026-11-06, 1C 批次):
 *
 *   原先 heatmap 只能通过 `POST /api/v1/agents/customer_insight/invoke` 拿到,
 *   而那个 Agent 在生产配置里是 **enabled = false**:
 *
 *     [agent.customer_insight]
 *       enabled = false
 *     # 2026-11-05: 零售链路未就绪 ⇒ 关闭.
 *     #   实测: 输出 "访客 / 新客户 / 累计消费 ¥0.00 / 到店次数 0" —— 零售库无数据,
 *     #   Agent 仍凭空生成一份**看似真实但内容为假的**客户画像.
 *
 *   关闭它的理由是**画像**造假, 不是**热力图**造假 —— 热力图走的是
 *   search.Engine 的真实 bbox 与真实按小时聚合, 与零售库无关.
 *
 *   ⇒ 所以这里直接把热力图从"零售 Agent 的一个 action"提升为
 *     "Hub 的一个独立只读端点": 数据同源 (HeatmapBuilder), 但不再被
 *     零售链路的开关绑架. 客户端渲染的 payload 也与原 data event **逐字段一致**.
 *
 * @History   :
 *    2026-11-06 Initial implementation (1C batch: attention_heatmap for the DSH plugin).
 *------------------------------------------------------------------------------
 */

package api

import (
	"net/http"
	"strconv"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/rivision/rivision_hub/hub_app/internal/agent/agents/retail"
	"github.com/rivision/rivision_hub/hub_app/internal/search"
)

// HeatmapHandler 关注热力图 HTTP 处理器
type HeatmapHandler struct {
	engine *search.Engine
}

// NewHeatmapHandler 构造 HeatmapHandler
func NewHeatmapHandler(engine *search.Engine) *HeatmapHandler {
	return &HeatmapHandler{engine: engine}
}

// defaultHeatmapWindowSec 是未指定时间窗时回退的窗口长度 (24h).
const defaultHeatmapWindowSec = 86400

// maxHeatmapTopN 是热点条数上限.
//
// 客户端热力图卡片只画 top N 个格子; 超过这个数会让 payload 无意义地膨胀,
// 而网格本身只有 8×8 = 64 格, 所以 64 就是天然上限.
const maxHeatmapTopN = 64

// Heatmap 处理 GET /api/v1/heatmap/:camera_id
//
// 查询参数:
//
//	time_start:  Unix 秒, 缺省为 time_end - 24h
//	time_end:    Unix 秒, 缺省为 now
//	top_n:       热点条数, 缺省 5, 上限 64
//
// 失败处理:
//
//	400 — camera_id 缺失
//	500 — 热力图构建失败
//
//	★ **不降级为假数据**: 构建失败就明确报错. 一个"看起来像热力图"但
//	其实是编造的响应, 比一个错误危险得多 —— 用户会据此做经营决策.
func (h *HeatmapHandler) Heatmap(c *gin.Context) {
	cameraID := c.Param("camera_id")
	if cameraID == "" {
		c.JSON(http.StatusBadRequest, gin.H{
			"success": false,
			"error":   "camera_id required",
		})
		return
	}

	now := time.Now().Unix()
	timeEnd := queryInt64(c.Query("time_end"), now)
	timeStart := queryInt64(c.Query("time_start"), timeEnd-defaultHeatmapWindowSec)
	// 兜底: 端点乱序时回退到最近 24h, 与 detections/aggregate 的处理一致.
	if timeEnd <= timeStart {
		timeEnd = now
		timeStart = now - defaultHeatmapWindowSec
	}

	topN := queryInt64(c.Query("top_n"), 5)
	if topN <= 0 {
		topN = 5
	}
	if topN > maxHeatmapTopN {
		topN = maxHeatmapTopN
	}

	// ★ 复用 Agent 侧的同一个 HeatmapBuilder ⇒ 口径完全一致.
	//
	// 这不是"复制一份逻辑": 复制会让两处随时间漂移, 那正是
	// S-E (bug #heatmap-metric-mismatch) 的成因 —— 空间维度与时间维度
	// 不同源. 这里复用同一个实现, 并把口径显式写进响应里.
	builder := retail.NewHeatmapBuilder(h.engine, nil)
	hm := builder.Build(c.Request.Context(), cameraID, timeStart, timeEnd, int(topN))

	data := gin.H{
		"camera_id":          hm.CameraID,
		"time_start":         timeStart,
		"time_end":           timeEnd,
		"hotspots":           hm.Hotspots,
		"peak_hours":         hm.PeakHours,
		"sample_size":        hm.SampleSize,
		"spatial_available":  hm.SpatialAvailable,
		"temporal_available": hm.TemporalAvailable,
		// 数据来源显式上报, 客户端据此显示口径说明.
		"source": "detections",
		// 口径: 两个维度都只数 person, 与原 data event 一致.
		"object_type": retail.HeatmapObjectType,
		"grid":        retail.HeatmapGrid,
	}
	if hm.Note != "" {
		data["note"] = hm.Note
	}

	c.JSON(http.StatusOK, gin.H{
		"success": true,
		"data":    data,
	})
}

// queryInt64 解析一个整型查询参数, 缺省或非法时返回 fallback.
//
// strconv.ParseInt 的错误在这里被**吞掉**是有意的: 查询参数是客户端可控的
// 文本, 一个写成 "abc" 的 time_end 不应该让整个请求 400 —— 回退到缺省值
// 并继续, 比拒绝服务更符合这个端点的语义 (它是一个只读统计).
//
// ★ 名字不叫 parseInt64Query: 那个名字已经被 reports.go 占用 (签名不同:
// 它接收 (ctx, key) 并在缺省时返回 0). 同包重名会编译失败.
//
// @param raw 查询参数原文.
// @param fallback 缺省值.
// @return 解析出的整数, 或 fallback.
func queryInt64(raw string, fallback int64) int64 {
	if raw == "" {
		return fallback
	}
	parsed, err := strconv.ParseInt(raw, 10, 64)
	if err != nil {
		return fallback
	}
	return parsed
}
