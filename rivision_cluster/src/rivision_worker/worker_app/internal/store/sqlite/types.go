/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    types.go
 * @Package   :    sqlite
 * @Brief     :    SQLite 数据模型定义
 * @Component :    Persistence
 *
 * @Data Models:
 *   - Detection  : 检测记录 (含 TTL 支持)
 *   - Stream    : 流配置
 *   - Alert     : 告警记录
 *   - Rule      : 告警规则 (Worker 缓存)
 *   - SearchQuery : 搜索查询参数
 *   - SearchResult : 搜索结果
 *   - AlertQuery  : 告警查询参数
 *
 * @TTL Support:
 *   - expires_at: Unix timestamp，过期自动清理
 *   - 默认 30 天保留期
 *
 * @See Also:
 *   - Store: internal/store/sqlite/store.go
 *------------------------------------------------------------------------------
 */

package sqlite

import "time"

// Detection 检测记录
type Detection struct {
	ID           string  `json:"id"`
	CameraID     string  `json:"camera_id"`
	StreamID     string  `json:"stream_id"`
	Timestamp    int64   `json:"timestamp"`
	ClassID      int     `json:"class_id"`
	ClassName    string  `json:"class_name"`
	ClassZhName  string  `json:"class_zh_name"`
	Confidence   float64 `json:"confidence"`
	BBoxX1       float64 `json:"bbox_x1"`
	BBoxY1       float64 `json:"bbox_y1"`
	BBoxX2       float64 `json:"bbox_x2"`
	BBoxY2       float64 `json:"bbox_y2"`
	Description  string  `json:"description"`
	ThumbnailURL string  `json:"thumbnail_url"`
	// P0 Fix (2026-09-02, bug #video-preview-null):
	//   video_clip_url 在 SQLite 中可为 NULL (从未被写入),
	//   用 string 会导致 sql.ErrNoRows Scan 报错:
	//   "converting NULL to string is unsupported".
	//   改为 *string 后 NULL → nil, Scan 成功.
	VideoClipURL *string   `json:"video_clip_url"`
	CreatedAt    time.Time `json:"created_at"`
	ExpiresAt    int64     `json:"expires_at"`
	// TrackID 是轨迹 ID (契约 §9.5.1 后果 2).
	//
	// ★ 为什么必须在 Detection 上暴露:
	//	它是 Episode 归并的**主键线索** ——
	//	没有它, Hub 只能按"时间邻近"猜哪些 detection 属于同一事件,
	//	而时间邻近在多人场景下会把不同的人混在一起.
	//
	// ★ 为什么必须是 **string**:
	//	detections.track_id 的 DDL 是 `TEXT DEFAULT ''`
	//	(见 ensureTrackIDColumn) —— 端侧跟踪器分配的轨迹 ID 是字符串形态.
	//	若扫成 int64, 空串会触发 "invalid syntax" 转换错误,
	//	非数字轨迹也会失败 ⇒ 必须与 DDL 类型一致.
	//
	// ★ 空串的语义:
	//	"这条 detection 没有关联到任何轨迹" (单帧检测, 或跟踪中断).
	//	Hub 在归并时必须把它当作**独立事件**, 不能与任何轨迹合并.
	TrackID string `json:"track_id"`
}

// Stream 流记录
//
// 架构说明:
//   - ID = stream_id = task_id（Hub dispatch 时由 Hub 指定，通常取 camera_id）
//   - TaskID/TaskInstanceID/Revision = vision-taskd 中的任务标识，用于调用 task.start/stop/delete
//     这三个字段必须持久化，否则 worker 重启后无法操作已存在的 vision-taskd task。
//   - TaskID 为空表示该 stream 从未在 vision-taskd 创建过（create/start 失败后的残留记录），
//     此时 DeleteStream 应走本地清理路径，不调 vision-taskd。
//
// P0-1 (2026-08-31): 新增 Generation/ConfigDigest 字段。
// 背景: 同 camera 在 Hub 端被 UpdateCamera 修改了 AIConfigs 后, worker 只知道 RTSPUrl/Protocol,
//
//	但 vision-taskd task 是由 (RTSPUrl, AIConfigs, SampleFPS...) 共同决定的.
//	同样的 RTSPUrl 可能在 worker 视角是同一个 stream, 但 vision-taskd 视角是不同的 task.
//	没有 generation/digest 字段, worker 无法识别 "配置变了, 需要重启 vision-taskd task".
//
// 字段语义:
//   - Generation: 单调递增, 每次 Hub UpdateCamera 触发的 delete→create 循环完成后 +1.
//     用于 HandleReceive 快速判断 "Hub 是否要求我重建 task".
//   - ConfigDigest: SHA256(RTSPUrl + Protocol + SampleFPS + AIConfig 序列化). 用于精确比较.
//     worker 比对传入 ConfigDigest 与上次持久化的 ConfigDigest, 不同则触发重建.
//
// 两者关系: Generation 是乐观锁版本号, ConfigDigest 是实际差异检测. 通常先比 digest 再 +generation.
type Stream struct {
	ID             string `json:"id"`               // = stream_id = task_id
	TaskID         string `json:"task_id"`          // vision-taskd task_id（通常同 ID）
	TaskInstanceID string `json:"task_instance_id"` // vision-taskd task_instance_id
	Revision       int    `json:"revision"`         // vision-taskd desired_revision
	CameraID       string `json:"camera_id"`
	RTSPUrl        string `json:"rtsp_url"`
	Status         string `json:"status"`
	// OutputPort: vision-taskd RTSP 输出端口。0 表示未分配。
	// BUG-P3 修复: 持久化此字段，worker 重启后可恢复端口池状态。
	OutputPort int `json:"output_port"`
	// P0-1: Generation 配置变更世代号, 每次 Hub 触发的 delete→create 完成 +1。
	// worker 重启后可用于恢复 in-flight 重建意图。
	Generation int `json:"generation"`
	// P0-1: ConfigDigest SHA256 摘要, 用于识别 "Hub 推过来的配置和上次持久化的配置是否一致"。
	// 不一致 → 触发 delete→create 重建 vision-taskd task, 然后 +1 generation。
	ConfigDigest string `json:"config_digest"`
	// P0-FIX (vision-taskd reinstall recovery, 2026-09-11):
	//   vision-taskd task.create 的完整 payload 序列化 JSON.
	//   仅持久化, 不暴露给 API. 当 vt_task_spec != "" 时,
	//   worker 可在 vision-taskd 整体擦除后用此 payload 自动重建 task.
	//   旧记录该字段为空字符串, 走 Hub cameras.config fallback 路径.
	VTTaskSpec string `json:"vt_task_spec"`
	// CameraLocation 是摄像头的位置语义 (如 "东门"/"收银台"/"3 号车间").
	//
	// ★ 2026-11-03 (bug #episode-zone-always-empty):
	//   Worker 无摄像头元数据表 ⇒ 位置由 Hub 在建流时下发, 落库于此.
	//   Episode 生成时按 camera_id 查它来填充 zone.
	CameraLocation string `json:"camera_location"`
	// ★ 2026-11-04 (bug #episode-zone-always-empty 的上游根因修复):
	//
	//	结构化空间上下文.
	//
	//	★ 为什么需要:
	//	  CameraLocation 是自由文本, 无法表达层级/归属/父子关系.
	//	  实测线上 zone 值分裂成 "东门"(589) 与 "东门A区"(1668) 两种,
	//	  用户问 "东门" 只能靠 LIKE 碰运气.
	//
	//	★ 为什么用 ID 而不是名字:
	//	  区域改名时 ID 不变 ⇒ 历史 Episode 引用的区域不会悬空.
	CameraZoneID string `json:"camera_zone_id"`
	// CameraZoneName 是区域规范名 ("东门"/"东门A区").
	//
	//	★ 为什么 ID 与名字都要:
	//	  ID 用于精确过滤 (索引友好), 名字用于展示与语义匹配.
	CameraZoneName string `json:"camera_zone_name"`
	// CameraSiteID 是所属站点 ID.
	CameraSiteID string `json:"camera_site_id"`
	// CameraSiteName 是所属站点名.
	CameraSiteName string `json:"camera_site_name"`
	// CameraZonePath 是层级路径 ("园区A/1 号厂房/东门").
	//
	//	★ 为什么需要可读路径:
	//	  Episode 摘要要让 LLM 理解嵌套地点.
	CameraZonePath string `json:"camera_zone_path"`
	CreatedAt      time.Time `json:"created_at"`
	UpdatedAt      time.Time `json:"updated_at"`
}

// Alert 告警记录
type Alert struct {
	ID           string    `json:"id"`
	RuleID       string    `json:"rule_id"`
	CameraID     string    `json:"camera_id"`
	Level        string    `json:"level"`
	Title        string    `json:"title"`
	Message      string    `json:"message"`
	ThumbnailURL string    `json:"thumbnail_url"`
	Acknowledged bool      `json:"acknowledged"`
	Resolved     bool      `json:"resolved"`
	CreatedAt    time.Time `json:"created_at"`
}

// Rule 规则记录
type Rule struct {
	ID          string   `json:"id"`
	Name        string   `json:"name"`
	Enabled     bool     `json:"enabled"`
	Condition   string   `json:"condition"`
	DedupWindow int      `json:"dedup_window"`
	Priority    int      `json:"priority"`
	CameraIDs   []string `json:"camera_ids"`
}

// AlertQuery 告警查询
type AlertQuery struct {
	IncludeAcknowledged bool
	IncludeResolved     bool
	CameraIDs           []string
	Limit               int
}
