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

// A server that answers the first 10 requests and refuses the rest, as a token bucket
// with a burst of 10 and no refill would: BurstApp counts both answers and sends exactly
// the requests it was asked to.
func TestBurstApp_CountsEveryStatus(t *testing.T) {
	var served atomic.Int32
	app := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/health" {
			http.NotFound(w, r)
			return
		}
		if served.Add(1) > 10 {
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer app.Close()

	statuses, err := BurstApp(context.Background(), app.Client(), app.URL+"/", "/health", 50, 8)

	if err != nil {
		t.Fatalf("BurstApp: %v", err)
	}
	if statuses[http.StatusOK] != 10 || statuses[http.StatusTooManyRequests] != 40 {
		t.Errorf("statuses = %v, want 10 answered and 40 refused", statuses)
	}
	if got := served.Load(); got != 50 {
		t.Errorf("the app got %d requests, want 50", got)
	}
}

func TestBurstApp_ReportsATransportError(t *testing.T) {
	app := httptest.NewServer(http.NotFoundHandler())
	app.Close()

	if _, err := BurstApp(context.Background(), http.DefaultClient, app.URL, "/health", 3, 2); err == nil {
		t.Error("BurstApp to a closed server returned no error")
	}
}
