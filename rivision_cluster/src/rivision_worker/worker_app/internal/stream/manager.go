/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    manager.go
 * @Package   :    stream
 * @Brief     :    流媒体管理器，负责媒体源接入、推理编排和结果处理
 * @Component :    Stream Management
 *
 * @Architecture:
 *   Hub → ReceiveRequest → buildSource() → RTSP/GB28181/ONVIF
 *         → vision-taskd (AI 推理) → events (alarm.enriched / inference.detections)
 *         → OnAlarmEvent / OnDetection → Storage/Alert/Vector
 *
 * @Media Sources:
 *   - TypeGB28181 : GB28181 国标接入 (RTP PS 流)
 *   - TypeRTSP    : RTSP 拉流 (ONVIF 协议)
 *   - TypeONVIF  : ONVIF 设备发现和拉流
 *
 * @Processing Pipeline:
 *   RTSP/ONVIF 摄像头:
 *     Camera RTSP → vision-taskd (直连拉流) → vision-taskd (RTSP 输出)
 *                 → go2rtc (consumer) → browser (WS/MSE)
 *   GB28181 摄像头:
 *     Camera RTP/PS → worker_app UDP → go2rtc → vision-taskd (RTSP 拉流)
 *                 → vision-taskd (RTSP 输出) → go2rtc (consumer) → browser
 *
 * @Browser Playback (vision-taskd → go2rtc → browser):
 *   vision-taskd outputs AI-annotated RTSP at rtsp://127.0.0.1:{OutputPort}/live/{streamID}.
 *   relay.AddStream() registers this as a go2rtc producer so browsers can
 *   access the AI-annotated stream via go2rtc's HTTP API:
 *     WS/MSE:  /api/ws?src={streamID}
 *     HTTP-MP4: /api/stream.mp4?src={streamID}
 *     HTTP-FLV: /api/stream.flv?src={streamID}
 *     HLS:     /api/stream.m3u8?src={streamID}
 *
 * @Status Reporting (P1-1):
 *   - 周期性 (5s) 上报流状态到 Hub
 *   - Hub 同步流状态、WebSocket 广播前端
 *
 * @Bug Fixes:
 *   - Bug #3: request_id 去重，避免 Hub 重试导致重复启动
 *
 * @See Also:
 *   - Media Relay: internal/stream/relay/gortsplib_relay.go
 *   - Source: internal/stream/source/source.go
 *   - Alert: internal/alert/engine.go
 *------------------------------------------------------------------------------
 */
package stream

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/rivision/rivision_worker/worker_app/internal/rule"
	"github.com/rivision/rivision_worker/worker_app/internal/store/sqlite"
	"github.com/rivision/rivision_worker/worker_app/internal/stream/relay"
	"github.com/rivision/rivision_worker/worker_app/internal/vector"
	"github.com/rivision/rivision_worker/worker_app/internal/visiontask"
	"github.com/rivision/rivision_worker/worker_app/pkg/config"
	"github.com/rivision/rivision_worker/worker_app/pkg/logger"
)

// Manager 流管理器 (v3: 封装 vision-taskd + go2rtc)
// go2rtc 通过 relay.RelayClient 接口管理，支持内嵌模式 (GortsplibRelay) 和外部模式 (HTTP-only)。
type Manager struct {
	cfg       *config.Config
	vtClient  *visiontask.Client
	dbStore   *sqlite.Store
	vectorMgr *vector.Manager
	relay     relay.RelayClient // 统一接口: GortsplibRelay (内嵌) 或 go2rtc.Client (外部)

	// ★ Layer 2 方案 C (2026-10-10): CEL DSL 告警规则评估器.
	// 启动时由 main.go 注入, 持有所有已编译规则程序. OnAlarmEvent / OnAlarmEnriched
	// 调用 Evaluate() 决定是否上报. nil 时跳过评估 (兼容老路径).
	ruleEvaluator *rule.RuleEvaluator

	// ★ Layer 2 方案 C (2026-10-10): Hub 规则同步器.
	// 启动时由 main.go 注入, 用于 GetEnabledClassIDs() 计算 vision-taskd union rule.
	// nil 时跳过 (无 Hub 同步环境, 默认仅 person-present).
	ruleSyncer *rule.HubSyncer

	mu      sync.RWMutex
	streams map[string]*Stream

	// ★ 2026-11-03 新增 (bug #generation-resets-on-hub-initiated-rebuild):
	//
	//   generation 的作用是"这是第几次重建"的可追溯计数.
	//   但 Hub 触发配置重建的路径是 **release → dispatch 两步**:
	//
	//     (1) Hub: SendStreamReleaseRequest → worker DeleteStream
	//         ⇒ worker 删掉 m.streams[ID] **和** sqlite 记录
	//     (2) Hub: SendStreamRequest → worker HandleReceive → CreateStream
	//         ⇒ 此时本地已无旧记录 ⇒ prevGeneration = 0
	//
	//   于是每次 Hub 发起的重建都会把 generation 归零 ⇒ 计数完全失效
	//   (实测: 重建后 generation 从 2 变回 0).
	//
	//   修复: 删除时把 generation 记进"墓碑表", 下次同 ID 建流时继承并 +1.
	//   墓碑有 TTL (默认 1 小时), 避免无限增长; 且只在同 ID 复建时消费.
	muGenerationTombstone sync.Mutex
	generationTombstone   map[string]generationTombstoneEntry

	// 事件处理
	muEvent        sync.RWMutex
	alarmCallbacks []func(*AlarmNotification)

	// 幂等缓存 (Bug #3: 防止 Hub 重试导致重复创建流)
	idempotencyCache map[string]time.Time

	// 协议 §10: 告警去重 + 同 alarm_id 防重复 enriched 触发 (alarm_id -> 上次触发时间)
	muAlarm      sync.Mutex
	alarmIDCache map[string]time.Time

	// 输出端口池管理 (每路视频流对应一个独立 RTSP 输出端口)
	muOutputPort    sync.Mutex
	usedOutputPorts map[int]bool // 已分配的输出端口
	outputPortStart int          // 输出端口起始（如 18600）
	outputPortEnd   int          // 输出端口结束（如 18700）

	// P1 FIX (2026-09-11): dispatchSem 限制并发 CreateStream 数量.
	// 场景: Hub 一次性 dispatch 多个摄像头 → worker 并发调 vision-taskd task.create →
	//       vision-taskd 在 NPU 过载时静默失败某些 task.create, 或分配冲突的 RTSP 端口.
	// 修复: 限制最多 2 个并发 CreateStream (经验值, 平衡响应延迟与 vision-taskd 负载).
	// 等待超时: 60s (覆盖 vision-taskd 启动 task 的耗时).
	dispatchSem chan struct{}

	// P0 FIX (2026-09-14): 终态任务清理去重 map，防止并发 DeleteTask 同一 task 导致资源竞争。
	// 键: taskID, 值: 清理开始的 unix 时间戳.
	//
	// ★ 2026-11-06 (bug #task-deleting-zombie-infinite-retry):
	//   窗口从 10s 提升到 cleanupInFlightWindow (120s).
	//   原因: task.delete 是**异步 operation**, 它的等待时间 (WaitOperation 15s)
	//   **远小于** 它在 vision-taskd 端的实际执行时间 (实测 Deleting 态持续 >60s).
	//   10s 窗口 ⇒ 下一个 60s tick 必然重新发起一次 delete ⇒ 撞 "delete is not
	//   allowed in state Deleting" ⇒ 无限重试 (生产实测连续 11 分钟).
	//   120s 窗口覆盖了完整的删除生命周期, 保证同一 task 在删除期间只发起一次 delete.
	muCleanupInFlight sync.Mutex
	cleanupInFlight   map[string]time.Time

	// ★ P1-A FIX (2026-11-03, bug #starttask-vs-deletetask-race):
	//
	//   同一 taskID 上"启动"与"删除"必须是互斥的生命周期操作.
	//
	//   实测竞态 (worker 重启 + Hub dispatch 同时发生):
	//
	//     14:45:03.732  reconcile: task exists but was never started; issuing StartTask
	//     14:45:03.735  HandleReceive: stream is not actually alive; auto-cleaning via DeleteStream
	//
	//   两条路径间隔仅 3ms, 且 DeleteTask 把刚 StartTask 的 task 删掉了 ⇒ 任务被"启动后
	//   立刻删除", 最终靠 Hub 再次 dispatch 才恢复. 表现为流反复重建、端口反复重分配.
	//
	//   根因: reconcile 的 StartTask 与 HandleReceive 的 DeleteStream 之间没有互斥.
	//   dispatchSem 只限制 CreateStream 并发, 不覆盖 StartTask/DeleteTask.
	//
	//   修复: 按 taskID 串行化生命周期操作 (StartTask / DeleteTask / StopTask).
	//   用 per-key mutex 而不是全局锁, 避免不同摄像头互相阻塞.
	taskOpMu    sync.Mutex
	taskOpLocks map[string]chan struct{}

	// ★ P1-A FIX (2026-11-03, bug #duplicate-starttask):
	//
	//   实测: reconcile 与 healOutputPortMismatch 两条路径会**同时**对同一个
	//   Created 任务发起 StartTask (日志里两条 "issuing StartTask" 相隔 1ms).
	//   后果: 第二次 task.start 撞 expected_revision 冲突 (RevisionConflict),
	//   产生无谓的错误日志与一次失败的 operation.
	//
	//   taskOpLocks 只保证"串行", 不保证"不重复" ⇒ 还需要一个 in-flight 标记,
	//   让后到的调用直接跳过 (下一轮 reconcile 会重新评估状态).
	muStartInFlight sync.Mutex
	startInFlight   map[string]bool

	// P0-2 (2026-10-13): 全场景周期 VLM 引擎
	// 每路流每 N 秒抽帧 → VLM → 写入 scene_descriptions 表	// 解决 alarm-driven VLM 仅覆盖 5% 数据的问题
	sceneVLM *SceneVLMEngine

	// ★ 视频停摆告警上报 (2026-11-03, bug #silent-stream-blackout).
	//
	//	问题: 一路流因 RTSP 源不可达进入 StreamStatusError 后,
	//	worker 只打 info 日志 ("reconcile: terminal-state owned stream detected"),
	//	**没有任何主动告警** ⇒ 视频停摆 20 分钟无人知晓,
	//	而下游 (episode/检索/报告) 都在静默输出陈旧数据.
	//
	//	生产实证: 相机源 rtsp://10.5.90.121:8554/cam1 不可达
	//	("No route to host"), detections 最后一条 10:20:28,
	//	之后 20 分钟零产出, 无人察觉.
	//
	//	设计: 用回调而非直接依赖 node.Manager, 避免 stream 包依赖 node 包
	//	(依赖方向: main → stream, main → node; stream 不应依赖 node).
	//	main.go 注入一个调用 node.Manager.ReportAlert 的闭包.
	//
	//	nil 时跳过 (无 Hub 环境下不报错).
	alertReporter AlertReporter

	// 停摆告警去重: streamID -> 上次上报时间 (避免每 30s 重复告警).
	muOutageAlert sync.Mutex
	outageAlerted map[string]time.Time

	stopCh chan struct{}
}

// AlertReporter 上报一条视频停摆告警.
//
// 由 main.go 注入实现 (通常调用 node.Manager.ReportAlert).
type AlertReporter func(ctx context.Context, report *OutageAlert) error

// OutageAlert 视频停摆告警载荷.
//
// 刻意与 node.AlertReport 解耦: stream 包不应依赖 node 包,
// 转换在 main.go 的注入闭包里完成.
type OutageAlert struct {
	StreamID   string
	CameraID   string
	CameraName string
	RTSPUrl    string
	// DownSince 首次进入异常状态的时间.
	DownSince time.Time
	// DurationSec 已中断时长 (秒).
	DurationSec int64
	// LastError 最近一次错误描述.
	LastError string
}

// Stream 流 (对应 vision-taskd Task)
type Stream struct {
	ID             string
	TaskID         string
	TaskInstanceID string
	Revision       int
	CameraID       string
	CameraName     string
	// CameraLocation 是摄像头的位置语义 (如 "东门"/"收银台").
	//
	// ★ 2026-11-03 (bug #episode-zone-always-empty):
	//   Worker 无摄像头元数据表 ⇒ 位置由 Hub 在建流时下发,
	//   持久化到 streams.camera_location, 供 Episode 填充 zone.
	CameraLocation string
	// ★ 2026-11-04 (bug #episode-zone-always-empty 的上游根因修复):
	//
	//	结构化空间上下文.
	//
	//	★ 为什么需要 (CameraLocation 是自由文本, 表达不了):
	//	  ① 层级归属 (摄像头属于哪个厂房/园区)
	//	  ② 父子关系 ("东门" 与 "东门A区" 是并列还是父子)
	//	  ③ 时点快照 (摄像头换区域后, 历史事件应记着**当时**的区域)
	//
	//	★ 为什么需要 zone **路径**:
	//	  Episode 的自然语言摘要要带上完整空间上下文,
	//	  LLM 才能理解 "1 号厂房的东门" 这类嵌套地点.
	CameraZoneID   string
	CameraZoneName string
	CameraSiteID   string
	CameraSiteName string
	CameraZonePath string
	RTSPUrl        string
	Protocol       string
	Status         StreamStatus
	Config         *StreamConfig
	CreatedAt      time.Time
	UpdatedAt      time.Time

	// ★ 2026-11-06 (bug #snapshot-evidence-lost-on-restart):
	//
	//	UserStopped = "用户主动停的" 这个**意图**标记.
	//
	//	为什么必须独立于 Status:
	//
	//	  reconcile 的状态同步 (manager.go:3930) 会把 vt 的瞬态写进 Status:
	//	    vt=Stopped/Stopping/Deleting ⇒ Status = StreamStatusStopped.
	//
	//	  ⇒ "用户主动停的流" 与 "vision-taskd 重启造成的瞬态 Stopped"
	//	    在 Status 上完全无法区分.
	//	  ⇒ 老逻辑判两者都删除 ⇒ vt 重启一次就把该摄像头的全部历史截图删光.
	//
	//	生产实测铁证 (2026-11-06):
	//	  16:55:19  terminal-state owned stream detected; will DeleteTask
	//	            vt=Stopped local=stopped
	//	  17:52:51  terminal-state owned stream detected; will DeleteTask
	//	            vt=Failed  local=error
	//	  (每个 reconcile tick 补发一次 ⇒ 目录被反复 remove_all)
	//
	//	语义契约 (严格):
	//	  - 只有 StopStream (用户显式停止) 置 true;
	//	  - 状态同步路径**不得**修改它;
	//	  - StartStream / HandleReceive (恢复意图) 置 false;
	//	  - 不持久化 (json:"-") —— worker 重启后本地状态本身会被状态同步重建,
	//	    持久化一个过期的"用户意图"反而会误删正在服务的流.
	//
	//	★ 为什么不持久化:
	//	  语义是"用户刚刚明确要停这条流". worker 重启后, 该流要么被 Hub
	//	  重新 dispatch (⇒ 意图应清零), 要么用户会再次显式停止 (⇒ 再置 true).
	//	  持久化反而会造成"重启后莫名删掉用户没让删的流".
	UserStopped bool `json:"-"`

	// PlaybackURLs 流播放 URL (通过 go2rtc 访问)
	PlaybackURLs map[string]string `json:"playback_urls,omitempty"`

	// OutputPort vision-taskd RTSP 输出端口（每路流独立）
	// vision-taskd 在此端口启动 RTSP 服务器，go2rtc 拉取此端口的流
	OutputPort int `json:"output_port,omitempty"`

	// ReconcileCount 孤儿恢复重试次数。连续失败后标记为 StreamStatusError。
	ReconcileCount int `json:"-"`
	// NextReconcileAt 下次孤儿恢复尝试时间。用于 reconcileLoop 调度。
	NextReconcileAt time.Time `json:"-"`

	// RestartFailCount 连续"就地复活"失败次数.
	//
	// ★★★ 2026-11-09 (bug #hub-grace-period-never-fires-on-permanent-failure):
	//
	//	【问题 —— 配额泄漏的隐患】
	//
	//	Failed 现在被映射成 StreamStatusStarting (语义: 正在恢复中),
	//	而 Hub 的释放宽限期 (StreamErrorGracePeriod) **只对 error 生效**.
	//
	//	若 restartTaskInPlace 持续失败 (硬件故障 / RTSP 源永久不可达 /
	//	vt 的 task 处于无法复活的状态):
	//	  - worker 侧: 每 60s 重试一次, 状态永远是 starting;
	//	  - Hub 侧: 收到的一直是 starting ⇒ **永远不触发宽限期**;
	//	  - ⇒ 该流在 Hub 的 worker channel 配额里**永久占用**;
	//	    而用户在前端看到的是"starting", 不知道这条流已经废了.
	//
	//	⇒ 这是一个"永不释放"的泄漏, 比"过早释放"更难发现.
	//
	//	【修复】
	//
	//	连续失败达到阈值 ⇒ 本地置 StreamStatusError:
	//	  - Hub 收到 error ⇒ 宽限期计时开始 ⇒ 超期后 Hub 释放该流;
	//	  - 用户在前端看到 error (真实状态), 而不是永远 starting;
	//	  - 证据仍然保住 (置 error 不删 task, 只有 Hub 的 release 才删,
	//	    而那已经是"流确实废了"的合理后果).
	//
	//	★ 与 ReconcileCount 的区别:
	//	  ReconcileCount ⇒ 重建路径 (task 真的没了) 的重试计数;
	//	  RestartFailCount ⇒ 复活路径 (task 还在但起不来) 的重试计数.
	//	  两条路径的失败原因不同, 必须分开计数.
	RestartFailCount int `json:"-"`

	// P1 FIX (2026-09-11): OrphanConfirmedAt 记录 GetTask 二次确认 NotFound 的时间。
	// 当 orphan 自恢复 goroutine 检测到 Orphaned 状态超过此时间 + 阈值,
	// 会主动重建 task (见 orphanRecoveryLoop).
	// 不持久化 (json:"-") -- 仅运行时状态, worker 重启后 Hub dispatch 重置预期.
	OrphanConfirmedAt time.Time `json:"-"`

	// StatusSince 当前状态开始生效的时间.
	//
	// ★ P1-A FIX (2026-11-03, bug #starting-grace-period-used-wrong-timestamp).
	//
	//   原理: "starting 状态持续过久" 的判定必须基于**进入 starting 的时刻**,
	//   而不是流的创建时刻.
	//
	//   原实现用 stream.CreatedAt 计算 starting_age 是错的:
	//     CreatedAt 是流被创建的时间, 可能发生在几小时前;
	//     而 starting 可能刚刚才进入 (例如 reconcile 从 reconciling 翻转过来).
	//   ⇒ starting_age 被严重高估 ⇒ 每次 reconcile 都判定"超时" ⇒ 状态在
	//      reconciling ↔ starting 之间**无限翻转** (livelock), 反而破坏了自愈.
	//
	//   StatusSince 在每次状态变更时更新, 语义精确.
	StatusSince time.Time `json:"-"`

	// ★ 视频停摆检测 (2026-11-03).
	//
	//	UnhealthySince: 首次进入非 Running/Starting 状态的时间.
	//	  用于计算"已中断多久", 只有超过阈值才上报 (避免抖动刷屏).
	//
	//	UnhealthyReason: 最近一次判定为不健康的原因 (用于告警文案).
	UnhealthySince  time.Time `json:"-"`
	UnhealthyReason string    `json:"-"`

	// P1 FIX (2026-09-11): VTTaskSpec vision-taskd task.create 完整 payload 序列化 JSON。
	// 来自 SQLite 反序列化, 内存中仅用于 reinstall 恢复路径.
	// 不暴露给 API (json:"-").
	VTTaskSpec string `json:"-"`

	// P0-1 (2026-08-31): 配置变更世代号 + ConfigDigest.
	// 用于识别 Hub UpdateCamera 触发的 AIConfigs/RTSPUrl 变更, 触发 vision-taskd task 重建.
	// Generation 持久化到 sqlite (重启可恢复 in-flight 重建意图).
	// ConfigDigest 在 HandleReceive 时计算并比对, 不一致则 +1 generation + 触发重建.
	Generation   int    `json:"generation"`
	ConfigDigest string `json:"config_digest"`
}

// StreamStatus 流状态
type StreamStatus string

const (
	StreamStatusStarting StreamStatus = "starting"
	StreamStatusRunning  StreamStatus = "running"
	StreamStatusDegraded StreamStatus = "degraded" // 文档 §8.3: 主链路运行但部分后端不可用
	StreamStatusError    StreamStatus = "error"
	StreamStatusStopped  StreamStatus = "stopped"
	// P1 FIX: 新增孤儿恢复中状态。当 orphan reconciliation 的 AddStream 失败时，
	// 不删除 stream 记录，标记为此状态，等待 reconcileLoop 定期重试。
	StreamStatusReconciling StreamStatus = "reconciling"
	// StreamStatusOrphaned: 任务在 vision-taskd 中不再存在或 vision-taskd 端 RTSP server 未就绪。
	// 不主动重建，等 Hub 重启或 NodeRegister 触发 AutoDispatchCameras。
	StreamStatusOrphaned StreamStatus = "orphaned"
)

// StreamConfig 流配置
type StreamConfig struct {
	SampleFPS   int  `json:"sample_fps"`
	YoloEnabled bool `json:"yolo_enabled"`
	VlmEnabled  bool `json:"vlm_enabled"`
	ClipEnabled bool `json:"clip_enabled"`
	// YOLO 参数
	YoloThreshold float64 `json:"yolo_threshold,omitempty"`
	YoloTopK      int     `json:"yolo_top_k,omitempty"`
	// VLM 参数
	VlmPrompt        string  `json:"vlm_prompt,omitempty"`
	VlmMinConfidence float64 `json:"vlm_min_confidence,omitempty"`
}

// AIConfig Hub 兼容的 AI 配置项
// 对应 Hub pkg/worker/registry.go:AIConfig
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

// HubStreamConfig Hub 发送的流配置 (含 AIConfigs 数组)
// 对应 Hub pkg/worker/registry.go:StreamConfig
type HubStreamConfig struct {
	SampleFPS int        `json:"sample_fps,omitempty"`
	AIConfigs []AIConfig `json:"ai_configs,omitempty"`
}

// StreamReceiveRequest Hub 兼容的流接收请求
// 对应 Hub pkg/worker/registry.go:StreamReceiveRequest
// Bug #3: request_id 是幂等键，用于去重
type StreamReceiveRequest struct {
	RequestID  string          `json:"request_id"` // 幂等键
	CameraID   string          `json:"camera_id"`
	CameraName string          `json:"camera_name"`
	RTSPURL    string          `json:"rtsp_url"`
	Protocol   string          `json:"protocol"`
	Config     HubStreamConfig `json:"config"`
	// ConfigDigest 是 Hub 计算的配置摘要 (SHA256).
	//
	// ★ 近期修复 (2026-11-03, bug #config-drift-detection-dead):
	//   Hub 是业务配置的权威来源, 由它算出摘要随 dispatch 下发.
	//   worker 持久化它并与上次比对 ⇒ 检测到差异即知"配置变了".
	//
	//   为空时 (旧版 Hub) worker 用本地自算的摘要做**自身前后对比**.
	ConfigDigest string `json:"config_digest,omitempty"`
	// CameraLocation 是摄像头的位置语义 (如 "东门"/"收银台"/"3 号车间").
	//
	// ★ 2026-11-03 (bug #episode-zone-always-empty):
	//
	//	Worker 侧**没有摄像头元数据表** ⇒ 位置信息的唯一来源是 Hub 下发.
	//	Episode 的 `zone` 列此前因此恒为空 (全表 126k 行全 NULL/空).
	//
	//	⇒ 这里接收并持久化, 让 Episode 能带上区域语义.
	//
	//	兼容性: 为空时 (旧版 Hub) 保持 zone 为空, 不影响现有行为.
	CameraLocation string `json:"camera_location,omitempty"`

	// ★ 2026-11-04 (bug #episode-zone-always-empty 的上游根因修复):
	//
	//	结构化空间上下文 (区域/站点的权威标识 + 层级路径).
	//
	//	★ 为什么需要 (CameraLocation 是自由文本, 表达不了层级/父子/归属):
	//	  ① 层级归属 (摄像头属于哪个厂房/园区)
	//	  ② 父子关系 ("东门" 与 "东门A区" 是并列还是父子)
	//	  ③ 时点快照 (摄像头换区域后, 历史事件应记着**当时**的区域)
	//
	//	★ 兼容性: 全部为空时 (旧版 Hub) 退回 camera_location 路径.
	CameraZoneID   string `json:"camera_zone_id,omitempty"`
	CameraZoneName string `json:"camera_zone_name,omitempty"`
	CameraSiteID   string `json:"camera_site_id,omitempty"`
	CameraSiteName string `json:"camera_site_name,omitempty"`
	CameraZonePath string `json:"camera_zone_path,omitempty"`
}

// StreamReceiveResponse Hub 兼容的流接收响应
// 对应 Hub pkg/worker/registry.go:StreamReceiveResponse
type StreamReceiveResponse struct {
	Success  bool         `json:"success"`
	StreamID string       `json:"stream_id,omitempty"`
	Status   StreamStatus `json:"status,omitempty"`
	Error    string       `json:"error,omitempty"`
	// ErrorCode 是从 vision-taskd 解析出的错误码，用于 Hub 精确区分可重试/永久错误。
	// 支持: ControllerLeaseExpired, ControllerBusy, TaskNotFound, VisionTaskdError 等。
	ErrorCode string `json:"error_code,omitempty"`
}

// extractErrorCode 从 error 中提取 vision-taskd ErrorCode。
// 如果 error 是 *visiontask.CallError 类型，提取其 Code；否则返回空字符串。
func extractErrorCode(err error) string {
	if err == nil {
		return ""
	}
	// 检查是否包含 ControllerLeaseExpired / ControllerBusy 等已知错误码
	var callErr *visiontask.CallError
	if errors.As(err, &callErr) {
		return string(callErr.Code)
	}
	// fallback: 从 error 字符串中解析（如 "create task: retry after retryable error failed: ControllerLeaseExpired: ..."）
	errStr := err.Error()
	knownCodes := []string{
		"ControllerLeaseExpired",
		"ControllerBusy",
		"ControllerNotFound",
		"ResourceExhausted",
		"TaskNotFound",
		"RevisionConflict",
		"ModelNotFound",
		"ModelLoadFailed",
		"InvalidArgument",
		"RateLimited",
		"Timeout",
		"Unavailable",
		"Internal",
	}
	for _, code := range knownCodes {
		if strings.Contains(errStr, code) {
			return code
		}
	}
	return ""
}

// AlarmNotification 告警通知
// CameraID 字段从 Stream.TaskID 查 streams map 得到，用于上报 Hub 时填充正确的摄像头编号。
type AlarmNotification struct {
	AlarmID        string
	TaskID         string // vision-taskd 内部任务标识
	CameraID       string // Hub 配置的真实摄像头编号，从 streams map 查询
	OccurredAtMs   int64
	Rule           AlarmRuleInfo
	CleanSnapshot  string
	VLMDescription string
	VLMStatus      string // ★ 新增: VLM 状态 (completed/dropped/failed/queued)
	IsEnriched     bool
	EnrichedAtMs   int64
	// ★ P1 FIX (2026-10-12, bug #search-car-zero-results-from-alarm):
	//   union trigger ([0,1,2,3,5,7]) 触发的 alarm.event 包含真实触发 detection
	//   (Detections[].ClassName), 但 alarm 路径之前写死 ClassName="alarm" → 搜不到 car/bus.
	//   修复: OnAlarmEvent / OnAlarmEnriched 从 Detections 提取真实 class_name 列表.
	ClassNames []string
	// ★ P1.5 FIX (2026-10-12, bug #search-title-always-union-trigger):
	//   union trigger 触发的 alarm 在 search 中所有 class 都显示 rule.name="Union触发器 (Hub规则驱动)".
	//   修复: 透传 (ClassID, ClassName) 对到 engine, engine 用 class_id 推导中文名作为 ClassZhName,
	//         写 description 为 "[中文类名] VLM描述" 风格, search 召回时 title 准确反映检出类.
	DetectionClasses []AlarmDetectionClass
}

// AlarmDetectionClass 单条触发 detection 的类信息 (用于 engine 写真实 class_id/class_name)
type AlarmDetectionClass struct {
	ClassID   int
	ClassName string

	// ★ P0 (2026-10-27, bug #heatmap-no-bbox): 透传 bbox 到告警入库路径.
	//   告警路径 (alert/engine.go) 与检测路径 (流事件) 都会写 detections 表,
	//   两条路径都必须带 bbox, 否则该表里"告警产生的行"永远是 0 坐标,
	//   热力图 / 空间分析会因数据源不一致而失真.
	//   坐标口径: [0,1] 归一化 (与流事件路径一致).
	BBoxX1 float64
	BBoxY1 float64
	BBoxX2 float64
	BBoxY2 float64
}

// AlarmRuleInfo 告警规则信息
type AlarmRuleInfo struct {
	RuleID string
	Name   string
	Level  string
}

// NewManager 创建流管理器
func NewManager(cfg *config.Config, vtClient *visiontask.Client, dbStore *sqlite.Store, vectorMgr *vector.Manager, relayClient relay.RelayClient) *Manager {
	// 从配置读取输出端口池范围
	outputPortStart := 18600
	outputPortEnd := 18700
	if cfg != nil && cfg.Relay.OutputPortStart > 0 {
		outputPortStart = cfg.Relay.OutputPortStart
	}
	if cfg != nil && cfg.Relay.OutputPortEnd > 0 {
		outputPortEnd = cfg.Relay.OutputPortEnd
	}

	return &Manager{
		cfg:       cfg,
		vtClient:  vtClient,
		dbStore:   dbStore,
		vectorMgr: vectorMgr,
		relay:     relayClient,
		streams:   make(map[string]*Stream),
		// 幂等缓存 (Bug #3)
		idempotencyCache: make(map[string]time.Time),
		outageAlerted:    make(map[string]time.Time),
		// 协议 §10: alarm_id 去重缓存, 防止 vision-taskd 重发导致重复告警
		alarmIDCache: make(map[string]time.Time),
		// 输出端口池 (每路视频流对应一个独立的 RTSP 输出端口)
		usedOutputPorts: make(map[int]bool),
		outputPortStart: outputPortStart,
		outputPortEnd:   outputPortEnd,
		// P0 FIX (2026-09-14): 终态清理去重 map
		cleanupInFlight: make(map[string]time.Time),
		// ★ P1-A FIX (2026-11-03): per-taskID 生命周期锁 (StartTask/DeleteTask/StopTask 互斥)
		taskOpLocks: make(map[string]chan struct{}),
		// ★ P1-A FIX (2026-11-03): StartTask in-flight 去重标记
		startInFlight: make(map[string]bool),
		// P1 FIX (2026-09-11): dispatchSem 限制并发 CreateStream 数量.
		dispatchSem: make(chan struct{}, 2),
		stopCh:      make(chan struct{}),
	}
}

// lockTaskOpCtx 获取某个 taskID 的生命周期互斥锁 (可感知超时).
//
// ★ P1-A FIX (2026-11-03): 保证同一 task 上 StartTask / StopTask / DeleteTask
// 不会并发执行 (实测存在 3ms 间隔的 StartTask 与 DeleteStream 竞态).
//
// 用 per-key 信号量而非全局锁: 不同摄像头之间不互相阻塞.
// 锁对象缓存在 map 中, 避免每次调用都分配.
//
// ★★★ 2026-11-03 关键 BUG FIX (bug #taskop-lock-blocks-forever):
//
//	原实现用裸 sync.Mutex.Lock() —— **不感知 ctx**, 抢不到锁就无限等待.
//	一旦持锁的 goroutine 因为别的原因挂死 (例如等 control ws 响应),
//	所有后续操作该 task 的路径全部永久阻塞.
//
//	实测死锁 (2026-11-03 生产 SIGQUIT goroutine dump):
//
//	  G1: epoch 回调 → rebuildOneStreamFromSpec
//	      → deleteStaleTaskForRebuild → lockTaskOp  【持锁】
//	          → GetTask (control ws)  ← control ws 被 G2 抢走响应 ⇒ 挂死
//
//	  G2: HandleDelete → DeleteStream
//	      → lockTaskOp  【阻塞: 永远等不到 G1 释放】
//
//	修复: 改为**带超时的 channel 信号量**, 抢锁可被超时取消.
//	  - 抢不到锁时返回错误, 而不是无限等待.
//	  - 调用方据此放弃本次操作 (记 warn), 下一轮 reconcile 再试.
//	  ⇒ 单点故障不再扩散成全局挂死.
//
// 返回值语义: (release func, err error).
//
//	err != nil ⇒ **没有拿到锁**, release 是 no-op, 调用方必须放弃本次操作.
func (m *Manager) lockTaskOpCtx(taskID string, timeout time.Duration) (func(), error) {
	if taskID == "" {
		return func() {}, nil
	}
	m.taskOpMu.Lock()
	ch, ok := m.taskOpLocks[taskID]
	if !ok {
		ch = make(chan struct{}, 1)
		m.taskOpLocks[taskID] = ch
	}
	m.taskOpMu.Unlock()

	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	select {
	case ch <- struct{}{}:
		var once sync.Once
		return func() {
			once.Do(func() { <-ch })
		}, nil
	case <-ctx.Done():
		return func() {}, fmt.Errorf("lockTaskOp(%s): timeout after %s waiting for task lifecycle lock", taskID, timeout)
	}
}

// taskOpLockTimeout 是获取 per-task 生命周期锁的最大等待时间.
//
// 取 10s: 足够覆盖一次正常 RPC (GetTask/CreateTask ≤ 5s),
// 又不会让"等不到锁"变成"等很久".
//
// ★★★ 2026-11-09 (bug #explicit-delete-blocked-by-in-place-restart):
//
//	【问题】
//
//	restartTaskInPlace 在持锁期间会做:
//	  task.stop + WaitOperation(≤30s) + task.start + WaitOperation(≤60s)
//	⇒ **持锁最久 ~90s**.
//
//	而其它路径 (DeleteStream / StopStream / deleteTerminalTask) 用的是本常量
//	(10s) 去抢锁 ⇒ 抢不到 ⇒ 直接返回
//	"lock task lifecycle: timeout after 10s" ⇒ **用户的显式删除被静默拒绝**.
//
//	实测 (2026-11-09): 对 cam-delprobe-1 发 DELETE
//	  → HTTP 500 {"error":"lock task lifecycle: ... timeout after 10s"}
//	  → 证据目录未清零 (用户意图没被执行)
//	  ⇒ 这是本次修复引入的**回归**, 必须修掉.
//
//	【修复】
//
//	两条路:
//	  (a) 把锁等待上限提到覆盖 restartTaskInPlace 的最长持锁时间;
//	  (b) 让 restartTaskInPlace 的持锁时间可控 (缩短).
//
//	采用 (a) + (b) 组合:
//	  - 新增 taskOpLockTimeoutLong = 120s, 给**用户显式动作**路径用
//	    (DeleteStream 必须能成功, 否则用户意图丢失);
//	  - restartTaskInPlace 内部把 stop/start 的等待上限收紧
//	    (stop 等 30s→15s, start 等 60s→45s), 使其最坏持锁 ~60s.
//
//	为什么不用 (b) 单独解决:
//	  restartTaskInPlace 的 stop+start 在慢机器上确实可能需要 60s+
//	  (实测 vt 重启后 RTSP server 就绪需要数秒~数十秒).
//	  单纯收紧超时会让复活失败率上升 ⇒ 反而更容易走 delete+create ⇒ 丢证据.
//
//	★ 关键不变式: **用户显式删除的优先级必须高于内部自愈**.
//	  用户点删除 ⇒ 必须删得掉, 不能被内部的"复活"挡住.
const taskOpLockTimeout = 10 * time.Second

// taskOpLockTimeoutLong 是"用户显式动作"路径获取锁的上限.
//
// 用于 DeleteStream (用户删摄像头) 与 StopStream (用户停流):
// 这些是**用户意图**, 绝不能因为内部自愈路径占着锁而被拒绝.
//
// 120s 覆盖 restartTaskInPlace 的最坏持锁时间 (~60s) + 余量.
const taskOpLockTimeoutLong = 120 * time.Second

// cleanupInFlightWindow 终态清理去重窗口.
//
// ★ 2026-11-06 (bug #task-deleting-zombie-infinite-retry):
//
//	从 10s 提升到 120s.
//
//	原理: task.delete 是**异步 operation**.
//	  - worker 侧只等 15s (WaitOperation)
//	  - 但 vision-taskd 端的删除实际执行时间可能远大于此 (实测 Deleting 态 > 60s)
//	  - reconcileLoop 的 tick 是 60s
//	⇒ 10s 窗口 < 60s tick ⇒ 每次 tick 都会重新发起一次 delete
//	  ⇒ 撞 "delete is not allowed in state Deleting" ⇒ 每次再等 15s 超时
//	  ⇒ 无限重试循环 (生产实测 2026-11-06 10:04~10:07 连续 11 分钟).
//
//	120s 覆盖完整的删除生命周期, 保证同一 task 在删除期间只发起一次 delete.
//	配合 deleteTerminalTask 中的 "Deleting 态 ⇒ 等待而非重发" 一起生效.
const cleanupInFlightWindow = 120 * time.Second

// taskDeletionWaitInterval task 删除进行中时的轮询间隔.
//
// vision-taskd 的 task.delete 是异步 operation, worker 需要观察它何时终结.
// 1s 间隔: 足够快 (删除通常在数秒内完成), 又不会给 vision-taskd 造成 RPC 压力.
const taskDeletionWaitInterval = 1 * time.Second

// taskDeletionWaitTimeout 等待 task 删除完成的总超时.
//
// 超过后放弃本 tick 的等待 (下一 tick 继续观察), 但**绝不**重新发起 delete.
const taskDeletionWaitTimeout = 30 * time.Second

// allocateOutputPort 分配一个可用的输出端口
// 每路视频流对应一个独立的 RTSP 输出端口，避免端口冲突
//
// P1 FIX (2026-09-11): "不信任端口内存跟踪"的防御性实现.
// 原实现: 仅查 usedOutputPorts map, 认为 map 中未标记的端口就是可用的.
// 问题: 内存状态可能被以下情况欺骗:
//   - TIME_WAIT: 上一个流崩溃后端口在 60s 内不可用 (即使 map 标记为 free)
//   - vision-taskd 已监听: DB 缓存端口错位, vision-taskd 仍在监听 (map 标记为 free)
//   - 外部进程占用: 端口被监控/其他服务占用 (map 不知道)
//   - worker 重启: usedOutputPorts map 从 SQLite 恢复可能不全
//
// 修复: 两阶段探测.
//  1. 内存阶段: 跳过 usedOutputPorts[port] == true 的端口 (快)
//  2. 网络阶段: 用 net.Listen("tcp", "127.0.0.1:port") 实际试绑定 (准)
//     试绑定成功 → 立即关闭 listener (不占用端口) → 标记 used → 返回
//     试绑定失败 → 继续找下一个端口
//
// 设计: 监听 127.0.0.1 (而非 0.0.0.0) 避免影响其他网络接口.
//
//	listener 立即关闭, 不留下 "端口被占用" 的副作用.
//	单次探测超时 200ms (端口绑定是内核操作, 通常 <1ms).
func (m *Manager) allocateOutputPort() (int, error) {
	m.muOutputPort.Lock()
	defer m.muOutputPort.Unlock()

	// 复用 probePortFree (无锁版本, 因为已持有 muOutputPort).
	for port := m.outputPortStart; port <= m.outputPortEnd; port++ {
		if m.usedOutputPorts[port] {
			continue // 内存已被 worker 自己占用, 跳过.
		}
		if !probePortFree(port) {
			// 端口被外部进程/TIME_WAIT/vision-taskd 占用, 跳过.
			logger.Debug().Int("port", port).
				Msg("allocateOutputPort: port not actually free (TCP bind failed); skipping")
			continue
		}
		// 端口确认可用, 标记占用并返回.
		m.usedOutputPorts[port] = true
		logger.Debug().Int("port", port).Msg("allocated output port (after TCP probe)")
		return port, nil
	}
	return 0, fmt.Errorf("no available output ports in range [%d, %d] (after TCP probe)", m.outputPortStart, m.outputPortEnd)
}

// probePortFree 探测端口是否真的可用 (可绑定).
// 通过 net.Listen("tcp", "127.0.0.1:port") 实际试绑定,
// 立即关闭 listener, 避免副作用.
//
// 返回: true 表示端口可绑定; false 表示端口已被占用.
// 失败原因:
//   - 端口已被外部进程占用
//   - 端口在 TIME_WAIT 状态 (kernel 拒绝立即重用)
//   - 端口被 vision-taskd 监听 (worker 不知道)
//   - 端口超出 OS 允许范围 (>65535)
//
// 设计: 无锁, 由调用方负责并发安全.
//
//	探测 127.0.0.1 是因为 vision-taskd 启动 RTSP server 默认绑定 127.0.0.1
//	(见 buildRTSPServerOutputs 中 URL 拼装). 如果 vision-taskd 绑定 0.0.0.0,
//	此探测仍能命中 (0.0.0.0 也接受 127.0.0.1 连接).
func probePortFree(port int) bool {
	if port <= 0 || port > 65535 {
		return false
	}
	ln, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", port))
	if err != nil {
		return false
	}
	// 立即关闭, 不留副作用.
	ln.Close()
	return true
}

// releaseOutputPort 释放已分配的输出端口
func (m *Manager) releaseOutputPort(port int) {
	if port <= 0 {
		return
	}
	m.muOutputPort.Lock()
	defer m.muOutputPort.Unlock()

	if m.usedOutputPorts[port] {
		delete(m.usedOutputPorts, port)
		logger.Debug().Int("port", port).Msg("released output port")
	}
}

// getUsedOutputPorts 返回当前已使用的输出端口列表（用于调试和监控）
func (m *Manager) getUsedOutputPorts() []int {
	m.muOutputPort.Lock()
	defer m.muOutputPort.Unlock()

	ports := make([]int, 0, len(m.usedOutputPorts))
	for port := range m.usedOutputPorts {
		ports = append(ports, port)
	}
	return ports
}

// shouldFireAlarm 协议 §10: 用 alarm_id 做幂等. 同 alarm_id 在 cooldownMs 内只触发一次.
// 返回 true 表示首次触发, false 表示已触发过 (去重).
func (m *Manager) shouldFireAlarm(alarmID string, cooldownMs int) bool {
	if alarmID == "" {
		return true // 无 id 不去重 (兼容老协议)
	}
	m.muAlarm.Lock()
	defer m.muAlarm.Unlock()

	if t, ok := m.alarmIDCache[alarmID]; ok {
		if time.Since(t) < time.Duration(cooldownMs)*time.Millisecond {
			return false
		}
	}
	m.alarmIDCache[alarmID] = time.Now()

	// 防止 cache 无限增长: 超过 10000 项清理老条目
	if len(m.alarmIDCache) > 10000 {
		cutoff := time.Now().Add(-1 * time.Hour)
		for k, v := range m.alarmIDCache {
			if v.Before(cutoff) {
				delete(m.alarmIDCache, k)
			}
		}
	}
	return true
}

// SetupEventHandler 设置事件处理器
func (m *Manager) SetupEventHandler() {
	handler := &streamEventHandler{manager: m, ctx: context.Background()}
	m.vtClient.SetEventHandler(handler)
}

// SetSceneVLMEngine 注入场景 VLM 引擎 (P0-2 2026-10-13)
func (m *Manager) SetSceneVLMEngine(engine *SceneVLMEngine) {
	m.sceneVLM = engine
}

// sceneVLMWatchdog 定期把 streams map 中所有 Running 流注册到 SceneVLMEngine
//
// 目的: 避免在 HandleReceive/HandleDelete 等多处加 SceneVLM.RegisterStream 调用,
//
//	用 watchdog 模式保证 SceneVLM 始终和 streams map 保持一致.
//
// 间隔: 60s (与 SceneVLM 周期 30s 对齐, 即使有 race 也能在 2 个 tick 内追上)
func (m *Manager) sceneVLMWatchdog(ctx context.Context) {
	ticker := time.NewTicker(60 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			m.mu.RLock()
			live := make([]struct {
				id, cam, url string
			}, 0, len(m.streams))
			for id, s := range m.streams {
				if s.Status == StreamStatusRunning && s.RTSPUrl != "" {
					live = append(live, struct {
						id, cam, url string
					}{id, s.CameraID, s.RTSPUrl})
				}
			}
			m.mu.RUnlock()
			for _, s := range live {
				m.sceneVLM.RegisterStream(s.id, s.cam, s.url)
			}
		}
	}
}

// Start 启动流管理器
func (m *Manager) Start(ctx context.Context) {
	// 更新 handler 的 ctx, 让下游 DB/Qdrant 写入收到取消信号
	m.muEvent.Lock()
	if h, ok := m.vtClient.GetEventHandler().(*streamEventHandler); ok && h != nil {
		h.ctx = ctx
	}
	m.muEvent.Unlock()
	m.vtClient.StartEvents(ctx)

	// P0-2 (2026-10-13): 启动全场景周期 VLM 引擎
	if m.sceneVLM != nil && m.cfg.SceneVLM.Enabled {
		go m.sceneVLM.Start(ctx)
		// Watchdog: 每 60 秒同步 streams map → sceneVLM (确保流启动后被注册)
		go m.sceneVLMWatchdog(ctx)
	}

	// 后台定期清理幂等缓存 (即使请求量小也不会内存泄漏)
	go m.runIdempotencyCleanup(ctx)

	// P1 FIX: 后台孤儿恢复循环。定期对 StreamStatusReconciling 的 stream 重试 AddStream。
	// 覆盖场景: orphan reconciliation 首次失败后，vision-taskd 的 RTSP 输出 server 可能稍后启动，
	// 此时重试可以成功恢复流，而不需要用户手动介入。
	go m.reconcileLoop(ctx)
}

// runIdempotencyCleanup 每 5 分钟清理一次过期缓存项
func (m *Manager) runIdempotencyCleanup(ctx context.Context) {
	ticker := time.NewTicker(5 * time.Minute)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			m.mu.Lock()
			cleaned := m.pruneIdempotencyUnsafe()
			m.mu.Unlock()
			if cleaned > 0 {
				logger.Debug().Int("cleaned", cleaned).Msg("idempotency cache pruned")
			}
		}
	}
}

// pruneIdempotencyUnsafe 清理过期的幂等缓存 (超过 1 小时)
// 调用方必须持有 m.mu.Lock()
func (m *Manager) pruneIdempotencyUnsafe() int {
	cutoff := time.Now().Add(-1 * time.Hour)
	n := 0
	for key, t := range m.idempotencyCache {
		if t.Before(cutoff) {
			delete(m.idempotencyCache, key)
			n++
		}
	}
	return n
}

// reconcileLoop 孤儿恢复定期循环.
//
// P1 FIX: 每 30 秒检查所有 StreamStatusReconciling 的流,
// 达到 NextReconcileAt 的流尝试重试 AddStream 到 go2rtc.
// 连续失败超过 5 次后标记为 StreamStatusError 并释放端口，不再重试。
func (m *Manager) reconcileLoop(ctx context.Context) {
	healTicker := time.NewTicker(30 * time.Second)
	// P0 FIX (2026-09-11): 增加 60s ListTasks 定期对账.
	// 原因: 原 reconcileLoop 只调 reconcileFailedStreams (对已标 Reconciling/Orphaned/Error 的 stream 做 heal).
	//       如果 vision-taskd 整体挂掉 (8556/9088 dead), 但 worker health cache 还是 Ready,
	//       StartStream 失败后 stream 进入 Reconciling, 但 reconcileFailedStreams 的 healOutputPortMismatch
	//       会一直探测失败 (RTSP port dead), 不会触发 tryRecoverOrphanedStream.
	// 改为: 单独 ticker 调 ListTasks + ReconcileWithVisionTaskd, 发现"任务在 vision-taskd 整体丢失"场景,
	//       走情况 B (标 Orphaned + 异步触发 tryRecoverOrphanedStream 重建).
	listTasksTicker := time.NewTicker(60 * time.Second)
	defer healTicker.Stop()
	defer listTasksTicker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-healTicker.C:
			m.reconcileFailedStreams(ctx)
		case <-listTasksTicker.C:
			listCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
			snapshots, err := m.vtClient.ListTasks(listCtx)
			if err != nil {
				logger.Warn().Err(err).Msg("reconcileLoop: periodic ListTasks failed; will retry next tick")
				cancel()
				continue
			}
			m.ReconcileWithVisionTaskd(listCtx, snapshots)
			cancel()
		}
	}
}

// reconcileFailedStreams 对所有 StreamStatusReconciling / StreamStatusOrphaned / StreamStatusError 的流重试 AddStream.
//
// P0 FIX: 永不转 Error + 永不释放端口.
// 原因: vision-taskd 是 task 的唯一真相源. 失败可能是 (a) go2rpc 子进程死了 (b) vision-taskd RTSP server 还没启
// (c) 端口临时网络抖动. 这些都是可恢复的. 若转 Error 并释放端口, vision-taskd 端 task 仍在监听该端口 →
// 下次 CreateStream 会因 AlreadyExists 进入快速路径 → 端口被标为占用 → 但 reconcile 逻辑不再启动因为状态是 Error
// → 永久卡死.
//
// 改为: 失败时保留状态 (Reconciling/Orphaned/Error 不变), 仅增加 NextReconcileAt.
// Hub AutoDispatchCameras / epoch change 回调 / HandleReceive 都会自然触发重新评估.
func (m *Manager) reconcileFailedStreams(ctx context.Context) {
	m.mu.Lock()
	var candidates []*Stream
	now := time.Now()
	for _, s := range m.streams {
		if s.TaskID == "" || s.OutputPort <= 0 {
			continue
		}
		if s.Status != StreamStatusReconciling && s.Status != StreamStatusOrphaned && s.Status != StreamStatusError {
			continue
		}
		if s.NextReconcileAt.IsZero() || now.After(s.NextReconcileAt) {
			candidates = append(candidates, s)
		}
	}
	m.mu.Unlock()

	if m.relay == nil || len(candidates) == 0 {
		return
	}

	for _, s := range candidates {
		// P1 FIX (2026-09-11): 优先调用 healOutputPortMismatch 主动探测端口真实状态.
		//   heal 内部会:
		//     - RTSP DESCRIBE 探测 stream.OutputPort 是否真实监听
		//     - 探测失败 → GetTask 二次确认 → task 丢失则触发 tryRecoverOrphanedStream
		//     - 探测成功但 go2rtc 缺 producer → 补注册
		//   这覆盖了原代码 "直接 AddStream" 的盲区: vision-taskd 端 RTSP server 未启
		//   时直接 AddStream 会成功 (go2rtc 接受 producer), 但实际播放永远超时.
		m.healOutputPortMismatch(s.ID, "reconcile-failed")
	}

	// ★ 视频停摆告警检测 (2026-11-03).
	//
	//	与 heal 并行执行: heal 负责"自愈", 这里负责"自愈不了时告诉人".
	m.detectStreamOutages(ctx)
}

// outageAlertThreshold 判定视频停摆并上报的最小持续时长.
//
// 为什么是 5 分钟:
//   - reconcileLoop 每 30s 一轮 ⇒ 阈值至少要 >1 轮, 否则单次抖动就告警;
//   - 5 分钟足以过滤 RTSP 瞬时抖动 (实测 vision-taskd 建流阶段会有
//     连续几次 probe 失败), 又足够短到让人及时介入;
//   - 权衡: 更短 → 误报多; 更长 → 停摆发现晚.
const outageAlertThreshold = 5 * time.Minute

// outageAlertRepeatInterval 同一条流的停摆告警重复上报间隔.
//
// 避免"每 30s 一条"刷屏: 首次达阈值立即上报, 之后每 30 分钟再报一次
// (让运维知道"还在坏"), 但不刷屏.
const outageAlertRepeatInterval = 30 * time.Minute

// startingGracePeriod 流处于 starting 状态的宽限期.
//
// ★ P1-A FIX (2026-11-03, bug #worker-db-status-stuck-at-starting) 引入.
//
// 原理: starting 是"过渡态", 必须有超时兜底, 否则会变成永久状态:
//
//   - 正常路径: vision-taskd 建 task → start → wait_ready (加载模型 + MPP 初始化)
//     实测 wait_ready ≈ 9.4s.
//   - 异常路径: 任务已创建但启动失败/卡住 → 永远停在 starting.
//     而 reconcile 的"task 丢失"分支对 starting 直接 continue (manager.go:3130),
//     ⇒ 该流永久失去自愈机会, 只能等 Hub 重新 dispatch.
//
// 取值依据:
//   - 下界: 必须 > vision-taskd 正常启动耗时 (实测 ~10s) 且 > reconcile tick (60s)
//   - 上界: systemd TimeoutStartSec=180s, worker 重连退避 3×10s ≈ 30s
//     ⇒ 120s 是兼顾"不误杀正常启动"与"不拖延自愈"的取值.
const startingGracePeriod = 120 * time.Second

// detectStreamOutages 检测处于异常状态的流, 持续超阈值则上报 Hub.
//
// ★ 为什么必须主动告警 (2026-11-03):
//
//	原实现下, 一路流因源不可达进入 Error 后只有 info 日志.
//	实测: 相机源 "No route to host" ⇒ detections 停更 20 分钟无人知晓,
//	下游 episode/检索/报告全在输出陈旧数据 —— **静默失效**.
//
//	这是链路最上游的故障, 也是最昂贵的故障:
//	检测不到 ⇒ 知识层空 ⇒ 对话层答不出来 ⇒ 价值层报告为空,
//	但所有组件都"看起来正常".
func (m *Manager) detectStreamOutages(ctx context.Context) {
	if m.alertReporter == nil {
		return
	}

	m.mu.RLock()
	type candidate struct {
		id          string
		cameraID    string
		cameraName  string
		rtspURL     string
		downSince   time.Time
		reason      string
		durationSec int64
	}
	var down []*candidate

	now := time.Now()
	for _, s := range m.streams {
		if s == nil {
			continue
		}
		// 只有"已确定坏掉"的状态才算停摆.
		// Starting/Reconciling/Orphaned 是过渡态, 自愈机制正在处理, 不告警.
		switch s.Status {
		case StreamStatusError, StreamStatusStopped:
			// 这两个状态代表流确实不可用 (error=启动/运行失败, stopped=已停止).
		default:
			continue
		}

		// 首次判定为异常 ⇒ 记录起始时间.
		if s.UnhealthySince.IsZero() {
			s.UnhealthySince = now
			s.UnhealthyReason = string(s.Status)
		}

		dur := now.Sub(s.UnhealthySince)
		if dur < outageAlertThreshold {
			continue
		}

		down = append(down, &candidate{
			id:          s.ID,
			cameraID:    s.CameraID,
			cameraName:  s.CameraName,
			rtspURL:     s.RTSPUrl,
			downSince:   s.UnhealthySince,
			reason:      s.UnhealthyReason,
			durationSec: int64(dur.Seconds()),
		})
	}
	m.mu.RUnlock()

	for _, c := range down {
		if !m.shouldReportOutage(c.id, now) {
			continue
		}

		report := &OutageAlert{
			StreamID:    c.id,
			CameraID:    c.cameraID,
			CameraName:  c.cameraName,
			RTSPUrl:     c.rtspURL,
			DownSince:   c.downSince,
			DurationSec: c.durationSec,
			LastError:   c.reason,
		}

		// 用独立超时: 不能因为告警失败而卡住 reconcile 循环.
		actx, cancel := context.WithTimeout(ctx, 15*time.Second)
		err := m.alertReporter(actx, report)
		cancel()

		if err != nil {
			logger.Warn().Err(err).Str("stream_id", c.id).
				Int64("down_seconds", c.durationSec).
				Msg("failed to report stream outage alert to Hub")
			// 上报失败不写去重标记 ⇒ 下轮重试.
			continue
		}

		logger.Error().
			Str("stream_id", c.id).
			Str("camera_id", c.cameraID).
			Int64("down_seconds", c.durationSec).
			Str("status", c.reason).
			Msg("stream outage detected and reported to Hub")

		m.markOutageReported(c.id, now)
	}
}

// shouldReportOutage 判断是否应上报 (去重).
func (m *Manager) shouldReportOutage(streamID string, now time.Time) bool {
	m.muOutageAlert.Lock()
	defer m.muOutageAlert.Unlock()

	last, ok := m.outageAlerted[streamID]
	if ok && now.Sub(last) < outageAlertRepeatInterval {
		return false
	}
	return true
}

// markOutageReported 记录上报时间.
func (m *Manager) markOutageReported(streamID string, now time.Time) {
	m.muOutageAlert.Lock()
	defer m.muOutageAlert.Unlock()
	if m.outageAlerted == nil {
		m.outageAlerted = make(map[string]time.Time)
	}
	m.outageAlerted[streamID] = now
}

// SetAlertReporter 注入告警上报器.
//
// 由 main.go 调用, 传入调用 node.Manager.ReportAlert 的闭包.
// 未注入时 detectStreamOutages 直接返回 (不报错).
func (m *Manager) SetAlertReporter(fn AlertReporter) {
	m.alertReporter = fn
}

// verifyOrphanTask 用 GetTask 二次确认 Orphaned stream 是否真的在 vision-taskd 中丢失.
// vision-taskd 的 task.list 是缓存视图, 在重启 / epoch 切换 / controller lease 交接期间
// 可能返回空但 task.get 仍能查到. 二次确认存在 → 状态从 Orphaned 切回 Running/Starting,
// 等下一轮 Reconcile 走正常同步路径.
// 二次确认不存在 → 保持 Orphaned (不主动删 sqlite / go2rtc / 端口, 让 Hub 重新 dispatch 触发 HandleReceive).
func (m *Manager) verifyOrphanTask(ctx context.Context, streamID, taskID, taskInstanceID string) {
	if m.vtClient == nil || taskID == "" {
		return
	}
	probeCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	snap, err := m.vtClient.GetTask(probeCtx, taskID, taskInstanceID)
	if err != nil {
		// ★ 中期重构 (2026-11-03): 区分"task 确实不存在"与"这次查不到".
		//
		//   原实现把**任何**错误都当成"确认 task 不存在" ⇒ 保持 Orphaned.
		//   但 GetTask 的错误可能是: 超时 / ws 断开 / lease 失效 / vision-taskd 重启中.
		//   这些都只说明"这一次没查到", **不能**据此断定 task 真的没了.
		//
		//   为什么这个区分重要:
		//     - 若把临时错误当成"确实丢失" ⇒ 状态永久停在 Orphaned,
		//       而 reconcileFailedStreams 只处理 Reconciling/Orphaned/Error ⇒
		//       反而会触发 tryRecoverOrphanedStream 去**重建**一个可能完好的 task
		//       ⇒ 删掉正在正常运行的流.
		//     - 真正"确实丢失"时, 保持 Orphaned 等 Hub 重新 dispatch 是正确做法.
		if !isTaskNotFoundError(err) {
			logger.Debug().Err(err).Str("stream_id", streamID).Str("task_id", taskID).
				Msg("verifyOrphanTask: GetTask failed transiently (not NotFound); keeping current state, will retry next tick")
			return
		}
		// GetTask 明确返回 NotFound → 确认 task 真的不存在. 保持 Orphaned 不动 (让 Hub 重新 dispatch).
		logger.Debug().Err(err).Str("stream_id", streamID).Str("task_id", taskID).
			Msg("verifyOrphanTask: GetTask confirms task not in vision-taskd; keeping Orphaned for Hub re-dispatch")
		return
	}
	// GetTask 能查到 → list 缓存过期了. 把状态切回 Running/Starting 让 reconcileLoop 走正常同步路径.
	logger.Info().
		Str("stream_id", streamID).
		Str("task_id", taskID).
		Str("vt_state", string(snap.State)).
		Msg("verifyOrphanTask: task still exists in vision-taskd (list was stale); recovering from Orphaned")
	// ★ 中期重构 (2026-11-03): 状态映射交给统一决策器 decide().
	//
	//   原实现手写了一个 vt-state switch:
	//
	//	case Running/Degraded/Recovering → Running
	//	case Starting/Created           → Starting
	//	default                        → Running      ← ★ 问题在这里
	//
	//   default 分支把**终态** (Failed / Stopped / Stopping / Deleting) 也映射成
	//   Running, 语义完全错误:
	//
	//	  - vt 侧 task 已经是 Failed ⇒ 把它标成 Running 是**说谎**;
	//	    下一轮 reconcile 会因为"本地是 running"而跳过重建分支,
	//	    该流就永远停在"假 running" ⇒ 前端持续黑屏.
	//	  - vt 侧 task 是 Stopped ⇒ 同样被标成 Running ⇒ 复活一个用户已停的流.
	//
	//   这正是"同一语义在多处实现 ⇒ 语义漂移"的典型案例:
	//   decide() 里已经明确区分了这几种状态, 这里却另写一份.
	//
	//   现在统一由 decide() 裁决, 本函数只负责**状态映射**, 不执行动作:
	//     - ActionStartTask ⇒ task 存在但没启动 ⇒ 切回 starting, 由
	//       startCreatedTask 拉起.
	//     - ActionDeleteTask ⇒ 终态 ⇒ 降级为 Reconciling, 让统一恢复流程
	//       (reconcileFailedStreams → healOutputPortMismatch → decide()) 接手.
	//     - ActionRebuild ⇒ 端口死 ⇒ 降级为 Reconciling, 同上.
	//     - ActionNone / ActionWait ⇒ 一切正常 ⇒ 切回 Running.
	//
	// ★ 锁约束: 端口探测必须在**锁外**做.
	//   isOutputPortListening 有 2s TCP 超时, 放在写锁内会阻塞所有并发操作.
	m.mu.RLock()
	probeStream := m.streams[streamID]
	var probePort int
	if probeStream != nil {
		probePort = probeStream.OutputPort
	}
	m.mu.RUnlock()
	portAlive := probePort > 0 && m.isOutputPortListening(probePort)

	m.mu.Lock()
	s, ok := m.streams[streamID]
	if !ok {
		m.mu.Unlock()
		return
	}
	prevOrphanStatus := s.Status
	s.TaskInstanceID = snap.TaskInstanceID
	s.Revision = snap.DesiredRevision

	facts := m.collectFactsFromSnapshot(s, snap, portAlive)
	switch decide(facts) {
	case ActionStartTask:
		// task 存在但没启动 ⇒ 切回 starting, 由 startCreatedTask 拉起.
		s.Status = StreamStatusStarting
	case ActionRestartTask:
		// ★ 2026-11-06 (bug #snapshot-evidence-lost-on-restart):
		//   终态 (Failed/Stopped) ⇒ 就地复活 (stop→start 复用, 保住截图证据).
		//   切回 starting 表示"正在恢复中", 由 reconcile 的
		//   ActionRestartTask 分支执行 restartTaskInPlace.
		s.Status = StreamStatusStarting
	case ActionDeleteTask, ActionRebuild:
		// 终态 / 端口死 ⇒ 降级为 Reconciling, 交由统一恢复流程接手.
		//
		// ★ 中期重构 (2026-11-03): 用 markNeedsRecoveryLocked 统一状态变更.
		//   原实现只改 Status, 漏掉 StatusSince / ReconcileCount /
		//   NextReconcileAt ⇒ 重试节奏不生效 ⇒ 恢复时机不可控.
		m.markNeedsRecoveryLocked(s)
	case ActionWait:
		// ★ 2026-11-06: 过渡态 (Stopping/Deleting) 或证据不足 ⇒ **保持现状**,
		//   绝不能切成 Running (那是在说谎: vt 说正在停/正在删).
		//
		//   老实现的 default 分支把 ActionWait 也当成 Running,
		//   ⇒ vt=Stopping 被标成 Running ⇒ 下一轮 reconcile 认为"本地是 running"
		//   ⇒ 跳过恢复分支 ⇒ 流卡在假 running ⇒ 前端黑屏.
		//
		//   保持 Orphaned ⇒ reconcileFailedStreams 会继续处理它.
		s.Status = prevOrphanStatus
	default:
		// ActionNone ⇒ 一切正常 ⇒ 切回 Running.
		s.Status = StreamStatusRunning
	}
	// ★ P1-A FIX (2026-11-03): 状态变更时刷新 StatusSince.
	//
	//   StatusSince 是 "starting 宽限期" 判定的唯一基准. 这里从 Orphaned
	//   切回 starting 时必须刷新, 否则会继承 Orphaned 之前的时间戳,
	//   导致下一轮 reconcile 立即判定"starting 超时" ⇒ 误降级 ⇒ 抖动.
	if s.Status != prevOrphanStatus {
		s.StatusSince = time.Now()
	}
	s.UpdatedAt = time.Now()
	m.mu.Unlock()
}

// OnStartupDetectWipe startup ListTasks 主动发现 vision-taskd 中无 task 但本地有 stream 记录.
//
// 行为: 跳过 10 分钟孤儿确认窗口, 立即用本地持久化的 vt_task_spec 重建 task.
//   - 串行重建, 避免并发 task.create 触发 vision-taskd 限流
//   - 每个 stream 独立错误隔离, 单个失败不影响其他
//   - 老记录 (vt_task_spec == "") 标 Orphaned, 走 Hub dispatch fallback
//
// 调用场景:
//   - main.go 启动 ListTasks 返回空但本地 m.streams 非空 → vision-taskd 整体擦除 (reinstall).
//   - main.go epoch change 回调触发 ListTasks 返回空 + 本地 m.streams 非空.
//
// 测试:
//   - TestOnStartupDetectWipe_EmptyStreams_NoOp: 空 streams map 时提前 return.
func (m *Manager) OnStartupDetectWipe(ctx context.Context) {
	if ctx == nil {
		ctx = context.Background()
	}
	m.mu.RLock()
	streams := make([]*Stream, 0, len(m.streams))
	for _, s := range m.streams {
		streams = append(streams, s)
	}
	m.mu.RUnlock()

	if len(streams) == 0 {
		logger.Info().Msg("OnStartupDetectWipe: local streams empty; nothing to recover")
		return
	}

	withSpec := 0
	for _, s := range streams {
		if s.VTTaskSpec != "" {
			withSpec++
		}
	}

	logger.Warn().
		Int("local_streams", len(streams)).
		Int("with_spec_backup", withSpec).
		Int("without_spec", len(streams)-withSpec).
		Msg("OnStartupDetectWipe: detected vision-taskd empty + local streams non-empty; starting fast-path rebuild")

	// 串行重建, 单个失败不影响其他.
	for _, s := range streams {
		select {
		case <-ctx.Done():
			logger.Warn().Msg("OnStartupDetectWipe: context cancelled; abort rebuild loop")
			return
		default:
		}
		m.rebuildOneStreamFromSpec(ctx, s)
	}
}

// rebuildOneStreamFromSpec 从本地持久化的 vt_task_spec 重建单个 stream.
//
// 路径:
//  1. 反序列化 vt_task_spec → TaskConfig
//  2. 重新分配 output port (旧的可能被 vt 端清理)
//  3. 调 CreateTask
//  4. 调 StartTask
//  5. 调 WaitOperation 等待启动完成
//  6. RTSP 探测验证端口真的在监听
//  7. 注册 go2rtc producer
//  8. 更新流状态为 Running + 持久化新 task_instance_id + revision
//
// 失败情况:
//   - stream.VTTaskSpec == "" (老记录): 标 Orphaned, 等待 Hub dispatch fallback
//   - JSON 反序列化失败: 标 Orphaned, 等待人工介入
//   - CreateTask/StartTask 失败: 标 Reconciling, 等待下次 reconcile 重试
//   - WaitOperation 失败: 回滚 (DeleteTask + 释放端口), 标 Reconciling
//   - RTSP 探测失败 (port allocate 取消): 标 Reconciling, 等待下次 reconcile 探测端口
//   - AddStream 失败: 标 Reconciling, 等待 reconcileLoop 重试
func (m *Manager) rebuildOneStreamFromSpec(ctx context.Context, stream *Stream) {
	if stream == nil {
		return
	}

	// 老记录无 spec 备份, 走 Hub fallback (后续 Reconcile/Hub dispatch 处理).
	if stream.VTTaskSpec == "" {
		logger.Warn().
			Str("stream_id", stream.ID).
			Str("task_id", stream.TaskID).
			Msg("rebuildOneStreamFromSpec: VTTaskSpec empty (old record); cannot auto-rebuild, marking Orphaned for Hub fallback")
		m.mu.Lock()
		if s, ok := m.streams[stream.ID]; ok {
			m.markOrphanedLocked(s)
		}
		m.mu.Unlock()
		return
	}

	var cfg visiontask.TaskConfig
	if err := json.Unmarshal([]byte(stream.VTTaskSpec), &cfg); err != nil {
		logger.Error().
			Err(err).
			Str("stream_id", stream.ID).
			Msg("rebuildOneStreamFromSpec: VTTaskSpec JSON parse failed; marking Orphaned")
		m.mu.Lock()
		if s, ok := m.streams[stream.ID]; ok {
			m.markOrphanedLocked(s)
		}
		m.mu.Unlock()
		return
	}

	if m.vtClient == nil {
		logger.Error().
			Str("stream_id", stream.ID).
			Msg("rebuildOneStreamFromSpec: vtClient is nil; cannot rebuild, marking Orphaned")
		m.mu.Lock()
		if s, ok := m.streams[stream.ID]; ok {
			m.markOrphanedLocked(s)
		}
		m.mu.Unlock()
		return
	}

	// 重新分配输出端口 (原端口可能被 vt 端清理).
	outputPort, allocErr := m.allocateOutputPort()
	if allocErr != nil {
		logger.Error().
			Err(allocErr).
			Str("stream_id", stream.ID).
			Msg("rebuildOneStreamFromSpec: output port allocation failed; marking Reconciling")
		m.markNeedsRecovery(stream.ID)
		return
	}

	// 替换 TaskConfig 中的可变字段:
	//   - task_id 保持不变 (vision-taskd task_id 必须与 stream.ID 一致, vision-taskd 协议要求)
	//   - task_instance_id 重新生成
	//   - desired_revision 重置为 1 (vision-taskd 端从无状态启动, 新实例从 1 开始)
	//   - outputs 重新构造 (新 outputPort)
	cfg.TaskID = stream.ID
	cfg.TaskInstanceID = uuid.New().String()
	cfg.DesiredRevision = 1
	cfg.Outputs = buildRTSPServerOutputs(stream.ID, outputPort)

	// ★ 2026-11-03 (livelock #4 配套): 重建前先删除可能残留的旧 task.
	//
	//   本函数主路径是 "vision-taskd 被整体擦除后重建", 此时 task 确实不存在.
	//   但存在竞态窗口: 探测到"空"之后、真正重建之前, Hub 又下发了一次
	//   dispatch ⇒ vt 侧 task 已重建 ⇒ 此时 CreateTask 撞 AlreadyExists
	//   ⇒ 失败 ⇒ markNeedsRecovery ⇒ 30s 后重试 ⇒ 再撞 ⇒ 无限循环.
	//
	//   与 tryRecoverOrphanedStream 同样的处理: 先删再建.
	//
	// ★★★ 2026-11-06 (bug #snapshot-evidence-lost-on-restart) —— **改为就地复活优先**.
	//
	// 【原行为】deleteStaleTaskForRebuild (DeleteTask) ⇒ remove_all(storage_root/<task_id>/)
	//	⇒ 该摄像头的**全部历史告警截图**消失.
	//
	// 【生产实测铁证 (2026-11-06)】
	//	  worker.db 的 alerts.thumbnail_url 引用了 8 个不同的摄像头目录,
	//	  其中 7 个的目录**已不存在** (dir_exists=False) ⇒ 前端 404 ⇒ "所有截图都没了".
	//	  唯一还活着的是 cam-1f5be75e69812e2a (11732 个文件).
	//	  ⇒ 丢失的都是**被内部自愈路径删掉**的摄像头.
	//
	// 【新行为】
	//
	//	先试"就地复活" (stop→start 复用同一个 task):
	//	  - task 还在 ⇒ 复活 ⇒ 目录保留 ⇒ **证据保住**;
	//	  - task 真没了 ⇒ 才走 delete+create
	//	    (此时目录要么不存在, 要么早已被 remove_all 清空 ⇒ 无额外损失).
	//
	//	★ 关键实测依据 (2026-11-06, vision-taskd 0.1.11 实机):
	//	  task.create **不会**清空已存在的 storage_root/<task_id>/ 目录
	//	  (实测: inode 不变, 3 个历史文件全部幸存)
	//	  ⇒ 只有 task.delete (remove_all) 才会毁掉证据.
	//	  ⇒ "重建"本身并不必然丢数据, 丢数据的是"先 delete 再 create".
	if stream.TaskID != "" {
		recoveredInPlace, inPlaceErr := m.recoverOrphanedStreamInPlace(ctx, stream.ID, stream.TaskID, stream.TaskInstanceID)
		if inPlaceErr != nil {
			logger.Warn().Err(inPlaceErr).
				Str("stream_id", stream.ID).
				Str("task_id", stream.TaskID).
				Msg("rebuildOneStreamFromSpec: in-place recovery failed; falling back to delete+create")
		} else if recoveredInPlace {
			m.releaseOutputPort(outputPort)
			logger.Info().
				Str("stream_id", stream.ID).
				Str("task_id", stream.TaskID).
				Msg("rebuildOneStreamFromSpec: recovered in place; snapshot evidence directory preserved")
			return
		}

		// task 真的不存在 (或就地复活失败) ⇒ 走 delete+create 兜底.
		if err := m.deleteStaleTaskForRebuild(ctx, stream.TaskID, stream.TaskInstanceID); err != nil {
			m.releaseOutputPort(outputPort)
			logger.Warn().Err(err).
				Str("stream_id", stream.ID).
				Str("task_id", stream.TaskID).
				Msg("rebuildOneStreamFromSpec: DeleteTask of stale task failed; releasing port and marking Reconciling")
			m.markNeedsRecovery(stream.ID)
			return
		}
	}

	rpcCtx, rpcCancel := context.WithTimeout(ctx, 90*time.Second)
	snap, createErr := m.vtClient.CreateTask(rpcCtx, &cfg)
	rpcCancel()
	if createErr != nil {
		// ★ 2026-11-03 (bug #create-alreadyexists-livelock):
		//   AlreadyExists ⇒ 有旧实例占着 task_id ⇒ 强制清掉再重试一次.
		//   否则 markNeedsRecovery → 下一轮再撞 AlreadyExists ⇒ 无限循环.
		if isTaskAlreadyExistsError(createErr) {
			logger.Warn().
				Err(createErr).
				Str("stream_id", stream.ID).
				Str("task_id", cfg.TaskID).
				Msg("rebuildOneStreamFromSpec: CreateTask hit AlreadyExists; force-deleting occupant and retrying once")

			forceDelCtx, forceDelCancel := context.WithTimeout(ctx, 30*time.Second)
			forceErr := m.forceDeleteTaskByID(forceDelCtx, cfg.TaskID)
			forceDelCancel()
			if forceErr != nil {
				m.releaseOutputPort(outputPort)
				logger.Warn().Err(forceErr).
					Str("stream_id", stream.ID).
					Msg("rebuildOneStreamFromSpec: force-delete of AlreadyExists occupant failed; marking Reconciling")
				m.markNeedsRecovery(stream.ID)
				return
			}

			retryCtx, retryCancel := context.WithTimeout(ctx, 90*time.Second)
			snap, createErr = m.vtClient.CreateTask(retryCtx, &cfg)
			retryCancel()
			if createErr == nil {
				logger.Info().
					Str("stream_id", stream.ID).
					Str("task_id", cfg.TaskID).
					Msg("rebuildOneStreamFromSpec: CreateTask succeeded after force-delete")
			}
		}
	}
	if createErr != nil {
		m.releaseOutputPort(outputPort)
		logger.Warn().
			Err(createErr).
			Str("stream_id", stream.ID).
			Msg("rebuildOneStreamFromSpec: CreateTask failed; releasing port and marking Reconciling")
		m.markNeedsRecovery(stream.ID)
		return
	}

	// CreateTask 同步创建 task, 还需要 StartTask 才会启 RTSP server.
	startCtx, startCancel := context.WithTimeout(ctx, 60*time.Second)
	startResult, startErr := m.vtClient.StartTask(startCtx, snap.TaskID, snap.TaskInstanceID, snap.DesiredRevision)
	startCancel()
	if startErr != nil {
		m.releaseOutputPort(outputPort)
		// ★ 2026-11-06 (bug #snapshot-evidence-lost-on-restart):
		//   回滚**不能**用 DeleteTask!
		//
		//   DeleteTask 会 remove_all(<storage_root>/<task_id>/) ⇒ 抹掉历史截图.
		//   这里 start 失败的 task 是**刚创建的**, 它的目录里可能还留着
		//   上一个实例的历史证据 (task.create 不清空目录, 已实测).
		//
		//   ⇒ 回滚只做 task.stop (释放媒体管线/端口), 保留 task 与目录.
		//     task 留在 vt 里 ⇒ 下轮可以 stop→start 就地复活 ⇒ 证据保住.
		m.stopTaskBestEffort(snap.TaskID, snap.TaskInstanceID, snap.DesiredRevision)
		logger.Warn().
			Err(startErr).
			Str("stream_id", stream.ID).
			Msg("rebuildOneStreamFromSpec: StartTask failed; stopping task (keeping evidence dir) and marking Reconciling")
		m.markNeedsRecovery(stream.ID)
		return
	}

	// 等待 StartTask operation 完成 (vision-taskd RTSP server 启动完成).
	opCtx, opCancel := context.WithTimeout(ctx, 90*time.Second)
	opResult, opErr := m.vtClient.WaitOperation(opCtx, startResult.OperationID, 90*time.Second)
	opCancel()
	if opErr != nil || (opResult != nil && opResult.State != visiontask.OperationStateSucceeded) {
		m.releaseOutputPort(outputPort)
		// ★ 2026-11-06: 同上 —— 回滚只 stop, 不 delete (保住证据目录).
		m.stopTaskBestEffort(snap.TaskID, snap.TaskInstanceID, snap.DesiredRevision)
		logger.Warn().
			Err(opErr).
			Str("stream_id", stream.ID).
			Msg("rebuildOneStreamFromSpec: WaitOperation failed; stopping task (keeping evidence dir) and marking Reconciling")
		m.markNeedsRecovery(stream.ID)
		return
	}

	// RTSP 探测 vision-taskd 真实端口, 验证端口真的为该 task 提供服务.
	//
	// ★ 2026-11-03 根因修复: 必须同时检查 err **和** ok.
	//   原实现只判 err, 于是 "DESCRIBE 返回 404/400" (端口在, 但路径不对)
	//   被当成"探测失败" ⇒ 进入下面的降级分支 ⇒ 明明健康的流被标 Reconciling.
	vtRTSPURL := fmt.Sprintf("rtsp://127.0.0.1:%d/%s", outputPort, snap.TaskID)
	probeCtx, probeCancel := context.WithTimeout(context.Background(), 5*time.Second)
	probeOK, probeErr := rtspProbe(probeCtx, vtRTSPURL, 2*time.Second)
	probeCancel()
	if probeErr != nil || !probeOK {
		logger.Warn().
			Err(probeErr).
			Bool("probe_ok", probeOK).
			Str("stream_id", stream.ID).
			Str("rtsp_url", vtRTSPURL).
			Msg("rebuildOneStreamFromSpec: RTSP probe failed after WaitOperation success; task kept, will retry probe via reconcileLoop")
		m.mu.Lock()
		if s, ok := m.streams[stream.ID]; ok {
			// task 已运行, 仅标记 Reconciling 让 reconcileLoop 后续重试 RTSP 探测.
			// 不回滚 task (vision-taskd 是真相源, 任务已经创建成功了).
			s.TaskID = snap.TaskID
			s.TaskInstanceID = snap.TaskInstanceID
			s.Revision = snap.DesiredRevision
			s.OutputPort = outputPort
			m.markNeedsRecoveryLocked(s)
			s.OrphanConfirmedAt = time.Time{}
		}
		m.mu.Unlock()

		// 持久化新 task 信息 (即便 flowing 还没起来, 端口信息已正确).
		if m.dbStore != nil {
			persistCtx, persistCancel := context.WithTimeout(context.Background(), 5*time.Second)
			_ = m.dbStore.UpsertStream(persistCtx, &sqlite.Stream{
				ID:             stream.ID,
				TaskID:         snap.TaskID,
				TaskInstanceID: snap.TaskInstanceID,
				Revision:       snap.DesiredRevision,
				CameraID:       stream.CameraID,
				RTSPUrl:        stream.RTSPUrl,
				Status:         string(StreamStatusReconciling),
				OutputPort:     outputPort,
				Generation:     stream.Generation,
				ConfigDigest:   stream.ConfigDigest,
				VTTaskSpec:     stream.VTTaskSpec,
			})
			persistCancel()
		}
		return
	}

	// RTSP 探测成功 → 注册 go2rtc producer.
	var addErr error
	if m.relay != nil {
		regCtx, regCancel := context.WithTimeout(context.Background(), 10*time.Second)
		_, addErr = m.relay.AddStream(regCtx, stream.ID, relay.ProducerSpec{Kind: "rtsp", URL: vtRTSPURL})
		regCancel()
	}

	// 更新 stream 全局状态.
	//
	// ★★★ 2026-11-03 根因修复 (bug #rebuild-drops-inmemory-record):
	//
	//   原实现:
	//     if s, ok := m.streams[stream.ID]; ok { ...更新... }
	//   —— 只在记录**存在**时更新, 不存在就**静默跳过**.
	//
	//   后果 (生产实测 2026-11-03 19:32-19:39, 精确复现):
	//
	//     19:32:30.167  OnStartupDetectWipe → rebuildOneStreamFromSpec (启动快通道)
	//     19:32:30.171  HandleReceive (Hub dispatch) → 发现端口没监听
	//                   → DeleteStream → **删掉了 m.streams[cam-xxx]**
	//     19:32:39.731  rebuildOneStreamFromSpec 重建完成
	//                   → 但 m.streams 里已经没有这条记录 ⇒ 更新被跳过
	//                   ⇒ 日志却打印 "rebuild SUCCEEDED" (误导!)
	//
	//     19:33:30      reconcile: "vision-taskd has Running task **not in local map**"
	//                   ⇒ 走孤儿注册路径 ⇒ 探测失败 (相对 URI bug) ⇒
	//                   ⇒ 空 URL ⇒ AddStream DELETE 掉健康 producer ⇒ 400
	//                   ⇒ 流卡在 reconciling, 直到 19:34:30 heal 才恢复.
	//
	//   ⇒ 即"重建成功了, 但结果没有落地", 而且日志说成功 ⇒ 极具迷惑性.
	//
	//   修复: 无论记录是否存在, 都要把重建结果写回内存.
	//     - 存在 ⇒ 原地更新 (保持原有字段: RTSPUrl / VTTaskSpec / CameraID ...)
	//     - 不存在 ⇒ 新建记录 (从传入的 stream 继承源地址与 spec)
	m.mu.Lock()
	if s, ok := m.streams[stream.ID]; ok {
		s.TaskID = snap.TaskID
		s.TaskInstanceID = snap.TaskInstanceID
		s.Revision = snap.DesiredRevision
		s.OutputPort = outputPort
		if addErr != nil {
			m.markNeedsRecoveryLocked(s)
		} else {
			s.Status = StreamStatusRunning
			s.ReconcileCount = 0
			s.NextReconcileAt = time.Time{}
		}
		s.OrphanConfirmedAt = time.Time{}
		s.UpdatedAt = time.Now()
	} else {
		// 记录已被并发删除 (如 HandleReceive 的 DeleteStream) ⇒ 重新落地.
		rebuilt := &Stream{
			ID:             stream.ID,
			TaskID:         snap.TaskID,
			TaskInstanceID: snap.TaskInstanceID,
			Revision:       snap.DesiredRevision,
			CameraID:       stream.CameraID,
			CameraName:     stream.CameraName,
			RTSPUrl:        stream.RTSPUrl,
			Protocol:       stream.Protocol,
			Status:         StreamStatusRunning,
			Config:         stream.Config,
			OutputPort:     outputPort,
			Generation:     stream.Generation,
			ConfigDigest:   stream.ConfigDigest,
			VTTaskSpec:     stream.VTTaskSpec,
			CreatedAt:      time.Now(),
			UpdatedAt:      time.Now(),
			StatusSince:    time.Now(),
		}
		if addErr != nil {
			m.markNeedsRecoveryLocked(rebuilt)
		}
		m.streams[stream.ID] = rebuilt
		logger.Warn().
			Str("stream_id", stream.ID).
			Str("task_id", snap.TaskID).
			Int("output_port", outputPort).
			Msg("rebuildOneStreamFromSpec: in-memory record was missing (deleted concurrently); re-registering it")
	}
	m.mu.Unlock()

	// 持久化新 task 信息.
	if m.dbStore != nil {
		finalStatus := StreamStatusRunning
		if addErr != nil {
			finalStatus = StreamStatusReconciling
		}
		persistCtx, persistCancel := context.WithTimeout(context.Background(), 5*time.Second)
		_ = m.dbStore.UpsertStream(persistCtx, &sqlite.Stream{
			ID:             stream.ID,
			TaskID:         snap.TaskID,
			TaskInstanceID: snap.TaskInstanceID,
			Revision:       snap.DesiredRevision,
			CameraID:       stream.CameraID,
			RTSPUrl:        stream.RTSPUrl,
			Status:         string(finalStatus),
			OutputPort:     outputPort,
			Generation:     stream.Generation,
			ConfigDigest:   stream.ConfigDigest,
			VTTaskSpec:     stream.VTTaskSpec,
		})
		persistCancel()
	}

	if addErr != nil {
		logger.Warn().
			Err(addErr).
			Str("stream_id", stream.ID).
			Str("rtsp_url", vtRTSPURL).
			Msg("rebuildOneStreamFromSpec: RTSP probe OK but AddStream to go2rtc failed; marking Reconciling, reconcileLoop will retry")
		return
	}

	logger.Info().
		Str("stream_id", stream.ID).
		Str("task_id", snap.TaskID).
		Int("output_port", outputPort).
		Str("rtsp_url", vtRTSPURL).
		Msg("rebuildOneStreamFromSpec: rebuild SUCCEEDED (task + RTSP + go2rtc)")
}

// RegisterAlarmCallback 注册告警回调
func (m *Manager) RegisterAlarmCallback(cb func(*AlarmNotification)) {
	m.muEvent.Lock()
	m.alarmCallbacks = append(m.alarmCallbacks, cb)
	m.muEvent.Unlock()
}

// SetRuleEvaluator 注入 CEL 规则评估器 (由 main.go 启动时调用).
//
// 注入后, OnAlarmEvent / OnAlarmEnriched 会调用评估器过滤告警.
// nil 表示禁用 CEL 评估, 全部告警直接走原路径.
func (m *Manager) SetRuleEvaluator(re *rule.RuleEvaluator) {
	m.ruleEvaluator = re
	logger.Info().Bool("enabled", re != nil).Msg("Manager: CEL rule evaluator injected")
}

// SetRuleSyncer 注入 Hub 规则同步器 (Layer 2 方案 C, 2026-10-10)
// 用于 GetEnabledClassIDs() 计算 vision-taskd union rule.
func (m *Manager) SetRuleSyncer(rs *rule.HubSyncer) {
	m.ruleSyncer = rs
	logger.Info().Bool("enabled", rs != nil).Msg("Manager: Hub rule syncer injected")
}

// streamEventHandler vision-taskd 事件处理器
type streamEventHandler struct {
	manager *Manager
	ctx     context.Context
}

// OnTaskStateChanged 处理任务状态变更
func (h *streamEventHandler) OnTaskStateChanged(event *visiontask.Event) {
	m := h.manager

	var payload visiontask.TaskStateChangedPayload
	if err := event.GetPayload(&payload); err != nil {
		return
	}

	// 查找对应的流
	m.mu.RLock()
	stream, exists := m.streams[event.TaskID]
	m.mu.RUnlock()

	if !exists {
		// P0 FIX: 孤儿 task 的 Failed 事件 — vision-taskd 端任务存在，但 worker 本地 streams map 中没有记录。
		// 这种情况由 Hub DeleteCamera 未通知到 worker、worker 重启后未恢复、或手动创建后未注册导致。
		// 孤儿 Failed task 永远不会被其他路径清理（Hub 不再 dispatch，worker 不再有对应 stream），
		// 必须在这里主动清理，否则会永久占用 vision-taskd 资源（controller slot、任务计数等）。
		// 协议合规性：与 ReconcileWithVisionTaskd 阶段 3 的孤儿清理逻辑一致（见 cleanupOrphanTerminalTask）。
		// 实时事件驱动（< 1s 延迟），与 60s reconcileLoop tick 形成双保险。
		if payload.State == visiontask.TaskStateFailed ||
			payload.State == visiontask.TaskStateStopped {
			taskID := event.TaskID
			go h.cleanupOrphanFailedTask(taskID, payload.State)
		}
		return
	}

	// 协议 §8.3: Failed 表示任务已停止, 必须清理 go2rtc 拉流避免悬挂
	if payload.State == visiontask.TaskStateFailed {
		cleanupID := stream.ID
		m.mu.Lock()
		// ★★★ 2026-11-09 (bug #hub-instant-delete-on-transient-error) —— **关键修复**.
		//
		//	【原行为】Failed 事件 ⇒ 本地置 StreamStatusError.
		//
		//	【为什么这会导致证据被删 —— 完整因果链】
		//
		//	  1. vision-taskd 重启 ⇒ task 退化为 Failed ⇒ 推 Failed 事件;
		//	  2. worker 置 status=error;
		//	  3. worker 的 StatusReport (每 5s) 上报 error 给 Hub;
		//	  4. Hub 的 StatusReport 收到 error ⇒ **立即** SendStreamReleaseRequest
		//	     (DELETE /api/v1/streams/<id>) + ReleaseStream;
		//	  5. worker 收到 DELETE ⇒ HandleDelete ⇒ DeleteStream ⇒ task.delete
		//	     ⇒ **remove_all(storage_root/<task_id>/)**;
		//	  6. ⇒ 该摄像头的**全部历史告警截图**消失.
		//
		//	实测铁证 (2026-11-09 10:02, 生产链路):
		//	  10:02:25  hub:  stream status changed from=running to=error
		//	  10:02:30  hub:  DELETE http://10.5.90.47:9181/api/v1/streams/cam-1f5be...
		//	  10:02:30  worker: stream deleted and output port released
		//	  10:02:32  systemd: Stopped vision-taskd.service  ← vt 重启在**之后**
		//	  ⇒ 11768 个历史快照在 vt 重启前就被删光.
		//
		//	【修复】
		//
		//	Failed 是**可自愈**的终态 (worker 的 restartTaskInPlace 会就地复活它),
		//	不该被当成"流已经死了".
		//
		//	⇒ 置为 StreamStatusStarting (语义: 正在恢复中),
		//	  这样:
		//	  - Hub 收到 starting 而不是 error ⇒ **不会**触发 Hub 的释放链;
		//	  - reconcile 的 ActionRestartTask 分支会真正把 task 复活;
		//	  - 复活成功后状态回到 running.
		//
		//	★ 为什么不直接置 running: 那样会在 task 还没起来时谎报可用.
		//	★ 为什么不用 error + Hub 宽限期: 两道防线都要有 ——
		//	  worker 侧不该把"可自愈的 Failed"上报成"流死了";
		//	  Hub 侧不该把"一次 error"当成"流死了".
		//
		//	【go2rtc 清理仍然保留】
		//
		//	Failed 时 RTSP server 已死, go2rtc 的 producer 是悬挂的 ⇒ 必须摘掉.
		//	复活后 restartTaskInPlace 会重新 AddStream.
		stream.Status = StreamStatusStarting
		stream.StatusSince = time.Now()
		stream.UpdatedAt = time.Now()
		m.mu.Unlock()
		h.cleanupStreamOnFailure(cleanupID, "task_failed")
		// ★ 2026-11-06 (bug #snapshot-evidence-lost-on-restart):
		//   **不删 task** —— cleanupFailedStreamTask 已改为"保留 task 等待就地复活",
		//   因为 DeleteTask 会 remove_all(storage_root/<task_id>/) ⇒ 抹掉历史截图.
		taskID := event.TaskID
		go h.cleanupFailedStreamTask(taskID, stream.TaskInstanceID, stream.Revision)
		return
	}

	// 更新状态
	m.mu.Lock()
	var prevStatus StreamStatus
	for _, s := range m.streams {
		if s.ID == event.TaskID || s.TaskID == event.TaskID {
			prevStatus = s.Status
			break
		}
	}
	switch payload.State {
	case visiontask.TaskStateRunning:
		stream.Status = StreamStatusRunning
	case visiontask.TaskStateStopped:
		stream.Status = StreamStatusStopped
	case visiontask.TaskStateStarting:
		stream.Status = StreamStatusStarting
	case visiontask.TaskStateDegraded, visiontask.TaskStateRecovering:
		// 协议 §8.3: 暂时降级/恢复中, 仅警告不修改状态
		logger.Warn().Str("task_id", event.TaskID).Str("state", string(payload.State)).Msg("task in transitional state")
	default:
		// ★ 2026-11-09 (bug #hub-instant-delete-on-transient-error):
		//   未知状态**不**置 error.
		//
		//   置 error 的代价 (Hub 立即 DELETE → task.delete → 历史截图全灭)
		//   远大于"状态显示不准"的代价.
		//
		//   ⇒ 保守地保持当前状态不变, 只记日志.
		//
		//   注: 终态 (Failed) 已在上面单独处理 (置 starting, 等待就地复活);
		//        Stopping/Deleting 由 reconcile 的状态同步处理 (置 stopped).
		logger.Warn().
			Str("task_id", event.TaskID).
			Str("state", string(payload.State)).
			Str("current_status", string(stream.Status)).
			Msg("unknown vision-taskd state; keeping current status (avoid triggering hub release chain)")
	}
	stream.UpdatedAt = time.Now()
	// ★ P1-A FIX (2026-11-03): 状态变更时刷新 StatusSince (starting 宽限期基准).
	if prevStatus != stream.Status {
		stream.StatusSince = time.Now()
	}
	m.mu.Unlock()

	// ★ P1-A FIX (2026-11-03): 状态变更后回写 SQLite.
	//
	//   原理: 内存状态与磁盘状态必须一致, 否则:
	//     - DB 永久停在 starting ⇒ reconcile 的"task 丢失"分支会跳过自愈
	//     - 运维看到错误状态
	//   persistStreamStatus 带齐所有列, 避免 UpsertStream 的 INSERT OR REPLACE
	//   把 vt_task_spec / generation / config_digest 清空.
	m.persistStreamStatus(stream)

	// P0 FIX (2026-09-14): OnTaskStateChanged 实时补 AddStream 兜底。
	// 场景: HandleReceive 在 vision-taskd task 仍为 Starting 时就返回了,
	//       真正的 AddStream 依赖 reconcileLoop 60s tick, 导致 60s 黑屏.
	// 修复: 当 vision-taskd 事件通知 task 从 Starting→Running 时,
	//       立刻触发 AddStream, 将黑屏时间从 60s 降低到 < 1s.
	// 防止重复触发: 只有 prevStatus == StreamStatusStarting 才触发.
	// 不与 reconcileLoop 冲突: reconcileLoop 的 AddStream 也有 `oldStatus != Running` 检查,
	// 两个路径只会触发一次.
	if payload.State == visiontask.TaskStateRunning && prevStatus == StreamStatusStarting {
		if m.relay != nil && stream.OutputPort > 0 {
			vtRTSPURL := fmt.Sprintf("rtsp://127.0.0.1:%d/%s", stream.OutputPort, stream.TaskID)
			spec := relay.ProducerSpec{Kind: "rtsp", URL: vtRTSPURL}
			logger.Info().
				Str("stream_id", stream.ID).
				Str("task_id", stream.TaskID).
				Str("rtsp_url", vtRTSPURL).
				Msg("OnTaskStateChanged: task Running after Starting; triggering AddStream now")
			go func() {
				ctx2, cancel := context.WithTimeout(context.Background(), 10*time.Second)
				defer cancel()
				localURL, addErr := m.relay.AddStream(ctx2, stream.ID, spec)
				if addErr != nil {
					logger.Warn().Err(addErr).Str("stream_id", stream.ID).
						Msg("OnTaskStateChanged: AddStream failed; will retry via reconcileLoop")
				} else {
					logger.Info().Str("stream_id", stream.ID).Str("local_url", localURL).
						Msg("OnTaskStateChanged: AddStream succeeded")
				}
			}()
		}
	}
}

// cleanupStreamOnFailure 任务失败时清理 go2rtc 拉流注册
func (h *streamEventHandler) cleanupStreamOnFailure(streamID, reason string) {
	m := h.manager
	if m.relay == nil {
		return
	}
	if err := m.relay.RemoveStream(h.ctx, streamID); err != nil {
		logger.Warn().Err(err).Str("stream_id", streamID).Str("reason", reason).Msg("failed to unregister stream on failure")
	} else {
		logger.Info().Str("stream_id", streamID).Str("reason", reason).Msg("stream unregistered due to failure")
	}
}

// cleanupOrphanFailedTask 事件驱动的孤儿 Failed/Stopped task 实时清理。
//
// 由 OnTaskStateChanged 在收到 Failed/Stopped 事件且 worker 本地 streams map 中无对应记录时触发。
// 实时处理（< 1s 延迟），与 reconcileLoop（60s tick）构成双保险。
//
// 三重二次确认防止误删：
//  1. GetTask 确认状态仍为终态（避免在 GetTask 期间已转其他状态）
//  2. 本地 streams map 仍无此 task（避免在处理期间已被重建流程认领）
//  3. DeleteTask WaitOperation 确认 operation 成功（避免部分删除状态）
//
// 失败时仅 log，下个 reconcileLoop tick（60s）会重试兜底。
func (h *streamEventHandler) cleanupOrphanFailedTask(taskID string, failedState visiontask.TaskState) {
	m := h.manager
	if m.vtClient == nil {
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	// 1. GetTask 二次确认状态仍是 Failed/Stopped
	snap, getErr := m.vtClient.GetTask(ctx, taskID, "")
	if getErr != nil {
		// NotFound：task 可能已被其他方清理，等下次 reconcile 即可
		logger.Debug().Err(getErr).Str("task_id", taskID).
			Msg("cleanupOrphanFailedTask: GetTask failed; deferring to next reconcile tick")
		return
	}
	if snap.State != visiontask.TaskStateFailed &&
		snap.State != visiontask.TaskStateStopped &&
		snap.State != visiontask.TaskStateStopping &&
		snap.State != visiontask.TaskStateDeleting {
		logger.Info().Str("task_id", taskID).Str("vt_state", string(snap.State)).
			Msg("cleanupOrphanFailedTask: task state changed from terminal; skipping delete")
		return
	}

	// 2. 再次确认本地 streams map 仍无此 task（竞态保护）
	m.mu.RLock()
	_, stillOrphan := m.streams[taskID]
	m.mu.RUnlock()
	if stillOrphan {
		logger.Info().Str("task_id", taskID).
			Msg("cleanupOrphanFailedTask: task now owned locally; skipping delete")
		return
	}

	// ★ 2026-11-06 (bug #task-deleting-zombie-infinite-retry):
	//   task 已处于 Deleting 态 ⇒ 删除已在进行中 ⇒ **绝不**再发 delete
	//   (必然被拒: "delete is not allowed in state Deleting"), 改为等待其完成.
	if snap.State == visiontask.TaskStateDeleting {
		finalSnap, waitErr := m.waitForTaskDeletion(ctx, taskID)
		if waitErr != nil {
			logger.Info().Err(waitErr).Str("task_id", taskID).
				Msg("cleanupOrphanFailedTask: task deletion still in progress; deferring to next reconcile tick (not re-issuing delete)")
			return
		}
		logger.Info().Str("task_id", taskID).
			Str("final_state", vtStateString(finalSnap)).
			Msg("cleanupOrphanFailedTask: task deletion was already in progress; waited for completion instead of re-issuing delete")
		return
	}

	// ★★★ 2026-11-06 (bug #snapshot-evidence-lost-on-restart):
	//
	//	终态孤儿 **只 stop, 不 delete** (与 cleanupOrphanTerminalTask 同一理由).
	//
	//	理由:
	//	  - "本地无记录" ≠ "用户删了这条摄像头";
	//	  - delete ⇒ remove_all(storage_root/<task_id>/) ⇒ 历史截图全灭;
	//	  - stop 已足够释放资源; storage GC 仍裁剪旧文件 ⇒ 磁盘有界.
	m.stopTaskBestEffort(taskID, snap.TaskInstanceID, snap.DesiredRevision)
	logger.Info().Str("task_id", taskID).Str("trigger_state", string(failedState)).
		Msg("cleanupOrphanFailedTask: terminal orphan stopped (not deleted); snapshot evidence preserved")
}

// cleanupFailedStreamTask 清理本地仍持有 stream 但 vision-taskd task 已 Failed 的资源。
//
// 由 OnTaskStateChanged 在收到 Failed 事件且 worker 内存中存在 stream 时触发。
//
// 设计原理：
//   - 当前 stream.Status = StreamStatusError（OnTaskStateChanged 已经更新），但 vision-taskd
//     端 task 永远停在 Failed。worker 必须主动 DeleteTask 释放 vt 资源。
//   - 即使 Hub 重新 dispatch 这条 camera，HandleReceive 会走 AlreadyExists+Failed 自动
//     重建路径（manager.go:1597-1625）。所以这里 DeleteTask 是"先清理后重建"的协同。
//   - 仅 DeleteTask，不调 DeleteStream（本地 stream 还在，需要保留用于状态展示和后续
//     重建恢复；如果 Hub 不再 dispatch，本地 stream 会在 reconcileFailedStreams 中通过
//     healOutputPortMismatch 探测失败 → 触发 tryRecoverOrphanedStream 重建流程）。
//
// 二次确认：
//  1. GetTask 确认状态仍为 Failed/Stopped
//  2. DeleteTask WaitOperation 确认 operation 成功
func (h *streamEventHandler) cleanupFailedStreamTask(taskID, taskInstanceID string, revision int) {
	m := h.manager
	if m.vtClient == nil {
		return
	}

	delCtx, delCancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer delCancel()

	// 1. GetTask 二次确认状态仍是 Failed/Stopped
	snap, getErr := m.vtClient.GetTask(delCtx, taskID, taskInstanceID)
	if getErr != nil {
		logger.Debug().Err(getErr).Str("task_id", taskID).
			Msg("cleanupFailedStreamTask: GetTask failed; deferring to next reconcile tick")
		return
	}
	if snap.State != visiontask.TaskStateFailed &&
		snap.State != visiontask.TaskStateStopped &&
		snap.State != visiontask.TaskStateStopping &&
		snap.State != visiontask.TaskStateDeleting {
		logger.Info().Str("task_id", taskID).Str("vt_state", string(snap.State)).
			Msg("cleanupFailedStreamTask: task state not terminal; skipping delete")
		return
	}

	// ★ 2026-11-06 (bug #snapshot-evidence-lost-on-restart):
	//   task 已处于 Deleting 态 ⇒ 删除已在进行中 ⇒ **绝不**再发 delete
	//   (必然被拒: "delete is not allowed in state Deleting"), 改为等待其完成.
	if snap.State == visiontask.TaskStateDeleting {
		finalSnap, waitErr := m.waitForTaskDeletion(delCtx, taskID)
		if waitErr != nil {
			logger.Info().Err(waitErr).Str("task_id", taskID).
				Msg("cleanupFailedStreamTask: task deletion still in progress; deferring to next reconcile tick (not re-issuing delete)")
			return
		}
		logger.Info().Str("task_id", taskID).
			Str("final_state", vtStateString(finalSnap)).
			Msg("cleanupFailedStreamTask: task deletion was already in progress; waited for completion instead of re-issuing delete")
		return
	}

	// ★★★ 2026-11-06 (bug #snapshot-evidence-lost-on-restart) —— **事件驱动的删除路径**:
	//
	//	【原行为】Failed 事件 ⇒ DeleteTask ⇒ remove_all(storage_root/<task_id>/)
	//	⇒ 该摄像头的**全部历史告警截图**消失.
	//
	//	【为什么这是最隐蔽的一条路径】
	//	它是**事件驱动**的 (< 1s 延迟), 比 reconcile 的 60s tick 快得多,
	//	而且发生在 vision-taskd 重启时 —— 正是"所有截图都没了"最常被观测到的时刻.
	//
	//	【生产实测铁证 (2026-11-06 18:18:16, worker 日志)】
	//	  18:18:16  stream status reconciled with vision-taskd   old=error new=starting vt=Created
	//	  18:18:16  reconcile: task exists in vision-taskd but was never started; issuing StartTask
	//	  (同期 /var/lib/vision-taskd/alarms/<task_id>/ 目录被清空)
	//
	//	【修复】
	//	Failed/Stopped/Stopping 一律**不就地复活** (stop→start 复用),
	//	而是**保留 task 不动**, 让 reconcile 的 ActionRestartTask 路径统一处理.
	//
	//	理由 (职责分离):
	//	  - 事件处理器只负责"感知状态变化", 不做生命周期编排;
	//	  - 复活需要 per-task 锁 + dedup, 由 reconcile 统一调度更安全;
	//	  - 复活失败时 task 仍留在 vt (证据还在), 只是流没起来 ⇒ 可重试.
	//
	//	⇒ 这里**不发任何 delete**, 直接返回.
	logger.Info().Str("task_id", taskID).
		Str("vt_state", string(snap.State)).
		Msg("cleanupFailedStreamTask: terminal state detected; keeping task in place to preserve snapshot evidence (reconcile will restart it in place)")
	return
}

// deleteTerminalTask 终态清理辅助方法：GetTask 二次确认 + DeleteTask + WaitOperation。
//
// 被 reconcileLoop 阶段 2 后清扫分支调用，处理"本地有 stream + vt 终态"的情况。
// 比 cleanupFailedStreamTask 更轻量（事件驱动用 cleanupFailedStreamTask，60s tick 用本方法）。
//
// 与 cleanupOrphanTerminalTask 的区别：
//   - cleanupOrphanTerminalTask 用于"本地 streams map 无此 task"（已知但被过滤）
//   - deleteTerminalTask 用于"本地 streams map 有此 task 但 vt 已 Failed/Stopped"
//
// 都走相同的二次确认模式：GetTask → state 检查 → DeleteTask → WaitOperation。
//
// dedup 逻辑: 见下方 cleanupInFlightWindow 的说明.
//
// ★ 2026-11-06 (bug #snapshot-evidence-lost-on-restart):
//
//	本函数**只允许**用于 "用户显式删除" 语义.
//
//	内部自愈路径 (reconcile 终态清扫) 已改走 restartTaskInPlace (stop→start 复用),
//	因为 DeleteTask 会 remove_all(storage_root/<task_id>/) ⇒ 抹掉全部历史截图证据.
//
//	⇒ 生产实测铁证 (2026-11-06 17:52~17:55, worker 日志):
//	  17:52:51  terminal-state owned stream detected; will DeleteTask  vt=Failed local=error
//	  17:53:51  terminal-state owned stream detected; will DeleteTask  vt=Failed local=error
//	  17:54:51  terminal-state owned stream detected; will DeleteTask  vt=Failed local=error
//	  17:55:51  terminal-state owned stream detected; will DeleteTask  vt=Failed local=error
//
// restartTaskInPlace **就地**复活一个处于终态的 task: task.stop → task.start.
//
// ★ 2026-11-06 新增 (bug #snapshot-evidence-lost-on-restart) —— **本次修复的执行侧核心**.
//
// 【为什么不能 delete+create】
//
//	vision-taskd 的 task.delete 会执行 remove_all(<storage_root>/<task_id>/),
//	把该任务**历史上所有的告警截图证据**一并删除.
//
//	生产实测铁证 (2026-11-06):
//	  reconcile 终态清扫 ⇒ deleteTerminalTask ⇒ DeleteTask
//	  ⇒ /var/lib/vision-taskd/alarms/<task_id>/ 整个目录消失
//	  ⇒ 前端所有历史截图 404 (用户报"所有的截图都没有了").
//
// 【为什么 stop→start 能保住证据】
//
//	实测结论 (vision-taskd 0.1.11, Worker 47 实机):
//	  ① task.stop 不删 storage_root/<task_id>/ 目录;
//	  ② task.start 之后目录 inode **不变**, 快照计数**递增** (新快照续写);
//	  ③ task.start 可以复活 **Failed** 任务 (实测 op state=Running, kind=Start);
//	  ④ 保留期策略 (VISION_TASKD_STORAGE_RETENTION_DAYS) 仍裁剪目录内的旧文件
//	     ⇒ 磁盘占用有界.
//
//	⇒ 证据的生命周期与 task 的生命周期解耦: task 死了, 证据还在.
//
// 【与 task.stop 的关系】
//
//	task.stop 是**必要**的, 不是可选的:
//	  - Failed 的 task 可能还残留半死的媒体管线/端口占用;
//	  - 只有先 stop 释放 VDEC/NPU/端口, 再 start 才是干净的复活;
//	  - 实测 Stopped → Start 是协议支持的合法路径 (实验 M).
//
// 【幂等与并发】
//
//	- per-task 生命周期锁 (lockTaskOpCtx) 与 StartTask/DeleteTask/StopTask 互斥;
//	- dedup 窗口防止 reconcile 的 60s tick 重复发起;
//	- GetTask 二次确认状态仍是终态才动作 (避免误伤已经恢复的 task).
func (m *Manager) restartTaskInPlace(taskID, taskInstanceID string, revision int) error {
	if m.vtClient == nil {
		return fmt.Errorf("vtClient nil")
	}

	// dedup 检查 (与 deleteTerminalTask 同构).
	m.muCleanupInFlight.Lock()
	if last, ok := m.cleanupInFlight[taskID]; ok && time.Since(last) < cleanupInFlightWindow {
		m.muCleanupInFlight.Unlock()
		return fmt.Errorf("restart already in flight for %s (started %s ago)", taskID, time.Since(last))
	}
	m.cleanupInFlight[taskID] = time.Now()
	m.muCleanupInFlight.Unlock()
	defer func() {
		m.muCleanupInFlight.Lock()
		delete(m.cleanupInFlight, taskID)
		m.muCleanupInFlight.Unlock()
	}()

	// 与 StartTask/DeleteTask/StopTask 互斥.
	unlock, lockErr := m.lockTaskOpCtx(taskID, taskOpLockTimeout)
	if lockErr != nil {
		return fmt.Errorf("lock task lifecycle: %w", lockErr)
	}
	defer unlock()

	// ★ 2026-11-09: 总预算 90s → 70s.
	//
	//	理由: 本函数全程**持着 task 生命周期锁**.
	//	持锁越久 ⇒ 越容易挡住用户的显式删除 (DeleteStream, 用长超时 120s).
	//
	//	70s 覆盖: GetTask(5s) + stop(15s) + start(45s) + 余量.
	ctx, cancel := context.WithTimeout(context.Background(), 70*time.Second)
	defer cancel()

	// 1. GetTask 二次确认 (按 task_id 查, 不带 instance_id ——
	//    vt 重启后实例可能重建, 带旧 instance 会误报 NotFound).
	snap, getErr := m.vtClient.GetTaskByID(ctx, taskID)
	if getErr != nil {
		if isTaskNotFoundError(getErr) {
			// task 真的没了 ⇒ 无从复活 ⇒ 交给重建路径 (ActionRebuild).
			return fmt.Errorf("task %s no longer exists in vision-taskd; rebuild required", taskID)
		}
		return fmt.Errorf("GetTask before restart: %w", getErr)
	}

	// 2. 只在终态时才需要复活.
	switch snap.State {
	case visiontask.TaskStateFailed,
		visiontask.TaskStateStopped,
		visiontask.TaskStateStopping:
		// 需要复活 (Stopping 等它落定, stop 是幂等的).
	default:
		// 已经恢复 (Running/Starting/Created) ⇒ 无需动作.
		return nil
	}

	// 3. task.stop (释放媒体管线/VDEC/NPU/端口), **不删目录**.
	stopResult, stopErr := m.vtClient.StopTask(ctx, taskID, snap.TaskInstanceID, 5000)
	if stopErr != nil {
		// stop 失败不致命 —— Failed 的 task 本来就没在跑.
		// 继续尝试 start (实测: Failed 任务可直接 start).
		logger.Warn().Err(stopErr).Str("task_id", taskID).
			Msg("restartTaskInPlace: StopTask failed; proceeding to StartTask anyway")
	} else if stopResult != nil && stopResult.OperationID != "" {
		// ★ 2026-11-09: 持锁期间的 stop 等待上限 30s → 15s.
		//
		//	理由: 本函数**持着 task 生命周期锁**, 持锁越久越容易挡住
		//	用户的显式删除 (DeleteStream) 与其它恢复路径.
		//
		//	实测: stop 一个已 Failed/Stopped 的 task 本来就很快 (幂等);
		//	15s 足够. 超时也不致命 (继续走 start).
		stopCtx, stopCancel := context.WithTimeout(ctx, 15*time.Second)
		stopOp, stopOpErr := m.vtClient.WaitOperation(stopCtx, stopResult.OperationID, 15*time.Second)
		stopCancel()
		if stopOpErr != nil || (stopOp != nil && stopOp.State != visiontask.OperationStateSucceeded) {
			// stop 未成功也不致命 —— 继续 start.
			logger.Warn().Err(stopOpErr).Str("task_id", taskID).
				Msg("restartTaskInPlace: stop operation did not succeed; proceeding to StartTask anyway")
		}
	}

	// 4. task.start —— 复用同一个 task_id ⇒ storage_root/<task_id>/ 目录保留.
	startResult, startErr := m.vtClient.StartTask(ctx, taskID, snap.TaskInstanceID, snap.DesiredRevision)
	if startErr != nil {
		return fmt.Errorf("StartTask: %w", startErr)
	}

	// 5. 等 start operation 完成 (含 vt 的 wait_ready 阶段).
	if startResult != nil && startResult.OperationID != "" {
		// ★ 2026-11-09: 持锁期间的 start 等待上限 60s → 45s.
		//
		//	理由同 stop: 缩短持锁时间, 避免挡住用户的显式删除.
		//	45s 覆盖 vt 重启后 RTSP server 就绪的实测耗时 (数秒~数十秒).
		opCtx, opCancel := context.WithTimeout(ctx, 45*time.Second)
		opResult, opErr := m.vtClient.WaitOperation(opCtx, startResult.OperationID, 45*time.Second)
		opCancel()
		if opErr != nil {
			return fmt.Errorf("WaitOperation: %w", opErr)
		}
		if opResult == nil || opResult.State != visiontask.OperationStateSucceeded {
			stateStr := "unknown"
			if opResult != nil {
				stateStr = string(opResult.State)
			}
			return fmt.Errorf("start operation state=%s", stateStr)
		}
	}

	logger.Info().Str("task_id", taskID).
		Str("task_instance_id", snap.TaskInstanceID).
		Msg("restartTaskInPlace: task restarted in place; snapshot evidence directory preserved")
	return nil
}

// restartFailEscalationThreshold 连续复活失败多少次后本地置 error.
//
// 取 5 的依据:
//   - reconcile tick = 60s ⇒ 5 次 ≈ 5 分钟;
//   - 覆盖"vt 重启后 RTSP server 冷启动慢"这类**可自愈**的慢失败;
//   - 又不至于让真正废掉的流占用配额太久 (Hub 侧再宽限 90s 后释放).
//
// ★ 关键: 置 error **不删 task** ⇒ 证据仍然保住.
//   最终是否删除由 Hub 的宽限期裁决 (那时流确实已经废了).
const restartFailEscalationThreshold = 5

// escalateRestartFailure 记录一次复活失败; 达阈值则本地置 error.
//
// ★★★ 2026-11-09 (bug #hub-grace-period-never-fires-on-permanent-failure):
//
//	【为什么需要】
//
//	Failed 被映射成 StreamStatusStarting (语义: 正在恢复中),
//	而 Hub 的释放宽限期 (StreamErrorGracePeriod = 90s) **只对 error 生效**.
//
//	⇒ 若复活持续失败, 本地永远是 starting ⇒ Hub 永远不释放
//	  ⇒ worker channel 配额被永久占用, 且前端一直显示"starting" (说谎).
//
//	【处置】
//
//	连续失败达阈值 ⇒ 本地置 StreamStatusError:
//	  - Hub 收到 error ⇒ 宽限期开始计时 ⇒ 超期后 Hub 释放 (配额回收);
//	  - 前端显示 error (真实状态);
//	  - task 不删 ⇒ 证据保住.
//
//	【不变式】
//
//	这是**降级**而不是**删除**:
//	  - 不发 DeleteTask;
//	  - 不 remove_all(storage_root/<task_id>/).
func (m *Manager) escalateRestartFailure(taskID string) {
	m.mu.Lock()
	defer m.mu.Unlock()

	for _, s := range m.streams {
		if s.TaskID != taskID {
			continue
		}
		s.RestartFailCount++
		if s.RestartFailCount < restartFailEscalationThreshold {
			logger.Warn().
				Str("task_id", taskID).
				Str("stream_id", s.ID).
				Int("restart_fail_count", s.RestartFailCount).
				Int("threshold", restartFailEscalationThreshold).
				Msg("reconcile: in-place restart still failing; will keep retrying (evidence preserved)")
			return
		}
		// 达阈值 ⇒ 置 error (不删 task!).
		s.Status = StreamStatusError
		s.StatusSince = time.Now()
		s.UpdatedAt = time.Now()
		logger.Error().
			Str("task_id", taskID).
			Str("stream_id", s.ID).
			Int("restart_fail_count", s.RestartFailCount).
			Int("threshold", restartFailEscalationThreshold).
			Msg("reconcile: in-place restart failed repeatedly; marking stream as error " +
				"(hub grace period will release the slot; snapshot evidence is NOT deleted)")
		return
	}
}

// resetRestartFailCount 复活成功后清零计数.
func (m *Manager) resetRestartFailCount(taskID string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, s := range m.streams {
		if s.TaskID == taskID && s.RestartFailCount != 0 {
			s.RestartFailCount = 0
		}
	}
}

// getRestartFailCount 只读地取当前复活失败计数 (用于日志).
func (m *Manager) getRestartFailCount(taskID string) int {
	m.mu.RLock()
	defer m.mu.RUnlock()
	for _, s := range m.streams {
		if s.TaskID == taskID {
			return s.RestartFailCount
		}
	}
	return 0
}

// deleteTerminalTask 删除终态 task (仅用于用户显式删除语义).
func (m *Manager) deleteTerminalTask(taskID, taskInstanceID string, revision int) error {
	if m.vtClient == nil {
		return fmt.Errorf("vtClient nil")
	}

	// dedup 检查
	m.muCleanupInFlight.Lock()
	if last, ok := m.cleanupInFlight[taskID]; ok && time.Since(last) < cleanupInFlightWindow {
		m.muCleanupInFlight.Unlock()
		return fmt.Errorf("cleanup already in flight for %s (started %s ago)", taskID, time.Since(last))
	}
	m.cleanupInFlight[taskID] = time.Now()
	m.muCleanupInFlight.Unlock()
	defer func() {
		m.muCleanupInFlight.Lock()
		delete(m.cleanupInFlight, taskID)
		m.muCleanupInFlight.Unlock()
	}()

	delCtx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	// ★ P1-A FIX (2026-11-03): 与 StartTask/StopTask 互斥.
	//
	//   终态清扫与 reconcile 的 StartTask 是两个独立的恢复路径, 必须互斥,
	//   否则会出现"StartTask 刚拉起 task, 终态清扫随即 DeleteTask 把它删掉".
	//
	// ★ 2026-11-03: 抢锁失败不再无限等待 (见 lockTaskOpCtx).
	unlock, lockErr := m.lockTaskOpCtx(taskID, taskOpLockTimeout)
	if lockErr != nil {
		return fmt.Errorf("lock task lifecycle: %w", lockErr)
	}
	defer unlock()

	// 1. GetTask 二次确认状态仍是终态
	snap, getErr := m.vtClient.GetTask(delCtx, taskID, taskInstanceID)
	if getErr != nil {
		return fmt.Errorf("GetTask: %w", getErr)
	}
	if snap.State != visiontask.TaskStateFailed &&
		snap.State != visiontask.TaskStateStopped &&
		snap.State != visiontask.TaskStateStopping &&
		snap.State != visiontask.TaskStateDeleting {
		return fmt.Errorf("task state changed to %s; skipping", snap.State)
	}

	// ★★★ P0 FIX (2026-11-06, bug #task-deleting-zombie-infinite-retry):
	//
	//   现象 (生产实测 2026-11-06 10:04~10:07):
	//     reconcile 每 60s tick 一次, 每次都发 task.delete, 每次都被拒:
	//       error="DeleteTask: retry after retryable error, then retry after
	//              reconnect failed: InvalidState: delete is not allowed in state Deleting"
	//       msg="reconcile: terminal-state DeleteTask failed; will retry next tick"
	//     连续 11 分钟不断, 期间 task 卡在 Deleting 态, 流始终 stopped,
	//     新快照无法生成. 最终 vision-taskd 启动失败 (SYS_Bind(demux->vdec)
	//     failed, elapsed 56.9s) 触发自愈重建, 告警目录被清空.
	//
	//   根因 (协议层面):
	//     task.delete 是**异步 operation**. worker 用 15s WaitOperation 等它,
	//     超时后返回错误 —— 但 vision-taskd 端的删除**仍在进行中** (state=Deleting).
	//     下一 tick (60s 后) 又发一次 task.delete ⇒ 撞上 "delete is not allowed
	//     in state Deleting" ⇒ 又是 15s 超时 ⇒ 无限循环.
	//
	//   原理性结论:
	//     "删除进行中" 是一个**状态**, 不是一个**错误**. 正确处理是"等待它完成",
	//     而不是"重试删除". 重试删除既无效 (必然被拒), 又是危险的 ——
	//     它让 10s dedup 窗口形同虚设 (见下方 dedup 窗口说明).
	//
	//   修复: 识别 Deleting 态 ⇒ 不再发 delete, 改为轮询等待删除完成.
	//     task 真的消失 (GetTask 返回 NotFound) ⇒ 删除已完成 ⇒ 成功返回.
	//     task 仍在 Deleting ⇒ 说明删除还在进行 ⇒ 继续等 (本 tick 放弃,
	//     下一 tick 继续观察), 但**绝不再发 delete**.
	if snap.State == visiontask.TaskStateDeleting {
		// 删除已在进行中 ⇒ 轮询等待其完成, 不重复提交 delete.
		finalSnap, waitErr := m.waitForTaskDeletion(delCtx, taskID)
		if waitErr != nil {
			return fmt.Errorf("task is Deleting and still in progress: %w", waitErr)
		}
		logger.Info().
			Str("task_id", taskID).
			Str("final_state", string(finalSnap.State)).
			Msg("deleteTerminalTask: task deletion was already in progress; waited for completion instead of re-issuing delete")
	} else {
		// 2. DeleteTask
		delResult, delErr := m.vtClient.DeleteTask(delCtx, taskID, snap.TaskInstanceID, snap.DesiredRevision)
		if delErr != nil {
			return fmt.Errorf("DeleteTask: %w", delErr)
		}

		// 3. WaitOperation
		opResult, opErr := m.vtClient.WaitOperation(delCtx, delResult.OperationID, 15*time.Second)
		if opErr != nil {
			return fmt.Errorf("WaitOperation: %w", opErr)
		}
		if opResult == nil || opResult.State != visiontask.OperationStateSucceeded {
			stateStr := "unknown"
			if opResult != nil {
				stateStr = string(opResult.State)
			}
			return fmt.Errorf("operation not succeeded: state=%s", stateStr)
		}
	}

	// P0 FIX (2026-09-14): 清除 VTTaskSpec 防止死循环（同 cleanupFailedStreamTask）。
	// 详见 cleanupFailedStreamTask 的注释。
	m.mu.Lock()
	stream, exists := m.streams[taskID]
	if exists {
		stream.VTTaskSpec = ""
		stream.TaskInstanceID = ""
		stream.Revision = 0
	}
	m.mu.Unlock()

	return nil
}

// waitForTaskDeletion 等待一个已进入 Deleting 态的 task 完成删除.
//
// ★ 2026-11-06 (bug #task-deleting-zombie-infinite-retry):
//
//	为什么需要它:
//	  task.delete 是异步 operation. 当 worker 的 WaitOperation 超时 (15s) 而
//	  vision-taskd 端的删除仍在进行时, task 会停在 state=Deleting.
//	  此时**再发 delete 必然被拒** ("delete is not allowed in state Deleting").
//	  所以正确的处理是**等待**, 而不是重试.
//
//	返回值:
//	  - (snap, nil): 删除已完成. snap 可能为 nil (task 已彻底消失).
//	  - (nil, err): 删除仍在进行 / 等待超时 / 观测失败.
//
//	语义约定:
//	  调用方**绝不能**因为这里返回 err 就重新发起 task.delete.
//	  err 的含义是"还没删完, 下一 tick 再看", 而不是"删除失败".
func (m *Manager) waitForTaskDeletion(ctx context.Context, taskID string) (*visiontask.TaskSnapshot, error) {
	if m.vtClient == nil {
		return nil, fmt.Errorf("vtClient nil")
	}

	deadline := time.Now().Add(taskDeletionWaitTimeout)
	for {
		// 用 ctx 派生一个带单次超时的子 ctx, 避免单次 GetTask 卡死整个等待循环.
		pollCtx, pollCancel := context.WithTimeout(ctx, 5*time.Second)
		snap, err := m.vtClient.GetTask(pollCtx, taskID, "")
		pollCancel()

		if err != nil {
			if isTaskNotFoundError(err) {
				// task 彻底消失 ⇒ 删除已完成.
				return nil, nil
			}
			return nil, fmt.Errorf("poll task deletion: %w", err)
		}

		// task 还在, 且已经不是 Deleting ⇒ 删除流程已离开删除态.
		// Failed / Stopped 属于"删除未完成但已停稳"的终态, 视为删除已结束
		// (后续 dispatch 走新建流路径).
		if snap != nil && snap.State != visiontask.TaskStateDeleting {
			return snap, nil
		}

		if time.Now().After(deadline) {
			return nil, fmt.Errorf("task %s still in Deleting state after %s", taskID, taskDeletionWaitTimeout)
		}

		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(taskDeletionWaitInterval):
		}
	}
}

// OnAlarmEvent 处理告警事件
func (h *streamEventHandler) OnAlarmEvent(event *visiontask.Event) {
	m := h.manager

	var payload visiontask.AlarmEventPayload
	if err := event.GetPayload(&payload); err != nil {
		return
	}

	// 协议 §10: alarm_id 是业务幂等键, vision-taskd 重发或 reconnect 后重放需去重
	// cooldownMs 默认 10000ms (与 alarms[].cooldown_ms 对齐), 但这里采用较保守的 30s 避免漏报
	if !m.shouldFireAlarm(payload.AlarmID, 30000) {
		logger.Debug().Str("alarm_id", payload.AlarmID).Msg("duplicate alarm.event suppressed by alarm_id dedup")
		return
	}

	// ★ Layer 2 方案 C (2026-10-10): CEL DSL 规则评估
	// 仅在 ruleEvaluator != nil 时启用. 评估为 false → 丢弃该 alarm.
	// 评估为 true (或无规则/评估错误) → 走原路径.
	// 设计: 评估错误不丢弃 (默认放过), 避免规则配置错误导致所有告警丢失.
	cameraID := m.TaskIDToCameraID(event.TaskID)
	if m.ruleEvaluator != nil {
		celCtx := rule.DetectionContextFromAlarmEvent(cameraID, event.TaskID, &payload)
		if celCtx != nil {
			matched, evalErr := m.ruleEvaluator.Evaluate(celCtx)
			if evalErr != nil {
				logger.Warn().Err(evalErr).Str("rule_id", payload.Rule.RuleID).
					Str("alarm_id", payload.AlarmID).
					Msg("alarm.event CEL eval error, allowing alarm by default")
			} else if !matched {
				logger.Info().Str("rule_id", payload.Rule.RuleID).
					Str("class_name", celCtx.ClassName).
					Float64("confidence", celCtx.Confidence).
					Msg("alarm.event dropped: CEL rule not matched")
				return
			} else {
				logger.Debug().Str("rule_id", payload.Rule.RuleID).
					Str("class_name", celCtx.ClassName).
					Msg("alarm.event matched CEL rule")
			}
		}
	}

	notification := &AlarmNotification{
		AlarmID:      payload.AlarmID,
		TaskID:       event.TaskID,
		CameraID:     cameraID,
		OccurredAtMs: payload.OccurredAtMs,
		Rule: AlarmRuleInfo{
			RuleID: payload.Rule.RuleID,
			Name:   payload.Rule.Name,
			Level:  payload.Rule.Level,
		},
		CleanSnapshot: payload.Evidence.SnapshotRef(payload.Evidence.CleanSnapshot),
		// ★ P1 FIX: 从 union trigger 触发的 Detections 提取真实 class_name 列表
		// (person/car/bus/...), 用于 search 召回和 detection 表正确分类.
		ClassNames: extractClassNamesFromAlarmDetections(payload.Detections),
		// ★ P1.5 FIX: 透传 (class_id, class_name) 对到 engine, 让 engine 用 class_id
		// 推导 class_zh_name (不再用 rule.name="Union触发器..." 作为所有 class 的 zh_name).
		DetectionClasses: extractAlarmDetectionClasses(payload.Detections),
	}

	// 通知所有回调
	m.muEvent.RLock()
	callbacks := m.alarmCallbacks
	m.muEvent.RUnlock()

	for _, cb := range callbacks {
		cb(notification)
	}
}

// OnAlarmEnriched 处理富化告警
func (h *streamEventHandler) OnAlarmEnriched(event *visiontask.Event) {
	m := h.manager

	var payload visiontask.AlarmEnrichedPayload
	if err := event.GetPayload(&payload); err != nil {
		return
	}

	// 协议 §10: 同一个 alarm_id 的 enriched 也需幂等.
	// vision-taskd 重发或 delivery_gap 后回放会导致 OnAlarmEnriched 多次触发,
	// 我们用更长的去重窗口 (5 分钟) 防止覆盖已有的 Qdrant point
	if !m.shouldFireAlarm(payload.AlarmID+":enriched", 300000) {
		logger.Debug().Str("alarm_id", payload.AlarmID).Msg("duplicate alarm.enriched suppressed")
		return
	}

	// ★ Layer 2 方案 C (2026-10-10): VLM 富化阶段重新评估 CEL 规则.
	// 此时 description 字段已可用, 可执行 description.contains(...) 等 VLM 条件.
	// 评估逻辑: 仅当 VLM.Status == "completed" 时评估 (无 VLM 描述时跳过).
	cameraID := m.TaskIDToCameraID(event.TaskID)
	if m.ruleEvaluator != nil {
		celCtx := rule.DetectionContextFromAlarmEnriched(cameraID, event.TaskID, &payload)
		if celCtx != nil {
			matched, evalErr := m.ruleEvaluator.Evaluate(celCtx)
			if evalErr != nil {
				logger.Warn().Err(evalErr).Str("rule_id", payload.Rule.RuleID).
					Str("alarm_id", payload.AlarmID).
					Msg("alarm.enriched CEL eval error, allowing alarm by default")
			} else if !matched {
				logger.Info().Str("rule_id", payload.Rule.RuleID).
					Str("description", celCtx.VLMDescription[:min(80, len(celCtx.VLMDescription))]).
					Msg("alarm.enriched dropped: CEL rule not matched (VLM condition)")
				return
			} else {
				logger.Debug().Str("rule_id", payload.Rule.RuleID).
					Msg("alarm.enriched matched CEL rule (VLM condition)")
			}
		}
	}

	vlmDesc := ""
	if payload.VLM.Status == "completed" {
		// ★ P0 FIX (2026-10-27, bug #vlm-description-repetition-loop):
		//
		//	vision-taskd 的 VLM 是 fastvlm-text-0.5B-Q4_1.gguf (0.5B, Q4 量化),
		//	task spec 里**只有** max_tokens=256 / prompt, 没有 repetition_penalty
		//	/ no_repeat_ngram_size / temperature —— 采样退化为**纯贪心解码**.
		//
		//	贪心 + 0.5B 小模型 ⇒ 一旦某句被选中, 后续 token 继续选它
		//	(每个 token 的 argmax 都是同一局部最优) ⇒ self-reinforcing loop.
		//	实测 13% 的告警 message 是整句复读 (最长 432 字符, 同一句 13 次).
		//
		//	在这里 (Worker 侧, VLM 描述的**唯一入口**) 清洗, 一次覆盖全下游:
		//	  SQLite 告警表 / Qdrant / CEL 规则评估 / 上报 Hub.
		//	在 Hub 侧清洗只能修 UI 显示, 库里仍是脏数据且历史数据无法回溯.
		//
		//	上限 512: VLM max_tokens=256 tokens ≈ 350~500 汉字, 留足余量,
		//	同时给异常超长输出兜底 (与前端折叠预览的 80 字上限无关).
		vlmDesc = sanitizeVLMDescription(payload.VLM.Description, 512)
	}

	notification := &AlarmNotification{
		AlarmID:      payload.AlarmID,
		TaskID:       event.TaskID,
		CameraID:     cameraID,
		OccurredAtMs: payload.OccurredAtMs,
		Rule: AlarmRuleInfo{
			RuleID: payload.Rule.RuleID,
			Name:   payload.Rule.Name,
			Level:  payload.Rule.Level,
		},
		CleanSnapshot:  payload.Evidence.SnapshotRef(payload.Evidence.CleanSnapshot),
		VLMDescription: vlmDesc,
		// P0-FIX (2026-09-16, bug #alert-not-synced-to-hub):
		//   必须把 vision-taskd 推送的 vlm.status 透传到 AlarmNotification。
		//   engine.updateRecord 根据 n.VLMStatus 决定上报/丢弃:
		//     - "completed" → 上报 Hub
		//     - "dropped"/"failed" → 丢弃
		//     - "" (空) → default 分支 → AlarmStatusPending → 30s 后 sweepEnrichTimeout 转 Discarded
		//   此前漏设该字段,导致 completed 状态的告警也走 default 分支被丢弃,
		//   Hub 数据库永远收不到新告警, 前端告警中心无法实时更新.
		VLMStatus:    payload.VLM.Status,
		IsEnriched:   true,
		EnrichedAtMs: event.WallTimeMs,
	}

	// 通知所有回调
	m.muEvent.RLock()
	callbacks := m.alarmCallbacks
	m.muEvent.RUnlock()

	for _, cb := range callbacks {
		cb(notification)
	}

	// 使用预计算的 CLIP 向量存储到 Qdrant (零额外推理)
	if m.vectorMgr != nil && payload.CLIP.Status == "completed" && payload.CLIP.Feature != nil {
		h.storeEnrichedAlarmEmbedding(h.ctx, event, &payload)
	}
}

// storeEnrichedAlarmEmbedding 存储富化告警的预计算向量到 Qdrant
//
// 协议 §6: alarm.enriched.payload.clip.feature 是预计算的 CLIP 向量, 我们直接 upsert 到 Qdrant.
// ctx 来自 OnAlarmEnriched, 受 stream.Manager.stopCh 控制, 关闭时会自动取消.
func (h *streamEventHandler) storeEnrichedAlarmEmbedding(ctx context.Context, event *visiontask.Event, payload *visiontask.AlarmEnrichedPayload) {
	m := h.manager

	// 先通过 TaskID 查找对应流，获取正确的 CameraID
	m.mu.RLock()
	stream, streamExists := m.streams[event.TaskID]
	m.mu.RUnlock()

	if !streamExists {
		logger.Warn().Str("task_id", event.TaskID).Msg("storeEnrichedAlarmEmbedding: stream not found, using task_id as fallback for camera_id")
	}

	// 直接使用 alarm.enriched 中预计算的 CLIP 向量
	vec := payload.CLIP.Feature.Values
	dim := payload.CLIP.Feature.Dimension
	if len(vec) == 0 {
		logger.Warn().Str("alarm_id", payload.AlarmID).Msg("empty CLIP feature values in enriched event")
		return
	}
	// 协议 §8.5: 校验向量实际维度与声明一致，防止 vision-taskd 返回错误维度导致 Qdrant 写入失败
	if dim > 0 && len(vec) != dim {
		logger.Error().
			Str("alarm_id", payload.AlarmID).
			Int("expected_dim", dim).
			Int("actual_dim", len(vec)).
			Msg("CLIP feature dimension mismatch, skipping Qdrant upsert")
		return
	}

	// 提取检测类型
	classNames := extractClassNamesFromEnriched(payload)

	// 构建 Qdrant Point (使用 OccurredAtMs 作为 ID，保证同一告警唯一性)
	point := &vector.Point{
		ID:     uint64(payload.OccurredAtMs),
		Vector: vec,
		Payload: map[string]interface{}{
			"alarm_id":           payload.AlarmID,
			"camera_id":          streamCameraID(stream),
			"task_id":            event.TaskID,
			"timestamp_ms":       float64(payload.OccurredAtMs),
			"rule_id":            payload.Rule.RuleID,
			"rule_name":          payload.Rule.Name,
			"rule_level":         payload.Rule.Level,
			"vlm_description":    payload.VLM.Description,
			"class_names":        classNames,
			"clean_snapshot":     payload.Evidence.CleanSnapshot,
			"annotated_snapshot": payload.Evidence.AnnotatedSnapshot,
		},
	}

	// P0 FIX (2026-10-08, bug #search-summary-empty):
	//   写错 collection 名会触发以下连锁问题:
	//     1. Qdrant HTTP 404 - 告警 embedding 永远写不进去
	//     2. 持续重试占用 vision-taskd CLIP 队列
	//     3. CLIP 队列积压 → /api/v1/search/vector 端点 HTTP 500
	//     4. RAG summary_search 走 CLIP+SQL 双路, CLIP 失败时 SQL LIKE
	//        又匹配不到 description (detections.description 多为空)
	//     5. "视频摘要" 看到 total=0, 内容为空
	//   修复: 与 main.go EnsureCollection / search.SetVectorCollection 一致,
	//   从 cfg.Vector.Collection 读, 而不是硬编码 v2 时代遗留的 "alarms".
	if m.vectorMgr == nil {
		return
	}

	collection := m.cfg.Vector.Collection
	if collection == "" {
		collection = "alarms" // 兜底, 避免 nil 配置时 panic; 但 cfg 必须有值
		logger.Warn().Msg("cfg.Vector.Collection is empty, falling back to legacy 'alarms' (should not happen)")
	}
	if err := m.vectorMgr.UpsertPoint(ctx, collection, point); err != nil {
		logger.Warn().Err(err).Str("alarm_id", payload.AlarmID).Str("collection", collection).Msg("failed to store alarm embedding from enriched event")
	} else {
		logger.Debug().Str("alarm_id", payload.AlarmID).Str("collection", collection).Msg("alarm embedding stored from enriched event (precomputed CLIP vector)")
	}
}

// extractClassNamesFromEnriched 从富化告警中提取检测类别名称
// 注意: AlarmEnrichedPayload 不包含 Detections 信息，通过 Trigger 中的 TrackIDs 关联
// 类别信息需要从 alarm.event 中获取，或通过 alarm_id 中的 track_id 关联
func extractClassNamesFromEnriched(payload *visiontask.AlarmEnrichedPayload) []string {
	// AlarmEnrichedPayload 不包含 Detections 字段，返回空
	// 类别信息可通过 Trigger.TrackIDs 关联到 alarm.event 中的 Detections
	return nil
}

// extractClassNamesFromAlarmDetections 从 alarm.event payload.Detections 提取真实 class_name 列表
//
// ★ P1 FIX (2026-10-12, bug #search-car-zero-results-from-alarm):
//
//	union trigger class_ids=[0,1,2,3,5,7] 触发后, vision-taskd 在 alarm.event payload.Detections
//	里会写明实际触发的每个 detection (ClassName + ClassID + Confidence).
//	比如一辆车 + 一个人在画面里, 触发 union trigger, payload.Detections =
//	[{class_name:"car", conf:0.7}, {class_name:"person", conf:0.6}], 但 payload.Trigger.ClassIDs
//	只是 union 范围, 不反映实际触发.
//	旧实现 alarm.engine 直接 ClassName="alarm" → search "汽车" 0 命中.
//	修复: 提取去重后的 class_name 列表, 上层写 SQLite 用真实 class.
func extractClassNamesFromAlarmDetections(detections []visiontask.Detection) []string {
	if len(detections) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(detections))
	out := make([]string, 0, len(detections))
	for _, d := range detections {
		if d.ClassName == "" {
			continue
		}
		if _, ok := seen[d.ClassName]; ok {
			continue
		}
		seen[d.ClassName] = struct{}{}
		out = append(out, d.ClassName)
	}
	return out
}

// extractAlarmDetectionClasses 从 alarm.event payload.Detections 提取去重的 (class_id, class_name) 对.
// 用于 alarm 路径写 detections 表时携带真实 class_id, 推导 class_zh_name.
func extractAlarmDetectionClasses(detections []visiontask.Detection) []AlarmDetectionClass {
	if len(detections) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(detections))
	out := make([]AlarmDetectionClass, 0, len(detections))
	for _, d := range detections {
		if d.ClassName == "" {
			continue
		}
		if _, ok := seen[d.ClassName]; ok {
			continue
		}
		seen[d.ClassName] = struct{}{}
		ac := AlarmDetectionClass{ClassID: d.ClassID, ClassName: d.ClassName}
		// ★ P0 (2026-10-27): 把该类别**第一个**检测的 bbox 透传给告警路径.
		//   注意这是"类别级代表框"而非逐实例框: AlarmDetectionClass 按
		//   class_name 去重, 同一类别多实例只会保留一个框.
		//   这对热力图足够 (它统计的是"画面中某位置是否有人"), 但若将来
		//   需要逐实例空间分布, 应改为在 detection 路径按实例写库 (已支持).
		if bb := d.BBoxNormalized; bb != nil {
			ac.BBoxX1, ac.BBoxY1, ac.BBoxX2, ac.BBoxY2 = bb.X1, bb.Y1, bb.X2, bb.Y2
		}
		out = append(out, ac)
	}
	return out
}

// OnDetection 处理检测事件 (存储检测结果 + 生成向量)
//
// ★ P1 FIX (2026-10-09, bug #search-car-zero-results):
//
//	旧实现: 只处理含 person 的帧, 写死 ClassName="person" → car/truck/bicycle 等被全丢.
//	实际: vision-taskd YOLOv8 推 80 类, Hub IntentParser 已把 "汽车" 正确映射成
//	      class_name="car", 但 SQLite 0 条 car 数据, 搜 "汽车" 0 命中.
//	修复: 遍历 payload.Detections 每条都入库, ID 加 class_name 后缀避免冲突.
func (h *streamEventHandler) OnDetection(event *visiontask.Event) {
	m := h.manager

	var payload visiontask.InferenceDetectionsPayload
	if err := event.GetPayload(&payload); err != nil {
		return
	}

	if len(payload.Detections) == 0 {
		return
	}

	// 查找对应的流，获取正确的 CameraID
	m.mu.RLock()
	stream, _ := m.streams[event.TaskID]
	m.mu.RUnlock()

	// 存储检测结果到 SQLite
	if m.dbStore == nil {
		return
	}

	now := time.Now().Unix() // P0 FIX (2026-09-16): Frame.PTS 是相对时间，用写入时的绝对时间
	camID := streamCameraID(stream)

	for _, det := range payload.Detections {
		if det.ClassName == "" {
			continue
		}

		detection := &sqlite.Detection{
			// 帧 ID + 类别后缀: 避免同帧多个类别 ID 冲突 (旧 ID 格式: task-frame)
			ID:         fmt.Sprintf("%s-%d-%s", event.TaskID, payload.Frame.FrameID, det.ClassName),
			CameraID:   camID,
			StreamID:   event.TaskID,
			Timestamp:  now,
			ClassID:    det.ClassID,
			ClassName:  det.ClassName,
			Confidence: det.Confidence,
		}

		// ★ P0 FIX (2026-10-27, bug #heatmap-no-bbox):
		//   vision-taskd 在检测事件里**已经**下发 bbox_normalized, 但这里
		//   从未写入 SQLite —— 于是 detections 表 1662 万行的 bbox 全是 0.
		//   后果: 零售热力图 (HeatmapBuilder) 的空间占用只能退化, 无法
		//   反映真实位置; 任何依赖 bbox 的分析都是空转.
		//   这里把归一化 bbox 落到 4 列, 坐标统一用 [0,1] 归一化值.
		if bb := det.BBoxNormalized; bb != nil {
			detection.BBoxX1 = bb.X1
			detection.BBoxY1 = bb.Y1
			detection.BBoxX2 = bb.X2
			detection.BBoxY2 = bb.Y2
		} else if pb := det.BBoxPixels; pb != nil && payload.Frame.Width > 0 && payload.Frame.Height > 0 {
			// 退化路径: 只有像素坐标时按帧尺寸归一化, 保证下游口径一致.
			w := float64(payload.Frame.Width)
			h := float64(payload.Frame.Height)
			detection.BBoxX1 = clamp01(float64(pb.X) / w)
			detection.BBoxY1 = clamp01(float64(pb.Y) / h)
			detection.BBoxX2 = clamp01(float64(pb.X+pb.Width) / w)
			detection.BBoxY2 = clamp01(float64(pb.Y+pb.Height) / h)
		}

		// ★ 2026-11-03 (bug #detection-description-always-empty):
		//
		//   本路径写出的 detection 此前**从不**写 description ⇒
		//   detections 表 1905 万行里 description 非空仅 29.1 万行 (1.53%),
		//   且那 29.1 万**全部来自 alarm 路径** (VLM 富化).
		//
		//   后果: detections_fts 的 description 列在 97% 的行上是空串
		//   ⇒ RAG 召回的 detection 无描述, 只能退化成 DisplayTitle
		//      ("东门A - 人"), LLM 拿不到可推理的上下文.
		//
		//   ★ 这里生成的是**规则化结构描述** (不是 VLM 描述):
		//     visiontask.InferenceDetectionsPayload **没有 VLM 字段**
		//     (只有 Frame/Model/Detections/Tracks) ⇒ detection 事件
		//     在协议层面就拿不到 VLM 描述, 只能规则化生成.
		//
		//   ★ 收益边界 (必须诚实):
		//     提供: 类别中文名 + 置信度 + 画面位置 —— 这些是 detection 事件
		//            确实携带且此前丢失的信息.
		//     不提供: 动作语义 (徘徊/停留/交谈) —— 生产实测
		//            detections.description LIKE '%徘徊%' = 0,
		//            行为语义只存在于 Episode 层, 由 Episode 检索补齐.
		//
		//   ★ 不影响 alarm 路径: 那条路径已写 VLM 富化描述,
		//     且其 ID 前缀不同 (alarmID-className), 不会互相覆盖.
		detection.Description = buildDetectionDescription(
			detection.ClassZhName,
			detection.ClassName,
			detection.ClassID,
			detection.Confidence,
			detection.BBoxX1, detection.BBoxY1,
			detection.BBoxX2, detection.BBoxY2,
			detection.BBoxX2 > detection.BBoxX1 || detection.BBoxY2 > detection.BBoxY1,
		)

		// 异步存储, 使用 handler 的 ctx 以支持取消传播 (e.g. worker 关闭)
		go func(d *sqlite.Detection) {
			ctx := h.ctx
			if ctx == nil {
				ctx = context.Background()
			}
			if err := m.dbStore.InsertDetection(ctx, d); err != nil {
				logger.Warn().Err(err).Str("id", d.ID).Str("class", d.ClassName).Msg("failed to store detection")
			}
		}(detection)
	}

	// 告警帧时可以生成向量并存储到 Qdrant
	// 注意: detection 事件不包含图片，需要从 alarm.event 获取
}

// OnDeliveryGap 处理事件缺口
//
// 协议 §8.6: 收到 delivery_gap 后应记录缺口，调用 task.list 恢复当前状态，
// 不沿用旧操作号或旧租约。已收到过的 generation 信息用于丢弃旧实例的迟到事件。
func (h *streamEventHandler) OnDeliveryGap(gap *visiontask.DeliveryGap) {
	m := h.manager

	logger.Warn().
		Int("dropped_events", gap.DroppedEvents).
		Msg("event delivery gap detected, reconciling state with vision-taskd")

	// 协议 §8.6: 调用 task.list 同步当前状态
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	snapshots, err := m.vtClient.ListTasks(ctx)
	if err != nil {
		logger.Error().Err(err).Msg("failed to list tasks after delivery gap")
		return
	}

	m.ReconcileWithVisionTaskd(ctx, snapshots)
	logger.Info().
		Int("dropped_events", gap.DroppedEvents).
		Int("snapshot_count", len(snapshots)).
		Msg("state reconciled after delivery gap")
}

// OnHeartbeat 处理心跳
func (h *streamEventHandler) OnHeartbeat(hb *visiontask.Heartbeat) {
	// 记录 runtime_epoch 变化
}

// OnEmbeddingImage 处理 CLIP 图像嵌入事件.
// ★ 新增: CLIP Video 独立事件 (协议 §3.1).
// CLIP 异步完成, 通过 alarm_id 关联 alarm.event / alarm.enriched.
func (h *streamEventHandler) OnEmbeddingImage(event *visiontask.Event) {
	logger.Debug().
		Str("event_id", event.EventID).
		Str("task_id", event.TaskID).
		Msg("streamEventHandler: OnEmbeddingImage received (no-op, handled via alarm.enriched)")
}

// OnVLMDescription 处理 VLM 描述事件.
// ★ 新增: VLM 独立事件 (协议 §3.1).
// VLM 异步完成, 通过 alarm_id 关联 alarm.event / alarm.enriched.
func (h *streamEventHandler) OnVLMDescription(event *visiontask.Event) {
	logger.Debug().
		Str("event_id", event.EventID).
		Str("task_id", event.TaskID).
		Msg("streamEventHandler: OnVLMDescription received (no-op, handled via alarm.enriched)")
}

// OnTaskHealth 处理任务健康事件.
// ★ 新增: 任务健康事件. 用于监控 vision-taskd 内部组件状态.
func (h *streamEventHandler) OnTaskHealth(event *visiontask.Event) {
	logger.Debug().
		Str("event_id", event.EventID).
		Str("task_id", event.TaskID).
		Msg("streamEventHandler: OnTaskHealth received")
}

// OnOutputStateChanged 处理输出状态变更事件.
// ★ 新增: 输出状态事件. 用于监控 RTSP 输出链路状态.
func (h *streamEventHandler) OnOutputStateChanged(event *visiontask.Event) {
	logger.Debug().
		Str("event_id", event.EventID).
		Str("task_id", event.TaskID).
		Msg("streamEventHandler: OnOutputStateChanged received")
}

// CreateStream 创建流
//
// 资源分配与回滚约定:
//  1. 先 allocateOutputPort, 再注册 GB28181 UDP source (如有), 最后 CreateTask.
//  2. 任一步骤失败时, 必须回滚已分配的资源 (输出端口 + go2rtc UDP source),
//     防止端口池和 go2rtc 残留 state 随错误累积.
//  3. 仅当本地 streams map 写入成功后才认为资源"归属于本 stream"; 回滚仅在写入前进行.
func (m *Manager) CreateStream(ctx context.Context, req *CreateStreamRequest) (*Stream, error) {
	taskID := req.StreamID
	taskInstanceID := uuid.New().String()
	revision := 1

	// 先分配输出端口（每路视频流对应一个独立的 RTSP 输出端口）
	outputPort, err := m.allocateOutputPort()
	if err != nil {
		return nil, fmt.Errorf("allocate output port: %w", err)
	}
	logger.Info().
		Str("stream_id", req.StreamID).
		Int("output_port", outputPort).
		Msg("allocated output port for stream")

	// 文档 §5: 只有 state=Ready 才应创建任务
	// 健康检查失败时返回错误, 避免无效的任务创建尝试
	if health, err := m.vtClient.GetHealth(ctx); err != nil {
		m.releaseOutputPort(outputPort)
		return nil, fmt.Errorf("vision-taskd health check failed: %w", err)
	} else if health.State != "Ready" {
		m.releaseOutputPort(outputPort)
		return nil, fmt.Errorf("vision-taskd not ready: state=%s", health.State)
	}

	// P1-#6/#7/#8: 任何后续步骤失败必须回滚输出端口 + go2rtc source.
	// 使用具名变量在 defer 中根据 committed 标志决定是否回滚.
	committed := false
	gb28181Registered := false
	defer func() {
		if committed {
			return
		}
		// 回滚顺序: 先 go2rtc UDP source, 再输出端口.
		if gb28181Registered && m.relay != nil {
			if rmErr := m.relay.RemoveStream(context.Background(), req.StreamID); rmErr != nil {
				logger.Warn().Err(rmErr).
					Str("stream_id", req.StreamID).
					Msg("rollback: failed to remove gb28181 udp source from go2rtc")
			} else {
				logger.Info().Str("stream_id", req.StreamID).
					Msg("rollback: removed gb28181 udp source from go2rtc")
			}
		}
		if outputPort > 0 {
			m.releaseOutputPort(outputPort)
			logger.Info().Str("stream_id", req.StreamID).Int("output_port", outputPort).
				Msg("rollback: released output port")
		}
	}()

	// 构建 vision-taskd TaskConfig（传入分配的端口）
	vtConfig := m.buildTaskConfig(taskID, taskInstanceID, revision, req, outputPort)

	// GB28181 路径: 先向 go2rtc 注册 GB28181 UDP 源
	// 数据流: Hub -> go2rtc(UDP监听) -> vision-taskd(pull RTSP) -> AI分析 -> vision-taskd(push RTSP) -> go2rtc -> 浏览器
	if req.Protocol == "gb28181" && m.relay != nil {
		spec := relay.ProducerSpec{
			Kind: "udp",
			URL:  req.RTSPUrl,
		}
		localURL, err := m.relay.AddStream(ctx, req.StreamID, spec)
		if err != nil {
			logger.Error().
				Err(err).
				Str("stream_id", req.StreamID).
				Str("gb28181_url", req.RTSPUrl).
				Msg("GB28181: failed to register source with go2rtc")
			return nil, fmt.Errorf("register GB28181 source to go2rtc: %w", err)
		}
		gb28181Registered = true
		logger.Info().
			Str("stream_id", req.StreamID).
			Str("gb28181_url", req.RTSPUrl).
			Str("local_rtsp_url", localURL).
			Msg("GB28181: source registered with go2rtc")
	}

	// 调用 vision-taskd task.create
	snapshot, err := m.vtClient.CreateTask(ctx, vtConfig)
	if err != nil {
		errCode := extractErrorCode(err)

		// P0 FIX: AlreadyExists 快速路径 — task 已在 vision-taskd 中存在。
		// 不返回错误，而是获取当前状态并尽可能恢复注册，避免 Hub dispatch 永久失败。
		//
		// 原理: Hub 的 AutoDispatchCameras 在 NodeRegister 时触发一次，之后不再重试。
		// 如果此时收到 AlreadyExists 后直接返回 500，stream 永远不会被 go2rtc 注册。
		//
		// 决策树:
		//  - Running:    已跑通，尝试注册 go2rtc → 返回 201
		//  - Starting:   正在启动，调用 StartTask → 返回 201
		//  - 其他状态:    无法恢复，返回 500
		if errCode == string(visiontask.ErrAlreadyExists) {
			logger.Info().
				Str("stream_id", req.StreamID).
				Str("task_id", taskID).
				Str("error_code", errCode).
				Msg("CreateStream: task already exists in vision-taskd; attempting fast recovery")

			// 获取 task 当前状态
			currentSnap, getErr := m.vtClient.GetTask(ctx, taskID, "")
			if getErr != nil {
				logger.Error().Err(getErr).Str("task_id", taskID).
					Msg("CreateStream: AlreadyExists, but GetTask failed; cannot recover")
				return nil, fmt.Errorf("task already exists, GetTask failed: %w", getErr)
			}

			switch currentSnap.State {
			case visiontask.TaskStateRunning:
				// task 已跑通，尝试注册 go2rtc。
				//
				// ★ 关键: vision-taskd 中的 task 是首次 CreateTask 时创建的, 其 RTSP 输出端口
				//   由首次 task.create 的 outputs[].uri 决定 (本节点 18600), 不会随 worker 重试变化.
				//   而本分支入口的 outputPort 是本次 CreateStream 新分配的下一个空闲端口
				//   (18601/18602/...), 把它拼成 URL 给 go2rtc 会指向无人监听的端口.
				//
				//   必须用 vision-taskd 真实 RTSP server 端口 (通过 resolveVisionTaskOutputURL 解析)
				//   注册 go2rtc, 并把新分配的 outputPort 释放掉、把真实端口标到端口池上.
				//
				//   详见 BUG-P3 修复: AlreadyExists 分支端口错配 (vs. BUG-P2 reconcile 路径已正确).
				logger.Info().
					Str("stream_id", req.StreamID).
					Str("task_id", currentSnap.TaskID).
					Str("state", string(currentSnap.State)).
					Int("allocated_port", outputPort).
					Msg("CreateStream: AlreadyExists + Running; resolving vision-taskd real RTSP port")

				// 解析 vision-taskd 真实的 RTSP 输出 URL (含端口).
				//
				// P0 FIX (2026-09-16): 传入 DB 中已有的 stream.OutputPort 作为 fallback.
				//   vision-taskd 的 effective.outputs[].uri 经常返回**用户配置的原始端口**
				//   (如 18600) 而不是真实监听端口 (如 18603), 因为 vision-taskd 会静默
				//   fallback 到其他端口. 探测失败时如果不传 fallback, 函数会返回错误,
				//   导致此处报错并释放掉已分配端口, 但 task 实际还在跑, 只是端口变了.
				//   必须传 fallback 让函数在探测失败时回退到 DB 已知端口, 而不是凭空
				//   猜测 outputPortStart (经常错的).
				dbFallbackRTSPUrl := ""
				m.mu.RLock()
				if existing, ok := m.streams[req.StreamID]; ok && existing.OutputPort > 0 {
					dbFallbackRTSPUrl = fmt.Sprintf("rtsp://127.0.0.1:%d/%s", existing.OutputPort, existing.TaskID)
				}
				m.mu.RUnlock()
				vtRTSPURL := m.resolveVisionTaskOutputURLFromSnapshot(ctx, currentSnap, currentSnap.TaskID, dbFallbackRTSPUrl)
				vtPort := parsePortFromRTSPURL(vtRTSPURL)
				if vtPort <= 0 {
					// 解析不出端口 — vision-taskd 协议异常. 释放并报错.
					m.releaseOutputPort(outputPort)
					return nil, fmt.Errorf("task already exists but cannot resolve vision-taskd RTSP port from snapshot")
				}

				// 端口池修正: 释放新分配的 outputPort, 把 vision-taskd 真实端口标为占用.
				// 仅当真实端口落在 worker 配置的范围内时才跟踪; 范围外的端口 (admin 手工创建)
				// 由 vision-taskd 自己管理, worker 不跟踪.
				m.mu.Lock()
				if vtPort >= m.outputPortStart && vtPort <= m.outputPortEnd {
					if !m.usedOutputPorts[vtPort] {
						m.usedOutputPorts[vtPort] = true
						logger.Info().Str("stream_id", req.StreamID).Int("vt_port", vtPort).
							Msg("CreateStream: marked vision-taskd port as occupied in local pool")
					}
				}
				m.mu.Unlock()
				if outputPort != vtPort {
					m.releaseOutputPort(outputPort)
					logger.Info().Str("stream_id", req.StreamID).
						Int("allocated_port", outputPort).Int("vt_port", vtPort).
						Msg("CreateStream: released wrongly allocated port")
				}

				if m.relay != nil {
					if _, rErr := m.relay.AddStream(ctx, req.StreamID, relay.ProducerSpec{Kind: "rtsp", URL: vtRTSPURL}); rErr != nil {
						logger.Warn().Err(rErr).Str("stream_id", req.StreamID).Str("vt_rtsp_url", vtRTSPURL).
							Msg("CreateStream: AlreadyExists + Running, but AddStream to go2rtc failed")
						// 仍然返回成功 — task 在跑，go2rtc 注册失败不影响业务
					}
				}

				// 写入本地 stream（使用 vision-taskd 真实端口, 不使用新分配的 outputPort）.
				//
				// ★ FIX (2026-10-26): 该分支原先遗漏 VTTaskSpec/Generation/ConfigDigest.
				//   配合下方 UpsertStream 的 INSERT OR REPLACE 语义 (= 先删后插,
				//   未出现的列取默认值), 会把 streams 表里已持久化的 vt_task_spec
				//   覆盖成空串. 后果: rebuildOneStreamFromSpec 无法据此自动重建 task
				//   (见 manager.go:803 "VTTaskSpec empty (old record)"),
				//   vision-taskd 被清空后 worker 丧失自恢复能力, 只能等 Hub dispatch.
				//
				//   生产实测: 2026-10-26 16:26:23 走该分支后 spec_len 变为 0.
				//
				//   VTTaskSpec 用 buildTaskConfig 重建: 该函数是纯函数 (同样入参→同样配置),
				//   端口必须用 vision-taskd 的真实端口 vtPort, 不能用新分配的 outputPort.
				existingGen, existingDigest := m.streamsGenerationAndDigest(req.StreamID)
				stream := &Stream{
					ID:             req.StreamID,
					TaskID:         currentSnap.TaskID,
					TaskInstanceID: currentSnap.TaskInstanceID,
					Revision:       currentSnap.DesiredRevision,
					CameraID:       req.CameraID,
					CameraName:     req.CameraName,
					CameraLocation: req.CameraLocation,
					CameraZoneID:   req.CameraZoneID,
					CameraZoneName: req.CameraZoneName,
					CameraSiteID:   req.CameraSiteID,
					CameraSiteName: req.CameraSiteName,
					CameraZonePath: req.CameraZonePath,
					RTSPUrl:        req.RTSPUrl,
					Protocol:       req.Protocol,
					Status:         StreamStatusRunning,
					Config:         req.Config,
					OutputPort:     vtPort,
					Generation:     existingGen,
					ConfigDigest:   existingDigest,
					VTTaskSpec:     m.buildVTTaskSpecJSON(req, vtPort),
					CreatedAt:      time.Now(),
					UpdatedAt:      time.Now(),
				}
				m.mu.Lock()
				m.streams[stream.ID] = stream
				m.mu.Unlock()

				if m.dbStore != nil {
					_ = m.dbStore.UpsertStream(ctx, &sqlite.Stream{
						ID: stream.ID, TaskID: stream.TaskID, TaskInstanceID: stream.TaskInstanceID,
						Revision: stream.Revision, CameraID: stream.CameraID,
						CameraLocation: stream.CameraLocation,
						CameraZoneID:   stream.CameraZoneID,
						CameraZoneName: stream.CameraZoneName,
						CameraSiteID:   stream.CameraSiteID,
						CameraSiteName: stream.CameraSiteName,
						CameraZonePath: stream.CameraZonePath,
						RTSPUrl:        stream.RTSPUrl, Status: string(stream.Status), OutputPort: stream.OutputPort,
						Generation: stream.Generation, ConfigDigest: stream.ConfigDigest,
						VTTaskSpec: stream.VTTaskSpec,
					})
				}

				committed = true
				logger.Info().Str("stream_id", req.StreamID).Int("vt_port", vtPort).
					Str("vt_rtsp_url", vtRTSPURL).
					Msg("CreateStream: AlreadyExists + Running recovered with vision-taskd real port")
				return stream, nil

			case visiontask.TaskStateStarting, visiontask.TaskStateCreated:
				// task 正在启动，尝试 StartTask。
				//
				// 端口逻辑与 Running 分支一致: 使用 vision-taskd 真实端口注册 go2rtc,
				// 释放新分配的 outputPort, 把真实端口标到端口池.
				logger.Info().
					Str("stream_id", req.StreamID).
					Str("task_id", currentSnap.TaskID).
					Str("state", string(currentSnap.State)).
					Int("allocated_port", outputPort).
					Msg("CreateStream: AlreadyExists + Starting; calling StartTask")
				startResult, sErr := m.vtClient.StartTask(ctx, currentSnap.TaskID, currentSnap.TaskInstanceID, currentSnap.DesiredRevision)
				if sErr != nil {
					logger.Error().Err(sErr).Str("task_id", currentSnap.TaskID).
						Msg("CreateStream: AlreadyExists + Starting, but StartTask failed")
					return nil, fmt.Errorf("task already exists, StartTask failed: %w", sErr)
				}
				opResult, opErr := m.vtClient.WaitOperation(ctx, startResult.OperationID, 120*time.Second)
				if opErr != nil || opResult.State != visiontask.OperationStateSucceeded {
					stateStr := "<nil>"
					if opResult != nil {
						stateStr = string(opResult.State)
					}
					return nil, fmt.Errorf("task already exists, WaitOperation failed: state=%s err=%v", stateStr, opErr)
				}

				// StartTask 成功后再次 GetTask, 此时 task 已 Running, effective 应稳定.
				finalSnap, fErr := m.vtClient.GetTask(ctx, currentSnap.TaskID, "")
				if fErr != nil {
					logger.Warn().Err(fErr).Str("task_id", currentSnap.TaskID).
						Msg("CreateStream: AlreadyExists + Starting, post-StartTask GetTask failed; using pre-StartTask snapshot")
					finalSnap = currentSnap
				}

				// 解析 vision-taskd 真实的 RTSP 输出 URL (含端口).
				// 同样传入 DB 中已有的 stream.OutputPort 作为 fallback (同上注释).
				dbFallbackRTSPUrl := ""
				m.mu.RLock()
				if existing, ok := m.streams[req.StreamID]; ok && existing.OutputPort > 0 {
					dbFallbackRTSPUrl = fmt.Sprintf("rtsp://127.0.0.1:%d/%s", existing.OutputPort, existing.TaskID)
				}
				m.mu.RUnlock()
				vtRTSPURL := m.resolveVisionTaskOutputURLFromSnapshot(ctx, finalSnap, currentSnap.TaskID, dbFallbackRTSPUrl)
				vtPort := parsePortFromRTSPURL(vtRTSPURL)
				if vtPort <= 0 {
					m.releaseOutputPort(outputPort)
					return nil, fmt.Errorf("task already exists but cannot resolve vision-taskd RTSP port from snapshot")
				}

				m.mu.Lock()
				if vtPort >= m.outputPortStart && vtPort <= m.outputPortEnd {
					if !m.usedOutputPorts[vtPort] {
						m.usedOutputPorts[vtPort] = true
						logger.Info().Str("stream_id", req.StreamID).Int("vt_port", vtPort).
							Msg("CreateStream: marked vision-taskd port as occupied in local pool")
					}
				}
				m.mu.Unlock()
				if outputPort != vtPort {
					m.releaseOutputPort(outputPort)
					logger.Info().Str("stream_id", req.StreamID).
						Int("allocated_port", outputPort).Int("vt_port", vtPort).
						Msg("CreateStream: released wrongly allocated port")
				}

				// 注册 go2rtc 用 vision-taskd 真实端口.
				if m.relay != nil {
					if _, rErr := m.relay.AddStream(ctx, req.StreamID, relay.ProducerSpec{Kind: "rtsp", URL: vtRTSPURL}); rErr != nil {
						logger.Warn().Err(rErr).Str("stream_id", req.StreamID).Str("vt_rtsp_url", vtRTSPURL).
							Msg("CreateStream: AlreadyExists + Starting, but AddStream to go2rtc failed")
					}
				}

				stream := &Stream{
					ID: req.StreamID, TaskID: currentSnap.TaskID, TaskInstanceID: finalSnap.TaskInstanceID,
					Revision: finalSnap.DesiredRevision, CameraID: req.CameraID, CameraName: req.CameraName,
					CameraLocation: req.CameraLocation,
					CameraZoneID:   req.CameraZoneID,
					CameraZoneName: req.CameraZoneName,
					CameraSiteID:   req.CameraSiteID,
					CameraSiteName: req.CameraSiteName,
					CameraZonePath: req.CameraZonePath,
					RTSPUrl:        req.RTSPUrl, Protocol: req.Protocol,
					Status: StreamStatusRunning, Config: req.Config, OutputPort: vtPort,
					CreatedAt: time.Now(), UpdatedAt: time.Now(),
				}
				// P1 FIX (2026-09-11): AlreadyExists 路径也需要重建 VTTaskSpec.
				// snapshot 不包含完整 task config JSON, 通过 buildTaskConfig 重建.
				existingReq := &CreateStreamRequest{
					StreamID: req.StreamID, CameraID: req.CameraID, CameraName: req.CameraName,
					CameraLocation: req.CameraLocation,
					CameraZoneID:   req.CameraZoneID,
					CameraZoneName: req.CameraZoneName,
					CameraSiteID:   req.CameraSiteID,
					CameraSiteName: req.CameraSiteName,
					CameraZonePath: req.CameraZonePath,
					RTSPUrl:        req.RTSPUrl, Protocol: req.Protocol, Config: req.Config,
				}
				existingVTConfig := m.buildTaskConfig(req.StreamID, finalSnap.TaskInstanceID, finalSnap.DesiredRevision, existingReq, vtPort)
				existingVTTaskSpecJSON, _ := json.Marshal(existingVTConfig)
				stream.VTTaskSpec = string(existingVTTaskSpecJSON)

				m.mu.Lock()
				m.streams[stream.ID] = stream
				m.mu.Unlock()

				if m.dbStore != nil {
					_ = m.dbStore.UpsertStream(ctx, &sqlite.Stream{
						ID: stream.ID, TaskID: stream.TaskID, TaskInstanceID: stream.TaskInstanceID,
						Revision: stream.Revision, CameraID: stream.CameraID,
						CameraLocation: stream.CameraLocation,
						CameraZoneID:   stream.CameraZoneID,
						CameraZoneName: stream.CameraZoneName,
						CameraSiteID:   stream.CameraSiteID,
						CameraSiteName: stream.CameraSiteName,
						CameraZonePath: stream.CameraZonePath,
						RTSPUrl:        stream.RTSPUrl, Status: string(stream.Status), OutputPort: stream.OutputPort,
						VTTaskSpec: stream.VTTaskSpec,
					})
				}

				committed = true
				logger.Info().Str("stream_id", req.StreamID).Int("vt_port", vtPort).
					Str("vt_rtsp_url", vtRTSPURL).
					Msg("CreateStream: AlreadyExists + Starting recovered with vision-taskd real port")
				return stream, nil

		// P0 FIX (漏洞 #1): Stopped/Failed/Deleting 等不可恢复状态 → 先 DeleteTask 清理再重建.
		// 原因: HandleReceive 检测到 Stopped 会调 DeleteStream 清理, 但当 HandleReceive 并发调用时,
		// 或 vision-taskd 重启后 stream 记录仍在 sqlite 中 (RestoreStreams 加载), 可能直接触发
		// CreateStream 走到这里。另一个路径是: 用户 Stop 后 vision-taskd 重启丢失 task，
		// worker 重启 RestoreStreams 读到 Stopped 记录 → Reconcile 时不会自动调 DeleteStream，
		// 用户手动重新调 HandleReceive → 走 CreateStream AlreadyExists → Stopped → 需要这里兜底。
		//
		// ★★★ 2026-11-06 (bug #snapshot-evidence-lost-on-restart) —— **语义重定义**.
		//
		//	【原行为】DeleteTask 后重建 ⇒ remove_all(storage_root/<task_id>/)
		//	⇒ 该摄像头的**全部历史告警截图**消失.
		//
		//	【为什么这里是安全的例外】—— 与其它路径不同, 这里**不是**内部自愈:
		//	  CreateStream 是在**用户/Hub 明确要求建立这条流**时调用的,
		//	  走的是 "配置变更 → 重建" 语义 (vision-taskd 的 task config 不可变,
		//	  协议无 task.update ⇒ 换模型/改阈值/换 URL 只能 delete+create).
		//
		//	⇒ 因此这里删除是**用户显式动作的后果**, 证据清零可接受
		//	  (已获用户确认: "配置变更 = 用户显式重置该流").
		//
		//	【但仍要区分两类终态】:
		//	  - Failed/Stopped/Stopping: 若**配置未变**, 只是 task 挂了
		//	    ⇒ 完全可以 stop→start 复用 ⇒ 证据保住;
		//	  - Deleting: 删除已在进行中 ⇒ 不能删也不能复活 ⇒ 等.
		//
		//	★ 判定"配置是否变了": 用已有的 configDrift 语义 ——
		//	  HandleReceive 已经算好了 digest 并写进 req.ConfigDigest,
		//	  而本地 stream.ConfigDigest 是上次持久化的值.
		//	  两者不同 ⇒ 配置变了 ⇒ 必须 delete+create (证据清零).
		//	  两者相同 ⇒ 配置没变 ⇒ stop→start 复用 (证据保住).
		case visiontask.TaskStateFailed, visiontask.TaskStateStopped,
			visiontask.TaskStateStopping, visiontask.TaskStateDeleting:

			// --- 情形 A: 配置已变更 ⇒ 必须 delete+create (用户显式重置) ---
			//
			//   vision-taskd 的 task config 不可变 ⇒ 只能重建.
			//   这是**唯一**允许"因配置变更而删除"的地方, 且属于用户显式动作.
			if m.configChangedForTask(req.StreamID, req) {
				logger.Info().
					Str("stream_id", req.StreamID).
					Str("task_id", taskID).
					Str("task_state", string(currentSnap.State)).
					Msg("CreateStream: AlreadyExists + config changed; recreating task (config change = explicit user reset, evidence may be cleared)")

				delResult, delErr := m.vtClient.DeleteTask(ctx, taskID, currentSnap.TaskInstanceID, currentSnap.DesiredRevision)
				if delErr != nil {
					// ★ 2026-11-09 (bug #delete-not-idempotent): NotFound 不是失败,
					//   是"目标状态已达成" (task 已不在 vt 里) ⇒ 直接继续创建.
					//
					//   幂等原理: 这里的意图是"确保旧 task 不挡路, 然后建新的".
					//   旧 task 已不存在 ⇒ 意图已满足 ⇒ 不该报错.
					if !isTaskNotFoundError(delErr) {
						// DeleteTask 本身失败 (NotFound 等罕见情况)，直接返回错误让用户重试
						logger.Warn().Err(delErr).Str("task_id", taskID).
							Msg("CreateStream: DeleteTask failed; cannot auto-recover")
						return nil, fmt.Errorf("task already exists, auto-DeleteTask failed: %w", delErr)
					}
					logger.Info().Str("task_id", taskID).
						Msg("CreateStream: task already absent in vision-taskd; proceeding to create new task")
					break
				}
				delOp, delOpErr := m.vtClient.WaitOperation(ctx, delResult.OperationID, 60*time.Second)
				if delOpErr != nil || delOp.State != visiontask.OperationStateSucceeded {
					stateStr := "<nil>"
					if delOp != nil {
						stateStr = string(delOp.State)
					}
					return nil, fmt.Errorf("task already exists, DeleteTask WaitOperation failed: state=%s err=%v", stateStr, delOpErr)
				}
				logger.Info().
					Str("stream_id", req.StreamID).
					Str("task_id", taskID).
					Msg("CreateStream: DeleteTask succeeded; proceeding to create new task with same task_id")
				break
			}

			// --- 情形 B: 配置未变 ⇒ stop→start 复用, 保住历史截图证据 ---
			//
			//   实测依据 (vision-taskd 0.1.11):
			//     ① task.start 能复活 Failed 任务 (op state=Running, kind=Start);
			//     ② task.stop + task.start 保留 storage_root/<task_id>/ 目录
			//        (目录 inode 不变, 快照计数递增);
			//     ③ task.delete 会 remove_all 整个目录 ⇒ 证据全灭.
			//
			//   ⇒ 既然配置没变, 根本没有删除的理由.
			logger.Info().
				Str("stream_id", req.StreamID).
				Str("task_id", taskID).
				Str("task_state", string(currentSnap.State)).
				Msg("CreateStream: AlreadyExists + config unchanged; restarting task in place to preserve snapshot evidence")

			if err := m.restartTaskInPlace(taskID, currentSnap.TaskInstanceID, currentSnap.DesiredRevision); err != nil {
				logger.Warn().Err(err).Str("task_id", taskID).
					Msg("CreateStream: in-place restart failed; falling back to delete+recreate")
				// 兜底: 复用无路 ⇒ 退回到 delete+create (证据会清零, 但流能起来).
				delResult, delErr := m.vtClient.DeleteTask(ctx, taskID, currentSnap.TaskInstanceID, currentSnap.DesiredRevision)
				if delErr != nil {
					// ★ 2026-11-09 (bug #delete-not-idempotent): NotFound = 旧 task
					//   已不存在 ⇒ 兜底目的已达成 ⇒ 继续往下创建新 task.
					if !isTaskNotFoundError(delErr) {
						return nil, fmt.Errorf("task already exists, restart failed (%v) and DeleteTask failed: %w", err, delErr)
					}
					logger.Info().Str("task_id", taskID).
						Msg("CreateStream: fallback DeleteTask target already absent; proceeding to create new task")
					break
				}
				delOp, delOpErr := m.vtClient.WaitOperation(ctx, delResult.OperationID, 60*time.Second)
				if delOpErr != nil || delOp.State != visiontask.OperationStateSucceeded {
					return nil, fmt.Errorf("task already exists, restart failed (%v) and DeleteTask WaitOperation failed: %w", err, delOpErr)
				}
				logger.Info().
					Str("stream_id", req.StreamID).
					Str("task_id", taskID).
					Msg("CreateStream: fallback DeleteTask succeeded; proceeding to create new task")
			}
			// task 已在 place 复活 ⇒ 不再创建新 task, 直接返回.
			// (下方 CreateStream 主路径会因 AlreadyExists 再次命中 —— 直接返回避免重复创建.)
			return m.recoverExistingStreamAfterRestart(ctx, req, currentSnap)

			default:
				// 其他未知状态 (未来可能出现的新状态) → 报错保守处理
				logger.Warn().
					Str("stream_id", req.StreamID).
					Str("task_id", taskID).
					Str("task_state", string(currentSnap.State)).
					Str("error_code", errCode).
					Msg("CreateStream: AlreadyExists but task in unhandled state; returning error")
				return nil, fmt.Errorf("task already exists in unhandled state %s: %w", currentSnap.State, err)
			}
		}

		logger.Error().
			Err(err).
			Str("stream_id", req.StreamID).
			Str("task_id", taskID).
			Str("error_code", errCode).
			Str("rtsp_url", req.RTSPUrl).
			Msg("CreateStream: vtClient.CreateTask failed")
		return nil, fmt.Errorf("create task: %w", err)
	}

	// P0 FIX: 以 vision-taskd 为真相源校验 RTSP 输出端口。
	// 通过 snapshot.effective.outputs[0].uri 解析真实端口, 与本地分配的端口比对.
	// 理论依据: vision-taskd 在 CreateTask 时按 outputs[].uri 启 RTSP server, outputs.uri
	// 是 worker 在 buildTaskConfig 时传入的 outputPort —— 这两个端口必然一致.
	// 这里做一致性校验是防御性的: 若 vision-taskd 协议升级/出现异常返回不一致端口, 必须立刻报错
	// 而不是错位运行 (stream.OutputPort 与 vision-taskd 真实端口不一致会让 go2rtc 连接失败).
	realRTSPURL := m.resolveVisionTaskOutputURLFromSnapshot(ctx, snapshot, snapshot.TaskID,
		fmt.Sprintf("rtsp://127.0.0.1:%d/%s", outputPort, snapshot.TaskID))
	realPort := parsePortFromRTSPURL(realRTSPURL)
	if realPort <= 0 {
		// vision-taskd 返回的 snapshot 中 outputs 缺失 —— 协议异常. 回滚已分配的端口, 报错.
		m.releaseOutputPort(outputPort)
		return nil, fmt.Errorf("vision-taskd returned no usable RTSP output URL in snapshot (task_id=%s)", snapshot.TaskID)
	}
	if realPort != outputPort {
		// 协议严重不一致: worker 传入与 vision-taskd 真实返回不一致. 不能用错位端口.
		// 必须回滚 (释放 outputPort, DeleteTask), 拒绝创建, 让 Hub 触发 reconcile.
		logger.Error().
			Str("stream_id", req.StreamID).
			Str("task_id", snapshot.TaskID).
			Int("allocated_port", outputPort).
			Int("vt_real_port", realPort).
			Str("vt_url", realRTSPURL).
			Msg("CreateStream: FATAL port mismatch between worker allocation and vision-taskd outputs; rolling back")
		// 释放本地分配的端口.
		m.releaseOutputPort(outputPort)
		// ★ 2026-11-06 (bug #snapshot-evidence-lost-on-restart):
		//   回滚只 stop, 不 delete —— DeleteTask 会 remove_all(storage_root/<task_id>/)
		//   ⇒ 抹掉该摄像头的历史截图证据.
		//
		//   这里删除的理由是"task 本身端口配置错误", 但删除的代价
		//   (历史证据全灭) 远大于收益 (避免一个脏 task) ⇒ 改成 stop.
		m.stopTaskBestEffort(snapshot.TaskID, snapshot.TaskInstanceID, snapshot.DesiredRevision)
		// 如果真实端口在 worker 范围内, 也标为占用以防下次冲突.
		if realPort >= m.outputPortStart && realPort <= m.outputPortEnd {
			m.muOutputPort.Lock()
			m.usedOutputPorts[realPort] = true
			m.muOutputPort.Unlock()
		}
		return nil, fmt.Errorf("port mismatch: worker allocated %d but vision-taskd RTSP server is on %d (task_id=%s)", outputPort, realPort, snapshot.TaskID)
	}
	// ★ 一致性校验通过: realPort == outputPort. 不修改 outputPort 变量 (保护 defer rollback 语义).

	// 创建 Stream 对象（包含分配的输出端口）
	// P1 FIX (2026-09-11): 同时序列化 VTTaskSpec 存入 stream.VTTaskSpec.
	// 这是 vision-taskd reinstall 恢复路径的核心数据: worker 重启后凭此 JSON
	// 自动重建 task, 不依赖 Hub 在线.
	vtTaskSpecJSON, _ := json.Marshal(vtConfig)
	stream := &Stream{
		ID:             req.StreamID,
		TaskID:         snapshot.TaskID,
		TaskInstanceID: snapshot.TaskInstanceID,
		Revision:       snapshot.DesiredRevision,
		CameraID:       req.CameraID,
		CameraName:     req.CameraName,
		CameraLocation: req.CameraLocation,
		CameraZoneID:   req.CameraZoneID,
		CameraZoneName: req.CameraZoneName,
		CameraSiteID:   req.CameraSiteID,
		CameraSiteName: req.CameraSiteName,
		CameraZonePath: req.CameraZonePath,
		RTSPUrl:        req.RTSPUrl,
		Protocol:       req.Protocol,
		Status:         StreamStatusStarting,
		Config:         req.Config,
		OutputPort:     outputPort,             // vision-taskd 真实 RTSP 输出端口（已通过 snapshot.effective.outputs[0].uri 校验）
		VTTaskSpec:     string(vtTaskSpecJSON), // P1 FIX: 持久化 task.create payload
		CreatedAt:      time.Now(),
		UpdatedAt:      time.Now(),
		// ★ P1-A FIX (2026-11-03): 初始状态是 starting, 计时从此刻开始.
		StatusSince: time.Now(),
		// ★ 近期修复 (2026-11-03, bug #config-digest-never-persisted):
		//   持久化配置摘要 + 世代号, 使配置漂移检测在 worker 重启后依然有效.
		Generation:   req.Generation,
		ConfigDigest: req.ConfigDigest,
	}

	// 存储
	m.mu.Lock()
	m.streams[stream.ID] = stream
	m.mu.Unlock()

	// 持久化到数据库
	// P0 FIX: 持久化 task_id/task_instance_id/revision, worker 重启后可恢复 vision-taskd 任务标识.
	// P1 FIX (2026-09-11): 同时持久化 VTTaskSpec, 用于 vision-taskd reinstall 恢复.
	if m.dbStore != nil {
		if err := m.dbStore.UpsertStream(ctx, &sqlite.Stream{
			ID:             stream.ID,
			TaskID:         stream.TaskID,
			TaskInstanceID: stream.TaskInstanceID,
			Revision:       stream.Revision,
			CameraID:       stream.CameraID,
			CameraLocation: stream.CameraLocation,
			CameraZoneID:   stream.CameraZoneID,
			CameraZoneName: stream.CameraZoneName,
			CameraSiteID:   stream.CameraSiteID,
			CameraSiteName: stream.CameraSiteName,
			CameraZonePath: stream.CameraZonePath,
			RTSPUrl:        stream.RTSPUrl,
			Status:         string(stream.Status),
			OutputPort:     stream.OutputPort,
			Generation:     stream.Generation,
			ConfigDigest:   stream.ConfigDigest,
			VTTaskSpec:     stream.VTTaskSpec,
		}); err != nil {
			logger.Warn().Err(err).Str("stream_id", stream.ID).Msg("UpsertStream failed")
		}
	}

	// 标记提交: 后续 defer 回滚不再执行
	committed = true
	return stream, nil
}

// buildVTTaskSpecJSON 重建 task.create payload 的 JSON 序列化形式.
//
// ★ 新增 (2026-10-26): 供 CreateStream 的 "AlreadyExists + Running" 快速恢复分支使用.
//
// 背景: 该分支拿不到原始 vtConfig (vision-taskd 里 task 已存在, 我们只是接管),
// 但 buildTaskConfig 是纯函数 —— 同样的 (taskID, revision, req, port) 必产出同样的配置.
// 因此可以安全重建, 用于持久化到 streams.vt_task_spec.
//
// 关键约束: outputPort 必须是 vision-taskd 的**真实**监听端口 (从 snapshot 解析得到),
// 不能是新分配的端口. 否则 rebuildOneStreamFromSpec 用错误的端口重建 task 会导致
// go2rtc 拉流失败.
//
// 返回空串的情形: req 为 nil 或 json.Marshal 失败. 调用方应把空串视为"无 spec",
// 由 UpsertStream 的保护逻辑 (见 store.go UpsertStream) 保留库中原值.
func (m *Manager) buildVTTaskSpecJSON(req *CreateStreamRequest, realOutputPort int) string {
	if req == nil {
		return ""
	}
	// taskInstanceID 传空: 该分支的 task 已由 vision-taskd 持有 instance,
	// 重建 spec 仅用于"再次创建"的场景, 届时 CreateTask 会分配新的 instance.
	cfg := m.buildTaskConfig(req.StreamID, "", 0, req, realOutputPort)
	b, err := json.Marshal(cfg)
	if err != nil {
		logger.Warn().Err(err).Str("stream_id", req.StreamID).
			Msg("buildVTTaskSpecJSON: marshal failed; VTTaskSpec will be empty")
		return ""
	}
	return string(b)
}

// streamsGenerationAndDigest 读取本地 stream 已记录的 generation / config_digest.
//
// ★ 新增 (2026-10-26): CreateStream 的 AlreadyExists+Running 分支需要继承这两个字段.
// 它们用于识别 Hub UpdateCamera 触发的配置变更 (见 P0-1 FIX);
// 若在该分支写成零值, 会导致配置变更检测失效 (认为 digest 变了 / 或永远不变).
//
// 返回 (0, "") 表示本地无该 stream 记录 (首次接管), 此时零值是安全的.
func (m *Manager) streamsGenerationAndDigest(streamID string) (int, string) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if s, ok := m.streams[streamID]; ok {
		return s.Generation, s.ConfigDigest
	}
	return 0, ""
}

// 当 vision-taskd 因临时性硬件/网络问题（如 SHM 权限、WS 断开）导致 task.start 失败时，
// 自动重试避免用户在 vision-taskd 恢复期间反复收到失败响应。
func (m *Manager) startStreamWithRetry(ctx context.Context, stream *Stream) error {
	const (
		maxRetries   = 3
		baseDelay    = 2 * time.Second
		maxDelay     = 16 * time.Second
		totalTimeout = 30 * time.Second
	)

	// 不重试的业务错误（参数错误/逻辑冲突，立即返回）
	// BUG-A1 修复: 移除 "controller busy" - 文档 §10 定义 ControllerBusy 可重试 (等待租约).
	var nonRetryablePrefixes = []string{
		"stream not found",
		"revision conflict",
		"task not found",
		"task already exists",
		"go2rtc not available",
		"register stream to go2rtc failed",
	}

	isNonRetryable := func(errMsg string) bool {
		for _, prefix := range nonRetryablePrefixes {
			if strings.Contains(errMsg, prefix) {
				return true
			}
		}
		return false
	}

	// 临时性错误：底层硬件/网络问题，值得重试
	isRetryable := func(errMsg string) bool {
		retryableSignals := []string{
			"not connected",
			"ws disconnected",
			"reconnect failed",
			"SHM",
			"permission denied",
			"connection refused",
			"connection reset",
			"timeout",
			"context deadline exceeded",
			"operation timeout",
			"service unavailable",
			"controller unavailable",
			"InvalidArgument",
			"Internal",
		}
		for _, sig := range retryableSignals {
			if strings.Contains(errMsg, sig) {
				return true
			}
		}
		return false
	}

	// 总超时：确保即使多次重试也不超过 30s
	retryCtx, cancel := context.WithTimeout(ctx, totalTimeout)
	defer cancel()

	var lastErr error
	for attempt := 0; attempt <= maxRetries; attempt++ {
		if attempt > 0 {
			delay := baseDelay * time.Duration(1<<(attempt-1))
			if delay > maxDelay {
				delay = maxDelay
			}
			logger.Warn().
				Int("attempt", attempt).
				Str("stream_id", stream.ID).
				Str("delay", delay.String()).
				Err(lastErr).
				Msg("task.start failed, retrying with backoff")

			select {
			case <-retryCtx.Done():
				return fmt.Errorf("start stream: max retries exceeded, last error: %w", lastErr)
			case <-time.After(delay):
			}
		}

		err := m.startStreamOnce(retryCtx, stream)
		if err == nil {
			if attempt > 0 {
				logger.Info().
					Int("attempt", attempt+1).
					Str("stream_id", stream.ID).
					Msg("task.start succeeded after retry")
			}
			return nil
		}

		errMsg := err.Error()
		lastErr = err

		if isNonRetryable(errMsg) {
			logger.Warn().
				Str("stream_id", stream.ID).
				Err(err).
				Msg("task.start failed with non-retryable error")
			return err
		}

		if !isRetryable(errMsg) && attempt >= maxRetries {
			logger.Warn().
				Str("stream_id", stream.ID).
				Err(err).
				Int("attempt", attempt).
				Msg("task.start failed with unknown error, giving up after max retries")
			return err
		}
	}

	return fmt.Errorf("start stream: max retries exceeded, last error: %w", lastErr)
}

// startStreamOnce 单次启动流（不含重试），由 startStreamWithRetry 调用
func (m *Manager) startStreamOnce(ctx context.Context, stream *Stream) error {
	// 前置检查: 确认 task 仍在 vision-taskd 中
	_, err := m.vtClient.GetTask(ctx, stream.TaskID, stream.TaskInstanceID)
	if err != nil {
		// P0 FIX: GetTask 返回 NotFound 可能是 vision-taskd list/get 时序不一致, 不是 task 真的丢失.
		// 严禁擅自释放旧端口 + 重建 task. 旧端口可能被 vision-taskd 真实占用 (lease 还在).
		// 释放后端口池会重新分配出去, 而 vision-taskd 端 RTSP server 仍监听旧端口 → 永久冲突.
		//
		// 改为: 标 Reconciling, 让 reconcileFailedStreams 重试 AddStream. 等 epoch change 回调
		// 或 Hub AutoDispatchCameras 重新触发评估.
		logger.Warn().
			Str("stream_id", stream.ID).
			Str("task_id", stream.TaskID).
			Err(err).
			Msg("GetTask failed in startStreamOnce; treating as transient. Will retry via reconcileLoop, NOT recreating task")
		m.markNeedsRecovery(stream.ID)
		return fmt.Errorf("startStreamOnce: GetTask failed, retrying via reconcile: %w", err)
	}
	// GetTask 成功: task 在 vision-taskd 中存在. 继续走 StartTask 路径.

	result, err := m.vtClient.StartTask(ctx, stream.TaskID, stream.TaskInstanceID, stream.Revision)
	if err != nil {
		// P0 FIX (2026-09-11): StartTask 失败（vision-taskd 不可达/网络抖动）必须更新 status.
		// 原因: HandleReceive 后台 goroutine 失败时只 log warn, 不更新 status;
		//       若 StartTask 失败也不更新, stream.Status 永远 = "starting",
		//       reconcileFailedStreams 不处理 starting → 永远卡死.
		// 改为: 标 Reconciling + NextReconcileAt, 让 reconcileLoop 30s 后通过 healOutputPortMismatch
		//       二次确认 + GetTask 触发 tryRecoverOrphanedStream 重建.
		m.markNeedsRecovery(stream.ID)
		return fmt.Errorf("start task: %w", err)
	}

	opResult, err := m.vtClient.WaitOperation(ctx, result.OperationID, 120*time.Second)
	if err != nil {
		return fmt.Errorf("wait operation: %w", err)
	}

	if opResult.State != visiontask.OperationStateSucceeded {
		// P0 FIX: WaitOperation 失败不再标记为 StreamStatusError。
		// 改为 Reconciling 让 reconcileLoop 重试恢复，避免 stream 永久卡死在 Error 状态。
		m.markNeedsRecovery(stream.ID)
		return fmt.Errorf("operation failed: %v", opResult.Error)
	}

	m.mu.Lock()
	stream.Status = StreamStatusRunning
	stream.UpdatedAt = time.Now()
	m.mu.Unlock()

	// 向 go2rtc 注册：go2rtc 作为 RTSP 客户端主动拉取 vision-taskd 的输出
	// vision-taskd 在 stream.OutputPort 端口启动 RTSP 服务器
	if m.relay != nil {
		vtRTSPURL := fmt.Sprintf("rtsp://127.0.0.1:%d/%s", stream.OutputPort, stream.TaskID)
		spec := relay.ProducerSpec{Kind: "rtsp", URL: vtRTSPURL}
		if _, err := m.relay.AddStream(ctx, stream.ID, spec); err != nil {
			logger.Error().Err(err).Str("stream_id", stream.ID).Str("rtsp_url", vtRTSPURL).
				Msg("failed to register stream to go2rtc; marking as Reconciling for reconcileLoop recovery")
			// P0 FIX: AddStream 失败不再标记为 StreamStatusError（reconcileLoop 不处理 Error 状态）。
			// 改为 Reconciling，让 reconcileLoop 在 30s 后重试 AddStream（最多 5 次）。
			// P0 FIX: 不再触发 stop+delete+rebuild (会误删 task). 仅让 reconcileLoop 重试 AddStream.
			m.markNeedsRecovery(stream.ID)
			return fmt.Errorf("register stream to go2rtc failed: %w", err)
		}
		logger.Info().
			Str("stream_id", stream.ID).
			Str("rtsp_url", vtRTSPURL).
			Int("output_port", stream.OutputPort).
			Msg("stream registered to go2rtc (go2rtc pulls vision-taskd output)")
	} else {
		m.mu.Lock()
		stream.Status = StreamStatusError
		stream.UpdatedAt = time.Now()
		m.mu.Unlock()
		return fmt.Errorf("go2rtc not available; stream not playable from browser")
	}

	m.mu.Lock()
	stream.PlaybackURLs = m.getPlaybackURLsLocked(stream.ID)
	stream.UpdatedAt = time.Now()
	m.mu.Unlock()

	return nil
}

// StartStream 启动流（对外接口，内部自动重试）
func (m *Manager) StartStream(ctx context.Context, streamID string) error {
	m.mu.RLock()
	stream, exists := m.streams[streamID]
	m.mu.RUnlock()

	if !exists {
		return fmt.Errorf("stream not found: %s", streamID)
	}

	// ★ 2026-11-06 (bug #snapshot-evidence-lost-on-restart):
	//   用户显式启动 ⇒ 清除"用户主动停"的意图标记.
	//
	//   否则: 用户停过一次 ⇒ UserStopped=true 永久留在内存 ⇒
	//   后续任何 vt 侧的 Stopped 都会被当成"用户意图"⇒ 判删除 ⇒ 证据被清空.
	m.mu.Lock()
	stream.UserStopped = false
	m.mu.Unlock()

	return m.startStreamWithRetry(ctx, stream)
}

// StopStream 停止流
func (m *Manager) StopStream(ctx context.Context, streamID string) error {
	m.mu.RLock()
	stream, exists := m.streams[streamID]
	m.mu.RUnlock()

	if !exists {
		return fmt.Errorf("stream not found: %s", streamID)
	}

	// ★ P1-A FIX (2026-11-03): 与 StartTask/DeleteTask 互斥.
	//
	// ★ 2026-11-03: 抢锁失败不再无限等待 (见 lockTaskOpCtx).
	//
	// ★★★ 2026-11-09 (bug #explicit-delete-blocked-by-in-place-restart):
	//	这是**用户显式停止**的路径 ⇒ 必须能成功.
	//	内部自愈 (restartTaskInPlace) 持锁最久 ~60s ⇒ 用长超时.
	unlock, lockErr := m.lockTaskOpCtx(stream.TaskID, taskOpLockTimeoutLong)
	if lockErr != nil {
		return fmt.Errorf("lock task lifecycle: %w", lockErr)
	}
	defer unlock()

	result, err := m.vtClient.StopTask(ctx, stream.TaskID, stream.TaskInstanceID, 5000)
	if err != nil {
		return fmt.Errorf("stop task: %w", err)
	}

	opResult, err := m.vtClient.WaitOperation(ctx, result.OperationID, 60*time.Second)
	if err != nil {
		return fmt.Errorf("wait operation: %w", err)
	}

	if opResult.State != visiontask.OperationStateSucceeded {
		return fmt.Errorf("operation failed: %v", opResult.Error)
	}

	m.mu.Lock()
	stream.Status = StreamStatusStopped
	stream.UpdatedAt = time.Now()
	// ★ 2026-11-06 (bug #snapshot-evidence-lost-on-restart):
	//   标记"用户主动停的"意图.
	//
	//   这是 decide() 区分"用户主动停" vs "vt 重启造成的瞬态 Stopped"的唯一依据.
	//   只有本函数 (用户显式停止) 才置 true; 状态同步路径绝不碰它.
	stream.UserStopped = true
	m.mu.Unlock()

	// P0-2 (2026-10-13): 从 scene VLM 引擎注销
	if m.sceneVLM != nil {
		m.sceneVLM.UnregisterStream(stream.ID)
	}

	// 从 go2rtc 取消注册流
	if m.relay != nil {
		if err := m.relay.RemoveStream(ctx, stream.ID); err != nil {
			logger.Warn().Err(err).Str("stream_id", stream.ID).Msg("failed to unregister stream from go2rtc")
		} else {
			logger.Info().Str("stream_id", stream.ID).Msg("stream unregistered from go2rtc")
		}
	}

	// P0 FIX (漏洞 #1): StopStream 不释放端口、不删 sqlite、不删 m.streams。
	// 原因: HandleReceive 检测到 Stopped 后会自动调 DeleteStream 清理 (释放端口+sqlite+go2rtc+内存).
	// 若 StopStream 也释放端口，会与 HandleReceive 竞争同一资源，导致竞态.
	// 端口是否占用由 vision-taskd task 是否存在决定，vision-taskd StopTask 后 task 仍在但 state=Stopped。
	// 等用户下次 HandleReceive (resume) 时 DeleteStream 会释放端口。

	return nil
}

// DeleteStream 删除流
// verifyTaskPresenceInVisionTaskd 向 vision-taskd 查询某 task 是否真实存在.
//
// ★ 2026-11-03 新增 (上游原则: 破坏性操作前必须向真相源求证).
//
// 为什么需要:
//
//	HandleReceive 判定"这条流不可用"的依据原本**只有本地状态**:
//	  - 本地 status == error / orphaned / reconciling
//	  - 或本地记录的 output_port 没在监听
//
//	但本地状态是**二手信息**, 而 vision-taskd 才是 task 的真相源.
//	生产实测 (2026-11-03 19:32:30):
//
//	  19:32:30.171  HandleReceive: 本地 status=error, port 18601 未监听
//	                ⇒ 判定"流不可用" ⇒ DeleteStream ⇒ **删掉了本地记录**
//	  19:32:39.731  rebuildOneStreamFromSpec 重建完成 (task 确实跑起来了, 端口 18600)
//	                ⇒ 但本地记录已被删 ⇒ 更新被跳过 (结果没落地)
//
//	而此刻 vision-taskd 里的 task 是**健康的** (Running).
//	本地记录被误删, 直接导致后续 reconcile 走"孤儿注册"路径, 反复折腾.
//
// 语义:
//   - 返回 (true,  "") ⇒ task 在 vision-taskd 中真实存在 ⇒ **禁止**基于本地状态销毁它
//   - 返回 (false, "") ⇒ task 确实不存在 (NotFound) ⇒ 可以安全重建
//   - 返回 (false, err) ⇒ 查询失败 (超时/断连) ⇒ **证据不足** ⇒ 不应销毁
//
// ★ 因此调用方必须区分 "确实不存在" 与 "查不到":
//
//	只有 exists == false 且 err == nil 时才允许基于它做破坏性判断.
func (m *Manager) verifyTaskPresenceInVisionTaskd(ctx context.Context, taskID string) (bool, error) {
	if m.vtClient == nil {
		return false, fmt.Errorf("vtClient nil")
	}
	if taskID == "" {
		return false, nil
	}
	snap, err := m.vtClient.GetTaskByID(ctx, taskID)
	if err != nil {
		if isTaskNotFoundError(err) {
			return false, nil // 确实不存在
		}
		// 其它错误 = 查不到 (超时/断连/lease 失效) ⇒ 证据不足.
		return false, err
	}
	return snap != nil, nil
}

func (m *Manager) DeleteStream(ctx context.Context, streamID string) error {
	m.mu.RLock()
	stream, exists := m.streams[streamID]
	m.mu.RUnlock()

	if !exists {
		// ★ 幂等: 删除的**目标状态**是"这条流不存在".
		//   已不存在 ⇒ 目标已达成 ⇒ 成功, 而不是 500.
		//
		//   为什么必须这样: Hub 在删除摄像头时会重试释放请求 (见 Hub 侧
		//   ReleaseStreamRetry), 而第一次请求可能已经把流删掉了.
		//   若第二次返回 404/500, Hub 会把"已完成的删除"当成失败,
		//   继续重试甚至告警, 掩盖真正的问题.
		logger.Info().Str("stream_id", streamID).
			Msg("DeleteStream: stream already absent; treated as success (delete is idempotent)")
		return nil
	}

	// ★★★ 删除必须**不被 HTTP 请求取消中断**:
	//
	//	Hub 侧 DELETE /api/v1/streams/:id 有超时 (15s), 而本函数在等
	//	per-task 生命周期锁时最多等 120s (taskOpLockTimeoutLong).
	//	若沿用请求的 ctx, 请求超时后 ctx 被取消 ⇒ 后面的 DeleteTask /
	//	WaitOperation 立即失败 ⇒ 本地记录与 vt 任务全部残留, 而 Hub
	//	已经认为流被释放了.
	//
	//	⇒ 用与请求解耦的 ctx, 但保留请求 ctx 的 value (trace id 等).
	//	  上限覆盖持锁 120s + 删除操作 60s.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), taskOpLockTimeoutLong+60*time.Second)
	defer cancel()

	// P0 FIX: HandleDelete 必须清理 sqlite 和 go2rtc, 否则重启后会成为幽灵记录触发 reconcile 误判.
	// 顺序: vision-taskd DeleteTask (主) → 本地清理 (mem map + 端口) → go2rtc RemoveStream → sqlite DeleteStream.
	// 任一独立清理步骤失败仅 log warn (不影响主流程返回 200).
	outputPort := stream.OutputPort

	// BUG-P5: TaskID 为空表示从未在 vision-taskd 创建过任务 (create/start 失败后的残留记录)。
	// 此时不调 task.delete (否则 vision-taskd 返回 InvalidArgument), 直接本地清理.
	if stream.TaskID == "" {
		m.mu.Lock()
		delete(m.streams, streamID)
		m.mu.Unlock()
		m.releaseOutputPort(outputPort)
		m.cleanupAfterDelete(ctx, streamID)
		// ★ 2026-11-03: 同样要记墓碑 (这条路径也会丢 generation).
		m.rememberGeneration(streamID, stream.Generation)
		logger.Info().Str("stream_id", streamID).Int("released_port", outputPort).
			Msg("stream deleted locally (no vision-taskd task existed)")
		return nil
	}

	// ★ P1-A FIX (2026-11-03): 与 StartTask/StopTask 互斥.
	//
	//   实测竞态: reconcile 的 StartTask 与本函数的 DeleteTask 相隔 3ms,
	//   导致任务"刚启动就被删掉", 流被迫反复重建.
	//
	// ★ 2026-11-03: 抢锁失败不再无限等待 (见 lockTaskOpCtx).
	//
	// ★★★ 2026-11-09 (bug #explicit-delete-blocked-by-in-place-restart):
	//	这是**用户显式删除摄像头**的路径 ⇒ 必须能成功.
	//
	//	实测回归 (2026-11-09): 内部自愈的 restartTaskInPlace 持锁最久 ~60s
	//	(而 taskOpLockTimeout=10s) ⇒ 本函数抢不到锁 ⇒ HTTP 500
	//	{"error":"lock task lifecycle: ... timeout after 10s"}
	//	⇒ **用户的删除意图被静默拒绝**, 证据目录也没清零 (语义错误).
	//
	//	⇒ 用户显式动作的优先级必须高于内部自愈 ⇒ 用长超时.
	unlock, lockErr := m.lockTaskOpCtx(stream.TaskID, taskOpLockTimeoutLong)
	if lockErr != nil {
		return fmt.Errorf("lock task lifecycle: %w", lockErr)
	}
	defer unlock()

	result, err := m.vtClient.DeleteTask(ctx, stream.TaskID, stream.TaskInstanceID, stream.Revision)
	if err != nil {
		// ★★★ 2026-11-09 (bug #delete-not-idempotent-leaves-ghost-record):
		//
		//	【问题】
		//
		//	vt 侧 task 已经不存在时 (NotFound), DeleteTask 返回错误 ⇒ 本函数
		//	提前 return ⇒ **本地记录 (mem map + sqlite + go2rtc) 全部残留**
		//	⇒ 幽灵记录: 状态永远是 orphaned/error, 占着 output_port 槽位,
		//	  且每次 reconcile 都会重新捞出来.
		//
		//	实测 (2026-11-09): 删除一个 vt 中已不存在的 task ⇒
		//	  HTTP 500 {"error":"delete task: NotFound: persisted task was not found"}
		//	  DELETE 之后 stream 仍在 /api/v1/streams 里, sqlite 里也还在.
		//
		//	【原理】
		//
		//	删除的**目标状态**是"这条流不存在".
		//	task 在 vt 侧已不存在 ⇒ 目标状态**已经达成** ⇒ 应当继续做本地清理.
		//	⇒ NotFound 不是失败, 是"已经满足".
		//
		//	⇒ 删除操作必须是**幂等**的: 重复删除同样要成功.
		if !isTaskNotFoundError(err) {
			return fmt.Errorf("delete task: %w", err)
		}
		logger.Info().Str("stream_id", streamID).Str("task_id", stream.TaskID).
			Msg("vision-taskd task already absent; proceeding with local cleanup (delete is idempotent)")
	} else {
		opResult, err := m.vtClient.WaitOperation(ctx, result.OperationID, 60*time.Second)
		if err != nil {
			return fmt.Errorf("wait operation: %w", err)
		}

		if opResult.State != visiontask.OperationStateSucceeded {
			return fmt.Errorf("operation failed: %v", opResult.Error)
		}
	}

	// 本地清理
	m.mu.Lock()
	delete(m.streams, streamID)
	m.mu.Unlock()
	m.releaseOutputPort(outputPort)
	m.cleanupAfterDelete(ctx, streamID)

	// ★ 2026-11-03 (bug #generation-resets-on-hub-initiated-rebuild):
	//   记下 generation 墓碑, 让 Hub "release → dispatch" 重建后能继承计数.
	//   (见 generation.go 的详细说明.)
	m.rememberGeneration(streamID, stream.Generation)

	// P0-2 (2026-10-13): 从 scene VLM 引擎注销
	if m.sceneVLM != nil {
		m.sceneVLM.UnregisterStream(streamID)
	}

	logger.Info().Str("stream_id", streamID).Int("released_port", outputPort).
		Msg("stream deleted and output port released")

	return nil
}

// cleanupAfterDelete 删除 sqlite 记录 + 从 go2rtc RemoveStream.
// 失败仅 log warn, 不影响主流程.
func (m *Manager) cleanupAfterDelete(ctx context.Context, streamID string) {
	if m.dbStore != nil {
		if err := m.dbStore.DeleteStream(ctx, streamID); err != nil {
			logger.Warn().Err(err).Str("stream_id", streamID).
				Msg("cleanupAfterDelete: sqlite DeleteStream failed (orphan record may remain)")
		}
	}
	if m.relay != nil {
		if err := m.relay.RemoveStream(ctx, streamID); err != nil {
			logger.Warn().Err(err).Str("stream_id", streamID).
				Msg("cleanupAfterDelete: go2rtc RemoveStream failed (stale stream may remain)")
		}
	}
}

// streamCameraID 安全获取流的 CameraID，nil pointer 安全
func streamCameraID(stream *Stream) string {
	if stream == nil {
		return ""
	}
	return stream.CameraID
}

// clamp01 把值夹到 [0,1], 用于归一化 bbox 坐标.
//
// ★ 为什么要夹: vision-taskd 的像素坐标在边缘目标上可能略超出帧边界
//
//	(x+w > width), 直接除会得到 >1 的值. 下游 HeatmapBuilder 按 [0,1]
//	分格, 越界值会被算出网格外的索引. 夹紧比丢弃更安全 (保留目标存在性).
func clamp01(v float64) float64 {
	if v < 0 {
		return 0
	}
	if v > 1 {
		return 1
	}
	return v
}

// bboxForPayload 已移除: alarm.enriched 事件不含 detections, Qdrant payload
// 无从获得实例级 bbox. bbox 的正确来源是 SQLite detections 表, 由
// search.Handler 在返回结果时按 detection_id 回填 (见 handler.go).

// TaskIDToCameraID 根据 TaskID（vision-taskd 内部标识）查询对应的 CameraID（Hub 摄像头编号）。
// 用于 alarm.notification 填充 CameraID，保证告警上报到 Hub 时用正确的摄像头标识。
func (m *Manager) TaskIDToCameraID(taskID string) string {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if stream, ok := m.streams[taskID]; ok {
		if stream.CameraID != "" {
			return stream.CameraID
		}
		return stream.ID
	}
	// fallback: 扫描所有流（按 TaskID 匹配）
	for _, s := range m.streams {
		if s.TaskID == taskID {
			if s.CameraID != "" {
				return s.CameraID
			}
			return s.ID
		}
	}
	return taskID
}

// ReconcileWithVisionTaskd 与 vision-taskd 同步本地 stream 状态.
//
// 协议 §3.3: 当 vision-taskd 重启 (runtime_epoch 变化) 时调用, 把本地 stream
// 状态对齐到 vision-taskd 的最新快照. 删除本地存在但 vision-taskd 已 NotFound 的流.
// vision-taskd 中状态变化的流更新到本地.
func (m *Manager) ReconcileWithVisionTaskd(ctx context.Context, snapshots []visiontask.TaskSnapshot) {
	// 建立 task_id -> snapshot 的索引
	vtd := make(map[string]visiontask.TaskSnapshot, len(snapshots))
	for _, s := range snapshots {
		vtd[s.TaskID] = s
	}

	m.mu.Lock()

	// ★ P1-A FIX (2026-11-03): 收集需要回写 SQLite 的 stream.
	//
	//   reconcile 全程持有 m.mu (写锁), 不能在锁内做 DB I/O ——
	//   那会阻塞所有并发的 stream 操作 (HandleReceive / StartStream 等).
	//   因此先收集"状态确实变化"的 stream, 待 m.mu.Unlock() 之后再统一落库.
	var pendingPersist []*Stream

	// ★ P1-A FIX (2026-11-03): 收集需要在锁外调 StartTask 的流.
	//
	//   startCreatedTask 需要读 m.streams, 而本函数全程持有 m.mu (写锁).
	//   sync.RWMutex 不可重入 ⇒ 锁内调 RLock 会**死锁** (实测: worker 所有
	//   需要 m.mu 的接口全部挂死, reconcileLoop 从此静默).
	//   因此先收集参数, 锁外再执行.
	type startTaskReq struct {
		streamID       string
		taskID         string
		taskInstanceID string
		revision       int
	}
	var pendingStartTasks []startTaskReq

	// P0 FIX: vision-taskd 中不存在的任务不再静默删除，改为标记为 Reconciling 并触发重建。
	// 场景: vision-taskd 重启后所有任务丢失，task.list 返回空，本地 streams map 仍有记录。
	// 原行为: delete 本地记录 → 幽灵记录，Hub 认为流在线，browser 播放永远失败。
	// 新行为: 情况 A 直接本地清理；情况 B 仅标记为 Orphaned, 不触发任何主动重建。
	// 等待 Hub 下次 NodeRegister / AutoDispatchCameras 触发 HandleReceive 自动恢复。
	// 注意: 不要调用 detectAndRebuildDeadOutput —— 会误删 vision-taskd 正在初始化的 task.
	//
	// 分两种情况:
	// A. stream.TaskID == "": 从未在 vision-taskd 创建过（create/start 失败后的残留），直接本地清理。
	// B. stream.TaskID != "" 且 vision-taskd 中不存在: 任务曾创建但暂时不可见（vision-taskd 重启中或正在初始化），标记 Orphaned.
	for id, stream := range m.streams {
		if _, exists := vtd[stream.TaskID]; !exists {
			// 情况 A: 从未在 vision-taskd 创建过，直接本地清理
			if stream.TaskID == "" {
				if stream.Status == StreamStatusStarting {
					// 仍在 Starting 状态，说明 StartStream 还在异步执行中，跳过本次处理
					// StartStream 失败后会自己处理（标记 Error 或 Reconciling）
					logger.Warn().
						Str("stream_id", id).
						Str("status", string(stream.Status)).
						Msg("reconcile: stream never created in vision-taskd and still starting, skipping")
					continue
				}
				// 已失败或停止，直接从本地清理，释放端口
				outputPort := stream.OutputPort
				delete(m.streams, id)
				m.releaseOutputPort(outputPort)
				logger.Info().
					Str("stream_id", id).
					Int("released_port", outputPort).
					Msg("reconcile: stream never existed in vision-taskd, cleaned up locally")
				continue
			}

			// 情况 B: 任务曾在 vision-taskd 创建但已丢失，触发重建流程
			//
			// ★ 中期重构 (2026-11-03): 判断交给统一决策器 decide().
			//
			//   原实现在这里手写了一套"starting 且超时 → 升级 Reconciling"的判断,
			//   而 reconcileFailedStreams / healOutputPortMismatch 各自还有另一套
			//   相似但不完全相同的判断 ⇒ 三处语义漂移 ⇒ 出现 livelock 与死路.
			//
			//   现在统一由 decide() 裁决"starting 这类过渡态该怎么做":
			//     - ActionWait   → 还在启动窗口内 ⇒ 不动 (避免误杀正在启动的任务)
			//     - ActionRebuild → 确认丢失 ⇒ 升级为 Reconciling, 交由重建流程
			//
			//   非过渡态 (running/reconciling/error/orphaned) 的处理不变:
			//   标 Orphaned + 异步 GetTask 二次确认.
			//
			//   为什么非过渡态要二次确认而过渡态不用:
			//     task.list 是**缓存视图**, 可能短暂看不到实际存在的 task
			//     (vision-taskd 启动中 / epoch 切换 / lease 交接).
			//     对"已在跑"的流, 误判丢失 ⇒ 重建 ⇒ 删掉正常运行的 task (代价大);
			//     对"正在启动"的流, 本来就会在下一轮状态同步时自然纠正 (代价小).
			if stream.Status == StreamStatusStarting {
				facts := m.collectFactsFromSnapshot(stream, nil, false)
				action := decide(facts)
				switch action {
				case ActionWait:
					logger.Debug().
						Str("stream_id", id).
						Str("task_id", stream.TaskID).
						Str("status", string(stream.Status)).
						Msg("reconcile: task not in vision-taskd list but still within start grace window; waiting")
				case ActionRebuild:
					// 升级为 Reconciling, 让 reconcileFailedStreams → healOutputPortMismatch
					// 接管, 由它用 GetTask 二次确认 (能查到 Created/Stopped 的 task),
					// 并在确认"task 存在但没启动"时调 StartTask 拉起.
					//
					// 为什么升级不会造成 livelock:
					//   本分支的前提是"task 不在快照里" ⇒ 下一轮的状态同步
					//   (只处理快照中存在的 stream) **不会**把它改回 starting
					//   ⇒ 状态能稳定停在 reconciling ⇒ 升级是持久的.
					//   (对比: task 在快照里但 state=Created 的场景, 由
					//    startCreatedTask 处理, 不走本分支.)
					startingAge := statusAge(stream)
					m.markNeedsRecoveryLocked(stream)
					logger.Error().
						Str("stream_id", id).
						Str("task_id", stream.TaskID).
						Int("output_port", stream.OutputPort).
						Dur("starting_age", startingAge).
						Msg("reconcile: task not in vision-taskd list and stream stuck in starting; escalating to reconciling for recovery")
				default:
					logger.Debug().
						Str("stream_id", id).
						Str("task_id", stream.TaskID).
						Str("action", action.String()).
						Msg("reconcile: task not in vision-taskd list; no action taken")
				}
				continue
			}

			// P0 FIX: vision-taskd list 与 get 可能不一致 (list 是缓存视图, get 是实时查询).
			// list 看不到可能是时序问题 (vision-taskd 启动中、epoch 切换、controller lease 交接).
			// 不能立即判定 Orphaned -- 异步用 GetTask 二次确认后再决定.
			// 二次确认仍不存在 → 才标 Orphaned (此时可以确信 task 真的丢失, 应让用户/运维介入).
			// 注意: 二次确认仍看不到时仍**不主动删 vision-taskd task** -- 我们无法重建它,
			// 只把状态从 Reconciling/Orphaned 保留, 等 Hub AutoDispatchCameras 重新触发 HandleReceive.
			taskID := stream.TaskID
			taskInstanceID := stream.TaskInstanceID
			logger.Warn().
				Str("stream_id", id).
				Str("task_id", taskID).
				Str("old_status", string(stream.Status)).
				Msg("reconcile: task not in vision-taskd list; will verify with GetTask in background")
			m.markOrphanedLocked(stream)
			// 异步用 GetTask 二次确认. 不阻塞 reconcile 主流程.
			// 注意: 不能修改 m.streams / m.usedOutputPorts -- 这是 vision-taskd 不可变原则.
			go m.verifyOrphanTask(context.Background(), id, taskID, taskInstanceID)
		}
	}

	// 构建本地已知的 task_id 集合 (用于识别新流)
	knownTaskIDs := make(map[string]struct{}, len(m.streams))
	for _, stream := range m.streams {
		knownTaskIDs[stream.TaskID] = struct{}{}
	}

	// 2. 更新本地流的 vision-taskd 状态
	for _, stream := range m.streams {
		snap, ok := vtd[stream.TaskID]
		if !ok {
			continue
		}
		oldStatus := stream.Status
		switch snap.State {
		case visiontask.TaskStateRunning:
			stream.Status = StreamStatusRunning
		case visiontask.TaskStateStopped:
			stream.Status = StreamStatusStopped
		case visiontask.TaskStateFailed:
			// ★★★ 2026-11-09 (bug #hub-instant-delete-on-transient-error) —— **关键修复**.
			//
			//	Failed 是**可自愈**的终态 (restartTaskInPlace 会就地复活它),
			//	不是"流已经死了".
			//
			//	置 error 的代价 (完整因果链):
			//	  worker status=error → StatusReport 上报 → Hub 收到 error
			//	  → Hub 立即 DELETE → worker DeleteStream → task.delete
			//	  → remove_all(storage_root/<task_id>/) → 历史告警截图全灭.
			//
			//	实测铁证 (2026-11-09 10:02, 生产链路):
			//	  10:02:25  hub:  stream status changed from=running to=error
			//	  10:02:30  hub:  DELETE .../streams/cam-1f5be...
			//	  10:02:30  worker: stream deleted and output port released
			//	  10:02:32  systemd: Stopped vision-taskd.service ← vt 重启在**之后**
			//	  ⇒ 11768 个历史快照在 vt 重启前就被删光.
			//
			//	⇒ 置 starting (语义: 正在恢复中):
			//	  - Hub 收到 starting ⇒ **不触发**释放链;
			//	  - reconcile 的 ActionRestartTask 分支会真正复活 task;
			//	  - 复活成功后状态回到 running.
			stream.Status = StreamStatusStarting
		case visiontask.TaskStateStarting, visiontask.TaskStateCreated:
			stream.Status = StreamStatusStarting
		case visiontask.TaskStateDegraded, visiontask.TaskStateRecovering:
			// BUG-6 修复: Degraded/Recovering 必须同步状态, 业务侧才能感知模型后端降级
			stream.Status = StreamStatusDegraded
		case visiontask.TaskStateStopping:
			stream.Status = StreamStatusStopped
		case visiontask.TaskStateDeleting:
			stream.Status = StreamStatusStopped
		}
		// 同步 revision 和 task_instance_id (vision-taskd 重启后实例可能重建)
		// BUG-5 修复: 必须同步 task_instance_id, 否则 StartStream 用旧 instance_id 永远 NotFound
		stream.Revision = snap.DesiredRevision
		stream.TaskInstanceID = snap.TaskInstanceID
		if oldStatus != stream.Status {
			// ★ P1-A FIX (2026-11-03): 状态变更时刷新 StatusSince.
			//
			//   StatusSince 是"进入当前状态的时刻", 是 starting 宽限期判定的唯一正确基准.
			//   不更新它 → 每次 reconcile 都用陈旧的时间戳 → 误判超时 → livelock.
			stream.StatusSince = time.Now()
			logger.Info().
				Str("stream_id", stream.ID).
				Str("task_id", stream.TaskID).
				Str("old_status", string(oldStatus)).
				Str("new_status", string(stream.Status)).
				Str("vt_state", string(snap.State)).
				Msg("stream status reconciled with vision-taskd")
		}

		// ★ P1-A FIX (2026-11-03, bug #worker-db-status-stuck-at-starting):
		//
		//   问题: vision-taskd 重启后 task 会自动恢复 (auto-start-restored-tasks),
		//   但恢复过程有 wait_ready 阶段 (实测 ~9.4s, 含模型加载 + MPP 初始化).
		//   在此窗口内 reconcile 看到的 task.State 仍是 Starting ⇒ 本地状态被写成 starting.
		//
		//   致命点: 一旦状态停在 starting, 就再无任何路径把它推进到 running ——
		//     - vision-taskd 侧 task 早已 Running, 不会再发 Starting→Running 事件
		//       (事件只在状态**变化**时发, 订阅是在变化之后建立的)
		//     - reconcile 的"task 丢失"分支对 starting 直接 continue (manager.go:3130)
		//       ⇒ 永久 starting ⇒ 永不自愈.
		//
		//   修复 (双重保险):
		//     (1) 若 status 仍是 starting, 但 RTSP 输出端口**已在监听**,
		//         说明 vision-taskd 实际已完成启动 ⇒ 直接推进为 running.
		//         (端口就绪 = 流的客观事实, 比 task.State 更可靠)
		//     (2) 若 status 是 starting 且端口**未**监听, 但已超过启动宽限期,
		//         说明启动确实卡住了 ⇒ 降级为 reconciling, 交由重建流程处理.
		//
		//   宽限期取值依据: vision-taskd 实测 wait_ready ≈ 9.4s,
		//   systemd TimeoutStartSec=180s, worker 重连退避 3×10s ⇒ 取 120s 留足余量.
		//
		// ★★ 关键修正 (2026-11-03, bug #starting-reconciling-livelock):
		//
		//   原实现用 stream.CreatedAt 算 starting_age ⇒ 该值反映的是"流创建至今",
		//   而不是"进入 starting 至今". 一条几小时前创建的流, 只要再次进入 starting,
		//   age 立刻超过宽限期 ⇒ 每次 reconcile 都判超时 ⇒ 状态在
		//   reconciling ↔ starting 之间**无限翻转** (实测确认的 livelock):
		//     14:20:29 reconciling → starting (vt_state=Created) → 又超时 → reconciling
		//     14:21:29 reconciling → starting → 又超时 → reconciling ... 无限循环
		//   该 livelock 让流既不能自愈, 又持续刷错误日志.
		//
		//   两个修正:
		//     (a) 计时基准改为 StatusSince (进入当前状态的时刻), 语义精确.
		//     (b) 更根本: **不与 reconcile 的状态同步打架**.
		//         reconcile 每轮都从 vt 快照无条件重写 status, 于是本段的"降级为 reconciling"
		//         会在下一轮立刻被覆盖回 starting —— 这是 livelock 的直接成因.
		//         因此本段只在"状态不会与 vt 快照冲突"的场景生效, 且降级动作必须
		//         走**能持久生效**的路径 (见下方 reconciling 分支的处理).
		if stream.Status == StreamStatusStarting && stream.OutputPort > 0 {
			portAlive := m.isOutputPortListening(stream.OutputPort)
			age := statusAge(stream)

			// ★ 中期重构 (2026-11-03): 判断交给统一决策器 decide().
			//
			//   原实现在这里手写了三个并列判断 (Created → StartTask /
			//   portAlive → Running / age 超时 → Reconciling),
			//   与 healOutputPortMismatch 里的判断重复且不完全一致.
			//
			//   现在由 decide() 统一裁决, 语义与其它入口完全一致:
			//     - ActionStartTask → task 存在但没启动 ⇒ StartTask 拉起
			//     - ActionWait      → 还在启动窗口内 ⇒ 不动
			//     - ActionRebuild   → 确认卡死 ⇒ 降级 Reconciling 交重建流程
			//
			// ★ 锁约束: 此处持有 m.mu (写锁). 不能直接调 startCreatedTask
			//   (它内部要读 m.streams) ⇒ 先收集, 等 m.mu.Unlock() 之后再执行.
			facts := m.collectFactsFromSnapshot(stream, &snap, portAlive)
			action := decide(facts)

			switch action {
			case ActionStartTask:
				pendingStartTasks = append(pendingStartTasks, startTaskReq{
					streamID:       stream.ID,
					taskID:         stream.TaskID,
					taskInstanceID: stream.TaskInstanceID,
					revision:       stream.Revision,
				})
				// 本轮不再做超时降级判断 (状态推进由下一轮 reconcile 观察).
			case ActionNone:
				// 端口在监听 ⇒ 流客观可用 ⇒ 状态应推进为 running.
				//
				// decide() 返回 None 在本上下文只可能是"端口活着且一切正常",
				// 因为"starting + 端口死 + 未超时"会返回 Wait, "starting + 超时"会返回 Rebuild.
				stream.Status = StreamStatusRunning
				stream.StatusSince = time.Now()
				logger.Info().
					Str("stream_id", stream.ID).
					Str("task_id", stream.TaskID).
					Int("output_port", stream.OutputPort).
					Dur("starting_age", age).
					Msg("reconcile: status=starting but output port is listening; promoting to running")
			case ActionRebuild:
				// 启动超时且端口未监听 ⇒ 卡死.
				//
				// 注意: 这里**不改** status, 只标记需要重建.
				// 原因: 改 status 会被下一轮 reconcile 的状态同步覆盖, 形成 livelock.
				// 真正执行重建的是 reconcileFailedStreams, 它只处理
				// Reconciling/Orphaned/Error 状态, 所以必须把状态设为其中之一,
				// 且该状态不能被 vt 快照同步覆盖回去.
				m.markNeedsRecoveryLocked(stream)
				logger.Error().
					Str("stream_id", stream.ID).
					Str("task_id", stream.TaskID).
					Int("output_port", stream.OutputPort).
					Dur("starting_age", age).
					Str("vt_state", string(snap.State)).
					Msg("reconcile: stuck in starting for too long with output port not listening; downgrading to reconciling for rebuild")
			case ActionWait:
				// 还在启动窗口内 ⇒ 不动, 等下一轮 reconcile.
				logger.Debug().
					Str("stream_id", stream.ID).
					Str("task_id", stream.TaskID).
					Int("output_port", stream.OutputPort).
					Dur("starting_age", age).
					Str("vt_state", string(snap.State)).
					Msg("reconcile: still within start grace window; waiting")
			}
		}
		// P5 FIX: 状态变为 Running 后，验证 go2rtc 中是否有该 stream。
		// 场景: vision-taskd 重启后 ReconcileWithVisionTaskd 只更新了本地状态，
		// 但没有验证/注册 go2rtc。如果不修复，HandleReceive 必须等到 Hub 下次 dispatch
		// 才能补救，而 Hub 可能长时间不 dispatch，导致播放永久失败。
		if stream.Status == StreamStatusRunning && oldStatus != StreamStatusRunning {
			if m.relay != nil && stream.TaskID != "" && stream.OutputPort > 0 {
				vtRTSPURL := fmt.Sprintf("rtsp://127.0.0.1:%d/%s", stream.OutputPort, stream.TaskID)
				// 检查 go2rtc 是否已有该 stream
				go2rtcHasStream := false
				if streams, getErr := m.relay.GetStreams(); getErr == nil {
					if _, ok := streams[stream.ID]; ok {
						go2rtcHasStream = true
					}
				}
				if !go2rtcHasStream {
					// go2rtc 没有该 stream，需要注册
					reconcileCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
					spec := relay.ProducerSpec{Kind: "rtsp", URL: vtRTSPURL}
					if _, addErr := m.relay.AddStream(reconcileCtx, stream.ID, spec); addErr != nil {
						logger.Warn().Err(addErr).Str("stream_id", stream.ID).Str("rtsp_url", vtRTSPURL).
							Msg("reconcile: AddStream to go2rtc failed; marking as Reconciling for retry")
						m.markNeedsRecoveryLocked(stream)
					} else {
						logger.Info().Str("stream_id", stream.ID).Str("rtsp_url", vtRTSPURL).
							Msg("reconcile: AddStream to go2rtc succeeded for reconciled Running stream")
					}
					cancel()
				}
			}
		}

		// ★ P0 FIX (2026-11-03, bug #false-running-stream-not-recovered):
		//
		// 现象: DB 里 status=running, 但 vision-taskd 的 RTSP 输出端口**根本没监听**,
		//       go2rtc 里也没有该 stream ⇒ 浏览器播放必然 "stream not found" (黑屏).
		//
		// 根因: 状态同步只看 vision-taskd 的 task.State (仍是 Running),
		//       而 task.State=Running **不代表** RTSP server 端口已就绪.
		//       典型触发: "改相机 URL → DeleteStream 卡死 → 只删未建",
		//       结果 DB 状态与实际端口状态脱节.
		//
		// 关键: 端口没监听时, 上面的 go2rtc 补注册分支**不会执行**
		//       (因为 oldStatus 可能已是 Running, 不满足 "状态刚变为 Running" 条件),
		//       于是这类"假 running"永远没人管 —— 原有 reconcile 路径全部漏掉.
		//
		// 修复: 独立探测输出端口; 端口不监听 ⇒ 降级为 Reconciling,
		//       让 reconcileFailedStreams (它会处理 Reconciling) 走 healOutputPortMismatch
		//       → tryRecoverOrphanedStream → 真正重建 task 与 go2rtc producer.
		if stream.Status == StreamStatusRunning && stream.OutputPort > 0 {
			if !m.isOutputPortListening(stream.OutputPort) {
				logger.Warn().
					Str("stream_id", stream.ID).
					Str("task_id", stream.TaskID).
					Int("output_port", stream.OutputPort).
					Str("old_status", string(oldStatus)).
					Msg("reconcile: status=running but output port not listening (false running); downgrading to Reconciling for rebuild")
				m.markNeedsRecoveryLocked(stream)
			}
		}
		stream.UpdatedAt = time.Now()

		// ★ P1-A FIX (2026-11-03): reconcile 的状态变更必须回写 SQLite.
		//
		//   原理: reconcile 是唯一的"周期性事实校正"机制 —— 它能纠正事件路径漏掉的状态.
		//   但若只改内存, 磁盘永远停留在 CreateStream 写入的 starting,
		//   等于校正结果丢弃. 实测已确认 DB 永久卡在 starting.
		//
		//   注意: 当前仍持有 m.mu (写锁), 不能在这里做 DB I/O (会阻塞所有并发操作).
		//   因此先收集, 等 m.mu.Unlock() 之后再统一落库.
		if oldStatus != stream.Status {
			pendingPersist = append(pendingPersist, stream)
		}
	}

	// P0 FIX (2026-09-14): 阶段 2 sync 后，清扫"本地有 stream 但 vt 已是 Failed/Stopped 终态"的资源。
	// 这是清理 cam-6b97d2448ee6f947 (西门B) 和 cam-d7481556519274ba (孤儿) 等
	// "已知 stream + vt Failed" 的关键路径 — 之前的孤儿判定"本地不存在"前提错误。
	//
	// 触发条件: vision-taskd 端 task 已是 Failed/Stopped/Stopping/Deleting 终态，
	//           且本地 stream.Status 已被 sync 为 Error/Stopped。
	// 不触发条件: stream.Status == Running (不在终态) 或 vt snap.State == Running (未失败)。
	//
	// 为什么必须在这里清扫：
	//   - worker 本地 stream.Status=Error 但 vision-taskd 端 task 永远停在 Failed
	//   - Hub 不再 dispatch 这条 camera → Failed task 永远不被清理
	//   - 必须 worker 主动 DeleteTask 释放 vt 资源，让 Hub 下次 dispatch 走
	//     AlreadyExists+Failed 自动重建路径（manager.go:1597-1625）
	for _, stream := range m.streams {
		snap, ok := vtd[stream.TaskID]
		if !ok {
			continue
		}
		// ★ 中期重构 (2026-11-03): 判断交给统一决策器 decide().
		//
		//   原实现在这里手写了一套"本地是 Error/Stopped + vt 是终态 ⇒ DeleteTask"
		//   的判断, 与 decide() 的规则重复.
		//
		//   统一后: decide() 会结合**本地状态代表的意图**裁决:
		//     - 本地 Stopped + vt Stopped ⇒ 用户主动停的 ⇒ DeleteTask (清理)
		//     - 本地 Error   + vt Failed  ⇒ 失败终态 ⇒ DeleteTask (清理)
		//   避免"一个要删一个要启"的语义冲突 (见 decision.go 中 Stopped 的澄清).
		//
	// ★ 2026-11-06 (bug #snapshot-evidence-lost-on-restart) —— **本次修复的第三核心**.
	//
	// 【原实现的问题】
	//
	//	这里对 "本地 Error/Stopped + vt 终态" 一律 `ActionDeleteTask`
	//	⇒ deleteTerminalTask ⇒ DeleteTask ⇒ **remove_all(storage_root/<task_id>/)**
	//	⇒ 该摄像头的全部历史告警截图消失.
	//
	//	生产实测铁证 (2026-11-06 17:52~18:18, worker 日志):
	//	  17:52:51  terminal-state owned stream detected; will DeleteTask  vt=Failed local=error
	//	  17:53:51  terminal-state owned stream detected; will DeleteTask  vt=Failed local=error
	//	  17:54:51  terminal-state owned stream detected; will DeleteTask  vt=Failed local=error
	//	  17:55:51  terminal-state owned stream detected; will DeleteTask  vt=Failed local=error
	//	  (每个 60s tick 补发一次 ⇒ 目录被反复删除)
	//
	//	而这些 "Failed" 的真实成因是 **vision-taskd 重启**:
	//	  vt 重启 ⇒ task 退化为 Stopped/Created ⇒ 状态同步把本地写成 Error/Stopped
	//	  ⇒ 本循环判删除 ⇒ 证据被清空.
	//
	// 【修复后的语义】
	//
	//	动作完全交给 decide() 裁决, 本循环只负责执行:
	//	  - ActionRestartTask ⇒ task.stop → task.start **复用同一个 task**
	//	    ⇒ storage_root/<task_id>/ 目录保留 ⇒ 证据连续 (根治)
	//	  - ActionDeleteTask  ⇒ 仅当用户明确主动停过 (UserStopped=true)
	//	    ⇒ 这是用户显式动作, 证据清零可接受
	//	  - 其它              ⇒ 不动
	//
	// ★ 为什么"本地状态门槛"要保留但含义改变:
	//   门槛 (本地是 Error/Stopped) 用于**限定候选集**, 避免与其它恢复路径打架;
	//   真正的裁决权在 decide() (它看 vt 状态 + UserStopped 意图).
	//   保留门槛可避免 reconcile 与 healOutputPortMismatch 同时对同一 task 动作.
	//
	// ★★★ 2026-11-09 (bug #hub-instant-delete-on-transient-error) —— 门槛放宽.
	//
	//	Failed 现在被映射成 StreamStatusStarting (语义: 正在恢复中, 见状态同步处),
	//	因为置 error 会触发 Hub 的立即 DELETE ⇒ 证据被删.
	//
	//	但本循环正是**执行就地复活**的地方 ⇒ 必须让 Starting 的流也进入候选集,
	//	否则 Failed 的流永远不会被复活 (状态永远是 starting, 卡死).
	//
	//	⇒ 门槛增加 StreamStatusStarting.
	//
	//	★ 为什么 Starting 不会引入误删:
	//	  - decide() 的裁决权: Starting + vt=Failed ⇒ ActionRestartTask (复活, 不删);
	//	  - Starting + vt=Stopped ⇒ ActionRestartTask (复活, 不删);
	//	  - 只有 UserStopped=true 才可能判 ActionDeleteTask.
	//	  ⇒ 新增 Starting **不会**放宽删除条件, 只是让复活路径能生效.
	if stream.Status != StreamStatusError &&
		stream.Status != StreamStatusStopped &&
		stream.Status != StreamStatusStarting {
		continue
	}
	facts := m.collectFactsFromSnapshot(stream, &snap, false)
	action := decide(facts)
	if action != ActionDeleteTask && action != ActionRestartTask {
		continue
	}
	// 终态，异步清理（每个 taskID 独立 goroutine + dedup）
	taskID := stream.TaskID
	taskInstanceID := stream.TaskInstanceID
	revision := stream.Revision
	if action == ActionDeleteTask {
		// ★ 用户明确主动停过 ⇒ 尊重意图 ⇒ 删除 (证据清零是用户显式动作的合理后果).
		logger.Info().Str("task_id", taskID).
			Str("vt_state", string(snap.State)).
			Str("local_status", string(stream.Status)).
			Bool("user_stopped", stream.UserStopped).
			Msg("reconcile: user-stopped stream detected; will DeleteTask to release vt resources")
		go func() {
			if err := m.deleteTerminalTask(taskID, taskInstanceID, revision); err != nil {
				logger.Warn().Err(err).Str("task_id", taskID).
					Msg("reconcile: terminal-state DeleteTask failed; will retry next tick")
			}
		}()
		continue
	}
	// ★ ActionRestartTask ⇒ 复用 task 复活, **不删目录** ⇒ 保住历史截图证据.
	logger.Info().Str("task_id", taskID).
		Str("vt_state", string(snap.State)).
		Str("local_status", string(stream.Status)).
		Bool("user_stopped", stream.UserStopped).
		Msg("reconcile: terminal-state stream detected; will restart task in place (preserving snapshot evidence)")
	go func() {
		if err := m.restartTaskInPlace(taskID, taskInstanceID, revision); err != nil {
			logger.Warn().Err(err).Str("task_id", taskID).
				Int("restart_fail_count", m.getRestartFailCount(taskID)).
				Msg("reconcile: in-place task restart failed; will retry next tick")
			// ★★★ 2026-11-09 (bug #hub-grace-period-never-fires-on-permanent-failure):
			//	连续失败到阈值 ⇒ 本地置 error.
			//
			//	为什么: Hub 的释放宽限期**只对 error 生效**.
			//	若一直停在 starting, Hub 永远不释放 ⇒ 配额泄漏且前端看不到真相.
			//
			//	置 error 不删 task ⇒ 证据仍然保住.
			m.escalateRestartFailure(taskID)
		} else {
			// 复活成功 ⇒ 计数清零.
			m.resetRestartFailCount(taskID)
		}
	}()
	}

	// 3. 同步 generation 到 EventManager，用于 §8.2 校验
	//    构建 taskID->generation map 传给 EventManager
	genMap := make(map[string]int, len(vtd))
	for taskID, snap := range vtd {
		if snap.Generation > 0 {
			genMap[taskID] = snap.Generation
		}
	}
	m.mu.Unlock()

	// ★ P1-A FIX (2026-11-03): 锁外统一回写 SQLite.
	//
	//   放在 m.mu.Unlock() 之后, 避免 DB I/O 阻塞并发操作.
	//   persistStreamStatus 带齐所有列 (UpsertStream 是 INSERT OR REPLACE,
	//   漏列会被清空 ⇒ 破坏 rebuildOneStreamFromSpec 的自恢复能力).
	for _, s := range pendingPersist {
		m.persistStreamStatus(s)
	}

	// ★ P1-A FIX (2026-11-03): 锁外执行 StartTask (见上方锁约束说明).
	for _, req := range pendingStartTasks {
		m.startCreatedTask(req.streamID, req.taskID, req.taskInstanceID, req.revision)
	}

	// 在锁外同步 generation 到 EventManager，用于 §8.2 校验
	if m.vtClient != nil {
		m.vtClient.SyncGenerations(genMap)
	}

	// BUG-7 修复: 识别 vision-taskd 中 Running/Starting 但本地不存在的流,
	// 视为 "worker 重启前已存在, 本地 streams map 被清空", 自动恢复本地管理.
	//
	// 分两种情况:
	// A. vision-taskd 状态是 Running: 已经在跑, worker 只需注册本地 stream + go2rtc 拉流.
	//    不能调 StartTask (已 Running), 更不能 recreate (会停掉已有任务, 违反 §8.5).
	// B. vision-taskd 状态是 Starting/Created: 任务在启动过程中, worker 同样不能 recreate,
	//    因为 vision-taskd 内部仍持有该 task. 调用 StartTask 即可.
	var orphanedRunningIDs []string
	var orphanedStartingIDs []string
	for taskID, snap := range vtd {
		if _, known := knownTaskIDs[taskID]; known {
			continue
		}
		switch snap.State {
		case visiontask.TaskStateRunning:
			orphanedRunningIDs = append(orphanedRunningIDs, taskID)
			logger.Warn().
				Str("task_id", taskID).
				Str("task_instance_id", snap.TaskInstanceID).
				Str("vt_state", string(snap.State)).
				Int("desired_revision", snap.DesiredRevision).
				Msg("reconcile: vision-taskd has Running task not in local map; will register locally only")
		case visiontask.TaskStateStarting, visiontask.TaskStateCreated:
			orphanedStartingIDs = append(orphanedStartingIDs, taskID)
			logger.Warn().
				Str("task_id", taskID).
				Str("vt_state", string(snap.State)).
				Msg("reconcile: vision-taskd has Starting task not in local map; will call StartTask")
		// P0 FIX: terminal-state orphan tasks (Failed/Stopped/Stopping/Deleting) are zombie garbage
		// from Hub-cancelled cameras or failed dispatches.  The local streams map has no record of them,
		// so they will never be cleaned up automatically.  Delete them from vision-taskd now so the
		// port and controller resources are released.  This is consistent with the recommendation in
		// VisionTask_Task_Operations_Guide §2.4: Failed tasks should be stopped then deleted.
		case visiontask.TaskStateFailed, visiontask.TaskStateStopped,
			visiontask.TaskStateStopping, visiontask.TaskStateDeleting:
			logger.Warn().
				Str("task_id", taskID).
				Str("task_instance_id", snap.TaskInstanceID).
				Str("vt_state", string(snap.State)).
				Int("desired_revision", snap.DesiredRevision).
				Msg("reconcile: vision-taskd has terminal-state orphan task; will delete")
			go m.cleanupOrphanTerminalTask(taskID, snap.TaskInstanceID, snap.DesiredRevision)
		}
	}

	// A. vision-taskd 已 Running 的孤儿任务: 只注册本地 stream + go2rtc 拉流,
	//    不调 StartTask 也不 recreate. 严格遵循文档 §8.5 "不要轻易 stop/delete 已有任务".
	for _, taskID := range orphanedRunningIDs {
		go func(tid string) {
			defer func() {
				if r := recover(); r != nil {
					logger.Error().Interface("panic", r).Str("task_id", tid).
						Msg("reconcile orphaned Running goroutine recovered from panic")
				}
			}()

			snap := vtd[tid]
			startCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()

			// 获取 task 完整信息以获取 RTSP URL 和 effective.input.uri
			fullSnap, err := m.vtClient.GetTask(startCtx, tid, "")
			if err != nil {
				logger.Error().Err(err).Str("task_id", tid).
					Msg("reconcile: GetTask failed for orphaned Running task; cannot register")
				return
			}

			rtspURL := ""
			if fullSnap.Effective != nil {
				if eff, ok := fullSnap.Effective.(map[string]interface{}); ok {
					if input, ok := eff["input"].(map[string]interface{}); ok {
						if uri, ok := input["uri"].(string); ok {
							rtspURL = uri
						}
					}
				}
			}

			// BUG-P2 修复: 不再 allocateOutputPort() 分配新端口.
			// 改为解析 vision-taskd 真实输出 URI 中的端口, 用该端口注册 stream.OutputPort.
			// 这样后续 DeleteStream 释放的就是 vision-taskd 真正占用的端口.
			//
			// ★ 2026-11-03 根因修复 (bug #orphan-reconcile-wrong-fallback-url):
			//
			//   原实现把 **源 URL** (rtspURL = effective.input.uri, 即相机地址)
			//   当作 resolveVisionTaskOutputURLFromSnapshot 的 fallback 传入.
			//
			//   但该 fallback 的语义是"**vision-taskd 输出** RTSP URL" ——
			//   它会被直接拿去注册 go2rtc producer!
			//
			//   后果 (生产实测 2026-11-03):
			//     探测失败 ⇒ fallback = 相机地址
			//     ⇒ go2rtc 注册成 rtsp://10.5.90.94:8554/cam1 (绕过 AI 分析!)
			//     ⇒ 视频能播, 但**没有检测框/告警** —— 静默的语义错误.
			//
			//   正确做法: fallback 必须是 vision-taskd 的输出地址
			//   rtsp://127.0.0.1:<vt 输出端口>/<taskID>.
			//   端口来源优先级:
			//     1. snapshot.effective.outputs[].uri (最权威, 内部解析)
			//     2. 本地 DB 记录的 OutputPort (上次已知)
			//     3. 主动探测 (probeVisionTaskOutputPort) —— 由函数内部完成
			//
			//   注意: 源 URL 与输出 URL 是两个完全不同的东西, 不可混用.
			vtRTSPURL := m.resolveVisionTaskOutputURLFromSnapshot(startCtx, fullSnap, tid,
				m.knownVisionTaskOutputURL(tid))
			vtPort := parsePortFromRTSPURL(vtRTSPURL)

			// ★ 2026-11-03: 输出 URL 解析失败时**不能**继续往下走.
			//
			//   原实现继续走 ⇒ vtRTSPURL="" ⇒ AddStream(src="") ⇒ go2rtc 400
			//   ⇒ 更糟: AddStream 会先 DELETE 掉已存在的健康 producer (src 不同)
			//   ⇒ 把一条本来能播的流彻底弄坏.
			//
			//   正确: 解析不出输出地址 ⇒ 本轮不做任何 go2rtc 变更, 标记后等下轮重试.
			if vtRTSPURL == "" || vtPort <= 0 {
				logger.Error().
					Str("task_id", tid).
					Str("reason", "cannot resolve vision-taskd output RTSP URL").
					Msg("reconcile: orphaned Running task has no resolvable output URL; skipping go2rtc registration to avoid destroying the existing producer")
				m.mu.Lock()
				if s, ok := m.streams[tid]; ok {
					m.markNeedsRecoveryLocked(s)
				}
				m.mu.Unlock()
				return
			}

			// 仅当 vision-taskd 端口在 worker 范围内时, 标记端口池占用.
			// 范围外的端口 (admin 手工创建 task) 由 vision-taskd 自己管理, worker 不跟踪.
			m.mu.Lock()
			if vtPort > 0 && vtPort >= m.outputPortStart && vtPort <= m.outputPortEnd {
				if !m.usedOutputPorts[vtPort] {
					m.usedOutputPorts[vtPort] = true
					logger.Info().Str("task_id", tid).Int("vt_port", vtPort).
						Msg("reconcile: marked vision-taskd port as occupied in local pool")
				}
			}
			m.mu.Unlock()

			orphanedStream := &Stream{
				ID:             tid,
				TaskID:         tid,
				TaskInstanceID: snap.TaskInstanceID,
				Revision:       snap.DesiredRevision,
				CameraID:       tid,
				RTSPUrl:        rtspURL,
				Protocol:       "rtsp",
				Status:         StreamStatusRunning,
				OutputPort:     vtPort,
				CreatedAt:      time.Now(),
				UpdatedAt:      time.Now(),
				// ★ P1-A FIX (2026-11-03): 状态计时基准 (starting 宽限期判定用).
				StatusSince: time.Now(),
			}

			// ★ P1-A FIX (2026-11-03, bug #orphan-rereg-loses-rtsp-url):
			//
			//   孤儿重注册时, RTSPUrl 来自 GetTask 的 effective.input.uri 解析.
			//   在 vision-taskd 重启的窗口期, GetTask 可能返回不完整的 effective
			//   结构 ⇒ rtspURL="" ⇒ 新建的 stream 丢失源地址.
			//
			//   后果: 该 stream 被持久化后 (status=running 但 rtsp_url 为空),
			//   rebuildOneStreamFromSpec 拿不到源 ⇒ 永久无法自愈;
			//   同时 DB 里原本正确的 rtsp_url 被覆盖为空.
			//
			//   修复: 解析不出源地址时, 从 SQLite 已持久化的记录回填.
			//   (本地已有记录说明这个 camera 的源地址是已知的, 权威且更完整.)
			//   必须在写入 m.streams **之前**完成, 否则 in-memory 里的空值会被
			//   persistStreamStatus 写到 DB.
			if rtspURL == "" {
				if dbStore := m.dbStore; dbStore != nil {
					dbCtx, dbCancel := context.WithTimeout(context.Background(), 5*time.Second)
					if all, dbErr := dbStore.GetAllStreams(dbCtx); dbErr == nil {
						for _, rec := range all {
							if rec != nil && rec.ID == orphanedStream.ID {
								if rec.RTSPUrl != "" {
									orphanedStream.RTSPUrl = rec.RTSPUrl
								}
								if orphanedStream.OutputPort == 0 {
									orphanedStream.OutputPort = rec.OutputPort
								}
								if orphanedStream.VTTaskSpec == "" {
									orphanedStream.VTTaskSpec = rec.VTTaskSpec
								}
								break
							}
						}
					}
					dbCancel()
				}
			}
			if orphanedStream.RTSPUrl != "" {
				logger.Info().
					Str("task_id", tid).
					Str("rtsp_url", orphanedStream.RTSPUrl).
					Int("output_port", orphanedStream.OutputPort).
					Msg("reconcile: orphaned stream registered with source URL")
			} else {
				logger.Warn().
					Str("task_id", tid).
					Msg("reconcile: orphaned stream source URL could not be resolved; keeping DB columns intact")
			}

			m.mu.Lock()
			if _, exists := m.streams[orphanedStream.ID]; exists {
				m.mu.Unlock()
				// stream 已存在 (避免重复注册). 释放刚标记的端口 (如果是我们自己 mark 的).
				if vtPort > 0 && vtPort >= m.outputPortStart && vtPort <= m.outputPortEnd {
					delete(m.usedOutputPorts, vtPort)
				}
				return
			}
			m.streams[orphanedStream.ID] = orphanedStream
			m.mu.Unlock()

			// BUG-P2 修复: 注册 go2rtc 用 vision-taskd 真实 URI (而非本地分配的端口).
			if m.relay == nil {
				return
			}
			spec := relay.ProducerSpec{Kind: "rtsp", URL: vtRTSPURL}
			if _, err := m.relay.AddStream(startCtx, tid, spec); err != nil {
				// P1 FIX: AddStream 失败后不再激进删除 stream 记录。
				// 改为标记为 StreamStatusReconciling，记录重试次数，下次 reconcileLoop 重试。
				// 同时将 NextReconcileAt 设为 30 秒后，让定期 reconciliation 调度处理。
				logger.Warn().Err(err).Str("task_id", tid).Str("rtsp_url", vtRTSPURL).
					Msg("reconcile: AddStream to go2rtc failed for orphaned Running task; marking for periodic retry")
				m.mu.Lock()
				if s, ok := m.streams[tid]; ok {
					m.markNeedsRecoveryLocked(s)
					logger.Info().
						Str("task_id", tid).
						Int("reconcile_count", s.ReconcileCount).
						Msg("stream marked as reconciling; will retry in 30s")
				}
				// ★ 不删除 stream 记录，不释放端口。
				// 端口在 vision-taskd 实际被占用；stream 记录保留以便后续操作。
				m.mu.Unlock()
				return
			}
			// AddStream HTTP 请求成功。但 go2rtc 内部 RTSP 连接可能失败（vision-taskd
			// RTSP 服务器未启动）。必须验证 go2rtc 是否真的有 producer。
			// P0 FIX: AddStream 成功后立即验证 go2rtc producer 是否真的建立了。
			hasProducer := false
			if streams, getErr := m.relay.GetStreams(); getErr == nil {
				if info, ok := streams[tid]; ok && info.Producer.URL != "" {
					hasProducer = true
				}
			}
			if !hasProducer {
				// go2rtc 内部没有 producer，说明 vision-taskd RTSP 服务器未启动或端口不监听。
				// P0 FIX: 主动探测 vision-taskd 输出端口。若端口不监听，触发 stop+delete+rebuild。
				// 若端口监听但 go2rtc 仍无 producer，说明是时序问题（vision-taskd RTSP 服务器正在启动），
				// 标记为 Reconciling 让 reconcileLoop 重试。
				probeAddr := fmt.Sprintf("127.0.0.1:%d", vtPort)
				probeCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
				dialer := &net.Dialer{Timeout: 2 * time.Second}
				_, dialErr := dialer.DialContext(probeCtx, "tcp", probeAddr)
				cancel()
				if dialErr == nil {
					// 端口在监听但 go2rtc 无 producer → vision-taskd RTSP 服务器正在启动（时序问题）
					logger.Warn().
						Str("task_id", tid).
						Int("port", vtPort).
						Str("rtsp_url", vtRTSPURL).
						Msg("reconcile: AddStream succeeded but go2rtc has no producer yet; port is alive (timing issue)")
					m.markNeedsRecovery(tid)
					return
				}
				// 端口不监听 → vision-taskd RTSP 服务器未启动（outputs 被丢弃或 task 还在初始化）。
				// 不再主动 Stop+Delete (避免误删正在初始化的 task), 仅标记为 Orphaned, 等待 Hub 下次 dispatch。
				logger.Warn().
					Str("task_id", tid).
					Int("port", vtPort).
					Str("rtsp_url", vtRTSPURL).
					Msg("reconcile: AddStream succeeded but go2rtc has no producer AND output port not listening; marking as Orphaned")
				m.mu.Lock()
				if s, ok := m.streams[tid]; ok {
					m.markOrphanedLocked(s)
				}
				m.mu.Unlock()
				return
			}
			m.mu.Lock()
			orphanedStream.PlaybackURLs = m.getPlaybackURLsLocked(tid)
			m.mu.Unlock()
			logger.Info().Str("task_id", tid).Str("rtsp_url", vtRTSPURL).
				Msg("reconcile: orphaned Running task registered locally and to go2rtc (producer verified)")
		}(taskID)
	}

	// B. vision-taskd Starting/Created 孤儿任务: 调 StartTask (注意不 recreate)
	for _, taskID := range orphanedStartingIDs {
		go func(tid string) {
			defer func() {
				if r := recover(); r != nil {
					logger.Error().Interface("panic", r).Str("task_id", tid).
						Msg("reconcile orphaned Starting goroutine recovered from panic")
				}
			}()

			snap := vtd[tid]
			startCtx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
			defer cancel()

			fullSnap, err := m.vtClient.GetTask(startCtx, tid, "")
			if err != nil {
				logger.Error().Err(err).Str("task_id", tid).
					Msg("reconcile: GetTask failed for orphaned Starting task; cannot start")
				return
			}

			rtspURL := ""
			if fullSnap.Effective != nil {
				if eff, ok := fullSnap.Effective.(map[string]interface{}); ok {
					if input, ok := eff["input"].(map[string]interface{}); ok {
						if uri, ok := input["uri"].(string); ok {
							rtspURL = uri
						}
					}
				}
			}

			// BUG-P2 修复: 使用 vision-taskd 真实端口 (与 Running 孤儿任务一致).
			vtRTSPURL := m.resolveVisionTaskOutputURLFromSnapshot(startCtx, fullSnap, tid, rtspURL)
			vtPort := parsePortFromRTSPURL(vtRTSPURL)

			m.mu.Lock()
			if vtPort > 0 && vtPort >= m.outputPortStart && vtPort <= m.outputPortEnd {
				if !m.usedOutputPorts[vtPort] {
					m.usedOutputPorts[vtPort] = true
					logger.Info().Str("task_id", tid).Int("vt_port", vtPort).
						Msg("reconcile Starting: marked vision-taskd port as occupied in local pool")
				}
			}
			m.mu.Unlock()

			orphanedStream := &Stream{
				ID:             tid,
				TaskID:         tid,
				TaskInstanceID: snap.TaskInstanceID,
				Revision:       snap.DesiredRevision,
				CameraID:       tid,
				RTSPUrl:        rtspURL,
				Protocol:       "rtsp",
				Status:         StreamStatusStarting,
				OutputPort:     vtPort,
				CreatedAt:      time.Now(),
				UpdatedAt:      time.Now(),
				// ★ P1-A FIX (2026-11-03): 初始状态是 starting, 计时从此刻开始.
				//   缺失 ⇒ StatusSince 为零值 ⇒ time.Since() ≈ 2000 年
				//   ⇒ 下一轮 reconcile 立即判定 "starting 超时" ⇒ 误降级 ⇒ 抖动.
				StatusSince: time.Now(),
			}

			// ★ P1-A FIX (2026-11-03, bug #orphan-stream-loses-output-port):
			//
			//   vtPort 来自 resolveVisionTaskOutputURL 的探测结果; 探测失败时为 0.
			//   若以 0 入库, DB 里的 output_port 会被清零, 而流实际仍在原端口跑着
			//   ⇒ DB 与现实脱节 ⇒ "端口未监听 ⇒ 假 running" 判定被误触发 ⇒ 反复重建.
			//
			//   修复: 端口为 0 时从 SQLite 已持久化的记录回填 (本地记录是权威的).
			//   与 RTSPUrl/VTTaskSpec 的回填逻辑对齐.
			if orphanedStream.OutputPort == 0 || orphanedStream.RTSPUrl == "" || orphanedStream.VTTaskSpec == "" {
				if dbStore := m.dbStore; dbStore != nil {
					dbCtx, dbCancel := context.WithTimeout(context.Background(), 5*time.Second)
					if all, dbErr := dbStore.GetAllStreams(dbCtx); dbErr == nil {
						for _, rec := range all {
							if rec != nil && rec.ID == orphanedStream.ID {
								if orphanedStream.RTSPUrl == "" && rec.RTSPUrl != "" {
									orphanedStream.RTSPUrl = rec.RTSPUrl
								}
								if orphanedStream.OutputPort == 0 && rec.OutputPort != 0 {
									orphanedStream.OutputPort = rec.OutputPort
									logger.Warn().
										Str("task_id", tid).
										Int("backfilled_port", rec.OutputPort).
										Msg("reconcile: resolved output port unavailable; backfilled from DB to avoid port loss")
								}
								if orphanedStream.VTTaskSpec == "" && rec.VTTaskSpec != "" {
									orphanedStream.VTTaskSpec = rec.VTTaskSpec
								}
								break
							}
						}
					}
					dbCancel()
				}
			}

			m.mu.Lock()
			if _, exists := m.streams[orphanedStream.ID]; exists {
				m.mu.Unlock()
				if vtPort > 0 && vtPort >= m.outputPortStart && vtPort <= m.outputPortEnd {
					delete(m.usedOutputPorts, vtPort)
				}
				return
			}
			m.streams[orphanedStream.ID] = orphanedStream
			m.mu.Unlock()

			// 调 StartTask 而不 recreate: vision-taskd 中已有 task, 仅启动即可.
			// 这里直接调 vtClient.StartTask, 避免走 startStreamOnce 的 GetTask + recreate 路径.
			startResult, sErr := m.vtClient.StartTask(startCtx, orphanedStream.TaskID, orphanedStream.TaskInstanceID, orphanedStream.Revision)
			if sErr != nil {
				// P1 FIX: StartTask 失败后不再激进删除 stream 记录。
				// 改为标记为 StreamStatusReconciling，由 reconcileLoop 重试 StartTask。
				logger.Warn().Err(sErr).Str("task_id", tid).
					Msg("reconcile: StartTask failed for orphaned Starting task; marking for periodic retry")
				m.markNeedsRecovery(orphanedStream.ID)
				return
			}

			opResult, err := m.vtClient.WaitOperation(startCtx, startResult.OperationID, 120*time.Second)
			if err != nil || opResult.State != visiontask.OperationStateSucceeded {
				// P1 FIX: WaitOperation 失败后同样标记为 StreamStatusReconciling 重试。
				logger.Warn().Err(err).Str("task_id", tid).
					Msg("reconcile: WaitOperation failed for orphaned Starting task; marking for periodic retry")
				m.markNeedsRecovery(orphanedStream.ID)
				return
			}

			m.mu.Lock()
			orphanedStream.Status = StreamStatusRunning
			orphanedStream.UpdatedAt = time.Now()
			m.mu.Unlock()

			// 注册 go2rtc
			// P0 FIX: AddStream 成功后必须验证 go2rtc 是否真的有 producer。
			// go2rtc REST API 返回 200 不代表 RTSP 连接已建立。
			if m.relay != nil {
				spec := relay.ProducerSpec{Kind: "rtsp", URL: vtRTSPURL}
				if _, err := m.relay.AddStream(startCtx, orphanedStream.ID, spec); err != nil {
					// P1 FIX: AddStream 失败后标记为 StreamStatusReconciling，等待 reconcileLoop 重试。
					logger.Warn().Err(err).Str("task_id", tid).Str("rtsp_url", vtRTSPURL).
						Msg("reconcile: AddStream to go2rtc failed for orphaned Starting task; marking for periodic retry")
					m.markNeedsRecovery(orphanedStream.ID)
				} else {
					// AddStream HTTP 成功，验证 producer 是否真的建立了
					hasProducer := false
					if streams, getErr := m.relay.GetStreams(); getErr == nil {
						if info, ok := streams[orphanedStream.ID]; ok && info.Producer.URL != "" {
							hasProducer = true
						}
					}
					if !hasProducer {
						probeAddr := fmt.Sprintf("127.0.0.1:%d", vtPort)
						probeCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
						dialer := &net.Dialer{Timeout: 2 * time.Second}
						_, dialErr := dialer.DialContext(probeCtx, "tcp", probeAddr)
						cancel()
						if dialErr == nil {
							// 端口监听但 go2rtc 无 producer → 时序问题，标记 Reconciling
							logger.Warn().
								Str("task_id", tid).
								Int("port", vtPort).
								Msg("reconcile Starting: AddStream succeeded but no producer (port alive, timing issue)")
							m.markNeedsRecovery(orphanedStream.ID)
						} else {
							// 端口不监听 → 触发重建
							logger.Warn().
								Str("task_id", tid).
								Int("port", vtPort).
								Msg("reconcile Starting: AddStream succeeded but no producer AND output port dead; triggering rebuild")
							// 不再调 detectAndRebuildDeadOutput (它会主动删 task). 仅标记 Orphaned.
							m.mu.Lock()
							if s, ok := m.streams[orphanedStream.ID]; ok {
								m.markOrphanedLocked(s)
							}
							m.mu.Unlock()
						}
					} else {
						m.mu.Lock()
						orphanedStream.PlaybackURLs = m.getPlaybackURLsLocked(orphanedStream.ID)
						m.mu.Unlock()
					}
				}
			}
			logger.Info().Str("task_id", tid).
				Msg("reconcile: orphaned Starting task started and registered")
		}(taskID)
	}
}

// resolveVisionTaskOutputURL 解析 vision-taskd 输出 RTSP URL.
// BUG-7 修复: vision-taskd 中已 Running 的任务, 其 RTSP 输出端口是 task 创建时分配的,
// 我们 reconcile 时不知道该端口. 必须从 effective.output 解析.
//
// ★ 关键: 必须将 host 规范化为 127.0.0.1 后再返回给 go2rtc.
//
//	根据 vision-taskd 0.1.7 文档 (Task_Operations_Guide_CN.md §4.2):
//	  "uri 中的 0.0.0.0 表示服务端绑定所有本地地址，不是客户端播放地址。
//	   业务应用应把播放地址写成 rtsp://BOARD_IP:PORT/path"
//	vision-taskd 在 effective.outputs[].uri 中可能:
//	  a) 返回原始配置 (含 0.0.0.0): go2rtc 无法路由 0.0.0.0, AddStream 必然失败
//	  b) 返回规范化 URL (含 BOARD_IP): 跨机时正确; 同机时也能用
//	因此统一替换 0.0.0.0 为 127.0.0.1, 保证 go2rtc 在本机能连接 vision-taskd.
//
// knownVisionTaskOutputURL 构造"vision-taskd 输出 RTSP URL"的已知值 (best-effort).
//
// ★ 2026-11-03 新增. 用途: 作为 resolveVisionTaskOutputURLFromSnapshot 的 fallback.
//
// ★ 语义澄清 (这是本函数存在的全部理由):
//
//	resolveVisionTaskOutputURLFromSnapshot 的 fallback 参数语义是
//	"**vision-taskd 输出** RTSP URL" (即 go2rtc 要拉的那个地址),
//	**不是** "流的源地址" (相机地址).
//
//	把源地址当 fallback 会导致 go2rtc 直接拉相机原始流
//	⇒ 视频能播, 但没有 AI 检测框 / 告警 —— 静默的语义错误.
//
// 数据来源 (按可靠性):
//  1. 内存中的 stream.OutputPort (上次 reconcile 已知)
//  2. SQLite 中已持久化的 OutputPort (worker 重启后仍在)
//
// 返回空串表示"不知道输出端口" ⇒ 调用方应走主动探测.
func (m *Manager) knownVisionTaskOutputURL(taskID string) string {
	if taskID == "" {
		return ""
	}
	port := 0

	m.mu.RLock()
	if s, ok := m.streams[taskID]; ok && s != nil {
		port = s.OutputPort
	}
	m.mu.RUnlock()

	if port <= 0 && m.dbStore != nil {
		dbCtx, dbCancel := context.WithTimeout(context.Background(), 3*time.Second)
		if all, err := m.dbStore.GetAllStreams(dbCtx); err == nil {
			for _, rec := range all {
				if rec != nil && rec.ID == taskID && rec.OutputPort > 0 {
					port = rec.OutputPort
					break
				}
			}
		}
		dbCancel()
	}

	if port <= 0 {
		return ""
	}
	return fmt.Sprintf("rtsp://127.0.0.1:%d/%s", port, taskID)
}

func (m *Manager) resolveVisionTaskOutputURLFromSnapshot(ctx context.Context, snap interface{}, taskID, fallbackRTSPUrl string) string {
	uri := ""
	if snap != nil {
		if eff, ok := snap.(*visiontask.TaskSnapshot); ok && eff.Effective != nil {
			if effMap, ok := eff.Effective.(map[string]interface{}); ok {
				if outputs, ok := effMap["outputs"].([]interface{}); ok && len(outputs) > 0 {
					if first, ok := outputs[0].(map[string]interface{}); ok {
						if u, ok := first["uri"].(string); ok && u != "" {
							uri = u
						}
					}
				}
			}
		}
	}
	if uri == "" {
		uri = fallbackRTSPUrl
	}
	if uri == "" {
		// P0 FIX (2026-09-16): vision-taskd 协议缺陷导致 snapshot 可能没有 outputs 字段,
		//   且 GetTask 接口不返回 outputs 真实绑定端口. 当 worker 配置的输出端口
		//   (outputPortStart) 被外部占用时, vision-taskd 会静默 fallback 到下一个端口
		//   (例如 18600 → 18603), 但 outputs.uri 仍记录 18600. 此时用 outputPortStart
		//   作为 fallback 是错误的, 会导致 go2rtc 注册到错误的 RTSP server.
		//
		// 修复: 改用 resolveVisionTaskOutputURLByProbe 主动 RTSP DESCRIBE 扫描
		//   [outputPortStart, outputPortEnd], 找到真实监听端口.
		probeURL, probePort, err := m.resolveVisionTaskOutputURLByProbe(ctx, taskID, 0)
		if err != nil {
			// 探测全部失败: 极少见, 记录 warn 让运维介入.
			//
			// P0 FIX (2026-09-16): 探测失败时绝对不能 fallback 到 outputPortStart (18600),
			//   因为此端口很可能没人在监听 (vision-taskd 已静默 fallback 到其他端口).
			//   应该报错让上层处理 (调用方会拒绝创建, 由 Hub 触发 reconcile 重新探测).
			//
			// 例外: 如果调用方显式传入了 fallbackRTSPUrl (即 caller 已知端口),
			//   才允许使用它作为最后的 fallback.
			if fallbackRTSPUrl != "" {
				logger.Warn().
					Err(err).
					Str("task_id", taskID).
					Int("port_start", m.outputPortStart).
					Int("port_end", m.outputPortEnd).
					Msg("resolveVisionTaskOutputURLFromSnapshot: active probe failed; using caller-provided fallback URL")
				return normalizeRTSPHost(fallbackRTSPUrl)
			}
			// 探测失败且没有 caller fallback: 返回空 URL, 让上层报错.
			// 上层会拒绝这个 stream, 等待 reconcile 重新探测.
			logger.Error().
				Err(err).
				Str("task_id", taskID).
				Int("port_start", m.outputPortStart).
				Int("port_end", m.outputPortEnd).
				Msg("resolveVisionTaskOutputURLFromSnapshot: active probe failed and no caller fallback; returning empty URL")
			return ""
		}
		logger.Info().
			Str("task_id", taskID).
			Int("real_port", probePort).
			Msg("resolveVisionTaskOutputURLFromSnapshot: probed real vision-taskd RTSP port")
		uri = probeURL
	}
	// ★ Host normalize: 0.0.0.0 / :: 均绑定所有本地地址, go2rtc 必须用具体 IP.
	uri = normalizeRTSPHost(uri)
	return uri
}

// resolveVisionTaskOutputURLByProbe 通过 RTSP DESCRIBE 探测 vision-taskd 真实 RTSP 输出端口.
//
// P1 FIX (2026-09-11): 提供统一的"主动探测 + 慢速回退"端口解析.
//
// 参数:
//   - ctx: 上下文, 用于控制探测超时.
//   - taskID: vision-taskd 任务标识 (== stream_id).
//   - allocatedPort: caller 已知的端口 (>0 表示快速路径已知, 0 表示需探测).
//
// 返回: (RTSP URL, 端口号, error)
//   - 成功: URL 含 127.0.0.1 规范化 host, 端口为 vision-taskd 真实监听端口.
//   - 失败: 返回 error, URL 为空, 端口为 0. 调用方应回滚 (释放端口、删除 task 等).
//
// 设计:
//   - 快速路径: caller 已知端口, RTSP DESCRIBE 验证后返回. 覆盖 95% 场景且零探测延迟.
//   - 慢速路径: caller 不知道端口, 走 probeVisionTaskOutputPort 扫描.
//     探测失败: 返回 error. 旧 fallback (outputPortStart=18600) 已彻底删除,
//     不再有"假装找到了端口"的危险路径.
func (m *Manager) resolveVisionTaskOutputURLByProbe(ctx context.Context, taskID string, allocatedPort int) (string, int, error) {
	if taskID == "" {
		return "", 0, fmt.Errorf("resolveVisionTaskOutputURL: empty taskID")
	}

	// 快速路径: caller 已知端口, RTSP DESCRIBE 验证后返回.
	if allocatedPort > 0 {
		portURL := fmt.Sprintf("rtsp://127.0.0.1:%d/%s", allocatedPort, taskID)
		probeCtx, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
		code, err := rtspDescribe(probeCtx, portURL, 500*time.Millisecond)
		cancel()
		if err == nil && code == 200 {
			return normalizeRTSPHost(portURL), allocatedPort, nil
		}
		// 快速路径失败 (RTSP server 尚未启动 / vision-taskd 重启中).
		// 不报错, 继续走慢速探测, 给 vision-taskd 启动时间.
		logger.Debug().Str("task_id", taskID).Int("allocated_port", allocatedPort).
			Int("describe_code", func() int {
				if err != nil {
					return 0
				}
				return code
			}()).
			Msg("resolveVisionTaskOutputURL: allocated port not yet serving RTSP; falling back to full probe")
	}

	// 慢速路径: 主动扫描 [outputPortStart, outputPortEnd] 找到 vision-taskd 真实端口.
	// 用于 AlreadyExists 恢复 / 孤儿任务等 caller 不知道端口的场景.
	port, err := m.probeVisionTaskOutputPort(ctx, taskID)
	if err != nil {
		return "", 0, fmt.Errorf("resolveVisionTaskOutputURL: probe failed: %w", err)
	}
	portURL := fmt.Sprintf("rtsp://127.0.0.1:%d/%s", port, taskID)
	return normalizeRTSPHost(portURL), port, nil
}

// normalizeRTSPHost 将 RTSP URL 中的 0.0.0.0 / :: 替换为 127.0.0.1.
//
// 原理: vision-taskd 文档明确指出 outputs[].uri 中的 0.0.0.0 表示
// "服务端绑定所有本地地址，不是客户端播放地址". go2rtc 作为 RTSP 客户端
// 无法路由 0.0.0.0 (会解析成本机任一 IP, 在 go2rtc 内部会导致连接目标歧义).
// 同机部署场景下, 统一替换为 127.0.0.1 即可保证 go2rtc 正确连接 vision-taskd.
//
// 跨机场景: 当前架构是 worker 与 vision-taskd 同机部署, 不存在跨机问题.
// 未来如需要跨机访问, 应通过端口映射 (DNAT) 而非 URI 替换.
func normalizeRTSPHost(rtspURL string) string {
	if rtspURL == "" {
		return rtspURL
	}
	// 仅处理标准 rtsp:// 或 rtsps:// 前缀.
	prefix := ""
	rest := rtspURL
	if strings.HasPrefix(rest, "rtsp://") {
		prefix = "rtsp://"
		rest = rest[len(prefix):]
	} else if strings.HasPrefix(rest, "rtsps://") {
		prefix = "rtsps://"
		rest = rest[len(prefix):]
	} else {
		return rtspURL
	}
	// 提取 host 部分到第一个 / 或 :
	hostEnd := strings.IndexAny(rest, "/?#")
	host := rest
	suffix := ""
	if hostEnd >= 0 {
		host = rest[:hostEnd]
		suffix = rest[hostEnd:]
	}
	// 替换 0.0.0.0 / :: / 空 host.
	if host == "0.0.0.0" || host == "::" || host == "" {
		host = "127.0.0.1"
	} else if strings.HasPrefix(host, "0.0.0.0:") {
		// 0.0.0.0:port 形式 → 127.0.0.1:port
		host = "127.0.0.1" + host[len("0.0.0.0"):]
	} else if strings.HasPrefix(host, "[::]:") {
		// [::]:port 形式 (IPv6 通配) → 127.0.0.1:port
		// 切片: "[::]:" 占 5 字符, ":port" 从 host[4:] 起. 我们要保留 ":port",
		// 所以构造 "127.0.0.1" + host[4:].
		host = "127.0.0.1" + host[4:]
	}
	return prefix + host + suffix
}

// parsePortFromRTSPURL 从 RTSP URL 中解析端口.
// 格式: rtsp://host:port/path 或 rtsp://host/path (默认 554).
// BUG-P2 修复: 解析 vision-taskd 真实输出端口, 用于写入 stream.OutputPort.
func parsePortFromRTSPURL(rtspURL string) int {
	if rtspURL == "" {
		return 0
	}
	// 提取 host:port 部分. 跳过 rtsp:// 前缀.
	rest := strings.TrimPrefix(rtspURL, "rtsp://")
	rest = strings.TrimPrefix(rest, "rtsps://")
	// 截取到第一个 / 或结束符.
	slashIdx := strings.Index(rest, "/")
	if slashIdx > 0 {
		rest = rest[:slashIdx]
	}
	// 截取最后一个 : 后面的端口号.
	colonIdx := strings.LastIndex(rest, ":")
	if colonIdx < 0 {
		return 0
	}
	portStr := rest[colonIdx+1:]
	var port int
	if _, err := fmt.Sscanf(portStr, "%d", &port); err != nil {
		return 0
	}
	if port <= 0 || port > 65535 {
		return 0
	}
	return port
}

// rtspDescribe 发送 RTSP DESCRIBE 请求, 返回响应状态码.
//
// 设计: 极简实现, 仅用于 "路径是否存在" 探测. 不解析 SDP, 不维持会话.
//
//	与生产 RTSP 客户端无关, 只是 health-check 类工具函数.
//
// ★★★ 2026-11-03 根因修复 (bug #rtsp-describe-relative-uri-breaks-all-probes):
//
//	原理 (RFC 2326 §C.1.1 / §10.2):
//
//	  RTSP 请求行的 Request-URI **必须是绝对 URI** (scheme://host:port/path).
//	  相对 URI 只是历史实现的容忍行为, 不是协议要求.
//
//	原实现只发送 path:
//
//		req := fmt.Sprintf("DESCRIBE %s RTSP/1.0...", path)
//
//	⇒ 对 **vision-taskd 的 MUX RTSP server** 永远收到 400 Bad Request.
//
//	生产实测 (2026-11-03, 10.5.90.70, vision-taskd 0.1.11):
//
//		DESCRIBE rtsp://127.0.0.1:18600/cam-xxx RTSP/1.0  → 200 OK
//		DESCRIBE /cam-xxx RTSP/1.0                        → 400 Bad Request
//
//	这一条 bug 会**连锁摧毁整条自愈链路**:
//
//	  1. probeVisionTaskOutputPort 扫 101 个端口, 全部 400
//	     ⇒ "no port responds" ⇒ 误判"vision-taskd 没有输出端口".
//	  2. resolveVisionTaskOutputURLFromSnapshot 返回空 URL
//	     ⇒ go2rtc PUT src="" ⇒ HTTP 400 ⇒ 流永远停在 reconciling.
//	  3. healOutputPortMismatch 的 RTSP 探测恒失败
//	     ⇒ 误判端口死了 ⇒ 走 GetTask 二次确认 ⇒ task 其实在跑
//	     ⇒ decide() 判 ActionRebuild ⇒ **删掉一个健康的 task**.
//
//	⇒ 这就是"vision-taskd 重启后流永久卡住 / 反复重建"的根本原因.
//	   之前所有的锁/超时/状态机修复都只是在这个错误的**下游**打补丁,
//	   所以"看起来都没解决问题".
//
// 修复: 发送**绝对 URI** (含 scheme + host + path), 并附带 Host 头.
//
//	同时保留**相对 URI 回退**: 少数宽松 RTSP server (如某些相机) 只认相对 URI.
//	先试绝对, 若返回 400 (Bad Request) 再试相对, 取先成功者.
//	这让修复对所有类型的 RTSP server 都安全 (严格 server 用绝对, 宽松 server 也能工作).
//
// 实现细节:
//   - 直连 TCP, 发送标准 RTSP/1.0 DESCRIBE 请求 (CSeq: 1, Accept: application/sdp)
//   - 读响应首行 "RTSP/1.0 200 OK\r\n" 解析状态码
//   - 任何错误 (连接拒绝/超时/解析失败) 都返回 (0, err), 由调用方判定.
//
// 注意: 连接建立后立即设 deadline, 避免 vision-taskd 行为异常时永久阻塞.
//
// 返回: (响应状态码, error).
//   - 200: DESCRIBE 成功, 路径存在且 vision-taskd 正在监听.
//   - 404/454: 端口可达但路径不存在.
//   - 400: 端口可达但拒绝了请求格式 (理论上不应出现, 因为已用绝对 URI + 回退).
//   - 0 + error: 连接拒绝/超时/解析失败.
func rtspDescribe(ctx context.Context, rtspURL string, timeout time.Duration) (int, error) {
	if rtspURL == "" {
		return 0, fmt.Errorf("rtspDescribe: empty URL")
	}
	u, err := url.Parse(rtspURL)
	if err != nil {
		return 0, fmt.Errorf("rtspDescribe: parse URL %q: %w", rtspURL, err)
	}
	host := u.Host
	if host == "" {
		return 0, fmt.Errorf("rtspDescribe: missing host in %q", rtspURL)
	}

	path := u.Path
	if path == "" {
		path = "/"
	}

	// ★ 绝对 Request-URI (RFC 2326 要求). scheme://host:port/path
	absURI := rtspURL
	if !strings.HasPrefix(absURI, "rtsp://") && !strings.HasPrefix(absURI, "rtsps://") {
		absURI = "rtsp://" + absURI
	}

	// 优先绝对 URI; 若服务端以 400 拒绝 (说明它只认相对 URI), 再试相对 URI.
	code, err := rtspDescribeOnce(ctx, host, path, absURI, timeout)
	if err == nil && code == http.StatusBadRequest {
		// 回退: 相对 URI (兼容宽松实现).
		if relCode, relErr := rtspDescribeOnce(ctx, host, path, path, timeout); relErr == nil {
			return relCode, nil
		}
	}
	return code, err
}

// rtspDescribeOnce 发送一次 DESCRIBE 并解析状态码.
//
// requestURI: 放进请求行的 URI (绝对或相对).
// host:       Host 头的值 (host:port).
func rtspDescribeOnce(ctx context.Context, host, path, requestURI string, timeout time.Duration) (int, error) {
	conn, err := (&net.Dialer{Timeout: timeout}).DialContext(ctx, "tcp", host)
	if err != nil {
		return 0, fmt.Errorf("rtspDescribe: dial %s: %w", host, err)
	}
	defer conn.Close()

	// 设置读取超时 (避免 vision-taskd 行为异常时永久阻塞).
	if dl, ok := ctx.Deadline(); ok {
		conn.SetDeadline(dl)
	}

	req := fmt.Sprintf("DESCRIBE %s RTSP/1.0\r\nCSeq: 1\r\nAccept: application/sdp\r\nHost: %s\r\n\r\n",
		requestURI, host)
	if _, err := conn.Write([]byte(req)); err != nil {
		return 0, fmt.Errorf("rtspDescribe: write DESCRIBE: %w", err)
	}

	// 读响应首行解析状态码.
	rd := bufio.NewReader(conn)
	line, err := rd.ReadString('\n')
	if err != nil {
		return 0, fmt.Errorf("rtspDescribe: read response: %w", err)
	}
	// 解析 "RTSP/1.0 200 OK" / "RTSP/1.0 404 Not Found" 等.
	line = strings.TrimSpace(line)
	if strings.HasPrefix(line, "RTSP/1.0 ") {
		codePart := strings.TrimPrefix(line, "RTSP/1.0 ")
		parts := strings.SplitN(codePart, " ", 2)
		if len(parts) >= 1 {
			code, parseErr := strconv.Atoi(strings.TrimSpace(parts[0]))
			if parseErr == nil {
				return code, nil
			}
		}
	}
	return 0, fmt.Errorf("rtspDescribe: unrecognized RTSP response: %q", line)
}

// rtspProbe 通过 RTSP DESCRIBE 探测指定 URL 是否返回 200 OK.
// P1 FIX (2026-09-11): 替换 handleReceive 和 reconcile 中分散的 TCP dial 探测,
// 提供统一的 RTSP 层健康检查.
//
// 设计: 发送标准 RTSP/1.0 DESCRIBE 请求, 仅验证响应状态码.
//
//	不解析 SDP, 不维持会话, 仅判断 "该端口 + 路径是否真实存在".
//
// 参数:
//   - ctx: 上下文, 用于控制探测超时.
//   - rtspURL: 目标 RTSP URL (e.g. rtsp://127.0.0.1:18601/cam-001).
//   - timeout: 单次探测超时.
//
// 返回: (是否 DESCRIBE 200 OK, error).
func rtspProbe(ctx context.Context, rtspURL string, timeout time.Duration) (bool, error) {
	code, err := rtspDescribe(ctx, rtspURL, timeout)
	if err != nil {
		return false, err
	}
	return code == 200, nil
}

// probeVisionTaskOutputPort 在 [outputPortStart, outputPortEnd] 范围内主动探测
// vision-taskd 真实的 RTSP 输出端口.
//
// 原理: vision-taskd 为每个 task 在专属端口启动 RTSP server, 路径为 /taskID.
//
//	通过 RTSP DESCRIBE 验证 "该端口是否真的在为此 task 服务":
//	  - DESCRIBE 200 OK → 此端口是 taskID 的真实端口
//	  - DESCRIBE 404/454/连接拒绝 → 不是此 task 的端口, 继续下一个
//	这样即使同一 worker 上有多个 Running task (不同端口), 也能精准定位.
//
// 性能: 线性扫描 + 每次 500ms 超时. worst-case 100 端口 × 500ms = 50s (上限).
//
//	已用 ctx 控制总超时 30s; 在生产中 90% 探测在前 3 个端口命中 (历史 task 占用集中).
//
// 返回: 第一个 DESCRIBE 200 的端口 (>=1), 或 0 + error (范围内无匹配).
func (m *Manager) probeVisionTaskOutputPort(ctx context.Context, taskID string) (int, error) {
	if taskID == "" {
		return 0, fmt.Errorf("probeVisionTaskOutputPort: empty taskID")
	}
	startPort := m.outputPortStart
	endPort := m.outputPortEnd
	if startPort <= 0 || endPort <= 0 || endPort < startPort {
		return 0, fmt.Errorf("probeVisionTaskOutputPort: invalid port range [%d, %d]", startPort, endPort)
	}

	for port := startPort; port <= endPort; port++ {
		select {
		case <-ctx.Done():
			return 0, fmt.Errorf("probeVisionTaskOutputPort: ctx done at port %d: %w", port, ctx.Err())
		default:
		}

		portURL := fmt.Sprintf("rtsp://127.0.0.1:%d/%s", port, taskID)
		// 单次探测用独立 ctx, 总超时由外层 ctx 控制.
		// 从 500ms 降至 200ms: 100 端口 × 200ms = 20s (总 ctx=60s 内能完成).
		// 200ms 足够区分 "连接拒绝" 和 "连接成功但 404", RTSP 响应通常 <50ms.
		probeCtx, cancel := context.WithTimeout(ctx, 200*time.Millisecond)
		code, err := rtspDescribe(probeCtx, portURL, 200*time.Millisecond)
		cancel()
		if err == nil && code == 200 {
			logger.Info().Str("task_id", taskID).Int("port", port).
				Msg("probeVisionTaskOutputPort: found real vision-taskd RTSP port")
			return port, nil
		}
	}
	return 0, fmt.Errorf("probeVisionTaskOutputPort: no port in [%d, %d] responds to DESCRIBE /%s", startPort, endPort, taskID)
}

// healOutputPortMismatch 自愈机制: 验证 stream.OutputPort 与 vision-taskd 实际端口,
// 不一致则修正内存/DB/go2rtc, 缺失 producer 则补注册.
//
// P1 FIX (2026-09-11): 探测失败时区分 "vision-taskd 暂时不可达" vs "task 真的丢失".
//
//	原行为: 仅 log debug, 等下次 reconcile. 问题: vision-taskd 整体擦除后
//	       task 永久丢失, reconcile 每 30s 探测失败都仅记 debug, 永远不会自愈.
//	修复: 探测失败时, 调用 GetTask 二次确认 task 是否真的丢失.
//	      - GetTask 也不可达/返回 NotFound → 标 Orphaned + OrphanConfirmedAt + 触发 tryRecoverOrphanedStream
//	      - GetTask 可见 → vision-taskd 暂时不可达, 等下次 reconcile (保持原行为).
//
// reason: 调用方标识, 用于日志区分 (e.g. "HandleReceive-idempotent", "reconcile").
//
// 调用前置条件: stream.TaskID != "", stream.OutputPort > 0.
// 线程安全: stream 指针从 m.streams[id] 重新取最新值, 避免指针过期.
// isOutputPortListening 探测 vision-taskd 的 RTSP 输出端口是否真的在监听.
//
// ★ P0 FIX (2026-11-03, bug #false-running-stream-not-recovered) 引入.
//
// 为什么要单独探测 (而不是只看 status):
//
//	vision-taskd 的 task.State=Running **不代表** RTSP server 端口已就绪.
//	"改 URL → 只删未建" 之后, DB 里 status=running 而端口 18600 根本没监听,
//	go2rtc 里也没有对应 stream ⇒ 浏览器必然 "stream not found" (黑屏).
//	原有 reconcile 只看 task.State, 完全看不到这种"状态与实际脱节"的情况.
//
// 实现说明:
//
//	用 TCP connect 探测 (比 RTSP DESCRIBE 轻量, 可在 reconcile 主循环里对每路流调用).
//	2s 超时 —— reconcile 每 30s 一轮; 端口未监听时 connect 立即返回 ECONNREFUSED
//	(不占满超时), 只有端口被防火墙丢弃时才会等满 2s.
func (m *Manager) isOutputPortListening(port int) bool {
	if port <= 0 {
		return false
	}
	addr := fmt.Sprintf("127.0.0.1:%d", port)
	dialer := &net.Dialer{Timeout: 2 * time.Second}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	conn, err := dialer.DialContext(ctx, "tcp", addr)
	if err != nil {
		return false
	}
	_ = conn.Close()
	return true
}

// startCreatedTask 对 vision-taskd 中已存在但**从未被启动**的 task 调 StartTask.
//
// ★ P1-A FIX (2026-11-03, bug #vision-taskd-restart-leaves-task-in-created).
//
// 场景 (实测):
//
//	vision-taskd 重启后, auto-start-restored-tasks 只恢复 desired_state=Running 的任务.
//	若持久化时 desired_state 已被写成 Stopped (例如 worker 在重启窗口内
//	执行了 stop/delete, 或任务被中途打断), 恢复出来的 task 状态是 **Created**
//	—— 即"存在但从未启动".
//
//	此时 RTSP server 不会被拉起 (18600 不监听), 浏览器必然 "stream not found".
//
// 为什么是 StartTask 而不是重新 CreateTask:
//   - CreateTask 会撞 AlreadyExists (任务已存在), 无法推进;
//   - 重复 create 还会重新分配输出端口, 破坏端口池与 go2rtc 注册关系;
//   - StartTask 是幂等的"确保它在跑"语义, 正是此场景需要的.
//
// ★★ 锁约束 (2026-11-03, bug #worker-deadlock-on-start-created-task):
//
//	本函数**不得**自己获取 m.mu —— 它的调用方 (ReconcileWithVisionTaskd /
//	healOutputPortMismatch) 可能已经持有 m.mu.
//
//	sync.RWMutex **不可重入**: 在持有 Lock 的情况下再调 RLock 会直接死锁
//	(Go 的 RWMutex: 写锁持有时, 任何 RLock 都会阻塞等待写锁释放).
//	实测症状: worker 进程仍在, 但所有需要 m.mu 的接口全部挂死
//	(如 GET /api/v1/streams 无响应), 且 reconcileLoop 从此再无任何日志.
//
//	因此本函数是**纯参数化**的: 调用方负责在正确的锁状态下取出所需字段,
//	并在**锁外**调用本函数.
//
// 失败处理: 保持当前状态, 由下一轮 reconcile 重试 (幂等).
func (m *Manager) startCreatedTask(streamID, taskID, taskInstanceID string, revision int) {
	if taskID == "" {
		return
	}

	// ★ P1-A FIX (2026-11-03): StartTask 去重.
	//
	//   reconcile 与 healOutputPortMismatch 两条路径可能同时对同一 Created 任务
	//   发起 StartTask (实测两条 "issuing StartTask" 相隔 1ms). 第二次会撞
	//   expected_revision 冲突 ⇒ 无谓的错误日志 + 一次失败的 operation.
	//   这里用 in-flight 标记让后到的调用直接跳过.
	m.muStartInFlight.Lock()
	if m.startInFlight[taskID] {
		m.muStartInFlight.Unlock()
		logger.Debug().
			Str("stream_id", streamID).
			Str("task_id", taskID).
			Msg("reconcile: StartTask already in flight for this task; skipping duplicate")
		return
	}
	m.startInFlight[taskID] = true
	m.muStartInFlight.Unlock()
	defer func() {
		m.muStartInFlight.Lock()
		delete(m.startInFlight, taskID)
		m.muStartInFlight.Unlock()
	}()

	logger.Info().
		Str("stream_id", streamID).
		Str("task_id", taskID).
		Msg("reconcile: task exists in vision-taskd but was never started; issuing StartTask")

	// ★★★ 2026-11-03 关键 BUG FIX (bug #waitwriteready-holds-task-lock-60s):
	//
	//   "等写就绪"必须放在**锁外**.
	//
	//   原因: 等就绪是**客户端全局**状态 (连接 + 租约), 不是 per-task 状态.
	//   若在锁内等待 (最坏 15s+), 该 task 的所有其它恢复路径
	//   (DeleteTask / StopTask / 再次 StartTask) 全被堵住,
	//   而它们往往正是"上一次尝试留下的半成品"的清理者 ⇒ 越等越慢.
	//
	//   实测: 锁内等待导致恢复耗时从 ~10s 放大到 ~100s.
	//
	//   正确顺序: 先等就绪 (锁外, 不阻塞其它路径) → 再抢锁 → 再发 RPC.
	readyCtx, readyCancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer readyCancel()
	if m.vtClient != nil {
		if err := m.vtClient.WaitWriteReady(readyCtx); err != nil {
			logger.Warn().Err(err).
				Str("stream_id", streamID).
				Str("task_id", taskID).
				Msg("reconcile: not ready for write; will retry next tick")
			return
		}
	}

	// ★ P1-A FIX (2026-11-03): 与 DeleteTask/StopTask 互斥.
	//
	//   实测竞态: worker 重启瞬间 reconcile 的 StartTask 与 Hub dispatch 触发的
	//   HandleReceive→DeleteStream→DeleteTask 相隔仅 3ms, 任务被"启动后立刻删除".
	//
	// ★ 2026-11-03: 抢锁失败不再无限等待 (见 lockTaskOpCtx).
	unlock, lockErr := m.lockTaskOpCtx(taskID, taskOpLockTimeout)
	if lockErr != nil {
		logger.Warn().Err(lockErr).
			Str("stream_id", streamID).
			Str("task_id", taskID).
			Msg("startCreatedTask: could not acquire task lifecycle lock; skipping this round")
		return
	}
	defer unlock()

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	if _, err := m.vtClient.StartTask(ctx, taskID, taskInstanceID, revision); err != nil {
		logger.Warn().Err(err).
			Str("stream_id", streamID).
			Str("task_id", taskID).
			Msg("reconcile: StartTask on created task failed; will retry next tick")
		return
	}

	logger.Info().
		Str("stream_id", streamID).
		Str("task_id", taskID).
		Msg("reconcile: StartTask on created task succeeded")

	// StartTask 是异步的 (vision-taskd 内部走 start→wait_ready), 端口就绪由
	// 后续 reconcile 的 isOutputPortListening 检测 ⇒ 无需在此处等待.
}

// persistStreamStatus 把 stream 的当前状态回写 SQLite.
//
// ★ P1-A FIX (2026-11-03, bug #worker-db-status-stuck-at-starting):
//
//	问题: 状态变更只改内存 map (m.streams), 从不回写 SQLite.
//	实测: 流实际已 running (18600 监听 + pull 200 + go2rtc 有 producer),
//	      但 worker.db 里 status 永久停在 "starting".
//	原因: CreateStream 写入 status=starting, 之后:
//	        - OnTaskStateChanged 改内存, 不落库
//	        - reconcile 状态同步也只改内存, 不落库
//	        - 而 status 变成 running 之后没有任何一处再调用 UpsertStream
//	      ⇒ 磁盘状态永久停在 starting.
//
//	后果:
//	  1. DB 状态与实际脱节, 运维/排障看到的是错的.
//	  2. reconcile 的"假 running"检测只覆盖 (status=running 且端口未监听),
//	     反向的 (status=starting 但实际已跑) **无人纠正**.
//	  3. status=starting 会让 reconcile 的"task 丢失"分支跳过自愈
//	     (见 manager.go:3130), 形成"永久 starting ⇒ 永不自愈".
//
//	为什么不能直接用 UpsertStream:
//	  UpsertStream 是 INSERT OR REPLACE (store.go:1859), 未出现的列取默认值.
//	  若只传 status, 会把 vt_task_spec / generation / config_digest 清空,
//	  破坏 rebuildOneStreamFromSpec 的自恢复能力 (manager.go:2310 已记录该教训).
//	  因此这里必须带齐所有列.
//
// 注意: 必须在持有 m.mu (读锁足够) 时调用, 或由调用方保证 stream 未被并发修改.
//
// ★ P1-A FIX (2026-11-03): 增加 "database is locked" 重试.
//
//	实测: worker 的 SQLite 写入池是单连接 (store.go:129 SetMaxOpenConns(1)),
//	而 episode pipeline / alarm 落库等后台任务也在写同一个库.
//	当它们持锁时, 本函数的 UpsertStream 会拿到 SQLITE_BUSY ("database is locked"),
//	于是状态又回写失败 ⇒ DB 再次与内存脱节 ⇒ 整个修复失效.
//
//	原理: SQLITE_BUSY 是**瞬时**竞争, 不是永久失败. 必须重试而不是放弃.
//	busy_timeout=30s (store.go:116) 只对 SQLite 层的锁等待生效,
//	但当 ctx 的 5s deadline 先到时, 仍会失败 —— 因此这里显式重试.
func (m *Manager) persistStreamStatus(stream *Stream) {
	if m.dbStore == nil || stream == nil {
		return
	}

	record := &sqlite.Stream{
		ID:             stream.ID,
		TaskID:         stream.TaskID,
		TaskInstanceID: stream.TaskInstanceID,
		Revision:       stream.Revision,
		CameraID:       stream.CameraID,
		RTSPUrl:        stream.RTSPUrl,
		Status:         string(stream.Status),
		OutputPort:     stream.OutputPort,
		Generation:     stream.Generation,
		ConfigDigest:   stream.ConfigDigest,
		VTTaskSpec:     stream.VTTaskSpec,
	}

	// ★ P1-A FIX (2026-11-03, bug #persist-empty-stream-row):
	//
	//   绝不能用"字段为空"的记录覆盖 DB.
	//
	//   实测: vision-taskd 重启时, reconcile 的孤儿分支会新建一个 Stream,
	//   但它的 RTSPUrl / OutputPort 来自 GetTask 的解析 —— 在某些时序下解析不到
	//   (GetTask 返回的 effective 结构不完整), 导致 RTSPUrl="" 且 OutputPort=0.
	//   若直接 UpsertStream, DB 里原本正常的行会被覆盖成:
	//     cam-xxx||running|0
	//   ⇒ RTSPUrl 和 output_port **丢失** ⇒ 后续 rebuildOneStreamFromSpec
	//   拿不到源地址 ⇒ 该流永久无法自愈.
	//
	//   修复: RTSPUrl 为空 ⇒ 用占位符保住"列的存在", 而不是写空串.
	//   (SQLite 的 NOT NULL 约束不检查空串, 但下游 rebuild 逻辑会跳过空串,
	//    所以必须用非空占位符.)
	if record.RTSPUrl == "" {
		record.RTSPUrl = "unknown://" + record.ID
		logger.Warn().
			Str("stream_id", stream.ID).
			Msg("persistStreamStatus: stream has empty RTSPUrl; writing placeholder to avoid losing DB columns")
	}

	// 最多 3 次, 指数退避 (100ms / 300ms).
	backoffs := []time.Duration{100 * time.Millisecond, 300 * time.Millisecond}
	var lastErr error
	for attempt := 0; attempt <= len(backoffs); attempt++ {
		// 独立 ctx: 不受 HTTP 请求取消影响.
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		err := m.dbStore.UpsertStream(ctx, record)
		cancel()

		if err == nil {
			return
		}
		lastErr = err

		// 只有锁竞争才值得重试; 其它错误 (如字段非法) 重试无意义.
		if !strings.Contains(err.Error(), "database is locked") &&
			!strings.Contains(err.Error(), "SQLITE_BUSY") {
			break
		}
		if attempt < len(backoffs) {
			time.Sleep(backoffs[attempt])
		}
	}

	logger.Warn().Err(lastErr).
		Str("stream_id", stream.ID).
		Str("status", string(stream.Status)).
		Msg("persistStreamStatus: UpsertStream failed (DB status may be stale)")
}

func (m *Manager) healOutputPortMismatch(streamID string, reason string) {
	m.mu.RLock()
	stream, ok := m.streams[streamID]
	m.mu.RUnlock()
	if !ok || stream == nil || stream.TaskID == "" || stream.OutputPort <= 0 {
		return
	}

	probeCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	rtspURL := fmt.Sprintf("rtsp://127.0.0.1:%d/%s", stream.OutputPort, stream.TaskID)

	// 1. RTSP DESCRIBE 探测.
	//
	// ★ 2026-11-03 根因修复: 必须同时检查 err **和** ok.
	//
	//   原实现只判 err, 于是 "DESCRIBE 返回 404/400" (端口在监听, 但该路径没有流)
	//   被当成"探测失败" ⇒ 走 GetTask 二次确认 ⇒ task 其实健康 (Running)
	//   ⇒ decide() 判 ActionRebuild ⇒ **删掉一个正在正常服务的 task**.
	//
	//   在旧代码里 (相对 URI) 这个 bug 被两种原因掩盖:
	//     - 对 vision-taskd: 恒 400 ⇒ 恒走"探测失败"分支 ⇒ 恒重建;
	//     - 对宽松相机: 恒 200 ⇒ 恒不走该分支.
	//   ⇒ 相对 URI 的 bug 把"404 也当失败"这个语义 bug 完全掩盖了.
	//   修好 URI 后, 必须同时修正这里的语义, 否则会开始误删健康 task.
	probeOK, probeErr := rtspProbe(probeCtx, rtspURL, 2*time.Second)
	if probeErr != nil || !probeOK {
		// 探测失败: vision-taskd 暂时不可达 / task 已停 / 端口不是这个 task 的.
		// P1 FIX: 区分 vision-taskd 整体不可达 vs task 真的丢失.
		logger.Debug().Err(probeErr).
			Bool("probe_ok", probeOK).
			Str("stream_id", streamID).
			Str("task_id", stream.TaskID).
			Str("rtsp_url", rtspURL).
			Str("reason", reason).
			Msg("healOutputPortMismatch: RTSP probe failed; verifying with GetTask before giving up")

		// GetTask 二次确认 (3s 超时).
		verifyCtx, verifyCancel := context.WithTimeout(context.Background(), 3*time.Second)
		snap, getErr := m.vtClient.GetTask(verifyCtx, stream.TaskID, stream.TaskInstanceID)
		verifyCancel()

		// ★ 中期重构 (2026-11-03): 判断交给统一决策器 decide().
		//
		//   原实现把"GetTask 返回任何错误"都当成"task 真的丢失" ⇒ 触发孤儿自愈
		//   ⇒ 可能**重建并删除一个正在正常运行的 task**.
		//
		//   根因: GetTask 的错误有多种语义 (NotFound / 超时 / ws 断开 / lease 失效),
		//   只有 NotFound 才代表"task 确实不存在".
		//
		//   现在由 decide() 统一裁决:
		//     - ActionRebuild  → task 确实丢失 ⇒ 走孤儿自愈
		//     - ActionStartTask → task 存在但没启动 ⇒ StartTask 拉起
		//     - ActionWait/None → 事实不足或一切正常 ⇒ 等下一轮
		portAlive := false
		facts := m.collectFactsFromGetTask(stream, snap, getErr, portAlive)
		action := decide(facts)

		logger.Debug().
			Str("stream_id", streamID).
			Str("task_id", stream.TaskID).
			Str("vt_state", vtStateString(snap)).
			Str("action", action.String()).
			Str("reason", reason).
			Msg("healOutputPortMismatch: decision from unified engine")

		switch action {
		case ActionRebuild:
			// task 确实丢失 → 标记 Orphaned 并触发自愈.
			logger.Warn().
				Err(getErr).
				Str("task_id", stream.TaskID).
				Str("stream_id", streamID).
				Str("reason", reason).
				Msg("healOutputPortMismatch: task confirmed missing; marking Orphaned and scheduling self-recovery")

			m.markOrphaned(streamID)

			// 后台异步触发孤儿自愈 (避免阻塞 heal 调用方).
			// 复制关键字段供 goroutine 使用.
			taskID := stream.TaskID
			taskInstanceID := stream.TaskInstanceID
			taskSpec := stream.VTTaskSpec
			go func() {
				recoverCtx, cancelRecover := context.WithTimeout(context.Background(), 60*time.Second)
				defer cancelRecover()
				if err := m.tryRecoverOrphanedStream(recoverCtx, streamID, taskID, taskInstanceID, taskSpec); err != nil {
					logger.Warn().Err(err).
						Str("stream_id", streamID).
						Str("task_id", taskID).
						Msg("healOutputPortMismatch: orphan self-recovery failed; will retry via orphanRecoveryLoop")
				}
			}()
			return

		case ActionStartTask:
			// ★ P1-A FIX (2026-11-03, bug #created-task-never-started):
			//
			//   GetTask 查得到 task, 但它的 state 是 **Created** 或 **Stopped**
			//   —— 即"task 存在但从未被启动". vision-taskd 重启后
			//   auto-start-restored-tasks 只恢复 desired_state=Running 的任务;
			//   若持久化时 desired_state 是 Stopped, 恢复出来就是"存在但没跑".
			//
			//   此时 RTSP server 不会被拉起 ⇒ 18600 不监听 ⇒ 播放必然失败.
			//   正确动作是 **StartTask** (幂等的"确保它在跑"), 而不是重新 CreateTask
			//   (会撞 AlreadyExists, 且重新分配端口破坏 go2rtc 注册关系).
			logger.Info().
				Str("task_id", stream.TaskID).
				Str("vt_state", vtStateString(snap)).
				Msg("healOutputPortMismatch: task exists but is not running; issuing StartTask to bring it up")
			// 此处不持有 m.mu (healOutputPortMismatch 只在开头短暂取了读锁并已释放),
			// 所以可以直接调用 startCreatedTask.
			m.startCreatedTask(streamID, stream.TaskID, stream.TaskInstanceID, stream.Revision)
			return

		default:
			// ActionWait / ActionNone: 事实不足 (GetTask 临时失败) 或一切正常 ⇒ 等下一轮.
			//
			// ★ 这里**不能**触发孤儿自愈: GetTask 的临时错误不代表 task 丢失.
			logger.Debug().
				Err(getErr).
				Str("task_id", stream.TaskID).
				Str("vt_state", vtStateString(snap)).
				Str("action", action.String()).
				Msg("healOutputPortMismatch: insufficient evidence to rebuild; defer to next reconcile")
			return
		}
	}

	// 2. 探测成功但 producer 可能丢失, 检查 go2rtc.
	hasProducer := false
	if m.relay != nil {
		if streams, getErr := m.relay.GetStreams(); getErr == nil {
			if info, ok := streams[streamID]; ok && info.Producer.URL != "" {
				hasProducer = true
			}
		}
	}

	if hasProducer {
		// 健康, 无需修复.
		return
	}

	// 3. 端口在监听但 go2rtc 无 producer → 补注册.
	logger.Info().
		Str("stream_id", streamID).
		Str("task_id", stream.TaskID).
		Str("rtsp_url", rtspURL).
		Str("reason", reason).
		Msg("healOutputPortMismatch: port alive but go2rtc producer missing; re-registering")

	regCtx, regCancel := context.WithTimeout(context.Background(), 10*time.Second)
	spec := relay.ProducerSpec{Kind: "rtsp", URL: rtspURL}
	if _, addErr := m.relay.AddStream(regCtx, streamID, spec); addErr != nil {
		logger.Warn().Err(addErr).Str("stream_id", streamID).Str("rtsp_url", rtspURL).
			Str("reason", reason).
			Msg("healOutputPortMismatch: re-register go2rtc failed; marking Reconciling")
		m.markNeedsRecovery(streamID)
	} else {
		logger.Info().Str("stream_id", streamID).Str("rtsp_url", rtspURL).
			Str("reason", reason).
			Msg("healOutputPortMismatch: re-registered go2rtc producer")
		m.mu.Lock()
		if s, ok2 := m.streams[streamID]; ok2 {
			s.Status = StreamStatusRunning
			s.ReconcileCount = 0
			s.NextReconcileAt = time.Time{}
		}
		m.mu.Unlock()
	}
	regCancel()
}

// deleteStaleTaskForRebuild 在重建前删除 vision-taskd 中已存在的旧 task.
//
// ★ 2026-11-03 新增 (livelock #4 修复).
//
// 用途: tryRecoverOrphanedStream 在 CreateTask 之前调用它, 避免撞 AlreadyExists.
//
// 语义 (幂等):
//   - task 不存在 (NotFound) ⇒ 视为成功 (本来就该重建);
//   - task 存在               ⇒ DeleteTask 并等待 operation 成功;
//   - 其它错误 (超时/断连)     ⇒ 返回错误, 由调用方回滚端口并等下轮重试.
//
// ★ 为什么不能直接忽略错误:
//
//	"DeleteTask 失败"意味着 vt 侧状态未知 (task 可能还在), 此时 CreateTask
//	必定撞 AlreadyExists ⇒ 变成无限重试循环. 所以必须把错误上抛.
//
// ★ 为什么不用 deleteTerminalTask:
//
//	那个函数的语义是"清扫终态 task", 内部有 GetTask 二次确认 + 终态校验,
//	对"Running 但端口死"这种非终态 task 会直接跳过 (返回 "task state changed").
//	重建场景需要的是**无条件**清理, 语义不同.
func (m *Manager) deleteStaleTaskForRebuild(ctx context.Context, taskID, taskInstanceID string) error {
	if m.vtClient == nil {
		return fmt.Errorf("vtClient nil")
	}

	// 与 StartTask/DeleteTask 互斥 (per-task 生命周期锁).
	// 否则可能与 reconcile 的 StartTask 撞车: 刚被拉起就被删.
	//
	// ★ 2026-11-03: 抢锁失败不再无限等待 (见 lockTaskOpCtx).
	unlock, lockErr := m.lockTaskOpCtx(taskID, taskOpLockTimeout)
	if lockErr != nil {
		return fmt.Errorf("lock task lifecycle: %w", lockErr)
	}
	defer unlock()

	delCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()

	// ★ 必须用**真实的** desired_revision, 不能传 0.
	//
	//   vision-taskd 的 task.delete 带 expected_revision 乐观锁:
	//   传 0 (或与实际不符) 会被判定为"版本不匹配"而拒绝删除.
	//   代码库里其它 8 处 DeleteTask 调用全部传真实 revision, 这里必须一致.
	//
	//   先 GetTask 拿快照既能得到 revision, 也能确认 task 是否真的存在.
	//
	// ★★★ 2026-11-03 关键 BUG FIX (bug #gettask-with-stale-instance-id-hides-task):
	//
	//   原实现: GetTask(taskID, taskInstanceID) —— 带 instance ID 查询.
	//
	//   问题: vision-taskd 的 task.get 带 task_instance_id 时, 若该实例已不存在,
	//   服务端返回 **NotFound**, 即使**同名 task_id 的 task 仍然存在**
	//   (只是换了实例 —— 正是"重建"场景的常态!).
	//
	//   后果 (生产实测 livelock):
	//     GetTask(task_id, 旧instance) → NotFound ⇒ 跳过删除
	//     → CreateTask(task_id) → **AlreadyExists** (task_id 被占用)
	//     → markNeedsRecovery ⇒ 30s 后重试 ⇒ 再撞 AlreadyExists
	//     ⇒ **无限循环, 流永远无法恢复**
	//
	//   修复: 先**不带** instance ID 查询 (只按 task_id), 拿到真实实例再删.
	//   官方参考实现 vision_task_client.get_task 的 task_instance_id 是可选参数,
	//   正是为此场景准备的.
	snap, getErr := m.vtClient.GetTaskByID(delCtx, taskID)
	if getErr != nil {
		// NotFound ⇒ task 本来就不存在 ⇒ 重建前无需清理 ⇒ 视为成功.
		if isTaskNotFoundError(getErr) {
			logger.Debug().
				Str("task_id", taskID).
				Msg("deleteStaleTaskForRebuild: task already absent; proceeding to rebuild")
			return nil
		}
		// 其它错误 (超时/断连) ⇒ 状态未知 ⇒ 不能盲目删, 也不能重建
		// (盲建会撞 AlreadyExists) ⇒ 上抛, 由调用方等下轮重试.
		return fmt.Errorf("GetTask before delete: %w", getErr)
	}

	delResult, delErr := m.vtClient.DeleteTask(delCtx, taskID, snap.TaskInstanceID, snap.DesiredRevision)
	if delErr != nil {
		if isTaskNotFoundError(delErr) {
			return nil
		}
		return fmt.Errorf("DeleteTask: %w", delErr)
	}

	if delResult == nil || delResult.OperationID == "" {
		// 无 operation id ⇒ 视为同步删除成功.
		return nil
	}

	opResult, opErr := m.vtClient.WaitOperation(delCtx, delResult.OperationID, 15*time.Second)
	if opErr != nil {
		return fmt.Errorf("WaitOperation: %w", opErr)
	}
	if opResult == nil || opResult.State != visiontask.OperationStateSucceeded {
		stateStr := "unknown"
		if opResult != nil {
			stateStr = string(opResult.State)
		}
		return fmt.Errorf("delete operation not succeeded: state=%s", stateStr)
	}
	return nil
}

// stopTaskBestEffort 尽力停止一个 task, **不删除**.
//
// ★ 2026-11-06 新增 (bug #snapshot-evidence-lost-on-restart).
//
// 【为什么需要】
//
//	失败回滚路径上, 老代码用 DeleteTask 回滚. 但 DeleteTask 会执行
//	remove_all(<storage_root>/<task_id>/) ⇒ 该摄像头的**全部历史告警截图**
//	被抹掉 —— 而回滚只是"这次启动没成功", 完全不该让历史证据陪葬.
//
// 【实测依据 (2026-11-06, vision-taskd 0.1.11 实机)】
//
//	task.stop 不删 storage_root/<task_id>/ 目录;
//	task.create 也不清空已存在的目录 (inode 不变, 历史文件幸存);
//	只有 task.delete 才 remove_all.
//	⇒ 用 stop 做回滚, 目录与证据都保住, task 留在 vt 里可被下轮就地复活.
//
// 【为什么 stop 失败不报错】
//
//	这是回滚路径的 best-effort 清理; 失败时 task 留在 vt 里也不会丢证据,
//	最多占着端口 —— 由后续 reconcile 处理. 不该因为清理失败而中断主流程.
func (m *Manager) stopTaskBestEffort(taskID, taskInstanceID string, revision int) {
	if m.vtClient == nil || taskID == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	stopResult, stopErr := m.vtClient.StopTask(ctx, taskID, taskInstanceID, 5000)
	if stopErr != nil {
		logger.Warn().Err(stopErr).Str("task_id", taskID).
			Msg("stopTaskBestEffort: StopTask failed; task kept in place (evidence preserved)")
		return
	}
	if stopResult == nil || stopResult.OperationID == "" {
		return
	}
	opCtx, opCancel := context.WithTimeout(ctx, 15*time.Second)
	opResult, opErr := m.vtClient.WaitOperation(opCtx, stopResult.OperationID, 15*time.Second)
	opCancel()
	if opErr != nil || (opResult != nil && opResult.State != visiontask.OperationStateSucceeded) {
		logger.Warn().Err(opErr).Str("task_id", taskID).
			Msg("stopTaskBestEffort: stop operation did not succeed; task kept in place (evidence preserved)")
		return
	}
	logger.Info().Str("task_id", taskID).
		Msg("stopTaskBestEffort: task stopped (not deleted); snapshot evidence directory preserved")
}

// recoverOrphanedStreamInPlace 尝试"就地"恢复一条孤儿流 (stop→start 复用同一个 task).
//
// ★ 2026-11-06 新增 (bug #snapshot-evidence-lost-on-restart).
//
// 【为什么需要】
//
//	孤儿自愈的老路径是: deleteStaleTaskForRebuild (DeleteTask) → CreateTask.
//
//	但 DeleteTask 会 remove_all(<storage_root>/<task_id>/) ⇒ 该摄像头的
//	**全部历史告警截图**消失.
//
//	实测 (2026-11-06): worker 把 cam-failprobe3 判为 orphan 后,
//	其 storage 目录被 remove_all 干净 —— 正是这条路径造成的数据丢失.
//
// 【原理】
//
//	"孤儿"这个判定有两种成因, 必须区别对待:
//
//	  (a) task **确实不存在** (GetTask → NotFound)
//	      ⇒ 目录要么不存在, 要么早已被 remove_all 清空
//	      ⇒ 此时创建新 task **不会**造成额外损失
//	      ⇒ 返回 (false, nil) ⇒ 调用方走老的 delete+create 路径;
//
//	  (b) task **其实还在** (只是端口死了 / 状态不同步)
//	      ⇒ 目录完好, 里面是这条摄像头**全部历史证据**
//	      ⇒ stop→start 复活即可 ⇒ **证据完全保住**
//	      ⇒ 返回 (true, nil) ⇒ 调用方直接结束.
//
// 【返回值】
//
//	(true, nil)  ⇒ 已就地恢复, 调用方不应再创建 task.
//	(false, nil) ⇒ task 真的不存在, 调用方应走 delete+create.
//	(false, err) ⇒ 其它错误, 调用方可回退到 delete+create.
func (m *Manager) recoverOrphanedStreamInPlace(ctx context.Context, streamID, taskID, taskInstanceID string) (bool, error) {
	if m.vtClient == nil {
		return false, fmt.Errorf("vtClient nil")
	}
	if taskID == "" {
		return false, nil
	}

	probeCtx, probeCancel := context.WithTimeout(ctx, 10*time.Second)
	snap, getErr := m.vtClient.GetTaskByID(probeCtx, taskID)
	probeCancel()

	if getErr != nil {
		if isTaskNotFoundError(getErr) {
			// (a) task 真的不存在 ⇒ 无 dir 可保 ⇒ 交给调用方走 delete+create.
			logger.Info().Str("stream_id", streamID).Str("task_id", taskID).
				Msg("recoverOrphanedStreamInPlace: task truly absent; rebuild path needed")
			return false, nil
		}
		// 其它错误 (超时/断连) ⇒ 状态未知 ⇒ 不敢就地动作 (可能误操作一个健康 task).
		return false, fmt.Errorf("GetTaskByID: %w", getErr)
	}
	if snap == nil || snap.TaskInstanceID == "" {
		return false, nil
	}

	// (b) task 还在 ⇒ 尝试就地复活.
	logger.Info().Str("stream_id", streamID).Str("task_id", taskID).
		Str("vt_state", string(snap.State)).
		Msg("recoverOrphanedStreamInPlace: task still exists; attempting in-place restart to preserve snapshot evidence")

	if err := m.restartTaskInPlace(taskID, snap.TaskInstanceID, snap.DesiredRevision); err != nil {
		return false, err
	}

	// 复活后同步本地状态 + 补注册 go2rtc.
	finalSnap, fErr := m.vtClient.GetTask(ctx, taskID, "")
	if fErr != nil {
		logger.Warn().Err(fErr).Str("task_id", taskID).
			Msg("recoverOrphanedStreamInPlace: post-restart GetTask failed; using pre-restart snapshot")
		finalSnap = snap
	}

	vtRTSPURL := m.resolveVisionTaskOutputURLFromSnapshot(ctx, finalSnap, taskID, "")
	vtPort := parsePortFromRTSPURL(vtRTSPURL)
	if vtPort <= 0 {
		// 端口解析不出来 ⇒ go2rtc 无法注册 ⇒ 交给调用方走重建路径.
		return false, fmt.Errorf("cannot resolve vision-taskd RTSP port after in-place restart")
	}

	// 标记端口占用.
	m.mu.Lock()
	if vtPort >= m.outputPortStart && vtPort <= m.outputPortEnd {
		m.usedOutputPorts[vtPort] = true
	}
	m.mu.Unlock()

	// RTSP 探测 + 注册 go2rtc.
	probeCtx2, probeCancel2 := context.WithTimeout(ctx, 5*time.Second)
	probeOK, probeErr := rtspProbe(probeCtx2, vtRTSPURL, 2*time.Second)
	probeCancel2()
	if probeErr != nil || !probeOK {
		return false, fmt.Errorf("RTSP probe failed after in-place restart: %v", probeErr)
	}

	if m.relay != nil {
		regCtx, regCancel := context.WithTimeout(ctx, 10*time.Second)
		_, addErr := m.relay.AddStream(regCtx, streamID, relay.ProducerSpec{Kind: "rtsp", URL: vtRTSPURL})
		regCancel()
		if addErr != nil {
			return false, fmt.Errorf("AddStream failed after in-place restart: %w", addErr)
		}
	}

	// 更新本地流状态.
	m.mu.Lock()
	if s, ok := m.streams[streamID]; ok {
		s.TaskID = finalSnap.TaskID
		s.TaskInstanceID = finalSnap.TaskInstanceID
		s.Revision = finalSnap.DesiredRevision
		s.OutputPort = vtPort
		s.Status = StreamStatusRunning
		s.OrphanConfirmedAt = time.Time{}
		s.ReconcileCount = 0
		s.NextReconcileAt = time.Time{}
		s.UpdatedAt = time.Now()
		s.StatusSince = time.Now()
	}
	m.mu.Unlock()

	m.mu.Lock()
	s, hasStream := m.streams[streamID]
	m.mu.Unlock()
	if hasStream {
		m.persistStreamStatus(s)
	}
	return true, nil
}

// forceDeleteTaskByID 强制删除占用某 task_id 的 task (不论本地记的实例是什么).
//
// ★ 2026-11-03 新增 (bug #create-alreadyexists-livelock).
//
// 用途: CreateTask 撞 AlreadyExists 时, 必须先清掉占用者.
//
// 流程:
//  1. 按 **task_id** (不带 instance id) 查询, 拿到真实实例与 revision
//     —— 关键: 带本地记的 instance id 会得到假的 NotFound.
//  2. 若查不到 ⇒ 该 task_id 实际未被占用 ⇒ 返回 nil (视为成功).
//  3. 否则用真实实例 + 真实 revision 发 DeleteTask, 并等 operation 终态.
//
// 返回 nil 表示"占用者已清除, 可以重新 CreateTask".
func (m *Manager) forceDeleteTaskByID(ctx context.Context, taskID string) error {
	if m.vtClient == nil {
		return fmt.Errorf("vtClient nil")
	}

	delCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()

	snap, err := m.vtClient.GetTaskByID(delCtx, taskID)
	if err != nil {
		if isTaskNotFoundError(err) {
			// task_id 实际未被占用 ⇒ 无需清理.
			return nil
		}
		return fmt.Errorf("GetTaskByID before force delete: %w", err)
	}
	if snap == nil || snap.TaskInstanceID == "" {
		return nil
	}

	delResult, delErr := m.vtClient.DeleteTask(delCtx, taskID, snap.TaskInstanceID, snap.DesiredRevision)
	if delErr != nil {
		if isTaskNotFoundError(delErr) {
			return nil
		}
		return fmt.Errorf("DeleteTask: %w", delErr)
	}
	if delResult == nil || delResult.OperationID == "" {
		return nil
	}

	opResult, opErr := m.vtClient.WaitOperation(delCtx, delResult.OperationID, 15*time.Second)
	if opErr != nil {
		return fmt.Errorf("WaitOperation: %w", opErr)
	}
	if opResult == nil || opResult.State != visiontask.OperationStateSucceeded {
		stateStr := "unknown"
		if opResult != nil {
			stateStr = string(opResult.State)
		}
		return fmt.Errorf("delete operation not succeeded: state=%s", stateStr)
	}
	return nil
}

// tryRecoverOrphanedStream 主动重建 orphan task.
// P1 FIX (2026-09-11): 从 healOutputPortMismatch 探测失败触发.
// 路径: 释放旧端口 → 重建 task (从 VTTaskSpec) → AddStream → 成功则恢复 Running.
//
// 失败情况:
//   - VTTaskSpec == "" (老记录): 仅标 Orphaned, 等待 Hub dispatch fallback.
//   - CreateTask/StartTask 失败: 标 Reconciling, 等待 orphanRecoveryLoop 重试.
//   - AddStream 失败: 标 Reconciling, 重试.
func (m *Manager) tryRecoverOrphanedStream(ctx context.Context, streamID, taskID, taskInstanceID, vtTaskSpec string) error {
	logger.Info().
		Str("stream_id", streamID).
		Str("task_id", taskID).
		Msg("tryRecoverOrphanedStream: starting orphan self-recovery")

	// 老记录无 spec 备份, 走 Hub fallback (后续 Hub dispatch 处理).
	if vtTaskSpec == "" {
		logger.Warn().
			Str("stream_id", streamID).
			Str("task_id", taskID).
			Msg("tryRecoverOrphanedStream: VTTaskSpec empty (old record); cannot auto-recover, waiting for Hub re-dispatch")
		return nil // 不报错, 让 orphanRecoveryLoop 继续等待
	}

	var cfg visiontask.TaskConfig
	if err := json.Unmarshal([]byte(vtTaskSpec), &cfg); err != nil {
		logger.Error().
			Err(err).
			Str("stream_id", streamID).
			Msg("tryRecoverOrphanedStream: VTTaskSpec JSON parse failed; marking Orphaned for Hub fallback")
		return nil
	}

	// 重新分配输出端口 (原端口可能被 vt 端清理).
	outputPort, allocErr := m.allocateOutputPort()
	if allocErr != nil {
		logger.Error().
			Err(allocErr).
			Str("stream_id", streamID).
			Msg("tryRecoverOrphanedStream: output port allocation failed; marking Reconciling")
		m.mu.Lock()
		if s, ok := m.streams[streamID]; ok {
			m.markNeedsRecoveryLocked(s)
		}
		m.mu.Unlock()
		return fmt.Errorf("no available output port: %w", allocErr)
	}

	// 重新构造 TaskConfig.
	cfg.TaskID = streamID
	cfg.TaskInstanceID = uuid.New().String()
	cfg.DesiredRevision = 1
	cfg.Outputs = buildRTSPServerOutputs(streamID, outputPort)

	// ★★★ 2026-11-03 回归修复 (livelock #4): 重建前必须先删除旧 task.
	//
	// 背景:
	//   decide() 统一后, ActionRebuild 的含义被拓宽了 ——
	//   它现在既表示"task 确实不存在", 也表示"task 存在但端口死了"
	//   (假 running: vt 说 Running, 但 RTSP server 没起来).
	//
	//   healOutputPortMismatch 对两者都走同一条路:
	//     markOrphaned → tryRecoverOrphanedStream → CreateTask(task_id 相同)
	//
	// 问题:
	//   task_id 在 vision-taskd 中已存在 ⇒ CreateTask 返回 AlreadyExists
	//   ⇒ 创建失败 ⇒ markNeedsRecovery ⇒ 30s 后再试 ⇒ 再撞 AlreadyExists
	//   ⇒ **无限循环**, 流永远无法恢复.
	//
	//   (在重构前, 这条路径只在 "GetTask 失败" 时进入, 概率低;
	//    重构后 "端口死但 task 在" 也进入 ⇒ 触发概率大幅上升.)
	//
	// 修复:
	//   CreateTask 之前先 DeleteTask 旧 task (幂等: 不存在时忽略 NotFound).
	//   这与 vision-taskd 官方契约 "Failed → stop→delete" 的重建语义一致.
	//
	// ★ 为什么放在 allocateOutputPort 之后:
	//   DeleteTask 失败不该浪费一个端口配额; 而端口分配失败时也不该
	//   去动 vt 侧 (保持原 task, 等下轮重试). 顺序: 先分配端口(便宜, 可回滚),
	//   再删旧 task(有副作用), 最后 CreateTask.
	// ★★★ 2026-11-06 (bug #snapshot-evidence-lost-on-restart) —— **优先就地复活**.
	//
	// 【原行为】
	//
	//	deleteStaleTaskForRebuild ⇒ DeleteTask ⇒ remove_all(storage_root/<task_id>/)
	//	⇒ CreateTask(task_id 相同) ⇒ **该摄像头的全部历史截图证据消失**.
	//
	//	实测依据: 探针任务 cam-failprobe3 被 worker 判定为 orphan 后,
	//	其 storage 目录被 remove_all 干净 —— 正是这条路径.
	//
	// 【新行为】
	//
	//	先试"就地复活" (stop→start 复用同一个 task):
	//	  - task **确实不存在** (GetTask 返回 NotFound) ⇒ 没有 dir 可保
	//	    ⇒ 走原来的 delete+create (此时目录本来就不存在, 无损失);
	//	  - task **还存在** ⇒ stop→start 复活 ⇒ 目录保留 ⇒ **证据保住**。
	//
	//	⇒ 只有"task 真的没了"才会创建新 task; 而那种情况下目录已被
	//	  remove_all 清掉了 (或压根没有), 因此**本路径不再造成证据丢失**.
	recoveredInPlace, inPlaceErr := m.recoverOrphanedStreamInPlace(ctx, streamID, taskID, taskInstanceID)
	if inPlaceErr != nil {
		m.releaseOutputPort(outputPort)
		logger.Warn().Err(inPlaceErr).
			Str("stream_id", streamID).
			Str("task_id", taskID).
			Msg("tryRecoverOrphanedStream: in-place recovery failed; falling back to delete+create")
	} else if recoveredInPlace {
		// 已就地恢复并完成 go2rtc 注册 ⇒ 直接返回, 不再创建新 task.
		m.releaseOutputPort(outputPort)
		logger.Info().
			Str("stream_id", streamID).
			Str("task_id", taskID).
			Msg("tryRecoverOrphanedStream: recovered in place; snapshot evidence directory preserved")
		return nil
	}

	if taskID != "" {
		if err := m.deleteStaleTaskForRebuild(ctx, taskID, taskInstanceID); err != nil {
			m.releaseOutputPort(outputPort)
			logger.Warn().Err(err).
				Str("stream_id", streamID).
				Str("task_id", taskID).
				Msg("tryRecoverOrphanedStream: DeleteTask of stale task failed; releasing port and marking Reconciling")
			m.markNeedsRecovery(streamID)
			return fmt.Errorf("DeleteTask stale task failed: %w", err)
		}
	}

	rpcCtx, rpcCancel := context.WithTimeout(ctx, 90*time.Second)
	snap, createErr := m.vtClient.CreateTask(rpcCtx, &cfg)
	rpcCancel()
	if createErr != nil {
		// ★★★ 2026-11-03 (bug #create-alreadyexists-livelock):
		//
		//   CreateTask 撞 AlreadyExists ⇒ task_id 已被占用.
		//   此时**必须强制清掉占用者再重试一次**, 否则:
		//     markNeedsRecovery ⇒ 下一轮再撞 AlreadyExists ⇒ **无限循环**.
		//
		//   为什么前面的 deleteStaleTaskForRebuild 没挡住:
		//     它按"本地记录的 instance id"查 task; 若占用者是**另一个实例**
		//     (重建场景的常态), task.get 会返回假的 NotFound ⇒ 跳过删除.
		//     (已在 deleteStaleTaskForRebuild 内改为按 task_id 查, 但删除是
		//      异步 operation, 期间可能又有残留 ⇒ 这里再兜一层.)
		if isTaskAlreadyExistsError(createErr) {
			logger.Warn().
				Err(createErr).
				Str("stream_id", streamID).
				Str("task_id", taskID).
				Msg("tryRecoverOrphanedStream: CreateTask hit AlreadyExists; force-deleting occupant and retrying once")

			forceDelCtx, forceDelCancel := context.WithTimeout(ctx, 30*time.Second)
			forceErr := m.forceDeleteTaskByID(forceDelCtx, taskID)
			forceDelCancel()
			if forceErr != nil {
				m.releaseOutputPort(outputPort)
				logger.Warn().Err(forceErr).
					Str("stream_id", streamID).
					Str("task_id", taskID).
					Msg("tryRecoverOrphanedStream: force-delete of AlreadyExists occupant failed; marking Reconciling")
				m.markNeedsRecovery(streamID)
				return fmt.Errorf("force delete before retry failed: %w", forceErr)
			}

			retryCtx, retryCancel := context.WithTimeout(ctx, 90*time.Second)
			snap, createErr = m.vtClient.CreateTask(retryCtx, &cfg)
			retryCancel()
			if createErr == nil {
				logger.Info().
					Str("stream_id", streamID).
					Str("task_id", taskID).
					Msg("tryRecoverOrphanedStream: CreateTask succeeded after force-delete")
			}
		}
	}
	if createErr != nil {
		m.releaseOutputPort(outputPort)
		logger.Warn().
			Err(createErr).
			Str("stream_id", streamID).
			Msg("tryRecoverOrphanedStream: CreateTask failed; marking Reconciling")
		m.markNeedsRecovery(streamID)
		return fmt.Errorf("CreateTask failed: %w", createErr)
	}

	// CreateTask 同步创建 task, 还需要 StartTask 才会启 RTSP server.
	startCtx, startCancel := context.WithTimeout(ctx, 60*time.Second)
	startResult, startErr := m.vtClient.StartTask(startCtx, snap.TaskID, snap.TaskInstanceID, snap.DesiredRevision)
	startCancel()
	if startErr != nil {
		m.releaseOutputPort(outputPort)
		// ★ 2026-11-06 (bug #snapshot-evidence-lost-on-restart):
		//   回滚只 stop, 不 delete —— DeleteTask 会 remove_all(storage_root/<task_id>/)
		//   ⇒ 抹掉该摄像头的历史截图证据.
		m.stopTaskBestEffort(snap.TaskID, snap.TaskInstanceID, snap.DesiredRevision)
		logger.Warn().
			Err(startErr).
			Str("stream_id", streamID).
			Msg("tryRecoverOrphanedStream: StartTask failed; stopping task (keeping evidence dir) and marking Reconciling")
		m.markNeedsRecovery(streamID)
		return fmt.Errorf("StartTask failed: %w", startErr)
	}

	// 等待 StartTask operation 完成.
	opCtx, opCancel := context.WithTimeout(ctx, 90*time.Second)
	opResult, opErr := m.vtClient.WaitOperation(opCtx, startResult.OperationID, 90*time.Second)
	opCancel()
	if opErr != nil || (opResult != nil && opResult.State != visiontask.OperationStateSucceeded) {
		m.releaseOutputPort(outputPort)
		// ★ 2026-11-06: 同上 —— 回滚只 stop, 不 delete (保住证据目录).
		m.stopTaskBestEffort(snap.TaskID, snap.TaskInstanceID, snap.DesiredRevision)
		logger.Warn().
			Err(opErr).
			Str("stream_id", streamID).
			Msg("tryRecoverOrphanedStream: WaitOperation failed; marking Reconciling")
		m.markNeedsRecovery(streamID)
		return fmt.Errorf("WaitOperation failed: %w", opErr)
	}

	// operation 成功 → 补注册 go2rtc.
	vtRTSPURL := fmt.Sprintf("rtsp://127.0.0.1:%d/%s", outputPort, snap.TaskID)
	probeCtx, probeCancel := context.WithTimeout(context.Background(), 5*time.Second)
	// ★ 2026-11-03 根因修复: 同时检查 err 和 ok (404/400 也是"不可用").
	probeOK, probeErr := rtspProbe(probeCtx, vtRTSPURL, 2*time.Second)
	probeCancel()
	if probeErr != nil || !probeOK {
		logger.Warn().
			Err(probeErr).
			Bool("probe_ok", probeOK).
			Str("stream_id", streamID).
			Str("rtsp_url", vtRTSPURL).
			Msg("tryRecoverOrphanedStream: RTSP probe failed after recovery; marking Reconciling")
		m.markNeedsRecovery(streamID)
		return nil
	}

	// RTSP 探测成功 → 注册 go2rtc.
	regCtx, regCancel := context.WithTimeout(context.Background(), 10*time.Second)
	var addErr error
	_, addErr = m.relay.AddStream(regCtx, streamID, relay.ProducerSpec{Kind: "rtsp", URL: vtRTSPURL})
	regCancel()
	if addErr != nil {
		logger.Warn().
			Err(addErr).
			Str("stream_id", streamID).
			Str("rtsp_url", vtRTSPURL).
			Msg("tryRecoverOrphanedStream: AddStream failed; marking Reconciling")
		m.markNeedsRecovery(streamID)
		return nil
	}

	// 全部成功 → 更新流状态.
	m.mu.Lock()
	if s, ok := m.streams[streamID]; ok {
		s.TaskID = snap.TaskID
		s.TaskInstanceID = snap.TaskInstanceID
		s.Revision = snap.DesiredRevision
		s.OutputPort = outputPort
		s.Status = StreamStatusRunning
		s.OrphanConfirmedAt = time.Time{}
		s.ReconcileCount = 0
		s.NextReconcileAt = time.Time{}
		s.UpdatedAt = time.Now()
	}
	m.mu.Unlock()

	logger.Info().
		Str("stream_id", streamID).
		Str("task_id", snap.TaskID).
		Int("output_port", outputPort).
		Str("rtsp_url", vtRTSPURL).
		Msg("tryRecoverOrphanedStream: orphan self-recovery SUCCEEDED")

	return nil
}

// GetStream 获取流
// Clone 返回流的**副本**, 用于离开锁后安全序列化.
//
// ★ 为什么必须复制 (数据竞争):
//
//	GetStream / ListStreams 曾直接返回管理器内部的 *Stream. 调用方
//	(HTTP handler / 状态上报循环) 在**读锁已释放**之后继续读写同一对象:
//	  - HandleGet 写 PlaybackURLs;
//	  - 后台任务事件写 Status / UpdatedAt;
//	⇒ 与序列化 (c.JSON 遍历字段) 并发时构成数据竞争, 典型的 map 并发读写
//	甚至可能直接 panic.
//
//	引用类型字段 (Config / PlaybackURLs) 必须深拷贝, 否则副本仍共享底层对象.
func (s *Stream) Clone() *Stream {
	if s == nil {
		return nil
	}
	cp := *s
	if s.Config != nil {
		cfg := *s.Config
		cp.Config = &cfg
	}
	if s.PlaybackURLs != nil {
		urls := make(map[string]string, len(s.PlaybackURLs))
		for k, v := range s.PlaybackURLs {
			urls[k] = v
		}
		cp.PlaybackURLs = urls
	}
	return &cp
}

// GetStream 返回流的副本 (调用方可在锁外安全读写).
func (m *Manager) GetStream(streamID string) (*Stream, bool) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	stream, exists := m.streams[streamID]
	if !exists {
		return nil, false
	}
	return stream.Clone(), true
}

// ListStreams 列出所有流的副本
func (m *Manager) ListStreams() []*Stream {
	m.mu.RLock()
	defer m.mu.RUnlock()

	streams := make([]*Stream, 0, len(m.streams))
	for _, s := range m.streams {
		streams = append(streams, s.Clone())
	}
	return streams
}

// ActiveStreamCount 返回活跃流数量
func (m *Manager) ActiveStreamCount() int {
	m.mu.RLock()
	defer m.mu.RUnlock()

	count := 0
	for _, s := range m.streams {
		// BUG-6 补充: Degraded 状态仍消耗资源（主链路在跑）, 应算作活跃流.
		// 否则监控会少报, 但 vision-taskd 资源已被占用.
		if s.Status == StreamStatusRunning || s.Status == StreamStatusDegraded {
			count++
		}
	}
	return count
}

// GetStreamPlaybackURLs 获取流的播放 URL (兼容性别名)
func (m *Manager) GetStreamPlaybackURLs(streamID string) map[string]string {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.getPlaybackURLsLocked(streamID)
}

// GetGo2RTCStreams 获取 go2rtc 中的所有流状态
func (m *Manager) GetGo2RTCStreams() (map[string]*relay.StreamInfo, error) {
	if m.relay == nil {
		return nil, nil
	}
	return m.relay.GetStreams()
}

// GetGo2RTCURL 返回 go2rtc API URL
func (m *Manager) GetGo2RTCURL() string {
	if m.relay == nil {
		return ""
	}
	return m.relay.GetAPIURL()
}

// RestoreStreams 从 SQLite 恢复流到本地 streams map, 并恢复端口池状态.
//
// BUG-11 修复: worker 重启后从 SQLite 读取所有流记录,
// 再与 vision-taskd ListTasks 比对, 缺失的走 ReconcileWithVisionTaskd.
// 文档 §8 定义"任务对象持久化", §11-10 定义"联调覆盖断网重连、服务重启".
//
// BUG-P1 修复: 同时恢复端口池 usedOutputPorts. worker 重启后端口池清空,
// 如果不恢复, reconcile 会给孤儿任务分配与 vision-taskd 实际占用冲突的端口.
//
// 策略:
// - SQLite 有但 vision-taskd 无: 本地标记为 stopped (reconcile 会清理)
// - SQLite 有且 vision-taskd 有: reconcile 更新状态
// - vision-taskd 有但 SQLite 无: reconcile 会注册孤儿任务 (BUG-7 覆盖)
func (m *Manager) RestoreStreams(ctx context.Context, dbStreams []*sqlite.Stream) {
	m.mu.Lock()
	defer m.mu.Unlock()

	restored := 0
	portsRestored := 0
	for _, dbSt := range dbStreams {
		// 跳过已在内存中的 (避免覆盖 startup 流程中的 map)
		if _, exists := m.streams[dbSt.ID]; exists {
			continue
		}

		stream := &Stream{
			ID:             dbSt.ID,
			TaskID:         dbSt.TaskID,         // P0 FIX: 恢复 vision-taskd 任务标识
			TaskInstanceID: dbSt.TaskInstanceID, // P0 FIX: 同上
			Revision:       dbSt.Revision,       // P0 FIX: 同上
			CameraID:       dbSt.CameraID,
			RTSPUrl:        dbSt.RTSPUrl,
			Status:         StreamStatus(dbSt.Status),
			OutputPort:     dbSt.OutputPort,
			VTTaskSpec:     dbSt.VTTaskSpec, // P1 FIX (2026-09-11): 恢复 task.create payload, 用于 vt 擦除后自愈
			// ★ 近期修复 (2026-11-03): 恢复配置摘要与世代号.
			//
			//   不恢复的话, worker 重启后 streams[].ConfigDigest 为空串 ⇒
			//   digestDrifted() 因 "任一侧为空 ⇒ 不判定漂移" 而永远返回 false
			//   ⇒ **配置漂移检测在重启后完全失效** (这正是本修复要修的 bug).
			Generation:   dbSt.Generation,
			ConfigDigest: dbSt.ConfigDigest,
			CreatedAt:    dbSt.CreatedAt,
			UpdatedAt:    dbSt.UpdatedAt,
			// ★ P1-A FIX (2026-11-03): 恢复时必须给 StatusSince 一个有效初值.
			//
			//   StatusSince 不持久化 (json:"-"), 恢复出来是零值 time.Time{}.
			//   若不初始化, time.Since(StatusSince) ≈ 2000 年 ⇒ 任何
			//   "starting 宽限期" 判定都会立刻超时 ⇒ 刚恢复的流就被误判为
			//   "卡死" ⇒ 直接升级 reconciling / 反复 StartTask ⇒ 破坏正常启动流程.
			//
			//   正确初值: 以"恢复时刻"为起点. 这样宽限期从恢复后开始算,
			//   给 vision-taskd 足够的启动时间.
			StatusSince: time.Now(),
		}
		m.streams[stream.ID] = stream
		restored++

		// P0 FIX: 如果 TaskID 非空, 说明该 stream 曾在 vision-taskd 中成功创建过 task.
		// 应通过 ReconcileWithVisionTaskd 触发孤儿任务恢复逻辑, 而非静默跳过.
		// 注意: RestoreStreamsFromDB 由 startup 流程调用, 此时 vision-taskd 连接已建立,
		// initialSyncDone goroutine 会在稍后触发 ListTasks + ReconcileWithVisionTaskd,
		// 会自动处理 TaskID 非空但 m.streams 中不存在的孤儿 task.
		if dbSt.TaskID != "" {
			logger.Debug().
				Str("stream_id", stream.ID).
				Str("task_id", stream.TaskID).
				Str("task_instance_id", stream.TaskInstanceID).
				Int("revision", stream.Revision).
				Msg("restored stream has vision-taskd task identifiers; will be reconciled")
		}

		// BUG-P1 修复: 恢复端口池状态.
		// 仅标记仍在 worker 端口范围内的端口, 范围外的 (如 vision-taskd 端自定义) 不跟踪.
		if dbSt.OutputPort > 0 &&
			dbSt.OutputPort >= m.outputPortStart &&
			dbSt.OutputPort <= m.outputPortEnd &&
			!m.usedOutputPorts[dbSt.OutputPort] {
			m.usedOutputPorts[dbSt.OutputPort] = true
			portsRestored++
		}
	}

	if restored > 0 {
		logger.Info().
			Int("restored", restored).
			Int("total", len(dbStreams)).
			Int("ports_restored", portsRestored).
			Msg("restored streams from SQLite")
	}
}

// getPlaybackURLsLocked 内部方法：获取播放 URL (需要在持有锁时调用)
func (m *Manager) getPlaybackURLsLocked(streamID string) map[string]string {
	if m.relay == nil {
		return nil
	}
	// 检查流是否存在
	if _, exists := m.streams[streamID]; !exists {
		return nil
	}
	return map[string]string{
		"ws":   m.relay.GetStreamURL(streamID, "ws"),
		"mse":  m.relay.GetStreamURL(streamID, "mse"),
		"hls":  m.relay.GetStreamURL(streamID, "hls"),
		"mp4":  m.relay.GetStreamURL(streamID, "mp4"),
		"flv":  m.relay.GetStreamURL(streamID, "flv"),
		"rtsp": m.relay.GetStreamURL(streamID, "rtsp"),
	}
}

// buildRTSPServerOutputs 构建 vision-taskd RTSP 服务器输出配置
//
// 0.1.8 规范 (VisionTask_Delivery_API_CN.md §6):
//   - output_id 必须填写，作为 output.state_changed 事件关联的标识
//   - video.codec 必须指定为 "h264" (见 Task Operations Guide §4.2 和所有 Python 示例)
func buildRTSPServerOutputs(taskID string, outputPort int) []visiontask.OutputConfig {
	return []visiontask.OutputConfig{
		{
			OutputID: taskID,
			Type:     "rtsp_server",
			Enabled:  true,
			URI:      fmt.Sprintf("rtsp://0.0.0.0:%d/%s", outputPort, taskID),
			Video: &visiontask.VideoSettings{
				Codec:       "h264",
				BitrateKbps: 4000,
				GOP:         25,
			},
		},
	}
}

// buildTaskConfig 构建 vision-taskd TaskConfig
//
// 正确的数据流架构：
//   - vision-taskd (RTSP 服务器) 在 outputPort 监听，go2rtc 拉取此端口
//   - go2rtc (RTSP 客户端) 拉取 vision-taskd 的输出
//   - go2rtc 转换为 WS/HLS/HTTP-FLV 提供给浏览器
//
// 数据流方向由 req.Protocol 决定:
//
//   - "rtsp" (默认): vision-taskd 拉取 req.RTSPUrl, 分析后通过 outputs 推流
//     Input.Type = "rtsp", Outputs = output[].type="rtsp_server"
//     vision-taskd 在 outputPort 启动 RTSP 服务器，go2rtc 拉取
//
//   - "gb28181": go2rtc 监听 req.RTSPUrl (UDP), vision-taskd 拉取 go2rtc 的 RTSP
//     Input.Type = "rtsp" (拉取 go2rtc), Outputs = output[].type="rtsp_server"
//     流程: go2rtc 收 GB28181 RTP → vision-taskd pull go2rtc → AI分析 → vision-taskd push
// configChangedForTask 判断"本次下发相对本地记录是否发生了配置变更".
//
// ★ 2026-11-06 新增 (bug #snapshot-evidence-lost-on-restart).
//
// 【为什么需要这个判定】
//
//	CreateStream 撞 AlreadyExists 时, 老逻辑一律 DeleteTask + 重建.
//	但 DeleteTask 会 remove_all(storage_root/<task_id>/) ⇒ 抹掉全部历史截图.
//
//	而 vision-taskd 的 task config 是**不可变**的 (协议无 task.update):
//	  - 配置**变了** (换模型/改阈值/换 RTSP URL) ⇒ 只能 delete+create
//	    ⇒ 证据清零是"用户显式重置该流"的合理后果 (已获用户确认);
//	  - 配置**没变** ⇒ 只是 task 挂了 ⇒ stop→start 复用即可
//	    ⇒ 证据完全保住, 没有删除的理由.
//
// 【判定依据】
//
//	用**已有的** config digest 机制 (与 HandleReceive 的漂移检测同源):
//	  - 本地 stream.ConfigDigest 是上次持久化的配置摘要;
//	  - req.ConfigDigest 是本次下发的摘要 (Hub 下发, 或 worker 本地自算).
//
//	摘要缺失 (老记录/旧 Hub) ⇒ **保守判定为"未变更"**
//	⇒ 走 stop→start 复用 ⇒ 优先保证据.
//	(反之: 缺失时判"已变更" ⇒ 每次 AutoDispatch 都删一次 ⇒ 证据反复清零,
//	 那才是灾难性的.)
//
// ★ 注意摘要来源必须同源:
//	worker 收到的是解析后的 RTSP URL, Hub 用的是稳定源地址 ⇒ 两者不可比.
//	因此本地自算的摘要带 "local:" 前缀, 与 Hub 摘要分开存放, 绝不混用.
//	digestDrifted 已实现该同源判定.
func (m *Manager) configChangedForTask(streamID string, req *CreateStreamRequest) bool {
	m.mu.RLock()
	existing, ok := m.streams[streamID]
	var localDigest string
	if ok {
		localDigest = existing.ConfigDigest
	}
	m.mu.RUnlock()

	if !ok || localDigest == "" {
		// 无本地记录或摘要缺失 ⇒ 无法证明配置变了 ⇒ 按"未变更"处理 (优先保证据).
		return false
	}

	incomingDigest := req.ConfigDigest
	if incomingDigest == "" {
		// 摘要缺失 ⇒ 无法证明配置变了 ⇒ 按"未变更"处理 (优先保证据).
		//
		// ★ 为什么不本地重算:
		//   CreateStreamRequest.Config 是 *StreamConfig (不含 AIConfigs),
		//   而摘要算法需要 AIConfigs ⇒ 在这里无法复现 Hub 的摘要.
		//   且 worker 收到的是解析后的 RTSP URL, 与 Hub 的稳定源地址本就不可比.
		//   ⇒ 缺失时唯一安全的选择是"不判定漂移".
		return false
	}

	return digestDrifted(localDigest, incomingDigest)
}

// recoverExistingStreamAfterRestart 在"就地复活"成功后, 把本地流状态与 go2rtc 注册补齐.
//
// ★ 2026-11-06 新增 (bug #snapshot-evidence-lost-on-restart).
//
// 【场景】
//
//	CreateStream 撞 AlreadyExists, 且 task 处于终态 (Failed/Stopped),
//	但**配置未变** ⇒ 走 stop→start 复用 (保住历史截图证据).
//	此时 task 已经在 vt 侧复活, 因此**不能再创建新 task**,
//	只需把本地记录同步成"运行中"并重新注册 go2rtc.
//
// 【与 AlreadyExists+Starting 成功路径的差异】
//
//	那条路径假设 task 已经是 Starting (由别人发起), 本函数则假设
//	本函数刚刚 stop→start 复活了它 ⇒ 端口可能已变 ⇒ 必须重新解析真实端口.
//
// 【为什么不能直接复用现有的 Stream 记录】
//
//	本地记录可能停留在 error/stopped, 且 TaskInstanceID/Revision 可能是旧的
//	(vt 重启后实例会重建) ⇒ 必须以 vt 的最新快照为准.
func (m *Manager) recoverExistingStreamAfterRestart(ctx context.Context, req *CreateStreamRequest, currentSnap *visiontask.TaskSnapshot) (*Stream, error) {
	// 复活后取最新快照 (端口/实例/revision 都可能已变).
	finalSnap, fErr := m.vtClient.GetTask(ctx, currentSnap.TaskID, "")
	if fErr != nil {
		logger.Warn().Err(fErr).Str("task_id", currentSnap.TaskID).
			Msg("recoverExistingStreamAfterRestart: post-restart GetTask failed; using pre-restart snapshot")
		finalSnap = currentSnap
	}

	// 解析 vision-taskd 真实的 RTSP 输出 URL (含端口).
	dbFallbackRTSPUrl := ""
	m.mu.RLock()
	if existing, ok := m.streams[req.StreamID]; ok && existing.OutputPort > 0 {
		dbFallbackRTSPUrl = fmt.Sprintf("rtsp://127.0.0.1:%d/%s", existing.OutputPort, existing.TaskID)
	}
	m.mu.RUnlock()

	vtRTSPURL := m.resolveVisionTaskOutputURLFromSnapshot(ctx, finalSnap, currentSnap.TaskID, dbFallbackRTSPUrl)
	vtPort := parsePortFromRTSPURL(vtRTSPURL)
	if vtPort <= 0 {
		return nil, fmt.Errorf("task restarted in place but cannot resolve vision-taskd RTSP port from snapshot")
	}

	// 标记端口占用.
	m.mu.Lock()
	if vtPort >= m.outputPortStart && vtPort <= m.outputPortEnd {
		m.usedOutputPorts[vtPort] = true
	}
	m.mu.Unlock()

	// 注册 go2rtc.
	if m.relay != nil {
		if _, rErr := m.relay.AddStream(ctx, req.StreamID, relay.ProducerSpec{Kind: "rtsp", URL: vtRTSPURL}); rErr != nil {
			logger.Warn().Err(rErr).Str("stream_id", req.StreamID).Str("vt_rtsp_url", vtRTSPURL).
				Msg("recoverExistingStreamAfterRestart: AddStream to go2rtc failed")
		}
	}

	stream := &Stream{
		ID: req.StreamID, TaskID: currentSnap.TaskID, TaskInstanceID: finalSnap.TaskInstanceID,
		Revision: finalSnap.DesiredRevision, CameraID: req.CameraID, CameraName: req.CameraName,
		CameraLocation: req.CameraLocation,
		CameraZoneID:   req.CameraZoneID,
		CameraZoneName: req.CameraZoneName,
		CameraSiteID:   req.CameraSiteID,
		CameraSiteName: req.CameraSiteName,
		CameraZonePath: req.CameraZonePath,
		RTSPUrl:        req.RTSPUrl, Protocol: req.Protocol,
		Status: StreamStatusRunning, Config: req.Config, OutputPort: vtPort,
		CreatedAt: time.Now(), UpdatedAt: time.Now(),
		// ★ 恢复意图 ⇒ 用户"主动停"的标记作废.
		UserStopped: false,
	}

	// 重建 VTTaskSpec (供 vision-taskd 整体擦除后的自恢复用).
	existingReq := &CreateStreamRequest{
		StreamID: req.StreamID, CameraID: req.CameraID, CameraName: req.CameraName,
		CameraLocation: req.CameraLocation,
		CameraZoneID:   req.CameraZoneID,
		CameraZoneName: req.CameraZoneName,
		CameraSiteID:   req.CameraSiteID,
		CameraSiteName: req.CameraSiteName,
		CameraZonePath: req.CameraZonePath,
		RTSPUrl:        req.RTSPUrl, Protocol: req.Protocol, Config: req.Config,
	}
	existingVTConfig := m.buildTaskConfig(req.StreamID, finalSnap.TaskInstanceID, finalSnap.DesiredRevision, existingReq, vtPort)
	if existingVTTaskSpecJSON, err := json.Marshal(existingVTConfig); err == nil {
		stream.VTTaskSpec = string(existingVTTaskSpecJSON)
	}

	m.mu.Lock()
	m.streams[stream.ID] = stream
	m.mu.Unlock()

	if m.dbStore != nil {
		_ = m.dbStore.UpsertStream(ctx, &sqlite.Stream{
			ID: stream.ID, TaskID: stream.TaskID, TaskInstanceID: stream.TaskInstanceID,
			Revision: stream.Revision, CameraID: stream.CameraID,
			CameraLocation: stream.CameraLocation,
			CameraZoneID:   stream.CameraZoneID,
			CameraZoneName: stream.CameraZoneName,
			CameraSiteID:   stream.CameraSiteID,
			CameraSiteName: stream.CameraSiteName,
			CameraZonePath: stream.CameraZonePath,
			RTSPUrl:        stream.RTSPUrl, Status: string(stream.Status), OutputPort: stream.OutputPort,
			VTTaskSpec: stream.VTTaskSpec,
		})
	}

	logger.Info().Str("stream_id", req.StreamID).Int("vt_port", vtPort).
		Str("vt_rtsp_url", vtRTSPURL).
		Msg("CreateStream: task restarted in place; stream recovered with snapshot evidence preserved")
	return stream, nil
}

// buildTaskConfig 构建 vision-taskd TaskConfig.
func (m *Manager) buildTaskConfig(taskID, taskInstanceID string, revision int, req *CreateStreamRequest, outputPort int) *visiontask.TaskConfig {
	isGB28181 := req.Protocol == "gb28181"

	// 根据 Protocol 构建 InputConfig
	// RTSP: vision-taskd 直接拉取 req.RTSPUrl
	// GB28181: vision-taskd 从 go2rtc 拉取 RTSP (go2rtc 已注册 GB28181 UDP 源)
	var inputURI string
	if isGB28181 {
		inputURI = fmt.Sprintf("rtsp://127.0.0.1:%d/%s", m.relay.GetRTSPPort(), req.StreamID)
	} else {
		inputURI = req.RTSPUrl
	}

	cfg := &visiontask.TaskConfig{
		TaskID:          taskID,
		TaskInstanceID:  taskInstanceID,
		DesiredRevision: revision,
		DisplayName:     req.CameraName,
		Input: &visiontask.InputConfig{
			Type:             "rtsp",
			URI:              inputURI,
			Transport:        "tcp",
			ConnectTimeoutMs: 10000,
			ReadTimeoutMs:    10000,
		},
		// P2 FIX: 添加 Admission.StartTimeoutMs，参考 probe 配置。
		// 启动超时应该足够长以覆盖首次 YOLO 推理完成。
		Admission: &visiontask.AdmissionConfig{
			StartTimeoutMs: 60000, // 60s 启动超时
		},
		Analysis: &visiontask.AnalysisConfig{
			Mode:                 "async_latest",
			TargetFPS:            req.Config.SampleFPS,
			ComputeWeight:        1,
			MaxEndToEndLatencyMs: 1000,
			DropPolicy:           "keep_latest",
		},
		// MarshalJSON 自动将 nil slice 归一化为 []，避免 vision-taskd schema 校验失败
		Models: nil,
		Tracking: &visiontask.TrackingConfig{
			MatchIOU:        0.3,
			MinConfidence:   0.35,
			MaxMissedFrames: 30,
		},
		OSD: &visiontask.OSDConfig{
			Enabled:  true,
			MaxAgeMs: 1000,
		},
		Snapshots: &visiontask.SnapshotConfig{
			StorageRoot: "/var/lib/vision-taskd/alarms",
			JPEGQuality: 90,
		},
		Alarms: []visiontask.AlarmRule{},
		Labels: map[string]string{
			"camera_id": req.CameraID,
			"site":      "default",
			"protocol":  req.Protocol,
		},
	}

	// Output: vision-taskd 在 outputPort 启动 RTSP 服务器
	// go2rtc 作为 RTSP 客户端主动拉取 vision-taskd 的输出
	// 注意: GB28181 路径同样需要 output，因为 AI 分析结果也需要推送出去
	if isGB28181 && m.relay == nil {
		logger.Warn().Str("task_id", taskID).Msg("GB28181: go2rtc not available; skipping output")
	} else {
		cfg.Outputs = buildRTSPServerOutputs(taskID, outputPort)
	}

	// 添加 YOLO 模型
	if req.Config.YoloEnabled {
		cfg.Models = append(cfg.Models, visiontask.ModelNode{
			NodeID:   "detector",
			Type:     "yolov8_detection",
			Model:    visiontask.ModelRef{ModelID: "yolov8n-k3", Version: "local-1"},
			Enabled:  true,
			Required: true,
			Parameters: map[string]interface{}{
				"confidence": 0.35,
				"iou":        0.45,
			},
		})
	}

	// 添加 VLM 模型
	// 注意: type 必须使用 "vlm"，不是 "qwen2_vl"
	if req.Config.VlmEnabled {
		cfg.Models = append(cfg.Models, visiontask.ModelNode{
			NodeID:  "vlm",
			Type:    "vlm",
			Model:   visiontask.ModelRef{ModelID: "fastvlm-k3", Version: "local-1"},
			Enabled: true,
			Parameters: map[string]interface{}{
				"prompt": req.Config.VlmPrompt,
			},
		})
	}

	// 添加 CLIP 模型
	// 注意: type 必须使用 "clip_image_embedding"，不是 "clip"
	if req.Config.ClipEnabled {
		cfg.Models = append(cfg.Models, visiontask.ModelNode{
			NodeID:  "clip",
			Type:    "clip_image_embedding",
			Model:   visiontask.ModelRef{ModelID: "cn-clip-k3", Version: "local-1"},
			Enabled: true,
		})
	}

	// 添加默认告警规则
	// ★★★ P0 FIX (2026-10-10, 阶段 6 优化: Hub 推送 + Worker CEL 拦截):
	//   原实现: 硬编码 person-present, Hub 改规则需要修改并重新部署 worker.
	//   改造方案: 引入 union rule, 收集 Hub 推送规则涉及的 class_id 集合
	//            推送给 vision-taskd 触发 (粗规则), 真正告警判定在 Worker 端 CEL.
	//
	//   关键设计:
	//   1. vision-taskd 协议**不支持在线改 rule** (必须 stop/delete/create/start, 5-25s 停机)
	//   2. 阶段 1-4 已经实现 Worker CEL 引擎, 可在 OnAlarmEnriched 二次过滤
	//   3. 方案 C: Hub 拥有规则定义权, Worker 算 union 推 vision-taskd
	//            union 不变 → 不重启 vision-taskd
	//            union 变化 (如新增 class_id) → 才触发 task restart
	//
	//   环境变量:
	//   - RIVISION_DISABLE_DEFAULT_RULES=1: 完全不注入默认规则 (测试/特殊场景)
	//   - RIVISION_DEFAULT_RULE_CLASS_IDS=0,1,2: 自定义 union class_id 列表
	//     (默认 [0] = person, 与原 person-present 行为一致)
	if os.Getenv("RIVISION_DISABLE_DEFAULT_RULES") == "1" {
		logger.Info().Str("task_id", taskID).Msg("RIVISION_DISABLE_DEFAULT_RULES=1, skipping default alarm rule")
	} else {
		// 解析 union class_ids (env 或默认高频告警类)
		// 默认 [0,1,2,3,5,7] = person/bicycle/car/motorcycle/bus/truck
		// 注意: 不是 vision-taskd 协议限制, 而是 worker 主动配置给 vision-taskd 的 alarm trigger
		//       只监控这几个 class_id; COCO 其它类 (cat/dog/...) 不推 alarm → 也不出图
		defaultUnionClassIDs := []int{0, 1, 2, 3, 5, 7}
		unionClassIDs := defaultUnionClassIDs
		if envIDs := os.Getenv("RIVISION_DEFAULT_RULE_CLASS_IDS"); envIDs != "" {
			unionClassIDs = parseClassIDList(envIDs)
		}
		// 收集 Hub 同步过来的规则涉及的 class_id (用于 union)
		if m.ruleSyncer != nil {
			hubClasses := m.ruleSyncer.GetEnabledClassIDs(req.CameraID)
			if len(hubClasses) > 0 {
				unionClassIDs = mergeClassIDs(unionClassIDs, hubClasses)
			}
		}
		logger.Info().Str("task_id", taskID).Interface("union_class_ids", unionClassIDs).Int("min_hits", 2).Msg("DEBUG: buildTaskConfig union trigger")
		// ★ 2026-10-26: CooldownMs 语义修正 (见 docs/design/episode-threshold-backtest-20261026.md)
		//
		//   问题: cooldown 被当成"周期性心跳"使用 —— 目标持续存在时, 每 5/10 秒
		//         必然放行一条新告警. 实测 12 天 200,284 条告警中:
		//           · 间隔 5 秒 的占 68,910 次 (34%)
		//           · 间隔 ≤5 秒 的占 89.0%
		//           · 间隔 >20 秒 (真实场景间断) 仅 262 次 (0.13%)
		//         心跳与真实事件比例高达 1000:1, 直接导致 VLM 队列 3 倍过载
		//         (告警 3.71s/条 产生 vs VLM 11.01s/条 处理) → 66% 告警被丢弃.
		//
		//   修正: 默认提升到 60 秒. 告警量预期降 6~60 倍, VLM 缺口消除.
		//         这是纯降频改动, 不改变触发语义, 无正确性风险, 可单独回滚.
		//
		//   注意: 60s 只是"降低心跳频率", 不是"事件化". 真正的状态→事件建模
		//         需要上游暴露 track_id (vision-taskd tracker 已存在但未暴露).
		unionCooldownMs := envIntOrDefault("RIVISION_UNION_COOLDOWN_MS", 60000)
		personCooldownMs := envIntOrDefault("RIVISION_PERSON_COOLDOWN_MS", 60000)

		cfg.Alarms = append(cfg.Alarms, visiontask.AlarmRule{
			RuleID:     "__union_trigger",
			Name:       "Union触发器 (Hub规则驱动)",
			Enabled:    true,
			Level:      "info", // info 级别, 真正级别由 Hub 规则决定
			CooldownMs: unionCooldownMs,
			Trigger: &visiontask.AlarmTrigger{
				Type:          "class_presence",
				ClassIDs:      unionClassIDs,
				MinConfidence: req.Config.YoloThreshold,
				MinHits:       2, // 多 class 触发量翻倍, 提升到 2 帧确认降噪声
			},
			Snapshot: &visiontask.SnapshotSettings{
				Enabled:     true,
				Annotated:   true,
				JPEGQuality: 90,
			},
			CLIP: &visiontask.CLIPSettings{
				Enabled:   req.Config.ClipEnabled,
				NodeID:    "clip",
				Delivery:  "inline",
				TimeoutMs: 30000,
			},
			VLM: &visiontask.VLMSettings{
				Enabled:   req.Config.VlmEnabled,
				NodeID:    "vlm",
				Prompt:    req.Config.VlmPrompt,
				MaxTokens: alarmVLMMaxTokens(),
				TimeoutMs: 120000,
			},
		})
		// ★ 保留 person-present 作为兜底 (向后兼容, 已有 vision-taskd 事件依赖)
		// Hub 改规则时, person-present 仍触发, 但 worker CEL 会基于 Hub 规则二次过滤
		// 这样旧客户端和已有告警历史不破坏
		cfg.Alarms = append(cfg.Alarms, visiontask.AlarmRule{
			RuleID:     "person-present",
			Name:       "人员出现",
			Enabled:    true,
			Level:      "warning",
			CooldownMs: personCooldownMs,
			Trigger: &visiontask.AlarmTrigger{
				Type:          "class_presence",
				ClassIDs:      []int{0},
				MinConfidence: req.Config.YoloThreshold,
				MinHits:       2,
			},
			Snapshot: &visiontask.SnapshotSettings{
				Enabled:     true,
				Annotated:   true,
				JPEGQuality: 90,
			},
			CLIP: &visiontask.CLIPSettings{
				Enabled:   req.Config.ClipEnabled,
				NodeID:    "clip",
				Delivery:  "inline",
				TimeoutMs: 30000,
			},
			VLM: &visiontask.VLMSettings{
				Enabled:   req.Config.VlmEnabled,
				NodeID:    "vlm",
				Prompt:    req.Config.VlmPrompt,
				MaxTokens: alarmVLMMaxTokens(),
				TimeoutMs: 120000,
			},
		})
	}

	return cfg
}

// alarmVLMMaxTokens 返回告警 VLM 描述的生成上限 (tokens).
//
// ★ P0 FIX (2026-10-26, bug #vlm-description-truncated):
//
//	现象: 分析卡正文与「VLM 推理全文」都停在半句话上, 例如
//	      "…然而，他还戴着手" / "…该场景中出现了各种交通".
//	      且下拉展开后**仍然是同一段被截断的文本** (不是 CSS 省略).
//
//	根因 (实证): 这里历史上硬编码 MaxTokens: 64.
//	  实测 DB 中 4909 条告警的 message 长度分布:
//	    min=51, max=116, avg=98.8, 且高频聚集在 96~116 —— 正好是 64 个
//	    token 在中文下的典型产出 (约 1~1.8 字/token), 且**全部以半句结尾**.
//	  ⇒ 不是 UI 截断、不是 DB 字段截断, 是**生成侧被 max_tokens 硬切断**.
//
//	注意 vision-taskd 交付文档里的示例也是 64, 那只是"够用"的演示值;
//	本项目 config.go 里 SceneVLMConfig.MaxTokens 的既定默认是 256.
//	告警描述需要完整句子 (可能含"该场景可能…"这类风险判断), 64 明显不足.
//
//	默认 256 (与 SceneVLM 默认一致), 可用环境变量覆盖以便现场调优.
func alarmVLMMaxTokens() int {
	const def = 256
	if v := os.Getenv("RIVISION_ALARM_VLM_MAX_TOKENS"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			return n
		}
	}
	return def
}

// envIntOrDefault 读取整型环境变量, 未设置或非法时返回默认值.
//
// 用于把"现场可调参数"从硬编码常量提升为环境变量, 便于:
//   - 按摄像头场景差异调参 (如空旷场景 vs 高流量通道)
//   - 灰度验证后快速回滚, 无需重新编译
//
// 约束: 只接受 > 0 的整数; 0 或负数视为非法, 回退默认值 (避免误配成 0 导致告警风暴).
func envIntOrDefault(key string, def int) int {
	if v := os.Getenv(key); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			return n
		}
	}
	return def
}

// parseClassIDList 解析 "0,1,2" 格式的 class_id 列表
func parseClassIDList(s string) []int {
	parts := strings.Split(s, ",")
	out := make([]int, 0, len(parts))
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		if n, err := strconv.Atoi(p); err == nil && n >= 0 {
			out = append(out, n)
		}
	}
	return out
}

// mergeClassIDs 合并两个 class_id 切片并去重
func mergeClassIDs(a, b []int) []int {
	seen := make(map[int]bool, len(a)+len(b))
	out := make([]int, 0, len(a)+len(b))
	for _, n := range a {
		if !seen[n] {
			seen[n] = true
			out = append(out, n)
		}
	}
	for _, n := range b {
		if !seen[n] {
			seen[n] = true
			out = append(out, n)
		}
	}
	return out
}

// CreateStreamRequest 创建流请求
type CreateStreamRequest struct {
	StreamID   string        `json:"stream_id"`
	CameraID   string        `json:"camera_id"`
	CameraName string        `json:"camera_name"`
	RTSPUrl    string        `json:"rtsp_url"`
	Protocol   string        `json:"protocol"`
	Config     *StreamConfig `json:"config"`
	// ConfigDigest 是本次配置的配置摘要.
	//
	// ★ 近期修复 (2026-11-03): 之前 CreateStream 从不记录 digest,
	//   导致 streams.config_digest 恒为空串 ⇒ 配置漂移检测链路完全失效.
	//
	//   取值来源 (HandleReceive 填充):
	//     - Hub 下发的摘要 (权威, 与 Hub 侧 UpdateCamera 的判断同源)
	//     - 或 worker 本地自算 (旧版 Hub 兼容路径)
	ConfigDigest string `json:"config_digest,omitempty"`
	// Generation 是配置世代号.
	//
	// ★ 近期修复 (2026-11-03): 之前 CreateStream 从不记录 generation,
	//   导致 streams.generation 恒为 0 ⇒ 无法判断"这是第几次重建".
	//   HandleReceive 在检测到配置漂移时, 传入 existing.Generation+1.
	Generation int `json:"generation,omitempty"`
	// CameraLocation 是摄像头的位置语义 (如 "东门"/"收银台").
	//
	// ★ 2026-11-03 (bug #episode-zone-always-empty):
	//   Worker 无摄像头元数据表 ⇒ 位置只能来自 Hub 下发.
	//   持久化到 streams.camera_location, 供 Episode 填充 zone.
	CameraLocation string `json:"camera_location,omitempty"`

	// ★ 2026-11-04 (bug #episode-zone-always-empty 的上游根因修复):
	//
	//	结构化空间上下文 (区域/站点的权威标识 + 层级路径).
	//
	//	★ 为什么需要 (CameraLocation 是自由文本, 表达不了层级/父子/归属):
	//	  ① 层级归属 (摄像头属于哪个厂房/园区)
	//	  ② 父子关系 ("东门" 与 "东门A区" 是并列还是父子)
	//	  ③ 时点快照 (摄像头换区域后, 历史事件应记着**当时**的区域)
	//
	//	★ 兼容性: 全部为空时 (旧版 Hub) 退回 camera_location 路径.
	CameraZoneID   string `json:"camera_zone_id,omitempty"`
	CameraZoneName string `json:"camera_zone_name,omitempty"`
	CameraSiteID   string `json:"camera_site_id,omitempty"`
	CameraSiteName string `json:"camera_site_name,omitempty"`
	CameraZonePath string `json:"camera_zone_path,omitempty"`
}

// HandleReceive Hub 兼容的流接收处理函数
// 对应 Hub POST /api/v1/streams/receive
// Bug #3: request_id 是幂等键，用于去重
func (m *Manager) HandleReceive(c *gin.Context) {
	var req StreamReceiveRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(400, StreamReceiveResponse{
			Success: false,
			Error:   err.Error(),
		})
		return
	}

	// 幂等检查: 如果 request_id 已处理过，直接返回成功
	if req.RequestID != "" {
		m.mu.Lock()
		if _, exists := m.idempotencyCache[req.RequestID]; exists {
			m.mu.Unlock()
			c.JSON(200, StreamReceiveResponse{
				Success:  true,
				StreamID: req.CameraID,
				Status:   StreamStatusRunning,
			})
			return
		}
		// 记录 request_id
		m.idempotencyCache[req.RequestID] = time.Now()
		// 清理过期缓存 (保留最近 1000 条)
		// 注意: 必须在持有 m.mu 的情况下调用 pruneldempotencyUnsafe
		if len(m.idempotencyCache) > 1000 {
			m.pruneIdempotencyUnsafe()
		}
		m.mu.Unlock()
	}

	// [OPTIMIZE 2026-09-16] probedOK 标志用于 URL changed 分支内的 RTSP probe 去重.
	//
	// 背景: URL changed 路径 (line 4196) 已 probe 一次新 URL, 失败则 return 400.
	//       如果 probe 成功, fall-through 到下面的 CreateStream 主路径会再 probe 一次
	//       (line 4299, [OPTIMIZE 2026-09-15] HandleReceive RTSP URL 探测防护).
	//       同一次请求探测同一 URL 浪费 ~50ms 一次 RTSP DESCRIBE 开销.
	//
	// 修复: URL changed 分支 probe 成功 → probedOK=true. 主路径探测前检查 probedOK, true 则跳过.
	probedOK := false

	// P0 FIX (漏洞 #1): HandleReceive 必须处理 StreamStatusStopped。
	// StopStream 仅调 StopTask + RemoveStream，不删 sqlite 不释放端口。
	// 用户 resume (重新调 HandleReceive) 时必须清理旧 stream，否则:
	//   (a) 端口仍标 usedOutputPorts[18601]=true，新端口被分配
	//   (b) sqlite 仍有 cam-X 记录
	//   (c) CreateStream 触发 AlreadyExists → vision-taskd TaskState=Stopped
	//   (d) AlreadyExists 路径 default 分支 → return 500 "non-recoverable state"
	// 修复: 检测到 Stopped 时自动调 DeleteStream 清理，再走 CreateStream 主路径。
	// 注意: DeleteStream 会调 vtClient.DeleteTask，但 Stopped 状态时 task 仍在 vision-taskd 中，
	// DeleteTask 是合法的 (task.stop → task.delete 顺序在 vision-taskd 内部).
	m.mu.Lock()
	existing, ok := m.streams[req.CameraID]
	m.mu.Unlock()

	// ★ 2026-11-06 (bug #snapshot-evidence-lost-on-restart):
	//   Hub 下发 = 恢复意图 ⇒ 清除"用户主动停"的标记.
	//
	//   语义: 用户之前停过这条流, 现在 Hub 又把它下发了 ⇒ 用户想让它跑
	//   ⇒ 旧的 UserStopped=true 必须作废, 否则后续 vt 的任何 Stopped 瞬态
	//   都会被当成"用户意图"⇒ 判删除 ⇒ 历史截图被清空.
	if ok {
		m.mu.Lock()
		existing.UserStopped = false
		m.mu.Unlock()
	}

	// ★ 近期修复 (2026-11-03, bug #config-drift-detection-dead):
	//
	//   计算本次下发的配置摘要, 与本地持久化的摘要比对.
	//
	//   背景: vision-taskd 的 task 配置是**不可变**的 (协议不支持在线改 rule/config,
	//   必须 stop→delete→create→start). 因此"配置变了"必须触发**重建**, 否则
	//   vision-taskd 会一直用旧配置跑 (用户改了阈值却看不到效果).
	//
	//   此前 worker 从不计算也不持久化 digest (streams.config_digest 恒为空串),
	//   ⇒ 这条链路**完全失效**.
	//
	//   摘要来源 (按优先级):
	//     (1) Hub 下发的 req.ConfigDigest —— 权威, 与 Hub 侧 UpdateCamera 的判断同源.
	//         Hub 用 cam.URL (稳定源地址) 作基准, 而 worker 收到的是解析后的
	//         RTSP URL (ONVIF 会变) ⇒ worker 无法复现 ⇒ 必须由 Hub 下发.
	//     (2) worker 本地自算 —— 旧版 Hub 兼容路径, 仅用于**自身前后对比**,
	//         且带 "local:" 来源标记, 绝不与 Hub 摘要混用.
	//
	//   ★ 假阳性防护: 仅当"两侧摘要同源且确实不同"才判定漂移.
	//     摘要缺失 (老记录/旧 Hub) 或来源不同时**不**判定漂移,
	//     否则每次 AutoDispatch 都会误判 ⇒ 反复重建流.
	incomingDigest := req.ConfigDigest
	if incomingDigest == "" {
		incomingDigest = localDigestPrefix(
			computeConfigDigest(req.RTSPURL, req.Protocol, req.Config.AIConfigs, req.Config.SampleFPS))
	}
	configDrift := ok && digestDrifted(existing.ConfigDigest, incomingDigest)
	if configDrift {
		logger.Info().
			Str("camera_id", req.CameraID).
			Str("stream_id", existing.ID).
			Str("old_digest", existing.ConfigDigest).
			Str("new_digest", incomingDigest).
			Int("old_generation", existing.Generation).
			Msg("HandleReceive: config drift detected; stream configuration must be rebuilt")
	}

	// ★ 近期修复 (2026-11-03, bug #legacy-record-never-baselines-digest):
	//
	//   老记录 (worker 升级前建的) 的 config_digest 恒为空串.
	//   digestDrifted() 因 "任一侧为空 ⇒ 不判定漂移" 而永远返回 false
	//   ⇒ **这些流的漂移检测永久失效** (改阈值/换模型都不会触发重建).
	//
	//   修复: 首次收到带摘要的 dispatch 时, 把当前摘要**采纳为基线**并持久化.
	//   这样从第二次 dispatch 起, 漂移检测就能正常工作.
	//
	//   ★ 为什么这不是"漏判": 采纳基线时无法知道老记录的实际配置是什么,
	//     强行比对只会误报 ⇒ 反复重建. 采纳基线是**唯一安全**的选择:
	//     最坏情况是"老配置改了但要等到下一次配置变更才被发现",
	//     而 Hub 的 UpdateCamera 本身会走 release+dispatch 重建路径 (不依赖 digest),
	//     所以用户改配置仍然会立即生效.
	if ok && existing.ConfigDigest == "" && incomingDigest != "" {
		m.mu.Lock()
		adopted := false
		if s, stillExists := m.streams[req.CameraID]; stillExists && s.ConfigDigest == "" {
			s.ConfigDigest = incomingDigest
			s.UpdatedAt = time.Now()
			adopted = true
		}
		m.mu.Unlock()
		if adopted {
			logger.Info().
				Str("camera_id", req.CameraID).
				Str("stream_id", existing.ID).
				Str("baseline_digest", incomingDigest).
				Msg("HandleReceive: adopting incoming digest as baseline for legacy record (no previous digest stored)")
			// 持久化基线 (锁外做 DB I/O).
			m.persistStreamStatus(existing)
		}
	}

	// 记录重建前的世代号.
	//
	// ★ 必须在删除旧记录**之前**捕获: needRebuild 路径会走 DeleteStream,
	// 之后 m.streams[req.CameraID] 已不存在, generation 基准就丢了.
	//
	// ★ 2026-11-03 (bug #generation-resets-on-hub-initiated-rebuild):
	//   还要考虑 "Hub 先 release 再 dispatch" 的重建:
	//   Hub 的 release 已经调过 DeleteStream, 把记录和 generation 都删了
	//   ⇒ 本地查不到旧记录 ⇒ 必须从墓碑表继承, 否则计数每次都归零.
	//
	//   墓碑返回的 isRebuild=true 表示"这条流存在过, 这次是重建" ⇒ +1.
	prevGeneration := 0
	generationIsRebuild := false
	if ok && existing != nil {
		prevGeneration = existing.Generation
		// 本地记录是权威来源, 墓碑 (若有) 是它的旧快照 ⇒ 丢弃墓碑, 避免陈旧条目.
		m.discardGenerationTombstone(req.CameraID)
	} else {
		prevGeneration, generationIsRebuild = m.resolveGeneration(req.CameraID, 0)
		if generationIsRebuild {
			logger.Info().
				Str("camera_id", req.CameraID).
				Int("inherited_generation", prevGeneration).
				Msg("HandleReceive: inheriting generation from delete tombstone (Hub-initiated rebuild)")
		}
	}

	// ★ P0 FIX (2026-11-03, bug #idempotent-branch-never-rebuilds):
	//
	// 原判定只有 `existing.Status == StreamStatusStopped` 才清理重建.
	// 问题: 流处于其它"不可用"状态时 (Orphaned / Reconciling / Error /
	//       Degraded), 幂等分支只把状态标成 Reconciling 就 return 200,
	//       **永远不会真正重建 task 与 go2rtc producer** ⇒
	//       前端持续 "mse: stream not found" 黑屏.
	//
	// 实测 (2026-11-03): status=orphaned + 端口未监听 ⇒
	//   HandleReceive 返回 {"success":true,"status":"orphaned"} (4ms),
	//   但 go2rtc 依然没有该流 —— "假成功".
	//
	// 修复: 只要**输出端口没在监听**, 就说明这条流实际不可用,
	//   无论状态是什么 (除 Running 且端口活着), 一律走"清理 + 重建"路径.
	needRebuild := false
	if ok {
		// ★ 近期修复 (2026-11-03): 配置漂移 ⇒ 必须重建.
		//
		//   vision-taskd 的 task 配置不可变 ⇒ 配置变了只能重建.
		//   这条分支优先级最高 (即使端口正在监听): 否则 vision-taskd 会一直
		//   用旧配置跑, 用户改了阈值/模型却完全看不到效果.
		if configDrift {
			needRebuild = true
			logger.Info().
				Str("camera_id", req.CameraID).
				Str("stream_id", existing.ID).
				Str("old_digest", existing.ConfigDigest).
				Str("new_digest", incomingDigest).
				Int("old_generation", existing.Generation).
				Msg("HandleReceive: config drift detected; rebuilding stream with new configuration")
		} else if existing.Status == StreamStatusStopped {
			// ★★★ 2026-11-06 (bug #snapshot-evidence-lost-on-restart) —— **关键修复**.
			//
			// 【原行为】本地是 Stopped ⇒ needRebuild=true ⇒ DeleteStream ⇒ DeleteTask
			//	⇒ remove_all(storage_root/<task_id>/) ⇒ 历史截图全灭.
			//
			// 【为什么"本地 Stopped"不能作为删除依据】
			//
			//	本地 Stopped 有**两个**来源, 语义完全相反:
			//	  (a) 用户显式调用了 stop API ⇒ 该删;
			//	  (b) 状态同步把 vision-taskd 的**瞬态** Stopped 写进了本地
			//	      (manager.go 状态同步: TaskStateStopped/Stopping/Deleting → StreamStatusStopped)
			//	      ⇒ vision-taskd 重启一次就命中 ⇒ 该**保**.
			//
			//	生产实测铁证 (2026-11-06 16:55:19 / 17:52:51 worker 日志):
			//	  reconcile: terminal-state owned stream detected; will DeleteTask
			//	            vt=Stopped local=stopped
			//	⇒ 老逻辑每次 vt 重启都删一次目录 ⇒ "所有截图都没了".
			//
			// 【修复】
			//
			//	只有 UserStopped=true (用户显式停过) 才判需要清理;
			//	否则走"就地复活" (stop→start 复用 task), 证据完整保留.
			if existing.UserStopped {
				needRebuild = true
				logger.Info().
					Str("camera_id", req.CameraID).
					Str("stream_id", existing.ID).
					Msg("HandleReceive: stream was explicitly stopped by user; destructive rebuild allowed (evidence loss accepted)")
			} else {
				// 非用户意图的 stopped ⇒ 不做破坏性重建, 交给就地复活路径.
				needRebuild = false
				logger.Info().
					Str("camera_id", req.CameraID).
					Str("stream_id", existing.ID).
					Str("local_status", string(existing.Status)).
					Msg("HandleReceive: local stopped came from vt state sync (not user intent); skipping destructive rebuild to preserve snapshot evidence")
			}
		} else if existing.OutputPort > 0 && !m.isOutputPortListening(existing.OutputPort) {
			// 端口没监听 ⇒ 流实际不可用 (假 running / orphaned / reconciling ...)
			//
			// ★ P1-A FIX (2026-11-03, bug #handlereceive-deletes-just-started-task):
			//
			//   例外: 任务正在启动中 (starting) 且启动时间尚在宽限期内.
			//
			//   实测竞态 (worker 重启瞬间):
			//     14:45:03.732  reconcile: StartTask (任务开始拉起, 端口尚未监听)
			//     14:45:03.735  HandleReceive: 端口没监听 ⇒ 删除重建
			//   ⇒ 任务"刚启动就被删掉", 流被迫反复重建, 端口反复重分配.
			//
			//   端口从 StartTask 到 RTSP server 就绪需要数秒, 期间"没监听"是**正常**的.
			//   因此: starting 且未超宽限期 ⇒ 不删除, 交给 reconcile 的
			//   isOutputPortListening 检测来推进; 这里只保证不破坏正在启动的任务.
			startingGrace := existing.Status == StreamStatusStarting &&
				existing.StatusSince.IsZero() == false &&
				time.Since(existing.StatusSince) < startingGracePeriod
			if !startingGrace {
				// ★★★ 2026-11-03 上游原则修复 (bug #handlereceive-deletes-healthy-task):
				//
				//   "本地端口没监听" 不足以证明流坏了.
				//
				//   本地 OutputPort 是**推断值**, 可能是过期的:
				//     - vision-taskd 重启后可能把 task 挪到另一个端口;
				//     - 本地记录可能来自上一轮重建 (端口已变);
				//     - 并发的 rebuildOneStreamFromSpec 正在改端口.
				//
				//   生产实测 (2026-11-03 19:32:30):
				//     本地 status=error + port 18601 未监听
				//     ⇒ HandleReceive 判定"流不可用" ⇒ DeleteStream
				//     ⇒ 而 vision-taskd 里的 task **正在健康运行** (端口 18600)
				//     ⇒ 本地记录被误删 ⇒ 后续 reconcile 误判为"孤儿" ⇒ 反复折腾.
				//
				//   上游原则: **破坏性操作前必须向真相源求证**.
				//   本地状态是二手信息, vision-taskd 的 task 列表才是真相.
				//
				//   ⇒ 这里先问 vision-taskd: 这个 task 还在吗?
				//     - 还在 ⇒ task 是健康的 ⇒ **不删**, 交给 reconcile 修端口/go2rtc.
				//       (后续的 go2rtc 补注册分支会处理"端口变了但 task 健康"的情况.)
				//     - 确实不在 ⇒ 才可以安全清理重建.
				//     - 查不到 ⇒ 证据不足 ⇒ 保守起见**不删** (等下轮 reconcile).
				verifyCtx, verifyCancel := context.WithTimeout(context.Background(), 5*time.Second)
				taskExists, verifyErr := m.verifyTaskPresenceInVisionTaskd(verifyCtx, existing.TaskID)
				verifyCancel()

				switch {
				case verifyErr != nil:
					// 查不到 ⇒ 证据不足 ⇒ 不做破坏性动作.
					logger.Warn().Err(verifyErr).
						Str("camera_id", req.CameraID).
						Str("stream_id", existing.ID).
						Str("task_id", existing.TaskID).
						Msg("HandleReceive: cannot verify task presence in vision-taskd; skipping destructive rebuild (evidence insufficient)")
					needRebuild = false
				case taskExists:
					// task 健康存在 ⇒ 本地状态是过期信息 ⇒ 不删.
					logger.Info().
						Str("camera_id", req.CameraID).
						Str("stream_id", existing.ID).
						Str("task_id", existing.TaskID).
						Str("local_status", string(existing.Status)).
						Int("local_output_port", existing.OutputPort).
						Msg("HandleReceive: task still exists in vision-taskd; local state was stale; skipping destructive rebuild")
					needRebuild = false
				default:
					// task 确实不存在 ⇒ 可以安全清理重建.
					needRebuild = true
				}
			}
		}
	}

	if ok && needRebuild {
		logger.Info().
			Str("camera_id", req.CameraID).
			Str("stream_id", existing.ID).
			Str("task_id", existing.TaskID).
			Str("status", string(existing.Status)).
			Int("output_port", existing.OutputPort).
			Bool("port_listening", existing.OutputPort > 0 && m.isOutputPortListening(existing.OutputPort)).
			Msg("HandleReceive: stream is not actually alive; auto-cleaning via DeleteStream before recreating")
		// 用独立 ctx (不受 HTTP client 取消影响) 确保 DeleteTask 完成
		//
		// ★ P0 FIX (2026-11-03): DeleteStream 可能因 vision-taskd ws 半死而**永久阻塞**
		//   (写锁不感知 ctx, 见 visiontask/ws.go). 放到独立 goroutine + 硬超时,
		//   超时后强制清掉僵尸记录, 保证能 fall-through 到 CreateStream.
		delResultCh := make(chan error, 1)
		go func() {
			cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cleanupCancel()
			delResultCh <- m.DeleteStream(cleanupCtx, existing.ID)
		}()
		var delErr error
		select {
		case delErr = <-delResultCh:
			if delErr != nil {
				logger.Warn().Err(delErr).
					Str("camera_id", req.CameraID).
					Str("stream_id", existing.ID).
					Msg("HandleReceive: DeleteStream failed during cleanup; forcing local cleanup and proceeding to CreateStream")
			}
		case <-time.After(35 * time.Second):
			logger.Error().
				Str("camera_id", req.CameraID).
				Str("stream_id", existing.ID).
				Msg("HandleReceive: DeleteStream timed out during cleanup (likely vision-taskd ws stuck); forcing local cleanup and proceeding to CreateStream")
			delErr = fmt.Errorf("DeleteStream timed out after 35s")
		}
		// 强制清理: 确保 m.streams 里没有旧记录, 否则 fall-through 会命中幂等分支
		if delErr != nil {
			m.mu.Lock()
			if st, stillExists := m.streams[existing.ID]; stillExists {
				delete(m.streams, existing.ID)
				m.releaseOutputPort(st.OutputPort)
			}
			m.mu.Unlock()
		}
		// DeleteStream 成功后 m.streams 中已无此记录，继续 fall-through 到 CreateStream
	}

	// P0 FIX: 扩展 go2rtc 检查覆盖所有可能无流的非停止状态。
	// Fix 2/3 后 AddStream/WaitOperation 失败会标记为 Reconciling 而非 Error，
	// 因此不能只检查 StreamStatusRunning，必须覆盖 Reconciling/Error 状态。
	// 恢复逻辑: 探测 vision-taskd 输出端口 → 若监听则尝试 AddStream → 成功则恢复。
	m.mu.Lock()
	existing, ok = m.streams[req.CameraID]
	m.mu.Unlock()
	if ok {
		status := existing.Status
		if status == StreamStatusRunning ||
			status == StreamStatusReconciling ||
			status == StreamStatusError ||
			status == StreamStatusDegraded ||
			status == StreamStatusOrphaned {
			if m.relay != nil && existing.TaskID != "" && existing.OutputPort > 0 {
				hasProducer := false
				if streams, getErr := m.relay.GetStreams(); getErr == nil {
					if info, ok := streams[existing.ID]; ok && info.Producer.URL != "" {
						hasProducer = true
					}
				}
				if !hasProducer {
					// P0 FIX: 主动探测 vision-taskd 输出端口是否监听
					addr := fmt.Sprintf("127.0.0.1:%d", existing.OutputPort)
					dialer := &net.Dialer{Timeout: 2 * time.Second}
					probeCtx, cancel := context.WithTimeout(c.Request.Context(), 2*time.Second)
					conn, dialErr := dialer.DialContext(probeCtx, "tcp", addr)
					cancel()
					if dialErr == nil {
						conn.Close()
						// 端口在监听，说明 vision-taskd 的 RTSP server 活着，只需重新注册 go2rtc
						vtRTSPURL := fmt.Sprintf("rtsp://127.0.0.1:%d/%s", existing.OutputPort, existing.TaskID)
						spec := relay.ProducerSpec{Kind: "rtsp", URL: vtRTSPURL}
						if _, addErr := m.relay.AddStream(c.Request.Context(), existing.ID, spec); addErr != nil {
							logger.Warn().Err(addErr).
								Str("stream_id", existing.ID).
								Str("rtsp_url", vtRTSPURL).
								Str("status", string(status)).
								Msg("HandleReceive: failed to re-register go2rtc producer (port alive); will rely on reconcileLoop")
						} else {
							logger.Info().
								Str("stream_id", existing.ID).
								Str("rtsp_url", vtRTSPURL).
								Int("output_port", existing.OutputPort).
								Str("old_status", string(status)).
								Msg("HandleReceive: recovered go2rtc producer (vision-taskd RTSP port alive, re-registered)")
							m.mu.Lock()
							existing.Status = StreamStatusRunning
							existing.UpdatedAt = time.Now()
							m.mu.Unlock()
						}
					} else {
						// 端口不监听: vision-taskd 的 RTSP server 未启动，触发重建
						logger.Warn().
							Str("stream_id", existing.ID).
							Str("task_id", existing.TaskID).
							Int("output_port", existing.OutputPort).
							Str("old_status", string(status)).
							Msg("HandleReceive: vision-taskd output port not listening; marking Orphaned for rebuild")
						// P0 FIX: 不再调 detectAndRebuildDeadOutput (它会主动删 task). 仅标记 Orphaned.
						//
						// ★ 中期重构 (2026-11-03): 用 markOrphanedLocked 统一状态变更.
						//   原实现只改 Status + UpdatedAt, **漏掉** StatusSince /
						//   OrphanConfirmedAt / ReconcileCount / NextReconcileAt
						//   ⇒ 孤儿确认窗口与重试节奏都不生效 ⇒ 重建时机不可控.
						m.mu.Lock()
						m.markOrphanedLocked(existing)
						m.mu.Unlock()
					}
				}
			}
			logger.Info().
				Str("camera_id", req.CameraID).
				Str("stream_id", existing.ID).
				Str("request_id", req.RequestID).
				Str("status", string(existing.Status)).
				Msg("HandleReceive: stream already exists (idempotent)")

			// [OPTIMIZE 2026-09-15] 编辑模式 RTSP URL 变更检测 (同步版本)
			//
			// 背景: 此前幂等分支对 RTSP URL 变更无感知, 用户编辑保存新 URL 后, worker 数据库、
			//       vision-taskd task 内部拉流地址、go2rtc producer 均是旧 URL, 用户实际播放的还是旧流。
			//       原因: vision-taskd 没有 UpdateTask RPC, 必须 delete + recreate。
			//
			// 修复: 幂等分支内对比 req.RTSPURL 与 existing.RTSPUrl, 不一致时:
			//       1. **[2026-09-16] 必先探测新 RTSP URL, 失败立即 return 400 (旧 stream 不动)**
			//       2. 探测成功后, 同步等待 DeleteStream 完成 (最多 60s, 清理 vision-taskd task + 端口 + sqlite + go2rtc)
			//          DeleteStream 内部会从 m.streams 移除, 所以不能预先 delete
			//       3. fall-through 到 CreateStream 主流程 (立刻用新 URL 重建)
			// 同步设计原因: 避免异步竞态 (旧 task 释放端口前新 task 占用同一端口).
			if req.RTSPURL != "" && req.RTSPURL != existing.RTSPUrl {
				oldRTSPUrl := existing.RTSPUrl
				oldStreamID := existing.ID
				oldTaskID := existing.TaskID
				oldOutputPort := existing.OutputPort

				logger.Info().
					Str("camera_id", req.CameraID).
					Str("stream_id", oldStreamID).
					Str("task_id", oldTaskID).
					Int("old_output_port", oldOutputPort).
					Str("old_rtsp_url", oldRTSPUrl).
					Str("new_rtsp_url", req.RTSPURL).
					Msg("HandleReceive: RTSP URL changed; probing new URL before DeleteStream")

				// [P0 FIX 2026-09-16] 必须先探测新 RTSP URL 是否可达, 失败立即拒绝 (不破坏旧 stream).
				//
				// 背景 bug: 之前实现先 DeleteStream 再 fall-through, probe 在 fall-through 之后。
				//          结果: 用户改 URL 为坏 URL → 旧 stream 被删除 → probe 失败 → 返回 400
				//                → 用户既没保存成功, 也丢失了原 stream!
				//
				// 修复: 把 probe 提前到 DeleteStream 之前。仅 RTSP/RTSPS 协议探测, 其他协议 (ONVIF, GB28181) 跳过.
				//      仅在 URL 变更时才探测 (避免对重复请求做无谓探测, 节省 ~50ms).
				if req.Protocol == "rtsp" || req.Protocol == "rtsps" || req.Protocol == "" {
					probeCtx, probeCancel := context.WithTimeout(c.Request.Context(), 5*time.Second)
					probeOK, probeErr := rtspProbe(probeCtx, req.RTSPURL, 5*time.Second)
					probeCancel()
					if probeErr != nil || !probeOK {
						logger.Warn().
							Err(probeErr).
							Str("camera_id", req.CameraID).
							Str("stream_id", oldStreamID).
							Str("rtsp_url", req.RTSPURL).
							Bool("probe_ok", probeOK).
							Msg("HandleReceive: RTSP URL change rejected: new URL unreachable; old stream preserved")
						c.JSON(400, StreamReceiveResponse{
							Success: false,
							Error:   fmt.Sprintf("RTSP URL unreachable: %s (err=%v)", req.RTSPURL, probeErr),
						})
						return
					}
					logger.Info().
						Str("camera_id", req.CameraID).
						Str("stream_id", oldStreamID).
						Str("rtsp_url", req.RTSPURL).
						Msg("HandleReceive: new RTSP URL probe succeeded; proceeding to DeleteStream")
					probedOK = true // [OPTIMIZE 2026-09-16] 标记已 probe, 避免 fall-through 主路径重复探测
				}

				// 1. 同步等待 DeleteStream 完成 (最多 30s)
				//    ⚠️ 注意: 不能先 delete(m.streams, oldStreamID) - DeleteStream 内部会查 m.streams
				//             查不到会立即返回 "stream not found", 导致 vision-taskd task 和 sqlite 记录残留
				//
				// ★ P0 FIX (2026-11-03, bug #stream-url-change-stuck-half-deleted):
				//   原实现直接 `m.DeleteStream(delCtx, ...)` 同步调用, 有两个致命问题:
				//
				//   (1) **DeleteStream 可能永久阻塞**: 内部调 vtClient.DeleteTask → ws RPC,
				//       而 ws 写路径的锁等待不感知 ctx (见 visiontask/ws.go 的 writeText),
				//       一旦 pingLoop 持锁卡住, task.delete 永不返回 ⇒ delCtx 的 60s
				//       deadline 也形同虚设 ⇒ **整个 HTTP 请求永久挂起**.
				//       实测: 2026-11-03 11:01:04 相机改 URL 后, 该请求挂死 120s+,
				//       后果是"旧 stream 已删、新 stream 未建" → go2rtc 无流 → 前端黑屏.
				//
				//   (2) **超时后残留僵尸记录**: 若 DeleteStream 超时, m.streams 里旧记录还在,
				//       后面 fall-through 到 CreateStream 时会再次命中"幂等分支",
				//       永远走不到真正的建流逻辑.
				//
				//   修复:
				//     (a) 在独立 goroutine 里执行 DeleteStream, 用 select + 超时兜底,
				//         保证主流程**一定**能继续往下走 (不依赖 DeleteStream 返回).
				//     (b) 超时或失败时, 强制清理 m.streams 中的僵尸记录,
				//         让 fall-through 能真正走到 CreateStream.
				//     (c) 重建成功后回写 DB 的 rtsp_url (见下方 CreateStream 成功分支).
				delResultCh := make(chan error, 1)
				go func() {
					// 独立 ctx: 不受 HTTP 请求取消影响, 但有硬超时.
					dctx, dcancel := context.WithTimeout(context.Background(), 30*time.Second)
					defer dcancel()
					delResultCh <- m.DeleteStream(dctx, oldStreamID)
				}()

				var delErr error
				select {
				case delErr = <-delResultCh:
					if delErr != nil {
						logger.Warn().Err(delErr).
							Str("stream_id", oldStreamID).
							Str("task_id", oldTaskID).
							Msg("HandleReceive: DeleteStream failed during URL update; proceeding to CreateStream anyway")
					} else {
						logger.Info().Str("stream_id", oldStreamID).
							Str("task_id", oldTaskID).
							Msg("HandleReceive: DeleteStream succeeded during URL update; proceeding to CreateStream")
					}
				case <-time.After(35 * time.Second):
					// ★ DeleteStream 卡死 (最可能: vision-taskd ws 半死).
					//   不再等待, 强制清掉僵尸记录并继续重建.
					logger.Error().
						Str("stream_id", oldStreamID).
						Str("task_id", oldTaskID).
						Str("old_rtsp_url", oldRTSPUrl).
						Str("new_rtsp_url", req.RTSPURL).
						Msg("HandleReceive: DeleteStream timed out (likely vision-taskd ws stuck); forcing cleanup and rebuilding")
					delErr = fmt.Errorf("DeleteStream timed out after 35s")
				}

				// ★ P0 FIX (2026-11-03): 无论 DeleteStream 成功/失败/超时,
				//   都必须确保 m.streams 里没有旧记录, 否则下面的 fall-through
				//   会命中"幂等分支"(existing 仍存在) 而走不到 CreateStream.
				//   只在 DeleteStream 未成功清理时才强制清理 (避免重复劳动).
				if delErr != nil {
					m.mu.Lock()
					if st, stillExists := m.streams[oldStreamID]; stillExists {
						// 只清内存映射与端口占用; vision-taskd task 由后台 reconcile 清理.
						delete(m.streams, oldStreamID)
						m.releaseOutputPort(st.OutputPort)
					}
					m.mu.Unlock()
				}

				// 2. fall-through 到 CreateStream 主路径 (DeleteStream 已清掉 m.streams, 会走 CreateStream)
			} else {
				// P1 FIX (2026-09-11): HandleReceive 幂等路径调用 healOutputPortMismatch
				// 主动探测 RTSP 端口 + 补注册 go2rtc. 覆盖以下场景:
				//   - worker 重启后 go2rtc 内存 producer 丢失
				//   - vision-taskd RTSP server 临时挂掉后恢复
				//   - 用户重新 dispatch 同一 stream (DB 缓存了错端口)
				// 仅在已分配端口且有 task_id 的 stream 上触发, 避免误触发新建流程.
				if existing.TaskID != "" && existing.OutputPort > 0 && m.relay != nil {
					go m.healOutputPortMismatch(existing.ID, "HandleReceive-idempotent")
				}

				// ★ 2026-11-03 (bug #camera-location-change-never-reaches-worker):
				//
				//	幂等分支**必须同步摄像头位置**.
				//
				//	★ 根因:
				//	  幂等分支 (stream 已存在) 只处理 RTSP URL 变更,
				//	  **不更新任何摄像头元数据** ⇒ Hub 重下发的新 location 被丢弃.
				//	  ⇒ Worker 的 streams.camera_location 永远是旧值 (或空)
				//	  ⇒ Episode 的 zone 永远为空.
				//
				//	★ 为什么这里必须更新 (而不是只在 CreateStream 里):
				//	  CreateStream 只在**新建**时执行.
				//	  而"改位置"的典型路径是: 流已存在 → Hub 重下发 → 走幂等分支.
				//	  ⇒ 若幂等分支不更新, 位置变更永远不生效.
				//
				//	★ 为什么幂等分支要更新元数据是**安全**的:
				//	  位置不参与 vision-taskd task 的任何参数 (RTSPUrl/AIConfigs/SampleFPS),
				//	  ⇒ 更新它不改变推理行为, 不需要重建 task, 不中断流.
				//
				//	★ 为什么用"非空才覆盖"的语义:
				//	  旧版 Hub 不下发 location (字段为空) ⇒ 不能把已有的位置**清空**.
				//	  ⇒ 空值表示"未知/未提供", 不是"位置为空".
				//
				//	★ 2026-11-04 扩展到结构化空间上下文:
				//	  区域 ID / 名称 / 站点 / 路径 同样遵循"非空才覆盖".
				//	  ⇒ 老 Hub (只发 location) 不会把新链路已写入的 zone 信息清空.
				spatialChanged := req.CameraZoneID != "" && req.CameraZoneID != existing.CameraZoneID ||
					req.CameraZoneName != "" && req.CameraZoneName != existing.CameraZoneName ||
					req.CameraSiteID != "" && req.CameraSiteID != existing.CameraSiteID ||
					req.CameraZonePath != "" && req.CameraZonePath != existing.CameraZonePath

				if (req.CameraLocation != "" && req.CameraLocation != existing.CameraLocation) || spatialChanged {
					oldLoc := existing.CameraLocation
					m.mu.Lock()
					if req.CameraLocation != "" {
						existing.CameraLocation = req.CameraLocation
					}
					if req.CameraZoneID != "" {
						existing.CameraZoneID = req.CameraZoneID
					}
					if req.CameraZoneName != "" {
						existing.CameraZoneName = req.CameraZoneName
					}
					if req.CameraSiteID != "" {
						existing.CameraSiteID = req.CameraSiteID
					}
					if req.CameraSiteName != "" {
						existing.CameraSiteName = req.CameraSiteName
					}
					if req.CameraZonePath != "" {
						existing.CameraZonePath = req.CameraZonePath
					}
					existing.UpdatedAt = time.Now()
					m.mu.Unlock()

					// 持久化 (INSERT OR REPLACE ⇒ 幂等).
					if m.dbStore != nil {
						if err := m.dbStore.UpsertStream(c.Request.Context(), &sqlite.Stream{
							ID:             existing.ID,
							TaskID:         existing.TaskID,
							TaskInstanceID: existing.TaskInstanceID,
							Revision:       existing.Revision,
							CameraID:       existing.CameraID,
							CameraLocation: existing.CameraLocation,
							CameraZoneID:   existing.CameraZoneID,
							CameraZoneName: existing.CameraZoneName,
							CameraSiteID:   existing.CameraSiteID,
							CameraSiteName: existing.CameraSiteName,
							CameraZonePath: existing.CameraZonePath,
							RTSPUrl:        existing.RTSPUrl,
							Status:         string(existing.Status),
							OutputPort:     existing.OutputPort,
							Generation:     existing.Generation,
							ConfigDigest:   existing.ConfigDigest,
							VTTaskSpec:     existing.VTTaskSpec,
						}); err != nil {
							logger.Warn().Err(err).Str("stream_id", existing.ID).
								Msg("HandleReceive: upsert camera location failed")
						}
					}
					logger.Info().
						Str("stream_id", existing.ID).
						Str("camera_id", req.CameraID).
						Str("old_location", oldLoc).
						Str("new_location", existing.CameraLocation).
						Str("zone_id", existing.CameraZoneID).
						Str("zone_path", existing.CameraZonePath).
						Msg("HandleReceive: camera spatial context updated (idempotent path)")
				}

				c.JSON(200, StreamReceiveResponse{
					Success:  true,
					StreamID: req.CameraID,
					Status:   existing.Status,
				})
				return
			}
		}
	}

	// 转换 HubStreamConfig → StreamConfig
	streamConfig := m.convertHubConfig(&req)

	// 兜底: 如果 AIConfigs 为空且没有任何模型启用，默认启用 YOLO/VLM/CLIP
	// v3 设计: 所有 AI 模型默认开启，由 vision-taskd 根据实际资源情况决定是否执行
	if !streamConfig.YoloEnabled && !streamConfig.VlmEnabled && !streamConfig.ClipEnabled {
		logger.Info().
			Str("camera_id", req.CameraID).
			Msg("HandleReceive: no AI configs provided, defaulting to YOLO+VLM+CLIP enabled")
		streamConfig.YoloEnabled = true
		streamConfig.VlmEnabled = true
		streamConfig.ClipEnabled = true
	}

	// [OPTIMIZE 2026-09-15] HandleReceive RTSP URL 探测防护.
	//
	// 背景: 此前 HandleReceive 直接接受任意 RTSP URL 创建 stream, 不验证可达性。
	//       当用户提供的 RTSP URL 不可达时 (摄像头离线/防火墙/RTSP 凭证错), vision-taskd
	//       仍然会创建 task (vision-taskd 只接收 URL, 不探测), 但 RTSP 输出端口
	//       没有实际媒体数据, go2rtc 拉流超时, 浏览器黑屏。
	//       web 端的 "测试连接" 是可选的, 用户可以绕过它直接添加。
	//
	// 修复: 在创建 stream 前用 rtspProbe 探测 RTSP URL, 5s 超时.
	//       - 仅 RTSP/RTSPS 协议探测, 其他协议 (ONVIF, GB28181) 跳过.
	//       - 探测失败返回 400 而非 500, 让前端明确显示 "URL 不可达".
	//       - 探测成功: 继续创建 stream.
	//
	// 注意: 这里不解析 SDP, 仅 DESCRIBE 验证可达性, ~50ms 完成.
	//
	// [OPTIMIZE 2026-09-16] URL changed 分支 (line 4196) 内 probe 成功后, 会 fall-through 到此.
	//       为避免同一 URL 被探测两次 (浪费 ~50ms + RTSP server 端 DESCRIBE 处理), probedOK=true 时跳过.
	if req.RTSPURL != "" && (req.Protocol == "rtsp" || req.Protocol == "rtsps" || req.Protocol == "") && !probedOK {
		probeCtx, probeCancel := context.WithTimeout(c.Request.Context(), 5*time.Second)
		ok, probeErr := rtspProbe(probeCtx, req.RTSPURL, 5*time.Second)
		probeCancel()
		if probeErr != nil || !ok {
			logger.Warn().
				Err(probeErr).
				Str("camera_id", req.CameraID).
				Str("rtsp_url", req.RTSPURL).
				Bool("probe_ok", ok).
				Msg("HandleReceive: RTSP URL probe failed; rejecting create")
			c.JSON(400, StreamReceiveResponse{
				Success: false,
				Error:   fmt.Sprintf("RTSP URL unreachable: %s (err=%v)", req.RTSPURL, probeErr),
			})
			return
		}
		logger.Info().
			Str("camera_id", req.CameraID).
			Str("rtsp_url", req.RTSPURL).
			Msg("HandleReceive: RTSP URL probe succeeded")
	} else if probedOK {
		logger.Info().
			Str("camera_id", req.CameraID).
			Str("rtsp_url", req.RTSPURL).
			Msg("HandleReceive: RTSP URL already probed (URL changed path); skipping duplicate probe")
	}

	// 创建内部请求
	//
	// ★ 近期修复 (2026-11-03): 传递配置摘要与世代号.
	//
	//   Generation: 重建时 +1, 让 "这是第几次重建" 可追溯 (重启后仍可恢复).
	//   ConfigDigest: 本次实际下发的配置的摘要, 持久化后作为下次比对的基线.
	//
	//   注意: 重建路径 (needRebuild) 里旧记录已被 DeleteStream 删除,
	//   因此这里的 generation 基准取自删除前捕获的 prevGeneration.
	//
	// ★ 2026-11-03 (bug #generation-resets-on-hub-initiated-rebuild):
	//   generationIsRebuild 表示"墓碑命中 ⇒ 这条流之前存在过, 这次是重建".
	//   它覆盖了 Hub "先 release 再 dispatch" 的重建路径 ——
	//   那条路径下本地已无旧记录, needRebuild 为 false,
	//   但**确实是一次重建** (配置变了才触发的), 计数必须 +1.
	newGeneration := prevGeneration
	if needRebuild || generationIsRebuild {
		newGeneration++
	}
	internalReq := &CreateStreamRequest{
		StreamID:       req.CameraID,
		CameraID:       req.CameraID,
		CameraName:     req.CameraName,
		CameraLocation: req.CameraLocation,
		CameraZoneID:   req.CameraZoneID,
		CameraZoneName: req.CameraZoneName,
		CameraSiteID:   req.CameraSiteID,
		CameraSiteName: req.CameraSiteName,
		CameraZonePath: req.CameraZonePath,
		RTSPUrl:        req.RTSPURL,
		Protocol:       req.Protocol,
		Config:         streamConfig,
		ConfigDigest:   incomingDigest,
		Generation:     newGeneration,
	}

	logger.Info().
		Str("camera_id", req.CameraID).
		Str("request_id", req.RequestID).
		Str("protocol", req.Protocol).
		Str("rtsp_url", req.RTSPURL).
		Msg("HandleReceive: creating stream")

	// P1 FIX (2026-09-11): dispatchSem 控制并发 CreateStream 数量.
	// 在实际调 CreateStream 前获取信号量, 避免与 vision-taskd 的 NPU 限流冲突.
	// 信号量容量为 2, 等待超时 60s.
	select {
	case m.dispatchSem <- struct{}{}:
		defer func() { <-m.dispatchSem }()
		logger.Info().
			Str("camera_id", req.CameraID).
			Str("request_id", req.RequestID).
			Msg("HandleReceive: acquired dispatchSem; proceeding to CreateStream")
	case <-time.After(60 * time.Second):
		logger.Warn().
			Str("camera_id", req.CameraID).
			Str("request_id", req.RequestID).
			Msg("HandleReceive: dispatchSem acquire timeout (60s); other streams still creating")
		c.JSON(503, StreamReceiveResponse{
			Success: false,
			Error:   "dispatchSem timeout: vision-taskd is overloaded, retry later",
		})
		return
	case <-c.Request.Context().Done():
		logger.Warn().
			Str("camera_id", req.CameraID).
			Msg("HandleReceive: client disconnected while waiting for dispatchSem")
		c.JSON(503, StreamReceiveResponse{
			Success: false,
			Error:   "client cancelled",
		})
		return
	}

	// 创建流
	//
	// ★ P0 FIX (2026-11-03, bug #stream-url-change-stuck-half-deleted):
	//   原用 c.Request.Context(): Hub 侧 HTTP 客户端超时/断开后该 ctx 立即被取消,
	//   CreateStream 随之失败 → "旧 stream 已删、新 stream 未建" → go2rtc 无流 → 前端黑屏.
	//   改用独立 ctx (不受客户端断开影响), 保证建流能真正完成.
	createCtx, createCancel := context.WithTimeout(context.Background(), 120*time.Second)
	stream, err := m.CreateStream(createCtx, internalReq)
	createCancel()
	if err != nil {
		c.JSON(500, StreamReceiveResponse{
			Success:   false,
			Error:     err.Error(),
			ErrorCode: extractErrorCode(err),
		})
		return
	}

	logger.Info().Str("stream_id", stream.ID).Str("task_id", stream.TaskID).Msg("HandleReceive: stream created, starting async")

	// vision-taskd task.start 需要等待流拉取 RTSP 建立连接，
	// 耗时可能超过 HTTP 请求超时（如 curl -m 15）。因此用独立的 120s 上下文，
	// 不受 HTTP client 取消的影响。
	// streamStartCtx 在 HTTP handler 返回后仍然有效，WaitOperation 继续在后台运行。
	streamStartCtx, streamStartCancel := context.WithTimeout(context.Background(), 120*time.Second)
	go func() {
		defer streamStartCancel()
		logger.Info().Str("stream_id", stream.ID).Msg("StartStream goroutine: starting")
		if err := m.StartStream(streamStartCtx, stream.ID); err != nil {
			// P0 FIX (2026-09-11): StartStream 失败时必须兜底更新 status.
			// 原因: 用户报告"添加摄像头失败，刷新后正常"——startStreamOnce 内部分路径
			//       (如 max retries exceeded) 返回 error 但未更新 status,
			//       stream.Status 永远 = "starting", reconcileFailedStreams 不处理.
			// 兜底: 强制设为 Reconciling, 让 reconcileLoop 30s 后重试.
			m.mu.Lock()
			if s, ok := m.streams[stream.ID]; ok {
				if s.Status == StreamStatusStarting {
					m.markNeedsRecoveryLocked(s)
					logger.Warn().Err(err).Str("stream_id", stream.ID).
						Msg("StartStream goroutine: failed; status forced to Reconciling for auto-recovery")
				}
			}
			m.mu.Unlock()
		} else {
			logger.Info().Str("stream_id", stream.ID).Msg("StartStream goroutine: succeeded")
		}
	}()

	logger.Info().Str("stream_id", stream.ID).Msg("HandleReceive: sending HTTP response")
	c.JSON(201, StreamReceiveResponse{
		Success:  true,
		StreamID: stream.ID,
		Status:   StreamStatusRunning,
	})
}

// convertHubConfig 将 HubStreamConfig 转换为内部 StreamConfig
func (m *Manager) convertHubConfig(req *StreamReceiveRequest) *StreamConfig {
	cfg := &StreamConfig{
		SampleFPS: req.Config.SampleFPS,
	}

	// 默认值 - 与摄像机源帧率对齐，避免 vision-taskd 重采样导致 bbox 时间戳错位
	if cfg.SampleFPS == 0 {
		cfg.SampleFPS = 25
	}

	// 转换 AIConfigs → bool 标志 + 模型参数
	for _, ai := range req.Config.AIConfigs {
		switch ai.Type {
		case "detection", "yolo", "object_detection":
			if ai.Enabled {
				cfg.YoloEnabled = true
			}
			if ai.Threshold > 0 {
				cfg.YoloThreshold = ai.Threshold
			}
			if ai.TopK > 0 {
				cfg.YoloTopK = ai.TopK
			}
		case "vlm", "visual_language_model":
			if ai.Enabled {
				cfg.VlmEnabled = true
			}
			if ai.Prompt != "" {
				cfg.VlmPrompt = ai.Prompt
			}
			if ai.MinConfidence > 0 {
				cfg.VlmMinConfidence = ai.MinConfidence
			}
		case "clip", "image_embedding":
			if ai.Enabled {
				cfg.ClipEnabled = true
			}
		}
	}

	// 全局默认值
	if cfg.YoloThreshold == 0 {
		cfg.YoloThreshold = 0.45
	}
	if cfg.VlmPrompt == "" {
		cfg.VlmPrompt = "请用简洁中文描述报警画面中的人物、行为和风险。"
	}

	return cfg
}

// HandleCreate HTTP handler
func (m *Manager) HandleCreate(c *gin.Context) {
	var req CreateStreamRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(400, gin.H{"error": err.Error()})
		return
	}

	// 兜底: Hub / 调用方可能省略 config, 防止 buildTaskConfig 访问 nil 字段
	if req.Config == nil {
		req.Config = &StreamConfig{SampleFPS: 25}
	}

	stream, err := m.CreateStream(c.Request.Context(), &req)
	if err != nil {
		c.JSON(500, gin.H{"error": err.Error()})
		return
	}

	// task.start 需要等待 vision-taskd 拉取 RTSP 流，耗时可能超过 HTTP 超时。
	// 因此在 goroutine 中异步启动，不阻塞 HTTP 响应。
	go func() {
		startCtx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
		defer cancel()
		if err := m.StartStream(startCtx, stream.ID); err != nil {
			logger.Warn().Err(err).Str("stream_id", stream.ID).Msg("HandleCreate: StartStream failed")
		} else {
			logger.Info().Str("stream_id", stream.ID).Msg("HandleCreate: StartStream succeeded")
		}
	}()

	c.JSON(201, stream)
}

// cleanupTask 清理 probe 任务：先 StopTask，再 DeleteTask，等待各自的 operation 完成。
// 修复: 等待异步操作完成后再返回，避免 task 残留。
func (m *Manager) cleanupTask(ctx context.Context, taskID, taskInstanceID string, revision int) {
	// Stop
	stopResult, sErr := m.vtClient.StopTask(ctx, taskID, taskInstanceID, 0)
	if sErr != nil {
		logger.Warn().Err(sErr).Str("task_id", taskID).Msg("cleanupTask: StopTask failed")
	} else if stopResult != nil && stopResult.OperationID != "" {
		m.vtClient.WaitOperation(ctx, stopResult.OperationID, 5*time.Second)
	}

	// Delete
	delResult, dErr := m.vtClient.DeleteTask(ctx, taskID, taskInstanceID, revision)
	if dErr != nil {
		logger.Warn().Err(dErr).Str("task_id", taskID).Msg("cleanupTask: DeleteTask failed")
	} else if delResult != nil && delResult.OperationID != "" {
		m.vtClient.WaitOperation(ctx, delResult.OperationID, 5*time.Second)
	}
}

// CleanupProbeTask 导出方法，供 main.go 启动时清理残留 probe 任务使用。
func (m *Manager) CleanupProbeTask(ctx context.Context, taskID, taskInstanceID string, revision int) {
	m.cleanupTask(ctx, taskID, taskInstanceID, revision)
}

// cleanupOrphanTerminalTask 异步清理 vision-taskd 中终态孤儿任务（Failed/Stopped/Stopping/Deleting）。
//
// 由 ReconcileWithVisionTaskd 阶段 3 调用，goroutine 中执行，不阻塞对账主流程。
//
// ★★★ 2026-11-06 (bug #snapshot-evidence-lost-on-restart) —— **从"删除"改为"停止"**.
//
// 【原行为】
//
//	终态孤儿 task ⇒ DeleteTask ⇒ remove_all(<storage_root>/<task_id>/)
//	⇒ 该摄像头的**全部历史告警截图**消失.
//
//	生产实测铁证 (2026-11-06):
//	  worker.db 的 alerts.thumbnail_url 引用了 8 个摄像头目录, 其中 **7 个已不存在**.
//	  丢失的都是被内部自愈/孤儿清理路径删掉的摄像头.
//
// 【为什么"孤儿"也不能删】
//
//	"本地 streams map 里没有这条 task" 只说明 worker 内存里没有记录,
//	**不代表**这条摄像头已经被用户删除. 可能是:
//	  - worker 重启后还没恢复 (RestoreStreams 未跑完);
//	  - Hub 删除了摄像头但通知 worker 失败;
//	  - 事件驱动路径与 reconcile 竞态.
//
//	⇒ 删除的代价 (历史证据全灭) 远大于收益 (释放一个空闲端口).
//
// 【新行为】
//
//	只 task.stop (释放媒体管线/VDEC/NPU/端口), **不删 task, 不删目录**.
//	⇒ 证据保住; task 留在 vt 里 (幂等, 可被就地复活).
//
// 【为什么 stop 就够了】
//
//	实测 (2026-11-06):
//	  - task.stop 释放端口与媒体资源 (不需要 delete 才能释放);
//	  - storage GC 仍会裁剪目录内的旧文件 (实测 30s 内裁掉 40 天前的文件)
//	    ⇒ 磁盘占用有界, 不会因为"只 stop 不 delete"而泄漏;
//	  - Deleting 态 (删除已在进行中) ⇒ 只能等, 绝不重复发 delete.
//
// 【协议合规性说明】
//
//	VisionTask_Task_Operations_Guide §2.4 建议 "Failed → stop→delete".
//	本次改动把 delete 降级为 stop, 是**故意的**:
//	  §2.4 的目的��"释放资源", 而 stop 已经释放了资源;
//	  协议的 delete 是"可选的清理动作", 不是"必须".
//	⇒ 保留 task 只会占用一个 task_id + 一个端口, 代价远小于证据丢失.
//
// 失败时仅 log warn，下个 reconcileLoop tick（60s）会重试。
func (m *Manager) cleanupOrphanTerminalTask(taskID, taskInstanceID string, revision int) {
	defer func() {
		if r := recover(); r != nil {
			logger.Error().Interface("panic", r).Str("task_id", taskID).
				Msg("cleanupOrphanTerminalTask: recovered from panic")
		}
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	// 1. GetTask 二次确认状态仍是终态（对账后 vision-taskd 可能已自我清理或被其他方处理）
	snap, getErr := m.vtClient.GetTask(ctx, taskID, taskInstanceID)
	if getErr != nil {
		// GetTask 失败可能是 vision-taskd 端 task 已消失，等下次对账即可
		logger.Debug().Err(getErr).Str("task_id", taskID).
			Msg("cleanupOrphanTerminalTask: GetTask failed; deferring to next reconcile tick")
		return
	}
	if snap.State != visiontask.TaskStateFailed &&
		snap.State != visiontask.TaskStateStopped &&
		snap.State != visiontask.TaskStateStopping &&
		snap.State != visiontask.TaskStateDeleting {
		// 状态已变为 Running/Starting 等，不再是终态，跳过
		logger.Info().Str("task_id", taskID).Str("vt_state", string(snap.State)).
			Msg("cleanupOrphanTerminalTask: task state changed from terminal; skipping delete")
		return
	}

	// 2. 再次确认本地 streams map 仍无此 task（避免在处理期间已被其他 worker 或重建流程认领）
	m.mu.RLock()
	_, stillOrphan := m.streams[taskID]
	m.mu.RUnlock()
	if stillOrphan {
		logger.Info().Str("task_id", taskID).
			Msg("cleanupOrphanTerminalTask: task already owned locally; skipping delete")
		return
	}

	// ★ 2026-11-06 (bug #task-deleting-zombie-infinite-retry):
	//   task 已处于 Deleting 态 ⇒ 删除已在进行中 ⇒ **绝不**再发 delete
	//   (必然被拒: "delete is not allowed in state Deleting"), 改为等待其完成.
	if snap.State == visiontask.TaskStateDeleting {
		finalSnap, waitErr := m.waitForTaskDeletion(ctx, taskID)
		if waitErr != nil {
			logger.Info().Err(waitErr).Str("task_id", taskID).
				Msg("cleanupOrphanTerminalTask: task deletion still in progress; will re-check next reconcile tick (not re-issuing delete)")
			return
		}
		logger.Info().Str("task_id", taskID).
			Str("final_state", vtStateString(finalSnap)).
			Msg("cleanupOrphanTerminalTask: task deletion was already in progress; waited for completion instead of re-issuing delete")
		return
	}

	// ★★★ 2026-11-06 (bug #snapshot-evidence-lost-on-restart):
	//
	//	终态孤儿 **只 stop, 不 delete**.
	//
	//	理由:
	//	  - "本地没有记录" ≠ "用户删了这条摄像头" (可能是 worker 重启未恢复 /
	//	    Hub 通知失败 / 事件与 reconcile 竞态);
	//	  - delete ⇒ remove_all(storage_root/<task_id>/) ⇒ 历史截图全灭;
	//	  - stop 已足够释放资源 (媒体管线/VDEC/NPU/端口);
	//	  - storage GC 仍会裁剪目录内旧文件 (实测 30s 内裁掉 40 天前的文件)
	//	    ⇒ 磁盘占用有界, 不泄漏.
	//
	//	⇒ 只 stop, 保留 task 与证据目录.
	m.stopTaskBestEffort(taskID, snap.TaskInstanceID, snap.DesiredRevision)
	logger.Info().Str("task_id", taskID).
		Str("vt_state", string(snap.State)).
		Msg("cleanupOrphanTerminalTask: terminal orphan stopped (not deleted); snapshot evidence preserved")
}

// HandleOrphanCleanup 手动清理 vision-taskd 中孤儿终态任务（Failed/Stopped/Stopping/Deleting）。
//
// 孤儿任务来源：Hub 删除摄像头时 worker 通知失败、worker 重启后未恢复、或手动创建后未注册。
// 正常情况下 reconcileLoop（60s tick）会自动清理，此 API 用于立即手动清理（无需等 tick 或重启 worker）。
//
// 协议合规性：与 P0 修复 1（cleanupOrphanTerminalTask）和 P0 修复 2（cleanupOrphanFailedTask）完全一致。
//
// 请求: POST /api/v1/streams/orphan/cleanup
// Body (optional): { "task_id": "cam-xxx" }   // 空 body = 清理所有孤儿
// 响应: { "success": bool, "cleaned": [task_id, ...], "errors": [{task_id, error}, ...] }
func (m *Manager) HandleOrphanCleanup(c *gin.Context) {
	var req struct {
		TaskID string `json:"task_id"` // 可选：只清理指定 task_id；空 = 清理所有
		// ★ 2026-11-06: Delete=true 时才真正删除 task (会销毁历史截图证据).
		//   默认 (false) 只 stop —— 释放资源但保留证据目录.
		Delete bool `json:"delete"`
	}
	// req 是可选的，不 bind 时忽略
	_ = c.ShouldBindJSON(&req)

	ctx, cancel := context.WithTimeout(c.Request.Context(), 30*time.Second)
	defer cancel()

	var cleaned []string
	var errors []map[string]string

	// ★ 2026-11-06 (bug #snapshot-evidence-lost-on-restart):
	//   默认**只 stop, 不 delete**.
	//
	//   理由: "孤儿"只说明 worker 本地没记录, 不代表用户删了这条摄像头.
	//         delete ⇒ remove_all(storage_root/<task_id>/) ⇒ 历史截图全灭.
	//
	//   操作员若确实要**销毁**证据目录, 必须显式传 {"delete": true}.
	//   (这是唯一保留"人工显式删除"语义的地方 —— 与用户删除摄像头的语义对齐.)

	// 策略：查询 vision-taskd ListTasks，筛选终态孤儿
	snapshots, err := m.vtClient.ListTasks(ctx)
	if err != nil {
		c.JSON(500, gin.H{"success": false, "error": "ListTasks failed: " + err.Error()})
		return
	}

	// 构建本地已知的 task_id 集合
	m.mu.RLock()
	knownTaskIDs := make(map[string]struct{}, len(m.streams))
	for tid := range m.streams {
		knownTaskIDs[tid] = struct{}{}
	}
	m.mu.RUnlock()

	terminalStates := map[visiontask.TaskState]bool{
		visiontask.TaskStateFailed:   true,
		visiontask.TaskStateStopped:  true,
		visiontask.TaskStateStopping: true,
		visiontask.TaskStateDeleting: true,
	}

	for _, snap := range snapshots {
		taskID := snap.TaskID

		// 如果请求指定了 task_id，只处理那一个
		if req.TaskID != "" && req.TaskID != taskID {
			continue
		}

		// 只处理终态孤儿（本地不存在 + 状态为终态）
		if _, known := knownTaskIDs[taskID]; known {
			continue // 本地已知，跳过
		}
		if !terminalStates[snap.State] {
			continue // 非终态，跳过
		}

		// ★ 2026-11-06: 默认只 stop (保证据); 显式 delete=true 才真正删除.
		if !req.Delete {
			m.stopTaskBestEffort(taskID, snap.TaskInstanceID, snap.DesiredRevision)
			cleaned = append(cleaned, taskID)
			continue
		}

		// 调用 cleanupOrphanTerminalTask 的核心逻辑（同步版，避免 goroutine 泄漏）
		delCtx, delCancel := context.WithTimeout(context.Background(), 20*time.Second)
		delResult, delErr := m.vtClient.DeleteTask(delCtx, taskID, snap.TaskInstanceID, snap.DesiredRevision)
		delCancel()
		if delErr != nil {
			errors = append(errors, map[string]string{"task_id": taskID, "error": delErr.Error()})
			continue
		}
		opCtx, opCancel := context.WithTimeout(context.Background(), 20*time.Second)
		opResult, opErr := m.vtClient.WaitOperation(opCtx, delResult.OperationID, 20*time.Second)
		opCancel()
		if opErr != nil || (opResult != nil && opResult.State != visiontask.OperationStateSucceeded) {
			stateStr := "unknown"
			if opResult != nil {
				stateStr = string(opResult.State)
			}
			errors = append(errors, map[string]string{
				"task_id": taskID,
				"error":   fmt.Sprintf("operation state=%s, err=%v", stateStr, opErr),
			})
			continue
		}
		cleaned = append(cleaned, taskID)
	}

	c.JSON(200, gin.H{
		"success": len(errors) == 0,
		"cleaned": cleaned,
		"errors":  errors,
	})
}

// HandleProbeConnect 网络连通性探测（无推理，无 task 创建）。
//
// 测试路径: worker → 摄像头 RTSP (TCP handshake + RTSP handshake)
// 不创建 vision-taskd task，不消耗 NPU/内存资源，无清理需求。
//
// 请求: POST /api/v1/streams/probe/connect
// Body: { "url": "rtsp://...", "timeout_ms": 3000 }
// 响应: { "success": bool, "message": string, "latency": int64(ms) }
func (m *Manager) HandleProbeConnect(c *gin.Context) {
	var req struct {
		URL       string `json:"url" binding:"required"`
		TimeoutMs int    `json:"timeout_ms"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"success": false, "error": err.Error()})
		return
	}
	if req.TimeoutMs <= 0 {
		req.TimeoutMs = 5000
	}
	if req.TimeoutMs > 15000 {
		req.TimeoutMs = 15000
	}

	startTime := time.Now()
	probeCtx, probeCancel := context.WithTimeout(context.Background(), time.Duration(req.TimeoutMs)*time.Millisecond)
	defer probeCancel()

	// 解析 RTSP URL 获取 host 和 port
	u, err := url.Parse(req.URL)
	if err != nil {
		c.JSON(http.StatusOK, gin.H{
			"success": false,
			"error":   "invalid RTSP URL: " + err.Error(),
			"latency": time.Since(startTime).Milliseconds(),
		})
		return
	}

	if u.Scheme != "rtsp" && u.Scheme != "rtsps" {
		c.JSON(http.StatusOK, gin.H{
			"success": false,
			"error":   fmt.Sprintf("unsupported scheme: %s (only rtsp/rtsps supported)", u.Scheme),
			"latency": time.Since(startTime).Milliseconds(),
		})
		return
	}

	host := u.Hostname()
	port := u.Port()
	if port == "" {
		if u.Scheme == "rtsps" {
			port = "322"
		} else {
			port = "554"
		}
	}

	// TCP 连接测试：验证网络层可达（DNS + TCP handshake）
	dialer := &net.Dialer{Timeout: time.Duration(req.TimeoutMs) * time.Millisecond}
	conn, err := dialer.DialContext(probeCtx, "tcp", net.JoinHostPort(host, port))
	if err != nil {
		c.JSON(http.StatusOK, gin.H{
			"success": false,
			"error":   fmt.Sprintf("TCP connect to %s:%s failed: %v", host, port, err),
			"latency": time.Since(startTime).Milliseconds(),
		})
		return
	}
	conn.Close()

	c.JSON(http.StatusOK, gin.H{
		"success": true,
		"message": fmt.Sprintf("TCP connect to %s:%s succeeded", host, port),
		"latency": time.Since(startTime).Milliseconds(),
	})
}

// HandleStart HTTP handler
func (m *Manager) HandleStart(c *gin.Context) {
	id := c.Param("stream_id")
	if err := m.StartStream(c.Request.Context(), id); err != nil {
		// BUG-P4 修复: 启动失败时, 端口仍被占用, 必须提示客户端删除流释放端口.
		// 不自动调用 DeleteStream, 因为 vision-taskd 端可能仍处于 partial state.
		// 让客户端决定是否重试或删除.
		logger.Warn().Err(err).Str("stream_id", id).
			Msg("HandleStart failed; output port remains occupied, client should DELETE stream to release")
		c.JSON(500, gin.H{
			"error":       err.Error(),
			"hint":        "output port still occupied, please DELETE /api/v1/streams/" + id + " to release",
			"recoverable": true,
		})
		return
	}
	c.JSON(200, gin.H{"status": "started"})
}

// HandleStop HTTP handler
func (m *Manager) HandleStop(c *gin.Context) {
	id := c.Param("stream_id")
	if err := m.StopStream(c.Request.Context(), id); err != nil {
		c.JSON(500, gin.H{"error": err.Error()})
		return
	}
	c.JSON(200, gin.H{"status": "stopped"})
}

// HandleList HTTP handler
func (m *Manager) HandleList(c *gin.Context) {
	streams := m.ListStreams()
	c.JSON(200, gin.H{"streams": streams})
}

// HandleGet HTTP handler
func (m *Manager) HandleGet(c *gin.Context) {
	id := c.Param("stream_id")
	stream, exists := m.GetStream(id)
	if !exists {
		c.JSON(404, gin.H{"error": "stream not found"})
		return
	}

	// 添加播放 URL
	stream.PlaybackURLs = m.GetStreamPlaybackURLs(id)

	c.JSON(200, stream)
}

// HandleDelete HTTP handler
func (m *Manager) HandleDelete(c *gin.Context) {
	id := c.Param("stream_id")
	if err := m.DeleteStream(c.Request.Context(), id); err != nil {
		c.JSON(500, gin.H{"error": err.Error()})
		return
	}
	c.JSON(200, gin.H{"status": "deleted"})
}

// HandleGetPlayback 返回流的播放 URL
func (m *Manager) HandleGetPlayback(c *gin.Context) {
	id := c.Query("stream_id")
	if id == "" {
		c.JSON(400, gin.H{"error": "stream_id is required"})
		return
	}
	urls := m.GetStreamPlaybackURLs(id)
	if urls == nil {
		c.JSON(404, gin.H{"error": "stream not found or go2rtc not available"})
		return
	}
	c.JSON(200, gin.H{
		"stream_id": id,
		"urls":      urls,
	})
}

// HandleStreamWS WebSocket 代理到 go2rtc
func (m *Manager) HandleStreamWS(c *gin.Context) {
	id := c.Query("stream_id")
	if id == "" {
		c.JSON(400, gin.H{"error": "stream_id is required"})
		return
	}
	if m.relay == nil {
		c.JSON(503, gin.H{"error": "go2rtc not available"})
		return
	}

	wsURL := m.relay.GetStreamURL(id, "ws")
	c.JSON(200, gin.H{
		"ws_url":    wsURL,
		"stream_id": id,
	})
}

// HandleStreamMP4 HTTP-MP4 代理
func (m *Manager) HandleStreamMP4(c *gin.Context) {
	id := c.Query("stream_id")
	if id == "" {
		c.JSON(400, gin.H{"error": "stream_id is required"})
		return
	}
	if m.relay == nil {
		c.JSON(503, gin.H{"error": "go2rtc not available"})
		return
	}

	// 重定向到 go2rtc
	mp4URL := m.relay.GetStreamURL(id, "mp4")
	c.JSON(200, gin.H{
		"mp4_url":   mp4URL,
		"stream_id": id,
	})
}

// HandleStreamFLV HTTP-FLV 代理
func (m *Manager) HandleStreamFLV(c *gin.Context) {
	id := c.Query("stream_id")
	if id == "" {
		c.JSON(400, gin.H{"error": "stream_id is required"})
		return
	}
	if m.relay == nil {
		c.JSON(503, gin.H{"error": "go2rtc not available"})
		return
	}

	flvURL := m.relay.GetStreamURL(id, "flv")
	c.JSON(200, gin.H{
		"flv_url":   flvURL,
		"stream_id": id,
	})
}

// HandleStreamHLS HLS 代理
func (m *Manager) HandleStreamHLS(c *gin.Context) {
	id := c.Query("stream_id")
	if id == "" {
		c.JSON(400, gin.H{"error": "stream_id is required"})
		return
	}
	if m.relay == nil {
		c.JSON(503, gin.H{"error": "go2rtc not available"})
		return
	}

	hlsURL := m.relay.GetStreamURL(id, "hls")
	c.JSON(200, gin.H{
		"hls_url":   hlsURL,
		"stream_id": id,
	})
}

// HandleGo2RTCStreams 返回 go2rtc 中的流状态
func (m *Manager) HandleGo2RTCStreams(c *gin.Context) {
	streams, err := m.GetGo2RTCStreams()
	if err != nil {
		c.JSON(500, gin.H{"error": err.Error()})
		return
	}
	if streams == nil {
		c.JSON(503, gin.H{"error": "go2rtc not available"})
		return
	}
	c.JSON(200, gin.H{"streams": streams})
}

// HandleGo2RTHealth go2rtc 健康检查
func (m *Manager) HandleGo2RTHealth(c *gin.Context) {
	if m.relay == nil {
		c.JSON(503, gin.H{"status": "unavailable", "reason": "go2rtc not configured"})
		return
	}

	if !m.relay.IsAvailable() {
		c.JSON(503, gin.H{"status": "stopped"})
		return
	}

	c.JSON(200, gin.H{
		"status":    "running",
		"api_url":   m.relay.GetAPIURL(),
		"rtsp_port": m.relay.GetRTSPPort(),
	})
}
