/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    model.go
 * @Brief     :    AI model and worker assignment storage access object.
 * @History   :
 *    2026-08-10 注释补全
 *------------------------------------------------------------------------------
 */

package storage

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"time"
)

// Model represents an AI model in the database
type Model struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Category    string `json:"category"`
	TaskType    string `json:"task_type"`
	Version     string `json:"version"`
	FilePath    string `json:"file_path"`
	SizeMB      int64  `json:"size_mb"`
	Status      string `json:"status"`
	Priority    int    `json:"priority"`
	NPURequired int    `json:"npu_required"`
	MemoryMB    int64  `json:"memory_mb"`
	Config      string `json:"config"`
	CreatedAt   int64  `json:"created_at"`
	UpdatedAt   int64  `json:"updated_at"`
}

// ModelWorker represents the assignment of a model to a worker
type ModelWorker struct {
	ModelID  string  `json:"model_id"`
	WorkerID string  `json:"worker_id"`
	LoadedAt int64   `json:"loaded_at"`
	GPUUsage float64 `json:"gpu_usage"`
	NPUUsage float64 `json:"npu_usage"`
	MemUsage int64   `json:"mem_usage"`
}

// ModelStats represents model statistics
type ModelStats struct {
	TotalModels   int            `json:"total_models"`
	LoadedModels  int            `json:"loaded_models"`
	TotalReplicas int            `json:"total_replicas"`
	NPUUsage      float64        `json:"npu_usage"`
	ByCategory    map[string]int `json:"by_category"`
}

// ModelDAO handles model database operations
type ModelDAO struct {
	db *DB
}

// NewModelDAO creates a new ModelDAO
func NewModelDAO(db *DB) *ModelDAO {
	return &ModelDAO{db: db}
}

// Init creates the models table
func (d *ModelDAO) Init() error {
	_, err := d.db.Exec(`
		CREATE TABLE IF NOT EXISTS models (
			id TEXT PRIMARY KEY,
			name TEXT NOT NULL,
			category TEXT NOT NULL,
			task_type TEXT NOT NULL,
			version TEXT DEFAULT '1.0',
			file_path TEXT,
			size_mb INTEGER DEFAULT 0,
			status TEXT DEFAULT 'unloaded',
			priority INTEGER DEFAULT 0,
			npu_required INTEGER DEFAULT 0,
			memory_mb INTEGER DEFAULT 0,
			config TEXT DEFAULT '{}',
			created_at INTEGER NOT NULL,
			updated_at INTEGER NOT NULL
		)`)
	if err != nil {
		return fmt.Errorf("create models table: %w", err)
	}

	_, err = d.db.Exec(`
		CREATE TABLE IF NOT EXISTS model_workers (
			model_id TEXT NOT NULL,
			worker_id TEXT NOT NULL,
			loaded_at INTEGER NOT NULL,
			gpu_usage REAL DEFAULT 0,
			npu_usage REAL DEFAULT 0,
			mem_usage INTEGER DEFAULT 0,
			PRIMARY KEY (model_id, worker_id),
			FOREIGN KEY (model_id) REFERENCES models(id)
		)`)
	if err != nil {
		return fmt.Errorf("create model_workers table: %w", err)
	}

	return nil
}

// List returns all models with optional filtering
func (d *ModelDAO) List(category, status string, page, pageSize int) ([]*Model, int, error) {
	query := "SELECT id, name, category, task_type, version, file_path, size_mb, status, priority, npu_required, memory_mb, config, created_at, updated_at FROM models WHERE 1=1"
	countQuery := "SELECT COUNT(*) FROM models WHERE 1=1"
	args := []interface{}{}

	if category != "" {
		query += " AND category = ?"
		countQuery += " AND category = ?"
		args = append(args, category)
	}
	if status != "" {
		query += " AND status = ?"
		countQuery += " AND status = ?"
		args = append(args, status)
	}

	var total int
	if err := d.db.QueryRow(countQuery, args...).Scan(&total); err != nil {
		return nil, 0, fmt.Errorf("count models: %w", err)
	}

	offset := (page - 1) * pageSize
	query += " ORDER BY priority DESC, created_at DESC LIMIT ? OFFSET ?"
	args = append(args, pageSize, offset)

	rows, err := d.db.Query(query, args...)
	if err != nil {
		return nil, 0, fmt.Errorf("query models: %w", err)
	}
	defer rows.Close()

	var models []*Model
	for rows.Next() {
		m := &Model{}
		if err := rows.Scan(&m.ID, &m.Name, &m.Category, &m.TaskType, &m.Version, &m.FilePath, &m.SizeMB, &m.Status, &m.Priority, &m.NPURequired, &m.MemoryMB, &m.Config, &m.CreatedAt, &m.UpdatedAt); err != nil {
			return nil, 0, fmt.Errorf("scan model: %w", err)
		}
		models = append(models, m)
	}

	return models, total, nil
}

// ListAll returns all models without pagination
func (d *ModelDAO) ListAll() ([]*Model, error) {
	rows, err := d.db.Query("SELECT id, name, category, task_type, version, file_path, size_mb, status, priority, npu_required, memory_mb, config, created_at, updated_at FROM models ORDER BY priority DESC")
	if err != nil {
		return nil, fmt.Errorf("query models: %w", err)
	}
	defer rows.Close()

	var models []*Model
	for rows.Next() {
		m := &Model{}
		if err := rows.Scan(&m.ID, &m.Name, &m.Category, &m.TaskType, &m.Version, &m.FilePath, &m.SizeMB, &m.Status, &m.Priority, &m.NPURequired, &m.MemoryMB, &m.Config, &m.CreatedAt, &m.UpdatedAt); err != nil {
			return nil, fmt.Errorf("scan model: %w", err)
		}
		models = append(models, m)
	}
	return models, nil
}

// Get returns a model by ID
func (d *ModelDAO) Get(id string) (*Model, error) {
	m := &Model{}
	err := d.db.QueryRow(`
		SELECT id, name, category, task_type, version, file_path, size_mb, status, priority, npu_required, memory_mb, config, created_at, updated_at 
		FROM models WHERE id = ?`, id).Scan(
		&m.ID, &m.Name, &m.Category, &m.TaskType, &m.Version, &m.FilePath, &m.SizeMB, &m.Status, &m.Priority, &m.NPURequired, &m.MemoryMB, &m.Config, &m.CreatedAt, &m.UpdatedAt)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("get model: %w", err)
	}
	return m, nil
}

// Create creates a new model
func (d *ModelDAO) Create(m *Model) error {
	now := time.Now().Unix()
	m.CreatedAt = now
	m.UpdatedAt = now
	if m.Status == "" {
		m.Status = "unloaded"
	}
	if m.Config == "" {
		m.Config = "{}"
	}

	_, err := d.db.Exec(`
		INSERT INTO models (id, name, category, task_type, version, file_path, size_mb, status, priority, npu_required, memory_mb, config, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		m.ID, m.Name, m.Category, m.TaskType, m.Version, m.FilePath, m.SizeMB, m.Status, m.Priority, m.NPURequired, m.MemoryMB, m.Config, m.CreatedAt, m.UpdatedAt)
	if err != nil {
		return fmt.Errorf("create model: %w", err)
	}
	return nil
}

// Update updates an existing model
func (d *ModelDAO) Update(m *Model) error {
	m.UpdatedAt = time.Now().Unix()
	_, err := d.db.Exec(`
		UPDATE models SET name=?, category=?, task_type=?, version=?, file_path=?, size_mb=?, status=?, priority=?, npu_required=?, memory_mb=?, config=?, updated_at=?
		WHERE id=?`,
		m.Name, m.Category, m.TaskType, m.Version, m.FilePath, m.SizeMB, m.Status, m.Priority, m.NPURequired, m.MemoryMB, m.Config, m.UpdatedAt, m.ID)
	if err != nil {
		return fmt.Errorf("update model: %w", err)
	}
	return nil
}

// Delete deletes a model by ID
func (d *ModelDAO) Delete(id string) error {
	_, err := d.db.Exec("DELETE FROM models WHERE id=?", id)
	if err != nil {
		return fmt.Errorf("delete model: %w", err)
	}
	return nil
}

// UpdateStatus updates model status
func (d *ModelDAO) UpdateStatus(id, status string) error {
	_, err := d.db.Exec("UPDATE models SET status=?, updated_at=? WHERE id=?", status, time.Now().Unix(), id)
	return err
}

// GetConfig returns model config as parsed struct
func (d *ModelDAO) GetConfig(id string) (map[string]interface{}, error) {
	m, err := d.Get(id)
	if err != nil || m == nil {
		return nil, err
	}
	var cfg map[string]interface{}
	if err := json.Unmarshal([]byte(m.Config), &cfg); err != nil {
		return nil, err
	}
	return cfg, nil
}

// UpdateConfig updates model config
func (d *ModelDAO) UpdateConfig(id, config string) error {
	_, err := d.db.Exec("UPDATE models SET config=?, updated_at=? WHERE id=?", config, time.Now().Unix(), id)
	return err
}

// AssignWorker assigns a model to a worker
func (d *ModelDAO) AssignWorker(modelID, workerID string) error {
	_, err := d.db.Exec(`
		INSERT OR REPLACE INTO model_workers (model_id, worker_id, loaded_at, gpu_usage, npu_usage, mem_usage)
		VALUES (?, ?, ?, 0, 0, 0)`,
		modelID, workerID, time.Now().Unix())
	return err
}

// UnassignWorker removes a model-worker assignment
func (d *ModelDAO) UnassignWorker(modelID, workerID string) error {
	_, err := d.db.Exec("DELETE FROM model_workers WHERE model_id=? AND worker_id=?", modelID, workerID)
	return err
}

// ListAllWorkerAssignments returns {model_id: [worker_id, ...]}
func (d *ModelDAO) ListAllWorkerAssignments() (map[string][]string, error) {
	out := map[string][]string{}
	rows, err := d.db.Query("SELECT model_id, worker_id FROM model_workers ORDER BY model_id, worker_id")
	if err != nil {
		return out, err
	}
	defer rows.Close()
	for rows.Next() {
		var mid, wid string
		if err := rows.Scan(&mid, &wid); err != nil {
			return out, err
		}
		out[mid] = append(out[mid], wid)
	}
	return out, nil
}

// ListWorkers returns workers assigned to a model
func (d *ModelDAO) ListWorkers(modelID string) ([]ModelWorker, error) {
	rows, err := d.db.Query("SELECT model_id, worker_id, loaded_at, gpu_usage, npu_usage, mem_usage FROM model_workers WHERE model_id=?", modelID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var workers []ModelWorker
	for rows.Next() {
		var w ModelWorker
		if err := rows.Scan(&w.ModelID, &w.WorkerID, &w.LoadedAt, &w.GPUUsage, &w.NPUUsage, &w.MemUsage); err != nil {
			return nil, err
		}
		workers = append(workers, w)
	}
	return workers, nil
}

// GetStats returns model statistics
func (d *ModelDAO) GetStats() (*ModelStats, error) {
	stats := &ModelStats{ByCategory: make(map[string]int)}

	row := d.db.QueryRow("SELECT COUNT(*), COUNT(CASE WHEN status='loaded' THEN 1 END) FROM models")
	if err := row.Scan(&stats.TotalModels, &stats.LoadedModels); err != nil {
		return nil, err
	}

	row = d.db.QueryRow("SELECT COUNT(*) FROM model_workers")
	if err := row.Scan(&stats.TotalReplicas); err != nil {
		return nil, err
	}

	rows, err := d.db.Query("SELECT category, COUNT(*) FROM models GROUP BY category")
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	for rows.Next() {
		var cat string
		var count int
		if err := rows.Scan(&cat, &count); err != nil {
			return nil, err
		}
		stats.ByCategory[cat] = count
	}

	return stats, nil
}

// GetResourceUsage returns NPU resource usage per worker
func (d *ModelDAO) GetResourceUsage() (map[string]float64, error) {
	rows, err := d.db.Query(`
		SELECT mw.worker_id, COALESCE(SUM(m.npu_required), 0) as total_npu
		FROM model_workers mw
		LEFT JOIN models m ON mw.model_id = m.id
		GROUP BY mw.worker_id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	usage := make(map[string]float64)
	for rows.Next() {
		var workerID string
		var npu float64
		if err := rows.Scan(&workerID, &npu); err != nil {
			return nil, err
		}
		usage[workerID] = npu
	}
	return usage, nil
}
