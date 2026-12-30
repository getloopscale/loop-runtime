// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package unit

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// rebootHarness is a deploy harness whose emulator lists only the clusters given, and whose
// systemctl records each call and answers the monotonic timestamps of the emulator's start and
// of the rebuild's last exit from the two files it returns, and the rebuild's ActiveState from
// rebuildStateFile. They start as after a reboot: the emulator started this boot, and no rebuild
// ran yet nor runs now.
func rebootHarness(t *testing.T, clusters string) (h *deployHarness, systemctlCalls, emulatorStarted, rebuildEnded string) {
	t.Helper()
	h = newDeployHarness(t)
	h.clusters = &clusters
	dir := t.TempDir()
	systemctlCalls = filepath.Join(dir, "systemctl-calls")
	emulatorStarted = filepath.Join(dir, "emulator-started")
	rebuildEnded = filepath.Join(dir, "rebuild-ended")
	writeTimestamp(t, emulatorStarted, "40000000")
	writeTimestamp(t, rebuildEnded, "0")
	writeTimestamp(t, rebuildStateFile(systemctlCalls), "inactive")
	systemctl := filepath.Join(dir, "fake-systemctl")
	script := fmt.Sprintf(`#!/usr/bin/env bash
echo "$*" >> %q
case "$*" in
  "show --property=ActiveEnterTimestampMonotonic --value aws-emulator.service") cat %q ;;
  "show --property=ExecMainExitTimestampMonotonic --value loop-runtime-staging-rebuild.service") cat %q ;;
  "show --property=ActiveState --value loop-runtime-staging-rebuild.service") cat %q ;;
esac
`, systemctlCalls, emulatorStarted, rebuildEnded, rebuildStateFile(systemctlCalls))
	if err := os.WriteFile(systemctl, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	h.extraEnv = append(h.extraEnv, "DEPLOY_SYSTEMCTL="+systemctl)
	return h, systemctlCalls, emulatorStarted, rebuildEnded
}

// rebuildStateFile is where rebootHarness's systemctl reads the rebuild's ActiveState from.
func rebuildStateFile(systemctlCalls string) string {
	return filepath.Join(filepath.Dir(systemctlCalls), "rebuild-state")
}

func writeTimestamp(t *testing.T, path, microseconds string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(microseconds+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
}

const allStagingClusters = "loop-runtime-staging-core\nloop-runtime-staging-build\nloop-runtime-staging-cell-0\nloop-runtime-staging-cell-1\nloop-runtime-staging-secrets\n"

func rebuildStarts(calls string) int {
	return strings.Count(readOrEmpty(calls), "start --no-block loop-runtime-staging-rebuild.service")
}

func headStates(h *deployHarness) []string {
	var out []string
	for _, c := range h.github.contexts() {
		if strings.HasPrefix(c, "staging/deploy=") {
			out = append(out, strings.TrimPrefix(c, "staging/deploy="))
		}
	}
	return out
}

// After a host reboot the emulator has no clusters. The deploy does not run the platform into
// "No cluster found": it names the cause on the head and starts the rebuild (#1960).
func TestStagingDeployStartsTheRebuildWhenTheClustersAreGone(t *testing.T) {
	h, calls, _, _ := rebootHarness(t, "")
	h.commit(stagingPins + "# change\n")
	h.artifactsRun("completed", "success")

	out, err := h.deploy()
	if err != nil {
		t.Fatalf("a deploy that found the clusters gone and started the rebuild failed: %v\n%s", err, out)
	}
	if n := rebuildStarts(calls); n != 1 {
		t.Fatalf("the rebuild was started %d times, want 1:\n%s", n, out)
	}
	if calls := h.deployedTags(); len(calls) != 0 {
		t.Errorf("the platform ran %d times on clusters that do not exist", len(calls))
	}
	if !strings.Contains(out, "loop-runtime-staging-core") || !strings.Contains(out, "as after a restart of it or of the host") {
		t.Errorf("the log does not name the missing clusters and the restart:\n%s", out)
	}
	if got := headStates(h); len(got) != 1 || got[0] != "failure" {
		t.Errorf("staging/deploy on the head is %v, want one failure that names the rebuild", got)
	}
	if _, err := os.Stat(filepath.Join(h.state, "handled")); !os.IsNotExist(err) {
		t.Errorf("the head was marked handled, so the rebuild would not hand it back: %v", err)
	}
}

// A head deployed before the reboot is already handled, and a run that stopped there would
// leave staging down until 06:00.
func TestStagingDeployStartsTheRebuildForAHeadItAlreadyHandled(t *testing.T) {
	h, calls, _, _ := rebootHarness(t, allStagingClusters)
	h.commit(stagingPins + "# change\n")
	h.artifactsRun("completed", "success")
	if out, err := h.deploy(); err != nil {
		t.Fatalf("deploy failed: %v\n%s", err, out)
	}
	none := ""
	h.clusters = &none

	if out, err := h.deploy(); err != nil || rebuildStarts(calls) != 1 {
		t.Fatalf("a handled head with its clusters gone: exit %v, %d rebuilds started, want 1:\n%s", err, rebuildStarts(calls), out)
	}
}

func TestStagingDeployStartsTheRebuildWhenOneClusterIsGone(t *testing.T) {
	h, calls, _, _ := rebootHarness(t, "loop-runtime-staging-core\nloop-runtime-staging-build\nloop-runtime-staging-cell-0\nloop-runtime-staging-secrets\n")
	h.commit(stagingPins + "# change\n")
	h.artifactsRun("completed", "success")

	out, _ := h.deploy()
	if rebuildStarts(calls) != 1 || !strings.Contains(out, "loop-runtime-staging-cell-1") {
		t.Fatalf("cell-1 gone: %d rebuilds started, want 1 naming it:\n%s", rebuildStarts(calls), out)
	}
}

// A rebuild that did not bring the clusters back is not started again every five minutes: the
// rebuild ended after the emulator started (it restarts the emulator itself), so the next run
// fails instead.
func TestStagingDeployDoesNotStartAnotherRebuildAfterOneLeftTheClustersGone(t *testing.T) {
	h, calls, emulatorStarted, rebuildEnded := rebootHarness(t, "")
	h.commit(stagingPins + "# change\n")
	h.artifactsRun("completed", "success")
	h.deploy()
	writeTimestamp(t, emulatorStarted, "41000000")
	writeTimestamp(t, rebuildEnded, "90000000")

	out, err := h.deploy()
	if exitStatus(err) != 1 {
		t.Fatalf("a run after a rebuild that left the clusters gone exited %d, want 1:\n%s", exitStatus(err), out)
	}
	if n := rebuildStarts(calls); n != 1 {
		t.Fatalf("%d rebuilds were started, want the first one only", n)
	}
	if !strings.Contains(out, "still gone after the last rebuild") {
		t.Errorf("the failure does not say the last rebuild left the clusters gone:\n%s", out)
	}
}

// The emulator loses its clusters on any restart, not only on a reboot: a crash, an OOM kill or
// an update restarts it within the same boot, after the last rebuild ended. Each such restart
// gets a rebuild.
func TestStagingDeployStartsARebuildForEachRestartOfTheEmulator(t *testing.T) {
	h, calls, emulatorStarted, rebuildEnded := rebootHarness(t, "")
	h.commit(stagingPins + "# change\n")
	h.artifactsRun("completed", "success")
	h.deploy()
	writeTimestamp(t, emulatorStarted, "41000000")
	writeTimestamp(t, rebuildEnded, "90000000")
	all := allStagingClusters
	h.clusters = &all
	if out, err := h.deploy(); err != nil {
		t.Fatalf("the deploy after the rebuild failed: %v\n%s", err, out)
	}

	none := ""
	h.clusters = &none
	writeTimestamp(t, emulatorStarted, "120000000")
	out, err := h.deploy()
	if err != nil || rebuildStarts(calls) != 2 {
		t.Fatalf("a restart of the emulator in the same boot, after the rebuild: exit %v, %d rebuilds started, want 2:\n%s", err, rebuildStarts(calls), out)
	}
	if !strings.Contains(out, "started after the last rebuild ended") {
		t.Errorf("the log does not say why the rebuild was started:\n%s", out)
	}
}

// Without the emulator's start there is no telling whether the last rebuild already saw it: the
// run fails rather than guess either way.
func TestStagingDeployFailsWhenTheEmulatorsStartCannotBeRead(t *testing.T) {
	h, calls, emulatorStarted, _ := rebootHarness(t, "")
	writeTimestamp(t, emulatorStarted, "")
	h.commit(stagingPins + "# change\n")
	h.artifactsRun("completed", "success")

	out, err := h.deploy()
	if exitStatus(err) != 1 || rebuildStarts(calls) != 0 || !strings.Contains(out, "could not read ActiveEnterTimestampMonotonic of aws-emulator.service") {
		t.Fatalf("no emulator start: exit %d and %d rebuilds, want 1 and none, naming the property:\n%s", exitStatus(err), rebuildStarts(calls), out)
	}
}

// An emulator that does not answer is not taken for one without clusters: a rebuild tears
// staging down, so only a listing that worked can start one.
func TestStagingDeployFailsWithoutARebuildWhenTheEmulatorDoesNotAnswer(t *testing.T) {
	h, calls, _, _ := rebootHarness(t, "")
	h.clustersExit = "255"
	h.commit(stagingPins + "# change\n")
	h.artifactsRun("completed", "success")

	out, err := h.deploy()
	if exitStatus(err) != 1 || rebuildStarts(calls) != 0 {
		t.Fatalf("an emulator that does not answer: exit %d and %d rebuilds, want 1 and none:\n%s", exitStatus(err), rebuildStarts(calls), out)
	}
	if !strings.Contains(out, "could not list the emulator's EKS clusters") {
		t.Errorf("the failure does not name the listing:\n%s", out)
	}
}

// A running rebuild restarts the emulator, so while it runs the emulator is newer than the last
// rebuild's exit and the comparison would start a second rebuild. Only the shared lock keeps a
// deploy from running then; a run that finds the rebuild running anyway fails before comparing.
func TestStagingDeployFailsWhileTheRebuildRuns(t *testing.T) {
	for _, state := range []string{"activating", "active", "deactivating", "reloading"} {
		t.Run(state, func(t *testing.T) {
			h, calls, _, _ := rebootHarness(t, "")
			writeTimestamp(t, rebuildStateFile(calls), state)
			h.commit(stagingPins + "# change\n")
			h.artifactsRun("completed", "success")

			out, err := h.deploy()
			if exitStatus(err) != 1 || rebuildStarts(calls) != 0 {
				t.Fatalf("a deploy during a rebuild that is %s: exit %d and %d rebuilds started, want 1 and none:\n%s", state, exitStatus(err), rebuildStarts(calls), out)
			}
			if strings.Contains(readOrEmpty(calls), "ActiveEnterTimestampMonotonic") {
				t.Errorf("the run read the emulator's start while the rebuild was %s", state)
			}
			if !strings.Contains(out, "loop-runtime-staging-rebuild.service is "+state) || !strings.Contains(out, "loop-runtime-staging-platform.lock") {
				t.Errorf("the failure does not name the running rebuild and the lock:\n%s", out)
			}
		})
	}
}

// The rebuild's state is read, not assumed: a systemctl that cannot answer fails the run.
func TestStagingDeployFailsWhenTheRebuildsStateCannotBeRead(t *testing.T) {
	h, calls, _, _ := rebootHarness(t, "")
	writeTimestamp(t, rebuildStateFile(calls), "")
	h.commit(stagingPins + "# change\n")
	h.artifactsRun("completed", "success")

	out, err := h.deploy()
	if exitStatus(err) != 1 || rebuildStarts(calls) != 0 || !strings.Contains(out, "could not read the ActiveState of loop-runtime-staging-rebuild.service") {
		t.Fatalf("no rebuild state: exit %d and %d rebuilds, want 1 and none, naming the property:\n%s", exitStatus(err), rebuildStarts(calls), out)
	}
}
