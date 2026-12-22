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
	"github.com/rivision/rivision_hub/hub_app/internal/conf"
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
	cfg       *conf.Config
	registry  *worker.Registry
	llmMgr    llm.LLMManager
	searchEng *search.Engine // 新增: Federated Search Engine
	db        *storage.DB
	camDAO    *storage.CameraDAO
	modelDAO  *storage.ModelDAO
	ruleDAO   *storage.RuleDAO
	alertDAO  *storage.AlertDAO
	eventDAO  *storage.EventDAO
	userDAO   *storage.UserDAO
	wsHub     *WSHub
	httpSrv   *http.Server
	logger    *slog.Logger
	h         *Handlers
	camH      *CameraHandlers
	modelH    *ModelHandlers
	ruleH     *RuleHandlers
	alertH    *AlertHandlers
	eventH    *EventHandlers
	authH     *AuthHandlers
	authM     *AuthMiddleware
	agentH    *AgentHandler
	wsH       *WSHandler
	ngH       *NodeGroupHandlers
	videoH    *VideoPreviewHandlers
	behaviorH *SearchBehaviorHandler
	absenceH  *SearchAbsenceHandler
	hybridH   *SearchHybridHandler
	vidSearch *SearchVideoHandler
	trackH    *TrackletHandler
}

// NewServer constructs a Hub HTTP server, wires every handler group and
// prepares the underlying http.Server for Start/Stop.
func NewServer(cfg *conf.Config, registry *worker.Registry, llmMgr llm.LLMManager,
	db *storage.DB,
	camDAO *storage.CameraDAO, modelDAO *storage.ModelDAO, ruleDAO *storage.RuleDAO,
	alertDAO *storage.AlertDAO, eventDAO *storage.EventDAO, userDAO *storage.UserDAO,
	searchHistoryDAO *storage.SearchHistoryDAO, logger *slog.Logger) *Server {
	gin.SetMode(gin.ReleaseMode)
	router := gin.New()
	router.Use(gin.Recovery())
	router.Use(requestLogger(logger))

	wsHub := NewWSHub(logger)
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

	searchEng := search.NewEngine(registry, llmMgr, searchOpts...)

	srv := &Server{
		cfg:       cfg,
		registry:  registry,
		llmMgr:    llmMgr,
		searchEng: searchEng,
		db:        db,
		camDAO:    camDAO,
		modelDAO:  modelDAO,
		ruleDAO:   ruleDAO,
		alertDAO:  alertDAO,
		eventDAO:  eventDAO,
		userDAO:   userDAO,
		wsHub:     wsHub,
		logger:    logger,
		h:         NewHandlers(cfg, registry, llmMgr, wsHub, alertDAO, camDAO, logger, searchEng, searchHistoryDAO, tracker),
		// ★ P0-FIX: camH 注入 registry, 让 GetStream 能查到归属 worker 的真实端点
		camH:      NewCameraHandlers(cfg, camDAO, registry),
		modelH:    NewModelHandlers(cfg, modelDAO, registry),
		ruleH:     NewRuleHandlers(cfg, ruleDAO),
		alertH:    NewAlertHandlers(cfg, alertDAO, wsHub),
		eventH:    NewEventHandlers(cfg, eventDAO, wsHub),
		authH:     NewAuthHandlers(cfg, userDAO),
		agentH:    NewAgentHandler(cfg),
		wsH:       NewWSHandler(wsHub),
		ngH:       initNodeGroupHandlers(db),
		videoH:    NewVideoPreviewHandlers(cfg, registry),
		behaviorH: NewSearchBehaviorHandler(cfg),
		absenceH:  NewSearchAbsenceHandler(cfg),
		hybridH:   NewSearchHybridHandler(cfg),
		vidSearch: NewSearchVideoHandler(cfg),
		trackH:    NewTrackletHandler(cfg),
	}

	// P3-FIX: alertH 注入 registry 用于 thumbnail 代理
	srv.alertH.SetRegistry(registry)

	// P0-FIX: wire circular dependency (Handlers → CameraHandlers → Registry)
	srv.h.SetCameraHandlers(srv.camH)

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

// setupRoutes registers every HTTP route exposed by the Hub.
func (s *Server) setupRoutes(r *gin.Engine) {
	r.GET("/health", s.h.Health)
	r.GET("/health/live", s.h.Liveness)
	r.GET("/health/ready", s.h.Readiness)

	v1 := r.Group("/api/v1")
	v1.Use(corsMiddleware(s.cfg.Server.CORSAllowedOrigins))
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
	//   与 RISC-V Hub (rivision_hub) 的路由保持一致.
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
		auth.POST("/refresh", s.authH.Refresh)
		auth.GET("/roles", s.authH.GetRoles)
		auth.GET("/me", s.authM.RequireAuth(), s.authH.Me)
		auth.POST("/logout", s.authM.RequireAuth(), s.authH.Logout)
		auth.POST("/change-password", s.authM.RequireAuth(), s.authH.ChangePassword)
		auth.POST("/tokens", s.authM.RequireAuth(), s.authH.CreateToken)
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

	// Agent API (SSE streaming chat)
	agent := v1.Group("/agent")
	{
		agent.POST("/chat", s.agentH.HandleAgentChat)
		agent.POST("/stream", s.agentH.HandleAgentStream)
	}
	v1.GET("/mcp/tools", s.agentH.HandleMCPTools)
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
	go func() {
		if err := s.httpSrv.Serve(ln); err != nil && err != http.ErrServerClosed {
			s.logger.Error("HTTP server error", "error", err)
		}
	}()
	return nil
}

// Stop gracefully shuts down the HTTP server.
func (s *Server) Stop(ctx context.Context) error {
	s.logger.Info("stopping HTTP API server")
	return s.httpSrv.Shutdown(ctx)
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
