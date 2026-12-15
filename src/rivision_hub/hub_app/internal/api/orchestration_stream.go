/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    orchestration_stream.go
 * @Brief     :    Task SSE 流 (契约 §7.3) —— GET /api/v1/tasks/:id/stream.
 * @History   :
 *    2026-10-28 Initial: Phase 4 (契约 §7.3 任务进度流)
    10| *------------------------------------------------------------------------------
*/

package api

import (
	"encoding/json"
	"net/http"
	"strconv"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/rivision/rivision_hub/hub_app/internal/orchestration"
)

// taskSSEEvent 是契约 §7.3 的 SSE 事件.
//
// ★ 形状必须与 §7.2.2 一致: {type, payload, timestamp}.
//
//	为什么 payload 统一包一层:
//	前端插件注册表按 `ev.type` 判别 + `ev.payload` 取值 —— 与 chat SSE
//	同一套协议 (契约 §7.1.1), 前端只需一套解析器.
type taskSSEEvent struct {
	Type      string         `json:"type"`
	Payload   map[string]any `json:"payload"`
	Timestamp string         `json:"timestamp"`
}

// taskStreamHeartbeat 是心跳间隔 (契约 §7.3: 无新事件时每 15s 发一次).
const taskStreamHeartbeat = 15 * time.Second

// taskStreamPollInterval 是轮询间隔.
//
// ★ 为什么轮询而不是订阅:
//
//	引擎的 Run 在后台 goroutine 里跑, 与 HTTP 请求**完全解耦**.
//	推模式需要在引擎里埋一个 event bus —— 那会侵入引擎核心 (引擎必须
//	保持可单测、无并发依赖).
//	轮询 checkpoint 表 (append-only, seq 单调) 天然支持断线续传:
//	用 Last-Event-ID 记录已推送的 seq, 重连时只推增量.
//
//	代价是延迟 (≤ 一个轮询周期) 与 DB 读放大 —— 对"看进度"这个
//	诉求完全够用, 且**不会**让引擎核心变复杂.
const taskStreamPollInterval = 500 * time.Millisecond

// handleTaskStream 订阅任务进度 (SSE).
//
// GET /api/v1/tasks/:id/stream
//
// 事件类型 (契约 §7.3):
//   - task_progress     —— 进度 (当前步骤 / 已完成数)
//   - task_step_result  —— 单步结果
//   - approval_request  —— 需要人工确认
//   - task_done         —— 成功结束
//   - task_failed       —— 失败结束
//
// 行为约定 (契约 §7.3):
//   - 无新事件时每 15s 发心跳 ": keep-alive";
//   - 任务进入终态后发终态事件并关闭流;
//   - 任务已终态时**立即**发终态事件后关闭 (支持打开页面即看到结果).
func (h *OrchHandlers) handleTaskStream(c *gin.Context) {
	ctx := c.Request.Context()
	taskID := c.Param("id")

	task, err := h.store.GetTask(ctx, taskID)
	if err != nil || task == nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "task not found", "code": "not_found"})
		return
	}

	// ★ 归属校验 (审计 G-18): 订阅进度会暴露任务输入/输出/审批内容,
	//	所以非管理员只能订阅自己创建的任务. 任务无归属 (系统任务) 时
	//	仅管理员可见.
	if !canAccessTask(c, task) {
		c.JSON(http.StatusForbidden, gin.H{"error": "forbidden", "code": "forbidden"})
		return
	}

	// SSE 头.
	c.Header("Content-Type", "text/event-stream")
	c.Header("Cache-Control", "no-cache")
	c.Header("Connection", "keep-alive")
	c.Header("X-Accel-Buffering", "no")

	// ★ 断线续传: Last-Event-ID = 已推送的 checkpoint seq.
	fromSeq := 0
	if v := c.GetHeader("Last-Event-ID"); v != "" {
		if n, perr := strconv.Atoi(v); perr == nil && n >= 0 {
			fromSeq = n
		}
	}

	// ★ 已终态 ⇒ 立即发终态事件后关闭 (契约 §7.3).
	if task.Status.IsTerminal() {
		h.writeTaskTerminal(c, task)
		c.Writer.Flush()
		return
	}

	lastSeq := fromSeq
	lastHeartbeat := time.Now()
	// pendingApproval 已推送过的审批 id (避免重复推送同一张审批卡).
	sentApprovals := map[string]bool{}

	for {
		select {
		case <-ctx.Done():
			// 客户端断开.
			return
		case <-time.After(taskStreamPollInterval):
		}

		// 1) 推 checkpoint 增量 (step_start / step_end / step_error / resume).
		cps, err := h.store.ListCheckpoints(ctx, taskID, lastSeq, 200)
		if err == nil {
			for _, cp := range cps {
				h.writeTaskEventWithID(c, "task_step_result", strconv.Itoa(cp.Seq), map[string]any{
					"task_id": taskID, "step_id": cp.StepID,
					"event": cp.Event, "state": cp.State,
					"seq": cp.Seq,
				})
				if cp.Seq > lastSeq {
					lastSeq = cp.Seq
				}
			}
			if len(cps) > 0 {
				c.Writer.Flush()
			}
		}

		// 2) 推待审批 (HITL) —— 契约 §7.2.2 approval_request.
		apprs, err := h.store.ListApprovals(ctx, taskID, orchestration.ApprovalPending, 0)
		if err == nil {
			for _, a := range apprs {
				if sentApprovals[a.ID] {
					continue
				}
				sentApprovals[a.ID] = true
				h.writeTaskEvent(c, "approval_request", map[string]any{
					"approval_id": a.ID, "task_id": a.TaskID, "step_id": a.StepID,
					"prompt": a.Prompt, "options": a.Options, "token": a.Token,
				})
				c.Writer.Flush()
			}
		}

		// 3) 推进度.
		runs, err := h.store.ListStepRuns(ctx, taskID)
		if err == nil {
			done, total := countStepProgress(runs, task)
			h.writeTaskEvent(c, "task_progress", map[string]any{
				"task_id": taskID, "status": string(task.Status),
				"percent":       percentOf(done, total),
				"current_steps": currentSteps(runs),
				"done":          done, "total": total,
			})
			c.Writer.Flush()
		}

		// 4) 心跳 (契约 §7.3: 无新事件时每 15s).
		if time.Since(lastHeartbeat) >= taskStreamHeartbeat {
			_, _ = c.Writer.WriteString(": keep-alive\n\n")
			c.Writer.Flush()
			lastHeartbeat = time.Now()
		}

		// 5) 终态检查.
		cur, err := h.store.GetTask(ctx, taskID)
		if err != nil || cur == nil {
			return
		}
		if cur.Status.IsTerminal() {
			h.writeTaskTerminal(c, cur)
			c.Writer.Flush()
			return
		}
		// waiting_human 且审批已全部处理 ⇒ 提示前端可以 resume.
		if cur.Status == orchestration.TaskWaitingHuman {
			pending, perr := h.store.ListApprovals(ctx, taskID, orchestration.ApprovalPending, 0)
			if perr == nil && len(pending) == 0 {
				h.writeTaskEvent(c, "task_progress", map[string]any{
					"task_id": taskID, "status": string(cur.Status),
					"percent": 100, "done": 0, "total": 0,
					"hint": "approval decided; call POST /api/v1/tasks/{id}/resume",
				})
				c.Writer.Flush()
			}
		}
	}
}

// writeTaskEvent 写一条 SSE 事件.
func (h *OrchHandlers) writeTaskEvent(c *gin.Context, typ string, payload map[string]any) {
	h.writeTaskEventWithID(c, typ, "", payload)
}

// writeTaskEventWithID 写一条带 id 行的 SSE 事件.
//
// ★ 为什么要 id 行 (契约 §7.3 断线续传):
//
//	契约 §7.3 推荐用 `Last-Event-ID` 断线续传, 服务端也支持按 checkpoint
//	seq 过滤 —— 但**浏览器原生 EventSource 只有在服务端发出 `id:` 行时**
//	才会在重连时自动带上 Last-Event-ID. 只发 `data:` 行的话, 客户端必须
//	自己从 payload.seq 记游标再手写请求头, 极易漏.
//
//	把 checkpoint 的 seq 写进 id 行后, 原生 EventSource 零成本拿到标准
//	重连语义. seq 仍然保留在 payload 里, 老客户端解析方式不受影响.
func (h *OrchHandlers) writeTaskEventWithID(c *gin.Context, typ, id string, payload map[string]any) {
	ev := taskSSEEvent{Type: typ, Payload: payload, Timestamp: time.Now().UTC().Format(time.RFC3339)}
	blob, err := json.Marshal(ev)
	if err != nil {
		return
	}
	if id != "" {
		_, _ = c.Writer.WriteString("id: " + id + "\n")
	}
	_, _ = c.Writer.WriteString("data: " + string(blob) + "\n\n")
}

// writeTaskTerminal 写终态事件 (task_done / task_failed).
//
// ★ 契约 §7.3: 任务进入终态后服务端关闭流, 前端收到即断开.
func (h *OrchHandlers) writeTaskTerminal(c *gin.Context, task *orchestration.Task) {
	if task.Status == orchestration.TaskSucceeded {
		h.writeTaskEvent(c, "task_done", map[string]any{
			"task_id": task.ID, "status": string(task.Status),
			"outputs": task.Outputs, "duration_ms": taskDurationMs(task),
		})
		return
	}
	h.writeTaskEvent(c, "task_failed", map[string]any{
		"task_id": task.ID, "status": string(task.Status),
		"error": task.Error, "duration_ms": taskDurationMs(task),
	})
}

// taskDurationMs 计算任务耗时 (毫秒).
func taskDurationMs(task *orchestration.Task) int64 {
	if task.StartedAt == 0 {
		return 0
	}
	end := task.EndedAt
	if end == 0 {
		end = time.Now().Unix()
	}
	return (end - task.StartedAt) * 1000
}

// countStepProgress 统计进度 (已完成步骤数 / 总步骤数).
func countStepProgress(runs []*orchestration.TaskStepRun, task *orchestration.Task) (done, total int) {
	total = len(runs)
	for _, r := range runs {
		if r == nil {
			continue
		}
		switch r.Status {
		case orchestration.StepRunSucceeded, orchestration.StepRunSkipped:
			done++
		}
	}
	return done, total
}

// percentOf 计算百分比 (0-100), 分母为 0 时返回 0.
func percentOf(done, total int) int {
	if total <= 0 {
		return 0
	}
	p := done * 100 / total
	if p > 100 {
		return 100
	}
	return p
}

// currentSteps 返回"正在执行"的步骤.
//
// ★ 判定逻辑: 一个 step 可能在历史上有多个 attempt (重试),
//
//	所以不能只看"有没有 running 的记录" —— 必须看**最后一次** attempt.
//	实现: 按序遍历, running 置位, 非 running 清除 ⇒ 最终留下的就是
//	最后一次 attempt 仍在 running 的步骤.
func currentSteps(runs []*orchestration.TaskStepRun) []string {
	active := map[string]bool{}
	for _, r := range runs {
		if r == nil {
			continue
		}
		if r.Status == orchestration.StepRunRunning {
			active[r.StepID] = true
		} else {
			delete(active, r.StepID)
		}
	}
	var out []string
	for _, r := range runs {
		if r == nil {
			continue
		}
		if active[r.StepID] {
			out = append(out, r.StepID)
			delete(active, r.StepID) // 去重 (保持出现顺序)
		}
	}
	return out
}
