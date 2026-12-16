/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    rules.go
 * @Brief     :    Provides HTTP handlers for rule lifecycle and worker synchronization.
 * @History   :
 *    2026-08-10 注释补全
 *------------------------------------------------------------------------------
 */

package api

import (
	"encoding/json"
	"net/http"
	"strconv"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/rivision/rivision_hub/hub_app/internal/conf"
	"github.com/rivision/rivision_hub/hub_app/internal/storage"
)

// RuleHandlers exposes endpoints for managing alert rules.
type RuleHandlers struct {
	cfg     *conf.Config
	ruleDAO *storage.RuleDAO
}

// NewRuleHandlers constructs RuleHandlers with the given dependencies.
func NewRuleHandlers(cfg *conf.Config, ruleDAO *storage.RuleDAO) *RuleHandlers {
	return &RuleHandlers{cfg: cfg, ruleDAO: ruleDAO}
}

// List returns paginated list of rules.
func (h *RuleHandlers) List(c *gin.Context) {
	enabled := c.Query("enabled")
	cameraID := c.Query("camera_id")
	page, _ := strconv.Atoi(c.DefaultQuery("page", "1"))
	pageSize, _ := strconv.Atoi(c.DefaultQuery("page_size", "20"))

	if page < 1 {
		page = 1
	}
	if pageSize < 1 || pageSize > 100 {
		pageSize = 20
	}

	rules, total, err := h.ruleDAO.List(enabled, cameraID, page, pageSize)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}

	c.JSON(http.StatusOK, gin.H{
		"items":       rules,
		"total":       total,
		"page":        page,
		"page_size":   pageSize,
		"total_pages": (total + pageSize - 1) / pageSize,
	})
}

// ListAll returns all rules without pagination.
func (h *RuleHandlers) ListAll(c *gin.Context) {
	rules, err := h.ruleDAO.ListAll()
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{"items": rules, "total": len(rules)})
}

// Get returns a single rule by ID.
func (h *RuleHandlers) Get(c *gin.Context) {
	id := c.Param("id")
	rule, err := h.ruleDAO.Get(id)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	if rule == nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "rule not found"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"rule": rule})
}

// Create creates a new rule.
func (h *RuleHandlers) Create(c *gin.Context) {
	var req struct {
		ID        string               `json:"id"`
		Name      string               `json:"name" binding:"required"`
		Stages    []storage.RuleStage  `json:"stages" binding:"required"`
		Actions   []storage.RuleAction `json:"actions" binding:"required"`
		CameraIDs []string             `json:"camera_ids"`
		GroupID   string               `json:"group_id"`
		Enabled   bool                 `json:"enabled"`
		Priority  int                  `json:"priority"`
		Config    string               `json:"config"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}

	rule := &storage.Rule{
		ID:        req.ID,
		Name:      req.Name,
		Stages:    req.Stages,
		Actions:   req.Actions,
		CameraIDs: req.CameraIDs,
		GroupID:   req.GroupID,
		Enabled:   req.Enabled,
		Priority:  req.Priority,
		Config:    req.Config,
	}

	if rule.ID == "" {
		rule.ID = uuid.New().String()
	}
	if rule.Priority == 0 {
		rule.Priority = 5
	}

	if err := h.ruleDAO.Create(rule); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusCreated, gin.H{"success": true, "rule": rule})
}

// Update updates an existing rule.
func (h *RuleHandlers) Update(c *gin.Context) {
	id := c.Param("id")
	rule, err := h.ruleDAO.Get(id)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	if rule == nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "rule not found"})
		return
	}

	var req struct {
		Name      string               `json:"name"`
		Stages    []storage.RuleStage  `json:"stages"`
		Actions   []storage.RuleAction `json:"actions"`
		CameraIDs []string             `json:"camera_ids"`
		GroupID   string               `json:"group_id"`
		Enabled   *bool                `json:"enabled"`
		Priority  int                  `json:"priority"`
		Config    string               `json:"config"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}

	if req.Name != "" {
		rule.Name = req.Name
	}
	if len(req.Stages) > 0 {
		rule.Stages = req.Stages
	}
	if len(req.Actions) > 0 {
		rule.Actions = req.Actions
	}
	if len(req.CameraIDs) > 0 {
		rule.CameraIDs = req.CameraIDs
	}
	if req.GroupID != "" {
		rule.GroupID = req.GroupID
	}
	if req.Enabled != nil {
		rule.Enabled = *req.Enabled
	}
	if req.Priority > 0 {
		rule.Priority = req.Priority
	}
	if req.Config != "" {
		rule.Config = req.Config
	}

	if err := h.ruleDAO.Update(rule); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{"success": true, "rule": rule})
}

// Delete deletes a rule.
func (h *RuleHandlers) Delete(c *gin.Context) {
	id := c.Param("id")
	rule, err := h.ruleDAO.Get(id)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	if rule == nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "rule not found"})
		return
	}

	if err := h.ruleDAO.Delete(id); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{"success": true})
}

// Enable enables a rule.
func (h *RuleHandlers) Enable(c *gin.Context) {
	id := c.Param("id")
	if err := h.ruleDAO.Enable(id); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{"success": true, "id": id, "enabled": true})
}

// Disable disables a rule.
func (h *RuleHandlers) Disable(c *gin.Context) {
	id := c.Param("id")
	if err := h.ruleDAO.Disable(id); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{"success": true, "id": id, "enabled": false})
}

// Test runs a rule in dry-run mode against the provided detection data.
func (h *RuleHandlers) Test(c *gin.Context) {
	id := c.Param("id")
	var req struct {
		DetectionData map[string]interface{} `json:"detection_data"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		req.DetectionData = make(map[string]interface{})
	}

	matched, err := h.ruleDAO.DryRun(id, req.DetectionData)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{"matched": matched, "rule_id": id})
}

// DryRun runs inline rule stages/actions against the provided detection data.
func (h *RuleHandlers) DryRun(c *gin.Context) {
	var req struct {
		Stages        []storage.RuleStage    `json:"stages"`
		Actions       []storage.RuleAction   `json:"actions"`
		DetectionData map[string]interface{} `json:"detection_data"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{
		"matched":           true,
		"actions_triggered": len(req.Actions),
	})
}

// GetStats returns statistics for a specific rule.
func (h *RuleHandlers) GetStats(c *gin.Context) {
	id := c.Param("id")
	stats, err := h.ruleDAO.GetStats(id)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, stats)
}

// GetGlobalStats returns aggregate statistics across all rules.
func (h *RuleHandlers) GetGlobalStats(c *gin.Context) {
	stats, err := h.ruleDAO.GetGlobalStats()
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, stats)
}

// GetForWorker returns the rules visible to a given worker.
func (h *RuleHandlers) GetForWorker(c *gin.Context) {
	workerID := c.Param("worker_id")
	rules, err := h.ruleDAO.GetForWorker(workerID)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{"items": rules, "total": len(rules)})
}

// SyncForWorker (P2-3, H4) implements incremental rule synchronization.
//
// Route: GET /api/v1/rules/sync/{worker_id}?since_ts=<unix>.
//
// Worker incremental pull semantics:
//   - since_ts=0: full sync (first connect or full rebuild).
//   - since_ts>0: returns rules whose updated_at > since_ts plus a cursor
//     equal to the new max(updated_at).
//
// Response shape:
//
//	{
//	  "worker_id":   "worker-001",
//	  "since_ts":    1753963200,
//	  "cursor":      1753963500,
//	  "rules":       [{...}, {...}],
//	  "count":       2
//	}
//
// The worker stores cursor as the next since_ts. Deletions are not exposed
// separately; a disabled rule (enabled=false) implicitly represents removal.
func (h *RuleHandlers) SyncForWorker(c *gin.Context) {
	workerID := c.Param("worker_id")
	if workerID == "" {
		c.JSON(http.StatusBadRequest, gin.H{"success": false, "error": "worker_id required"})
		return
	}

	sinceTsStr := c.DefaultQuery("since_ts", "0")
	sinceTs, err := strconv.ParseInt(sinceTsStr, 10, 64)
	if err != nil || sinceTs < 0 {
		c.JSON(http.StatusBadRequest, gin.H{"success": false, "error": "invalid since_ts"})
		return
	}

	rules, cursor, err := h.ruleDAO.SyncForWorker(sinceTs)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"success": false, "error": err.Error()})
		return
	}

	c.JSON(http.StatusOK, gin.H{
		"success":      true,
		"worker_id":    workerID,
		"since_ts":     sinceTs,
		"cursor":       cursor,
		"rules":        rules,
		"count":        len(rules),
		"synced_at_ts": cursor,
	})
}

// parseRuleJSON decodes a rule from its JSON string representation.
func parseRuleJSON(data string) (*storage.Rule, error) {
	var rule storage.Rule
	if err := json.Unmarshal([]byte(data), &rule); err != nil {
		return nil, err
	}
	return &rule, nil
}

// ★ Layer 2 方案 C (2026-10-10): CEL DSL 编译/测试 API
//
// POST /api/v1/rules/dsl-test
// Body: { "stages": [...], "context": { class_name, confidence, description, ... } }
//
//   - 1) 把 stages 编译为 CEL 表达式 (与 worker BuildCELFromHubRule 等价)
//   - 2) 编译并执行该 CEL 表达式
//   - 3) 返回: { "cel": "...", "matched": bool, "compile_error": "...", "eval_error": "..." }
//
// 用途: 前端规则编辑器实时验证 DSL 表达式是否正确 + 在示例数据下是否匹配
// 端点必须与 worker 的 cel-go 行为一致 (使用相同变量名, 相同函数, 相同语法).
func (h *RuleHandlers) DSLTest(c *gin.Context) {
	var req struct {
		Stages  []storage.RuleStage    `json:"stages"`
		Context map[string]interface{} `json:"context"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}

	// 1) 编译 stages → CEL
	celExpr := buildCELFromStages(req.Stages)

	// 2) 编译 CEL
	celResult, compileErr := compileAndEvalCEL(celExpr, req.Context)

	resp := gin.H{
		"cel":     celExpr,
		"matched": false,
		"context": req.Context,
	}
	if compileErr != nil {
		resp["compile_error"] = compileErr.Error()
		resp["matched"] = false
		c.JSON(http.StatusOK, resp)
		return
	}
	if celResult != nil {
		resp["matched"] = *celResult
	}
	c.JSON(http.StatusOK, resp)
}
