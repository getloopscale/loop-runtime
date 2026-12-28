// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package unit

import (
	"cmp"
	"encoding/json"
	"maps"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

// On 32ce93b the staging validation was stopped by the deploy unit's 60 minute limit (#1123):
// the probe group, then the longest, started 44 minutes into the run because the groups ran in a
// hand-written order. infra/staging/journey-plan.sh orders the groups longest first by the
// durations an environment records, and works out how long a round needs.

// writeDurations writes a durations file with the given group seconds, the screen pass's and the
// preamble's.
func writeDurations(t *testing.T, groups map[string]int, screens, preamble int) string {
	t.Helper()
	entries := map[string]any{}
	for name, seconds := range groups {
		entries[name] = map[string]any{"seconds": seconds, "measured_on": "test"}
	}
	data, err := json.Marshal(map[string]any{
		"preamble": map[string]any{"seconds": preamble, "measured_on": "test"},
		"screens":  map[string]any{"seconds": screens, "measured_on": "test"},
		"groups":   entries,
	})
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "durations.json")
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

func journeyPlan(t *testing.T, args ...string) (string, error) {
	t.Helper()
	out, err := exec.Command("bash", append([]string{filepath.Join(repoRoot(), "infra/staging/journey-plan.sh")}, args...)...).CombinedOutput()
	return string(out), err
}

func TestJourneyPlanOrdersTheLongestGroupsFirst(t *testing.T) {
	durations := writeDurations(t, map[string]int{"a: x": 100, "b: y": 300, "c: z": 200, "d: w": 200}, 0, 0)
	out, err := journeyPlan(t, "order", durations, "a: x", "b: y", "c: z", "d: w")
	if err != nil {
		t.Fatalf("journey-plan.sh order failed: %v\n%s", err, out)
	}
	// Two groups of the same length keep the order they were given in.
	if want := "b: y\nc: z\nd: w\na: x\n"; out != want {
		t.Errorf("order:\n%s\nwant:\n%s", out, want)
	}
}

// A group the file does not know, or a file entry no group has, means the file is stale: the
// plan refuses instead of guessing.
func TestJourneyPlanRefusesGroupsTheFileDoesNotRecord(t *testing.T) {
	durations := writeDurations(t, map[string]int{"a: x": 100, "gone: old": 50}, 0, 0)
	out, err := journeyPlan(t, "order", durations, "a: x", "new: y")
	if err == nil {
		t.Fatalf("a group the file does not record was planned:\n%s", out)
	}
	for _, want := range []string{"new: y", "gone: old"} {
		if !strings.Contains(out, want) {
			t.Errorf("the refusal does not name %q:\n%s", want, out)
		}
	}
}

// The budget is the slowest of the bounds a round can end by (the groups' total over the
// places, the longest-first schedule, and the screen pass after the groups of its identity),
// plus 15%, plus the preamble before the first group.
func TestJourneyPlanBudgetTakesTheSlowestBound(t *testing.T) {
	cases := []struct {
		name   string
		groups map[string]int
		want   int
	}{
		// The screen pass waits for validate's group (0 to 100) and runs 300 s: it ends last.
		{"screens", map[string]int{"validate: v": 100, "a: x": 100, "b: y": 100}, int(math.Ceil(400*1.15)) + 10},
		// The longest-first schedule: 400 on one place, 100 + 100 + 100 on the other.
		{"schedule", map[string]int{"validate: v": 100, "a: x": 400, "b: y": 100, "c: z": 100}, int(math.Ceil(400*1.15)) + 10},
		// No group of the pass's identity: the pass starts once every group ended.
		{"no identity", map[string]int{"a: x": 100, "b: y": 100, "c: z": 100}, int(math.Ceil(500*1.15)) + 10},
	}
	for _, c := range cases {
		durations := writeDurations(t, c.groups, 300, 10)
		// The groups in a fixed order, validate's first: groups of the same length start in the
		// order given.
		names := slices.Sorted(maps.Keys(c.groups))
		slices.SortStableFunc(names, func(a, b string) int {
			return cmp.Compare(boolInt(!strings.HasPrefix(a, "validate:")), boolInt(!strings.HasPrefix(b, "validate:")))
		})
		args := append([]string{"budget", durations, "2", "validate"}, names...)
		out, err := journeyPlan(t, args...)
		if err != nil {
			t.Fatalf("%s: journey-plan.sh budget failed: %v\n%s", c.name, err, out)
		}
		if got := strings.TrimSpace(out); got != strconv.Itoa(c.want) {
			t.Errorf("%s: budget %s, want %d", c.name, got, c.want)
		}
	}
	// The total over the places bounds a round whose groups cannot share them evenly.
	durations := writeDurations(t, map[string]int{"a: x": 300, "b: y": 300, "c: z": 300}, 0, 0)
	out, err := journeyPlan(t, "budget", durations, "3", "validate", "a: x", "b: y", "c: z")
	if err != nil || strings.TrimSpace(out) != strconv.Itoa(int(math.Ceil(300*1.15))) {
		t.Errorf("three equal groups on three places: budget %q (%v), want %d", out, err, int(math.Ceil(300*1.15)))
	}
}

// A group that would end past the round's deadline by the time its file records is not started,
// and says so, instead of being cut by the unit's time limit halfway.
func TestJourneyGroupsDoNotStartAGroupThatWouldEndPastTheDeadline(t *testing.T) {
	durations := writeDurations(t, map[string]int{"short: a": 1, "long: b": 1000}, 0, 0)
	deadline := time.Now().Add(60 * time.Second).Unix()
	out, err := journeyGroupsWith(t, []string{"JOURNEY_GROUPS_MAX_PARALLEL=1", "JOURNEY_GROUPS_DURATIONS=" + durations,
		"JOURNEY_GROUPS_DEADLINE=" + strconv.FormatInt(deadline, 10)}, `echo "$1 ran"`+"\n", "short: a", "long: b")
	if err == nil {
		t.Fatalf("a run with a group past its deadline exited 0:\n%s", out)
	}
	if !strings.Contains(out, "short: a ran") {
		t.Errorf("the group that fits did not run:\n%s", out)
	}
	if strings.Contains(out, "long: b ran") {
		t.Errorf("the group past the deadline ran:\n%s", out)
	}
	if !regexp.MustCompile(`journey group 2 \(long: b\) not started: it takes about 1000s by .*durations\.json and would end at \d\d:\d\d:\d\dZ, past the round's deadline \d\d:\d\d:\d\dZ`).MatchString(out) {
		t.Errorf("no line says why the group did not start:\n%s", out)
	}
}

// A group that takes more than 20% over the time its file records is named, so the file does not
// age silently.
func TestJourneyGroupsWarnWhenAGroupOutrunsItsRecordedTime(t *testing.T) {
	durations := writeDurations(t, map[string]int{"slow: a": 1, "fast: b": 100}, 0, 0)
	out, err := journeyGroupsWith(t, []string{"JOURNEY_GROUPS_DURATIONS=" + durations},
		`[[ "$1" != slow:* ]] || sleep 2.2`+"\n", "slow: a", "fast: b")
	if err != nil {
		t.Fatalf("journey-groups.sh failed: %v\n%s", err, out)
	}
	if !regexp.MustCompile(`warning: journey group 1 \(slow: a\) took [2-9]s, more than 20% over the 1s .*durations\.json records`).MatchString(out) {
		t.Errorf("no warning names the group that outran its time:\n%s", out)
	}
	if strings.Contains(out, "warning: journey group 2") {
		t.Errorf("a group within its time was warned about:\n%s", out)
	}
}

// stagingDurations is the file staging records its group durations in.
const stagingDurations = "infra/validate/environments/staging-journey-durations.json"

// Staging runs its groups longest first, by the durations it records.
func TestStagingValidateRunsTheLongestGroupsFirst(t *testing.T) {
	run := stagingRun(t)
	if run.err != nil {
		t.Fatalf("%v\n%s", run.err, run.out)
	}
	groups := strings.Split(strings.TrimSpace(run.groups), "\n")
	var file struct {
		Groups map[string]struct{ Seconds int } `json:"groups"`
	}
	if err := json.Unmarshal([]byte(readRepoFile(t, stagingDurations)), &file); err != nil {
		t.Fatal(err)
	}
	for i := 1; i < len(groups); i++ {
		if file.Groups[groups[i-1]].Seconds < file.Groups[groups[i]].Seconds {
			t.Errorf("%q (%ds) runs before %q (%ds)", groups[i-1], file.Groups[groups[i-1]].Seconds, groups[i], file.Groups[groups[i]].Seconds)
		}
	}
	plan := strings.Fields(readOrEmpty(filepath.Join(run.dir, "plan")))
	if len(plan) != 2 || !strings.HasSuffix(plan[1], stagingDurations) {
		t.Fatalf("the groups were not given the durations file and a deadline: %q", plan)
	}
	deadline, err := strconv.ParseInt(plan[0], 10, 64)
	if err != nil {
		t.Fatalf("the deadline %q is no time: %v", plan[0], err)
	}
	settings := readRepoFile(t, "infra", "validate", "environments", "staging.sh")
	slots := regexp.MustCompile(`(?m)^JOURNEY_GROUPS_MAX_PARALLEL=(\d+)$`).FindStringSubmatch(settings)
	if slots == nil {
		t.Fatal("staging sets no JOURNEY_GROUPS_MAX_PARALLEL")
	}
	out, err := journeyPlan(t, append([]string{"budget", filepath.Join(repoRoot(), stagingDurations), slots[1], "validate"}, groups...)...)
	if err != nil {
		t.Fatalf("journey-plan.sh budget failed: %v\n%s", err, out)
	}
	budget, err := strconv.Atoi(strings.TrimSpace(out))
	if err != nil {
		t.Fatalf("the budget %q is no number of seconds", out)
	}
	// The round started when the harness ran it, a little before now.
	if left := time.Until(time.Unix(deadline, 0)); left > time.Duration(budget)*time.Second || left < time.Duration(budget)*time.Second-2*time.Minute {
		t.Errorf("the round's deadline is %s away, not the budget of the recorded durations (%d s)", left, budget)
	}
}

// The validation unit's time limit is the budget of the durations staging records, rounded up to
// the minute: a change to the file changes the unit in the same pull request.
func TestTheValidateUnitAllowsTheBudgetOfTheRecordedDurations(t *testing.T) {
	unit := readRepoFile(t, "infra", "staging", "systemd", "loop-runtime-staging-validate.service")
	m := regexp.MustCompile(`(?m)^TimeoutStartSec=(\d+)min$`).FindStringSubmatch(unit)
	if m == nil {
		t.Fatalf("the validation unit sets no TimeoutStartSec in minutes:\n%s", unit)
	}
	run := stagingRun(t)
	if run.err != nil {
		t.Fatalf("%v\n%s", run.err, run.out)
	}
	settings := readRepoFile(t, "infra", "validate", "environments", "staging.sh")
	slots := regexp.MustCompile(`(?m)^JOURNEY_GROUPS_MAX_PARALLEL=(\d+)$`).FindStringSubmatch(settings)
	if slots == nil {
		t.Fatal("staging sets no JOURNEY_GROUPS_MAX_PARALLEL")
	}
	args := append([]string{"budget", filepath.Join(repoRoot(), stagingDurations), slots[1], "validate"}, strings.Split(strings.TrimSpace(run.groups), "\n")...)
	out, err := journeyPlan(t, args...)
	if err != nil {
		t.Fatalf("journey-plan.sh budget failed: %v\n%s", err, out)
	}
	budget, _ := strconv.Atoi(strings.TrimSpace(out))
	// systemd counts the wait for the platform lock in the time limit; the round's deadline
	// starts once the lock is held.
	wait := regexp.MustCompile(`flock --wait (\d+) `).FindStringSubmatch(unit)
	if wait == nil {
		t.Fatalf("the validation unit waits for the lock without a bound:\n%s", unit)
	}
	lockWait, _ := strconv.Atoi(wait[1])
	if want := (budget + lockWait + 59) / 60; m[1] != strconv.Itoa(want) {
		t.Errorf("TimeoutStartSec=%smin, but the recorded durations give a budget of %ds and the lock wait is %ds: want %dmin", m[1], budget, lockWait, want)
	}
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

// A durations file that no longer describes the round fails the validation with its status, as
// any other step that fails: the commit is not left without staging/validate.
func TestStagingValidateReportsFailureWhenTheRoundCannotBePlanned(t *testing.T) {
	h := newValidateHarness(t)
	stale := writeDurations(t, map[string]int{"gone: old": 100}, 0, 0)
	h.extraEnv = append(h.extraEnv, "VALIDATE_JOURNEY_DURATIONS="+stale)

	out, err := h.validate(validatedSHA)

	if err == nil {
		t.Fatalf("a round planned from a stale file passed:\n%s", out)
	}
	if got := h.validateStatuses(); len(got) == 0 || got[len(got)-1] != "staging/validate=failure" {
		t.Errorf("statuses %v, want staging/validate failure", got)
	}
	if !strings.Contains(out, "gone: old") {
		t.Errorf("the failure does not name the stale entry:\n%s", out)
	}
}
