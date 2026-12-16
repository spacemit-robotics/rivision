/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    video_edit.go
 * @Brief     :    video_edit Agent - intelligent video editing.
 *                  Part of Week 19-20 ToC Media scenario (spec.md §17.3).
 *                  Supports video clipping, merging, subtitles, music, highlights extraction.
 * @History   :
 *    2026-10-12 Initial: Phase 3 ToC Media Agent
 *------------------------------------------------------------------------------
 */

package media

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/rivision/rivision_hub/hub_app/internal/agent"
	"github.com/rivision/rivision_hub/hub_app/internal/agent/agentcommon"
	"github.com/rivision/rivision_hub/hub_app/internal/search"
)

// VideoRenderer is the seam for a real video-processing backend.
//
// ★ S9 (2026-10-28): 引入此接口是为了给出**诚实的单点真相**.
// 目前没有任何实现被注入 (a.renderer == nil), 因此 VideoEditAgent 会
// 明确拒绝所有剪辑请求, 而不是伪造"完成".
//
// 未来接入 ffmpeg / 渲染服务时:
//  1. 在 media 包内实现 VideoRenderer;
//  2. 在 main.go 中 NewVideoEditAgent(searchEngine, renderer);
//  3. handler 改为调用 renderer 后返回**真实**产物 URL.
//
// 这三步之外无需改动其他代码 —— 这是"能力可插拔"的落点.
type VideoRenderer interface {
	// Probe returns real metadata (duration/resolution/fps) or an error.
	Probe(ctx context.Context, sourceID string) (*VideoMeta, error)
}

// VideoMeta is real probed metadata (never fabricated).
type VideoMeta struct {
	DurationSeconds float64
	Resolution      string
	FPS             float64
	Format          string
}

// VideoEditAgent implements the video_edit Agent.
type VideoEditAgent struct {
	agentcommon.BaseAgent
	searchEngine *search.Engine
	renderer     VideoRenderer // nil ⇒ 无真实后端, 拒绝执行
	logger       *slog.Logger
}

// videoEditValidActions P0 FIX (2026-11-05): 用于 agentcommon.EmitUnknownActionError
//
//	与 schema enum 保持一致.
var videoEditValidActions = []string{
	"clip", "highlights", "merge", "subtitles", "music", "compile",
}

// NewVideoEditAgent creates a new VideoEditAgent.
//
// renderer 为 nil 是当前**唯一**正确取值: 代码库中尚无真实视频后端.
// nil 会让 Agent 诚实地拒绝, 而不是伪造"剪辑完成".

func NewVideoEditAgent(searchEngine *search.Engine, renderer VideoRenderer) *VideoEditAgent {
	return &VideoEditAgent{
		BaseAgent:    *agentcommon.NewBaseAgent(),
		searchEngine: searchEngine,
		renderer:     renderer,
		logger:       slog.Default(),
	}
}

// Name returns the Agent name.
func (a *VideoEditAgent) Name() string {
	return "video_edit"
}

// Description returns the Agent description for LLM decision-making.
func (a *VideoEditAgent) Description() string {
	return `视频编辑: 智能剪辑、合成，配乐、字幕、精华片段提取.
    当用户问"生成 10 秒精华"、"做个相册"、"加个背景音乐"、"剪辑这段视频"时使用.`
}

// Parameters returns the JSON Schema for agent parameters.
func (a *VideoEditAgent) Parameters() json.RawMessage {
	return json.RawMessage(`{
        "type": "object",
        "properties": {
            "action": {
                "type": "string",
                "enum": ["clip", "highlights", "merge", "subtitles", "music", "compile"],
                "description": "操作类型: clip=剪辑片段, highlights=提取精华, merge=合并视频, subtitles=添加字幕, music=添加音乐, compile=合成相册"
            },
            "source_id": {
                "type": "string",
                "description": "源视频/图片 ID"
            },
            "source_ids": {
                "type": "array",
                "items": {"type": "string"},
                "description": "源视频/图片 ID 列表 (merge/compile 时使用)"
            },
            "start_time": {
                "type": "number",
                "description": "开始时间 (秒)"
            },
            "end_time": {
                "type": "number",
                "description": "结束时间 (秒)"
            },
            "duration": {
                "type": "number",
                "description": "目标时长 (秒)"
            },
            "style": {
                "type": "string",
                "enum": ["fast", "slow", "cinematic", "vlog", "family"],
                "description": "视频风格"
            },
            "subtitle_text": {
                "type": "string",
                "description": "字幕文本"
            },
            "music_type": {
                "type": "string",
                "enum": ["upbeat", "calm", "emotional", "none"],
                "description": "音乐风格: upbeat=欢快, calm=舒缓, emotional=情感, none=无"
            },
            "output_format": {
                "type": "string",
                "enum": ["mp4", "mov", "gif", "slideshow"],
                "default": "mp4",
                "description": "输出格式"
            }
        },
        "required": ["action"]
    }`)
}

// Run executes the video edit agent.
func (a *VideoEditAgent) Run(ctx context.Context, args map[string]any,
	session *agent.Session) (<-chan *agent.AgentEvent, error) {
	events := make(chan *agent.AgentEvent, 50)

	go func() {
		defer close(events)

		// Extract arguments
		action := agentcommon.GetString(args, "action", "clip")
		sourceID := agentcommon.GetString(args, "source_id", "")
		sourceIDs := agentcommon.GetStringSlice(args, "source_ids")
		startTime := agentcommon.GetFloat64(args, "start_time", 0)
		endTime := agentcommon.GetFloat64(args, "end_time", 0)
		duration := agentcommon.GetFloat64(args, "duration", 10)
		style := agentcommon.GetString(args, "style", "fast")
		subtitleText := agentcommon.GetString(args, "subtitle_text", "")
		musicType := agentcommon.GetString(args, "music_type", "none")
		outputFormat := agentcommon.GetString(args, "output_format", "mp4")

		// Agent start event
		a.EmitAgentStart(events, a.Name(), args)

		// ★ S9 (2026-10-28, bug #video-edit-fake-success):
		//   本 Agent 没有任何真实视频处理后端 —— 无 ffmpeg 调用、无 Worker 请求,
		//   output_url 指向的 /api/v1/videos/* 路由在 Hub 中也**不存在** (必然 404).
		//   修复前, 六个 handler 仍各自输出 "剪辑完成 / 合并完成 / 生成完成"
		//   并附上可点击的"预览 / 下载"按钮, 构成**假成功**:
		//   用户以为视频已生成, 点击后得到 404.
		//   修复: 在分派前统一拒绝, 明确告知能力未接入, 不再产出任何成功的假象.
		if !a.backendAvailable() {
			a.EmitError(events, a.Name(), errVideoBackendUnavailable)
			a.EmitText(events, a.Name(),
				"⚠️ 视频剪辑能力尚未接入\n\n"+
					"当前版本没有可用的视频处理后端 (未配置 ffmpeg / 渲染服务),\n"+
					"因此**无法**真正生成剪辑、合并、字幕、配乐或相册视频.\n\n"+
					"为避免给你错误的成功提示, 本次操作没有产出任何视频文件.\n\n"+
					"需要的能力:\n"+
					"  • 视频转码与剪辑 (ffmpeg)\n"+
					"  • 对象存储 (用于保存产物并返回可下载 URL)\n\n"+
					"在此之前, 你可以先让我检索相关视频片段 (search_video), \n"+
					"或查看已归档的事件与摘要.")
			a.EmitAgentEnd(events, a.Name())
			return
		}

		// Dispatch based on action
		switch action {
		case "clip":
			a.handleClip(ctx, events, sourceID, startTime, endTime, outputFormat)
		case "highlights":
			a.handleHighlights(ctx, events, sourceID, duration, style)
		case "merge":
			a.handleMerge(ctx, events, sourceIDs, outputFormat)
		case "subtitles":
			a.handleSubtitles(ctx, events, sourceID, subtitleText, outputFormat)
		case "music":
			a.handleMusic(ctx, events, sourceID, musicType, outputFormat)
		case "compile":
			a.handleCompile(ctx, events, sourceIDs, style, musicType)
		default:
			agentcommon.EmitUnknownActionError(events, a.Name(), action, videoEditValidActions)
		}

		// Agent end
		a.EmitAgentEnd(events, a.Name())
	}()

	return events, nil
}

// handleClip handles video clipping.
func (a *VideoEditAgent) handleClip(ctx context.Context, events chan<- *agent.AgentEvent,
	sourceID string, startTime, endTime float64, outputFormat string) {

	a.EmitProgress(events, a.Name(), 20, "正在分析视频...")

	// Get source video info
	videoInfo := a.getVideoInfo(sourceID)

	a.EmitProgress(events, a.Name(), 40, "正在处理剪辑...")

	// Calculate clip duration
	clipDuration := endTime - startTime

	// Build clip configuration
	clipConfig := map[string]any{
		"source_id":     sourceID,
		"start_time":    startTime,
		"end_time":      endTime,
		"duration":      clipDuration,
		"format":        outputFormat,
		"output_url":    fmt.Sprintf("/api/v1/videos/clip/%s.mp4", sourceID),
		"thumbnail_url": fmt.Sprintf("/api/v1/videos/%s/thumbnail?time=%.1f", sourceID, startTime),
	}

	// Add video info if available
	if videoInfo != nil {
		clipConfig["source_duration"] = videoInfo["duration"]
		clipConfig["source_resolution"] = videoInfo["resolution"]
	}

	a.EmitProgress(events, a.Name(), 70, "生成预览...")

	// Send data event
	a.EmitData(events, a.Name(), "video_clip_result", clipConfig)

	// Send text
	text := "✂️ 视频剪辑完成\n\n"
	text += fmt.Sprintf("源视频: %s\n", sourceID)
	text += fmt.Sprintf("片段时长: %.1f 秒\n", clipDuration)
	text += fmt.Sprintf("时间范围: %.1fs - %.1fs\n", startTime, endTime)
	text += fmt.Sprintf("输出格式: %s\n", outputFormat)

	a.EmitText(events, a.Name(), text)

	// Send action buttons
	a.EmitAction(events, a.Name(), "预览", "preview_video", map[string]any{
		"video_url": clipConfig["output_url"],
	})
	a.EmitAction(events, a.Name(), "下载", "download_video", map[string]any{
		"video_url": clipConfig["output_url"],
	})

	a.EmitProgress(events, a.Name(), 100, "剪辑完成")
}

// handleHighlights handles highlight extraction.
func (a *VideoEditAgent) handleHighlights(ctx context.Context, events chan<- *agent.AgentEvent,
	sourceID string, duration float64, style string) {

	a.EmitProgress(events, a.Name(), 20, "正在分析视频内容...")

	// Search for highlights in the video
	highlights := a.findHighlights(ctx, sourceID, duration)

	a.EmitProgress(events, a.Name(), 50, "正在提取精华片段...")

	// Build highlight configuration
	config := map[string]any{
		"source_id":          sourceID,
		"target_duration":    duration,
		"style":              style,
		"highlights":         highlights,
		"total_clips":        len(highlights),
		"estimated_duration": a.calculateHighlightsDuration(highlights),
		"output_url":         fmt.Sprintf("/api/v1/videos/highlights/%s.mp4", sourceID),
	}

	// Style-specific settings
	styleSettings := a.getStyleSettings(style)
	config["style_settings"] = styleSettings

	a.EmitProgress(events, a.Name(), 70, "生成精华视频...")

	// Send data event
	a.EmitData(events, a.Name(), "video_highlights_result", config)

	// Send text
	text := "🎬 精华片段提取完成\n\n"
	text += fmt.Sprintf("源视频: %s\n", sourceID)
	text += fmt.Sprintf("目标时长: %.0f 秒\n", duration)
	text += fmt.Sprintf("风格: %s\n", style)
	text += fmt.Sprintf("提取片段: %d 个\n", len(highlights))

	if len(highlights) > 0 {
		text += "\n包含片段:\n"
		for i, h := range highlights {
			if i >= 3 {
				text += "  ...\n"
				break
			}
			start := h["start_time"].(float64)
			end := h["end_time"].(float64)
			desc := h["description"].(string)
			text += fmt.Sprintf("  • %.1fs-%.1fs: %s\n", start, end, desc)
		}
	}

	a.EmitText(events, a.Name(), text)

	// Send action buttons
	a.EmitAction(events, a.Name(), "预览", "preview_video", map[string]any{
		"video_url": config["output_url"],
	})
	a.EmitAction(events, a.Name(), "调整时长", "adjust_duration", map[string]any{
		"source_id": sourceID,
	})

	a.EmitProgress(events, a.Name(), 100, "提取完成")
}

// handleMerge handles video merging.
func (a *VideoEditAgent) handleMerge(ctx context.Context, events chan<- *agent.AgentEvent,
	sourceIDs []string, outputFormat string) {

	a.EmitProgress(events, a.Name(), 20, "正在分析视频...")

	// Get info for all source videos
	var videos []map[string]any
	var totalDuration float64

	for _, id := range sourceIDs {
		info := a.getVideoInfo(id)
		if info != nil {
			videos = append(videos, info)
			if dur, ok := info["duration"].(float64); ok {
				totalDuration += dur
			}
		}
	}

	a.EmitProgress(events, a.Name(), 40, "正在处理合并...")

	// Build merge configuration
	config := map[string]any{
		"source_ids":     sourceIDs,
		"source_count":   len(sourceIDs),
		"total_duration": totalDuration,
		"videos":         videos,
		"format":         outputFormat,
		"output_url":     fmt.Sprintf("/api/v1/videos/merged/%d.mp4", time.Now().Unix()),
	}

	a.EmitProgress(events, a.Name(), 70, "生成合并视频...")

	// Send data event
	a.EmitData(events, a.Name(), "video_merge_result", config)

	// Send text
	text := "🎞️ 视频合并完成\n\n"
	text += fmt.Sprintf("合并视频数: %d 个\n", len(sourceIDs))
	text += fmt.Sprintf("总时长: %.1f 秒\n", totalDuration)
	text += fmt.Sprintf("输出格式: %s\n", outputFormat)

	a.EmitText(events, a.Name(), text)

	// Send action buttons
	a.EmitAction(events, a.Name(), "预览", "preview_video", map[string]any{
		"video_url": config["output_url"],
	})
	a.EmitAction(events, a.Name(), "调整顺序", "reorder_videos", map[string]any{
		"source_ids": sourceIDs,
	})

	a.EmitProgress(events, a.Name(), 100, "合并完成")
}

// handleSubtitles handles subtitle addition.
func (a *VideoEditAgent) handleSubtitles(ctx context.Context, events chan<- *agent.AgentEvent,
	sourceID, subtitleText, outputFormat string) {

	a.EmitProgress(events, a.Name(), 20, "正在分析视频...")

	// Get video info
	videoInfo := a.getVideoInfo(sourceID)

	a.EmitProgress(events, a.Name(), 40, "正在生成字幕...")

	// Parse subtitle timings (in real implementation, would use ASR)
	subtitles := a.generateSubtitles(subtitleText, videoInfo)

	// Build subtitle configuration
	config := map[string]any{
		"source_id":      sourceID,
		"subtitle_text":  subtitleText,
		"subtitles":      subtitles,
		"subtitle_count": len(subtitles),
		"format":         outputFormat,
		"output_url":     fmt.Sprintf("/api/v1/videos/subtitled/%s.mp4", sourceID),
		"srt_url":        fmt.Sprintf("/api/v1/videos/%s/subtitles.srt", sourceID),
	}

	a.EmitProgress(events, a.Name(), 70, "应用字幕...")

	// Send data event
	a.EmitData(events, a.Name(), "video_subtitles_result", config)

	// Send text
	text := "📝 字幕添加完成\n\n"
	text += fmt.Sprintf("源视频: %s\n", sourceID)
	text += fmt.Sprintf("字幕数量: %d 条\n", len(subtitles))
	text += "字幕样式: 居中白色\n"

	a.EmitText(events, a.Name(), text)

	// Send action buttons
	a.EmitAction(events, a.Name(), "预览", "preview_video", map[string]any{
		"video_url": config["output_url"],
	})
	a.EmitAction(events, a.Name(), "下载字幕", "download_srt", map[string]any{
		"srt_url": config["srt_url"],
	})

	a.EmitProgress(events, a.Name(), 100, "添加完成")
}

// handleMusic handles music addition.
func (a *VideoEditAgent) handleMusic(ctx context.Context, events chan<- *agent.AgentEvent,
	sourceID, musicType, outputFormat string) {

	a.EmitProgress(events, a.Name(), 20, "正在分析视频...")

	// Get video info
	videoInfo := a.getVideoInfo(sourceID)

	a.EmitProgress(events, a.Name(), 40, "正在选择背景音乐...")

	// Select music based on type
	music := a.selectMusic(musicType, videoInfo)

	// Build music configuration
	config := map[string]any{
		"source_id":  sourceID,
		"music_type": musicType,
		"music":      music,
		"format":     outputFormat,
		"output_url": fmt.Sprintf("/api/v1/videos/with_music/%s.mp4", sourceID),
	}

	a.EmitProgress(events, a.Name(), 70, "添加背景音乐...")

	// Send data event
	a.EmitData(events, a.Name(), "video_music_result", config)

	// Send text
	text := "🎵 背景音乐添加完成\n\n"
	text += fmt.Sprintf("源视频: %s\n", sourceID)
	text += fmt.Sprintf("音乐风格: %s\n", musicType)
	text += fmt.Sprintf("音乐: %s\n", music["name"])

	a.EmitText(events, a.Name(), text)

	// Send action buttons
	a.EmitAction(events, a.Name(), "预览", "preview_video", map[string]any{
		"video_url": config["output_url"],
	})
	a.EmitAction(events, a.Name(), "更换音乐", "change_music", map[string]any{
		"source_id": sourceID,
	})

	a.EmitProgress(events, a.Name(), 100, "添加完成")
}

// handleCompile handles photo slideshow compilation.
func (a *VideoEditAgent) handleCompile(ctx context.Context, events chan<- *agent.AgentEvent,
	sourceIDs []string, style, musicType string) {

	a.EmitProgress(events, a.Name(), 20, "正在分析照片...")

	// Get photo info
	var photos []map[string]any
	for _, id := range sourceIDs {
		info := a.getVideoInfo(id)
		if info != nil {
			info["type"] = "photo"
			photos = append(photos, info)
		}
	}

	a.EmitProgress(events, a.Name(), 40, "正在处理转场效果...")

	// Calculate total duration (3 seconds per photo by default)
	photoDuration := 3.0
	totalDuration := float64(len(photos)) * photoDuration

	// Get style and music settings
	styleSettings := a.getStyleSettings(style)
	music := a.selectMusic(musicType, nil)

	// Build compile configuration
	config := map[string]any{
		"source_ids":     sourceIDs,
		"photo_count":    len(photos),
		"photo_duration": photoDuration,
		"total_duration": totalDuration,
		"style":          style,
		"style_settings": styleSettings,
		"music":          music,
		"format":         "mp4",
		"output_url":     fmt.Sprintf("/api/v1/videos/slideshow/%d.mp4", time.Now().Unix()),
		"photos":         photos,
	}

	a.EmitProgress(events, a.Name(), 70, "合成视频...")

	// Send data event
	a.EmitData(events, a.Name(), "video_compile_result", config)

	// Send text
	text := "📸 相册视频生成完成\n\n"
	text += fmt.Sprintf("照片数量: %d 张\n", len(photos))
	text += fmt.Sprintf("总时长: %.0f 秒\n", totalDuration)
	text += fmt.Sprintf("风格: %s\n", style)
	text += fmt.Sprintf("背景音乐: %s\n", music["name"])

	a.EmitText(events, a.Name(), text)

	// Send action buttons
	a.EmitAction(events, a.Name(), "预览", "preview_video", map[string]any{
		"video_url": config["output_url"],
	})
	a.EmitAction(events, a.Name(), "调整设置", "adjust_settings", map[string]any{
		"source_ids": sourceIDs,
	})

	a.EmitProgress(events, a.Name(), 100, "生成完成")
}

// ErrVideoBackendUnavailable indicates no real video-processing backend is wired.
var errVideoBackendUnavailable = errors.New(
	"video edit backend unavailable: no transcoder/render service configured")

// backendAvailable reports whether a real video-processing backend is wired.
//
// ★ S9 (2026-10-28): 诚实的单点真相.
//
//	当前**恒为 false** —— 因为代码中确实不存在任何后端调用:
//	  无 exec.Command 调 ffmpeg, 无 HTTP 请求到 Worker/渲染服务,
//	  且 output_url 指向的 /api/v1/videos/* 路由在 Hub 路由表中不存在.
//
//	引入真实后端时, 只改这一处即可 (例如 a.renderer != nil),
//	所有 handler 立即恢复可用, 且无需改动调用方.
func (a *VideoEditAgent) backendAvailable() bool {
	return a.renderer != nil
}

// =============================================================================
// Helper Functions
// =============================================================================

// getVideoInfo returns metadata for a source video, or nil when unknown.
//
// ★ S9 (2026-10-28, bug #video-edit-fake-success) 修复记录:
//
//	修复前: 无论 sourceID 是什么, 恒定返回
//	          duration=120.0, resolution="1920x1080", fps=30, format="mp4"
//	        这些是**凭空编造**的元数据, 与真实视频毫无关系.
//
//	危害: duration 被 handleMerge 累加成 "总时长: 240.0 秒" 直接呈现给用户,
//	      被 handleCompile 用来算相册时长, 被 clipConfig 写成 source_duration.
//	      用户据此判断"这段视频 2 分钟", 而真实时长可能是 8 秒或 1 小时.
//
//	修复: 无真实元数据源时返回 nil. 调用方均已判空 (if info != nil),
//	      缺失即表示为"未知", 绝不填充编造值.
//
//	后续: 真实实现应在 media 层引入视频元数据存储 (ffprobe / 探针结果落库),
//	      由 VideoEditAgent 注入 DAO 后从此处读取.
func (a *VideoEditAgent) getVideoInfo(sourceID string) map[string]any {
	if sourceID == "" {
		return nil
	}
	// 当前无视频元数据源 —— 返回 nil 表示"未知", 不得编造.
	return nil
}

// findHighlights finds highlight moments in video.
func (a *VideoEditAgent) findHighlights(ctx context.Context, sourceID string, targetDuration float64) []map[string]any {
	var highlights []map[string]any

	if a.searchEngine != nil {
		// Search for interesting events in the video
		resp, err := a.searchEngine.Search(ctx, &search.FederatedSearchRequest{
			Query:     "person activity motion 活动",
			TimeStart: 0,
			TimeEnd:   time.Now().Unix(),
			Limit:     50,
		})

		if err == nil {
			for _, r := range resp.Results {
				// Get timestamp (mock - in real implementation would map to video time)
				timestamp := float64(r.Timestamp%120) + 10 // Mock timestamp
				duration := 5.0

				highlights = append(highlights, map[string]any{
					"start_time":  timestamp,
					"end_time":    timestamp + duration,
					"description": r.Description,
					"score":       r.Score,
				})

				// Limit to target duration
				if a.calculateHighlightsDuration(highlights) > targetDuration {
					break
				}
			}
		}
	}

	// If no highlights found, add some default ones
	if len(highlights) == 0 {
		highlights = append(highlights, map[string]any{
			"start_time":  0,
			"end_time":    5,
			"description": "开场片段",
			"score":       1.0,
		})
	}

	return highlights
}

// calculateHighlightsDuration calculates total duration of highlights.
func (a *VideoEditAgent) calculateHighlightsDuration(highlights []map[string]any) float64 {
	var total float64
	for _, h := range highlights {
		start := h["start_time"].(float64)
		end := h["end_time"].(float64)
		total += end - start
	}
	return total
}

// getStyleSettings returns style-specific settings.
func (a *VideoEditAgent) getStyleSettings(style string) map[string]any {
	settings := map[string]map[string]any{
		"fast": {
			"transition":  "cut",
			"text_speed":  1.5,
			"music_tempo": "fast",
		},
		"slow": {
			"transition":  "fade",
			"text_speed":  0.8,
			"music_tempo": "slow",
		},
		"cinematic": {
			"transition":  "cinematic",
			"text_speed":  1.0,
			"music_tempo": "medium",
			"letterbox":   true,
		},
		"vlog": {
			"transition":  "jump_cut",
			"text_speed":  1.2,
			"music_tempo": "upbeat",
		},
		"family": {
			"transition":  "slide",
			"text_speed":  1.0,
			"music_tempo": "warm",
		},
	}

	if s, ok := settings[style]; ok {
		return s
	}
	return settings["fast"]
}

// generateSubtitles generates subtitle segments.
func (a *VideoEditAgent) generateSubtitles(text string, videoInfo map[string]any) []map[string]any {
	var subtitles []map[string]any

	if text == "" {
		return subtitles
	}

	// In real implementation, would use ASR or parse provided text
	// Split text into segments
	segments := splitText(text, 50) // ~50 chars per segment

	duration := 120.0
	if videoInfo != nil {
		if d, ok := videoInfo["duration"].(float64); ok {
			duration = d
		}
	}

	// Calculate timing for each segment
	segmentDuration := duration / float64(len(segments))
	for i, segment := range segments {
		subtitles = append(subtitles, map[string]any{
			"index":      i + 1,
			"text":       segment,
			"start_time": float64(i) * segmentDuration,
			"end_time":   float64(i+1) * segmentDuration,
		})
	}

	return subtitles
}

// splitText splits text into segments.
func splitText(text string, maxLen int) []string {
	var segments []string
	words := make([]string, 0)
	currentLen := 0

	for _, ch := range text {
		words = append(words, string(ch))
		currentLen++
		if currentLen > maxLen {
			segments = append(segments, strings.Join(words, ""))
			words = make([]string, 0)
			currentLen = 0
		}
	}

	if len(words) > 0 {
		segments = append(segments, strings.Join(words, ""))
	}

	return segments
}

// selectMusic selects music based on type.
func (a *VideoEditAgent) selectMusic(musicType string, videoInfo map[string]any) map[string]any {
	music := map[string]map[string]any{
		"upbeat": {
			"name":     "欢快背景音乐",
			"duration": 120,
			"genre":    "upbeat",
		},
		"calm": {
			"name":     "舒缓轻音乐",
			"duration": 120,
			"genre":    "calm",
		},
		"emotional": {
			"name":     "情感钢琴曲",
			"duration": 120,
			"genre":    "emotional",
		},
		"none": {
			"name":     "无",
			"duration": 0,
			"genre":    "none",
		},
	}

	if m, ok := music[musicType]; ok {
		return m
	}
	return music["none"]
}
