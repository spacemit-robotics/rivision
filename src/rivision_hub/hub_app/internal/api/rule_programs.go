/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    rule_programs.go
 * @Brief     :    Worker protocol v2 — compiled rule program assignment and preview.
 * @History   :
 *    2026-11-06 新增 (Worker 协议 v2 接线)
 *------------------------------------------------------------------------------
 */

package api

import (
	"encoding/json"
	"log/slog"
	"net/http"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/rivision/rivision_hub/hub_app/internal/storage"
	"github.com/rivision/rivision_hub/hub_app/pkg/worker"
)

// RuleProgramHandlers exposes the Worker-protocol-v2 rule program endpoints.
//
// ## What this is for
//
// The retired design compiled every rule into CEL **twice** — once in the Hub
// (`internal/api/rule_cel.go`) for the dry-run preview, and once in the Worker
// (`internal/rule/syncer.go`) for actual execution. The two files each
// carried the comment "equivalent to the other", and they were not: eight
// field/operator pairs meant different things on the two sides, so a rule
// previewed as "no match" on the Hub fired in production.
//
// Under protocol v2 there is exactly **one** compiler: the control plane's
// AST compiler. The Hub no longer compiles anything; it stores and forwards
// the program the control plane produced, and the edge evaluates it with the
// interpreter that was proved equivalent to the control plane's evaluator
// (2,000/2,000 golden corpus cases).
//
// ## What this is not
//
// This is a **forwarding** endpoint, not a compiler. The Hub deliberately does
// not decode the program: it stores and relays raw JSON so the edge
// evaluates exactly the bytes the control plane produced. A Hub-side
// decode/encode round trip would erase the difference between an int literal
// and a double literal — which is precisely what the type map exists to
// preserve.
type RuleProgramHandlers struct {
	ruleDAO  *storage.RuleDAO
	registry *worker.Registry
	logger   *slog.Logger
}

// NewRuleProgramHandlers constructs RuleProgramHandlers.
//
// @param ruleDAO - the rule storage, holding the compiled programs.
// @param registry - the worker registry, used to reach the edges.
// @param logger - the structured logger.
func NewRuleProgramHandlers(ruleDAO *storage.RuleDAO, registry *worker.Registry, logger *slog.Logger) *RuleProgramHandlers {
	return &RuleProgramHandlers{ruleDAO: ruleDAO, registry: registry, logger: logger}
}

// AssignRequest is the body of an assignment.
type AssignRequest struct {
	// RuleID is the rule the program belongs to.
	RuleID string `json:"rule_id"`
	// Version is the program version. The edge refuses an assignment older
	// than what it holds.
	Version int64 `json:"version"`
	// Program is the compiled program, in the control plane's wire format.
	Program json.RawMessage `json:"program"`
	// EnvTypes is the declared type map. The Hub records it for inspection;
	// the edge reads the types from the program itself.
	EnvTypes map[string]string `json:"env_types"`
	// WorkerID names the edge to assign to. Empty means "every online
	// worker", which is the normal case: a rule is not tied to one edge.
	WorkerID string `json:"worker_id"`
}

// AssignResponse is the answer to an assignment.
type AssignResponse struct {
	Success bool   `json:"success"`
	RuleID  string `json:"rule_id"`
	Version int64  `json:"version"`
	// Assigned is how many edges accepted the program.
	Assigned int `json:"assigned"`
	// Skipped is how many edges already held an equal-or-newer version.
	Skipped int `json:"skipped"`
	// Workers holds the per-edge outcome.
	Workers map[string]worker.RuleProgramAssignResponse `json:"workers"`
	// Error describes why the assignment could not be made at all.
	Error string `json:"error,omitempty"`
}

// Assign stores a compiled rule program and pushes it to the edges.
//
// Route: POST /api/v1/rules/assign.
//
// The assignment is **stored first, dispatched second**. That order matters:
// if the dispatch fails, the program is still on record, so the control plane
// can retry without recompiling and an operator can see what was supposed to
// be running. The reverse order would lose the program on a dispatch failure.
//
// Storing before dispatching also means the Hub never becomes the
// bottleneck for a retry: the retry re-sends the stored bytes.
func (h *RuleProgramHandlers) Assign(c *gin.Context) {
	var req AssignRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, AssignResponse{
			Success: false,
			Error:   "invalid request body: " + err.Error(),
		})
		return
	}
	if req.RuleID == "" {
		c.JSON(http.StatusBadRequest, AssignResponse{
			Success: false,
			Error:   "rule_id is required",
		})
		return
	}
	if len(req.Program) == 0 {
		c.JSON(http.StatusBadRequest, AssignResponse{
			Success: false,
			Error:   "program is required",
		})
		return
	}

	// Store first. A program that is on record but not yet dispatched is a
	// recoverable state; a dispatched program that was never recorded is
	// not.
	stored, err := h.ruleDAO.UpsertProgram(&storage.RuleProgram{
		RuleID:    req.RuleID,
		Version:   req.Version,
		Program:   string(req.Program),
		EnvTypes:  req.EnvTypes,
		UpdatedAt: time.Now().Unix(),
	})
	if err != nil {
		h.logger.Error("rule program store failed", "rule_id", req.RuleID, "error", err.Error())
		c.JSON(http.StatusInternalServerError, AssignResponse{
			Success: false,
			RuleID:  req.RuleID,
			Version: req.Version,
			Error:   err.Error(),
		})
		return
	}
	if !stored {
		// The stored program is newer than this one. Dispatching the older
		// one would be pointless: the edge would refuse it anyway, because
		// it applies the same version rule.
		//
		// The outcome is reported as "skipped" rather than as a failure: the
		// edge is in fact up to date, and an operator reading the log should
		// see that, not an error.
		h.logger.Info("rule program assignment ignored: a newer version is on record",
			"rule_id", req.RuleID, "version", req.Version)
		c.JSON(http.StatusOK, AssignResponse{
			Success: true,
			RuleID:  req.RuleID,
			Version: req.Version,
			Skipped: 1,
			Error:   "a newer version of this rule program is already on record",
		})
		return
	}

	targets := h.resolveTargets(req.WorkerID)
	if len(targets) == 0 {
		c.JSON(http.StatusServiceUnavailable, AssignResponse{
			Success: false,
			RuleID:  req.RuleID,
			Version: req.Version,
			Error:   "no online worker to assign the program to",
		})
		return
	}

	outcomes := make(map[string]worker.RuleProgramAssignResponse, len(targets))
	assigned := 0
	skipped := 0
	for _, workerID := range targets {
		response, err := h.registry.SendRuleProgram(c.Request.Context(), workerID, &worker.RuleProgramAssignRequest{
			RuleID:  req.RuleID,
			Version: req.Version,
			Program: req.Program,
		})
		if err != nil {
			h.logger.Warn("rule program dispatch failed",
				"rule_id", req.RuleID, "worker", workerID, "error", err.Error())
			outcomes[workerID] = worker.RuleProgramAssignResponse{
				Success: false,
				RuleID:  req.RuleID,
				Version: req.Version,
				Error:   err.Error(),
			}
			continue
		}
		outcomes[workerID] = *response
		if response.Stored {
			assigned++
		} else {
			skipped++
		}
	}

	c.JSON(http.StatusOK, AssignResponse{
		Success:  true,
		RuleID:   req.RuleID,
		Version:  req.Version,
		Assigned: assigned,
		Skipped:  skipped,
		Workers:  outcomes,
	})
}

// EvalRequest is the body of a preview request.
type EvalRequest struct {
	// Program is the compiled program to evaluate.
	Program json.RawMessage `json:"program"`
	// Env is the evaluation environment: field name to value.
	Env map[string]any `json:"env"`
	// WorkerID names the edge to ask. Empty means "the first online edge".
	WorkerID string `json:"worker_id"`
}

// EvalResponse is the answer to a preview request.
type EvalResponse struct {
	Success bool `json:"success"`
	// Matched is the edge's verdict.
	Matched bool `json:"matched"`
	// WorkerID is the edge that answered.
	WorkerID string `json:"worker_id"`
	// Error describes why the evaluation could not be made.
	Error string `json:"error,omitempty"`
}

// Eval asks an edge to evaluate a program against an environment.
//
// Route: POST /api/v1/rules/eval.
//
// This is what makes a preview trustworthy: the program is evaluated by the
// **same interpreter the edge runs it with**, so the verdict is the edge's
// verdict, not a Hub-side re-implementation of it.
//
// When no program is supplied, the stored program for the rule is used.
func (h *RuleProgramHandlers) Eval(c *gin.Context) {
	var req EvalRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, EvalResponse{
			Success: false,
			Error:   "invalid request body: " + err.Error(),
		})
		return
	}

	program := req.Program
	if len(program) == 0 {
		ruleID := c.Query("rule_id")
		if ruleID == "" {
			c.JSON(http.StatusBadRequest, EvalResponse{
				Success: false,
				Error:   "either a program or a rule_id is required",
			})
			return
		}
		stored, err := h.ruleDAO.GetProgram(ruleID)
		if err != nil {
			c.JSON(http.StatusInternalServerError, EvalResponse{
				Success: false,
				Error:   err.Error(),
			})
			return
		}
		if stored == nil {
			c.JSON(http.StatusNotFound, EvalResponse{
				Success: false,
				Error:   "no compiled program on record for rule " + ruleID,
			})
			return
		}
		program = json.RawMessage(stored.Program)
	}

	targets := h.resolveTargets(req.WorkerID)
	if len(targets) == 0 {
		c.JSON(http.StatusServiceUnavailable, EvalResponse{
			Success: false,
			Error:   "no online worker to evaluate the program on",
		})
		return
	}

	response, err := h.registry.EvalRuleProgram(c.Request.Context(), targets[0], &worker.RuleProgramEvalRequest{
		Program: program,
		Env:     req.Env,
	})
	if err != nil {
		c.JSON(http.StatusBadGateway, EvalResponse{
			Success: false,
			Error:   err.Error(),
		})
		return
	}
	c.JSON(http.StatusOK, EvalResponse{
		Success:  true,
		Matched:  response.Matched,
		WorkerID: targets[0],
	})
}

// List returns the compiled rule programs on record.
//
// Route: GET /api/v1/rules/programs.
func (h *RuleProgramHandlers) List(c *gin.Context) {
	programs, err := h.ruleDAO.ListPrograms()
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{
		"success": true,
		"total":   len(programs),
		"items":   programs,
	})
}

// Get returns the compiled program for one rule.
//
// Route: GET /api/v1/rules/programs/:rule_id.
func (h *RuleProgramHandlers) Get(c *gin.Context) {
	ruleID := c.Param("rule_id")
	program, err := h.ruleDAO.GetProgram(ruleID)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	if program == nil {
		c.JSON(http.StatusNotFound, gin.H{
			"success": false,
			"error":   "no compiled program on record for rule " + ruleID,
		})
		return
	}
	c.JSON(http.StatusOK, program)
}

// Status reports how many programs each edge holds.
//
// Route: GET /api/v1/rules/programs/status.
//
// The assignment is "fire and forget" by design — the control plane does not
// wait for the edge to acknowledge — so the only way to confirm that a
// program landed is to ask the edges. This endpoint is that check.
func (h *RuleProgramHandlers) Status(c *gin.Context) {
	targets := h.resolveTargets(c.Query("worker_id"))
	if len(targets) == 0 {
		c.JSON(http.StatusOK, gin.H{
			"success": true,
			"workers": map[string]any{},
			"total":   0,
		})
		return
	}

	counts := make(map[string]int, len(targets))
	failures := make(map[string]string, len(targets))
	for _, workerID := range targets {
		count, err := h.registry.GetWorkerProgramCount(c.Request.Context(), workerID)
		if err != nil {
			failures[workerID] = err.Error()
			continue
		}
		counts[workerID] = count
	}
	c.JSON(http.StatusOK, gin.H{
		"success":  true,
		"workers":  counts,
		"failures": failures,
		"total":    len(counts),
	})
}

// resolveTargets returns the edges to act on.
//
// An explicit worker id selects that edge alone. Otherwise every online edge
// is selected: a rule is not tied to one edge, and the edges that serve the
// rule's cameras are the ones that need it.
//
// @param workerID - the requested edge, or empty for "all online".
// @return the edge ids.
func (h *RuleProgramHandlers) resolveTargets(workerID string) []string {
	if workerID != "" {
		return []string{workerID}
	}
	workers := h.registry.ListWorkers()
	targets := make([]string, 0, len(workers))
	for _, w := range workers {
		if w.Status == worker.StatusOffline {
			continue
		}
		targets = append(targets, w.ID)
	}
	return targets
}
