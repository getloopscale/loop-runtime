// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package server_test

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/getloopscale/loop-runtime/api/internal/middleware/auth"
	"github.com/getloopscale/loop-runtime/api/internal/middleware/ratelimit"
	"github.com/getloopscale/loop-runtime/api/internal/server"
)

// tokenPerUser accepts "valid-<user>" as the token of <user> and refuses
// anything else, so one test can speak as many identities.
type tokenPerUser struct{}

func (tokenPerUser) ValidateToken(_ context.Context, token string) (*auth.TokenValidationResult, error) {
	user, ok := strings.CutPrefix(token, "valid-")
	if !ok || user == "" {
		return nil, auth.ErrInvalidToken
	}
	return &auth.TokenValidationResult{UserID: user, Email: user + "@example.test"}, nil
}

// sharedAddress is the one client address every request in these tests comes
// from: a company NAT, a CI runner or an agent platform.
const sharedAddress = "203.0.113.7:40000"

// identityLimitedRouter mounts the pre-auth address limiter at the size main
// uses for it and the per-identity limiter with the given read budget.
func identityLimitedRouter(t *testing.T, readBudget int) http.Handler {
	t.Helper()
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelError}))
	cfg := t61BaseCfg(logger)
	cfg.TokenValidator = tokenPerUser{}
	cfg.Guards.IPRateLimit = ratelimit.NewIPRateLimiter(ratelimit.IPRateLimitConfig{Limit: 120, Window: time.Minute})
	cfg.Guards.RateLimiter = ratelimit.NewIdentityRateLimiter(ratelimit.IdentityRateLimitConfig{
		Read:  ratelimit.Budget{Limit: readBudget, Window: time.Minute},
		Write: ratelimit.Budget{Limit: 60, Window: time.Minute},
	})
	return server.NewRouter(cfg)
}

func getProjects(h http.Handler, token string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodGet, "/api/v1/projects", nil)
	req.RemoteAddr = sharedAddress
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

// Signed-in traffic is limited per identity, not per address: 300 reads in a
// minute from 300 identities behind one address are all served (#416). The
// address limiter used to count them and refused everything past 120.
func TestRouter_AuthenticatedReadsFromManyIdentitiesBehindOneAddressAreNotLimited(t *testing.T) {
	h := identityLimitedRouter(t, 600)

	for i := range 300 {
		if rec := getProjects(h, fmt.Sprintf("valid-user-%d", i)); rec.Code == http.StatusTooManyRequests {
			t.Fatalf("request %d of 300 (its own identity, shared address) got 429: %s", i+1, rec.Body.String())
		}
	}
}

// The address limiter still stops traffic that proves no identity, with no
// credential or with a refused one: 200 attempts in a minute leave 80 refused.
func TestRouter_RequestsWithoutAValidCredentialAreLimitedPerAddress(t *testing.T) {
	for name, token := range map[string]string{"no credential": "", "refused credential": "not-a-token"} {
		t.Run(name, func(t *testing.T) {
			h := identityLimitedRouter(t, 600)

			limited := 0
			for range 200 {
				rec := getProjects(h, token)
				if rec.Code == http.StatusTooManyRequests {
					limited++
					if rec.Header().Get("Retry-After") == "" {
						t.Fatal("429 without Retry-After")
					}
				}
			}
			if limited != 80 {
				t.Errorf("%d of 200 attempts refused with 429, want 80 (limit 120 per minute)", limited)
			}
		})
	}
}

// One identity past its read budget is refused with Retry-After; another
// identity of the same tenant keeps its own budget.
func TestRouter_OneIdentityOverItsReadBudgetLeavesTheRestOfTheTenantAlone(t *testing.T) {
	const budget = 5
	h := identityLimitedRouter(t, budget)

	for i := range budget {
		if rec := getProjects(h, "valid-alice"); rec.Code != http.StatusOK {
			t.Fatalf("read %d of %d: status %d, want 200", i+1, budget, rec.Code)
		}
	}
	over := getProjects(h, "valid-alice")
	if over.Code != http.StatusTooManyRequests {
		t.Fatalf("read %d past a budget of %d: status %d, want 429", budget+1, budget, over.Code)
	}
	if over.Header().Get("Retry-After") == "" {
		t.Error("429 without Retry-After")
	}

	// stubMemberStore puts every user in the same tenant.
	if rec := getProjects(h, "valid-bob"); rec.Code != http.StatusOK {
		t.Errorf("another identity of the same tenant: status %d, want 200", rec.Code)
	}
}

// A credential header proves nothing until auth accepts it. On a route that never
// checks one, a request that carries any Authorization or X-Service-Auth value is
// still counted against its address (#490): 200 such requests in a minute leave
// 80 refused, as they would without the header.
func TestRouter_UnverifiedCredentialHeadersDoNotLiftTheAddressLimitOnPublicRoutes(t *testing.T) {
	for name, header := range map[string][2]string{
		"Authorization":  {"Authorization", "Bearer garbage"},
		"X-Service-Auth": {"X-Service-Auth", "garbage"},
	} {
		t.Run(name, func(t *testing.T) {
			h := identityLimitedRouter(t, 600)

			limited := 0
			for range 200 {
				req := httptest.NewRequest(http.MethodGet, "/api/v1/version", nil)
				req.RemoteAddr = sharedAddress
				req.Header.Set(header[0], header[1])
				rec := httptest.NewRecorder()
				h.ServeHTTP(rec, req)
				if rec.Code == http.StatusTooManyRequests {
					limited++
				}
			}
			if limited != 80 {
				t.Errorf("%d of 200 requests with %s refused with 429, want 80 (limit 120 per minute)", limited, header[0])
			}
		})
	}
}
