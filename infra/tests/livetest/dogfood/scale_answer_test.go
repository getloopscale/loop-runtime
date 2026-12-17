// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package dogfood

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
)

// The API answers 202 "queued" when another Argo CD operation of the environment holds the
// sync back (#686). ScaleAnswer reports it after one request and never sends a second.
func TestScaleAnswer_ReportsAQueuedScaleAfterOneRequest(t *testing.T) {
	var calls atomic.Int32
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusAccepted)
		_, _ = w.Write([]byte(`{"app":"app","environment":"production","status":"queued"}`))
	}))
	defer api.Close()
	engine := &Engine{base: api.URL, client: api.Client()}

	status, err := engine.ScaleAnswer(context.Background(), "p", "production", "app", 2)

	if err != nil || status != "queued" {
		t.Fatalf("ScaleAnswer = %q, %v; want queued, nil", status, err)
	}
	if got := calls.Load(); got != 1 {
		t.Errorf("sent %d requests, want 1", got)
	}
}

// A 503 is a delivery that failed and is returned, not sent again.
func TestScaleAnswer_ReturnsAFailedDelivery(t *testing.T) {
	var calls atomic.Int32
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte(`{"code":"PLATFORM_DEGRADED"}`))
	}))
	defer api.Close()
	engine := &Engine{base: api.URL, client: api.Client()}

	if _, err := engine.ScaleAnswer(context.Background(), "p", "production", "app", 2); err == nil {
		t.Fatal("ScaleAnswer returned no error for a 503")
	}
	if got := calls.Load(); got != 1 {
		t.Errorf("sent %d requests, want 1", got)
	}
}
