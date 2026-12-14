/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    gortsplib_relay.go
 * @Package   :    relay
 * @Brief     :    go2rtc 媒体 relay 封装，处理 GB28181/RTSP/ONVIF 媒体流转换
 * @Component :    Media Relay
 * @Backend   :    go2rtc binary sidecar (https://github.com/AlexxIT/go2rtc)
 *
 * @Architecture:
 *   - go2rtc 负责底层 RTSP/RTP/RTCP 协议处理
 *   - 本模块负责进程管理和 API 控制
 *   - GB28181 RTP → go2rtc → 本地 RTSP URL → vision-taskd (AI 推理)
 *
 * @Features:
 *   - 子进程生命周期管理
 *   - 流动态添加/移除 (via go2rtc API)
 *   - 本地 RTSP 服务器 (vision-taskd 拉流端点)
 *   - HLS 输出支持 (可选)
 *
 * @Why go2rtc:
 *   - GB28181 RTP-PS → H.264/H.265 Annex-B 转换
 *   - RTCP RTCP RR 反馈处理
 *   - 多协议统一入口
 *
 * @See Also:
 *   - Source: internal/stream/source/source.go
 *   - pion/gortsplib: https://github.com/pion/interceptor
 *------------------------------------------------------------------------------
 */

// Package relay contains the media-relay controller for worker_app.
//
// worker_app is a pure Go service; it intentionally does *not* implement the
// RTSP / RTP / RTCP wire protocols itself.  Instead it embeds and supervises
// a go2rtc binary (https://github.com/AlexxIT/go2rtc) which is built on top
// of pion/gortsplib.  go2rtc owns:
//
//   - the local RTSP server that vision-taskd pulls from
//   - the UDP RTP receiver used by GB28181 sources
//   - the HTTP API used to manage streams dynamically
//
// GortsplibRelay is the Go-side wrapper that:
//
//   - spawns / supervises the go2rtc subprocess
//   - exposes AddStream / RemoveStream to source.Source implementations
//   - serves health/metrics over the same HTTP port the manager already uses
//
// Why go2rtc instead of pulling in pion/gortsplib directly?
//
//   - We need GB28181 RTP-PS → Annex-B H.264 / H.265 conversion, RTCP RR,
//     SDP generation, RTSP keepalive, ONVIF media URI resolution, HLS
//     packaging and a half-dozen edge cases.  Re-implementing those is
//     several engineer-months of work and would have to track upstream
//     gortsplib forever.
//   - go2rtc is the de-facto open-source answer for "RTSP relay in 2026"
//     and it is already vendored as a sidecar binary in this project.
//   - The binary is small (<20MB), pure-Go plus FFmpeg, no kernel modules.
//
// Failure modes:
//
//   - The binary is missing on the host.  We log a clear error and the relay
//     remains in a "degraded" state; the rest of worker_app keeps running.
//     Streams will fail to start, but the manager's /health endpoint still
//     responds 200 so a load balancer does not yank the node.
//   - The binary exits unexpectedly.  We restart it with exponential
//     backoff (1s, 2s, 4s, ... up to 30s) until it stays up for 60s.
//   - The HTTP API hangs.  Each AddStream / RemoveStream is wrapped in a
//     context with a 10s deadline; failures are surfaced to the caller
//     which will mark the source unhealthy.
package relay

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	neturl "net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/rivision/rivision_worker/worker_app/pkg/logger"
	"github.com/rs/zerolog"
)

// RelayClient is the unified interface for go2rtc management.
//
// Both GortsplibRelay (worker_app-managed) and go2rtc.Client (HTTP-only)
// satisfy this interface.  stream.Manager uses this interface so it is
// agnostic to how go2rtc is managed (embedded subprocess vs. external service).
type RelayClient interface {
	// Start launches the go2rtc subprocess (for embedded mode).
	// For HTTP-only mode (go2rtc.Client), this is a no-op.
	Start(ctx context.Context) error
	// Stop terminates the go2rtc subprocess (for embedded mode).
	// For HTTP-only mode, this is a no-op.
	Stop(ctx context.Context) error
	// Running reports whether go2rtc is up and ready.
	Running() bool
	// IsAvailable reports whether the go2rtc HTTP API is reachable.
	// Always true for embedded mode (Start blocks until ready).
	IsAvailable() bool
	// AddStream registers a source with go2rtc and returns the local RTSP URL.
	// Both embedded and HTTP-only modes call the same go2rtc REST API.
	AddStream(ctx context.Context, name string, spec ProducerSpec) (localRTSPURL string, err error)
	// RemoveStream removes a stream from go2rtc.
	RemoveStream(ctx context.Context, name string) error
	// GetStreamURL returns the browser-accessible URL for a stream.
	GetStreamURL(name, protocol string) string
	// GetAPIURL returns the go2rtc HTTP API base URL.
	GetAPIURL() string
	// GetRTSPPort returns the RTSP port go2rtc is listening on.
	GetRTSPPort() int
	// GetExternalURL returns the externally accessible URL (for browser).
	GetExternalURL() string
	// GetStreams returns all registered streams.
	GetStreams() (map[string]*StreamInfo, error)
	// ListStreams returns registered stream names.
	ListStreams() []string
	// SetOnRestart 注册 go2rtc 子进程重启回调。
	// 当内嵌 go2rtc 因崩溃被 supervise() 自动重启后, 触发此回调通知 Manager.
	// 回调内不应持有 Manager 锁 (由调用方负责). 回调可能并发触发, 由调用方去重.
	// 对外部 go2rtc (HTTP-only 模式) 是 no-op.
	SetOnRestart(cb func())
	// Close releases resources.
	Close() error
}

// Config bundles every knob GortsplibRelay needs.
type Config struct {
	// BinaryPath is the path to the go2rtc executable.  "" means
	// "search $PATH and then ./third_party/go2rtc/go2rtc".
	BinaryPath string

	// APIPort is the port go2rtc exposes its HTTP control API on.
	APIPort int

	// RTSPPort is the local port go2rtc listens on for inbound RTSP
	// connections from vision-taskd.
	RTSPPort int

	// HLSPath is where go2rtc stores HLS segments.  "" disables HLS.
	HLSPath string

	// LogLevel is the go2rtc log level (panic, fatal, error, warn, info, debug, trace).
	LogLevel string

	// ExtraArgs is appended verbatim to the go2rtc command line.
	ExtraArgs []string
}

// ProducerSpec is the relay-agnostic description of how to feed bytes into
// the relay.  Defined here in the relay package so we don't create an import
// cycle with the source package.
type ProducerSpec struct {
	// Kind is "udp", "rtsp", "file", or "exec".
	Kind string `json:"kind"`
	// URL is the producer URL, e.g. "udp://0.0.0.0:15060" for GB28181 or
	// "rtsp://user:pass@10.0.0.5:554/Streaming/Channels/101" for RTSP.
	URL string `json:"url"`
	// Transport is the RTP transport ("udp", "tcp", "http").  Empty for UDP.
	Transport string `json:"transport,omitempty"`
	// Latency is the buffer size hint, e.g. 200ms.  Zero leaves go2rtc default.
	Latency time.Duration `json:"latency,omitempty"`
}

// GortsplibRelay owns the go2rtc subprocess and the HTTP client used to talk
// to it.
//
//go:generate stringer -type=StreamState -linecomment
type GortsplibRelay struct {
	cfg     Config
	mu      sync.Mutex
	cmd     *exec.Cmd
	running atomic.Bool

	httpClient *http.Client
	apiBase    string // http://127.0.0.1:{APIPort}

	// Config file management - go2rtc v1.9.14 requires config file for streams
	configFileName string
	configTemplate string

	streamMu sync.RWMutex
	streams  map[string]*streamState // streamName -> state

	stopCh chan struct{}
	doneCh chan struct{}
	// supervising 表示 supervise() 协程已启动; 只有它运行过 doneCh 才会关闭.
	supervising atomic.Bool

	log zerolog.Logger

	// reloading flag prevents supervise() from restarting during reloadConfig().
	// supervise() checks this BEFORE building a new command; reloadConfig() sets
	// it before killing the old process and clears it after the new one is ready.
	reloading atomic.Bool

	// onRestart 回调。supervise() 在子进程自动重启成功后调用, 用于通知 Manager 触发 reconcile.
	// 重启时 r.streams 已被清空, 回调触发后 Manager 会重新 AddStream 所有 Running 流.
	onRestart atomic.Pointer[func()]
}

type streamState struct {
	Name      string
	LocalURL  string
	StartedAt time.Time
	Producer  ProducerSpec
}

// New constructs the relay.  It does NOT start the subprocess; call Start.
func New(cfg Config) (*GortsplibRelay, error) {
	if cfg.APIPort == 0 {
		cfg.APIPort = 1984
	}
	if cfg.RTSPPort == 0 {
		cfg.RTSPPort = 18554
	}
	if cfg.LogLevel == "" {
		cfg.LogLevel = "info"
	}

	binary := cfg.BinaryPath
	if binary == "" {
		binary = resolveBinary()
	}
	if binary == "" {
		logger.Warn().Msg("go2rtc binary not found; relay will run in degraded mode")
	}

	// Build config template (will be populated with streams dynamically)
	configTemplate := buildConfigTemplate(cfg.APIPort, cfg.RTSPPort, cfg.HLSPath, cfg.LogLevel)

	// Create initial config file with empty streams
	configFile, err := os.CreateTemp("", "go2rtc-*.yaml")
	if err != nil {
		return nil, fmt.Errorf("create temp config file: %w", err)
	}
	configFileName := configFile.Name()
	if _, err := configFile.WriteString(configTemplate); err != nil {
		configFile.Close()
		os.Remove(configFileName)
		return nil, fmt.Errorf("write initial config: %w", err)
	}
	configFile.Close()

	r := &GortsplibRelay{
		cfg:     cfg,
		log:     logger.WithField("relay", "gortsplib_relay"),
		apiBase: fmt.Sprintf("http://127.0.0.1:%d", cfg.APIPort),
		httpClient: &http.Client{
			Timeout: 10 * time.Second,
		},
		configFileName: configFileName,
		configTemplate: configTemplate,
		streams:        make(map[string]*streamState),
		stopCh:         make(chan struct{}),
		doneCh:         make(chan struct{}),
	}

	if binary != "" {
		cmd, err := buildCommand(binary, configFileName)
		if err != nil {
			return nil, fmt.Errorf("build go2rtc command: %w", err)
		}
		r.cmd = cmd
	}

	return r, nil
}

// resolveBinary tries common locations for the go2rtc binary.
func resolveBinary() string {
	if p, err := exec.LookPath("go2rtc"); err == nil {
		return p
	}
	// Fallback: derive binary path from the worker_app executable location.
	// worker_app is at /opt/rivision/rivision-worker/bin/worker_app, so
	// go2rtc is at /opt/rivision/rivision-worker/bin/go2rtc.
	if execPath, err := os.Executable(); err == nil {
		execDir := filepath.Dir(execPath)
		go2rtcPath := filepath.Join(execDir, "go2rtc")
		if _, err := os.Stat(go2rtcPath); err == nil {
			return go2rtcPath
		}
	}
	candidates := []string{
		"/opt/rivision/rivision-worker/bin/go2rtc",
		"./third_party/go2rtc/go2rtc",
		"./bin/go2rtc",
		"/usr/local/bin/go2rtc",
		"/usr/bin/go2rtc",
	}
	for _, c := range candidates {
		if _, err := os.Stat(c); err == nil {
			return c
		}
	}
	return ""
}

// buildConfigTemplate generates the base YAML config without streams section.
func buildConfigTemplate(apiPort, rtspPort int, hlsPath, logLevel string) string {
	cfg := fmt.Sprintf("api:\n  listen: :%d\n", apiPort)
	if rtspPort != 0 {
		cfg += fmt.Sprintf("rtsp:\n  listen: 0.0.0.0:%d\n", rtspPort)
	}
	if hlsPath != "" {
		cfg += fmt.Sprintf("hls:\n  dir: %s\n", hlsPath)
	}
	if logLevel != "" {
		cfg += fmt.Sprintf("log:\n  level: %s\n", logLevel)
	}
	return cfg
}

// buildCommand assembles the *exec.Cmd for go2rtc with a config file.
// NOTE: go2rtc v1.9.14 does NOT support dynamic stream management via REST API.
// Streams must be defined in the config file. We use config file + SIGHUP for hot-reload.
func buildCommand(binary, configFileName string) (*exec.Cmd, error) {
	args := []string{"-c", configFileName}
	cmd := exec.Command(binary, args...)
	cmd.Stdout = io.Discard
	cmd.Stderr = io.Discard
	return cmd, nil
}

// reloadConfig hot-reloads go2rtc config WITHOUT killing the process.
//
// P1 修复 (2026-08-17): 之前 reloadConfig() 强制 kill+restart go2rtc, 这会断开所有现有
//
//	浏览器 → go2rtc → vision-taskd 的 RTSP/MSE 连接。用户在浏览器播放视频时, 后台
//	ReceiveStream 新调度一个摄像头 → manager.go 调 AddStream → reloadConfig →
//	kill go2rtc → 浏览器连接断开 → 出现 1006 重连循环。
//
// 现代 go2rtc (>= 1.9.0) 支持:
//   - PUT    /api/streams?name=X&src=Y   添加 stream (持久化到 config)
//   - DELETE /api/streams?src=X          删除 stream
//   - GET    /api/streams                列出所有 stream
//
// 这些 REST API 不需要重启进程, 现有连接不被打断。
//
// 注: 旧版 v1.9.14 确实不支持 REST API (仅 SIGHUP + 写 config 文件), 但
// AlexxIT/go2rtc 后来加入了 REST 动态管理, 注释里的 "v1.9.14 does NOT
// support REST API" 已过时。本函数现在直接调 REST API, 不再写临时 config 文件。
func (r *GortsplibRelay) reloadConfig() error {
	// 不再需要 kill+restart, REST API 是动态热加载
	// 这里保留函数签名以兼容调用方, 但实际无操作 (AddStream/RemoveStream 已直接调 REST API)
	r.reloading.Store(true)
	defer r.reloading.Store(false)
	return nil
}

// writeConfigWithStreams 已废弃: 现代 go2rtc 通过 REST API 动态管理 stream,
//
//	不再需要写 config 文件 + SIGHUP。保留函数仅用于向后兼容 (如有遗留调用方)。
func (r *GortsplibRelay) writeConfigWithStreams() error {
	// 兼容旧逻辑: 仍然写文件 (便于 go2rtc 重启后恢复状态)
	r.streamMu.RLock()
	defer r.streamMu.RUnlock()

	cfg := r.configTemplate + "streams:\n"
	if len(r.streams) == 0 {
		cfg += "  \"\": []\n"
	} else {
		for name, state := range r.streams {
			cfg += fmt.Sprintf("  %q:\n", name)
			cfg += fmt.Sprintf("    - %s\n", state.Producer.URL)
		}
	}
	return os.WriteFile(r.configFileName, []byte(cfg), 0644)
}

// callAPI is a small helper for issuing REST calls to go2rtc's HTTP API.
// It returns nil on 2xx, error otherwise.
func (r *GortsplibRelay) callAPI(ctx context.Context, method, path string, query map[string]string) error {
	if !r.running.Load() {
		return errors.New("relay: not running")
	}
	u, err := neturl.Parse(r.apiBase + path)
	if err != nil {
		return fmt.Errorf("parse url: %w", err)
	}
	q := u.Query()
	for k, v := range query {
		q.Set(k, v)
	}
	u.RawQuery = q.Encode()

	req, err := http.NewRequestWithContext(ctx, method, u.String(), nil)
	if err != nil {
		return fmt.Errorf("build request: %w", err)
	}
	resp, err := r.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("http %s: %w", method, err)
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, resp.Body)
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("go2rtc %s %s: status %d", method, path, resp.StatusCode)
	}
	return nil
}

// Start launches the subprocess and waits until the HTTP API responds to a
// health probe.  It returns nil only when the relay is ready to accept
// AddStream calls.
func (r *GortsplibRelay) Start(ctx context.Context) error {
	r.mu.Lock()
	if r.running.Load() {
		r.mu.Unlock()
		return errors.New("relay already started")
	}
	cmd := r.cmd
	r.mu.Unlock()

	if cmd == nil {
		return errors.New("relay: no binary configured")
	}

	// 启动前检查端口是否被占用，如果被占用则清理旧进程
	if err := r.cleanupStaleProcesses(); err != nil {
		r.log.Warn().Err(err).Msg("cleanup stale processes warning")
	}

	if err := cmd.Start(); err != nil {
		return fmt.Errorf("relay: start go2rtc: %w", err)
	}

	if err := r.waitReady(ctx); err != nil {
		_ = cmd.Process.Kill()
		return fmt.Errorf("relay: wait ready: %w", err)
	}

	r.running.Store(true)
	r.supervising.Store(true)
	go r.supervise()
	return nil
}

// cleanupStaleProcesses 清理占用所需端口的旧 go2rtc 进程
// 在启动新进程前调用，避免端口冲突导致启动失败
func (r *GortsplibRelay) cleanupStaleProcesses() error {
	// 检查 API 端口是否已被占用
	if r.isPortInUse("tcp", r.cfg.APIPort) {
		r.log.Warn().Int("port", r.cfg.APIPort).Msg("API port already in use, attempting cleanup")
		if err := r.killProcessOnPort(r.cfg.APIPort); err != nil {
			return fmt.Errorf("failed to cleanup process on API port %d: %w", r.cfg.APIPort, err)
		}
		time.Sleep(500 * time.Millisecond) // 等待端口释放
	}

	// 检查 RTSP 端口是否已被占用
	if r.cfg.RTSPPort > 0 && r.isPortInUse("tcp", r.cfg.RTSPPort) {
		r.log.Warn().Int("port", r.cfg.RTSPPort).Msg("RTSP port already in use, attempting cleanup")
		if err := r.killProcessOnPort(r.cfg.RTSPPort); err != nil {
			return fmt.Errorf("failed to cleanup process on RTSP port %d: %w", r.cfg.RTSPPort, err)
		}
		time.Sleep(500 * time.Millisecond) // 等待端口释放
	}

	return nil
}

// isPortInUse 检查指定端口是否被占用
func (r *GortsplibRelay) isPortInUse(network string, port int) bool {
	addr := fmt.Sprintf("127.0.0.1:%d", port)
	conn, err := net.Listen(network, addr)
	if err != nil {
		return true // 端口被占用
	}
	conn.Close()
	return false
}

// killProcessOnPort 杀掉占用指定端口的进程
func (r *GortsplibRelay) killProcessOnPort(port int) error {
	// 使用 netstat 找到占用端口的进程 PID
	cmd := exec.Command("sh", "-c", fmt.Sprintf("ss -tlnp 2>/dev/null | grep ':%d ' | grep -oP 'pid=\\K[0-9]+' | head -1", port))
	output, err := cmd.Output()
	if err != nil {
		return fmt.Errorf("failed to find process on port %d: %w", port, err)
	}

	pidStr := strings.TrimSpace(string(output))
	if pidStr == "" {
		// 没有找到 PID，尝试用 fuser
		cmd = exec.Command("fuser", "-k", fmt.Sprintf("%d/tcp", port))
		output, err = cmd.CombinedOutput()
		if err != nil {
			r.log.Warn().Int("port", port).Str("output", string(output)).Msg("fuser cleanup attempted")
		}
		return nil
	}

	// 杀掉进程
	var pid int
	if _, err := fmt.Sscanf(pidStr, "%d", &pid); err != nil {
		return fmt.Errorf("invalid PID %s: %w", pidStr, err)
	}

	killCmd := exec.Command("kill", "-9", fmt.Sprintf("%d", pid))
	if err := killCmd.Run(); err != nil {
		return fmt.Errorf("failed to kill process %d: %w", pid, err)
	}

	r.log.Info().Int("port", port).Int("pid", pid).Msg("killed stale process")
	return nil
}

// waitReady polls /api until go2rtc responds or ctx expires.
func (r *GortsplibRelay) waitReady(ctx context.Context) error {
	url := r.apiBase + "/api"
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		select {
		case <-ctx.Done():
			return ctx.Err()
		default:
		}
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
		resp, err := r.httpClient.Do(req)
		if err == nil {
			_, _ = io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return nil
			}
		}
		time.Sleep(250 * time.Millisecond)
	}
	return errors.New("go2rtc did not become ready in 15s")
}

// supervise restarts the subprocess if it dies.  Uses exponential backoff
// capped at 30s; resets after a 60s clean run.
//
// Note: when reloadConfig() is in progress, r.reloading is set to true.
// supervise() detects this and skips its own restart attempt so the two
// goroutines do not fight over the same process lifecycle.
func (r *GortsplibRelay) supervise() {
	defer close(r.doneCh)

	backoff := time.Second
	const maxBackoff = 30 * time.Second
	const resetAfter = 60 * time.Second
	healthySince := time.Now()

	for {
		r.mu.Lock()
		cmd := r.cmd
		r.mu.Unlock()
		if cmd == nil {
			return
		}

		err := cmd.Wait()
		if err != nil {
			r.log.Warn().Err(err).Msg("go2rtc exited unexpectedly")
		}
		r.running.Store(false)

		// P0 FIX (2026-08-31): 子进程死后清空 r.streams 缓存, 避免 supervisor 重启后
		// r.streams 与新 go2rtc 内部状态不一致 (新进程 streams 为空, worker 缓存非空).
		// 后果: relayHasProducer 返回 false positive, Reconcile/HandleReceive 跳过恢复,
		// 浏览器看到 1006 断流. 清空缓存后下一次探测正确反映 go2rtc 真实状态, 触发 re-AddStream.
		r.streamMu.Lock()
		cleared := len(r.streams)
		r.streams = make(map[string]*streamState)
		r.streamMu.Unlock()
		if cleared > 0 {
			r.log.Warn().Int("cleared_streams", cleared).
				Msg("supervise: go2rtc subprocess died; cleared stale stream cache before restart")
		}

		// If we ran cleanly for >= resetAfter we get a fresh backoff budget.
		if time.Since(healthySince) >= resetAfter {
			backoff = time.Second
		}
		healthySince = time.Now()

		select {
		case <-r.stopCh:
			return
		case <-time.After(backoff):
		}
		if backoff < maxBackoff {
			backoff *= 2
			if backoff > maxBackoff {
				backoff = maxBackoff
			}
		}

		// Skip restart if reloadConfig() is currently managing the process lifecycle.
		// reloadConfig() sets r.reloading=true before killing the old process and
		// clears it after the new one is healthy.  We loop back so the next
		// cmd.Wait() picks up the freshly-started process.
		if r.reloading.Load() {
			r.log.Debug().Msg("supervise: skip restart (reloadConfig in progress)")
			continue
		}

		newCmd, err := buildCommand(cmd.Path, r.configFileName)
		if err != nil {
			r.log.Error().Err(err).Msg("relay: rebuild go2rtc command failed")
			continue
		}
		// ★ 检查 stopCh 与登记新进程必须在同一把锁内完成, 且 Start 也在锁内:
		//   Stop() 是先拿锁再关闭 stopCh / 向 r.cmd 发信号. 若在这里放锁之后再
		//   Start, Stop 可能刚好插在中间 (看到的是未启动的 cmd, 发信号无效),
		//   于是 Worker 已经关闭却仍被拉起一个新的 go2rtc.
		r.mu.Lock()
		select {
		case <-r.stopCh:
			r.mu.Unlock()
			return
		default:
		}
		if err := newCmd.Start(); err != nil {
			r.mu.Unlock()
			r.log.Error().Err(err).Msg("relay: restart go2rtc failed")
			continue
		}
		r.cmd = newCmd
		r.mu.Unlock()
		if err := r.waitReady(context.Background()); err != nil {
			r.log.Error().Err(err).Msg("relay: restarted go2rtc not ready")
			_ = newCmd.Process.Kill()
			continue
		}
		// Stop() 可能在 waitReady 期间发生: 此时 process 已被 Signal, 不应再把
		// running 置回 true, 也不应触发 reconcile 回调.
		select {
		case <-r.stopCh:
			_ = newCmd.Process.Kill()
			return
		default:
		}
		r.running.Store(true)
		r.log.Info().Dur("backoff", backoff).Msg("go2rtc restarted")

		// P0 FIX (2026-08-31): 子进程重启成功后, 通知 Manager 触发全量 reconcile.
		// Manager 在回调内会重新 AddStream 所有 Running 流, 恢复浏览器播放.
		// 异步执行避免 supervise() 主循环阻塞, 回调异常不影响 supervisor 继续运行.
		if cbPtr := r.onRestart.Load(); cbPtr != nil {
			cb := *cbPtr
			go func() {
				defer func() {
					if rec := recover(); rec != nil {
						r.log.Error().Interface("panic", rec).Msg("supervise: onRestart callback panicked")
					}
				}()
				cb()
			}()
		}
	}
}

// Stop terminates the subprocess and waits for it to exit.  Idempotent.
func (r *GortsplibRelay) Stop(ctx context.Context) error {
	r.mu.Lock()
	cmd := r.cmd
	// ★ 不能只看 running: go2rtc 异常退出后 supervise() 会先把 running 置 false
	//   再进入重启退避, 此时若直接返回, stopCh 永远不会关闭, 监督协程会在
	//   Worker 关闭期间把 go2rtc 重新拉起来, 临时配置也不会被清理.
	//   因此改为"是否已停止"由 stopCh 是否已关闭判断, 并始终等待 doneCh.
	select {
	case <-r.stopCh:
		// 已经停过, 只需等待监督协程退出.
	default:
		close(r.stopCh)
	}
	r.mu.Unlock()

	if cmd != nil && cmd.Process != nil {
		_ = cmd.Process.Signal(os.Interrupt)
	}
	// 监督协程没启动过 (Start 未成功) 时 doneCh 永远不会关闭, 不能等.
	if r.supervising.Load() {
		select {
		case <-r.doneCh:
		case <-ctx.Done():
			if cmd != nil && cmd.Process != nil {
				_ = cmd.Process.Kill()
			}
		case <-time.After(5 * time.Second):
			if cmd != nil && cmd.Process != nil {
				_ = cmd.Process.Kill()
			}
		}
	}
	r.running.Store(false)

	// Clean up temp config file to avoid accumulation.
	if r.configFileName != "" {
		_ = os.Remove(r.configFileName)
	}

	return nil
}

// Close releases resources (same as Stop for embedded mode).
func (r *GortsplibRelay) Close() error {
	return r.Stop(context.Background())
}

// Running reports whether the subprocess is up.
func (r *GortsplibRelay) Running() bool { return r.running.Load() }

// IsAvailable reports whether the go2rtc HTTP API is reachable.
// For embedded mode this is equivalent to Running() since Start() blocks
// until the HTTP API is confirmed ready.
func (r *GortsplibRelay) IsAvailable() bool { return r.running.Load() }

// APIPort returns the HTTP control port.  Useful for logging.
func (r *GortsplibRelay) APIPort() int { return r.cfg.APIPort }

// RTSPPort returns the RTSP server port.  Useful for logging.
func (r *GortsplibRelay) RTSPPort() int { return r.cfg.RTSPPort }

// GetRTSPPort is an alias for RTSPPort, satisfying relay.RelayClient.
func (r *GortsplibRelay) GetRTSPPort() int { return r.RTSPPort() }

// LocalRTSPUrl constructs the URL a worker should pull from for a given
// stream name. go2rtc uses direct path (no /live/ prefix).
func (r *GortsplibRelay) LocalRTSPUrl(streamName string) string {
	return fmt.Sprintf("rtsp://127.0.0.1:%d/%s", r.cfg.RTSPPort, streamName)
}

// GetExternalURL returns the externally accessible URL.
// For embedded mode this is the same as GetAPIURL since the process binds 0.0.0.0.
func (r *GortsplibRelay) GetExternalURL() string {
	return r.apiBase
}

// GetAPIURL returns the go2rtc HTTP API base URL.
func (r *GortsplibRelay) GetAPIURL() string {
	return r.apiBase
}

// GetStreamURL returns the browser-accessible URL for a stream (same as go2rtc.Client).
func (r *GortsplibRelay) GetStreamURL(name, protocol string) string {
	host := r.apiBase
	host = strings.TrimPrefix(host, "http://")
	host = strings.TrimPrefix(host, "https://")
	host = strings.TrimPrefix(host, "ws://")
	host = strings.TrimPrefix(host, "wss://")

	switch protocol {
	case "ws":
		return fmt.Sprintf("ws://%s/api/ws?src=%s", host, name)
	case "mse":
		return fmt.Sprintf("ws://%s/api/ws?src=%s&mode=mse", host, name)
	case "hls":
		return fmt.Sprintf("http://%s/api/stream.m3u8?src=%s", host, name)
	case "mp4":
		return fmt.Sprintf("http://%s/api/stream.mp4?src=%s", host, name)
	case "flv":
		return fmt.Sprintf("http://%s/api/stream.flv?src=%s", host, name)
	case "rtsp":
		return fmt.Sprintf("rtsp://%s/%s", host, name)
	default:
		return fmt.Sprintf("ws://%s/api/ws?src=%s", host, name)
	}
}

// ---------------------------------------------------------------------------
// Stream API (used by source.Source implementations)
// ---------------------------------------------------------------------------

// AddStream adds a stream to go2rtc via REST API (PUT /api/streams).
// go2rtc >= 1.9.0 supports dynamic stream management, so we don't need to
// restart the process or reload the config file.  Existing browser connections
// are NOT disturbed (this was the previous bug: reloadConfig() killed go2rtc
// and broke all in-progress streams, causing 1006 disconnect storms in the
// browser's MSE/WS client).
//
// P0 FIX (2026-08-31): go2rtc 的 PUT /api/streams 是 **覆盖** 语义（不是合并）:
//
//	若同名 stream 已存在, go2rtc 内部会直接 `streams[name] = newStream`,
//	旧的 Stream 对象被替换, 旧的活跃 producer / consumer 连接被 GC.
//	这会导致以下线上故障:
//	  1. silent replace — 同一进程内并发 AddStream 同一 name 不同 src,
//	     浏览器在播放的连接突然断开 (1006)
//	  2. PUT 失败时 worker 回滚本地 r.streams, 但若 PUT 已在 go2rtc 端应用,
//	     worker 与 go2rtc 状态会永久不一致
//	修复: PUT 前先用 GET /api/streams?src=name 探测现有 src,
//	     若与新 spec 不同, 先 DELETE 再 PUT;
//	     若与新 spec 相同 (幂等场景), 直接返回成功不再 PUT;
//	     不存在则正常 PUT.
//
// 注意: GET 失败 / 网络错误时仍走 PUT, 保留原有"乐观提交"语义, 失败由调用方
// 处理 (重试 / 标记 Reconciling).
func (r *GortsplibRelay) AddStream(ctx context.Context, name string, spec ProducerSpec) (string, error) {
	if !r.running.Load() {
		return "", errors.New("relay: not running")
	}

	// ★★★ 2026-11-03 根因修复 (bug #addstream-empty-src-deletes-healthy-producer):
	//
	//   空 src 是**信号错误**, 不是"要清空这个 stream".
	//
	//   原实现流程: GET 现有 src → 与 spec.URL (="") 不同 → DELETE 现有 stream
	//   → PUT src="" ⇒ go2rtc 返 400.
	//
	//   后果 (生产实测 2026-11-03):
	//     一条本来健康、能播的流, 因为上游探测失败传了空 src,
	//     被先 DELETE 再 PUT 失败 ⇒ **producer 彻底消失** ⇒ 浏览器黑屏.
	//
	//   即"探测失败"这个本该安全的情况, 反而成了破坏性操作.
	//
	//   修复: 空 src 直接拒绝, 且**不碰**现有 stream.
	//   调用方应把空 src 当作"本轮不做变更, 等下轮重试".
	if strings.TrimSpace(spec.URL) == "" {
		return "", errors.New("relay: refusing to add stream with empty src (would delete the existing producer)")
	}

	localURL := r.LocalRTSPUrl(name)

	// ★ P0 FIX: 先 GET 探测现有 src, 避免 silent replace
	existingSrc, getErr := r.getStreamSrc(ctx, name)
	if getErr == nil {
		if existingSrc == spec.URL {
			// 幂等: 同一 src, 不需要 PUT
			r.log.Debug().
				Str("name", name).
				Str("src", spec.URL).
				Msg("AddStream: stream already exists with same src; skipping PUT")
			r.streamMu.Lock()
			r.streams[name] = &streamState{
				Name:      name,
				LocalURL:  localURL,
				StartedAt: time.Now(),
				Producer:  spec,
			}
			r.streamMu.Unlock()
			return localURL, nil
		}
		if existingSrc != "" {
			// src 不同 → 必须先 DELETE, 否则 PUT 会静默替换导致浏览器断流
			r.log.Info().
				Str("name", name).
				Str("old_src", existingSrc).
				Str("new_src", spec.URL).
				Msg("AddStream: existing stream has different src; DELETE then PUT to avoid silent replace")
			if delErr := r.callAPI(ctx, http.MethodDelete, "/api/streams", map[string]string{
				"name": name,
			}); delErr != nil {
				// DELETE 失败仍尝试 PUT, 期望其内部覆盖; 但记一条 warn 提示后续诊断
				r.log.Warn().Err(delErr).Str("name", name).
					Msg("AddStream: DELETE existing stream failed; PUT may silently replace")
			}
		}
		// existingSrc == "" 表示 404, stream 不存在, 直接走 PUT
	} else {
		// GET 探测失败 (网络/解析): 不阻塞 PUT, 但记 warn 提示可能触发 silent replace
		r.log.Warn().Err(getErr).Str("name", name).
			Msg("AddStream: GET existing stream failed; PUT may silently replace if stream exists with different src")
	}

	// 更新本地状态 (PUT 之后才真正生效, 提前更新使 ListStreams 即时反映)
	r.streamMu.Lock()
	r.streams[name] = &streamState{
		Name:      name,
		LocalURL:  localURL,
		StartedAt: time.Now(),
		Producer:  spec,
	}
	r.streamMu.Unlock()

	// PUT /api/streams?name=<name>&src=<url>   - 添加 stream
	if err := r.callAPI(ctx, http.MethodPut, "/api/streams", map[string]string{
		"name": name,
		"src":  spec.URL,
	}); err != nil {
		// 失败时回滚本地状态.
		// ★ 注意: 若 PUT 实际已应用 (PatchConfig 写入失败但 New() 已成功),
		//   这里回滚本地状态会让 worker 与 go2rtc 不一致 — 但 r.getStreamSrc
		//   下次会被 reconcile / 显式检查发现并修正.
		r.streamMu.Lock()
		delete(r.streams, name)
		r.streamMu.Unlock()
		return "", fmt.Errorf("go2rtc PUT /api/streams: %w", err)
	}

	r.log.Info().
		Str("name", name).
		Str("producer_url", spec.URL).
		Str("local_url", localURL).
		Msg("AddStream: stream added via REST API (no process restart)")

	return localURL, nil
}

// getStreamSrc queries go2rtc for the current first-producer src of a named stream.
//
// 返回:
//
//	("<src>", nil)  — stream 存在, 第一个 producer 的 URL
//	("",     nil)  — stream 不存在 (HTTP 404)
//	("",     err)  — 网络/HTTP/解析错误
//
// go2rtc /api/streams GET 行为 (AlexxIT/go2rtc internal/streams/api.go):
//   - 无 src 参数: 返回所有 streams 的 JSON 数组
//   - 有 src 参数: 返回该 stream 的 JSON (含 producers[]), 404 表示不存在
//
// 本函数只关心第一个 producer 的 URL (我们 AddStream 只传 1 个 src).
func (r *GortsplibRelay) getStreamSrc(ctx context.Context, name string) (string, error) {
	if !r.running.Load() {
		return "", errors.New("relay: not running")
	}
	u, err := neturl.Parse(r.apiBase + "/api/streams")
	if err != nil {
		return "", fmt.Errorf("parse url: %w", err)
	}
	q := u.Query()
	q.Set("src", name)
	u.RawQuery = q.Encode()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return "", fmt.Errorf("build request: %w", err)
	}
	resp, err := r.httpClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("http GET /api/streams: %w", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode == http.StatusNotFound {
		return "", nil // stream 不存在
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", fmt.Errorf("go2rtc GET /api/streams?src=%s: status %d body=%s", name, resp.StatusCode, string(body))
	}

	// 解析返回的 stream JSON, 提取第一个 producer 的 url.
	// go2rtc /api/streams 返回结构 (参见 internal/streams/stream.go JSON tags):
	//   { "name": "X", "producers": [ {"url": "..."}, ... ], "consumers": [...] }
	var streamInfo struct {
		Producers []struct {
			URL string `json:"url"`
		} `json:"producers"`
	}
	if err := json.Unmarshal(body, &streamInfo); err != nil {
		return "", fmt.Errorf("parse stream json: %w (body=%s)", err, string(body))
	}
	if len(streamInfo.Producers) == 0 {
		return "", nil
	}
	return streamInfo.Producers[0].URL, nil
}

// RemoveStream removes a stream from go2rtc via REST API (DELETE /api/streams).
// Like AddStream, this does not restart the process; existing connections on
// other streams continue without interruption.
func (r *GortsplibRelay) RemoveStream(ctx context.Context, name string) error {
	if !r.running.Load() {
		return nil
	}

	// Update local state first
	r.streamMu.Lock()
	delete(r.streams, name)
	r.streamMu.Unlock()

	// DELETE /api/streams?name=<name>  — go2rtc REST API 用 name 参数标识 stream
	if err := r.callAPI(ctx, http.MethodDelete, "/api/streams", map[string]string{
		"name": name,
	}); err != nil {
		r.log.Warn().Err(err).Str("name", name).Msg("RemoveStream: REST DELETE failed (stream may have already been removed)")
		// 不回滚: stream 在 go2rtc 端已删除, 本地状态保持一致
	}

	r.log.Info().Str("name", name).Msg("RemoveStream: stream removed via REST API")
	return nil
}

// ListStreams returns a snapshot of currently registered stream names.
func (r *GortsplibRelay) ListStreams() []string {
	r.streamMu.RLock()
	defer r.streamMu.RUnlock()
	out := make([]string, 0, len(r.streams))
	for k := range r.streams {
		out = append(out, k)
	}
	return out
}

// SetOnRestart 注册子进程自动重启回调 (满足 RelayClient 接口).
// cb 在 supervise() 成功拉起新 go2rtc 子进程后被调用 (异步).
// 调用方应保证 cb 内不持有 Manager 锁且可重入.
func (r *GortsplibRelay) SetOnRestart(cb func()) {
	r.onRestart.Store(&cb)
}

// GetStreams returns a map of stream names to StreamInfo (satisfies relay.RelayClient).
func (r *GortsplibRelay) GetStreams() (map[string]*StreamInfo, error) {
	r.streamMu.RLock()
	defer r.streamMu.RUnlock()
	out := make(map[string]*StreamInfo, len(r.streams))
	for k, v := range r.streams {
		v := v // capture range variable
		out[k] = &StreamInfo{
			Name:      v.Name,
			LocalURL:  v.LocalURL,
			StartedAt: v.StartedAt,
			Producer:  v.Producer,
		}
	}
	return out, nil
}

// GetStreamInfo returns diagnostic information about a single stream.
type StreamInfo struct {
	Name      string       `json:"name"`
	LocalURL  string       `json:"local_url"`
	StartedAt time.Time    `json:"started_at"`
	Producer  ProducerSpec `json:"producer"`
}

// GetStreamInfo returns a copy of the state for a single stream.
func (r *GortsplibRelay) GetStreamInfo(name string) (StreamInfo, bool) {
	r.streamMu.RLock()
	defer r.streamMu.RUnlock()
	s, ok := r.streams[name]
	if !ok {
		return StreamInfo{}, false
	}
	return StreamInfo{
		Name:      s.Name,
		LocalURL:  s.LocalURL,
		StartedAt: s.StartedAt,
		Producer:  s.Producer,
	}, true
}

// ---------------------------------------------------------------------------
// Port helpers (consumed by source/gb28181.go)
// ---------------------------------------------------------------------------

// ProbeRTPPort returns nil if udpPort is bindable on this host.
func ProbeRTPPort(udpPort int) error {
	addr := fmt.Sprintf("0.0.0.0:%d", udpPort)
	conn, err := net.ListenPacket("udp", addr)
	if err != nil {
		return err
	}
	return conn.Close()
}

// FindFreeRTPPort asks the kernel for a free UDP port.
func FindFreeRTPPort() (int, error) {
	conn, err := net.ListenPacket("udp", "0.0.0.0:0")
	if err != nil {
		return 0, err
	}
	defer conn.Close()
	return conn.LocalAddr().(*net.UDPAddr).Port, nil
}
