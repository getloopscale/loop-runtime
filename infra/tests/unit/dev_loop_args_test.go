// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package unit

import (
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// devLoopDryRun runs dev-loop.sh --dry-run with the given journey and components and returns
// its exit status and output. The PATH holds no kubectl or helm, so a round that passes its
// argument checks fails on the first cluster read, never on staging.
func devLoopDryRun(t *testing.T, env []string, journey string, components ...string) (int, string) {
	t.Helper()
	args := append([]string{filepath.Join(repoRoot(), "infra", "staging", "dev-loop.sh"), "--dry-run", "0123456789abcdef0123456789abcdef01234567", journey}, components...)
	cmd := exec.Command("bash", args...)
	cmd.Env = append(append([]string{"PATH=/usr/bin:/bin", "HOME=" + t.TempDir(), "DEV_LOOP_KENV=/nonexistent"}, env...), "DEV_LOOP_LOCK_DIR="+t.TempDir())
	out, err := cmd.CombinedOutput()
	if exit, ok := err.(*exec.ExitError); ok {
		return exit.ExitCode(), string(out)
	}
	if err != nil {
		t.Fatal(err)
	}
	return 0, string(out)
}

// A journey whose time nobody measured gets no ceiling by default: a round that overruns holds
// staging, so the ceiling is about twice the measured time and is named when there is none.
func TestADevRoundRefusesAJourneyWithNoMeasuredCeiling(t *testing.T) {
	code, out := devLoopDryRun(t, nil, "unmeasured-journey", "tenant-operator")
	if code != 2 || !strings.Contains(out, "DEV_LOOP_JOURNEY_SECONDS") {
		t.Errorf("a round of an unmeasured journey exited %d:\n%s\nwant 2, naming DEV_LOOP_JOURNEY_SECONDS", code, out)
	}
	code, out = devLoopDryRun(t, []string{"DEV_LOOP_JOURNEY_SECONDS=120"}, "unmeasured-journey", "tenant-operator")
	if code == 2 {
		t.Errorf("a round given its ceiling was refused for its arguments:\n%s", out)
	}
}

// The API renders the snapshot the cell operator applies, so a round swaps them together: an API
// of the branch against the cell operator of develop is refused by the cell (operator level).
func TestADevRoundSwapsTheAPIAndTheCellOperatorTogether(t *testing.T) {
	for _, alone := range []string{"api", "cell-operator"} {
		_, out := devLoopDryRun(t, nil, "j10", alone)
		if !strings.Contains(out, "components: api cell-operator") {
			t.Errorf("a round naming %s alone planned:\n%s\nwant components: api cell-operator", alone, out)
		}
	}
	_, out := devLoopDryRun(t, nil, "j10", "tenant-operator")
	if !strings.Contains(out, "components: tenant-operator;") {
		t.Errorf("a round of the tenant operator planned:\n%s\nwant components: tenant-operator alone", out)
	}
}
