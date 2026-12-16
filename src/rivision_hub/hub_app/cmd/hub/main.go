/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    main.go
 * @Brief     :    hub_app service entrypoint. Loads the TOML config, opens
 *                  SQLite, wires DAOs, starts the worker registry, builds
 *                  the federated search engine, starts the HTTP API server,
 *                  and blocks until SIGINT/SIGTERM for graceful shutdown of
 *                  HTTP, LLM and registry subsystems.
 * @History   :
 *    2026-08-10 注释补全
 *------------------------------------------------------------------------------
 */
package main

import (
	"context"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"reflect"
	"runtime"
	"syscall"
	"time"

	"github.com/rivision/rivision_hub/hub_app/internal/agent"
	"github.com/rivision/rivision_hub/hub_app/internal/agent/agentmeta"
	agentcommon "github.com/rivision/rivision_hub/hub_app/internal/agent/agents/common"
	agenthome "github.com/rivision/rivision_hub/hub_app/internal/agent/agents/home"
	agentindustrial "github.com/rivision/rivision_hub/hub_app/internal/agent/agents/industrial"
	agentmgmt "github.com/rivision/rivision_hub/hub_app/internal/agent/agents/management"
	agentmedia "github.com/rivision/rivision_hub/hub_app/internal/agent/agents/media"
	agentretail "github.com/rivision/rivision_hub/hub_app/internal/agent/agents/retail"
	agentsecurity "github.com/rivision/rivision_hub/hub_app/internal/agent/agents/security"
	"github.com/rivision/rivision_hub/hub_app/internal/api"
	"github.com/rivision/rivision_hub/hub_app/internal/capability"
	"github.com/rivision/rivision_hub/hub_app/internal/conf"
	"github.com/rivision/rivision_hub/hub_app/internal/effect"
	"github.com/rivision/rivision_hub/hub_app/internal/knowledge/industrial"
	"github.com/rivision/rivision_hub/hub_app/internal/knowledge/retail"
	"github.com/rivision/rivision_hub/hub_app/internal/notify"
	"github.com/rivision/rivision_hub/hub_app/internal/orchestration"
	"github.com/rivision/rivision_hub/hub_app/internal/search"
	"github.com/rivision/rivision_hub/hub_app/internal/storage"
	"github.com/rivision/rivision_hub/hub_app/pkg/buildinfo"
	"github.com/rivision/rivision_hub/hub_app/pkg/gbs"
	"github.com/rivision/rivision_hub/hub_app/pkg/llm"
	"github.com/rivision/rivision_hub/hub_app/pkg/onvif"
	"github.com/rivision/rivision_hub/hub_app/pkg/rtsp"
	"github.com/rivision/rivision_hub/hub_app/pkg/serviceauth"
	"github.com/rivision/rivision_hub/hub_app/pkg/worker"
)

// Build identity is exposed via /health and the startup log.
//
//	★ 2026-11-04 (bug #binary-version-cannot-be-verified):
//	  过去的 /health 返回硬编码的 "version": "2.0.0" —— 与实际构建**无关**.
//	  ⇒ 运维无法用它判断线上跑的是哪个构建.
//	  ⇒ 改为暴露真实的构建身份 (来自 -ldflags 注入 + VCS stamping).
//
//	★ 为什么不再在本包声明 version/gitCommit/buildTime/buildFlags:
//
//	  `-X main.version=...` 只对 **package main** 里的符号生效.
//	  历史上本文件有 `var version = "dev"`, 但 `main.gitCommit` / `main.buildTime`
//	  **从未存在** ⇒ 那两个注入被 Go 链接器**静默丢弃** (编译成功, 退出码 0,
//	  但二进制里没有该字符串).
//	  ⇒ 注入目标必须与**实际存在的符号**严格对应.
//
//	★ 现在统一注入 buildinfo 包 (Makefile 用**完整 import path**):
//	  -X github.com/rivision/rivision_hub/hub_app/pkg/buildinfo.Version=...
//	  ⇒ 路径写全 ⇒ 不可能再出现"注入了但符号不存在"的静默失败.
//	  ⇒ 该包被本文件引用 ⇒ 不会被链接器裁剪 ⇒ 注入必然生效.

// ConfigFile is the CLI flag for the TOML config file path.
// ConfigFile is the CLI flag for the TOML config file path.
var configFile = flag.String("config", "config/hub_app.toml", "path to config file")

// Main is the process entrypoint: it loads config, opens SQLite, wires DAOs,
// starts the worker registry, builds the federated search engine, starts the
// HTTP API server, and blocks until SIGINT/SIGTERM for graceful shutdown of
// HTTP, LLM and registry.
func main() {
	flag.Parse()

	logger := setupLogger()
	slog.SetDefault(logger)

	logger.Info("starting rivision_hub",
		"version", buildinfo.Version,
		"git_commit", buildinfo.GitCommit,
		"build_time", buildinfo.BuildTime,
		"build_flags", buildinfo.BuildFlags,
		"go_version", runtime.Version(),
	)
	slog.Debug("stage: main_started")

	cfg, err := conf.Load(*configFile)
	slog.Debug("stage: config_loaded", "error", err)
	if err != nil {
		logger.Error("failed to load config", "error", err)
		os.Exit(1)
	}

	// ★ Worker 服务身份密钥: Hub 调用 Worker 管理接口时携带.
	//   来源优先级: RIVISION_WORKER_SERVICE_TOKEN 环境变量 > [worker] auth_token.
	//   与 Worker 端的 WORKER_SERVICE_TOKEN 必须一致, 否则 Worker 拒绝请求.
	serviceauth.SetToken(cfg.Worker.AuthToken)
	serviceauth.InitFromEnv()

	// Initialize database
	db, err := storage.New(storage.Config{
		DSN:             cfg.Database.DSN,
		MaxOpenConns:    cfg.Database.MaxOpenConns,
		MaxIdleConns:    cfg.Database.MaxIdleConns,
		ConnMaxLifetime: cfg.Database.ConnMaxLifetime.Duration,
		Debug:           cfg.Database.Debug,
	}, logger)
	if err != nil {
		logger.Error("failed to open database", "error", err)
		os.Exit(1)
	}
	defer db.Close()

	// Run migrations
	if err := db.Migrate(); err != nil {
		logger.Error("failed to run migrations", "error", err)
		os.Exit(1)
	}

	// Initialize DAOs
	cameraDAO := storage.NewCameraDAO(db)
	modelDAO := storage.NewModelDAO(db)
	ruleDAO := storage.NewRuleDAO(db)
	alertDAO := storage.NewAlertDAO(db)
	eventDAO := storage.NewEventDAO(db)
	userDAO := storage.NewUserDAO(db)
	searchHistoryDAO := storage.NewSearchHistoryDAO(db)
	auditDAO := storage.NewAuditDAO(db, logger)             // P1: 审计日志
	chatSessionDAO := storage.NewChatSessionDAO(db, logger) // P2.1: chat session 持久化
	userPrefDAO := storage.NewUserPreferenceDAO(db, logger) // 2026-10-14: 跨设备持久化用户偏好
	// ★ G-19: 确认票据持久化 (解决 Hub 重启 / 多副本部署时票据丢失).
	ticketDAO := storage.NewConfirmTicketDAO(db, logger)

	// Initialize tables
	if err := modelDAO.Init(); err != nil {
		logger.Error("failed to initialize model dao", "error", err)
		os.Exit(1)
	}
	if err := ruleDAO.Init(); err != nil {
		logger.Error("failed to initialize rule dao", "error", err)
		os.Exit(1)
	}
	if err := alertDAO.Init(); err != nil {
		logger.Error("failed to initialize alert dao", "error", err)
		os.Exit(1)
	}
	if err := eventDAO.Init(); err != nil {
		logger.Error("failed to initialize event dao", "error", err)
		os.Exit(1)
	}
	if err := userDAO.Init(); err != nil {
		logger.Error("failed to initialize user dao", "error", err)
		os.Exit(1)
	}
	if err := searchHistoryDAO.Init(); err != nil {
		logger.Error("failed to initialize search history dao", "error", err)
		os.Exit(1)
	}
	// P1: 初始化 audit_log 表
	if err := auditDAO.Init(); err != nil {
		logger.Error("failed to initialize audit dao", "error", err)
		os.Exit(1)
	}
	// P2.1: 初始化 chat_sessions 表
	if err := chatSessionDAO.Init(); err != nil {
		logger.Error("failed to initialize chat session dao", "error", err)
		os.Exit(1)
	}
	if err := userPrefDAO.Init(); err != nil {
		logger.Error("failed to initialize user preference dao", "error", err)
		os.Exit(1)
	}
	// ★ G-19: 初始化 confirm_tickets 表.
	//
	//   票据落库后, Hub 重启不再丢失在途票据, 多副本部署时签票与消费
	//   可以落在不同实例上.
	if err := ticketDAO.Init(); err != nil {
		logger.Error("failed to initialize confirm ticket dao", "error", err)
		os.Exit(1)
	}
	// ★ 初始化 reports 表 (2026-11-03, bug #report-only-in-session-metadata).
	//
	//   之前报告只存在 chat_sessions.metadata 里, 不可检索、随 session 清理而丢失.
	//   reports 表让报告成为可查询、可全文检索的持久化知识资产.
	reportDAO := storage.NewReportDAO(db)
	if err := reportDAO.Init(); err != nil {
		logger.Error("failed to initialize report dao", "error", err)
		os.Exit(1)
	}
	// 启动搜索历史清理后台任务 (每6小时清理一次)
	searchHistoryDAO.CleanupStart(6 * time.Hour)

	// Initialize worker registry WITHOUT persistence first — we need its
	// Config before deciding whether to enable SQLite. The first instance
	// is immediately discarded once the persistent one is built, but its
	// cleanup goroutine is cancelled via Close() so we don't leak.
	registry := worker.NewRegistry(worker.Config{
		MaxWorkers:        cfg.Worker.MaxWorkers,
		HeartbeatInterval: cfg.Worker.HeartbeatInterval.Duration,
		HeartbeatTimeout:  cfg.Worker.HeartbeatTimeout.Duration,
	})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	registry.StartCleanup(ctx)

	// ★ P0 FIX (2026-08-17): 把 worker registry 持久化到 SQLite
	//
	// 设计要点：
	//   1. 沿用 storage.New 返回的 *DB，复用现有 SQLite 连接
	//      （不创建新文件，避免双 DB 的运维负担）
	//   2. EnsureSchema 在新连接上跑一次幂等迁移
	//   3. 用 worker.NewSQLitePersistentStore(db, logger) 包一层
	//   4. 用 NewRegistryWithDeps 重新构造带持久化的 registry
	//   5. 关闭旧 registry（取消其 cleanup goroutine），重建并启动新的
	//      cleanup，避免两个 cleanup loop 同时跑
	workerStore := worker.NewSQLitePersistentStore(db.DB, logger)
	if err := workerStore.EnsureSchema(ctx); err != nil {
		logger.Warn("worker registry schema migration failed; falling back to memory-only", "error", err)
	}
	registry.Close() // cancel old cleanup goroutine before replacing
	registry = worker.NewRegistryWithDeps(worker.Config{
		MaxWorkers:        cfg.Worker.MaxWorkers,
		HeartbeatInterval: cfg.Worker.HeartbeatInterval.Duration,
		HeartbeatTimeout:  cfg.Worker.HeartbeatTimeout.Duration,
	}, logger, workerStore)
	registry.StartCleanup(ctx)
	logger.Info("worker registry initialized (with SQLite persistence)", "store", "worker_registry table")

	slog.Debug("stage: llm_manager_create")
	var llmMgr llm.LLMManager
	if cfg.LLM.Enabled {
		// hub_ai is a standalone systemd service (rivision-hub-ai.service)
		// that manages llama-server lifecycle. hub_app just connects to
		// llama-server on its native HTTP port for LLM inference.
		hugAiMgr := llm.NewHubAIManager(&llm.HubAIConfig{
			LLMServerHost:  cfg.LLM.LLMServerHost,
			LLMServerPort:  cfg.LLM.LLMServerPort,
			StartupTimeout: cfg.LLM.StartupTimeout.Duration,
		}, logger)
		hugAiMgr.OnHealthChange = func(healthy bool) {
			if healthy {
				logger.Info("llm_service_ready", "component", "hub_ai", "llm_endpoint", fmt.Sprintf("%s:%d", cfg.LLM.LLMServerHost, cfg.LLM.LLMServerPort))
			} else {
				logger.Warn("llm_service_unhealthy", "component", "hub_ai")
			}
		}
		llmMgr = hugAiMgr
		slog.Debug("stage: llm_manager_ready")
	}

	// ★ P0 FIX (2026-10-28, bug #summarizer-never-injected):
	//   search.Summarizer 之前**只在 api.NewHandlers 内部**被构造,
	//   而 registerAgents 里 3 个 Agent 全部传 nil ⇒ 它们的 summarizer 字段恒为 nil.
	//
	//   后果必须按"字段是否真被读取"区分, 不能一概而论 (否则会得出假修复):
	//     - summarize_events: summarizer **确实被读取** (summarize.go:160)
	//       ⇒ 恒走 fallbackSummary 模板, 完全没有 LLM 摘要能力.
	//     - generate_report: summarizer **确实被读取** (report.go:334,
	//       仅当存在异常事件时) ⇒ "异常事件解读"永远为空.
	//     - generate_advice: summarizer 字段**从未被读取** (死字段, 全仓零引用)
	//       ⇒ 只注入它不改变行为, 但为接口一致性一并注入.
	//
	//   修法: 在 main 层构造**唯一**一个 summarizer 注入 3 个 Agent,
	//   构造条件与 NewHandlers 一致 (llmMgr.Client() 非 nil 才建),
	//   LLM 不可用时保持 nil ⇒ 走既有模板降级路径 (行为不回归).
	slog.Debug("stage: summarizer_create")
	summarizer := newSummarizerIfAvailable(llmMgr)
	if summarizer != nil {
		logger.Info("LLM summarizer initialized for agents")
	} else {
		logger.Warn("LLM summarizer unavailable, agents fall back to template summaries")
	}

	// ★ Week 8: Initialize Agent Registry and register all 8 agents
	slog.Debug("stage: agent_registry_create")
	agentRegistry := agent.NewRegistry()

	// ★ Week 9-10: Initialize Retail Knowledge Store
	slog.Debug("stage: retail_knowledge_create")
	retailKnowledge := retail.NewRetailKnowledge(db.DB, logger)
	if err := retailKnowledge.Init(); err != nil {
		logger.Error("failed to initialize retail knowledge", "error", err)
		// Continue without retail knowledge - it's optional
	} else {
		logger.Info("retail knowledge initialized")
	}

	// ★ Week 11-12: Initialize Industrial Knowledge Store
	slog.Debug("stage: industrial_knowledge_create")
	industrialKnowledge := industrial.NewIndustrialKnowledge(db.DB)
	if err := industrialKnowledge.Initialize(context.Background()); err != nil {
		logger.Error("failed to initialize industrial knowledge", "error", err)
		// Continue without industrial knowledge - it's optional
	} else {
		logger.Info("industrial knowledge initialized")
	}

	// ★ Week 8: Federated Search Engine (提到此处供 Agent 注册使用)
	slog.Debug("stage: search_engine_create")
	searchEngOpts := []search.EngineOption{
		search.WithCameraDAO(cameraDAO),   // 填充 CameraName → 前端显示真实摄像头名
		search.WithCameraStore(cameraDAO), // 预热 cameraNameCache (P4)
	}
	searchEng := search.NewEngine(registry, llmMgr, searchEngOpts...)

	// ★ P0 FIX (2026-10-27, bug #notify-engine-orphan):
	//   NotificationEngine 之前从未被实例化 (notify.NewEngine 在生产代码零调用),
	//   AlertAgent.notifier 恒为 nil ⇒ 所有告警推送降级为"仅 Chat UI 可见",
	//   且降级文案对用户说"请手动通知值班" —— 值班人员根本收不到任何东西.
	//
	//   根因 (两层):
	//     1. 接口不匹配: notify.WSHub 要求 Broadcast(eventType string, ...),
	//        而 api.WSHub 是 Broadcast(eventType EventType, ...) (具名 string 类型).
	//        Go 方法集不允许参数类型不同 ⇒ api.WSHub 永远不满足 notify.WSHub.
	//        修复: notify 侧新增最小接口 ChannelBroadcaster + 桥接器 (hub_bridge.go),
	//              api.WSHub 新增 BroadcastEvent(string, ...) 满足之.
	//     2. 生命周期错位: WS Hub 原本在 api.NewServer 内部创建, 而 registerAgents
	//        (需要注入 notifier) 在其之前执行 ⇒ 依赖顺序倒置.
	//        修复: 把 WS Hub 提升为 main 层的共享依赖, 由 main 创建并同时
	//              传给 api.NewServer 与 notify engine.
	wsHub := api.NewWSHub(logger)

	// 通知过滤器: LLM 不可用时自动降级为纯规则 (去重 + 抑制).
	var extLLMForNotify llm.ExtendedLLMManager
	if llmMgr != nil {
		if e, ok := llmMgr.(llm.ExtendedLLMManager); ok {
			extLLMForNotify = e
		}
	}

	var notifEngine *notify.NotificationEngine
	if cfg.Notify.Enabled {
		// 通道配置: 只注册"显式配置了地址"的通道, 避免发出必失败的请求.
		var channels *notify.NotifyChannels
		if cfg.Notify.Webhook.Enabled && cfg.Notify.Webhook.URL != "" {
			channels = &notify.NotifyChannels{
				Webhook: &notify.WebhookConfig{
					URL:     cfg.Notify.Webhook.URL,
					Secret:  cfg.Notify.Webhook.Secret,
					Timeout: 10 * time.Second,
				},
			}
		}
		if cfg.Notify.Slack.Enabled && cfg.Notify.Slack.WebhookURL != "" {
			if channels == nil {
				channels = &notify.NotifyChannels{}
			}
			channels.Slack = &notify.SlackConfig{
				WebhookURL: cfg.Notify.Slack.WebhookURL,
				Timeout:    10 * time.Second,
			}
		}
		if cfg.Notify.Email.Host != "" && cfg.Notify.Email.Username != "" {
			if channels == nil {
				channels = &notify.NotifyChannels{}
			}
			channels.Email = &notify.EmailConfig{
				SMTPHost:    cfg.Notify.Email.Host,
				SMTPPort:    cfg.Notify.Email.Port,
				Username:    cfg.Notify.Email.Username,
				Password:    cfg.Notify.Email.Password,
				FromAddress: cfg.Notify.Email.From,
				UseTLS:      cfg.Notify.Email.UseTLS,
				Timeout:     10 * time.Second,
			}
		}

		notifEngine = notify.BuildEngine(
			&notify.EngineConfig{
				QueueSize:          1000,
				WorkerCount:        3,
				HistorySize:        1000,
				RateLimitPerMinute: 60,
			},
			channels,
			notify.BuildLLMFilter(extLLMForNotify, logger),
			wsHub,
			logger,
		)
		if notifEngine == nil {
			logger.Warn("notification engine not started; alerts will degrade to in-app only")
		}
	} else {
		logger.Info("notification engine disabled by config")
	}

	// ★ S5/S6 (2026-10-27): Effect Ledger + 紧急呼叫能力.
	//
	// 为什么放在 main 层而不是 agent 内部:
	//   Ledger 是跨 agent 的**共享基础设施** (拨号/短信/webhook 都要用),
	//   且必须只有一份 (幂等键全局唯一).
	//   若每个 agent 各自 new 一个 Ledger, UNIQUE 约束仍在, 但租约/owner
	//   语义会混乱, 且无法统一观测.
	effectDAO := storage.NewEffectDAO(db, logger)
	if err := effectDAO.Init(); err != nil {
		logger.Error("failed to initialize effect ledger; irreversible actions will run without idempotency", "error", err)
	} else {
		logger.Info("effect ledger initialized (at-most-once for irreversible actions)")
	}
	effectLedger := effect.New(effectDAO, effect.Config{
		Owner: fmt.Sprintf("hub-%d", os.Getpid()),
		// ★ 租约 15s (2026-10-28 复审修正, 原为 2min):
		//
		//   旧理由 "租约必须远大于执行时长" 在**没有心跳**时成立, 但那带来
		//   不可接受的代价: 崩溃检测时长 = 租约 ⇒ 2min. 而拨号 ctx 上限只有
		//   30s ⇒ 崩溃后恢复**永远来不及** (实测: 30.001s 后 ctx 到期失败).
		//
		//   加入心跳后该理由消失: 活着的执行者每 lease/3 续租, 长执行不会被
		//   误接管; 崩溃者停止续租, 租约自然过期. 于是租约只承担**崩溃检测
		//   延迟**这一个职责, 应尽量小.
		//
		//   约束 (必须满足, 否则恢复撞上 ctx 预算):
		//     lease + waitTimeout < 拨号 ctx 预算
		//     15s   + 5s           = 20s < 30s  ✓
		Lease: 15 * time.Second,
		// 等待超时 5s: 拨号正常 1-3s 返回, 5s 足够等到并发者的结果;
		// 对方真崩溃时, 5s 后进入接管判定, 留足 10s 余量完成接管+拨号.
		WaitTimeout: 5 * time.Second,
	}, logger)

	// 紧急呼叫能力: 未配置网关时仍构造对象, 但 dialer 会明确返回 not-delivered,
	// 让 call_emergency 报"未送达"而不是假装成功.
	var emergencyDialer capability.EmergencyDialer
	if cfg.Emergency.GatewayURL != "" {
		emergencyDialer = &capability.HTTPDialer{
			Endpoint: cfg.Emergency.GatewayURL,
			Token:    cfg.Emergency.Token,
		}
	}
	emergencyDispatch := capability.NewEmergencyDispatch(effectLedger, emergencyDialer, capability.EmergencyConfig{
		DefaultPhone: cfg.Emergency.DefaultPhone,
		ContactPhone: cfg.Emergency.ContactPhone,
		Timeout:      cfg.Emergency.Timeout.Duration,
	}, logger)

	// ★ v2.0 WP7 (审计断点 F7): 把原子能力注册到**全局能力注册表**.
	//
	//	为什么在这里 (main) 而不是 api 层:
	//	  能力依赖 effect ledger (幂等保证), 而 ledger 在 main 层构造.
	//	  全局注册表避免了 NewServer / NewOrchHandlersWithNotifier 的参数爆炸.
	//
	//	★ 为什么 capability 必须是**独立 kind** 而不是普通 agent:
	//	  1) 原子能力不进 LLM tool 面 —— 它是确定性函数, 不需要模型决策.
	//	     放进 agent 面会让 LLM 有机会"幻觉"一个不存在的调用.
	//	  2) 原子能力有不可逆副作用 (拨号) ⇒ 必须走 Effect Ledger 保证幂等.
	//	  3) 原子能力的失败是三态的 (done / not_delivered / unknown).
	//
	//	★ 幂等语义: 幂等键 = (case_id, phone, reason)
	//	  ⇒ 同一事件重复触发只拨一次; 状态不明时**禁止**自动重试.
	{
		capExec := orchestration.NewCapabilityExecutor(logger)
		capExec.RegisterEmergencyDial(emergencyDispatch)
		for _, name := range capExec.Names() {
			h, ok := capExec.Handler(name)
			if !ok {
				continue
			}
			orchestration.RegisterGlobalCapability(name, h)
		}
		logger.Info("atomic capabilities registered", "capabilities", orchestration.GlobalCapabilityNames())
	}

	registerAgents(agentRegistry, cfg, industrialKnowledge, logger, registry, alertDAO, cameraDAO, userDAO, searchEng, summarizer, auditDAO, llmMgr, notifEngine, emergencyDispatch, reportDAO)

	// ★ P0 FIX (2026-10-27): 聚合缓存后台预热.
	//   生产实测 7 天窗口聚合需 118s; 无预热则首个 meta_query 用户必然超时.
	//   后台预热 ⇒ 用户请求永远命中热缓存 (感知延迟 ≈ 0).
	search.NewAggregateWarmer(searchEng, search.DefaultAggregateWarmPeriod, logger).Start(ctx)
	registerRetailAgents(agentRegistry, retailKnowledge, cfg, searchEng, logger)
	logger.Info("agent registry initialized", "total_agents", agentRegistry.Count(), "registry_addr", fmt.Sprintf("%p", agentRegistry))

	// ★ 2026-10-14: 注入 user_preferences DAO + 启动时加载 per-user agent enabled
	agentRegistry.AttachUserPrefStore(userPrefDAO)
	if err := agentRegistry.LoadEnabledFromDB(); err != nil {
		logger.Warn("load agent enabled from db failed (will use defaults)", "error", err)
	} else {
		logger.Info("agent enabled loaded from db")
	}

	slog.Debug("stage: api_server_create")
	srv := api.NewServer(cfg, registry, llmMgr, db, cameraDAO, modelDAO, ruleDAO, alertDAO, eventDAO, userDAO, searchHistoryDAO, agentRegistry, searchEng, auditDAO, chatSessionDAO, userPrefDAO, ticketDAO, wsHub, notifEngine, logger)
	slog.Debug("stage: api_server_start")

	if err := srv.Start(ctx); err != nil {
		logger.Error("server_start_failed", "error", err)
		os.Exit(1)
	}
	slog.Debug("stage: api_server_ready")

	logger.Info("server started", "http_port", cfg.Server.HTTPPort)

	// Start LLM manager in background (non-blocking)
	// HTTP API server is now ready to accept worker registrations
	if cfg.LLM.Enabled {
		go func() {
			// Safe type assertion to check if llmMgr implements Start method
			if starter, ok := llmMgr.(interface{ Start(context.Context) error }); ok {
				if err := starter.Start(ctx); err != nil {
					logger.Error("llm_start_failed",
						"error", err,
						"hint", "Check: systemctl status rivision-hub-ai; journalctl -u rivision-hub-ai -n 50",
					)
				} else {
					logger.Info("llm_started",
						"component", "hub_ai",
						"host", cfg.LLM.LLMServerHost,
						"port", cfg.LLM.LLMServerPort,
					)
				}
			} else {
				logger.Warn("llm_manager does not implement Start method")
			}
		}()
	}

	if cfg.OWL.Enabled {
		startOWLServices(ctx, cfg, logger)
	}

	quit := make(chan os.Signal, 1)
	signal.Notify(quit, syscall.SIGINT, syscall.SIGTERM)
	<-quit

	logger.Info("shutting down server...")

	shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer shutdownCancel()

	if err := srv.Stop(shutdownCtx); err != nil {
		logger.Error("server shutdown error", "error", err)
	}

	if llmMgr != nil {
		llmMgr.Stop()
	}

	registry.Close()
	logger.Info("server stopped")
}

// StartOWLServices brings up the OWL media plane based on cfg.OWL.
// Each subsystem (GB28181 / RTSP / ONVIF) starts only when its feature flag
// is enabled; failures are logged but do not abort process startup.
func startOWLServices(ctx context.Context, cfg *conf.Config, logger *slog.Logger) {
	if cfg.OWL.GB28181.Port > 0 {
		gbsCfg := &gbs.Config{
			ID:                cfg.OWL.GB28181.ID,
			Password:          cfg.OWL.GB28181.Password,
			Port:              cfg.OWL.GB28181.Port,
			PublicIP:          cfg.OWL.GB28181.PublicIP,
			Realm:             cfg.OWL.GB28181.Realm,
			KeepaliveTimeout:  cfg.OWL.GB28181.KeepaliveTimeout,
			KeepaliveInterval: cfg.OWL.GB28181.KeepaliveInterval,
		}

		gbsServer := gbs.NewServer(gbsCfg)
		gbsServer.OnRegister = func(device *gbs.Device) {
			logger.Info("GB28181 device registered", "device_id", device.ID, "ip", device.IP)
		}
		gbsServer.OnUnregister = func(deviceID string) {
			logger.Info("GB28181 device unregistered", "device_id", deviceID)
		}
		gbsServer.OnCatalog = func(device *gbs.Device, channels []*gbs.Channel) {
			logger.Info("GB28181 catalog received", "device_id", device.ID, "channels", len(channels))
		}
		gbsServer.OnInvite = func(channel *gbs.Channel) *gbs.InviteResult {
			return &gbs.InviteResult{
				SSRC:    0x00000001,
				RTPAddr: cfg.OWL.GB28181.PublicIP,
				RTPPort: 5000,
				SDPBody: buildSDP(channel),
			}
		}

		if err := gbsServer.Start(); err != nil {
			logger.Error("failed to start GB28181 server", "error", err)
		} else {
			logger.Info("GB28181 server started", "port", cfg.OWL.GB28181.Port)
		}
	}

	if cfg.OWL.RTSP.Listen != "" {
		rtspCfg := &rtsp.Config{
			Listen:   cfg.OWL.RTSP.Listen,
			BaseURL:  cfg.OWL.RTSP.BaseURL,
			Auth:     cfg.OWL.RTSP.Auth,
			Username: cfg.OWL.RTSP.Username,
			Password: cfg.OWL.RTSP.Password,
		}

		rtspServer := rtsp.NewServer(rtspCfg)
		if err := rtspServer.Start(); err != nil {
			logger.Error("failed to start RTSP server", "error", err)
		} else {
			logger.Info("RTSP server started", "listen", cfg.OWL.RTSP.Listen)
		}
	}

	if cfg.OWL.ONVIF.Enabled && cfg.OWL.ONVIF.Discovery {
		onvifCfg := &onvif.Config{
			DiscoveryTimeout: time.Duration(cfg.OWL.ONVIF.DiscoveryTimeout) * time.Second,
		}

		go func() {
			discovery := onvif.NewDiscovery(onvifCfg)
			devices, err := discovery.Discover(ctx)
			if err != nil {
				logger.Warn("ONVIF discovery failed", "error", err)
			} else if len(devices) > 0 {
				logger.Info("ONVIF discovery done", "devices", len(devices))
			}
		}()
	}
}

// BuildSDP returns a minimal GB28181 SDP body for a single H.264 video channel.
// The endpoint IP/port is filled by the caller's InviteResult.
func buildSDP(channel *gbs.Channel) string {
	return "v=0\r\n" +
		"o=- 0 0 IN IP4 127.0.0.1\r\n" +
		"s=" + channel.Name + "\r\n" +
		"c=IN IP4 0.0.0.0\r\n" +
		"t=0 0\r\n" +
		"m=video 0 RTP/AVP 96\r\n" +
		"a=rtpmap:96 H264/90000\r\n" +
		"a=control:trackID=0\r\n"
}

// Wire-format field names — must match hub_ai/worker_ai (C++ spdlog
// JsonLogFormatter) and worker_app/pkg/logger so a single Promtail/Vector/
// Filebeat rule can parse every process. Keep these in sync.
const (
	// FieldTimestamp is the JSON key for the event time (RFC3339, no nanos).
	fieldTimestamp = "ts"
	// FieldLevel is the JSON key for the log level; emitted lowercase
	// ("info"/"warn"/"error"/"debug").
	fieldLevel = "level"
	// FieldComponent is the JSON key for the subsystem name (e.g. "hub_app",
	// "hub_ai").
	fieldComponent = "component"
	// FieldPID is the JSON key for the process id (os.Getpid()).
	fieldPID = "pid"
	// FieldMessage is the JSON key for the human-readable log message.
	fieldMessage = "msg"
)

// SetupLogger builds a slog JSON handler whose keys and level names match the
// C++ spdlog wire format (see fieldTimestamp..fieldMessage above).
// Output is stdout; journalctl/Fluent Bit picks the structured fields up.
func setupLogger() *slog.Logger {
	opts := &slog.HandlerOptions{
		Level: slog.LevelInfo,
		ReplaceAttr: func(groups []string, a slog.Attr) slog.Attr {
			// Rename default slog keys to match C++ side wire format (lowercase).
			// C++ spdlog uses lowercase levels: "info", "error", "warn", "debug".
			switch a.Key {
			case slog.TimeKey:
				a.Key = fieldTimestamp
				// Format: RFC3339 without nanoseconds for readability.
				// journalctl appends its own timestamp (second-precision, write time).
				// The JSON ts field is the authoritative event time for log analysis.
				t, ok := a.Value.Any().(time.Time)
				if ok {
					a.Value = slog.StringValue(t.Format("2006-01-02T15:04:05+08:00"))
				}
			case slog.MessageKey:
				a.Key = fieldMessage
			case slog.LevelKey:
				a.Key = fieldLevel
				switch a.Value.String() {
				case "INFO":
					a.Value = slog.StringValue("info")
				case "ERROR":
					a.Value = slog.StringValue("error")
				case "WARN":
					a.Value = slog.StringValue("warn")
				case "DEBUG":
					a.Value = slog.StringValue("debug")
				}
			}
			return a
		},
	}
	handler := slog.NewJSONHandler(os.Stdout, opts)
	return slog.New(handler).With(
		fieldComponent, "hub_app",
		fieldPID, os.Getpid(),
	)
}

// newSummarizerIfAvailable 按与 api.NewHandlers 相同的条件构造 summarizer.
//
// 构造条件: llmMgr 非 nil 且 Client() 非 nil.
//
// 为什么单独抽函数 (而不是在 main 里内联):
//
//	api.NewHandlers 内部已经有一份等价逻辑 (handlers.go:201-206),
//	两处若条件不一致, 就会出现"API 有摘要能力, Agent 没有"的分裂行为.
//	抽成本函数后, 后续若要改条件只需改一处 —— 但 api 侧仍需单独同步,
//	故本函数注释在此标注该耦合点.
//
// LLM 不可用时返回 nil: Agent 侧既有代码全部以 nil 为"降级到模板"信号
// (summarize.go:160 的 if a.summarizer != nil, report.go:334 同),
// 因此返回 nil 保持既有降级路径, 不改变行为.
func newSummarizerIfAvailable(llmMgr llm.LLMManager) *search.Summarizer {
	if llmMgr == nil {
		return nil
	}
	client := llmMgr.Client()
	if client == nil {
		return nil
	}
	return search.NewSummarizer(client)
}

// registerAgents registers all VideoChat agents with the registry.
// Agents are enabled/disabled based on cfg.Agent configuration.
//
// P1 2026-10-16: 注入 llmMgr 到 AlertAgent (推送决策 + SMS 文案改写).
//
// ★ P0 FIX (2026-10-27, bug #notify-engine-orphan):
//
//	notifEngine 之前恒为 nil (notify.NewEngine 生产代码零实例化),
//	导致所有告警推送降级为"仅 Chat UI 可见", 值班人员收不到任何通知.
//	现在由 main.go 真实构造并传入. notifEngine 为 nil 时仍走降级路径
//	(行为与老版本一致, 不会 panic).
func registerAgents(reg *agent.Registry, cfg *conf.Config, industrialKnowledge *industrial.IndustrialKnowledge, logger *slog.Logger, workerRegistry *worker.Registry, alertDAO *storage.AlertDAO, cameraDAO *storage.CameraDAO, userDAO *storage.UserDAO, searchEng *search.Engine, summarizer *search.Summarizer, auditDAO *storage.AuditDAO, llmMgr llm.LLMManager, notifEngine *notify.NotificationEngine, emergencyDispatch *capability.EmergencyDispatch, reportDAO *storage.ReportDAO) {
	// Helper to check if agent is enabled
	isEnabled := func(name string, defaultEnabled bool) bool {
		if !cfg.Agent.Enabled {
			return false
		}
		// Check per-agent config if exists
		switch name {
		case "search_events":
			return cfg.Agent.SearchEvents.Enabled
		case "summarize_events":
			return cfg.Agent.SummarizeEvents.Enabled
		case "analyze_trend":
			return cfg.Agent.AnalyzeTrend.Enabled
		case "generate_advice":
			return cfg.Agent.GenerateAdvice.Enabled
		case "generate_report":
			return cfg.Agent.GenerateReport.Enabled
		case "manage_alert":
			return cfg.Agent.ManageAlert.Enabled
		case "manage_camera":
			return cfg.Agent.ManageCamera.Enabled
		case "security_audit":
			return cfg.Agent.SecurityAudit.Enabled
		case "customer_insight":
			return cfg.Agent.CustomerInsight.Enabled
		case "sales_coach":
			return cfg.Agent.SalesCoach.Enabled
		case "sop_monitor":
			return cfg.Agent.SOPMonitor.Enabled
		case "analyze_efficiency":
			return cfg.Agent.AnalyzeEfficiency.Enabled
		case "fall_detection":
			return cfg.Agent.FallDetection.Enabled
		case "daily_life":
			return cfg.Agent.DailyLife.Enabled
		case "frigate_bridge":
			return cfg.Agent.FrigateBridge.Enabled
		case "media_search":
			return cfg.Agent.MediaSearch.Enabled
		case "video_edit":
			return cfg.Agent.VideoEdit.Enabled
		default:
			return defaultEnabled
		}
	}

	// NOTE: Agent implementations are imported here.
	// The actual agent structs are created with dependencies.

	// ★ P0 FIX (2026-10-10, bug #agents-not-registered):
	//   registerAgents 之前只注册了 sop_monitor + analyze_efficiency 两个,
	//   其它 8 个 Agent (search/summarize/trend/advice/report/alert/camera/security_audit)
	//   都未注册,导致 /api/v1/agents 返回空,前端拿不到 Agent 列表.
	//   修复: 显式注册所有 Agent.

	// 通用 Agent - 依赖 search engine 和 summarizer
	if isEnabled("search_events", true) {
		searchAgent := agentcommon.NewSearchAgent(searchEng)
		reg.Register(searchAgent, append([]string{"通用", "搜索事件"}, registerAgentMetadata("search_events")...)...)
		logger.Info("registered agent", "name", "search_events")
	}
	if isEnabled("summarize_events", true) {
		summarizeAgent := agentcommon.NewSummarizeAgent(searchEng, summarizer)
		reg.Register(summarizeAgent, append([]string{"通用", "事件摘要"}, registerAgentMetadata("summarize_events")...)...)
		logger.Info("registered agent", "name", "summarize_events")
	}
	if isEnabled("analyze_trend", true) {
		trendAgent := agentcommon.NewTrendAgent(searchEng)
		reg.Register(trendAgent, append([]string{"通用", "趋势分析"}, registerAgentMetadata("analyze_trend")...)...)
		logger.Info("registered agent", "name", "analyze_trend")
	}
	if isEnabled("generate_advice", true) {
		adviceAgent := agentcommon.NewAdviceAgent(searchEng, summarizer)
		reg.Register(adviceAgent, append([]string{"通用", "生成建议"}, registerAgentMetadata("generate_advice")...)...)
		logger.Info("registered agent", "name", "generate_advice")
	}
	if isEnabled("generate_report", true) {
		reportAgent := agentcommon.NewReportAgent(searchEng, summarizer)
		// ★ 注入报告存储 (2026-11-03, bug #report-only-in-session-metadata).
		//
		//	报告落 reports 表, 可按 session/user/type/time 查询, 正文有 FTS5 索引.
		//	不注入则只留在 session metadata (旧行为).
		if reportDAO != nil {
			reportAgent.SetReportDAO(reportDAO)
		}
		reg.Register(reportAgent, append([]string{"通用", "生成报告"}, registerAgentMetadata("generate_report")...)...)
		logger.Info("registered agent", "name", "generate_report")
	}

	// ToB 安防 Agent
	if isEnabled("manage_alert", true) {
		// P1 2026-10-16: 注入 SearchEngine + (nil) NotifyEngine + llmMgr.
		//   - searchEng: 复用 Engine.Aggregate 拿 5min 同 camera 异常上下文.
		//   - notifier:  ★ P0 FIX (2026-10-27): 真实注入 notifEngine (见 main.go).
		//     之前恒为 nil ⇒ 告警推送全部降级, 值班人员收不到通知.
		//   - llmMgr:    cast 到 ExtendedLLMManager (nil-safe).
		// main.go llmMgr 是 LLMManager 接口, AlertAgent 收 ExtendedLLMManager.
		// nil-cast 安全: alert.go llmClient 字段在 nil 时跳过所有 LLM 调用.
		var extLLM llm.ExtendedLLMManager
		if llmMgr != nil {
			if e, ok := llmMgr.(llm.ExtendedLLMManager); ok {
				extLLM = e
			}
		}
		alertAgent := agentsecurity.NewAlertAgent(alertDAO, searchEng, notifEngine, extLLM)
		reg.Register(alertAgent, append([]string{"ToB 安防", "告警管理"}, registerAgentMetadata("manage_alert")...)...)
		logger.Info("registered agent", "name", "manage_alert")
	}
	if isEnabled("manage_camera", true) {
		cameraAgent := agentsecurity.NewCameraAgent(cameraDAO, workerRegistry)
		reg.Register(cameraAgent, append([]string{"ToB 安防", "摄像头管理"}, registerAgentMetadata("manage_camera")...)...)
		logger.Info("registered agent", "name", "manage_camera")
	}
	if isEnabled("security_audit", true) {
		securityAgent := agentsecurity.NewSecurityAuditAgent(userDAO, alertDAO, cameraDAO)
		reg.Register(securityAgent, append([]string{"ToB 安防", "安全审计"}, registerAgentMetadata("security_audit")...)...)
		logger.Info("registered agent", "name", "security_audit")
	}

	// Week 11-12: Register industrial agents
	if industrialKnowledge != nil && isEnabled("sop_monitor", true) {
		sopAgent := agentindustrial.NewSOPMonitorAgent(industrialKnowledge)
		reg.Register(sopAgent, append([]string{"ToB 工业", "SOP监控"}, registerAgentMetadata("sop_monitor")...)...)
		logger.Info("registered agent", "name", "sop_monitor")
	}

	if industrialKnowledge != nil && isEnabled("analyze_efficiency", true) {
		efficiencyAgent := agentindustrial.NewEfficiencyAgent(industrialKnowledge)
		reg.Register(efficiencyAgent, append([]string{"ToB 工业", "效率分析"}, registerAgentMetadata("analyze_efficiency")...)...)
		logger.Info("registered agent", "name", "analyze_efficiency")
	}

	// Week 17-18: Register Phase 3 ToC Home agents
	if isEnabled("fall_detection", true) {
		fallDetectionAgent := agenthome.NewFallDetectionAgent(searchEng)
		// ★ S6 (2026-10-27): 注入紧急呼叫能力 (走 Effect Ledger 幂等).
		//   未注入时 call_emergency 会明确报错, 不会假装成功.
		if emergencyDispatch != nil {
			fallDetectionAgent.WithEmergencyDispatch(emergencyDispatch)
		}
		reg.Register(fallDetectionAgent, append([]string{"ToC 家庭", "跌倒检测"}, registerAgentMetadata("fall_detection")...)...)
		logger.Info("registered agent", "name", "fall_detection")
	}

	if isEnabled("daily_life", true) {
		dailyLifeAgent := agenthome.NewDailyLifeAgent(searchEng)
		reg.Register(dailyLifeAgent, append([]string{"ToC 家庭", "日常生活分析"}, registerAgentMetadata("daily_life")...)...)
		logger.Info("registered agent", "name", "daily_life")
	}

	// Frigate bridge requires optional cfg.Frigate config.
	// Some deployments (e.g. hub without Frigate NVR) may not have this config.
	frigateCfg, hasFrigate := getFrigateConfig(cfg)
	if isEnabled("frigate_bridge", true) && hasFrigate {
		frigateBridgeAgent := agentsecurity.NewFrigateBridgeAgent(searchEng, frigateCfg.URL, frigateCfg.APIKey)
		reg.Register(frigateBridgeAgent, append([]string{"ToC 家庭", "Frigate NVR集成"}, registerAgentMetadata("frigate_bridge")...)...)
		logger.Info("registered agent", "name", "frigate_bridge")
	}

	// Week 19-20: Register Phase 3 ToC Media agents
	if isEnabled("media_search", true) {
		mediaSearchAgent := agentmedia.NewMediaSearchAgent(searchEng)
		reg.Register(mediaSearchAgent, append([]string{"ToC 媒体", "媒体搜索"}, registerAgentMetadata("media_search")...)...)
		logger.Info("registered agent", "name", "media_search")
	}

	if isEnabled("video_edit", true) {
		// ★ S9 (2026-10-28): 传入 nil renderer —— 当前无真实视频后端.
		//   该 Agent 会诚实拒绝并说明缺什么能力, 而不是伪造"剪辑完成"
		//   + 指向不存在路由 (/api/v1/videos/*) 的下载按钮.
		//   接入 ffmpeg/渲染服务后, 在此传入实现即可恢复能力.
		videoEditAgent := agentmedia.NewVideoEditAgent(searchEng, nil)
		reg.Register(videoEditAgent, append([]string{"ToC 媒体", "视频编辑"}, registerAgentMetadata("video_edit")...)...)
		logger.Info("registered agent", "name", "video_edit",
			"backend", "unavailable (no renderer wired)")
	}

	// Log agent registration summary
	logger.Info("agent registration complete",
		"search_events", isEnabled("search_events", true),
		"summarize_events", isEnabled("summarize_events", true),
		"analyze_trend", isEnabled("analyze_trend", true),
		"generate_advice", isEnabled("generate_advice", true),
		"generate_report", isEnabled("generate_report", true),
		"manage_alert", isEnabled("manage_alert", true),
		"manage_camera", isEnabled("manage_camera", true),
		"security_audit", isEnabled("security_audit", true),
		"sop_monitor", isEnabled("sop_monitor", true),
		"analyze_efficiency", isEnabled("analyze_efficiency", true),
	)

	// P1: 管理员专属 Agent (admin only)
	// 默认注册 + 默认启用, 但 ChatRouter role-based filter 会自动隐藏给 operator/viewer.
	manageAgents := agentmgmt.NewManageAgentsAgent(reg, auditDAO, logger)
	reg.Register(manageAgents, append([]string{"管理", "Agent管理"}, registerAgentMetadata("manage_agents")...)...)
	logger.Info("registered agent", "name", "manage_agents")

	manageUsers := agentmgmt.NewManageUsersAgent(userDAO, auditDAO, logger)
	reg.Register(manageUsers, append([]string{"管理", "用户管理"}, registerAgentMetadata("manage_users")...)...)
	logger.Info("registered agent", "name", "manage_users")
}

// registerRetailAgents registers ToB retail agents (Week 9-10).
//
// ★ P0 FIX (2026-10-28, bug #retail-agents-no-search-engine):
//
//	原签名没有 searchEng 参数, 导致 NewCustomerInsightAgent 的第 4 参恒为 nil.
//	而 HeatmapBuilder 的唯一真实数据源就是 engine (Aggregate 取 by_hour,
//	Search 取 bbox). engine==nil 时 Build() 直接返回
//	{Note: "搜索服务不可用", SpatialAvailable: false, TemporalAvailable: false},
//	即 S7 的"真实 bbox 热力图"在生产上是**结构性不可达**的 ——
//	打开 agent.enabled 开关也只能得到一个空壳.
//
//	模式与 F11 notify 完全同构: 只修"实例化"不足以让功能真正工作,
//	依赖必须真正注入到消费方。
func registerRetailAgents(reg *agent.Registry, rk *retail.RetailKnowledge, cfg *conf.Config, searchEng *search.Engine, logger *slog.Logger) {
	if rk == nil {
		logger.Warn("retail knowledge not available, skipping retail agents")
		return
	}

	// Check if retail agents are enabled (via main agent enable flag)
	retailEnabled := cfg.Agent.Enabled && cfg.Agent.CustomerInsight.Enabled

	if !retailEnabled {
		logger.Info("retail agents disabled by configuration")
		return
	}

	// Register CustomerInsightAgent
	//
	// ★ P0 FIX (2026-10-28): searchEng 必须注入 (原先传 nil, 见函数注释).
	//   少了它, handleHeatmap 的 HeatmapBuilder 拿不到任何真实数据源.
	customerInsightAgent := agentretail.NewCustomerInsightAgent(
		rk.ProductStore(),
		rk.CustomerStore(),
		rk.MatchEngine(),
		searchEng,
	)
	reg.Register(customerInsightAgent, append([]string{"ToB 零售", "客户洞察"}, registerAgentMetadata("customer_insight")...)...)
	logger.Info("registered agent", "name", "customer_insight")

	// Register SalesCoachAgent
	salesCoachAgent := agentretail.NewSalesCoachAgent(
		nil, // LLM manager optional
		rk.ProductStore(),
		rk.CustomerStore(),
		rk.MatchEngine(),
	)
	reg.Register(salesCoachAgent, append([]string{"ToB 零售", "销售教练"}, registerAgentMetadata("sales_coach")...)...)
	logger.Info("registered agent", "name", "sales_coach")

	logger.Info("retail agents registration complete",
		"customer_insight", true,
		"sales_coach", true,
	)
}

// frigateConfigFields are the optional Frigate NVR config fields.
// Only used when conf.Config has a Frigate field (some deployments omit it).
type frigateConfigFields struct {
	URL    string
	APIKey string
}

// getFrigateConfig returns Frigate config via reflection, so that the binary
// builds even on deployments where conf.Config has no Frigate field.
// Returns has=false when the field is absent.
func getFrigateConfig(cfg *conf.Config) (frigateConfigFields, bool) {
	if cfg == nil {
		return frigateConfigFields{}, false
	}
	v := reflect.ValueOf(cfg).Elem()
	f := v.FieldByName("Frigate")
	if !f.IsValid() {
		return frigateConfigFields{}, false
	}
	// f is a struct value; extract URL and APIKey via reflection.
	fields := frigateConfigFields{}
	urlF := f.FieldByName("URL")
	if urlF.IsValid() && urlF.Kind() == reflect.String {
		fields.URL = urlF.String()
	}
	keyF := f.FieldByName("APIKey")
	if keyF.IsValid() && keyF.Kind() == reflect.String {
		fields.APIKey = keyF.String()
	}
	return fields, true
}

// registerAgentMetadata 返回注册 agent 时需要的 metadata (industry + system_prompt 标签).
//
// ★ P3-1 (2026-10-16, structured agent description):
//
//	之前: 每个 agent 注册时只有 1-2 个 tag (category + 中文名), LLM 看到的描述完全依赖
//	  tool.Description, 描述内容质量参差不齐 (有的 30 字, 有的 200 字).
//	现在: 注入结构化 system_prompt 字段 (角色/能力/适用场景/示例), 让 buildSystemPrompt
//	  动态拼装出符合用户自然语言意图的 agent 列表.
//
//	17 个 agent 全部在此处维护, 单一数据源. 后续若要扩展 industry / 调整触发场景, 改这里即可.
//
// registerAgentMetadata 返回 Agent 的注册 metadata.
//
// ★ 2026-10-30: 本函数原先内联维护 (agent_name → industry/system_prompt) 映射表.
//
//	现在改为引用 internal/agent/agentmeta (中立包) —— 单一真相源.
//
//	★ 为什么必须抽出去 (不是"整理代码"而是修缺陷):
//	  execute_goal Agent 需在 **api 层**注册 (GoalCompiler 由 OrchHandlers 构造,
//	  而 OrchHandlers 在 api.NewServer 内部创建, main.go 的 registerAgents
//	  在 NewServer **之前**执行 ⇒ main.go 拿不到 compiler).
//	  两处都要用同一份元数据表 ⇒ 内联在 main.go 就必然漂移
//	  (改一边, 另一边静默失效 ⇒ LLM 决策依据悄悄改变).
func registerAgentMetadata(name string) []string {
	return agentmeta.Tags(name)
}
