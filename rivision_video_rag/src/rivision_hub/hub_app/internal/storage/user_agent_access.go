/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    user_agent_access.go
 * @Brief     :    UserAgentAccess DAO - per-user agent visibility override.
 *                  Allows admin to grant/revoke specific agents to specific users,
 *                  overriding the default role-based visibility filter.
 * @History   :
 *    2026-10-13 Initial: P2.2 user agent access override table
 *------------------------------------------------------------------------------
 */

package storage

import (
	"database/sql"
	"fmt"
	"log/slog"
	"time"
)

// UserAgentAccess represents one user-agent permission grant/revoke.
type UserAgentAccess struct {
	ID        int64  `json:"id"`
	UserID    string `json:"user_id"`
	AgentName string `json:"agent_name"`
	// Access: "grant" (allow) or "revoke" (deny)
	//   - grant: user gets access to this agent regardless of role default
	//   - revoke: user is denied even if role default allows
	Access    string    `json:"access"` // "grant" or "revoke"
	GrantedBy string    `json:"granted_by,omitempty"`
	Reason    string    `json:"reason,omitempty"`
	ExpiresAt time.Time `json:"expires_at,omitempty"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

// UserAgentAccessDAO is the user_agent_access table DAO.
type UserAgentAccessDAO struct {
	db     *DB
	logger *slog.Logger
}

// NewUserAgentAccessDAO constructs a UserAgentAccessDAO.
func NewUserAgentAccessDAO(db *DB, logger *slog.Logger) *UserAgentAccessDAO {
	if logger == nil {
		logger = slog.Default()
	}
	return &UserAgentAccessDAO{db: db, logger: logger}
}

// Init creates the user_agent_access table (idempotent).
func (d *UserAgentAccessDAO) Init() error {
	if _, err := d.db.Exec(`
	CREATE TABLE IF NOT EXISTS user_agent_access (
		id         INTEGER PRIMARY KEY AUTOINCREMENT,
		user_id    TEXT NOT NULL,
		agent_name TEXT NOT NULL,
		access     TEXT NOT NULL CHECK(access IN ('grant', 'revoke')),
		granted_by TEXT,
		reason     TEXT,
		expires_at INTEGER,
		created_at INTEGER NOT NULL,
		updated_at INTEGER NOT NULL,
		UNIQUE(user_id, agent_name)
	);
	`); err != nil {
		return fmt.Errorf("create user_agent_access table: %w", err)
	}

	indexes := []string{
		`CREATE INDEX IF NOT EXISTS idx_uaa_user_id ON user_agent_access(user_id)`,
		`CREATE INDEX IF NOT EXISTS idx_uaa_agent_name ON user_agent_access(agent_name)`,
	}
	for _, idx := range indexes {
		if _, err := d.db.Exec(idx); err != nil {
			d.logger.Warn("create index failed", "error", err)
		}
	}

	d.logger.Info("user_agent_access table initialized")
	return nil
}

// Upsert inserts or updates an access record.
func (d *UserAgentAccessDAO) Upsert(a *UserAgentAccess) error {
	if a.CreatedAt.IsZero() {
		a.CreatedAt = time.Now().UTC()
	}
	a.UpdatedAt = time.Now().UTC()

	var expiresAt *int64
	if !a.ExpiresAt.IsZero() {
		ts := a.ExpiresAt.Unix()
		expiresAt = &ts
	}

	_, err := d.db.Exec(`
	INSERT INTO user_agent_access (user_id, agent_name, access, granted_by, reason, expires_at, created_at, updated_at)
	VALUES (?, ?, ?, ?, ?, ?, ?, ?)
	ON CONFLICT(user_id, agent_name) DO UPDATE SET
		access = excluded.access,
		granted_by = excluded.granted_by,
		reason = excluded.reason,
		expires_at = excluded.expires_at,
		updated_at = excluded.updated_at
	`,
		a.UserID, a.AgentName, a.Access, a.GrantedBy, a.Reason, expiresAt,
		a.CreatedAt.Unix(), a.UpdatedAt.Unix(),
	)
	if err != nil {
		return fmt.Errorf("upsert user_agent_access: %w", err)
	}
	return nil
}

// GetByUser returns all access records for a user.
func (d *UserAgentAccessDAO) GetByUser(userID string) ([]*UserAgentAccess, error) {
	rows, err := d.db.Query(`
	SELECT id, user_id, agent_name, access, granted_by, reason, expires_at, created_at, updated_at
	FROM user_agent_access
	WHERE user_id = ?
	ORDER BY updated_at DESC
	`, userID)
	if err != nil {
		return nil, fmt.Errorf("query user_agent_access: %w", err)
	}
	defer rows.Close()
	return d.scanRows(rows)
}

// GetByUserAndAgent_ returns a single access record (the underlying method).
func (d *UserAgentAccessDAO) GetByUserAndAgent_(userID, agentName string) (*UserAgentAccess, error) {
	row := d.db.QueryRow(`
	SELECT id, user_id, agent_name, access, granted_by, reason, expires_at, created_at, updated_at
	FROM user_agent_access
	WHERE user_id = ? AND agent_name = ?
	`, userID, agentName)
	return d.scanRow(row)
}

// Delete removes an access record.
func (d *UserAgentAccessDAO) Delete(userID, agentName string) error {
	_, err := d.db.Exec(`DELETE FROM user_agent_access WHERE user_id = ? AND agent_name = ?`,
		userID, agentName)
	if err != nil {
		return fmt.Errorf("delete user_agent_access: %w", err)
	}
	return nil
}

// ListByAgent returns all users with a particular access setting for an agent.
func (d *UserAgentAccessDAO) ListByAgent(agentName, access string) ([]*UserAgentAccess, error) {
	rows, err := d.db.Query(`
	SELECT id, user_id, agent_name, access, granted_by, reason, expires_at, created_at, updated_at
	FROM user_agent_access
	WHERE agent_name = ? AND access = ?
	ORDER BY updated_at DESC
	`, agentName, access)
	if err != nil {
		return nil, fmt.Errorf("list by agent: %w", err)
	}
	defer rows.Close()
	return d.scanRows(rows)
}

// scanRow scans a single row.
func (d *UserAgentAccessDAO) scanRow(row *sql.Row) (*UserAgentAccess, error) {
	a := &UserAgentAccess{}
	var grantedBy, reason sql.NullString
	var expiresAt sql.NullInt64
	var createdAt, updatedAt int64
	err := row.Scan(&a.ID, &a.UserID, &a.AgentName, &a.Access,
		&grantedBy, &reason, &expiresAt, &createdAt, &updatedAt)
	if err != nil {
		if err == sql.ErrNoRows {
			return nil, nil
		}
		return nil, err
	}
	a.GrantedBy = grantedBy.String
	a.Reason = reason.String
	if expiresAt.Valid {
		a.ExpiresAt = time.Unix(expiresAt.Int64, 0).UTC()
	}
	a.CreatedAt = time.Unix(createdAt, 0).UTC()
	a.UpdatedAt = time.Unix(updatedAt, 0).UTC()
	return a, nil
}

// scanRows scans multiple rows.
func (d *UserAgentAccessDAO) scanRows(rows *sql.Rows) ([]*UserAgentAccess, error) {
	var result []*UserAgentAccess
	for rows.Next() {
		a := &UserAgentAccess{}
		var grantedBy, reason sql.NullString
		var expiresAt sql.NullInt64
		var createdAt, updatedAt int64
		if err := rows.Scan(&a.ID, &a.UserID, &a.AgentName, &a.Access,
			&grantedBy, &reason, &expiresAt, &createdAt, &updatedAt); err != nil {
			return nil, err
		}
		a.GrantedBy = grantedBy.String
		a.Reason = reason.String
		if expiresAt.Valid {
			a.ExpiresAt = time.Unix(expiresAt.Int64, 0).UTC()
		}
		a.CreatedAt = time.Unix(createdAt, 0).UTC()
		a.UpdatedAt = time.Unix(updatedAt, 0).UTC()
		result = append(result, a)
	}
	return result, nil
}

// GetByUserAndAgent implements agent.UserAccessChecker interface.
// Returns (grant, found, err):
//   - grant: true if access="grant", false if access="revoke"
//   - found: true if a record exists
//   - err: any DB error
func (d *UserAgentAccessDAO) GetByUserAndAgent(userID, agentName string) (bool, bool, error) {
	a, err := d.GetByUserAndAgent_(userID, agentName)
	if err != nil {
		return false, false, err
	}
	if a == nil {
		return false, false, nil
	}
	return a.Access == "grant", true, nil
}
