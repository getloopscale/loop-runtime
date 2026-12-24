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

	"github.com/getloopscale/loop-runtime/api/internal/billing/billinghttp"
	"github.com/getloopscale/loop-runtime/api/internal/billing/standing"
	ratelimit "github.com/getloopscale/loop-runtime/api/internal/middleware/ratelimit"
)

type suspendedAccount struct{}

func (suspendedAccount) AccountStanding(context.Context, string) (standing.Standing, error) {
	return standing.Standing{State: standing.Suspended, Plan: "pro", GraceEndsAt: time.Date(2026, 12, 15, 0, 0, 0, 0, time.UTC)}, nil
}

// A suspended Account may not build, deploy or change what runs (#1388): every route that
// does refuses it with 402 ACCOUNT_SUSPENDED before its handler runs. The handlers here are
// zero values, so a route that reached one would not answer the 402.
func TestSuspendedAccountIsRefusedOnEveryRouteThatChangesWhatRuns(t *testing.T) {
	cfg := fullProtectedConfig()
	cfg.Logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	cfg.Guards = RouteGuards{
		RateLimiter:       ratelimit.NewRateLimiter(1000, time.Minute),
		IPRateLimit:       ratelimit.NewIPRateLimiter(ratelimit.IPRateLimitConfig{}),
		VerifyRateLimiter: ratelimit.NewVerifyRateLimiter(1000, time.Minute),
		Standing:          suspendedAccount{},
	}
	r := NewRouter(cfg)

	for _, route := range []struct{ method, path, body string }{
		{http.MethodPost, "/api/v1/builds", `{}`},
		{http.MethodPost, "/api/v1/projects", `{"name":"p"}`},
		{http.MethodPost, "/api/v1/projects/p/scale", `{}`},
		{http.MethodPost, "/api/v1/projects/p/rollback", `{}`},
		{http.MethodPost, "/api/v1/projects/p/promote", `{}`},
		{http.MethodPost, "/api/v1/environments", `{"project":"p"}`},
		{http.MethodPost, "/api/v1/domains", `{}`},
		{http.MethodPost, "/api/v1/projects/p/previews", `{}`},
	} {
		t.Run(route.method+" "+route.path, func(t *testing.T) {
			req := httptest.NewRequest(route.method, route.path, strings.NewReader(route.body))
			req.Header.Set("Authorization", "Bearer any")
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Idempotency-Key", "k-"+strings.ReplaceAll(route.path, "/", "-"))
			rec := httptest.NewRecorder()
			r.ServeHTTP(rec, req)
			if rec.Code != http.StatusPaymentRequired || !strings.Contains(rec.Body.String(), billinghttp.AccountSuspendedCode) {
				t.Fatalf("status %d, body %s; want 402 %s", rec.Code, rec.Body.String(), billinghttp.AccountSuspendedCode)
			}
		})
	}
}
