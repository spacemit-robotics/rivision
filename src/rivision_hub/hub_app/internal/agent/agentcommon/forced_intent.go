/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    forced_intent.go
 * @Brief     :    Agent 层读取 "@mention 强制检索意图" 的入口.
 *
 * @Problem   :    (bug #at-mention-intent-responsibility, 2026-10-23)
 *	用户 @ 了 summarize_events 后, 检索层仍对残句重新猜意图 → 0 结果.
 *	详见 internal/chat/mention_intent.go 的完整根因分析.
 *
 * @Contract  :    Agent 构造 FederatedSearchRequest 时调用:
 *
 *	    req := &search.FederatedSearchRequest{...}
 *	    ApplyForcedIntent(ctx, req)
 *
 *	Agentcommon 是 agent 与 chat 之间唯一的公共层 (chat 依赖 agentcommon,
 *	故不能反向依赖 chat), 因此 context key 定义在 chat 包, 读取入口放这里.
 *
 * @Safety    :    未 @ mention 时返回 false, Agent 行为**完全不变** ——
 *	                这是本修复零回归面的来源.
 *------------------------------------------------------------------------------
 */

package agentcommon

import (
	"context"

	"github.com/rivision/rivision_hub/hub_app/internal/search"
)

// ForcedIntentCtxKeyType 是承载"@mention 强制检索意图"的 context key 类型.
//
//	⚠️⚠️ chat 与 agentcommon 必须使用**同一个**类型, 否则读取必然失败.
//
//	历史缺陷 (2026-10-23, 本次修复过程中被测试捕获):
//	    chat:         type forcedIntentCtxKey struct{}
//	    agentcommon:  type forcedIntentKeyType struct{}
//	Go 中不同命名类型永远不相等 → context.Value 读取失败 →
//	整个 "@mention 责任归位" 修复**静默失效**
//	(不报错、不 panic、只是没效果 —— 最危险的一类 bug).
//
//	TestForcedIntentContextPropagation 专门守门捕获该问题.
//
//	现改为共用本包的**具名导出类型**, chat 侧引用同一个类型,
//	类型相同且零值相等 → 保证可读取.
//
//	为何基座在 agentcommon 而非 chat:
//	  chat → agentcommon 是既有依赖方向;
//	  agentcommon → chat 会形成 import 循环, Go 不允许.
//	  故契约放在双方共同依赖的底层包.
type ForcedIntentCtxKeyType struct{}

// ForcedIntentCtxKey 是全局唯一的 context key 实例 (零值即可).
type ForcedIntentCtxKey = ForcedIntentCtxKeyType

// ForcedIntentKey 是供 chat 侧 context.WithValue 使用的 key 实例.
var ForcedIntentKey = ForcedIntentCtxKeyType{}

// ApplyForcedIntent 把 ctx 中的强制检索意图写入搜索请求.
//
//	非 @mention 路径下它是 no-op, 保证既有行为逐字节不变.
func ApplyForcedIntent(ctx context.Context, req *search.FederatedSearchRequest) {
	if ctx == nil || req == nil {
		return
	}
	if v, ok := ctx.Value(ForcedIntentKey).(string); ok && v != "" {
		req.ForcedIntent = v
	}
}
