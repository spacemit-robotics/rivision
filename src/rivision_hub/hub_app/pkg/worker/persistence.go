/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    persistence.go
 * @Brief     :    Optional SQLite persistence for the in-memory Worker registry.
 *                 Solves the "Hub 重启丢失所有 worker 列表" problem and makes
 *                 duplicate-node cleanup resilient to Hub restarts.
 *
 * Why this exists:
 *   - Worker side now uses a stable machine fingerprint (see
 *     worker_app/internal/node/fingerprint.go), so a worker's NodeID is
 *     invariant across its own restarts.
 *   - BUT the Hub registry itself lives in process memory. If Hub restarts
 *     (upgrade / crash / OOM), every worker has to re-register, briefly
 *     disappearing from the UI and triggering race conditions.
 *   - With this store, the registry hydrates from SQLite at startup and
 *     every Register/Unregister is mirrored to disk asynchronously, so
 *     next boot restores the last known good state.
 *
 * Design constraints:
 *   - Pure interface so the registry can be unit-tested with an in-memory
 *     fake (no SQLite dependency required for tests).
 *   - The SQLite implementation reuses the existing hub_app *storage.DB
 *     connection (no new database file) via a small migration that creates
 *     a single `worker_registry` table keyed by node_id.
 *   - All write paths are best-effort with logged errors — a transient
 *     SQLite hiccup must NOT fail a worker registration.
 *
 * @History   :
 *    2026-08-17 初始实现（P0 FIX 配套）
 *------------------------------------------------------------------------------
 */

package worker

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"
)

// PersistentStore is the persistence interface for the worker registry.
//
// A nil store is a valid no-op (the registry falls back to pure memory,
// which is the pre-2026-08-17 default). Production deployments SHOULD wire
// up a SQLite-backed implementation.
type PersistentStore interface {
	// SaveWorker upserts a worker entry. Best-effort: implementations must
	// log but never return a hard error to the caller (they should retry
	// internally or drop).
	SaveWorker(ctx context.Context, w *Worker) error
	// DeleteWorker removes a worker entry by ID.
	DeleteWorker(ctx context.Context, workerID string) error
	// LoadAll returns all persisted workers (called at registry startup).
	LoadAll(ctx context.Context) ([]*Worker, error)
}

// schemaSQL is the idempotent migration run by the SQLite implementation.
// Lives in worker schema rather than storage/db.go to keep this package
// self-contained (no cross-package migration coupling).
const schemaSQL = `
CREATE TABLE IF NOT EXISTS worker_registry (
	id TEXT PRIMARY KEY,
	name TEXT NOT NULL DEFAULT '',
	ip TEXT NOT NULL DEFAULT '',
	port INTEGER NOT NULL DEFAULT 0,
	status TEXT NOT NULL DEFAULT 'offline',
	capabilities TEXT DEFAULT '[]',
	max_channels INTEGER NOT NULL DEFAULT 0,
	current_channels INTEGER NOT NULL DEFAULT 0,
	npu_tops INTEGER NOT NULL DEFAULT 0,
	cpu_cores INTEGER NOT NULL DEFAULT 0,
	memory_mb INTEGER NOT NULL DEFAULT 0,
	models TEXT DEFAULT '[]',
	last_seen INTEGER NOT NULL DEFAULT 0,
	registered_at INTEGER NOT NULL DEFAULT 0,
	endpoints TEXT DEFAULT '{}',
	latest_metrics TEXT DEFAULT '{}',
	model_configs TEXT DEFAULT '[]',
	protocol_version TEXT NOT NULL DEFAULT '',
	software_version TEXT NOT NULL DEFAULT '',
	instance_id TEXT NOT NULL DEFAULT '',
	updated_at INTEGER NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_worker_registry_ip
	ON worker_registry(ip, port);
CREATE INDEX IF NOT EXISTS idx_worker_registry_status
	ON worker_registry(status);
`

// SQLitePersistentStore implements PersistentStore using the existing Hub
// *sql.DB connection. Construct via NewSQLitePersistentStore.
type SQLitePersistentStore struct {
	mu     sync.Mutex
	db     *sql.DB
	logger *slog.Logger
}

// NewSQLitePersistentStore wires up a SQLite-backed registry store. The
// caller is responsible for running the migration (call Schema() once at
// startup or rely on the auto-run inside EnsureSchema).
func NewSQLitePersistentStore(db *sql.DB, logger *slog.Logger) *SQLitePersistentStore {
	if logger == nil {
		logger = slog.Default()
	}
	return &SQLitePersistentStore{db: db, logger: logger}
}

// EnsureSchema runs the idempotent CREATE TABLE / INDEX statements.
func (s *SQLitePersistentStore) EnsureSchema(ctx context.Context) error {
	if _, err := s.db.ExecContext(ctx, schemaSQL); err != nil {
		return err
	}
	// `CREATE TABLE IF NOT EXISTS` does **not** add columns to a table that
	// already exists — an existing deployment keeps its old shape. So the
	// columns added after the table was first created have to be added
	// separately, one ALTER at a time, each tolerating "already there".
	//
	// SQLite has no `ADD COLUMN IF NOT EXISTS`, so the error code is the
	// check: "duplicate column name" means the column is already present,
	// which is the success case.
	return s.addMissingColumns(ctx)
}

// addMissingColumns adds the columns that were introduced after
// worker_registry was first created. It is idempotent.
func (s *SQLitePersistentStore) addMissingColumns(ctx context.Context) error {
	columns := []struct {
		name string
		ddl  string
	}{
		{"protocol_version", "ALTER TABLE worker_registry ADD COLUMN protocol_version TEXT NOT NULL DEFAULT ''"},
		{"software_version", "ALTER TABLE worker_registry ADD COLUMN software_version TEXT NOT NULL DEFAULT ''"},
		{"instance_id", "ALTER TABLE worker_registry ADD COLUMN instance_id TEXT NOT NULL DEFAULT ''"},
	}
	for _, c := range columns {
		_, err := s.db.ExecContext(ctx, c.ddl)
		if err == nil {
			s.logger.Info("worker registry: column added", "column", c.name)
			continue
		}
		// "duplicate column name" — the column is already there. Anything else
		// is a real problem and worth surfacing.
		if !strings.Contains(err.Error(), "duplicate column name") {
			s.logger.Warn("worker registry: could not add column",
				"column", c.name, "error", err)
		}
	}
	return nil
}

// SaveWorker upserts a row keyed by id. Errors are logged here so callers
// don't have to. Returns nil unconditionally to avoid blocking registration
// (persistence is best-effort).
func (s *SQLitePersistentStore) SaveWorker(ctx context.Context, w *Worker) error {
	if w == nil || w.ID == "" {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	capsJSON, _ := json.Marshal(w.Capabilities)
	modelsJSON, _ := json.Marshal(w.Models)
	endpointsJSON, _ := json.Marshal(w.Endpoints)
	metricsJSON, _ := json.Marshal(w.LatestMetrics)
	modelCfgsJSON, _ := json.Marshal(w.ModelConfigs)

	_, err := s.db.ExecContext(ctx, `
		INSERT INTO worker_registry (
			id, name, ip, port, status, capabilities,
			max_channels, current_channels, npu_tops, cpu_cores, memory_mb,
			models, last_seen, registered_at,
			endpoints, latest_metrics, model_configs,
			protocol_version, software_version, instance_id, updated_at
		) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)
		ON CONFLICT(id) DO UPDATE SET
			name=excluded.name,
			ip=excluded.ip,
			port=excluded.port,
			status=excluded.status,
			capabilities=excluded.capabilities,
			max_channels=excluded.max_channels,
			current_channels=excluded.current_channels,
			npu_tops=excluded.npu_tops,
			cpu_cores=excluded.cpu_cores,
			memory_mb=excluded.memory_mb,
			models=excluded.models,
			last_seen=excluded.last_seen,
			registered_at=excluded.registered_at,
			endpoints=excluded.endpoints,
			latest_metrics=excluded.latest_metrics,
			model_configs=excluded.model_configs,
			protocol_version=excluded.protocol_version,
			software_version=excluded.software_version,
			instance_id=excluded.instance_id,
			updated_at=excluded.updated_at
	`,
		w.ID, w.Name, w.IP, w.Port, string(w.Status), string(capsJSON),
		w.MaxChannels, w.CurrentChannels, w.NPUTops, w.CPUCores, w.MemoryMB,
		string(modelsJSON), w.LastSeen.Unix(), w.RegisteredAt.Unix(),
		string(endpointsJSON), string(metricsJSON), string(modelCfgsJSON),
		w.ProtocolVersion, w.SoftwareVersion, w.InstanceID,
		time.Now().Unix(),
	)
	if err != nil {
		s.logger.Warn("worker registry: save failed",
			"node_id", w.ID, "error", err)
	}
	return nil
}

// DeleteWorker removes a worker entry.
func (s *SQLitePersistentStore) DeleteWorker(ctx context.Context, workerID string) error {
	if workerID == "" {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := s.db.ExecContext(ctx,
		`DELETE FROM worker_registry WHERE id = ?`, workerID)
	if err != nil {
		s.logger.Warn("worker registry: delete failed",
			"node_id", workerID, "error", err)
	}
	return nil
}

// LoadAll hydrates the registry at startup.
func (s *SQLitePersistentStore) LoadAll(ctx context.Context) ([]*Worker, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, name, ip, port, status, capabilities,
			max_channels, current_channels, npu_tops, cpu_cores, memory_mb,
			models, last_seen, registered_at,
			endpoints, latest_metrics, model_configs,
			protocol_version, software_version, instance_id
		FROM worker_registry`)
	if err != nil {
		return nil, fmt.Errorf("load worker registry: %w", err)
	}
	defer rows.Close()

	var out []*Worker
	for rows.Next() {
		w := &Worker{}
		var (
			capsJSON, modelsJSON, endpointsJSON, metricsJSON, modelCfgsJSON string
			lastSeenUnix, registeredAtUnix                                 int64
		)
		if err := rows.Scan(
			&w.ID, &w.Name, &w.IP, &w.Port, &w.Status, &capsJSON,
			&w.MaxChannels, &w.CurrentChannels, &w.NPUTops, &w.CPUCores, &w.MemoryMB,
			&modelsJSON, &lastSeenUnix, &registeredAtUnix,
			&endpointsJSON, &metricsJSON, &modelCfgsJSON,
			&w.ProtocolVersion, &w.SoftwareVersion, &w.InstanceID,
		); err != nil {
			s.logger.Warn("worker registry: scan failed", "error", err)
			continue
		}
		_ = json.Unmarshal([]byte(capsJSON), &w.Capabilities)
		_ = json.Unmarshal([]byte(modelsJSON), &w.Models)
		_ = json.Unmarshal([]byte(endpointsJSON), &w.Endpoints)
		_ = json.Unmarshal([]byte(metricsJSON), &w.LatestMetrics)
		_ = json.Unmarshal([]byte(modelCfgsJSON), &w.ModelConfigs)
		w.LastSeen = time.Unix(lastSeenUnix, 0)
		w.RegisteredAt = time.Unix(registeredAtUnix, 0)
		out = append(out, w)
	}
	return out, nil
}

// ---------------------------------------------------------------------
// InMemoryPersistentStore — for unit tests and dev mode
// ---------------------------------------------------------------------

// InMemoryPersistentStore is a PersistentStore that keeps everything in a
// goroutine-safe map. It is used by:
//
//   - Unit tests that don't want SQLite involved.
//   - Dev / sandbox runs where SQLite isn't available.
type InMemoryPersistentStore struct {
	mu      sync.RWMutex
	workers map[string]*Worker
	logger  *slog.Logger
}

func NewInMemoryPersistentStore(logger *slog.Logger) *InMemoryPersistentStore {
	if logger == nil {
		logger = slog.Default()
	}
	return &InMemoryPersistentStore{
		workers: make(map[string]*Worker),
		logger:  logger,
	}
}

func (s *InMemoryPersistentStore) SaveWorker(_ context.Context, w *Worker) error {
	if w == nil || w.ID == "" {
		return nil
	}
	// Deep-copy to avoid the caller mutating our persisted snapshot.
	snap := *w
	snap.Capabilities = append([]string(nil), w.Capabilities...)
	snap.Models = append([]string(nil), w.Models...)
	s.mu.Lock()
	s.workers[w.ID] = &snap
	s.mu.Unlock()
	return nil
}

func (s *InMemoryPersistentStore) DeleteWorker(_ context.Context, id string) error {
	s.mu.Lock()
	delete(s.workers, id)
	s.mu.Unlock()
	return nil
}

func (s *InMemoryPersistentStore) LoadAll(_ context.Context) ([]*Worker, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]*Worker, 0, len(s.workers))
	for _, w := range s.workers {
		snap := *w
		snap.Capabilities = append([]string(nil), w.Capabilities...)
		snap.Models = append([]string(nil), w.Models...)
		out = append(out, &snap)
	}
	return out, nil
}
