/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    pilot.go
 * @Brief     :    PilotService aggregates all pilot sub-services.
 *                  Part of Phase 2 Week 15-16 Pilot Preparation (spec.md).
 * @History   :
 *    2026-10-10 Initial: Week 15-16 Pilot Service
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

// PilotService aggregates all pilot sub-services
type PilotService struct {
	db           *sql.DB
	logger       *slog.Logger
	feedback     *SQLiteFeedbackStore
	metrics      *MetricsCollector
	issues       *SQLiteIssueStore
	wizards      map[string]*OnboardingWizard // tenant_id -> wizard
	mu           sync.RWMutex
}

// NewPilotService creates a new pilot service
func NewPilotService(db *sql.DB) *PilotService {
	svc := &PilotService{
		db:      db,
		logger:  slog.Default(),
		wizards: make(map[string]*OnboardingWizard),
	}

	// Initialize sub-services
	svc.feedback = NewSQLiteFeedbackStore(db)
	svc.metrics = NewMetricsCollector(db)
	svc.issues = NewSQLiteIssueStore(db)

	return svc
}

// Init initializes all pilot services
func (s *PilotService) Init() error {
	// Initialize schema
	if err := InitSchema(s.db); err != nil {
		return fmt.Errorf("init schema: %w", err)
	}

	// Initialize feedback store
	if err := s.feedback.Init(); err != nil {
		return fmt.Errorf("init feedback: %w", err)
	}

	// Initialize metrics collector
	if err := s.metrics.Init(); err != nil {
		return fmt.Errorf("init metrics: %w", err)
	}

	// Initialize issue store
	if err := s.issues.Init(); err != nil {
		return fmt.Errorf("init issues: %w", err)
	}

	s.logger.Info("pilot service initialized")
	return nil
}

// Tenant registration request
type RegisterTenantRequest struct {
	Name        string       `json:"name" binding:"required"`
	Contact     string       `json:"contact" binding:"required"`
	Email       string       `json:"email" binding:"required,email"`
	Plan        PilotPlan    `json:"plan"`
	LLMProvider LLMProvider `json:"llm_provider"`
}

// RegisterTenant registers a new pilot tenant
func (s *PilotService) RegisterTenant(req *RegisterTenantRequest) (*PilotTenant, error) {
	// Set defaults
	if req.Plan == "" {
		req.Plan = PlanStarter
	}
	if req.LLMProvider == "" {
		req.LLMProvider = LLMOpenAI
	}

	// Create tenant
	tenant := NewPilotTenant(req.Name, req.Contact, req.Email, req.Plan, req.LLMProvider)
	tenant.Status = TenantStatusActive

	// Persist to database
	query := `
		INSERT INTO pilot_tenants (id, name, contact, email, plan, llm_provider, start_date, status, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	`

	_, err := s.db.Exec(query,
		tenant.ID,
		tenant.Name,
		tenant.Contact,
		tenant.Email,
		tenant.Plan,
		tenant.LLMProvider,
		tenant.StartDate,
		tenant.Status,
		tenant.CreatedAt,
		tenant.UpdatedAt,
	)

	if err != nil {
		return nil, fmt.Errorf("insert tenant: %w", err)
	}

	s.logger.Info("tenant registered", "id", tenant.ID, "name", tenant.Name)

	return tenant, nil
}

// GetTenant retrieves a tenant by ID
func (s *PilotService) GetTenant(tenantID string) (*PilotTenant, error) {
	query := `
		SELECT id, name, contact, email, plan, llm_provider, start_date, status, created_at, updated_at
		FROM pilot_tenants
		WHERE id = ?
	`

	var tenant PilotTenant
	err := s.db.QueryRow(query, tenantID).Scan(
		&tenant.ID,
		&tenant.Name,
		&tenant.Contact,
		&tenant.Email,
		&tenant.Plan,
		&tenant.LLMProvider,
		&tenant.StartDate,
		&tenant.Status,
		&tenant.CreatedAt,
		&tenant.UpdatedAt,
	)

	if err == sql.ErrNoRows {
		return nil, fmt.Errorf("tenant not found: %s", tenantID)
	}
	if err != nil {
		return nil, fmt.Errorf("get tenant: %w", err)
	}

	return &tenant, nil
}

// StartOnboarding starts or resumes onboarding for a tenant
func (s *PilotService) StartOnboarding(tenantID string) (*OnboardingWizard, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	// Check if wizard already exists
	if wizard, exists := s.wizards[tenantID]; exists {
		return wizard, nil
	}

	// Get tenant
	tenant, err := s.GetTenant(tenantID)
	if err != nil {
		return nil, fmt.Errorf("get tenant: %w", err)
	}

	// Create new wizard
	wizard := NewOnboardingWizard(tenant, s.db)
	s.wizards[tenantID] = wizard

	return wizard, nil
}

// GetOnboardingWizard returns an existing wizard or nil
func (s *PilotService) GetOnboardingWizard(tenantID string) *OnboardingWizard {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.wizards[tenantID]
}

// RecordFeedback records feedback for an agent interaction
func (s *PilotService) RecordFeedback(feedback *Feedback) error {
	// Set defaults
	if feedback.ID == "" {
		feedback.ID = uuid.New().String()
	}
	if feedback.CreatedAt.IsZero() {
		feedback.CreatedAt = time.Now()
	}

	return s.feedback.Submit(feedback)
}

// ListFeedback lists feedback by tenant
func (s *PilotService) ListFeedback(tenantID string, limit int) ([]Feedback, error) {
	return s.feedback.ListByTenant(tenantID, limit)
}

// GetAgentFeedback lists feedback for a specific agent
func (s *PilotService) GetAgentFeedback(agentName string, limit int) ([]Feedback, error) {
	return s.feedback.ListByAgent(agentName, limit)
}

// GetAgentRating returns average rating for an agent
func (s *PilotService) GetAgentRating(agentName string) (float64, error) {
	return s.feedback.GetAverageRating(agentName)
}

// RecordMetric records an agent call metric
func (s *PilotService) RecordMetric(tenantID, agentName string, duration time.Duration, success bool, tokens int) error {
	return s.metrics.RecordAgentCall(tenantID, agentName, duration, success, tokens)
}

// GetMetrics returns metrics for a tenant
func (s *PilotService) GetMetrics(tenantID, period string) (*Metrics, error) {
	return s.metrics.GetMetrics(tenantID, period)
}

// GetDashboard returns dashboard data for a tenant
func (s *PilotService) GetDashboard(tenantID string) (*DashboardData, error) {
	return s.metrics.GetDashboard(tenantID)
}

// ReportIssue reports a new issue
func (s *PilotService) ReportIssue(issue *Issue) error {
	if issue.ID == "" {
		issue.ID = uuid.New().String()
	}
	if issue.CreatedAt.IsZero() {
		issue.CreatedAt = time.Now()
	}
	return s.issues.Report(issue)
}

// GetKnownIssues returns all P0/P1 open issues
func (s *PilotService) GetKnownIssues() ([]Issue, error) {
	return s.issues.GetKnownIssues()
}

// GetIssue returns a single issue
func (s *PilotService) GetIssue(issueID string) (*Issue, error) {
	return s.issues.Get(issueID)
}

// MarkIssueFixed marks an issue as fixed
func (s *PilotService) MarkIssueFixed(issueID, notes string) error {
	return s.issues.MarkFixed(issueID, notes)
}

// AssignIssue assigns an issue to someone
func (s *PilotService) AssignIssue(issueID, assignee string) error {
	return s.issues.UpdateAssignee(issueID, assignee)
}

// HealthReport represents system health status
type HealthReport struct {
	TenantID         string           `json:"tenant_id"`
	Status           string           `json:"status"` // healthy, degraded, unhealthy
	Onboarding       *OnboardingWizard `json:"onboarding,omitempty"`
	KPIs             *KPIs            `json:"kpis,omitempty"`
	KnownIssues      []Issue          `json:"known_issues,omitempty"`
	RecentFeedback   []Feedback       `json:"recent_feedback,omitempty"`
	Recommendations  []string         `json:"recommendations,omitempty"`
	GeneratedAt      time.Time        `json:"generated_at"`
}

// GetHealth returns health report for a tenant
func (s *PilotService) GetHealth(tenantID string) (*HealthReport, error) {
	report := &HealthReport{
		TenantID:    tenantID,
		GeneratedAt: time.Now(),
	}

	// Get onboarding status
	wizard, err := s.StartOnboarding(tenantID)
	if err == nil && wizard != nil {
		report.Onboarding = wizard
		if wizard.IsComplete() {
			report.Status = "healthy"
		} else {
			report.Status = "degraded"
		}
	}

	// Get KPIs
	dashboard, err := s.metrics.GetDashboard(tenantID)
	if err == nil {
		report.KPIs = &dashboard.KPIs
	}

	// Get known issues
	issues, err := s.issues.GetKnownIssues()
	if err == nil && len(issues) > 0 {
		report.KnownIssues = issues
		report.Status = "unhealthy"
	}

	// Get recent feedback
	feedback, err := s.feedback.ListByTenant(tenantID, 5)
	if err == nil {
		report.RecentFeedback = feedback
	}

	// Generate recommendations
	report.Recommendations = s.generateRecommendations(report)

	return report, nil
}

// generateRecommendations generates health recommendations
func (s *PilotService) generateRecommendations(report *HealthReport) []string {
	var recs []string

	if report.KPIs != nil {
		if report.KPIs.AvgResponseTime > 5000 {
			recs = append(recs, "平均响应时间超过5秒，建议启用缓存或优化查询")
		}
		if report.KPIs.ErrorRate > 5 {
			recs = append(recs, "错误率偏高，建议检查系统日志和错误告警")
		}
		if report.KPIs.Satisfaction < 60 {
			recs = append(recs, "用户满意度偏低，建议收集更多反馈并优化Agent")
		}
	}

	if len(report.KnownIssues) > 0 {
		recs = append(recs, fmt.Sprintf("当前有 %d 个P0/P1问题待解决", len(report.KnownIssues)))
	}

	if report.Onboarding != nil && !report.Onboarding.IsComplete() {
		recs = append(recs, "Onboarding流程尚未完成，建议继续配置")
	}

	return recs
}
