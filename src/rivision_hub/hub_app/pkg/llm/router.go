/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    router.go
 * @Brief     :    LLM Router for Phase 2 - selects the appropriate LLM provider
 *                  based on task context (tier, privacy, etc.).
 * @History   :
 *    2026-10-10 Initial: stub implementation returning default provider
 *------------------------------------------------------------------------------
 */

package llm

import (
	"context"
	"log/slog"
)

// RouterTier defines the complexity tier for LLM routing decisions.
type RouterTier string

const (
	// TierRouter: lightweight routing decisions (selecting provider)
	TierRouter RouterTier = "router"
	// TierAgent: standard agent execution
	TierAgent RouterTier = "agent"
	// TierComplex: complex reasoning (Phase 2)
	TierComplex RouterTier = "complex"
)

// TierRule defines a selection rule for a specific tier.
type TierRule struct {
	Tier       RouterTier
	PreferType ProviderType // Preferred provider type for this tier
	Fallback   string       // Fallback provider name if preferred unavailable
}

// Router selects the appropriate LLM provider based on task context.
//
// Phase 1: Simple stub that returns the default provider from Manager.
// Phase 2: Full implementation with tier-based selection, privacy rules,
// and cloud/local preferences.
type Router struct {
	manager *Manager
	logger  *slog.Logger

	// tierRules defines provider preferences per tier
	tierRules map[RouterTier]TierRule
}

// NewRouter creates a new LLM Router.
func NewRouter(manager *Manager, logger *slog.Logger) *Router {
	if logger == nil {
		logger = slog.Default()
	}
	r := &Router{
		manager:   manager,
		logger:    logger,
		tierRules: make(map[RouterTier]TierRule),
	}
	// Default tier rules (Phase 1)
	r.tierRules[TierRouter] = TierRule{
		Tier:       TierRouter,
		PreferType: ProviderTypeLocal,
	}
	r.tierRules[TierAgent] = TierRule{
		Tier:       TierAgent,
		PreferType: ProviderTypeLocal,
	}
	r.tierRules[TierComplex] = TierRule{
		Tier:       TierComplex,
		PreferType: ProviderTypeCloud,
	}
	return r
}

// Select returns the appropriate provider for the given task context.
//
// Phase 1 implementation: returns default provider.
// Phase 2 implementation: uses tierRules, privacy, and ForceCloud settings.
func (r *Router) Select(ctx context.Context, taskCtx *TaskContext) (Provider, error) {
	if taskCtx == nil {
		taskCtx = &TaskContext{Tier: string(TierAgent)}
	}

	// Phase 1: Simple fallback to Manager's default provider
	provider := r.manager.DefaultProvider()
	if provider == nil {
		return nil, ErrNoProviderAvailable
	}

	r.logger.Debug("router selected provider",
		"provider", provider.Name(),
		"tier", taskCtx.Tier,
	)
	return provider, nil
}

// ErrNoProviderAvailable is returned when no provider is available.
var ErrNoProviderAvailable = &RouterError{Message: "no LLM provider available"}

// RouterError represents a routing error.
type RouterError struct {
	Message string
}

func (e *RouterError) Error() string {
	return e.Message
}
