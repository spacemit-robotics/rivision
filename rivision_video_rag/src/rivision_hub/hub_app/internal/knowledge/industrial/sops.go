/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    sops.go
 * @Brief     :    SOP (Standard Operating Procedure) knowledge management.
 *                  Supports CRUD operations, search by category/name/equipment.
 * @History   :
 *    2026-10-10 Initial: Week 11-12 ToB Industrial scenario (spec.md §17.2)
 *------------------------------------------------------------------------------
 */

package industrial

import (
	"context"
	"database/sql"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/google/uuid"
)

// =============================================================================
// Data Models
// =============================================================================

// SOPStep represents a single step in a Standard Operating Procedure.
type SOPStep struct {
	Order           int    `json:"order"`
	Description     string `json:"description"`
	DurationMinutes int    `json:"duration_minutes"`
	ExpectedResult  string `json:"expected_result"`
	Warning         string `json:"warning,omitempty"`
}

// SOP represents a Standard Operating Procedure.
type SOP struct {
	ID            string     `json:"id"`
	Name          string     `json:"name"`
	Category      string     `json:"category"`
	Steps         []SOPStep  `json:"steps"`
	DurationMins  int        `json:"duration_minutes"`
	Equipment     []string   `json:"equipment"`
	SafetyNotes   string     `json:"safety_notes,omitempty"`
	Version       string     `json:"version"`
	CreatedAt     int64      `json:"created_at"`
	UpdatedAt     int64      `json:"updated_at"`
}

// SOPStore interface for SOP persistence.
type SOPStore interface {
	// CRUD operations
	Create(ctx context.Context, sop *SOP) error
	Get(ctx context.Context, id string) (*SOP, error)
	Update(ctx context.Context, sop *SOP) error
	Delete(ctx context.Context, id string) error

	// Query operations
	List(ctx context.Context, limit, offset int) ([]*SOP, int, error)
	Search(ctx context.Context, query string, limit, offset int) ([]*SOP, int, error)
	GetByCategory(ctx context.Context, category string, limit, offset int) ([]*SOP, int, error)
	GetByEquipment(ctx context.Context, equipment string, limit, offset int) ([]*SOP, int, error)
}

// SQLiteSOPStore implements SOPStore with SQLite.
type SQLiteSOPStore struct {
	db     *sql.DB
	logger *slog.Logger
}

// NewSQLiteSOPStore creates a new SQLite SOP store.
func NewSQLiteSOPStore(db *sql.DB) *SQLiteSOPStore {
	return &SQLiteSOPStore{
		db:     db,
		logger: slog.Default(),
	}
}

// EnsureSchema creates the SOP tables if they don't exist.
func (s *SQLiteSOPStore) EnsureSchema(ctx context.Context) error {
	// Enable foreign keys support for this connection
	if _, err := s.db.Exec("PRAGMA foreign_keys = ON"); err != nil {
		return fmt.Errorf("enable foreign keys: %w", err)
	}

	// Create tables without foreign key constraints for compatibility
	statements := []string{
		`CREATE TABLE IF NOT EXISTS sops (
			id TEXT PRIMARY KEY,
			name TEXT NOT NULL,
			category TEXT NOT NULL,
			duration_minutes INTEGER DEFAULT 0,
			equipment TEXT NOT NULL,
			safety_notes TEXT,
			version TEXT DEFAULT '1.0',
			created_at INTEGER NOT NULL,
			updated_at INTEGER NOT NULL
		)`,
		`CREATE TABLE IF NOT EXISTS sop_steps (
			id TEXT PRIMARY KEY,
			sop_id TEXT NOT NULL,
			sop_order INTEGER NOT NULL,
			description TEXT NOT NULL,
			duration_minutes INTEGER DEFAULT 0,
			expected_result TEXT,
			warning TEXT
		)`,
		`CREATE INDEX IF NOT EXISTS idx_sops_category ON sops(category)`,
		`CREATE INDEX IF NOT EXISTS idx_sops_name ON sops(name)`,
		`CREATE INDEX IF NOT EXISTS idx_sop_steps_sop_id ON sop_steps(sop_id)`,
	}
	for _, stmt := range statements {
		if _, err := s.db.ExecContext(ctx, stmt); err != nil {
			return fmt.Errorf("create schema: %w", err)
		}
	}
	return nil
}

// Create inserts a new SOP.
func (s *SQLiteSOPStore) Create(ctx context.Context, sop *SOP) error {
	if sop.ID == "" {
		sop.ID = uuid.New().String()
	}
	now := time.Now().Unix()
	sop.CreatedAt = now
	sop.UpdatedAt = now

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin transaction: %w", err)
	}
	defer tx.Rollback()

	// Insert SOP
	equipment := strings.Join(sop.Equipment, ",")
	_, err = tx.ExecContext(ctx, `
		INSERT INTO sops (id, name, category, duration_minutes, equipment, safety_notes, version, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		sop.ID, sop.Name, sop.Category, sop.DurationMins, equipment, sop.SafetyNotes, sop.Version, sop.CreatedAt, sop.UpdatedAt)
	if err != nil {
		return fmt.Errorf("insert sop: %w", err)
	}

	// Insert steps
	for _, step := range sop.Steps {
		stepID := uuid.New().String()
		_, err = tx.ExecContext(ctx, `
			INSERT INTO sop_steps (id, sop_id, sop_order, description, duration_minutes, expected_result, warning)
			VALUES (?, ?, ?, ?, ?, ?, ?)`,
			stepID, sop.ID, step.Order, step.Description, step.DurationMinutes, step.ExpectedResult, step.Warning)
		if err != nil {
			return fmt.Errorf("insert sop step: %w", err)
		}
	}

	return tx.Commit()
}

// Get retrieves an SOP by ID.
func (s *SQLiteSOPStore) Get(ctx context.Context, id string) (*SOP, error) {
	row := s.db.QueryRowContext(ctx, `
		SELECT id, name, category, duration_minutes, equipment, safety_notes, version, created_at, updated_at
		FROM sops WHERE id = ?`, id)

	var sop SOP
	var equipment, safetyNotes string
	err := row.Scan(&sop.ID, &sop.Name, &sop.Category, &sop.DurationMins, &equipment, &safetyNotes, &sop.Version, &sop.CreatedAt, &sop.UpdatedAt)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("scan sop: %w", err)
	}

	sop.Equipment = splitString(equipment)
	sop.SafetyNotes = safetyNotes

	// Get steps
	rows, err := s.db.QueryContext(ctx, `
		SELECT sop_order, description, duration_minutes, expected_result, warning
		FROM sop_steps WHERE sop_id = ? ORDER BY sop_order`, id)
	if err != nil {
		return nil, fmt.Errorf("query steps: %w", err)
	}
	defer rows.Close()

	for rows.Next() {
		var step SOPStep
		var warning sql.NullString
		if err := rows.Scan(&step.Order, &step.Description, &step.DurationMinutes, &step.ExpectedResult, &warning); err != nil {
			return nil, fmt.Errorf("scan step: %w", err)
		}
		if warning.Valid {
			step.Warning = warning.String
		}
		sop.Steps = append(sop.Steps, step)
	}

	return &sop, nil
}

// Update modifies an existing SOP.
func (s *SQLiteSOPStore) Update(ctx context.Context, sop *SOP) error {
	sop.UpdatedAt = time.Now().Unix()

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin transaction: %w", err)
	}
	defer tx.Rollback()

	// Update SOP
	equipment := strings.Join(sop.Equipment, ",")
	_, err = tx.ExecContext(ctx, `
		UPDATE sops SET name = ?, category = ?, duration_minutes = ?, equipment = ?, safety_notes = ?, version = ?, updated_at = ?
		WHERE id = ?`,
		sop.Name, sop.Category, sop.DurationMins, equipment, sop.SafetyNotes, sop.Version, sop.UpdatedAt, sop.ID)
	if err != nil {
		return fmt.Errorf("update sop: %w", err)
	}

	// Delete old steps
	_, err = tx.ExecContext(ctx, "DELETE FROM sop_steps WHERE sop_id = ?", sop.ID)
	if err != nil {
		return fmt.Errorf("delete steps: %w", err)
	}

	// Insert new steps
	for _, step := range sop.Steps {
		stepID := uuid.New().String()
		_, err = tx.ExecContext(ctx, `
			INSERT INTO sop_steps (id, sop_id, sop_order, description, duration_minutes, expected_result, warning)
			VALUES (?, ?, ?, ?, ?, ?, ?)`,
			stepID, sop.ID, step.Order, step.Description, step.DurationMinutes, step.ExpectedResult, step.Warning)
		if err != nil {
			return fmt.Errorf("insert step: %w", err)
		}
	}

	return tx.Commit()
}

// Delete removes an SOP.
func (s *SQLiteSOPStore) Delete(ctx context.Context, id string) error {
	_, err := s.db.ExecContext(ctx, "DELETE FROM sops WHERE id = ?", id)
	return err
}

// List returns all SOPs with pagination.
func (s *SQLiteSOPStore) List(ctx context.Context, limit, offset int) ([]*SOP, int, error) {
	if limit <= 0 {
		limit = 20
	}

	// Get total count
	var total int
	err := s.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM sops").Scan(&total)
	if err != nil {
		return nil, 0, fmt.Errorf("count sops: %w", err)
	}

	// Get SOPs
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, name, category, duration_minutes, equipment, safety_notes, version, created_at, updated_at
		FROM sops ORDER BY name LIMIT ? OFFSET ?`, limit, offset)
	if err != nil {
		return nil, 0, fmt.Errorf("query sops: %w", err)
	}
	defer rows.Close()

	return s.scanSOPs(ctx, rows)
}

// Search searches SOPs by name or category.
func (s *SQLiteSOPStore) Search(ctx context.Context, query string, limit, offset int) ([]*SOP, int, error) {
	if limit <= 0 {
		limit = 20
	}
	searchPattern := "%" + strings.ToLower(query) + "%"

	// Get total count
	var total int
	err := s.db.QueryRowContext(ctx, `
		SELECT COUNT(*) FROM sops 
		WHERE LOWER(name) LIKE ? OR LOWER(category) LIKE ?`,
		searchPattern, searchPattern).Scan(&total)
	if err != nil {
		return nil, 0, fmt.Errorf("count sops: %w", err)
	}

	// Search SOPs
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, name, category, duration_minutes, equipment, safety_notes, version, created_at, updated_at
		FROM sops 
		WHERE LOWER(name) LIKE ? OR LOWER(category) LIKE ?
		ORDER BY name LIMIT ? OFFSET ?`,
		searchPattern, searchPattern, limit, offset)
	if err != nil {
		return nil, 0, fmt.Errorf("search sops: %w", err)
	}
	defer rows.Close()

	return s.scanSOPs(ctx, rows)
}

// GetByCategory returns SOPs in a specific category.
func (s *SQLiteSOPStore) GetByCategory(ctx context.Context, category string, limit, offset int) ([]*SOP, int, error) {
	if limit <= 0 {
		limit = 20
	}

	// Get total count
	var total int
	err := s.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM sops WHERE category = ?", category).Scan(&total)
	if err != nil {
		return nil, 0, fmt.Errorf("count sops: %w", err)
	}

	// Get SOPs
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, name, category, duration_minutes, equipment, safety_notes, version, created_at, updated_at
		FROM sops WHERE category = ? ORDER BY name LIMIT ? OFFSET ?`,
		category, limit, offset)
	if err != nil {
		return nil, 0, fmt.Errorf("query sops: %w", err)
	}
	defer rows.Close()

	return s.scanSOPs(ctx, rows)
}

// GetByEquipment returns SOPs that use specific equipment.
func (s *SQLiteSOPStore) GetByEquipment(ctx context.Context, equipment string, limit, offset int) ([]*SOP, int, error) {
	if limit <= 0 {
		limit = 20
	}
	pattern := "%" + equipment + "%"

	// Get total count
	var total int
	err := s.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM sops WHERE equipment LIKE ?", pattern).Scan(&total)
	if err != nil {
		return nil, 0, fmt.Errorf("count sops: %w", err)
	}

	// Get SOPs
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, name, category, duration_minutes, equipment, safety_notes, version, created_at, updated_at
		FROM sops WHERE equipment LIKE ? ORDER BY name LIMIT ? OFFSET ?`,
		pattern, limit, offset)
	if err != nil {
		return nil, 0, fmt.Errorf("query sops: %w", err)
	}
	defer rows.Close()

	return s.scanSOPs(ctx, rows)
}

// scanSOPs scans multiple SOP rows and loads their steps.
func (s *SQLiteSOPStore) scanSOPs(ctx context.Context, rows *sql.Rows) ([]*SOP, int, error) {
	var sops []*SOP
	for rows.Next() {
		var sop SOP
		var equipment, safetyNotes string
		if err := rows.Scan(&sop.ID, &sop.Name, &sop.Category, &sop.DurationMins, &equipment, &safetyNotes, &sop.Version, &sop.CreatedAt, &sop.UpdatedAt); err != nil {
			return nil, 0, fmt.Errorf("scan sop: %w", err)
		}
		sop.Equipment = splitString(equipment)
		sop.SafetyNotes = safetyNotes

		// Get steps for this SOP
		stepRows, err := s.db.QueryContext(ctx, `
			SELECT sop_order, description, duration_minutes, expected_result, warning
			FROM sop_steps WHERE sop_id = ? ORDER BY sop_order`, sop.ID)
		if err != nil {
			return nil, 0, fmt.Errorf("query steps: %w", err)
		}
		for stepRows.Next() {
			var step SOPStep
			var warning sql.NullString
			if err := stepRows.Scan(&step.Order, &step.Description, &step.DurationMinutes, &step.ExpectedResult, &warning); err != nil {
				stepRows.Close()
				return nil, 0, fmt.Errorf("scan step: %w", err)
			}
			if warning.Valid {
				step.Warning = warning.String
			}
			sop.Steps = append(sop.Steps, step)
		}
		stepRows.Close()

		sops = append(sops, &sop)
	}

	return sops, len(sops), nil
}

// splitString splits a comma-separated string.
func splitString(s string) []string {
	if s == "" {
		return nil
	}
	parts := strings.Split(s, ",")
	result := make([]string, 0, len(parts))
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if p != "" {
			result = append(result, p)
		}
	}
	return result
}
