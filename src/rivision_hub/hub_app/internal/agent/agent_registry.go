/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    agent_registry.go
 * @Brief     :    P4.2: 动态 Agent 注册/卸载 (运行时 mount/unmount).
 *                  继承自 Registry, 添加:
 *                  - Mount(agent): 动态注册 agent
 *                  - Unmount(name): 动态注销 agent
 *                  - Watch(callback): 订阅变更通知
 *
 *                  设计参考:
 *                  - Koishi 的 plugin system (动态注册/卸载 plugin)
 *                  - EventEmitter 模式 (变更通知)
 *
 * @History   :
 *    2026-10-13 Initial: P4.2 dynamic agent registration
 *------------------------------------------------------------------------------
 */

package agent

import (
	"fmt"
	"sync"
)

// RegistryEvent 是注册表变更事件.
type RegistryEvent struct {
	Type      string // "mount" | "unmount" | "enable" | "disable"
	AgentName string // 受影响的 agent 名称
	Timestamp int64  // Unix 时间戳
}

// RegistryWatcher 是注册表变更观察者.
type RegistryWatcher func(event *RegistryEvent)

// DynamicRegistry 是支持动态 mount/unmount 的 Registry.
type DynamicRegistry struct {
	*Registry
	mu       sync.RWMutex
	watchers []RegistryWatcher
}

// NewDynamicRegistry 创建动态注册表.
func NewDynamicRegistry() *DynamicRegistry {
	return &DynamicRegistry{
		Registry: NewRegistry(),
	}
}

// Mount 动态注册一个 Agent.
// 如果同名已存在, 返回错误.
// category 和 tags 会自动注册.
func (r *DynamicRegistry) Mount(a Agent, category string, tags ...string) error {
	r.mu.Lock()
	defer r.mu.Unlock()

	name := a.Name()
	if name == "" {
		return &RegistryError{AgentName: name, Message: "agent name is empty"}
	}

	if r.agents[name] != nil {
		return &RegistryError{AgentName: name, Message: "agent already registered"}
	}

	// 注册
	r.agents[name] = a
	r.enabled[name] = true

	// 追加 tags
	if len(tags) > 0 {
		r.tags[name] = make([]string, len(tags))
		copy(r.tags[name], tags)
	}

	// 通知 watcher
	for _, w := range r.watchers {
		w(&RegistryEvent{
			Type:      "mount",
			AgentName: name,
		})
	}

	return nil
}

// Unmount 动态注销一个 Agent.
// 已建立的 tool call 不会被中断, 但新的 tool call 会拒绝.
// 如果 agent 不存在, 返回 false.
func (r *DynamicRegistry) Unmount(name string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()

	if r.agents[name] == nil {
		return false
	}

	delete(r.agents, name)
	delete(r.enabled, name)
	delete(r.tags, name)
	delete(r.descriptions, name)

	// 通知 watcher
	for _, w := range r.watchers {
		w(&RegistryEvent{
			Type:      "unmount",
			AgentName: name,
		})
	}

	return true
}

// Enable 启用一个 Agent.
func (r *DynamicRegistry) Enable(name string) {
	r.mu.Lock()
	defer r.mu.Unlock()

	if r.agents[name] == nil {
		return
	}
	r.enabled[name] = true

	for _, w := range r.watchers {
		w(&RegistryEvent{
			Type:      "enable",
			AgentName: name,
		})
	}
}

// Disable 禁用一个 Agent.
func (r *DynamicRegistry) Disable(name string) {
	r.mu.Lock()
	defer r.mu.Unlock()

	if r.agents[name] == nil {
		return
	}
	r.enabled[name] = false

	for _, w := range r.watchers {
		w(&RegistryEvent{
			Type:      "disable",
			AgentName: name,
		})
	}
}

// Watch 订阅注册表变更.
// 返回取消函数.
func (r *DynamicRegistry) Watch(watcher RegistryWatcher) (cancel func()) {
	r.mu.Lock()
	defer r.mu.Unlock()

	r.watchers = append(r.watchers, watcher)

	return func() {
		r.mu.Lock()
		defer r.mu.Unlock()

		for i := len(r.watchers) - 1; i >= 0; i-- {
			// 使用指针比较或函数引用计数
			if fmt.Sprintf("%p", r.watchers[i]) == fmt.Sprintf("%p", watcher) {
				r.watchers = append(r.watchers[:i], r.watchers[i+1:]...)
				break
			}
		}
	}
}

// Count 返回当前注册的 Agent 数量.
func (r *DynamicRegistry) Count() int {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return len(r.agents)
}

// RegistryError 是注册表错误.
type RegistryError struct {
	AgentName string
	Message   string
}

func (e *RegistryError) Error() string {
	return "registry error for agent " + e.AgentName + ": " + e.Message
}
