// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package unit

import (
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// infra/staging/journey-groups.sh runs the staging journeys as groups side by side. The
// suite used to run its 173 specs one after another for 23 minutes, most of it waiting on
// builds and rollouts.

// journeyGroups runs journey-groups.sh with a fake group command.
func journeyGroups(t *testing.T, group string, filters ...string) (string, error) {
	t.Helper()
	cmd := filepath.Join(t.TempDir(), "group")
	if err := os.WriteFile(cmd, []byte("#!/usr/bin/env bash\n"+group), 0o755); err != nil {
		t.Fatal(err)
	}
	run := exec.Command("bash", append([]string{filepath.Join(repoRoot(), "infra/staging/journey-groups.sh"), cmd}, filters...)...)
	out, err := run.CombinedOutput()
	return string(out), err
}

func TestJourneyGroupsRunSideBySide(t *testing.T) {
	started := filepath.Join(t.TempDir(), "started")
	// Each group records that it started and waits until all three have: run one after
	// another, the first never sees the others and gives up.
	group := `echo "$1" >>` + started + `
for _ in $(seq 100); do
  (( $(wc -l <` + started + `) >= 3 )) && { echo "group $1 saw every group start"; exit 0; }
  sleep 0.1
done
echo "group $1 ran alone" >&2
exit 1
`
	out, err := journeyGroups(t, group, "j01 || j02", "app-lifecycle", "cli")
	if err != nil {
		t.Fatalf("the groups did not run side by side: %v\n%s", err, out)
	}
	for _, filter := range []string{"j01 || j02", "app-lifecycle", "cli"} {
		if !strings.Contains(out, "group "+filter+" saw every group start") {
			t.Errorf("the output of the group %q is missing:\n%s", filter, out)
		}
	}
}

func TestJourneyGroupsFailWhenOneGroupFails(t *testing.T) {
	marker := filepath.Join(t.TempDir(), "finished")
	group := `if [[ "$1" == bad ]]; then echo "[FAIL] a bad spec"; exit 3; fi
sleep 0.5
echo "$1" >>` + marker + `
echo "group $1 passed"
`
	out, err := journeyGroups(t, group, "good", "bad", "other")
	if err == nil {
		t.Fatalf("a failed group left the run green:\n%s", out)
	}
	// The other groups still run to the end: one failed journey says nothing about the rest.
	data, _ := os.ReadFile(marker)
	if got := strings.Fields(string(data)); len(got) != 2 {
		t.Errorf("groups that finished: %v, want good and other", got)
	}
	if !strings.Contains(out, "[FAIL] a bad spec") {
		t.Errorf("the failed group's output is missing, and validate.sh counts the [FAIL] lines in it:\n%s", out)
	}
	if !regexp.MustCompile(`journey group 2 \(bad\) exited 3 after \d+s`).MatchString(out) {
		t.Errorf("no summary line names the failed group and its exit:\n%s", out)
	}
}

// The output of a group is printed whole, after the group ends, so the lines of two
// journeys never interleave in the validate log.
func TestJourneyGroupsKeepEachGroupsOutputTogether(t *testing.T) {
	group := `for i in 1 2 3; do echo "$1 line $i"; sleep 0.1; done
`
	out, err := journeyGroups(t, group, "a", "b")
	if err != nil {
		t.Fatalf("journey-groups.sh failed: %v\n%s", err, out)
	}
	if !strings.Contains(out, "a line 1\na line 2\na line 3\n") || !strings.Contains(out, "b line 1\nb line 2\nb line 3\n") {
		t.Errorf("the lines of the two groups interleave:\n%s", out)
	}
}

func TestJourneyGroupsRefuseARunWithNoGroup(t *testing.T) {
	out, err := journeyGroups(t, "exit 0\n")
	if err == nil {
		t.Fatalf("a run with no group passed, and would select no journey:\n%s", out)
	}
}
