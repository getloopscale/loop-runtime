// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package mutationtest_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/getloopscale/loop-runtime/operators/internal/mutationtest"
)

// A mutant counts as caught only when the run failed in each test it names, for its cause.
// A run that failed for any other reason, the API server of envtest not starting for one, is
// a problem of the run.
func TestOnlyTheNamedFailureCatchesAMutant(t *testing.T) {
	m := mutationtest.Mutant{Name: "a guard removed", CaughtBy: []string{"TestGuard"}, Cause: "want refused"}
	failed := errors.New("exit status 1")
	for _, tc := range []struct {
		name   string
		out    string
		err    error
		caught bool
	}{
		{"the named test fails for the cause", "--- FAIL: TestGuard (0.10s)\n    guard_test.go:12: allowed, want refused\nFAIL\n", failed, true},
		{"the tests pass", "ok  \tpkg\t0.1s\n", nil, false},
		{"the mutant does not build", "FAIL\tpkg [build failed]\n", failed, false},
		{"envtest does not start", "start envtest: unable to start control plane itself: failed to start the controlplane. retried 5 times\nFAIL\tpkg\t60.0s\n", failed, false},
		{"another test fails", "--- FAIL: TestOther (0.10s)\n    other_test.go:3: want refused\nFAIL\n", failed, false},
		{"a test whose name starts with the named one fails", "--- FAIL: TestGuardian (0.10s)\n    guard_test.go:12: want refused\nFAIL\n", failed, false},
		{"the named test fails for another reason", "--- FAIL: TestGuard (0.10s)\n    guard_test.go:9: timed out waiting for the namespace\nFAIL\n", failed, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			problems := mutationtest.Judge(m, []byte(tc.out), tc.err)
			if caught := len(problems) == 0; caught != tc.caught {
				t.Fatalf("caught %v, want %v: %s", caught, tc.caught, strings.Join(problems, "; "))
			}
		})
	}
}
