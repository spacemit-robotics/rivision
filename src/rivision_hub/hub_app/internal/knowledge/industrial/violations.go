/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    violations.go
 * @Brief     :    SOP Violation record management for industrial environments.
 *                  Tracks violations, severity classification, and patterns.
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
	"time"

	"github.com/google/uuid"
)

// =============================================================================
// Data Models
// =============================================================================

// ViolationSeverity represents the severity level of a violation.
type ViolationSeverity string

const (
	ViolationCritical ViolationSeverity = "critical"
	ViolationMajor   ViolationSeverity = "major"
	ViolationMinor   ViolationSeverity = "minor"
)

// ViolationRecord represents a recorded SOP violation.
type ViolationRecord struct {
	ID           string            `json:"id"`
	WorkstationID string           `json:"workstation_id"`
	SOPID        string            `json:"sop_id"`
	StepOrder    int               `json:"step_order"`
	Description  string            `json:"description"`
	Severity     ViolationSeverity `json:"severity"`
	Timestamp    int64             `json:"timestamp"`
	VideoURL     string            `json:"video_url,omitempty"`
	Handler      string            `json:"handler,omitempty"`
	Resolved     bool              `json:"resolved"`
	ResolvedAt   int64             `json:"resolved_at,omitempty"`
	ResolvedNote string            `json:"resolved_note,omitempty"`
}

// ViolationStore interface for violation record persistence.
type ViolationStore interface {
	// CRUD operations
	Create(ctx context.Context, v *ViolationRecord) error
	Get(ctx context.Context, id string) (*ViolationRecord, error)
	Update(ctx context.Context, v *ViolationRecord) error
	Delete(ctx context.Context, id string) error

	// Query operations
	List(ctx context.Context, limit, offset int) ([]*ViolationRecord, int, error)
	ListByWorkstation(ctx context.Context, workstationID string, limit, offset int) ([]*ViolationRecord, int, error)
	ListBySOP(ctx context.Context, sopID string, limit, offset int) ([]*ViolationRecord, int, error)
	ListBySeverity(ctx context.Context, severity ViolationSeverity, limit, offset int) ([]*ViolationRecord, int, error)
	ListUnresolved(ctx context.Context, limit, offset int) ([]*ViolationRecord, int, error)

	// Analysis
	GetByTimeRange(ctx context.Context, start, end int64, limit, offset int) ([]*ViolationRecord, int, error)
	CountBySeverity(ctx context.Context, start, end int64) (map[ViolationSeverity]int, error)
	CountByWorkstation(ctx context.Context, start, end int64) (map[string]int, error)
}

// SQLiteViolationStore implements ViolationStore with SQLite.
type SQLiteViolationStore struct {
	db     *sql.DB
	logger *slog.Logger
}

// NewSQLiteViolationStore creates a new SQLite violation store.
func NewSQLiteViolationStore(db *sql.DB) *SQLiteViolationStore {
	return &SQLiteViolationStore{
		db:     db,
		logger: slog.Default(),
	}
}

// EnsureSchema creates the violation tables if they don't exist.
func (s *SQLiteViolationStore) EnsureSchema(ctx context.Context) error {
	schema := `
	CREATE TABLE IF NOT EXISTS violations (
		id TEXT PRIMARY KEY,
		workstation_id TEXT NOT NULL,
		sop_id TEXT NOT NULL,
		step_order INTEGER DEFAULT 0,
		description TEXT NOT NULL,
		severity TEXT NOT NULL,
		timestamp INTEGER NOT NULL,
		video_url TEXT,
		handler TEXT,
		resolved INTEGER DEFAULT 0,
		resolved_at INTEGER,
		resolved_note TEXT
	);

	CREATE INDEX IF NOT EXISTS idx_violations_workstation ON violations(workstation_id);
	CREATE INDEX IF NOT EXISTS idx_violations_sop ON violations(sop_id);
	CREATE INDEX IF NOT EXISTS idx_violations_severity ON violations(severity);
	CREATE INDEX IF NOT EXISTS idx_violations_timestamp ON violations(timestamp);
	CREATE INDEX IF NOT EXISTS idx_violations_resolved ON violations(resolved);
	`
	_, err := s.db.ExecContext(ctx, schema)
	return err
}

// Create inserts a new violation record.
func (s *SQLiteViolationStore) Create(ctx context.Context, v *ViolationRecord) error {
	if v.ID == "" {
		v.ID = uuid.New().String()
	}
	if v.Timestamp == 0 {
		v.Timestamp = time.Now().Unix()
	}

	_, err := s.db.ExecContext(ctx, `
		INSERT INTO violations (id, workstation_id, sop_id, step_order, description, severity, timestamp, video_url, handler, resolved, resolved_at, resolved_note)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		v.ID, v.WorkstationID, v.SOPID, v.StepOrder, v.Description, string(v.Severity),
		v.Timestamp, v.VideoURL, v.Handler, v.Resolved, v.ResolvedAt, v.ResolvedNote)
	if err != nil {
		return fmt.Errorf("insert violation: %w", err)
	}

	return nil
}

// Get retrieves a violation by ID.
func (s *SQLiteViolationStore) Get(ctx context.Context, id string) (*ViolationRecord, error) {
	row := s.db.QueryRowContext(ctx, `
		SELECT id, workstation_id, sop_id, step_order, description, severity, timestamp, video_url, handler, resolved, resolved_at, resolved_note
		FROM violations WHERE id = ?`, id)

	var v ViolationRecord
	var videoURL, handler, resolvedNote sql.NullString
	var resolvedAt sql.NullInt64
	err := row.Scan(&v.ID, &v.WorkstationID, &v.SOPID, &v.StepOrder, &v.Description, &v.Severity,
		&v.Timestamp, &videoURL, &handler, &v.Resolved, &resolvedAt, &resolvedNote)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("scan violation: %w", err)
	}

	if videoURL.Valid {
		v.VideoURL = videoURL.String
	}
	if handler.Valid {
		v.Handler = handler.String
	}
	if resolvedAt.Valid {
		v.ResolvedAt = resolvedAt.Int64
	}
	if resolvedNote.Valid {
		v.ResolvedNote = resolvedNote.String
	}

	return &v, nil
}

// Update modifies an existing violation record.
func (s *SQLiteViolationStore) Update(ctx context.Context, v *ViolationRecord) error {
	_, err := s.db.ExecContext(ctx, `
		UPDATE violations SET workstation_id = ?, sop_id = ?, step_order = ?, description = ?, 
		severity = ?, video_url = ?, handler = ?, resolved = ?, resolved_at = ?, resolved_note = ?
		WHERE id = ?`,
		v.WorkstationID, v.SOPID, v.StepOrder, v.Description, string(v.Severity),
		v.VideoURL, v.Handler, v.Resolved, v.ResolvedAt, v.ResolvedNote, v.ID)
	if err != nil {
		return fmt.Errorf("update violation: %w", err)
	}

	return nil
}

// Delete removes a violation record.
func (s *SQLiteViolationStore) Delete(ctx context.Context, id string) error {
	_, err := s.db.ExecContext(ctx, "DELETE FROM violations WHERE id = ?", id)
	return err
}

// List returns all violations with pagination.
func (s *SQLiteViolationStore) List(ctx context.Context, limit, offset int) ([]*ViolationRecord, int, error) {
	return s.listWithFilter(ctx, "", nil, limit, offset)
}

// ListByWorkstation returns violations for a specific workstation.
func (s *SQLiteViolationStore) ListByWorkstation(ctx context.Context, workstationID string, limit, offset int) ([]*ViolationRecord, int, error) {
	return s.listWithFilter(ctx, "workstation_id = ?", []any{workstationID}, limit, offset)
}

// ListBySOP returns violations for a specific SOP.
func (s *SQLiteViolationStore) ListBySOP(ctx context.Context, sopID string, limit, offset int) ([]*ViolationRecord, int, error) {
	return s.listWithFilter(ctx, "sop_id = ?", []any{sopID}, limit, offset)
}

// ListBySeverity returns violations of a specific severity.
func (s *SQLiteViolationStore) ListBySeverity(ctx context.Context, severity ViolationSeverity, limit, offset int) ([]*ViolationRecord, int, error) {
	return s.listWithFilter(ctx, "severity = ?", []any{string(severity)}, limit, offset)
}

// ListUnresolved returns unresolved violations.
func (s *SQLiteViolationStore) ListUnresolved(ctx context.Context, limit, offset int) ([]*ViolationRecord, int, error) {
	return s.listWithFilter(ctx, "resolved = 0", nil, limit, offset)
}

// GetByTimeRange returns violations within a time range.
func (s *SQLiteViolationStore) GetByTimeRange(ctx context.Context, start, end int64, limit, offset int) ([]*ViolationRecord, int, error) {
	if limit <= 0 {
		limit = 50
	}

	var total int
	err := s.db.QueryRowContext(ctx, `
		SELECT COUNT(*) FROM violations WHERE timestamp >= ? AND timestamp <= ?`, start, end).Scan(&total)
	if err != nil {
		return nil, 0, fmt.Errorf("count violations: %w", err)
	}

	rows, err := s.db.QueryContext(ctx, `
		SELECT id, workstation_id, sop_id, step_order, description, severity, timestamp, video_url, handler, resolved, resolved_at, resolved_note
		FROM violations WHERE timestamp >= ? AND timestamp <= ?
		ORDER BY timestamp DESC LIMIT ? OFFSET ?`, start, end, limit, offset)
	if err != nil {
		return nil, 0, fmt.Errorf("query violations: %w", err)
	}
	defer rows.Close()

	return s.scanViolations(rows)
}

// CountBySeverity counts violations by severity in a time range.
func (s *SQLiteViolationStore) CountBySeverity(ctx context.Context, start, end int64) (map[ViolationSeverity]int, error) {
	counts := map[ViolationSeverity]int{
		ViolationCritical: 0,
		ViolationMajor:    0,
		ViolationMinor:    0,
	}

	rows, err := s.db.QueryContext(ctx, `
		SELECT severity, COUNT(*) as count FROM violations 
		WHERE timestamp >= ? AND timestamp <= ?
		GROUP BY severity`, start, end)
	if err != nil {
		return nil, fmt.Errorf("count by severity: %w", err)
	}
	defer rows.Close()

	for rows.Next() {
		var severity string
		var count int
		if err := rows.Scan(&severity, &count); err != nil {
			return nil, fmt.Errorf("scan count: %w", err)
		}
		counts[ViolationSeverity(severity)] = count
	}

	return counts, nil
}

// CountByWorkstation counts violations by workstation in a time range.
func (s *SQLiteViolationStore) CountByWorkstation(ctx context.Context, start, end int64) (map[string]int, error) {
	counts := make(map[string]int)

	rows, err := s.db.QueryContext(ctx, `
		SELECT workstation_id, COUNT(*) as count FROM violations 
		WHERE timestamp >= ? AND timestamp <= ?
		GROUP BY workstation_id`, start, end)
	if err != nil {
		return nil, fmt.Errorf("count by workstation: %w", err)
	}
	defer rows.Close()

	for rows.Next() {
		var workstationID string
		var count int
		if err := rows.Scan(&workstationID, &count); err != nil {
			return nil, fmt.Errorf("scan count: %w", err)
		}
		counts[workstationID] = count
	}

	return counts, nil
}

// listWithFilter is a helper to list violations with a filter condition.
func (s *SQLiteViolationStore) listWithFilter(ctx context.Context, whereClause string, args []any, limit, offset int) ([]*ViolationRecord, int, error) {
	if limit <= 0 {
		limit = 20
	}

	var total int
	var countQuery string
	var scanArgs []any

	if whereClause != "" {
		countQuery = "SELECT COUNT(*) FROM violations WHERE " + whereClause
		scanArgs = args
	} else {
		countQuery = "SELECT COUNT(*) FROM violations"
	}

	err := s.db.QueryRowContext(ctx, countQuery, scanArgs...).Scan(&total)
	if err != nil {
		return nil, 0, fmt.Errorf("count violations: %w", err)
	}

	var rows *sql.Rows
	var queryArgs []any

	if whereClause != "" {
		query := fmt.Sprintf(`
			SELECT id, workstation_id, sop_id, step_order, description, severity, timestamp, video_url, handler, resolved, resolved_at, resolved_note
			FROM violations WHERE %s ORDER BY timestamp DESC LIMIT ? OFFSET ?`, whereClause)
		queryArgs = append(args, limit, offset)
		rows, err = s.db.QueryContext(ctx, query, queryArgs...)
	} else {
		rows, err = s.db.QueryContext(ctx, `
			SELECT id, workstation_id, sop_id, step_order, description, severity, timestamp, video_url, handler, resolved, resolved_at, resolved_note
			FROM violations ORDER BY timestamp DESC LIMIT ? OFFSET ?`, limit, offset)
	}
	if err != nil {
		return nil, 0, fmt.Errorf("query violations: %w", err)
	}
	defer rows.Close()

	return s.scanViolations(rows)
}

// scanViolations scans multiple violation rows.
func (s *SQLiteViolationStore) scanViolations(rows *sql.Rows) ([]*ViolationRecord, int, error) {
	var violations []*ViolationRecord
	for rows.Next() {
		var v ViolationRecord
		var videoURL, handler, resolvedNote sql.NullString
		var resolvedAt sql.NullInt64
		if err := rows.Scan(&v.ID, &v.WorkstationID, &v.SOPID, &v.StepOrder, &v.Description, &v.Severity,
			&v.Timestamp, &videoURL, &handler, &v.Resolved, &resolvedAt, &resolvedNote); err != nil {
			return nil, 0, fmt.Errorf("scan violation: %w", err)
		}
		if videoURL.Valid {
			v.VideoURL = videoURL.String
		}
		if handler.Valid {
			v.Handler = handler.String
		}
		if resolvedAt.Valid {
			v.ResolvedAt = resolvedAt.Int64
		}
		if resolvedNote.Valid {
			v.ResolvedNote = resolvedNote.String
		}
		violations = append(violations, &v)
	}
	return violations, len(violations), nil
}
