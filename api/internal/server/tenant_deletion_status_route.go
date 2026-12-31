// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package server

import (
	"github.com/go-chi/chi/v5"

	mwaudit "github.com/getloopscale/loop-runtime/api/internal/middleware/audit"
	mwauth "github.com/getloopscale/loop-runtime/api/internal/middleware/auth"
	"github.com/getloopscale/loop-runtime/api/internal/tenants/tenantshttp"
)

// registerTenantDeletionStatusRoute mounts GET /api/v1/tenants/{id}/deletion outside the routes
// that resolve the caller's team: the handler authorizes the caller against the team in the path,
// which the purge may have removed with every membership (#2030). The user who asked for the
// deletion learns the team is gone, and anyone else learns nothing of it.
func registerTenantDeletionStatusRoute(r chi.Router, cfg Config, authn *mwauth.Authenticator) {
	if cfg.TenantDeletionStore == nil || cfg.TokenValidator == nil || cfg.MemberStore == nil {
		return
	}
	h := tenantshttp.NewTenantHandler(cfg.TenantDeletionStore, cfg.Logger, cfg.Auth.ValidateAdminAPIKey, cfg.TenantDeletionGracePeriod).
		WithMembers(cfg.MemberStore)
	r.Group(func(r chi.Router) {
		r.Use(authn.IdentityOnly(cfg.TokenValidator))
		r.Use(mwaudit.AuditLog(cfg.Logger, cfg.AuditWriter))
		if cfg.Guards.RateLimiter != nil {
			r.Use(cfg.Guards.RateLimiter.ReadMiddleware())
		}
		r.Get("/api/v1/tenants/{id}/deletion", h.Deletion)
	})
}
