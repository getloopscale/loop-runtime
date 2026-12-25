// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package unit

import (
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

// The deploy, rebuild and restore drill logs hold the output of the whole
// bring-up of the platform. systemd starts the scripts with umask 022, and a
// log they open has to be private to its owner all the same.

// underUmask022 runs the rest of the test as systemd runs the scripts. The
// umask is the process's, so the test must not run in parallel.
func underUmask022(t *testing.T) {
	t.Helper()
	old := syscall.Umask(0o022)
	t.Cleanup(func() { syscall.Umask(old) })
}

// assertPrivateLogs fails unless every file matching pattern exists and has
// mode 600.
func assertPrivateLogs(t *testing.T, pattern string) {
	t.Helper()
	logs, err := filepath.Glob(pattern)
	if err != nil || len(logs) == 0 {
		t.Fatalf("no log matches %s (err %v)", pattern, err)
	}
	for _, log := range logs {
		info, err := os.Stat(log)
		if err != nil {
			t.Fatal(err)
		}
		if mode := info.Mode().Perm(); mode != 0o600 {
			t.Errorf("%s has mode %o, want 600", filepath.Base(log), mode)
		}
	}
}

func TestTheDeployLogIsPrivate(t *testing.T) {
	underUmask022(t)
	h := newDeployHarness(t)
	h.artifactsRun("completed", "success")

	if out, err := h.deploy(); err != nil {
		t.Fatalf("deploy.sh: %v\n%s", err, out)
	}

	assertPrivateLogs(t, filepath.Join(h.state, "logs", "*.log"))
}

func TestTheRebuildLogIsPrivate(t *testing.T) {
	underUmask022(t)
	issues, ntfy, state := &fakeIssues{}, &fakeNtfy{}, t.TempDir()

	if _, err := runRebuild(t, pagedEnv(t, issues, ntfy), state, "echo brought up"); err != nil {
		t.Fatal(err)
	}

	assertPrivateLogs(t, filepath.Join(state, "logs", "rebuild-*.log"))
}

func TestTheRestoreDrillLogIsPrivate(t *testing.T) {
	underUmask022(t)
	server := httptest.NewServer(&fakeStatuses{issues: &fakeIssues{}})
	t.Cleanup(server.Close)
	state := t.TempDir()
	cmd := exec.Command("bash", filepath.Join(repoRoot(), "infra/staging/restore-drill.sh"), strings.Repeat("a", 40))
	cmd.Env = append(alarmEnv(t, server),
		"DEPLOY_STATE_DIR="+state,
		"RESTORE_DRILL_CMD="+stub(t, "echo drilled"),
		"RESTORE_DRILL_ALARM_CMD=bash "+filepath.Join(repoRoot(), "infra/staging/alarm.sh"),
	)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("restore-drill.sh: %v\n%s", err, out)
	}

	assertPrivateLogs(t, filepath.Join(state, "logs", "restore-drill-*.log"))
}
