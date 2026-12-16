/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    pilot_api.go
 * @Brief     :    HTTP API handlers for pilot operations.
 *                  Part of Phase 2 Week 15-16 Pilot Preparation (spec.md).
 * @History   :
 *    2026-10-10 Initial: Week 15-16 Pilot API
 *------------------------------------------------------------------------------
 */

package pilot

import (
	"net/http"

	"github.com/gin-gonic/gin"
)

// PilotAPI provides HTTP handlers for pilot operations
type PilotAPI struct {
	service *PilotService
}

// NewPilotAPI creates a new pilot API
func NewPilotAPI(service *PilotService) *PilotAPI {
	return &PilotAPI{
		service: service,
	}
}

// RegisterRoutes registers pilot API routes
func (api *PilotAPI) RegisterRoutes(r *gin.RouterGroup) {
	// Tenant management
	r.POST("/tenants", api.CreateTenant)
	r.GET("/tenants/:id", api.GetTenant)
	r.GET("/tenants/:id/onboarding", api.GetOnboarding)
	r.PUT("/tenants/:id/onboarding/step/:step", api.CompleteStep)
	r.POST("/tenants/:id/onboarding/next", api.NextStep)
	r.POST("/tenants/:id/onboarding/prev", api.PrevStep)
	r.POST("/tenants/:id/onboarding/skip", api.SkipStep)

	// Feedback
	r.POST("/feedback", api.SubmitFeedback)
	r.GET("/feedback/:tenant_id", api.ListFeedback)
	r.GET("/agents/:agent/feedback", api.ListAgentFeedback)
	r.GET("/agents/:agent/rating", api.GetAgentRating)

	// Metrics
	r.GET("/metrics/:tenant_id", api.GetMetrics)
	r.GET("/metrics/:tenant_id/dashboard", api.GetDashboard)

	// Issues
	r.GET("/issues", api.ListIssues)
	r.GET("/issues/:id", api.GetIssue)
	r.POST("/issues", api.ReportIssue)
	r.POST("/issues/:id/fix", api.MarkIssueFixed)
	r.PUT("/issues/:id/assign", api.AssignIssue)

	// Health
	r.GET("/health/:tenant_id", api.GetHealth)
}

// CreateTenantRequest represents tenant creation request
type CreateTenantRequest struct {
	Name        string `json:"name" binding:"required"`
	Contact     string `json:"contact" binding:"required"`
	Email       string `json:"email" binding:"required,email"`
	Plan        string `json:"plan"`
	LLMProvider string `json:"llm_provider"`
}

// CreateTenant creates a new pilot tenant
func (api *PilotAPI) CreateTenant(c *gin.Context) {
	var req CreateTenantRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}

	// Convert to internal types
	plan := PlanStarter
	if req.Plan != "" {
		plan = PilotPlan(req.Plan)
	}
	llmProvider := LLMOpenAI
	if req.LLMProvider != "" {
		llmProvider = LLMProvider(req.LLMProvider)
	}

	registerReq := &RegisterTenantRequest{
		Name:        req.Name,
		Contact:     req.Contact,
		Email:       req.Email,
		Plan:        plan,
		LLMProvider: llmProvider,
	}

	tenant, err := api.service.RegisterTenant(registerReq)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}

	// Start onboarding automatically
	wizard, err := api.service.StartOnboarding(tenant.ID)
	if err != nil {
		c.JSON(http.StatusCreated, gin.H{
			"tenant":    tenant,
			"onboarding": nil,
		})
		return
	}

	c.JSON(http.StatusCreated, gin.H{
		"tenant":     tenant,
		"onboarding": wizard,
	})
}

// GetTenant retrieves a tenant by ID
func (api *PilotAPI) GetTenant(c *gin.Context) {
	tenantID := c.Param("id")

	tenant, err := api.service.GetTenant(tenantID)
	if err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": err.Error()})
		return
	}

	c.JSON(http.StatusOK, tenant)
}

// GetOnboarding returns onboarding wizard status
func (api *PilotAPI) GetOnboarding(c *gin.Context) {
	tenantID := c.Param("id")

	wizard, err := api.service.StartOnboarding(tenantID)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}

	c.JSON(http.StatusOK, gin.H{
		"tenant":    wizard.Tenant,
		"steps":     wizard.Steps,
		"progress":  wizard.GetProgress(),
		"is_complete": wizard.IsComplete(),
	})
}

// CompleteStepRequest represents step completion request
type CompleteStepRequest struct {
	Data  map[string]any `json:"data"`
	Notes string         `json:"notes"`
}

// CompleteStep marks a step as completed
func (api *PilotAPI) CompleteStep(c *gin.Context) {
	tenantID := c.Param("id")

	var req CompleteStepRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}

	wizard := api.service.GetOnboardingWizard(tenantID)
	if wizard == nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "onboarding not started"})
		return
	}

	// Parse step number
	var stepNum int
	if _, err := c.GetQuery("step"); err {
		// Use current step if not specified
		current := wizard.GetCurrentStep()
		if current != nil {
			stepNum = current.Number
		}
	}

	if err := wizard.CompleteStep(stepNum, req.Data, req.Notes); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}

	c.JSON(http.StatusOK, gin.H{
		"steps":    wizard.Steps,
		"progress": wizard.GetProgress(),
	})
}

// NextStep advances to next onboarding step
func (api *PilotAPI) NextStep(c *gin.Context) {
	tenantID := c.Param("id")

	wizard := api.service.GetOnboardingWizard(tenantID)
	if wizard == nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "onboarding not started"})
		return
	}

	if err := wizard.NextStep(); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}

	c.JSON(http.StatusOK, gin.H{
		"current_step": wizard.GetCurrentStep(),
		"progress":    wizard.GetProgress(),
	})
}

// PrevStep goes back to previous onboarding step
func (api *PilotAPI) PrevStep(c *gin.Context) {
	tenantID := c.Param("id")

	wizard := api.service.GetOnboardingWizard(tenantID)
	if wizard == nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "onboarding not started"})
		return
	}

	if err := wizard.PrevStep(); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}

	c.JSON(http.StatusOK, gin.H{
		"current_step": wizard.GetCurrentStep(),
		"progress":    wizard.GetProgress(),
	})
}

// SkipStep skips the current onboarding step
func (api *PilotAPI) SkipStep(c *gin.Context) {
	tenantID := c.Param("id")

	wizard := api.service.GetOnboardingWizard(tenantID)
	if wizard == nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "onboarding not started"})
		return
	}

	if err := wizard.SkipStep(); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}

	c.JSON(http.StatusOK, gin.H{
		"current_step": wizard.GetCurrentStep(),
		"progress":    wizard.GetProgress(),
	})
}

// SubmitFeedbackRequest represents feedback submission request
type SubmitFeedbackRequest struct {
	TenantID  string   `json:"tenant_id" binding:"required"`
	AgentName string   `json:"agent_name" binding:"required"`
	Query     string   `json:"query" binding:"required"`
	Response  string   `json:"response"`
	Rating    int      `json:"rating" binding:"required,min=1,max=5"`
	Comment   string   `json:"comment"`
	Tags      []string `json:"tags"`
}

// SubmitFeedback submits user feedback
func (api *PilotAPI) SubmitFeedback(c *gin.Context) {
	var req SubmitFeedbackRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}

	feedback := &Feedback{
		TenantID:  req.TenantID,
		AgentName: req.AgentName,
		Query:     req.Query,
		Response:  req.Response,
		Rating:    req.Rating,
		Comment:   req.Comment,
		Tags:      req.Tags,
	}

	if err := api.service.RecordFeedback(feedback); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}

	c.JSON(http.StatusCreated, feedback)
}

// ListFeedback lists feedback for a tenant
func (api *PilotAPI) ListFeedback(c *gin.Context) {
	tenantID := c.Param("tenant_id")

	var limit int = 50
	if l, ok := c.GetQuery("limit"); ok {
		// Simple limit parsing
		if l != "" {
			limit = 50
		}
	}

	feedback, err := api.service.ListFeedback(tenantID, limit)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}

	c.JSON(http.StatusOK, gin.H{
		"feedback": feedback,
		"count":    len(feedback),
	})
}

// ListAgentFeedback lists feedback for an agent
func (api *PilotAPI) ListAgentFeedback(c *gin.Context) {
	agentName := c.Param("agent")

	var limit int = 50

	feedback, err := api.service.GetAgentFeedback(agentName, limit)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}

	c.JSON(http.StatusOK, gin.H{
		"agent":   agentName,
		"feedback": feedback,
		"count":   len(feedback),
	})
}

// GetAgentRating returns average rating for an agent
func (api *PilotAPI) GetAgentRating(c *gin.Context) {
	agentName := c.Param("agent")

	rating, err := api.service.GetAgentRating(agentName)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}

	c.JSON(http.StatusOK, gin.H{
		"agent":  agentName,
		"rating": rating,
		"max":    5,
	})
}

// GetMetrics returns metrics for a tenant
func (api *PilotAPI) GetMetrics(c *gin.Context) {
	tenantID := c.Param("tenant_id")
	period := c.DefaultQuery("period", "week")

	metrics, err := api.service.GetMetrics(tenantID, period)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}

	c.JSON(http.StatusOK, metrics)
}

// GetDashboard returns dashboard data for a tenant
func (api *PilotAPI) GetDashboard(c *gin.Context) {
	tenantID := c.Param("tenant_id")

	dashboard, err := api.service.GetDashboard(tenantID)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}

	c.JSON(http.StatusOK, dashboard)
}

// ListIssues lists issues
func (api *PilotAPI) ListIssues(c *gin.Context) {
	severity := c.Query("severity")
	status := c.Query("status")

	var issues []Issue
	var err error

	if severity != "" {
		store := NewSQLiteIssueStore(api.service.db)
		issues, err = store.ListBySeverity(Severity(severity))
	} else if status != "" {
		store := NewSQLiteIssueStore(api.service.db)
		issues, err = store.ListByStatus(IssueStatus(status))
	} else {
		// Default: P0/P1 only
		issues, err = api.service.GetKnownIssues()
	}

	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}

	c.JSON(http.StatusOK, gin.H{
		"issues": issues,
		"count":  len(issues),
	})
}

// GetIssue returns a single issue
func (api *PilotAPI) GetIssue(c *gin.Context) {
	issueID := c.Param("id")

	issue, err := api.service.GetIssue(issueID)
	if err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": err.Error()})
		return
	}

	c.JSON(http.StatusOK, issue)
}

// ReportIssueRequest represents issue report request
type ReportIssueRequest struct {
	Title    string   `json:"title" binding:"required"`
	Desc     string   `json:"description"`
	Severity string   `json:"severity" binding:"required"`
	Reporter string   `json:"reporter"`
	Tags     []string `json:"tags"`
}

// ReportIssue reports a new issue
func (api *PilotAPI) ReportIssue(c *gin.Context) {
	var req ReportIssueRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}

	issue := &Issue{
		Title:       req.Title,
		Description: req.Desc,
		Severity:    Severity(req.Severity),
		Reporter:    req.Reporter,
		Tags:        req.Tags,
	}

	if err := api.service.ReportIssue(issue); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}

	c.JSON(http.StatusCreated, issue)
}

// MarkIssueFixedRequest represents issue fix request
type MarkIssueFixedRequest struct {
	Notes string `json:"notes"`
}

// MarkIssueFixed marks an issue as fixed
func (api *PilotAPI) MarkIssueFixed(c *gin.Context) {
	issueID := c.Param("id")

	var req MarkIssueFixedRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		req.Notes = ""
	}

	if err := api.service.MarkIssueFixed(issueID, req.Notes); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}

	c.JSON(http.StatusOK, gin.H{"message": "issue marked as fixed"})
}

// AssignIssueRequest represents issue assignment request
type AssignIssueRequest struct {
	Assignee string `json:"assignee" binding:"required"`
}

// AssignIssue assigns an issue
func (api *PilotAPI) AssignIssue(c *gin.Context) {
	issueID := c.Param("id")

	var req AssignIssueRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}

	if err := api.service.AssignIssue(issueID, req.Assignee); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}

	c.JSON(http.StatusOK, gin.H{"message": "issue assigned"})
}

// GetHealth returns health report for a tenant
func (api *PilotAPI) GetHealth(c *gin.Context) {
	tenantID := c.Param("tenant_id")

	report, err := api.service.GetHealth(tenantID)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}

	c.JSON(http.StatusOK, report)
}
