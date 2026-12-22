/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    registry.go
 * @Brief     :    Worker node registry, heartbeat tracking and stream assignment.
 * @History   :
 *    2026-08-10 注释补全
 *------------------------------------------------------------------------------
 */

// Package worker provides worker node registry and management.
package worker

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"github.com/rivision/rivision_hub/hub_app/pkg/serviceauth"
)

// Registry manages worker nodes.
//
// P0-3: 新增 detectionIndex (detection_id → worker_id) 反查索引。
// 用于 GetWorkerByDetection 真正按 detection_id 找到持有该 detection 的 worker，
// 不再退化为 SelectLeastLoaded()。
//
// P0 FIX (2026-08-17): 新增 ghostOfflineTTL + persistence
//   - ghostOfflineTTL: 离线多久 evict，cleanup() 用
//   - persistentStore: 可选 SQLite 后端，重启后恢复 entries
//   - logger: 结构性日志（替代之前的 log.Printf）
type Registry struct {
	mu             sync.RWMutex
	workers        map[string]*Worker
	streams        map[string]*StreamAssignment
	detectionIndex map[string]string // detection_id → worker_id (P0-3)
	cfg            Config
	cleanupCtx     context.Context
	cleanupCancel  context.CancelFunc
	onAssigned     func(*StreamAssignment)
	// ★ P0 FIX (2026-08-17): 离线 worker 多久自动 evict，默认 24h
	ghostOfflineTTL time.Duration
	// ★ P0 FIX (2026-08-17): 可选持久化后端，nil 表示纯内存模式
	persistentStore PersistentStore
	// ★ 结构性日志，方便 /nodes 列表问题在生产环境排查
	logger *slog.Logger
	// releaseQueue 是"释放 worker 流"的后台重试队列.
	//
	// ★ 为什么需要:
	//
	//	worker 在自愈期间持有 task 生命周期锁 (最长 ~120s), 而 Hub 的
	//	DELETE 请求只有 15s. 请求超时后 worker 可能仍在处理, 也可能
	//	根本没开始处理 ⇒ 若 Hub 就此放弃, 摄像头已从 DB 删除, 但 worker
	//	上的任务与流会永久残留 (端口/go2rtc/sqlite 全占着).
	//
	//	⇒ 失败的释放请求进入该队列, 由后台按退避重试, 直到 worker 确认
	//	  删除后才结束.
	releaseQueue chan releaseRetryTask
	releaseOnce  sync.Once
}

// releaseRetryTask 是一个待重试的流释放任务.
type releaseRetryTask struct {
	workerID string
	streamID string
	attempt  int
	// requestedAt 是发起释放的时间. 用于区分"同一份旧分配"与"重建后的新分配".
	requestedAt time.Time
}

// releaseRetryMaxAttempts 单个释放任务的最大尝试次数.
const releaseRetryMaxAttempts = 12

// releaseRetryBaseDelay 首次重试间隔; 之后线性退避 (最坏总时长约 10 分钟).
const releaseRetryBaseDelay = 5 * time.Second

// releaseQueueSize 队列容量. 超出时丢弃并告警 (正常部署远达不到).
const releaseQueueSize = 256

// Config holds registry configuration.
type Config struct {
	MaxWorkers        int
	HeartbeatInterval time.Duration
	HeartbeatTimeout  time.Duration
}

// Worker represents a worker node.
//
// 字段命名：所有导出字段必须显式标注 json tag，序列化输出 snake_case，
// 与前端 store/node.ts 的字段读取 (raw.id / raw.name / raw.ip …) 保持一致。
// 历史教训：2026-08-10 前端曾显示 "Unknown" + "127.0.0.1"，根因就是这里
// 漏写 tag 导致输出大写 "ID/Name/IP"，前端全部读不到。
//
// ModelConfigs (2026-08-11)：worker 注册时上报的每个模型详细配置，
// 透传给前端 /api/v1/nodes/:id，方案 C 的 worker 视角模型清单来源。
type Worker struct {
	ID              string        `json:"id"`
	Name            string        `json:"name"`
	IP              string        `json:"ip"`
	Port            int           `json:"port"`
	Status          WorkerStatus  `json:"status"`
	// AdminDisabled 是管理员通过 /nodes/:id/disable 设置的标记.
	//
	// ★ 与 Status 分离: Status 反映"节点现在怎么样" (心跳/清理循环维护),
	//   AdminDisabled 反映"管理员希望它怎样". 混用会导致禁用被下一次
	//   心跳覆盖. 禁用的节点不再参与新流调度.
	AdminDisabled bool `json:"admin_disabled"`
	Capabilities    []string      `json:"capabilities"`
	MaxChannels     int           `json:"max_channels"`
	CurrentChannels int           `json:"current_channels"`
	NPUTops         int           `json:"npu_tops"`
	CPUCores        int           `json:"cpu_cores"`
	MemoryMB        int64         `json:"memory_mb"`
	Models          []string      `json:"models"`
	LastSeen        time.Time     `json:"last_seen"`
	RegisteredAt    time.Time     `json:"registered_at"`

	// Endpoints 保存 worker 注册时上报的各服务地址 (P0-1 初始化).
	// Hub 通过 Endpoints.APIBase 主动调用 Worker 的 H1/H2 端点.
	Endpoints WorkerEndpoints `json:"endpoints"`

	// LatestMetrics 保存最近一次心跳中的 metrics,
	// 用于 /nodes/{id}/status 真正返回 CPU/内存/NPU/活动流/FPS,
	// 而不是占位 0。
	LatestMetrics WorkerMetrics `json:"latest_metrics"`

	// ModelConfigs 保存 worker 注册时上报的每个模型详细配置
	// (类型/路径/版本/阈值等)。方案 C：worker 视角 (per-node) 的模型清单。
	// 在 NodeGet 返回时被透传给前端，前端用 /api/v1/nodes + /api/v1/nodes/:id
	// 拿到真实在跑的模型，与 /api/v1/models/all 的"管理员配置视角"合并展示。
	ModelConfigs []ModelConfig `json:"model_configs"`

	// ProtocolVersion 保存 worker 注册时上报的协议版本 ("v1" / "v2").
	//
	// 为什么要存: 注册接口**校验**了这个值 (拒绝非 v1/v2), 但此前**校验完就丢** ——
	// Worker 结构体里没有对应字段, 于是运维在 /api/v1/nodes 上看不到任何节点
	// 声明自己跑的是哪一版协议。协议 v2 的能力协商退化成"Hub 下发时看边缘返不返
	// 404", 少了"先问清楚"这一步。
	//
	// 空值表示 worker 没有上报该字段 (旧 worker), 按 v1 处理。
	ProtocolVersion string `json:"protocol_version,omitempty"`

	// SoftwareVersion 保存 worker 上报的软件版本 (如 "2.0.0")。
	// 与 ProtocolVersion 同批补上 —— 排查"某个节点行为不对"时, 先要能说出
	// 它跑的是哪一版。
	SoftwareVersion string `json:"software_version,omitempty"`

	// InstanceID 保存 worker 上报的启动实例唯一 ID。
	// 重启后实例 ID 变化, 可以据此区分"同一节点重启了"与"节点换了台机器"。
	InstanceID string `json:"instance_id,omitempty"`
}

// WorkerStatus represents the status of a worker.
type WorkerStatus string

const (
	StatusOnline   WorkerStatus = "online"
	StatusDegraded WorkerStatus = "degraded"
	StatusOffline  WorkerStatus = "offline"
)

// StreamAssignment represents a stream assignment to a worker.
type StreamAssignment struct {
	ID         string
	CameraID   string
	CameraName string
	RTSPURL    string
	Protocol   string
	WorkerID   string
	Status     StreamStatus
	Config     StreamConfig
	AssignedAt time.Time

	// ★★★ 2026-11-09 (bug #hub-instant-delete-on-transient-error):
	//
	//	ErrorSince 记录"进入 error 状态"的时刻.
	//
	//	【原问题】
	//
	//	StatusReport 里只要收到**一次** status=error 的上报, 就立即
	//	SendStreamReleaseRequest + ReleaseStream ⇒ worker 收到 DELETE
	//	⇒ DeleteStream ⇒ task.delete ⇒ remove_all(storage_root/<task_id>/)
	//	⇒ 该摄像头的**全部历史告警截图**消失.
	//
	//	而 worker 的 status=error 有大量**瞬态**来源:
	//	  - vision-taskd 重启 ⇒ task 退化为 Failed ⇒ worker 状态同步写成 error;
	//	  - 事件驱动 Failed ⇒ worker 直接置 error (manager.go:1831);
	//	  - go2rtc 短暂不可用 ⇒ error.
	//
	//	这些瞬态**自愈周期是秒级**, 而删除是**不可逆**的.
	//
	//	【实测铁证 (2026-11-09 10:02:25~10:02:30, 生产链路)】
	//
	//	  worker:  status=error (vt 重启导致)
	//	  hub:     10:02:25  stream status changed  from=running to=error
	//	  hub:     10:02:30  StatusReport: failed to notify worker of stream release
	//	                    (DELETE http://10.5.90.47:9181/api/v1/streams/cam-1f5be...)
	//	  worker:  10:02:30  stream deleted and output port released
	//	  ⇒ 11768 个历史快照全部消失, 且发生在 vt 重启**之前** (10:02:32).
	//
	//	【修复】
	//
	//	进入 error 后**必须持续 stream_error_grace_period** 仍未恢复,
	//	才认为这条流真的死了. 期间只更新状态, 不释放.
	//
	//	⇒ 让瞬态错误有时间自愈 (worker 的就地复活路径需要秒级时间),
	//	  避免"自愈还没跑完, 证据先被删了".
	ErrorSince time.Time

	// ErrorReports 记录连续上报 error 的次数 (用于日志与诊断).
	// 状态离开 error 时归零.
	ErrorReports int
}

// StreamStatus represents the status of a stream.
type StreamStatus string

const (
	StreamStatusStarting StreamStatus = "starting"
	StreamStatusRunning  StreamStatus = "running"
	StreamStatusError    StreamStatus = "error"
	StreamStatusStopped  StreamStatus = "stopped"
)

// ★★★ 2026-11-09 (bug #hub-instant-delete-on-transient-error):
//
//	StreamErrorGracePeriod 是"流进入 error 状态后, 允许它自愈的时间窗口".
//
//	【为什么必须有】
//
//	worker 上报的 error 有大量**瞬态**来源 (vision-taskd 重启、事件驱动的
//	Failed、go2rtc 短暂不可用). 这些场景的自愈周期是**秒级** ——
//	worker 的就地复活路径 (task.stop → task.start) 也正是秒级.
//
//	而删除是**不可逆**的:
//	  Hub 发 DELETE → worker DeleteStream → task.delete
//	  → remove_all(storage_root/<task_id>/) → 历史告警截图全部消失.
//
//	⇒ 原实现"收到一次 error 就删"会让**自愈还没跑完, 证据先被删了**.
//
//	【实测铁证 (2026-11-09 10:02, 生产链路)】
//
//	  10:02:25  hub:  stream status changed from=running to=error
//	  10:02:30  hub:  StatusReport: failed to notify worker of stream release
//	                 (DELETE http://10.5.90.47:9181/api/v1/streams/cam-1f5be...)
//	  10:02:30  worker: stream deleted and output port released
//	  10:02:32  systemd: Stopped vision-taskd.service   ← vt 重启发生在**之后**
//	  ⇒ 11768 个历史快照在 vt 重启前就被删了.
//
//	【为什么取 120s (2026-11-09 从 90s 上调)】
//
//	  - 必须 > worker 就地复活的完整周期 (stop+start+WaitOperation+RTSP 探测,
//	    实测 10~30s) + 至少 2 个 reconcile tick (60s) 的余量;
//	  - 必须 < 用户可感知的"摄像头挂了"阈值 (Hub 前端通常容忍 1~2 分钟);
//
//	★ 为什么从 90s 上调到 120s:
//
//	  worker 侧的"复活失败升级"机制 (restartFailEscalationThreshold=5)
//	  需要连续 5 个 reconcile tick (≈5 分钟) 才会把流置为 error.
//
//	  若 grace period 仍是 90s:
//	    - 慢机器上的一次瞬时 error → Hub 在 90s 后就释放 (DELETE);
//	    - 删掉了 worker 本来能在 120s 内自愈的流 ⇒ 证据被删.
//
//	  120s 覆盖: 1 次瞬时自愈 (30s) + 2 个 reconcile tick (120s).
//	  ⇒ 在 worker 仍有自愈希望时, Hub 不会先下手.
//
//	  ★ 代价: 真·故障流要多占用 30s 通道配额. 可接受 —— 配额回收
//	    慢了 30s, 但避免了"误删正在自愈的流"这个更严重的代价.
const StreamErrorGracePeriod = 120 * time.Second

// StreamConfig holds stream configuration.
type StreamConfig struct {
	SampleFPS int        `json:"sample_fps"`
	AIConfigs []AIConfig `json:"ai_configs"`
}

// AIConfig holds AI model configuration.
//
// 字段语义：
//
//   - Type:           "detection" | "vlm" | "clip" | "track" | "pose" ...
//
//   - ModelID:        模型 ID，对应 worker 端 [models] INDEX.yaml
//
//   - Enabled:        是否启用
//
//   - Threshold:      检测/分类阈值 (0~1)，用于 detection/clip
//
//   - IntervalSeconds: 推理间隔 (秒)；0 表示每帧都跑；>0 表示每隔 N 秒跑一次
//     用于 vlm/clip/pose 等大模型，避免逐帧调用
//
//   - TopK:           Top-K 截断，仅返回置信度最高的 K 个结果
//
//   - Prompt:         VLM/Prompt 类模型的文本提示（可选）
//
//   - StoreEmbedding: JSON tag 保留 `store_embedding` 以兼容 Worker 端 (worker_app 仍叫此名)
//
//     📌 **名词澄清 (2026-08-03)**: Hub 不调用 llama-server Embeddings API (已确认删除)。
//     此字段 `StoreEmbedding` 仅是 JSON 协议名沿用——它控制 Worker 是否把模型
//     输出存入 Qdrant 向量库 (Hub 端不参与 embedding 计算)。
//
//   - GenerateThumbnail: 是否同时生成缩略图
//
//   - MinConfidence:  触发 CLIP 的最小 YOLO 置信度 (clip_infer_mode=trigger 时使用)
type AIConfig struct {
	Type              string  `json:"type"`
	ModelID           string  `json:"model_id"`
	Enabled           bool    `json:"enabled"`
	Threshold         float64 `json:"threshold,omitempty"`
	IntervalSeconds   int     `json:"interval_seconds,omitempty"`
	TopK              int     `json:"top_k,omitempty"`
	Prompt            string  `json:"prompt,omitempty"`
	StoreEmbedding    bool    `json:"store_embedding,omitempty"`
	GenerateThumbnail bool    `json:"generate_thumbnail,omitempty"`
	MinConfidence     float64 `json:"min_confidence,omitempty"`
}

// RegisterRequest 表示 worker 注册请求
//
// 字段说明：
//   - 必填：id, name, ip, port
//   - 选填但强烈建议：protocol_version, software_version, endpoints
//   - 后向兼容：未填写的字段按默认值处理 (空字符串/空数组)
type RegisterRequest struct {
	ID          string   `json:"id" binding:"required"`
	Name        string   `json:"name"`
	IP          string   `json:"ip"`
	Port        int      `json:"port"`
	Capabilities []string `json:"capabilities"` // 旧 worker 兼容: []string
	CapabilitiesV2 WorkerCapabilities `json:"capabilities_v2"` // 新 worker: 结构体对象 (2026-08-03)
	MaxChannels int      `json:"max_channels"`
	Models      []string `json:"models"`
	NPUTops     int      `json:"npu_tops"`
	CPUCores    int      `json:"cpu_cores"`
	MemoryMB    int64    `json:"memory_mb"`

	// v2 扩展字段
	ProtocolVersion string          `json:"protocol_version,omitempty"` // "v1"
	SoftwareVersion string          `json:"software_version,omitempty"` // "2.0.0"
	InstanceID      string         `json:"instance_id,omitempty"`      // 启动实例唯一 ID
	Endpoints       WorkerEndpoints `json:"endpoints,omitempty"`        // worker 提供的多个端点
}

// ModelConfig 模型配置描述 (Worker → Hub 上报时附带)
//
// 与 Worker internal/node/manager.go:ModelConfig 字段保持一致：
//   - Type/ModelID/Enabled: 基本标识
//   - IntervalSeconds: 推理间隔 (秒), 0 表示每帧
//   - TopK: Top-K 截断
//   - StoreEmbedding: 是否存向量库
//   - GenerateThumbnail: 是否生成缩略图
//   - Threshold: 置信度阈值
//   - MinConfidence: 触发 CLIP 的最小 YOLO 置信度
type ModelConfig struct {
	Type              string  `json:"type"`
	ModelID           string  `json:"model_id"`
	Enabled           bool    `json:"enabled"`
	IntervalSeconds   int     `json:"interval_seconds,omitempty"`
	TopK              int     `json:"top_k,omitempty"`
	Threshold         float64 `json:"threshold,omitempty"`
	StoreEmbedding    bool    `json:"store_embedding,omitempty"`
	GenerateThumbnail bool    `json:"generate_thumbnail,omitempty"`
	MinConfidence     float64 `json:"min_confidence,omitempty"`
}

// WorkerCapabilities Worker v2 capabilities (结构体格式, 2026-08-03)
// 同时保持 Capabilities []string 向后兼容.
type WorkerCapabilities struct {
	YoloEnabled   bool          `json:"yolo_enabled"`
	VlmEnabled   bool          `json:"vlm_enabled"`
	ClipEnabled  bool          `json:"clip_enabled"`
	MaxStreams   int           `json:"max_streams"`
	Models       []string      `json:"models,omitempty"`
	ModelConfigs []ModelConfig `json:"model_configs,omitempty"` // Worker 上报的模型详细配置
}

// WorkerEndpoints 表示 worker 提供的多个端点
type WorkerEndpoints struct {
	// APIBase worker HTTP API 根地址，例如 http://192.168.1.100:9181
	// Hub 通过此地址调用 streams/receive、search/query 等
	APIBase string `json:"api_base,omitempty"`
	// Metrics worker Prometheus 指标地址，例如 http://192.168.1.100:9091/metrics
	Metrics string `json:"metrics,omitempty"`
	// AI worker_ai 接入地址 (Unix socket 仅本机有效，TCP 用于跨主机)
	// 例：unix:///run/rivision/worker_ai.sock 或 ws://192.168.1.100:9182
	AI string `json:"ai,omitempty"`

	// ★ 监控页流地址 (P0-FIX): Worker 上报的 go2rtc 端点基址
	// Stream go2rtc RTSP 基础地址, 例: rtsp://192.168.1.100:8556
	Stream string `json:"stream,omitempty"`
	// Media go2rtc HTTP API 基础地址, 例: http://192.168.1.100:1984
	// 浏览器可用的播放 URL 模板:
	//   - {Media}/api/stream.flv?src={cameraId}  HTTP-FLV
	//   - {Media}/api/stream.mp4?src={cameraId}  HTTP-fMP4
	//   - {Media}/api/stream.m3u8?src={cameraId} HLS
	//   - {Media}/api/ws?src={cameraId}         WebSocket MSE
	Media string `json:"media,omitempty"`
}

// RegisterResponse represents a worker registration response.
type RegisterResponse struct {
	Success          bool       `json:"success"`
	NodeID           string     `json:"node_id,omitempty"`
	AssignedChannels []string   `json:"assigned_channels,omitempty"`
	Config           *HubConfig `json:"config,omitempty"`
	Error            string     `json:"error,omitempty"`
}

// HubConfig holds configuration returned to worker.
type HubConfig struct {
	HeartbeatInterval int `json:"heartbeat_interval"`
	StreamTimeout     int `json:"stream_timeout"`
}

// HeartbeatRequest represents a worker heartbeat request.
type HeartbeatRequest struct {
	NodeID    string         `json:"node_id"`
	Status    WorkerStatus   `json:"status"`
	Metrics   *WorkerMetrics `json:"metrics,omitempty"`
	Timestamp int64          `json:"timestamp"`
}

// WorkerMetrics holds worker metrics.
type WorkerMetrics struct {
	CPUPercent    float64 `json:"cpu_percent"`
	MemoryPercent float64 `json:"memory_percent"`
	NPUPercent    float64 `json:"npu_percent"`
	ActiveStreams int     `json:"active_streams"`
	FPSAvg        float64 `json:"fps_avg"`
}

// HeartbeatResponse represents a worker heartbeat response.
type HeartbeatResponse struct {
	Success      bool          `json:"success"`
	PendingTasks []PendingTask `json:"pending_tasks,omitempty"`
	Error        string        `json:"error,omitempty"`
}

// PendingTask represents a pending task for worker.
type PendingTask struct {
	Type     string `json:"type"`
	CameraID string `json:"camera_id,omitempty"`
	Priority string `json:"priority,omitempty"`
}

// StreamReceiveRequest represents a stream receive request from Hub.
//
// Bug #3: request_id 是幂等键——Worker 端根据 request_id 做去重，
// 避免 Hub 重试时 Worker 重复启动同一路流。
type StreamReceiveRequest struct {
	RequestID string       `json:"request_id"` // 幂等键，可选
	CameraID   string       `json:"camera_id"`
	CameraName string       `json:"camera_name"`
	RTSPURL    string       `json:"rtsp_url"`
	Protocol   string       `json:"protocol"`
	Config     StreamConfig `json:"config"`
	// ConfigDigest 是本次下发配置的 SHA256 摘要.
	//
	// ★ 近期修复 (2026-11-03, bug #config-drift-detection-dead):
	//
	//   上游契约 (Reconnect_Recovery_Guide_CN.md §2.1) 要求用 config_digest
	//   检测配置漂移: "daemon 有、外部有，但 digest 不同 → 标记 ConfigDrift".
	//
	//   此前 digest 只存在于 Hub 内部 (用于 UpdateCamera 时判断是否重建),
	//   **从未下发给 worker**. worker 侧 streams.config_digest 列恒为空串 ⇒
	//   worker 完全无法感知"配置变了但 URL 没变" ⇒ 漂移检测链路整条失效.
	//
	//   现在由 Hub (业务配置的权威来源) 计算并下发, worker 持久化后与上次比对.
	//
	//   为空时 (旧版 Hub) worker 退化为本地自算, 不与 Hub 的摘要混用.
	ConfigDigest string `json:"config_digest,omitempty"`
	// CameraLocation 是摄像头的**位置语义** (如 "东门"/"收银台"/"3 号车间").
	//
	// ★ 2026-11-03 (bug #episode-zone-always-empty):
	//
	//	为什么必须下发:
	//	  Episode 表有 `zone` 列, 但此前**从未被赋值** ⇒ 全表为空.
	//	  根因: Worker 侧**没有摄像头元数据表** (无 cameras 表),
	//	        且 Hub→Worker 的建流协议**不含位置字段**
	//	        ⇒ Worker 无从得知摄像头在哪儿.
	//
	//	为什么必须由 Hub 下发 (而不是 Worker 自己推断):
	//	  摄像头位置是**业务配置**, 权威来源是 Hub 的 cameras.location
	//	  (该字段已有活跃消费方: IntentParser 地点映射 / reranker 上下文 / LLM prompt).
	//	  ⇒ 与 detection 层共用同一份 location, 保证两层语义一致.
	//
	//	为什么 location 与 zone 并存 (而不是只留一个):
	//	  location: 摄像头**位置关键词** ("东门"), 用于意图匹配与展示.
	//	  zone:     摄像头所属**区域** ("东门区域"), 是 Site→Zone→Camera 层级的中间层.
	//	  ⇒ 二者粒度不同, 可同时非空 (zone 可由 location 派生, 但允许独立配置).
	//
	//	兼容性: 为空时 (旧版 Hub) Worker 保持现状 (zone 为空), 不影响现有行为.
	CameraLocation string `json:"camera_location,omitempty"`

	// CameraZoneID 是摄像头所属**区域**的 ID (指向 Hub 的 zones 表).
	//
	// ★ 2026-11-04 (bug #episode-zone-always-empty 的上游根因修复):
	//
	//	为什么仅有 CameraLocation 不够:
	//	  CameraLocation 是**自由文本** ("东门"), 表达不了:
	//	    ① 层级归属 ("这个摄像头属于哪个厂房/园区")
	//	    ② 父子关系 ("东门" 与 "东门A区" 是并列还是父子)
	//	    ③ 时点快照 (摄像头换区域后, 历史事件应记着**当时**的区域)
	//	  ⇒ 实测线上 zone 值确实分裂成 "东门"(589) 与 "东门A区"(1668) 两种,
	//	    用户问 "东门" 只能靠 LIKE 碰运气.
	//
	//	为什么必须由 Hub 下发:
	//	  zones 表是 Hub 的**权威空间元数据**, Worker 无从得知.
	//
	//	为什么 ID 比名字可靠:
	//	  区域改名时 ID 不变 ⇒ 历史 Episode 引用的区域不会悬空.
	//
	//	兼容性: 为空时 (旧版 Hub) Worker 退回 camera_location 路径.
	CameraZoneID string `json:"camera_zone_id,omitempty"`

	// CameraZoneName 是区域名称 (如 "东门"/"东门A区").
	//
	// ★ 为什么同时下发 ID 和名字:
	//   ID 用于**精确过滤** (索引友好), 名字用于**展示与语义匹配**
	//   (Episode 的 title/summary 里的地点词、LLM prompt).
	//   ⇒ 两者互补, 缺一不可.
	CameraZoneName string `json:"camera_zone_name,omitempty"`

	// CameraSiteID 是区域所属**站点**的 ID (指向 Hub 的 sites 表).
	//
	// ★ 为什么需要:
	//   支持"园区 A 发生过什么"这种**站点级**聚合查询.
	//   ⇒ 检索时按 site_id 召回该站点下所有区域的 Episode.
	CameraSiteID string `json:"camera_site_id,omitempty"`

	// CameraSiteName 是站点名称 (如 "园区A").
	CameraSiteName string `json:"camera_site_name,omitempty"`

	// CameraZonePath 是区域的**层级路径** (如 "园区A/1 号厂房/东门").
	//
	// ★ 为什么需要路径:
	//   Episode 的自然语言摘要里带上完整路径 ⇒ LLM 能理解
	//   "这个事件发生在园区A 的 1 号厂房 的 东门",
	//   从而正确回答 "1 号厂房发生过什么".
	//   ⇒ 层级信息以**可读文本**形式进入语义层, 而不只是内部 ID.
	CameraZonePath string `json:"camera_zone_path,omitempty"`
}

// StreamReceiveResponse represents a stream receive response from Worker.
type StreamReceiveResponse struct {
	Success  bool         `json:"success"`
	StreamID string       `json:"stream_id,omitempty"`
	Status   StreamStatus `json:"status,omitempty"`
	Error    string      `json:"error,omitempty"`
	// ErrorCode 是 Worker 从 vision-taskd 解析出的错误码（如 ControllerLeaseExpired）。
	// 用于 Hub 精确区分可重试错误（lease 相关）和永久错误。
	ErrorCode string `json:"error_code,omitempty"`
}

// StatusReportRequest represents a status report from worker.
type StatusReportRequest struct {
	NodeID    string       `json:"node_id"`
	Streams   []StreamInfo `json:"streams"`
	Timestamp int64        `json:"timestamp"`
}

// StreamInfo represents stream status information.
type StreamInfo struct {
	StreamID      string       `json:"stream_id"`
	CameraID      string       `json:"camera_id"`
	Status        StreamStatus `json:"status"`
	FPS           float64      `json:"fps"`
	NPUUsage      float64      `json:"npu_usage"`
	LastFrameTime int64        `json:"last_frame_time"`
}

// SearchQueryRequest represents a search query request.
type SearchQueryRequest struct {
	QueryID   string        `json:"query_id"`
	Query     string        `json:"query"`
	CameraIDs []string      `json:"camera_ids"`
	TimeStart int64         `json:"time_start"`
	TimeEnd   int64         `json:"time_end"`
	Limit     int           `json:"limit"`
	Options   SearchOptions `json:"options"`
}

// SearchOptions holds search options.
//
// 架构说明 (2026-08-03):
//
//	LLM 重排 **不在 Worker 端执行**, 也不在 Hub→Worker 的请求中携带。
//	Worker 仅做 FTS5 + Qdrant 召回, 由 Hub 端在拿到所有 Worker 结果后
//	统一执行 RRF + LLM 重排 (复用 Hub 端 llama-server, 单实例)。
//
// 因此 SearchOptions 不再含 EnableLLMRerank / Rerank 字段。
// Hub 端 LLM 重排由 internal/search.Options.EnableLLMRerank 控制。
type SearchOptions struct {
	EnableClip bool `json:"enable_clip"`
}

// SearchResult represents a single search result.
type SearchResult struct {
	ID           string  `json:"id"`
	CameraID     string  `json:"camera_id"`
	// ★ P0 FIX (2026-10-27, bug #search-shows-camera-id):
	//   前端 AlertCard/SummaryCard 的渲染规则是 `camera_name || camera_id`,
	//   但这个 API 出口结构体一直没有 camera_name ⇒ 回退分支永远命中,
	//   用户看到的是 `📹 cam-0341060fe6ad7b8f` 而不是「东门A」.
	//   与 thumbnail_url / bbox 是同一类"出口手工搬运漏字段"的问题.
	CameraName   string  `json:"camera_name,omitempty"`
	Timestamp    int64   `json:"timestamp"`
	ClassName    string  `json:"class_name,omitempty"`    // YOLO 类别名 (英文, 如 "bicycle")
	ClassZhName  string  `json:"class_zh_name,omitempty"` // YOLO 类别中文名 (如 "自行车")
	Description  string  `json:"description"`
	// P1-DT: 服务端智能展示标题 (e.g. "东门A - 戴帽行人")
	DisplayTitle string  `json:"display_title,omitempty"`
	Score        float64 `json:"score"`
	ThumbnailURL string  `json:"thumbnail_url"`

	// ★ P0 FIX (2026-10-27, bug #heatmap-no-bbox):
	//   bbox (归一化 0..1) 必须出现在对外响应里, 否则前端热力图拿不到空间信息.
	//   这个结构是 API 出口的最后一道手工拷贝点 —— ThumbnailURL 曾在这里
	//   被漏掉过一次 (bug #search-thumbnail-empty), bbox 是同一类问题.
	BBoxX1 float64 `json:"bbox_x1,omitempty"`
	BBoxY1 float64 `json:"bbox_y1,omitempty"`
	BBoxX2 float64 `json:"bbox_x2,omitempty"`
	BBoxY2 float64 `json:"bbox_y2,omitempty"`
}

// SearchResponse represents a search response.
type SearchResponse struct {
	QueryID string         `json:"query_id"`
	NodeID  string         `json:"node_id"`
	Results []SearchResult `json:"results"`
	Total   int            `json:"total"`
	Error   string         `json:"error,omitempty"`
}

// NewRegistry creates a new worker registry.
//
// P0 FIX (2026-08-17): 多了 logger / ghostOfflineTTL / persistentStore 三个可选参数
// 以兼容既有调用方式（直接传 worker.Config 仍然可用，logger 会用默认 nop logger）。
func NewRegistry(cfg Config) *Registry {
	return NewRegistryWithDeps(cfg, nil, nil)
}

// NewRegistryWithDeps 是扩展入口，允许注入 logger 与持久化后端。
// logger/persistentStore 传 nil 也可（logger 用默认 nop，store 用纯内存）。
//
// 额外：当 persistentStore 非 nil 时，会异步从 SQLite LoadAll 回放历史 worker，
// 重建内存索引 —— 解决 Hub 重启后空列表 + 短暂 UI blank 的痛点。
func NewRegistryWithDeps(cfg Config, logger *slog.Logger, store PersistentStore) *Registry {
	ctx, cancel := context.WithCancel(context.Background())
	if logger == nil {
		logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	r := &Registry{
		workers:         make(map[string]*Worker),
		streams:         make(map[string]*StreamAssignment),
		detectionIndex:  make(map[string]string),
		cfg:             cfg,
		cleanupCtx:      ctx,
		cleanupCancel:   cancel,
		ghostOfflineTTL: 24 * time.Hour,
		persistentStore: store,
		logger:          logger,
		releaseQueue:    make(chan releaseRetryTask, releaseQueueSize),
	}
	if store != nil {
		go r.hydrateFromStore()
	}
	return r
}

// SetGhostOfflineTTL 调整 ghost worker evict 阈值；不调用则取 24h 默认。
func (r *Registry) SetGhostOfflineTTL(ttl time.Duration) {
	if ttl > 0 {
		r.mu.Lock()
		r.ghostOfflineTTL = ttl
		r.mu.Unlock()
	}
}

// hydrateFromStore 在后台异步从 PersistentStore 加载历史 worker。
// 失败用 warn 而非 fatal —— 即便没有持久化数据，Registry 也能正常服务。
//
// Hydrate 时 status 强制设为 offline：worker 重新心跳时再翻 online，避免
// Hub 重启后页面立即显示"在线"但实际心跳已超时的幻影。
func (r *Registry) hydrateFromStore() {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	workers, err := r.persistentStore.LoadAll(ctx)
	if err != nil {
		r.logger.Warn("worker registry hydrate failed", "error", err)
		return
	}
	if len(workers) == 0 {
		return
	}
	r.mu.Lock()
	for _, w := range workers {
		w.Status = StatusOffline
		r.workers[w.ID] = w
	}
	r.mu.Unlock()
	r.logger.Info("worker registry hydrated", "restored", len(workers))
}

// persistBestEffort 异步写入持久化后端，不阻塞注册主流程。
func (r *Registry) persistBestEffort(w *Worker) {
	if r.persistentStore == nil || w == nil {
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = r.persistentStore.SaveWorker(ctx, w)
	}()
}

func (r *Registry) persistDeleteBestEffort(id string) {
	if r.persistentStore == nil || id == "" {
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = r.persistentStore.DeleteWorker(ctx, id)
	}()
}

// StartCleanup starts the cleanup goroutine for removing stale workers.
func (r *Registry) StartCleanup(ctx context.Context) {
	go r.cleanupLoop(ctx)
}

// cleanupLoop periodically removes workers that have missed heartbeats.
func (r *Registry) cleanupLoop(ctx context.Context) {
	ticker := time.NewTicker(r.cfg.HeartbeatInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-r.cleanupCtx.Done():
			return
		case <-ticker.C:
			r.cleanup()
		}
	}
}

// cleanup removes workers that have exceeded the heartbeat timeout.
//
// P0 FIX (2026-08-17): 之前只把超时 worker 标记 offline，从不 evict。
// 历史幽灵节点（同一 IP 重复注册的不同 ID）会永远堆积，拉高前端"节点总数"
// 卡片数，掩盖真实集群规模。
//
// 新策略：
//   1) 心跳超时 → 仅标记 offline（保留以便 UI 显示"刚刚掉线"）
//   2) offline 状态持续超过 24h → 直接 evict + 释放流分配
//
// GhostOfflineTTL 可由 Registry.GhostOfflineTTL 字段配置（默认 24h）。
func (r *Registry) cleanup() {
	r.mu.Lock()
	defer r.mu.Unlock()

	timeout := time.Now().Add(-r.cfg.HeartbeatTimeout)
	ghostCutoff := time.Now().Add(-r.ghostOfflineTTL)
	for id, w := range r.workers {
		if w.Status != StatusOffline && w.LastSeen.Before(timeout) {
			w.Status = StatusOffline
			// Release all streams assigned to this worker
			r.releaseWorkerStreams(id)
			r.logger.Warn("worker marked offline due to heartbeat timeout",
				"node_id", id, "last_seen", w.LastSeen)
		}
		// ★ P0 FIX (2026-08-17): 离线超过 ghostOfflineTTL 的节点强制 evict
		if w.Status == StatusOffline && w.LastSeen.Before(ghostCutoff) {
			evictedID := id
			r.releaseWorkerStreams(id)
			delete(r.workers, id)
			r.logger.Info("ghost worker evicted",
				"node_id", id,
				"last_seen", w.LastSeen,
				"age_hours", int(time.Since(w.LastSeen).Hours()))
			// 释放锁后再异步持久化（避免在持锁状态下做 I/O）
			r.mu.Unlock()
			r.persistDeleteBestEffort(evictedID)
			r.mu.Lock()
		}
	}
}

// evictStaleWorkerByIP removes any existing worker entry that shares the
// same IP+Port with a new registration request. Returns the stale worker ID
// if one was evicted, empty string otherwise. Must be called with r.mu held.
//
// Step 2 of the IP-dedup fix (2026-08-17): defends the registry against
// legacy workers that don't use the fingerprint-based NodeID yet.
//
// Migration rules:
//   - 流分配 (streams map)   : 旧ID → 新ID
//   - 检测索引 (detectionIndex) : 旧ID → 新ID
//   - 节点条目 (workers map) : 旧条目删除，新条目由 caller 后续插入
//
// 注意：此函数不做持久化层的删除。Register 调用方在持锁态下拿到 staleID 后，
// 须自行 defer 一个 persistDeleteBestEffort(staleID)（在锁释放后异步执行）。
// 这样避免在 mu 持锁态做 I/O，又保证 evict→delete→persist 三步原子性。
//
// No-op when the only entry with this IP is the new request itself.
func (r *Registry) evictStaleWorkerByIP(req *RegisterRequest) string {
	for existingID, w := range r.workers {
		if existingID == req.ID {
			continue // skip self (already in the map)
		}
		if w.IP == req.IP && w.Port == req.Port {
			// Same physical machine, different NodeID — almost certainly
			// a worker that was redeployed without the fingerprint fix.
			staleID := existingID
			r.migrateWorkerState(staleID, req.ID)
			delete(r.workers, staleID)
			return staleID
		}
	}
	return ""
}

// migrateWorkerState rebinds everything that referenced the old NodeID to
// the new NodeID. Must be called with r.mu held. After return, callers
// should delete the old entry from r.workers.
func (r *Registry) migrateWorkerState(oldID, newID string) {
	if oldID == newID || oldID == "" || newID == "" {
		return
	}
	for _, s := range r.streams {
		if s.WorkerID == oldID {
			s.WorkerID = newID
		}
	}
	for detID, workerID := range r.detectionIndex {
		if workerID == oldID {
			r.detectionIndex[detID] = newID
		}
	}
}

// releaseWorkerStreams releases all streams assigned to a worker.
func (r *Registry) releaseWorkerStreams(workerID string) {
	for streamID, s := range r.streams {
		if s.WorkerID == workerID {
			s.Status = StreamStatusStopped
			delete(r.streams, streamID)
		}
	}
}

// Register registers a new worker.
//
// P0 FIX (2026-08-17): 增加 IP+Port 去重，处理 Worker 重启/降级后 NodeID
// 漂移造成的幽灵节点。详见 evictStaleWorkerByIP。
//
// 同 id 重复注册时，视为 "重新注册"，更新元数据；如需释放已有流任务，
// 调用方应先调用 Unregister 再 Register。
func (r *Registry) Register(req *RegisterRequest) error {
	r.mu.Lock()
	defer r.mu.Unlock()

	// ★ P0 FIX: 先做 IP 去重（同 IP+Port 但 ID 不同的旧条目视为幽灵）
	// staleID 由 defer 在锁释放后异步触发持久化层删除，避免幽灵复活。
	var staleID string
	if staleID = r.evictStaleWorkerByIP(req); staleID != "" {
		defer r.persistDeleteBestEffort(staleID)
		r.logger.Warn("evicted stale worker entry on IP dedup",
			"stale_node_id", staleID,
			"new_node_id", req.ID,
			"ip", req.IP,
			"port", req.Port,
		)
	}

	now := time.Now()
	existing, exists := r.workers[req.ID]
	if !exists {
		existing = &Worker{}
	}
	existing.ID = req.ID
	existing.Name = req.Name
	existing.IP = req.IP
	existing.Port = req.Port
	existing.Status = StatusOnline
	// Bug fix (2026-08-03): 优先使用 CapabilitiesV2 (结构体格式)，
	// 旧 worker 只传 []string 时 fallback 到 Capabilities。
	if len(req.CapabilitiesV2.Models) > 0 || req.CapabilitiesV2.MaxStreams > 0 {
		existing.Capabilities = []string{}
		if req.CapabilitiesV2.YoloEnabled {
			existing.Capabilities = append(existing.Capabilities, "yolo")
		}
		if req.CapabilitiesV2.VlmEnabled {
			existing.Capabilities = append(existing.Capabilities, "vlm")
		}
		if req.CapabilitiesV2.ClipEnabled {
			existing.Capabilities = append(existing.Capabilities, "clip")
		}
		if req.CapabilitiesV2.MaxStreams > 0 {
			existing.MaxChannels = req.CapabilitiesV2.MaxStreams
		}
	} else {
		existing.Capabilities = req.Capabilities
		existing.MaxChannels = req.MaxChannels
	}
	existing.CurrentChannels = 0
	existing.NPUTops = req.NPUTops
	existing.CPUCores = req.CPUCores
	existing.MemoryMB = req.MemoryMB
	existing.Models = req.Models
	// 方案 C：保留 worker 上报的 ModelConfigs，NodeGet 时透传给前端。
	// 注意：CapabilitiesV2.ModelConfigs 与 CapabilitiesV2.Models 都来自 V2；
	// 老 worker 只传 Models 时 ModelConfigs 为空 —— 此时前端 NodeGet 仍
	// 能拿到 Models []string 兜底。
	existing.ModelConfigs = req.CapabilitiesV2.ModelConfigs
	existing.LastSeen = now
	existing.Endpoints = req.Endpoints

	// v2 扩展字段: 保存 worker 自己声明的协议/软件版本与实例 ID。
	//
	// 关键点: **空值不能覆盖已有值**。心跳/重注册时旧 worker 可能不带这些
	// 字段, 若无条件赋值会把已经记录的 "v2" 抹成 "" —— 运维看到的节点就
	// 又变回"版本未知"了。只在 worker 确实上报时才更新。
	if req.ProtocolVersion != "" {
		existing.ProtocolVersion = req.ProtocolVersion
	}
	if req.SoftwareVersion != "" {
		existing.SoftwareVersion = req.SoftwareVersion
	}
	if req.InstanceID != "" {
		existing.InstanceID = req.InstanceID
	}
	if !exists {
		existing.RegisteredAt = now
	}
	r.workers[req.ID] = existing
	// ★ P0 FIX (2026-08-17): 镜像到持久化后端
	r.persistBestEffort(existing)
	return nil
}

// Unregister removes a worker from the registry.
func (r *Registry) Unregister(workerID string) error {
	r.mu.Lock()
	defer r.mu.Unlock()

	if _, ok := r.workers[workerID]; !ok {
		return nil // Already removed
	}

	r.releaseWorkerStreams(workerID)
	delete(r.workers, workerID)
	// ★ P0 FIX (2026-08-17): 同步清理持久化
	r.persistDeleteBestEffort(workerID)
	return nil
}

// Heartbeat updates the last seen time for a worker.
//
// Bug fix (2026-08-11): 忽略非法 status 值 (如 worker 进程状态错乱导致发的
// 是 "offline")，避免 Hub 端 worker.Status 被错误写入而永远显示离线。
// 同时维护一个 "last observed online" 标记，给 /nodes 与 UI 用。
func (r *Registry) Heartbeat(req *HeartbeatRequest) error {
	r.mu.Lock()
	defer r.mu.Unlock()

	w, ok := r.workers[req.NodeID]
	if !ok {
		return ErrWorkerNotFound
	}

	w.LastSeen = time.Now()
	// P1-23 fix: 只有请求携带了真实 metrics 时才更新 (防止首次心跳覆盖为 0)
	if req.Metrics != nil {
		w.LatestMetrics = *req.Metrics
	}
	// status 语义：
	//   "online"   → worker 主动报告自己正常
	//   "degraded" → worker 主动报告自己降级（资源紧张/某个模型异常等）
	//   "offline"  → worker 自报离线（worker 端已知会断连），
	//               **Hub 端忽略此值**：LastSeen 是判断 offline 的唯一
	//               权威源，避免 worker 端状态机错乱导致永久卡在 offline。
	switch req.Status {
	case StatusOnline, StatusDegraded:
		w.Status = req.Status
	case StatusOffline:
		// ignore：见上注释
	default:
		// 未知值也不动，保持当前状态
	}
	return nil
}

// GetWorkerByCameraID returns the worker that owns the given camera_id.
//
// P0 FIX (2026-09-04, bug #search-no-thumbnails):
//   搜索结果 alarm记录的 thumbnail_url 是 worker 本地路径,
//   Hub 需要知道该 camera_id 属于哪个 worker 才能转发到正确的 worker.
//   注意 r.streams 的 key 是 stream ID (== camera_id in current setup),
//   但防御性地遍历一遍以防 stream assignment 用其他 ID 关联.
func (r *Registry) GetWorkerByCameraID(cameraID string) (workerID, baseURL string, err error) {
	if cameraID == "" {
		return "", "", fmt.Errorf("camera_id is required")
	}
	r.mu.RLock()
	defer r.mu.RUnlock()

	// 1) 直接查 streams map (key 通常就是 camera_id)
	if assignment, ok := r.streams[cameraID]; ok && assignment != nil {
		if w, ok := r.workers[assignment.WorkerID]; ok && w.Status != StatusOffline {
			return w.ID, fmt.Sprintf("http://%s:%d", w.IP, w.Port), nil
		}
	}

	// 2) 遍历兜底: 有些 stream assignment 用了不同 ID
	for _, assignment := range r.streams {
		if assignment == nil || assignment.CameraID != cameraID {
			continue
		}
		if w, ok := r.workers[assignment.WorkerID]; ok && w.Status != StatusOffline {
			return w.ID, fmt.Sprintf("http://%s:%d", w.IP, w.Port), nil
		}
	}

	// 3) 降级: 选最少负载 worker
	w, err := r.selectLeastLoadedUnsafe()
	if err != nil {
		return "", "", err
	}
	return w.ID, fmt.Sprintf("http://%s:%d", w.IP, w.Port), nil
}

// selectLeastLoadedUnsafe selects the worker with the lowest current channels.
// Caller must hold r.mu.RLock.
func (r *Registry) selectLeastLoadedUnsafe() (*Worker, error) {
	if len(r.workers) == 0 {
		return nil, ErrNoWorkersAvailable
	}
	var best *Worker
	for _, w := range r.workers {
		if w.Status == StatusOffline {
			continue
		}
		if best == nil || w.CurrentChannels < best.CurrentChannels {
			best = w
		}
	}
	if best == nil {
		return nil, ErrNoWorkersAvailable
	}
	return best, nil
}

// GetWorker returns a worker by ID.
func (r *Registry) GetWorker(workerID string) (*Worker, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()

	worker, ok := r.workers[workerID]
	if !ok {
		return nil, ErrWorkerNotFound
	}
	return worker, nil
}

// ListWorkers returns all workers.
func (r *Registry) ListWorkers() []*Worker {
	r.mu.RLock()
	defer r.mu.RUnlock()

	workers := make([]*Worker, 0, len(r.workers))
	for _, w := range r.workers {
		workers = append(workers, w)
	}
	return workers
}

// ListHealthyWorkers returns online + degraded workers (excluding offline)
//
// 用于 Federated Search 等需要查询在线 worker 的场景.
// 比 ListWorkers() 更精确, 因为它会过滤掉心跳超时的 worker.
func (r *Registry) ListHealthyWorkers() []*Worker {
	r.mu.RLock()
	defer r.mu.RUnlock()

	workers := make([]*Worker, 0, len(r.workers))
	for _, w := range r.workers {
		if w.Status == StatusOffline {
			continue
		}
		workers = append(workers, w)
	}
	return workers
}

// SelectLeastLoaded selects the worker with the lowest load.
func (r *Registry) SelectLeastLoaded() (*Worker, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()

	if len(r.workers) == 0 {
		return nil, ErrNoWorkersAvailable
	}

	var selected *Worker
	for _, w := range r.workers {
		if w.Status == StatusOffline {
			continue
		}
		// 管理员禁用的节点不再接收新流 (否则 /disable 只是空操作).
		if w.AdminDisabled {
			continue
		}
		if selected == nil || w.CurrentChannels < selected.CurrentChannels {
			selected = w
		}
	}

	if selected == nil {
		return nil, ErrNoWorkersAvailable
	}
	return selected, nil
}

// SetAdminDisabled 设置/清除"管理员禁用"标记.
//
// ★ 为什么需要独立标记而不是直接改 Status:
//   Status 由 Heartbeat 与 cleanup 循环维护 (online/degraded/offline),
//   管理员禁用是**意图**, 不是观测到的事实. 直接写 Status 会在下一次
//   心跳时被覆盖, 表现为"禁用无效".
//
// ★ 语义: 禁用的节点不再参与新流调度 (见 SelectLeastLoaded),
//   但已在其上运行的流不受影响 (停止正在进行的监控是破坏性操作).
func (r *Registry) SetAdminDisabled(workerID string, disabled bool) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	w, ok := r.workers[workerID]
	if !ok {
		return ErrWorkerNotFound
	}
	w.AdminDisabled = disabled
	return nil
}

// AdminDisabled 报告节点是否被管理员禁用.
func (r *Registry) AdminDisabled(workerID string) (bool, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	w, ok := r.workers[workerID]
	if !ok {
		return false, ErrWorkerNotFound
	}
	return w.AdminDisabled, nil
}

// GetWorkerByDetection returns the worker that should own a detection.
//
// P0-3: 真正按 detection_id 反查持有该 detection 的 worker。
// 实现原理：
//  1. Worker 上报推理结果时调用 IndexDetection() 把 detection_id → worker_id 写入索引
//  2. 视频预览/其他按 detection 路由的 API 调用 GetWorkerByDetection() 反查
//  3. 索引命中 → 返回真实 worker 的 baseURL
//  4. 索引未命中（兼容老数据 / 索引过期）→ 降级为 SelectLeastLoaded()，
//     但同时记录 warning 提示调用方可能路由错误
func (r *Registry) GetWorkerByDetection(detectionID string) (workerID, baseURL string, err error) {
	if detectionID == "" {
		return "", "", fmt.Errorf("detection_id is required")
	}

	r.mu.RLock()
	if ownerID, ok := r.detectionIndex[detectionID]; ok {
		if w, ok := r.workers[ownerID]; ok && w.Status != StatusOffline {
			r.mu.RUnlock()
			return w.ID, fmt.Sprintf("http://%s:%d", w.IP, w.Port), nil
		}
	}
	r.mu.RUnlock()

	// 降级路径：索引未命中或 worker 已离线 → 选最少负载 worker
	// 这一路径只是兜底，避免在错误模式下完全不可用
	w, err := r.SelectLeastLoaded()
	if err != nil {
		return "", "", err
	}
	return w.ID, fmt.Sprintf("http://%s:%d", w.IP, w.Port), nil
}

// IndexDetection 注册 detection_id → worker_id 索引
//
// 由 NodeReportInference handler 在收到 worker 上报的推理结果时调用。
// 这样后续 GetWorkerByDetection 能正确反查到持有该 detection 的 worker。
func (r *Registry) IndexDetection(detectionID, workerID string) {
	if detectionID == "" || workerID == "" {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.detectionIndex[detectionID] = workerID
}

// UnindexDetection 删除 detection 索引（流停止时清理，避免索引膨胀）
func (r *Registry) UnindexDetection(detectionID string) {
	if detectionID == "" {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.detectionIndex, detectionID)
}

// AssignStream assigns a stream to a worker.
func (r *Registry) AssignStream(workerID string, assignment *StreamAssignment) error {
	r.mu.Lock()
	defer r.mu.Unlock()

	worker, ok := r.workers[workerID]
	if !ok {
		return ErrWorkerNotFound
	}

	if worker.CurrentChannels >= worker.MaxChannels {
		return ErrWorkerChannelFull
	}

	assignment.WorkerID = workerID
	assignment.Status = StreamStatusStarting
	assignment.AssignedAt = time.Now()

	r.streams[assignment.ID] = assignment
	worker.CurrentChannels++

	if r.onAssigned != nil {
		go r.onAssigned(assignment)
	}

	return nil
}

// UpdateStreamStatus 更新流状态并返回"是否应当释放该流".
//
// ★★★ 2026-11-09 (bug #hub-instant-delete-on-transient-error) —— **核心修复**.
//
//	【原行为】
//
//	Hub 侧 StatusReport 里, 只要收到一次 status=error 的上报, 就立刻
//	SendStreamReleaseRequest + ReleaseStream.
//
//	【问题】
//
//	worker 的 error 有大量瞬态来源, 自愈周期是秒级; 而删除不可逆.
//	⇒ "自愈还没跑完, 证据先被删了".
//
//	实测铁证 (2026-11-09 10:02, 生产链路):
//	  10:02:25  hub:  stream status changed from=running to=error
//	  10:02:30  hub:  DELETE http://10.5.90.47:9181/api/v1/streams/cam-1f5be...
//	  10:02:30  worker: stream deleted and output port released
//	  10:02:32  systemd: Stopped vision-taskd.service  ← vt 重启在**之后**
//	  ⇒ 11768 个历史快照在 vt 重启前就被删光.
//
//	【新行为】
//
//	进入 error 时记录 ErrorSince; 只有**持续** error 超过
//	StreamErrorGracePeriod (90s) 才判定"真的死了" ⇒ 返回 true (可释放).
//
//	期间:
//	  - 状态照常更新 (前端能看到 error);
//	  - ErrorSince 保持;
//	  - 返回 false ⇒ 调用方**不**发 DELETE, **不**释放.
//
//	状态一旦离开 error (running/starting/stopped) ⇒ ErrorSince 清零,
//	下次再进 error 会重新计时 ⇒ 防止"反复 error 计时器被重置而永不释放".
//
//	【返回值】
//
//	true  ⇒ 该流已持续 error 超过宽限期, 调用方应释放它.
//	false ⇒ 还在宽限期内 (或状态正常), 调用方**不应**释放.
func (r *Registry) UpdateStreamStatus(streamID string, status StreamStatus) (shouldRelease bool, errorSince time.Time) {
	r.mu.Lock()
	defer r.mu.Unlock()

	assignment, ok := r.streams[streamID]
	if !ok {
		return false, time.Time{}
	}

	now := time.Now()
	assignment.Status = status

	if status == StreamStatusError {
		// 首次进入 error ⇒ 开始计时.
		if assignment.ErrorSince.IsZero() {
			assignment.ErrorSince = now
		}
		assignment.ErrorReports++
		// 只有持续超过宽限期才判定为"真的死了".
		if now.Sub(assignment.ErrorSince) >= StreamErrorGracePeriod {
			return true, assignment.ErrorSince
		}
		return false, assignment.ErrorSince
	}

	// 离开 error ⇒ 清零计时 (下次进 error 重新计).
	assignment.ErrorSince = time.Time{}
	assignment.ErrorReports = 0
	return false, time.Time{}
}

// ReleaseStream releases a stream assignment.
func (r *Registry) ReleaseStream(streamID string) error {
	r.mu.Lock()
	defer r.mu.Unlock()

	assignment, ok := r.streams[streamID]
	if !ok {
		return ErrStreamNotFound
	}

	worker, ok := r.workers[assignment.WorkerID]
	if ok {
		worker.CurrentChannels--
	}

	delete(r.streams, streamID)
	return nil
}

// GetAssignment returns a stream assignment.
func (r *Registry) GetAssignment(streamID string) (*StreamAssignment, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()

	assignment, ok := r.streams[streamID]
	if !ok {
		return nil, ErrStreamNotFound
	}
	return assignment, nil
}

// ListAssignments returns all stream assignments for a worker.
func (r *Registry) ListAssignments(workerID string) []*StreamAssignment {
	r.mu.RLock()
	defer r.mu.RUnlock()

	assignments := make([]*StreamAssignment, 0)
	for _, s := range r.streams {
		if s.WorkerID == workerID {
			assignments = append(assignments, s)
		}
	}
	return assignments
}

// OnStreamAssigned sets a callback for stream assignment events.
func (r *Registry) OnStreamAssigned(handler func(*StreamAssignment)) {
	r.onAssigned = handler
}

// Close stops the registry cleanup loop.
func (r *Registry) Close() {
	r.cleanupCancel()
}

// RequestStreamRelease 通知 worker 释放流; 失败时转入后台重试队列.
//
// ★ 与 SendStreamReleaseRequest 的区别:
//
//	后者是一次性调用, 失败即返回错误. 而删除摄像头是**不可逆的用户意图**:
//	Hub 的 DB 记录已经删除, 若 worker 侧的释放失败就永久残留
//	(任务 / 端口 / go2rtc / sqlite 全占着, 且不再有任何入口去清理).
//
//	⇒ 本函数负责"最终成功": 同步尝试一次, 失败则入队由后台按退避重试.
//
// 返回值是同步尝试的错误 (供 HTTP 响应携带 warning), 不影响后台重试.
func (r *Registry) RequestStreamRelease(ctx context.Context, workerID, streamID string) error {
	if err := r.SendStreamReleaseRequest(ctx, workerID, streamID); err != nil {
		r.enqueueReleaseRetry(releaseRetryTask{
			workerID: workerID, streamID: streamID, attempt: 1, requestedAt: time.Now(),
		})
		return err
	}
	return nil
}

// enqueueReleaseRetry 把释放任务放入重试队列 (非阻塞).
func (r *Registry) enqueueReleaseRetry(task releaseRetryTask) {
	if r == nil || r.releaseQueue == nil {
		return
	}
	r.releaseOnce.Do(func() { go r.releaseRetryLoop() })
	select {
	case r.releaseQueue <- task:
		r.logger.Warn("stream release queued for retry",
			"worker_id", task.workerID, "stream_id", task.streamID, "attempt", task.attempt)
	default:
		r.logger.Error("stream release retry queue full; giving up on release",
			"worker_id", task.workerID, "stream_id", task.streamID,
			"remediation", "manual DELETE /api/v1/streams/"+task.streamID+" on worker "+task.workerID)
	}
}

// releaseRetryLoop 消费重试队列.
//
// 每个任务独立等待 (不阻塞其它任务), 因为不同 worker 的自愈窗口互不相关.
func (r *Registry) releaseRetryLoop() {
	for {
		select {
		case <-r.cleanupCtx.Done():
			return
		case task := <-r.releaseQueue:
			go r.retryRelease(task)
		}
	}
}

// retryRelease 对单个释放任务做退避重试, 直到成功 / 达到上限 / 关闭.
func (r *Registry) retryRelease(task releaseRetryTask) {
	delay := time.Duration(task.attempt) * releaseRetryBaseDelay
	select {
	case <-r.cleanupCtx.Done():
		return
	case <-time.After(delay):
	}

	// ★ 必须用与 HTTP 请求无关的 ctx: 重试发生在请求结束之后.
	ctx, cancel := context.WithTimeout(r.cleanupCtx, 30*time.Second)
	defer cancel()

	// ★ 中止条件: 该 streamID 上出现了**比本次释放请求更新**的分配 ⇒
	//   说明流已被重建 (摄像头删除后又新建了同名流).
	//   此时继续重试会把**新流**删掉.
	//
	//   注意不能只看"是否存在分配": 释放请求失败时旧分配本来就还在.
	r.mu.RLock()
	assignment, reassigned := r.streams[task.streamID]
	r.mu.RUnlock()
	if reassigned && assignment != nil && assignment.AssignedAt.After(task.requestedAt) {
		r.logger.Info("stream release retry abandoned: stream has been re-assigned",
			"worker_id", task.workerID, "stream_id", task.streamID)
		return
	}

	if err := r.SendStreamReleaseRequest(ctx, task.workerID, task.streamID); err != nil {
		if task.attempt >= releaseRetryMaxAttempts {
			r.logger.Error("stream release retry exhausted; worker stream may remain",
				"worker_id", task.workerID, "stream_id", task.streamID,
				"attempts", task.attempt, "error", err.Error(),
				"remediation", "manual DELETE /api/v1/streams/"+task.streamID+" on worker "+task.workerID)
			return
		}
		task.attempt++
		select {
		case r.releaseQueue <- task:
		default:
			r.logger.Error("stream release retry queue full; dropping retry",
				"worker_id", task.workerID, "stream_id", task.streamID)
		}
		return
	}

	r.logger.Info("stream release retry succeeded",
		"worker_id", task.workerID, "stream_id", task.streamID, "attempt", task.attempt)
	// worker 已确认删除 ⇒ registry 侧的分配也必须释放.
	if err := r.ReleaseStream(task.streamID); err != nil && !errors.Is(err, ErrStreamNotFound) {
		r.logger.Warn("ReleaseStream after retry failed",
			"stream_id", task.streamID, "error", err.Error())
	}
}

// httpHubClient is a shared HTTP client for Hub→Worker calls.
// It has a 15s timeout and reuses connections.
// ★ P0-C FIX (2026-11-03, bug #hub-stream-request-timeout-too-short):
//
//   原实现所有 Hub→Worker 调用共用 15s 超时的 client. 但 worker 端
//   POST /api/v1/streams/receive 在"改 URL"路径上的最坏耗时是:
//     DeleteStream 硬超时 35s (manager.go:5249) + CreateStream 独立 ctx 120s (manager.go:5409)
//   即最坏可达 ~155s, 而 Hub 侧 15s 就超时断开 ⇒ Hub 报 "worker unreachable",
//   而 worker 其实在后台把流建好了 —— Hub 与 worker 状态不一致.
//
//   修复: 分离 client.
//     - httpHubClient (15s): 心跳/查询/释放等常规调用, 保持快速失败语义.
//     - httpStreamClient (150s): 专用于建流请求, 覆盖 worker 的最坏重建耗时.
//
//   不能全局放大 httpHubClient: 那会让"worker 真的挂了"的所有调用都挂 150s,
//   严重放大故障 (心跳堆积、事件循环阻塞).
var httpHubClient = &http.Client{Timeout: 15 * time.Second}

// httpStreamClient 用于 POST /api/v1/streams/receive (建流), 超时需覆盖 worker 侧
// delete→create 的最坏耗时 (DeleteStream 35s + CreateStream 120s).
var httpStreamClient = &http.Client{Timeout: 150 * time.Second}

// SendStreamRequest calls Worker H1: POST /api/v1/streams/receive
// with request_id as idempotency key (Bug #3).
//
// Worker 端根据 request_id 做去重，避免 Hub 重试导致 Worker 重复启动流。
func (r *Registry) SendStreamRequest(ctx context.Context, workerID string, req *StreamReceiveRequest) (*StreamReceiveResponse, error) {
	r.mu.RLock()
	w, ok := r.workers[workerID]
	r.mu.RUnlock()
	if !ok {
		return nil, ErrWorkerNotFound
	}

	if req.RequestID == "" {
		req.RequestID = fmt.Sprintf("%d", time.Now().UnixNano())
	}

	// 优先用 Endpoints.APIBase，否则 fallback 到 IP:Port
	base := w.Endpoints.APIBase
	if base == "" {
		base = fmt.Sprintf("http://%s:%d", w.IP, w.Port)
	}
	url := base + "/api/v1/streams/receive"

	body, err := json.Marshal(req)
	if err != nil {
		return nil, fmt.Errorf("marshal StreamReceiveRequest: %w", err)
	}

	httpReq, err := http.NewRequestWithContext(ctx, "POST", url, bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("create request: %w", err)
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("X-Hub-Node-ID", "hub")
	serviceauth.Apply(httpReq)

	resp, err := httpStreamClient.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("worker %s unreachable (%s): %w", workerID, url, err)
	}
	defer resp.Body.Close()

	var result StreamReceiveResponse
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		bodyBytes, _ := io.ReadAll(resp.Body)
		return nil, fmt.Errorf("decode StreamReceiveResponse: %w, body: %s", err, string(bodyBytes))
	}
	return &result, nil
}

// StreamReleaseRequest 请求 Worker 删除流的结构体
type StreamReleaseRequest struct {
	RequestID string `json:"request_id"` // 幂等键
	StreamID  string `json:"stream_id"`  // 待删除的 stream_id
}

// StreamReleaseResponse Worker 删除流响应的结构体
type StreamReleaseResponse struct {
	Success bool   `json:"success"`
	StreamID string `json:"stream_id,omitempty"`
	Error   string `json:"error,omitempty"`
}

// SendStreamReleaseRequest calls Worker H3: DELETE /api/v1/streams/:id
//
// 与 SendStreamRequest 配对：Hub 通过此方法主动通知 Worker 停止流。
// 必须在 registry.ReleaseStream 之前调用，以确保 Worker 能收到通知。
//
// timeout: 15s (复用 httpHubClient)
func (r *Registry) SendStreamReleaseRequest(ctx context.Context, workerID, streamID string) error {
	r.mu.RLock()
	w, ok := r.workers[workerID]
	r.mu.RUnlock()
	if !ok {
		return ErrWorkerNotFound
	}

	base := w.Endpoints.APIBase
	if base == "" {
		base = fmt.Sprintf("http://%s:%d", w.IP, w.Port)
	}
	url := fmt.Sprintf("%s/api/v1/streams/%s", base, streamID)

	req, err := http.NewRequestWithContext(ctx, "DELETE", url, nil)
	if err != nil {
		return fmt.Errorf("create request: %w", err)
	}
	req.Header.Set("X-Hub-Node-ID", "hub")
	serviceauth.Apply(req)
	req.Header.Set("X-Request-ID", fmt.Sprintf("hub-release-%d-%s", time.Now().UnixNano(), streamID))

	resp, err := httpHubClient.Do(req)
	if err != nil {
		return fmt.Errorf("worker %s unreachable (%s): %w", workerID, url, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		bodyBytes, _ := io.ReadAll(resp.Body)
		return fmt.Errorf("worker returned %d: %s", resp.StatusCode, string(bodyBytes))
	}

	return nil
}

type RuleProgramAssignRequest struct {
	// RequestID 幂等键. 控制面会重试下发, 重复请求不得失败.
	RequestID string `json:"request_id"`
	// RuleID 程序所属的规则.
	RuleID string `json:"rule_id"`
	// Version 程序版本. 边缘持有更高版本时拒绝本次下发.
	Version int64 `json:"version"`
	// Program 编译好的程序 (控制面 encodeProgram 的输出).
	Program json.RawMessage `json:"program"`
}

// RuleProgramAssignResponse 是 Worker 对下发的答复.
type RuleProgramAssignResponse struct {
	Success bool   `json:"success"`
	RuleID  string `json:"rule_id"`
	Version int64  `json:"version"`
	// Stored 为 true 表示本次下发替换了边缘的副本.
	// false 表示边缘已持有同等或更高版本.
	Stored bool `json:"stored"`
	Error  string `json:"error,omitempty"`
}

// RuleProgramEvalRequest 是 Hub 转发给 Worker 的求值请求.
type RuleProgramEvalRequest struct {
	// Program 待求值的程序.
	Program json.RawMessage `json:"program"`
	// Env 求值环境: 字段名 → 值.
	Env map[string]any `json:"env"`
}

// RuleProgramEvalResponse 是 Worker 的求值结论.
type RuleProgramEvalResponse struct {
	Matched bool `json:"matched"`
	// ProgramError 描述程序为何无法解码. 这是**调用方错误**,
	// 所以显式上报, 而不是折进"未命中".
	ProgramError string `json:"program_error,omitempty"`
}

// SendRuleProgram calls Worker: POST /api/v1/rules/program
//
// 与 SendStreamRequest 同一模式: Hub 主动调用 Worker 的一个明确端点.
//
// timeout: 15s (复用 httpHubClient) —— 程序下发是纯 IO, 不涉及建流那种
// 百秒级耗时, 不需要 httpStreamClient 的长超时.
func (r *Registry) SendRuleProgram(ctx context.Context, workerID string, req *RuleProgramAssignRequest) (*RuleProgramAssignResponse, error) {
	r.mu.RLock()
	w, ok := r.workers[workerID]
	r.mu.RUnlock()
	if !ok {
		return nil, ErrWorkerNotFound
	}
	if req == nil || req.RuleID == "" {
		return nil, fmt.Errorf("rule_id is required")
	}
	if len(req.Program) == 0 {
		return nil, fmt.Errorf("program is required")
	}

	if req.RequestID == "" {
		req.RequestID = fmt.Sprintf("hub-rule-%d-%s", time.Now().UnixNano(), req.RuleID)
	}

	base := w.Endpoints.APIBase
	if base == "" {
		base = fmt.Sprintf("http://%s:%d", w.IP, w.Port)
	}
	url := base + "/api/v1/rules/program"

	body, err := json.Marshal(req)
	if err != nil {
		return nil, fmt.Errorf("marshal RuleProgramAssignRequest: %w", err)
	}

	httpReq, err := http.NewRequestWithContext(ctx, "POST", url, bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("create request: %w", err)
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("X-Hub-Node-ID", "hub")
	serviceauth.Apply(httpReq)
	httpReq.Header.Set("X-Request-ID", req.RequestID)

	resp, err := httpHubClient.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("worker %s unreachable (%s): %w", workerID, url, err)
	}
	defer resp.Body.Close()

	var result RuleProgramAssignResponse
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		bodyBytes, _ := io.ReadAll(resp.Body)
		return nil, fmt.Errorf("decode RuleProgramAssignResponse: %w, body: %s", err, string(bodyBytes))
	}
	return &result, nil
}

// EvalRuleProgram calls Worker: POST /api/v1/rules/eval
//
// 用于"预览"语义: 控制面把刚编译好的程序交给边缘求值, 得到与该边缘
// **完全相同**的结论. 预览与执行跑同一个解释器 ⇒ 预览可信.
//
// timeout: 15s (复用 httpHubClient)
func (r *Registry) EvalRuleProgram(ctx context.Context, workerID string, req *RuleProgramEvalRequest) (*RuleProgramEvalResponse, error) {
	r.mu.RLock()
	w, ok := r.workers[workerID]
	r.mu.RUnlock()
	if !ok {
		return nil, ErrWorkerNotFound
	}
	if req == nil || len(req.Program) == 0 {
		return nil, fmt.Errorf("program is required")
	}

	base := w.Endpoints.APIBase
	if base == "" {
		base = fmt.Sprintf("http://%s:%d", w.IP, w.Port)
	}
	url := base + "/api/v1/rules/eval"

	body, err := json.Marshal(req)
	if err != nil {
		return nil, fmt.Errorf("marshal RuleProgramEvalRequest: %w", err)
	}

	httpReq, err := http.NewRequestWithContext(ctx, "POST", url, bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("create request: %w", err)
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("X-Hub-Node-ID", "hub")
	serviceauth.Apply(httpReq)

	resp, err := httpHubClient.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("worker %s unreachable (%s): %w", workerID, url, err)
	}
	defer resp.Body.Close()

	var result RuleProgramEvalResponse
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		bodyBytes, _ := io.ReadAll(resp.Body)
		return nil, fmt.Errorf("decode RuleProgramEvalResponse: %w, body: %s", err, string(bodyBytes))
	}
	return &result, nil
}

// GetWorkerProgramCount asks a Worker how many rule programs it holds.
//
// Route: GET /api/v1/rules/programs/count.
//
// 下发是"发了就忘"的, 唯一能确认落地的方式是问边缘自己.
// 控制面用它验证一次下发是否真的生效.
//
// timeout: 15s (复用 httpHubClient)
func (r *Registry) GetWorkerProgramCount(ctx context.Context, workerID string) (int, error) {
	r.mu.RLock()
	w, ok := r.workers[workerID]
	r.mu.RUnlock()
	if !ok {
		return 0, ErrWorkerNotFound
	}

	base := w.Endpoints.APIBase
	if base == "" {
		base = fmt.Sprintf("http://%s:%d", w.IP, w.Port)
	}
	url := base + "/api/v1/rules/programs/count"

	httpReq, err := http.NewRequestWithContext(ctx, "GET", url, nil)
	if err != nil {
		return 0, fmt.Errorf("create request: %w", err)
	}
	httpReq.Header.Set("X-Hub-Node-ID", "hub")
	serviceauth.Apply(httpReq)

	resp, err := httpHubClient.Do(httpReq)
	if err != nil {
		return 0, fmt.Errorf("worker %s unreachable (%s): %w", workerID, url, err)
	}
	defer resp.Body.Close()

	var result struct {
		Total int `json:"total"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		bodyBytes, _ := io.ReadAll(resp.Body)
		return 0, fmt.Errorf("decode program count: %w, body: %s", err, string(bodyBytes))
	}
	return result.Total, nil
}
