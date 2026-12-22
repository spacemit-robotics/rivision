/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    config.go
 * @Brief     :    hub_app TOML configuration loader and secret/CORS resolver.
 *                  Loads [server]/[worker]/[owl]/[llm]/[database]/[log]/[auth]
 *                  sections, then injects env-driven or auto-generated
 *                  secrets (JWT secret resolution: env > file > config >
 *                  auto-generate; CORS origins: env > config > defaults).
 * @History   :
 *    2026-08-10 注释补全
 *------------------------------------------------------------------------------
 */
// Package conf provides configuration management for rivision_hub.
package conf

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/pelletier/go-toml/v2"
)

// EnvJWTSecret is the environment variable name (highest priority) for
// overriding the JWT signing secret. Setting this bypasses on-disk and TOML
// resolution; intended for container/k8s deployments.
const EnvJWTSecret = "RIVISION_HUB_JWT_SECRET"

// DefaultJWTSecretPlaceholder is the literal that, if encountered in the TOML
// file, is treated as "user did not set a real secret" so the loader falls
// through to the auto-generate branch.
const defaultJWTSecretPlaceholder = "change-this-in-production"

// EnvCORSAllowedOrigins is the environment variable name (highest priority)
// for overriding CORS allowed origins. Comma-separated; "*" enables
// permissive mode (legacy back-compat).
const EnvCORSAllowedOrigins = "RIVISION_HUB_CORS_ORIGINS"

// DefaultDataDir is the fallback directory used for secrets and SQLite files
// when RIVISION_DATA_DIR is not set.
const defaultDataDir = "./data"

// JWTSecretFileName is the on-disk filename used to persist the
// auto-generated JWT signing secret (kept readable only by the owner, 0600).
const jwtSecretFileName = "jwt_secret"

// Config holds the full hub_app TOML configuration tree. Each [section] in
// the TOML file maps to a dedicated *Config struct to keep the schema
// explicit.
type Config struct {
	Server   ServerConfig   `toml:"server"`
	Worker   WorkerConfig   `toml:"worker"`
	OWL      OWLConfig      `toml:"owl"`
	LLM      LLMConfig      `toml:"llm"`
	Database DatabaseConfig `toml:"database"`
	Log      LogConfig      `toml:"log"`
	Auth     AuthConfig     `toml:"auth"`
	Chat     ChatConfig     `toml:"chat"`     // Week 8: Chat Engine
	Notify   NotifyConfig   `toml:"notify"`   // Week 8: Notification Engine
	Emergency EmergencyConfig `toml:"emergency"` // 2026-10-27: 紧急呼叫 (不可逆副作用)
	Agent    AgentConfig    `toml:"agent"`    // Week 8: Agent configuration
	// Phase 2: Week 13-14 Extensions
	RAG     RAGConfig      `toml:"rag"`      // Week 14: RAG configuration
	Tenant  TenantConfig   `toml:"tenant"`   // Week 14: Multi-tenant configuration
	// Phase 3 Week 17-18: Frigate NVR integration
	Frigate FrigateConfig  `toml:"frigate"`  // Week 17: Frigate NVR configuration
	Export  ExportConfig   `toml:"export"`   // Video export configuration
}

// ExportConfig holds video export settings (ffmpeg-based clip concatenation).
type ExportConfig struct {
	Dir string `toml:"dir"` // Local output directory (default: ./exports)
}

// AuthConfig holds authentication configuration.
//
// JWT secret resolution priority (high → low):
//  1. Environment variable RIVISION_HUB_JWT_SECRET
//  2. File ./data/jwt_secret (auto-generated on first boot)
//  3. TOML field jwt_secret (only if not the placeholder)
//  4. Auto-generated on each boot (NOT persisted if the file is read-only)
type AuthConfig struct {
	// JWTSecret is the HS256 signing secret; resolved by Load prior to use.
	JWTSecret string `toml:"jwt_secret"`
	// JWTExpirationHours is the JWT TTL in hours for /api/v1/auth/login tokens.
	JWTExpirationHours int `toml:"jwt_expiration_hours"`
	// AdminUsername is the seeded RBAC admin username (default "admin").
	AdminUsername string `toml:"admin_username"`
	// AdminPassword is the seeded RBAC admin password (default "admin";
	// rotate on first boot).
	AdminPassword string `toml:"admin_password"`
}

// ChatConfig holds Chat Engine configuration (Week 8).
type ChatConfig struct {
	// MaxIter is the maximum number of LLM decision iterations.
	MaxIter int `toml:"max_iter"`
	// SessionTTL is the session expiration time.
	SessionTTL Duration `toml:"session_ttl"`
	// DefaultAgents is the list of agents enabled by default (empty = all).
	DefaultAgents []string `toml:"default_agents"`
}

// EmergencyConfig holds emergency dispatch configuration.
//
// ★ 2026-10-27 (S6): 新增. call_emergency 是不可逆副作用 (拨打 120),
// 因此配置必须显式 —— 没有配置时明确失败, 绝不假装成功.
type EmergencyConfig struct {
	// DefaultPhone is the primary emergency number (e.g. "120").
	DefaultPhone string `toml:"default_phone"`
	// ContactPhone is the family/guardian fallback number.
	ContactPhone string `toml:"contact_phone"`
	// GatewayURL is the outbound voice/SMS gateway endpoint.
	// Empty means the capability is not provisioned.
	GatewayURL string `toml:"gateway_url"`
	// Token is an optional bearer token for the gateway.
	Token string `toml:"token"`
	// Timeout bounds a single dial attempt.
	Timeout Duration `toml:"timeout"`
}

// NotifyConfig holds Notification Engine configuration (Week 8).
type NotifyConfig struct {
	// Enabled enables the notification engine.
	Enabled bool `toml:"enabled"`
	// ExpireSeconds is how long notifications are kept.
	ExpireSeconds int `toml:"expire_seconds"`
	// AlertLevelThreshold is the minimum alert level to notify.
	AlertLevelThreshold string `toml:"alert_level_threshold"`
	// Email is email notification configuration.
	Email NotifyEmailConfig `toml:"email"`
	// Webhook is webhook notification configuration.
	Webhook NotifyWebhookConfig `toml:"webhook"`
	// Slack is Slack notification configuration.
	Slack NotifySlackConfig `toml:"slack"`
}

// NotifyEmailConfig holds email notification configuration.
type NotifyEmailConfig struct {
	Host     string `toml:"host"`
	Port     int    `toml:"port"`
	Username string `toml:"username"`
	Password string `toml:"password"`
	From     string `toml:"from"`
	UseTLS   bool   `toml:"use_tls"`
}

// NotifyWebhookConfig holds webhook notification configuration.
type NotifyWebhookConfig struct {
	Enabled bool   `toml:"enabled"`
	URL     string `toml:"url"`
	Secret  string `toml:"secret"`
}

// NotifySlackConfig holds Slack notification configuration.
type NotifySlackConfig struct {
	Enabled    bool   `toml:"enabled"`
	WebhookURL string `toml:"webhook_url"`
}

// AgentConfig holds per-agent configuration (Week 8).
type AgentConfig struct {
	// Enabled enables all agents by default.
	Enabled bool `toml:"enabled"`
	// Per-agent configuration
	SearchEvents     AgentFeatureConfig `toml:"search_events"`
	SummarizeEvents AgentFeatureConfig `toml:"summarize_events"`
	AnalyzeTrend    AgentFeatureConfig `toml:"analyze_trend"`
	GenerateAdvice  AgentFeatureConfig `toml:"generate_advice"`
	GenerateReport  AgentFeatureConfig `toml:"generate_report"`
	ManageAlert     AgentFeatureConfig `toml:"manage_alert"`
	ManageCamera    AgentFeatureConfig `toml:"manage_camera"`
	SecurityAudit   AgentFeatureConfig `toml:"security_audit"`
	CustomerInsight AgentFeatureConfig `toml:"customer_insight"`
	SalesCoach     AgentFeatureConfig `toml:"sales_coach"`
	SOPMonitor     AgentFeatureConfig `toml:"sop_monitor"`
	AnalyzeEfficiency AgentFeatureConfig `toml:"analyze_efficiency"`
	FallDetection  AgentFeatureConfig `toml:"fall_detection"`
	DailyLife     AgentFeatureConfig `toml:"daily_life"`
	FrigateBridge AgentFeatureConfig `toml:"frigate_bridge"`
	MediaSearch   AgentFeatureConfig `toml:"media_search"`
	VideoEdit     AgentFeatureConfig `toml:"video_edit"`
}

// AgentFeatureConfig holds per-agent feature configuration.
type AgentFeatureConfig struct {
	Enabled bool `toml:"enabled"`
}

// ServerConfig holds HTTP server configuration.
//
// CORSAllowedOrigins resolution priority (high → low):
//  1. Environment variable RIVISION_HUB_CORS_ORIGINS (comma-separated)
//  2. TOML field cors_allowed_origins
//  3. Default ["http://localhost:5173", "http://localhost:9280"]
//
// Note: ["*"] enables permissive mode (legacy back-compat).
type ServerConfig struct {
	// HTTPPort is the hub_app HTTP listen port (default 9280).
	HTTPPort int `toml:"http_port"`
	// GRPCHPort is reserved for the future gRPC port (currently unused).
	GRPCHPort int `toml:"grpc_port"`
	// CORSAllowedOrigins is the strict CORS whitelist (overridden by env at boot).
	CORSAllowedOrigins []string `toml:"cors_allowed_origins"`
	// RequestTimeout is the per-request HTTP timeout in seconds (default 30).
	RequestTimeout int `toml:"request_timeout"`
}

// WorkerConfig controls worker registration, heartbeat and authentication.
// Worker-side AuthEnabled=true requires the matching AuthToken on the worker.
type WorkerConfig struct {
	// MaxWorkers is the in-memory cap on concurrently registered workers
	// (default 128).
	MaxWorkers int `toml:"max_workers"`
	// APIPort is the documentation/legacy worker API port (default 18081).
	APIPort int `toml:"api_port"`
	// HeartbeatInterval is the cleanup ticker interval (default 30s).
	HeartbeatInterval Duration `toml:"heartbeat_interval"`
	// HeartbeatTimeout is the silence window after which a worker is marked
	// offline (default 90s).
	HeartbeatTimeout Duration `toml:"heartbeat_timeout"`
	// AuthEnabled enables the worker-side auth token check.
	AuthEnabled bool `toml:"auth_enabled"`
	// AuthToken is the shared secret validated when AuthEnabled=true.
	AuthToken string `toml:"auth_token"`
}

// OWLConfig aggregates the OWL media plane (GB28181/ONVIF/RTSP) settings.
// Set Enabled=true to bring up any of the sub-servers at boot.
type OWLConfig struct {
	// Enabled toggles the entire OWL media plane on or off.
	Enabled bool `toml:"enabled"`
	// GB28181 is the GB28181 SIP server configuration.
	GB28181 GB28181Config `toml:"gb28181"`
	// RTSP is the RTSP relay server configuration.
	RTSP RTSPConfig `toml:"rtsp"`
	// ONVIF is the ONVIF WS-Discovery configuration.
	ONVIF ONVIFConfig `toml:"onvif"`
}

// GB28181Config holds GB28181 SIP server configuration (device ID, listening
// port, realm, keepalive intervals). AutoRegister=true makes the server
// register itself with an upper-level SIP registrar.
type GB28181Config struct {
	// ID is the 20-digit GB28181 device ID of the hub.
	ID string `toml:"id"`
	// Password is the GB28181 SIP digest password.
	Password string `toml:"password"`
	// Port is the SIP UDP listen port (default 15060).
	Port int `toml:"port"`
	// PublicIP is the IP advertised in SDP and Via headers (NAT traversal).
	PublicIP string `toml:"public_ip"`
	// Realm is the SIP authentication realm (default "rivision-hub").
	Realm string `toml:"realm"`
	// KeepaliveTimeout is the device-unregister timeout in seconds (default 3).
	KeepaliveTimeout int `toml:"keepalive_timeout"`
	// KeepaliveInterval is the period of the server-side keepalive tick in
	// seconds.
	KeepaliveInterval int `toml:"keepalive_interval"`
	// AutoRegister makes the server start registration with the configured
	// registrar.
	AutoRegister bool `toml:"auto_register"`
}

// RTSPConfig holds RTSP relay server configuration.
type RTSPConfig struct {
	// Listen is the TCP listen address (default ":8554").
	Listen string `toml:"listen"`
	// BaseURL is the public base URL advertised in SDP
	// (default "rtsp://127.0.0.1:8554").
	BaseURL string `toml:"base_url"`
	// MaxStreams is the maximum concurrent RTSP sessions (default 2048).
	MaxStreams int `toml:"max_streams"`
	// PathPrefix is the URL prefix for stream routes (default "/stream").
	PathPrefix string `toml:"path_prefix"`
	// Auth is the auth mode for RTSP: "none" | "basic" | "digest".
	Auth string `toml:"auth"`
	// Username is the RTSP basic/digest username (when Auth!="none").
	Username string `toml:"username"`
	// Password is the RTSP basic/digest password (when Auth!="none").
	Password string `toml:"password"`
}

// ONVIFConfig holds ONVIF WS-Discovery configuration.
type ONVIFConfig struct {
	// Enabled enables the ONVIF subsystem.
	Enabled bool `toml:"enabled"`
	// Discovery runs an ONVIF Probe on boot when true.
	Discovery bool `toml:"discovery"`
	// DiscoveryTimeout is the Probe wait window in seconds (default 5).
	DiscoveryTimeout int `toml:"discovery_timeout"`
	// DiscoveryAddress is the multicast WS-Discovery endpoint
	// (default 239.255.255.250:3702).
	DiscoveryAddress string `toml:"discovery_address"`
	// DefaultUsername is the credential hint used when importing an ONVIF
	// device.
	DefaultUsername string `toml:"default_username"`
	// DefaultPassword is the credential hint used when importing an ONVIF
	// device.
	DefaultPassword string `toml:"default_password"`
}

// LLMConfig holds hub_app's view of the LLM stack.
//
// Separation of concerns:
//   - hub-app (this struct) ONLY configures the llama-server endpoint
//     (host/port) and health-check timeouts.
//   - hub_ai (hub_ai.yaml) owns model path, NPU cores, threads and
//     llama-server CLI args. hub_ai is managed by systemd as the
//     rivision-hub-ai.service; hub_app only talks to it via HTTP.
//
// Phase 2 Week 13: Extended with LLMProviders for OpenAI/Anthropic/Ollama.
type LLMConfig struct {
	// Enabled starts the LLM manager goroutine when true.
	Enabled bool `toml:"enabled"`
	// StartupTimeout is how long hub_app waits for hub_ai / llama-server to
	// become healthy on boot.
	StartupTimeout Duration `toml:"startup_timeout"`
	// HealthCheckInterval is the periodic health-check tick.
	HealthCheckInterval Duration `toml:"health_check_interval"`
	// HealthCheckTimeout is the per-check HTTP timeout.
	HealthCheckTimeout Duration `toml:"health_check_timeout"`
	// LLMServerHost is the llama-server HTTP host (default "127.0.0.1").
	LLMServerHost string `toml:"llm_server_host"`
	// LLMServerPort is the llama-server HTTP port (default 9090).
	LLMServerPort int `toml:"llm_server_port"`
	// LLMProviders holds configuration for external LLM providers (Phase 2 Week 13)
	LLMProviders LLMProvidersConfig `toml:"llm_providers"`
}

// LLMProvidersConfig holds configuration for external LLM providers.
type LLMProvidersConfig struct {
	// OpenAI API key and model
	OpenAIKey   string `toml:"openai_key"`
	OpenAIModel string `toml:"openai_model"`
	// Anthropic API key and model
	AnthropicKey   string `toml:"anthropic_key"`
	AnthropicModel string `toml:"anthropic_model"`
	// Ollama server URL and model
	OllamaURL   string `toml:"ollama_url"`
	OllamaModel string `toml:"ollama_model"`
}

// RAGConfig holds RAG (Retrieval-Augmented Generation) configuration (Week 14).
type RAGConfig struct {
	// Enabled enables the RAG pipeline.
	Enabled bool `toml:"enabled"`
	// EmbeddingModel is the model used for embeddings.
	EmbeddingModel string `toml:"embedding_model"`
	// VectorDim is the dimension of embedding vectors.
	VectorDim int `toml:"vector_dim"`
	// TopK is the number of chunks to retrieve.
	TopK int `toml:"top_k"`
	// MinScore is the minimum similarity score threshold.
	MinScore float64 `toml:"min_score"`
	// HybridSearch enables hybrid (keyword + vector) search.
	HybridSearch bool `toml:"hybrid_search"`
	// OllamaEmbedURL is the Ollama server URL for embeddings.
	OllamaEmbedURL string `toml:"ollama_embed_url"`
	// OpenAIEmbedKey is the OpenAI API key for embeddings (optional).
	OpenAIEmbedKey string `toml:"openai_embed_key"`
}

// TenantConfig holds multi-tenant configuration (Week 14).
type TenantConfig struct {
	// MultiTenantEnabled enables multi-tenant support.
	MultiTenantEnabled bool `toml:"multi_tenant_enabled"`
	// DefaultPlan is the default subscription plan for new tenants.
	DefaultPlan string `toml:"default_plan"`
	// RequireAuth requires authentication for tenant access.
	RequireAuth bool `toml:"require_auth"`
	// JWTSecret is the secret for tenant JWT validation.
	JWTSecret string `toml:"jwt_secret"`
}

// FrigateConfig holds Frigate NVR integration configuration (Week 17-18).
type FrigateConfig struct {
	// URL is the Frigate NVR base URL.
	URL string `toml:"url"`
	// APIKey is the Frigate NVR API key.
	APIKey string `toml:"api_key"`
	// Enabled enables Frigate integration.
	Enabled bool `toml:"enabled"`
	// WebhookURL is the webhook endpoint for Frigate events.
	WebhookURL string `toml:"webhook_url"`
}

// DatabaseConfig maps to the [database] TOML section.
type DatabaseConfig struct {
	// DSN is the SQLite DSN; WAL + busy_timeout are appended automatically.
	DSN string `toml:"dsn"`
	// Debug enables verbose SQL logging when true.
	Debug bool `toml:"debug"`
	// MaxOpenConns is the maximum open DB connections (default 25).
	MaxOpenConns int `toml:"max_open_conns"`
	// MaxIdleConns is the maximum idle DB connections (default 5).
	MaxIdleConns int `toml:"max_idle_conns"`
	// ConnMaxLifetime is the lifetime before a connection is recycled
	// (default 5m).
	ConnMaxLifetime Duration `toml:"conn_max_lifetime"`
}

// LogConfig maps to the [log] TOML section.
type LogConfig struct {
	// Level is the minimum slog level ("debug"/"info"/"warn"/"error").
	Level string `toml:"level"`
	// Dir is the directory for log file rotation (default "./logs").
	Dir string `toml:"dir"`
	// MaxSize is the per-file size cap in MB before rotation (default 100).
	MaxSize int `toml:"max_size"`
	// MaxBackups is the number of rotated files to keep (default 7).
	MaxBackups int `toml:"max_backups"`
	// JSON emits JSON-formatted logs (true for production, false for
	// human-readable).
	JSON bool `toml:"json"`
}

// Duration wraps time.Duration so TOML strings like "30s" / "5m" can be
// decoded into it. Implemented via encoding.TextUnmarshaler (TOML) and a
// YAML-compatible UnmarshalYAML for back-compat with go-yaml v2 callers.
type Duration struct {
	time.Duration
}

// UnmarshalYAML decodes a YAML scalar (string) into the embedded
// time.Duration. Kept for back-compat with go-yaml v2 callers.
func (d *Duration) UnmarshalYAML(unmarshal func(interface{}) error) error {
	var s string
	if err := unmarshal(&s); err != nil {
		return err
	}
	parsed, err := time.ParseDuration(s)
	if err != nil {
		return err
	}
	d.Duration = parsed
	return nil
}

// UnmarshalText decodes a TOML string into the embedded time.Duration.
// go-toml/v2 calls this whenever it sees a String value for a Duration field.
// Supported formats: "30s", "5m", "1h30m" (any time.ParseDuration input).
func (d *Duration) UnmarshalText(text []byte) error {
	parsed, err := time.ParseDuration(string(text))
	if err != nil {
		return err
	}
	d.Duration = parsed
	return nil
}

// DefaultConfig returns the dev-friendly default configuration.
// JWTSecret is intentionally empty here — Load() resolves it via
// env/file/auto-gen. CORSAllowedOrigins defaults are suitable for local dev
// and may be overridden by env at boot.
func DefaultConfig() *Config {
	return &Config{
		Server: ServerConfig{
			HTTPPort:           9280,
			GRPCHPort:          9281,
			CORSAllowedOrigins: []string{"http://localhost:5173", "http://localhost:9280"},
			RequestTimeout:     30,
		},
		Worker: WorkerConfig{
			MaxWorkers:        128,
			APIPort:           18081,
			HeartbeatInterval: Duration{Duration: 30 * time.Second},
			HeartbeatTimeout:  Duration{Duration: 90 * time.Second},
			AuthEnabled:       false,
			AuthToken:         "",
		},
		OWL: OWLConfig{
			Enabled: true,
			GB28181: GB28181Config{
				ID:                "34020000002000000001",
				Password:          "12345678",
				Port:              15060,
				Realm:             "rivision-hub",
				KeepaliveTimeout:  3,
				KeepaliveInterval: 1,
				AutoRegister:      true,
			},
			RTSP: RTSPConfig{
				Listen:     ":8554",
				BaseURL:    "rtsp://127.0.0.1:8554",
				MaxStreams: 2048,
				PathPrefix: "/stream",
				Auth:       "none",
			},
			ONVIF: ONVIFConfig{
				Enabled:          true,
				Discovery:        true,
				DiscoveryTimeout: 5,
				DiscoveryAddress: "239.255.255.250:3702",
			},
		},
		LLM: LLMConfig{
			Enabled:             true,
			LLMServerHost:       "127.0.0.1",
			LLMServerPort:       9090,
			StartupTimeout:      Duration{Duration: 60 * time.Second},
			HealthCheckInterval: Duration{Duration: 5 * time.Second},
			HealthCheckTimeout:  Duration{Duration: 3 * time.Second},
		},
		Database: DatabaseConfig{
			DSN:             "./data/rivision-hub.db",
			Debug:           false,
			MaxOpenConns:    25,
			MaxIdleConns:    5,
			ConnMaxLifetime: Duration{Duration: 5 * time.Minute},
		},
		Log: LogConfig{
			Level:      "info",
			Dir:        "./logs",
			MaxSize:    100,
			MaxBackups: 7,
			JSON:       true,
		},
		Auth: AuthConfig{
			JWTSecret:          "",
			JWTExpirationHours: 24,
			AdminUsername:      "admin",
			AdminPassword:      "admin",
		},
		Chat: ChatConfig{
			MaxIter:      5,
			SessionTTL:    Duration{Duration: 24 * time.Hour},
			DefaultAgents: []string{},
		},
		Notify: NotifyConfig{
			Enabled:              true,
			ExpireSeconds:       86400,
			AlertLevelThreshold: "medium",
		},
		Agent: AgentConfig{
			Enabled: true,
			SearchEvents:     AgentFeatureConfig{Enabled: true},
			SummarizeEvents: AgentFeatureConfig{Enabled: true},
			AnalyzeTrend:    AgentFeatureConfig{Enabled: true},
			GenerateAdvice:  AgentFeatureConfig{Enabled: true},
			GenerateReport:  AgentFeatureConfig{Enabled: true},
			ManageAlert:     AgentFeatureConfig{Enabled: true},
			ManageCamera:    AgentFeatureConfig{Enabled: true},
			SecurityAudit:   AgentFeatureConfig{Enabled: true},
			// ★ 2026-11-05: 以下默认值与 config/hub_app.toml 对齐.
			//
			//	此前 CustomerInsight/SalesCoach 默认是 true, 而 TOML 里是 false ——
			//	两处默认值不一致, 导致"配置是否生效"取决于部署时是否显式写了
			//	[agent.xxx] 段, 是本次配置漂移的温床.
			//
			//	判定依据 (Hub 10.5.90.187 逐个 invoke 实测):
			//	  customer_insight / sales_coach : 零售库无数据 → 输出假画像, 关闭
			//	  sop_monitor / analyze_efficiency: 工业知识库已加载, 真实可用, 开启
			//	  fall_detection / daily_life      : 语义不成立 (谎报安全/名不副实), 关闭
			//	  frigate_bridge                  : 无 [frigate] 配置, 未接入, 关闭
			//	  media_search / video_edit       : 无媒体库 / 无转码后端, 关闭
			CustomerInsight: AgentFeatureConfig{Enabled: false},
			SalesCoach:     AgentFeatureConfig{Enabled: false},
			SOPMonitor:     AgentFeatureConfig{Enabled: true},
			AnalyzeEfficiency: AgentFeatureConfig{Enabled: true},
			FallDetection:  AgentFeatureConfig{Enabled: false},
			DailyLife:     AgentFeatureConfig{Enabled: false},
			FrigateBridge: AgentFeatureConfig{Enabled: false},
			MediaSearch:   AgentFeatureConfig{Enabled: false},
			VideoEdit:     AgentFeatureConfig{Enabled: false},
		},
		// Phase 2 Week 14: RAG Configuration
		RAG: RAGConfig{
			Enabled:        false,
			EmbeddingModel: "nomic-embed-text",
			VectorDim:      768,
			TopK:           5,
			MinScore:       0.5,
			HybridSearch:   true,
			OllamaEmbedURL: "http://localhost:11434",
		},
		// Phase 2 Week 14: Multi-Tenant Configuration
		Tenant: TenantConfig{
			MultiTenantEnabled: false,
			DefaultPlan:       "free",
			RequireAuth:       true,
		},
	}
}

// Load reads and parses the TOML configuration from path.
// It is the convenience wrapper that uses slog.Default().
//
// Resolution order: DefaultConfig → TOML file → env/auto-gen secrets.
//
// ★ P0 FIX (2026-10-22, bug #silent-default-config-timeout):
//   配置文件缺失现在是**致命错误** (fail fast), 而不是静默回退默认值.
//   原因: 静默回退会让 RequestTimeout 从生产值 (240s) 掉回 30s, 从而在
//   30s 处切断长 SSE 流, 表现为前端 "Error in input stream" 空气泡,
//   而服务端仍记录 status=200.
//
//   背景 (2026-10-22, 10.5.90.187): 配置文件被放在 <install>/hub_app/config/
//   而不是 <install>/config/, 导致 chat 全面失效. 装上 request_timeout=240
//   的真实配置后, 同一请求从 "2 个事件后截断" 变成 "31 个事件完整返回".
func Load(path string) (*Config, error) {
	return LoadWithLogger(path, slog.Default())
}

// LoadWithLogger is the same as Load but accepts an injected logger so
// secret-generation warnings can land in a configured handler.
func LoadWithLogger(path string, logger *slog.Logger) (*Config, error) {
	cfg := DefaultConfig()

	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			// ★ P0 FIX (2026-10-22): 配置文件缺失 → fail fast.
			// 静默回退到 DefaultConfig() 会把 Server.RequestTimeout 从
			// 生产配置 (240s) 掉回 30s, 而该值就是 http.Server 的
			// WriteTimeout → 长 SSE 流在 30s 处被切断, 前端报
			// "Error in input stream", 服务端却记 status=200.
			return nil, fmt.Errorf(
				"config file not found: %s (hub_app requires a valid config file to start)",
				path)
		}
		return nil, err
	}

	if err := toml.Unmarshal(data, cfg); err != nil {
		return nil, fmt.Errorf("failed to parse config: %w", err)
	}

	if err := applySecrets(cfg, logger); err != nil {
		return nil, err
	}

	return cfg, nil
}

// ApplySecrets mutates cfg in-place, populating env-derived or auto-generated
// fields. Currently handles JWT secret and CORS origins.
func applySecrets(cfg *Config, logger *slog.Logger) error {
	cfg.Auth.JWTSecret = resolveJWTSecret(cfg.Auth.JWTSecret, logger)
	cfg.Server.CORSAllowedOrigins = resolveCORSOrigins(cfg.Server.CORSAllowedOrigins)
	return nil
}

// ResolveJWTSecret picks the JWT secret from the priority chain:
//  1. Environment variable EnvJWTSecret
//  2. Dedicated file ./data/jwt_secret (auto-generated on first boot)
//  3. TOML field jwt_secret (only if not the placeholder)
//  4. Auto-generated and written to the dedicated file (logged once)
//
// In auto-generated mode the operator is told to persist the secret via
// RIVISION_HUB_JWT_SECRET so restarts do not invalidate existing tokens.
func resolveJWTSecret(configValue string, logger *slog.Logger) string {
	// 1. 环境变量优先
	if v := strings.TrimSpace(os.Getenv(EnvJWTSecret)); v != "" {
		logger.Info("JWT secret: 使用环境变量", "env", EnvJWTSecret)
		return v
	}

	// 2. 检查专用密钥文件
	dataDir := getDataDir()
	secretFile := filepath.Join(dataDir, jwtSecretFileName)
	if secret, err := loadJWTSecretFromFile(secretFile); err == nil && secret != "" {
		logger.Info("JWT secret: 使用密钥文件", "file", secretFile)
		return secret
	}

	// 3. 配置文件 (非 placeholder)
	v := strings.TrimSpace(configValue)
	if v != "" && v != defaultJWTSecretPlaceholder {
		logger.Info("JWT secret: 使用配置文件 jwt_secret 字段")
		return v
	}

	// 4. 自动生成并保存到文件
	generated := generateAndSaveJWTSecret(secretFile, logger)
	return generated
}

// GetDataDir returns the data directory path, honoring RIVISION_DATA_DIR or
// falling back to defaultDataDir ("./data").
func getDataDir() string {
	// 优先使用环境变量指定的目录
	if dir := os.Getenv("RIVISION_DATA_DIR"); dir != "" {
		return dir
	}
	// 回退到 ./data
	return defaultDataDir
}

// LoadJWTSecretFromFile reads and validates the JWT secret file;
// it returns an error if the trimmed value is shorter than 32 chars to
// discourage weak secrets.
func loadJWTSecretFromFile(path string) (string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	secret := strings.TrimSpace(string(data))
	if len(secret) < 32 {
		return "", fmt.Errorf("secret too short")
	}
	return secret, nil
}

// GenerateAndSaveJWTSecret writes a 32-byte hex secret to path (mode 0600)
// and prints the export hint so operators can persist it via
// RIVISION_HUB_JWT_SECRET. Falls back to a non-persistent in-memory secret
// if the file cannot be written, in which case the operator must supply the
// secret via the env var on next boot.
func generateAndSaveJWTSecret(path string, logger *slog.Logger) string {
	// 生成 32-byte 随机密钥
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		logger.Error("无法生成 JWT secret", "error", err)
		return defaultJWTSecretPlaceholder + "-fallback-" + fmt.Sprint(time.Now().Unix())
	}
	generated := hex.EncodeToString(b)

	// 确保目录存在
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0700); err != nil {
		logger.Warn("无法创建数据目录", "dir", dir, "error", err.Error())
		// 仍然返回生成的密钥，但用户需通过环境变量配置
		logger.Warn("JWT secret 已生成，请通过环境变量持久化", "env_var", EnvJWTSecret+"="+generated)
		return generated
	}

	// 写入文件 (0600 权限，仅所有者可读写)
	if err := os.WriteFile(path, []byte(generated), 0600); err != nil {
		logger.Warn("无法保存 JWT secret 到文件", "file", path, "error", err.Error())
		logger.Warn("JWT secret 已生成，请通过环境变量持久化", "env_var", EnvJWTSecret+"="+generated)
		return generated
	}

	logger.Info("JWT secret 已自动生成并保存到文件",
		"file", path,
		"hint", fmt.Sprintf("export %s=%s", EnvJWTSecret, generated))
	return generated
}

// ResolveCORSOrigins picks the CORS whitelist from the priority chain:
//  1. Environment variable EnvCORSAllowedOrigins (comma-separated,
//     "*" = permissive)
//  2. TOML field cors_allowed_origins (if non-empty)
//  3. Maintained default ["http://localhost:5173", "http://localhost:9280"]
//
// Note: ["*"] enables permissive mode (legacy back-compat);
// an empty slice [] disables cross-origin entirely.
func resolveCORSOrigins(configValue []string) []string {
	if v := strings.TrimSpace(os.Getenv(EnvCORSAllowedOrigins)); v != "" {
		origins := splitAndTrim(v, ",")
		if len(origins) > 0 {
			return origins
		}
	}

	if len(configValue) > 0 {
		return configValue
	}

	return []string{"http://localhost:5173", "http://localhost:9280"}
}

// SplitAndTrim splits s by sep and returns the non-empty trimmed parts.
// Used to parse EnvCORSAllowedOrigins into a []string.
func splitAndTrim(s, sep string) []string {
	parts := strings.Split(s, sep)
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		t := strings.TrimSpace(p)
		if t != "" {
			out = append(out, t)
		}
	}
	return out
}
