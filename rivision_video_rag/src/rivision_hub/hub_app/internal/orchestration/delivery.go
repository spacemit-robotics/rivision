/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    delivery.go
 * @Brief     :    Phase4 投递策略 —— 把 Task 结果变成"人可执行的交付物".
 * @History   :
 *    2026-10-28 Initial: Phase 4
    10| *------------------------------------------------------------------------------
*/

package orchestration

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/rivision/rivision_hub/hub_app/internal/scope"
)

// DeliveryChannel 是投递通道 (Phase 4).
type DeliveryChannel string

const (
	// DeliveryNone 不投递 (只留档).
	DeliveryNone DeliveryChannel = "none"
	// DeliverySSE 通过 SSE 推给前端 (契约 §7.3 task_done / sop).
	DeliverySSE DeliveryChannel = "sse"
	// DeliveryNotify 通过通知引擎投递 (站内/邮件/ webhook).
	DeliveryNotify DeliveryChannel = "notify"
	// DeliveryWS 通过 WebSocket 广播 (契约 §7.4).
	DeliveryWS DeliveryChannel = "ws"
)

// DeliveryPolicy 是投递策略 (Phase 4).
//
// ★ 为什么要显式建模"投递"而不是在任务成功时顺手发个通知:
//
//  1. **幂等**: 投递是**不可逆副作用** —— 重复发短信会骚扰用户.
//     必须有稳定的幂等键 (task_id + channel) 才能保证"只发一次".
//  2. **可审计**: 投递记录要能回答"这条结果发给谁了? 发了没?".
//  3. **可补偿**: 投递失败/误投要能撤销 (补偿台账 §4.2).
//  4. **分渠道**: 同一结果, 站内通知与 SSE 推送的语义不同 ——
//     SSE 是"给正在看的人", notify 是"给该知道的人".
type DeliveryPolicy struct {
	// TaskID 关联的任务.
	TaskID string `json:"task_id"`
	// Channel 投递通道.
	Channel DeliveryChannel `json:"channel"`
	// Recipients 收件人 (user_id 列表; notify 通道用).
	Recipients []string `json:"recipients"`
	// Title 标题 (SOP 卡 = "操作流程: 进店顾客跟进").
	Title string `json:"title"`
	// Body 正文.
	Body string `json:"body"`
	// SOP 是要附带给人看的操作流程卡 (目标 3 的落点).
	SOP *RecipeSOP `json:"sop,omitempty"`
	// RecipeName 来源 Recipe 名 (卡片上显示).
	RecipeName string `json:"recipe_name"`
	// Outputs 任务输出 (进 Data).
	Outputs map[string]any `json:"outputs,omitempty"`
	// IdempotencyKey 幂等键 (稳定 ⇒ 同任务同渠道只投递一次).
	IdempotencyKey string `json:"idempotency_key"`
	// CreatedAt.
	CreatedAt int64 `json:"created_at"`
}

// DeliveryResult 是投递结果.
type DeliveryResult struct {
	// Channel 通道.
	Channel DeliveryChannel `json:"channel"`
	// Delivered 是否已送达.
	Delivered bool `json:"delivered"`
	// Deduplicated 命中幂等 (之前已投过, 本次未重复投递).
	Deduplicated bool `json:"deduplicated"`
	// Ack 通道回执.
	Ack string `json:"ack"`
	// Error 失败原因.
	Error string `json:"error"`
	// DurationMs 耗时.
	DurationMs int64 `json:"duration_ms"`
}

// DeliverySender 是投递执行器 (Phase 4).
//
// ★ 为什么用接口而不是直接依赖 notify.Engine:
//
//	编排层 core 必须保持**可单测** —— 单测不该拉起真实通知引擎.
//	生产实现 NotifierSender 桥接 notify.Engine;
//	单测用 DeliverySenderFunc.
type DeliverySender interface {
	// Send 投递一条.
	//
	// 返回的 outcome 必须是**诚实三态** (与 effect.Outcome 同构):
	//   - OutcomeDone: 对方已确认收到;
	//   - OutcomeNotDelivered: 确定没送到 (可安全重试);
	//   - OutcomeUnknown: 可能已送到 (禁止自动重试).
	Send(ctx context.Context, p *DeliveryPolicy) (ack string, outcome Outcome, err error)
}

// DeliverySenderFunc 是函数式 DeliverySender.
type DeliverySenderFunc func(ctx context.Context, p *DeliveryPolicy) (string, Outcome, error)

// Send 实现 DeliverySender.
func (f DeliverySenderFunc) Send(ctx context.Context, p *DeliveryPolicy) (string, Outcome, error) {
	return f(ctx, p)
}

// DeliveryStore 是投递记录持久化接口 (Phase 4).
//
// ★ 为什么要单独的 store 而不是复用 tasks.outputs:
//
//	投递是**副作用**, 它的幂等性/审计性/补偿性与任务执行状态**正交**.
//	塞进 tasks 会让 "任务状态" 与 "投递状态" 互相污染 ——
//	例如"任务成功但投递失败"在 tasks 表里无法表达.
type DeliveryStore interface {
	// RecordDelivery 登记一次投递尝试 (幂等: 同 idempotency_key 覆盖).
	RecordDelivery(ctx context.Context, d *DeliveryRecord) error
	// GetDelivery 按幂等键取投递记录 (不存在 ⇒ nil, nil).
	GetDelivery(ctx context.Context, idempotencyKey string) (*DeliveryRecord, error)
	// ListDeliveries 列出某任务的投递记录.
	ListDeliveries(ctx context.Context, taskID string) ([]*DeliveryRecord, error)
}

// DeliveryRecord 是投递记录 (Phase 4).
type DeliveryRecord struct {
	// IdempotencyKey 幂等键.
	IdempotencyKey string `json:"idempotency_key"`
	// TaskID 关联任务.
	TaskID string `json:"task_id"`
	// Channel 通道.
	Channel DeliveryChannel `json:"channel"`
	// Recipients 收件人.
	Recipients []string `json:"recipients"`
	// Status: delivered | failed | unknown | deduped.
	Status string `json:"status"`
	// Ack 回执.
	Ack string `json:"ack"`
	// Error 失败原因.
	Error string `json:"error"`
	// CreatedAt / DeliveredAt.
	CreatedAt   int64 `json:"created_at"`
	DeliveredAt int64 `json:"delivered_at"`
}

// 投递状态常量.
const (
	// DeliveredStatus 已送达.
	DeliveredStatus = "delivered"
	// FailedStatus 投递失败.
	FailedStatus = "failed"
	// UnknownStatus 送达与否不确定 (禁止自动重试).
	UnknownStatus = "unknown"
	// DedupedStatus 幂等命中 (未重复投递).
	DedupedStatus = "deduped"
)

// Deliverer 是投递器 (Phase 4).
type Deliverer struct {
	// Sender 实际投递 (nil ⇒ 只演练不真发).
	Sender DeliverySender
	// Store 投递记录持久化 (nil ⇒ 内存去重).
	Store DeliveryStore
	// Logger.
	logger interface {
		Warn(msg string, args ...any)
		Info(msg string, args ...any)
	}
	// now 时钟.
	now func() time.Time
	// seen 内存幂等表 (Store 为 nil 时使用).
	seen map[string]*DeliveryRecord
}

// NewDeliverer 构造投递器.
func NewDeliverer(sender DeliverySender, store DeliveryStore) *Deliverer {
	return &Deliverer{
		Sender: sender,
		Store:  store,
		logger: defaultDeliveryLogger{},
		now:    time.Now,
		seen:   map[string]*DeliveryRecord{},
	}
}

// defaultDeliveryLogger 是最小 logger (避免编排 core 依赖 log/slog 的具体类型).
type defaultDeliveryLogger struct{}

func (defaultDeliveryLogger) Warn(msg string, args ...any) {}
func (defaultDeliveryLogger) Info(msg string, args ...any) {}

// Delivery 投递一条结果 (幂等).
//
// ★ 幂等语义:
//
//	同 (task_id, channel) 只投递一次. 第二次调用返回 Deduplicated=true,
//	**不**产生任何副作用.
//
// ★ 失败语义 (诚实三态):
//
//   - sender 报 OutcomeNotDelivered ⇒ 记 failed, 允许重试 (下次仍会被幂等拦截
//     —— 所以"重试"必须显式换 idempotency_key 或走补偿台账);
//   - sender 报 OutcomeUnknown ⇒ 记 unknown, 禁止自动重试 (可能已送达).
func (d *Deliverer) Delivery(ctx context.Context, p *DeliveryPolicy) (*DeliveryResult, error) {
	if p == nil {
		return nil, fmt.Errorf("orchestration: nil delivery policy")
	}
	if p.IdempotencyKey == "" {
		p.IdempotencyKey = DefaultDeliveryKey(p.TaskID, p.Channel)
	}
	if p.CreatedAt == 0 {
		p.CreatedAt = d.now().Unix()
	}

	// 1) 幂等检查.
	if rec := d.lookup(ctx, p.IdempotencyKey); rec != nil && rec.Status == DeliveredStatus {
		return &DeliveryResult{
			Channel: p.Channel, Delivered: true, Deduplicated: true,
			Ack: rec.Ack, DurationMs: 0,
		}, nil
	}

	// 2) 无 sender ⇒ 只演练 (不产生副作用), 但记录下来.
	if d.Sender == nil {
		rec := &DeliveryRecord{
			IdempotencyKey: p.IdempotencyKey, TaskID: p.TaskID,
			Channel: p.Channel, Recipients: p.Recipients,
			Status: DeliveredStatus, Ack: "dry-run",
			CreatedAt: p.CreatedAt, DeliveredAt: p.CreatedAt,
		}
		d.save(ctx, rec)
		return &DeliveryResult{Channel: p.Channel, Delivered: true, Ack: "dry-run"}, nil
	}

	// 3) 真实投递.
	start := d.now()
	ack, outcome, err := d.Sender.Send(ctx, p)
	dur := d.now().Sub(start).Milliseconds()

	rec := &DeliveryRecord{
		IdempotencyKey: p.IdempotencyKey, TaskID: p.TaskID,
		Channel: p.Channel, Recipients: p.Recipients,
		Ack: ack, CreatedAt: p.CreatedAt,
	}
	switch outcome {
	case OutcomeDone:
		rec.Status = DeliveredStatus
		rec.DeliveredAt = d.now().Unix()
	case OutcomeNotDelivered:
		rec.Status = FailedStatus
		if err != nil {
			rec.Error = err.Error()
		}
	default:
		// OutcomeUnknown ⇒ 可能已送达, **禁止**自动重试.
		rec.Status = UnknownStatus
		if err != nil {
			rec.Error = err.Error()
		}
	}
	d.save(ctx, rec)

	res := &DeliveryResult{
		Channel: p.Channel, Delivered: rec.Status == DeliveredStatus,
		Ack: ack, DurationMs: dur,
	}
	if err != nil {
		res.Error = err.Error()
	}
	return res, nil
}

// lookup 查投递记录 (Store 优先, 回落内存).
func (d *Deliverer) lookup(ctx context.Context, key string) *DeliveryRecord {
	if d.Store != nil {
		if rec, err := d.Store.GetDelivery(ctx, key); err == nil && rec != nil {
			return rec
		}
	}
	return d.seen[key]
}

// save 保存投递记录.
func (d *Deliverer) save(ctx context.Context, rec *DeliveryRecord) {
	if d.Store != nil {
		if err := d.Store.RecordDelivery(ctx, rec); err != nil {
			d.logger.Warn("record delivery failed", "key", rec.IdempotencyKey, "error", err)
		}
	}
	d.seen[rec.IdempotencyKey] = rec
}

// DefaultDeliveryKey 生成默认幂等键.
//
// ★★ 已废弃 (2026-10-30, v2.0 WP7): 形状是 {task_id}:{channel}, 语义是
//
//	"同一个 Task 只说一次".
//
//	但产品目标 3 的语义是"**同一件事**只说一次".
//	两者在"两个 Task 产出同一结论"时不等价:
//	  - 旧键: 两个 Task ⇒ 两个不同键 ⇒ 同一结论投递**两次**;
//	  - 用户体验: 用户看到两条一样的通知 ⇒ "系统重复报警".
//
//	⇒ 改用 IntentDeliveryKey (见下).
//
//	保留本函数仅为**兼容**与显式指定场景.
func DefaultDeliveryKey(taskID string, channel DeliveryChannel) string {
	return taskID + ":" + string(channel)
}

// IntentDeliveryKey 生成**意图级**投递幂等键.
//
// ★ 形状: {hash(recipe_id ‖ scope ‖ outputs ‖ recipients)}:{channel}
//
//	语义: "同一件事只说一次".
//
//	为什么维度是 (recipe, scope, outputs, recipients) 而不是 task_id:
//
//	  同一件事的两次执行通常有两个 Task (不同时间、用户重试):
//	    Task A: 9:00  执行"查顾客停留" → 结论 X
//	    Task B: 9:05  再查一次 → 结论 X (相同)
//	  用户视角: 这是**同一件事**, 不该收到两次通知.
//
//	为什么含 scope:
//	  同一 Recipe 但范围不同 ⇒ 是两件事 (如"查 A 区" vs "查 B 区") ⇒ 各投一次.
//
//	为什么含 outputs:
//	  同一 Recipe + 同一范围但**结论不同** ⇒ 是两件事 (如第一次没查到,
//	  第二次查到了) ⇒ 应各投一次.
//	  若不含 outputs, 后一次会被误判为重复而**吞掉** —— 那会丢交付物.
//
// ★★ G-13 (2026-10-30): 新增 recipients (收件人) 维度 ★★
//
//	原实现只绑定 (recipe, scope, outputs), **不绑定收件人**.
//	这是一个**严重**缺陷, 因为收件人是在**幂等键算完之后**才被填上的:
//
//	  policy := BuildDeliveryPolicy(task, recipe, outputs)
//	    ⇒ IdempotencyKey = hash(recipe ‖ scope ‖ outputs)   ← 此时无收件人
//	  policy.Recipients = body.Recipients                    ← 之后才填
//	  policy.IdempotencyKey = IntentDeliveryKey(...)          ← 重新算, 仍不含收件人
//
//	⇒ 后果: 同一结论投给**两个不同的人**时, 两条投递共用同一个幂等键
//	  ⇒ 第一个人收到后记为 delivered
//	  ⇒ 第二个人被**静默吞掉** (幂等命中) ⇒ **该收的人永远收不到**
//	  ⇒ 通知系统的正确性彻底破坏.
//
//	⇒ 修复: 把收件人集合纳入幂等键.
//	  同一结论 + 不同收件人 ⇒ 不同键 ⇒ 各投一次.
//	  同一结论 + 同一收件人 ⇒ 同一键 ⇒ 只投一次 (去重语义不变).
//
//	★ 为什么对收件人**排序后**再哈希:
//	  recipients 是列表, 顺序不应影响语义.
//	  (["a","b"] 与 ["b","a"] 是同一组收件人 ⇒ 必须同键, 否则会重复投).
//
// ★ 为什么 task_id 仍保留在 DeliveryRecord 里:
//	task_id 是**审计字段** (追溯"这条通知是哪个任务产生的"),
//	与幂等键 (去重语义) 是两回事. 旧方案把两者混为一谈.
func IntentDeliveryKey(recipeID string, sc scope.Scope, outputs map[string]any, channel DeliveryChannel, recipients ...string) string {
	payload := recipeID + "\x00" + string(sc.Canonical()) + "\x00" +
		canonicalOutputs(outputs) + "\x00" + canonicalRecipients(recipients)
	sum := sha256.Sum256([]byte(payload))
	return hex.EncodeToString(sum[:16]) + ":" + string(channel)
}

// canonicalRecipients 把收件人列表规范化成稳定字符串 (用于哈希).
//
// ★ 必须**排序**后拼接:
//   收件人集合的顺序不影响语义 —— ["a","b"] 与 ["b","a"] 是同一组人.
//   不排序 ⇒ 同一组收件人因顺序不同得到不同键 ⇒ 重复投递 (骚扰用户).
//
// ★ 重复的收件人要去重:
//   ["a","a","b"] 与 ["a","b"] 是同一组人 ⇒ 必须同键.
//
// ★ 空收件人也要参与哈希 (而不是省略):
//   否则 "无收件人" 与 "不传收件人" 会产生歧义, 且空收件人本身是
//   一个需要区分的状态 (投递给谁 = 无人).
func canonicalRecipients(recipients []string) string {
	if len(recipients) == 0 {
		return ""
	}
	cleaned := make([]string, 0, len(recipients))
	seen := make(map[string]bool, len(recipients))
	for _, r := range recipients {
		r = strings.TrimSpace(r)
		if r == "" || seen[r] {
			continue
		}
		seen[r] = true
		cleaned = append(cleaned, r)
	}
	if len(cleaned) == 0 {
		return ""
	}
	sort.Strings(cleaned)
	return strings.Join(cleaned, "\x1f")
}

// canonicalOutputs 把 outputs 规范化成稳定字符串 (用于哈希).
//
// ★ 必须规范化: map 的 JSON 序列化在 Go 里对 map key 是**排序**的
//
//	(encoding/json 保证), 但嵌套 map 的 map[string]any 也要一并保证.
//	这里统一走 json.Marshal (Go 保证 map key 排序) ⇒ 稳定.
func canonicalOutputs(outputs map[string]any) string {
	if len(outputs) == 0 {
		return "{}"
	}
	b, err := json.Marshal(outputs)
	if err != nil {
		// 序列化失败 ⇒ 用一个确定的降级值 (不能随机, 否则幂等失效).
		return fmt.Sprintf("!unmarshalable:%d", len(outputs))
	}
	return string(b)
}

// BuildDeliveryPolicy 从任务结果构造投递策略 (含 SOP 卡).
//
// ★ 这是"任务结果 ⇒ 交付物"的转换点:
//
//   - Title/Body: 人能读的结论;
//   - SOP: 操作流程卡 (目标 3: "说句话就实现目标, 并且告诉他操作流程");
//   - Outputs: 原始结果 (供 UI 渲染卡片).
//
// ★ 为什么 SOP 来自 Recipe 而不是任务输出:
//
//	SOP 是**流程本身**的属性, 与这次执行的具体结果无关 ——
//	同一 Recipe 每次执行的 SOP 卡是一样的. 把它放在 Recipe 里,
//	前端就能在任务**还没跑完**时就展示"这个流程要做哪几步".
//
// ★★ G-13 (2026-10-30): recipients 参数 ★★
//
//	收件人必须在**计算幂等键之前**确定, 因为幂等键要绑定收件人
//	(见 IntentDeliveryKey 的说明).
//
//	原实现的缺陷:
//	  BuildDeliveryPolicy 先算键 (无收件人) → 调用方**之后**才填 Recipients
//	  ⇒ 同一结论投给两个人时共用一个键 ⇒ 第二个人被静默吞掉.
//
//	⇒ 现在收件人作为**参数**传入, 键与策略在**同一次**构造中保持一致.
//
//	★ 保持 variadic: 不传 recipients 时行为与旧调用点兼容 (键含空收件人维度).
func BuildDeliveryPolicy(task *Task, recipe *Recipe, outputs map[string]any, recipients ...string) *DeliveryPolicy {
	p := &DeliveryPolicy{
		TaskID:    task.ID,
		Channel:   DeliverySSE,
		Outputs:   outputs,
		CreatedAt: time.Now().Unix(),
	}
	if len(recipients) > 0 {
		p.Recipients = append([]string(nil), recipients...)
	}
	if recipe != nil {
		p.RecipeName = recipe.Name
		p.Title = "操作流程: " + recipe.Name
		if recipe.SOP.Summary != "" {
			p.Title = recipe.SOP.Summary
		}
		sop := recipe.SOP // 拷贝 (避免调用方改到 recipe 内部)
		p.SOP = &sop
	}
	p.Body = BuildDeliveryBody(recipe, outputs)
	// ★ v2.0 WP7: 意图级幂等键 (而非 task 级).
	//
	//	旧: {task_id}:{channel} ⇒ 两个 Task 产出同一结论时会投递两次.
	//	新: {hash(recipe ‖ scope ‖ outputs ‖ recipients)}:{channel}
	//	   ⇒ "同一件事只说一次".
	//
	//	★ task_id 仍保留在 DeliveryRecord 里作为**审计字段**.
	p.IdempotencyKey = IntentDeliveryKey(task.RecipeID, task.Scope, outputs, p.Channel, p.Recipients...)
	return p
}

// BuildDeliveryBody 生成投递正文 (人话结论).
//
// ★ 为什么要自己拼而不是丢给 LLM:
//
//	投递正文是**确定性**内容 —— 摘要是固定字段, 步骤是固定列表.
//	让 LLM 生成它会带来两个问题:
//	  1. 不确定性 (同样输入不同输出) ⇒ 无法测试/复现;
//	  2. 幻觉风险 (LLM 可能编造不存在的步骤).
//	契约的硬规则: **机器做判断, LLM 只做表达**.
//	正文里的实质内容全部来自 Recipe.SOP (人写/配置), 不是生成的.
func BuildDeliveryBody(recipe *Recipe, outputs map[string]any) string {
	var sb strings.Builder
	if recipe != nil && recipe.SOP.Summary != "" {
		sb.WriteString(recipe.SOP.Summary)
		sb.WriteString("\n")
	}
	if recipe != nil && len(recipe.SOP.Steps) > 0 {
		sb.WriteString("操作步骤:\n")
		steps := make([]RecipeSOPStep, len(recipe.SOP.Steps))
		copy(steps, recipe.SOP.Steps)
		// 按 No 排序 (保证顺序确定).
		sort.Slice(steps, func(i, j int) bool { return steps[i].No < steps[j].No })
		for _, s := range steps {
			sb.WriteString(fmt.Sprintf("%d. %s", s.No, s.Title))
			if s.Detail != "" {
				sb.WriteString(" — " + s.Detail)
			}
			sb.WriteString("\n")
		}
	}
	// 附上任务输出里的文本结论 (若有).
	if text := firstTextOutput(outputs); text != "" {
		sb.WriteString("\n结论:\n")
		sb.WriteString(text)
		sb.WriteString("\n")
	}
	return sb.String()
}

// firstTextOutput 从 outputs 里取第一个非空文本字段.
func firstTextOutput(outputs map[string]any) string {
	if outputs == nil {
		return ""
	}
	// 固定顺序 (map 迭代无序 ⇒ 必须排序, 否则输出不确定).
	keys := make([]string, 0, len(outputs))
	for k := range outputs {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		if s, ok := outputs[k].(string); ok && strings.TrimSpace(s) != "" {
			return strings.TrimSpace(s)
		}
	}
	return ""
}
