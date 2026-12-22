/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    provider_registry.go
 * @Brief     :    Provider Registry - singleton registry for LLM providers.
 * @History   :
 *    2026-10-10 Initial: Phase 2 Week 13 LLM Extensions
 *------------------------------------------------------------------------------
 */

package llm

import (
	"context"
	"log/slog"
	"sync"
)

// ProviderRegistry is a singleton registry for LLM providers.
type ProviderRegistry struct {
	mu        sync.RWMutex
	providers map[string]Provider
	logger    *slog.Logger
}

var (
	registryInstance *ProviderRegistry
	registryOnce    sync.Once
)

// GetRegistry returns the singleton ProviderRegistry instance.
func GetRegistry() *ProviderRegistry {
	registryOnce.Do(func() {
		registryInstance = &ProviderRegistry{
			providers: make(map[string]Provider),
			logger:    slog.Default(),
		}
	})
	return registryInstance
}

// Register registers an LLM Provider.
func (r *ProviderRegistry) Register(provider Provider) {
	r.mu.Lock()
	defer r.mu.Unlock()

	if provider == nil {
		r.logger.Warn("attempted to register nil provider")
		return
	}

	name := provider.Name()
	if name == "" {
		r.logger.Warn("attempted to register provider with empty name")
		return
	}

	if _, exists := r.providers[name]; exists {
		r.logger.Warn("provider already registered, overwriting", "name", name)
	}

	r.providers[name] = provider
	r.logger.Info("provider registered",
		"name", name,
		"type", provider.Type(),
	)
}

// Unregister removes a provider from the registry.
func (r *ProviderRegistry) Unregister(name string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.providers, name)
	r.logger.Info("provider unregistered", "name", name)
}

// Get returns a provider by name.
func (r *ProviderRegistry) Get(name string) (Provider, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	p, ok := r.providers[name]
	return p, ok
}

// List returns all registered providers.
func (r *ProviderRegistry) List() []Provider {
	r.mu.RLock()
	defer r.mu.RUnlock()

	providers := make([]Provider, 0, len(r.providers))
	for _, p := range r.providers {
		providers = append(providers, p)
	}
	return providers
}

// ListByType returns all providers of a specific type.
func (r *ProviderRegistry) ListByType(providerType ProviderType) []Provider {
	r.mu.RLock()
	defer r.mu.RUnlock()

	var providers []Provider
	for _, p := range r.providers {
		if p.Type() == providerType {
			providers = append(providers, p)
		}
	}
	return providers
}

// Available returns all currently available providers.
func (r *ProviderRegistry) Available(ctx context.Context) []Provider {
	r.mu.RLock()
	defer r.mu.RUnlock()

	var providers []Provider
	for _, p := range r.providers {
		if p.Available(ctx) {
			providers = append(providers, p)
		}
	}
	return providers
}

// AvailableByType returns available providers of a specific type.
func (r *ProviderRegistry) AvailableByType(ctx context.Context, providerType ProviderType) []Provider {
	r.mu.RLock()
	defer r.mu.RUnlock()

	var providers []Provider
	for _, p := range r.providers {
		if p.Type() == providerType && p.Available(ctx) {
			providers = append(providers, p)
		}
	}
	return providers
}

// DetectLocalProviders auto-detects and registers local LLM providers.
// Currently detects Ollama if running at localhost:11434.
func (r *ProviderRegistry) DetectLocalProviders(ctx context.Context) {
	ollama := NewOllamaProvider("http://localhost:11434", "")
	if ollama.Available(ctx) {
		r.mu.Lock()
		r.providers["ollama"] = ollama
		r.mu.Unlock()
		r.logger.Info("auto-detected Ollama provider",
			"models", ollama.SupportedModels(),
		)
	}
}

// Clear removes all providers from the registry.
func (r *ProviderRegistry) Clear() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.providers = make(map[string]Provider)
	r.logger.Info("provider registry cleared")
}

// Count returns the number of registered providers.
func (r *ProviderRegistry) Count() int {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return len(r.providers)
}

// RegisterWithConfig registers providers based on configuration.
func RegisterWithConfig(cfg *LLMConfig) {
	registry := GetRegistry()

	if cfg == nil {
		return
	}

	if cfg.LLMProviders.OpenAIKey != "" {
		openai := NewOpenAIProvider(cfg.LLMProviders.OpenAIKey, cfg.LLMProviders.OpenAIModel)
		registry.Register(openai)
	}

	if cfg.LLMProviders.AnthropicKey != "" {
		anthropic := NewAnthropicProvider(cfg.LLMProviders.AnthropicKey, cfg.LLMProviders.AnthropicModel)
		registry.Register(anthropic)
	}

	if cfg.LLMProviders.OllamaURL != "" {
		ollama := NewOllamaProvider(cfg.LLMProviders.OllamaURL, cfg.LLMProviders.OllamaModel)
		registry.Register(ollama)
	}
}

// LLMConfig holds provider-specific configuration.
type LLMConfig struct {
	LLMProviders struct {
		OpenAIKey    string `json:"openai_key,omitempty"`
		OpenAIModel  string `json:"openai_model,omitempty"`
		AnthropicKey string `json:"anthropic_key,omitempty"`
		AnthropicModel string `json:"anthropic_model,omitempty"`
		OllamaURL    string `json:"ollama_url,omitempty"`
		OllamaModel  string `json:"ollama_model,omitempty"`
	} `json:"llm_providers,omitempty"`
}
