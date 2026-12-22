/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    compute.go
 * @Package   :    visiontask
 * @Brief     :    vision-task 计算连接池: 在多个 WebSocket 客户端之间做负载均衡,处理 compute 端点请求与响应关联。
 * @Component :    Vision Task Compute Pool
 * @Backend   :    vision-taskd (WebSocket, vision-task/v1 protocol)
 *
 *------------------------------------------------------------------------------
 */
package visiontask

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"sync"
	"time"

	"github.com/rs/zerolog"
)

// ComputeManager 计算管理器
type ComputeManager struct {
	client *Client
	log    zerolog.Logger

	mu    sync.Mutex
	pool  []*wsClient
	index int
	size  int

	// rebuildSem: per-slot 重建信号量, 保证同一槽位不被并发重建.
	//
	// 惰性重连时多个 goroutine 可能同时命中同一个坏槽位
	// (轮询索引在坏槽位上会连续命中), 不加锁会重复建连,
	// 浪费 vision-taskd 侧的连接配额.
	rebuildMu  sync.Mutex
	rebuildSem map[int]chan struct{}
}

// computeReconnectTimeout 单槽位重建的超时上限.
//
// 依据: wsClient.newConn 的 HandshakeTimeout 是 10s,
// 再加 hello 握手往返, 15s 足够覆盖最坏情况且不会让调用方长时间挂起.
const computeReconnectTimeout = 15 * time.Second

// NewComputeManager 创建计算管理器
func NewComputeManager(client *Client, poolSize int, log zerolog.Logger) *ComputeManager {
	if poolSize <= 0 {
		poolSize = 1
	}
	return &ComputeManager{
		client:     client,
		log:        log.With().Str("component", "compute").Logger(),
		pool:       make([]*wsClient, poolSize),
		size:       poolSize,
		rebuildSem: make(map[int]chan struct{}),
	}
}

// Connect 连接所有计算端点
func (m *ComputeManager) Connect(ctx context.Context) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	for i := 0; i < m.size; i++ {
		ws := NewWSClient(m.client.cfg.URL, EndpointCompute, "compute", m.log)
		if err := ws.Connect(ctx); err != nil {
			return fmt.Errorf("connect compute[%d]: %w", i, err)
		}

		// 发送 hello
		hello := HelloRequest{
			Type:      "hello",
			Protocol:  Protocol,
			RequestID: ws.GenerateRequestID(),
		}
		hello.Client.Name = "rivision-worker"
		hello.Client.Version = "3.0.0"

		var ack HelloAckResponse
		if err := ws.SendAndReceive(ctx, hello, &ack); err != nil {
			return fmt.Errorf("hello compute[%d]: %w", i, err)
		}

		m.pool[i] = ws
	}

	m.log.Info().Int("pool_size", m.size).Msg("compute pool connected")
	return nil
}

// Disconnect 断开所有计算端点
func (m *ComputeManager) Disconnect() {
	m.mu.Lock()
	defer m.mu.Unlock()

	for i, ws := range m.pool {
		if ws != nil {
			ws.Disconnect()
			m.pool[i] = nil
		}
	}
}

// getConn 获取一个**健康**连接.
//
// ★ 惰性重连 (2026-11-03, bug #compute-pool-permanently-dead):
//
//	原实现只是轮询池内连接, **既不检查连接状态, 也不重连**:
//	  conn := m.pool[m.index]; m.index = (m.index+1) % m.size; return conn
//	⇒ 一旦服务端关闭某个连接 (如 close 1006), 该槽位永久返回死连接,
//	  而 wsClient.Send 在连接断开时直接返回 "not connected"
//	  ⇒ compute 池一旦部分损坏, 对应的 EmbeddingText/EmbeddingImage/
//	    VLMDescribe/GenerationText **永久失效**, 且业务侧只看到
//	    "not connected" 而不知其根因.
//
//	同时 reconnect.go 的 FullReconnect 只重建 control + events,
//	**不重建 compute 池** ⇒ 任何重连流程都无法修复 compute.
//
//	本实现改为:
//	  1. 取槽位时检查 IsConnected() (nil 安全);
//	  2. 连接已断 ⇒ 惰性重建该**单个槽位** (不牺牲其余槽位);
//	  3. 重建失败 ⇒ 返回明确错误 (调用方可观测), 不静默降级.
//
//	为什么用惰性重连而不是后台心跳轮询:
//	  - 无额外定时器开销 (NPU 边缘设备上定时器不是免费的);
//	  - 只在真正需要时恢复 (池空闲时无意义地重建会打断 vision-taskd 侧状态);
//	  - 调用即恢复, 无需等待下一次 tick.
func (m *ComputeManager) getConn(ctx context.Context) (*wsClient, error) {
	m.mu.Lock()
	if m.size == 0 {
		m.mu.Unlock()
		return nil, fmt.Errorf("compute pool is empty (pool size 0)")
	}
	idx := m.index
	m.index = (m.index + 1) % m.size
	conn := m.pool[idx]
	m.mu.Unlock()

	// 槽位健康 ⇒ 直接复用.
	//
	// IsConnected() 内部做 nil 检查 (c.conn == nil → false),
	// 所以 conn 为 nil 时调用是安全的.
	if conn != nil && conn.IsConnected() {
		return conn, nil
	}

	// 槽位已断 ⇒ 惰性重建.
	rebuilt, err := m.rebuildSlot(ctx, idx)
	if err != nil {
		return nil, fmt.Errorf("compute slot %d unavailable: %w", idx, err)
	}
	return rebuilt, nil
}

// rebuildSlot 重建池中第 idx 个槽位.
//
// 并发安全: 用 per-slot 的重建信号量保证同一槽位不会被并发重建两次.
// 不同槽位可并发重建 (互不阻塞).
func (m *ComputeManager) rebuildSlot(ctx context.Context, idx int) (*wsClient, error) {
	// per-slot 重建锁.
	m.rebuildMu.Lock()
	sem, ok := m.rebuildSem[idx]
	if !ok {
		sem = make(chan struct{}, 1)
		m.rebuildSem[idx] = sem
	}
	m.rebuildMu.Unlock()

	// 等待该槽位的重建权 (其它 goroutine 可能正在重建它).
	select {
	case sem <- struct{}{}:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	defer func() { <-sem }()

	// 双检: 等锁期间可能已被别人重建好.
	m.mu.Lock()
	if conn := m.pool[idx]; conn != nil && conn.IsConnected() {
		m.mu.Unlock()
		return conn, nil
	}
	m.mu.Unlock()

	// 复用槽位内的 wsClient (它自身 Connect 是幂等的: 已连接则直接返回 nil).
	//
	// 为什么不新建对象:
	//   - wsClient 持有 reqID 计数器, 新建会让 request_id 从 1 重新开始,
	//     可能与 vision-taskd 侧的 in-flight 请求撞号;
	//   - wsClient.Connect 内部已有 "已连接则跳过" 的幂等保护.
	m.mu.Lock()
	ws := m.pool[idx]
	m.mu.Unlock()

	if ws == nil {
		ws = NewWSClient(m.client.cfg.URL, EndpointCompute, "compute", m.log)
	}

	cctx, cancel := context.WithTimeout(ctx, computeReconnectTimeout)
	defer cancel()

	if err := ws.Connect(cctx); err != nil {
		return nil, fmt.Errorf("connect compute[%d]: %w", idx, err)
	}

	// hello 握手 (与 Connect 保持一致).
	hello := HelloRequest{
		Type:      "hello",
		Protocol:  Protocol,
		RequestID: ws.GenerateRequestID(),
	}
	hello.Client.Name = "rivision-worker"
	hello.Client.Version = "3.0.0"

	var ack HelloAckResponse
	if err := ws.SendAndReceive(cctx, hello, &ack); err != nil {
		ws.Disconnect()
		return nil, fmt.Errorf("hello compute[%d]: %w", idx, err)
	}

	m.mu.Lock()
	m.pool[idx] = ws
	m.mu.Unlock()

	m.log.Info().
		Int("slot", idx).
		Str("runtime_epoch", ack.RuntimeEpoch).
		Msg("compute slot reconnected")
	return ws, nil
}

// ReconnectAll 重建整个 compute 池.
//
// 供 FullReconnect 调用 —— 之前 FullReconnect 只重建 control + events,
// 导致 compute 池的损坏永远无法被重连流程修复.
func (m *ComputeManager) ReconnectAll(ctx context.Context) error {
	var lastErr error
	for i := 0; i < m.size; i++ {
		if _, err := m.rebuildSlot(ctx, i); err != nil {
			lastErr = err
			m.log.Warn().Err(err).Int("slot", i).Msg("compute slot reconnect failed")
		}
	}
	if lastErr != nil && m.HealthyCount() == 0 {
		return fmt.Errorf("compute pool reconnect failed: %w", lastErr)
	}
	m.log.Info().Int("healthy", m.HealthyCount()).Int("size", m.size).Msg("compute pool reconnected")
	return nil
}

// HealthyCount 返回池内健康连接数 (供 /health 与监控使用).
//
// 用途: compute 池是"以文搜图"能力的唯一依赖,
// 一旦 healthy=0 则所有向量检索能力失效 —— 必须可观测, 否则故障隐形.
func (m *ComputeManager) HealthyCount() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	n := 0
	for _, ws := range m.pool {
		if ws != nil && ws.IsConnected() {
			n++
		}
	}
	return n
}

// EmbeddingText 获取文本特征
func (m *ComputeManager) EmbeddingText(ctx context.Context, model ModelRef, text string, normalize bool) ([]float32, error) {
	conn, err := m.getConn(ctx)
	if err != nil {
		return nil, fmt.Errorf("acquire compute conn: %w", err)
	}

	params := EmbeddingTextParams{
		Model:          model,
		Text:           text,
		Normalize:      normalize,
		OutputEncoding: "binary_f32le",
		TimeoutMs:      60000, // 60s: CLIP text queue 在 AUXILIARY_CORES=8,9 饱和时最多等待 60s
	}

		req := Request{
			Type:      "request",
			Protocol:  Protocol,
			RequestID: conn.GenerateRequestID(),
			Method:    "embedding.text",
		}
		if paramsBytes, err := json.Marshal(params); err != nil {
			return nil, fmt.Errorf("marshal embedding.text params: %w", err)
		} else {
			req.Params = paramsBytes
		}

		// 发送请求并接收 JSON 响应.
	//
	// ★ 2026-11-03 (bug #control-ws-response-stealing):
	//   用 SendAndReceive —— 按 request_id 精确匹配响应.
	//   二进制帧 (embedding 向量) 没有 request_id, 走 fallback 通道,
	//   由下面的 ReceiveAny 消费.
	var resp Response
	if err := conn.SendAndReceive(ctx, req, &resp); err != nil {
		return nil, fmt.Errorf("embedding.text rpc: %w", err)
	}

	if !resp.OK {
		var errResp ErrorInfo
		if resp.Error != nil {
			errResp = *resp.Error
		}
		return nil, fmt.Errorf("embedding.text failed: %s - %s", errResp.Code, errResp.Message)
	}

	// 接收二进制帧 (期望 msgType == BinaryMessage, 由 ws.go 直接从 NextReader 判定)
	binaryData, isText, err := conn.ReceiveAny(ctx)
	if err != nil {
		return nil, fmt.Errorf("receive binary frame: %w", err)
	}

	if isText {
		return nil, fmt.Errorf("expected binary frame, got text frame: %s", string(binaryData))
	}

	// 解析二进制帧
	frame, err := ParseBinaryFrame(binaryData)
	if err != nil {
		return nil, fmt.Errorf("parse binary frame: %w", err)
	}

	var meta EmbeddingOutputMetadata
	if err := json.Unmarshal(frame.Metadata, &meta); err != nil {
		return nil, fmt.Errorf("unmarshal metadata: %w", err)
	}

	// 协议 §9.3: 校验 request_id 与发出的请求一致, 防止连接池复用时串包
	if meta.RequestID != req.RequestID {
		return nil, fmt.Errorf("request_id mismatch: sent=%s, got=%s", req.RequestID, meta.RequestID)
	}

	// 协议 §9.3: 校验 dtype/endianness 与请求一致 (输出为 float32 little-endian)
	if meta.DType != "float32" {
		return nil, fmt.Errorf("dtype mismatch: expected float32, got %s", meta.DType)
	}
	if meta.Endianness != "little" {
		return nil, fmt.Errorf("endianness mismatch: expected little, got %s", meta.Endianness)
	}

	// 验证 SHA-256
	if err := VerifySHA256(frame.Payload, meta.SHA256); err != nil {
		return nil, fmt.Errorf("verify SHA-256: %w", err)
	}

	// 解析 float32 数组
	features, err := ParseFloat32Array(frame.Payload)
	if err != nil {
		return nil, fmt.Errorf("parse float32 array: %w", err)
	}

	// 协议 §9.3: 维度与实际 payload 一致
	if meta.Dimension > 0 && len(features) != meta.Dimension {
		return nil, fmt.Errorf("dimension mismatch: expected %d, got %d", meta.Dimension, len(features))
	}

	return features, nil
}

// EmbeddingImage 获取图片特征
func (m *ComputeManager) EmbeddingImage(ctx context.Context, model ModelRef, imageData []byte, normalize bool) ([]float32, error) {
	conn, err := m.getConn(ctx)
	if err != nil {
		return nil, fmt.Errorf("acquire compute conn: %w", err)
	}

	// 计算 SHA-256
	sha := fmt.Sprintf("%x", sha256.Sum256(imageData))

	params := EmbeddingImageParams{
		Model:          model,
		ContentType:    "image/jpeg",
		PayloadLength:  len(imageData),
		SHA256:         sha,
		Normalize:      normalize,
		OutputEncoding: "binary_f32le",
		TimeoutMs:      60000, // 60s: CLIP text queue 在 AUXILIARY_CORES=8,9 饱和时最多等待 60s
	}

	// 协议 §9.2: request_id 由 BuildBinaryFrame(metadata.request_id) 写入
	// 用于在响应中比对, 防止连接池复用导致串包
	sentReqID := conn.GenerateRequestID()

	// 构建二进制帧
	metadataBytes, err := json.Marshal(map[string]interface{}{
		"kind":            "embedding.image.input",
		"request_id":      sentReqID,
		"content_type":    "image/jpeg",
		"payload_length":  len(imageData),
		"sha256":          sha,
		"model":           params.Model,
		"normalize":       normalize,
		"output_encoding": "binary_f32le",
		"timeout_ms":      60000, // 60s: CLIP text queue 在 AUXILIARY_CORES=8,9 饱和时最多等待 60s
	})
	if err != nil {
		return nil, fmt.Errorf("marshal metadata: %w", err)
	}

	// 构建帧: u32be + metadata + payload
	frame := make([]byte, 4+len(metadataBytes)+len(imageData))
	binary.BigEndian.PutUint32(frame[:4], uint32(len(metadataBytes)))
	copy(frame[4:], metadataBytes)
	copy(frame[4+len(metadataBytes):], imageData)

	// 发送二进制帧
	if err := conn.SendBinary(ctx, frame); err != nil {
		return nil, fmt.Errorf("send binary frame: %w", err)
	}

	// 接收 JSON 响应
	respData, err := conn.Receive(ctx)
	if err != nil {
		return nil, fmt.Errorf("receive response: %w", err)
	}

	var resp Response
	if err := json.Unmarshal(respData, &resp); err != nil {
		return nil, fmt.Errorf("unmarshal response: %w", err)
	}

	if !resp.OK {
		var errResp ErrorInfo
		if resp.Error != nil {
			errResp = *resp.Error
		}
		return nil, fmt.Errorf("embedding.image failed: %s - %s", errResp.Code, errResp.Message)
	}

	// 接收二进制帧
	binaryData, isText, err := conn.ReceiveAny(ctx)
	if err != nil {
		return nil, fmt.Errorf("receive binary frame: %w", err)
	}

	if isText {
		return nil, fmt.Errorf("expected binary frame, got text frame: %s", string(binaryData))
	}

	// 解析二进制帧
	frameResult, err := ParseBinaryFrame(binaryData)
	if err != nil {
		return nil, fmt.Errorf("parse binary frame: %w", err)
	}

	var meta EmbeddingOutputMetadata
	if err := json.Unmarshal(frameResult.Metadata, &meta); err != nil {
		return nil, fmt.Errorf("unmarshal metadata: %w", err)
	}

	// 协议 §9.3: request_id 必须与发送的 request_id 完全一致, 防止连接池串包
	if meta.RequestID != sentReqID {
		return nil, fmt.Errorf("request_id mismatch: sent=%s, got=%s", sentReqID, meta.RequestID)
	}

	// 协议 §9.3: dtype/endianness 校验
	if meta.DType != "float32" {
		return nil, fmt.Errorf("dtype mismatch: expected float32, got %s", meta.DType)
	}
	if meta.Endianness != "little" {
		return nil, fmt.Errorf("endianness mismatch: expected little, got %s", meta.Endianness)
	}

	// 验证 SHA-256
	if err := VerifySHA256(frameResult.Payload, meta.SHA256); err != nil {
		return nil, fmt.Errorf("verify SHA-256: %w", err)
	}

	// 解析 float32 数组
	features, err := ParseFloat32Array(frameResult.Payload)
	if err != nil {
		return nil, fmt.Errorf("parse float32 array: %w", err)
	}

	// 协议 §9.3: 维度校验
	if meta.Dimension > 0 && len(features) != meta.Dimension {
		return nil, fmt.Errorf("dimension mismatch: expected %d, got %d", meta.Dimension, len(features))
	}

	return features, nil
}

// VLMDescribe VLM 图片描述
func (m *ComputeManager) VLMDescribe(ctx context.Context, model ModelRef, imageData []byte, prompt string, maxTokens int) (*GenerationImageResult, error) {
	conn, err := m.getConn(ctx)
	if err != nil {
		return nil, fmt.Errorf("acquire compute conn: %w", err)
	}

	// 计算 SHA-256
	sha := fmt.Sprintf("%x", sha256.Sum256(imageData))

	// 协议 §9.2: request_id 由 BuildBinaryFrame(metadata.request_id) 写入
	// 用于在响应中比对, 防止连接池复用导致串包
	sentReqID := conn.GenerateRequestID()

	// 构建二进制帧
	metadataBytes, err := json.Marshal(map[string]interface{}{
		"kind":           "generation.image.input",
		"request_id":     sentReqID,
		"content_type":   "image/jpeg",
		"payload_length": len(imageData),
		"sha256":         sha,
		"model":          model,
		"prompt":         prompt,
		"language":       "zh-CN",
		"max_tokens":     maxTokens,
		"timeout_ms":     120000,
	})
	if err != nil {
		return nil, fmt.Errorf("marshal metadata: %w", err)
	}

	// 构建帧: u32be + metadata + payload
	frame := make([]byte, 4+len(metadataBytes)+len(imageData))
	binary.BigEndian.PutUint32(frame[:4], uint32(len(metadataBytes)))
	copy(frame[4:], metadataBytes)
	copy(frame[4+len(metadataBytes):], imageData)

	// 发送二进制帧
	if err := conn.SendBinary(ctx, frame); err != nil {
		return nil, fmt.Errorf("send binary frame: %w", err)
	}

	// 接收 JSON 响应
	respData, err := conn.Receive(ctx)
	if err != nil {
		return nil, fmt.Errorf("receive response: %w", err)
	}

	var resp Response
	if err := json.Unmarshal(respData, &resp); err != nil {
		return nil, fmt.Errorf("unmarshal response: %w", err)
	}

	if !resp.OK {
		var errResp ErrorInfo
		if resp.Error != nil {
			errResp = *resp.Error
		}
		return nil, fmt.Errorf("vlm.describe failed: %s - %s", errResp.Code, errResp.Message)
	}

	// 协议 §9.4: request_id 必须与发送的 request_id 完全一致, 防止连接池串包
	if resp.RequestID != sentReqID {
		return nil, fmt.Errorf("request_id mismatch: sent=%s, got=%s", sentReqID, resp.RequestID)
	}

	// 防御: resp.Result 可能为 nil (例如 Unavailable 错误时 ok=false, Result=null)
	if resp.Result == nil {
		return nil, fmt.Errorf("vlm.describe failed: result is null (server returned ok=false with no error detail)")
	}

	var result GenerationImageResult
	if err := json.Unmarshal(resp.Result, &result); err != nil {
		return nil, fmt.Errorf("unmarshal result: %w", err)
	}

	return &result, nil
}

// GenerationText LLM 文本生成
func (m *ComputeManager) GenerationText(ctx context.Context, model ModelRef, prompt string, maxTokens int) (*GenerationTextResult, error) {
	conn, err := m.getConn(ctx)
	if err != nil {
		return nil, fmt.Errorf("acquire compute conn: %w", err)
	}

	params := GenerationTextParams{
		Model:     model,
		Prompt:    prompt,
		MaxTokens: maxTokens,
		TimeoutMs: 120000,
	}

		req := Request{
			Type:      "request",
			Protocol:  Protocol,
			RequestID: conn.GenerateRequestID(),
			Method:    "generation.text",
		}
		if paramsBytes, err := json.Marshal(params); err != nil {
			return nil, fmt.Errorf("marshal generation.text params: %w", err)
		} else {
			req.Params = paramsBytes
		}

		// 发送请求
	if err := conn.Send(ctx, req); err != nil {
		return nil, fmt.Errorf("send generation.text: %w", err)
	}

	// 接收响应
	respData, err := conn.Receive(ctx)
	if err != nil {
		return nil, fmt.Errorf("receive response: %w", err)
	}

	var resp Response
	if err := json.Unmarshal(respData, &resp); err != nil {
		return nil, fmt.Errorf("unmarshal response: %w", err)
	}

	if !resp.OK {
		var errResp ErrorInfo
		if resp.Error != nil {
			errResp = *resp.Error
		}
		return nil, fmt.Errorf("generation.text failed: %s - %s", errResp.Code, errResp.Message)
	}

	// 协议 §9.5: request_id 必须与发送的 request_id 完全一致, 防止连接池串包
	if resp.RequestID != req.RequestID {
		return nil, fmt.Errorf("request_id mismatch: sent=%s, got=%s", req.RequestID, resp.RequestID)
	}

	var result GenerationTextResult
	if err := json.Unmarshal(resp.Result, &result); err != nil {
		return nil, fmt.Errorf("unmarshal result: %w", err)
	}

	return &result, nil
}
