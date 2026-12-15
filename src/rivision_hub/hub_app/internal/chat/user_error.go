/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    user_error.go
 * @Brief     :    P1-2: 把内部错误映射为用户可读的文案 + 稳定 error_code.
 *
 * @事故      :    2026-10-23 用户截图, 界面直接显示 "max iterations reached (5)".
 *
 * @问题      :    1) **不可行动**: "max iterations reached (5)" 没告诉用户发生了什么、
 *                   也没告诉他该做什么 (换个说法? 联系管理员? 重试?).
 *                   2) **会过期**: "5" 是内部硬编码的 MaxIter (router.go), 一旦调整,
 *                   错误文案就与实际不符 —— 界面显示一个不存在的数字.
 *                   3) **泄露实现**: 未知错误走 err.Error() 会连带暴露
 *                   IP/端口/表名/内部结构 (e.g. "dial tcp 10.5.90.1:11434").
 *
 * @设计原则  :    1) **用户文案与内部错误彻底解耦** —— 内部怎么改都不影响用户.
 *                   2) **稳定 error_code** 供前端做 i18n / 差异化 UI / 埋点.
 *                   3) **默认兜底**: 未识别的错误一律降级为通用文案,
 *                      细节只进 server log (见 runChat 的 logger.Error).
 *                   4) **不新增依赖**: 纯 strings 匹配, 不引入正则编译开销到热路径.
 *
 * @与 P0-0 的关系: P0-0 已让"确认拦截"不再触发 maxIter; 但 maxIter 仍可能
 *                  因其它原因触发 (LLM 反复空转 / 工具持续失败), 本文件兜底.
 *------------------------------------------------------------------------------
 */

package chat

import (
	"context"
	"errors"
	"strings"
)

// 稳定的 error_code 常量.
//
// 取值约定: 全小写下划线. 这些字符串会出现在 SSE payload 里,
// **一经发布即为对外契约**, 不可随意重命名 (前端按 code 做差异化处理).
const (
	// CodeInternalError 是所有未识别错误的兜底 code.
	CodeInternalError = "internal_error"
	// CodeMaxIterationsReached 表示 LLM 决策循环耗尽迭代上限仍未产出可用答案.
	CodeMaxIterationsReached = "max_iterations_reached"
	// CodeContextTooLarge 表示请求上下文超出模型预算.
	CodeContextTooLarge = "context_too_large"
	// CodeModelUnavailable 表示无法连接后端模型服务.
	CodeModelUnavailable = "model_unavailable"
	// CodeAgentFailed 表示工具/Agent 执行失败.
	CodeAgentFailed = "agent_failed"
	// CodeInvalidArgs 表示 LLM 生成了无法解析的工具参数.
	CodeInvalidArgs = "invalid_args"
	// CodeEmptyResponse 表示模型调用成功但没有产出任何内容.
	CodeEmptyResponse = "empty_response"
	// CodeAlertNotFound 表示要操作的告警 ID 在库里不存在 (P2-2).
	//
	//   触发场景: 用户让助手"升级告警 <不存在的 ID>".
	//   修复前: 系统照样弹确认框, 用户点确认后才报 "找不到告警 ID xxx".
	//   修复后: 在弹确认框**之前**就拦截, 用户直接看到可读提示.
	CodeAlertNotFound = "alert_not_found"
	// CodeAgentDetailUnavailable 表示 load_agent_detail 加载失败
	// (agent 不存在 / 已禁用 / 对当前角色不可见).
	//
	//   三种原因统一映射到同一个 code + 同一句文案, 避免通过错误信息
	//   反推"隐藏 agent 是否存在".
	CodeAgentDetailUnavailable = "agent_detail_unavailable"
	// CodeTimeout 表示**处理超时** (请求超时 / 上下文截止).
	//
	//   ★ 为什么必须与 CodeEmptyResponse 区分 (2026-11-03):
	//
	//     修复前: 上游超时被吞掉 → router 只看到"流结束、无内容"
	//             → 报 empty_response → 用户看到"我没有理解你的意思".
	//     修复后: 超时如实上报 → 必须映射到**专门的**超时文案,
	//             否则用户会以为是自己没说清楚, 反复换问法 (更慢且没意义).
	//
	//     "超时"与"没理解"的**行动建议完全不同**:
	//       超时  → 稍等重试 / 缩小问题范围
	//       没理解 → 换一种说法
	CodeTimeout = "timeout"
)

// userErrorMessages 是 error_code → 中文可读文案 的唯一真源.
//
// 为什么放在后端而不是前端 i18n:
//   - 前端有 2 套 (app_web / app_videochat), 各自维护文案会漂移;
//   - 且 SSE / 邮件 / 移动端等非前端消费方也拿得到文案;
//   - code 仍然下发给前端, 需要覆盖时前端可按 code 覆盖文案.
var userErrorMessages = map[string]string{
	CodeInternalError:          "服务出现异常, 请稍后重试。若持续出现, 请联系管理员并提供大致时间。",
	CodeMaxIterationsReached:   "这个问题比较复杂, 我没能整理出合适的答案。你可以换一种说法, 或把问题拆小一点再问一次。",
	CodeContextTooLarge:        "这次对话内容太长, 已超出可处理范围。建议新建一个会话, 或只保留最近几轮对话。",
	CodeModelUnavailable:       "模型服务暂时不可用, 请稍后重试。",
	CodeAgentFailed:            "执行过程中出现错误, 请重试或换一种问法。",
	CodeInvalidArgs:            "请求内容格式有误, 请重新描述你的问题。",
	CodeEmptyResponse:          "我没有理解你的意思, 可以换一种说法吗? 例如直接说明你想查什么。",
	CodeAlertNotFound:          "该告警不存在或已被删除, 请确认告警 ID 后重试。",
	CodeAgentDetailUnavailable: "该能力暂不可用, 请换一种问法或直接描述你的需求。",
	CodeTimeout:               "处理超时了, 本次没能得出结果。可以缩小问题范围后再试一次, 或稍后重试。",
}

// userFacingError 把内部错误映射为 (稳定的 error_code, 用户可读文案).
//
// 契约:
//   - 返回的 code 永不为空, msg 永不为空 —— 包括 err == nil 的输入.
//   - msg **不包含**任何内部实现细节 (IP/端口/表名/Go 错误原文).
//   - 未识别的错误一律降级为 CodeInternalError, 原始错误由调用方记入 log.
//
// 注意: 这里刻意不做"错误内容替换"式的模糊匹配 (如把 IP 换掉仍显示原文),
// 因为那等于把内部信息继续暴露给用户; 无法识别的就整体降级为通用文案.
func userFacingError(err error) (code, message string) {
	if err == nil {
		return CodeInternalError, userErrorMessages[CodeInternalError]
	}

	// errors.Is 优先: 哨兵错误的判定不依赖错误文案, 比字符串匹配更稳.
	// 注意: 这两个哨兵属于"正常流程"(在等用户确认), 不该作为错误上报,
	//       此处仅作兜底, 防止将来有路径把它们漏出去.
	switch {
	// ★ 超时必须**优先**于其它所有判定 (2026-11-03).
	//
	//	为什么: 超时的行动建议与其它错误完全不同 —— 其它错误让用户"换问法/重试",
	//	超时则应让用户"缩小范围/稍后再试". 若被后面的兜底分支抢走,
	//	用户会收到"我没理解"这种**误导性**提示.
	//
	//	★ 用 errors.Is 而不是字符串匹配:
	//	  ctx 超时的原始错误是 context.DeadlineExceeded (标准哨兵),
	//	  但它经常被 fmt.Errorf("...: %w") 包装过 ⇒ errors.Is 仍然成立.
	case errors.Is(err, context.DeadlineExceeded):
		return CodeTimeout, userErrorMessages[CodeTimeout]
	case errors.Is(err, context.Canceled):
		// 客户端主动取消: 请求本身已被放弃, 不需要给用户任何提示.
		// 仍返回一个非空 code 以满足"code 永不为空"的契约.
		return CodeInternalError, userErrorMessages[CodeInternalError]
	case errors.Is(err, ErrConfirmationRequired):
		return CodeAgentFailed, userErrorMessages[CodeAgentFailed]
	case errors.Is(err, ErrSelfLockBlocked):
		return CodeAgentFailed, "该操作被安全策略拦截, 无法对自己执行这类操作。"
	case errors.Is(err, ErrAlertNotFound):
		// ★ P2-2 (2026-10-26): 告警不存在 → 明确告知用户, 而不是笼统的"执行失败".
		return CodeAlertNotFound, userErrorMessages[CodeAlertNotFound]
	case errors.Is(err, ErrAgentDetailUnavailable):
		// ★ Phase 3 §3.2: loader 失败统一文案, 不区分具体原因
		//   (不泄露"隐藏 agent 是否存在").
		return CodeAgentDetailUnavailable, userErrorMessages[CodeAgentDetailUnavailable]
	case errors.Is(err, ErrTicketExpired):
		// ★ v2.0 WP5: 票据过期 → 明确提示"重新确认", 而不是笼统的"执行失败".
		return CodeAgentFailed, "确认已超时, 请重新发起该操作。"
	case errors.Is(err, ErrTicketConsumed):
		return CodeAgentFailed, "该确认已被使用, 请重新发起该操作。"
	case errors.Is(err, ErrTicketNotFound):
		return CodeAgentFailed, "确认凭证无效, 请重新发起该操作。"
	case errors.Is(err, ErrTicketArgsMismatch):
		return CodeAgentFailed, "操作参数与确认时不一致, 请重新确认。"
	case errors.Is(err, ErrTicketScopeMismatch):
		return CodeAgentFailed, "确认凭证不属于当前会话, 请重新确认。"
	}

	msg0 := err.Error()
	if strings.TrimSpace(msg0) == "" {
		return CodeInternalError, userErrorMessages[CodeInternalError]
	}

	// 已知内部错误的字符串特征 → 映射到稳定 code.
	//
	// 顺序有意义: 从"最具体"到"最宽泛", 先命中者生效.
	lower := strings.ToLower(msg0)
	switch {
	case strings.Contains(lower, "max iterations reached"):
		return CodeMaxIterationsReached, userErrorMessages[CodeMaxIterationsReached]

	case strings.Contains(lower, "budget guard"),
		strings.Contains(lower, "exceeds llm context budget"),
		strings.Contains(lower, "context budget"):
		return CodeContextTooLarge, userErrorMessages[CodeContextTooLarge]

	case strings.Contains(lower, "dial tcp"),
		strings.Contains(lower, "connection refused"),
		strings.Contains(lower, "no such host"),
		strings.Contains(lower, "llm client unavailable"),
		strings.Contains(lower, "model unavailable"),
		strings.Contains(lower, "ollama"):
		return CodeModelUnavailable, userErrorMessages[CodeModelUnavailable]

	case strings.Contains(lower, "parse args"),
		strings.Contains(lower, "invalid character"),
		strings.Contains(lower, "unexpected end of json"):
		return CodeInvalidArgs, userErrorMessages[CodeInvalidArgs]

	case strings.Contains(lower, "agent"),
		strings.Contains(lower, "tool call failed"),
		strings.Contains(lower, "not available for role"):
		return CodeAgentFailed, userErrorMessages[CodeAgentFailed]
	}

	// 未识别 → 整体降级. 原始错误由调用方写 log, 不下发到用户.
	return CodeInternalError, userErrorMessages[CodeInternalError]
}
