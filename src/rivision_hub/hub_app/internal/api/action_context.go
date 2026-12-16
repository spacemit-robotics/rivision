/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    action_context.go
 * @Brief     :    智能提示 action_context 的构造与净化.
 *
 * @背景      :    action_context 的形态是 "k=v, k=v, k=v" 的裸字符串,
 *                  前端**原样拼到发给 LLM 的 query 尾部**, 用户不可见.
 *                  因此它不是给人看的展示文本, 而是**注入模型 prompt 的输入**.
 *
 * @为什么需要净化:
 *    1) 分隔符注入: 值里出现 ',' 或 '=' 会改变 key/value 的切分结构,
 *       LLM 看到的字段边界与后端意图不一致 (例: camera_id 含 ", alert_type=x"
 *       会让模型以为多了一个字段).
 *    2) 换行注入: '\n' 可让后续文本伪装成新的指令行 (prompt 结构破坏).
 *    3) 无界长度: 本串进入 prompt, 而 prompt 受 llmCtxSizeBudget 约束.
 *       一个异常长的 camera_id 足以挤占模型预算, 触发 context overflow.
 *
 * @取值来源:  alert_id/camera_id/type/level 均来自 worker 上报
 *            (POST /api/v1/nodes/alerts), 属**外部输入**, 不可信.
 *
 * @注意      :  这里**不做**转义/编码, 而是**替换为空格**并折叠空白 ——
 *               目的是让输出始终保持 "k=v, k=v" 的规整形态, 便于小模型抽取.
 *               若改用 URL/JSON 编码, 反而会引入 '%' '{}' 等噪声 token.
 *------------------------------------------------------------------------------
 */

package api

import (
	"fmt"
	"strings"
	"unicode/utf8"
)

// actionContextValueMaxRunes 单个值的最大长度 (按 rune 计, 避免截断多字节字符).
//
// 取值依据: 真实数据中 alert_id 36 字符 (UUID), camera_id 20 字符
// (cam- + 16 hex). 64 已覆盖正常值的 3 倍以上, 同时把 4 个字段的总长度
// 压在 ~300 字节内 —— 相对于 16384 token 的预算可以忽略.
const actionContextValueMaxRunes = 64

// sanitizeContextValue 把单个值规整为可安全拼进 "k=v, k=v" 上下文的字符串.
//
// 处理顺序:
//  1. 替换结构字符 (',' '=') 与空白控制符 ('\n' '\r' '\t') 为空格
//  2. 折叠连续空白为单个空格并去掉首尾空白
//  3. 按 rune 截断到 actionContextValueMaxRunes
//
// 为什么先替换再折叠: 直接删除 ',' 会让 "a,b" 变成 "ab" (改变语义),
// 替换为空格则保留"这里是两个 token"的边界信息, 对模型更友好.
func sanitizeContextValue(v string) string {
	v = strings.Map(func(r rune) rune {
		switch r {
		case ',', '=', '\n', '\r', '\t', '\v', '\f':
			return ' '
		}
		return r
	}, v)
	// Fields 会按任意空白切分, Join 回单空格 —— 等价于"折叠 + 去首尾".
	v = strings.Join(strings.Fields(v), " ")
	if utf8.RuneCountInString(v) > actionContextValueMaxRunes {
		runes := []rune(v)
		v = string(runes[:actionContextValueMaxRunes])
	}
	return v
}

// buildActionContext 构造给 LLM 的结构化上下文.
//
// 输出形态固定为 4 个字段 (即使某个值为空也保留 key), 理由:
//   - 小模型 (Qwen3-0.6B) 依赖**稳定的字段模式**做抽取; 字段数忽多忽少
//     会显著降低准确率.
//   - 保留空 key 让模型能区分"这个字段没有值"与"这个字段不存在".
//
// 例:
//
//	alert_id=c482928a-…, camera_id=cam-0341060fe6ad7b8f, alert_type=alarm, alert_level=high
func buildActionContext(alertID, cameraID, alertType, alertLevel string) string {
	return fmt.Sprintf("alert_id=%s, camera_id=%s, alert_type=%s, alert_level=%s",
		sanitizeContextValue(alertID),
		sanitizeContextValue(cameraID),
		sanitizeContextValue(alertType),
		sanitizeContextValue(alertLevel))
}
