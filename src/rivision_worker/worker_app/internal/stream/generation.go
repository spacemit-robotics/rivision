package stream

import "time"

// =============================================================================
// Generation 墓碑表 (bug #generation-resets-on-hub-initiated-rebuild)
//
// ★ 2026-11-03 新增.
//
// 背景:
//
//	generation 的语义是"这条流被重建过多少次"的可追溯计数.
//	它与 config_digest 配套使用: digest 变了 ⇒ 配置变了 ⇒ 需要重建.
//
//	但 Hub 触发配置重建的路径是 **release → dispatch 两步**:
//
//	  (1) Hub: SendStreamReleaseRequest → worker DeleteStream
//	      ⇒ worker 删掉 m.streams[ID] 和 sqlite 记录
//	  (2) Hub: SendStreamRequest → worker HandleReceive → CreateStream
//	      ⇒ 此时本地已无旧记录 ⇒ prevGeneration = 0
//
//	于是每次 Hub 发起的重建都把 generation 归零, 计数完全失效.
//	实测: 配置漂移触发重建后, generation 从 2 变回 0.
//
//	注意: 这与 worker **自己**检测到的漂移 (HandleReceive 内比对 digest)
//	不同 —— 那条路径在删除前就捕获了 prevGeneration, 计数是正确的.
//	所以问题只出在 "Hub 先删再建" 的路径上.
//
// 修复:
//
//	删除时把 generation 记进墓碑表; 下次同 ID 建流时继承并 +1.
//
// ★ 关键细节 (实现时踩到的坑):
//
//	墓碑必须记录"这条流**存在过**", 而不只是"generation > 0".
//	因为 generation 初始就是 0 —— 首建流 generation=0,
//	若只记录 generation>0 的墓碑, 则"存在过但从未重建过"这个事实会丢失,
//	下一次 Hub 重建时依然归零.
//
//	因此墓碑用独立的 existed 标记表达"存在过", generation 只是附带信息.
// =============================================================================

// generationTombstoneEntry 记录已删除流的 generation, 供下次重建时继承.
type generationTombstoneEntry struct {
	// generation 是删除时的 generation 计数.
	generation int
	// deletedAt 是删除时刻 (用于 TTL).
	deletedAt time.Time
}

// generationTombstoneTTL 是墓碑的有效期.
//
// 取 1 小时: 覆盖 Hub release→dispatch 的间隔 (实测 < 5s),
// 又不会让长期不重建的流继承一个过时的计数.
const generationTombstoneTTL = time.Hour

// rememberGeneration 在流被删除时记录其 generation (写墓碑).
//
// ★ 必须记录 generation == 0 的情况:
//
//	"存在过但从未重建" 与 "从未存在" 是两件事.
//	若只记 generation > 0, 则首建流 (generation=0) 删除后不留痕,
//	下次 Hub 重建时又会归零 ⇒ 计数永远起不来.
//
// 幂等: 同一 ID 重复删除只保留**最大**的 generation,
// 避免"重建(2) → 删除 → 再删除"把计数倒退.
func (m *Manager) rememberGeneration(streamID string, generation int) {
	if streamID == "" {
		return
	}
	if generation < 0 {
		generation = 0
	}
	m.muGenerationTombstone.Lock()
	defer m.muGenerationTombstone.Unlock()
	if m.generationTombstone == nil {
		m.generationTombstone = make(map[string]generationTombstoneEntry)
	}
	now := time.Now()
	// 顺带清理过期墓碑 (每次写时顺带做, 避免单独起 goroutine).
	for id, e := range m.generationTombstone {
		if now.Sub(e.deletedAt) > generationTombstoneTTL {
			delete(m.generationTombstone, id)
		}
	}
	if prev, ok := m.generationTombstone[streamID]; ok && prev.generation > generation {
		// 已有的计数更大 ⇒ 保留更大的 (计数绝不倒退).
		return
	}
	m.generationTombstone[streamID] = generationTombstoneEntry{
		generation: generation,
		deletedAt:  now,
	}
}

// consumeGeneration 取出并消费墓碑中的 generation.
//
// 返回 (gen, true) 表示该 ID 之前**存在过**且已被删除,
// 这次建流应视为"重建" ⇒ generation 应在 gen 基础上 +1.
//
// ★ 注意"消费"语义: 取出即删除.
//
//	否则同一条流如果反复失败重建, 墓碑会被无限复用,
//	导致 generation 虚增.
func (m *Manager) consumeGeneration(streamID string) (int, bool) {
	m.muGenerationTombstone.Lock()
	defer m.muGenerationTombstone.Unlock()
	if m.generationTombstone == nil {
		return 0, false
	}
	e, ok := m.generationTombstone[streamID]
	if !ok {
		return 0, false
	}
	delete(m.generationTombstone, streamID)
	if time.Since(e.deletedAt) > generationTombstoneTTL {
		return 0, false
	}
	return e.generation, true
}

// discardGenerationTombstone 丢弃某 ID 的墓碑 (不消费计数).
//
// 用于"本地记录存在"的场景: 本地记录是权威来源,
// 墓碑只是它的旧快照 ⇒ 必须丢弃, 否则下次重建会继承一个陈旧的值.
func (m *Manager) discardGenerationTombstone(streamID string) {
	m.muGenerationTombstone.Lock()
	defer m.muGenerationTombstone.Unlock()
	if m.generationTombstone == nil {
		return
	}
	delete(m.generationTombstone, streamID)
}

// resolveGeneration 计算新建流应使用的 generation 基准.
//
// 返回 (base, isRebuild):
//   - (gen, true):  该 ID 之前存在过并被删 ⇒ 本次是重建 ⇒ 基准为 gen
//   - (fallback, false): 无墓碑 ⇒ 首次创建 ⇒ 基准为 fallback
//
// 调用方负责决定是否 +1 (重建才 +1, 首次创建保持 0).
func (m *Manager) resolveGeneration(streamID string, fallback int) (int, bool) {
	if gen, ok := m.consumeGeneration(streamID); ok {
		return gen, true
	}
	return fallback, false
}
