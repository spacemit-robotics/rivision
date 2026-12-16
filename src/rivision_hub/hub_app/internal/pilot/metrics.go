/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    metrics.go
 * @Brief     :    Pilot metrics collection and dashboard.
 *                  Part of Phase 2 Week 15-16 Pilot Preparation (spec.md).
 * @History   :
 *    2026-10-10 Initial: Week 15-16 Pilot Metrics
 *------------------------------------------------------------------------------
 */

package pilot

import (
	"database/sql"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/google/uuid"
)

// Time period constants
const (
	PeriodDay   = "day"
	PeriodWeek  = "week"
	PeriodMonth = "month"
)

// Metrics represents aggregated metrics for a tenant
type Metrics struct {
	TenantID          string    `json:"tenant_id"`
	Period            string    `json:"period"`
	AgentCalls        int64     `json:"agent_calls"`
	TotalTokens       int64     `json:"total_tokens"`
	AvgResponseTimeMs float64   `json:"avg_response_time_ms"`
	ErrorRate         float64   `json:"error_rate"`
	UserSatisfaction  float64   `json:"user_satisfaction"`
	GeneratedAt       time.Time `json:"generated_at"`
}

// AgentCall represents a single agent call event
type AgentCall struct {
	ID        string
	TenantID  string
	AgentName string
	Duration  time.Duration
	Success   bool
	Tokens    int
	Timestamp time.Time
}

// TopQuery represents a frequently used query
type TopQuery struct {
	Query   string `json:"query"`
	Count   int    `json:"count"`
	AvgTime float64 `json:"avg_time_ms"`
}

// TopAgent represents a frequently used agent
type TopAgent struct {
	Name        string  `json:"name"`
	CallCount   int64   `json:"call_count"`
	AvgTimeMs   float64 `json:"avg_time_ms"`
	Satisfaction float64 `json:"satisfaction"`
}

// DashboardData represents the pilot dashboard
type DashboardData struct {
	TenantID         string        `json:"tenant_id"`
	KPIs             KPIs          `json:"kpis"`
	TopQueries       []TopQuery    `json:"top_queries"`
	TopAgents        []TopAgent    `json:"top_agents"`
	CommonIssues     []IssueSummary `json:"common_issues"`
	ResponseTrend    []TrendPoint  `json:"response_trend"`
	CallVolumeTrend  []TrendPoint  `json:"call_volume_trend"`
	GeneratedAt      time.Time     `json:"generated_at"`
}

// KPIs represents key performance indicators
type KPIs struct {
	TotalCalls      int64   `json:"total_calls"`
	TodayCalls      int64   `json:"today_calls"`
	AvgResponseTime float64 `json:"avg_response_time_ms"`
	P95ResponseTime float64 `json:"p95_response_time_ms"`
	ErrorRate       float64 `json:"error_rate"`
	Satisfaction    float64 `json:"satisfaction"`
	ActiveAgents    int     `json:"active_agents"`
	CacheHitRate    float64 `json:"cache_hit_rate"`
}

// TrendPoint represents a data point in a trend
type TrendPoint struct {
	Timestamp time.Time `json:"timestamp"`
	Value     float64  `json:"value"`
}

// MetricsCollector collects and stores metrics
type MetricsCollector struct {
	db          *sql.DB
	logger      *slog.Logger
	mu          sync.RWMutex
	callHistory []AgentCall
	maxHistory  int
}

// NewMetricsCollector creates a new metrics collector
func NewMetricsCollector(db *sql.DB) *MetricsCollector {
	return &MetricsCollector{
		db:         db,
		logger:     slog.Default(),
		callHistory: make([]AgentCall, 0, 1000),
		maxHistory:  1000,
	}
}

// Init initializes the metrics schema
func (c *MetricsCollector) Init() error {
	query := `
		CREATE TABLE IF NOT EXISTS pilot_metrics (
			id TEXT PRIMARY KEY,
			tenant_id TEXT NOT NULL,
			agent_name TEXT NOT NULL,
			duration_ms INTEGER NOT NULL,
			success INTEGER NOT NULL,
			tokens INTEGER DEFAULT 0,
			created_at DATETIME NOT NULL
		);

		CREATE INDEX IF NOT EXISTS idx_metrics_tenant ON pilot_metrics(tenant_id);
		CREATE INDEX IF NOT EXISTS idx_metrics_agent ON pilot_metrics(agent_name);
		CREATE INDEX IF NOT EXISTS idx_metrics_time ON pilot_metrics(created_at);
	`

	_, err := c.db.Exec(query)
	return err
}

// RecordAgentCall records an agent call event
func (c *MetricsCollector) RecordAgentCall(tenantID, agentName string, duration time.Duration, success bool, tokens int) error {
	call := AgentCall{
		ID:        uuid.New().String(),
		TenantID:  tenantID,
		AgentName: agentName,
		Duration:  duration,
		Success:   success,
		Tokens:    tokens,
		Timestamp: time.Now(),
	}

	c.mu.Lock()
	c.callHistory = append(c.callHistory, call)
	if len(c.callHistory) > c.maxHistory {
		c.callHistory = c.callHistory[len(c.callHistory)-c.maxHistory:]
	}
	c.mu.Unlock()

	// Persist to database
	query := `
		INSERT INTO pilot_metrics 
		(id, tenant_id, agent_name, duration_ms, success, tokens, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?)
	`

	_, err := c.db.Exec(query,
		call.ID,
		call.TenantID,
		call.AgentName,
		call.Duration.Milliseconds(),
		call.Success,
		call.Tokens,
		call.Timestamp,
	)

	if err != nil {
		return fmt.Errorf("insert metric: %w", err)
	}

	return nil
}

// GetMetrics returns aggregated metrics for a tenant
func (c *MetricsCollector) GetMetrics(tenantID, period string) (*Metrics, error) {
	startTime := c.getPeriodStart(period)

	query := `
		SELECT 
			COUNT(*) as agent_calls,
			COALESCE(SUM(tokens), 0) as total_tokens,
			COALESCE(AVG(duration_ms), 0) as avg_response_time,
			COALESCE(SUM(CASE WHEN success = 0 THEN 1 ELSE 0 END) * 100.0 / NULLIF(COUNT(*), 0), 0) as error_rate
		FROM pilot_metrics
		WHERE tenant_id = ? AND created_at >= ?
	`

	var metrics Metrics
	err := c.db.QueryRow(query, tenantID, startTime).Scan(
		&metrics.AgentCalls,
		&metrics.TotalTokens,
		&metrics.AvgResponseTimeMs,
		&metrics.ErrorRate,
	)
	if err != nil {
		return nil, fmt.Errorf("get metrics: %w", err)
	}

	metrics.TenantID = tenantID
	metrics.Period = period
	metrics.GeneratedAt = time.Now()

	// Get user satisfaction from feedback
	satisfaction, err := c.getSatisfaction(tenantID)
	if err == nil {
		metrics.UserSatisfaction = satisfaction
	}

	return &metrics, nil
}

// GetDashboard returns complete dashboard data
func (c *MetricsCollector) GetDashboard(tenantID string) (*DashboardData, error) {
	// Get KPIs
	kpis, err := c.getKPIs(tenantID)
	if err != nil {
		return nil, fmt.Errorf("get KPIs: %w", err)
	}

	// Get top queries
	topQueries, err := c.getTopQueries(tenantID, 10)
	if err != nil {
		c.logger.Warn("failed to get top queries", "error", err)
	}

	// Get top agents
	topAgents, err := c.getTopAgents(tenantID, 5)
	if err != nil {
		c.logger.Warn("failed to get top agents", "error", err)
	}

	// Get common issues
	topIssues, err := c.getCommonIssues(tenantID, 5)
	if err != nil {
		c.logger.Warn("failed to get common issues", "error", err)
	}

	// Get trends
	responseTrend, err := c.getResponseTrend(tenantID, 7)
	if err != nil {
		c.logger.Warn("failed to get response trend", "error", err)
	}

	callVolumeTrend, err := c.getCallVolumeTrend(tenantID, 7)
	if err != nil {
		c.logger.Warn("failed to get call volume trend", "error", err)
	}

	return &DashboardData{
		TenantID:        tenantID,
		KPIs:            *kpis,
		TopQueries:      topQueries,
		TopAgents:       topAgents,
		CommonIssues:    topIssues,
		ResponseTrend:   responseTrend,
		CallVolumeTrend: callVolumeTrend,
		GeneratedAt:     time.Now(),
	}, nil
}

// getKPIs calculates key performance indicators
func (c *MetricsCollector) getKPIs(tenantID string) (*KPIs, error) {
	today := time.Now().Truncate(24 * time.Hour)

	query := `
		SELECT 
			COUNT(*) as total_calls,
			COALESCE(SUM(CASE WHEN created_at >= ? THEN 1 ELSE 0 END), 0) as today_calls,
			COALESCE(AVG(duration_ms), 0) as avg_response,
			COALESCE((
				SELECT duration_ms FROM pilot_metrics
				WHERE tenant_id = ? AND created_at >= ?
				ORDER BY duration_ms ASC
				LIMIT 1 OFFSET (
					SELECT COUNT(*) * 95 / 100 FROM pilot_metrics
					WHERE tenant_id = ? AND created_at >= ?
				)
			), 0) as p95_response,
			COALESCE(SUM(CASE WHEN success = 0 THEN 1 ELSE 0 END) * 100.0 / NULLIF(COUNT(*), 0), 0) as error_rate,
			COUNT(DISTINCT agent_name) as active_agents
		FROM pilot_metrics
		WHERE tenant_id = ?
	`

	var kpis KPIs
	err := c.db.QueryRow(query, today, tenantID, today, tenantID, today, tenantID).Scan(
		&kpis.TotalCalls,
		&kpis.TodayCalls,
		&kpis.AvgResponseTime,
		&kpis.P95ResponseTime,
		&kpis.ErrorRate,
		&kpis.ActiveAgents,
	)
	if err != nil {
		return nil, err
	}

	// Get satisfaction from feedback
	satisfaction, _ := c.getSatisfaction(tenantID)
	kpis.Satisfaction = satisfaction

	// Estimate cache hit rate (placeholder)
	kpis.CacheHitRate = 0.35 // Would be calculated from actual cache stats

	return &kpis, nil
}

// getTopQueries returns most frequently used queries
func (c *MetricsCollector) getTopQueries(tenantID string, limit int) ([]TopQuery, error) {
	// In a real implementation, queries would be stored and grouped
	// For now, return placeholder
	return []TopQuery{}, nil
}

// getTopAgents returns most frequently used agents
func (c *MetricsCollector) getTopAgents(tenantID string, limit int) ([]TopAgent, error) {
	query := `
		SELECT 
			agent_name,
			COUNT(*) as call_count,
			AVG(duration_ms) as avg_time
		FROM pilot_metrics
		WHERE tenant_id = ?
		GROUP BY agent_name
		ORDER BY call_count DESC
		LIMIT ?
	`

	rows, err := c.db.Query(query, tenantID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var agents []TopAgent
	for rows.Next() {
		var agent TopAgent
		if err := rows.Scan(&agent.Name, &agent.CallCount, &agent.AvgTimeMs); err != nil {
			continue
		}
		agents = append(agents, agent)
	}

	return agents, nil
}

// getCommonIssues returns common issues from feedback
func (c *MetricsCollector) getCommonIssues(tenantID string, limit int) ([]IssueSummary, error) {
	// This would join with feedback table
	return []IssueSummary{}, nil
}

// getResponseTrend returns response time trend
func (c *MetricsCollector) getResponseTrend(tenantID string, days int) ([]TrendPoint, error) {
	startDate := time.Now().AddDate(0, 0, -days)

	query := `
		SELECT 
			DATE(created_at) as date,
			AVG(duration_ms) as avg_time
		FROM pilot_metrics
		WHERE tenant_id = ? AND created_at >= ?
		GROUP BY DATE(created_at)
		ORDER BY date
	`

	rows, err := c.db.Query(query, tenantID, startDate)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var trend []TrendPoint
	for rows.Next() {
		var point TrendPoint
		var dateStr string
		if err := rows.Scan(&dateStr, &point.Value); err != nil {
			continue
		}
		point.Timestamp, _ = time.Parse("2006-01-02", dateStr)
		trend = append(trend, point)
	}

	return trend, nil
}

// getCallVolumeTrend returns call volume trend
func (c *MetricsCollector) getCallVolumeTrend(tenantID string, days int) ([]TrendPoint, error) {
	startDate := time.Now().AddDate(0, 0, -days)

	query := `
		SELECT 
			DATE(created_at) as date,
			COUNT(*) as call_count
		FROM pilot_metrics
		WHERE tenant_id = ? AND created_at >= ?
		GROUP BY DATE(created_at)
		ORDER BY date
	`

	rows, err := c.db.Query(query, tenantID, startDate)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var trend []TrendPoint
	for rows.Next() {
		var point TrendPoint
		var dateStr string
		if err := rows.Scan(&dateStr, &point.Value); err != nil {
			continue
		}
		point.Timestamp, _ = time.Parse("2006-01-02", dateStr)
		trend = append(trend, point)
	}

	return trend, nil
}

// getSatisfaction gets average satisfaction from feedback
func (c *MetricsCollector) getSatisfaction(tenantID string) (float64, error) {
	query := `
		SELECT COALESCE(AVG(CAST(rating AS REAL)), 0) * 20
		FROM pilot_feedback
		WHERE tenant_id = ?
	`

	var satisfaction float64
	err := c.db.QueryRow(query, tenantID).Scan(&satisfaction)
	return satisfaction, err
}

// getPeriodStart returns the start time for a period
func (c *MetricsCollector) getPeriodStart(period string) time.Time {
	now := time.Now()
	switch period {
	case PeriodDay:
		return now.Truncate(24 * time.Hour)
	case PeriodWeek:
		return now.AddDate(0, 0, -7)
	case PeriodMonth:
		return now.AddDate(0, -1, 0)
	default:
		return now.AddDate(0, 0, -7)
	}
}
