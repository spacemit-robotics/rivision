/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    store.go
 * @Brief     :    Tenant store implementation (SQLite).
 * @History   :
 *    2026-10-10 Initial: Phase 2 Week 14 Multi-Tenant Support
 *------------------------------------------------------------------------------
 */

package tenant

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"log/slog"
	"sync"
	"time"

	_ "github.com/mattn/go-sqlite3"
)

// SQLiteTenantStore implements TenantStore using SQLite.
type SQLiteTenantStore struct {
	db     *sql.DB
	logger *slog.Logger
	mu     sync.RWMutex
}

// NewSQLiteTenantStore creates a new SQLite-backed tenant store.
func NewSQLiteTenantStore(dbPath string, logger *slog.Logger) (*SQLiteTenantStore, error) {
	if logger == nil {
		logger = slog.Default()
	}

	db, err := sql.Open("sqlite3", dbPath+"?_journal_mode=WAL&_busy_timeout=5000")
	if err != nil {
		return nil, fmt.Errorf("open db: %w", err)
	}

	store := &SQLiteTenantStore{
		db:     db,
		logger: logger,
	}

	if err := store.migrate(); err != nil {
		db.Close()
		return nil, fmt.Errorf("migrate: %w", err)
	}

	return store, nil
}

// migrate creates necessary tables.
func (s *SQLiteTenantStore) migrate() error {
	queries := []string{
		`CREATE TABLE IF NOT EXISTS tenants (
			id TEXT PRIMARY KEY,
			name TEXT NOT NULL,
			email TEXT UNIQUE NOT NULL,
			plan TEXT NOT NULL DEFAULT 'free',
			active INTEGER NOT NULL DEFAULT 1,
			llm_provider TEXT,
			llm_model TEXT,
			settings TEXT,
			quota TEXT,
			usage TEXT,
			created_at INTEGER NOT NULL,
			updated_at INTEGER NOT NULL,
			expires_at INTEGER
		)`,
		`CREATE INDEX IF NOT EXISTS idx_tenants_email ON tenants(email)`,
		`CREATE INDEX IF NOT EXISTS idx_tenants_plan ON tenants(plan)`,
	}

	for _, q := range queries {
		if _, err := s.db.Exec(q); err != nil {
			return fmt.Errorf("exec: %w", err)
		}
	}

	return nil
}

// Close closes the database connection.
func (s *SQLiteTenantStore) Close() error {
	return s.db.Close()
}

// GetTenant retrieves a tenant by ID.
func (s *SQLiteTenantStore) GetTenant(ctx context.Context, id string) (*Tenant, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	query := `SELECT id, name, email, plan, active, llm_provider, llm_model,
		settings, quota, usage, created_at, updated_at, expires_at
		FROM tenants WHERE id = ?`

	var tenant Tenant
	var settingsJSON, quotaJSON, usageJSON sql.NullString
	var llmProvider, llmModel sql.NullString
	var createdAt, updatedAt int64
	var expiresAt sql.NullInt64

	err := s.db.QueryRowContext(ctx, query, id).Scan(
		&tenant.ID,
		&tenant.Name,
		&tenant.Email,
		&tenant.Plan,
		&tenant.Active,
		&llmProvider,
		&llmModel,
		&settingsJSON,
		&quotaJSON,
		&usageJSON,
		&createdAt,
		&updatedAt,
		&expiresAt,
	)
	if err == sql.ErrNoRows {
		return nil, fmt.Errorf("tenant not found: %s", id)
	}
	if err != nil {
		return nil, fmt.Errorf("query: %w", err)
	}

	tenant.CreatedAt = time.Unix(createdAt, 0)
	tenant.UpdatedAt = time.Unix(updatedAt, 0)

	if llmProvider.Valid {
		tenant.LLMProvider = llmProvider.String
	}
	if llmModel.Valid {
		tenant.LLMModel = llmModel.String
	}
	if settingsJSON.Valid {
		json.Unmarshal([]byte(settingsJSON.String), &tenant.Settings)
	}
	if quotaJSON.Valid {
		json.Unmarshal([]byte(quotaJSON.String), &tenant.Quota)
	}
	if usageJSON.Valid {
		json.Unmarshal([]byte(usageJSON.String), &tenant.Usage)
	}
	if expiresAt.Valid {
		t := time.Unix(expiresAt.Int64, 0)
		tenant.ExpiresAt = &t
	}

	return &tenant, nil
}

// ListTenants lists all tenants.
func (s *SQLiteTenantStore) ListTenants(ctx context.Context) ([]*Tenant, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	query := `SELECT id, name, email, plan, active, llm_provider, llm_model,
		settings, quota, usage, created_at, updated_at, expires_at
		FROM tenants ORDER BY created_at DESC`

	rows, err := s.db.QueryContext(ctx, query)
	if err != nil {
		return nil, fmt.Errorf("query: %w", err)
	}
	defer rows.Close()

	var tenants []*Tenant
	for rows.Next() {
		var tenant Tenant
		var settingsJSON, quotaJSON, usageJSON sql.NullString
		var llmProvider, llmModel sql.NullString
		var createdAt, updatedAt int64
		var expiresAt sql.NullInt64

		err := rows.Scan(
			&tenant.ID,
			&tenant.Name,
			&tenant.Email,
			&tenant.Plan,
			&tenant.Active,
			&llmProvider,
			&llmModel,
			&settingsJSON,
			&quotaJSON,
			&usageJSON,
			&createdAt,
			&updatedAt,
			&expiresAt,
		)
		if err != nil {
			return nil, fmt.Errorf("scan: %w", err)
		}

		tenant.CreatedAt = time.Unix(createdAt, 0)
		tenant.UpdatedAt = time.Unix(updatedAt, 0)

		if llmProvider.Valid {
			tenant.LLMProvider = llmProvider.String
		}
		if llmModel.Valid {
			tenant.LLMModel = llmModel.String
		}
		if settingsJSON.Valid {
			json.Unmarshal([]byte(settingsJSON.String), &tenant.Settings)
		}
		if quotaJSON.Valid {
			json.Unmarshal([]byte(quotaJSON.String), &tenant.Quota)
		}
		if usageJSON.Valid {
			json.Unmarshal([]byte(usageJSON.String), &tenant.Usage)
		}
		if expiresAt.Valid {
			t := time.Unix(expiresAt.Int64, 0)
			tenant.ExpiresAt = &t
		}

		tenants = append(tenants, &tenant)
	}

	return tenants, nil
}

// CreateTenant creates a new tenant.
func (s *SQLiteTenantStore) CreateTenant(ctx context.Context, tenant *Tenant) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	settingsJSON, _ := json.Marshal(tenant.Settings)
	quotaJSON, _ := json.Marshal(tenant.Quota)
	usageJSON, _ := json.Marshal(tenant.Usage)

	var expiresAt *int64
	if tenant.ExpiresAt != nil {
		v := tenant.ExpiresAt.Unix()
		expiresAt = &v
	}

	query := `INSERT INTO tenants (id, name, email, plan, active, llm_provider,
		llm_model, settings, quota, usage, created_at, updated_at, expires_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`

	_, err := s.db.ExecContext(ctx, query,
		tenant.ID,
		tenant.Name,
		tenant.Email,
		tenant.Plan,
		tenant.Active,
		tenant.LLMProvider,
		tenant.LLMModel,
		string(settingsJSON),
		string(quotaJSON),
		string(usageJSON),
		tenant.CreatedAt.Unix(),
		tenant.UpdatedAt.Unix(),
		expiresAt,
	)
	if err != nil {
		return fmt.Errorf("insert: %w", err)
	}

	s.logger.Info("tenant created", "id", tenant.ID, "plan", tenant.Plan)
	return nil
}

// UpdateTenant updates an existing tenant.
func (s *SQLiteTenantStore) UpdateTenant(ctx context.Context, tenant *Tenant) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	tenant.UpdatedAt = time.Now()

	settingsJSON, _ := json.Marshal(tenant.Settings)
	quotaJSON, _ := json.Marshal(tenant.Quota)
	usageJSON, _ := json.Marshal(tenant.Usage)

	var expiresAt *int64
	if tenant.ExpiresAt != nil {
		v := tenant.ExpiresAt.Unix()
		expiresAt = &v
	}

	query := `UPDATE tenants SET name = ?, email = ?, plan = ?, active = ?,
		llm_provider = ?, llm_model = ?, settings = ?, quota = ?, usage = ?,
		updated_at = ?, expires_at = ? WHERE id = ?`

	result, err := s.db.ExecContext(ctx, query,
		tenant.Name,
		tenant.Email,
		tenant.Plan,
		tenant.Active,
		tenant.LLMProvider,
		tenant.LLMModel,
		string(settingsJSON),
		string(quotaJSON),
		string(usageJSON),
		tenant.UpdatedAt.Unix(),
		expiresAt,
		tenant.ID,
	)
	if err != nil {
		return fmt.Errorf("update: %w", err)
	}

	rows, _ := result.RowsAffected()
	if rows == 0 {
		return fmt.Errorf("tenant not found: %s", tenant.ID)
	}

	s.logger.Info("tenant updated", "id", tenant.ID)
	return nil
}

// DeleteTenant deletes a tenant.
func (s *SQLiteTenantStore) DeleteTenant(ctx context.Context, id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	query := `DELETE FROM tenants WHERE id = ?`
	result, err := s.db.ExecContext(ctx, query, id)
	if err != nil {
		return fmt.Errorf("delete: %w", err)
	}

	rows, _ := result.RowsAffected()
	if rows == 0 {
		return fmt.Errorf("tenant not found: %s", id)
	}

	s.logger.Info("tenant deleted", "id", id)
	return nil
}

// GetTenantByEmail retrieves a tenant by email.
func (s *SQLiteTenantStore) GetTenantByEmail(ctx context.Context, email string) (*Tenant, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	query := `SELECT id, name, email, plan, active, llm_provider, llm_model,
		settings, quota, usage, created_at, updated_at, expires_at
		FROM tenants WHERE email = ?`

	var tenant Tenant
	var settingsJSON, quotaJSON, usageJSON sql.NullString
	var llmProvider, llmModel sql.NullString
	var createdAt, updatedAt int64
	var expiresAt sql.NullInt64

	err := s.db.QueryRowContext(ctx, query, email).Scan(
		&tenant.ID,
		&tenant.Name,
		&tenant.Email,
		&tenant.Plan,
		&tenant.Active,
		&llmProvider,
		&llmModel,
		&settingsJSON,
		&quotaJSON,
		&usageJSON,
		&createdAt,
		&updatedAt,
		&expiresAt,
	)
	if err == sql.ErrNoRows {
		return nil, fmt.Errorf("tenant not found: %s", email)
	}
	if err != nil {
		return nil, fmt.Errorf("query: %w", err)
	}

	tenant.CreatedAt = time.Unix(createdAt, 0)
	tenant.UpdatedAt = time.Unix(updatedAt, 0)

	if llmProvider.Valid {
		tenant.LLMProvider = llmProvider.String
	}
	if llmModel.Valid {
		tenant.LLMModel = llmModel.String
	}
	if settingsJSON.Valid {
		json.Unmarshal([]byte(settingsJSON.String), &tenant.Settings)
	}
	if quotaJSON.Valid {
		json.Unmarshal([]byte(quotaJSON.String), &tenant.Quota)
	}
	if usageJSON.Valid {
		json.Unmarshal([]byte(usageJSON.String), &tenant.Usage)
	}
	if expiresAt.Valid {
		t := time.Unix(expiresAt.Int64, 0)
		tenant.ExpiresAt = &t
	}

	return &tenant, nil
}

// IncrementUsage increments usage for a resource.
func (s *SQLiteTenantStore) IncrementUsage(ctx context.Context, tenantID, resource string, value int64) error {
	tenant, err := s.GetTenant(ctx, tenantID)
	if err != nil {
		return err
	}

	tenant.IncrementUsage(resource, value)
	return s.UpdateTenant(ctx, tenant)
}

// GetUsage returns current usage for a tenant.
func (s *SQLiteTenantStore) GetUsage(ctx context.Context, tenantID string) (Quota, error) {
	tenant, err := s.GetTenant(ctx, tenantID)
	if err != nil {
		return Quota{}, err
	}
	return tenant.Usage, nil
}
