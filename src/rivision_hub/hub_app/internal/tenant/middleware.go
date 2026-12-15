/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    middleware.go
 * @Brief     :    Tenant middleware for request context injection.
 * @History   :
 *    2026-10-10 Initial: Phase 2 Week 14 Multi-Tenant Support
 *------------------------------------------------------------------------------
 */

package tenant

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/golang-jwt/jwt/v5"
)

// contextKey is a custom type for context keys to avoid collisions.
type contextKey string

const (
	tenantContextKey contextKey = "tenant_context"
)

// TenantMiddleware extracts tenant from request and injects into context.
type TenantMiddleware struct {
	store       TenantStore
	jwtSecret   []byte
	logger      *slog.Logger
	headerName  string
}

// NewTenantMiddleware creates a new tenant middleware.
func NewTenantMiddleware(store TenantStore, jwtSecret []byte, logger *slog.Logger) *TenantMiddleware {
	if logger == nil {
		logger = slog.Default()
	}
	return &TenantMiddleware{
		store:      store,
		jwtSecret:  jwtSecret,
		logger:     logger,
		headerName: "X-Tenant-ID",
	}
}

// Extract extracts tenant context from request.
func (m *TenantMiddleware) Extract() gin.HandlerFunc {
	return func(c *gin.Context) {
		tenantCtx := m.extractFromRequest(c)
		if tenantCtx == nil {
			c.Next()
			return
		}

		// Store in context
		c.Set(string(tenantContextKey), tenantCtx)
		c.Next()
	}
}

// extractFromRequest extracts tenant from various sources.
func (m *TenantMiddleware) extractFromRequest(c *gin.Context) *TenantContext {
	// 1. Try JWT token first
	if tenantCtx := m.extractFromJWT(c); tenantCtx != nil {
		return tenantCtx
	}

	// 2. Try X-Tenant-ID header
	if tenantCtx := m.extractFromHeader(c); tenantCtx != nil {
		return tenantCtx
	}

	// 3. Try subdomain
	if tenantCtx := m.extractFromSubdomain(c); tenantCtx != nil {
		return tenantCtx
	}

	return nil
}

// extractFromJWT extracts tenant from JWT token.
func (m *TenantMiddleware) extractFromJWT(c *gin.Context) *TenantContext {
	authHeader := c.GetHeader("Authorization")
	if authHeader == "" {
		return nil
	}

	parts := strings.SplitN(authHeader, " ", 2)
	if len(parts) != 2 || parts[0] != "Bearer" {
		return nil
	}

	tokenString := parts[1]

	// Parse JWT without verification first to get claims
	token, _, err := jwt.NewParser().ParseUnverified(tokenString, jwt.MapClaims{})
	if err != nil {
		m.logger.Debug("failed to parse JWT", "error", err)
		return nil
	}

	claims, ok := token.Claims.(jwt.MapClaims)
	if !ok {
		return nil
	}

	// Extract tenant ID from claims
	tenantID, _ := claims["tenant_id"].(string)
	if tenantID == "" {
		return nil
	}

	// Get tenant from store
	tenant, err := m.store.GetTenant(context.Background(), tenantID)
	if err != nil {
		m.logger.Warn("tenant not found", "tenant_id", tenantID)
		return nil
	}

	userID, _ := claims["user_id"].(string)
	role, _ := claims["role"].(string)

	tenantCtx := NewTenantContext(tenantID, tenant)
	if userID != "" {
		tenantCtx.SetUser(userID, role)
	}

	return tenantCtx
}

// extractFromHeader extracts tenant from X-Tenant-ID header.
func (m *TenantMiddleware) extractFromHeader(c *gin.Context) *TenantContext {
	tenantID := c.GetHeader(m.headerName)
	if tenantID == "" {
		return nil
	}

	tenant, err := m.store.GetTenant(context.Background(), tenantID)
	if err != nil {
		m.logger.Warn("tenant not found from header", "tenant_id", tenantID)
		return nil
	}

	return NewTenantContext(tenantID, tenant)
}

// extractFromSubdomain extracts tenant from subdomain.
func (m *TenantMiddleware) extractFromSubdomain(c *gin.Context) *TenantContext {
	host := c.Request.Host
	parts := strings.Split(host, ".")

	if len(parts) >= 2 {
		subdomain := parts[0]
		// Skip common non-tenant subdomains
		if subdomain == "www" || subdomain == "api" || subdomain == "admin" {
			return nil
		}

		tenant, err := m.store.GetTenant(context.Background(), subdomain)
		if err == nil && tenant != nil {
			return NewTenantContext(subdomain, tenant)
		}
	}

	return nil
}

// RequireTenant middleware ensures tenant context exists.
func (m *TenantMiddleware) RequireTenant() gin.HandlerFunc {
	return func(c *gin.Context) {
		tenantCtx := GetTenantContext(c)
		if tenantCtx == nil || tenantCtx.TenantID == "" {
			c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{
				"error": "tenant required",
			})
			return
		}

		if !tenantCtx.Tenant.IsActive() {
			c.AbortWithStatusJSON(http.StatusForbidden, gin.H{
				"error": "tenant inactive or expired",
			})
			return
		}

		c.Next()
	}
}

// RequireRole middleware ensures user has required role.
func (m *TenantMiddleware) RequireRole(requiredRoles ...string) gin.HandlerFunc {
	return func(c *gin.Context) {
		tenantCtx := GetTenantContext(c)
		if tenantCtx == nil {
			c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{
				"error": "authentication required",
			})
			return
		}

		hasRole := false
		for _, role := range requiredRoles {
			if tenantCtx.HasRole(role) {
				hasRole = true
				break
			}
		}

		if !hasRole {
			c.AbortWithStatusJSON(http.StatusForbidden, gin.H{
				"error": "insufficient permissions",
			})
			return
		}

		c.Next()
	}
}

// TenantStore defines the interface for tenant storage.
type TenantStore interface {
	// GetTenant retrieves a tenant by ID.
	GetTenant(ctx context.Context, id string) (*Tenant, error)

	// ListTenants lists all tenants.
	ListTenants(ctx context.Context) ([]*Tenant, error)

	// CreateTenant creates a new tenant.
	CreateTenant(ctx context.Context, tenant *Tenant) error

	// UpdateTenant updates an existing tenant.
	UpdateTenant(ctx context.Context, tenant *Tenant) error

	// DeleteTenant deletes a tenant.
	DeleteTenant(ctx context.Context, id string) error

	// GetTenantByEmail retrieves a tenant by email.
	GetTenantByEmail(ctx context.Context, email string) (*Tenant, error)

	// IncrementUsage increments usage for a resource.
	IncrementUsage(ctx context.Context, tenantID, resource string, value int64) error

	// GetUsage returns current usage for a tenant.
	GetUsage(ctx context.Context, tenantID string) (Quota, error)
}

// GetTenantContext retrieves tenant context from gin context.
func GetTenantContext(c *gin.Context) *TenantContext {
	if val, exists := c.Get(string(tenantContextKey)); exists {
		if ctx, ok := val.(*TenantContext); ok {
			return ctx
		}
	}
	return nil
}

// GetTenantContextFromRequest retrieves tenant context from standard http.Request.
func GetTenantContextFromRequest(r *http.Request) *TenantContext {
	if val := r.Context().Value(tenantContextKey); val != nil {
		if ctx, ok := val.(*TenantContext); ok {
			return ctx
		}
	}
	return nil
}

// WithTenantContext adds tenant context to standard context.
func WithTenantContext(ctx context.Context, tenantCtx *TenantContext) context.Context {
	return context.WithValue(ctx, tenantContextKey, tenantCtx)
}

// TenantIDFromContext extracts tenant ID from context.
func TenantIDFromContext(ctx context.Context) string {
	if val := ctx.Value(tenantContextKey); val != nil {
		if tenantCtx, ok := val.(*TenantContext); ok {
			return tenantCtx.TenantID
		}
	}
	return ""
}

// TenantFromContext extracts tenant from context.
func TenantFromContext(ctx context.Context) *Tenant {
	if val := ctx.Value(tenantContextKey); val != nil {
		if tenantCtx, ok := val.(*TenantContext); ok {
			return tenantCtx.Tenant
		}
	}
	return nil
}

// ErrorResponse creates a standardized error response.
func ErrorResponse(code int, message string) gin.H {
	return gin.H{
		"error": gin.H{
			"code":    code,
			"message": message,
		},
	}
}

// QuotaExceededResponse creates a quota exceeded error response.
func QuotaExceededResponse(resource string) gin.H {
	return ErrorResponse(http.StatusTooManyRequests,
		fmt.Sprintf("quota exceeded for resource: %s", resource))
}
