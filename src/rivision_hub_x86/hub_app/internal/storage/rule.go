/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    rule.go
 * @Brief     :    Detection/action rule and trigger log storage access object.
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

// Rule represents a detection/action rule
type Rule struct {
	ID        string       `json:"id"`
	Name      string       `json:"name"`
	Stages    []RuleStage  `json:"stages"`
	Actions   []RuleAction `json:"actions"`
	CameraIDs []string     `json:"camera_ids"`
	GroupID   string       `json:"group_id"`
	Enabled   bool         `json:"enabled"`
	Priority  int          `json:"priority"`
	Config    string       `json:"config"`
	CreatedAt int64        `json:"created_at"`
	UpdatedAt int64        `json:"updated_at"`
}

// RuleStage represents a detection stage in a rule
type RuleStage struct {
	Type       string          `json:"type"`
	ModelID    string          `json:"model_id"`
	Conditions []RuleCondition `json:"conditions"`
}

// RuleCondition represents a condition for triggering a rule
type RuleCondition struct {
	Field    string      `json:"field"`
	Operator string      `json:"operator"`
	Value    interface{} `json:"value"`
}

// RuleAction represents an action to execute when rule triggers
type RuleAction struct {
	Type    string                 `json:"type"`
	Config  map[string]interface{} `json:"config"`
	DelayMs int                    `json:"delay_ms"`
}

// RuleStats represents rule statistics
type RuleStats struct {
	TotalTriggers    int            `json:"total_triggers"`
	TriggersToday    int            `json:"triggers_today"`
	TriggersThisWeek int            `json:"triggers_this_week"`
	LastTriggered    int64          `json:"last_triggered"`
	ByRule           map[string]int `json:"by_rule"`
}

// RuleTriggerLog represents a rule trigger event
type RuleTriggerLog struct {
	ID        string                 `json:"id"`
	RuleID    string                 `json:"rule_id"`
	CameraID  string                 `json:"camera_id"`
	Timestamp int64                  `json:"timestamp"`
	Matched   bool                   `json:"matched"`
	Data      map[string]interface{} `json:"data"`
}

// RuleDAO handles rule database operations
type RuleDAO struct {
	db *DB
}

// NewRuleDAO creates a new RuleDAO
func NewRuleDAO(db *DB) *RuleDAO {
	return &RuleDAO{db: db}
}

// Init creates the rules tables
func (d *RuleDAO) Init() error {
	_, err := d.db.Exec(`
		CREATE TABLE IF NOT EXISTS rules (
			id TEXT PRIMARY KEY,
			name TEXT NOT NULL,
			stages TEXT DEFAULT '[]',
			actions TEXT DEFAULT '[]',
			camera_ids TEXT DEFAULT '[]',
			group_id TEXT,
			enabled INTEGER DEFAULT 1,
			priority INTEGER DEFAULT 5,
			config TEXT DEFAULT '{}',
			created_at INTEGER NOT NULL,
			updated_at INTEGER NOT NULL
		)`)
	if err != nil {
		return fmt.Errorf("create rules table: %w", err)
	}

	_, err = d.db.Exec(`
		CREATE TABLE IF NOT EXISTS rule_trigger_logs (
			id TEXT PRIMARY KEY,
			rule_id TEXT NOT NULL,
			camera_id TEXT,
			timestamp INTEGER NOT NULL,
			matched INTEGER DEFAULT 0,
			data TEXT DEFAULT '{}',
			FOREIGN KEY (rule_id) REFERENCES rules(id)
		)`)
	if err != nil {
		return fmt.Errorf("create rule_trigger_logs table: %w", err)
	}

	_, err = d.db.Exec(`CREATE INDEX IF NOT EXISTS idx_rule_triggers_rule ON rule_trigger_logs(rule_id)`)
	_, err = d.db.Exec(`CREATE INDEX IF NOT EXISTS idx_rule_triggers_time ON rule_trigger_logs(timestamp)`)

	return nil
}

func (d *RuleDAO) stagesToJSON(stages []RuleStage) string {
	data, _ := json.Marshal(stages)
	return string(data)
}

func (d *RuleDAO) actionsToJSON(actions []RuleAction) string {
	data, _ := json.Marshal(actions)
	return string(data)
}

func (d *RuleDAO) stringsToJSON(strs []string) string {
	data, _ := json.Marshal(strs)
	return string(data)
}

func (d *RuleDAO) parseStages(jsonStr string) []RuleStage {
	var stages []RuleStage
	json.Unmarshal([]byte(jsonStr), &stages)
	return stages
}

func (d *RuleDAO) parseActions(jsonStr string) []RuleAction {
	var actions []RuleAction
	json.Unmarshal([]byte(jsonStr), &actions)
	return actions
}

func (d *RuleDAO) parseStrings(jsonStr string) []string {
	var strs []string
	json.Unmarshal([]byte(jsonStr), &strs)
	return strs
}

func (d *RuleDAO) scanRule(scanner interface{ Scan(...interface{}) error }) (*Rule, error) {
	var r Rule
	var stagesJSON, actionsJSON, cameraIDsJSON, config string
	err := scanner.Scan(&r.ID, &r.Name, &stagesJSON, &actionsJSON, &cameraIDsJSON, &r.GroupID, &r.Enabled, &r.Priority, &config, &r.CreatedAt, &r.UpdatedAt)
	if err != nil {
		return nil, err
	}
	r.Stages = d.parseStages(stagesJSON)
	r.Actions = d.parseActions(actionsJSON)
	r.CameraIDs = d.parseStrings(cameraIDsJSON)
	r.Config = config
	return &r, nil
}

// List returns all rules with optional filtering
func (d *RuleDAO) List(enabled string, cameraID string, page, pageSize int) ([]*Rule, int, error) {
	query := "SELECT id, name, stages, actions, camera_ids, group_id, enabled, priority, config, created_at, updated_at FROM rules WHERE 1=1"
	countQuery := "SELECT COUNT(*) FROM rules WHERE 1=1"
	args := []interface{}{}

	if enabled != "" {
		query += " AND enabled = ?"
		countQuery += " AND enabled = ?"
		args = append(args, enabled == "true" || enabled == "1")
	}
	if cameraID != "" {
		query += " AND camera_ids LIKE ?"
		countQuery += " AND camera_ids LIKE ?"
		args = append(args, "%"+cameraID+"%")
	}

	var total int
	if err := d.db.QueryRow(countQuery, args...).Scan(&total); err != nil {
		return nil, 0, fmt.Errorf("count rules: %w", err)
	}

	offset := (page - 1) * pageSize
	query += " ORDER BY priority DESC, created_at DESC LIMIT ? OFFSET ?"
	args = append(args, pageSize, offset)

	rows, err := d.db.Query(query, args...)
	if err != nil {
		return nil, 0, fmt.Errorf("query rules: %w", err)
	}
	defer rows.Close()

	var rules []*Rule
	for rows.Next() {
		r, err := d.scanRule(rows)
		if err != nil {
			return nil, 0, fmt.Errorf("scan rule: %w", err)
		}
		rules = append(rules, r)
	}

	return rules, total, nil
}

// ListAll returns all rules without pagination
func (d *RuleDAO) ListAll() ([]*Rule, error) {
	rows, err := d.db.Query("SELECT id, name, stages, actions, camera_ids, group_id, enabled, priority, config, created_at, updated_at FROM rules ORDER BY priority DESC")
	if err != nil {
		return nil, fmt.Errorf("query rules: %w", err)
	}
	defer rows.Close()

	var rules []*Rule
	for rows.Next() {
		r, err := d.scanRule(rows)
		if err != nil {
			return nil, fmt.Errorf("scan rule: %w", err)
		}
		rules = append(rules, r)
	}
	return rules, nil
}

// SyncForWorker 增量同步 Worker 端规则
func (d *RuleDAO) SyncForWorker(sinceTs int64) (rules []*Rule, cursor int64, err error) {
	rows, err := d.db.Query(
		"SELECT id, name, stages, actions, camera_ids, group_id, enabled, priority, config, created_at, updated_at FROM rules WHERE updated_at > ? ORDER BY updated_at ASC",
		sinceTs,
	)
	if err != nil {
		return nil, 0, fmt.Errorf("query rules: %w", err)
	}
	defer rows.Close()

	cursor = sinceTs
	for rows.Next() {
		r, err := d.scanRule(rows)
		if err != nil {
			return nil, 0, fmt.Errorf("scan rule: %w", err)
		}
		rules = append(rules, r)
		if r.UpdatedAt > cursor {
			cursor = r.UpdatedAt
		}
	}
	return rules, cursor, nil
}

// Get returns a rule by ID
func (d *RuleDAO) Get(id string) (*Rule, error) {
	row := d.db.QueryRow("SELECT id, name, stages, actions, camera_ids, group_id, enabled, priority, config, created_at, updated_at FROM rules WHERE id = ?", id)
	r, err := d.scanRule(row)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	return r, err
}

// Create creates a new rule
func (d *RuleDAO) Create(r *Rule) error {
	now := time.Now().Unix()
	r.CreatedAt = now
	r.UpdatedAt = now

	_, err := d.db.Exec(`
		INSERT INTO rules (id, name, stages, actions, camera_ids, group_id, enabled, priority, config, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		r.ID, r.Name, d.stagesToJSON(r.Stages), d.actionsToJSON(r.Actions), d.stringsToJSON(r.CameraIDs),
		r.GroupID, r.Enabled, r.Priority, r.Config, r.CreatedAt, r.UpdatedAt)
	return err
}

// Update updates an existing rule
func (d *RuleDAO) Update(r *Rule) error {
	r.UpdatedAt = time.Now().Unix()
	_, err := d.db.Exec(`
		UPDATE rules SET name=?, stages=?, actions=?, camera_ids=?, group_id=?, enabled=?, priority=?, config=?, updated_at=?
		WHERE id=?`,
		r.Name, d.stagesToJSON(r.Stages), d.actionsToJSON(r.Actions), d.stringsToJSON(r.CameraIDs),
		r.GroupID, r.Enabled, r.Priority, r.Config, r.UpdatedAt, r.ID)
	return err
}

// Delete deletes a rule
func (d *RuleDAO) Delete(id string) error {
	_, err := d.db.Exec("DELETE FROM rules WHERE id=?", id)
	return err
}

// Enable enables a rule
func (d *RuleDAO) Enable(id string) error {
	_, err := d.db.Exec("UPDATE rules SET enabled=1, updated_at=? WHERE id=?", time.Now().Unix(), id)
	return err
}

// Disable disables a rule
func (d *RuleDAO) Disable(id string) error {
	_, err := d.db.Exec("UPDATE rules SET enabled=0, updated_at=? WHERE id=?", time.Now().Unix(), id)
	return err
}

// GetStats returns statistics for a rule
func (d *RuleDAO) GetStats(ruleID string) (*RuleStats, error) {
	stats := &RuleStats{ByRule: make(map[string]int)}

	row := d.db.QueryRow("SELECT COUNT(*) FROM rule_trigger_logs WHERE rule_id=?", ruleID)
	if err := row.Scan(&stats.TotalTriggers); err != nil {
		return nil, err
	}

	today := time.Now().Truncate(24 * time.Hour).Unix()
	row = d.db.QueryRow("SELECT COUNT(*) FROM rule_trigger_logs WHERE rule_id=? AND timestamp>=?", ruleID, today)
	if err := row.Scan(&stats.TriggersToday); err != nil {
		return nil, err
	}

	weekStart := time.Now().AddDate(0, 0, -7).Unix()
	row = d.db.QueryRow("SELECT COUNT(*) FROM rule_trigger_logs WHERE rule_id=? AND timestamp>=?", ruleID, weekStart)
	if err := row.Scan(&stats.TriggersThisWeek); err != nil {
		return nil, err
	}

	row = d.db.QueryRow("SELECT MAX(timestamp) FROM rule_trigger_logs WHERE rule_id=?", ruleID)
	row.Scan(&stats.LastTriggered)

	return stats, nil
}

// GetGlobalStats returns global rule statistics
func (d *RuleDAO) GetGlobalStats() (*RuleStats, error) {
	stats := &RuleStats{ByRule: make(map[string]int)}

	row := d.db.QueryRow("SELECT COUNT(*) FROM rule_trigger_logs")
	if err := row.Scan(&stats.TotalTriggers); err != nil {
		return nil, err
	}

	today := time.Now().Truncate(24 * time.Hour).Unix()
	row = d.db.QueryRow("SELECT COUNT(*) FROM rule_trigger_logs WHERE timestamp>=?", today)
	if err := row.Scan(&stats.TriggersToday); err != nil {
		return nil, err
	}

	weekStart := time.Now().AddDate(0, 0, -7).Unix()
	row = d.db.QueryRow("SELECT COUNT(*) FROM rule_trigger_logs WHERE timestamp>=?", weekStart)
	if err := row.Scan(&stats.TriggersThisWeek); err != nil {
		return nil, err
	}

	return stats, nil
}

// GetForWorker returns rules assigned to a specific worker
func (d *RuleDAO) GetForWorker(workerID string) ([]*Rule, error) {
	return d.ListAll()
}

// LogTrigger logs a rule trigger event
func (d *RuleDAO) LogTrigger(ruleID, cameraID string, matched bool, data map[string]interface{}) error {
	dataJSON, _ := json.Marshal(data)
	_, err := d.db.Exec(`
		INSERT INTO rule_trigger_logs (id, rule_id, camera_id, timestamp, matched, data)
		VALUES (?, ?, ?, ?, ?, ?)`,
		fmt.Sprintf("trigger-%d", time.Now().UnixNano()), ruleID, cameraID, time.Now().Unix(), matched, string(dataJSON))
	return err
}

// DryRun tests a rule without side effects
func (d *RuleDAO) DryRun(ruleID string, detectionData map[string]interface{}) (bool, error) {
	rule, err := d.Get(ruleID)
	if err != nil || rule == nil {
		return false, err
	}
	return rule.Enabled, nil
}
