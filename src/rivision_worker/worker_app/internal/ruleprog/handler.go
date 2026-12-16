// Package ruleprog exposes the edge rule-program interpreter over HTTP.
//
// The interpreter itself (`eval.go`) is deliberately dependency-free so it can
// build for riscv64 with nothing but the Go standard library. This file adds
// the transport: the endpoints the control plane calls to push a compiled
// rule program to the edge and to read back what the edge holds.
//
// ## Why the edge needs its own program store
//
// The retired design let the Hub compile rules into CEL and let the Worker
// compile the *same* rules into CEL again, from the same DSL, with two
// independent implementations that disagreed (see the package comment in
// `eval.go`). Under protocol v2 there is exactly **one** compiler — the
// control plane's AST compiler — and the edge receives the compiled program.
//
// That makes the edge the holder of a *versioned* program per rule. The store
// keeps the highest version it has been given, so a late-arriving older
// program cannot overwrite a newer one: the control plane retries, and a
// retry must not regress the edge.
//
// ## The fail-safe rule
//
// `Evaluate` never reports an error: a rule that cannot be evaluated does not
// match. The store follows the same rule — a program that fails to decode is
// **rejected** at the edge, and the previous version keeps running. Rejecting
// is the correct choice here, because unlike evaluation this is an *assignment*:
// the caller asked for a specific program, and silently installing a different
// one would be worse than refusing.
//
// @module worker_app/internal/ruleprog/handler
package ruleprog

import (
	"encoding/json"
	"fmt"
	"net/http"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
)

// ProtocolVersion is the Worker protocol version this endpoint speaks.
//
// The retired Worker spoke "v1", a scatter of REST endpoints with no shared
// payload shape. The program endpoints are the first surface of "v2", where
// the payload is the same JSON program the control plane produced.
const ProtocolVersion = "v2"

// AssignRequest is the control plane's assignment of a compiled rule program.
//
// The program is kept as raw JSON rather than a decoded struct so the edge
// stores **exactly** what it was given. A round-trip through the edge's Go
// struct would lose the difference between an int literal and a double
// literal, and that difference is exactly what the type map exists to
// preserve.
type AssignRequest struct {
	// RequestID is the idempotency key. The control plane retries
	// assignments; a repeat of the same request must not fail.
	RequestID string `json:"request_id"`
	// RuleID is the rule the program belongs to.
	RuleID string `json:"rule_id"`
	// Version is the program version. The edge keeps the highest version it
	// has been given.
	Version int64 `json:"version"`
	// Program is the compiled program, in the wire format the control plane's
	// `encodeProgram` produces.
	Program json.RawMessage `json:"program"`
}

// AssignResponse is the edge's answer to an assignment.
type AssignResponse struct {
	Success bool   `json:"success"`
	RuleID  string `json:"rule_id"`
	Version int64  `json:"version"`
	// Stored is true when this assignment replaced the edge's copy.
	// False means the edge already held an equal-or-newer version.
	Stored bool `json:"stored"`
	// Error describes why the assignment was refused. Empty on success.
	Error string `json:"error,omitempty"`
}

// EvalRequest asks the edge to evaluate a program against an environment.
//
// The program is supplied per request rather than referenced by rule id so
// the control plane can preview a rule **before** assigning it — the preview
// and the running rule then run on the same interpreter, which is what makes
// a preview trustworthy.
type EvalRequest struct {
	// Program is the compiled program to evaluate.
	Program json.RawMessage `json:"program"`
	// Env is the evaluation environment: field name to value.
	Env map[string]any `json:"env"`
}

// EvalResponse is the edge's verdict.
type EvalResponse struct {
	// Matched is the verdict. A program that cannot be evaluated does not
	// match.
	Matched bool `json:"matched"`
	// ProgramError describes why the program could not be decoded. A
	// malformed program is a caller error, so this is reported rather than
	// folded into "did not match".
	ProgramError string `json:"program_error,omitempty"`
}

// StoredProgram is one program the edge holds.
type StoredProgram struct {
	RuleID  string `json:"rule_id"`
	Version int64  `json:"version"`
	// Program is the raw JSON the control plane sent.
	Program json.RawMessage `json:"program"`
	// EnvTypes is the declared type map, extracted for inspection. The edge
	// evaluates from the program itself; this copy exists so an operator can
	// see what the edge believes the program's types are.
	EnvTypes map[string]EnvType `json:"env_types"`
	// UpdatedAtMs is when the edge accepted this program.
	UpdatedAtMs int64 `json:"updated_at_ms"`
}

// ProgramStore holds the programs the edge runs, one per rule.
//
// The store is safe for concurrent use: the control plane may assign while
// the alarm path evaluates.
type ProgramStore struct {
	mu       sync.RWMutex
	programs map[string]StoredProgram
}

// NewProgramStore creates an empty store.
func NewProgramStore() *ProgramStore {
	return &ProgramStore{programs: make(map[string]StoredProgram)}
}

// Assign installs a program for a rule.
//
// The assignment is refused when the program does not decode, and refused
// when the edge already holds a newer version. In both cases the edge keeps
// what it has.
//
// @param request - the assignment.
// @return the stored program, whether it was stored, and an error when the
//
//	assignment was refused.
func (s *ProgramStore) Assign(request AssignRequest) (StoredProgram, bool, error) {
	if request.RuleID == "" {
		return StoredProgram{}, false, fmt.Errorf("rule_id is required")
	}
	if len(request.Program) == 0 {
		return StoredProgram{}, false, fmt.Errorf("program is required")
	}
	program, err := DecodeProgram(request.Program)
	if err != nil {
		return StoredProgram{}, false, err
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	existing, found := s.programs[request.RuleID]
	if found && existing.Version > request.Version {
		// A late-arriving older program must not regress the edge.
		return existing, false, nil
	}
	if found && existing.Version == request.Version {
		// Same version: idempotent. The control plane retries assignments,
		// and a retry must not fail.
		return existing, false, nil
	}

	stored := StoredProgram{
		RuleID:      request.RuleID,
		Version:     request.Version,
		Program:     append(json.RawMessage(nil), request.Program...),
		EnvTypes:    program.EnvTypes,
		UpdatedAtMs: time.Now().UnixMilli(),
	}
	s.programs[request.RuleID] = stored
	return stored, true, nil
}

// Get returns the program the edge holds for a rule.
//
// @param ruleID - the rule id.
// @return the stored program, and whether the edge holds one.
func (s *ProgramStore) Get(ruleID string) (StoredProgram, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	stored, found := s.programs[ruleID]
	return stored, found
}

// List returns every program the edge holds, ordered by rule id.
//
// @return the stored programs.
func (s *ProgramStore) List() []StoredProgram {
	s.mu.RLock()
	defer s.mu.RUnlock()
	list := make([]StoredProgram, 0, len(s.programs))
	for _, stored := range s.programs {
		list = append(list, stored)
	}
	sortByRuleID(list)
	return list
}

// Count returns how many programs the edge holds.
//
// @return the count.
func (s *ProgramStore) Count() int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return len(s.programs)
}

// Handler serves the rule-program endpoints.
type Handler struct {
	store *ProgramStore
}

// NewHandler creates a handler over a store.
//
// @param store - the program store. A nil store creates an empty one.
func NewHandler(store *ProgramStore) *Handler {
	if store == nil {
		store = NewProgramStore()
	}
	return &Handler{store: store}
}

// Store returns the handler's store, so the alarm path can read the programs
// the control plane assigned.
//
// @return the store.
func (h *Handler) Store() *ProgramStore {
	return h.store
}

// HandleEval evaluates a program against an environment.
//
// Route: POST /api/v1/rules/eval.
//
// A program that does not decode is a caller error and is reported as
// `400` with the reason. A program that decodes but does not match is a
// normal `200` with `matched: false`.
func (h *Handler) HandleEval(c *gin.Context) {
	var request EvalRequest
	if err := c.ShouldBindJSON(&request); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{
			"success": false,
			"error":   "invalid request body: " + err.Error(),
		})
		return
	}
	if len(request.Program) == 0 {
		c.JSON(http.StatusBadRequest, gin.H{
			"success": false,
			"error":   "program is required",
		})
		return
	}
	program, err := DecodeProgram(request.Program)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{
			"success":       false,
			"error":         err.Error(),
			"program_error": err.Error(),
		})
		return
	}
	c.JSON(http.StatusOK, EvalResponse{
		Matched: Evaluate(program, Env(request.Env)),
	})
}

// HandleAssign installs a compiled rule program on the edge.
//
// Route: POST /api/v1/rules/program.
//
// The response reports whether the program was stored. A refusal (a program
// that does not decode, or one older than what the edge holds) is a `200`
// with `stored: false` and an `error` describing why — the caller learns the
// outcome either way, and the edge keeps running what it has.
func (h *Handler) HandleAssign(c *gin.Context) {
	var request AssignRequest
	if err := c.ShouldBindJSON(&request); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{
			"success": false,
			"error":   "invalid request body: " + err.Error(),
		})
		return
	}
	stored, wasStored, err := h.store.Assign(request)
	if err != nil {
		c.JSON(http.StatusBadRequest, AssignResponse{
			Success: false,
			RuleID:  request.RuleID,
			Version: request.Version,
			Stored:  false,
			Error:   err.Error(),
		})
		return
	}
	response := AssignResponse{
		Success: true,
		RuleID:  stored.RuleID,
		Version: stored.Version,
		Stored:  wasStored,
	}
	if !wasStored {
		response.Error = "the edge already holds an equal or newer version of this rule"
	}
	c.JSON(http.StatusOK, response)
}

// HandleList returns the programs the edge holds.
//
// Route: GET /api/v1/rules/programs.
func (h *Handler) HandleList(c *gin.Context) {
	list := h.store.List()
	c.JSON(http.StatusOK, gin.H{
		"success": true,
		"total":   len(list),
		"items":   list,
	})
}

// HandleGet returns the program the edge holds for one rule.
//
// Route: GET /api/v1/rules/programs/:rule_id.
func (h *Handler) HandleGet(c *gin.Context) {
	ruleID := c.Param("rule_id")
	stored, found := h.store.Get(ruleID)
	if !found {
		c.JSON(http.StatusNotFound, gin.H{
			"success": false,
			"error":   "no program assigned for rule " + ruleID,
		})
		return
	}
	c.JSON(http.StatusOK, stored)
}

// HandleCount returns how many programs the edge holds.
//
// Route: GET /api/v1/rules/programs/count.
//
// The control plane uses this to check that an assignment actually landed on
// the edge, which is the one thing a fire-and-forget assignment cannot
// report by itself.
func (h *Handler) HandleCount(c *gin.Context) {
	c.JSON(http.StatusOK, gin.H{
		"success": true,
		"total":   h.store.Count(),
	})
}

// sortByRuleID orders programs by rule id, so the listing is stable.
func sortByRuleID(list []StoredProgram) {
	for i := 1; i < len(list); i++ {
		for j := i; j > 0 && list[j].RuleID < list[j-1].RuleID; j-- {
			list[j], list[j-1] = list[j-1], list[j]
		}
	}
}
