/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    server.go
 * @Brief     :    Provides the Hub HTTP server that wires routes, middleware and lifecycle.
 * @History   :
 *    2026-08-10 注释补全
 *------------------------------------------------------------------------------
 */

// Package api provides the HTTP API server for rivision_hub.
package api

import (
	"context"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/rivision/rivision_hub/hub_app/internal/agent"
	"github.com/rivision/rivision_hub/hub_app/internal/agent/agentmeta"
	"github.com/rivision/rivision_hub/hub_app/internal/agent/agents/goal"
	"github.com/rivision/rivision_hub/hub_app/internal/chat"
	"github.com/rivision/rivision_hub/hub_app/internal/conf"
	"github.com/rivision/rivision_hub/hub_app/internal/notify"
	"github.com/rivision/rivision_hub/hub_app/internal/safe"
	"github.com/rivision/rivision_hub/hub_app/internal/search"
	"github.com/rivision/rivision_hub/hub_app/internal/storage"
	"github.com/rivision/rivision_hub/hub_app/pkg/llm"
	"github.com/rivision/rivision_hub/hub_app/pkg/worker"
)

// initNodeGroupHandlers creates NodeGroupHandlers with SQLite persistence
func initNodeGroupHandlers(db *storage.DB) *NodeGroupHandlers {
	ngDAO := storage.NewNodeGroupDAO(db)
	handlers, err := NewNodeGroupHandlers(ngDAO)
	if err != nil {
		panic(fmt.Sprintf("failed to initialize node group handlers: %v", err))
	}
	return handlers
}

// Server is the Hub HTTP API server, bundling all handlers and the underlying http.Server.
type Server struct {
	cfg           *conf.Config
	registry      *worker.Registry
	llmMgr        llm.LLMManager
	searchEng     *search.Engine // Federated Search Engine
	db            *storage.DB
	camDAO        *storage.CameraDAO
	modelDAO      *storage.ModelDAO
	ruleDAO       *storage.RuleDAO
	alertDAO      *storage.AlertDAO
	eventDAO      *storage.EventDAO
	userDAO       *storage.UserDAO
	agentRegistry *agent.Registry // Week 8: Agent Registry
	wsHub         *WSHub
	httpSrv       *http.Server
	logger        *slog.Logger
	h             *Handlers
	camH          *CameraHandlers
	modelH        *ModelHandlers
	ruleH         *RuleHandlers
	ruleProgH     *RuleProgramHandlers
	alertH        *AlertHandlers
	eventH        *EventHandlers
	authH         *AuthHandlers
	authM         *AuthMiddleware
	agentH        *AgentHandler
	wsH           *WSHandler
	ngH           *NodeGroupHandlers
	videoH        *VideoPreviewHandlers
	behaviorH     *SearchBehaviorHandler
	absenceH      *SearchAbsenceHandler
	hybridH       *SearchHybridHandler
	vidSearch     *SearchVideoHandler
	trackH        *TrackletHandler
	prefH         *PreferenceHandler // 2026-10-14: 用户偏好
	// P0 FIX 2026-10-16: 检测数据聚合 (ReportAgent 使用)
	detectionsH *DetectionsHandler
	// 1C 批次 (2026-11-06): 关注热力图 (DSH 插件 rivision_attention_heatmap)
	heatmapH *HeatmapHandler
	// Week 8: Chat API handlers
	chatStreamH  *ChatStreamHandler
	chatSessionH *SessionAPIHandler
	agentAPIH    *AgentAPIHandler
	// P1
	auditDAO *storage.AuditDAO
	userAPIH *UserAPIHandler
	// Effect Ledger 查询 (2026-10-30): 让不可逆副作用台账可审计.
	// ★ 之前台账只写不读 —— 没有任何 API 出口, 运维无法审计.
	effectH *EffectHandlers
	// QR Login (P4: 扫码登录 + 演示模式)
	qrManager *QRLoginManager
	// P3-B (2026-10-16): 智能提示 REST API (通用信息推送, 告警是其中一个 type="alert" 输入)
	tipsH *TipsHandler
	// Phase2 (2026-10-28): 编排层 (Recipe/Task/Goal/Approval/补偿台账, 契约 §4-§6)
	orchH *OrchHandlers
	// ★ G-19: 确认票据 DAO (供定期清理任务使用).
	ticketDAO *storage.ConfirmTicketDAO
	// ★ reportDAO 报告存储 (2026-11-03).
	// 提供 /api/v1/reports 端点: 历史报告列表 + FTS5 全文检索.
	reportDAO *storage.ReportDAO
}

// NewServer constructs a Hub HTTP server, wires every handler group and
// prepares the underlying http.Server for Start/Stop.
//
// ★ P0 FIX (2026-10-10, bug #agents-not-registered):
//
//	接受外部传入的 searchEng (在 main.go 中由 registerAgents 复用),
//	不再内部创建 (避免与 Agent 注册时使用的实例不同).
//
// P1: 接受 auditDAO, 用于审计日志持久化.
// P2.1: 接受 chatSessionDAO, 用于 chat session 持久化.
func NewServer(cfg *conf.Config, registry *worker.Registry, llmMgr llm.LLMManager,
	db *storage.DB,
	camDAO *storage.CameraDAO, modelDAO *storage.ModelDAO, ruleDAO *storage.RuleDAO,
	alertDAO *storage.AlertDAO, eventDAO *storage.EventDAO, userDAO *storage.UserDAO,
	searchHistoryDAO *storage.SearchHistoryDAO, agentRegistry *agent.Registry,
	searchEng *search.Engine, auditDAO *storage.AuditDAO,
	chatSessionDAO *storage.ChatSessionDAO,
	userPrefDAO *storage.UserPreferenceDAO, // 2026-10-14: 跨设备用户偏好持久化
	// ★ G-19: 确认票据持久化 DAO (nil ⇒ 回退到进程内票据存储).
	ticketDAO *storage.ConfirmTicketDAO,
	// ★ P0 FIX (2026-10-27, bug #notify-engine-orphan): 外部注入的 WS Hub.
	//   之前 WS Hub 在本函数内部创建, 而 notify engine (需要它做 app 通道推送)
	//   必须在 registerAgents 之前就绪 ⇒ 依赖顺序倒置.
	//   现在 WS Hub 由 main 统一创建, 同时供 api 与 notify 使用.
	//   传 nil 时保持旧行为 (内部创建), 便于测试.
	sharedWSHub *WSHub,
	// ★ Phase4 (2026-10-28): 通知引擎注入 —— 编排层的"投递"通道需要它.
	//   传 nil ⇒ 编排层仍可用 (只走 SSE 通道, 不发站内通知).
	notifEngine *notify.NotificationEngine,
	logger *slog.Logger) *Server {
	gin.SetMode(gin.ReleaseMode)
	router := gin.New()
	router.Use(gin.Recovery())
	router.Use(requestLogger(logger))

	wsHub := sharedWSHub
	if wsHub == nil {
		wsHub = NewWSHub(logger)
	}
	tracker := NewNodeStatusTracker(wsHub)

	// Federated Search Engine - 构建 EngineOptions
	searchOpts := []search.EngineOption{}

	// 初始化 Location → CameraIDs 映射表
	if camDAO != nil {
		searchOpts = append(searchOpts,
			search.WithCameraDAO(camDAO),
			search.WithCameraStore(camDAO),
		)
	}

	// 初始化提示词管理器
	promptManager, err := search.NewPromptManager(search.PromptManagerConfig{
		ConfigPath:      getPromptConfigPath(cfg),
		DefaultIndustry: "security",
		HotReload:       true,
		LoadBuiltIn:     true,
		LLMClient:       llmMgr.Client(),
	})
	if err != nil {
		logger.Warn("failed to init prompt manager", "error", err)
	} else {
		searchOpts = append(searchOpts, search.WithPromptManager(promptManager))
		logger.Info("prompt manager initialized", "industries", len(promptManager.ListIndustries()))
	}

	// 创建 stats store 用于 QPS/Latency 统计
	searchStats := newSearchStatsStoreWithDAO(searchHistoryDAO)

	// 添加搜索统计回调
	searchOpts = append(searchOpts, search.StatsCallback(func(query string, latencyMs int64, resultCount int) {
		searchStats.record(query, latencyMs, resultCount)
		searchStats.recordToHistory(query, "", latencyMs, resultCount)
	}))

	// ★ P0 FIX (2026-10-10, bug #agents-not-registered):
	//   searchEng 现在由调用方 (main.go) 注入,确保 Agent 注册和
	//   HTTP handler 使用同一个实例,避免调用空指针.
	if searchEng == nil {
		searchEng = search.NewEngine(registry, llmMgr, searchOpts...)
	}

	srv := &Server{
		cfg:           cfg,
		registry:      registry,
		llmMgr:        llmMgr,
		searchEng:     searchEng,
		db:            db,
		camDAO:        camDAO,
		modelDAO:      modelDAO,
		ruleDAO:       ruleDAO,
		alertDAO:      alertDAO,
		eventDAO:      eventDAO,
		userDAO:       userDAO,
		agentRegistry: agentRegistry,
		wsHub:         wsHub,
		logger:        logger,
		auditDAO:      auditDAO,                 // P1
		ticketDAO:     ticketDAO,                // ★ G-19: 确认票据持久化 + 定期清理
		reportDAO:     storage.NewReportDAO(db), // ★ 2026-11-03: 报告持久化 + FTS5 检索
		h:             NewHandlers(cfg, registry, llmMgr, wsHub, alertDAO, camDAO, logger, searchEng, searchHistoryDAO, tracker),
		// ★ P0-FIX: camH 注入 registry, 让 GetStream 能查到归属 worker 的真实端点
		camH:      NewCameraHandlers(cfg, camDAO, registry),
		modelH:    NewModelHandlers(cfg, modelDAO, registry),
		ruleH:     NewRuleHandlers(cfg, ruleDAO),
		// ★ Worker 协议 v2 (2026-11-06): 规则程序下发/预览 handler.
		ruleProgH: NewRuleProgramHandlers(ruleDAO, registry, logger),
		alertH:    NewAlertHandlers(cfg, alertDAO, wsHub),
		eventH:    NewEventHandlers(cfg, eventDAO, wsHub),
		authH:     NewAuthHandlers(cfg, userDAO),
		agentH:    NewAgentHandler(cfg),
		wsH:       NewWSHandler(wsHub),
		ngH:       initNodeGroupHandlers(db),
		effectH:   NewEffectHandlers(db),
		videoH:    NewVideoPreviewHandlers(cfg, registry),
		behaviorH: NewSearchBehaviorHandler(cfg),
		absenceH:  NewSearchAbsenceHandler(cfg),
		hybridH:   NewSearchHybridHandler(cfg),
		vidSearch: NewSearchVideoHandler(cfg),
		trackH:    NewTrackletHandler(cfg),
		prefH:     NewPreferenceHandler(userPrefDAO), // 2026-10-14: 用户偏好
		// P0 FIX 2026-10-16: 报告用聚合端点
		detectionsH: NewDetectionsHandler(searchEng),
		// 1C 批次 (2026-11-06): 热力图端点 (复用同一个 search.Engine)
		heatmapH: NewHeatmapHandler(searchEng),
		// P3-B (2026-10-16): 智能提示 handler
		tipsH: NewTipsHandler(logger),
	}

	// ★ P1 (2026-10-21): smart_tip 持久化 (SQLite).
	//   目的: hub 重启后 tips 不再全丢; 且消费状态按 user 维度隔离
	//   (A 用户已读不影响 B 用户).
	//   dao 初始化失败时降级为纯内存 (tips 功能仍可用, 只是不持久).
	if db != nil {
		tipDAO := storage.NewSmartTipDAO(db, logger)
		if err := tipDAO.Init(); err != nil {
			logger.Warn("smart tip DAO init failed (degrading to in-memory tips)", "error", err)
		} else if srv.tipsH != nil {
			srv.tipsH.SetDAO(tipDAO)
			logger.Info("smart tip persistence enabled")
		}
	}

	// ★ 2026-11-04 (bug #episode-zone-always-empty 的上游根因修复):
	//
	//	注入空间层级 DAO (sites/zones).
	//
	//	★ 为什么必须注入:
	//	  空间语义是**一等实体**, dispatch 需要把 zone_id/zone_name/site/path
	//	  下发给 Worker ⇒ 只有 Hub 能解析出这些 ⇒ 必须在这里接上.
	//
	//	★ 为什么失败不阻断启动:
	//	  db 为 nil (极少见) 或 DAO 构造失败时, 空间能力降级,
	//	  其余功能照常.
	if db != nil && srv.camH != nil {
		srv.camH.SetSpatialDAO(storage.NewSpatialDAO(db))
		logger.Info("spatial hierarchy (sites/zones) enabled")
	}
	// ★ 2026-11-05 根因修复 (bug #camera-list-stale-in-sidebar):
	//   给 CameraHandlers 注入 wsHub ⇒ 摄像头 CRUD 后广播列表变更,
	//   所有前端实时重拉, 不再需要 F5 刷新.
	if srv.camH != nil && srv.wsHub != nil {
		srv.camH.SetWSHub(srv.wsHub)
		logger.Info("camera list change broadcast enabled")
	}
	// ★ 2026-11-04: 给 Handlers 注入空间解析器.
	//
	//	★ 为什么必须注入 (而不是只在 camH 里):
	//	  camH 用 zones 做的是"显示" (补全摄像头所属区域);
	//	  Handlers 用 zones 做的是"**解析**" —— 把用户地点词
	//	  ("门口") 映射到确定的 zone_id 集合, 让 Episode 检索走索引精确过滤.
	//	  ⇒ 没有它, 地点检索只能退化成全表 LIKE 扫描 (>30s 超时).
	//
	//	★ 为什么失败不阻断:
	//	  spatialResolver 为 nil 时, Handlers 退回纯文本 location 路径 (旧行为).
	if db != nil && srv.h != nil {
		srv.h.SetSpatialResolver(storage.NewSpatialResolver(storage.NewSpatialDAO(db), camDAO))
		logger.Info("spatial resolver enabled (location word -> zone_id set)")
	}

	// Phase2 (2026-10-28): 编排层初始化 (失败降级: 编排 API 不可用, 其他功能正常).
	//   db 是 *storage.DB (内嵌 *sql.DB, 直接传 db.DB).
	if db != nil && db.DB != nil {
		if orchH, err := NewOrchHandlersWithNotifier(db.DB, agentRegistry, notifEngine); err != nil {
			logger.Warn("orchestration init failed (orch APIs disabled)", "error", err)
		} else {
			srv.orchH = orchH
			logger.Info("orchestration enabled (recipes/tasks/goals/approvals)")
			// ★ v2.0 WP2 (审计断点 F2): 启动 Task Runner.
			//
			//	为什么必须启动: GoalCompiler 只创建 status=pending 的 Task,
			//	没有消费者 ⇒ 永远不会自动执行.
			//	"普通人说一句话就实现目标"要求 Goal→Task 这一段自动接通.
			//
			//	★ 幂等: Runner 原子抢占 pending Task, 多实例不重复执行.
			srv.orchH.StartRunner(context.Background())

			// ★ v2.0 WP3 (审计断点 B5, 2026-10-30): 注册 execute_goal Agent.
			//
			//	★ 断点 (复核确认):
			//	  编排层本身完整且在生产运行 (recipes=4, tasks=25, 17 succeeded),
			//	  Goal→Task→Runner 已接通 —— 但 **对话层零引用 orchestration**,
			//	  前端也从不调 /api/v1/goals.
			//	  ⇒ 编排层只能被人工调 REST API 驱动, 用户在对话里永远用不到.
			//	  ⇒ "说一句话就实现目标" 的最后一跳缺失.
			//
			//	★ 为什么在这里注册 (而不是 main.go):
			//	  orchH 在本函数内部构造, main.go 的 registerAgents 在 NewServer
			//	  **之前**执行 ⇒ main.go 拿不到 compiler.
			//	  共享同一个 compiler 实例 ⇒ 不会产生第二套 Store 语义.
			//
			//	★ 为什么用 Agent 而不是直接在 ChatRouter 里调:
			//	  保持"能力一律经 Agent 暴露给 LLM"的一致性,
			//	  并继承角色可见性 / 启用开关 / @mention 强制路径.
			if agentRegistry != nil {
				goalAgent := goal.NewGoalAgent(orchH.Compiler(), logger)
				agentRegistry.Register(goalAgent,
					append([]string{"通用", "目标执行"},
						agentmeta.Tags("execute_goal")...)...)
				logger.Info("goal agent registered (chat → orchestration bridge)")
			}
		}
	}

	// ★ P3-H (2026-10-16) 统一可观测性: 注入 MetricsProvider 到 handlers
	//   聚合 PreRouter + Chat + Alerts + SmartTips + Sessions 5 维度
	if srv.tipsH != nil {
		mp := NewMetricsProvider(srv.tipsH.store)
		// Alerts fn: 复用 alertDAO.GetStats() (无参, 返回 *storage.AlertStats)
		if srv.alertH != nil && srv.alertH.alertDAO != nil {
			mp.SetAlertStatsFn(func() AlertsSnapshot {
				stats, err := srv.alertH.alertDAO.GetStats()
				out := AlertsSnapshot{ByLevel: map[string]int64{}}
				if err != nil || stats == nil {
					return out
				}
				out.Total = int64(stats.Total)
				out.Open = int64(stats.Unresolved) // unresolved = open (未处理)
				out.ByLevel = make(map[string]int64, len(stats.ByLevel))
				for k, v := range stats.ByLevel {
					out.ByLevel[k] = int64(v)
				}
				// AlertStats.ByStatus 包含 "open"/"resolved" 等明细
				for k, v := range stats.ByStatus {
					switch k {
					case "acknowledged":
						out.Acknowledged = int64(v)
					case "resolved":
						out.Resolved = int64(v)
					}
				}
				return out
			})
		}
		// Sessions fn: 从 chatEngine.ListSessions 聚合 (内存快, 避免 N+1 SQL)
		if srv.chatSessionH != nil {
			mp.SetSessionStatsFn(func() SessionsSnapshot {
				allSessions := srv.chatSessionH.Engine().ListSessions("")
				out := SessionsSnapshot{Total: int64(len(allSessions))}
				today := time.Now().Truncate(24 * time.Hour).Unix()
				for _, s := range allSessions {
					if s.UpdatedAt.Unix() >= today {
						out.ActiveToday++
					}
					out.TotalMessages += int64(s.MessageCount())
				}
				if out.Total > 0 {
					out.AvgPerSession = float64(out.TotalMessages) / float64(out.Total)
				}
				return out
			})
		}
		SetSharedMetricsProvider(mp)
	}

	// P3-B (2026-10-16): 注入 tipsStore 到 h (让 NodeReportAlert 能 push)
	if srv.h != nil && srv.tipsH != nil {
		srv.h.tipsStore = srv.tipsH.store
	}

	// ★ Week 8: Initialize Chat API handlers
	if agentRegistry != nil && llmMgr != nil {
		// Wrap llmMgr to provide ExtendedLLMManager interface for Chat Router
		extLLM := llm.NewWrapper(llmMgr, logger)
		// P2.1: 注入 session DAO + audit DAO
		var sessionDAOArg chat.SessionDAO
		if chatSessionDAO != nil {
			sessionDAOArg = chatSessionDAO
		}
		var auditArg chat.AuditRecorder
		if auditDAO != nil {
			auditArg = auditDAO
		}
		// ★ 方案 B (2026-10-21): 注入位置解析器 (locations → camera_ids 展开).
		//   camDAO 为 nil 时不注入 → locations 字段被忽略, 行为与老版本一致.
		//
		// ★ P2-2 (2026-10-26): 注入告警 ID 真实性校验器.
		//   在弹确认框之前确认告警存在 —— 实测原先对不存在的 ID 照样弹确认框,
		//   用户点完确认才报错, 确认框沦为无效打扰.
		//   alertDAO 为 nil 时不注入 → 跳过校验, 行为与老版本一致.
		srv.chatStreamH = NewChatStreamHandler(cfg, agentRegistry, extLLM, logger,
			sessionDAOArg, auditArg, userDAO,
			NewLocationResolver(camDAO),
			NewAlertResolver(alertDAO))
		// ★ G-19: 注入持久化确认票据存储.
		//
		//   为什么: 进程内票据在 Hub 重启后全部丢失 ⇒ 用户点"确认"会收到
		//   "确认凭证无效"; 多副本部署时签票与消费落在不同实例 ⇒ 确认 100% 失败.
		//
		//   ticketDAO 为 nil ⇒ 不注入 ⇒ 保持进程内存储 (老行为, 便于测试).
		if srv.chatStreamH != nil && ticketDAO != nil {
			if ts := chat.NewPersistentTicketStore(
				ticketDAO, chat.DefaultConfirmTicketTTL, logger); ts != nil {
				srv.chatStreamH.Engine().WithTicketStore(ts)
				logger.Info("confirm tickets persist to sqlite (G-19)")
			}
		}
		// Initialize session handler (needs chat engine)
		if srv.chatStreamH != nil {
			srv.chatSessionH = NewSessionAPIHandler(cfg, srv.chatStreamH.Engine(), logger)
		}
		// Initialize agent API handler
		srv.agentAPIH = NewAgentAPIHandler(cfg, agentRegistry)
	}

	// P1: User CRUD (admin-only)
	if userDAO != nil {
		srv.userAPIH = NewUserAPIHandler(cfg, userDAO, auditDAO, logger)
	}

	// QR Login: 初始化 QR 登录管理器 (5min TTL)
	srv.qrManager = NewQRLoginManager(5 * time.Minute)

	// P3-FIX: alertH 注入 registry 用于 thumbnail 代理
	srv.alertH.SetRegistry(registry)

	// P0-FIX: wire circular dependency (Handlers → CameraHandlers → Registry)
	srv.h.SetCameraHandlers(srv.camH)

	// ★ 报告存储初始化 + 注入 (2026-11-03, bug #report-only-in-session-metadata).
	//
	//	Init 会创建 reports 表 + reports_fts FTS5 索引 + 同步触发器.
	//	注意: main.go 里已经初始化过一次 (reportDAO.Init()), 这里再调一次是幂等的
	//	(CREATE TABLE IF NOT EXISTS), 用于保证 Server 单独使用 (测试/嵌入式) 时也能工作.
	if srv.reportDAO != nil {
		if err := srv.reportDAO.Init(); err != nil {
			srv.logger.Error("failed to initialize report DAO", "error", err)
		} else {
			srv.h.SetReportDAO(srv.reportDAO)
		}
	}

	srv.authM = NewAuthMiddleware(srv.authH)

	srv.setupRoutes(router)
	srv.httpSrv = &http.Server{
		Addr:         fmt.Sprintf(":%d", cfg.Server.HTTPPort),
		Handler:      router,
		ReadTimeout:  time.Duration(cfg.Server.RequestTimeout) * time.Second,
		WriteTimeout: time.Duration(cfg.Server.RequestTimeout) * time.Second,
	}

	return srv
}

// handleAuditList handles GET /api/v1/audit (admin-only, requires RequireRole in setupRoutes).
// query: user_id (optional), action (optional), limit, offset
func (s *Server) handleAuditList(c *gin.Context) {
	limit := 100
	offset := 0
	if l := c.Query("limit"); l != "" {
		_, _ = fmt.Sscanf(l, "%d", &limit)
	}
	if o := c.Query("offset"); o != "" {
		_, _ = fmt.Sscanf(o, "%d", &offset)
	}

	userID := c.Query("user_id")
	action := c.Query("action")

	var entries []*storage.AuditEntry
	var err error
	switch {
	case userID != "":
		entries, err = s.auditDAO.ListByUser(userID, limit, offset)
	case action != "":
		entries, err = s.auditDAO.ListByAction(action, limit, offset)
	default:
		entries, err = s.auditDAO.ListAll(limit, offset)
	}
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{
		"entries": entries,
		"limit":   limit,
		"offset":  offset,
	})
}

// setupRoutes registers every HTTP route exposed by the Hub.
func (s *Server) setupRoutes(r *gin.Engine) {
	r.GET("/health", s.h.Health)
	r.GET("/health/live", s.h.Liveness)
	r.GET("/health/ready", s.h.Readiness)

	v1 := r.Group("/api/v1")
	v1.Use(corsMiddleware(s.cfg.Server.CORSAllowedOrigins))
	// P3-H (2026-10-16): 轻量级 HTTP 中间件 (仅统计请求计数，无 Prometheus 依赖)
	// 注: 内网部署 (Hub + Worker 同 LAN), 无需全局限流.
	//     异常客户端保护走 401/403/409 等错误码 + Worker 端 retry 退避 (P1-2).

	// Worker nodes
	nodes := v1.Group("/nodes")
	{
		nodes.GET("", s.h.NodeList)
		nodes.GET("/:id", s.h.NodeGet)
		nodes.POST("/register", s.h.NodeRegister)
		nodes.POST("/heartbeat", s.h.NodeHeartbeat)
		nodes.POST("/inferences", s.authM.RequireServiceToken(), s.h.NodeReportInference) // ← 新增: worker 上报推理结果
		nodes.POST("/alerts", s.authM.RequireServiceToken(), s.h.NodeReportAlert)         // A6 新增: worker 上报告警 (无 JWT)
		nodes.DELETE("/:id", s.h.NodeUnregister)
		nodes.GET("/:id/status", s.h.NodeStatus)
		nodes.POST("/:id/enable", s.h.NodeEnable)
		nodes.POST("/:id/disable", s.h.NodeDisable)
		nodes.POST("/:id/restart", s.h.NodeRestart)
		nodes.GET("/stats", s.h.NodeStats)
		nodes.GET("/:id/group", s.ngH.GetNodeGroup)
		// 方案 C 的"次优"实现原本是按 node 拉模型 (N+1)；
		// 现在改为后端一次性 /api/v1/models/discovered union 返回，
		// 这个节点级端点保留仅供调试/单节点视图使用 (低频)。
		nodes.GET("/:id/models", s.h.NodeModels)
	}

	// Node groups
	ng := v1.Group("/node-groups")
	{
		ng.GET("", s.ngH.List)
		ng.POST("", s.ngH.Create)
		ng.GET("/:id", s.ngH.Get)
		ng.PUT("/:id", s.ngH.Update)
		ng.DELETE("/:id", s.ngH.Delete)
		ng.POST("/:id/nodes", s.ngH.AssignNodes)
		ng.DELETE("/:id/nodes/:nodeId", s.ngH.RemoveNode)
	}

	// Streams
	//
	// ★ 读操作要求登录, 建流/停流要求管理权限:
	//   StreamDelete 会让 Hub 以自身服务身份通知 Worker 停止监控流并清除
	//   分配记录, 未授权调用者不应能触发.
	streams := v1.Group("/streams")
	{
		streams.POST("/receive", s.authM.RequireAuth(), s.authM.RequireRole("admin"), s.h.StreamReceive)
		streams.GET("/list", s.authM.RequireAuth(), s.h.StreamList)
		streams.GET("/:id", s.authM.RequireAuth(), s.h.StreamGet)
		streams.DELETE("/:id", s.authM.RequireAuth(), s.authM.RequireRole("admin"), s.h.StreamDelete)
	}

	// Cameras (SQLite backed)
	//
	// ★ 读操作要求登录, 写操作 (增删改/测试) 要求管理权限:
	//   删除摄像头会同时中断 Worker 侧监控流, 未授权调用者不应能触发.
	cameras := v1.Group("/cameras")
	{
		cameras.GET("", s.authM.RequireAuth(), s.camH.List)
		cameras.GET("/:id", s.authM.RequireAuth(), s.camH.Get)
		cameras.GET("/:id/stream", s.authM.RequireAuth(), s.camH.GetStream)
		cameras.GET("/:id/snapshot", s.authM.RequireAuth(), s.camH.GetSnapshot)

		cameras.POST("", s.authM.RequireAuth(), s.authM.RequireRole("admin"), s.camH.Create)
		cameras.PUT("/:id", s.authM.RequireAuth(), s.authM.RequireRole("admin"), s.camH.Update)
		cameras.DELETE("/:id", s.authM.RequireAuth(), s.authM.RequireRole("admin"), s.camH.Delete)
		cameras.PATCH("/:id/config", s.authM.RequireAuth(), s.authM.RequireRole("admin"), s.camH.UpdateConfig)
		cameras.POST("/:id/test", s.authM.RequireAuth(), s.authM.RequireRole("admin"), s.camH.Test)
		cameras.POST("/test-connection", s.authM.RequireAuth(), s.authM.RequireRole("admin"), s.camH.TestConnection)
	}
	v1.GET("/camera-groups", s.authM.RequireAuth(), s.camH.ListGroups)

	// go2rtc 播放鉴权 (nginx auth_request 的子请求).
	//
	// ★ 只应由 nginx 的内部 location 调用: 它来自本机 loopback, 并携带
	//   X-Original-URI / X-Go2rtc-IP 等头. 这些头客户端也能伪造, 但缺少
	//   有效播放令牌时同样会被拒; 这里再限定 loopback, 避免该接口被外部
	//   当作探测 Worker 列表的手段.
	v1.GET("/internal/go2rtc-auth", s.camH.AuthorizeGo2rtcProxy)

	// Status
	v1.POST("/status/report", s.h.StatusReport)

	// Models API
	models := v1.Group("/models")
	{
		models.GET("", s.modelH.List)
		models.GET("/all", s.modelH.ListAll)
		models.GET("/stats", s.modelH.GetStats)
		models.GET("/resource-usage", s.modelH.GetResourceUsage)
		// 方案 C — 真正的"最优"端点：一次性返回 admin + worker 视角 union。
		// 必须在 /:id 之前注册，否则 gin 会把 "discovered" 当成 model id。
		models.GET("/discovered", s.modelH.ListDiscovered)
		models.POST("", s.modelH.Create)
		models.GET("/:id", s.modelH.Get)
		models.PUT("/:id", s.modelH.Update)
		models.DELETE("/:id", s.modelH.Delete)
		models.GET("/:id/config", s.modelH.GetConfig)
		models.PUT("/:id/config", s.modelH.UpdateConfig)
		models.GET("/:id/workers", s.modelH.ListWorkers)
		models.POST("/:id/assign", s.modelH.AssignWorker)
		models.DELETE("/:id/assign/:workerId", s.modelH.UnassignWorker)
		models.POST("/:id/load", s.modelH.Load)
		models.POST("/:id/unload", s.modelH.Unload)
	}

	// Rules API
	//
	// ★ 鉴权分层 (P1):
	//   - 读: 登录即可 (前端规则面板需要)
	//   - 写: 管理员 (规则决定告警行为, 误改代价高)
	//   - /rules/sync/:worker_id: Worker 定时轮询, 用服务身份而不是用户会话
	rules := v1.Group("/rules")
	{
		rules.GET("", s.authM.RequireAuth(), s.ruleH.List)
		rules.GET("/all", s.authM.RequireAuth(), s.ruleH.ListAll)
		rules.GET("/stats", s.authM.RequireAuth(), s.ruleH.GetGlobalStats)
		rules.POST("/dry-run", s.authM.RequireAuth(), s.ruleH.DryRun)
		rules.POST("", s.authM.RequireAuth(), s.authM.RequireRole("admin"), s.ruleH.Create)
		rules.GET("/:id", s.authM.RequireAuth(), s.ruleH.Get)
		rules.PUT("/:id", s.authM.RequireAuth(), s.authM.RequireRole("admin"), s.ruleH.Update)
		rules.DELETE("/:id", s.authM.RequireAuth(), s.authM.RequireRole("admin"), s.ruleH.Delete)
		rules.POST("/:id/enable", s.authM.RequireAuth(), s.authM.RequireRole("admin"), s.ruleH.Enable)
		rules.POST("/:id/disable", s.authM.RequireAuth(), s.authM.RequireRole("admin"), s.ruleH.Disable)
		rules.POST("/:id/test", s.authM.RequireAuth(), s.ruleH.Test)
		rules.GET("/:id/stats", s.authM.RequireAuth(), s.ruleH.GetStats)
		rules.GET("/sync/:worker_id", s.authM.RequireServiceToken(), s.ruleH.SyncForWorker) // P2-3: 增量同步 (since_ts 参数)
		rules.POST("/dsl-test", s.authM.RequireAuth(), s.ruleH.DSLTest)                     // Layer 2 方案 C: CEL DSL 编译/测试
	}

	// ★ Worker 协议 v2 (2026-11-06): 规则程序下发与预览.
	//
	//   /rules/assign        下发控制面编译好的规则程序到边缘
	//   /rules/eval          让边缘求值 (预览用同一解释器 ⇒ 预览可信)
	//   /rules/programs      列出 Hub 侧存档的程序
	//   /rules/programs/:id  取单条程序
	//   /rules/programs/status 各边缘持有的程序数 (下发落地的确认)
	//
	//   ★ 路由顺序: /programs/status 与 /programs 必须**先于** /programs/:rule_id,
	//     否则 "status" 会被当作 rule_id.
	rulePrograms := v1.Group("/rules")
	{
		rulePrograms.POST("/assign", s.ruleProgH.Assign)
		rulePrograms.POST("/eval", s.ruleProgH.Eval)
		rulePrograms.GET("/programs/status", s.ruleProgH.Status)
		rulePrograms.GET("/programs", s.ruleProgH.List)
		rulePrograms.GET("/programs/:rule_id", s.ruleProgH.Get)
	}

	// Search - Federated (real Engine + fan-out to workers)
	search := v1.Group("/search")
	{
		// F Fix: 路由去重 - 统一 FederatedSearchRequest 请求格式
		// /search/smart 和 /search/query 都是联邦搜索入口，行为一致：
		// - /search/smart: 前端调用入口（标准响应格式）
		// - /search/query: 兼容旧版入口（带 query_id 字段，向后兼容）
		search.POST("/smart", s.searchEng.SearchSmart)
		search.POST("/query", s.h.SearchQuery)
		search.POST("/text", s.searchEng.SearchText)
		search.POST("/image", s.searchEng.SearchImage)
		search.POST("/hybrid", s.searchEng.SearchHybrid)
		// 其他端点
		search.POST("/rag", s.h.SearchRAG)
		search.POST("/parse", s.h.SearchParse)
		search.GET("/stats", s.h.SearchStats)
		search.GET("/history", s.h.SearchHistory)
		// 视频相关 (MVP 不实现, 保留 stub)
		search.POST("/video", s.vidSearch.Search)
		search.POST("/behavior", s.behaviorH.Search)
		search.POST("/absence", s.absenceH.Search)
		search.GET("/video-preview/:id", s.videoH.GetVideoPreview)
		search.POST("/video-preview/:id", s.videoH.PostVideoPreview)
		search.GET("/tracklet/:id", s.trackH.Get)
		search.POST("/tracklet/batch", s.trackH.Batch)
		// 测试数据种子 (开发/演示用)
		search.POST("/seed", s.h.SeedTestData)
	}

	// ★ 历史报告 (2026-11-03, bug #report-only-in-session-metadata).
	//
	//	报告落 reports 表后, 提供查询与全文检索入口.
	//	这让"视频→知识→对话→价值"链路里的"知识"不再只存在于 session metadata.
	//
	// ★ 必须鉴权: 报告含会话关联信息、摄像头与业务分析数据. 处理器内部
	//   还会按归属过滤 (reportScopeOf), 两层防护.
	reports := v1.Group("/reports", s.authM.RequireAuth())
	{
		reports.GET("", s.h.ListReports)
		reports.GET("/search", s.h.SearchReports)
		reports.GET("/:id", s.h.GetReport)
	}

	// LLM Chat (OpenAI compatible)
	v1.POST("/chat/completions", s.h.ChatCompletions)
	r.GET("/v1/models", s.h.Models)
	v1.GET("/llm/status", s.h.LLMStatus)

	// WebSocket
	// WebSocket
	//
	// ★ 鉴权 (P1):
	//   - /ws/events: 必须登录. 浏览器 WebSocket 无法设置请求头,
	//     因此允许 ?token= (仅此路由, 见 RequireAuthWS).
	//   - /ws/stats, /ws/broadcast: 后者仅管理员 (可伪造实时面板事件).
	//   - /ws/worker: Worker 连接入口, 用服务身份鉴权.
	ws := v1.Group("/ws")
	{
		ws.GET("/events", s.authM.RequireAuthWS(), s.wsH.HandleEvents)
		ws.GET("/stats", s.authM.RequireAuth(), s.wsH.GetStats)
		ws.POST("/broadcast", s.authM.RequireAuth(), s.authM.RequireRole("admin"), s.wsH.Broadcast)
	}
	r.GET("/ws/events", s.authM.RequireAuthWS(), s.wsH.HandleEvents)
	r.GET("/ws/worker", s.authM.RequireServiceToken(), s.wsH.HandleWorker)

	// OWL (GB28181/ONVIF) - delegated to gbs server
	owl := v1.Group("/owl")
	{
		owl.GET("/server-info", s.h.OwlServerInfo)
		owl.GET("/capabilities", s.h.OwlCapabilities)
		owl.GET("/health", s.h.OwlHealth)
		owl.GET("/devices", s.h.OwlListDevices)
		owl.POST("/devices", s.h.OwlCreateDevice)
		owl.GET("/devices/:id", s.h.OwlGetDevice)
		owl.DELETE("/devices/:id", s.h.OwlDeleteDevice)
		owl.POST("/devices/:id/catalog", s.h.OwlGetDeviceCatalog)

		owl.GET("/channels", s.h.OwlListChannels)
		owl.GET("/channels/:id", s.h.OwlGetChannel)
		owl.POST("/channels/:id/import", s.h.OwlImportChannel)
		owl.POST("/import-batch", s.h.OwlImportBatch)

		owl.POST("/discover", s.h.OwlDiscover)
		owl.POST("/channels/:id/play", s.h.OwlPlayChannel)
		owl.POST("/channels/:id/play-remote", s.h.OwlPlayRemote)
		owl.POST("/channels/:id/stop", s.h.OwlStopChannel)
		owl.POST("/channels/:id/snapshot", s.h.OwlSnapshot)
		owl.GET("/channels/:id/snapshot-url", s.h.OwlSnapshotURL)
		owl.POST("/channels/:id/ptz", s.h.OwlPTZ)
		owl.POST("/channels/:id/ptz/stop", s.h.OwlPTZStop)
	}

	// Auth API (no authentication required for login)
	auth := v1.Group("/auth")
	{
		auth.POST("/login", s.authH.Login)
		// ★ Refresh 依赖 subjectOf(c) 取当前用户, 因此必须经过认证中间件:
		//   否则即使携带合法 Bearer 令牌, user_id 也不会被写入上下文,
		//   刷新请求必定返回 401.
		auth.POST("/refresh", s.authM.RequireAuth(), s.authH.Refresh)
		auth.GET("/roles", s.authH.GetRoles)
		auth.GET("/me", s.authM.RequireAuth(), s.authH.Me)
		auth.POST("/logout", s.authM.RequireAuth(), s.authH.Logout)
		auth.POST("/change-password", s.authM.RequireAuth(), s.authH.ChangePassword)
		auth.POST("/tokens", s.authM.RequireAuth(), s.authH.CreateToken)
		// ★ 扫码登录 + 演示模式
		auth.POST("/qr/new", s.handleQRNew)
		auth.GET("/qr/:id", s.handleQRStatus)
		auth.POST("/qr/:id/scanned", s.handleQRScanned)
		auth.POST("/qr/:id/confirm", s.authM.RequireAuth(), s.handleQRConfirm)
		auth.POST("/demo", s.handleDemoLogin)
	}

	// 2026-10-14: 用户偏好 (跨设备持久化, 替代 localStorage)
	//   GET    /api/v1/preferences              → 列出所有
	//   GET    /api/v1/preferences/:key         → 单个
	//   PUT    /api/v1/preferences/:key         → 写单个
	//   DELETE /api/v1/preferences/:key         → 删单个
	prefs := v1.Group("/preferences")
	prefs.Use(s.authM.RequireAuth())
	{
		prefs.GET("", s.prefH.List)
		prefs.GET("/:key", s.prefH.Get)
		prefs.PUT("/:key", s.prefH.Set)
		prefs.DELETE("/:key", s.prefH.Delete)
	}

	r.POST("/auth/login", s.authH.Login)

	// Alerts API
	alerts := v1.Group("/alerts")
	alerts.Use(s.authM.RequireAuth())
	{
		alerts.GET("", s.alertH.List)
		alerts.GET("/stats", s.alertH.GetStats)
		alerts.GET("/trend", s.alertH.GetTrend)
		alerts.POST("", s.alertH.Create)
		alerts.GET("/:id", s.alertH.Get)
		alerts.PUT("/:id/ack", s.alertH.Acknowledge)
		alerts.PUT("/:id/resolve", s.alertH.Resolve)
		alerts.DELETE("/:id", s.alertH.Delete)
		alerts.POST("/batch/ack", s.alertH.BatchAcknowledge)
		alerts.GET("/:id/video", s.alertH.GetVideo)
	}
	// P3-FIX: thumbnail 代理 - worker 本地路径 → Hub 拉取 → 浏览器
	// 注意: 必须放在 alerts auth group 之外, 因为浏览器 <img> 标签无法附加
	// Authorization header, 走 RequireAuth 会导致 img 加载 401 而静默失败
	// (AlertsView 的 @error 处理器会隐藏图片, 用户看到空白方块).
	// thumbnail 是只读图片代理, 路径含不可枚举的 UUID, 暴露风险可接受.
	v1.GET("/alerts/:id/thumbnail", s.alertH.GetThumbnail)

	// P0 FIX (2026-09-04, bug #search-no-thumbnails):
	//   搜索结果 alarm 缩略图也是 worker 本地路径, 同样需要 Hub 代理.
	//   URL: /api/v1/search/thumbnail/:camera_id/:detection_id
	//   浏览器 <img> 标签无法附加 Authorization header, 必须放在 auth group 之外.
	v1.GET("/search/thumbnail/:camera_id/:detection_id", s.videoH.GetThumbnail)

	// ★ P0 FIX (2026-10-16, bug #report-empty):
	//   新增独立路径 /api/v1/detections/aggregate, ReportAgent 用它生成报告.
	//   不放在 /search 下是因为这是"统计聚合"而非"搜索分页",
	//   且不需要 auth (内部 agent 调用, Worker 端已做权限).
	//   复用 Engine.Aggregate, 串行打所有 worker.
	//   90s 超时, 24h 400 万行 ~80-150s, 给 90s 兜底.
	v1.POST("/detections/aggregate", s.detectionsH.Aggregate)

	// ★ 1C 批次 (2026-11-06): 关注热力图端点.
	//
	//   热力图原先只能经 `POST /api/v1/agents/customer_insight/invoke` 拿到,
	//   而 customer_insight 在生产配置里是 enabled=false (零售库无数据,
	//   Agent 会编造客户画像). 热力图本身走的是真实 bbox 与真实按小时聚合,
	//   与零售库无关 ⇒ 提升为 Hub 的独立只读端点.
	//
	//   放在 auth group 之外还是之内? —— **之内**: 它按 camera_id 聚合检测数据,
	//   与 /api/v1/events (需鉴权) 是同一类数据. 放在之外会成为一个未鉴权的
	//   摄像头数据出口.
	//
	//   注意: 它**不**放在 /detections/aggregate 那个 group 里 —— 那个 group
	//   被刻意放在 auth 之外 (内部 agent 调用). 热力图是对外的读接口, 鉴权相反.
	heatmap := v1.Group("/heatmap")
	heatmap.Use(s.authM.RequireAuth())
	{
		heatmap.GET("/:camera_id", s.heatmapH.Heatmap)
	}

	// Events API
	events := v1.Group("/events")
	events.Use(s.authM.RequireAuth())
	{
		events.GET("", s.eventH.List)
		events.POST("", s.eventH.Create)
		events.GET("/:id", s.eventH.Get)
	}

	// Worker events (internal, no auth)
	v1.POST("/worker-events", s.eventH.WorkerEvent)

	// ★ FIX: 补齐 /api/v1/system/health 与 /api/v1/system/version
	// 前端 paths.ts 期望 SYSTEM_PATHS.health = '/api/v1/system/health'，
	// 此前 server.go 仅在根路径注册 /health、/health/live、/health/ready，
	// 导致 HomeView / LiveView 触发 404。这里在 v1 命名空间下补齐。
	system := v1.Group("/system")
	{
		system.GET("/health", s.h.SystemHealth)
		system.GET("/version", s.h.SystemVersion)
	}

	// ★ P3-H (2026-10-16): Debug 监控端点
	//   /debug/metrics            = 5 维度聚合 (PreRouter+Chat+Alerts+SmartTips+Sessions)
	//   /debug/pre_router_metrics = PreRouter 维度专属 (单维度, 全 atomic, < 1ms)
	// 当前不加权限校验, 生产暴露时应放 admin middleware 之后
	debug := v1.Group("/debug")
	{
		debug.GET("/metrics", s.h.DebugMetrics)
		debug.GET("/pre_router_metrics", s.h.DebugPreRouterMetrics)
		// ★ 2026-11-06: 路由自省端点 —— 报告 gin 自己的路由表.
		//
		//   为什么不从源码里解析路由清单:
		//   路由分散在多个文件注册 (server.go / tips_api.go / pilot_api.go),
		//   有的注册带中间件参数, 有的注册被注释掉, 有的整组是条件注册的.
		//   正则解析源码得到的清单是一份**猜测** —— 实测它比真实路由表
		//   少 16 条, 同时又多报了 2 条根本不存在的路由.
		//
		//   gin's Engine.Routes() 就是路由表本身, 报告它没有维护成本, 也不会漂移.
		//   Path A 用这个清单作为 REST 契约快照的输入.
		//
		//   注意: 不能直接序列化 gin.RouteInfo —— 它带一个 HandlerFunc 字段
		//   (函数指针), encoding/json 遇到它会报错, 整个响应就成空的.
		//   所以这里用一个自己的结构体, 只带 Method/Path/Handler.
		debug.GET("/routes", func(c *gin.Context) {
			type routeInfo struct {
				Method  string `json:"method"`
				Path    string `json:"path"`
				Handler string `json:"handler"`
			}
			registered := r.Routes()
			inventory := make([]routeInfo, 0, len(registered))
			for _, route := range registered {
				inventory = append(inventory, routeInfo{
					Method:  route.Method,
					Path:    route.Path,
					Handler: route.Handler,
				})
			}
			c.JSON(http.StatusOK, inventory)
		})
	}

	// Agent API (SSE streaming chat) — P0: requires auth
	agent := v1.Group("/agent")
	agent.Use(s.authM.RequireAuth())
	{
		agent.POST("/chat", s.agentH.HandleAgentChat)
		agent.POST("/stream", s.agentH.HandleAgentStream)
	}
	v1.GET("/mcp/tools", s.agentH.HandleMCPTools)

	// ★ Week 8: New Chat API routes (replaces legacy agent endpoints)
	// New Chat endpoint - main entry point for Chat-first architecture
	// P0: requires auth
	if s.chatStreamH != nil {
		chatGroup := v1.Group("/chat")
		chatGroup.Use(s.authM.RequireAuth())
		{
			chatGroup.POST("", s.chatStreamH.HandleChat)
			chatGroup.POST("/sync", s.chatStreamH.HandleChat)
			// ★ P0 (2026-11-10, bug #stop-button-ineffective):
			//   定向取消进行中的请求 —— 用户点"停止"时调用.
			//   前端 AbortController 依赖 TCP 断开, 本端点提供不依赖 TCP 的兜底.
			chatGroup.POST("/cancel", s.chatStreamH.HandleCancel)
			// Action API: video export + retry
			chatGroup.POST("/export", s.chatStreamH.HandleExportClip)
			chatGroup.GET("/export/:id", s.chatStreamH.ServeExportedFile)
			chatGroup.POST("/retry", s.chatStreamH.HandleRetryLoad)
			// Multimodal upload (image/video)
			chatGroup.POST("/upload", s.chatStreamH.HandleUpload)
			chatGroup.GET("/uploads/:filename", s.chatStreamH.HandleUploadServe)
		}
	}

	// Agent API (new) - list agents, get details, direct invoke
	// P0: requires auth
	if s.agentAPIH != nil {
		agents := v1.Group("/agents")
		agents.Use(s.authM.RequireAuth())
		{
			agents.GET("", s.agentAPIH.ListAgents)
			agents.GET("/stats", s.agentAPIH.GetStats)
			agents.GET("/tools", s.agentAPIH.GetTools)
			agents.GET("/:name", s.agentAPIH.GetAgent)
			agents.POST("/:name/enable", s.agentAPIH.EnableAgent)
			agents.POST("/:name/disable", s.agentAPIH.DisableAgent)
			agents.POST("/:name/invoke", s.chatStreamH.HandleDirectInvoke)
		}
	}

	// Session API - CRUD for chat sessions
	// P0: requires auth
	if s.chatSessionH != nil {
		sessions := v1.Group("/sessions")
		sessions.Use(s.authM.RequireAuth())
		{
			sessions.GET("", s.chatSessionH.ListSessions)
			sessions.GET("/:id", s.chatSessionH.GetSession)
			sessions.PATCH("/:id", s.chatSessionH.UpdateSession)
			sessions.DELETE("/:id", s.chatSessionH.DeleteSession)
			sessions.GET("/:id/messages", s.chatSessionH.GetSessionMessages)
			sessions.GET("/:id/stats", s.chatSessionH.GetSessionStats)
			sessions.POST("/:id/clear", s.chatSessionH.ClearSession)
		}
	}

	// P1: User CRUD (admin-only)
	if s.userAPIH != nil {
		users := v1.Group("/users")
		users.Use(s.authM.RequireAuth())
		{
			users.GET("", s.userAPIH.ListUsers)
			users.POST("", s.userAPIH.CreateUser)
			users.GET("/:id", s.userAPIH.GetUser)
			users.PUT("/:id", s.userAPIH.UpdateUser)
			users.DELETE("/:id", s.userAPIH.DeleteUser)
			users.POST("/:id/reset-password", s.userAPIH.ResetPassword)
		}
		// Audit log (admin-only)
		if s.auditDAO != nil {
			audit := v1.Group("/audit")
			audit.Use(s.authM.RequireAuth(), s.authM.RequireRole("admin"))
			{
				audit.GET("", s.handleAuditList)
			}
		}

		// Effect Ledger (admin-only, 2026-10-30).
		//
		// ★ 为什么需要:
		//   台账的写入侧一直完整 (Claim/MarkDone/MarkFailed), 但**零读取出口** ⇒
		//   "高危操作全程留痕" 在审计侧落空 —— 无法回答
		//   "到底执行了哪些不可逆动作? 哪些失败? 谁执行的?".
		//
		// ★ 为什么 admin-only:
		//   不可逆动作的台账含 args_snapshot (参数快照) 与执行者身份 ⇒ 敏感.
		if s.effectH != nil {
			effects := v1.Group("/effects")
			effects.Use(s.authM.RequireAuth(), s.authM.RequireRole("admin"))
			{
				effects.GET("", s.effectH.List)
			}
		}
	}

	// Phase2 (2026-10-28): 编排层 API (Recipe/Task/Approval/补偿台账, 契约 §4-§6).
	//   需要 auth; 创建/决策等写操作由 handler 内部记录 user.
	if s.orchH != nil {
		orch := v1.Group("/orch")
		orch.Use(s.authM.RequireAuth())
		{
			orch.POST("/recipes/validate", s.orchH.handleRecipeValidate)
			orch.POST("/recipes", s.orchH.handleRecipeCreate)
			orch.GET("/recipes", s.orchH.handleRecipeList)
			orch.GET("/recipes/:id", s.orchH.handleRecipeGet)
			orch.POST("/recipes/:id/publish", s.orchH.handleRecipePublish)
			orch.POST("/tasks", s.orchH.handleTaskCreate)
			orch.GET("/tasks", s.orchH.handleTaskList)
			orch.GET("/tasks/:id", s.orchH.handleTaskGet)
			orch.POST("/tasks/:id/cancel", s.orchH.handleTaskCancel)
			orch.POST("/tasks/:id/resume", s.orchH.handleTaskResume)
			orch.GET("/tasks/:id/compensations", s.orchH.handleCompList)
			orch.GET("/tasks/:id/stream", s.orchH.handleTaskStream)
			// ★ Phase4 (契约 §6.5): 投递记录 + 手动投递.
			orch.GET("/tasks/:id/deliveries", s.orchH.handleDeliveryList)
			orch.POST("/tasks/:id/deliver", s.orchH.handleTaskDeliver)
			orch.GET("/approvals", s.orchH.handleApprovalList)
			orch.POST("/approvals/:id/decide", s.orchH.handleApprovalDecide)
			// ★ Phase3 (契约 §6.4): GoalCompiler 端点 (orch 兼容路径).
			orch.POST("/goals", s.orchH.handleGoalCompile)
			orch.POST("/goals/preview", s.orchH.handleGoalPreview)
			orch.GET("/goals/:id", s.orchH.handleGoalGet)
			orch.POST("/goals/:id/choose", s.orchH.handleGoalChoose)
			orch.POST("/goals/:id/supply", s.orchH.handleGoalSupply)
		}
		// ★ Phase3 (契约 §6.4 冻结路径): 顶级 /api/v1/goals (+tasks/recipes 别名由网关做, 这里直挂).
		//
		//	★ 2026-10-28 安全修复 (审计 G-18): 顶级路径此前**未挂 RequireAuth**,
		//	导致未认证调用方可编译 Goal 并自动创建 Task (UserID 为空).
		//	契约 §6.4 的"网关负责鉴权"只是部署假设, 不能替代代码级鉴权 ——
		//	网关未部署/被绕过时该假设不成立, 属于可达的未授权写入.
		//	现在与 /orch 组保持一致: 强制鉴权.
		if s.orchH != nil {
			// 路由级中间件: 保持精确路径 (无尾斜杠重定向), 同时强制鉴权.
			requireAuth := s.authM.RequireAuth()
			v1.POST("/goals", requireAuth, s.orchH.handleGoalCompile)
			v1.POST("/goals/preview", requireAuth, s.orchH.handleGoalPreview)
			v1.GET("/goals/:id", requireAuth, s.orchH.handleGoalGet)
			v1.POST("/goals/:id/choose", requireAuth, s.orchH.handleGoalChoose)
			v1.POST("/goals/:id/supply", requireAuth, s.orchH.handleGoalSupply)
			// ★ Phase4 (契约 §7.3): Task 进度 SSE 流.
			//
			//	鉴权: 用 RequireAuthSSE 而不是 RequireAuth ——
			//	浏览器原生 EventSource 无法设置 Authorization 头,
			//	故该中间件额外接受 ?token= 查询参数 (仅此路由).
			//	★ 2026-10-28: 该路由此前**完全没有鉴权**, 且 Task 进度可被任意
			//	未认证方订阅 ⇒ 修复为强制鉴权 + 任务归属校验.
			v1.GET("/tasks/:id/stream", s.authM.RequireAuthSSE(), s.orchH.handleTaskStream)
		}
	}

	// Notification API (placeholder for Week 8)
	// v1.POST("/notifications", s.notifyH.TriggerPush)
	// v1.GET("/notifications", s.notifyH.GetNotifications)

	// P3-B (2026-10-16): 智能提示 (Smart Tip) REST API
	// 客观依据: smart_tip 是通用信息推送, 告警是其中一个 type="alert" 输入.
	//   PULL 模式让不在线期间的累积 tips 能被前端拉取 (不依赖 WS 长连接).
	//   ★ 2026-10-16 fix: 加 s.authM.RequireAuth() (用户级数据必须鉴权).
	if s.tipsH != nil {
		RegisterTipsAPI(v1, s.tipsH, s.authM.RequireAuth())
	}
}

// Start binds the HTTP listener and then serves it in a goroutine.
//
// ★ P1: 绑定必须同步完成. 之前直接 go ListenAndServe(), 端口被占用或地址无效
// 时错误只落在后台协程的日志里, Start 仍返回 nil, cmd/hub 于是跳过启动失败
// 分支继续等停止信号 —— systemd 显示服务在跑, 而 API 根本没监听.
func (s *Server) Start(ctx context.Context) error {
	s.logger.Info("starting HTTP API server", "addr", s.httpSrv.Addr)
	ln, err := net.Listen("tcp", s.httpSrv.Addr)
	if err != nil {
		s.logger.Error("HTTP listen failed", "addr", s.httpSrv.Addr, "error", err)
		return err
	}
	// ★ panic 护栏 (2026-10-30): 后台 goroutine 的 panic 会终止整个进程.
	safe.Go(safe.Options{Logger: s.logger, Name: "http.listen"}, func() {
		if err := s.httpSrv.Serve(ln); err != nil && err != http.ErrServerClosed {
			s.logger.Error("HTTP server error", "error", err)
		}
	})
	// ★ P1 (2026-10-21): smart_tip 定期清理 (防止表无限增长).
	//   保留 7 天 —— 告警类 tip 一周内基本都被消费完, 再留着没意义.
	//   清理失败只记 warn, 不影响主进程.
	s.startSmartTipJanitor(ctx)
	// ★ G-19: 确认票据定期清理 (票据 TTL 仅 5 分钟, 但落库后需防表膨胀).
	s.startConfirmTicketJanitor(ctx, s.ticketDAO)
	return nil
}

// smartTipRetention 智能提示保留时长 (7 天).
const smartTipRetention = 7 * 24 * time.Hour

// smartTipJanitorInterval 清理任务执行间隔 (6 小时).
const smartTipJanitorInterval = 6 * time.Hour

// startSmartTipJanitor 启动 smart_tip 定期清理后台任务.
//
// 关闭时机: ctx 取消 (Server.Start 的 ctx) 或进程退出.
// 频率选择: 6 小时 —— 告警量级下清理开销可忽略, 又不至于让表膨胀到影响查询.
func (s *Server) startSmartTipJanitor(ctx context.Context) {
	if s.tipsH == nil || s.tipsH.store == nil {
		return
	}
	dao := s.tipsH.store.dao
	if dao == nil {
		return // 纯内存模式, 无需清理
	}
	// ★ panic 护栏 (2026-10-30): 清理任务 panic 不应终止 Hub.
	safe.Go(safe.Options{Logger: s.logger, Name: "smarttip.janitor"}, func() {
		ticker := time.NewTicker(smartTipJanitorInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				s.logger.Info("smart tip janitor stopped")
				return
			case <-ticker.C:
				cutoff := time.Now().Add(-smartTipRetention).Unix()
				deleted, err := dao.DeleteOlderThan(cutoff)
				if err != nil {
					s.logger.Warn("smart tip cleanup failed", "error", err)
					continue
				}
				if deleted > 0 {
					s.logger.Info("smart tips cleaned up", "deleted", deleted, "retention", smartTipRetention)
				}
			}
		}
	})
}

// Stop gracefully shuts down the HTTP server.
func (s *Server) Stop(ctx context.Context) error {
	s.logger.Info("stopping HTTP API server")
	return s.httpSrv.Shutdown(ctx)
}

// confirmTicketGCInterval 票据清理周期 (1 小时).
//
// ★ 为什么单独一个周期而不是复用 smarttip 的 6 小时:
//
//	票据 TTL 只有 5 分钟 ⇒ 过期的票据几乎立即就无用了.
//	1 小时一次足以防止表膨胀, 开销也可忽略 (DELETE ... WHERE expires_at < ?).
const confirmTicketGCInterval = time.Hour

// startConfirmTicketJanitor 启动确认票据的定期清理任务.
//
// ★ G-19: 票据落库后必须有清理, 否则表会随签发次数无限增长.
//
// ★ 为什么不用"惰性清理" (内存版那样):
//
//	内存版在 Issue 时顺带扫一遍 map —— O(n) 遍历, n 是内存票据数, 很小.
//	落库后每次签发都全表扫描会拖慢热路径 ⇒ 改为独立的定时任务.
//
// ★ 为什么复用 ticketDAO 而不另开 DAO:
//
//	GC 只是一条 DELETE, 没有额外状态.
func (s *Server) startConfirmTicketJanitor(ctx context.Context, dao *storage.ConfirmTicketDAO) {
	if dao == nil {
		return
	}
	// ★ panic 护栏 (2026-10-30): 后台任务 panic 不应终止 Hub.
	safe.Go(safe.Options{Logger: s.logger, Name: "ticket.janitor"}, func() {
		ticker := time.NewTicker(confirmTicketGCInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				s.logger.Info("confirm ticket janitor stopped")
				return
			case <-ticker.C:
				deleted, err := dao.GC(ctx, time.Now())
				if err != nil {
					s.logger.Warn("confirm ticket cleanup failed", "error", err)
					continue
				}
				if deleted > 0 {
					s.logger.Info("confirm tickets cleaned up", "deleted", deleted)
				}
			}
		}
	})
}

// requestLogger returns a Gin middleware that assigns/propagates a request ID
// and emits one structured access log per request.
func requestLogger(logger *slog.Logger) gin.HandlerFunc {
	return func(c *gin.Context) {
		start := time.Now()
		path := c.Request.URL.Path

		// 优先使用客户端传入的 X-Request-ID，否则生成新的
		reqID := c.GetHeader("X-Request-ID")
		if reqID == "" {
			reqID = uuid.New().String()
		}
		c.Set("request_id", reqID)
		c.Header("X-Request-ID", reqID)

		c.Next()
		logger.Info("request",
			"method", c.Request.Method,
			"path", path,
			"status", c.Writer.Status(),
			"latency", time.Since(start),
			"client_ip", c.ClientIP(),
			"request_id", reqID,
		)
	}
}

// corsMiddleware validates the request Origin against the whitelist and sets
// the appropriate CORS response headers when allowed.
//
// Security policy: default strict mode only allows origins present in the
// whitelist; the previous reflection behaviour is removed.
//
// Origin resolution priority (high to low):
//  1. cfg.Server.CORSAllowedOrigins (already injected by conf.Load()):
//     - ["*"]: permissive mode (legacy compatibility)
//     - []:    no cross-origin requests are allowed
//     - other: strict whitelist
func corsMiddleware(allowedOrigins []string) gin.HandlerFunc {
	permissive := len(allowedOrigins) == 1 && allowedOrigins[0] == "*"

	// 把白名单放到 map O(1) 查询
	allowedSet := make(map[string]struct{}, len(allowedOrigins))
	for _, o := range allowedOrigins {
		allowedSet[o] = struct{}{}
	}

	return func(c *gin.Context) {
		origin := c.Request.Header.Get("Origin")

		// 非跨域请求 (无 Origin 头): 不需要 CORS 头, 直接放行
		if origin == "" {
			if c.Request.Method == http.MethodOptions {
				c.AbortWithStatus(http.StatusNoContent)
				return
			}
			c.Next()
			return
		}

		// 校验 origin
		allowed := permissive
		if !allowed {
			_, allowed = allowedSet[origin]
		}

		if !allowed {
			// 不在白名单: 不返回 CORS 头, 浏览器会拒绝
			if c.Request.Method == http.MethodOptions {
				c.AbortWithStatus(http.StatusForbidden)
				return
			}
			c.Next()
			return
		}

		if permissive {
			c.Header("Access-Control-Allow-Origin", "*")
		} else {
			c.Header("Access-Control-Allow-Origin", origin)
			c.Header("Vary", "Origin")
		}
		c.Header("Access-Control-Allow-Methods", "GET, POST, PUT, DELETE, OPTIONS, PATCH")
		c.Header("Access-Control-Allow-Headers", "Content-Type, Authorization")
		c.Header("Access-Control-Max-Age", "86400")

		if c.Request.Method == http.MethodOptions {
			c.AbortWithStatus(http.StatusNoContent)
			return
		}
		c.Next()
	}
}

// getPromptConfigPath returns the prompts configuration directory.
//
// Resolution order:
//  1. cfg.PromptConfigPath (if set, currently commented out)
//  2. <executable-dir>/config/prompts when it exists
//  3. <working-dir>/config/prompts when it exists
//  4. The default "config/prompts" path.
func getPromptConfigPath(cfg *conf.Config) string {
	// 1. 优先使用配置文件中的路径
	// if cfg.PromptConfigPath != "" {
	//     return cfg.PromptConfigPath
	// }

	// 2. 查找可执行文件同级的配置
	execPath, err := os.Executable()
	if err == nil {
		execDir := filepath.Dir(execPath)
		configPath := filepath.Join(execDir, "config", "prompts")
		if _, err := os.Stat(configPath); err == nil {
			return configPath
		}
	}

	// 3. 查找工作目录下的配置
	workDir, _ := os.Getwd()
	configPath := filepath.Join(workDir, "config", "prompts")
	if _, err := os.Stat(configPath); err == nil {
		return configPath
	}

	// 4. 默认路径
	return "config/prompts"
}
