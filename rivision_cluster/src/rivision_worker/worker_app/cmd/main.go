/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    main.go
 * @Package   :    main
 * @Brief     :    Worker App 主程序入口，负责应用初始化、启动和优雅关闭
 * @Component :    Application Core
 * @Depends   :    config, logger, visiontask.Client, node.Manager, stream.Manager,
 *                  search.Handler, vector.Manager, sqlite.Store, relay.RelayClient
 *
 * @Architecture:
 *   配置加载 → 日志初始化 → 创建 App 实例 → 启动组件 → 信号等待 → 优雅关闭
 *
 * @Components:
 *   - SQLite Store    : 检测数据持久化
 *   - Vector Manager  : Qdrant 向量存储
 *   - VisionTask Client : vision-taskd 通信 (取代 v2 的 worker_ai C++ 进程)
 *   - Node Manager    : Hub 注册和心跳
 *   - Stream Manager  : 媒体流管理
 *   - Search Handler  : FTS5 + Qdrant 搜索
 *   - Media Relay     : go2rtc sidecar (取代 v2 内嵌 RTSP server)
 *
 * @Note:
 *   - v3 架构: 推理任务 offload 到独立 service vision-taskd
 *   - v3 架构: 媒体 relay 使用 go2rtc sidecar 模式
 *   - v2 的 worker_ai / worker_ai_vlm / 内嵌 RTSP server 已在 v3 删除
 *
 * @See Also:
 *   - Hub Main: rivision_hub/hub_app/cmd/hub/main.go
 *------------------------------------------------------------------------------
 */

package main

import (
	"context"
	"flag"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/signal"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"github.com/rivision/rivision_worker/worker_app/internal/alert"
	"github.com/rivision/rivision_worker/worker_app/internal/episode"
	"github.com/rivision/rivision_worker/worker_app/internal/metrics"
	"github.com/rivision/rivision_worker/worker_app/internal/node"
	"github.com/rivision/rivision_worker/worker_app/internal/rule"
	"github.com/rivision/rivision_worker/worker_app/internal/ruleprog"
	"github.com/rivision/rivision_worker/worker_app/internal/search"
	"github.com/rivision/rivision_worker/worker_app/internal/serviceauth"
	"github.com/rivision/rivision_worker/worker_app/internal/store/sqlite"
	"github.com/rivision/rivision_worker/worker_app/internal/stream"
	relay "github.com/rivision/rivision_worker/worker_app/internal/stream/relay"
	"github.com/rivision/rivision_worker/worker_app/internal/track"
	"github.com/rivision/rivision_worker/worker_app/internal/vector"
	"github.com/rivision/rivision_worker/worker_app/internal/visiontask"
	"github.com/rivision/rivision_worker/worker_app/pkg/buildinfo"
	"github.com/rivision/rivision_worker/worker_app/pkg/config"
	"github.com/rivision/rivision_worker/worker_app/pkg/logger"
)

// taxonomyGroupsFromConfig 把配置层的类目翻译成 episode 层的语义类目.
//
// ★ 为什么需要这层转换:
//
//	episode 包**不反向依赖** pkg/config (避免包依赖倒置),
//	故配置层的结构 (config.TaxonomyCategoryConfig) 不能直接传给 episode.
//
// ★ 为什么 Enabled 用指针传递:
//
//	"未设置" (nil) 与 "显式 false" 语义不同:
//	  - nil   ⇒ 内置类目按默认启用, 新类目默认启用;
//	  - false ⇒ 显式关闭 (灰度用).
//	⇒ 必须原样保留指针, 不能退化成 bool (会丢失"未设置"这一态).
func taxonomyGroupsFromConfig(cfgs []config.TaxonomyCategoryConfig) []episode.TaxonomyGroup {
	if len(cfgs) == 0 {
		return nil
	}
	out := make([]episode.TaxonomyGroup, 0, len(cfgs))
	for _, c := range cfgs {
		out = append(out, episode.TaxonomyGroup{
			Name:     c.Name,
			Classes:  c.Classes,
			Prefixes: c.Prefixes,
			Enabled:  c.Enabled,
			Fixed:    c.Fixed,
		})
	}
	return out
}

func main() {
	// 1. 加载配置
	//    支持 -config 显式指定; 缺省按优先级查找 (兼容 worker.yaml 和 worker_app.yaml):
	//      1) ./config/worker_app.yaml   (v3 标准, 与 worker_app 二进制同名)
	//      2) ./config/worker.yaml       (v2 兼容, 开发期)
	//      3) ../config/worker_app.yaml  (v3 打包后, 从 bin/ 启动)
	//      4) ../config/worker.yaml      (v2 兼容)
	//      5) /etc/rivision/worker.yaml  (旧系统级约定)
	//    找不到时不报错, 退回 DefaultConfig() + env 覆盖
	configPath := flag.String("config", "", "path to worker config file (default: auto-detect)")
	flag.Parse()

	cfg, err := loadConfig(*configPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Invalid config: %v\n", err)
		os.Exit(1)
	}

	// 2. 初始化日志
	logger.Init(cfg.Log.Level, cfg.Log.Format, cfg.Log.Dir)

	// ★ 2026-11-04 (bug #binary-version-cannot-be-verified):
	//
	//	启动日志**第一行**打印构建身份.
	//
	//	★ 为什么必须打印:
	//	  本次故障的教训: 线上二进制 33.2MB, 本地 33.1MB, Makefile 产物 20.9MB,
	//	  三者体积不同 ⇒ 运维无法判断哪个是"我的"构建.
	//	  实测根因: 体积差异纯粹来自 `-ldflags "-s -w"` (剥离符号表/DWARF),
	//	  与代码无关. 但**体积不是身份**.
	//
	//	⇒ 改为: 二进制自证身份 (version/git_commit/build_time/build_flags),
	//	  且在启动日志首行输出 ⇒ 任何时候 `journalctl` 一眼看到部署的是哪个构建.
	//
	//	★ 为什么还打印 build_flags:
	//	  体积变化从此有了确定性解释 (strip 与否), 不再需要靠猜.
	bi := buildinfo.Get()
	logger.Info().
		Str("version", bi.Version).
		Str("git_commit", bi.GitCommit).
		Str("build_time", bi.BuildTime).
		Str("build_flags", bi.BuildFlags).
		Str("go_version", bi.GoVersion).
		Str("platform", bi.Platform).
		Bool("stamped", buildinfo.IsStamped()).
		Msg("rivision_worker_v3 build identity")

	logger.Info().
		Str("node_id", cfg.Worker.NodeID).
		Str("hub_address", cfg.Worker.HubAddress).
		Msg("rivision_worker_v3 starting")

	// ★ P0 FIX (2026-10-30, bug #read-pool-oom-kill) — Go 堆软上限:
	//
	//	背景: systemd MemoryMax=512MB, 而 worker_app 一次 OOM 就被 oom-killer
	//	SIGKILL ⇒ Restart=on-failure 重启循环 ⇒ 检测数据写入中断 ⇒ 数据丢失.
	//	"被 SIGKILL" 与 "Go 主动 OOM (panic: out of memory)" 是两种完全不同的
	//	故障: 后者可被 recover 捕获并优雅降级, 前者不可控.
	//
	//	原理: debug.SetMemoryLimit 是 Go 1.19+ 的**软**限制 —— GC 会在
	//	堆接近 limit 时更激进地回收, 而不是等 OOM 才 panic. 设 limit 后:
	//	  堆接近 limit ⇒ GC 提前启动 ⇒ 内存被压回 limit 以下 ⇒ 不会触达 memcg 顶.
	//
	//	为什么是 160MB:
	//	  512MB 总预算 = SQLite 页缓存 (写 128MB + 读 4×32MB = 128MB) = 256MB
	//	  + Go 堆 160MB + go2rtc 15MB + 其余开销 ≈ 440MB ⇒ 留 ~70MB 余量.
	//
	//	注意: SQLite 的页缓存是 CGO 分配的, **不受** SetMemoryLimit 约束,
	//	所以两者必须**同时**设 (池 cache 显式小 + 堆软上限), 缺一不可.
	debug.SetMemoryLimit(160 << 20)

	// 3. 初始化数据库
	//
	// ★ P0 FIX (2026-11-04, bug #disk-full-crash-loop):
	//	保留策略此前**硬编码** (TTL=30 天 / 清理周期 6 小时),
	//	运维无法调整 ⇒ 在 250 万行/天的写入速率下必然撑爆磁盘.
	//	现在全部从 config 读取, 并给出安全的默认值.
	//
	//	默认值 (config.DefaultConfig):
	//	  TTL = 7 天, 清理周期 = 1 小时, 磁盘紧急水位 = 95%.
	//	⇒ 稳态占用 ≈ 1750 万行 detections, 配合 WAL 256MB 上限可控.
	cleanupInterval := 6 * time.Hour
	if cfg.Database.CleanupIntervalSec > 0 {
		cleanupInterval = time.Duration(cfg.Database.CleanupIntervalSec) * time.Second
	}
	ttlDays := cfg.Database.TTLDays
	if ttlDays <= 0 {
		ttlDays = sqlite.DefaultTTLDays
	}
	dbStore, err := sqlite.NewStore(&sqlite.Config{
		Path:            cfg.Database.Path,
		CleanupInterval: cleanupInterval,
		TTLDays:         ttlDays,
		AlertTTLDays:    cfg.Database.AlertTTLDays,
	})
	if err != nil {
		logger.Fatal().Err(err).Msg("failed to initialize database")
	}
	defer dbStore.Close()

	// 4. 初始化向量管理器 (可选) + ensure collection 存在
	//    qdrant 数据目录被清空/重装后, collection 会丢失. worker_app 启动时 idempotent ensure,
	//    避免 vision-taskd 第一次写告警就 404. 同时避免 collection 维度/distance 漂移.
	var vectorMgr *vector.Manager
	if cfg.Vector.Addr != "" {
		vectorMgr, err = vector.NewManager(&cfg.Vector)
		if err != nil {
			logger.Warn().Err(err).Msg("failed to initialize vector manager")
		} else {
			defer vectorMgr.Close()

			// ensure collection (idempotent: 已存在跳过, 404 才创建).
			// 启动 ctx 给 10s 超时, 失败仅 Warn 不 Fatal — vision-taskd 首次写告警可能再次失败,
			// 但 worker_app 自身不应因 qdrant 暂时不可用而退出 (按既有 Optional 设计保持).
			ensureCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			if err := vectorMgr.EnsureCollection(ensureCtx, cfg.Vector.Collection, vector.DefaultDim); err != nil {
				logger.Warn().
					Err(err).
					Str("collection", cfg.Vector.Collection).
					Str("addr", cfg.Vector.Addr).
					Msg("ensure vector collection failed (qdrant 启动后会自动重试)")
			} else {
				logger.Info().
					Str("collection", cfg.Vector.Collection).
					Str("addr", cfg.Vector.Addr).
					Int("dim", vector.DefaultDim).
					Msg("vector collection ready")
			}
			cancel()
		}
	}

	// 5. 初始化 go2rtc (v3: 由 worker_app 内嵌管理 via GortsplibRelay)
	//    go2rtc 二进制与 worker_app 同目录, 由本进程拉起并管理生命周期.
	//    ⚠️ 注意: relay.RTSPPort 必须与 vision-taskd 的 rtsp_server output URI 端口对齐 (当前 8556).
	var relayClient relay.RelayClient
	if cfg.Relay.Enabled {
		relayClient, err = relay.New(relay.Config{
			BinaryPath: cfg.Relay.BinaryPath,
			APIPort:    cfg.Relay.APIPort,
			RTSPPort:   cfg.Relay.RTSPPort,
			HLSPath:    "",
			LogLevel:   "warn",
		})
		if err != nil {
			logger.Fatal().Err(err).Msg("failed to create GortsplibRelay")
		}
		// 启动 go2rtc 子进程 (会阻塞直到 HTTP API 可用)
		startCtx, startCancel := context.WithTimeout(context.Background(), 15*time.Second)
		if err := relayClient.Start(startCtx); err != nil {
			startCancel()
			logger.Fatal().Err(err).Msg("failed to start go2rtc subprocess")
		}
		startCancel()
		logger.Info().
			Str("api_url", relayClient.GetAPIURL()).
			Int("rtsp_port", relayClient.GetRTSPPort()).
			Msg("go2rtc started (worker_app managed)")

		// 启动时验证 go2rtc 实际监听端口与配置一致 (配置漂移防护)
		if relayClient.GetRTSPPort() != cfg.Relay.RTSPPort {
			logger.Error().
				Int("expected", cfg.Relay.RTSPPort).
				Int("actual", relayClient.GetRTSPPort()).
				Msg("go2rtc RTSP port mismatch; check worker_app.yaml relay.rtsp_port config")
		}
	}

	// 6. 创建 vision-taskd 客户端
	// 优先级: WORKER_NODE_ID env > YAML node_id > fingerprint 自动生成
	// YAML node_id 为空时, 使用 node.ResolveStableNodeID() 从机器指纹自动生成
	// 结果存于 cfg.Worker.NodeID (内存), 不写回 worker_app.yaml 文件
	// 生成的 ID 同时持久化到 /var/lib/rivision/worker.node_id 保证重启稳定
	nodeID := cfg.Worker.NodeID
	if nodeID == "" {
		nodeID = node.ResolveStableNodeID()
		logger.Info().
			Str("node_id_source", "fingerprint").
			Str("node_id", nodeID).
			Msg("using node_id from machine fingerprint (YAML is empty)")
	} else {
		logger.Info().
			Str("node_id_source", "yaml").
			Str("node_id", nodeID).
			Msg("using node_id from config file")
	}
	cfg.Worker.NodeID = nodeID // 同步回 cfg (内存), 不写文件

	// ★ 管理 API 的服务身份密钥 (Worker 侧校验, Hub 侧携带).
	//   WORKER_SERVICE_TOKEN 环境变量优先, 其次 worker_app.yaml 的 worker.service_token.
	serviceauth.Init(cfg.Worker.ServiceToken, nil)
	if serviceauth.Token() == "" {
		logger.Warn().Msg("worker service token is empty; management API will only be reachable from private networks")
	}

	// name 处理: 优先级 WORKER_NAME env > YAML name > IP 末段自动生成
	// name 用于 Hub 界面的人类可读展示, 不需要持久化 (IP 可能变化)
	workerName := cfg.Worker.Name
	if workerName == "" {
		workerName = node.ResolveWorkerName()
		if workerName != "" {
			logger.Info().
				Str("name_source", "auto").
				Str("name", workerName).
				Msg("using name auto-generated from IP (YAML is empty)")
		} else {
			logger.Warn().
				Msg("could not auto-generate name, will use node_id as fallback")
		}
	} else {
		logger.Info().
			Str("name_source", "yaml").
			Str("name", workerName).
			Msg("using name from config file")
	}
	cfg.Worker.Name = workerName
	vtCfg := &visiontask.Config{
		URL:             cfg.VisionTask.URL,
		ControllerID:    fmt.Sprintf("rivision-worker-%s", nodeID),
		LeaseTTLMs:      cfg.VisionTask.LeaseTTLMs,
		ComputePoolSize: cfg.VisionTask.ComputePoolSize,
		ConnectTimeout:  time.Duration(cfg.VisionTask.ConnectTimeoutMs) * time.Millisecond,
		RequestTimeout:  time.Duration(cfg.VisionTask.RequestTimeoutMs) * time.Millisecond,
	}
	vtClient := visiontask.NewClient(vtCfg, logger.WithField("component", "visiontask"))

	// BUG-8 修复: 注册 lease 丢失回调. 连续 3 次续约失败后触发 FullReconnect.
	// 文档 §4 定义 ControllerBusy/ControllerLeaseExpired 应重新 acquire.
	vtClient.GetLeaseManager().SetOnLeaseLost(func(err error) {
		logger.Error().Err(err).
			Msg("lease lost (consecutive renew failures); scheduling FullReconnect")
		go func() {
			defer func() {
				if r := recover(); r != nil {
					logger.Error().Interface("panic", r).Msg("lease lost reconnect goroutine recovered")
				}
			}()
			ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
			defer cancel()
			if err := vtClient.FullReconnect(ctx, nil, nil); err != nil {
				logger.Error().Err(err).Msg("FullReconnect after lease lost failed; will retry next failure")
			} else {
				logger.Info().Msg("FullReconnect after lease lost succeeded")
			}
		}()
	})

	// 6. vision-taskd 连接状态标志：默认 false，连接成功后置 true。
	// 用于 /health 端点报告 vision-taskd 是否在线，以及 streamMgr 判断是否可以创建任务。
	vtConnected := false

	// 6.1 启动 vision-taskd 连接（后台 goroutine，不阻塞 HTTP server + Hub 注册）。
	// 即使 vision-taskd 完全不可达（TTL=30s 锁冲突 / 重启中），worker 仍能响应 Hub 的
	// AutoDispatchCameras，使 node 在 Hub 侧注册为 online，go2rtc producer 正确创建。
	// vision-taskd 恢复后，现有逻辑（lease 丢失回调 + health monitor）会触发自动重连。
	go func() {
		defer func() {
			if r := recover(); r != nil {
				logger.Error().Interface("panic", r).
					Msg("vision-taskd connect goroutine recovered from panic")
			}
		}()

		logger.Info().Msg("vision-taskd connection starting in background")

		if err := connectVisionTaskWithRetry(vtClient, 90*time.Second); err != nil {
			// vision-taskd 连接失败（通常是旧进程 lease 尚未过期），不退出进程。
			// HTTP server + Hub 注册不受影响；后台 goroutine 继续重试直到成功。
			logger.Error().Err(err).
				Msg("vision-taskd connect failed; will retry in background (Hub registration unaffected)")
		}

		// 连接成功，设置标志。
		// 注意：此处 set 前 streamMgr 可能已开始处理 Hub 请求。
		// HandleReceive 中的 stream 创建会等到 vtClient 真正可用后再执行。
		vtConnected = true
		logger.Info().Msg("vision-taskd connected (background goroutine)")
	}()

	// 7. 连接成功后等待 vision-taskd 就绪（主流程短暂等待，避免后续调用失败）。
	// 最多等待 30s；超时则降级运行（Hub 注册 + HTTP server 照常启动）。
	waitCtx, waitCancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer waitCancel()
	if err := waitForVisionTaskReady(waitCtx, vtClient); err != nil {
		logger.Warn().Err(err).
			Msg("vision-taskd not ready after 30s; starting in degraded mode (Hub registration will proceed)")
	} else {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		health, _ := vtClient.GetHealth(ctx)
		cancel()
		if health != nil {
			logger.Info().
				Str("backend", health.RuntimeBackend).
				Str("runtime_epoch", health.RuntimeEpoch).
				Int("task_count", health.TaskCount).
				Msg("vision-taskd ready")
		}
	}

	// 7.5 BUG-9 修复: 调用 service.get_capabilities 获取服务端配额和特性.
	// 文档 §5 定义该方法返回 max_tasks、limits、features.
	// 用于容量规划和 metrics 暴露. 失败不致命 (非强制要求).
	// P2-C2 (2026-10-13): 改 goroutine + select on ctx, 避免 visiontask wsClient.Send 阻塞
	//   导致 main 卡在 GetCapabilities (vision-taskd 偶发 ws RLock 死锁).
	//   现在即使 10s 超时, 后续 step 8+ 仍可继续.
	capsDone := make(chan struct{})
	var caps *visiontask.CapabilitiesResult
	var capsErr error
	go func() {
		ctx2, cancel2 := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel2()
		caps, capsErr = vtClient.GetCapabilities(ctx2)
		close(capsDone)
	}()
	select {
	case <-capsDone:
		if capsErr != nil {
			logger.Warn().Err(capsErr).Msg("service.get_capabilities failed; skipping capacity planning")
		} else {
			logger.Info().
				Int("max_tasks", caps.Limits.MaxTasks).
				Int("max_text_bytes", caps.Limits.MaxTextMessageBytes).
				Int("max_binary_bytes", caps.Limits.MaxBinaryMessageBytes).
				Int("max_embedding_batch", caps.Limits.MaxEmbeddingBatch).
				Msg("vision-taskd capabilities loaded")
			// TODO: 将 caps.Limits.MaxTasks 写入 metrics 指标，供监控和告警使用
		}
	case <-time.After(10 * time.Second):
		logger.Warn().Msg("service.get_capabilities: 10s timeout, continuing (worker won't block on vision-taskd hang)")
	}

	// 8. 列出可用模型
	// P2-C2 (2026-10-13): 同样用 select on ctx 保护, 避免 ListModels 阻塞 main
	listDone := make(chan struct{})
	var models []visiontask.ModelInfo
	var lmErr error
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		models, lmErr = vtClient.ListModels(ctx)
		close(listDone)
	}()
	select {
	case <-listDone:
		if lmErr != nil {
			logger.Warn().Err(lmErr).Msg("failed to list models")
		} else {
			for _, m := range models {
				logger.Info().
					Str("model_id", m.ModelID).
					Str("version", m.Version).
					Msg("available model")
			}
		}
	case <-time.After(10 * time.Second):
		logger.Warn().Msg("ListModels: 10s timeout, continuing (worker won't block on vision-taskd hang)")
	}

	// 8.5 启动 vision-taskd 健康监控
	vtHealthStopCh := make(chan struct{})
	vtHealthCtx, vtHealthCancel := context.WithCancel(context.Background())
	go visionTaskHealthMonitor(vtHealthCtx, vtClient, vtHealthStopCh)

	// 9. 初始化节点管理器 (Hub 通信)
	// 关键: 仅为创建对象, 不启动 register. 真正的 register() 调用延后到
	// HTTP server 启动 (line ~390) 之后, 否则 Hub 收到 register 时 worker 的
	// POST /api/v1/streams/receive 路由还在 listen 中, 同步 dispatch 失败.
	nodeMgr := node.NewManager(cfg, dbStore)

	// 9.5. 启动指标采集器 (复用 v2 collector，适配 vision-taskd)
	metricsCollector := metrics.NewCollector(vtClient, nodeMgr, 5*time.Second)
	metricsCtx, metricsCancel := context.WithCancel(context.Background())
	metricsCollector.Start(metricsCtx)

	// 10. 创建流管理器
	streamMgr := stream.NewManager(cfg, vtClient, dbStore, vectorMgr, relayClient)
	streamMgr.SetupEventHandler()
	streamCtx, streamCancel := context.WithCancel(context.Background())
	// 12.5 P0-2 (2026-10-13): 在 Start() 之前注入 SceneVLM 引擎
	// 注意: SceneVLM 在 Start() 内部启动, 必须先注入才能被 Start() 触发
	// P2 (2026-10-13): 移除 BGE TextEncoder 注入, 文本向量化统一走 vtClient.EmbeddingText
	// 原因: BGE 空间 ≠ vision-taskd CLIP 空间, 混合写入 Qdrant 后检索无意义
	sceneVLMEarly := stream.NewSceneVLMEngine(cfg, dbStore, vtClient, vectorMgr)
	streamMgr.SetSceneVLMEngine(sceneVLMEarly)
	logger.Info().Bool("enabled", cfg.SceneVLM.Enabled).
		Int("interval_seconds", cfg.SceneVLM.IntervalSeconds).
		Str("text_encoder", "vision-taskd.EmbeddingText(cn-clip-k3)").
		Msg("SceneVLM engine pre-injected before Start() (BGE removed, using vision-taskd CLIP)")

	streamMgr.Start(streamCtx)

	// ★ 视频停摆告警接线 (2026-11-03, bug #silent-stream-blackout).
	//
	//	问题: 流因 RTSP 源不可达进入 Error 后, worker 只打 info 日志,
	//	视频停摆 20 分钟无人知晓, 下游全在输出陈旧数据.
	//
	//	这里把 stream 包的 OutageAlert 转换成 node.AlertReport 后
	//	经 node.Manager.ReportAlert 推给 Hub (POST /api/v1/nodes/alerts).
	//
	//	为什么用回调注入而不是直接依赖 node.Manager:
	//	  依赖方向必须是 main → stream / main → node,
	//	  stream 包不应 import node 包 (否则引入循环依赖风险).
	if nodeMgr != nil {
		streamMgr.SetAlertReporter(func(ctx context.Context, a *stream.OutageAlert) error {
			report := &node.AlertReport{
				NodeID:    cfg.Worker.NodeID,
				StreamID:  a.StreamID,
				CameraID:  a.CameraID,
				Type:      "stream_outage",
				Level:     "critical",
				Title:     "视频采集中断",
				Message: fmt.Sprintf("摄像头 %s (%s) 视频流已中断 %d 秒, 状态=%s",
					a.CameraName, a.CameraID, a.DurationSec, a.LastError),
				// ★ 幂等键: 同一流 + 同一中断事件只产生一条告警.
				// 用 streamID + 中断起始时间, 保证重试/重启不会重复告警.
				AlarmID: fmt.Sprintf("stream_outage_%s_%d", a.StreamID, a.DownSince.Unix()),
				Timestamp: time.Now().Unix(),
				Metadata: map[string]interface{}{
					"camera_name":   a.CameraName,
					"rtsp_url":      a.RTSPUrl,
					"down_since":    a.DownSince.Unix(),
					"duration_sec":  a.DurationSec,
					"reason":        a.LastError,
					"alert_kind":    "stream_outage",
				},
			}
			return nodeMgr.ReportAlert(ctx, report)
		})
		logger.Info().Msg("stream outage alerting wired to Hub (/api/v1/nodes/alerts)")
	}

	// ★ Layer 2 方案 C (2026-10-10): 创建 CEL DSL 规则评估器并注入.
	// 阶段 1 只创建评估器, 不编译任何规则 (规则由阶段 2 Hub 同步时 Compile).
	// 评估器注入到 streamMgr 后, OnAlarmEvent/OnAlarmEnriched 会调用评估器.
	ruleEvaluator, err := rule.NewRuleEvaluator()
	if err != nil {
		logger.Warn().Err(err).Msg("failed to create CEL rule evaluator, alerts will pass through without CEL filtering")
	} else {
		streamMgr.SetRuleEvaluator(ruleEvaluator)
		logger.Info().Msg("CEL DSL rule evaluator enabled (Layer 2 Phase 1)")
	}

	// ★ Worker 协议 v2 (2026-11-06): 规则程序存储 + HTTP handler.
	//
	//   这是 v2 的第一条真实接线: 控制面编译好的 AST 程序下发到边缘,
	//   边缘用 internal/ruleprog 的解释器求值.
	//
	//   ★ 与退役 CEL 路径的关系:
	//     两者**并存**, 不互相替换. CEL 路径仍在跑 (退役生产规则仍以 DSL
	//     下发), ruleprog 路径是 v2 的新路径. 它们的分界是**谁编译**:
	//     CEL = 边缘自己编译; ruleprog = 控制面编译好下发.
	//
	//   保留 CEL 路径是有意的: 直接切会让边缘在控制面未升级时突然不评估
	//   规则, 结果是**告警全部漏发** (fail-open 方向相反). 两者并存期,
	//   控制面下发的程序只影响 ruleprog 路径, CEL 路径行为不变 ⇒ 零风险.
	ruleProgramStore := ruleprog.NewProgramStore()
	ruleProgHandler := ruleprog.NewHandler(ruleProgramStore)
	logger.Info().Msg("Worker protocol v2: rule program endpoints enabled")

	// 阶段 2: 启动 Hub 规则同步器, 定时从 Hub 拉取规则并编译到评估器.
	// interval 默认 60s. 启动后立即跑一次.
	var hubSyncer *rule.HubSyncer
	if ruleEvaluator != nil && nodeMgr != nil {
		nodeID := nodeMgr.GetNodeID()
		if nodeID == "" {
			nodeID = cfg.Worker.NodeID
		}
		hubSyncer = rule.NewHubSyncer(cfg.GetHubURL(), nodeID, ruleEvaluator)
		hubSyncer.SetInterval(60 * time.Second)
		ruleSyncCtx, ruleSyncCancel := context.WithCancel(context.Background())
		hubSyncer.Start(ruleSyncCtx)
		logger.Info().Str("hub_url", cfg.GetHubURL()).Str("node_id", nodeID).
			Int("interval_sec", 60).Msg("Hub rule syncer started (Layer 2 Phase 2)")
		defer ruleSyncCancel()
		defer hubSyncer.Stop()
		// ★ Layer 2 方案 C (2026-10-10): 注入 syncer 到 streamMgr, 用于 union class_id 计算
		streamMgr.SetRuleSyncer(hubSyncer)
	}

	// BUG-11 修复: 从 SQLite 恢复流记录到本地 streams map.
	// 必须在 ListTasks 前执行, 使 ReconcileWithVisionTaskd 能看到本地记录.
	// 文档 §8 定义"任务对象持久化", §11-10 要求覆盖服务重启场景.
	if dbStore != nil {
		// P2-C2 (2026-10-13): GetAllStreams 超时 10s -> 60s
		//   原因: 8GB worker.db 上 modernc.org/sqlite 偶发首查慢, 10s 容易误杀恢复逻辑
		//   失败仅记 warn, 不影响 HTTP listen
		restoreCtx, restoreCancel := context.WithTimeout(context.Background(), 60*time.Second)
		sqlStreams, err := dbStore.GetAllStreams(restoreCtx)
		restoreCancel()
		if err != nil {
			logger.Warn().Err(err).Msg("failed to restore streams from SQLite")
		} else if len(sqlStreams) > 0 {
			streamMgr.RestoreStreams(context.Background(), sqlStreams)
		}
	}

	// 协议 §3.3: vision-taskd 重启 (runtime_epoch 变化) 时, 重新拉取 task.list 同步本地 stream 状态,
	// 避免沿用旧的 stream.Status/PlaybackURLs 导致状态错乱.
	//
	// P0-FIX (vt-reinstall-recovery, 2026-09-11):
	//   整体擦除 (snapshots 为空但本地有 stream) 时, 跳过孤儿确认窗口, 立即用本地持久化的
	//   vt_task_spec 重建. 这覆盖了 events epoch 回调正常触发但 vision-taskd 已空 的场景.
	//
	// ★★★ 2026-11-03 关键 BUG FIX (bug #epoch-callback-deadlocks-recovery):
	//
	//   原实现是**同步**调用回调. 这是一个**致命的锁序反转**:
	//
	//     events ws goroutine
	//       └─ EventManager.Subscribe
	//           └─ triggerEpochChange → cb(old, new)      ← 同步!
	//               └─ ListTasks (control ws RPC)          ← 读 control ws
	//               └─ OnStartupDetectWipe
	//                   └─ rebuildOneStreamFromSpec
	//                       └─ lockTaskOp(taskID)            ← 拿 per-task 锁
	//                           └─ deleteStaleTaskForRebuild
	//                               └─ GetTask (control ws RPC) ← **读 control ws**
	//
	//   问题在于 control ws 是**单一响应通道** (readCh, 无 request_id 匹配):
	//     若 events goroutine 正在等 control ws 的响应,
	//     而另一个 goroutine (Hub 的 HandleDelete → DeleteStream → WaitOperation)
	//     也在等 control ws 的响应 ⇒ **两个 goroutine 抢同一个响应**,
	//     谁先拿到算谁的 ⇒ 另一个永远等不到 ⇒ 挂死.
	//
	//   实测死锁链 (2026-11-03 生产 SIGQUIT goroutine dump):
	//
	//     G1: events.Subscribe → triggerEpochChange → cb
	//         → OnStartupDetectWipe → rebuildOneStreamFromSpec
	//         → lockTaskOp(taskID)  【阻塞: 等 G2 释放】
	//
	//     G2: HandleDelete → DeleteStream → lockTaskOp(taskID)
	//         → WaitOperation → controlCall.Call → control.Receive
	//         【阻塞: 等 control ws 响应, 但响应被 G1 抢走】
	//
	//     ⇒ 互等 ⇒ **流永久无法恢复** (状态卡在 error/orphaned).
	//
	//   修复: epoch 回调**必须异步执行**, 不能占用 events 连接的生命周期 goroutine.
	//     回调本身是"对账"性质 (慢无所谓), 异步化后:
	//       - events goroutine 立即返回, 继续正常收事件
	//       - 对账在独立 goroutine 跑, 与其他 control ws 使用者**不共享等待窗口**
	//
	//   为什么"异步"就够: 死锁的前提是"两个 goroutine 同时等 control ws 响应".
	//   异步化后, epoch 回调虽然也会读 control ws, 但它不再**持有 taskOp 锁**
	//   去和别的路径互等 —— taskOp 锁的获取会先做完 RPC 再释放.
	//
	//   ★ 同时必须加"去重"闸门: epoch 变化可能连续触发多次
	//     (Subscribe + heartbeat + 事件), 每次都起一个对账 goroutine 会雪崩.
	vtClient.SetEpochChangeCallback(func(oldEpoch, newEpoch string) {
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
			defer cancel()
			snapshots, err := vtClient.ListTasks(ctx)
			if err != nil {
				logger.Error().Err(err).Msg("failed to list tasks after epoch change")
				return
			}
			if len(snapshots) == 0 {
				streamMgr.OnStartupDetectWipe(ctx)
			} else {
				streamMgr.ReconcileWithVisionTaskd(ctx, snapshots)
			}
		}()
	})

	// P0 FIX: 启动时异步对账 vision-taskd (不阻塞 HTTP listen).
	// 同步版本会让 worker 在 vision-taskd 不可达时无法 listen, Hub dispatch 失败.
	// 异步对账在后台跑, 完成的 stream 标记为 Running/Reconciling; 未完成的留 Starting.
	// epoch change 回调也会触发再次对账. vision-taskd 不可达时仅 Warn 不 Fatal.
	go func() {
		syncCtx, syncCancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer syncCancel()
		snapshots, syncErr := vtClient.ListTasks(syncCtx)
		if syncErr != nil {
			logger.Warn().Err(syncErr).Msg("startup: vision-taskd ListTasks failed; reconciliation deferred to next epoch change")
			return
		}
		// 清理残留 probe-* 任务
		for _, snap := range snapshots {
			if snap.TaskID != "" && strings.HasPrefix(snap.TaskID, "probe-") {
				logger.Warn().
					Str("task_id", snap.TaskID).
					Str("task_instance_id", snap.TaskInstanceID).
					Str("state", string(snap.State)).
					Msg("startup: cleaning up stale probe task from previous session")
				cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 10*time.Second)
				streamMgr.CleanupProbeTask(cleanupCtx, snap.TaskID, snap.TaskInstanceID, snap.DesiredRevision)
				cleanupCancel()
			}
		}

		// ★ P0-FIX (vt-reinstall-recovery, 2026-09-11):
		//   启动时强制对账, 覆盖"events 回调错过"场景:
		//     - worker 在 vision-taskd 重装期间也在重启, events 回调从未触发过
		//     - 这条路径确保 vision-taskd 整体擦除后 worker 启动能立即自愈
		//   判定: 本地有 stream 记录但 vision-taskd 列表为空 → 整体擦除, 走快速通道
		//         否则: 走原有 ReconcileWithVisionTaskd 路径
		if len(snapshots) == 0 {
			streamMgr.OnStartupDetectWipe(syncCtx)
		} else {
			streamMgr.ReconcileWithVisionTaskd(syncCtx, snapshots)
		}
		logger.Info().Int("task_count", len(snapshots)).Bool("vt_wipe_detected", len(snapshots) == 0).
			Msg("startup: initial reconciliation complete (async)")
	}()

	// 11. 创建告警引擎
	alertEngine := alert.NewEngine(cfg.GetHubURL(), dbStore, nodeMgr)
	alertEngine.RegisterCallback(streamMgr)
	alertCtx, alertCancel := context.WithCancel(context.Background())
	alertEngine.Start(alertCtx)

	// 12. 创建搜索处理器
	searchHandler := search.NewHandler(dbStore, vectorMgr, vtClient)
	// 注入 collection 名称（与 EnsureCollection("rivision") 对齐）
	searchHandler.SetVectorCollection(cfg.Vector.Collection)
	// 注入 preview provider（用于 video-preview 接口返回 go2rtc mp4 URL）
	searchHandler.SetPreviewProvider(streamMgr)

	// 12.1 P2 (2026-10-13): 创建关键词+向量混合搜索器
	// P2-C (2026-10-13): 移除 BGE 依赖, query 编码走 vision-taskd.EmbeddingText
	// 收益: 统一向量空间 (CLIP cn-clip-k3), 真正实现"以文搜图"语义检索
	//       无需部署独立 BGE Python 服务, 故障域减少
	hybridSearch := search.NewHybridSearch(dbStore, vectorMgr, vtClient, cfg.Vector.Collection)
	searchHandler.SetHybridSearch(hybridSearch)
	logger.Info().
		Str("query_encoder", "vision-taskd.EmbeddingText(cn-clip-k3)").
		Str("collection", cfg.Vector.Collection).
		Msg("HybridSearch created (P2-C: keyword+CLIP vector RRF fusion, BGE removed)")

	// 12.5 P0-2 (2026-10-13): 全场景周期 VLM 引擎
	// 注意: SceneVLM 已在 line ~352 (Start() 之前) 注入, 这里只打日志
	logger.Info().Bool("enabled", cfg.SceneVLM.Enabled).
		Int("interval_seconds", cfg.SceneVLM.IntervalSeconds).
		Str("text_encoder", "vision-taskd.EmbeddingText(cn-clip-k3)").
		Msg("SceneVLM engine configured (pre-injected)")

	// 12.6 Phase 1 (2026-10-28): Episode 知识层管线.
	//
	//   detections → track.Associate (IoU 跨帧关联) → episode.Consolidate (时间隙切分)
	//   → episodes 表 (status=draft).
	//
	//   为什么放在 Worker 端 (而不是 Hub):
	//     - 数据在 Worker 侧 (1660 万行 detections), 跨网络拉原始帧不可行;
	//     - track 关联是**几何计算**, 必须在数据所在处做;
	//     - Hub 只做"知识消费" (检索 + LLM 表达).
	//
	//   管线**自动周期运行** (增量模式): 由下面的 episodeTicker 驱动.
	//
	// ★ P0 FIX (2026-10-30, bug #episode-pipeline-never-runs):
	//
	//	原实现在这里只创建 pipeline 并**从不调用** Run,
	//	只有运维手动 POST /api/v1/episodes/run 才会生成 Episode.
	//
	//	线上实证 (2026-10-30 审核):
	//	  detections 最新时间戳 = 13:35:41
	//	  episodes   最新时间戳 = 11:36:23   ← 落后 2 小时!
	//	  ⇒ 知识层**停止更新**, 而对话层查的是 detections,
	//	    所以用户感知不到 —— 但 "视频→知识" 这一环事实上是断的.
	//
	//	★ 为什么必须自动跑 (原理):
	//	  Episode 是**派生数据** (derived data), 它必须与 detections 保持同步.
	//	  手工触发 = 依赖人记得做 = 迟早不做.
	//	  自动增量 = watermark 机制保证每次只处理新增数据, 代价可控.
	//
	//	★ 为什么用增量模式 (fullRefresh=false):
	//	  增量模式按 (camera, class) 的 watermark 推进, 稳态每次只处理
	//	  时间窗内新增的 detections. 全量重跑 1700 万行需要数十分钟,
	//	  且会反复重写全部 Episode (写放大) ⇒ 不可接受.
	//
	//	★ 时间窗选择 (lookback) 的原理:
	//	  必须 > 单次 tick 间隔, 否则两次 tick 之间的数据会被漏掉.
	//	  这里 tick=5min, lookback=10min ⇒ 2 倍冗余, 足以容忍单次 tick 失败/超时.
	//	  (幂等性由 UpsertEpisode 保证, 重叠窗口不会产生重复数据.)
	// ★ 交互性策略 / 空间门控走**运行时配置** (2026-11-02).
	//
	//	★ 为什么不再硬编码 (bug #interactive-classes-hardcoded):
	//	  可交互物类别策略与空间距离阈值原先只能改代码 + 重编译 + 重部署.
	//	  ⇒ 场景演进 (新增品类 / 换阈值) 的运维成本极高.
	//	⇒ 现在由 worker_app.yaml 的 [episode] 段提供, 改完重启即可生效.
	//
	//	★ 零值安全: 未配置 ⇒ 与原先的默认值**完全一致**
	//	  (语义类别策略 + 距离阈值 0.25) ⇒ 升级不改变既有行为.
	epCfg, epNarrCfg := episode.ApplyPolicy(episode.PolicyOptions{
		MaxInteractDist:    cfg.Episode.MaxInteractDist,
		HasMaxInteractDist: cfg.Episode.MaxInteractDist != nil,
		AspectRatio:        cfg.Episode.AspectRatio,
		Classes:            cfg.Episode.Interactive.Classes,
		Prefixes:           cfg.Episode.Interactive.Prefixes,
		AllowExtraClasses:  cfg.Episode.Interactive.AllowExtraClasses,
		DisableSemantic:    cfg.Episode.Interactive.DisableSemantic,
		Categories:         taxonomyGroupsFromConfig(cfg.Episode.Interactive.Categories),
	})
	episodePipeline := episode.NewPipeline(dbStore, track.DefaultConfig(), epCfg, nil)
	// ★ 叙事层必须与合并层**用同一份策略** (否则数据自相矛盾),
	//   故用 epCfg 派生的 narrCfg 覆盖 pipeline 的默认值.
	episodePipeline.SetNarratorConfig(epNarrCfg)
	episodeHandler := search.NewEpisodeHandler(dbStore)
	episodeHandler.SetPipeline(episodePipeline)
	maxDist := epCfg.MaxInteractDist
	logger.Info().
		Str("max_interact_dist", strconv.FormatFloat(maxDist, 'f', 4, 64)).
		Str("aspect_ratio", strconv.FormatFloat(epCfg.AspectRatio, 'f', 4, 64)).
		Int("interactive_classes", len(epCfg.Interactive.Classes)).
		Int("interactive_prefixes", len(epCfg.Interactive.Prefixes)).
		Int("taxonomy_groups", len(epCfg.Interactive.TaxonomyOf().Groups)).
		Int("taxonomy_classes", len(epCfg.Interactive.TaxonomyOf().ClassNames())).
		Bool("allow_extra_classes", epCfg.Interactive.AllowExtraClasses).
		Bool("disable_semantic", epCfg.Interactive.DisableSemantic).
		Msg("Episode pipeline created (Phase 1: track association + episode consolidation)")
	// ★ P0 FIX (2026-10-30, bug #episode-pipeline-never-runs): 启动自动调度器.
	//
	//	★ 互斥保护:
	//	  管线一次跑几分钟, 而 tick 是 5 分钟 ⇒ 若上一轮还没跑完,
	//	  直接起下一轮会**并发**写同一批 Episode ⇒ 竞态 + 写放大.
	//	  用 atomic.CompareAndSwap 做单飞 (single-flight) 保护.
	//
	//	★ 失败处理:
	//	  单次失败只记日志, 不退出进程 —— Episode 生成是**旁路**能力,
	//	  不该因为它失败而拖垮检测数据写入 (那才是主链路).
	var episodeRunning atomic.Bool
	episodeTicker := time.NewTicker(5 * time.Minute)
	episodeStopCh := make(chan struct{})

	// ★ P0 FIX (2026-10-30, bug #episode-status-always-draft):
	//
	//	★ 缺陷:
	//	  status 语义修复前生成的历史 Episode 全部是 'draft',
	//	  其中大部分其实叙事完整 (title+summary+actions 齐全).
	//	  ⇒ 它们在按 status 过滤的查询里会被当作"未验证"排除.
	//
	//	★ 为什么在**启动时**做一次, 而不是每轮管线做:
	//	  - 回填是**一次性**的存量修正, 不是持续行为;
	//	  - 判定规则只依赖 Episode 自身数据 ⇒ 结果稳定 ⇒ 做一次就够;
	//	  - 每轮都做是浪费 (虽然幂等).
	//
	//	★ 为什么放在管线启动**之前**:
	//	  让回填尽早生效, 且不占用管线的单飞锁.
	//
	//	★ 失败不致命:
	//	  回填失败只是历史数据状态漂移, 不影响主链路.
	go func() {
		backfillCtx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancel()
		n, err := dbStore.BackfillEpisodeStatus(backfillCtx)
		if err != nil {
			logger.Warn().Err(err).Msg("episode status backfill failed (non-fatal)")
			return
		}
		if n > 0 {
			logger.Info().Int64("episodes", n).
				Msg("episode status backfill done")
		}
	}()

	go func() {
		defer episodeTicker.Stop()
		// 启动后延迟一小会儿再首轮跑: 让 HTTP server 先 listen,
		// 且避开启动期 vision-taskd 尚未就绪的写入洪峰.
		first := true
		for {
			select {
			case <-episodeStopCh:
				return
			case <-episodeTicker.C:
				if first {
					first = false
					continue
				}
				if !episodeRunning.CompareAndSwap(false, true) {
					logger.Warn().Msg("episode pipeline: previous run still in progress, skip this tick")
					continue
				}
				func() {
					defer episodeRunning.Store(false)
					runCtx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
					defer cancel()
					end := time.Now().Unix()
					start := end - 600 // 10 分钟 lookback (2 倍 tick 冗余)
					res, err := episodePipeline.Run(runCtx, start, end, false)
					if err != nil {
						logger.Warn().Err(err).Int64("start", start).Int64("end", end).
							Msg("episode pipeline: scheduled run failed (non-fatal)")
						return
					}
					if res != nil && res.Episodes > 0 {
						logger.Info().Int("episodes", res.Episodes).
							Int("tracks", res.Tracks).Int("frames", res.FramesLoaded).
							Msg("episode pipeline: scheduled run done")
					}
				}()
			}
		}
	}()

	// 13. 创建 HTTP 服务器
	router := gin.New()
	router.Use(gin.Recovery())

	// ★ 管理 API 的服务身份校验 (见 internal/serviceauth):
	//   Worker 的流管理/规则程序/episode/search 等接口默认对局域网开放,
	//   任何能访问 9181 端口的客户端都能停流、删流或改写规则程序.
	//   这里统一要求: 私有网段来源 + (配置了 service_token 时) 共享密钥.
	//   Hub 调用 Worker 时在 pkg/worker/registry.go 中携带同一密钥.
	svcAuth := serviceauth.Require()
	api := router.Group("/api/v1")
	api.Use(svcAuth)

	// 健康检查
	router.GET("/health", func(c *gin.Context) {
		vtState := "disconnected"
		if vtConnected && vtClient != nil && vtClient.IsConnected() {
			vtState = "connected"
			healthCtx, healthCancel := context.WithTimeout(context.Background(), 2*time.Second)
			if h, err := vtClient.GetHealth(healthCtx); err == nil && h != nil {
				vtState = string(h.State)
			}
			healthCancel()
		}
		computeHealthy, computeSize := 0, 0
		if vtClient != nil {
			computeHealthy, computeSize = vtClient.ComputeHealthy()
		}
		c.JSON(http.StatusOK, gin.H{
			"status":   "ok",
			"node_id":  cfg.Worker.NodeID,
			"vt_state": vtState,
			// ★ compute 池健康度 (2026-11-03).
			//
			//	compute 池是"以文搜图"/VLM 描述能力的**唯一依赖**,
			//	但它与 control/events 是**独立连接** ⇒ control 健康不代表 compute 健康.
			//	此前 compute 池损坏时 /health 仍返回 ok ⇒ 故障完全隐形.
			//
			//	now: 池内健康连接数, size: 池大小.
			//	now==0 ⇒ 所有向量/文本生成能力不可用, 运维应立即介入.
		"compute_healthy": computeHealthy,
		"compute_size":    computeSize,
		// ★ 2026-11-04 (bug #binary-version-cannot-be-verified):
		//
		//	暴露构建身份 ⇒ 部署脚本可以**自动校验**部署的是不是预期的构建,
		//	而不是靠人眼看体积/猜.
		//
		//	★ 为什么放在 /health 而不是新开端点:
		//	  /health 已被 systemd/运维脚本/Hub 心跳消费 ⇒ 零额外集成成本.
		"build": buildinfo.Get(),
	})
	})

	// 流管理 API
	// 路由设计说明：
	//   为了避免 gin 1.9.1 的 wildcard 冲突 (如 :id 与 :id.mp4 不能共存)，
	//   wildcard 参数统一命名为 stream_id。
	//
	// ★ 所有管理端点都必须挂在 api 组上 (组上已挂 serviceauth.Require).
	//   曾经这些路由直接注册在根 router 上, 使 api 组的中间件形同虚设:
	//   任何能访问 9181 端口的客户端都能停流/删流/改写规则.
	//   只有 /health 是明确公开的 (运维探活, 不含敏感数据).
	streamRoutes := api.Group("/streams")
	{
		streamRoutes.POST("/receive", streamMgr.HandleReceive)            // Hub 兼容 (Bug #3: 幂等键)
		streamRoutes.POST("/probe/connect", streamMgr.HandleProbeConnect) // 网络连通性（无推理，无资源消耗）
		// P2 FIX: 手动清理孤儿终态任务（Failed/Stopped/Stopping/Deleting）的 REST API
		// 可选参数 task_id（指定清理单个）；空 body = 清理所有孤儿
		// 对应内部逻辑：P0 修复 1 (reconcileLoop 60s tick) 和 P0 修复 2 (事件驱动)
		streamRoutes.POST("/orphan/cleanup", streamMgr.HandleOrphanCleanup)
	}

	// 告警 API
	alarms := api.Group("/alarms")
	{
		alarms.GET("", alertEngine.HandleList)
		alarms.GET("/:id", alertEngine.HandleGet)
	}

	// 搜索 API
	search := api.Group("/search")
	{
		search.POST("", searchHandler.HandleSearch) // FTS 全文搜索 (← Hub 的 /query 也路由到这里)
		// ★ P0 FIX (2026-09-08, bug #anomaly-check-no-results):
		//   Hub resolveEndpoint() 对 sqlite 路由到 "/api/v1/search/query",
		//   但 Worker 只注册了 "/api/v1/search" (主路由).
		//   导致 anomaly_check / summary_search 等走 sqlite 的查询返回 404 → 空结果.
		//   修复: 注册 "/query" 作为 HandleSearch 的别名路由 (同一 handler).
		search.POST("/query", searchHandler.HandleSearch)          // SQLite 查询 (Hub 路由别名)
		search.POST("/vector", searchHandler.HandleVectorSearch)   // 向量搜索 (以文搜图/以图搜图)
		search.POST("/similar", searchHandler.HandleSimilarImages) // 相似图片搜索
		search.POST("/hybrid", searchHandler.HandleHybridSearch)   // P2 关键词+向量混合搜索
		// ★ P0 FIX (2026-09-04, bug #video-preview-not-found):
		//   视频预览接口：前端点击搜索结果时调用，返回 go2rtc mp4 片段 URL。
		//   Hub 端通过 GetWorkerByDetection 路由到持有该 detection 的 worker，
		//   再转发到本端点。Worker 端查 SQLite 获取 detection 详情和 stream 信息，
		//   通过 previewProvider (streamMgr) 获取 go2rtc 播放 URL。
		search.GET("/video-preview/:id", searchHandler.HandleVideoPreview)
	}

	// ★ P0 FIX (2026-10-16, bug #report-empty):
	//   单独路径 /api/v1/detections/aggregate, 不放在 /search 下,
	//   因为这是"统计"而非"搜索结果分页", 语义独立.
	//   1 条 SQL 算 6 个聚合维度, ReportAgent 直接拿 total 而非 1000 条假数据.
	api.POST("/detections/aggregate", searchHandler.HandleAggregate)

	// ★ v2.0 WP8 (契约 §9.5.1): detection 游标分页拉取.
	//
	//	用途: Hub 按摄像头分批拉取 detection, 用于构建 Episode.
	//	契约 §9.5 已决定 Episode 最终归 Hub, 但 Worker 仍持有原始 detection
	//	⇒ 需要这个端点把数据"给"到 Hub.
	//
	//	★ 为什么用游标而不是 offset:
	//	  detection 是持续写入的 (视频流), Hub 拉取期间新数据不断进来.
	//	  OFFSET 在并发写入下会漏行/重复行; 游标 (keyset) 与写入无关 ⇒ 稳定.
	api.POST("/detections/page", searchHandler.HandleDetectionsPage)

	// ★ Phase 1 (2026-10-28): Episode 知识层 API (契约 §1.3).
	//
	//   端点语义:
	//     GET  /api/v1/episodes            列出 Episode (按摄像头/时间窗过滤, 相交语义)
	//     GET  /api/v1/episodes/search     按关键词检索 Episode (v2.0 WP1-d)
	//     GET  /api/v1/episodes/:id        取单条 Episode
	//     GET  /api/v1/episodes/stats      各状态计数 (验收用)
	//     POST /api/v1/episodes/run        手动触发一轮 Episode 生成 (幂等)
	//
	//   为什么是 GET 而非 POST: Episode 是**只读派生数据**, 语义上是资源查询.
	//   唯一改变状态的端点是 /run, 用 POST.
	//
	//   ★ 路由顺序 (gin 静态段优先于参数段, 但显式声明更清晰):
	//     /search 必须**先于** /:id 注册, 否则 "search" 会被当作 id.
	episodes := api.Group("/episodes")
	{
		episodes.GET("", episodeHandler.HandleListEpisodes)
		episodes.GET("/stats", episodeHandler.HandleEpisodeStats)
		// ★ 2026-11-02 新增: 时间窗聚合 (支撑报表环比).
		//   ★ 路由顺序: 必须**先于** /:id 注册, 否则 "stats" 会被当作 id.
		episodes.GET("/stats/window", episodeHandler.HandleEpisodeWindowStats)
		episodes.GET("/search", episodeHandler.HandleSearchEpisodes)
		episodes.GET("/:id", episodeHandler.HandleGetEpisode)
		episodes.POST("/run", episodeHandler.HandleRunEpisodePipeline)
	}

	// ★ Worker 协议 v2 (2026-11-06): 规则程序端点.
	//
	//   退役设计: Hub 编译 CEL → 下发字符串 → Worker 再编译一次 CEL.
	//             两份编译器语义不一致 (8 组字段/操作符对含义不同), 规则
	//             在 Hub 预览为"不命中"却在边缘触发.
	//   v2 设计: 控制面**唯一**编译 AST → 下发程序 → 边缘只求值.
	//
	//   端点语义:
	//     POST /api/v1/rules/eval         对给定程序 + 环境求值 (预览)
	//     POST /api/v1/rules/program      下发编译好的规则程序 (幂等, 按版本)
	//     GET  /api/v1/rules/programs     列出边缘持有的全部程序
	//     GET  /api/v1/rules/programs/:id  取单条程序
	//     GET  /api/v1/rules/programs/count 程序条数 (下发落地的确认手段)
	//
	//   ★ 路由顺序: /count 必须**先于** /:rule_id 注册, 否则 "count"
	//     会被当作 rule_id.
	rules := api.Group("/rules")
	{
		rules.POST("/eval", ruleProgHandler.HandleEval)
		rules.POST("/program", ruleProgHandler.HandleAssign)
		rules.GET("/programs", ruleProgHandler.HandleList)
		rules.GET("/programs/count", ruleProgHandler.HandleCount)
		rules.GET("/programs/:rule_id", ruleProgHandler.HandleGet)
	}

	// 流管理 API (CRUD)
	api.POST("/streams", streamMgr.HandleCreate) // 内部使用
	api.GET("/streams", streamMgr.HandleList)
	api.GET("/streams/:stream_id", streamMgr.HandleGet)
	api.DELETE("/streams/:stream_id", streamMgr.HandleDelete)
	api.POST("/streams/:stream_id/start", streamMgr.HandleStart)
	api.POST("/streams/:stream_id/stop", streamMgr.HandleStop)

	// P0 FIX (2026-09-04, bug #alerts-no-thumbnails):
	//   Hub 通过 /api/v1/alerts/:id/thumbnail 代理告警缩略图,
	//   Hub 转发请求到本端点 /api/v1/thumbnail?path=<local_path>,
	//   本端点读取本地文件并流式返回. thumbnail_handler.go 已有路径白名单防 directory traversal.
	api.GET("/thumbnail", streamMgr.HandleThumbnail)

	// P2-C (2026-10-13): scene_descriptions backfill endpoint
	// POST /api/v1/scene/backfill  从 alarms 表同步 VLM 描述到 scene_descriptions
	api.POST("/scene/backfill", func(c *gin.Context) {
		var req struct {
			BatchSize int `json:"batch_size"`
		}
		_ = c.ShouldBindJSON(&req) // 允许空 body
		if req.BatchSize <= 0 {
			req.BatchSize = 500
		}
		// backfill 可能耗时, 10 分钟超时
		bctx, bcancel := context.WithTimeout(c.Request.Context(), 10*time.Minute)
		defer bcancel()
		n, err := dbStore.BackfillSceneDescriptionsFromAlarms(bctx, req.BatchSize)
		if err != nil {
			c.JSON(500, gin.H{"error": err.Error(), "inserted": n})
			return
		}
		c.JSON(200, gin.H{
			"status":   "ok",
			"inserted": n,
			"note":     "backfill: alarms.description -> scene_descriptions",
		})
	})

	// 流播放 API (代理到 go2rtc)
	// 使用 query 参数形式避免 gin 1.9.1 wildcard.suffix 冲突:
	//   GET /api/v1/streams/playback?stream_id=xxx      -> 返回所有播放 URLs
	//   GET /api/v1/streams/playback/mp4?stream_id=xxx -> 返回 MP4 URL
	//   GET /api/v1/streams/playback/ws?stream_id=xxx  -> 返回 WS URL
	//   GET /api/v1/streams/playback/flv?stream_id=xxx -> 返回 FLV URL
	//   GET /api/v1/streams/playback/hls?stream_id=xxx -> 返回 HLS URL
	playback := api.Group("/streams/playback")
	{
		playback.GET("", streamMgr.HandleGetPlayback) // 默认（返回所有 URL）
		playback.GET("/mp4", streamMgr.HandleStreamMP4)
		playback.GET("/ws", streamMgr.HandleStreamWS)
		playback.GET("/flv", streamMgr.HandleStreamFLV)
		playback.GET("/hls", streamMgr.HandleStreamHLS)
	}

	// go2rtc 状态 API
	api.GET("/go2rtc/streams", streamMgr.HandleGo2RTCStreams)
	api.GET("/go2rtc/health", streamMgr.HandleGo2RTHealth)

	// 14. 启动 Prometheus 指标服务器
	if cfg.Metrics.Enabled {
		go func() {
			mux := http.NewServeMux()
			mux.Handle(cfg.Metrics.Path, promhttp.Handler())
			addr := cfg.GetMetricsAddr()
			logger.Info().Str("addr", addr).Msg("metrics server starting")
			if err := http.ListenAndServe(addr, mux); err != nil {
				logger.Error().Err(err).Msg("metrics server error")
			}
		}()
	}

	// 15. 启动 HTTP 服务器
	// P0-FIX (2026-08-26): 改为同步启动 (ListenAndServe 放进 goroutine, 但主流程
	//   等 listen 真正就绪后才继续). 否则 Hub 在 NodeRegister handler 中同步调
	//   AutoDispatchCameras → SendStreamRequest 时, 我们的 POST /api/v1/streams/receive
	//   还没 listen, dispatch 静默失败, worker 重启后 go2rtc 没 producer 重建.
	server := &http.Server{
		Handler: router,
	}
	listenReady := make(chan struct{})
	go func() {
		logger.Info().Str("addr", cfg.GetServerAddr()).Msg("HTTP server starting")
		// Listen first, signal ready, then start serving.
		ln, lnErr := net.Listen("tcp", cfg.GetServerAddr())
		if lnErr != nil {
			logger.Fatal().Err(lnErr).Msg("HTTP listen failed")
			close(listenReady)
			return
		}
		close(listenReady)
		if err := server.Serve(ln); err != nil && err != http.ErrServerClosed {
			logger.Fatal().Err(err).Msg("HTTP server error")
		}
	}()

	// 等待 HTTP server 真正 listen
	<-listenReady
	logger.Info().Msg("HTTP server ready to accept connections")

	// 15.5 注册 Hub (此时 HTTP server 已在 listen, Hub dispatch 不会 connection refused)
	if err := nodeMgr.Start(); err != nil {
		logger.Warn().Err(err).Msg("failed to register with Hub; will retry via heartbeat")
	}

	// P0 FIX (2026-09-11): 周期 StatusReport 上报 — 让 Hub 实时知道 worker 端 stream.Status.
	// 原因: 用户报告"添加摄像头失败，刷新后正常"——Hub dispatch 成功后写 camera.Status="online",
	//       但 worker 后台 StartStream 失败时 stream.Status 进入 Reconciling/Error/Orphaned,
	//       Hub 永远不知道。导致前端摄像头列表显示 online 但拉流失败。
	//       ReportStatus 函数已实现但从未被调用 (status 死在代码库 1+ 年)。
	// 改为: 5s 一次上报所有 stream.Status, Hub 收到后同步更新 StreamAssignment.Status,
	//       前端可在 NPU 面板 / 摄像头列表实时看到状态变化。
	go func() {
		ticker := time.NewTicker(5 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-streamCtx.Done():
				return
			case <-ticker.C:
				streams := streamMgr.ListStreams()
				if len(streams) == 0 {
					continue
				}
				infos := make([]node.StreamStatusInfo, 0, len(streams))
				for _, s := range streams {
					infos = append(infos, node.StreamStatusInfo{
						StreamID: s.ID,
						CameraID: s.CameraID,
						Status:   string(s.Status),
						FPS:      0, // TODO: 从 metrics collector 拉
					})
				}
				report := &node.StatusReportRequest{
					NodeID:    nodeMgr.GetNodeID(),
					Streams:   infos,
					Timestamp: time.Now().Unix(),
				}
				reportCtx, cancel := context.WithTimeout(streamCtx, 5*time.Second)
				if err := nodeMgr.ReportStatus(reportCtx, report); err != nil {
					logger.Debug().Err(err).Msg("StatusReport: failed; will retry next tick")
				}
				cancel()
			}
		}
	}()

	// 16. 等待信号
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
	<-sigCh

	logger.Info().Msg("shutting down...")

	// 17. 优雅关闭

	// P0 FIX: 关闭顺序: 先停接新 HTTP 请求, 再从 go2rtc 移除 stream, 最后停 go2rtc 子进程.
	// 同时不再 Stop+Delete vision-taskd 端的 task —— worker 重启/升级不应导致 vision-taskd
	// 重建 task (重建会重新初始化 MPP 解码器, 加剧 vdec crash 循环). vision-taskd 端的 task
	// 由其 30s lease 自然过期, 或运维清理. worker 重启后通过 ListTasks 对账自动恢复.
	// 删除 vision-taskd task 是 HandleDelete API (显式 DELETE /api/v1/streams/:id) 的职责.

	// 1. 停接新 HTTP 请求 (允许进行中请求完成), 30s 超时.
	//
	// ★★★ P0 FIX (2026-11-04, bug #shutdown-timeout-restart-loop):
	//
	//	**必须先通知存储层进入关停状态, 再关 HTTP**:
	//
	//	  `server.Shutdown(ctx30s)` 会**等待所有在途请求结束**.
	//	  而在途的读请求 (search / aggregate) 允许跑满 120s
	//	  (defaultReadQueryTimeout) ⇒ 30s 必然超时 ⇒ SIGKILL
	//	  ⇒ "Failed with result 'timeout'" ⇒ Restart=on-failure ⇒ **崩溃循环**.
	//
	//	  实测 (2026-11-04, 70 节点): 20 分钟内重启 4 次
	//	  (13:46 / 13:59 / 14:02 / 14:06), 每次都是
	//	  "shutdown: HTTP server shutdown error (context deadline exceeded)".
	//
	//	  dbStore.BeginShutdown() 会取消存储层的可取消根 context:
	//	    - 在途读查询立即返回 context.Canceled ⇒ HTTP handler 立刻返回;
	//	    - 维护任务 (TTL 清理) 立即中止 ⇒ 写锁立即释放;
	//	  ⇒ HTTP 关停从"最长 120s"变成"毫秒级".
	//
	//	★ 为什么可以直接中止而不等查询跑完:
	//	  读查询是纯读 (无副作用), 维护任务按 timestamp 口径清理是**幂等**的
	//	  (中断只是没删完, 下轮继续). ⇒ 中止是安全的.
	dbStore.BeginShutdown()

	httpShutdownCtx, httpShutdownCancel := context.WithTimeout(context.Background(), 30*time.Second)
	if err := server.Shutdown(httpShutdownCtx); err != nil {
		logger.Error().Err(err).Msg("shutdown: HTTP server shutdown error")
	}
	httpShutdownCancel()

	// 2. 从 go2rtc 移除所有本地 stream —— 让浏览器断流 (避免浏览器看到 502). 并发执行
	// (go2rtc REST API 端是单线程接收, 但并发请求可显著降低总耗时).
	streams := streamMgr.ListStreams()
	if relayClient != nil && len(streams) > 0 {
		removeCtx, removeCancel := context.WithTimeout(context.Background(), 30*time.Second)
		removeWg := sync.WaitGroup{}
		for _, s := range streams {
			removeWg.Add(1)
			go func(streamID string) {
				defer removeWg.Done()
				if err := relayClient.RemoveStream(removeCtx, streamID); err != nil {
					logger.Warn().Err(err).Str("stream_id", streamID).
						Msg("shutdown: remove stream from go2rtc failed (stream may already be gone)")
				} else {
					logger.Debug().Str("stream_id", streamID).Msg("shutdown: removed stream from go2rtc")
				}
			}(s.ID)
		}
		removeDone := make(chan struct{})
		go func() { removeWg.Wait(); close(removeDone) }()
		select {
		case <-removeDone:
			logger.Info().Int("stream_count", len(streams)).Msg("shutdown: all streams removed from go2rtc")
		case <-removeCtx.Done():
			logger.Warn().Msg("shutdown: go2rtc stream cleanup timed out; proceeding")
		}
		removeCancel()
	}

	metricsCancel()
	vtHealthCancel()
	close(vtHealthStopCh)
	alertCancel()
	streamCancel()
	// ★ P0 FIX (2026-10-30, bug #episode-pipeline-never-runs): 停掉 Episode 调度器.
	close(episodeStopCh)
	// 3. 停止 go2rtc 子进程 (GortsplibRelay 优雅关闭).
	if relayClient != nil {
		relayShutdownCtx, relayShutdownCancel := context.WithTimeout(context.Background(), 10*time.Second)
		if err := relayClient.Stop(relayShutdownCtx); err != nil {
			logger.Warn().Err(err).Msg("go2rtc stop error")
		}
		relayShutdownCancel()
	}
	nodeMgr.Stop()

	vtClient.Disconnect()

	logger.Info().Msg("shutdown complete")
}

// connectVisionTaskWithRetry 连接 vision-taskd，包含 lease acquire 重试
// 当 controller.acquire 返回 ControllerBusy 时（通常因为前一次进程的租约尚未过期），
// 退避后重新连接并重试，避免 worker 在 stale lease 阻塞时直接 fatal。
func connectVisionTaskWithRetry(client *visiontask.Client, totalTimeout time.Duration) error {
	deadline := time.Now().Add(totalTimeout)
	backoff := 5 * time.Second
	attempt := 0

	os.Stderr.WriteString(fmt.Sprintf("[vt.retry] starting connect with retry, total_timeout=%s\n", totalTimeout))

	for {
		attempt++
		os.Stderr.WriteString(fmt.Sprintf("[vt.retry] attempt #%d, calling Connect()\n", attempt))

		// 每次 attempt 给 Connect 调用 35 秒（足够 hello + subscribe + acquire lease）
		ctx, cancel := context.WithTimeout(context.Background(), 35*time.Second)
		err := client.Connect(ctx)
		cancel()

		if err == nil {
			os.Stderr.WriteString(fmt.Sprintf("[vt.retry] success on attempt #%d\n", attempt))
			if attempt > 1 {
				logger.Info().Int("attempt", attempt).Msg("vision-taskd connected after retries")
			}
			return nil
		}

		errStr := err.Error()
		os.Stderr.WriteString(fmt.Sprintf("[vt.retry] attempt #%d failed: %v\n", attempt, err))

		// 只对 ControllerBusy / lease 相关错误进行重试
		if !strings.Contains(errStr, "ControllerBusy") &&
			!strings.Contains(errStr, "another controller holds") &&
			!strings.Contains(errStr, "acquire lease") &&
			!strings.Contains(errStr, "read tcp") {
			return err
		}

		if time.Now().After(deadline) {
			return fmt.Errorf("connect vision-taskd timed out after %s, last error: %w", totalTimeout, err)
		}

		wait := backoff
		logger.Warn().Err(err).Int("attempt", attempt).Dur("wait", wait).
			Msg("vision-taskd connect failed (likely stale lease); retrying after backoff")
		os.Stderr.WriteString(fmt.Sprintf("[vt.retry] sleeping %s then calling Reconnect()\n", wait))
		time.Sleep(wait)

		// 重新连接：先断开再重连
		os.Stderr.WriteString("[vt.retry] calling Reconnect()\n")
		reconnectCtx, reconnectCancel := context.WithTimeout(context.Background(), 35*time.Second)
		if rerr := client.Reconnect(reconnectCtx); rerr != nil {
			os.Stderr.WriteString(fmt.Sprintf("[vt.retry] reconnect failed: %v (will continue loop)\n", rerr))
			logger.Debug().Err(rerr).Msg("reconnect failed (will retry full connect)")
		}
		reconnectCancel()
	}
}

// waitForVisionTaskReady 等待 vtClient 进入 connected 且 vision-taskd 返回 Ready 状态。
// 用于主流程短暂等待 vision-taskd 就绪（最多 timeout）。
// 超时则返回错误，由调用方决定是否降级运行。
func waitForVisionTaskReady(ctx context.Context, client *visiontask.Client) error {
	deadline := time.Now().Add(30 * time.Second)
	if ctxDeadline, ok := ctx.Deadline(); ok {
		deadline = ctxDeadline
	}
	ticker := time.NewTicker(1 * time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return fmt.Errorf("waited for vision-taskd: %w", ctx.Err())
		case <-ticker.C:
			if !client.IsConnected() {
				continue
			}
			healthCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
			health, err := client.GetHealth(healthCtx)
			cancel()
			if err != nil {
				continue
			}
			if health.State == "Ready" {
				return nil
			}
			// Connected 但非 Ready，继续等待
			if time.Now().Before(deadline) {
				continue
			}
		}
		// 如果已超时
		if time.Now().After(deadline) {
			return fmt.Errorf("vision-taskd not ready within timeout (still connected=%v)",
				client.IsConnected())
		}
	}
}

// visionTaskHealthMonitor 定期监控 vision-taskd 健康状态
func visionTaskHealthMonitor(ctx context.Context, client *visiontask.Client, stopCh chan struct{}) {
	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()

	consecutiveFailures := 0
	const maxConsecutiveFailures = 3

	for {
		select {
		case <-ctx.Done():
			logger.Info().Msg("vision-taskd health monitor stopped")
			return
		case <-stopCh:
			return
		case <-ticker.C:
			healthCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
			health, err := client.GetHealth(healthCtx)
			cancel()

			if err != nil {
				consecutiveFailures++
				logger.Warn().
					Err(err).
					Int("attempt", consecutiveFailures).
					Int("max_attempts", maxConsecutiveFailures).
					Msg("vision-taskd health check failed")

				if consecutiveFailures >= maxConsecutiveFailures {
					logger.Error().
						Int("failures", consecutiveFailures).
						Msg("vision-taskd unhealthy, triggering reconnect")
					// 触发重连
					reconnectCtx, reconnectCancel := context.WithTimeout(context.Background(), 30*time.Second)
					if err := client.Reconnect(reconnectCtx); err != nil {
						logger.Error().Err(err).Msg("vision-taskd reconnect failed")
					} else {
						logger.Info().Msg("vision-taskd reconnected successfully")
					}
					reconnectCancel()
					consecutiveFailures = 0
				}
				continue
			}

			consecutiveFailures = 0

			// 检查状态
			if health.State != "Ready" {
				logger.Warn().
					Str("state", health.State).
					Int("task_count", health.TaskCount).
					Msg("vision-taskd not ready")
			}
		}
	}
}

// loadConfig 加载配置文件
// 查找顺序:
//  1. -config <path> 显式指定
//  2. ./config/worker_app.yaml      (v3 标准)
//  3. ./config/worker.yaml          (v2 兼容)
//  4. ../config/worker_app.yaml     (打包后, 从 bin/ 启动)
//  5. ../config/worker.yaml         (v2 兼容)
//  6. /etc/rivision/worker.yaml     (系统级约定)
//
// 全部找不到时退回 DefaultConfig() + env 覆盖
func loadConfig(explicitPath string) (*config.Config, error) {
	if explicitPath != "" {
		cfg, err := config.Load(explicitPath)
		if err != nil {
			return nil, fmt.Errorf("load %s: %w", explicitPath, err)
		}
		fmt.Fprintf(os.Stderr, "[worker] config loaded (explicit): %s\n", explicitPath)
		return cfg, nil
	}

	candidates := []string{
		"config/worker_app.yaml",
		"config/worker.yaml",
		"../config/worker_app.yaml",
		"../config/worker.yaml",
		"/etc/rivision/worker.yaml",
	}
	for _, p := range candidates {
		if _, err := os.Stat(p); err == nil {
			cfg, err := config.Load(p)
			if err != nil {
				return nil, fmt.Errorf("load %s: %w", p, err)
			}
			fmt.Fprintf(os.Stderr, "[worker] config loaded: %s\n", p)
			return cfg, nil
		}
	}

	fmt.Fprintln(os.Stderr, "[worker] no config found, using DefaultConfig() + env overrides")
	// 缺省配置; 环境变量覆盖已由 config.DefaultConfig() 内部处理
	return config.DefaultConfig(), nil
}
