/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    auth.go
 * @Brief     :    User, API token and role storage access objects.
 * @History   :
 *    2026-08-10 注释补全
 *------------------------------------------------------------------------------
 */

package storage

import (
	"database/sql"
	"fmt"
	"golang.org/x/crypto/bcrypt"
	"time"
)

// User represents a user in the system
type User struct {
	ID           string `json:"id"`
	Username     string `json:"username"`
	PasswordHash string `json:"-"`
	Email        string `json:"email"`
	Role         string `json:"role"`
	Enabled      bool   `json:"enabled"`
	LastLoginAt  int64  `json:"last_login_at"`
	CreatedAt    int64  `json:"created_at"`
	UpdatedAt    int64  `json:"updated_at"`
}

// APIToken represents an API token for programmatic access
type APIToken struct {
	ID         string `json:"id"`
	UserID     string `json:"user_id"`
	Name       string `json:"name"`
	TokenHash  string `json:"-"`
	ExpiresAt  int64  `json:"expires_at"`
	CreatedAt  int64  `json:"created_at"`
	LastUsedAt int64  `json:"last_used_at"`
}

// Role represents a role with permissions
type Role struct {
	ID          string   `json:"id"`
	Name        string   `json:"name"`
	Permissions []string `json:"permissions"`
	Description string   `json:"description"`
}

// UserDAO handles user database operations
type UserDAO struct {
	db *DB
}

// NewUserDAO creates a new UserDAO
func NewUserDAO(db *DB) *UserDAO {
	return &UserDAO{db: db}
}

// Init creates the auth tables
func (d *UserDAO) Init() error {
	_, err := d.db.Exec(`
		CREATE TABLE IF NOT EXISTS users (
			id TEXT PRIMARY KEY,
			username TEXT UNIQUE NOT NULL,
			password_hash TEXT NOT NULL,
			email TEXT,
			role TEXT DEFAULT 'viewer',
			enabled INTEGER DEFAULT 1,
			last_login_at INTEGER DEFAULT 0,
			created_at INTEGER NOT NULL,
			updated_at INTEGER NOT NULL
		)`)
	if err != nil {
		return fmt.Errorf("create users table: %w", err)
	}

	_, err = d.db.Exec(`
		CREATE TABLE IF NOT EXISTS api_tokens (
			id TEXT PRIMARY KEY,
			user_id TEXT NOT NULL,
			name TEXT NOT NULL,
			token_hash TEXT UNIQUE NOT NULL,
			expires_at INTEGER DEFAULT 0,
			created_at INTEGER NOT NULL,
			last_used_at INTEGER DEFAULT 0,
			FOREIGN KEY (user_id) REFERENCES users(id)
		)`)
	if err != nil {
		return fmt.Errorf("create api_tokens table: %w", err)
	}

	var count int
	d.db.QueryRow("SELECT COUNT(*) FROM users WHERE username = 'admin'").Scan(&count)
	if count == 0 {
		now := time.Now().Unix()
		_, err = d.db.Exec(`
			INSERT INTO users (id, username, password_hash, email, role, enabled, created_at, updated_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
			"admin", "admin", "$2b$10$womjvEWvUg92uxJiDF1lVOIqaYY2nrSiOA97GkVaZ3vH0Ii.k1MTa",
			"admin@example.com", "admin", true, now, now)
		if err != nil {
			return fmt.Errorf("create default admin: %w", err)
		}
	}

	return nil
}

// GetByUsername returns a user by username
func (d *UserDAO) GetByUsername(username string) (*User, error) {
	u := &User{}
	err := d.db.QueryRow(`
		SELECT id, username, password_hash, email, role, enabled, last_login_at, created_at, updated_at
		FROM users WHERE username = ?`, username).Scan(
		&u.ID, &u.Username, &u.PasswordHash, &u.Email, &u.Role, &u.Enabled, &u.LastLoginAt, &u.CreatedAt, &u.UpdatedAt)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return u, nil
}

// GetByID returns a user by ID
func (d *UserDAO) GetByID(id string) (*User, error) {
	u := &User{}
	err := d.db.QueryRow(`
		SELECT id, username, password_hash, email, role, enabled, last_login_at, created_at, updated_at
		FROM users WHERE id = ?`, id).Scan(
		&u.ID, &u.Username, &u.PasswordHash, &u.Email, &u.Role, &u.Enabled, &u.LastLoginAt, &u.CreatedAt, &u.UpdatedAt)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return u, nil
}

// Create creates a new user
func (d *UserDAO) Create(u *User) error {
	now := time.Now().Unix()
	u.CreatedAt = now
	u.UpdatedAt = now
	_, err := d.db.Exec(`
		INSERT INTO users (id, username, password_hash, email, role, enabled, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		u.ID, u.Username, u.PasswordHash, u.Email, u.Role, u.Enabled, u.CreatedAt, u.UpdatedAt)
	return err
}

// Update updates a user
func (d *UserDAO) Update(u *User) error {
	u.UpdatedAt = time.Now().Unix()
	_, err := d.db.Exec(`
		UPDATE users SET username=?, email=?, role=?, enabled=?, updated_at=?
		WHERE id=?`,
		u.Username, u.Email, u.Role, u.Enabled, u.UpdatedAt, u.ID)
	return err
}

// UpdatePassword updates user password
func (d *UserDAO) UpdatePassword(id, passwordHash string) error {
	_, err := d.db.Exec("UPDATE users SET password_hash=?, updated_at=? WHERE id=?", passwordHash, time.Now().Unix(), id)
	return err
}

// UpdateLastLogin updates last login timestamp
func (d *UserDAO) UpdateLastLogin(id string) error {
	_, err := d.db.Exec("UPDATE users SET last_login_at=? WHERE id=?", time.Now().Unix(), id)
	return err
}

// ValidateUserActive 是 P0 ChatEngine.UserValidator 的实现.
// 返回 nil 表示 user 存在且 enabled; 否则返回 error 说明原因.
//
// 错误语义:
//   - "user not found" - userID 不存在
//   - "user disabled"  - 存在但 enabled=0
func (d *UserDAO) ValidateUserActive(userID string) error {
	if userID == "" {
		return fmt.Errorf("user not found: empty userID")
	}
	var enabled int
	err := d.db.QueryRow("SELECT enabled FROM users WHERE id = ?", userID).Scan(&enabled)
	if err == sql.ErrNoRows {
		return fmt.Errorf("user not found: %s", userID)
	}
	if err != nil {
		return fmt.Errorf("user validation query: %w", err)
	}
	if enabled == 0 {
		return fmt.Errorf("user disabled: %s", userID)
	}
	return nil
}

// Delete deletes a user
func (d *UserDAO) Delete(id string) error {
	_, err := d.db.Exec("DELETE FROM users WHERE id=?", id)
	return err
}

// List 列出用户 (P1)
func (d *UserDAO) List(limit, offset int) ([]*User, error) {
	rows, err := d.db.Query(`
	SELECT id, username, password_hash, email, role, enabled, last_login_at, created_at, updated_at
	FROM users ORDER BY created_at DESC LIMIT ? OFFSET ?
	`, limit, offset)
	if err != nil {
		return nil, fmt.Errorf("list users: %w", err)
	}
	defer rows.Close()

	var users []*User
	for rows.Next() {
		u := &User{}
		if err := rows.Scan(&u.ID, &u.Username, &u.PasswordHash, &u.Email, &u.Role, &u.Enabled, &u.LastLoginAt, &u.CreatedAt, &u.UpdatedAt); err != nil {
			return nil, err
		}
		users = append(users, u)
	}
	return users, nil
}

// Count 统计 user 总数 (P1)
func (d *UserDAO) Count() (int, error) {
	var n int
	err := d.db.QueryRow("SELECT COUNT(*) FROM users").Scan(&n)
	if err != nil {
		return 0, err
	}
	return n, nil
}

// HashPassword 是 P1 helper, 用 bcrypt 哈希密码.
func HashPassword(plain string) (string, error) {
	b, err := bcrypt.GenerateFromPassword([]byte(plain), bcrypt.DefaultCost)
	if err != nil {
		return "", err
	}
	return string(b), nil
}

// VerifyPassword 校验密码 (P1)
func VerifyPassword(hash, plain string) bool {
	return bcrypt.CompareHashAndPassword([]byte(hash), []byte(plain)) == nil
}

// CreateToken creates an API token
func (d *UserDAO) CreateToken(t *APIToken) error {
	t.CreatedAt = time.Now().Unix()
	_, err := d.db.Exec(`
		INSERT INTO api_tokens (id, user_id, name, token_hash, expires_at, created_at, last_used_at)
		VALUES (?, ?, ?, ?, ?, ?, ?)`,
		t.ID, t.UserID, t.Name, t.TokenHash, t.ExpiresAt, t.CreatedAt, t.CreatedAt)
	return err
}

// GetTokenByHash returns a token by its hash
func (d *UserDAO) GetTokenByHash(hash string) (*APIToken, error) {
	t := &APIToken{}
	err := d.db.QueryRow(`
		SELECT id, user_id, name, token_hash, expires_at, created_at, last_used_at
		FROM api_tokens WHERE token_hash = ?`, hash).Scan(
		&t.ID, &t.UserID, &t.Name, &t.TokenHash, &t.ExpiresAt, &t.CreatedAt, &t.LastUsedAt)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return t, nil
}

// UpdateTokenLastUsed updates the last used timestamp
func (d *UserDAO) UpdateTokenLastUsed(id string) error {
	_, err := d.db.Exec("UPDATE api_tokens SET last_used_at=? WHERE id=?", time.Now().Unix(), id)
	return err
}

// DeleteToken deletes an API token
func (d *UserDAO) DeleteToken(id string) error {
	_, err := d.db.Exec("DELETE FROM api_tokens WHERE id=?", id)
	return err
}

// ListTokensByUser returns all tokens for a user
func (d *UserDAO) ListTokensByUser(userID string) ([]*APIToken, error) {
	rows, err := d.db.Query(`
		SELECT id, user_id, name, expires_at, created_at, last_used_at
		FROM api_tokens WHERE user_id = ?`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var tokens []*APIToken
	for rows.Next() {
		t := &APIToken{}
		if err := rows.Scan(&t.ID, &t.UserID, &t.Name, &t.ExpiresAt, &t.CreatedAt, &t.LastUsedAt); err != nil {
			return nil, err
		}
		tokens = append(tokens, t)
	}
	return tokens, nil
}

// GetRoles returns available roles with permissions
func (d *UserDAO) GetRoles() []Role {
	return []Role{
		{
			ID:          "admin",
			Name:        "Administrator",
			Permissions: []string{"*"},
			Description: "Full system access",
		},
		{
			ID:          "operator",
			Name:        "Operator",
			Permissions: []string{"cameras:*", "streams:*", "models:read", "rules:*", "alerts:*", "search:*"},
			Description: "Camera and stream management",
		},
		{
			ID:          "viewer",
			Name:        "Viewer",
			Permissions: []string{"cameras:read", "streams:read", "search:read", "alerts:read"},
			Description: "Read-only access",
		},
	}
}
