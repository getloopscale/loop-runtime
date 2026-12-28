// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package scalebounds_test

import (
	"errors"
	"strings"
	"testing"
	"time"
)

// The probe of TestMain waits until the API server calls the guard. A review that runs out of
// the registration's 10 s before the guard answers it, as the first one can on a loaded runner,
// is the guard not being ready yet: the probe goes on until its own deadline (#1831).
func TestTheGuardProbeWaitsPastAReviewThatTimedOut(t *testing.T) {
	timedOut := errors.New(`Internal error occurred: failed calling webhook "scale-bounds.runtime.getloopscale.com": failed to call webhook: Post "https://127.0.0.1:46791/guard?timeout=10s": context deadline exceeded`)
	seen := false
	var steps []int32
	err := awaitGuard(time.Now().Add(time.Minute), time.Millisecond, func() bool { return seen }, func(i int32) error {
		steps = append(steps, i)
		if i == 1 {
			return timedOut
		}
		seen = true
		return nil
	})
	if err != nil {
		t.Fatalf("a first review that timed out ended the probe: %v", err)
	}
	if len(steps) != 2 {
		t.Fatalf("the probe ran steps %v, want 1 then 2", steps)
	}
}

// A guard the API server never calls fails the probe at its deadline, naming the last refusal.
func TestTheGuardProbeFailsAtItsDeadline(t *testing.T) {
	refused := errors.New("connection refused")
	start := time.Now()
	err := awaitGuard(start.Add(50*time.Millisecond), time.Millisecond, func() bool { return false }, func(int32) error { return refused })
	if err == nil {
		t.Fatal("a guard that is never called passed the probe")
	}
	if !strings.Contains(err.Error(), "did not call the guard") || !strings.Contains(err.Error(), "connection refused") {
		t.Fatalf("the probe's error does not say what happened: %v", err)
	}
	if time.Since(start) > 10*time.Second {
		t.Fatalf("the probe ran %s past a deadline of 50 ms", time.Since(start))
	}
}
