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
	"sync"
	"testing"
	"time"

	"github.com/getloopscale/loop-runtime/api/internal/billing/billinghttp"
	"github.com/getloopscale/loop-runtime/api/internal/billing/standing"
	"github.com/getloopscale/loop-runtime/api/internal/middleware/policy"
	ratelimit "github.com/getloopscale/loop-runtime/api/internal/middleware/ratelimit"
)

type suspendedAccount struct{}

// recordedResponses is an idempotency store that keeps what it was asked to record.
type recordedResponses struct {
	mu      sync.Mutex
	records []*policy.IdempotencyRecord
}

func (s *recordedResponses) Get(context.Context, string, string) (*policy.IdempotencyRecord, error) {
	return nil, nil
}

func (s *recordedResponses) Store(_ context.Context, rec *policy.IdempotencyRecord) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.records = append(s.records, rec)
	return nil
}

func (suspendedAccount) AccountStanding(context.Context, string) (standing.Standing, error) {
	return standing.Standing{State: standing.Suspended, Plan: "pro", GraceEndsAt: time.Date(2026, 12, 15, 0, 0, 0, 0, time.UTC)}, nil
}

// A suspended Account may not build, deploy or change what runs (#1388): every route that
// does refuses it with 402 ACCOUNT_SUSPENDED before its handler runs. The handlers here are
// zero values, so a route that reached one would not answer the 402. The refusal is not
// recorded under the Idempotency-Key: once the Account pays, the same request is served
// instead of replaying the 402 for the life of the key.
func TestSuspendedAccountIsRefusedOnEveryRouteThatChangesWhatRuns(t *testing.T) {
	responses := &recordedResponses{}
	cfg := fullProtectedConfig()
	cfg.Logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	cfg.Guards = RouteGuards{
		RateLimiter:       ratelimit.NewRateLimiter(1000, time.Minute),
		IPRateLimit:       ratelimit.NewIPRateLimiter(ratelimit.IPRateLimitConfig{}),
		VerifyRateLimiter: ratelimit.NewVerifyRateLimiter(1000, time.Minute),
		Standing:          suspendedAccount{},
		IdempotencyStore:  responses,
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
			if rec.Code != http.StatusPaymentRequired || !strings.Contains(rec.Body.String(), billinghttp.AccountSuspendedCode) {
				t.Fatalf("status %d, body %s; want 402 %s", rec.Code, rec.Body.String(), billinghttp.AccountSuspendedCode)
			}
		})
	}
	if len(responses.records) != 0 {
		t.Fatalf("the idempotency store recorded %d refusal(s) (first: %s %d); a paid retry would replay them",
			len(responses.records), responses.records[0].Endpoint, responses.records[0].ResponseStatus)
	}
}
