/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    types.go
 * @Package   :    visiontask
 * @Brief     :    vision-task 协议相关类型定义 (v1.x): 端点、任务状态、请求/响应事件、租约/计算/事件消息结构等。
 * @Component :    Vision Task Protocol Types
 * @Backend   :    vision-taskd (WebSocket, vision-task/v1 protocol)
 *
 *------------------------------------------------------------------------------
 */
package visiontask

import "encoding/json"

// Protocol 版本
const Protocol = "vision-task/v1"

// Endpoint WebSocket 端点
type Endpoint string

const (
	EndpointControl Endpoint = "/vision-task/v1/control"
	EndpointEvents  Endpoint = "/vision-task/v1/events"
	EndpointCompute Endpoint = "/vision-task/v1/compute"
)

// TaskState 任务状态
type TaskState string

const (
	TaskStateCreated    TaskState = "Created"
	TaskStateStarting   TaskState = "Starting"
	TaskStateRunning    TaskState = "Running"
	TaskStateDegraded   TaskState = "Degraded"
	TaskStateRecovering TaskState = "Recovering"
	TaskStateStopping   TaskState = "Stopping"
	TaskStateStopped    TaskState = "Stopped"
	TaskStateFailed     TaskState = "Failed"
	TaskStateDeleting   TaskState = "Deleting"
)

// OperationState 操作状态
type OperationState string

const (
	OperationStateQueued    OperationState = "Queued"
	OperationStateRunning   OperationState = "Running"
	OperationStateSucceeded OperationState = "Succeeded"
	OperationStateFailed    OperationState = "Failed"
	OperationStateCancelled OperationState = "Cancelled"
)

// ErrorCode 错误码
type ErrorCode string

const (
	ErrInvalidArgument        ErrorCode = "InvalidArgument"
	ErrUnsupportedVersion     ErrorCode = "UnsupportedVersion"
	ErrUnsupported            ErrorCode = "Unsupported"
	ErrNotFound               ErrorCode = "NotFound"
	ErrAlreadyExists          ErrorCode = "AlreadyExists"
	ErrRevisionConflict       ErrorCode = "RevisionConflict"
	ErrControllerBusy         ErrorCode = "ControllerBusy"
	ErrControllerLeaseExpired ErrorCode = "ControllerLeaseExpired"
	ErrResourceExhausted      ErrorCode = "ResourceExhausted"
	ErrRateLimited            ErrorCode = "RateLimited"
	ErrBusy                   ErrorCode = "Busy"
	ErrTimeout                ErrorCode = "Timeout"
	ErrUnavailable            ErrorCode = "Unavailable"
	ErrModelNotFound          ErrorCode = "ModelNotFound"
	ErrModelLoadFailed        ErrorCode = "ModelLoadFailed"
	ErrInternal               ErrorCode = "Internal"
)

// HelloRequest hello 请求
type HelloRequest struct {
	Type      string `json:"type"`
	Protocol  string `json:"protocol"`
	RequestID string `json:"request_id"`
	Client    struct {
		Name    string `json:"name"`
		Version string `json:"version"`
	} `json:"client"`
}

// HelloAckResponse hello_ack 响应
type HelloAckResponse struct {
	Type            string `json:"type"`
	Protocol        string `json:"protocol"`
	RequestID       string `json:"request_id"`
	ClientSessionID string `json:"client_session_id,omitempty"`
	Endpoint        string `json:"endpoint,omitempty"`
	RuntimeEpoch    string `json:"runtime_epoch,omitempty"`
	Server          *struct {
		Name         string `json:"name"`
		Version      string `json:"version"`
		RuntimeEpoch string `json:"runtime_epoch"`
	} `json:"server,omitempty"`
	Limits     *Limits  `json:"limits,omitempty"`
	Features   []string `json:"features,omitempty"`
	Methods    []string `json:"methods,omitempty"`
	ServerTime string   `json:"server_time,omitempty"`
}

// Limits 限制
type Limits struct {
	MaxTasks              int `json:"max_tasks"`
	MaxTextMessageBytes   int `json:"max_text_message_bytes"`
	MaxBinaryMessageBytes int `json:"max_binary_message_bytes"`
	MaxEmbeddingBatch     int `json:"max_embedding_batch"`
	MaxImageBytes         int `json:"max_image_bytes,omitempty"`
}

// Request 请求
type Request struct {
	Type       string          `json:"type"`
	Protocol   string          `json:"protocol"`
	RequestID  string          `json:"request_id"`
	Method     string          `json:"method,omitempty"`
	Controller *Controller     `json:"controller,omitempty"`
	Params     json.RawMessage `json:"params,omitempty"`
}

// Response 响应
type Response struct {
	Type      string          `json:"type"`
	Protocol  string          `json:"protocol"`
	RequestID string          `json:"request_id"`
	OK        bool            `json:"ok"`
	Result    json.RawMessage `json:"result,omitempty"`
	Error     *ErrorInfo      `json:"error,omitempty"`
}

// ErrorInfo 错误信息
type ErrorInfo struct {
	Code      ErrorCode              `json:"code"`
	Component string                 `json:"component,omitempty"`
	Message   string                 `json:"message"`
	Retryable bool                  `json:"retryable"`
	Details   map[string]interface{} `json:"details,omitempty"`
}

// Controller 控制器信息
type Controller struct {
	ControllerID    string `json:"controller_id"`
	ControllerEpoch string `json:"controller_epoch"`
	LeaseToken      string `json:"lease_token"`
}

// HealthResult 健康检查结果
type HealthResult struct {
	State          string `json:"state"`
	RuntimeEpoch   string `json:"runtime_epoch"`
	RuntimeBackend string `json:"runtime_backend"`
	TaskCount      int    `json:"task_count"`
	ServerTime     string `json:"server_time"`
}

// ModelInfo 模型信息
type ModelInfo struct {
	ModelID string   `json:"model_id"`
	Version string   `json:"version"`
	Types   []string `json:"types"`
}

// ModelListResult 模型列表结果
type ModelListResult struct {
	Models []ModelInfo `json:"models"`
}

// LeaseResult 租约结果
type LeaseResult struct {
	LeaseToken      string `json:"lease_token"`
	ControllerID    string `json:"controller_id"`
	ControllerEpoch string `json:"controller_epoch"`
	LeaseTTLMs      int    `json:"lease_ttl_ms"`
	ExpiresAtUnixMs int64  `json:"expires_at_unix_ms"`
}

// AcquireLeaseParams 获取租约参数
type AcquireLeaseParams struct {
	ControllerID    string `json:"controller_id"`
	ControllerEpoch string `json:"controller_epoch"`
	LeaseTTLMs      int    `json:"lease_ttl_ms"`
}

// TaskConfig 任务配置
//
// vision-taskd 的 JSON Schema 对以下数组字段有强制性要求：即使为空值也必须存在。
// "models" 缺失时 schema 校验失败: "invalidArgument: models must be an array"。
// 因此本类型实现了自定义 MarshalJSON，将 Models/Alarms/Outputs 强制归一化为 []，
// 避免调用方忘记初始化导致发送 null/absent。
type TaskConfig struct {
	TaskID          string            `json:"task_id"`
	TaskInstanceID  string            `json:"task_instance_id"`
	DesiredRevision int               `json:"desired_revision"`
	DisplayName     string            `json:"display_name,omitempty"`
	Input           *InputConfig      `json:"input"`
	Admission       *AdmissionConfig  `json:"admission,omitempty"`
	Analysis        *AnalysisConfig   `json:"analysis,omitempty"`
	Models          []ModelNode       `json:"models"`
	Tracking        *TrackingConfig   `json:"tracking,omitempty"`
	OSD             *OSDConfig        `json:"osd,omitempty"`
	Snapshots       *SnapshotConfig   `json:"snapshots,omitempty"`
	Alarms          []AlarmRule       `json:"alarms"`
	Outputs         []OutputConfig    `json:"outputs"`
	Labels          map[string]string `json:"labels,omitempty"`
}

// MarshalJSON 自定义序列化：保证 Models/Alarms/Outputs 一定以 [] 输出而非 null/absent。
//
// 这是一个针对 vision-taskd schema 校验的防御性适配：JSON Schema 要求这三个字段
// 类型为 array，encoding/json 的 omitempty 对 nil/empty slice 都视为零值而省略，
// 改用自定义 Marshal 后即使字段为 nil 也会序列化为 []，避免上游 schema 校验失败。
//
// 使用值接收者（而不是指针接收者）：
//  1. Go 调用值方法时会自动拷贝接收者，因此这里的 c.Models = []ModelNode{}
//     只作用于方法内的副本，不会反向污染调用方持有的 *TaskConfig。
//  2. 同时兼容 json.Marshal(value) 和 json.Marshal(&value) 两种调用方式，
//     避免指针接收者在 value 调用时被标准库静默忽略方法。
func (c TaskConfig) MarshalJSON() ([]byte, error) {
	// alias 防止自定义 Marshal 递归调用自己
	type alias TaskConfig
	if c.Models == nil {
		c.Models = []ModelNode{}
	}
	if c.Alarms == nil {
		c.Alarms = []AlarmRule{}
	}
	if c.Outputs == nil {
		c.Outputs = []OutputConfig{}
	}
	return json.Marshal(alias(c))
}

// InputConfig 输入配置
type InputConfig struct {
	Type              string `json:"type"`
	URI               string `json:"uri"`
	Transport         string `json:"transport,omitempty"`
	ConnectTimeoutMs  int    `json:"connect_timeout_ms,omitempty"`
	ReadTimeoutMs     int    `json:"read_timeout_ms,omitempty"`
}

// AdmissionConfig 入参配置（控制拉流/模型加载超时）
type AdmissionConfig struct {
	StartTimeoutMs int `json:"start_timeout_ms,omitempty"`
}

// AnalysisConfig 分析配置
type AnalysisConfig struct {
	Mode                 string `json:"mode,omitempty"`
	TargetFPS            int    `json:"target_fps,omitempty"`
	ComputeWeight        int    `json:"compute_weight,omitempty"`
	MaxEndToEndLatencyMs int    `json:"max_end_to_end_latency_ms,omitempty"`
	DropPolicy           string `json:"drop_policy,omitempty"`
}

// ModelNode 模型节点
type ModelNode struct {
	NodeID     string      `json:"node_id"`
	Type       string      `json:"type"`
	Model      ModelRef    `json:"model"`
	Enabled    bool        `json:"enabled,omitempty"`
	Required   bool        `json:"required,omitempty"`
	Parameters interface{} `json:"parameters,omitempty"`
}

// ModelRef 模型引用
type ModelRef struct {
	ModelID string `json:"model_id"`
	Version string `json:"version"`
}

// TrackingConfig 跟踪配置
type TrackingConfig struct {
	MatchIOU        float64 `json:"match_iou,omitempty"`
	MinConfidence   float64 `json:"min_confidence,omitempty"`
	MaxMissedFrames int     `json:"max_missed_frames,omitempty"`
}

// OSDConfig OSD 配置
type OSDConfig struct {
	Enabled  bool `json:"enabled,omitempty"`
	MaxAgeMs int  `json:"max_age_ms,omitempty"`
}

// SnapshotConfig 快照配置
type SnapshotConfig struct {
	StorageRoot string `json:"storage_root,omitempty"`
	JPEGQuality int    `json:"jpeg_quality,omitempty"`
}

// AlarmRule 告警规则
type AlarmRule struct {
	RuleID     string            `json:"rule_id"`
	Name       string            `json:"name"`
	Enabled    bool              `json:"enabled"`
	Level      string            `json:"level"`
	CooldownMs int               `json:"cooldown_ms,omitempty"`
	Trigger    *AlarmTrigger     `json:"trigger,omitempty"`
	Snapshot   *SnapshotSettings `json:"snapshot,omitempty"`
	CLIP       *CLIPSettings     `json:"clip,omitempty"`
	VLM        *VLMSettings      `json:"vlm,omitempty"`
}

// AlarmTrigger 告警触发器
type AlarmTrigger struct {
	Type          string  `json:"type"`
	ClassIDs      []int   `json:"class_ids,omitempty"`
	MinConfidence float64 `json:"min_confidence,omitempty"`
	MinHits       int     `json:"min_hits,omitempty"`
	ZoneID        string  `json:"zone_id,omitempty"`
	Direction     string  `json:"direction,omitempty"`
	TrackIDs      []int   `json:"track_ids,omitempty"`
}

// SnapshotSettings 快照设置
type SnapshotSettings struct {
	Enabled     bool `json:"enabled,omitempty"`
	Annotated   bool `json:"annotated,omitempty"`
	JPEGQuality int  `json:"jpeg_quality,omitempty"`
}

// CLIPSettings CLIP 设置
type CLIPSettings struct {
	Enabled   bool   `json:"enabled,omitempty"`
	NodeID    string `json:"node_id,omitempty"`
	Delivery  string `json:"delivery,omitempty"`
	TimeoutMs int    `json:"timeout_ms,omitempty"`
}

// VLMSettings VLM 设置
type VLMSettings struct {
	Enabled   bool   `json:"enabled,omitempty"`
	NodeID    string `json:"node_id,omitempty"`
	Prompt    string `json:"prompt,omitempty"`
	MaxTokens int    `json:"max_tokens,omitempty"`
	TimeoutMs int    `json:"timeout_ms,omitempty"`
}

// OutputConfig 输出配置
type OutputConfig struct {
	OutputID string         `json:"output_id,omitempty"`
	Type     string         `json:"type"`
	Enabled  bool           `json:"enabled,omitempty"`
	URI      string         `json:"uri,omitempty"`
	Video    *VideoSettings `json:"video,omitempty"`
}

// VideoSettings 视频设置
type VideoSettings struct {
	Codec      string `json:"codec,omitempty"`
	BitrateKbps int   `json:"bitrate_kbps,omitempty"`
	GOP         int    `json:"gop,omitempty"`
}

// TaskSnapshot 任务快照
type TaskSnapshot struct {
	TaskID           string      `json:"task_id"`
	TaskInstanceID   string      `json:"task_instance_id"`
	DesiredRevision  int         `json:"desired_revision"`
	ObservedRevision int         `json:"observed_revision"`
	ConfigDigest     string      `json:"config_digest,omitempty"`
	Generation       int         `json:"generation"`
	State            TaskState   `json:"state"`
	StateSince       string      `json:"state_since"`
	Effective        interface{} `json:"effective,omitempty"`
	Components       []string    `json:"components,omitempty"`
	LastError        *ErrorInfo  `json:"last_error,omitempty"`
	UpdatedAt        string      `json:"updated_at"`
}

// StartResult 启动结果
type StartResult struct {
	Accepted       bool           `json:"accepted"`
	OperationID    string         `json:"operation_id"`
	TaskID         string         `json:"task_id"`
	TaskInstanceID string         `json:"task_instance_id"`
	OperationState OperationState `json:"operation_state"`
}

// StopResult 停止结果
type StopResult struct {
	Accepted       bool           `json:"accepted"`
	OperationID    string         `json:"operation_id"`
	TaskID         string         `json:"task_id"`
	TaskInstanceID string         `json:"task_instance_id"`
	OperationState OperationState `json:"operation_state"`
}

// DeleteResult 删除结果
type DeleteResult struct {
	Accepted       bool           `json:"accepted"`
	OperationID    string         `json:"operation_id"`
	TaskID         string         `json:"task_id"`
	TaskInstanceID string         `json:"task_instance_id"`
	OperationState OperationState `json:"operation_state"`
}

// OperationResult 操作结果
type OperationResult struct {
	OperationID    string         `json:"operation_id"`
	Kind           string         `json:"kind"`
	State          OperationState `json:"state"`
	Progress       int            `json:"progress"`
	Stage          string         `json:"stage,omitempty"`
	CreatedAt      string         `json:"created_at"`
	StartedAt      string         `json:"started_at,omitempty"`
	FinishedAt     string         `json:"finished_at,omitempty"`
	TaskID         string         `json:"task_id"`
	TaskInstanceID string         `json:"task_instance_id"`
	Result         interface{}    `json:"result,omitempty"`
	Error          *ErrorInfo     `json:"error,omitempty"`
}

// SubscribeRequest 订阅请求
type SubscribeRequest struct {
	Type          string           `json:"type"`
	Protocol      string           `json:"protocol"`
	RequestID     string           `json:"request_id"`
	Filter        *SubscribeFilter `json:"filter,omitempty"`
	QueueCapacity int              `json:"queue_capacity,omitempty"`
}

// SubscribeFilter 订阅过滤器
type SubscribeFilter struct {
	TaskIDs    []string `json:"task_ids,omitempty"`
	EventTypes []string `json:"event_types,omitempty"`
}

// TaskGeneration task 实例生成标识 (协议 §3.3 校验字段)
// 用于事件去重: vision-taskd 重启/任务重建后, 旧实例事件需丢弃.
type TaskGeneration struct {
	InstanceID string `json:"instance_id"`
	Gen        int    `json:"gen"`
}

// SubscribedResponse 订阅成功响应
type SubscribedResponse struct {
	Type           string `json:"type"`
	Protocol       string `json:"protocol"`
	RequestID      string `json:"request_id"`
	SubscriptionID string `json:"subscription_id"`
	RuntimeEpoch   string `json:"runtime_epoch"`
}

// Event 事件
type Event struct {
	Type           string          `json:"type"`
	Protocol       string          `json:"protocol"`
	EventID        string          `json:"event_id"`
	RuntimeEpoch   string          `json:"runtime_epoch"`
	Sequence       int             `json:"sequence"`
	EventType      string          `json:"event_type"`
	TaskID         string          `json:"task_id"`
	TaskInstanceID string          `json:"task_instance_id"`
	Revision       int             `json:"revision"`
	Generation     int             `json:"generation"`
	WallTimeMs     int64           `json:"wall_time_ms"`
	Payload        json.RawMessage `json:"payload"`
}

// GetPayload 将 Payload 解析为指定类型
func (e *Event) GetPayload(v interface{}) error {
	if len(e.Payload) == 0 {
		return nil
	}
	return json.Unmarshal(e.Payload, v)
}

// Heartbeat 心跳
type Heartbeat struct {
	Type         string `json:"type"`
	Protocol     string `json:"protocol"`
	RuntimeEpoch string `json:"runtime_epoch"`
	ServerTime   string `json:"server_time"`
}

// DeliveryGap 事件缺口
type DeliveryGap struct {
	DroppedEvents int `json:"dropped_events"`
}

// TaskStateChangedPayload 状态变更事件负载
type TaskStateChangedPayload struct {
	PreviousState TaskState `json:"previous_state"`
	State         TaskState `json:"state"`
	StateSince    string    `json:"state_since"`
}

// AlarmEventPayload 告警事件负载
type AlarmEventPayload struct {
	AlarmID      string        `json:"alarm_id"`
	OccurredAtMs int64         `json:"occurred_at_ms"`
	Rule         AlarmRuleInfo `json:"rule"`
	Trigger      AlarmTrigger  `json:"trigger"`
	Frame        FrameInfo     `json:"frame"`
	Detections   []Detection   `json:"detections"`
	Evidence     EvidenceInfo  `json:"evidence"`
	CLIP         CLIPStatus    `json:"clip"`
	VLM          VLMStatus     `json:"vlm"`
}

// AlarmEnrichedPayload 富化告警事件负载
type AlarmEnrichedPayload struct {
	AlarmID      string         `json:"alarm_id"`
	OccurredAtMs int64          `json:"occurred_at_ms"`
	Rule         AlarmRuleInfo  `json:"rule"`
	Evidence     EvidenceInfo   `json:"evidence"`
	CLIP         CLIPEnriched   `json:"clip"`
	VLM          VLMEnriched    `json:"vlm"`
	Enrichment   EnrichmentInfo `json:"enrichment"`
}

// EmbeddingImagePayload CLIP Video 独立事件负载
//
// 协议 §3.1: vision-taskd 把 CLIP 异步队列的结果作为独立事件发布,
// 不只是在 alarm.enriched 内嵌入. alarm_id 是唯一关联键.
//
// 终态 status:
//   - completed | failed | unavailable | dropped | disabled
type EmbeddingImagePayload struct {
	AlarmID    string         `json:"alarm_id"`
	OccurredAtMs int64        `json:"occurred_at_ms,omitempty"`
	NodeID     string         `json:"node_id,omitempty"`
	ModelID    string         `json:"model_id,omitempty"`
	Version    string         `json:"version,omitempty"`
	Status     string         `json:"status"`
	Feature    *CLIPFeature   `json:"feature,omitempty"`
	Error      json.RawMessage `json:"error,omitempty"`
}

// VLMDescriptionPayload VLM 独立事件负载
//
// 协议 §3.1: vision-taskd 把 VLM 异步队列的结果作为独立事件发布,
// 不只是在 alarm.enriched 内嵌入. alarm_id 是唯一关联键.
//
// 终态 status:
//   - completed | failed | unavailable | dropped | disabled
type VLMDescriptionPayload struct {
	AlarmID      string         `json:"alarm_id"`
	OccurredAtMs int64          `json:"occurred_at_ms,omitempty"`
	NodeID       string         `json:"node_id,omitempty"`
	ModelID      string         `json:"model_id,omitempty"`
	Version      string         `json:"version,omitempty"`
	Status       string         `json:"status"`
	Description  string         `json:"description,omitempty"`
	Language     string         `json:"language,omitempty"`
	Metrics      *VLMMetrics    `json:"metrics,omitempty"`
	Error        json.RawMessage `json:"error,omitempty"`
}

// AlarmRuleInfo 告警规则信息
type AlarmRuleInfo struct {
	RuleID string `json:"rule_id"`
	Name   string `json:"name"`
	Level  string `json:"level"`
}

// FrameInfo 帧信息
type FrameInfo struct {
	StreamID int   `json:"stream_id"`
	FrameID  int64 `json:"frame_id"`
	PTS      int64 `json:"pts"`
	Width    int   `json:"width"`
	Height   int   `json:"height"`
}

// Detection 检测结果
type Detection struct {
	DetectionID    int         `json:"detection_id"`
	ClassID        int         `json:"class_id"`
	ClassName      string      `json:"class_name"`
	Confidence     float64     `json:"confidence"`
	BBoxNormalized *BBox       `json:"bbox_normalized,omitempty"`
	BBoxPixels     *BBoxPixels `json:"bbox_pixels,omitempty"`
	TrackID        int         `json:"track_id,omitempty"`
}

// BBox 归一化边界框
type BBox struct {
	X1 float64 `json:"x1"`
	Y1 float64 `json:"y1"`
	X2 float64 `json:"x2"`
	Y2 float64 `json:"y2"`
}

// BBoxPixels 像素边界框
type BBoxPixels struct {
	X      int `json:"x"`
	Y      int `json:"y"`
	Width  int `json:"width"`
	Height int `json:"height"`
}

// EvidenceInfo 证据信息
// v0.1.8: clean_snapshot=string, annotated_snapshot=string
// v0.1.9: 两个都改成了 object {ref, mime_type, sha256, ...}
// 使用 json.RawMessage 同时兼容两个版本
type EvidenceInfo struct {
	CleanSnapshot     json.RawMessage `json:"clean_snapshot"`
	AnnotatedSnapshot json.RawMessage `json:"annotated_snapshot"`
}

// SnapshotRef 把 snapshot 字段转成可用的引用字符串.
// v0.1.8 直接返回 string;
// v0.1.9 从 object 中提取 .ref (依次尝试 ref/url/path 三个常见字段名).
func (e EvidenceInfo) SnapshotRef(field json.RawMessage) string {
	s := string(field)
	if len(s) == 0 {
		return ""
	}
	// string 形式
	if s[0] == '"' {
		var out string
		_ = json.Unmarshal(field, &out)
		return out
	}
	// object 形式: 尝试 ref / url / path
	var obj map[string]interface{}
	if err := json.Unmarshal(field, &obj); err != nil {
		return s
	}
	for _, key := range []string{"ref", "url", "path", "uri"} {
		if v, ok := obj[key].(string); ok && v != "" {
			return v
		}
	}
	return s
}

// CLIPStatus CLIP 状态
type CLIPStatus struct {
	Requested bool   `json:"requested"`
	Status    string `json:"status"`
	ModelID   string `json:"model_id,omitempty"`
	Version   string `json:"version,omitempty"`
}

// VLMStatus VLM 状态
type VLMStatus struct {
	Requested bool   `json:"requested"`
	Status    string `json:"status"`
	ModelID   string `json:"model_id,omitempty"`
	Version   string `json:"version,omitempty"`
}

// CLIPEnriched CLIP 富化结果
//
// 兼容协议:
//   - v0.1.8: error 是 string
//   - v0.1.10: error 是 object {component, message, code?, retryable?}
//   用 json.RawMessage 避免反序列化失败, 通过 ErrorMessage() 辅助方法提取可读字符串.
type CLIPEnriched struct {
	Requested bool           `json:"requested"`
	Status    string         `json:"status"`
	Feature   *CLIPFeature   `json:"feature,omitempty"`
	Error     json.RawMessage `json:"error,omitempty"`
}

// ErrorMessage 提取错误描述, 兼容 string 和 object 两种格式.
//
// 返回示例:
//   "vlm_queue: bounded VLM queue replaced the oldest alarm"   (object 形式)
//   "model not loaded"                                        (string 形式)
//   ""                                                        (无错误)
func (c CLIPEnriched) ErrorMessage() string {
	return extractErrorMessage(c.Error)
}

// CLIPFeature CLIP 特征
type CLIPFeature struct {
	Dimension  int       `json:"dimension"`
	DType      string    `json:"dtype"`
	Normalized bool      `json:"normalized"`
	Encoding   string    `json:"encoding"`
	Values     []float32 `json:"values,omitempty"`
}

// VLMEnriched VLM 富化结果
//
// 兼容协议:
//   - v0.1.8: error 是 string
//   - v0.1.10: error 是 object {component, message, code?, retryable?}
//   用 json.RawMessage 避免反序列化失败, 通过 ErrorMessage() 辅助方法提取可读字符串.
type VLMEnriched struct {
	Requested   bool           `json:"requested"`
	Status      string         `json:"status"`
	Description string         `json:"description,omitempty"`
	Language    string         `json:"language,omitempty"`
	Metrics     *VLMMetrics    `json:"metrics,omitempty"`
	Error       json.RawMessage `json:"error,omitempty"`
}

// ErrorMessage 提取错误描述, 兼容 string 和 object 两种格式.
//   详见 CLIPEnriched.ErrorMessage 注释.
func (v VLMEnriched) ErrorMessage() string {
	return extractErrorMessage(v.Error)
}

// extractErrorMessage 解析 vision-taskd 富化事件中的 error 字段.
//
// 支持格式:
//   - "plain string"           → 原样返回
//   - {"component": "...", "message": "..."} → "component: message"
//   - {"message": "..."}       → "message"
//   - 其他任意 JSON            → JSON dump (单行)
//
// 输入为空 (nil/空字节) 时返回空字符串 (调用方应检查 v.Status 后再决定).
func extractErrorMessage(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	// 去掉首尾空白后判断类型
	s := string(raw)
	// trim 空格 (含换行)
	for len(s) > 0 && (s[0] == ' ' || s[0] == '\t' || s[0] == '\n' || s[0] == '\r') {
		s = s[1:]
	}
	for len(s) > 0 && (s[len(s)-1] == ' ' || s[len(s)-1] == '\t' || s[len(s)-1] == '\n' || s[len(s)-1] == '\r') {
		s = s[:len(s)-1]
	}
	if len(s) == 0 || s == "null" {
		return ""
	}

	// string 形式
	if s[0] == '"' {
		var out string
		if err := json.Unmarshal(raw, &out); err == nil {
			return out
		}
		return ""
	}

	// object 形式: 尝试提取 component + message
	if s[0] == '{' {
		var obj struct {
			Component string `json:"component"`
			Message   string `json:"message"`
			Code      string `json:"code"`
		}
		if err := json.Unmarshal(raw, &obj); err == nil {
			switch {
			case obj.Component != "" && obj.Message != "":
				return obj.Component + ": " + obj.Message
			case obj.Message != "":
				return obj.Message
			case obj.Component != "":
				return obj.Component
			case obj.Code != "":
				return obj.Code
			}
		}
		// fallback: 序列化整个对象
		return string(raw)
	}

	// 其它 (number/bool): 直接返回
	return string(raw)
}

// VLMMetrics VLM 指标
//
// 兼容协议:
//   - v0.1.8: 含 vision_ms / generation_ms / generated_tokens / tokens_per_second
//   - v0.1.10: 增加 image_tokens / prompt_ms / latency_ms / execution_backend
//   缺失字段在解析时保持零值, 不影响解析和后续处理.
type VLMMetrics struct {
	VisionMs        float64 `json:"vision_ms"`
	GenerationMs    float64 `json:"generation_ms"`
	GeneratedTokens int     `json:"generated_tokens"`
	TokensPerSecond float64 `json:"tokens_per_second"`

	// v0.1.10 新增字段 (omitempty 保证零值不会被序列化)
	ImageTokens     int    `json:"image_tokens,omitempty"`
	PromptMs        float64 `json:"prompt_ms,omitempty"`
	LatencyMs       float64 `json:"latency_ms,omitempty"`
	ExecutionBackend string `json:"execution_backend,omitempty"`
}

// EnrichmentInfo 富化信息
type EnrichmentInfo struct {
	Status        string `json:"status"`
	CompletedAtMs int64  `json:"completed_at_ms,omitempty"`
}

// InferenceDetectionsPayload 检测事件负载
type InferenceDetectionsPayload struct {
	Frame      FrameInfo   `json:"frame"`
	Model      ModelInfo   `json:"model"`
	Detections []Detection `json:"detections"`
	Tracks     []TrackInfo `json:"tracks,omitempty"`
}

// TrackInfo 跟踪信息
type TrackInfo struct {
	TrackID     int   `json:"track_id"`
	DetectionID int   `json:"detection_id"`
	Hits        int   `json:"hits"`
	Age         int   `json:"age"`
	FirstSeenMs int64 `json:"first_seen_ms"`
}

// EmbeddingTextParams 文本特征参数
type EmbeddingTextParams struct {
	Model          ModelRef `json:"model"`
	Text           string   `json:"text"`
	Normalize      bool     `json:"normalize,omitempty"`
	OutputEncoding string   `json:"output_encoding,omitempty"`
	TimeoutMs      int      `json:"timeout_ms,omitempty"`
}

// EmbeddingImageParams 图片特征参数
type EmbeddingImageParams struct {
	Model          ModelRef `json:"model"`
	ContentType    string   `json:"content_type"`
	PayloadLength  int      `json:"payload_length"`
	SHA256         string   `json:"sha256"`
	Normalize      bool     `json:"normalize,omitempty"`
	OutputEncoding string   `json:"output_encoding,omitempty"`
	TimeoutMs      int      `json:"timeout_ms,omitempty"`
}

// GenerationImageParams 图片生成参数
type GenerationImageParams struct {
	Model         ModelRef `json:"model"`
	ContentType   string   `json:"content_type"`
	PayloadLength int      `json:"payload_length"`
	SHA256        string   `json:"sha256"`
	Prompt        string   `json:"prompt"`
	Language      string   `json:"language,omitempty"`
	MaxTokens     int      `json:"max_tokens,omitempty"`
	TimeoutMs     int      `json:"timeout_ms,omitempty"`
}

// GenerationTextParams 文本生成参数
type GenerationTextParams struct {
	Model     ModelRef `json:"model"`
	Prompt    string   `json:"prompt"`
	MaxTokens int      `json:"max_tokens,omitempty"`
	TimeoutMs int      `json:"timeout_ms,omitempty"`
}

// EmbeddingTextResult 文本特征结果
type EmbeddingTextResult struct {
	BlobID           string `json:"blob_id"`
	Dimension        int    `json:"dimension"`
	DType            string `json:"dtype"`
	Normalized       bool   `json:"normalized"`
	Encoding         string `json:"encoding"`
	ExecutionBackend string `json:"execution_backend"`
}

// EmbeddingOutputMetadata 特征输出元数据
type EmbeddingOutputMetadata struct {
	Kind             string `json:"kind"`
	RequestID        string `json:"request_id"`
	BlobID           string `json:"blob_id"`
	PayloadLength    int    `json:"payload_length"`
	Dimension        int    `json:"dimension"`
	DType            string `json:"dtype"`
	Endianness       string `json:"endianness"`
	Normalized       bool   `json:"normalized"`
	ExecutionBackend string `json:"execution_backend"`
	SHA256           string `json:"sha256"`
}

// GenerationImageResult 图片生成结果
type GenerationImageResult struct {
	Description      string  `json:"description"`
	Language         string  `json:"language"`
	PromptTokens     int     `json:"prompt_tokens,omitempty"`
	ImageTokens      int     `json:"image_tokens,omitempty"`
	GeneratedTokens  int     `json:"generated_tokens"`
	VisionMs         float64 `json:"vision_ms"`
	PromptMs         float64 `json:"prompt_ms,omitempty"`
	GenerationMs     float64 `json:"generation_ms"`
	TokensPerSecond  float64 `json:"tokens_per_second"`
	LatencyMs        float64 `json:"latency_ms"`
	ExecutionBackend string  `json:"execution_backend"`
}

// GenerationTextResult 文本生成结果
type GenerationTextResult struct {
	Text             string  `json:"text"`
	GeneratedTokens  int     `json:"generated_tokens"`
	PromptTokens     int     `json:"prompt_tokens,omitempty"`
	VisionMs         float64 `json:"vision_ms,omitempty"`
	GenerationMs     float64 `json:"generation_ms,omitempty"`
	TokensPerSecond  float64 `json:"tokens_per_second,omitempty"`
	LatencyMs        float64 `json:"latency_ms,omitempty"`
	ExecutionBackend string  `json:"execution_backend"`
}

// TaskHealthPayload 任务健康状态事件负载 (event_type: task.health)
type TaskHealthPayload struct {
	TaskID     string  `json:"task_id"`
	State      string  `json:"state"`
	CPUPercent float64 `json:"cpu_percent"`
	MemoryMB   float64 `json:"memory_mb"`
	GPUUtil    float64 `json:"gpu_util,omitempty"`
	FPS        float64 `json:"fps"`
	DropRate   float64 `json:"drop_rate"`
}

// OutputStateChangedPayload 输出状态变更事件负载 (event_type: output.state_changed)
type OutputStateChangedPayload struct {
	TaskID   string `json:"task_id"`
	OutputID string `json:"output_id"`
	State    string `json:"state"` // Available / Unavailable
	URL      string `json:"url,omitempty"`
	Reason   string `json:"reason,omitempty"`
}
