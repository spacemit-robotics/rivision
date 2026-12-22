/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    workstations.go
 * @Brief     :    Workstation knowledge management for industrial environments.
 *                  Tracks status, capacity, equipment, and efficiency metrics.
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

// WorkstationStatus represents the current status of a workstation.
type WorkstationStatus string

const (
	StatusIdle        WorkstationStatus = "idle"
	StatusBusy       WorkstationStatus = "busy"
	StatusMaintenance WorkstationStatus = "maintenance"
	StatusOffline    WorkstationStatus = "offline"
)

// Workstation represents a manufacturing workstation.
type Workstation struct {
	ID             string             `json:"id"`
	Name           string             `json:"name"`
	Location       string             `json:"location"`
	Equipment      []string           `json:"equipment"`
	Capacity       int                `json:"capacity"`
	Status         WorkstationStatus  `json:"status"`
	SOPIDs         []string          `json:"sop_ids"`
	Throughput     float64           `json:"throughput"`      // units per hour
	UtilizationRate float64           `json:"utilization_rate"` // 0-100%
	CreatedAt      int64             `json:"created_at"`
	UpdatedAt      int64             `json:"updated_at"`
}

// WorkstationStore interface for workstation persistence.
type WorkstationStore interface {
	// CRUD operations
	Create(ctx context.Context, ws *Workstation) error
	Get(ctx context.Context, id string) (*Workstation, error)
	Update(ctx context.Context, ws *Workstation) error
	Delete(ctx context.Context, id string) error

	// Query operations
	List(ctx context.Context, limit, offset int) ([]*Workstation, int, error)
	ListByStatus(ctx context.Context, status WorkstationStatus, limit, offset int) ([]*Workstation, int, error)
	GetByLocation(ctx context.Context, location string, limit, offset int) ([]*Workstation, int, error)

	// Efficiency metrics
	UpdateEfficiencyMetrics(ctx context.Context, id string, throughput float64, utilizationRate float64) error
	GetEfficiencyMetrics(ctx context.Context, id string) (throughput float64, utilizationRate float64, err error)
}

// SQLiteWorkstationStore implements WorkstationStore with SQLite.
type SQLiteWorkstationStore struct {
	db     *sql.DB
	logger *slog.Logger
}

// NewSQLiteWorkstationStore creates a new SQLite workstation store.
func NewSQLiteWorkstationStore(db *sql.DB) *SQLiteWorkstationStore {
	return &SQLiteWorkstationStore{
		db:     db,
		logger: slog.Default(),
	}
}

// EnsureSchema creates the workstation tables if they don't exist.
func (s *SQLiteWorkstationStore) EnsureSchema(ctx context.Context) error {
	schema := `
	CREATE TABLE IF NOT EXISTS workstations (
		id TEXT PRIMARY KEY,
		name TEXT NOT NULL,
		location TEXT NOT NULL,
		equipment TEXT NOT NULL,
		capacity INTEGER DEFAULT 1,
		status TEXT DEFAULT 'idle',
		sop_ids TEXT,
		throughput REAL DEFAULT 0,
		utilization_rate REAL DEFAULT 0,
		created_at INTEGER NOT NULL,
		updated_at INTEGER NOT NULL
	);

	CREATE INDEX IF NOT EXISTS idx_workstations_status ON workstations(status);
	CREATE INDEX IF NOT EXISTS idx_workstations_location ON workstations(location);
	`
	_, err := s.db.ExecContext(ctx, schema)
	return err
}

// Create inserts a new workstation.
func (s *SQLiteWorkstationStore) Create(ctx context.Context, ws *Workstation) error {
	if ws.ID == "" {
		ws.ID = uuid.New().String()
	}
	now := time.Now().Unix()
	ws.CreatedAt = now
	ws.UpdatedAt = now

	equipment := strings.Join(ws.Equipment, ",")
	sopIDs := strings.Join(ws.SOPIDs, ",")

	_, err := s.db.ExecContext(ctx, `
		INSERT INTO workstations (id, name, location, equipment, capacity, status, sop_ids, throughput, utilization_rate, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		ws.ID, ws.Name, ws.Location, equipment, ws.Capacity, string(ws.Status), sopIDs,
		ws.Throughput, ws.UtilizationRate, ws.CreatedAt, ws.UpdatedAt)
	if err != nil {
		return fmt.Errorf("insert workstation: %w", err)
	}

	return nil
}

// Get retrieves a workstation by ID.
func (s *SQLiteWorkstationStore) Get(ctx context.Context, id string) (*Workstation, error) {
	row := s.db.QueryRowContext(ctx, `
		SELECT id, name, location, equipment, capacity, status, sop_ids, throughput, utilization_rate, created_at, updated_at
		FROM workstations WHERE id = ?`, id)

	var ws Workstation
	var equipment, sopIDs string
	err := row.Scan(&ws.ID, &ws.Name, &ws.Location, &equipment, &ws.Capacity, &ws.Status, &sopIDs,
		&ws.Throughput, &ws.UtilizationRate, &ws.CreatedAt, &ws.UpdatedAt)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("scan workstation: %w", err)
	}

	ws.Equipment = splitString(equipment)
	ws.SOPIDs = splitString(sopIDs)

	return &ws, nil
}

// Update modifies an existing workstation.
func (s *SQLiteWorkstationStore) Update(ctx context.Context, ws *Workstation) error {
	ws.UpdatedAt = time.Now().Unix()

	equipment := strings.Join(ws.Equipment, ",")
	sopIDs := strings.Join(ws.SOPIDs, ",")

	_, err := s.db.ExecContext(ctx, `
		UPDATE workstations SET name = ?, location = ?, equipment = ?, capacity = ?, status = ?, sop_ids = ?,
		throughput = ?, utilization_rate = ?, updated_at = ?
		WHERE id = ?`,
		ws.Name, ws.Location, equipment, ws.Capacity, string(ws.Status), sopIDs,
		ws.Throughput, ws.UtilizationRate, ws.UpdatedAt, ws.ID)
	if err != nil {
		return fmt.Errorf("update workstation: %w", err)
	}

	return nil
}

// Delete removes a workstation.
func (s *SQLiteWorkstationStore) Delete(ctx context.Context, id string) error {
	_, err := s.db.ExecContext(ctx, "DELETE FROM workstations WHERE id = ?", id)
	return err
}

// List returns all workstations with pagination.
func (s *SQLiteWorkstationStore) List(ctx context.Context, limit, offset int) ([]*Workstation, int, error) {
	if limit <= 0 {
		limit = 20
	}

	// Get total count
	var total int
	err := s.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM workstations").Scan(&total)
	if err != nil {
		return nil, 0, fmt.Errorf("count workstations: %w", err)
	}

	// Get workstations
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, name, location, equipment, capacity, status, sop_ids, throughput, utilization_rate, created_at, updated_at
		FROM workstations ORDER BY name LIMIT ? OFFSET ?`, limit, offset)
	if err != nil {
		return nil, 0, fmt.Errorf("query workstations: %w", err)
	}
	defer rows.Close()

	return s.scanWorkstations(rows)
}

// ListByStatus returns workstations with a specific status.
func (s *SQLiteWorkstationStore) ListByStatus(ctx context.Context, status WorkstationStatus, limit, offset int) ([]*Workstation, int, error) {
	if limit <= 0 {
		limit = 20
	}

	// Get total count
	var total int
	err := s.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM workstations WHERE status = ?", string(status)).Scan(&total)
	if err != nil {
		return nil, 0, fmt.Errorf("count workstations: %w", err)
	}

	// Get workstations
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, name, location, equipment, capacity, status, sop_ids, throughput, utilization_rate, created_at, updated_at
		FROM workstations WHERE status = ? ORDER BY name LIMIT ? OFFSET ?`,
		string(status), limit, offset)
	if err != nil {
		return nil, 0, fmt.Errorf("query workstations: %w", err)
	}
	defer rows.Close()

	return s.scanWorkstations(rows)
}

// GetByLocation returns workstations in a specific location.
func (s *SQLiteWorkstationStore) GetByLocation(ctx context.Context, location string, limit, offset int) ([]*Workstation, int, error) {
	if limit <= 0 {
		limit = 20
	}

	// Get total count
	var total int
	err := s.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM workstations WHERE location = ?", location).Scan(&total)
	if err != nil {
		return nil, 0, fmt.Errorf("count workstations: %w", err)
	}

	// Get workstations
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, name, location, equipment, capacity, status, sop_ids, throughput, utilization_rate, created_at, updated_at
		FROM workstations WHERE location = ? ORDER BY name LIMIT ? OFFSET ?`,
		location, limit, offset)
	if err != nil {
		return nil, 0, fmt.Errorf("query workstations: %w", err)
	}
	defer rows.Close()

	return s.scanWorkstations(rows)
}

// UpdateEfficiencyMetrics updates throughput and utilization rate.
func (s *SQLiteWorkstationStore) UpdateEfficiencyMetrics(ctx context.Context, id string, throughput float64, utilizationRate float64) error {
	_, err := s.db.ExecContext(ctx, `
		UPDATE workstations SET throughput = ?, utilization_rate = ?, updated_at = ?
		WHERE id = ?`,
		throughput, utilizationRate, time.Now().Unix(), id)
	return err
}

// GetEfficiencyMetrics retrieves efficiency metrics for a workstation.
func (s *SQLiteWorkstationStore) GetEfficiencyMetrics(ctx context.Context, id string) (float64, float64, error) {
	var throughput, utilizationRate float64
	err := s.db.QueryRowContext(ctx, `
		SELECT throughput, utilization_rate FROM workstations WHERE id = ?`, id).
		Scan(&throughput, &utilizationRate)
	if err == sql.ErrNoRows {
		return 0, 0, nil
	}
	if err != nil {
		return 0, 0, fmt.Errorf("get efficiency metrics: %w", err)
	}
	return throughput, utilizationRate, nil
}

// scanWorkstations scans multiple workstation rows.
func (s *SQLiteWorkstationStore) scanWorkstations(rows *sql.Rows) ([]*Workstation, int, error) {
	var workstations []*Workstation
	for rows.Next() {
		var ws Workstation
		var equipment, sopIDs string
		if err := rows.Scan(&ws.ID, &ws.Name, &ws.Location, &equipment, &ws.Capacity, &ws.Status, &sopIDs,
			&ws.Throughput, &ws.UtilizationRate, &ws.CreatedAt, &ws.UpdatedAt); err != nil {
			return nil, 0, fmt.Errorf("scan workstation: %w", err)
		}
		ws.Equipment = splitString(equipment)
		ws.SOPIDs = splitString(sopIDs)
		workstations = append(workstations, &ws)
	}
	return workstations, len(workstations), nil
}
