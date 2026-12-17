// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package unit

import (
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// The nightly run: the journeys too heavy for every deploy (the size cap of a customer
// database, getloopscale/loop-databases#18, fills one past its plan's cap) run once a day,
// after the rebuild and its restore drill, on an identity of their own. They report
// staging/nightly on the rebuilt commit and raise or clear the nightly alarm, the channel of
// the restore drill's alarm.

// nightlyRun runs validate.sh with VALIDATE_NIGHTLY; the suite is sourced, so it records the
// groups, and the alarm records its arguments.
func nightlyRun(t *testing.T, suiteExit string, nightly bool) (h *validateHarness, groups, alarms string, out string, err error) {
	t.Helper()
	h = newValidateHarness(t)
	dir := t.TempDir()
	suite := filepath.Join(dir, "suite")
	body := `for g in "${JOURNEY_GROUPS[@]}"; do echo "$g"; done >"` + filepath.Join(dir, "groups") + `"
(exit ` + suiteExit + `)`
	if err := os.WriteFile(suite, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	alarm := stub(t, `echo "$*" >>`+filepath.Join(dir, "alarms"))
	h.extraEnv = append(h.extraEnv, "VALIDATE_SUITE_CMD=source "+suite, "VALIDATE_ALARM_CMD="+alarm)
	if nightly {
		h.extraEnv = append(h.extraEnv, "VALIDATE_NIGHTLY=1")
	}
	out, err = h.validate(validatedSHA)
	read := func(name string) string {
		raw, _ := os.ReadFile(filepath.Join(dir, name))
		return string(raw)
	}
	return h, strings.TrimSpace(read("groups")), read("alarms"), out, err
}

func contextsWithPrefix(h *validateHarness, prefix string) []string {
	var out []string
	for _, c := range h.github.contexts() {
		if strings.HasPrefix(c, prefix) {
			out = append(out, c)
		}
	}
	return out
}

func TestTheNightlyRunRunsTheSizeCapJourneyAsItsOwnIdentity(t *testing.T) {
	h, groups, alarms, out, err := nightlyRun(t, "0", true)

	if err != nil {
		t.Fatalf("a nightly run whose journeys passed failed: %v\n%s", err, out)
	}
	if groups != "nightly: db-size-cap" {
		t.Errorf("the nightly run ran the groups %q, want only \"nightly: db-size-cap\"", groups)
	}
	if got := strings.Join(contextsWithPrefix(h, "staging/nightly="), ","); got != "staging/nightly=pending,staging/nightly=success" {
		t.Errorf("staging/nightly statuses %s, want pending then success", got)
	}
	if got := contextsWithPrefix(h, "staging/validate="); len(got) > 0 {
		t.Errorf("the nightly run posted %v: staging/validate belongs to the deploy's run", got)
	}
	if got := contextsWithPrefix(h, "staging/screens="); len(got) > 0 {
		t.Errorf("the nightly run opened the screens: %v", got)
	}
	if !strings.HasPrefix(alarms, "clear nightly ") {
		t.Errorf("a good nightly run did not clear the nightly alarm: %q", alarms)
	}
	if _, err := os.Stat(filepath.Join(h.state, "logs", validatedSHA+".nightly.log")); err != nil {
		t.Errorf("the nightly run keeps no log of its own: %v", err)
	}
	if _, err := os.Stat(filepath.Join(h.state, "logs", validatedSHA+".validate.log")); err == nil {
		t.Error("the nightly run wrote the deploy's validate log")
	}
}

func TestAFailedNightlyRunRaisesTheNightlyAlarmAndAFailedStatus(t *testing.T) {
	h, _, alarms, out, err := nightlyRun(t, "1", true)

	if err == nil {
		t.Fatalf("a nightly run whose journeys failed exited 0\n%s", out)
	}
	if got := strings.Join(contextsWithPrefix(h, "staging/nightly="), ","); got != "staging/nightly=pending,staging/nightly=failure" {
		t.Errorf("staging/nightly statuses %s, want pending then failure", got)
	}
	log := filepath.Join(h.state, "logs", validatedSHA+".nightly.log")
	if !strings.HasPrefix(alarms, "raise nightly ") || !strings.Contains(alarms, log) {
		t.Errorf("a failed nightly run raised %q, want the nightly alarm with its log %s", alarms, log)
	}
}

// The deploy's run never runs the nightly journeys and never touches their alarm.
func TestTheDeploysRunLeavesTheNightlyJourneysAndAlarmAlone(t *testing.T) {
	_, groups, alarms, out, err := nightlyRun(t, "0", false)

	if err != nil {
		t.Fatalf("validate failed: %v\n%s", err, out)
	}
	if strings.Contains(groups, "db-size-cap") || strings.Contains(groups, "nightly:") {
		t.Errorf("the deploy's run selects the nightly journeys:\n%s", groups)
	}
	if !strings.Contains(groups, "size-cap-wiring") {
		t.Errorf("the deploy's run does not check that the size cap is wired:\n%s", groups)
	}
	if alarms != "" {
		t.Errorf("the deploy's run called the alarm: %q", alarms)
	}
}

func rebuildWithNightly(t *testing.T, drillExit, nightlyExit string) (ran string, err error) {
	t.Helper()
	h := newDeployHarness(t)
	server := httptest.NewServer(&fakeIssues{})
	t.Cleanup(server.Close)
	record := filepath.Join(t.TempDir(), "nightly")
	cmd := exec.Command("bash", filepath.Join(repoRoot(), "infra/staging/rebuild.sh"))
	cmd.Env = append(alarmEnv(t, server),
		"DEPLOY_REMOTE="+h.remote,
		"DEPLOY_STATE_DIR="+h.state,
		"REBUILD_UP_CMD="+stub(t, "exit 0"),
		"REBUILD_ALARM_CMD=bash "+filepath.Join(repoRoot(), "infra/staging/alarm.sh"),
		"REBUILD_RESTORE_DRILL_CMD="+stub(t, "exit "+drillExit),
		"REBUILD_NIGHTLY_CMD="+stub(t, `echo "$1 nightly=$VALIDATE_NIGHTLY" > `+record+"\nexit "+nightlyExit),
	)
	out, err := cmd.CombinedOutput()
	t.Logf("rebuild.sh:\n%s", out)
	raw, _ := os.ReadFile(record)
	return strings.TrimSpace(string(raw)), err
}

func TestAGoodRebuildRunsTheNightlyJourneysOnTheRebuiltCommit(t *testing.T) {
	ran, err := rebuildWithNightly(t, "0", "0")

	if err != nil {
		t.Fatalf("a good rebuild with good nightly journeys failed: %v", err)
	}
	sha, nightly, _ := strings.Cut(ran, " ")
	if len(sha) != 40 || nightly != "nightly=1" {
		t.Errorf("the nightly journeys ran as %q, want the rebuilt commit with VALIDATE_NIGHTLY=1", ran)
	}
}

// The drill and the nightly journeys prove different things: a failed drill does not hide
// what the journeys would have found.
func TestTheNightlyJourneysRunAfterAFailedRestoreDrill(t *testing.T) {
	ran, err := rebuildWithNightly(t, "1", "0")

	if err == nil {
		t.Error("the rebuild run exited 0 although the restore drill failed")
	}
	if ran == "" {
		t.Error("the nightly journeys did not run after a failed restore drill")
	}
}

func TestFailedNightlyJourneysFailTheRebuildRun(t *testing.T) {
	_, err := rebuildWithNightly(t, "0", "1")

	if err == nil {
		t.Error("the rebuild run exited 0 although the nightly journeys failed")
	}
}
