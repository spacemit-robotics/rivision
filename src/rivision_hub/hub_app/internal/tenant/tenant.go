/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    tenant.go
 * @Brief     :    Tenant manager singleton.
 * @History   :
 *    2026-10-10 Initial: Phase 2 Week 14 Multi-Tenant Support
 *------------------------------------------------------------------------------
 */

package tenant

import (
	"context"
	"fmt"
	"log/slog"
	"sync"
)

// TenantManager manages tenants and their resources.
type TenantManager struct {
	store  TenantStore
	logger *slog.Logger
	mu     sync.RWMutex
}

var (
	managerInstance *TenantManager
	managerOnce     sync.Once
)

// NewTenantManager creates a new tenant manager.
func NewTenantManager(store TenantStore, logger *slog.Logger) *TenantManager {
	if logger == nil {
		logger = slog.Default()
	}
	return &TenantManager{
		store:  store,
		logger: logger,
	}
}

// GetManager returns the singleton tenant manager instance.
func GetManager() *TenantManager {
	return managerInstance
}

// InitManager initializes the singleton manager.
func InitManager(store TenantStore, logger *slog.Logger) *TenantManager {
	managerOnce.Do(func() {
		managerInstance = NewTenantManager(store, logger)
	})
	return managerInstance
}

// GetTenant retrieves a tenant by ID.
func (m *TenantManager) GetTenant(ctx context.Context, id string) (*Tenant, error) {
	if m.store == nil {
		return nil, fmt.Errorf("tenant store not initialized")
	}
	return m.store.GetTenant(ctx, id)
}

// ListTenants lists all tenants.
func (m *TenantManager) ListTenants(ctx context.Context) ([]*Tenant, error) {
	if m.store == nil {
		return nil, fmt.Errorf("tenant store not initialized")
	}
	return m.store.ListTenants(ctx)
}

// CreateTenant creates a new tenant.
func (m *TenantManager) CreateTenant(ctx context.Context, id, name, email string, plan PlanType) (*Tenant, error) {
	if m.store == nil {
		return nil, fmt.Errorf("tenant store not initialized")
	}

	tenant := NewTenant(id, name, email, plan)
	if err := m.store.CreateTenant(ctx, tenant); err != nil {
		return nil, err
	}

	m.logger.Info("tenant created",
		"id", id,
		"name", name,
		"plan", plan,
	)

	return tenant, nil
}

// UpdateTenant updates an existing tenant.
func (m *TenantManager) UpdateTenant(ctx context.Context, tenant *Tenant) error {
	if m.store == nil {
		return fmt.Errorf("tenant store not initialized")
	}
	return m.store.UpdateTenant(ctx, tenant)
}

// DeleteTenant deletes a tenant.
func (m *TenantManager) DeleteTenant(ctx context.Context, id string) error {
	if m.store == nil {
		return fmt.Errorf("tenant store not initialized")
	}
	return m.store.DeleteTenant(ctx, id)
}

// CheckQuota checks if a tenant is within quota for a resource.
func (m *TenantManager) CheckQuota(ctx context.Context, tenantID, resource string, value int64) error {
	tenant, err := m.GetTenant(ctx, tenantID)
	if err != nil {
		return err
	}

	if !tenant.WithinQuota(resource, value) {
		return &QuotaExceededError{
			TenantID: tenantID,
			Resource: resource,
			Limit:   tenant.GetQuotaLimit(resource),
			Usage:   tenant.GetUsage(resource),
		}
	}

	return nil
}

// ConsumeQuota increments usage for a resource.
func (m *TenantManager) ConsumeQuota(ctx context.Context, tenantID, resource string, value int64) error {
	if err := m.CheckQuota(ctx, tenantID, resource, value); err != nil {
		return err
	}

	if m.store == nil {
		return fmt.Errorf("tenant store not initialized")
	}

	return m.store.IncrementUsage(ctx, tenantID, resource, value)
}

// GetUsage returns current usage for a tenant.
func (m *TenantManager) GetUsage(ctx context.Context, tenantID string) (Quota, error) {
	if m.store == nil {
		return Quota{}, fmt.Errorf("tenant store not initialized")
	}
	return m.store.GetUsage(ctx, tenantID)
}

// UpgradePlan upgrades a tenant to a new plan.
func (m *TenantManager) UpgradePlan(ctx context.Context, tenantID string, newPlan PlanType) error {
	tenant, err := m.GetTenant(ctx, tenantID)
	if err != nil {
		return err
	}

	tenant.Plan = newPlan
	tenant.Quota = DefaultQuotas(newPlan)

	return m.UpdateTenant(ctx, tenant)
}

// DowngradePlan downgrades a tenant to a new plan.
func (m *TenantManager) DowngradePlan(ctx context.Context, tenantID string, newPlan PlanType) error {
	tenant, err := m.GetTenant(ctx, tenantID)
	if err != nil {
		return err
	}

	// Check if current usage exceeds new plan limits
	if newPlan != PlanEnterprise && tenant.Usage.APICalls > DefaultQuotas(newPlan).APICalls {
		return fmt.Errorf("current usage exceeds %s plan limits", newPlan)
	}

	tenant.Plan = newPlan
	tenant.Quota = DefaultQuotas(newPlan)

	return m.UpdateTenant(ctx, tenant)
}

// QuotaError represents a quota exceeded error.
type QuotaError struct {
	TenantID string
	Resource string
	Limit    int64
	Usage    int64
}

func (e *QuotaError) Error() string {
	return fmt.Sprintf("quota exceeded for tenant %s: resource=%s, usage=%d, limit=%d",
		e.TenantID, e.Resource, e.Usage, e.Limit)
}

// QuotaExceededError is an alias for QuotaError for backwards compatibility.
type QuotaExceededError = QuotaError

// IsQuotaError checks if an error is a quota error.
func IsQuotaError(err error) bool {
	_, ok := err.(*QuotaExceededError)
	return ok
}

// GetQuotaError returns the quota error details.
func GetQuotaError(err error) *QuotaExceededError {
	if qe, ok := err.(*QuotaExceededError); ok {
		return qe
	}
	return nil
}

// ValidateTenant validates a tenant's data.
func ValidateTenant(tenant *Tenant) error {
	if tenant.ID == "" {
		return fmt.Errorf("tenant ID is required")
	}
	if tenant.Name == "" {
		return fmt.Errorf("tenant name is required")
	}
	if tenant.Email == "" {
		return fmt.Errorf("tenant email is required")
	}
	if !isValidPlan(tenant.Plan) {
		return fmt.Errorf("invalid plan: %s", tenant.Plan)
	}
	return nil
}

// isValidPlan checks if a plan type is valid.
func isValidPlan(plan PlanType) bool {
	switch plan {
	case PlanFree, PlanBasic, PlanPro, PlanEnterprise:
		return true
	default:
		return false
	}
}

// GetLLMConfig returns LLM configuration for a tenant.
func (m *TenantManager) GetLLMConfig(ctx context.Context, tenantID string) (provider, model string, err error) {
	tenant, err := m.GetTenant(ctx, tenantID)
	if err != nil {
		return "", "", err
	}

	provider = tenant.LLMProvider
	model = tenant.LLMModel

	if provider == "" {
		provider = "hub_ai" // Default provider
	}
	if model == "" {
		model = "default" // Default model
	}

	return provider, model, nil
}

// ResetUsage resets usage for a tenant (admin only).
func (m *TenantManager) ResetUsage(ctx context.Context, tenantID string) error {
	tenant, err := m.GetTenant(ctx, tenantID)
	if err != nil {
		return err
	}

	tenant.Usage = Quota{}
	return m.UpdateTenant(ctx, tenant)
}
