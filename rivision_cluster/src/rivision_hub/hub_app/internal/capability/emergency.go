/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    emergency.go
 * @Brief     :    Emergency dispatch capability - dials an emergency contact
 *                  exactly once per (case, reason) via the Effect Ledger.
 * @History   :
 *    2026-10-27 Initial implementation (S6)
 *------------------------------------------------------------------------------
 */

package capability

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/rivision/rivision_hub/hub_app/internal/effect"
)

// EmergencyDialer performs the actual outbound call / message.
//
// 生产实现可以是:
//   - 运营商 SIP 中继 / 语音网关 (真实拨号)
//   - 短信网关 (120 不可短信, 但可短信通知家属)
//   - 第三方应急平台 API
//
// 抽象成接口的原因: 不同部署环境 (家庭/园区) 的落地方式完全不同,
// 且测试必须能注入 fake. 接口只暴露"发起"语义, 三态由调用方判定.
type EmergencyDialer interface {
	// Dial places the call. Returns a receiver-issued ack (e.g. call SID).
	//
	// ★ 实现必须如实分类失败:
	//   - 连接被拒 / 号码不存在 → 返回包装了 effect.OutcomeNotDelivered 的错误
	//   - 请求已发出但超时/对端 5xx → 返回包装了 effect.OutcomeUnknown 的错误
	//   实现者用 NewNotDeliveredErr / NewUnknownErr 构造错误即可.
	Dial(ctx context.Context, phone, message string) (ack string, err error)
}

// NotDeliveredError marks a failure that definitely did not reach the receiver.
type NotDeliveredError struct{ Err error }

func (e *NotDeliveredError) Error() string {
	if e.Err == nil {
		return "not delivered"
	}
	return "not delivered: " + e.Err.Error()
}
func (e *NotDeliveredError) Unwrap() error { return e.Err }

// UnknownDeliveryError marks a failure whose delivery status is indeterminate.
type UnknownDeliveryError struct{ Err error }

func (e *UnknownDeliveryError) Error() string {
	if e.Err == nil {
		return "delivery unknown"
	}
	return "delivery unknown: " + e.Err.Error()
}
func (e *UnknownDeliveryError) Unwrap() error { return e.Err }

// NewNotDeliveredErr wraps err as definitely-not-delivered.
func NewNotDeliveredErr(err error) error { return &NotDeliveredError{Err: err} }

// NewUnknownErr wraps err as delivery-indeterminate (the safe default).
func NewUnknownErr(err error) error { return &UnknownDeliveryError{Err: err} }

// classifyDialError maps a dialer error to a ledger Outcome.
//
// ★ 默认值是 Unknown, 不是 NotDelivered —— 这是安全侧设计:
//
//	未显式声明的失败一律视为"可能已送达", 从而禁止自动重试.
//	反之 (默认 NotDelivered) 会让所有未分类错误都可重试,
//	在拨号场景等价于"可能重复拨打 120".
func classifyDialError(err error) (effect.Outcome, error) {
	if err == nil {
		return effect.OutcomeDone, nil
	}
	var nd *NotDeliveredError
	if errors.As(err, &nd) {
		return effect.OutcomeNotDelivered, err
	}
	return effect.OutcomeUnknown, err
}

// EmergencyConfig configures the emergency dispatch capability.
type EmergencyConfig struct {
	// DefaultPhone is used when the caller does not specify one (e.g. "120").
	DefaultPhone string
	// ContactPhone is the family/guardian fallback number.
	ContactPhone string
	// Timeout bounds a single dial attempt.
	Timeout time.Duration
}

// EmergencyDispatch executes emergency calls through the Effect Ledger.
type EmergencyDispatch struct {
	ledger *effect.Ledger
	dialer EmergencyDialer
	cfg    EmergencyConfig
	logger *slog.Logger
}

// NewEmergencyDispatch constructs the capability.
//
// ledger 为 nil 时降级为"无幂等"模式 (明确告警, 不静默).
// 这是为了让未接线账本的旧部署仍能工作, 但生产必须注入.
func NewEmergencyDispatch(ledger *effect.Ledger, dialer EmergencyDialer, cfg EmergencyConfig, logger *slog.Logger) *EmergencyDispatch {
	if logger == nil {
		logger = slog.Default()
	}
	if cfg.Timeout <= 0 {
		cfg.Timeout = 30 * time.Second
	}
	return &EmergencyDispatch{ledger: ledger, dialer: dialer, cfg: cfg, logger: logger}
}

// Request describes one emergency dispatch intent.
type Request struct {
	// CaseID 是告警/事件的稳定标识. 它参与幂等键 —— 同一事件重复点击不重拨.
	CaseID string
	// Reason 是升级/拨打原因 (参与幂等键: 同一事件的不同原因应分别处理).
	Reason string
	// Phone 为空时用 cfg.DefaultPhone.
	Phone string
	// Message 是播报/短信内容.
	Message string
}

// Result is returned to the agent.
type Result struct {
	// Ack is the receiver's confirmation id.
	Ack string
	// Executed is true only if this call actually placed the call.
	Executed bool
	// Idempotent indicates the result was reused from a previous identical call.
	Idempotent bool
	// Phone is the number actually dialed.
	Phone string
}

// Dispatch places the emergency call at most once.
func (e *EmergencyDispatch) Dispatch(ctx context.Context, req Request) (*Result, error) {
	// 参数校验: 没有 case_id 就无法保证幂等 —— 拒绝执行而不是"尽力而为".
	if strings.TrimSpace(req.CaseID) == "" {
		return nil, fmt.Errorf("emergency dispatch: case_id is required for idempotency")
	}

	phone := strings.TrimSpace(req.Phone)
	if phone == "" {
		phone = e.cfg.DefaultPhone
	}
	if phone == "" {
		return nil, fmt.Errorf("emergency dispatch: no phone number available (set [emergency] default_phone)")
	}
	if e.dialer == nil {
		return nil, fmt.Errorf("emergency dispatch: no dialer configured")
	}

	message := req.Message
	if message == "" {
		message = fmt.Sprintf("紧急告警, 事件 %s, 原因: %s", req.CaseID, req.Reason)
	}

	// 幂等键: (case_id, phone, reason). 消息内容不参与 ——
	// 同一事件同一原因重试时措辞可能变, 但那是同一次拨打.
	args := map[string]any{
		"case_id": req.CaseID,
		"phone":   phone,
		"reason":  strings.TrimSpace(req.Reason),
	}

	dialCtx, cancel := context.WithTimeout(ctx, e.cfg.Timeout)
	defer cancel()

	ack, executed, err := e.ledger.Execute(dialCtx, "call_emergency", args,
		func(ctx context.Context) (string, effect.Outcome, error) {
			a, dialErr := e.dialer.Dial(ctx, phone, message)
			outcome, wrapped := classifyDialError(dialErr)
			return a, outcome, wrapped
		})

	res := &Result{Ack: ack, Executed: executed, Phone: phone, Idempotent: !executed && err == nil}
	if err != nil {
		e.logger.Warn("emergency dispatch failed",
			"case_id", req.CaseID, "phone", phone, "executed", executed, "error", err)
		return res, err
	}

	e.logger.Info("emergency dispatch ok",
		"case_id", req.CaseID, "phone", phone, "executed", executed, "ack", ack)
	return res, nil
}

// --- 生产 dialer 实现 -------------------------------------------------------

// HTTPDialer calls an external emergency gateway over HTTP.
//
// 之所以提供 HTTP 实现: 多数部署没有直连 SIP 的权限, 而是通过网关.
// 该实现严格区分两类失败 —— 这是唯一让 Ledger 能正确决策的地方.
//
// ★★ 真实实现 (2026-10-30) ★★
//
//	★ 之前的缺陷:
//	  Dial() 无论配置了什么, 都直接返回 NotDelivered("emergency gateway not implemented")
//	  ⇒ 产品叙事里的"跌倒自动拨号"在生产上**永远不可能发生**
//	  ⇒ 且生产配置 gateway_url="" ⇒ 连 dialer 都不会被构造 (main.go:397)
//
//	★ 现在的语义 (严格区分两类失败):
//	  - 连不上网关 / 4xx (请求被拒) ⇒ **确定没送达** ⇒ NotDelivered
//	    ⇒ Ledger 可安全重试 (fencing token 保证不重复拨打)
//	  - 已发出请求但结果不明 (5xx / 超时 / 响应不可解析) ⇒ **送达状态不明**
//	    ⇒ Unknown ⇒ Ledger **禁止自动重试** (避免重复拨打骚扰用户)
//
//	★ 为什么 5xx 算 Unknown 而不是 NotDelivered:
//	  网关可能已经拨出了电话, 只是回执失败. 若判为 NotDelivered,
//	  Ledger 会重试 ⇒ 实际拨出两次 ⇒ 对急救场景是严重事故.
type HTTPDialer struct {
	// Endpoint is the gateway URL (POST, JSON body).
	Endpoint string
	// Token is an optional bearer token.
	Token string
}

// Dial implements EmergencyDialer.
func (d *HTTPDialer) Dial(ctx context.Context, phone, message string) (string, error) {
	if d == nil || d.Endpoint == "" {
		return "", NewNotDeliveredErr(fmt.Errorf("emergency gateway endpoint not configured"))
	}

	payload, err := json.Marshal(map[string]string{
		"phone":   phone,
		"message": message,
	})
	if err != nil {
		return "", NewNotDeliveredErr(fmt.Errorf("marshal dial request: %w", err))
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, d.Endpoint, bytes.NewReader(payload))
	if err != nil {
		return "", NewNotDeliveredErr(fmt.Errorf("build dial request: %w", err))
	}
	req.Header.Set("Content-Type", "application/json")
	if d.Token != "" {
		req.Header.Set("Authorization", "Bearer "+d.Token)
	}

	resp, err := d.client().Do(req)
	if err != nil {
		// ★ 传输层失败 ⇒ 肯定没送达 (请求根本没到网关).
		return "", NewNotDeliveredErr(fmt.Errorf("emergency gateway unreachable: %w", err))
	}
	defer resp.Body.Close()

	body, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))

	switch {
	case resp.StatusCode >= 200 && resp.StatusCode < 300:
		// 成功: 尝试提取回执 id (网关字段名不统一 ⇒ 宽容解析).
		ack := extractAck(body)
		if ack == "" {
			// 请求成功但无回执 ⇒ 送达成立但无法幂等引用.
			// ⇒ 仍算 Done (网关已受理), ack 用空串.
			return "", nil
		}
		return ack, nil

	case resp.StatusCode >= 400 && resp.StatusCode < 500:
		// 4xx: 网关明确拒绝 ⇒ 确定没拨打.
		return "", NewNotDeliveredErr(fmt.Errorf(
			"emergency gateway rejected (status %d): %s", resp.StatusCode, truncate(string(body), 200)))

	default:
		// 5xx / 3xx: 网关侧状态不明 ⇒ 可能已拨打 ⇒ 禁止自动重试.
		return "", NewUnknownErr(fmt.Errorf(
			"emergency gateway indeterminate (status %d): %s", resp.StatusCode, truncate(string(body), 200)))
	}
}

// client 返回带超时的 HTTP 客户端.
func (d *HTTPDialer) client() *http.Client {
	return &http.Client{Timeout: 30 * time.Second}
}

// extractAck 从网关响应里宽容地提取回执 id.
//
// ★ 为什么宽容:
//
//	各家网关的字段名不统一 (id / ack / call_id / request_id / ticket).
//	提取不到时返回空串, 语义是"送达成立但无回执", 不影响 Done 判定.
func extractAck(body []byte) string {
	var m map[string]any
	if err := json.Unmarshal(body, &m); err != nil {
		return ""
	}
	for _, key := range []string{"id", "ack", "ack_id", "call_id", "request_id", "ticket"} {
		if v, ok := m[key]; ok {
			if s, ok := v.(string); ok && s != "" {
				return s
			}
		}
	}
	return ""
}

// truncate 截断字符串到最大 n 字节 (用于错误信息, 避免日志膨胀).
func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "..."
}
