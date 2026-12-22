/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    manage_users.go
 * @Brief     :    P1: manage_users Agent - admin-only user CRUD via chat.
 *                  Actions: list, get, create, update (role/enabled), delete, reset_password.
 *                  P0 self-lock rules enforced here.
 * @History   :
 *    2026-10-13 Initial
 *------------------------------------------------------------------------------
 */

package management

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"time"

	"github.com/rivision/rivision_hub/hub_app/internal/agent"
	"github.com/rivision/rivision_hub/hub_app/internal/agent/agentcommon"
	"github.com/rivision/rivision_hub/hub_app/internal/storage"
)

// ManageUsersAgent implements the manage_users Agent.
type ManageUsersAgent struct {
	userDAO  *storage.UserDAO
	auditDAO *storage.AuditDAO
	logger   *slog.Logger
}

// NewManageUsersAgent 构造 manage_users Agent.
func NewManageUsersAgent(userDAO *storage.UserDAO, auditDAO *storage.AuditDAO, logger *slog.Logger) *ManageUsersAgent {
	if logger == nil {
		logger = slog.Default()
	}
	return &ManageUsersAgent{
		userDAO:  userDAO,
		auditDAO: auditDAO,
		logger:   logger,
	}
}

// manageUsersValidActions P0 FIX (2026-11-05): 用于 agentcommon.EmitUnknownActionError
//
//	与 schema enum 保持一致.
var manageUsersValidActions = []string{
	"list", "get", "create", "update", "delete", "reset_password",
}

func (a *ManageUsersAgent) Name() string {
	return "manage_users"
}

func (a *ManageUsersAgent) Description() string {
	return `用户管理: 列出/查询/创建/修改/删除用户, 重置密码, 分配角色.
参数:
- action (必填): "list" | "get" | "create" | "update" | "delete" | "reset_password"
- user_id (get/update/delete/reset_password): 目标用户 ID
- username (create 必填): 用户名
- password (create 必填, min 8): 密码
- role (create 必填, update 可选): admin/operator/viewer/api
- email (可选): 邮箱
- enabled (update 可选): bool
- new_password (reset_password 必填, min 8): 新密码
- limit / offset (list): 分页
注意: 修改 / 删除 / 重置密码 / 分配角色 都需要 confirm_token.`
}

func (a *ManageUsersAgent) Parameters() json.RawMessage {
	return json.RawMessage(`{
  "type": "object",
  "properties": {
    "action": {
      "type": "string",
      "enum": ["list", "get", "create", "update", "delete", "reset_password"]
    },
    "user_id": {"type": "string"},
    "username": {"type": "string", "minLength": 3},
    "password": {"type": "string", "minLength": 8},
    "new_password": {"type": "string", "minLength": 8},
    "role": {"type": "string", "enum": ["admin", "operator", "viewer", "api"]},
    "email": {"type": "string"},
    "enabled": {"type": "boolean"},
    "limit": {"type": "integer"},
    "offset": {"type": "integer"}
  },
  "required": ["action"]
}`)
}

func (a *ManageUsersAgent) Run(ctx context.Context, args map[string]any,
	session *agent.Session) (<-chan *agent.AgentEvent, error) {
	events := make(chan *agent.AgentEvent, 50)

	go func() {
		defer close(events)

		// admin check
		if session != nil && session.UserRole != "" && session.UserRole != agent.RoleAdmin {
			events <- agent.NewAgentError(a.Name(),
				fmt.Errorf("admin role required (current: %s)", session.UserRole))
			events <- agent.NewAgentEnd(a.Name())
			return
		}

		// ★ P0 FIX (2026-11-05, bug #empty-action-unknown-action):
		//   历史默认是 "" ⇒ 缺 action 时落到 default 分支 ⇒ `unknown action: `
		//   (动作名为空, 用户完全看不懂). 改为 enum 首个成员 "list" (只读),
		//   与"用户没指定要做什么 ⇒ 先看看列表"的兜底语义一致.
		action := agentcommon.GetString(args, "action", "list")
		userID := agentcommon.GetString(args, "user_id", "")

		events <- agent.NewAgentStart(a.Name(), args)

		switch action {
		case "list":
			limit := int(agentcommon.GetInt(args, "limit", 50))
			offset := int(agentcommon.GetInt(args, "offset", 0))
			a.handleList(events, limit, offset)
		case "get":
			a.handleGet(events, userID)
		case "create":
			a.handleCreate(events, args, session)
		case "update":
			a.handleUpdate(events, userID, args, session)
		case "delete":
			a.handleDelete(events, userID, session)
		case "reset_password":
			a.handleResetPassword(events, userID, args, session)
		default:
			// ★ P0 FIX (2026-11-05): 统一错误格式 + 拼写纠错建议
			//   (历史裸 `unknown action: %s`, action 为空时输出不可读).
			agentcommon.EmitUnknownActionError(events, a.Name(), action, manageUsersValidActions)
		}

		events <- agent.NewAgentEnd(a.Name())
	}()

	return events, nil
}

func (a *ManageUsersAgent) handleList(events chan<- *agent.AgentEvent, limit, offset int) {
	users, err := a.userDAO.List(limit, offset)
	if err != nil {
		events <- agent.NewAgentError(a.Name(), err)
		return
	}
	total, _ := a.userDAO.Count()
	// 不返回 password_hash
	for _, u := range users {
		u.PasswordHash = ""
	}
	events <- agent.NewDataEvent(a.Name(), "user_list", map[string]any{
		"users":  users,
		"total":  total,
		"limit":  limit,
		"offset": offset,
	})
	events <- agent.NewTextDelta(a.Name(), fmt.Sprintf("👥 用户列表 (共 %d):", total))
}

func (a *ManageUsersAgent) handleGet(events chan<- *agent.AgentEvent, userID string) {
	if userID == "" {
		events <- agent.NewAgentError(a.Name(), fmt.Errorf("user_id required"))
		return
	}
	u, err := a.userDAO.GetByID(userID)
	if err != nil {
		events <- agent.NewAgentError(a.Name(), fmt.Errorf("user not found: %s", userID))
		return
	}
	u.PasswordHash = ""
	events <- agent.NewDataEvent(a.Name(), "user_detail", u)
	events <- agent.NewTextDelta(a.Name(), fmt.Sprintf("👤 %s (role=%s, enabled=%v)", u.Username, u.Role, u.Enabled))
}

func (a *ManageUsersAgent) handleCreate(events chan<- *agent.AgentEvent, args map[string]any, session *agent.Session) {
	username := agentcommon.GetString(args, "username", "")
	password := agentcommon.GetString(args, "password", "")
	role := agentcommon.GetString(args, "role", "")
	email := agentcommon.GetString(args, "email", "")

	if username == "" || password == "" || role == "" {
		events <- agent.NewAgentError(a.Name(), fmt.Errorf("username/password/role required"))
		return
	}
	if !isValidRole(role) {
		events <- agent.NewAgentError(a.Name(), fmt.Errorf("invalid role: %s", role))
		return
	}
	if len(password) < 8 {
		events <- agent.NewAgentError(a.Name(), fmt.Errorf("password must be at least 8 chars"))
		return
	}

	pwHash, err := storage.HashPassword(password)
	if err != nil {
		events <- agent.NewAgentError(a.Name(), err)
		return
	}
	u := &storage.User{
		ID:           randomID(),
		Username:     username,
		Email:        email,
		PasswordHash: pwHash,
		Role:         role,
		Enabled:      true,
		CreatedAt:    time.Now().Unix(),
		UpdatedAt:    time.Now().Unix(),
	}
	if err := a.userDAO.Create(u); err != nil {
		a.writeAudit(session, "user.create", u.ID, "failure", err.Error())
		events <- agent.NewAgentError(a.Name(), err)
		return
	}

	a.writeAudit(session, "user.create", u.ID, "success", "")

	u.PasswordHash = ""
	events <- agent.NewDataEvent(a.Name(), "user_created", u)
	events <- agent.NewTextDelta(a.Name(), fmt.Sprintf("✅ 已创建用户: %s (id=%s, role=%s)", u.Username, u.ID, u.Role))
}

func (a *ManageUsersAgent) handleUpdate(events chan<- *agent.AgentEvent, userID string, args map[string]any, session *agent.Session) {
	if userID == "" {
		events <- agent.NewAgentError(a.Name(), fmt.Errorf("user_id required"))
		return
	}
	u, err := a.userDAO.GetByID(userID)
	if err != nil {
		events <- agent.NewAgentError(a.Name(), fmt.Errorf("user not found: %s", userID))
		return
	}

	// P0 self-lock checks (ChatRouter also checks, defense-in-depth)
	if session != nil && userID == session.UserID {
		if newEnabled, ok := args["enabled"].(bool); ok && !newEnabled {
			a.writeAudit(session, "user.update", userID, "blocked", "self-disable")
			events <- agent.NewAgentError(a.Name(), fmt.Errorf("不能禁用自己的账号"))
			return
		}
		if newRole, ok := args["role"].(string); ok && newRole != "admin" {
			a.writeAudit(session, "user.update", userID, "blocked", "self-demote")
			events <- agent.NewAgentError(a.Name(), fmt.Errorf("不能降级自己的角色"))
			return
		}
	}

	// last-admin check
	if newRole, ok := args["role"].(string); ok && newRole != "admin" {
		if a.isLastAdmin(userID) {
			a.writeAudit(session, "user.update", userID, "blocked", "last admin demote")
			events <- agent.NewAgentError(a.Name(), fmt.Errorf("不能降级最后一个 admin"))
			return
		}
	}

	changed := false
	if email, ok := args["email"].(string); ok {
		u.Email = email
		changed = true
	}
	if role, ok := args["role"].(string); ok {
		if !isValidRole(role) {
			events <- agent.NewAgentError(a.Name(), fmt.Errorf("invalid role: %s", role))
			return
		}
		u.Role = role
		changed = true
	}
	if enabled, ok := args["enabled"].(bool); ok {
		u.Enabled = enabled
		changed = true
	}
	if !changed {
		events <- agent.NewAgentError(a.Name(), fmt.Errorf("no fields to update"))
		return
	}
	u.UpdatedAt = time.Now().Unix()
	if err := a.userDAO.Update(u); err != nil {
		a.writeAudit(session, "user.update", userID, "failure", err.Error())
		events <- agent.NewAgentError(a.Name(), err)
		return
	}
	a.writeAudit(session, "user.update", userID, "success", "")
	u.PasswordHash = ""
	events <- agent.NewDataEvent(a.Name(), "user_updated", u)
	events <- agent.NewTextDelta(a.Name(), fmt.Sprintf("✅ 已更新用户 %s", u.Username))
}

func (a *ManageUsersAgent) handleDelete(events chan<- *agent.AgentEvent, userID string, session *agent.Session) {
	if userID == "" {
		events <- agent.NewAgentError(a.Name(), fmt.Errorf("user_id required"))
		return
	}
	// P0 self-lock
	if session != nil && userID == session.UserID {
		a.writeAudit(session, "user.delete", userID, "blocked", "self-delete")
		events <- agent.NewAgentError(a.Name(), fmt.Errorf("不能删除自己"))
		return
	}
	if a.isLastAdmin(userID) {
		a.writeAudit(session, "user.delete", userID, "blocked", "last admin")
		events <- agent.NewAgentError(a.Name(), fmt.Errorf("不能删除最后一个 admin"))
		return
	}
	if err := a.userDAO.Delete(userID); err != nil {
		a.writeAudit(session, "user.delete", userID, "failure", err.Error())
		events <- agent.NewAgentError(a.Name(), err)
		return
	}
	a.writeAudit(session, "user.delete", userID, "success", "")
	events <- agent.NewDataEvent(a.Name(), "user_deleted", map[string]any{"id": userID})
	events <- agent.NewTextDelta(a.Name(), fmt.Sprintf("🗑️ 已删除用户 %s", userID))
}

func (a *ManageUsersAgent) handleResetPassword(events chan<- *agent.AgentEvent, userID string, args map[string]any, session *agent.Session) {
	if userID == "" {
		events <- agent.NewAgentError(a.Name(), fmt.Errorf("user_id required"))
		return
	}
	newPassword := agentcommon.GetString(args, "new_password", "")
	if len(newPassword) < 8 {
		events <- agent.NewAgentError(a.Name(), fmt.Errorf("new_password must be at least 8 chars"))
		return
	}
	pwHash, err := storage.HashPassword(newPassword)
	if err != nil {
		events <- agent.NewAgentError(a.Name(), err)
		return
	}
	if err := a.userDAO.UpdatePassword(userID, pwHash); err != nil {
		a.writeAudit(session, "user.reset_password", userID, "failure", err.Error())
		events <- agent.NewAgentError(a.Name(), err)
		return
	}
	a.writeAudit(session, "user.reset_password", userID, "success", "")
	events <- agent.NewDataEvent(a.Name(), "password_reset", map[string]any{"id": userID})
	events <- agent.NewTextDelta(a.Name(), fmt.Sprintf("🔑 已重置用户 %s 的密码", userID))
}

// isLastAdmin 查 target 是不是唯一 admin.
func (a *ManageUsersAgent) isLastAdmin(targetID string) bool {
	users, err := a.userDAO.List(1000, 0)
	if err != nil {
		a.logger.Warn("isLastAdmin: list failed", "error", err)
		return false
	}
	adminCount := 0
	targetIsAdmin := false
	for _, u := range users {
		if u.Role == "admin" && u.Enabled {
			adminCount++
			if u.ID == targetID {
				targetIsAdmin = true
			}
		}
	}
	return targetIsAdmin && adminCount == 1
}

func (a *ManageUsersAgent) writeAudit(session *agent.Session, action, targetID, result, errMsg string) {
	if a.auditDAO == nil || session == nil {
		return
	}
	entry := &storage.AuditEntry{
		UserID:     session.UserID,
		Action:     action,
		TargetType: "user",
		TargetID:   targetID,
		Result:     result,
		ErrorMsg:   errMsg,
		Timestamp:  time.Now().UTC(),
	}
	if err := a.auditDAO.Insert(entry); err != nil {
		a.logger.Error("audit insert failed", "error", err, "action", action)
	}
}

func isValidRole(role string) bool {
	switch role {
	case "admin", "operator", "viewer", "api":
		return true
	}
	return false
}

// randomID 用 timestamp 生成一个伪 UUID (避免额外 import).
// 真生产用 google/uuid, 这里不引.
func randomID() string {
	return fmt.Sprintf("u-%d", time.Now().UnixNano())
}
