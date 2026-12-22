/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    node_groups.go
 * @Brief     :    HTTP handlers for node grouping with SQLite persistence.
 * @History   :
 *    2026-08-10 实现持久化
 *------------------------------------------------------------------------------
 */

package api

import (
	"net/http"
	"sync"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/rivision/rivision_hub/hub_app/internal/storage"
)

// NodeGroup represents a logical grouping of nodes.
type NodeGroup struct {
	ID          string   `json:"id"`
	Name        string   `json:"name"`
	Description string   `json:"description"`
	Icon        string   `json:"icon"`
	Color       string   `json:"color"`
	Location    string   `json:"location"`
	Order       int      `json:"order"`
	NodeIDs     []string `json:"node_ids"`
	CreatedAt   int64   `json:"created_at"`
	UpdatedAt   int64   `json:"updated_at"`
}

// nodeGroupStore wraps in-memory cache backed by SQLite persistence.
type nodeGroupStore struct {
	mu     sync.RWMutex
	dao    *storage.NodeGroupDAO
	cache  map[string]*NodeGroup
}

// newNodeGroupStore creates a node group store with DB persistence.
func newNodeGroupStore(dao *storage.NodeGroupDAO) (*nodeGroupStore, error) {
	s := &nodeGroupStore{
		dao:   dao,
		cache: make(map[string]*NodeGroup),
	}

	// Ensure default group exists
	if err := s.dao.EnsureDefaultGroup(); err != nil {
		return nil, err
	}

	// Load all groups from DB into cache
	if err := s.loadFromDB(); err != nil {
		return nil, err
	}

	return s, nil
}

// loadFromDB loads all groups from database into memory cache
func (s *nodeGroupStore) loadFromDB() error {
	groups, err := s.dao.List()
	if err != nil {
		return err
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	s.cache = make(map[string]*NodeGroup)
	for _, g := range groups {
		s.cache[g.ID] = toNodeGroup(g)
	}
	return nil
}

// List returns all node groups from cache
func (s *nodeGroupStore) List() []*NodeGroup {
	s.mu.RLock()
	defer s.mu.RUnlock()

	out := make([]*NodeGroup, 0, len(s.cache))
	for _, g := range s.cache {
		out = append(out, g)
	}
	return out
}

// Get returns a group by ID from cache
func (s *nodeGroupStore) Get(id string) (*NodeGroup, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	g, ok := s.cache[id]
	return g, ok
}

// Create creates a new group in DB and updates cache
func (s *nodeGroupStore) Create(g *NodeGroup) error {
	if g.ID == "" {
		g.ID = uuid.New().String()
	}

	// Save to DB
	daoGroup := &storage.NodeGroup{
		ID:          g.ID,
		Name:        g.Name,
		Description: g.Description,
		Icon:        g.Icon,
		Color:       g.Color,
		Location:    g.Location,
		Order:       g.Order,
		NodeIDs:     g.NodeIDs,
		CreatedAt:   g.CreatedAt,
		UpdatedAt:   g.UpdatedAt,
	}
	if err := s.dao.Create(daoGroup); err != nil {
		return err
	}

	// Update cache
	s.mu.Lock()
	s.cache[g.ID] = g
	s.mu.Unlock()

	return nil
}

// Update updates an existing group in DB and cache
func (s *nodeGroupStore) Update(id string, g *NodeGroup) error {
	g.ID = id

	daoGroup := &storage.NodeGroup{
		ID:          g.ID,
		Name:        g.Name,
		Description: g.Description,
		Icon:        g.Icon,
		Color:       g.Color,
		Location:    g.Location,
		Order:       g.Order,
		NodeIDs:     g.NodeIDs,
		CreatedAt:   g.CreatedAt,
		UpdatedAt:   g.UpdatedAt,
	}
	if err := s.dao.Update(daoGroup); err != nil {
		return err
	}

	// Update cache
	s.mu.Lock()
	s.cache[id] = g
	s.mu.Unlock()

	return nil
}

// Delete removes a group from DB and cache
func (s *nodeGroupStore) Delete(id string) error {
	if err := s.dao.Delete(id); err != nil {
		return err
	}

	s.mu.Lock()
	delete(s.cache, id)
	s.mu.Unlock()

	return nil
}

// AssignNodes assigns node IDs to a group
func (s *nodeGroupStore) AssignNodes(groupID string, nodeIDs []string) error {
	if err := s.dao.AssignNodes(groupID, nodeIDs); err != nil {
		return err
	}

	// Reload from DB to get updated state
	g, err := s.dao.Get(groupID)
	if err != nil {
		return err
	}

	s.mu.Lock()
	if g != nil {
		s.cache[groupID] = toNodeGroup(g)
	}
	s.mu.Unlock()

	return nil
}

// RemoveNode removes a node from a group
func (s *nodeGroupStore) RemoveNode(groupID, nodeID string) error {
	if err := s.dao.RemoveNode(groupID, nodeID); err != nil {
		return err
	}

	// Reload from DB
	g, err := s.dao.Get(groupID)
	if err != nil {
		return err
	}

	s.mu.Lock()
	if g != nil {
		s.cache[groupID] = toNodeGroup(g)
	}
	s.mu.Unlock()

	return nil
}

// GetNodeGroupByNodeID returns the group containing the given node ID
func (s *nodeGroupStore) GetNodeGroupByNodeID(nodeID string) (*NodeGroup, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	for _, g := range s.cache {
		for _, n := range g.NodeIDs {
			if n == nodeID {
				return g, true
			}
		}
	}
	return nil, false
}

// toNodeGroup converts storage.NodeGroup to api.NodeGroup
func toNodeGroup(g *storage.NodeGroup) *NodeGroup {
	nodeIDs := g.NodeIDs
	if nodeIDs == nil {
		nodeIDs = []string{}
	}
	return &NodeGroup{
		ID:          g.ID,
		Name:        g.Name,
		Description: g.Description,
		Icon:        g.Icon,
		Color:       g.Color,
		Location:    g.Location,
		Order:       g.Order,
		NodeIDs:     nodeIDs,
		CreatedAt:   g.CreatedAt,
		UpdatedAt:   g.UpdatedAt,
	}
}

// Sentinel errors
var (
	errNodeGroupExists   = simpleError("node group already exists")
	errNodeGroupNotFound = simpleError("node group not found")
)

// simpleError is a string-based error type
type simpleError string

func (e simpleError) Error() string { return string(e) }

// NodeGroupHandlers exposes CRUD endpoints for node groups.
type NodeGroupHandlers struct {
	store *nodeGroupStore
}

// NewNodeGroupHandlers constructs NodeGroupHandlers with persistence.
func NewNodeGroupHandlers(dao *storage.NodeGroupDAO) (*NodeGroupHandlers, error) {
	store, err := newNodeGroupStore(dao)
	if err != nil {
		return nil, err
	}
	return &NodeGroupHandlers{store: store}, nil
}

// List returns all node groups.
func (h *NodeGroupHandlers) List(c *gin.Context) {
	groups := h.store.List()
	c.JSON(http.StatusOK, gin.H{"items": groups, "total": len(groups)})
}

// Get returns a single node group by ID.
func (h *NodeGroupHandlers) Get(c *gin.Context) {
	id := c.Param("id")
	g, ok := h.store.Get(id)
	if !ok {
		c.JSON(http.StatusNotFound, gin.H{"error": "node group not found"})
		return
	}
	c.JSON(http.StatusOK, g)
}

// Create creates a new node group.
func (h *NodeGroupHandlers) Create(c *gin.Context) {
	var g NodeGroup
	if err := c.ShouldBindJSON(&g); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	if g.Name == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "name is required"})
		return
	}
	if err := h.store.Create(&g); err != nil {
		c.JSON(http.StatusConflict, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusCreated, g)
}

// Update updates an existing node group.
func (h *NodeGroupHandlers) Update(c *gin.Context) {
	id := c.Param("id")
	var g NodeGroup
	if err := c.ShouldBindJSON(&g); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	if err := h.store.Update(id, &g); err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": err.Error()})
		return
	}
	updated, _ := h.store.Get(id)
	c.JSON(http.StatusOK, updated)
}

// Delete deletes a node group by ID.
func (h *NodeGroupHandlers) Delete(c *gin.Context) {
	id := c.Param("id")

	// Prevent deleting default group
	if id == "default" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "cannot delete default group"})
		return
	}

	if err := h.store.Delete(id); err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{"success": true})
}

// AssignNodes assigns a list of nodes to the given group.
func (h *NodeGroupHandlers) AssignNodes(c *gin.Context) {
	groupID := c.Param("id")
	var req struct {
		NodeIDs []string `json:"node_ids"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	if err := h.store.AssignNodes(groupID, req.NodeIDs); err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": err.Error()})
		return
	}
	g, _ := h.store.Get(groupID)
	c.JSON(http.StatusOK, g)
}

// RemoveNode removes a single node from the given group.
func (h *NodeGroupHandlers) RemoveNode(c *gin.Context) {
	groupID := c.Param("id")
	nodeID := c.Param("nodeId")
	if err := h.store.RemoveNode(groupID, nodeID); err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": err.Error()})
		return
	}
	g, _ := h.store.Get(groupID)
	c.JSON(http.StatusOK, g)
}

// GetNodeGroup returns the group containing the given node ID.
func (h *NodeGroupHandlers) GetNodeGroup(c *gin.Context) {
	nodeID := c.Param("id")
	g, ok := h.store.GetNodeGroupByNodeID(nodeID)
	if !ok {
		// Return default group for unassigned nodes
		c.JSON(http.StatusOK, gin.H{
			"node_id":    nodeID,
			"group_id":   "default",
			"group_name": "默认区域",
		})
		return
	}
	c.JSON(http.StatusOK, gin.H{
		"node_id":    nodeID,
		"group_id":   g.ID,
		"group_name": g.Name,
	})
}
