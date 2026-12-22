/*
 *------------------------------------------------------------------------------
 * P3-B (2026-10-16) 智能提示 (Smart Tip) REST API
 *
 * 客观依据: smart_tip 是通用信息推送通道, 告警是其中一个 type="alert" 输入.
 *   本文件提供 PULL 模式 (前端进入页面时拉历史) + 状态变更 (已读/已处理/忽略).
 *
 * ★ P1 (2026-10-21): 持久化.
 *   存储: SQLite (storage.SmartTipDAO) + 内存 ring buffer (热缓存).
 *   - 内存 buffer 保留: WS 广播时需要遍历最近 tip, 且避免每次读都打 DB.
 *   - DAO 负责: 落盘 (重启不丢) + per-user 状态 (见下).
 *   - 内存 buffer 启动时从 DAO 预热 (loadFromDAO).
 *
 * ★ P1 (2026-10-21, bug #tip-status-global-shared-across-users):
 *   tip 内容是**全局**的 (告警是全局事件, 所有人看到同一条), 但消费状态
 *   必须是**per-user** 的. 原实现把 status 存在内存 SmartTip struct 上 →
 *   A 用户点"已读"会让 B 用户也看不到这条告警.
 *   落库后这会从"内存临时现象"升级为"永久数据 bug", 所以:
 *     - tip 内容 → smart_tips 表 (全局, 只写不按用户分)
 *     - 消费状态 → smart_tip_states 表 (tip_id + user_id 维度)
 *   内存 buffer 同步保留一份"最新状态"用于 WS 广播, 但 API 读路径一律走 DAO.
 *
 * 路由:
 *   GET    /api/v1/tips?unread_only=&limit=&offset=  拉历史 (PULL)
 *   POST   /api/v1/tips/:id/read                标记已读
 *   POST   /api/v1/tips/:id/act                 标记已处理 (用户点击跳转/调起 chat 后)
 *   POST   /api/v1/tips/:id/dismiss             关闭/忽略
 *   POST   /api/v1/tips/push                    内部 push 接口 (从 handlers.go NodeReportAlert 调)
 *------------------------------------------------------------------------------
 */

package api

import (
	"log/slog"
	"net/http"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/rivision/rivision_hub/hub_app/internal/storage"
)

// tipsStore 是 smart_tip 的内存 ring buffer (热缓存) + DAO (持久层).
//
// ★ P1 (2026-10-21): 新增 dao 字段. dao == nil 时降级为纯内存模式
//
//	(便于单元测试 / DB 不可用时不让整个 tips 功能挂掉).
type tipsStore struct {
	mu      sync.RWMutex
	tips    map[string]*SmartTip // id -> tip
	order   []string             // FIFO, 用于环形淘汰
	maxSize int
	logger  *slog.Logger

	// dao 持久化层 (可为 nil → 降级纯内存)
	dao *storage.SmartTipDAO

	// ★ P3-H (2026-10-16) 智能提示维度指标 (聚合到 /api/v1/debug/metrics)
	//   设计: atomic + tipsStore 自身, 不引入新结构. 无锁, 线程安全.
	pushedTotal    atomic.Int64
	readTotal      atomic.Int64
	actedTotal     atomic.Int64
	dismissedTotal atomic.Int64
	evictedTotal   atomic.Int64
}

func newTipsStore(maxSize int, logger *slog.Logger) *tipsStore {
	if logger == nil {
		logger = slog.Default()
	}
	return &tipsStore{
		tips:    make(map[string]*SmartTip),
		order:   make([]string, 0, maxSize),
		maxSize: maxSize,
		logger:  logger,
	}
}

// setDAO 注入持久化层并预热内存 buffer.
func (s *tipsStore) setDAO(dao *storage.SmartTipDAO) {
	s.mu.Lock()
	s.dao = dao
	s.mu.Unlock()
	if dao == nil {
		return
	}
	s.loadFromDAO()
}

// loadFromDAO 从 DB 预热内存 buffer (hub 重启后, 之前的 tips 还能看到).
func (s *tipsStore) loadFromDAO() {
	s.mu.RLock()
	dao := s.dao
	maxSize := s.maxSize
	s.mu.RUnlock()
	if dao == nil {
		return
	}
	// 拉取最近 maxSize 条 (不限用户 —— tip 内容是全局的)
	recs, _, err := dao.ListWithStatus("", false, maxSize, 0)
	if err != nil {
		s.logger.Warn("load smart tips from DAO failed (continuing with empty buffer)", "error", err)
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	// 倒序插入, 让 order 保持"旧 → 新"
	for i := len(recs) - 1; i >= 0; i-- {
		rec := recs[i]
		if _, exists := s.tips[rec.ID]; exists {
			continue
		}
		s.tips[rec.ID] = smartTipFromRecord(rec)
		s.order = append(s.order, rec.ID)
	}
	s.logger.Info("smart tips preloaded from DAO", "count", len(recs))
}

// smartTipFromRecord 把持久化记录还原成内存 SmartTip.
func smartTipFromRecord(rec *storage.SmartTipRecord) *SmartTip {
	return &SmartTip{
		ID:            rec.ID,
		UserID:        "", // tip 内容全局, 不绑用户
		Type:          rec.Type,
		Level:         rec.Level,
		Title:         rec.Title,
		Body:          rec.Body,
		Payload:       rec.Payload,
		Source:        rec.Source,
		Status:        "unread", // 状态在 DAO 里按 user 维度存, 内存里保持默认
		CreatedAt:     rec.CreatedAt,
		ActionURL:     rec.ActionURL,
		ActionQuery:   rec.ActionQuery,
		ActionContext: rec.ActionContext,
	}
}

// recordFromTip 把内存 SmartTip 转成持久化记录.
func recordFromTip(tip *SmartTip) *storage.SmartTipRecord {
	return &storage.SmartTipRecord{
		ID:            tip.ID,
		Type:          tip.Type,
		Level:         tip.Level,
		Title:         tip.Title,
		Body:          tip.Body,
		Payload:       tip.Payload,
		Source:        tip.Source,
		ActionURL:     tip.ActionURL,
		ActionQuery:   tip.ActionQuery,
		ActionContext: tip.ActionContext,
		CreatedAt:     tip.CreatedAt,
	}
}

// push 写入一条 tip (内部调用, 不暴露 HTTP).
func (s *tipsStore) push(tip *SmartTip) {
	s.mu.Lock()
	if _, exists := s.tips[tip.ID]; exists {
		// 去重: 同一 ID 不重复
		s.mu.Unlock()
		return
	}
	s.tips[tip.ID] = tip
	s.order = append(s.order, tip.ID)
	s.pushedTotal.Add(1)
	// 环形淘汰
	if len(s.order) > s.maxSize {
		oldID := s.order[0]
		s.order = s.order[1:]
		delete(s.tips, oldID)
		s.evictedTotal.Add(1)
	}
	dao := s.dao
	s.mu.Unlock()

	// ★ P1 (2026-10-21): 异步落盘. 不阻塞推送主链路 (告警推送是实时性敏感的).
	if dao != nil {
		go func(t *SmartTip) {
			if err := dao.Save(recordFromTip(t)); err != nil {
				s.logger.Warn("persist smart tip failed", "tip_id", t.ID, "error", err)
			}
		}(tip)
	}
}

// list 拉取 (PULL 模式).
//
// ★ P1 (2026-10-21): 走 DAO, 按 user 维度过滤 unread, 支持 offset 分页.
//
//	DAO 不可用时降级为内存实现.
func (s *tipsStore) list(userID string, unreadOnly bool, limit, offset int) []*SmartTip {
	s.mu.RLock()
	dao := s.dao
	s.mu.RUnlock()

	if dao != nil {
		recs, statuses, err := dao.ListWithStatus(userID, unreadOnly, limit, offset)
		if err == nil {
			out := make([]*SmartTip, 0, len(recs))
			for _, rec := range recs {
				tip := smartTipFromRecord(rec)
				if st, ok := statuses[rec.ID]; ok {
					tip.Status = st
				}
				out = append(out, tip)
			}
			return out
		}
		s.logger.Warn("list smart tips from DAO failed (fallback to memory)", "error", err)
	}

	// 降级: 内存实现 (状态是全局的, 仅在 DB 不可用时使用)
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]*SmartTip, 0, limit)
	skip := offset
	for i := len(s.order) - 1; i >= 0; i-- {
		id := s.order[i]
		tip := s.tips[id]
		if tip == nil {
			continue
		}
		if unreadOnly && tip.Status != "unread" {
			continue
		}
		if skip > 0 {
			skip--
			continue
		}
		out = append(out, tip)
		if len(out) >= limit {
			break
		}
	}
	return out
}

// size 返回符合筛选条件的 tip 总数.
func (s *tipsStore) size(userID string, unreadOnly bool) int {
	s.mu.RLock()
	dao := s.dao
	s.mu.RUnlock()
	if dao != nil {
		n, err := dao.Count(userID, unreadOnly)
		if err == nil {
			return n
		}
		s.logger.Warn("count smart tips from DAO failed (fallback to memory)", "error", err)
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if !unreadOnly {
		return len(s.tips)
	}
	n := 0
	for _, t := range s.tips {
		if t != nil && t.Status == "unread" {
			n++
		}
	}
	return n
}

// updateStatus 改状态 (已读/已处理/关闭).
//
// ★ P1 (2026-10-21): 状态是 **per-user** 的, 落 smart_tip_states 表.
//
//	内存里的 tip.Status 同步更新 (仅供 WS 广播参考, 不是权威来源).
func (s *tipsStore) updateStatus(id, userID, status string) bool {
	s.mu.RLock()
	dao := s.dao
	tip, ok := s.tips[id]
	s.mu.RUnlock()

	// DAO 路径: per-user 状态
	if dao != nil {
		if err := dao.SetState(id, userID, status); err != nil {
			s.logger.Warn("persist smart tip state failed", "tip_id", id, "user", userID, "error", err)
			// 落库失败不阻断内存更新 (保持 UI 响应)
		}
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if !ok {
		// 内存里没有 (可能是重启前的 tip, DAO 里有但没预热到 buffer)
		// DAO 写成功了就算成功
		return dao != nil
	}
	// ★ 2026-10-16 fix: 原代码借 CreatedAt 存 read_at, 会破坏 created_at 排序.
	//   正确做法: 维护独立的 read_at / acted_at 字段.
	prevStatus := tip.Status
	tip.Status = status
	now := time.Now().Unix()
	if status == "read" && prevStatus != "read" {
		tip.ReadAt = now
		s.readTotal.Add(1)
	} else if status == "acted" && prevStatus != "acted" {
		tip.ActedAt = now
		s.actedTotal.Add(1)
	} else if status == "dismissed" {
		tip.ReadAt = now // 关闭也算"已看到"
		s.dismissedTotal.Add(1)
	}
	return true
}

// =============================================================================
// HTTP Handlers
// =============================================================================

// TipsHandler 暴露 REST API.
type TipsHandler struct {
	store  *tipsStore
	logger *slog.Logger
}

func NewTipsHandler(logger *slog.Logger) *TipsHandler {
	return &TipsHandler{
		store:  newTipsStore(500, logger), // 内存最多 500 条
		logger: logger,
	}
}

// SetDAO 注入持久化层 (由 server.go 在 DB 初始化完成后调用).
func (h *TipsHandler) SetDAO(dao *storage.SmartTipDAO) {
	if h == nil || h.store == nil {
		return
	}
	h.store.setDAO(dao)
}

// currentUserID 从 gin context 取当前用户 ID.
//
// ★ P1 (2026-10-21): 状态是 per-user 的, 必须能区分调用者.
//
//	取不到时返回 "" —— 此时状态退化为"共享状态" (仅在 auth 未启用时发生).
func currentUserID(c *gin.Context) string {
	if v, ok := c.Get("user_id"); ok && v != nil {
		if s, ok := v.(string); ok {
			return s
		}
	}
	return ""
}

// ListTips GET /api/v1/tips?unread_only=true&limit=20
func (h *TipsHandler) ListTips(c *gin.Context) {
	unreadOnly := c.DefaultQuery("unread_only", "false") == "true"
	limitStr := c.DefaultQuery("limit", "20")
	limit, err := strconv.Atoi(limitStr)
	if err != nil || limit <= 0 {
		limit = 20
	}
	// ★ P0 FIX (2026-10-21, bug #tips-limit-100):
	//   旧限制 limit > 100 → 降级到 20, 用户截图 (1h 2264 条告警场景) 完全看不到历史.
	//   放宽上限到 500 (满足 90% 单页浏览, 更大量用分页 offset/limit).
	//   仍保留 > 500 的兜底, 防恶意大请求吃光内存.
	if limit > 500 {
		limit = 500
	}
	// ★ P0 FIX (2026-10-21): 支持 offset 分页 (前端 loadMore 用)
	offsetStr := c.DefaultQuery("offset", "0")
	offset, _ := strconv.Atoi(offsetStr)
	if offset < 0 {
		offset = 0
	}
	userID := currentUserID(c)
	tips := h.store.list(userID, unreadOnly, limit, offset)
	c.JSON(http.StatusOK, gin.H{
		"success": true,
		"tips":    tips,
		"total":   h.store.size(userID, unreadOnly),
		"offset":  offset,
		"limit":   limit,
	})
}

// MarkRead POST /api/v1/tips/:id/read
func (h *TipsHandler) MarkRead(c *gin.Context) {
	id := c.Param("id")
	if h.store.updateStatus(id, currentUserID(c), "read") {
		c.JSON(http.StatusOK, gin.H{"success": true, "status": "read"})
	} else {
		c.JSON(http.StatusNotFound, gin.H{"success": false, "error": "tip not found"})
	}
}

// MarkActed POST /api/v1/tips/:id/act
func (h *TipsHandler) MarkActed(c *gin.Context) {
	id := c.Param("id")
	if h.store.updateStatus(id, currentUserID(c), "acted") {
		c.JSON(http.StatusOK, gin.H{"success": true, "status": "acted"})
	} else {
		c.JSON(http.StatusNotFound, gin.H{"success": false, "error": "tip not found"})
	}
}

// DismissTip POST /api/v1/tips/:id/dismiss
func (h *TipsHandler) DismissTip(c *gin.Context) {
	id := c.Param("id")
	if h.store.updateStatus(id, currentUserID(c), "dismissed") {
		c.JSON(http.StatusOK, gin.H{"success": true, "status": "dismissed"})
	} else {
		c.JSON(http.StatusNotFound, gin.H{"success": false, "error": "tip not found"})
	}
}

// RegisterTipsAPI 挂载路由.
//
// ★ 2026-10-16 fix: 增加 requireAuth 参数, 让 server.go 注入 s.authM.RequireAuth().
//
//	原代码: tips.Use(nil) - 注释写"P3-B 阶段 2 加", 但 tips 是用户级数据, 必须立即加 auth.
//	安全风险: 修复前任何能访问 /api/v1/tips 的人都能读所有 tip / 标记已读 / 删除.
func RegisterTipsAPI(router *gin.RouterGroup, h *TipsHandler, requireAuth gin.HandlerFunc) {
	tips := router.Group("/tips")
	if requireAuth != nil {
		tips.Use(requireAuth)
	}
	{
		tips.GET("", h.ListTips)
		tips.POST("/:id/read", h.MarkRead)
		tips.POST("/:id/act", h.MarkActed)
		tips.POST("/:id/dismiss", h.DismissTip)
	}
}
