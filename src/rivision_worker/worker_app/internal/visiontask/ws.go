/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    ws.go
 * @Package   :    visiontask
 * @Brief     :    vision-task WebSocket 底层连接封装: 拨号、握手、超时、ping/pong、读写循环与帧转发。
 * @Component :    Vision Task WebSocket Transport
 * @Backend   :    gorilla/websocket
 *
 *------------------------------------------------------------------------------
 */
package visiontask

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"math/rand"
	"reflect"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"
	"github.com/rs/zerolog"
)

// wsFrame 读取循环与上层之间的帧传输单元
type wsFrame struct {
	msgType int // websocket.TextMessage / websocket.BinaryMessage
	data    []byte
}

// wsConn WebSocket 连接
type wsConn struct {
	url    string
	name   string
	conn   *websocket.Conn
	readCh chan wsFrame
	stopCh chan struct{}
	doneCh chan struct{}

	isConnected atomic.Bool

	mu sync.RWMutex
	// writeSem 串行化所有底层 ws 写: WriteMessage + WriteControl (ping)
	// gorilla/websocket 不支持并发写, pingLoop 和业务 Send/ReceiveAny 后的写
	// 必须互斥, 否则运行约 30s 后会触发 concurrent write 错误.
	//
	// ★ P0 FIX (2026-11-03, bug #ws-write-deadlock-on-ping-timeout):
	//   原实现是裸 sync.Mutex, 存在两个致命缺陷:
	//     (1) Lock() 不感知 ctx —— 一旦 pingLoop 持锁做 WriteControl 且卡住,
	//         后续所有业务写 (Send/WriteMessage) 永久阻塞, ctx 的 deadline
	//         完全失效 ⇒ RPC 调用永远不返回 (实测: task.delete 挂死 120s+).
	//     (2) SetWriteDeadline 在【抢锁之前】调用 —— 抢锁等待期间时间流逝,
	//         真正开始写时 deadline 可能已过, 或反之 deadline 被后续操作覆盖.
	//   改为带缓冲 channel 的信号量: 抢锁可被 ctx.Done() 取消,
	//   且 deadline 在拿到锁【之后】才设置, 保证写操作本身受 ctx 约束.
	writeSem      chan struct{}
	closed        bool
	readDeadline  time.Duration
	writeDeadline time.Duration
	pingInterval  time.Duration

	// ★★★ 2026-11-03 关键 BUG FIX (bug #control-ws-response-stealing):
	//
	//   control 端点是**请求-响应**语义, 但底层实现是"发一帧收一帧"
	//   (SendAndReceive → Send + Receive), 而 readCh 是**单消费者队列**:
	//
	//     wsConn.readLoop ──► conn.readCh ──► 某个 Receive() 调用者
	//
	//   ⇒ 若两个 goroutine 同时发请求, 谁先 Receive 谁就可能拿到**对方的响应**
	//     (响应里带 request_id, 但旧实现根本不看) ⇒ 协议错乱 + 互相永久等待.
	//
	//   实测死锁 (2026-11-03 生产 SIGQUIT goroutine dump):
	//
	//     G1: epoch 回调 → ListTasks        (control RPC)
	//     G2: DeleteStream → WaitOperation  (control RPC)
	//     ⇒ G1 抢走 G2 的 operation.get 响应, G2 抢走 G1 的 task.list 响应
	//     ⇒ 双方都拿到"类型不对"的响应 → 解析失败或永久等待
	//
	//   修复: 按 **request_id** 做多路复用 (demultiplex):
	//     - 每个待响应请求注册一个 channel 到 pending map
	//     - readLoop 解析出 request_id, 投递到对应 channel
	//     - 没有匹配 (事件帧 / 未知 id) ⇒ 走 fallback 通道 (保持旧行为)
	//
	//   这样并发请求各自拿到自己的响应, 从根本上消除"抢响应"死锁.
	//
	// ★ pending 放在 wsConn (而不是 wsClient) 上, 因为:
	//   - readLoop 是 per-connection 的, 帧必须路由到**发出请求的那条连接**
	//   - 重连会换掉 conn, pending 也必须随之重置 (旧请求已经无意义)
	pendingMu   sync.Mutex
	pendingByID map[string]chan wsFrame
	// fallbackCh 存放"没有 pending 匹配"的帧 (事件流帧等).
	//
	// ★ 只用于 events/compute 端点; control 端点不设 fallback ⇒
	//   无主帧被丢弃并记 warn (control 不该收到无主帧).
	fallbackCh chan wsFrame

	log zerolog.Logger
}

// wsClient WebSocket 客户端
type wsClient struct {
	url      string
	endpoint Endpoint
	name     string
	log      zerolog.Logger

	conn  *wsConn
	mu    sync.RWMutex
	reqID atomic.Uint64

	onClose func()
	onError func(error)
}

// NewWSClient 创建 WebSocket 客户端
func NewWSClient(baseURL string, endpoint Endpoint, name string, log zerolog.Logger) *wsClient {
	return &wsClient{
		url:      baseURL + string(endpoint),
		endpoint: endpoint,
		name:     name,
		log:      log.With().Str("component", "ws").Str("endpoint", string(endpoint)).Logger(),
	}
}

// Connect 建立连接
func (c *wsClient) Connect(ctx context.Context) error {
	c.mu.Lock()
	defer c.mu.Unlock()

	if c.conn != nil && c.conn.isConnected.Load() {
		return nil
	}

	conn, err := c.newConn(ctx)
	if err != nil {
		return fmt.Errorf("connect to %s: %w", c.url, err)
	}

	c.conn = conn
	return nil
}

// newConn 创建新连接
func (c *wsClient) newConn(ctx context.Context) (*wsConn, error) {
	fullURL := c.url
	if len(fullURL) > 0 && fullURL[len(fullURL)-1] == '/' {
		fullURL = fullURL[:len(fullURL)-1]
	}

	dialer := websocket.Dialer{
		HandshakeTimeout: 10 * time.Second,
		ReadBufferSize:   4096,
		WriteBufferSize:  4096,
	}

	// 不要手动设置 Upgrade/Connection 头，gorilla/websocket 会自动添加
	conn, _, err := dialer.DialContext(ctx, fullURL, nil)
	if err != nil {
		return nil, fmt.Errorf("dial: %w", err)
	}

	wsConn := &wsConn{
		url:    fullURL,
		name:   c.name,
		conn:   conn,
		readCh: make(chan wsFrame, 256),
		stopCh: make(chan struct{}),
		doneCh: make(chan struct{}),
		// ★ P0 FIX (2026-11-03): 容量 1 的信号量, 等价于互斥锁, 但可被 ctx 取消.
		writeSem:      make(chan struct{}, 1),
		readDeadline:  10 * time.Minute,
		writeDeadline: 10 * time.Second,
		pingInterval:  20 * time.Second,
		log:           c.log,
	}

	// ★ 2026-11-03 (bug #control-ws-response-stealing):
	//   events / compute 端点是**单向流**: 事件帧没有对应的 pending 请求,
	//   必须走 fallback 通道供事件循环消费.
	//
	//   control 端点**不设** fallback: 它的每一帧都必须匹配某个 request_id,
	//   无主帧属于协议异常 ⇒ 丢弃并告警 (见 dispatchFrame).
	if c.endpoint != EndpointControl {
		wsConn.fallbackCh = wsConn.readCh
	}

	wsConn.isConnected.Store(true)

	go wsConn.readLoop()
	go wsConn.pingLoop()

	return wsConn, nil
}

// Disconnect 断开连接.
//
// ★ 修复死锁 (2026-11-03, bug #disconnect-deadlock-on-blocking-read):
//
//	原实现:
//	  c.conn.isConnected.Store(false)
//	  close(c.conn.stopCh)
//	  <-c.conn.doneCh          ← 阻塞等待 readLoop 退出
//	  c.conn = nil
//
//	问题: readLoop 阻塞在 conn.conn.NextReader() 时, **不会**检查 stopCh
//	(只有下一次 select 迭代才会看到), 而 stopCh 关闭本身不会中断
//	底层 TCP 读 ⇒ 若服务端保持连接但不再发数据, doneCh 永不关闭
//	⇒ Disconnect 永久阻塞.
//
//	在本次改动前, 该死锁在生产中表现为: compute 槽位重建时调用
//	ws.Disconnect() 卡死 ⇒ 整个重建流程挂起.
//
//	修复: 先关闭底层 gorilla 连接 (这会立刻让阻塞的 NextReader 返回错误),
//	readLoop 随即走到 error 分支执行 conn.conn.Close() 并 return,
//	从而 close(doneCh) ⇒ Disconnect 能正常返回.
func (c *wsClient) Disconnect() {
	c.mu.Lock()
	defer c.mu.Unlock()

	if c.conn == nil {
		return
	}

	c.conn.isConnected.Store(false)

	// 关闭 stopCh: 让 readLoop / pingLoop 在下一次 select 时退出.
	close(c.conn.stopCh)

	// 关闭底层连接: 打断阻塞在 NextReader() 的读操作.
	// (必须放在 close(stopCh) 之后, 且忽略错误 —— 连接可能已断)
	_ = c.conn.conn.Close()

	// 等待 readLoop 退出 (它会 defer close(doneCh)).
	// 加超时兜底: 即使 readLoop 因异常未退出, 也不能永久阻塞调用方.
	select {
	case <-c.conn.doneCh:
	case <-time.After(2 * time.Second):
	}

	c.conn = nil
}

// IsConnected 检查是否已连接
func (c *wsClient) IsConnected() bool {
	c.mu.RLock()
	defer c.mu.RUnlock()

	if c.conn == nil {
		return false
	}
	return c.conn.isConnected.Load()
}

// Send 发送 JSON 消息
func (c *wsClient) Send(ctx context.Context, req interface{}) error {
	c.mu.RLock()
	conn := c.conn
	c.mu.RUnlock()

	if conn == nil || !conn.isConnected.Load() {
		return fmt.Errorf("not connected")
	}

	data, err := json.Marshal(req)
	if err != nil {
		return fmt.Errorf("marshal request: %w", err)
	}

	return conn.writeText(ctx, data)
}

// SendBinary 发送二进制消息
func (c *wsClient) SendBinary(ctx context.Context, data []byte) error {
	c.mu.RLock()
	conn := c.conn
	c.mu.RUnlock()

	if conn == nil || !conn.isConnected.Load() {
		return fmt.Errorf("not connected")
	}

	return conn.writeBinary(ctx, data)
}

// Receive 接收消息 (兼容旧调用, 总是返回 data, 不再返回 msgType)
func (c *wsClient) Receive(ctx context.Context) ([]byte, error) {
	frame, err := c.receiveFrame(ctx)
	if err != nil {
		return nil, err
	}
	return frame.data, nil
}

// receiveFrame 接收一帧并保留 msgType (compute.go 需要根据 msgType 判断 text/binary)
//
// ★ P0 FIX (2026-11-03, bug #receive-hangs-on-dead-connection):
//
//	原实现只 select ctx.Done() 与 conn.readCh, 但**连接死亡时没人会关闭 readCh**:
//	  - readLoop 退出时没有 close(readCh) (它只 close(doneCh));
//	  - 连接被服务端关闭后, readLoop 走 error 分支 return, 此后 readCh 永远为空.
//
//	⇒ 任何在连接死亡前发出的请求, 其 Receive() 会**永久阻塞**在 <-conn.readCh
//	   (除非调用方自带 ctx 超时).
//
//	生产现场证据 (SIGQUIT goroutine dump):
//	  LeaseManager.Stop.func1()
//	    → wsClient.receiveFrame (ws.go:267)   ← 阻塞在这里
//	      → wsClient.Receive
//	        → EventManager.eventLoop
//	  Client.Reconnect 持 c.mu 调用 lease.Stop() → 死锁 ⇒ 永远无法重连.
//
//	修复: 同时等待 conn.doneCh (readLoop 退出时关闭) 与 conn.stopCh,
//	连接一死立刻返回错误, 不再挂死.
func (c *wsClient) receiveFrame(ctx context.Context) (wsFrame, error) {
	c.mu.RLock()
	conn := c.conn
	c.mu.RUnlock()

	if conn == nil {
		return wsFrame{}, fmt.Errorf("not connected")
	}

	select {
	case <-ctx.Done():
		return wsFrame{}, ctx.Err()
	case <-conn.doneCh:
		// readLoop 已退出 ⇒ 连接已死, 不会再有数据.
		return wsFrame{}, fmt.Errorf("connection closed: read loop exited")
	case <-conn.stopCh:
		return wsFrame{}, fmt.Errorf("connection closed: stopping")
	case frame, ok := <-conn.readCh:
		if !ok {
			return wsFrame{}, fmt.Errorf("connection closed")
		}
		return frame, nil
	}
}

// ReceiveAny 接收任意类型的消息, 直接使用 msgType 区分 text/binary
// 修复: 之前用 data[0] == '{' 判定 JSON 会把二进制帧的 \x7B 误识别为 text,
//
//	导致 embedding.text 实际收到的 binary_f32le 帧被判为 "got text".
func (c *wsClient) ReceiveAny(ctx context.Context) ([]byte, bool, error) {
	frame, err := c.receiveFrame(ctx)
	if err != nil {
		return nil, false, err
	}
	return frame.data, frame.msgType == websocket.TextMessage, nil
}

// SendAndReceive 发送并接收响应.
//
// ★★★ 2026-11-03 (bug #control-ws-response-stealing):
//
//   control 端点改成**按 request_id 精确匹配**响应.
//
//   原实现是 "Send → Receive" 的裸配对, 在并发 RPC 下会把别人的响应
//   当成自己的 (见 wsConn.pendingByID 的说明).
//
//   新流程:
//     1. 从 req 里取出 request_id
//     2. **先注册** pending channel, 再发送
//        (顺序很重要: 必须先注册, 否则响应可能在注册前就到了)
//     3. 等自己的 channel 收到帧
//     4. 注销 pending
//
//   若 req 里没有 request_id (理论上不该发生), 退回旧的裸配对行为.
func (c *wsClient) SendAndReceive(ctx context.Context, req interface{}, result interface{}) error {
	requestID := extractRequestID(req)

	conn, err := c.currentConn()
	if err != nil {
		return err
	}

	if requestID == "" {
		// 兼容路径: 没有 request_id 的请求走旧的裸配对.
		if err := c.Send(ctx, req); err != nil {
			return err
		}
		data, err := c.Receive(ctx)
		if err != nil {
			return err
		}
		return json.Unmarshal(data, result)
	}

	// 先注册再发送 (见上文注释).
	ch := conn.registerPending(requestID)
	defer conn.unregisterPending(requestID)

	if err := c.Send(ctx, req); err != nil {
		return err
	}

	frame, err := conn.awaitPending(ctx, requestID, ch)
	if err != nil {
		return err
	}

	return json.Unmarshal(frame.data, result)
}

// currentConn 取当前连接 (带 nil 检查).
func (c *wsClient) currentConn() (*wsConn, error) {
	c.mu.RLock()
	conn := c.conn
	c.mu.RUnlock()
	if conn == nil {
		return nil, fmt.Errorf("not connected")
	}
	return conn, nil
}

// extractRequestID 从任意请求结构里取出 request_id.
//
// 用反射而不是类型断言, 因为请求有多种形态
// (Request / HelloRequest / SubscribeRequest ...), 但都带 request_id 字段.
func extractRequestID(req interface{}) string {
	switch r := req.(type) {
	case Request:
		return r.RequestID
	case *Request:
		if r != nil {
			return r.RequestID
		}
		return ""
	case HelloRequest:
		return r.RequestID
	case *HelloRequest:
		if r != nil {
			return r.RequestID
		}
		return ""
	}

	// 兜底: 反射读 RequestID 字段.
	v := reflect.ValueOf(req)
	for v.Kind() == reflect.Ptr {
		if v.IsNil() {
			return ""
		}
		v = v.Elem()
	}
	if v.Kind() != reflect.Struct {
		return ""
	}
	f := v.FieldByName("RequestID")
	if f.IsValid() && f.Kind() == reflect.String {
		return f.String()
	}
	return ""
}

// registerPending 注册一个待响应请求, 返回其接收 channel.
func (conn *wsConn) registerPending(requestID string) chan wsFrame {
	ch := make(chan wsFrame, 1)
	conn.pendingMu.Lock()
	if conn.pendingByID == nil {
		conn.pendingByID = make(map[string]chan wsFrame)
	}
	conn.pendingByID[requestID] = ch
	conn.pendingMu.Unlock()
	return ch
}

// unregisterPending 注销待响应请求 (防止 map 无限增长).
func (conn *wsConn) unregisterPending(requestID string) {
	conn.pendingMu.Lock()
	delete(conn.pendingByID, requestID)
	conn.pendingMu.Unlock()
}

// awaitPending 等自己的响应帧.
//
// ★ 关键: 收到的帧**必须** request_id 匹配.
//   若不匹配, 说明服务端行为异常 → 报错, 而不是把别人的响应据为己有.
//
// ★★★ 2026-11-03 关键 BUG FIX (bug #pending-request-hangs-on-conn-death):
//
//   原实现只 select ctx.Done() 与 pending channel.
//   ⇒ **连接死亡时, pending 请求会一直等到 ctx 超时**.
//
//   后果 (生产实测): 60s 的 StartTask ctx 被白白耗尽, 流恢复延迟 60s+.
//
//   场景:
//     G1: startCreatedTask → task.start (control RPC) → awaitPending
//     G2: 重连流程 → control.Disconnect() → 底层 conn 关闭
//     ⇒ G1 的 pending 永远不会被投递 (readLoop 已退出)
//     ⇒ G1 干等到 ctx 超时 (60s) 才返回
//
//   修复: 同时等待 conn.doneCh (readLoop 退出时关闭) ⇒ 连接一死立刻返回错误.
func (conn *wsConn) awaitPending(ctx context.Context, requestID string, ch chan wsFrame) (wsFrame, error) {
	select {
	case <-ctx.Done():
		return wsFrame{}, fmt.Errorf("await response %s: %w", requestID, ctx.Err())
	case <-conn.doneCh:
		// 连接已死 ⇒ 该请求不可能再有响应.
		return wsFrame{}, fmt.Errorf("await response %s: connection closed", requestID)
	case <-conn.stopCh:
		return wsFrame{}, fmt.Errorf("await response %s: connection closed", requestID)
	case frame := <-ch:
		return frame, nil
	}
}

// dispatchFrame 把读到的帧路由到正确的接收者.
//
// ★ 核心: 按 request_id 精确匹配.
//   匹配到 ⇒ 投递给对应的 pending channel.
//   匹配不到 ⇒ 走 fallbackCh (事件帧 / 无 request_id 的帧).
//
// fallbackCh 为 nil 时 (control 端点) 丢弃该帧并记 warn ——
// 因为 control 端点不该收到无主帧.
func (conn *wsConn) dispatchFrame(frame wsFrame) {
	requestID := extractFrameRequestID(frame.data)

	if requestID != "" {
		conn.pendingMu.Lock()
		ch, ok := conn.pendingByID[requestID]
		if ok {
			delete(conn.pendingByID, requestID)
		}
		conn.pendingMu.Unlock()
		if ok {
			select {
			case ch <- frame:
			default:
				// 接收方已超时退出; 丢弃即可.
			}
			return
		}
	}

	// 无匹配 → fallback.
	conn.pendingMu.Lock()
	fb := conn.fallbackCh
	conn.pendingMu.Unlock()
	if fb == nil {
		conn.log.Warn().Str("request_id", requestID).
			Msg("dispatchFrame: unmatched frame dropped (no pending request and no fallback channel)")
		return
	}
	select {
	case fb <- frame:
	default:
		conn.log.Warn().Str("request_id", requestID).
			Msg("dispatchFrame: fallback channel full; frame dropped")
	}
}

// extractFrameRequestID 从帧数据里解析 request_id.
//
// 只解析出 request_id 字段 (不完整反序列化), 性能开销小.
func extractFrameRequestID(data []byte) string {
	var probe struct {
		RequestID string `json:"request_id"`
	}
	if err := json.Unmarshal(data, &probe); err != nil {
		return ""
	}
	return probe.RequestID
}

// SetOnClose 设置关闭回调
func (c *wsClient) SetOnClose(f func()) {
	c.onClose = f
}

// SetOnError 设置错误回调
func (c *wsClient) SetOnError(f func(error)) {
	c.onError = f
}

// GenerateRequestID 生成请求 ID
func (c *wsClient) GenerateRequestID() string {
	return fmt.Sprintf("req-%d-%d", time.Now().UnixMilli(), c.reqID.Add(1))
}

// acquireWrite 串行化地获取 ws 写权限, 且等待过程可被 ctx 取消.
//
// ★ P0 FIX (2026-11-03, bug #ws-write-deadlock-on-ping-timeout):
//
//	原实现用裸 sync.Mutex.Lock(), 一旦 pingLoop 持锁卡住, 业务写永久阻塞
//	(ctx deadline 失效). 这里用容量 1 的 channel 做可取消的信号量.
//
//	返回 ctx.Err() 表示等待写锁期间 ctx 已取消 (超时/取消).
func (conn *wsConn) acquireWrite(ctx context.Context) error {
	// ★ 先显式检查连接状态: 否则 select 在"锁空闲 + 连接已关闭"时会随机
	//   命中 send 或 stopCh 分支, 行为不确定 (实测: 测试捕获到该不确定性).
	//   语义上连接已关闭时不应再获取写权限.
	select {
	case <-conn.stopCh:
		return fmt.Errorf("connection closed")
	default:
	}

	select {
	case conn.writeSem <- struct{}{}:
		return nil
	case <-ctx.Done():
		return fmt.Errorf("acquire write lock: %w", ctx.Err())
	case <-conn.stopCh:
		return fmt.Errorf("connection closed")
	}
}

// releaseWrite 释放写权限.
func (conn *wsConn) releaseWrite() {
	select {
	case <-conn.writeSem:
	default:
	}
}

// writeText 写入文本消息
func (conn *wsConn) writeText(ctx context.Context, data []byte) error {
	conn.mu.RLock()
	closed := conn.closed
	conn.mu.RUnlock()

	if closed {
		return fmt.Errorf("connection closed")
	}

	// ★ P0 FIX (2026-11-03): 先抢锁 (可被 ctx 取消), 拿到锁后再设置 deadline.
	//   原因: SetWriteDeadline 是对底层连接的全局设置, 若在抢锁前设置,
	//   抢锁等待期间 deadline 可能已过期; 放在拿锁之后才能保证
	//   "本次写操作" 的 deadline 准确.
	if err := conn.acquireWrite(ctx); err != nil {
		return err
	}
	defer conn.releaseWrite()

	// 使用 ctx 控制的 deadline
	if deadline, ok := ctx.Deadline(); ok {
		_ = conn.conn.SetWriteDeadline(deadline)
	} else {
		_ = conn.conn.SetWriteDeadline(time.Now().Add(conn.writeDeadline))
	}
	err := conn.conn.WriteMessage(websocket.TextMessage, data)
	if err != nil {
		conn.isConnected.Store(false)
		return fmt.Errorf("write: %w", err)
	}
	return nil
}

// writeBinary 写入二进制消息
func (conn *wsConn) writeBinary(ctx context.Context, data []byte) error {
	conn.mu.RLock()
	closed := conn.closed
	conn.mu.RUnlock()

	if closed {
		return fmt.Errorf("connection closed")
	}

	// ★ P0 FIX (2026-11-03): 同 writeText —— 可取消抢锁 + 拿锁后设 deadline.
	if err := conn.acquireWrite(ctx); err != nil {
		return err
	}
	defer conn.releaseWrite()

	if deadline, ok := ctx.Deadline(); ok {
		_ = conn.conn.SetWriteDeadline(deadline)
	} else {
		_ = conn.conn.SetWriteDeadline(time.Now().Add(conn.writeDeadline))
	}
	err := conn.conn.WriteMessage(websocket.BinaryMessage, data)
	if err != nil {
		conn.isConnected.Store(false)
		return fmt.Errorf("write: %w", err)
	}
	return nil
}

// readLoop 读取循环
func (conn *wsConn) readLoop() {
	defer close(conn.doneCh)
	defer conn.isConnected.Store(false)

	conn.conn.SetReadLimit(16 * 1024 * 1024) // 16MB
	conn.conn.SetReadDeadline(time.Now().Add(conn.readDeadline))
	conn.conn.SetPongHandler(func(string) error {
		conn.conn.SetReadDeadline(time.Now().Add(conn.readDeadline))
		return nil
	})

	for {
		select {
		case <-conn.stopCh:
			conn.conn.Close()
			return
		default:
		}

		msgType, reader, err := conn.conn.NextReader()
		if err != nil {
			conn.log.Error().Err(err).Msg("read loop error")
			conn.conn.Close()
			return
		}

		data, err := io.ReadAll(reader)
		if err != nil {
			conn.log.Error().Err(err).Msg("read message error")
			conn.conn.Close()
			return
		}

		// 心跳消息由 gorilla/websocket 自动处理
		if msgType == websocket.PongMessage {
			continue
		}

		// ★ 2026-11-03 (bug #control-ws-response-stealing):
		//   按 request_id 路由到对应的等待者 (多路复用).
		//   无匹配者时走 fallback (事件帧) 或被丢弃 (control 端点).
		conn.dispatchFrame(wsFrame{msgType: msgType, data: data})
		conn.conn.SetReadDeadline(time.Now().Add(conn.readDeadline))
	}
}

// pingLoop Ping 循环
func (conn *wsConn) pingLoop() {
	ticker := time.NewTicker(conn.pingInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ticker.C:
			conn.mu.RLock()
			closed := conn.closed
			conn.mu.RUnlock()

			if closed {
				return
			}

			// ★ P0 FIX (2026-11-03, bug #ws-write-deadlock-on-ping-timeout):
			//   原实现: conn.writeMu.Lock() 无 ctx 感知.
			//   若上一次业务写因网络半死卡在 WriteMessage (持有 gorilla 内部写锁),
			//   这里会永久阻塞 → ping 停止 → 连接静默僵死 →
			//   后续所有 RPC (task.delete 等) 一起挂死, 且 ctx deadline 完全失效.
			//
			//   修复: 用带超时的 ctx 抢锁; 抢不到就跳过本轮 ping (而不是卡死),
			//   让后续 tick 有机会重试.
			pingCtx, cancel := context.WithTimeout(context.Background(), conn.writeDeadline)
			if err := conn.acquireWrite(pingCtx); err != nil {
				cancel()
				// 抢不到锁说明有写操作正在进行 (可能已卡住), 记一次警告便于诊断,
				// 但**不 return** —— 让下一轮 tick 继续尝试.
				conn.log.Warn().Err(err).Msg("ping skipped: write lock busy")
				continue
			}

			// 与 writeText/writeBinary 互斥, 避免并发触发 gorilla/websocket
			// "concurrent write to websocket connection" 错误.
			// deadline 独立取 conn.writeDeadline, 不受业务 ctx 影响 (心跳必须能发出去).
			err := conn.conn.WriteControl(websocket.PingMessage, nil, time.Now().Add(conn.writeDeadline))
			conn.releaseWrite()
			cancel()
			if err != nil {
				conn.log.Error().Err(err).Msg("ping error")
				return
			}
		case <-conn.stopCh:
			return
		}
	}
}

// generateNonce 生成随机 nonce
func generateNonce() string {
	b := make([]byte, 16)
	rand.Read(b)
	return fmt.Sprintf("%x", b)
}

// BinaryFrame 二进制帧解析器
type BinaryFrame struct {
	MetadataLen uint32
	Metadata    json.RawMessage
	Payload     []byte
}

// ParseBinaryFrame 解析二进制帧
// 格式: u32be (metadata_len) + metadata JSON + payload
func ParseBinaryFrame(data []byte) (*BinaryFrame, error) {
	if len(data) < 4 {
		return nil, fmt.Errorf("data too short: %d bytes", len(data))
	}

	metadataLen := binary.BigEndian.Uint32(data[:4])
	if len(data) < 4+int(metadataLen) {
		return nil, fmt.Errorf("data too short for metadata: need %d, got %d", metadataLen, len(data)-4)
	}

	frame := &BinaryFrame{
		MetadataLen: metadataLen,
		Metadata:    json.RawMessage(data[4 : 4+metadataLen]),
		Payload:     data[4+metadataLen:],
	}

	return frame, nil
}

// BuildBinaryFrame 构建二进制帧
func BuildBinaryFrame(metadata interface{}, payload []byte) ([]byte, error) {
	metadataBytes, err := json.Marshal(metadata)
	if err != nil {
		return nil, fmt.Errorf("marshal metadata: %w", err)
	}

	frame := make([]byte, 4+len(metadataBytes)+len(payload))
	binary.BigEndian.PutUint32(frame[:4], uint32(len(metadataBytes)))
	copy(frame[4:], metadataBytes)
	copy(frame[4+len(metadataBytes):], payload)

	return frame, nil
}

// VerifySHA256 验证 SHA-256
func VerifySHA256(data []byte, expected string) error {
	hash := sha256.Sum256(data)
	actual := fmt.Sprintf("%x", hash)
	if actual != expected {
		return fmt.Errorf("SHA-256 mismatch: expected %s, got %s", expected, actual)
	}
	return nil
}

// ComputeSHA256 计算 SHA-256
func ComputeSHA256(data []byte) string {
	hash := sha256.Sum256(data)
	return fmt.Sprintf("%x", hash)
}

// ParseFloat32Array 解析 float32 数组 (little-endian)
func ParseFloat32Array(data []byte) ([]float32, error) {
	if len(data)%4 != 0 {
		return nil, fmt.Errorf("data length not aligned to 4 bytes: %d", len(data))
	}

	result := make([]float32, len(data)/4)
	for i := range result {
		bits := binary.LittleEndian.Uint32(data[i*4 : (i+1)*4])
		result[i] = math.Float32frombits(bits)
	}

	return result, nil
}

// BufferPool 缓冲区池
type BufferPool struct {
	pool sync.Pool
}

// NewBufferPool 创建缓冲区池
func NewBufferPool() *BufferPool {
	return &BufferPool{
		pool: sync.Pool{
			New: func() interface{} {
				return &bytes.Buffer{}
			},
		},
	}
}

// Get 获取缓冲区
func (p *BufferPool) Get() *bytes.Buffer {
	buf := p.pool.Get().(*bytes.Buffer)
	buf.Reset()
	return buf
}

// Put 归还缓冲区
func (p *BufferPool) Put(buf *bytes.Buffer) {
	p.pool.Put(buf)
}
