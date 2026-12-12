// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package dogfood

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

// The console limits /oauth2/register and /oauth2/register/<id> to 10 calls a minute per
// client address and answers 429 with X-RateLimit-Reset. A journey cleanup that met that
// limit failed a spec whose body had passed (#483), so the register calls wait for the
// window the server names and try again.

func TestCurlJSONHonoringRateLimit_RetriesAfterTheResetTheServerNames(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			w.Header().Set("X-RateLimit-Reset", fmt.Sprintf("%d", time.Now().Unix()))
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()
	env := Env{HTTPClient: server.Client()}

	status, _, err := CurlJSONHonoringRateLimit(context.Background(), env, http.MethodDelete, server.URL, "", nil, 5*time.Second)

	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if status != http.StatusNoContent {
		t.Fatalf("status = %d, want 204 after the retry", status)
	}
	if got := calls.Load(); got != 2 {
		t.Fatalf("calls = %d, want 2", got)
	}
}

func TestCurlJSONHonoringRateLimit_ReadsRetryAfterSeconds(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			w.Header().Set("Retry-After", "0")
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()
	env := Env{HTTPClient: server.Client()}

	status, _, err := CurlJSONHonoringRateLimit(context.Background(), env, http.MethodGet, server.URL, "", nil, 5*time.Second)

	if err != nil || status != http.StatusOK {
		t.Fatalf("status = %d, err = %v; want 200 after the retry", status, err)
	}
}

func TestCurlJSONHonoringRateLimit_GivesUpWhenTheWaitExceedsTheBudget(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.Header().Set("Retry-After", "60")
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	defer server.Close()
	env := Env{HTTPClient: server.Client()}

	started := time.Now()
	status, _, err := CurlJSONHonoringRateLimit(context.Background(), env, http.MethodGet, server.URL, "", nil, time.Second)

	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if status != http.StatusTooManyRequests {
		t.Fatalf("status = %d, want the 429 back when the wait does not fit the budget", status)
	}
	if calls.Load() != 1 || time.Since(started) > 500*time.Millisecond {
		t.Fatalf("calls = %d after %s; want one call and no wait", calls.Load(), time.Since(started))
	}
}
