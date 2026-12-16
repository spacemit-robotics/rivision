/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    issue_tracker.go
 * @Brief     :    Pilot issue tracking for P0/P1 bugs.
 *                  Part of Phase 2 Week 15-16 Pilot Preparation (spec.md).
 * @History   :
 *    2026-10-10 Initial: Week 15-16 Pilot Issue Tracker
 *------------------------------------------------------------------------------
 */

package pilot

import (
	"database/sql"
	"fmt"
	"log/slog"
	"time"

	"github.com/google/uuid"
)

// Issue severity levels
type Severity string

const (
	SeverityP0 Severity = "P0" // Critical - production down
	SeverityP1 Severity = "P1" // High - major functionality impaired
	SeverityP2 Severity = "P2" // Medium - minor functionality impaired
	SeverityP3 Severity = "P3" // Low - cosmetic or minor issues
)

// Issue status values
type IssueStatus string

const (
	StatusOpen       IssueStatus = "open"
	StatusInProgress IssueStatus = "in_progress"
	StatusFixed      IssueStatus = "fixed"
	StatusWontFix    IssueStatus = "wont_fix"
	StatusDuplicate  IssueStatus = "duplicate"
)

// Issue represents a tracked issue
type Issue struct {
	ID             string       `json:"id"`
	Title          string       `json:"title"`
	Description    string       `json:"description"`
	Severity       Severity     `json:"severity"`
	Status         IssueStatus  `json:"status"`
	Assignee       string       `json:"assignee,omitempty"`
	Reporter       string       `json:"reporter,omitempty"`
	CreatedAt      time.Time    `json:"created_at"`
	FixedAt        *time.Time   `json:"fixed_at,omitempty"`
	FixNotes       string       `json:"fix_notes,omitempty"`
	AffectedTenants []string    `json:"affected_tenants,omitempty"`
	Tags           []string     `json:"tags,omitempty"`
}

// IssueStore interface for issue persistence
type IssueStore interface {
	Report(issue *Issue) error
	Get(id string) (*Issue, error)
	ListBySeverity(severity Severity) ([]Issue, error)
	ListByStatus(status IssueStatus) ([]Issue, error)
	MarkFixed(issueID string, notes string) error
	UpdateAssignee(issueID string, assignee string) error
	GetKnownIssues() ([]Issue, error)
}

// SQLiteIssueStore implements IssueStore using SQLite
type SQLiteIssueStore struct {
	db     *sql.DB
	logger *slog.Logger
}

// NewSQLiteIssueStore creates a new SQLite issue store
func NewSQLiteIssueStore(db *sql.DB) *SQLiteIssueStore {
	return &SQLiteIssueStore{
		db:     db,
		logger: slog.Default(),
	}
}

// Init initializes the issue store schema
func (s *SQLiteIssueStore) Init() error {
	query := `
		CREATE TABLE IF NOT EXISTS pilot_issues (
			id TEXT PRIMARY KEY,
			title TEXT NOT NULL,
			description TEXT,
			severity TEXT NOT NULL CHECK(severity IN ('P0', 'P1', 'P2', 'P3')),
			status TEXT NOT NULL DEFAULT 'open' CHECK(status IN ('open', 'in_progress', 'fixed', 'wont_fix', 'duplicate')),
			assignee TEXT,
			reporter TEXT,
			created_at DATETIME NOT NULL,
			fixed_at DATETIME,
			fix_notes TEXT,
			affected_tenants TEXT,
			tags TEXT
		);

		CREATE INDEX IF NOT EXISTS idx_issues_severity ON pilot_issues(severity);
		CREATE INDEX IF NOT EXISTS idx_issues_status ON pilot_issues(status);
		CREATE INDEX IF NOT EXISTS idx_issues_created ON pilot_issues(created_at);
	`

	_, err := s.db.Exec(query)
	return err
}

// Report creates a new issue
func (s *SQLiteIssueStore) Report(issue *Issue) error {
	if issue.ID == "" {
		issue.ID = uuid.New().String()
	}
	if issue.CreatedAt.IsZero() {
		issue.CreatedAt = time.Now()
	}
	if issue.Status == "" {
		issue.Status = StatusOpen
	}

	query := `
		INSERT INTO pilot_issues 
		(id, title, description, severity, status, assignee, reporter, created_at, affected_tenants, tags)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	`

	_, err := s.db.Exec(query,
		issue.ID,
		issue.Title,
		issue.Description,
		issue.Severity,
		issue.Status,
		issue.Assignee,
		issue.Reporter,
		issue.CreatedAt,
		joinStrings(issue.AffectedTenants, ","),
		joinStrings(issue.Tags, ","),
	)

	if err != nil {
		return fmt.Errorf("insert issue: %w", err)
	}

	s.logger.Info("issue reported",
		"id", issue.ID,
		"severity", issue.Severity,
		"title", issue.Title,
	)

	return nil
}

// Get retrieves an issue by ID
func (s *SQLiteIssueStore) Get(id string) (*Issue, error) {
	query := `
		SELECT id, title, description, severity, status, assignee, reporter, 
		       created_at, fixed_at, fix_notes, affected_tenants, tags
		FROM pilot_issues
		WHERE id = ?
	`

	var issue Issue
	var affectedTenants, tags sql.NullString
	var assignee, reporter, fixNotes sql.NullString
	var fixedAt sql.NullTime

	err := s.db.QueryRow(query, id).Scan(
		&issue.ID,
		&issue.Title,
		&issue.Description,
		&issue.Severity,
		&issue.Status,
		&assignee,
		&reporter,
		&issue.CreatedAt,
		&fixedAt,
		&fixNotes,
		&affectedTenants,
		&tags,
	)

	if err == sql.ErrNoRows {
		return nil, fmt.Errorf("issue not found: %s", id)
	}
	if err != nil {
		return nil, fmt.Errorf("get issue: %w", err)
	}

	if assignee.Valid {
		issue.Assignee = assignee.String
	}
	if reporter.Valid {
		issue.Reporter = reporter.String
	}
	if fixedAt.Valid {
		issue.FixedAt = &fixedAt.Time
	}
	if fixNotes.Valid {
		issue.FixNotes = fixNotes.String
	}
	if affectedTenants.Valid {
		issue.AffectedTenants = splitString(affectedTenants.String, ",")
	}
	if tags.Valid {
		issue.Tags = splitString(tags.String, ",")
	}

	return &issue, nil
}

// ListBySeverity returns issues filtered by severity
func (s *SQLiteIssueStore) ListBySeverity(severity Severity) ([]Issue, error) {
	query := `
		SELECT id, title, description, severity, status, assignee, reporter, 
		       created_at, fixed_at, fix_notes, affected_tenants, tags
		FROM pilot_issues
		WHERE severity = ?
		ORDER BY created_at DESC
	`

	return s.queryIssues(query, severity)
}

// ListByStatus returns issues filtered by status
func (s *SQLiteIssueStore) ListByStatus(status IssueStatus) ([]Issue, error) {
	query := `
		SELECT id, title, description, severity, status, assignee, reporter, 
		       created_at, fixed_at, fix_notes, affected_tenants, tags
		FROM pilot_issues
		WHERE status = ?
		ORDER BY severity ASC, created_at DESC
	`

	return s.queryIssues(query, status)
}

// MarkFixed marks an issue as fixed
func (s *SQLiteIssueStore) MarkFixed(issueID string, notes string) error {
	now := time.Now()

	query := `
		UPDATE pilot_issues 
		SET status = 'fixed', fixed_at = ?, fix_notes = ?
		WHERE id = ?
	`

	result, err := s.db.Exec(query, now, notes, issueID)
	if err != nil {
		return fmt.Errorf("mark fixed: %w", err)
	}

	rowsAffected, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("check rows affected: %w", err)
	}
	if rowsAffected == 0 {
		return fmt.Errorf("issue not found: %s", issueID)
	}

	s.logger.Info("issue marked as fixed", "id", issueID)

	return nil
}

// UpdateAssignee updates the assignee for an issue
func (s *SQLiteIssueStore) UpdateAssignee(issueID string, assignee string) error {
	query := `
		UPDATE pilot_issues 
		SET assignee = ?, status = 'in_progress'
		WHERE id = ?
	`

	result, err := s.db.Exec(query, assignee, issueID)
	if err != nil {
		return fmt.Errorf("update assignee: %w", err)
	}

	rowsAffected, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("check rows affected: %w", err)
	}
	if rowsAffected == 0 {
		return fmt.Errorf("issue not found: %s", issueID)
	}

	return nil
}

// GetKnownIssues returns all P0/P1 open issues
func (s *SQLiteIssueStore) GetKnownIssues() ([]Issue, error) {
	query := `
		SELECT id, title, description, severity, status, assignee, reporter, 
		       created_at, fixed_at, fix_notes, affected_tenants, tags
		FROM pilot_issues
		WHERE severity IN ('P0', 'P1') AND status != 'fixed'
		ORDER BY severity ASC, created_at ASC
	`

	return s.queryIssues(query)
}

// queryIssues performs a query and scans results
func (s *SQLiteIssueStore) queryIssues(query string, args ...any) ([]Issue, error) {
	rows, err := s.db.Query(query, args...)
	if err != nil {
		return nil, fmt.Errorf("query issues: %w", err)
	}
	defer rows.Close()

	var issues []Issue

	for rows.Next() {
		var issue Issue
		var affectedTenants, tags sql.NullString
		var assignee, reporter, fixNotes sql.NullString
		var fixedAt sql.NullTime

		err := rows.Scan(
			&issue.ID,
			&issue.Title,
			&issue.Description,
			&issue.Severity,
			&issue.Status,
			&assignee,
			&reporter,
			&issue.CreatedAt,
			&fixedAt,
			&fixNotes,
			&affectedTenants,
			&tags,
		)
		if err != nil {
			continue
		}

		if assignee.Valid {
			issue.Assignee = assignee.String
		}
		if reporter.Valid {
			issue.Reporter = reporter.String
		}
		if fixedAt.Valid {
			issue.FixedAt = &fixedAt.Time
		}
		if fixNotes.Valid {
			issue.FixNotes = fixNotes.String
		}
		if affectedTenants.Valid {
			issue.AffectedTenants = splitString(affectedTenants.String, ",")
		}
		if tags.Valid {
			issue.Tags = splitString(tags.String, ",")
		}

		issues = append(issues, issue)
	}

	return issues, nil
}

// Helper functions
func joinStrings(strs []string, sep string) string {
	if len(strs) == 0 {
		return ""
	}
	result := strs[0]
	for i := 1; i < len(strs); i++ {
		result += sep + strs[i]
	}
	return result
}

func splitString(s, sep string) []string {
	if s == "" {
		return nil
	}
	var result []string
	for _, part := range splitSimple(s, sep) {
		part = trimSpace(part)
		if part != "" {
			result = append(result, part)
		}
	}
	return result
}

func splitSimple(s, sep string) []string {
	var result []string
	start := 0
	for i := 0; i <= len(s)-len(sep); i++ {
		if s[i:i+len(sep)] == sep {
			result = append(result, s[start:i])
			start = i + len(sep)
			i += len(sep) - 1
		}
	}
	result = append(result, s[start:])
	return result
}

func trimSpace(s string) string {
	start := 0
	end := len(s)
	for start < end && (s[start] == ' ' || s[start] == '\t' || s[start] == '\n' || s[start] == '\r') {
		start++
	}
	for end > start && (s[end-1] == ' ' || s[end-1] == '\t' || s[end-1] == '\n' || s[end-1] == '\r') {
		end--
	}
	return s[start:end]
}
