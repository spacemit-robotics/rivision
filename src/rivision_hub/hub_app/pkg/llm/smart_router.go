/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    smart_router.go
 * @Brief     :    Smart Router - tier-based routing with fallback chains.
 * @History   :
 *    2026-10-10 Initial: Phase 2 Week 13 Smart Router
 *------------------------------------------------------------------------------
 */

package llm

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"
)

// Tier-based routing priorities:
// - Router tier: Local CPU (Ollama) - lightweight routing decisions
// - Agent tier: Local GPU (HubAI) - standard agent execution
// - Complex tier: Cloud (OpenAI/Anthropic) - complex reasoning

// TierConfig defines routing configuration for a specific tier.
type TierConfig struct {
	Tier         RouterTier
	PrimaryType  ProviderType
	Fallbacks   []string // provider names in order
	ForcePrivacy bool    // force local even if cloud is faster
}

// SmartRouter implements intelligent LLM routing based on task complexity.
type SmartRouter struct {
	registry    *ProviderRegistry
	logger      *slog.Logger
	tierConfigs map[RouterTier]TierConfig
	fallbacks   map[string][]string // provider -> fallback providers
	mu          struct {
		sync.RWMutex
	}
}

// NewSmartRouter creates a new SmartRouter.
func NewSmartRouter(registry *ProviderRegistry, logger *slog.Logger) *SmartRouter {
	if logger == nil {
		logger = slog.Default()
	}
	if registry == nil {
		registry = GetRegistry()
	}

	r := &SmartRouter{
		registry:    registry,
		logger:      logger,
		tierConfigs: make(map[RouterTier]TierConfig),
		fallbacks:   make(map[string][]string),
	}

	// Default tier configurations
	r.tierConfigs[TierRouter] = TierConfig{
		Tier:        TierRouter,
		PrimaryType: ProviderTypeLocalCPU,
		Fallbacks:   []string{"hub_ai", "openai", "anthropic"},
	}

	r.tierConfigs[TierAgent] = TierConfig{
		Tier:        TierAgent,
		PrimaryType: ProviderTypeLocal,
		Fallbacks:   []string{"openai", "anthropic", "ollama"},
	}

	r.tierConfigs[TierComplex] = TierConfig{
		Tier:        TierComplex,
		PrimaryType: ProviderTypeCloud,
		Fallbacks:   []string{"anthropic", "openai"},
	}

	// Default fallback chains
	r.fallbacks["openai"] = []string{"anthropic", "hub_ai", "ollama"}
	r.fallbacks["anthropic"] = []string{"openai", "hub_ai", "ollama"}
	r.fallbacks["hub_ai"] = []string{"ollama", "openai"}
	r.fallbacks["ollama"] = []string{"hub_ai", "openai"}

	return r
}

// Select returns the best provider for the given task context.
func (r *SmartRouter) Select(ctx context.Context, taskCtx *TaskContext) (Provider, error) {
	if taskCtx == nil {
		taskCtx = &TaskContext{Tier: string(TierAgent)}
	}

	tier := RouterTier(taskCtx.Tier)
	if tier == "" {
		tier = TierAgent
	}

	// 1. Privacy-aware routing (force local even if tier prefers cloud)
	if taskCtx.Privacy {
		// Privacy always picks the most local available provider.
		return r.selectLocalProvider(ctx)
	}
	if taskCtx.ForceCloud {
		return r.selectProviderForTier(ctx, tier, true)
	}

	// 2. Tenant-based routing (Phase 2 multi-tenant)
	if taskCtx.TenantID != "" {
		return r.selectProviderForTenant(ctx, taskCtx)
	}

	// 3. Standard tier-based routing
	return r.selectProviderForTier(ctx, tier, false)
}

// selectProviderForTier selects provider based on tier configuration.
func (r *SmartRouter) selectProviderForTier(ctx context.Context, tier RouterTier, forceCloud bool) (Provider, error) {
	config, ok := r.tierConfigs[tier]
	if !ok {
		tier = TierAgent
		config = r.tierConfigs[tier]
	}

	// Determine which types are acceptable
	preferredType := config.PrimaryType
	if forceCloud {
		preferredType = ProviderTypeCloud
	}

	// Build full candidate list: filter by preferred type first,
	// then by fallbacks in declared order.
	candidates := make([]Provider, 0, len(config.Fallbacks))
	seen := make(map[string]bool)

	addIfMatch := func(name string) {
		if seen[name] {
			return
		}
		provider, ok := r.registry.Get(name)
		if !ok {
			return
		}
		if provider.Type() == preferredType {
			seen[name] = true
			candidates = append(candidates, provider)
		}
	}

	// 1. Try preferred-type providers in fallback order.
	for _, name := range config.Fallbacks {
		addIfMatch(name)
	}
	// 2. If none matched, try all available providers of preferred type.
	if len(candidates) == 0 {
		for _, p := range r.registry.List() {
			if p.Type() == preferredType {
				addIfMatch(p.Name())
			}
		}
	}

	for _, provider := range candidates {
		if provider.Available(ctx) {
			r.logger.Debug("smart router selected provider",
				"provider", provider.Name(),
				"tier", tier,
				"type", provider.Type(),
			)
			return provider, nil
		}
	}

	// Try any available provider
	available := r.registry.Available(ctx)
	if len(available) > 0 {
		r.logger.Warn("smart router falling back to any available provider",
			"tier", tier,
			"count", len(available),
		)
		return available[0], nil
	}

	return nil, ErrNoProviderAvailable
}

// selectLocalProvider picks the most local provider available.
// Preference order: LocalCPU > Local > (anything else as last resort).
func (r *SmartRouter) selectLocalProvider(ctx context.Context) (Provider, error) {
	var cpuProvider, localProvider, anyProvider Provider
	for _, p := range r.registry.Available(ctx) {
		switch p.Type() {
		case ProviderTypeLocalCPU:
			if cpuProvider == nil {
				cpuProvider = p
			}
		case ProviderTypeLocal:
			if localProvider == nil {
				localProvider = p
			}
		default:
			if anyProvider == nil {
				anyProvider = p
			}
		}
	}
	if cpuProvider != nil {
		return cpuProvider, nil
	}
	if localProvider != nil {
		return localProvider, nil
	}
	if anyProvider != nil {
		return anyProvider, nil
	}
	return nil, ErrNoProviderAvailable
}

// selectProviderForTenant selects provider based on tenant configuration.
func (r *SmartRouter) selectProviderForTenant(ctx context.Context, taskCtx *TaskContext) (Provider, error) {
	// For Phase 2, tenant-based routing can be enhanced with quota tracking
	// Currently falls back to standard tier-based routing
	return r.selectProviderForTier(ctx, RouterTier(taskCtx.Tier), taskCtx.ForceCloud)
}

// SetTierConfig updates the tier configuration.
func (r *SmartRouter) SetTierConfig(tier RouterTier, config TierConfig) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.tierConfigs[tier] = config
}

// SetFallbackChain sets the fallback chain for a provider.
func (r *SmartRouter) SetFallbackChain(primary string, fallbacks []string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.fallbacks[primary] = fallbacks
}

// GetFallbackChain returns the fallback chain for a provider.
func (r *SmartRouter) GetFallbackChain(primary string) []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.fallbacks[primary]
}

// SelectWithFallback selects a provider and returns a chain for error recovery.
func (r *SmartRouter) SelectWithFallback(ctx context.Context, taskCtx *TaskContext) ([]Provider, error) {
	if taskCtx == nil {
		taskCtx = &TaskContext{Tier: string(TierAgent)}
	}

	tier := RouterTier(taskCtx.Tier)
	if tier == "" {
		tier = TierAgent
	}

	config, ok := r.tierConfigs[tier]
	if !ok {
		config = r.tierConfigs[TierAgent]
	}

	var providers []Provider
	seen := make(map[string]bool)

	// Add fallback chain
	for _, name := range config.Fallbacks {
		if seen[name] {
			continue
		}
		provider, ok := r.registry.Get(name)
		if !ok {
			continue
		}
		if provider.Available(ctx) {
			providers = append(providers, provider)
			seen[name] = true
		}
	}

	// Add any other available providers
	for _, p := range r.registry.Available(ctx) {
		if !seen[p.Name()] {
			providers = append(providers, p)
			seen[p.Name()] = true
		}
	}

	if len(providers) == 0 {
		return nil, ErrNoProviderAvailable
	}

	return providers, nil
}

// EstimateCost estimates the cost tier for a request.
func (r *SmartRouter) EstimateCost(taskCtx *TaskContext) string {
	if taskCtx == nil {
		return "medium"
	}

	tier := RouterTier(taskCtx.Tier)
	switch tier {
	case TierRouter:
		return "low"
	case TierAgent:
		return "medium"
	case TierComplex:
		return "high"
	default:
		return "medium"
	}
}

// PrivacyLevel determines the privacy level for a task.
func (r *SmartRouter) PrivacyLevel(taskCtx *TaskContext) string {
	if taskCtx == nil {
		return "normal"
	}

	if taskCtx.Privacy {
		return "high"
	}

	if taskCtx.TenantID != "" {
		return "tenant"
	}

	return "normal"
}

// RecommendedProvider returns the recommended provider for a tier.
func (r *SmartRouter) RecommendedProvider(tier RouterTier) (Provider, bool) {
	config, ok := r.tierConfigs[tier]
	if !ok {
		return nil, false
	}

	provider, ok := r.registry.Get(config.Fallbacks[0])
	return provider, ok
}

// GetStats returns routing statistics.
func (r *SmartRouter) GetStats() map[string]any {
	r.mu.Lock()
	defer r.mu.Unlock()

	stats := map[string]any{
		"tier_configs": make(map[string]TierConfig),
		"total_providers": r.registry.Count(),
	}

	for tier, config := range r.tierConfigs {
		stats["tier_configs"].(map[string]TierConfig)[string(tier)] = config
	}

	return stats
}

// RouteRequest routes a request through the fallback chain.
func (r *SmartRouter) RouteRequest(ctx context.Context, req *Request, taskCtx *TaskContext) (*Response, error) {
	providers, err := r.SelectWithFallback(ctx, taskCtx)
	if err != nil {
		return nil, err
	}

	var lastErr error
	for _, provider := range providers {
		resp, err := provider.Chat(ctx, req)
		if err == nil {
			r.logger.Debug("routed request to provider",
				"provider", provider.Name(),
				"tier", taskCtx.Tier,
			)
			return resp, nil
		}
		lastErr = err
		r.logger.Warn("provider failed, trying fallback",
			"provider", provider.Name(),
			"error", err,
		)
	}

	if lastErr != nil {
		return nil, lastErr
	}
	return nil, ErrNoProviderAvailable
}

// RouteStream routes a streaming request through the fallback chain.
func (r *SmartRouter) RouteStream(ctx context.Context, req *Request, taskCtx *TaskContext) (<-chan *Chunk, error) {
	providers, err := r.SelectWithFallback(ctx, taskCtx)
	if err != nil {
		return nil, err
	}

	// Try each provider in order
	for _, provider := range providers {
		ch, err := provider.Stream(ctx, req)
		if err != nil {
			r.logger.Warn("stream provider failed, trying fallback",
				"provider", provider.Name(),
				"error", err,
			)
			continue
		}
		return ch, nil
	}

	return nil, errors.New("all providers failed")
}

// ParseTierFromModel parses tier from model name.
func ParseTierFromModel(model string) RouterTier {
	model = strings.ToLower(model)

	if strings.Contains(model, "gpt-4") || strings.Contains(model, "claude-3-5") || strings.Contains(model, "claude-3-opus") {
		return TierComplex
	}

	if strings.Contains(model, "llama3") || strings.Contains(model, "mistral") || strings.Contains(model, "qwen") {
		return TierRouter
	}

	return TierAgent
}
