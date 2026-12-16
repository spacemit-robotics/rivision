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
	"syscall"
	"time"

	"github.com/rivision/rivision_hub/hub_app/internal/api"
	"github.com/rivision/rivision_hub/hub_app/internal/conf"
	"github.com/rivision/rivision_hub/hub_app/internal/storage"
	"github.com/rivision/rivision_hub/hub_app/pkg/gbs"
	"github.com/rivision/rivision_hub/hub_app/pkg/llm"
	"github.com/rivision/rivision_hub/hub_app/pkg/onvif"
	"github.com/rivision/rivision_hub/hub_app/pkg/rtsp"
	"github.com/rivision/rivision_hub/hub_app/pkg/serviceauth"
	"github.com/rivision/rivision_hub/hub_app/pkg/worker"
)

// Version is the build-time version string (overridden via -ldflags).
var version = "dev"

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

	logger.Info("starting rivision_hub", "version", version)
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
			LLMServerHost:   cfg.LLM.LLMServerHost,
			LLMServerPort:   cfg.LLM.LLMServerPort,
			StartupTimeout:   cfg.LLM.StartupTimeout.Duration,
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

	slog.Debug("stage: api_server_create")
	srv := api.NewServer(cfg, registry, llmMgr, db, cameraDAO, modelDAO, ruleDAO, alertDAO, eventDAO, userDAO, searchHistoryDAO, logger)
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
