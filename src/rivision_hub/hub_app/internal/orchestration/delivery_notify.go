/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    delivery_notify.go
 * @Brief     :    Phase4 投递器 → 通知引擎的桥接 (生产实现).
 * @History   :
 *    2026-10-28 Initial: Phase 4
    10| *------------------------------------------------------------------------------
*/

package orchestration

import (
	"context"
	"fmt"
	"strings"

	"github.com/rivision/rivision_hub/hub_app/internal/notify"
)

// NotifySender 把 DeliveryPolicy 投到通知引擎 (生产实现).
//
// ★ 为什么用 notify.Engine 而不是直接调 email/slack/webhook:
//
//	通知引擎已经实现了: 优先级队列 / 限流 / 去重 / 多通道路由 / 失败重试.
//	绕过它 = 重新实现一遍 —— 且丢掉限流 (会被用户投诉).
//
// ★ 诚实三态的映射:
//
//	notify.SendSync 返回 NotificationResult, 其 Success 语义:
//	  - Success=true  ⇒ OutcomeDone
//	  - Success=false ⇒ 看 Message: 明确失败 ⇒ OutcomeNotDelivered;
//	                    超时/未知 ⇒ OutcomeUnknown.
type NotifySender struct {
	// Engine 通知引擎.
	Engine *notify.NotificationEngine
	// DefaultChannel 默认通道 (无收件人时的兜底).
	DefaultChannel notify.Channel
}

// NewNotifySender 构造 NotifySender.
func NewNotifySender(engine *notify.NotificationEngine) *NotifySender {
	return &NotifySender{Engine: engine, DefaultChannel: notify.ChannelApp}
}

// Send 实现 DeliverySender.
func (s *NotifySender) Send(ctx context.Context, p *DeliveryPolicy) (string, Outcome, error) {
	if s == nil || s.Engine == nil {
		return "", OutcomeNotDelivered, fmt.Errorf("orchestration: notification engine unavailable")
	}
	recipient := ""
	if len(p.Recipients) > 0 {
		recipient = p.Recipients[0]
	}
	if recipient == "" {
		// 没有收件人 ⇒ 明确未送达 (不是 unknown).
		return "", OutcomeNotDelivered, fmt.Errorf("orchestration: delivery has no recipients")
	}
	n := &notify.Notification{
		ID:       p.IdempotencyKey,
		UserID:   recipient,
		Title:    p.Title,
		Body:     p.Body,
		Channel:  s.DefaultChannel,
		Priority: notify.PriorityMedium,
		Data: map[string]interface{}{
			"task_id":     p.TaskID,
			"recipe":      p.RecipeName,
			"channel":     string(p.Channel),
			"outputs":     p.Outputs,
			"idempotency": p.IdempotencyKey,
		},
	}
	// SOP 卡随通知一起投 (前端按 data.sop 渲染操作流程卡).
	if p.SOP != nil {
		n.Data["sop"] = p.SOP
	}
	res := s.Engine.SendSync(n)
	if res == nil {
		return "", OutcomeUnknown, fmt.Errorf("orchestration: notify returned nil result")
	}
	if res.Success {
		return res.NotificationID, OutcomeDone, nil
	}
	msg := res.Message
	if msg == "" {
		msg = "notification delivery failed"
	}
	// 明确失败 ⇒ 未送达; 但"超时"这类措辞 ⇒ 不确定.
	if strings.Contains(msg, "timeout") || strings.Contains(msg, "deadline") {
		return res.NotificationID, OutcomeUnknown, fmt.Errorf("%s", msg)
	}
	return res.NotificationID, OutcomeNotDelivered, fmt.Errorf("%s", msg)
}

// InMemorySender 是内存投递器 (测试/演练).
//
// ★ 它**真的**记录投递内容 —— 因为 Phase4 的验收点是
// "SOP 卡 + 结论确实到了用户那里", 用 no-op sender 验收不了这一点.
type InMemorySender struct {
	// Sent 记录已投递的消息.
	Sent []*DeliveryPolicy
	// Outcome 模拟的投递结果.
	Outcome Outcome
	// Err 模拟的错误.
	Err error
}

// Send 实现 DeliverySender.
func (s *InMemorySender) Send(ctx context.Context, p *DeliveryPolicy) (string, Outcome, error) {
	s.Sent = append(s.Sent, p)
	outcome := s.Outcome
	if outcome == OutcomeDone && s.Err == nil {
		outcome = OutcomeDone
	} else if outcome == OutcomeDone && s.Err != nil {
		outcome = OutcomeNotDelivered
	}
	return "inmem-" + strings.TrimSpace(p.IdempotencyKey), outcome, s.Err
}
