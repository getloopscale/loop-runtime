// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package ratelimit

import (
	"context"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strconv"
	"testing"
	"time"

	"github.com/getloopscale/loop-runtime/api/internal/middleware/auth"
)

var availableParam = regexp.MustCompile(`;a=(\d+)`)

// available reads the a= parameter of a RateLimit field, or -1 when absent.
func available(t *testing.T, field string) int {
	t.Helper()
	m := availableParam.FindStringSubmatch(field)
	if m == nil {
		return -1
	}
	n, err := strconv.Atoi(m[1])
	if err != nil {
		t.Fatalf("a= in %q is not an integer: %v", field, err)
	}
	return n
}

func asUser(r *http.Request, tenant, user string) *http.Request {
	ctx := context.WithValue(r.Context(), auth.UserContextKeyPublic(), &auth.UserContext{TenantID: tenant, UserID: user})
	return r.WithContext(ctx)
}

// A client can pace itself only if every answer says how much is left: with a
// limit of 2, the first two answers count down and the third is refused.
func TestRateLimiter_EveryAnswerCarriesTheQuotaAndTheThirdOfTwoIsRefused(t *testing.T) {
	cases := []struct {
		name       string
		method     string
		policy     string
		middleware func(*RateLimiter) func(http.Handler) http.Handler
	}{
		{"read", http.MethodGet, `"read";q=2;w=60`, (*RateLimiter).ReadMiddleware},
		{"write", http.MethodPost, `"write";q=2;w=60`, (*RateLimiter).Middleware},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			clock := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
			rl := NewIdentityRateLimiter(IdentityRateLimitConfig{
				Read:  Budget{Limit: 2, Window: time.Minute},
				Write: Budget{Limit: 2, Window: time.Minute},
				Clock: func() time.Time { return clock },
			})
			h := tc.middleware(rl)(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusOK)
			}))

			var answers []*httptest.ResponseRecorder
			for range 3 {
				rec := httptest.NewRecorder()
				h.ServeHTTP(rec, asUser(httptest.NewRequest(tc.method, "/x", nil), "tn-a", "alice"))
				answers = append(answers, rec)
			}

			for i, rec := range answers {
				if got := rec.Header().Get("RateLimit-Policy"); got != tc.policy {
					t.Errorf("answer %d: RateLimit-Policy = %q, want %q", i+1, got, tc.policy)
				}
			}
			first, second := available(t, answers[0].Header().Get("RateLimit")), available(t, answers[1].Header().Get("RateLimit"))
			if first != 1 || second != 0 {
				t.Errorf("available quota after the first two = %d, %d; want 1, 0 (RateLimit %q, %q)",
					first, second, answers[0].Header().Get("RateLimit"), answers[1].Header().Get("RateLimit"))
			}
			third := answers[2]
			if third.Code != http.StatusTooManyRequests {
				t.Fatalf("third request under a limit of 2: status %d, want 429", third.Code)
			}
			if third.Header().Get("Retry-After") == "" {
				t.Error("429 without Retry-After")
			}
			if got := available(t, third.Header().Get("RateLimit")); got != 0 {
				t.Errorf("refused answer: available = %d, want 0", got)
			}
		})
	}
}

// Reads and writes spend separate budgets, and the read limiter leaves a
// mutation to the write limiter its route declares: a mutation is never
// charged twice, and a page full of reads cannot use up the budget a deploy needs.
func TestRateLimiter_ReadsAndWritesSpendSeparateBudgets(t *testing.T) {
	rl := NewIdentityRateLimiter(IdentityRateLimitConfig{
		Read:  Budget{Limit: 1, Window: time.Minute},
		Write: Budget{Limit: 1, Window: time.Minute},
	})
	ok := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	// The protected group runs the read limiter in front of every route, and a
	// mutating route adds the write limiter.
	write := rl.ReadMiddleware()(rl.Middleware()(ok))
	read := rl.ReadMiddleware()(ok)

	for i, step := range []struct {
		h      http.Handler
		method string
	}{{read, http.MethodGet}, {write, http.MethodPost}} {
		rec := httptest.NewRecorder()
		step.h.ServeHTTP(rec, asUser(httptest.NewRequest(step.method, "/x", nil), "tn-a", "alice"))
		if rec.Code != http.StatusOK {
			t.Errorf("step %d (%s) under its own budget of 1: status %d, want 200", i+1, step.method, rec.Code)
		}
	}
}
