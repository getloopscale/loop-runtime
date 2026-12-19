// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package platformcapacity

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

func TestHTTPLoad_SpreadsTheRateOverEveryAppAndCountsErrors(t *testing.T) {
	var good, bad atomic.Int64
	healthy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/health" {
			t.Errorf("path %s", r.URL.Path)
		}
		good.Add(1)
	}))
	defer healthy.Close()
	broken := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		bad.Add(1)
		w.WriteHeader(http.StatusBadGateway)
	}))
	defer broken.Close()

	load := HTTPLoad{Client: &http.Client{Timeout: 2 * time.Second}, Path: "/health", MaxInFlight: 64}
	got := load.Drive(context.Background(), []string{healthy.URL, broken.URL}, 100, time.Second)

	if got.Requests < 90 || got.Requests > 110 {
		t.Errorf("requests = %d, want about 100 at 100/s for 1s", got.Requests)
	}
	if d := good.Load() - bad.Load(); d < -1 || d > 1 {
		t.Errorf("the apps got %d and %d requests, want them even", good.Load(), bad.Load())
	}
	if got.Errors != bad.Load() || got.Statuses[http.StatusBadGateway] != bad.Load() {
		t.Errorf("errors = %d, statuses = %v, want the %d answers of the broken app", got.Errors, got.Statuses, bad.Load())
	}
	if got.ErrorRate < 0.4 || got.ErrorRate > 0.6 || got.Latency.Count != int(got.Requests) || got.Apps != 2 {
		t.Errorf("result = %+v", got)
	}
}

// Open loop: a request that cannot be sent on time is counted as dropped, never sent late, so
// a slow platform cannot slow the generator down and hide its own latency.
func TestHTTPLoad_DropsWhatItCannotSendOnTime(t *testing.T) {
	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(300 * time.Millisecond)
	}))
	defer slow.Close()

	load := HTTPLoad{Client: &http.Client{Timeout: 2 * time.Second}, Path: "/", MaxInFlight: 2}
	got := load.Drive(context.Background(), []string{slow.URL}, 50, time.Second)

	if got.Dropped == 0 || !GeneratorSaturated(got) {
		t.Errorf("dropped = %d of %d sent: two in flight cannot keep 50/s at 300ms each", got.Dropped, got.Requests)
	}
	if got.Latency.P50 < 300*time.Millisecond {
		t.Errorf("p50 = %s, want the server's 300ms", got.Latency.P50)
	}
}

func TestHTTPLoad_TransportFailuresAreErrors(t *testing.T) {
	load := HTTPLoad{Client: &http.Client{Timeout: 500 * time.Millisecond}, Path: "/", MaxInFlight: 8}
	got := load.Drive(context.Background(), []string{"http://127.0.0.1:1"}, 20, 500*time.Millisecond)
	if got.Requests == 0 || got.Errors != got.Requests || got.TransportErrors != got.Requests {
		t.Errorf("result = %+v", got)
	}
}
