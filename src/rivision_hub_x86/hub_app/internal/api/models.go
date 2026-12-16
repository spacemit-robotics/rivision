/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    models.go
 * @Brief     :    Provides HTTP handlers for AI model management, loading and worker assignment.
 * @History   :
 *    2026-08-10 注释补全
 *------------------------------------------------------------------------------
 */

package api

import (
	"net/http"
	"strconv"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/rivision/rivision_hub/hub_app/internal/conf"
	"github.com/rivision/rivision_hub/hub_app/internal/storage"
	"github.com/rivision/rivision_hub/hub_app/pkg/worker"
)

// ModelHandlers exposes endpoints for managing AI models.
//
// 方案 C：注入 registry 用于 ListDiscovered 把 admin 视角 + worker 视角 union。
type ModelHandlers struct {
	cfg      *conf.Config
	modelDAO *storage.ModelDAO
	registry *worker.Registry
}

// NewModelHandlers constructs ModelHandlers with the given dependencies.
//
// registry 可为 nil：仅在 ListDiscovered 调用时需要。保持向后兼容：
// 老调用方不传也能跑，ListDiscovered 在 nil 时返回 503。
func NewModelHandlers(cfg *conf.Config, modelDAO *storage.ModelDAO, registry *worker.Registry) *ModelHandlers {
	return &ModelHandlers{cfg: cfg, modelDAO: modelDAO, registry: registry}
}

// List returns paginated list of models.
func (h *ModelHandlers) List(c *gin.Context) {
	category := c.Query("category")
	status := c.Query("status")
	page, _ := strconv.Atoi(c.DefaultQuery("page", "1"))
	pageSize, _ := strconv.Atoi(c.DefaultQuery("page_size", "20"))

	if page < 1 {
		page = 1
	}
	if pageSize < 1 || pageSize > 100 {
		pageSize = 20
	}

	models, total, err := h.modelDAO.List(category, status, page, pageSize)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}

	c.JSON(http.StatusOK, gin.H{
		"items":       models,
		"total":       total,
		"page":        page,
		"page_size":   pageSize,
		"total_pages": (total + pageSize - 1) / pageSize,
	})
}

// ListAll returns all models without pagination.
func (h *ModelHandlers) ListAll(c *gin.Context) {
	models, err := h.modelDAO.ListAll()
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{"items": models, "total": len(models)})
}

// Get returns a single model by ID.
func (h *ModelHandlers) Get(c *gin.Context) {
	id := c.Param("id")
	model, err := h.modelDAO.Get(id)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	if model == nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "model not found"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"model": model})
}

// Create creates a new model.
func (h *ModelHandlers) Create(c *gin.Context) {
	var req struct {
		ID          string `json:"id"`
		Name        string `json:"name" binding:"required"`
		Category    string `json:"category" binding:"required"`
		TaskType    string `json:"task_type" binding:"required"`
		Version     string `json:"version"`
		FilePath    string `json:"file_path"`
		SizeMB      int64  `json:"size_mb"`
		Priority    int    `json:"priority"`
		NPURequired int    `json:"npu_required"`
		MemoryMB    int64  `json:"memory_mb"`
		Config      string `json:"config"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}

	model := &storage.Model{
		ID:          req.ID,
		Name:        req.Name,
		Category:    req.Category,
		TaskType:    req.TaskType,
		Version:     req.Version,
		FilePath:    req.FilePath,
		SizeMB:      req.SizeMB,
		Priority:    req.Priority,
		NPURequired: req.NPURequired,
		MemoryMB:    req.MemoryMB,
		Config:      req.Config,
	}

	if err := h.modelDAO.Create(model); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusCreated, gin.H{"success": true, "model": model})
}

// Update updates an existing model.
func (h *ModelHandlers) Update(c *gin.Context) {
	id := c.Param("id")
	model, err := h.modelDAO.Get(id)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	if model == nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "model not found"})
		return
	}

	var req struct {
		Name        string `json:"name"`
		Category    string `json:"category"`
		TaskType    string `json:"task_type"`
		Version     string `json:"version"`
		FilePath    string `json:"file_path"`
		SizeMB      int64  `json:"size_mb"`
		Priority    int    `json:"priority"`
		NPURequired int    `json:"npu_required"`
		MemoryMB    int64  `json:"memory_mb"`
		Config      string `json:"config"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}

	if req.Name != "" {
		model.Name = req.Name
	}
	if req.Category != "" {
		model.Category = req.Category
	}
	if req.TaskType != "" {
		model.TaskType = req.TaskType
	}
	if req.Version != "" {
		model.Version = req.Version
	}
	if req.FilePath != "" {
		model.FilePath = req.FilePath
	}
	if req.SizeMB > 0 {
		model.SizeMB = req.SizeMB
	}
	if req.Priority > 0 {
		model.Priority = req.Priority
	}
	if req.NPURequired > 0 {
		model.NPURequired = req.NPURequired
	}
	if req.MemoryMB > 0 {
		model.MemoryMB = req.MemoryMB
	}
	if req.Config != "" {
		model.Config = req.Config
	}

	if err := h.modelDAO.Update(model); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{"success": true, "model": model})
}

// Delete deletes a model.
func (h *ModelHandlers) Delete(c *gin.Context) {
	id := c.Param("id")
	model, err := h.modelDAO.Get(id)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	if model == nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "model not found"})
		return
	}

	if err := h.modelDAO.Delete(id); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{"success": true})
}

// GetConfig returns the configuration blob for a model.
func (h *ModelHandlers) GetConfig(c *gin.Context) {
	id := c.Param("id")
	model, err := h.modelDAO.Get(id)
	if err != nil || model == nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "model not found"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"config": model.Config})
}

// UpdateConfig updates the configuration blob for a model.
func (h *ModelHandlers) UpdateConfig(c *gin.Context) {
	id := c.Param("id")
	var req struct {
		Config string `json:"config" binding:"required"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}

	if err := h.modelDAO.UpdateConfig(id, req.Config); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{"success": true})
}

// GetStats returns model statistics.
func (h *ModelHandlers) GetStats(c *gin.Context) {
	stats, err := h.modelDAO.GetStats()
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, stats)
}

// GetResourceUsage returns NPU resource usage per worker.
func (h *ModelHandlers) GetResourceUsage(c *gin.Context) {
	usage, err := h.modelDAO.GetResourceUsage()
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{"usage": usage})
}

// Load assigns a model to a worker and marks it as loading.
func (h *ModelHandlers) Load(c *gin.Context) {
	id := c.Param("id")
	model, err := h.modelDAO.Get(id)
	if err != nil || model == nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "model not found"})
		return
	}

	var req struct {
		WorkerID string `json:"worker_id"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}

	if req.WorkerID == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "worker_id required"})
		return
	}

	if err := h.modelDAO.AssignWorker(id, req.WorkerID); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}

	if err := h.modelDAO.UpdateStatus(id, "loading"); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}

	c.JSON(http.StatusOK, gin.H{
		"success":   true,
		"model_id":  id,
		"worker_id": req.WorkerID,
		"status":    "loading",
	})
}

// Unload unassigns a model from a worker and marks it as unloaded.
func (h *ModelHandlers) Unload(c *gin.Context) {
	id := c.Param("id")
	var req struct {
		WorkerID string `json:"worker_id"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}

	if req.WorkerID != "" {
		if err := h.modelDAO.UnassignWorker(id, req.WorkerID); err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
	}

	if err := h.modelDAO.UpdateStatus(id, "unloaded"); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}

	c.JSON(http.StatusOK, gin.H{
		"success":   true,
		"model_id":  id,
		"worker_id": req.WorkerID,
		"status":    "unloaded",
	})
}

// AssignWorker assigns a model to a worker.
func (h *ModelHandlers) AssignWorker(c *gin.Context) {
	id := c.Param("id")
	var req struct {
		WorkerID string `json:"worker_id" binding:"required"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}

	if err := h.modelDAO.AssignWorker(id, req.WorkerID); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{"success": true, "model_id": id, "worker_id": req.WorkerID})
}

// UnassignWorker removes a model from a worker.
func (h *ModelHandlers) UnassignWorker(c *gin.Context) {
	id := c.Param("id")
	workerID := c.Param("workerId")

	if err := h.modelDAO.UnassignWorker(id, workerID); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{"success": true})
}

// ListWorkers returns workers assigned to a model.
func (h *ModelHandlers) ListWorkers(c *gin.Context) {
	id := c.Param("id")
	workers, err := h.modelDAO.ListWorkers(id)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{"workers": workers, "total": len(workers)})
}

// =============================================================================
// 方案 C — 真正的"最优"实现：union 由后端做，1 次 HTTP 完成
// =============================================================================

// DiscoveredModel 是 /api/v1/models/discovered 返回的 union 模型条目。
//
// `source` 标识该条目由哪一侧产生：
//   - "admin"   — 管理员通过 models 表 CRUD 添加（category/file_path/size 等完整字段）
//   - "worker"  — Worker 注册时 ModelConfigs 上报 (worker 视角)
//   - "both"    — 两侧都有，按 admin 优先 + worker.worker_ids 合并
//
// ⚠️ 重要语义：worker 模型 status 永远为 "unloaded"。
// 当前 Hub 不知道 worker 上每个模型的运行时加载状态——worker 只在 Register 时
// 上报了静态 ModelConfigs，没有上报"这个模型现在是否已加载/在跑"。
// 如果要支持 worker 视角的实时 status，需要 Worker 在 model load/unload 时
// 主动 POST 上报（走 /api/v1/worker-events，type=model_loaded/unloaded）。
// 在那之前，worker-only 模型视为"已发现但未加载"。
type DiscoveredModel struct {
	ID          string   `json:"id"`
	Name        string   `json:"name"`
	DisplayName string   `json:"display_name"`
	Category    string   `json:"category"`
	TaskType    string   `json:"task_type"`
	Source      string   `json:"source"` // "admin" | "worker" | "both"
	WorkerIDs   []string `json:"worker_ids"`
	Status      string   `json:"status"`
	FilePath    string   `json:"file_path,omitempty"`
	FileSize    int64    `json:"file_size,omitempty"`
	Version     string   `json:"version,omitempty"`
	NPUUsage    int      `json:"npu_usage,omitempty"`
	UpdatedAt   string   `json:"updated_at,omitempty"`
}

// ListDiscovered 一次性返回所有"被发现的模型"——后端 union admin 视角 +
// worker 视角，避免前端 N+1 请求。
//
// 算法：
//   1. 读 admin models 表 → 全部标 source=admin，worker_ids 来自 DAO
//   2. 遍历所有在线 worker，收集每个 worker.ModelConfigs (含 type/model_id/enabled/threshold/...)
//      - 已存在 admin 的 model_id：把 worker.ID 加入 worker_ids，source 升级为 both
//      - 不存在的：新建一条 source=worker 的条目
//   3. 老 worker（仅传 Models []string）：当 ModelConfigs 为空时用 Models 兜底
//
// 一次性返回 total + models，前端无需再 union。
func (h *ModelHandlers) ListDiscovered(c *gin.Context) {
	if h.registry == nil {
		// 老调用方（无 registry 注入）→ 返回 503 让前端知道这是"未配置"
		c.JSON(http.StatusServiceUnavailable, gin.H{
			"error": "registry not wired; ListDiscovered unavailable",
		})
		return
	}
	// 1. admin 视角
	adminModels, err := h.modelDAO.ListAll()
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}

	// 一次性查 admin 视角的所有 model→worker 分配（来自 model_workers 表）
	// 模型.worker_ids 在 admin 视角下 = 模型被分配到哪些 worker (不一定真在跑)
	adminAssignments, err := h.modelDAO.ListAllWorkerAssignments()
	if err != nil {
		// 不致命，admin 视角下 worker_ids 留空，worker 视角下再补
		adminAssignments = map[string][]string{}
	}

	type entry struct {
		model   DiscoveredModel
		seen    bool
		adminOK bool
	}
	byID := make(map[string]*entry)

	for _, m := range adminModels {
		// ⚠️ Model 结构体没有 DisplayName 字段，用 Name 兜底
		displayName := m.Name
		// ⚠️ Model.UpdatedAt 是 int64 (Unix 时间戳)，前端需要 ISO 字符串
		updatedAt := ""
		if m.UpdatedAt > 0 {
			updatedAt = time.Unix(m.UpdatedAt, 0).UTC().Format(time.RFC3339)
		}
		byID[m.ID] = &entry{
			model: DiscoveredModel{
				ID:          m.ID,
				Name:        m.Name,
				DisplayName: displayName,
				Category:    m.Category,
				TaskType:    m.TaskType,
				Source:      "admin",
				Status:      m.Status,
				FilePath:    m.FilePath,
				FileSize:    m.SizeMB * 1024 * 1024, // MB → Bytes
				Version:     m.Version,
				NPUUsage:    m.NPURequired,
				WorkerIDs:   adminAssignments[m.ID],
				UpdatedAt:   updatedAt,
			},
			seen:    true,
			adminOK: true,
		}
	}

	// 2. worker 视角（merge）
	workers := h.registry.ListWorkers()
	for _, w := range workers {
		// 优先使用 ModelConfigs (worker 注册时上报的完整配置)
		if len(w.ModelConfigs) > 0 {
			for _, mc := range w.ModelConfigs {
				if mc.ModelID == "" {
					continue
				}
				if existing, ok := byID[mc.ModelID]; ok {
					// admin 已有 → 把 worker 加入 worker_ids，source 升级
					if !containsStr(existing.model.WorkerIDs, w.ID) {
						existing.model.WorkerIDs = append(existing.model.WorkerIDs, w.ID)
					}
					existing.model.Source = "both"
				} else {
					byID[mc.ModelID] = &entry{
						model: DiscoveredModel{
							ID:          mc.ModelID,
							Name:        mc.ModelID,
							DisplayName: mc.ModelID,
							Category:    mc.Type,
							TaskType:    mc.Type,
							Source:      "worker",
							// ⚠️ Hub 不知道 worker 是否真在跑这个模型，标 unloaded
							Status:    "unloaded",
							WorkerIDs: []string{w.ID},
						},
						seen: true,
					}
				}
			}
		} else if len(w.Models) > 0 {
			// 老 worker 兜底：只有 Models []string 时，全部视为 detection
			for _, mid := range w.Models {
				if mid == "" {
					continue
				}
				if existing, ok := byID[mid]; ok {
					if !containsStr(existing.model.WorkerIDs, w.ID) {
						existing.model.WorkerIDs = append(existing.model.WorkerIDs, w.ID)
					}
					existing.model.Source = "both"
				} else {
					byID[mid] = &entry{
						model: DiscoveredModel{
							ID:          mid,
							Name:        mid,
							DisplayName: mid,
							Category:    "detection",
							TaskType:    "detection",
							Source:      "worker",
							Status:      "unloaded",
							WorkerIDs:   []string{w.ID},
						},
						seen: true,
					}
				}
			}
		}
	}

	out := make([]DiscoveredModel, 0, len(byID))
	for _, e := range byID {
		if !e.seen {
			continue
		}
		out = append(out, e.model)
	}

	c.JSON(http.StatusOK, gin.H{
		"items": out,
		"total": len(out),
	})
}

func containsStr(haystack []string, needle string) bool {
	for _, s := range haystack {
		if s == needle {
			return true
		}
	}
	return false
}
