/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    config.go
 * @Package   :    config
 * @Brief     :    Worker App 统一配置管理，支持 YAML 配置加载和环境变量覆盖
 * @Component :    Configuration
 *
 * @Config Modules:
 *   - ServerConfig   : HTTP 服务器配置 (Port, Mode, Timeout, CORS)
 *   - WorkerConfig   : Worker 节点配置 (NodeID, HubAddress, Heartbeat)
 *   - LogConfig      : 日志配置 (Level, Format, Dir)
 *   - MetricsConfig  : Prometheus 指标配置
 *   - DatabaseConfig : SQLite 数据库配置
 *   - VectorConfig   : Qdrant 向量数据库配置
 *   - VisionTaskConfig : vision-taskd 连接配置 (新增)
 *   - RelayConfig    : go2rtc 媒体 relay 配置
 *
 * @Env Override:
 *   - WORKER_PORT, WORKER_NODE_ID, WORKER_HUB_ADDRESS, LOG_LEVEL
 *   - VISION_TASKD_URL, VISION_TASKD_CONTROLLER_ID
 *
 * @Default Values:
 *   - Server Port: 9181
 *   - Metrics Port: 9091, Path: /metrics
 *   - DB Path: ./data/rivision.db
 *   - Vector Addr: http://127.0.0.1:6333
 *   - VisionTask URL: ws://127.0.0.1:9088
 *   - VisionTask Lease TTL: 30000ms
 *   - VisionTask Compute Pool Size: 4
 *   - Heartbeat Interval: 30s, Timeout: 90s
 *
 *------------------------------------------------------------------------------
 */

package config

import (
	"fmt"
	"os"
	"strconv"
	"time"

	"gopkg.in/yaml.v3"
)

// Config represents the worker_app configuration
type Config struct {
	Server     ServerConfig     `yaml:"server"`
	Worker     WorkerConfig     `yaml:"worker"`
	Log        LogConfig        `yaml:"log"`
	Metrics    MetricsConfig    `yaml:"metrics"`
	Database   DatabaseConfig   `yaml:"database"`
	Vector     VectorConfig     `yaml:"vector"`
	VisionTask VisionTaskConfig `yaml:"visiontask"`
	Relay      RelayConfig      `yaml:"relay"`
	// P0-2 (2026-10-13): 全场景周期 VLM 配置
	SceneVLM   SceneVLMConfig   `yaml:"scene_vlm"`
	// Episode Episode 合并/叙事化参数 (2026-11-02).
	//
	// ★ 为什么要有这个配置段 (bug #interactive-classes-hardcoded):
	//
	//	交互性策略与空间门控原先只能改代码 + 重编译 + 重部署,
	//	运维无法在场景演进时调整.
	//	⇒ 这里把"可交互物类别策略"和"空间距离阈值"外置为运行时配置.
	Episode EpisodeConfig `yaml:"episode"`
}

// EpisodeConfig Episode 合并 (跨类共现) 与叙事化 (动作抽取) 的可调参数.
//
// ★ 语义约定:
//
//	零值 ⇒ 走代码内的默认值 (语义类别策略 + 距离阈值 0.25).
//	即"不配置"与"配置成默认"行为完全一致 ⇒ 零值安全.
type EpisodeConfig struct {
	// MaxInteractDist 判定"人与物在交互"的空间距离上限 (归一化中心距).
	//
	//	★ 为什么用指针 (*float64):
	//	  0 是**合法取值** (关闭空间门控, 退化为纯时间判定),
	//	  与"未配置"必须能区分, 否则运维无法表达"关闭门控".
	//	  ⇒ nil = 未配置 (用默认 0.25); &0 = 显式关闭门控.
	//
	//	★ 为什么必须可配:
	//	  阈值是数据驱动的经验值, 不同场景 (近景闸机 / 远景路口) 最优值不同.
	//	  硬编码 ⇒ 换场景必须改代码.
	MaxInteractDist *float64 `yaml:"max_interact_dist"`

	// AspectRatio 画面宽高比 (W/H), 用于空间距离的**各向异性修正**.
	//
	//	★ 为什么需要:
	//	  归一化坐标在 x/y 方向比例不同 (1.0_x = W px, 1.0_y = H px).
	//	  对 1280x720, 同一个"归一化距离 0.25" ⇒ 水平 320 px / 垂直 180 px.
	//	  ⇒ 不修正就等于假定画面正方形 ⇒ 水平方向的门控宽松 78%.
	//
	//	★ 为什么用指针:
	//	  nil = 未配置 ⇒ 使用 16/9 默认值 (绝大多数监控);
	//	  显式配置 ⇒ 按机位实际分辨率设置 (竖屏机位必须改).
	//
	//	★ 单位说明: 修正后的距离以**画面高度**为基准,
	//	  即 max_interact_dist=0.25 恒等于 0.25 * H 像素.
	AspectRatio *float64 `yaml:"aspect_ratio"`

	// Interactive 可交互物类别策略 (显式配置覆盖语义默认值).
	Interactive InteractiveConfig `yaml:"interactive"`
}

// InteractiveConfig 可交互物类别的显式配置.
//
// ★ 优先级 (见 episode.InteractivePolicy.IsInteractiveClass):
//
//	固定设施排除表 (永远排除) > Classes > Prefixes > 语义类别表 > AllowExtraClasses.
//
// ★ 为什么 Classes 与 Prefixes 分开:
//
//	精确类名覆盖已知品类; 前缀覆盖品类变体
//	("handbag" / "handbag_large" / "shopper_bag") ⇒ 一条前缀覆盖一族.
type InteractiveConfig struct {
	// Classes 显式列出的可交互类 (精确匹配, 大小写不敏感).
	Classes []string `yaml:"classes"`
	// Prefixes 显式列出的可交互类前缀 (前缀匹配).
	Prefixes []string `yaml:"prefixes"`
	// AllowExtraClasses 允许"非固定设施"的额外类参与 (宽松模式).
	AllowExtraClasses bool `yaml:"allow_extra_classes"`
	// DisableSemantic 关闭"语义类别"这一层判定.
	//
	//	★ 为什么需要 (而不是靠"配置空列表"关闭):
	//	  语义类别是**兜底默认**, 空列表无法关闭它 ——
	//	  零值策略依然会按语义表判定.
	//	⇒ 需要显式开关, 否则"只想用显式白名单"的运维诉求无法表达.
	DisableSemantic bool `yaml:"disable_semantic"`
	// Categories 是**可外部扩展**的语义类目 (2026-11-02).
	//
	//	★ 为什么需要 (修复"语义类别表是有限枚举"这一上限):
	//
	//	  旧设计里"人可操作物"这一属性由**代码**定义 (五张硬编码表),
	//	  运维只能整体放宽 (AllowExtraClasses) 或整体关闭 (DisableSemantic),
	//	  **没有**"扩展语义类别"的手段.
	//	  ⇒ 新增一个业务品类 (如"工程器具"、"包装物") 必须改码 + 重编译 + 重部署.
	//
	//	★ 现在的能力:
	//	  - 新增类目: name + classes/prefixes ⇒ 立即生效, 无需改码;
	//	  - 关闭内置类目: 同名类目 + enabled: false ⇒ 灰度;
	//	  - 扩展排除项: fixed: true ⇒ 表达"固定设施"语义.
	//
	//	★ 示例:
	//	  categories:
	//	    - name: 包装物
	//	      classes: [pallet, carton_large, tote_bag]
	//	    - name: 动物
	//	      enabled: false
	//	    - name: 厂区固定设施
	//	      fixed: true
	//	      classes: [switch_cabinet]
	//
	//	★ 与内置类目同名 ⇒ **合并** (追加类名 + 覆盖启用状态),
	//	  不同名 ⇒ 作为新类目追加.
	//	★ 内置类目不可删除 (删除会导致语义漂移, 破坏可复算性),
	//	  只能通过 enabled: false 关闭.
	Categories []TaxonomyCategoryConfig `yaml:"categories"`
}

// TaxonomyCategoryConfig 是单个语义类目的配置.
type TaxonomyCategoryConfig struct {
	// Name 是类目名 (如 "载具"/"包装物"). 必须唯一.
	Name string `yaml:"name"`
	// Classes 是该类目下的类名 (精确匹配, 大小写不敏感).
	Classes []string `yaml:"classes"`
	// Prefixes 是该类目下的类名前缀 (前缀匹配).
	Prefixes []string `yaml:"prefixes"`
	// Enabled 是否启用该类目.
	//
	//	★ 用指针区分"未设置"与"显式 false":
	//	  nil ⇒ 未指定 (内置类目按默认启用; 新类目也默认启用);
	//	  &false ⇒ 显式关闭 (灰度用).
	Enabled *bool `yaml:"enabled"`
	// Fixed 为 true 表示这是**排除类目** (固定设施 —— 人只是经过).
	Fixed bool `yaml:"fixed"`
}

// ServerConfig HTTP 服务器配置
type ServerConfig struct {
	Port        int      `yaml:"port"`
	Mode        string   `yaml:"mode"`
	Timeout     int      `yaml:"timeout"`
	CORSOrigins []string `yaml:"cors_origins"`
}

// WorkerConfig Worker 节点配置
type WorkerConfig struct {
	NodeID            string `yaml:"node_id"`
	Name              string `yaml:"name"`
	HubAddress        string `yaml:"hub_address"`
	HubBasePath       string `yaml:"hub_base_path"`
	HeartbeatInterval int    `yaml:"heartbeat_interval"`
	HeartbeatTimeout  int    `yaml:"heartbeat_timeout"`
	// ServiceToken 是 Worker 管理 API 的共享密钥.
	//
	// Hub 调用 Worker 的流管理/规则程序接口时必须携带它;
	// 留空 = 仅允许私有网段访问 (不安全, 仅用于开发).
	// 环境变量覆盖: WORKER_SERVICE_TOKEN.
	ServiceToken string `yaml:"service_token"`
}

// LogConfig 日志配置
type LogConfig struct {
	Level  string `yaml:"level"`
	Format string `yaml:"format"`
	Dir    string `yaml:"dir"`
}

// MetricsConfig Prometheus 指标配置
type MetricsConfig struct {
	Enabled bool   `yaml:"enabled"`
	Port    int    `yaml:"port"`
	Path    string `yaml:"path"`
}

// DatabaseConfig SQLite 数据库配置
//
// ★ P0 FIX (2026-11-04, bug #disk-full-crash-loop):
//
//	TTLDays / CleanupInterval / AlertTTLDays 此前**全部硬编码在 main.go**,
//	运维无法在不改代码、不重编译的情况下调整数据保留策略.
//
//	实测事故 (2026-11-04, 70 节点):
//	  detections 表以 **250 万行/天** 增长 (25fps × 每帧每类别一行),
//	  而 TTL 硬编码为 30 天 ⇒ 稳态占用 = 7500 万行,
//	  实测 21 天就长到 1907 万行 / 27.8GB (主库) + 17.4GB (WAL).
//
//	⇒ TTL 必须外置为配置, 让运维按现场磁盘容量调整.
type DatabaseConfig struct {
	Path string `yaml:"path"`

	// TTLDays 检测帧保留天数 (0 = 使用默认值 30).
	//
	// detections 是**逐帧**数据 (25fps × 每类别一行), 写入速率极高,
	// 但单行价值密度低 (同一场景会重复成百上千行).
	// ⇒ 它是磁盘占用的主要来源, TTL 应按现场磁盘容量设小 (建议 3-7 天).
	//
	// 注意: 历史统计 (T2 人车通行量) 由 detection_rollup_hourly 预聚合表承担,
	// 它是按"小时桶"存储的小表, 不受本 TTL 影响 ⇒ 缩短 TTL 不会丢失趋势统计.
	TTLDays int `yaml:"ttl_days"`

	// AlertTTLDays 告警保留天数 (0 = 永久保留).
	// 告警是审计数据, 默认永久保留; 若磁盘紧张可显式设置.
	AlertTTLDays int `yaml:"alert_ttl_days"`

	// CleanupInterval 清理周期 (秒, 0 = 使用默认 1 小时).
	//
	// 原为 6 小时. 在 250 万行/天的写入速率下, 6 小时周期意味着
	// 单次清理要处理 150 万行, 期间磁盘可能已被写满.
	// ⇒ 默认收紧到 1 小时 (单次约 10 万行).
	CleanupIntervalSec int `yaml:"cleanup_interval_sec"`

	// MaxDiskUsagePct 磁盘水位阈值 (百分比, 0 = 使用默认 85/95).
	// 超过高水位触发强制 WAL checkpoint, 超过紧急水位触发删除最老检测数据.
	MaxDiskUsagePct int `yaml:"max_disk_usage_pct"`
}

// SceneVLMConfig 全场景周期 VLM 配置 (P0-2 2026-10-13)
//
// 背景: 此前 VLM 仅由 alarm 触发, 导致 95% 的 detection 无 VLM 描述.
//       解决: 每路流每 IntervalSeconds 秒抽帧 → VLM 描述 → 写入 scene_descriptions 表.
//       收益: 内容覆盖率从 5% 提升到接近 100%, 召回率从 30% 提升到 80%+.
type SceneVLMConfig struct {
	Enabled         bool   `yaml:"enabled"`           // 是否启用 (默认 true)
	IntervalSeconds int    `yaml:"interval_seconds"`  // 每路流抽帧间隔 (默认 30s)
	ModelID         string `yaml:"model_id"`          // VLM 模型 ID (默认与 alarm 共用)
	Prompt          string `yaml:"prompt"`            // 描述 prompt
	MaxTokens       int    `yaml:"max_tokens"`        // 最大 token 数 (默认 256)
	FrameQuality    int    `yaml:"frame_quality"`     // JPEG 质量 (1-100, 默认 75)
	// Concurrency 限制: 同时进行 VLM 推理的流数 (默认 2, vision-taskd NPU 资源限制)
	Concurrency int `yaml:"concurrency"`
	// TimeStart/TimeEnd 限定运行时段 (小时, 0-23, 默认 0-24 全天)
	TimeStart int `yaml:"time_start"`
	TimeEnd   int `yaml:"time_end"`
}

// VectorConfig Qdrant 向量数据库配置
type VectorConfig struct {
	Addr       string `yaml:"addr"`
	Collection string `yaml:"collection"`
}

// VisionTaskConfig vision-taskd 连接配置
type VisionTaskConfig struct {
	Enabled          bool   `yaml:"enabled"`
	URL              string `yaml:"url"`
	ControllerID     string `yaml:"controller_id"`
	LeaseTTLMs       int    `yaml:"lease_ttl_ms"`
	ComputePoolSize  int    `yaml:"compute_pool_size"`
	ConnectTimeoutMs int    `yaml:"connect_timeout_ms"`
	RequestTimeoutMs int    `yaml:"request_timeout_ms"`
	MaxTasks         int    `yaml:"max_tasks"`
}

// RelayConfig go2rtc 媒体 relay 配置
type RelayConfig struct {
	Enabled         bool   `yaml:"enabled"`
	BinaryPath      string `yaml:"binary_path"`       // go2rtc 二进制文件路径
	ConfigPath      string `yaml:"config_path"`       // go2rtc 配置文件路径
	URL             string `yaml:"url"`                // API URL (兼容)
	APIPort         int    `yaml:"api_port"`          // API 端口
	RTSPPort        int    `yaml:"rtsp_port"`         // go2rtc RTSP 监听端口
	ExternalIP      string `yaml:"external_ip"`        // 外部可访问的 IP/域名 (给浏览器用)
	OutputPortStart int    `yaml:"output_port_start"` // vision-taskd RTSP 输出端口起始 (默认 18600)
	OutputPortEnd   int    `yaml:"output_port_end"`   // vision-taskd RTSP 输出端口结束 (默认 18700)
}

// DefaultConfig 返回默认配置.
//
// ★ 环境变量读取已全部收敛到 applyEnvOverrides (2026-11-03).
//
//	原因: 原本 DefaultConfig 内部就读 env, 而 Load 的执行顺序是
//	  DefaultConfig → yaml.Unmarshal → applyEnvOverrides
//	⇒ 同一个环境变量会被读两次, 且两次读的位置不同:
//	  - 只在 DefaultConfig 读的 (WORKER_DB_PATH / QDRANT_ADDR / SCENE_VLM_*
//	    / GO2RTC_*): **yaml 会覆盖 env** —— 与运维直觉相反
//	    (运维以为 env 优先级最高);
//	  - 在 applyEnvOverrides 读的 (LOG_LEVEL / SERVER_PORT / ...):
//	    env 覆盖 yaml.
//
//	⇒ 同一个 env 变量在不同字段上语义不一致, 是隐蔽的运维陷阱.
//
//	改造后优先级明确且唯一: **默认值 < yaml < 环境变量**.
//	本函数只提供字面默认值, 不读 env.
func DefaultConfig() *Config {
	return &Config{
		Server: ServerConfig{
			Port:        9181,
			Mode:        "release",
			Timeout:     30,
			CORSOrigins: []string{"*"},
		},
		Worker: WorkerConfig{
			// 默认为空 → main.go 触发 fingerprint 自动生成 (MAC/machine-id/UUID)
			// 不再有默认值, 避免 rsync 复制目录后所有节点 node_id 相同的问题
			NodeID:            "",
			Name:              "",
			HubAddress:        "http://127.0.0.1:8080",
			HubBasePath:       "/api/v1",
			HeartbeatInterval: 30,
			HeartbeatTimeout:  90,
		},
		Log: LogConfig{
			Level:  "info",
			Format: "json",
			Dir:    "./logs",
		},
		Metrics: MetricsConfig{
			Enabled: true,
			Port:    9091,
			Path:    "/metrics",
		},
		Database: DatabaseConfig{
			Path: "./data/rivision.db",
			// ★ 默认 TTL 从 7 天收紧到 3 天 (2026-11-09, bug #disk-full-crash-loop 复发).
			//
			//	【2026-11-09 生产实测数据 (worker-mac-E001040)】
			//
			//	  detections 写入速率: 320.9 万行/天 (实测 4 天 1281 万行)
			//	  单行总占用 (主表+11 个索引+FTS5): 975 字节
			//	  ⇒ 稳态占用 = 写入速率 × TTL × 单行占用
			//
			//	    TTL=7 天  ⇒ 2246 万行 ⇒ 20.4 GB  ← 会写满 117GB 系统盘!
			//	    TTL=3 天  ⇒  963 万行 ⇒  8.7 GB  ← 安全
			//	    TTL=14 天 ⇒ 4493 万行 ⇒ 40.8 GB  ← 绝对不行
			//
			//	【原注释的估算为什么错了】
			//
			//	  原注释说 "7 天 × 250 万 = 1750 万行 ≈ 25GB, 在 117GB 系统盘上有余量".
			//	  但实际写入速率是 **320.9 万/天** (不是 250 万), 且**没有算索引与 FTS**:
			//	  索引 5.3GB + FTS 2.3GB = 主表的 2.2 倍 ⇒ 实测单行 975 字节 (不是 ~150).
			//
			//	【为什么降 TTL 是安全的】
			//
			//	  1. detections 是**逐帧**数据 (25fps × 每类别一行), 单行价值密度低;
			//	     同一场景会重复成百上千行.
			//	  2. 历史趋势统计 (T2 人车通行量) 由 detection_rollup_hourly 预聚合表承担,
			//	     它是按小时桶的小表, **不受本 TTL 影响** ⇒ 缩短 TTL 不丢趋势统计.
			//	     (rollup 是增量按水位推进的, 实测 156 行覆盖 4 天, 正常运行中)
			//	  3. maxRollupBackfillHours = 14 天, 远大于 3 天 ⇒ 停机后回填能力不受影响.
			//
			//	★ 运维仍可通过配置调整 (database.ttl_days), 无需改代码.
			TTLDays:          3,
			AlertTTLDays:     0, // 告警是审计数据, 默认永久保留
			CleanupIntervalSec: 3600,
			MaxDiskUsagePct:  95,
		},
		Vector: VectorConfig{
			Addr:       "http://127.0.0.1:6333",
			Collection: "rivision",
		},
		VisionTask: VisionTaskConfig{
			Enabled:          true,
			URL:              "ws://127.0.0.1:9088",
			ControllerID:     "rivision-worker",
			LeaseTTLMs:       30000,
			ComputePoolSize:  4,
			ConnectTimeoutMs: 10000,
			RequestTimeoutMs: 30000,
			MaxTasks:         12,
		},
		Relay: RelayConfig{
			Enabled:         true,
			BinaryPath:      "./third_party/go2rtc/bin/go2rtc",
			ConfigPath:      "",
			APIPort:         1984,
			RTSPPort:        8554,
			OutputPortStart: 18600,
			OutputPortEnd:   18700,
		},
		// P0-2 (2026-10-13): 全场景周期 VLM 默认配置
		SceneVLM: SceneVLMConfig{
			Enabled:         true,
			IntervalSeconds: 30,
			ModelID:         "", // 空=用 alarm 默认
			Prompt:          "请用50-100字客观描述画面内容,包括人物、动作、物品、场景,不要推测。",
			MaxTokens:       256,
			FrameQuality:    75,
			Concurrency:     2,
			TimeStart:       0,
			TimeEnd:         24,
		},
	}
}

// Load 从文件加载配置.
//
// ★ 默认值合并 (2026-11-03, bug #missing-yaml-section-silently-zero):
//
//	原实现:
//
//	    var cfg Config                                  // ← 零值!
//	    yaml.Unmarshal(data, &cfg)                      // 只填充 yaml 里出现的字段
//
//	⇒ **yaml 里缺失的整个段全部取 Go 零值**, 而不是 DefaultConfig() 的默认值.
//
//	生产实证: 线上 worker_app.yaml 完全没有 scene_vlm 段
//	⇒ SceneVLM.Enabled=false, IntervalSeconds=0
//	⇒ 启动日志 "enabled":false, "interval_seconds":0
//	⇒ SceneVLM 引擎从未真正工作 (scene_descriptions 表 0 行).
//
//	这个缺陷是**系统性**的: DefaultConfig() 定义了 9 个段的默认值,
//	只要 yaml 缺该段就全部静默失效, 且没有任何日志提示.
//
//	修复: 先用 DefaultConfig() 预填, 再让 yaml 覆盖.
//
//	    cfg := DefaultConfig()
//	    yaml.Unmarshal(data, cfg)      // yaml.v3 是**部分覆盖**语义:
//	                                  // 出现的字段被改写, 未出现的保留原值.
//
//	已验证 (yaml.v3 v3.0.1): 缺段场景下 name 被 yaml 改写,
//	而 scene.enabled / scene.interval 保持默认值 true / 30.
func Load(path string) (*Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read config file: %w", err)
	}

	// ★ 先填默认值, 再让 yaml 覆盖 (部分覆盖语义).
	cfg := DefaultConfig()
	if err := yaml.Unmarshal(data, cfg); err != nil {
		return nil, fmt.Errorf("parse config: %w", err)
	}

	// 应用环境变量覆盖 (env 优先级最高).
	cfg.applyEnvOverrides()

	// 验证配置
	if err := cfg.Validate(); err != nil {
		return nil, fmt.Errorf("validate config: %w", err)
	}

	return cfg, nil
}

// applyEnvOverrides 应用环境变量覆盖.
//
// ★ 统一 env 入口 (2026-11-03).
//
//	所有支持环境变量覆盖的字段都在这里集中处理.
//	之前 DefaultConfig() 内部也读 env, 导致同一变量被读两次且语义不一致
//	(详见 DefaultConfig 的注释).
//
//	现在优先级唯一且明确: **默认值 < yaml < 环境变量**.
func (c *Config) applyEnvOverrides() {
	// Server
	if port := os.Getenv("WORKER_PORT"); port != "" {
		if p, err := strconv.Atoi(port); err == nil {
			c.Server.Port = p
		}
	}

	// Worker
	if nodeID := os.Getenv("WORKER_NODE_ID"); nodeID != "" {
		c.Worker.NodeID = nodeID
	}
	if workerName := os.Getenv("WORKER_NAME"); workerName != "" {
		c.Worker.Name = workerName
	}
	if hubAddr := os.Getenv("WORKER_HUB_ADDRESS"); hubAddr != "" {
		c.Worker.HubAddress = hubAddr
	}
	if tok := os.Getenv("WORKER_SERVICE_TOKEN"); tok != "" {
		c.Worker.ServiceToken = tok
	}

	// Log
	if logLevel := os.Getenv("LOG_LEVEL"); logLevel != "" {
		c.Log.Level = logLevel
	}

	// Database
	if dbPath := os.Getenv("WORKER_DB_PATH"); dbPath != "" {
		c.Database.Path = dbPath
	}

	// Vector (Qdrant)
	if addr := os.Getenv("QDRANT_ADDR"); addr != "" {
		c.Vector.Addr = addr
	}
	if coll := os.Getenv("QDRANT_COLLECTION"); coll != "" {
		c.Vector.Collection = coll
	}

	// VisionTask
	if vtURL := os.Getenv("VISION_TASKD_URL"); vtURL != "" {
		c.VisionTask.URL = vtURL
	}
	if vtCtrl := os.Getenv("VISION_TASKD_CONTROLLER_ID"); vtCtrl != "" {
		c.VisionTask.ControllerID = vtCtrl
	}

	// Relay (go2rtc)
	if bin := os.Getenv("GO2RTC_BINARY"); bin != "" {
		c.Relay.BinaryPath = bin
	}
	if cfgPath := os.Getenv("GO2RTC_CONFIG"); cfgPath != "" {
		c.Relay.ConfigPath = cfgPath
	}

	// SceneVLM (全场景周期 VLM)
	//
	// ★ 这些 env 之前只在 DefaultConfig 里读 ⇒ yaml 会覆盖它们 (优先级反了).
	//   现在统一到 env 层 ⇒ env 优先级最高, 与其它段一致.
	if v := os.Getenv("SCENE_VLM_ENABLED"); v != "" {
		if b, ok := parseBool(v); ok {
			c.SceneVLM.Enabled = b
		}
	}
	if v := os.Getenv("SCENE_VLM_INTERVAL"); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			c.SceneVLM.IntervalSeconds = n
		}
	}
	if v := os.Getenv("SCENE_VLM_MODEL_ID"); v != "" {
		c.SceneVLM.ModelID = v
	}
	if v := os.Getenv("SCENE_VLM_PROMPT"); v != "" {
		c.SceneVLM.Prompt = v
	}
	if v := os.Getenv("SCENE_VLM_MAX_TOKENS"); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			c.SceneVLM.MaxTokens = n
		}
	}
	if v := os.Getenv("SCENE_VLM_FRAME_QUALITY"); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			c.SceneVLM.FrameQuality = n
		}
	}
	if v := os.Getenv("SCENE_VLM_CONCURRENCY"); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			c.SceneVLM.Concurrency = n
		}
	}
}

// parseBool 解析布尔型环境变量值.
//
// 返回 ok=false 表示值无法识别 (调用方应保留原值, 而不是静默改成 false).
func parseBool(v string) (bool, bool) {
	switch v {
	case "1", "true", "TRUE", "True", "yes", "YES":
		return true, true
	case "0", "false", "FALSE", "False", "no", "NO":
		return false, true
	}
	return false, false
}

// Validate 验证配置
func (c *Config) Validate() error {
	if c.Server.Port <= 0 || c.Server.Port > 65535 {
		return fmt.Errorf("invalid server port: %d", c.Server.Port)
	}

	if c.Metrics.Port <= 0 || c.Metrics.Port > 65535 {
		return fmt.Errorf("invalid metrics port: %d", c.Metrics.Port)
	}

	if c.Worker.HubAddress == "" {
		return fmt.Errorf("hub address is required")
	}

	if c.VisionTask.URL == "" {
		return fmt.Errorf("vision-taskd URL is required")
	}

	return nil
}

// GetVisionTaskConfig 返回 vision-taskd 配置
func (c *Config) GetVisionTaskConfig() *VisionTaskConfig {
	return &c.VisionTask
}

// GetServerAddr 返回服务器地址
func (c *Config) GetServerAddr() string {
	return fmt.Sprintf(":%d", c.Server.Port)
}

// GetMetricsAddr 返回指标服务器地址
func (c *Config) GetMetricsAddr() string {
	return fmt.Sprintf(":%d", c.Metrics.Port)
}

// GetHubURL 返回 Hub URL
func (c *Config) GetHubURL() string {
	return fmt.Sprintf("%s%s", c.Worker.HubAddress, c.Worker.HubBasePath)
}

// GetHeartbeatInterval 返回心跳间隔
func (c *Config) GetHeartbeatInterval() time.Duration {
	return time.Duration(c.Worker.HeartbeatInterval) * time.Second
}

// GetHeartbeatTimeout 返回心跳超时
func (c *Config) GetHeartbeatTimeout() time.Duration {
	return time.Duration(c.Worker.HeartbeatTimeout) * time.Second
}

// getEnvOrDefault 获取环境变量或默认值
func getEnvOrDefault(key, defaultVal string) string {
	if val := os.Getenv(key); val != "" {
		return val
	}
	return defaultVal
}

// getEnvOrDefaultInt 获取环境变量整数值或默认值
func getEnvOrDefaultInt(key string, defaultVal int) int {
	if val := os.Getenv(key); val != "" {
		if n, err := strconv.Atoi(val); err == nil {
			return n
		}
	}
	return defaultVal
}

// getEnvOrDefaultBool 获取环境变量布尔值或默认值
func getEnvOrDefaultBool(key string, defaultVal bool) bool {
	if val := os.Getenv(key); val != "" {
		switch val {
		case "1", "true", "TRUE", "True", "yes", "YES":
			return true
		case "0", "false", "FALSE", "False", "no", "NO":
			return false
		}
	}
	return defaultVal
}
