// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package dogfood

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

// Step 1c of the app lifecycle journey must send faster than the cell's two Traefik pods
// admit (100 a second each after a burst of 200). With the journeys' client, whose
// transport keeps two idle connections per host, each of 128 workers opened a new TLS
// connection for nearly every request: on staging at load 63 the step reached 162 a
// second, got no 429 and failed (09ff36b). BurstApp keeps a connection per worker.
func TestBurstAppReusesAConnectionPerWorker(t *testing.T) {
	var opened atomic.Int64
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	server.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		if state == http.StateNew {
			opened.Add(1)
		}
	}
	server.StartTLS()
	t.Cleanup(server.Close)

	const requests, workers = 2000, 32
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	// The same client the journeys pass: a timeout and the default transport's limits.
	client := server.Client()
	client.Timeout = 30 * time.Second

	statuses, err := BurstApp(ctx, client, server.URL, "/health", requests, workers)

	if err != nil {
		t.Fatalf("BurstApp: %v", err)
	}
	if statuses[http.StatusOK] != requests {
		t.Fatalf("statuses %v, want %d 200s", statuses, requests)
	}
	if got := opened.Load(); got > workers {
		t.Errorf("BurstApp opened %d connections for %d requests over %d workers; it must keep one per worker", got, requests, workers)
	}
}
