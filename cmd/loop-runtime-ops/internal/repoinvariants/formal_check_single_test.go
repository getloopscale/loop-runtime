// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

// formal/delivery/check.sh runs one check of a profile when its second
// argument names it, so a check too long for a profile's run is run by hand
// through the repository's own command, with the same flags and expectations.
// The tests drive the script in its listing mode (FORMAL_LIST_GROUPS=true),
// which selects checks without starting TLC.
package repoinvariants

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/getloopscale/loop-runtime/cmd/loop-runtime-ops/internal/quality/qtestutil"
)

// listChecks runs check.sh in listing mode with args and returns its output
// lines and its error.
func listChecks(t *testing.T, args ...string) ([]string, string, error) {
	t.Helper()
	script := filepath.Join(qtestutil.MustRepoRoot(), "formal", "delivery", "check.sh")
	cmd := exec.Command("bash", append([]string{script}, args...)...)
	cmd.Env = append(os.Environ(), "FORMAL_LIST_GROUPS=true")
	out, err := cmd.Output()
	stderr := ""
	if exitErr, ok := err.(*exec.ExitError); ok {
		stderr = string(exitErr.Stderr)
	}
	var lines []string
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		if line != "" {
			lines = append(lines, line)
		}
	}
	return lines, stderr, err
}

func TestACheckNamedAfterTheProfileIsTheOnlyOneSelected(t *testing.T) {
	all, _, err := listChecks(t, "quick")
	if err != nil {
		t.Fatalf("listing the quick profile: %v", err)
	}
	if len(all) < 2 {
		t.Fatalf("the quick profile lists %d checks; the test needs more than one to show a selection", len(all))
	}
	one, stderr, err := listChecks(t, "quick", "absence-proof")
	if err != nil {
		t.Fatalf("listing one check: %v; stderr: %s", err, stderr)
	}
	if len(one) != 1 || one[0] != "absence-proof" {
		t.Fatalf("check.sh quick absence-proof selects %q, want exactly the one check, of group absence-proof", one)
	}
}

func TestACheckNameThatSelectsNothingFails(t *testing.T) {
	lines, stderr, err := listChecks(t, "quick", "no-such-check")
	if err == nil {
		t.Fatalf("check.sh quick no-such-check exited 0 with %q; a name that selects no check must fail", lines)
	}
	if !strings.Contains(strings.Join(lines, "\n")+stderr, "no-such-check") {
		t.Fatalf("the failure does not name the check asked for: stdout %q, stderr %q", lines, stderr)
	}
}
