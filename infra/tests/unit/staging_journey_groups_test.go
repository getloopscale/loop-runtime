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

// pressureDir writes a /proc/pressure of the test with the given avg10 of the some lines.
func groupPressureDir(t *testing.T, cpu, memory string) string {
	t.Helper()
	dir := t.TempDir()
	writeGroupPressure(t, dir, cpu, memory)
	return dir
}

func writeGroupPressure(t *testing.T, dir, cpu, memory string) {
	t.Helper()
	for name, avg10 := range map[string]string{"cpu": cpu, "memory": memory} {
		line := "some avg10=" + avg10 + " avg60=1.00 avg300=1.00 total=100\nfull avg10=0.00 avg60=0.00 avg300=0.00 total=0\n"
		if err := os.WriteFile(filepath.Join(dir, name), []byte(line), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func groupPressureEnv(dir string) []string {
	return []string{"JOURNEY_GROUPS_PRESSURE_DIR=" + dir, "JOURNEY_GROUPS_MAX_CPU_PRESSURE=60",
		"JOURNEY_GROUPS_MAX_MEMORY_PRESSURE=5", "JOURNEY_GROUPS_PRESSURE_POLL=0.05"}
}

// A loaded host holds the next group back until its pressure falls under the ceiling: the
// first deploys of four groups at once took the load to 95 on 8ae53b5.
func TestJourneyGroupsHoldTheNextGroupWhileTheHostIsUnderPressure(t *testing.T) {
	for name, load := range map[string][2]string{"cpu": {"85.00", "0.00"}, "memory": {"0.00", "12.50"}} {
		t.Run(name, func(t *testing.T) {
			pressure := groupPressureDir(t, load[0], load[1])
			log := filepath.Join(t.TempDir(), "log")
			group := `echo "$1 started" >>` + log + `
if [[ "$1" == a ]]; then
  sleep 0.5
  echo "pressure fell" >>` + log + `
  # Renamed into place: the kernel's file never reads half written.
  for f in cpu memory; do
    printf 'some avg10=10.00 avg60=1.00 avg300=1.00 total=1\n' >` + pressure + `/$f.new && mv ` + pressure + `/$f.new ` + pressure + `/$f
  done
  sleep 0.5
fi
`
			out, err := journeyGroupsWith(t, groupPressureEnv(pressure), group, "a", "b")
			if err != nil {
				t.Fatalf("journey-groups.sh failed: %v\n%s", err, out)
			}
			if got := readOrEmpty(log); got != "a started\npressure fell\nb started\n" {
				t.Errorf("group b did not wait for the pressure to fall:\n%s", got)
			}
			if !strings.Contains(out, "journey group 2 (b) held: ") || !strings.Contains(out, "journey group 2 (b) let in after ") {
				t.Errorf("the hold is not named in the output:\n%s", out)
			}
		})
	}
}

// Under the ceiling every group runs at once, as without a gate.
func TestJourneyGroupsLetEveryGroupInUnderTheCeiling(t *testing.T) {
	started := filepath.Join(t.TempDir(), "started")
	group := `echo "$1" >>` + started + `
for _ in $(seq 100); do
  (( $(wc -l <` + started + `) >= 3 )) && exit 0
  sleep 0.1
done
exit 1
`
	out, err := journeyGroupsWith(t, groupPressureEnv(groupPressureDir(t, "59.99", "4.99")), group, "a", "b", "c")
	if err != nil || strings.Contains(out, "held") {
		t.Fatalf("groups under the ceiling did not all run at once: %v\n%s", err, out)
	}
}

// A group starts whatever the pressure once no other group runs, so a loaded host slows the
// round and never stops it.
func TestJourneyGroupsStartAGroupUnderPressureWhenNoneRuns(t *testing.T) {
	out, err := journeyGroupsWith(t, groupPressureEnv(groupPressureDir(t, "99.00", "99.00")), `echo "$1 ran"`+"\n", "a", "b")
	if err != nil || !strings.Contains(out, "a ran") || !strings.Contains(out, "b ran") {
		t.Fatalf("a loaded host stopped the round: %v\n%s", err, out)
	}
}

// A gate that cannot see the host's pressure ends the run before any group, rather than let
// every group in.
func TestJourneyGroupsRefuseAPressureFileTheyCannotRead(t *testing.T) {
	ran := filepath.Join(t.TempDir(), "ran")
	missing := t.TempDir()
	broken := groupPressureDir(t, "1.00", "1.00")
	if err := os.WriteFile(filepath.Join(broken, "memory"), []byte("full avg10=0.00\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	for name, dir := range map[string]string{"missing": missing, "no some line": broken} {
		out, err := journeyGroupsWith(t, groupPressureEnv(dir), `touch `+ran+"\n", "a")
		if err == nil || !strings.Contains(out, "no avg10 on the some line") {
			t.Errorf("%s: a pressure the gate cannot read passed: %v\n%s", name, err, out)
		}
		if _, statErr := os.Stat(ran); statErr == nil {
			t.Errorf("%s: a group ran with no pressure to go by", name)
		}
	}
	out, err := journeyGroupsWith(t, []string{"JOURNEY_GROUPS_PRESSURE_DIR=" + broken}, "exit 0\n", "a")
	if err == nil {
		t.Errorf("a gate with no ceiling was accepted:\n%s", out)
	}
}

// The next group waits JOURNEY_GROUPS_START_GAP after the one before it started, so the first
// deploy of that group shows in the pressure before the gate reads it.
func TestJourneyGroupsSpaceTheStartsByTheGap(t *testing.T) {
	log := filepath.Join(t.TempDir(), "log")
	group := `echo "$1 $EPOCHREALTIME" >>` + log + `
sleep 1
`
	out, err := journeyGroupsWith(t, append(groupPressureEnv(groupPressureDir(t, "0.00", "0.00")), "JOURNEY_GROUPS_START_GAP=0.4"), group, "a", "b")
	if err != nil {
		t.Fatalf("journey-groups.sh failed: %v\n%s", err, out)
	}
	var starts []float64
	for _, line := range strings.Split(strings.TrimSpace(readOrEmpty(log)), "\n") {
		f := strings.Fields(line)
		at, _ := strconv.ParseFloat(f[1], 64)
		starts = append(starts, at)
	}
	if len(starts) != 2 || starts[1]-starts[0] < 0.4 || starts[1]-starts[0] > 0.9 {
		t.Errorf("the second group started %v after the first, want the 0.4s gap and still beside it", starts)
	}
}

// Staging runs at most two groups at a time, and holds the second one while the host is under
// pressure. Without the cap, on 915a7b197 all 13 groups and the screen pass ran at once, the
// load stayed at 36 to 42 for minutes, the aws-emulator that serves the ELB and the API's nonce
// store fell behind, and 9 specs and 4 screens failed on 502 and 503 answers (#1948). The cap
// goes only with this test, and with two green full validates of what replaces it.
func TestStagingValidateRunsTwoGroupsAtATimeByTheHostPressure(t *testing.T) {
	run := stagingRun(t)
	if run.err != nil {
		t.Fatalf("%v\n%s", run.err, run.out)
	}
	admission := map[string]string{}
	for _, line := range strings.Split(readOrEmpty(filepath.Join(run.dir, "admission")), "\n") {
		if k, v, ok := strings.Cut(line, "="); ok {
			admission[k] = v
		}
	}
	if admission["JOURNEY_GROUPS_PRESSURE_DIR"] != "/proc/pressure" {
		t.Errorf("the groups do not read the host's pressure: %v", admission)
	}
	if admission["JOURNEY_GROUPS_MAX_PARALLEL"] != "2" {
		t.Errorf("JOURNEY_GROUPS_MAX_PARALLEL=%q: staging runs two groups at a time at most", admission["JOURNEY_GROUPS_MAX_PARALLEL"])
	}
	if admission["JOURNEY_GROUPS_BASE_PARALLEL"] != "2" || !strings.HasSuffix(admission["JOURNEY_GROUPS_EXTRA_ADMIT_CMD"], "/staging/host2-gate.sh check") {
		t.Errorf("groups beyond two are not let in by the zone host's gate: base %q, command %q",
			admission["JOURNEY_GROUPS_BASE_PARALLEL"], admission["JOURNEY_GROUPS_EXTRA_ADMIT_CMD"])
	}
	for _, ceiling := range []string{"JOURNEY_GROUPS_MAX_CPU_PRESSURE", "JOURNEY_GROUPS_MAX_MEMORY_PRESSURE", "JOURNEY_GROUPS_START_GAP"} {
		if v, err := strconv.ParseFloat(admission[ceiling], 64); err != nil || v <= 0 {
			t.Errorf("%s=%q: want a positive number", ceiling, admission[ceiling])
		}
	}
}

// peakGroups runs five groups that record how many run at once, with the extra admission
// command given, and returns the output and the highest count seen.
func peakGroups(t *testing.T, extra string, env ...string) (string, int) {
	t.Helper()
	dir := t.TempDir()
	group := `touch ` + dir + `/"$1"
ls ` + dir + ` | grep -c . >>` + dir + `.peak
sleep 0.6
rm -f ` + dir + `/"$1"
`
	env = append([]string{"JOURNEY_GROUPS_MAX_PARALLEL=4", "JOURNEY_GROUPS_BASE_PARALLEL=2",
		"JOURNEY_GROUPS_EXTRA_POLL=0.1", "JOURNEY_GROUPS_EXTRA_ADMIT_CMD=" + extra}, env...)
	out, err := journeyGroupsWith(t, env, group, "a", "b", "c", "d", "e")
	if err != nil {
		t.Fatalf("journey-groups.sh failed: %v\n%s", err, out)
	}
	peak := 0
	for _, seen := range strings.Fields(readOrEmpty(dir + ".peak")) {
		n, _ := strconv.Atoi(seen)
		peak = max(peak, n)
	}
	return out, peak
}

func TestJourneyGroupsBeyondTheBaseWaitForTheExtraAdmission(t *testing.T) {
	out, peak := peakGroups(t, "echo host 2 under pressure; exit 1")
	if peak > 2 {
		t.Errorf("%d groups ran at once while the extra admission refused, want 2 at most", peak)
	}
	if !strings.Contains(out, "host 2 under pressure") || !strings.Contains(out, "groups beyond 2 held by: ") {
		t.Errorf("the hold is not named in the output:\n%s", out)
	}
	printed := 0
	for _, line := range strings.Split(out, "\n") {
		if line == "host 2 under pressure" {
			printed++
		}
	}
	if printed != 1 {
		t.Errorf("the command's output is printed again with the same exit code:\n%s", out)
	}
}

func TestJourneyGroupsBeyondTheBaseRunOnceTheExtraAdmissionLetsThemIn(t *testing.T) {
	_, peak := peakGroups(t, "exit 0")
	if peak < 3 {
		t.Errorf("at most %d groups ran at once with the extra admission open, want more than the base of 2", peak)
	}
}

// The command keeps reading while the groups it let in run, after the last one started.
func TestJourneyGroupsReadTheExtraAdmissionToTheEndOfTheRound(t *testing.T) {
	log := filepath.Join(t.TempDir(), "log")
	// a and b end first; c, d and e still run, more than the base, once e started.
	group := `echo "start $1" >>` + log + `
case "$1" in a|b) sleep 0.4 ;; *) sleep 1.2 ;; esac
`
	env := []string{"JOURNEY_GROUPS_MAX_PARALLEL=4", "JOURNEY_GROUPS_BASE_PARALLEL=2",
		"JOURNEY_GROUPS_EXTRA_POLL=0.1", "JOURNEY_GROUPS_EXTRA_ADMIT_CMD=echo read >>" + log}
	if out, err := journeyGroupsWith(t, env, group, "a", "b", "c", "d", "e"); err != nil {
		t.Fatalf("journey-groups.sh failed: %v\n%s", err, out)
	}
	lines := strings.Split(readOrEmpty(log), "\n")
	last := -1
	for i, line := range lines {
		if line == "start e" {
			last = i
		}
	}
	if last < 0 {
		t.Fatalf("group e never started:\n%s", strings.Join(lines, "\n"))
	}
	if after := strings.Count(strings.Join(lines[last:], "\n"), "read"); after < 3 {
		t.Errorf("the extra admission ran %d times after the last group started, want it read while the groups beyond the base run:\n%s", after, strings.Join(lines, "\n"))
	}
}
