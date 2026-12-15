// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

// Package ratelimit counts requests over a window and refuses the ones above
// the quota.
//
// Four limiters share the package because they differ only in what they key
// on: the signed-in identity (this file), the client IP (iprate.go, mounted
// ahead of auth so an unauthenticated flood dies at the edge), the calling cell of the
// secret broker (rate_limit_vault.go), and the (tenant, domain) pair of a
// domain re-verification (verify_rate_limit.go).
//
// Three of the four read the caller from auth, which is why the dependency
// runs ratelimit -> auth and never the other way (B-059). iprate.go is the
// exception, and deliberately so: it answers before anyone is authenticated,
// and it counts only the requests that prove no identity (#416).
//
// The tenant, IP and domain limiters count through package slidingwindow
// ("N per window"); the broker limiter is a token bucket from
// golang.org/x/time/rate, where a configured burst is the point. This file is
// the one keyed by the signed-in identity, with one budget for reads and one
// for writes.
package ratelimit

import (
	"fmt"
	"net/http"
	"time"

	"github.com/getloopscale/loop-runtime/api/internal/middleware/auth"
	"github.com/getloopscale/loop-runtime/api/internal/middleware/slidingwindow"
)

// Budget is a number of requests admitted per window.
type Budget struct {
	Limit  int
	Window time.Duration
}

// IdentityRateLimitConfig sizes the two budgets every signed-in identity gets.
type IdentityRateLimitConfig struct {
	// Read is spent by GET, HEAD and OPTIONS. A screen issues several reads at
	// once and an agent polls, so it is the larger of the two.
	Read Budget
	// Write is spent by every mutation, on the routes that declare it.
	Write Budget
	// Clock is the time source; nil means time.Now.
	Clock func() time.Time
	// Counters builds the two counters; nil keeps them in this process. With a
	// shared store every replica charges the same count (#430).
	Counters slidingwindow.Factory
}

// RateLimiter limits each signed-in identity, with separate budgets for reads
// and writes. The identity is the tenant and user, plus the client a trusted
// service acted through (an MCP client, say), so an agent working for a user
// does not spend the budget of that user's browser. Idle keys are evicted by
// the underlying counters, so it owns no goroutine.
//
// Every answer it gives carries the quota it charged, as the RateLimit-Policy
// and RateLimit fields of draft-ietf-httpapi-ratelimit-headers-12: a client
// that reads them can slow down before it is refused.
type RateLimiter struct {
	read, write quota
}

// quota is one named budget and its counter.
type quota struct {
	name    string
	counter slidingwindow.Limiter
}

// NewRateLimiter creates a rate limiter that allows `rate` requests per
// `window` for reads and, separately, for writes.
func NewRateLimiter(rate int, window time.Duration) *RateLimiter {
	b := Budget{Limit: rate, Window: window}
	return NewIdentityRateLimiter(IdentityRateLimitConfig{Read: b, Write: b})
}

// NewIdentityRateLimiter creates a rate limiter with the given read and write budgets.
func NewIdentityRateLimiter(cfg IdentityRateLimitConfig) *RateLimiter {
	return newIdentityRateLimiter(cfg, "identity")
}

// newIdentityRateLimiter names its counters after prefix, so two limiters keyed
// alike (the identity one and the domain re-verification one) never share a
// count in a shared store.
func newIdentityRateLimiter(cfg IdentityRateLimitConfig, prefix string) *RateLimiter {
	counters := cfg.Counters
	if counters == nil {
		counters = slidingwindow.InMemory
	}
	return &RateLimiter{
		read:  quota{name: "read", counter: counters(prefix+"-read", cfg.Read.Limit, cfg.Read.Window, cfg.Clock)},
		write: quota{name: "write", counter: counters(prefix+"-write", cfg.Write.Limit, cfg.Write.Window, cfg.Clock)},
	}
}

// Allow returns true if a write by key is within its budget.
func (rl *RateLimiter) Allow(key string) bool {
	ok, _ := rl.write.counter.Allow(key)
	return ok
}

// Middleware charges the write budget. Every mutating route declares it
// (mutation_guards_test.go enforces that), after its role gate, so a caller
// refused for its role spends nothing.
//
// T2.3 of deep-review-2026-05-10-remediation-plan (find_sec_ratelimit_per_tenant MEDIUM):
// per-tenant keys let a single noisy user in a Team/Enterprise tenant
// exhaust the bucket for everyone in the same org. Composite key
// (tenantID:userID) gives per-user isolation without weakening the
// tenant-level invariant — the limit per user is still the same, so the
// aggregate per-tenant cap is N×users (intentional: paid plans buy more
// burst headroom).
func (rl *RateLimiter) Middleware() func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if rl.write.admit(w, r) {
				next.ServeHTTP(w, r)
			}
		})
	}
}

// ReadMiddleware charges the read budget for GET, HEAD and OPTIONS and passes
// any other method through untouched: a mutation is charged once, by the
// write limiter its route declares. It is mounted once, in front of every
// signed-in route (#416: reads used to be limited only by the address they
// came from, which is the wrong key behind a NAT or a proxy).
func (rl *RateLimiter) ReadMiddleware() func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.Method {
			case http.MethodGet, http.MethodHead, http.MethodOptions:
				if !rl.read.admit(w, r) {
					return
				}
			}
			next.ServeHTTP(w, r)
		})
	}
}

// admit charges one request of r's identity to q and writes the quota fields.
// When the budget is spent it answers 429 with Retry-After and returns false.
func (q quota) admit(w http.ResponseWriter, r *http.Request) bool {
	d := q.counter.Take(identityKey(r))
	h := w.Header()
	h.Set("RateLimit-Policy", fmt.Sprintf("%q;q=%d;w=%d", q.name, q.counter.Limit(), slidingwindow.RetryAfterSeconds(q.counter.Window())))
	h.Set("RateLimit", fmt.Sprintf("%q;a=%d;w=%d", q.name, d.Remaining, slidingwindow.RetryAfterSeconds(d.Reset)))
	if d.Allowed {
		return true
	}
	h.Set("Content-Type", "application/json")
	slidingwindow.SetRetryAfter(w, d.Reset)
	w.WriteHeader(http.StatusTooManyRequests)
	_, _ = w.Write([]byte(`{"code":"RATE_LIMITED","message":"Too many requests. Try again later."}`))
	return false
}

// identityKey is the bucket of the caller: tenant and user, and the client a
// trusted service acted through when there is one. Unauthenticated requests
// share "anonymous"; the address limiter in front of auth is what bounds them.
func identityKey(r *http.Request) string {
	uc := auth.GetUserContext(r.Context())
	if uc == nil {
		return "anonymous"
	}
	key := uc.TenantID + ":" + uc.UserID
	if uc.Client != "" {
		key += "|" + uc.Client
	}
	return key
}
