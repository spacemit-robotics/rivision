/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    feedback.go
 * @Brief     :    Pilot feedback collection and analysis.
 *                  Part of Phase 2 Week 15-16 Pilot Preparation (spec.md).
 * @History   :
 *    2026-10-10 Initial: Week 15-16 Pilot Feedback
 *------------------------------------------------------------------------------
 */

package pilot

import (
	"database/sql"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/google/uuid"
)

// Rating scale constants
const (
	RatingMin = 1
	RatingMax = 5
)

// Feedback tags
var ValidTags = []string{
	"wrong_answer",
	"slow",
	"irrelevant",
	"perfect",
	"useful",
	"creative",
}

// Feedback represents user feedback for an agent interaction
type Feedback struct {
	ID        string    `json:"id"`
	TenantID  string    `json:"tenant_id"`
	AgentName string    `json:"agent_name"`
	Query     string    `json:"query"`
	Response  string    `json:"response"`
	Rating    int       `json:"rating"`
	Comment   string    `json:"comment,omitempty"`
	Tags      []string  `json:"tags,omitempty"`
	CreatedAt time.Time `json:"created_at"`
}

// IssueSummary represents aggregated issue data
type IssueSummary struct {
	Tag       string `json:"tag"`
	Count     int    `json:"count"`
	Percentage float64 `json:"percentage"`
}

// FeedbackStore interface for feedback persistence
type FeedbackStore interface {
	Submit(feedback *Feedback) error
	ListByTenant(tenantID string, limit int) ([]Feedback, error)
	ListByAgent(agentName string, limit int) ([]Feedback, error)
	GetAverageRating(agentName string) (float64, error)
	GetCommonIssues(limit int) ([]IssueSummary, error)
}

// SQLiteFeedbackStore implements FeedbackStore using SQLite
type SQLiteFeedbackStore struct {
	db     *sql.DB
	logger *slog.Logger
}

// NewSQLiteFeedbackStore creates a new SQLite feedback store
func NewSQLiteFeedbackStore(db *sql.DB) *SQLiteFeedbackStore {
	return &SQLiteFeedbackStore{
		db:     db,
		logger: slog.Default(),
	}
}

// Init initializes the feedback store schema
func (s *SQLiteFeedbackStore) Init() error {
	query := `
		CREATE TABLE IF NOT EXISTS pilot_feedback (
			id TEXT PRIMARY KEY,
			tenant_id TEXT NOT NULL,
			agent_name TEXT NOT NULL,
			query TEXT NOT NULL,
			response TEXT,
			rating INTEGER NOT NULL CHECK(rating >= 1 AND rating <= 5),
			comment TEXT,
			tags TEXT,
			created_at DATETIME NOT NULL
		);

		CREATE INDEX IF NOT EXISTS idx_feedback_tenant ON pilot_feedback(tenant_id);
		CREATE INDEX IF NOT EXISTS idx_feedback_agent ON pilot_feedback(agent_name);
		CREATE INDEX IF NOT EXISTS idx_feedback_rating ON pilot_feedback(rating);
	`

	_, err := s.db.Exec(query)
	return err
}

// Submit stores a new feedback entry
func (s *SQLiteFeedbackStore) Submit(feedback *Feedback) error {
	// Validate rating
	if feedback.Rating < RatingMin || feedback.Rating > RatingMax {
		return fmt.Errorf("rating must be between %d and %d", RatingMin, RatingMax)
	}

	// Validate tags
	for _, tag := range feedback.Tags {
		valid := false
		for _, validTag := range ValidTags {
			if tag == validTag {
				valid = true
				break
			}
		}
		if !valid {
			s.logger.Warn("invalid feedback tag", "tag", tag)
		}
	}

	// Set ID and timestamp if not set
	if feedback.ID == "" {
		feedback.ID = uuid.New().String()
	}
	if feedback.CreatedAt.IsZero() {
		feedback.CreatedAt = time.Now()
	}

	// Serialize tags
	tagsStr := strings.Join(feedback.Tags, ",")

	query := `
		INSERT INTO pilot_feedback 
		(id, tenant_id, agent_name, query, response, rating, comment, tags, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
	`

	_, err := s.db.Exec(query,
		feedback.ID,
		feedback.TenantID,
		feedback.AgentName,
		feedback.Query,
		feedback.Response,
		feedback.Rating,
		feedback.Comment,
		tagsStr,
		feedback.CreatedAt,
	)

	if err != nil {
		return fmt.Errorf("insert feedback: %w", err)
	}

	s.logger.Info("feedback submitted",
		"id", feedback.ID,
		"agent", feedback.AgentName,
		"rating", feedback.Rating,
	)

	return nil
}

// ListByTenant returns feedback entries for a tenant
func (s *SQLiteFeedbackStore) ListByTenant(tenantID string, limit int) ([]Feedback, error) {
	if limit <= 0 {
		limit = 50
	}

	query := `
		SELECT id, tenant_id, agent_name, query, response, rating, comment, tags, created_at
		FROM pilot_feedback
		WHERE tenant_id = ?
		ORDER BY created_at DESC
		LIMIT ?
	`

	rows, err := s.db.Query(query, tenantID, limit)
	if err != nil {
		return nil, fmt.Errorf("query feedback: %w", err)
	}
	defer rows.Close()

	return s.scanFeedbackRows(rows)
}

// ListByAgent returns feedback entries for an agent
func (s *SQLiteFeedbackStore) ListByAgent(agentName string, limit int) ([]Feedback, error) {
	if limit <= 0 {
		limit = 50
	}

	query := `
		SELECT id, tenant_id, agent_name, query, response, rating, comment, tags, created_at
		FROM pilot_feedback
		WHERE agent_name = ?
		ORDER BY created_at DESC
		LIMIT ?
	`

	rows, err := s.db.Query(query, agentName, limit)
	if err != nil {
		return nil, fmt.Errorf("query feedback: %w", err)
	}
	defer rows.Close()

	return s.scanFeedbackRows(rows)
}

// GetAverageRating calculates average rating for an agent
func (s *SQLiteFeedbackStore) GetAverageRating(agentName string) (float64, error) {
	query := `
		SELECT COALESCE(AVG(CAST(rating AS REAL)), 0)
		FROM pilot_feedback
		WHERE agent_name = ?
	`

	var avg float64
	err := s.db.QueryRow(query, agentName).Scan(&avg)
	if err != nil {
		return 0, fmt.Errorf("calculate average rating: %w", err)
	}

	return avg, nil
}

// GetCommonIssues returns aggregated tag counts
func (s *SQLiteFeedbackStore) GetCommonIssues(limit int) ([]IssueSummary, error) {
	if limit <= 0 {
		limit = 10
	}

	// This query expands the tags and groups by them
	query := `
		WITH RECURSIVE tag_split AS (
			SELECT 
				id,
				TRIM(value) as tag
			FROM pilot_feedback,
			JSON_EACH(REPLACE(tags, ',', '","'))
			WHERE tags IS NOT NULL AND tags != ''
		)
		SELECT tag, COUNT(*) as count
		FROM tag_split
		GROUP BY tag
		ORDER BY count DESC
		LIMIT ?
	`

	rows, err := s.db.Query(query, limit)
	if err != nil {
		// Fallback: count from comma-separated tags
		return s.getCommonIssuesFallback(limit)
	}
	defer rows.Close()

	var issues []IssueSummary
	total := 0

	for rows.Next() {
		var summary IssueSummary
		if err := rows.Scan(&summary.Tag, &summary.Count); err != nil {
			continue
		}
		total += summary.Count
		issues = append(issues, summary)
	}

	// Calculate percentages
	for i := range issues {
		if total > 0 {
			issues[i].Percentage = float64(issues[i].Count) / float64(total) * 100
		}
	}

	return issues, nil
}

// getCommonIssuesFallback counts tags from comma-separated string
func (s *SQLiteFeedbackStore) getCommonIssuesFallback(limit int) ([]IssueSummary, error) {
	query := `
		SELECT tags
		FROM pilot_feedback
		WHERE tags IS NOT NULL AND tags != ''
	`

	rows, err := s.db.Query(query)
	if err != nil {
		return nil, fmt.Errorf("query tags: %w", err)
	}
	defer rows.Close()

	tagCounts := make(map[string]int)
	total := 0

	for rows.Next() {
		var tagsStr string
		if err := rows.Scan(&tagsStr); err != nil {
			continue
		}

		tags := strings.Split(tagsStr, ",")
		for _, tag := range tags {
			tag = strings.TrimSpace(tag)
			if tag != "" {
				tagCounts[tag]++
				total++
			}
		}
	}

	// Convert to slice and sort
	var issues []IssueSummary
	for tag, count := range tagCounts {
		issues = append(issues, IssueSummary{
			Tag:       tag,
			Count:     count,
			Percentage: float64(count) / float64(total) * 100,
		})
	}

	// Sort by count descending
	for i := 0; i < len(issues)-1; i++ {
		for j := i + 1; j < len(issues); j++ {
			if issues[j].Count > issues[i].Count {
				issues[i], issues[j] = issues[j], issues[i]
			}
		}
	}

	if len(issues) > limit {
		issues = issues[:limit]
	}

	return issues, nil
}

// scanFeedbackRows scans rows into Feedback slice
func (s *SQLiteFeedbackStore) scanFeedbackRows(rows *sql.Rows) ([]Feedback, error) {
	var feedbacks []Feedback

	for rows.Next() {
		var f Feedback
		var tagsStr sql.NullString
		var comment sql.NullString
		var response sql.NullString

		err := rows.Scan(
			&f.ID,
			&f.TenantID,
			&f.AgentName,
			&f.Query,
			&response,
			&f.Rating,
			&comment,
			&tagsStr,
			&f.CreatedAt,
		)
		if err != nil {
			continue
		}

		if response.Valid {
			f.Response = response.String
		}
		if comment.Valid {
			f.Comment = comment.String
		}
		if tagsStr.Valid && tagsStr.String != "" {
			f.Tags = strings.Split(tagsStr.String, ",")
		}

		feedbacks = append(feedbacks, f)
	}

	return feedbacks, nil
}
