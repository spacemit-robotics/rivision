/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    node_group.go
 * @Brief     :    Node group persistence layer - SQLite-backed storage for
 *                 worker node grouping (distinct from camera groups).
 * @History   :
 *    2026-08-10 初始实现
 *------------------------------------------------------------------------------
 */

package storage

import (
	"database/sql"
	"fmt"
	"time"
)

// NodeGroup represents a node group in the database
type NodeGroup struct {
	ID          string   `json:"id"`
	Name        string   `json:"name"`
	Description string   `json:"description"`
	Icon        string   `json:"icon"`
	Color       string   `json:"color"`
	Location    string   `json:"location"`
	Order       int      `json:"order"`
	NodeIDs     []string `json:"node_ids"`
	CreatedAt   int64    `json:"created_at"`
	UpdatedAt   int64    `json:"updated_at"`
}

// NodeGroupDAO handles node group database operations
type NodeGroupDAO struct {
	db *DB
}

// NewNodeGroupDAO creates a new NodeGroupDAO
func NewNodeGroupDAO(db *DB) *NodeGroupDAO {
	return &NodeGroupDAO{db: db}
}

// List returns all node groups
func (d *NodeGroupDAO) List() ([]*NodeGroup, error) {
	query := `
		SELECT id, name, description, icon, color, location, node_ids, created_at, updated_at
		FROM node_groups
		ORDER BY "order" ASC, name ASC`

	rows, err := d.db.Query(query)
	if err != nil {
		return nil, fmt.Errorf("list node groups: %w", err)
	}
	defer rows.Close()

	var groups []*NodeGroup
	for rows.Next() {
		g := &NodeGroup{}
		var nodeIDsJSON string
		if err := rows.Scan(&g.ID, &g.Name, &g.Description, &g.Icon, &g.Color,
			&g.Location, &nodeIDsJSON, &g.CreatedAt, &g.UpdatedAt); err != nil {
			return nil, fmt.Errorf("scan node group: %w", err)
		}
		if nodeIDsJSON != "" && nodeIDsJSON != "[]" {
			g.NodeIDs = parseNodeIDsJSON(nodeIDsJSON)
		} else {
			g.NodeIDs = []string{}
		}
		groups = append(groups, g)
	}

	if groups == nil {
		groups = []*NodeGroup{}
	}
	return groups, nil
}

// Get returns a node group by ID
func (d *NodeGroupDAO) Get(id string) (*NodeGroup, error) {
	g := &NodeGroup{}
	var nodeIDsJSON string
	err := d.db.QueryRow(`
		SELECT id, name, description, icon, color, location, node_ids, created_at, updated_at
		FROM node_groups WHERE id = ?`, id).Scan(
		&g.ID, &g.Name, &g.Description, &g.Icon, &g.Color,
		&g.Location, &nodeIDsJSON, &g.CreatedAt, &g.UpdatedAt)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("get node group: %w", err)
	}
	if nodeIDsJSON != "" && nodeIDsJSON != "[]" {
		g.NodeIDs = parseNodeIDsJSON(nodeIDsJSON)
	} else {
		g.NodeIDs = []string{}
	}
	return g, nil
}

// Create creates a new node group
func (d *NodeGroupDAO) Create(g *NodeGroup) error {
	now := time.Now().Unix()
	g.CreatedAt = now
	g.UpdatedAt = now

	nodeIDsJSON := marshalNodeIDs(g.NodeIDs)

	_, err := d.db.Exec(`
		INSERT INTO node_groups (id, name, description, icon, color, location, "order", node_ids, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		g.ID, g.Name, g.Description, g.Icon, g.Color, g.Location, g.Order,
		nodeIDsJSON, g.CreatedAt, g.UpdatedAt)
	if err != nil {
		return fmt.Errorf("create node group: %w", err)
	}
	return nil
}

// Update updates an existing node group
func (d *NodeGroupDAO) Update(g *NodeGroup) error {
	g.UpdatedAt = time.Now().Unix()
	nodeIDsJSON := marshalNodeIDs(g.NodeIDs)

	_, err := d.db.Exec(`
		UPDATE node_groups SET name=?, description=?, icon=?, color=?, location=?, "order"=?, node_ids=?, updated_at=?
		WHERE id=?`,
		g.Name, g.Description, g.Icon, g.Color, g.Location, g.Order,
		nodeIDsJSON, g.UpdatedAt, g.ID)
	if err != nil {
		return fmt.Errorf("update node group: %w", err)
	}
	return nil
}

// Delete deletes a node group by ID
func (d *NodeGroupDAO) Delete(id string) error {
	_, err := d.db.Exec("DELETE FROM node_groups WHERE id=?", id)
	if err != nil {
		return fmt.Errorf("delete node group: %w", err)
	}
	return nil
}

// AssignNodes assigns node IDs to a group
func (d *NodeGroupDAO) AssignNodes(groupID string, nodeIDs []string) error {
	g, err := d.Get(groupID)
	if err != nil {
		return err
	}
	if g == nil {
		return fmt.Errorf("node group not found")
	}

	existing := make(map[string]bool)
	for _, id := range g.NodeIDs {
		existing[id] = true
	}
	for _, id := range nodeIDs {
		existing[id] = true
	}

	var newIDs []string
	for id := range existing {
		newIDs = append(newIDs, id)
	}

	g.NodeIDs = newIDs
	g.UpdatedAt = time.Now().Unix()

	return d.Update(g)
}

// RemoveNode removes a node from a group
func (d *NodeGroupDAO) RemoveNode(groupID, nodeID string) error {
	g, err := d.Get(groupID)
	if err != nil {
		return err
	}
	if g == nil {
		return fmt.Errorf("node group not found")
	}

	var newIDs []string
	for _, id := range g.NodeIDs {
		if id != nodeID {
			newIDs = append(newIDs, id)
		}
	}

	g.NodeIDs = newIDs
	g.UpdatedAt = time.Now().Unix()

	return d.Update(g)
}

// GetGroupByNodeID returns the group containing the given node ID
func (d *NodeGroupDAO) GetGroupByNodeID(nodeID string) (*NodeGroup, error) {
	groups, err := d.List()
	if err != nil {
		return nil, err
	}
	for _, g := range groups {
		for _, n := range g.NodeIDs {
			if n == nodeID {
				return g, nil
			}
		}
	}
	return nil, nil
}

// parseNodeIDsJSON parses a JSON array string into a string slice
func parseNodeIDsJSON(jsonStr string) []string {
	var result []string
	if jsonStr == "" || jsonStr == "[]" {
		return result
	}

	jsonStr = trimQuotes(jsonStr)
	parts := splitJSONArray(jsonStr)
	for _, p := range parts {
		id := trimQuotes(p)
		if id != "" {
			result = append(result, id)
		}
	}
	return result
}

// marshalNodeIDs converts a string slice to JSON array string
func marshalNodeIDs(ids []string) string {
	if len(ids) == 0 {
		return "[]"
	}
	result := "["
	for i, id := range ids {
		if i > 0 {
			result += ","
		}
		result += fmt.Sprintf(`"%s"`, id)
	}
	result += "]"
	return result
}

func trimQuotes(s string) string {
	if len(s) >= 2 {
		if (s[0] == '"' && s[len(s)-1] == '"') ||
			(s[0] == '\'' && s[len(s)-1] == '\'') {
			return s[1 : len(s)-1]
		}
	}
	return s
}

func splitJSONArray(s string) []string {
	var result []string
	var current string
	inQuote := false
	depth := 0

	for i := 0; i < len(s); i++ {
		c := s[i]
		if c == '"' && (i == 0 || s[i-1] != '\\') {
			inQuote = !inQuote
			current += string(c)
		} else if !inQuote {
			if c == '[' || c == '{' {
				depth++
				current += string(c)
			} else if c == ']' || c == '}' {
				depth--
				current += string(c)
			} else if c == ',' && depth == 0 {
				result = append(result, current)
				current = ""
			} else {
				current += string(c)
			}
		} else {
			current += string(c)
		}
	}
	if current != "" {
		result = append(result, current)
	}
	return result
}

// EnsureDefaultGroup creates the default group if it doesn't exist
func (d *NodeGroupDAO) EnsureDefaultGroup() error {
	existing, err := d.Get("default")
	if err != nil {
		return err
	}
	if existing != nil {
		return nil
	}

	now := time.Now().Unix()
	defaultGroup := &NodeGroup{
		ID:          "default",
		Name:        "默认区域",
		Description: "未分配节点的默认分组",
		Icon:        "📍",
		Color:       "default",
		Location:    "",
		Order:       0,
		NodeIDs:     []string{},
		CreatedAt:   now,
		UpdatedAt:   now,
	}

	return d.Create(defaultGroup)
}
