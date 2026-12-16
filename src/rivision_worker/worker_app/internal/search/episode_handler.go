/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    episode_handler.go
 * @Brief     :    Episode 知识层的 HTTP 接口 (契约 §1.3).
 * @History   :
 *    2026-10-28 Initial: Phase 1
 *------------------------------------------------------------------------------
 */

package search

import (
	"context"
	"log/slog"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/rivision/rivision_worker/worker_app/internal/episode"
	"github.com/rivision/rivision_worker/worker_app/internal/store/sqlite"
)

// EpisodeHandler 提供 Episode 的查询与管线触发接口.
type EpisodeHandler struct {
	dbStore *sqlite.Store
	// pipeline 允许为空 (未启用 Episode 生成时).
	pipeline EpisodeRunner
}

// EpisodeRunner 是 Handler 依赖的管线接口 (便于单测注入).
//
// 定义成接口而不是具体类型的原因: 单测里注入一个假 runner 更轻量,
// 且 search 包不依赖 episode 包的具体实现 (只依赖契约 Stats).
type EpisodeRunner interface {
	// Run 执行一轮 Episode 生成, 返回统计.
	Run(ctx context.Context, tsStart, tsEnd int64, fullRefresh bool) (*episode.Stats, error)
}

// NewEpisodeHandler 创建 Episode Handler.
func NewEpisodeHandler(dbStore *sqlite.Store) *EpisodeHandler {
	return &EpisodeHandler{dbStore: dbStore}
}

// SetPipeline 注入 Episode 生成管线.
//
// 为 nil 时 (未启用) /api/v1/episodes/run 返回 503, 其它查询端点仍可用.
func (h *EpisodeHandler) SetPipeline(p EpisodeRunner) {
	h.pipeline = p
}

// HandleListEpisodes GET /api/v1/episodes
//
// 查询参数:
//   - camera_id: 可选, 按摄像头过滤 (单数, 向后兼容)
//   - camera_ids: 可选, **多个**摄像头, 逗号分隔 (交集语义)
//   - time_start / time_end: 可选, Unix 秒, 与 Episode 的时间区间**相交**即命中
//   - limit: 可选, 默认 50, 上限 500
//
// 语义说明 (与 detections 搜索的差别):
//
//	detections 搜索是"timestamp 落在窗口内";
//	Episode 是**区间对象**, 跨窗口的 Episode 也应被召回
//	⇒ 条件是 end_ts >= time_start AND start_ts <= time_end (相交语义).
func (h *EpisodeHandler) HandleListEpisodes(c *gin.Context) {
	if h.dbStore == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "episode store not ready"})
		return
	}
	// ★ 摄像头集合: camera_id (单个) + camera_ids (逗号分隔), 去重.
	cameras := splitCameraIDs(c.Query("camera_ids"))
	if single := c.Query("camera_id"); single != "" {
		cameras = appendUnique(cameras, single)
	}
	tsStart, _ := strconv.ParseInt(c.Query("time_start"), 10, 64)
	tsEnd, _ := strconv.ParseInt(c.Query("time_end"), 10, 64)
	limit, _ := strconv.Atoi(c.Query("limit"))
	if limit <= 0 {
		limit = 50
	}
	if limit > 500 {
		limit = 500
	}
	// 时间窗口非法 (start > end) ⇒ 返回空而不是报错, 避免前端拿到 500.
	if tsStart > 0 && tsEnd > 0 && tsStart > tsEnd {
		c.JSON(http.StatusOK, gin.H{"episodes": []any{}, "total": 0})
		return
	}

	eps, err := h.dbStore.ListEpisodesByCameras(c.Request.Context(), cameras, tsStart, tsEnd, limit)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	if eps == nil {
		eps = []*sqlite.EpisodeRecord{}
	}
	// 附上 actors: 前端 EpisodeCard 需要它渲染"谁在场".
	// 逐条查 (Episode 数量小, 通常 < 100), N+1 在此规模可接受;
	// 若将来 Episode 数量上千, 应改为批量查.
	type epWithActors struct {
		*sqlite.EpisodeRecord
		Actors []*sqlite.EpisodeActor `json:"actors"`
	}
	out := make([]epWithActors, 0, len(eps))
	for _, e := range eps {
		actors, aerr := h.dbStore.ListEpisodeActors(c.Request.Context(), e.ID)
		if aerr != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": aerr.Error()})
			return
		}
		if actors == nil {
			actors = []*sqlite.EpisodeActor{}
		}
		out = append(out, epWithActors{EpisodeRecord: e, Actors: actors})
	}
	c.JSON(http.StatusOK, gin.H{
		"episodes": out,
		"total":    len(out),
	})
}

// HandleSearchEpisodes GET /api/v1/episodes/search
//
// 查询参数:
//   - q:       关键词 (必填)
//   - camera_id: 可选, 单个摄像头 (向后兼容)
//   - camera_ids: 可选, **多个**摄像头, 逗号分隔 (交集语义)
//   - time_start / time_end: 可选, Unix 秒, 相交语义
//   - limit:   可选, 默认 50, 上限 500
//
// ★ 为什么必须有这个端点 (审计断点 F1):
//
//	修复前 Episode 只有 list / get / stats / run 四个端点,
//	**没有任何按内容检索的入口** ⇒
//	"知识层"只能按 ID 取, 无法按语义查.
//
//	这意味着 Chat 侧即使想"找出顾客在货架区停留的事件",
//	也只能把**全部** Episode 拉回来在内存里过滤 ——
//	数据量一大就不可行, 且无法用上 FTS 索引.
//
//	返回体附带 actors/actions, 使前端能直接渲染"谁做了什么".
//
// ★ P0 FIX (2026-10-30, bug #episode-query-single-camera-only):
//
//	新增 camera_ids (逗号分隔) 支持多摄像头范围.
//	★ 语义: camera_ids 与 camera_id **合并**去重, 取交集.
//	★ 为什么两个参数并存: 向后兼容旧的单摄像头调用方.
func (h *EpisodeHandler) HandleSearchEpisodes(c *gin.Context) {
	if h.dbStore == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "episode store not ready"})
		return
	}
	kw := c.Query("q")
	// ★ 2026-11-02 (bug #episode-search-requires-q):
	//
	//	原实现: q 为空 ⇒ 直接 400 "q (keyword) required".
	//
	//	★ 为什么这是错的:
	//	  1. SQL 层 `SearchEpisodesByCameras` **本就支持空 keyword** ——
	//	     空 keyword 时会自动降级到 `ListEpisodesByCameras` (纯时间窗+摄像头列出).
	//	     ⇒ HTTP 层这道 400 门是**凭空添加**的, 与底层能力矛盾.
	//	  2. Hub 侧 `WorkerSearchClient.SearchEpisodes` 在 `q.Q == ""` 时
	//	     **根本不下发 q 参数** ⇒ Hub 调用必得 400.
	//	     ⇒ 于是 Hub 上"按时间窗列出 episode"的能力**完全不可达**.
	//	  3. 真实用途 (报表环比) 恰恰需要"按时间窗列出, 不要关键词过滤":
	//	     上一周期的同类事件需要**完整统计**, 而关键词会引入采样偏差.
	//
	//	★ 修正: 允许空 q ⇒ 走 ListEpisodesByCameras (纯时间窗/摄像头列出).
	//	  ⇒ 与 SQL 层语义对齐, 且保持"有 q 时按关键词检索"的行为不变.
	//
	//	★ 兼容性: 有 q 的调用方行为完全不变 (零回归面).
	//	  唯一变化是"无 q"从 400 变成"正常返回列表".
	//	  ⚠️ 注意: 这让"无 q"从"报错"变成"返回全部" ⇒ 若调用方误漏 q,
	//	     结果会**变宽而非变窄** (见下方 camera 交集保护).
	cameras := splitCameraIDs(c.Query("camera_ids"))
	if single := c.Query("camera_id"); single != "" {
		cameras = appendUnique(cameras, single)
	}
	tsStart, _ := strconv.ParseInt(c.Query("time_start"), 10, 64)
	tsEnd, _ := strconv.ParseInt(c.Query("time_end"), 10, 64)
	limit, _ := strconv.Atoi(c.Query("limit"))
	if limit <= 0 {
		limit = 50
	}
	if limit > 500 {
		limit = 500
	}
	if tsStart > 0 && tsEnd > 0 && tsStart > tsEnd {
		c.JSON(http.StatusOK, gin.H{"episodes": []any{}, "total": 0})
		return
	}

	eps, err := h.dbStore.SearchEpisodesByCameras(c.Request.Context(), kw, cameras, tsStart, tsEnd, limit)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	// ★ 2026-11-03 (bug #episode-location-search-unreachable):
	//
	//	location 参数: 按**位置语义** (zone) 过滤 Episode.
	//
	//	★ 为什么需要独立参数 (而不是把地点词混进 q):
	//	  Hub 下发的 q 是**用户原始自然语言** ("东门A区发生过什么"),
	//	  它不是 Episode 的文本内容 ⇒ 全文检索必然 0 命中.
	//	  实测: q="东门A区" ⇒ total=5; q="东门A区发生过什么" ⇒ total=0.
	//	  ⇒ 地点必须走**结构化字段过滤**, 不能靠全文匹配.
	//
	//	★ 为什么与关键词是 OR 而不是 AND:
	//	  用户的自然语言已被 Hub 拆成"地点 + 行为"两部分.
	//	  若用 AND, 行为词 ("发生过什么") 仍会 0 命中 ⇒ 依旧返回空.
	//	  ⇒ 语义应是"地点**或**行为关键词命中即可" (Hub 已分别下发两路查询时,
	//	    这一路只负责带 location 的召回).
	//
	//	★ 兼容性: 不传 location ⇒ 行为完全不变 (零回归面).
	//	★ 2026-11-04: zone_ids (区域 ID 集合) —— **精确过滤**路径.
	//
	//	★ 为什么需要它 (与 location 的关系):
	//	  location = 自由文本 ⇒ LIKE 子串匹配 ⇒ 走不了索引 ⇒ 126k 行时 >30s 超时.
	//	  zone_ids = Hub 解析出的**权威区域标识** ⇒ `zone_id IN (...)` 等值
	//	  ⇒ 走 idx_episodes_zone_id ⇒ 毫秒级, 且表再大也不变.
	//
	//	★ 为什么 Hub 负责解析:
	//	  zones 表在 Hub ⇒ 只有 Hub 能把"门口"这类口语词映射到确定的区域.
	//	  Worker 无 zones 表, 也无法区分不同园区的同名区域.
	//
	//	★ 优先级: zone_ids 优先, location 兜底.
	//	  两者都传时**合并**结果 (按 ID 去重) —— 覆盖两种表达都指向同一处的情况.
	zoneIDs := splitCameraIDs(c.Query("zone_ids"))
	if len(zoneIDs) > 0 {
		zoneMatched, zerr := h.dbStore.SearchEpisodesByZoneIDs(c.Request.Context(), zoneIDs, cameras, tsStart, tsEnd, limit)
		if zerr == nil {
			seen := make(map[string]bool, len(eps))
			for _, e := range eps {
				seen[e.ID] = true
			}
			for _, e := range zoneMatched {
				if e == nil || seen[e.ID] {
					continue
				}
				seen[e.ID] = true
				eps = append(eps, e)
			}
			sort.SliceStable(eps, func(i, j int) bool {
				return eps[i].StartedAt > eps[j].StartedAt
			})
			if len(eps) > limit {
				eps = eps[:limit]
			}
		} else {
			slog.Default().Warn("SearchEpisodes: zone_ids filter failed, keeping other results",
				"zone_ids", zoneIDs, "error", zerr.Error())
		}
	}
	location := strings.TrimSpace(c.Query("location"))
	if location != "" {
		locMatched, err := h.dbStore.SearchEpisodesByLocation(c.Request.Context(), location, cameras, tsStart, tsEnd, limit)
		if err == nil {
			// 合并: 按 ID 去重.
			seen := make(map[string]bool, len(eps))
			for _, e := range eps {
				seen[e.ID] = true
			}
			for _, e := range locMatched {
				if e == nil || seen[e.ID] {
					continue
				}
				seen[e.ID] = true
				eps = append(eps, e)
			}
			// 按时间倒序 (与主路径约定一致).
			sort.SliceStable(eps, func(i, j int) bool {
				return eps[i].StartedAt > eps[j].StartedAt
			})
			if len(eps) > limit {
				eps = eps[:limit]
			}
		} else {
			slog.Default().Warn("SearchEpisodes: location filter failed, keeping keyword results",
				"location", location, "error", err.Error())
		}
	}
	if eps == nil {
		eps = []*sqlite.EpisodeRecord{}
	}
	// 附上 actors + actions.
	//
	// ★ P0 FIX (2026-10-30, bug #search-n-plus-one):
	//   原本逐 episode 查询 (2N 次), 50 条结果 = 101 次查询,
	//   在 MaxOpenConns(1) 的连接池上直接饿死检测数据写入.
	//   改为批量 IN 查询: 查询数从 1+2N 降到 1+2.
	ids := make([]string, 0, len(eps))
	for _, e := range eps {
		ids = append(ids, e.ID)
	}
	actorsByEp, err := h.dbStore.ListEpisodeActorsFor(c.Request.Context(), ids)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	actionsByEp, err := h.dbStore.ListEpisodeActionsFor(c.Request.Context(), ids)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}

	type epFull struct {
		*sqlite.EpisodeRecord
		Actors  []*sqlite.EpisodeActor  `json:"actors"`
		Actions []*sqlite.EpisodeAction `json:"actions"`
	}
	out := make([]epFull, 0, len(eps))
	for _, e := range eps {
		actors := actorsByEp[e.ID]
		actions := actionsByEp[e.ID]
		if actors == nil {
			actors = []*sqlite.EpisodeActor{}
		}
		if actions == nil {
			actions = []*sqlite.EpisodeAction{}
		}
		out = append(out, epFull{EpisodeRecord: e, Actors: actors, Actions: actions})
	}
	c.JSON(http.StatusOK, gin.H{
		"episodes": out,
		"total":    len(out),
		"query":    kw,
	})
}

// HandleGetEpisode GET /api/v1/episodes/:id
func (h *EpisodeHandler) HandleGetEpisode(c *gin.Context) {
	if h.dbStore == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "episode store not ready"})
		return
	}
	id := c.Param("id")
	ep, err := h.dbStore.GetEpisode(c.Request.Context(), id)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	if ep == nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "episode not found"})
		return
	}
	c.JSON(http.StatusOK, ep)
}

// HandleEpisodeStats GET /api/v1/episodes/stats
//
// 供验收使用: 返回各状态的 Episode 数量.
func (h *EpisodeHandler) HandleEpisodeStats(c *gin.Context) {
	if h.dbStore == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "episode store not ready"})
		return
	}
	counts, err := h.dbStore.CountEpisodesByStatus(c.Request.Context())
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{"by_status": counts})
}

// HandleEpisodeWindowStats GET /api/v1/episodes/stats/window
//
// ★ 2026-11-02 新增 (支撑"报表环比"能力):
//
//	按**时间窗**聚合统计 Episode, 用于报告的"本期 vs 上期"对比.
//
// 查询参数:
//   - time_start / time_end: Unix 秒, 相交语义 (与 list 一致); 0 ⇒ 不限
//   - camera_id / camera_ids: 可选, 摄像头集合 (交集语义)
//
// ★ 为什么必须单独提供聚合端点 (而不是复用 list + limit):
//
//	list 端点的 limit 上限是 500, 而生产 episodes 表已有 **91,856 行**
//	(5 天数据量) ⇒ 用 list 再数长度会**严重低估**
//	(实测近 1 天就被 limit 截断在 500).
//
//	⇒ 环比统计必须走 **COUNT(*) GROUP BY** 精确计数, 否则"环比下降 80%"
//	   只是 limit 截断的假象 —— 那是**统计谎报**, 比没有对比更糟.
//
// ★ 返回结构见 sqlite.EpisodeWindowStats.
func (h *EpisodeHandler) HandleEpisodeWindowStats(c *gin.Context) {
	if h.dbStore == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "episode store not ready"})
		return
	}
	// 摄像头集合: camera_id (单个) + camera_ids (逗号分隔), 去重.
	cameras := splitCameraIDs(c.Query("camera_ids"))
	if single := c.Query("camera_id"); single != "" {
		cameras = appendUnique(cameras, single)
	}
	tsStart, _ := strconv.ParseInt(c.Query("time_start"), 10, 64)
	tsEnd, _ := strconv.ParseInt(c.Query("time_end"), 10, 64)
	// 时间窗非法 (start > end) ⇒ 返回全零 (与 list 端点语义一致: 不报错).
	if tsStart > 0 && tsEnd > 0 && tsStart > tsEnd {
		c.JSON(http.StatusOK, &sqlite.EpisodeWindowStats{
			ByOutcomeType: map[string]int{},
			BySeverity:    map[string]int{},
			ByCamera:      map[string]int{},
		})
		return
	}

	stats, err := h.dbStore.CountEpisodesInWindow(c.Request.Context(), cameras, tsStart, tsEnd)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, stats)
}

// HandleRunEpisodePipeline POST /api/v1/episodes/run
//
// 手动触发一轮 Episode 生成 (运维/验收用).
//
// 请求体:
//
//	{"time_start": 1793000000, "time_end": 1793170000, "full_refresh": false}
//
// 默认时间窗: 最近 1 小时.
//
// 为什么默认时间窗只有 1 小时:
//
//	生产库 detections 有 1660 万行, 全量重跑需要极长时间.
//	增量模式下按 watermark 推进, 稳态每次只处理新增数据.
func (h *EpisodeHandler) HandleRunEpisodePipeline(c *gin.Context) {
	if h.pipeline == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "episode pipeline not enabled"})
		return
	}
	var req struct {
		TimeStart   int64 `json:"time_start"`
		TimeEnd     int64 `json:"time_end"`
		FullRefresh bool  `json:"full_refresh"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	now := time.Now().Unix()
	if req.TimeEnd <= 0 {
		req.TimeEnd = now
	}
	if req.TimeStart <= 0 {
		req.TimeStart = req.TimeEnd - 3600
	}
	if req.TimeStart > req.TimeEnd {
		c.JSON(http.StatusBadRequest, gin.H{"error": "time_start must be <= time_end"})
		return
	}

	stats, err := h.pipeline.Run(c.Request.Context(), req.TimeStart, req.TimeEnd, req.FullRefresh)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, stats)
}

// splitCameraIDs 解析逗号分隔的摄像头 ID 列表.
//
// ★ 为什么需要:
//
//	前端的摄像头选择器天然支持多选, 而 API 只接受单个 camera_id 时,
//	上层被迫拆成 N 次请求 —— 既慢又容易在合并时漏项.
//
// ★ 安全性:
//
//	只做切分与 trim, **不**做任何 SQL 拼接;
//	最终仍由 store 层用参数占位符绑定 (见 SearchEpisodesByCameras).
//
// ★ 边界:
//
//	空串元素被丢弃 (避免生成空 IN 元素 ⇒ 匹配不到任何东西).
func splitCameraIDs(raw string) []string {
	if raw == "" {
		return nil
	}
	parts := strings.Split(raw, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		out = append(out, p)
	}
	return out
}

// appendUnique 追加一个元素到列表 (若不存在), 保持顺序.
func appendUnique(list []string, v string) []string {
	if v == "" {
		return list
	}
	for _, existing := range list {
		if existing == v {
			return list
		}
	}
	return append(list, v)
}
