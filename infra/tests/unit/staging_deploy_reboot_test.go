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

// rebootHarness is a deploy harness whose emulator lists only the clusters given, whose boot id
// is bootID, and whose systemctl records each call.
func rebootHarness(t *testing.T, clusters string) (h *deployHarness, systemctlCalls, bootID string) {
	t.Helper()
	h = newDeployHarness(t)
	h.clusters = &clusters
	systemctlCalls = filepath.Join(t.TempDir(), "systemctl-calls")
	systemctl := filepath.Join(t.TempDir(), "fake-systemctl")
	if err := os.WriteFile(systemctl, []byte(fmt.Sprintf("#!/usr/bin/env bash\necho \"$*\" >> %q\n", systemctlCalls)), 0o755); err != nil {
		t.Fatal(err)
	}
	bootID = filepath.Join(t.TempDir(), "boot_id")
	if err := os.WriteFile(bootID, []byte("boot-1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	h.extraEnv = append(h.extraEnv, "DEPLOY_SYSTEMCTL="+systemctl, "DEPLOY_BOOT_ID_FILE="+bootID)
	return h, systemctlCalls, bootID
}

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
	h, calls, _ := rebootHarness(t, "")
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
	if !strings.Contains(out, "loop-runtime-staging-core") || !strings.Contains(out, "host reboot") {
		t.Errorf("the log does not name the missing clusters and the reboot:\n%s", out)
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
	h, calls, _ := rebootHarness(t, "loop-runtime-staging-core\nloop-runtime-staging-build\nloop-runtime-staging-cell-0\nloop-runtime-staging-cell-1\nloop-runtime-staging-secrets\n")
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
	h, calls, _ := rebootHarness(t, "loop-runtime-staging-core\nloop-runtime-staging-build\nloop-runtime-staging-cell-0\nloop-runtime-staging-secrets\n")
	h.commit(stagingPins + "# change\n")
	h.artifactsRun("completed", "success")

	out, _ := h.deploy()
	if rebuildStarts(calls) != 1 || !strings.Contains(out, "loop-runtime-staging-cell-1") {
		t.Fatalf("cell-1 gone: %d rebuilds started, want 1 naming it:\n%s", rebuildStarts(calls), out)
	}
}

// A rebuild that did not bring the clusters back is not started again every five minutes: the
// next run of the same boot fails, and a later boot may start one again.
func TestStagingDeployStartsOneRebuildABoot(t *testing.T) {
	h, calls, bootID := rebootHarness(t, "")
	h.commit(stagingPins + "# change\n")
	h.artifactsRun("completed", "success")
	h.deploy()

	out, err := h.deploy()
	if exitStatus(err) != 1 {
		t.Fatalf("the second run of a boot whose rebuild did not bring the clusters back exited %d, want 1:\n%s", exitStatus(err), out)
	}
	if n := rebuildStarts(calls); n != 1 {
		t.Fatalf("the same boot started %d rebuilds, want 1", n)
	}
	if !strings.Contains(out, "still gone after the rebuild this boot started") {
		t.Errorf("the failure does not say the rebuild did not bring the clusters back:\n%s", out)
	}
	if err := os.WriteFile(bootID, []byte("boot-2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if out, err := h.deploy(); err != nil || rebuildStarts(calls) != 2 {
		t.Fatalf("a new boot with the clusters gone: exit %v, %d rebuilds started, want 2:\n%s", err, rebuildStarts(calls), out)
	}
}

// An emulator that does not answer is not taken for one without clusters: a rebuild tears
// staging down, so only a listing that worked can start one.
func TestStagingDeployFailsWithoutARebuildWhenTheEmulatorDoesNotAnswer(t *testing.T) {
	h, calls, _ := rebootHarness(t, "")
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
