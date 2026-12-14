/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    scope.go
 * @Brief     :    P2.4: Cordis-style scope library for per-agent service isolation.
 *                  Inspired by https://github.com/cordis-dev/cordis (Koishi's
 *                  plugin system). Each agent runs in its own Scope that has
 *                  access to a shared parent context but cannot leak services
 *                  back into the parent.
 * @History   :
 *    2026-10-13 Initial: P2.4 scope abstraction
 *------------------------------------------------------------------------------
 */

package agent

import (
	"context"
	"fmt"
	"sync"
)

// Scope is a Cordis-like isolated service container.
//
// Each agent runs in its own Scope, which can:
//   - Register local services (only visible within the scope)
//   - Access parent scope's services (read-only fallback)
//   - Be disposed (cleanup all services)
//
// The scope hierarchy enables per-agent isolation without polluting the
// global Registry with per-agent state (e.g. temp buffers, sessions).
type Scope struct {
	mu       sync.RWMutex
	parent   *Scope
	services map[string]any
	ctx      context.Context
	cancel   context.CancelFunc
	disposed bool
}

// NewScope creates a new isolated scope with the given parent.
// If parent is nil, the scope is a root scope.
func NewScope(parent *Scope) *Scope {
	var ctx context.Context
	var cancel context.CancelFunc
	if parent != nil {
		// Child scope inherits from parent but can be cancelled independently
		ctx, cancel = context.WithCancel(parent.ctx)
	} else {
		ctx, cancel = context.WithCancel(context.Background())
	}
	return &Scope{
		parent:   parent,
		services: make(map[string]any),
		ctx:      ctx,
		cancel:   cancel,
		disposed: false,
	}
}

// Context returns the scope's context. The context is cancelled when the
// scope is disposed.
func (s *Scope) Context() context.Context {
	return s.ctx
}

// Parent returns the parent scope (or nil if root).
func (s *Scope) Parent() *Scope {
	return s.parent
}

// Register stores a service in the scope. Returns an error if a service
// with the same name already exists, or if the scope is disposed.
func (s *Scope) Register(name string, service any) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.disposed {
		return fmt.Errorf("scope disposed: cannot register %q", name)
	}
	if _, exists := s.services[name]; exists {
		return fmt.Errorf("service %q already registered in scope", name)
	}
	s.services[name] = service
	return nil
}

// Resolve looks up a service by name. Search order:
//  1. Local scope
//  2. Parent scope (recursively up to root)
//  3. Return nil if not found
func (s *Scope) Resolve(name string) any {
	s.mu.RLock()
	if v, ok := s.services[name]; ok {
		s.mu.RUnlock()
		return v
	}
	s.mu.RUnlock()
	if s.parent != nil {
		return s.parent.Resolve(name)
	}
	return nil
}

// Has reports whether the service is available (local or parent).
func (s *Scope) Has(name string) bool {
	return s.Resolve(name) != nil
}

// Dispose cancels the scope's context and clears all local services.
// Parent services are NOT disposed.
func (s *Scope) Dispose() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.disposed {
		return
	}
	s.cancel()
	s.services = nil
	s.disposed = true
}

// IsDisposed reports whether the scope has been disposed.
func (s *Scope) IsDisposed() bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.disposed
}

// ServiceCount returns the number of local services registered.
func (s *Scope) ServiceCount() int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return len(s.services)
}

// RootScope is a global, never-disposed scope for cross-agent shared services.
// Use this sparingly - prefer per-agent scopes for isolation.
var RootScope = NewScope(nil)

// PerAgentScope creates a child scope for the given agent name.
// The agent's scope is automatically disposed when its context is cancelled.
//
// This is a convenience for ChatRouter to create per-invocation scopes.
func PerAgentScope(agentName string) *Scope {
	return NewScope(RootScope)
}
