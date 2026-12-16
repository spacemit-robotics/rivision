/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    onboarding.go
 * @Brief     :    Pilot tenant onboarding wizard with 5 steps.
 *                  Part of Phase 2 Week 15-16 Pilot Preparation (spec.md).
 * @History   :
 *    2026-10-10 Initial: Week 15-16 Pilot Onboarding
 *------------------------------------------------------------------------------
 */

package pilot

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"log/slog"
	"time"

	"github.com/google/uuid"
)

// Step status constants
const (
	StepStatusPending   = "pending"
	StepStatusCurrent    = "current"
	StepStatusCompleted = "completed"
	StepStatusSkipped    = "skipped"
)

// Onboarding step identifiers
const (
	StepAccount   = 1
	StepEquipment = 2
	StepAgents    = 3
	StepTest      = 4
	StepGoLive    = 5
)

// PilotPlan represents the subscription plan
type PilotPlan string

const (
	PlanStarter    PilotPlan = "starter"
	PlanProfessional PilotPlan = "professional"
	PlanEnterprise  PilotPlan = "enterprise"
)

// LLMProvider represents the LLM provider choice
type LLMProvider string

const (
	LLMOpenAI     LLMProvider = "openai"
	LLMAnthropic  LLMProvider = "anthropic"
	LLMOllama     LLMProvider = "ollama"
	LLMAzure      LLMProvider = "azure"
)

// TenantStatus represents tenant status
type TenantStatus string

const (
	TenantStatusActive    TenantStatus = "active"
	TenantStatusPending   TenantStatus = "pending"
	TenantStatusSuspended TenantStatus = "suspended"
)

// PilotTenant represents a pilot tenant
type PilotTenant struct {
	ID          string       `json:"id"`
	Name        string       `json:"name"`
	Contact     string       `json:"contact"`
	Email       string       `json:"email"`
	Plan        PilotPlan    `json:"plan"`
	LLMProvider LLMProvider  `json:"llm_provider"`
	StartDate   time.Time    `json:"start_date"`
	Status      TenantStatus `json:"status"`
	CreatedAt   time.Time    `json:"created_at"`
	UpdatedAt   time.Time    `json:"updated_at"`
}

// OnboardingStep represents a single onboarding step
type OnboardingStep struct {
	Number       int           `json:"number"`
	Name         string        `json:"name"`
	Description  string        `json:"description"`
	Status       string        `json:"status"`
	Data         map[string]any `json:"data,omitempty"`
	CompletedAt  *time.Time    `json:"completed_at,omitempty"`
	Notes        string        `json:"notes,omitempty"`
}

// OnboardingWizard manages the onboarding flow
type OnboardingWizard struct {
	Tenant      *PilotTenant
	Steps       []OnboardingStep
	currentStep int
	db          *sql.DB
	logger      *slog.Logger
}

// NewPilotTenant creates a new pilot tenant
func NewPilotTenant(name, contact, email string, plan PilotPlan, llmProvider LLMProvider) *PilotTenant {
	now := time.Now()
	return &PilotTenant{
		ID:          uuid.New().String(),
		Name:        name,
		Contact:     contact,
		Email:       email,
		Plan:        plan,
		LLMProvider: llmProvider,
		StartDate:   now,
		Status:      TenantStatusPending,
		CreatedAt:   now,
		UpdatedAt:   now,
	}
}

// NewOnboardingWizard creates a new onboarding wizard for a tenant
func NewOnboardingWizard(tenant *PilotTenant, db *sql.DB) *OnboardingWizard {
	wizard := &OnboardingWizard{
		Tenant: tenant,
		db:     db,
		logger: slog.Default(),
	}

	// Initialize 5 onboarding steps
	wizard.Steps = []OnboardingStep{
		{
			Number:      StepAccount,
			Name:        "Account Setup",
			Description: "Configure tenant account, users, and permissions",
			Status:      StepStatusCurrent,
		},
		{
			Number:      StepEquipment,
			Name:        "Equipment Registration",
			Description: "Register cameras, sensors, and other equipment",
			Status:      StepStatusPending,
		},
		{
			Number:      StepAgents,
			Name:        "Agent Selection",
			Description: "Select and configure AI agents for your use case",
			Status:      StepStatusPending,
		},
		{
			Number:      StepTest,
			Name:        "Test Queries",
			Description: "Run test queries to validate agent functionality",
			Status:      StepStatusPending,
		},
		{
			Number:      StepGoLive,
			Name:        "Go Live",
			Description: "Final validation and production deployment",
			Status:      StepStatusPending,
		},
	}

	wizard.currentStep = 1

	return wizard
}

// GetCurrentStep returns the current onboarding step
func (w *OnboardingWizard) GetCurrentStep() *OnboardingStep {
	for i := range w.Steps {
		if w.Steps[i].Status == StepStatusCurrent {
			return &w.Steps[i]
		}
	}
	return nil
}

// GetStep returns a specific step by number
func (w *OnboardingWizard) GetStep(stepNum int) *OnboardingStep {
	if stepNum < 1 || stepNum > len(w.Steps) {
		return nil
	}
	return &w.Steps[stepNum-1]
}

// NextStep advances to the next step
func (w *OnboardingWizard) NextStep() error {
	current := w.GetCurrentStep()
	if current == nil {
		return fmt.Errorf("no current step found")
	}

	if current.Number == StepGoLive {
		return fmt.Errorf("already at last step")
	}

	// Mark current as completed
	now := time.Now()
	for i := range w.Steps {
		if w.Steps[i].Number == current.Number {
			w.Steps[i].Status = StepStatusCompleted
			w.Steps[i].CompletedAt = &now
		}
		if w.Steps[i].Number == current.Number+1 {
			w.Steps[i].Status = StepStatusCurrent
			w.currentStep = w.Steps[i].Number
		}
	}

	return nil
}

// PrevStep goes back to the previous step
func (w *OnboardingWizard) PrevStep() error {
	current := w.GetCurrentStep()
	if current == nil {
		return fmt.Errorf("no current step found")
	}

	if current.Number == StepAccount {
		return fmt.Errorf("already at first step")
	}

	// Mark current as pending
	for i := range w.Steps {
		if w.Steps[i].Number == current.Number {
			w.Steps[i].Status = StepStatusPending
		}
		if w.Steps[i].Number == current.Number-1 {
			w.Steps[i].Status = StepStatusCurrent
			w.currentStep = w.Steps[i].Number
		}
	}

	return nil
}

// SkipStep marks the current step as skipped
func (w *OnboardingWizard) SkipStep() error {
	current := w.GetCurrentStep()
	if current == nil {
		return fmt.Errorf("no current step found")
	}

	if current.Number == StepGoLive {
		return fmt.Errorf("cannot skip go live step")
	}

	// Mark as skipped
	for i := range w.Steps {
		if w.Steps[i].Number == current.Number {
			w.Steps[i].Status = StepStatusSkipped
		}
		if w.Steps[i].Number == current.Number+1 {
			w.Steps[i].Status = StepStatusCurrent
			w.currentStep = w.Steps[i].Number
		}
	}

	return nil
}

// CompleteStep marks a step as completed with data
func (w *OnboardingWizard) CompleteStep(stepNum int, data map[string]any, notes string) error {
	if stepNum < 1 || stepNum > len(w.Steps) {
		return fmt.Errorf("invalid step number: %d", stepNum)
	}

	now := time.Now()
	for i := range w.Steps {
		if w.Steps[i].Number == stepNum {
			w.Steps[i].Status = StepStatusCompleted
			w.Steps[i].CompletedAt = &now
			w.Steps[i].Data = data
			w.Steps[i].Notes = notes

			// Save to database
			if err := w.saveStepData(&w.Steps[i]); err != nil {
				w.logger.Error("failed to save step data", "error", err)
			}

			// Advance to next step
			if stepNum < StepGoLive {
				w.Steps[i+1].Status = StepStatusCurrent
				w.currentStep = w.Steps[i+1].Number
			}
			return nil
		}
	}

	return fmt.Errorf("step not found")
}

// IsComplete checks if onboarding is complete
func (w *OnboardingWizard) IsComplete() bool {
	for _, step := range w.Steps {
		if step.Number == StepGoLive && step.Status == StepStatusCompleted {
			return true
		}
	}
	return false
}

// GetProgress returns onboarding progress as percentage (0-100)
func (w *OnboardingWizard) GetProgress() float64 {
	completed := 0
	for _, step := range w.Steps {
		if step.Status == StepStatusCompleted || step.Status == StepStatusSkipped {
			completed++
		}
	}
	return float64(completed) / float64(len(w.Steps)) * 100
}

// saveStepData persists step data to database
func (w *OnboardingWizard) saveStepData(step *OnboardingStep) error {
	if w.db == nil {
		return nil
	}

	dataJSON, err := json.Marshal(step.Data)
	if err != nil {
		return fmt.Errorf("marshal step data: %w", err)
	}

	query := `
		INSERT OR REPLACE INTO pilot_onboarding_steps 
		(tenant_id, step_number, step_name, status, data, notes, completed_at)
		VALUES (?, ?, ?, ?, ?, ?, ?)
	`

	_, err = w.db.Exec(query,
		w.Tenant.ID,
		step.Number,
		step.Name,
		step.Status,
		string(dataJSON),
		step.Notes,
		step.CompletedAt,
	)

	return err
}

// InitSchema creates the onboarding tables
func InitSchema(db *sql.DB) error {
	query := `
		CREATE TABLE IF NOT EXISTS pilot_tenants (
			id TEXT PRIMARY KEY,
			name TEXT NOT NULL,
			contact TEXT NOT NULL,
			email TEXT NOT NULL,
			plan TEXT NOT NULL,
			llm_provider TEXT NOT NULL,
			start_date DATETIME NOT NULL,
			status TEXT NOT NULL DEFAULT 'pending',
			created_at DATETIME NOT NULL,
			updated_at DATETIME NOT NULL
		);

		CREATE TABLE IF NOT EXISTS pilot_onboarding_steps (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			tenant_id TEXT NOT NULL,
			step_number INTEGER NOT NULL,
			step_name TEXT NOT NULL,
			status TEXT NOT NULL,
			data TEXT,
			notes TEXT,
			completed_at DATETIME,
			FOREIGN KEY (tenant_id) REFERENCES pilot_tenants(id),
			UNIQUE(tenant_id, step_number)
		);

		CREATE INDEX IF NOT EXISTS idx_onboarding_tenant ON pilot_onboarding_steps(tenant_id);
	`

	_, err := db.Exec(query)
	return err
}
