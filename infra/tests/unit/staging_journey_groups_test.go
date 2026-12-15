// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package unit

import (
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

// infra/staging/journey-groups.sh runs the staging journeys as groups side by side. The
// suite used to run its 173 specs one after another for 23 minutes, most of it waiting on
// builds and rollouts.

// journeyGroups runs journey-groups.sh with a fake group command.
func journeyGroups(t *testing.T, group string, filters ...string) (string, error) {
	t.Helper()
	return journeyGroupsWith(t, nil, group, filters...)
}

// journeyGroupsWith runs journey-groups.sh with extra environment.
func journeyGroupsWith(t *testing.T, env []string, group string, filters ...string) (string, error) {
	t.Helper()
	cmd := filepath.Join(t.TempDir(), "group")
	if err := os.WriteFile(cmd, []byte("#!/usr/bin/env bash\n"+group), 0o755); err != nil {
		t.Fatal(err)
	}
	run := exec.Command("bash", append([]string{filepath.Join(repoRoot(), "infra/staging/journey-groups.sh"), cmd}, filters...)...)
	run.Env = append(os.Environ(), env...)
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

// The staging host runs out of memory when every group starts its first deploy at once: on
// e7ac663 the load reached 66 on 8 cores, with 25% of the time stalled on memory, a minute
// after seven groups started. JOURNEY_GROUPS_MAX_PARALLEL caps how many run at a time, and
// the next group starts as soon as one ends, in the order given.
func TestJourneyGroupsRunAtMostTheCapAtATime(t *testing.T) {
	dir := t.TempDir()
	group := `touch ` + dir + `/"$1"
running=$(ls ` + dir + ` | grep -c .)
echo "$running" >>` + dir + `.peak
sleep 0.3
rm -f ` + dir + `/"$1"
echo "$1 ran"
`
	out, err := journeyGroupsWith(t, []string{"JOURNEY_GROUPS_MAX_PARALLEL=2"}, group, "a", "b", "c", "d", "e")
	if err != nil {
		t.Fatalf("journey-groups.sh failed: %v\n%s", err, out)
	}
	data, err := os.ReadFile(dir + ".peak")
	if err != nil {
		t.Fatal(err)
	}
	for _, seen := range strings.Fields(string(data)) {
		if seen != "1" && seen != "2" {
			t.Errorf("%s groups ran at once, want at most 2", seen)
		}
	}
	for _, filter := range []string{"a", "b", "c", "d", "e"} {
		if !strings.Contains(out, filter+" ran") {
			t.Errorf("group %s did not run:\n%s", filter, out)
		}
	}
	if !regexp.MustCompile(`journey group 5 \(e\) exited 0`).MatchString(out) {
		t.Errorf("no summary line for the last group:\n%s", out)
	}
}

func TestJourneyGroupsRefuseACapThatIsNotAPositiveNumber(t *testing.T) {
	out, err := journeyGroupsWith(t, []string{"JOURNEY_GROUPS_MAX_PARALLEL=0"}, "exit 0\n", "a")
	if err == nil {
		t.Fatalf("a cap of 0 was accepted, and would run no group:\n%s", out)
	}
}

// validate.sh caps the groups that run at once at two. Four at once were still too many for
// the staging host: on 8ae53b5 the load reached 95 on 8 cores, available memory fell to
// 1.1 GB with 42% of the time stalled on memory, and 13 specs failed on 502 answers.
func TestStagingValidateCapsTheGroupsThatRunAtOnce(t *testing.T) {
	script, _ := validateScript(t)
	settings := readRepoFile(t, "infra", "validate", "environments", "staging.sh")
	m := regexp.MustCompile(`(?m)^JOURNEY_GROUPS_MAX_PARALLEL=(\d+)$`).FindStringSubmatch(settings)
	if m == nil || !regexp.MustCompile(`(?m)^export JOURNEY_GROUPS_MAX_PARALLEL$`).MatchString(script) {
		t.Fatal("validate.sh exports no JOURNEY_GROUPS_MAX_PARALLEL")
	}
	groups := regexp.MustCompile(`(?s)\nJOURNEY_GROUPS=\((.*?)\n\)`).FindStringSubmatch(script)
	if groups == nil {
		t.Fatal("validate.sh sets no JOURNEY_GROUPS")
	}
	count := len(regexp.MustCompile(`(?m)^"`).FindAllString(groups[1], -1))
	limit, _ := strconv.Atoi(m[1])
	if limit < 1 || limit >= count {
		t.Errorf("JOURNEY_GROUPS_MAX_PARALLEL=%d with %d groups: it caps nothing", limit, count)
	}
	if limit > 2 {
		t.Errorf("JOURNEY_GROUPS_MAX_PARALLEL=%d: more than two groups at once overload the staging host", limit)
	}
}
