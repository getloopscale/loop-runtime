// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package ratelimit

import (
	"encoding/json"
	"net"
	"net/http"
	"time"

	"github.com/getloopscale/loop-runtime/api/internal/middleware/auth"
	"github.com/getloopscale/loop-runtime/api/internal/middleware/clientip"
	"github.com/getloopscale/loop-runtime/api/internal/middleware/slidingwindow"
)

// IPRateLimiter is a sliding-window rate limiter keyed by client IP. Mounted
// BEFORE the auth middleware so unauthenticated brute-force attempts on
// /api/v1/auth/* endpoints (or any other route) are dropped at the edge
// without ever consuming downstream resources.
//
// T2.4 of deep-review-remediation-plan + ADR D4 (find_sec_ratelimit_post_auth_only).
//
// What it counts (#416)
// ---------------------
// Only the requests that prove no identity: one with no credential at all, and
// one whose credential auth did not accept, whatever the answer (#490: a route
// that never checks credentials used to let any header value skip the count). A
// request that authenticates is not counted here; the per-identity limiter behind auth
// (ratelimit.go) is its limit. Counting it here made every user behind one
// address (a company NAT, a CI runner, an agent platform, the console's own
// proxy before it forwarded the client address) share 120 requests a minute.
//
// Once an address has spent its allowance, every request from it is refused
// before auth, credential or not, until the window recovers. Letting a
// credential through at that point would let a client keep guessing at the
// cost of one refusal per guess. The price is that a client flooding from a
// shared address locks out the others on it for up to a window, as any
// address-keyed limit does.
//
// Trust model
// -----------
// Every request lands here on `r.RemoteAddr` (the TCP peer). When the API
// runs behind a trusted proxy (Cloudflare Tunnel + ingress), the original
// client IP arrives in `X-Forwarded-For`. EC-3 of the edge-case review
// requires that the header is honored ONLY when the immediate peer is
// inside `trustedProxyCIDRs`. Otherwise an attacker would set
// `X-Forwarded-For: 1.2.3.4` and get the bucket reset on every request.
//
// IPv6 handling (EC-13)
// ---------------------
// Single-host attackers on IPv6 trivially get a /64 subnet from any
// consumer ISP. Per-address keying turns the bucket into infinite buckets.
// We group IPv6 by /64 prefix as the smallest "shared NAT-like" unit.
//
// Implementation
// --------------
// In-memory SLIDING-window counter (package slidingwindow), weighted by the
// overlap of the previous window (SD-04.3, audit 2026-09-07 — it was a fixed
// window, and a fixed window admits twice the limit across a boundary). Keys
// idle for two windows are evicted: this limiter runs before auth, so its key
// space is chosen by whoever sends traffic.
//
// The state is still PER PROCESS, so with replicaCount 2 the effective limit is
// twice what is configured (SD-04.7). Two things bound that, and neither makes
// it disappear:
//   - the Traefik `rate-limit` Middleware is now attached to the public route
//     (ingressRoute.middlewares in charts/loop-runtime-api/values-bootstrap.yaml), and the edge is the one
//     place where a single instance of the limit exists;
//   - auth and per-tenant limits upstream carry the real guard.
//
// A shared store remains the only thing that makes the per-process multiplication
// go away for traffic that does not pass the edge. It is deliberately not added
// here: it would put a network round-trip on every request to fix a factor of
// two that the edge already covers on the exposed path.

// IPRateLimiter holds the per-IP counters.
type IPRateLimiter struct {
	counter  slidingwindow.Limiter
	resolver clientip.Resolver
}

// IPRateLimitConfig configures the limiter.
type IPRateLimitConfig struct {
	// Limit is the max requests per Window per client IP. Default: 120.
	Limit int
	// Window is the rolling window size. Default: 1 minute.
	Window time.Duration
	// TrustedProxyCIDRs lists CIDR blocks whose `X-Forwarded-For` header
	// the limiter trusts. Typically Cloudflare egress ranges in production.
	// Empty list = never trust X-Forwarded-For (treat r.RemoteAddr as truth).
	TrustedProxyCIDRs []*net.IPNet
	// Clock is the time source; nil means time.Now.
	Clock func() time.Time
	// Counters builds the counter; nil keeps it in this process. With a shared
	// store every replica charges the same count (#430).
	Counters slidingwindow.Factory
}

// NewIPRateLimiter builds a limiter with the given config.
func NewIPRateLimiter(cfg IPRateLimitConfig) *IPRateLimiter {
	limit := cfg.Limit
	if limit == 0 {
		limit = 120
	}
	window := cfg.Window
	if window == 0 {
		window = 1 * time.Minute
	}
	counters := cfg.Counters
	if counters == nil {
		counters = slidingwindow.InMemory
	}
	return &IPRateLimiter{
		counter:  counters("address", limit, window, cfg.Clock),
		resolver: clientip.NewResolver(cfg.TrustedProxyCIDRs),
	}
}

// Middleware returns the chi-compatible HTTP middleware.
func (l *IPRateLimiter) Middleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key := clientip.BucketKey(l.resolver.IP(r))
		if key == "" {
			// Cannot determine peer — fail open (do not block legitimate
			// traffic on parsing failure; metrics + alerts catch this case).
			next.ServeHTTP(w, r)
			return
		}

		if !hasCredential(r) {
			if allowed, retryAfter := l.counter.Allow(key); !allowed {
				writeIPRateLimited(w, retryAfter)
				return
			}
			next.ServeHTTP(w, r)
			return
		}

		if exhausted, retryAfter := l.counter.Exhausted(key); exhausted {
			writeIPRateLimited(w, retryAfter)
			return
		}
		// The header alone proves nothing: on a route that never checks it, any
		// value would skip the count (#490). The request is counted unless auth
		// accepted its credential.
		ctx, authenticated := auth.WithAuthenticatedMarker(r.Context())
		next.ServeHTTP(w, r.WithContext(ctx))
		if !authenticated() {
			l.counter.Allow(key)
		}
	})
}

// hasCredential reports whether r presents a credential header: a bearer token or
// the service-auth secret the console and the MCP server sign their calls with.
// Whether auth accepts it is known only after the handler ran.
func hasCredential(r *http.Request) bool {
	return r.Header.Get("Authorization") != "" || r.Header.Get("X-Service-Auth") != ""
}

func writeIPRateLimited(w http.ResponseWriter, retryAfter time.Duration) {
	w.Header().Set("Content-Type", "application/json")
	slidingwindow.SetRetryAfter(w, retryAfter)
	w.WriteHeader(http.StatusTooManyRequests)
	_ = json.NewEncoder(w).Encode(map[string]string{
		"code":    "RATE_LIMITED",
		"message": "Too many requests. Please retry after the Retry-After window.",
	})
}
