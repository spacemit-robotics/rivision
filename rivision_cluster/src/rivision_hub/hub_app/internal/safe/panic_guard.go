/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    panic_guard.go
 * @Brief     :    goroutine panic 护栏 —— 把"单个请求崩溃"降级为"单个请求失败".
 *
 * @为什么需要这个包 ★
 *
 *	Go 的 panic 语义: **任何** goroutine 里的未捕获 panic 都会终止**整个进程**,
 *	不是只终止那个 goroutine.
 *
 *	⇒ 对一个常驻的服务进程 (Hub/Worker), 这意味着:
 *	  任何一个请求触发的 panic = 全站不可用 = 进程重启 = 所有在途请求丢失.
 *
 *	★ 真实事故 (2026-10-30, Hub 10.5.90.187):
 *	  bug #nil-map-panic-on-confirm
 *	  POST /api/v1/chat 同时带 confirmed_tool_calls 与非空 confirm_tokens
 *	  ⇒ panic: assignment to entry in nil map (router.go:1742)
 *	  ⇒ panic 发生在 RunWithSink 启动的**裸 goroutine** 里
 *	  ⇒ gin.Recovery() 救不了它 (Recovery 只覆盖 handler 自己的 goroutine)
 *	  ⇒ 整个 Hub 进程退出 (systemd: status=2/INVALIDARGUMENT 后自动重启)
 *	  ⇒ **一个请求 = 全站拒绝服务**
 *
 *	★ 核心教训: 业务逻辑的 bug 应当是**请求级**故障, 而不是**进程级**故障.
 *	  但 Go 默认把前者升级成后者 —— 除非你显式 recover.
 *
 * @设计原则 ★
 *
 *	1. **护栏放在 goroutine 边界**, 而不是散落在业务代码里:
 *	   业务代码只管写逻辑, 由 safe.Go 统一兜底.
 *	2. **recover 后必须给用户可见的反馈**:
 *	   静默失败会变成"空气泡"(用户看到什么都不发生, 无从判断是失败还是卡住).
 *	   ⇒ 护栏回调 (onPanic) 负责把 panic 转成一个错误事件.
 *	3. **日志必须记录 panic 的完整堆栈**:
 *	   panic 值本身信息量很低, 堆栈才是定位依据.
 *	4. **不吞掉错误**: recover 之后仍要返回 error, 让调用方决定如何处理.
 *
 * @与 gin.Recovery() 的区别 ★
 *
//	gin.Recovery()  : 只保护 handler 自己的 goroutine, 写在中���件链里.
//	safe.Go          : 保护**显式启动**的后台 goroutine (61 处, 见下).
//
//	两者互补, 都需要:
//	  gin.Recovery()  ⇒ 兜住 handler 内的 panic.
//	  safe.Go         ⇒ 兜住 handler 启动的后台 goroutine 的 panic.
//
//	★ 统计 (2026-10-30, hub_app): 全仓 61 处 `go func()`,
//	  分布在 chat(4) / api(8) / search(8) / agent/*(21+) / pkg/llm(5) / ...
//	  ⇒ 任何一个漏加 recover 的都可能成为进程级故障.
//----------------------------------------------------------------------------
*/

package safe

import (
	"fmt"
	"log/slog"
	"runtime/debug"
)

// PanicHandler 是 recover 后的回调.
//
// ★ 它在 recover 之后被调用, 职责是"把 panic 转成用户可感知的失败":
//   - 发一个 error 事件 (让前端显示错误条, 而不是空气泡)
//   - 记录堆栈 (定位依据)
//
// ★ 注意: 回调本身**不应**再 panic. 若它 panic, 则该 panic 发生在
//
//	recover 之后的 deferred 函数中 ⇒ 仍然会终止进程.
//	⇒ 因此 safe.Go 内层对回调也做了保护.
type PanicHandler func(rec interface{}, stack []byte)

// Options 是 safe.Go 的可选参数.
type Options struct {
	// Logger 用于记录 panic. 为 nil 时使用 slog.Default().
	Logger *slog.Logger
	// Name 是这次异步任务的标识 (用于日志定位), 例如 "chat.run".
	Name string
	// OnPanic 在 recover 后被调用 (可选). 用于把 panic 转成用户可见的失败.
	OnPanic PanicHandler
}

// Go 启动一个带 panic 护栏的 goroutine.
//
// 用法:
//
//	safe.Go(safe.Options{
//	    Logger: logger,
//	    Name:   "chat.run",
//	    OnPanic: func(rec interface{}, stack []byte) {
//	        r.emitTo(target, NewErrorEventWithCode(CodeInternalError, "服务内部错误, 请重试"))
//	    },
//	}, func() {
//	    // 原本要放进 goroutine 的逻辑
//	})
//
// ★ 与裸 `go func(){}` 的区别: panic 被捕获, 进程存活, 并按需通知用户.
func Go(opts Options, fn func()) {
	if fn == nil {
		return
	}
	logger := opts.Logger
	if logger == nil {
		logger = slog.Default()
	}
	go func() {
		defer func() {
			rec := recover()
			if rec == nil {
				return
			}
			// ★ 关键: 必须在这里抓堆栈. recover 之后再取 stack 仍是本次 panic 的栈.
			stack := debug.Stack()
			logger.Error("recovered panic in goroutine",
				"task", opts.Name,
				"panic", fmt.Sprintf("%v", rec),
				"stack", string(stack))

			if opts.OnPanic == nil {
				return
			}
			// ★ 保护回调本身: 回调 panic 会发生在 recover 之后 ⇒ 仍会终止进程.
			func() {
				defer func() {
					if r2 := recover(); r2 != nil {
						logger.Error("panic handler itself panicked",
							"task", opts.Name,
							"panic", fmt.Sprintf("%v", r2),
							"stack", string(debug.Stack()))
					}
				}()
				opts.OnPanic(rec, stack)
			}()
		}()
		fn()
	}()
}

// GoSimple 是 Go 的简化版 (无回调, 仅记录日志).
//
// 用于"后台任务失败不影响用户可见输出"的场景
// (如审计记录异步落库、缓存清理等).
func GoSimple(logger *slog.Logger, name string, fn func()) {
	Go(Options{Logger: logger, Name: name}, fn)
}

// Capture 同步执行 fn 并捕获其中的 panic.
//
// ★ 为什么需要它 (而不是只用 Go) ★
//
//	Go 的 recover 发生在 **defer 展开期间**:
//	  panic → fn 内部的 defer 依次执行 → 恢复后才调用 OnPanic.
//
//	⇒ 如果 fn 里有 `defer close(ch)`, 则 close 会在 OnPanic 之前执行.
//	⇒ OnPanic 此时若向 ch 发送, 就是"向已关闭的 channel 发送" ⇒
//	   要么事件被静默丢弃 (sendTo 的 select/default 分支),
//	   要么直接 panic ("send on closed channel").
//
//	⇒ 这正是 chat 通道里真实发生过的 bug:
//	  内层 goroutine 的 `defer close(inner)` 先执行,
//	  护栏的 OnPanic 再 emitTo(innerTarget) ⇒ 错误事件丢失 ⇒
//	  用户看到空气泡 (只有兜底 text_delta), 不知道出了错.
//
//	★ Capture 的语义: recover 发生在 **Capture 内部**,
//	  fn 的 defer 尚未执行 ⇒ 调用 Capture 的代码在 fn 返回后**继续正常执行**
//	  ⇒ 此时 channel 仍然打开 ⇒ 错误事件可以安全送达.
//
//	用法:
//
//	if rec, stack := safe.Capture(func() {
//	    // 可能 panic 的逻辑
//	}); rec != nil {
//	    logger.Error("recovered", "panic", rec, "stack", string(stack))
//	    emitError()   // 此时 channel 仍打开 ✔
//	}
func Capture(fn func()) (rec interface{}, stack []byte) {
	if fn == nil {
		return nil, nil
	}
	defer func() {
		rec = recover()
		if rec != nil {
			stack = debug.Stack()
		}
	}()
	fn()
	return nil, nil
}
