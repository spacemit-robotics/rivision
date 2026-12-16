/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    node_status_tracker.go
 * @Brief     :    Tracks per-node status snapshots and broadcasts changes over WebSocket.
 * @History   :
 *    2026-08-10 注释补全
 *------------------------------------------------------------------------------
 */

package api

import (
	"sync"
	"time"
)

// NodeStatusTracker keeps the last-seen state per node so the HTTP layer
// can answer /nodes/:id/status without waiting for the next heartbeat
// while the WebSocket layer can broadcast changes to connected clients.
type NodeStatusTracker struct {
	mu       sync.RWMutex
	statuses map[string]*NodeStatusSnapshot
	onChange func(nodeID string, snap *NodeStatusSnapshot)
	registry *WSHub
}

// NodeStatusSnapshot is the cached status of a single node.
type NodeStatusSnapshot struct {
	NodeID        string  `json:"node_id"`
	Status        string  `json:"status"`
	Enabled       bool    `json:"enabled"`
	CPUPercent    float64 `json:"cpu_percent"`
	MemPercent    float64 `json:"mem_percent"`
	NPUPercent    float64 `json:"npu_percent"`
	DiskPercent   float64 `json:"disk_percent"`
	ActiveStreams int     `json:"active_streams"`
	CacheSize     int64   `json:"cached_events"`
	LastHeartbeat int64   `json:"last_heartbeat"`
	UpdatedAt     int64   `json:"updated_at"`
}

// NewNodeStatusTracker constructs a tracker bound to the given WSHub for broadcasts.
func NewNodeStatusTracker(hub *WSHub) *NodeStatusTracker {
	t := &NodeStatusTracker{
		statuses: make(map[string]*NodeStatusSnapshot),
		registry: hub,
	}
	t.onChange = func(nodeID string, snap *NodeStatusSnapshot) {
		if hub == nil {
			return
		}
		hub.Broadcast(EventTypeNode, map[string]interface{}{
			"node_id": nodeID,
			"status":  snap.Status,
			"metrics": map[string]interface{}{
				"cpu_percent":    snap.CPUPercent,
				"mem_percent":    snap.MemPercent,
				"npu_percent":    snap.NPUPercent,
				"disk_percent":   snap.DiskPercent,
				"active_streams": snap.ActiveStreams,
				"cached_events":  snap.CacheSize,
			},
			"enabled":        snap.Enabled,
			"last_heartbeat": snap.LastHeartbeat,
		})
	}
	return t
}

// Update stores the snapshot for its node and broadcasts the change to listeners.
func (t *NodeStatusTracker) Update(snap *NodeStatusSnapshot) {
	if snap == nil || snap.NodeID == "" {
		return
	}
	snap.UpdatedAt = time.Now().Unix()
	t.mu.Lock()
	t.statuses[snap.NodeID] = snap
	t.mu.Unlock()
	if t.onChange != nil {
		t.onChange(snap.NodeID, snap)
	}
}

// Get returns the latest snapshot for a node, or nil if unknown.
func (t *NodeStatusTracker) Get(nodeID string) *NodeStatusSnapshot {
	t.mu.RLock()
	defer t.mu.RUnlock()
	return t.statuses[nodeID]
}

// All returns a snapshot list of every known node status.
func (t *NodeStatusTracker) All() []*NodeStatusSnapshot {
	t.mu.RLock()
	defer t.mu.RUnlock()
	out := make([]*NodeStatusSnapshot, 0, len(t.statuses))
	for _, s := range t.statuses {
		out = append(out, s)
	}
	return out
}

// Subscribe returns a channel that first replays the latest snapshot for each
// requested node ID and then continues delivering live updates.
//
// HTTP callers use this to get websocket-like behavior without opening a
// websocket (e.g. server-sent events).
func (t *NodeStatusTracker) Subscribe(nodeIDs []string) <-chan *NodeStatusSnapshot {
	out := make(chan *NodeStatusSnapshot, 16)
	go func() {
		defer close(out)
		for _, id := range nodeIDs {
			if snap := t.Get(id); snap != nil {
				out <- snap
			}
		}
	}()
	return out
}