/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    types.go
 * @Brief     :    Tenant types and data structures.
 * @History   :
 *    2026-10-10 Initial: Phase 2 Week 14 Multi-Tenant Support
 *------------------------------------------------------------------------------
 */

package tenant

import (
	"time"
)

// PlanType defines the subscription plan level.
type PlanType string

const (
	PlanFree       PlanType = "free"
	PlanBasic      PlanType = "basic"
	PlanPro        PlanType = "pro"
	PlanEnterprise PlanType = "enterprise"
)

// Quota represents resource quota limits.
type Quota struct {
	// API calls per month
	APICalls int64 `json:"api_calls"`
	// Storage in bytes
	StorageBytes int64 `json:"storage_bytes"`
	// Max number of agents
	MaxAgents int `json:"max_agents"`
	// Max sessions
	MaxSessions int `json:"max_sessions"`
	// Max cameras
	MaxCameras int `json:"max_cameras"`
	// Custom quotas
	Custom map[string]int64 `json:"custom,omitempty"`
}

// DefaultQuotas returns default quotas by plan.
func DefaultQuotas(plan PlanType) Quota {
	switch plan {
	case PlanFree:
		return Quota{
			APICalls:     1000,
			StorageBytes: 100 * 1024 * 1024, // 100MB
			MaxAgents:    2,
			MaxSessions:  5,
			MaxCameras:   3,
		}
	case PlanBasic:
		return Quota{
			APICalls:     10000,
			StorageBytes: 1024 * 1024 * 1024, // 1GB
			MaxAgents:    5,
			MaxSessions:  20,
			MaxCameras:   10,
		}
	case PlanPro:
		return Quota{
			APICalls:     100000,
			StorageBytes: 10 * 1024 * 1024 * 1024, // 10GB
			MaxAgents:    20,
			MaxSessions:  100,
			MaxCameras:   50,
		}
	case PlanEnterprise:
		return Quota{
			APICalls:     -1, // Unlimited
			StorageBytes: -1,
			MaxAgents:    -1,
			MaxSessions:  -1,
			MaxCameras:   -1,
		}
	default:
		return DefaultQuotas(PlanFree)
	}
}

// Tenant represents a tenant in the multi-tenant system.
type Tenant struct {
	// Unique identifier
	ID string `json:"id"`
	// Display name
	Name string `json:"name"`
	// Contact email
	Email string `json:"email"`
	// Subscription plan
	Plan PlanType `json:"plan"`
	// Active status
	Active bool `json:"active"`
	// LLM provider preference
	LLMProvider string `json:"llm_provider,omitempty"`
	// LLM model preference
	LLMModel string `json:"llm_model,omitempty"`
	// Custom settings
	Settings map[string]any `json:"settings,omitempty"`
	// Quota limits
	Quota Quota `json:"quota"`
	// Current usage
	Usage Quota `json:"usage"`
	// Created timestamp
	CreatedAt time.Time `json:"created_at"`
	// Updated timestamp
	UpdatedAt time.Time `json:"updated_at"`
	// Plan expires at
	ExpiresAt *time.Time `json:"expires_at,omitempty"`
}

// NewTenant creates a new tenant with default settings.
func NewTenant(id, name, email string, plan PlanType) *Tenant {
	now := time.Now()
	return &Tenant{
		ID:        id,
		Name:      name,
		Email:     email,
		Plan:      plan,
		Active:    true,
		Quota:     DefaultQuotas(plan),
		Usage:     Quota{},
		CreatedAt: now,
		UpdatedAt: now,
	}
}

// IsExpired checks if the tenant's plan has expired.
func (t *Tenant) IsExpired() bool {
	if t.ExpiresAt == nil {
		return false
	}
	return time.Now().After(*t.ExpiresAt)
}

// IsActive checks if the tenant is active.
func (t *Tenant) IsActive() bool {
	return t.Active && !t.IsExpired()
}

// WithinQuota checks if a resource is within quota limits.
func (t *Tenant) WithinQuota(resource string, value int64) bool {
	limit := t.GetQuotaLimit(resource)
	if limit < 0 {
		return true // Unlimited
	}
	usage := t.GetUsage(resource)
	return usage+value <= limit
}

// GetQuotaLimit returns the quota limit for a resource.
func (t *Tenant) GetQuotaLimit(resource string) int64 {
	switch resource {
	case "api_calls":
		return t.Quota.APICalls
	case "storage_bytes":
		return t.Quota.StorageBytes
	case "max_agents":
		return int64(t.Quota.MaxAgents)
	case "max_sessions":
		return int64(t.Quota.MaxSessions)
	case "max_cameras":
		return int64(t.Quota.MaxCameras)
	default:
		if t.Quota.Custom != nil {
			if v, ok := t.Quota.Custom[resource]; ok {
				return v
			}
		}
		return 0
	}
}

// GetUsage returns current usage for a resource.
func (t *Tenant) GetUsage(resource string) int64 {
	switch resource {
	case "api_calls":
		return t.Usage.APICalls
	case "storage_bytes":
		return t.Usage.StorageBytes
	case "max_agents":
		return int64(t.Usage.MaxAgents)
	case "max_sessions":
		return int64(t.Usage.MaxSessions)
	case "max_cameras":
		return int64(t.Usage.MaxCameras)
	default:
		if t.Usage.Custom != nil {
			if v, ok := t.Usage.Custom[resource]; ok {
				return v
			}
		}
		return 0
	}
}

// IncrementUsage increments usage for a resource.
func (t *Tenant) IncrementUsage(resource string, value int64) {
	switch resource {
	case "api_calls":
		t.Usage.APICalls += value
	case "storage_bytes":
		t.Usage.StorageBytes += value
	case "max_agents":
		t.Usage.MaxAgents += int(value)
	case "max_sessions":
		t.Usage.MaxSessions += int(value)
	case "max_cameras":
		t.Usage.MaxCameras += int(value)
	default:
		if t.Usage.Custom == nil {
			t.Usage.Custom = make(map[string]int64)
		}
		t.Usage.Custom[resource] += value
	}
}

// TenantContext carries tenant information in request context.
type TenantContext struct {
	// Tenant ID
	TenantID string
	// Tenant object
	Tenant *Tenant
	// User ID within tenant
	UserID string
	// User role within tenant
	Role string
	// Request metadata
	Metadata map[string]any
}

// NewTenantContext creates a new tenant context.
func NewTenantContext(tenantID string, tenant *Tenant) *TenantContext {
	return &TenantContext{
		TenantID: tenantID,
		Tenant:   tenant,
		Metadata: make(map[string]any),
	}
}

// SetUser sets the user information in context.
func (tc *TenantContext) SetUser(userID, role string) {
	tc.UserID = userID
	tc.Role = role
}

// HasRole checks if user has a specific role.
func (tc *TenantContext) HasRole(role string) bool {
	if tc.Role == "admin" {
		return true
	}
	return tc.Role == role
}

// IsAdmin checks if user is admin.
func (tc *TenantContext) IsAdmin() bool {
	return tc.Role == "admin" || tc.Role == "owner"
}

// TenantSettings holds tenant-specific settings.
type TenantSettings struct {
	// Privacy mode (force local LLM)
	PrivacyMode bool `json:"privacy_mode"`
	// Custom LLM endpoint
	LLMEndpoint string `json:"llm_endpoint,omitempty"`
	// Custom LLM API key (encrypted)
	LLMAPIKey string `json:"llm_api_key,omitempty"`
	// Custom branding
	Branding map[string]string `json:"branding,omitempty"`
	// Notification settings
	Notifications NotificationSettings `json:"notifications"`
}

// NotificationSettings controls notification delivery.
type NotificationSettings struct {
	Email   bool `json:"email"`
	Webhook bool `json:"webhook"`
	Slack   bool `json:"slack"`
}
