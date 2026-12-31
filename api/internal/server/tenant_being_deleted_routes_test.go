// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package server

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	ratelimit "github.com/getloopscale/loop-runtime/api/internal/middleware/ratelimit"
	"github.com/getloopscale/loop-runtime/api/internal/ports"
	"github.com/getloopscale/loop-runtime/api/internal/tenants/tenantshttp"
)

type tenantBeingDeleted struct{ stubTenantDeletion }

func (tenantBeingDeleted) GetPendingDeletion(_ context.Context, id string) (*tenantshttp.DeletionRecord, error) {
	return &tenantshttp.DeletionRecord{TenantID: id, State: ports.TenantDeletionDeleting}, nil
}

// Once the tenant deletion worker took a team's deletion (#874), a project created or a
// deploy accepted would outlive the purge, or keep the worker waiting for it: every route
// that creates or changes what runs refuses it with 409 TENANT_BEING_DELETED before its
// handler runs. The handlers here are zero values, so a route that reached one would not
// answer the 409. Unlike the 402 of a suspension, the refusal may be recorded under its
// Idempotency-Key: a deletion a worker took is never restored, so the answer stays true.
func TestATeamBeingDeletedIsRefusedOnEveryRouteThatChangesWhatRuns(t *testing.T) {
	cfg := fullProtectedConfig()
	cfg.Logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	cfg.TenantDeletionStore = tenantBeingDeleted{}
	cfg.Guards = RouteGuards{
		RateLimiter:       ratelimit.NewRateLimiter(1000, time.Minute),
		IPRateLimit:       ratelimit.NewIPRateLimiter(ratelimit.IPRateLimitConfig{}),
		VerifyRateLimiter: ratelimit.NewVerifyRateLimiter(1000, time.Minute),
		IdempotencyStore:  &recordedResponses{},
	}
	r := NewRouter(cfg)

	for _, route := range []struct{ method, path, body string }{
		{http.MethodPost, "/api/v1/builds", `{}`},
		{http.MethodPost, "/api/v1/projects", `{"name":"p"}`},
		{http.MethodPost, "/api/v1/projects/p/scale", `{}`},
		{http.MethodPost, "/api/v1/projects/p/rollback", `{}`},
		{http.MethodPost, "/api/v1/projects/p/promote", `{}`},
		{http.MethodPost, "/api/v1/projects/p/resume", `{"environment":"production"}`},
		{http.MethodPost, "/api/v1/environments", `{"project":"p"}`},
		{http.MethodPost, "/api/v1/domains", `{}`},
		{http.MethodPost, "/api/v1/projects/p/previews", `{}`},
		{http.MethodPost, "/api/v1/domains/app.example.com/verify", `{}`},
		{http.MethodPost, "/api/v1/projects/p/connect", `{"installation_id":1,"repo":"o/r"}`},
	} {
		t.Run(route.method+" "+route.path, func(t *testing.T) {
			req := httptest.NewRequest(route.method, route.path, strings.NewReader(route.body))
			req.Header.Set("Authorization", "Bearer any")
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Idempotency-Key", "k-"+strings.ReplaceAll(route.path, "/", "-"))
			rec := httptest.NewRecorder()
			r.ServeHTTP(rec, req)
			if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), tenantshttp.TenantBeingDeletedCode) {
				t.Fatalf("status %d, body %s; want 409 %s", rec.Code, rec.Body.String(), tenantshttp.TenantBeingDeletedCode)
			}
		})
	}
}
