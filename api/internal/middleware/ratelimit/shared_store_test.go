// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

// Regression tests for #430: every replica counted in its own memory, so two
// replicas admitted twice the configured budget. Each test builds two limiters,
// one per simulated replica, over one shared store.

package ratelimit

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"

	"github.com/getloopscale/loop-runtime/api/internal/middleware/auth"
	"github.com/getloopscale/loop-runtime/api/internal/middleware/slidingwindow"
)

func sharedCounters(t *testing.T) (slidingwindow.Factory, *miniredis.Miniredis) {
	t.Helper()
	srv := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: srv.Addr()})
	t.Cleanup(func() { _ = client.Close() })
	return slidingwindow.NewStore(client, slidingwindow.StoreOptions{}).Counter, srv
}

func signedIn(method string) *http.Request {
	r := httptest.NewRequest(method, "/api/v1/projects", nil)
	return r.WithContext(context.WithValue(r.Context(), auth.UserContextKeyPublic(), &auth.UserContext{TenantID: "t1", UserID: "u1"}))
}

func TestTwoReplicasSharingAStoreRefuseWritesAtTheConfiguredLimit(t *testing.T) {
	counters, _ := sharedCounters(t)
	cfg := IdentityRateLimitConfig{
		Read:     Budget{Limit: 100, Window: time.Minute},
		Write:    Budget{Limit: 4, Window: time.Minute},
		Counters: counters,
	}
	replicas := []http.Handler{
		NewIdentityRateLimiter(cfg).Middleware()(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {})),
		NewIdentityRateLimiter(cfg).Middleware()(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {})),
	}

	admitted := 0
	for i := 0; i < 8; i++ {
		rec := httptest.NewRecorder()
		replicas[i%2].ServeHTTP(rec, signedIn(http.MethodPost))
		if rec.Code != http.StatusTooManyRequests {
			admitted++
		}
	}
	if admitted != 4 {
		t.Fatalf("two replicas admitted %d writes of one identity, want the configured 4", admitted)
	}
}

func TestTwoReplicasSharingAStoreRefuseAnAddressAtTheConfiguredLimit(t *testing.T) {
	counters, _ := sharedCounters(t)
	cfg := IPRateLimitConfig{Limit: 3, Window: time.Minute, Counters: counters}
	replicas := []http.Handler{
		NewIPRateLimiter(cfg).Middleware(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {})),
		NewIPRateLimiter(cfg).Middleware(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {})),
	}

	admitted := 0
	for i := 0; i < 6; i++ {
		r := httptest.NewRequest(http.MethodGet, "/api/v1/auth/login", nil)
		r.RemoteAddr = "203.0.113.7:4242"
		rec := httptest.NewRecorder()
		replicas[i%2].ServeHTTP(rec, r)
		if rec.Code != http.StatusTooManyRequests {
			admitted++
		}
	}
	if admitted != 3 {
		t.Fatalf("two replicas admitted %d anonymous requests from one address, want the configured 3", admitted)
	}
}

// When the store does not answer, each replica falls back to its own count: the
// limit never gets looser than it was before the store, and requests are not refused
// because the store is down.
func TestAReplicaWhoseStoreIsDownStillLimitsOnItsOwn(t *testing.T) {
	counters, srv := sharedCounters(t)
	srv.Close()
	rl := NewIdentityRateLimiter(IdentityRateLimitConfig{
		Read:     Budget{Limit: 100, Window: time.Minute},
		Write:    Budget{Limit: 2, Window: time.Minute},
		Counters: counters,
	})
	handler := rl.Middleware()(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))

	codes := make([]int, 0, 3)
	for i := 0; i < 3; i++ {
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, signedIn(http.MethodPost))
		codes = append(codes, rec.Code)
	}
	if codes[0] != http.StatusOK || codes[1] != http.StatusOK || codes[2] != http.StatusTooManyRequests {
		t.Fatalf("with the store down the replica answered %v, want [200 200 429] from its own count", codes)
	}
}
