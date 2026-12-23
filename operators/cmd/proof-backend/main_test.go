// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package main

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// /hold answers after the duration it was asked for, and refuses one it cannot honour.
func TestHoldAnswersAfterTheDurationAskedFor(t *testing.T) {
	srv := httptest.NewServer(handler())
	defer srv.Close()
	start := time.Now()
	resp, err := http.Get(srv.URL + "/hold?for=300ms")
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("/hold?for=300ms answered %s", resp.Status)
	}
	if took := time.Since(start); took < 300*time.Millisecond {
		t.Fatalf("/hold?for=300ms answered after %s", took)
	}
	// A refusal is immediate: a request still held after 2 s was accepted.
	quick := http.Client{Timeout: 2 * time.Second}
	for _, q := range []string{"", "for=soon", "for=-1s", "for=6m"} {
		resp, err := quick.Get(srv.URL + "/hold?" + q)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusBadRequest {
			t.Errorf("/hold?%s answered %s, want 400", q, resp.Status)
		}
	}
}

// The in-flight probe refuses an address that is not an IP before it sends anything.
func TestInFlightProbeRefusesANonIPAddress(t *testing.T) {
	if code := readInFlight("pod.example"); code != 2 {
		t.Fatalf("readInFlight(%q) exited %d, want 2", "pod.example", code)
	}
}
