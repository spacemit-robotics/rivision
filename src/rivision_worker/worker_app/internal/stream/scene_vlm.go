/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    scene_vlm.go
 * @Package   :    stream
 * @Brief     :    全场景周期 VLM 引擎 (P0-2, 2026-10-13)
 * @Component :    Periodic Scene Description
 *
 * @Architecture:
 *   - 独立于 alarm 触发机制, 每路流每 N 秒抽帧 → VLM → 写入 scene_descriptions 表
 *   - 解决 alarm-driven VLM 覆盖仅 5% 数据的问题
 *   - 共享 FTS5 索引, 文本搜索自动覆盖
 *
 * @Pipeline:
 *   Timer (IntervalSeconds) → grab frame from RTSP → VLMDescribe (vision-taskd) →
 *   InsertSceneDescription (SQLite) → FTS5 trigger → searchable
 *
 * @Bug Fixes:
 *   - P0-2 (2026-10-13): 解决 alarm-driven VLM 内容覆盖率低
 *------------------------------------------------------------------------------
 */
package stream

import (
	"bytes"
	"context"
	"fmt"
	"os/exec"
	"sync"
	"time"

	"github.com/rivision/rivision_worker/worker_app/internal/store/sqlite"
	"github.com/rivision/rivision_worker/worker_app/internal/vector"
	"github.com/rivision/rivision_worker/worker_app/internal/visiontask"
	"github.com/rivision/rivision_worker/worker_app/pkg/config"
	"github.com/rivision/rivision_worker/worker_app/pkg/logger"
)

// SceneVLMEngine 全场景 VLM 引擎
type SceneVLMEngine struct {
	cfg        *config.Config
	dbStore    *sqlite.Store
	vtClient   *visiontask.Client
	vectorMgr  *vector.Manager // Qdrant
	collection string          // Qdrant collection 名称

	// streamSources: stream_id → RTSP URL 映射 (用于抽帧)
	streamSources sync.Map

	// 全局并发控制: 同时只能有 N 路流在做 VLM 推理
	sem chan struct{}

	// 运行状态
	mu      sync.Mutex
	running bool
}

// newSceneCLIPModel SceneVLM 文本向量化的默认 CLIP 模型 (与告警 CLIP 同空间)
var newSceneCLIPModel = visiontask.ModelRef{
	ModelID: "cn-clip-k3",
	Version: "local-1",
}

// NewSceneVLMEngine 创建场景 VLM 引擎
// P2 (2026-10-13): 移除 BGE TextEncoder 参数，统一走 vtClient.EmbeddingText
// 原因: BGE 向量空间 ≠ vision-taskd CLIP 向量空间，混合写入 Qdrant 检索无意义
//
//	统一走 CLIP 后，scene 描述向量与告警图像向量在同一空间，真正支持"以文搜图"
func NewSceneVLMEngine(cfg *config.Config, dbStore *sqlite.Store, vtClient *visiontask.Client,
	vectorMgr *vector.Manager) *SceneVLMEngine {
	concurrency := cfg.SceneVLM.Concurrency
	if concurrency <= 0 {
		concurrency = 2
	}
	return &SceneVLMEngine{
		cfg:        cfg,
		dbStore:    dbStore,
		vtClient:   vtClient,
		vectorMgr:  vectorMgr,
		collection: cfg.Vector.Collection,
		sem:        make(chan struct{}, concurrency),
	}
}

// RegisterStream 注册流 (在 stream manager 启动时调用)
func (e *SceneVLMEngine) RegisterStream(streamID, cameraID, rtspURL string) {
	e.streamSources.Store(streamID, &streamSource{
		streamID: streamID,
		cameraID: cameraID,
		rtspURL:  rtspURL,
	})
	logger.Info().Str("stream_id", streamID).Str("rtsp_url", rtspURL).Msg("SceneVLM: stream registered")
}

// UnregisterStream 注销流
func (e *SceneVLMEngine) UnregisterStream(streamID string) {
	e.streamSources.Delete(streamID)
}

// streamSource 流的源信息
type streamSource struct {
	streamID string
	cameraID string
	rtspURL  string
}

// Start 启动周期 VLM 循环
func (e *SceneVLMEngine) Start(ctx context.Context) {
	e.mu.Lock()
	if e.running {
		e.mu.Unlock()
		return
	}
	e.running = true
	e.mu.Unlock()

	interval := e.cfg.SceneVLM.IntervalSeconds
	if interval <= 0 {
		interval = 30
	}
	ticker := time.NewTicker(time.Duration(interval) * time.Second)
	defer ticker.Stop()

	logger.Info().Int("interval_seconds", interval).Bool("enabled", e.cfg.SceneVLM.Enabled).
		Msg("SceneVLM engine started")

	// 启动时立即跑一轮 (让数据快速就绪)
	e.tickAllStreams(ctx)

	for {
		select {
		case <-ctx.Done():
			logger.Info().Msg("SceneVLM engine stopped")
			return
		case <-ticker.C:
			e.tickAllStreams(ctx)
		}
	}
}

// tickAllStreams 对所有注册的流做一次 VLM 描述
func (e *SceneVLMEngine) tickAllStreams(ctx context.Context) {
	now := time.Now()
	hour := now.Hour()
	// P1-2 fix (2026-10-13): 修复条件逻辑反转 bug
	// 原 bug: 外层用 || 连接 TimeStart>0 和 TimeEnd<24，导致：
	//   - TimeStart=0 时，条件恒为 false，全天跑看似正确但逻辑错误
	//   - TimeStart>0 时，条件块进入后内层判断 hour < TimeStart，导致"在窗口内反而 return"（逻辑反转）
	// 正确语义：只有当前时间在 [TimeStart, TimeEnd) 之外时才跳过
	//   - hour < TimeStart: 早于开始时间
	//   - hour >= TimeEnd: 晚于结束时间
	// 修复: 去掉错误的外层条件，直接用内层条件判断是否跳过
	if hour < e.cfg.SceneVLM.TimeStart || hour >= e.cfg.SceneVLM.TimeEnd {
		return
	}

	e.streamSources.Range(func(key, value interface{}) bool {
		ss := value.(*streamSource)
		go e.processOne(ctx, ss)
		return true
	})
}

// processOne 处理一路流: 抽帧 → VLM → 写库
func (e *SceneVLMEngine) processOne(ctx context.Context, ss *streamSource) {
	// 1. 拿并发信号
	select {
	case e.sem <- struct{}{}:
		defer func() { <-e.sem }()
	case <-ctx.Done():
		return
	}

	// 2. 抽帧 (从 RTSP URL 截一张 jpeg)
	frameBytes, err := e.grabFrame(ctx, ss.rtspURL)
	if err != nil {
		logger.Warn().Err(err).Str("stream_id", ss.streamID).Msg("SceneVLM: grab frame failed")
		return
	}

	// 3. 调 VLM
	prompt := e.cfg.SceneVLM.Prompt
	if prompt == "" {
		prompt = "请用50-100字客观描述画面内容,包括人物、动作、物品、场景,不要推测。"
	}
	maxTokens := e.cfg.SceneVLM.MaxTokens
	if maxTokens <= 0 {
		maxTokens = 256
	}

	modelID := e.cfg.SceneVLM.ModelID
	if modelID == "" {
		// 默认模型: 与 vision-taskd 实际加载的 fastvlm-k3 一致
		// 而不是写死的 "qwen2-vl-2b" (vision-taskd 没有这个模型)
		modelID = "fastvlm-k3"
	}

	// 选 vision-taskd 内置的 vlm 模型 ref
	// 简化实现: 直接通过 control plane 调用 generation.image
	desc, err := e.callVLM(ctx, modelID, frameBytes, prompt, maxTokens)
	if err != nil {
		logger.Warn().Err(err).Str("stream_id", ss.streamID).Msg("SceneVLM: VLM call failed")
		return
	}
	if desc == "" {
		logger.Warn().Str("stream_id", ss.streamID).Msg("SceneVLM: empty description")
		return
	}

	// 4. 写库
	id, err := e.dbStore.InsertSceneDescription(ctx, &sqlite.SceneDescription{
		StreamID:    ss.streamID,
		CameraID:    ss.cameraID,
		Timestamp:   time.Now().Unix(),
		Description: desc,
		ModelID:     modelID,
	})
	if err != nil {
		logger.Warn().Err(err).Str("stream_id", ss.streamID).Msg("SceneVLM: insert failed")
		return
	}
	logger.Info().Str("stream_id", ss.streamID).Int64("scene_id", id).Str("desc", desc).Msg("SceneVLM: description recorded")

	// 5. P2 (2026-10-13): CLIP 文本向量化 (走 vision-taskd) + Qdrant upsert
	// 与告警图像向量同一空间 (cn-clip-k3, 512维), 支持"以文搜图"
	// 原 P1-1 方案用 BGE, 因向量空间不同已被替换
	if e.vtClient != nil && e.vectorMgr != nil {
		vec, encErr := e.vtClient.EmbeddingText(ctx, newSceneCLIPModel, desc, true)
		if encErr != nil {
			logger.Warn().Err(encErr).Int64("scene_id", id).Msg("SceneVLM: CLIP encode via vision-taskd failed (search will fall back to FTS5 text)")
		} else if len(vec) == 512 {
			// Qdrant id 与 SQLite scene id 区分: 用 (1<<62) | sceneID 避免冲突
			pointID := uint64(1<<62) | uint64(id)
			upsertErr := e.vectorMgr.UpsertPoint(ctx, e.collection, &vector.Point{
				ID:     pointID,
				Vector: vec,
				Payload: map[string]interface{}{
					"source":      "scene_vlm",
					"scene_id":    id,
					"stream_id":   ss.streamID,
					"camera_id":   ss.cameraID,
					"timestamp":   time.Now().Unix(),
					"description": desc,
					"model_id":    newSceneCLIPModel.ModelID,
				},
			})
			if upsertErr != nil {
				logger.Warn().Err(upsertErr).Int64("scene_id", id).Msg("SceneVLM: Qdrant upsert failed")
			}
		}
	}
}

// grabFrame 从 RTSP URL 抽一帧 JPEG
// 用 ffmpeg (系统安装) 实现: ffmpeg -i rtsp://... -frames:v 1 -f image2pipe -vcodec mjpeg pipe:1
func (e *SceneVLMEngine) grabFrame(ctx context.Context, rtspURL string) ([]byte, error) {
	if rtspURL == "" {
		return nil, fmt.Errorf("empty rtsp url")
	}

	quality := e.cfg.SceneVLM.FrameQuality
	if quality <= 0 {
		quality = 75
	}

	// 优先: 走 vision-taskd 提供的 snapshot 接口 (避免再起 ffmpeg 进程)
	// 简化: 尝试 ffmpeg 命令
	cmd := exec.CommandContext(ctx, "ffmpeg",
		"-y",
		"-rtsp_transport", "tcp",
		"-i", rtspURL,
		"-frames:v", "1",
		"-f", "image2pipe",
		"-vcodec", "mjpeg",
		"-q:v", fmt.Sprintf("%d", 100-quality), // ffmpeg q:v 越小质量越高, 反向
		"-",
	)
	var stdout bytes.Buffer
	cmd.Stdout = &stdout

	// 设置超时: 10 秒 (RTSP over TCP 在 4K 直播源下可能较慢)
	timer := time.AfterFunc(10*time.Second, func() {
		if cmd.Process != nil {
			cmd.Process.Kill()
		}
	})
	defer timer.Stop()

	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("ffmpeg failed: %w", err)
	}
	if stdout.Len() == 0 {
		return nil, fmt.Errorf("empty frame from ffmpeg")
	}
	return stdout.Bytes(), nil
}

// callVLM 调用 vision-taskd VLM 推理
func (e *SceneVLMEngine) callVLM(ctx context.Context, modelID string, imageData []byte, prompt string, maxTokens int) (string, error) {
	// 走 vision-taskd 的 generation.image 接口
	// visiontask.VLMDescribe 已经实现了这个调用
	// P0-2 fix (2026-10-13): 必须传 Version,否则 vision-taskd 报 "version must be a non-empty string"
	result, err := e.vtClient.VLMDescribe(ctx,
		visiontask.ModelRef{ModelID: modelID, Version: "local-1"},
		imageData, prompt, maxTokens)
	if err != nil {
		return "", err
	}
	// result.Description 是 VLM 生成的文本
	return result.Description, nil
}
