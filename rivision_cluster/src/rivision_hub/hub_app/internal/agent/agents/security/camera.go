/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    camera.go
 * @Brief     :    manage_camera Agent - manages cameras with various actions.
 *                  Supports actions: list, status, live, playback, snapshot.
 *                  Wraps camera handlers for camera management.
 * @History   :
 *    2026-10-10 Initial: Week 4 Agent (spec.md §17.1)
 *------------------------------------------------------------------------------
 */

package security

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"time"

	"github.com/rivision/rivision_hub/hub_app/internal/agent"
	"github.com/rivision/rivision_hub/hub_app/internal/agent/agentcommon"
	"github.com/rivision/rivision_hub/hub_app/internal/storage"
	"github.com/rivision/rivision_hub/hub_app/pkg/worker"
)

// CameraAgent implements the manage_camera Agent.
type CameraAgent struct {
	cameraDAO *storage.CameraDAO
	registry  *worker.Registry
	logger    *slog.Logger
}

// NewCameraAgent creates a new CameraAgent.
func NewCameraAgent(cameraDAO *storage.CameraDAO, registry *worker.Registry) *CameraAgent {
	return &CameraAgent{
		cameraDAO: cameraDAO,
		registry:  registry,
		logger:    slog.Default(),
	}
}

// Name returns the Agent name.
func (a *CameraAgent) Name() string {
	return "manage_camera"
}

// Description returns the Agent description for LLM decision-making.
func (a *CameraAgent) Description() string {
	return `管理摄像头: 查询状态、查看实时流、回放录像、调整配置.
    当用户问"摄像头在线吗"、"调取实时画面"、"看 3 号摄像头"时使用.`
}

// Parameters returns the JSON Schema for agent parameters.
func (a *CameraAgent) Parameters() json.RawMessage {
	return json.RawMessage(`{
        "type": "object",
        "properties": {
            "action": {
                "type": "string",
                "enum": ["list", "status", "live", "playback", "snapshot"],
                "description": "操作类型: list=列出摄像头, status=查看状态, live=实时画面, playback=回放录像, snapshot=抓图"
            },
            "camera_id": {
                "type": "string",
                "description": "摄像头 ID (status/live/playback/snapshot 时必填)"
            },
            "time_range": {
                "type": "object",
                "properties": {
                    "start": {"type": "integer"},
                    "end": {"type": "integer"}
                }
            }
        },
        "required": ["action"]
    }`)
}

// cameraValidActions P0 FIX (2026-11-05): 用于 agentcommon.EmitUnknownActionError
//
//	与 schema enum 保持一致.
var cameraValidActions = []string{
	"list", "status", "live", "playback", "snapshot",
}

// Run executes the camera management agent.
func (a *CameraAgent) Run(ctx context.Context, args map[string]any,
	session *agent.Session) (<-chan *agent.AgentEvent, error) {
	events := make(chan *agent.AgentEvent, 50)

	go func() {
		defer close(events)

		// Extract arguments
		action := agentcommon.GetString(args, "action", "list")
		cameraID := agentcommon.GetString(args, "camera_id", "")

		// Get time range
		timeStart, timeEnd := agentcommon.ParseTimeRange(args)

		// Agent start event
		events <- agent.NewAgentStart(a.Name(), args)

		// ★ P0 FIX (2026-11-05, bug #llm-hallucinated-camera-id):
		//
		//	现象 (浏览器实测): 用户输入 "@摄像头管理 执行", LLM 生成的
		//	args = {action: "status", camera_id: "1"} —— camera_id 是**幻觉**的
		//	(真实 id 形如 "cam-4534f6a361d1cba9"), 于是 agent 报
		//	`camera not found: 1`, 用户完全不知道发生了什么.
		//
		//	为什么不能简单报错:
		//	  - "执行" 这种**无语义**的 query 让 LLM 自由发挥, 幻觉 id 是必然结果;
		//	  - 用户 @摄像头管理 的真实意图是"给我看摄像头", 而不是"看 id=1 的摄像头";
		//	  - 报"找不到"把一个可自动纠正的小问题变成用户的死胡同.
		//
		//	⇒ 修法: 需要 camera_id 的动作 (status/live/playback/snapshot),
		//	  若 camera_id **缺失或不存在**, 一律**回退到列出摄像头** (handleList).
		//	  这既保证"永远给得出结果", 又不会对错误对象执行操作
		//	  (所有回退动作都是只读的).
		if action != "list" {
			resolved, ok := a.resolveCameraID(cameraID)
			if !ok {
				// camera_id 缺失或无效 ⇒ 回退到 list (只读, 安全).
				a.handleList(ctx, events)
				return
			}
			cameraID = resolved
		}

		// Dispatch based on action
		switch action {
		case "list":
			a.handleList(ctx, events)
		case "status":
			a.handleStatus(ctx, events, cameraID)
		case "live":
			a.handleLive(ctx, events, cameraID)
		case "playback":
			a.handlePlayback(ctx, events, cameraID, timeStart, timeEnd)
		case "snapshot":
			a.handleSnapshot(ctx, events, cameraID)
		default:
			// ★ P0 FIX (2026-11-05, bug #empty-action-unknown-action):
			//   历史用裸 `unknown action: %s`, 当 action 为空时报的是
			//   `unknown action: ` —— 动作名为空, 用户完全看不懂发生了什么.
			//   改用项目统一的 EmitUnknownActionError: 自动给拼写纠错建议,
			//   无建议时列出全部合法 action.
			agentcommon.EmitUnknownActionError(events, a.Name(), action, cameraValidActions)
		}

		// Agent end
		events <- agent.NewAgentEnd(a.Name())
	}()

	return events, nil
}

// resolveCameraID 校验并解析 camera_id.
//
// 返回 (id, ok):
//   - ok=true  ⇒ id 是一个**真实存在**的摄像头 id, 可安全用于后续操作.
//   - ok=false ⇒ id 缺失, 或不存在 (LLM 幻觉) ⇒ 调用方应回退到 list.
//
// ★ 为什么需要这一层 (bug #llm-hallucinated-camera-id, 2026-11-05 浏览器实测):
//
//	LLM 对"执行"这类无语义 query 会自由发挥, 生成 camera_id="1" 这类**幻觉值**.
//	若直接传给 DAO, 得到的是 `camera not found: 1` —— 用户完全看不懂.
//
//	★ 为什么"不存在"必须在这里判定, 而不是交给各 handler:
//	  - 各 handler 的错误文案不一致 (status 说 "camera not found: 1",
//	    live/snapshot 只说 "camera not found"), 都不告诉用户"有哪些摄像头可选";
//	  - 统一在这里判定 ⇒ 所有需要 camera_id 的动作有一致的回退行为.
//
//	★ 为什么 id 有效时**不**回退:
//	  - 用户明确指定了某个摄像头 (前端 @摄像头 或 sidebar 选中) ⇒ 必须尊重.
//	  - 有效 id 一律直通, 绝不擅自改成别的对象.
func (a *CameraAgent) resolveCameraID(cameraID string) (string, bool) {
	if cameraID == "" {
		return "", false
	}
	if a.cameraDAO == nil {
		// 无 DAO ⇒ 既无法校验 id, 下游 handler 也会 panic (nil 解引用).
		// ⇒ 判为无效 ⇒ 调用方回退到 handleList, 由它给出可读的
		// "camera DAO not available" 错误 (handleList 有 nil 检查).
		return "", false
	}
	camera, err := a.cameraDAO.Get(cameraID)
	if err != nil || camera == nil {
		return "", false
	}
	return cameraID, true
}

// handleList lists all cameras.
func (a *CameraAgent) handleList(ctx context.Context, events chan<- *agent.AgentEvent) {
	events <- agent.NewProgressEvent(a.Name(), 20, "正在获取摄像头列表...")

	// Check if DAO is available
	if a.cameraDAO == nil {
		events <- agent.NewAgentError(a.Name(), fmt.Errorf("camera DAO not available"))
		return
	}

	// List cameras
	cameras, _, err := a.cameraDAO.List("", "", "", 100, 0)
	if err != nil {
		a.logger.Error("failed to list cameras", "error", err)
		events <- agent.NewAgentError(a.Name(), err)
		return
	}

	events <- agent.NewProgressEvent(a.Name(), 50, "处理摄像头数据...")

	// Build camera list with status
	cameraList := a.buildCameraList(cameras)

	// Send data event
	events <- agent.NewDataEvent(a.Name(), "camera_list", map[string]any{
		"cameras": cameraList,
		"total":   len(cameraList),
	})

	// Send text summary
	text := a.formatCameraSummary(cameraList)
	events <- agent.NewTextDelta(a.Name(), text)

	events <- agent.NewProgressEvent(a.Name(), 100, "完成")
}

// handleStatus shows camera status.
func (a *CameraAgent) handleStatus(ctx context.Context, events chan<- *agent.AgentEvent,
	cameraID string) {

	// ★ P0 FIX (2026-11-05): 防御性 nil 检查.
	//   历史上只有 handleList 有此检查, 其余 handler 直接 a.cameraDAO.Get()
	//   ⇒ DAO 未配置时 nil 解引用 panic.
	if a.cameraDAO == nil {
		events <- agent.NewAgentError(a.Name(), fmt.Errorf("camera DAO not available"))
		return
	}

	if cameraID == "" {
		events <- agent.NewAgentError(a.Name(), fmt.Errorf("camera_id is required for status"))
		return
	}

	events <- agent.NewProgressEvent(a.Name(), 20, "正在获取摄像头状态...")

	// Get camera
	camera, err := a.cameraDAO.Get(cameraID)
	if err != nil {
		events <- agent.NewAgentError(a.Name(), err)
		return
	}

	if camera == nil {
		events <- agent.NewAgentError(a.Name(), fmt.Errorf("camera not found: %s", cameraID))
		return
	}

	// Determine status based on worker assignment
	status := "offline"
	if camera.NodeID != "" {
		// Check if worker is healthy
		workers := a.registry.ListHealthyWorkers()
		for _, w := range workers {
			if w.ID == camera.NodeID {
				status = "online"
				break
			}
		}
	}

	// Build status data
	statusData := map[string]any{
		"camera_id":  camera.ID,
		"name":       camera.Name,
		"url":        camera.URL,
		"protocol":   camera.Protocol,
		"node_id":    camera.NodeID,
		"status":     status,
		"location":   camera.Location,
		"created_at": agentcommon.FormatTimestamp(camera.CreatedAt),
	}

	events <- agent.NewDataEvent(a.Name(), "camera_status", statusData)

	// Send text
	icon := "🟢"
	if status == "offline" {
		icon = "🔴"
	}
	text := fmt.Sprintf("%s 摄像头状态\n\n", icon)
	text += fmt.Sprintf("名称: %s\n", camera.Name)
	text += fmt.Sprintf("状态: %s\n", status)
	text += fmt.Sprintf("节点: %s\n", camera.NodeID)
	text += fmt.Sprintf("位置: %s\n", camera.Location)

	events <- agent.NewTextDelta(a.Name(), text)
	events <- agent.NewProgressEvent(a.Name(), 100, "完成")
}

// handleLive shows live stream URL.
func (a *CameraAgent) handleLive(ctx context.Context, events chan<- *agent.AgentEvent,
	cameraID string) {

	// ★ P0 FIX (2026-11-05): 防御性 nil 检查 (同 handleStatus).
	if a.cameraDAO == nil {
		events <- agent.NewAgentError(a.Name(), fmt.Errorf("camera DAO not available"))
		return
	}

	if cameraID == "" {
		events <- agent.NewAgentError(a.Name(), fmt.Errorf("camera_id is required for live"))
		return
	}

	events <- agent.NewProgressEvent(a.Name(), 30, "正在获取实时流...")

	// Get camera
	camera, err := a.cameraDAO.Get(cameraID)
	if err != nil || camera == nil {
		events <- agent.NewAgentError(a.Name(), fmt.Errorf("camera not found"))
		return
	}

	// Build live stream data
	liveData := map[string]any{
		"camera_id":    camera.ID,
		"name":         camera.Name,
		"stream_url":   fmt.Sprintf("/api/v1/cameras/%s/stream", camera.ID),
		"snapshot_url": fmt.Sprintf("/api/v1/cameras/%s/snapshot", camera.ID),
		"hls_url":      fmt.Sprintf("/api/v1/cameras/%s/hls.m3u8", camera.ID),
	}

	events <- agent.NewDataEvent(a.Name(), "live_stream", liveData)

	// Send text
	text := "📹 实时画面\n\n"
	text += fmt.Sprintf("摄像头: %s\n", camera.Name)
	text += "直播流: 点击播放\n"

	events <- agent.NewTextDelta(a.Name(), text)

	// Send action for live view
	events <- agent.NewActionEvent(a.Name(), "查看实时画面", "open_live_stream", map[string]any{
		"camera_id":  cameraID,
		"stream_url": liveData["stream_url"],
	})

	events <- agent.NewProgressEvent(a.Name(), 100, "完成")
}

// handlePlayback handles video playback request.
func (a *CameraAgent) handlePlayback(ctx context.Context, events chan<- *agent.AgentEvent,
	cameraID string, timeStart, timeEnd int64) {

	// ★ P0 FIX (2026-11-05): 防御性 nil 检查 (同 handleStatus).
	if a.cameraDAO == nil {
		events <- agent.NewAgentError(a.Name(), fmt.Errorf("camera DAO not available"))
		return
	}

	if cameraID == "" {
		events <- agent.NewAgentError(a.Name(), fmt.Errorf("camera_id is required for playback"))
		return
	}

	events <- agent.NewProgressEvent(a.Name(), 20, "正在获取录像...")

	// Default time range: last hour
	now := time.Now().Unix()
	if timeStart == 0 {
		timeStart = now - 3600
	}
	if timeEnd == 0 {
		timeEnd = now
	}

	// Get camera
	camera, err := a.cameraDAO.Get(cameraID)
	if err != nil || camera == nil {
		events <- agent.NewAgentError(a.Name(), fmt.Errorf("camera not found"))
		return
	}

	events <- agent.NewProgressEvent(a.Name(), 50, "构建回放链接...")

	// Build playback data
	playbackData := map[string]any{
		"camera_id":    camera.ID,
		"name":         camera.Name,
		"start_time":   timeStart,
		"end_time":     timeEnd,
		"time_range":   fmt.Sprintf("%s 至 %s", agentcommon.FormatTimestamp(timeStart), agentcommon.FormatTimestamp(timeEnd)),
		"playback_url": fmt.Sprintf("/api/v1/cameras/%s/playback?start=%d&end=%d", camera.ID, timeStart, timeEnd),
		"segments":     []map[string]any{}, // Would be populated from storage
	}

	events <- agent.NewDataEvent(a.Name(), "video_playback", playbackData)

	// Send text
	text := fmt.Sprintf("📼 录像回放\n\n")
	text += fmt.Sprintf("摄像头: %s\n", camera.Name)
	text += fmt.Sprintf("时间范围: %s\n", playbackData["time_range"])
	text += fmt.Sprintf("录像片段: 点击查看")

	events <- agent.NewTextDelta(a.Name(), text)

	// Send action for playback
	events <- agent.NewActionEvent(a.Name(), "播放录像", "open_playback", map[string]any{
		"camera_id":    cameraID,
		"playback_url": playbackData["playback_url"],
		"start":        timeStart,
		"end":          timeEnd,
	})

	events <- agent.NewProgressEvent(a.Name(), 100, "完成")
}

// handleSnapshot takes a snapshot from camera.
func (a *CameraAgent) handleSnapshot(ctx context.Context, events chan<- *agent.AgentEvent,
	cameraID string) {

	// ★ P0 FIX (2026-11-05): 防御性 nil 检查 (同 handleStatus).
	if a.cameraDAO == nil {
		events <- agent.NewAgentError(a.Name(), fmt.Errorf("camera DAO not available"))
		return
	}

	if cameraID == "" {
		events <- agent.NewAgentError(a.Name(), fmt.Errorf("camera_id is required for snapshot"))
		return
	}

	events <- agent.NewProgressEvent(a.Name(), 30, "正在抓图...")

	// Get camera
	camera, err := a.cameraDAO.Get(cameraID)
	if err != nil || camera == nil {
		events <- agent.NewAgentError(a.Name(), fmt.Errorf("camera not found"))
		return
	}

	// Build snapshot data
	snapshotData := map[string]any{
		"camera_id":    camera.ID,
		"name":         camera.Name,
		"snapshot_url": fmt.Sprintf("/api/v1/cameras/%s/snapshot", camera.ID),
		"captured_at":  time.Now().Format("2006-01-02 15:04:05"),
	}

	events <- agent.NewDataEvent(a.Name(), "snapshot", snapshotData)

	// Send text
	text := fmt.Sprintf("📷 抓图完成\n\n")
	text += fmt.Sprintf("摄像头: %s\n", camera.Name)
	text += fmt.Sprintf("抓图时间: %s", snapshotData["captured_at"])

	events <- agent.NewTextDelta(a.Name(), text)

	// Send action for view snapshot
	events <- agent.NewActionEvent(a.Name(), "查看图片", "view_snapshot", map[string]any{
		"camera_id":    cameraID,
		"snapshot_url": snapshotData["snapshot_url"],
	})

	events <- agent.NewProgressEvent(a.Name(), 100, "完成")
}

// buildCameraList builds a list of camera data.
func (a *CameraAgent) buildCameraList(cameras []*storage.Camera) []map[string]any {
	// Get healthy workers for status check
	workers := a.registry.ListHealthyWorkers()
	healthyNodes := make(map[string]bool)
	for _, w := range workers {
		healthyNodes[w.ID] = true
	}

	list := make([]map[string]any, 0, len(cameras))
	for _, cam := range cameras {
		status := "offline"
		if cam.NodeID != "" && healthyNodes[cam.NodeID] {
			status = "online"
		}

		item := map[string]any{
			"id":       cam.ID,
			"name":     cam.Name,
			"url":      cam.URL,
			"protocol": cam.Protocol,
			"node_id":  cam.NodeID,
			"status":   status,
			"location": cam.Location,
		}
		list = append(list, item)
	}
	return list
}

// formatCameraSummary formats camera summary text.
func (a *CameraAgent) formatCameraSummary(cameras []map[string]any) string {
	if len(cameras) == 0 {
		return "📭 暂无摄像头"
	}

	// Count by status
	online := 0
	offline := 0
	for _, cam := range cameras {
		status, _ := cam["status"].(string)
		if status == "online" {
			online++
		} else {
			offline++
		}
	}

	text := fmt.Sprintf("📹 摄像头概览 (共 %d 个)\n\n", len(cameras))
	text += fmt.Sprintf("🟢 在线: %d\n", online)
	text += fmt.Sprintf("🔴 离线: %d\n", offline)

	return text
}
