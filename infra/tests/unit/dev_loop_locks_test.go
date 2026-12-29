// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors
//
// infra/staging/dev-loop.sh holds the staging platform lock shared and a lock per helm release
// exclusively. These tests run the script with real flock(1) locks in a scratch directory and
// stand-ins for curl, helm and kubectl: a round that holds its locks prints "locks held" and
// then sits in the kubectl stand-in, which sleeps, until the test ends it.

package unit

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

const devLoopSHA = "0123456789abcdef0123456789abcdef01234567"

type devLoopHost struct {
	t        *testing.T
	lockDir  string
	stubPath string
}

func newDevLoopHost(t *testing.T) *devLoopHost {
	t.Helper()
	if _, err := exec.LookPath("flock"); err != nil {
		t.Fatalf("flock(1) is needed to test the dev-loop locks: %v", err)
	}
	h := &devLoopHost{t: t, lockDir: t.TempDir(), stubPath: t.TempDir()}
	stubs := map[string]string{
		// The registry answers every token and manifest request.
		"curl": "#!/bin/sh\necho '{\"token\":\"t\"}'\n",
		// What runs after the locks first calls kubectl: holding there keeps the locks.
		"kubectl": "#!/bin/sh\nexec sleep 60\n",
		"helm":    "#!/bin/sh\nexit 1\n",
	}
	for name, body := range stubs {
		if err := os.WriteFile(filepath.Join(h.stubPath, name), []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	return h
}

// round starts dev-loop.sh for one component, giving up on its locks after lockWait seconds.
func (h *devLoopHost) round(component string, lockWait int) (*exec.Cmd, *bytes.Buffer) {
	h.t.Helper()
	cmd := exec.Command("bash", filepath.Join(repoRoot(), "infra", "staging", "dev-loop.sh"), devLoopSHA, "cli", component)
	// The rebuild's window twelve hours away, so the test passes at any time of day.
	window := time.Now().UTC().Add(12 * time.Hour).Format("15:04")
	cmd.Env = append(os.Environ(),
		"PATH="+h.stubPath+":"+os.Getenv("PATH"),
		"DEV_LOOP_LOCK_DIR="+h.lockDir,
		"DEV_LOOP_LOCK_WAIT_SECONDS="+fmt.Sprint(lockWait),
		"DEV_LOOP_REBUILD_WINDOW_UTC="+window,
		"DEV_LOOP_KENV=/nonexistent",
		"DEV_LOOP_JOURNEY_SECONDS=60",
	)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	if err := cmd.Start(); err != nil {
		h.t.Fatal(err)
	}
	h.t.Cleanup(func() { _ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL); _ = cmd.Wait() })
	return cmd, &out
}

// flock holds the platform lock with flock(1) in the given mode ("-s" or "-x") until the test
// ends; a holder that must wait first waits in the kernel, as deploy.sh and validate do.
func (h *devLoopHost) flock(mode string) {
	h.t.Helper()
	cmd := exec.Command("flock", mode, filepath.Join(h.lockDir, "loop-runtime-staging-platform.lock"), "sleep", "60")
	if err := cmd.Start(); err != nil {
		h.t.Fatal(err)
	}
	h.t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
}

func waitFor(t *testing.T, out *bytes.Buffer, text string, within time.Duration) bool {
	t.Helper()
	deadline := time.Now().Add(within)
	for time.Now().Before(deadline) {
		if strings.Contains(out.String(), text) {
			return true
		}
		time.Sleep(50 * time.Millisecond)
	}
	return false
}

// exitCode waits for a round that gave up and returns its exit status.
func exitCode(t *testing.T, cmd *exec.Cmd, within time.Duration) int {
	t.Helper()
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case err := <-done:
		if exit, ok := err.(*exec.ExitError); ok {
			return exit.ExitCode()
		}
		if err != nil {
			t.Fatal(err)
		}
		return 0
	case <-time.After(within):
		t.Fatalf("the round did not give up within %s", within)
		return -1
	}
}

// A second round on the release a round holds waits, and gives up when its wait ends.
func TestTwoDevRoundsOnOneReleaseRunOneAtATime(t *testing.T) {
	h := newDevLoopHost(t)
	_, first := h.round("api", 30)
	if !waitFor(t, first, "locks held", 10*time.Second) {
		t.Fatalf("the first round never held its locks:\n%s", first)
	}
	second, out := h.round("api", 2)
	if code := exitCode(t, second, 15*time.Second); code != 75 || strings.Contains(out.String(), "locks held") {
		t.Errorf("a second round on loop-runtime-api, while the first held it, exited %d:\n%s", code, out)
	}
}

// Rounds on different releases hold the platform lock together.
func TestDevRoundsOnDifferentReleasesRunTogether(t *testing.T) {
	h := newDevLoopHost(t)
	_, first := h.round("api", 30)
	if !waitFor(t, first, "locks held", 10*time.Second) {
		t.Fatalf("the first round never held its locks:\n%s", first)
	}
	_, second := h.round("tenant-operator", 30)
	if !waitFor(t, second, "locks held", 10*time.Second) {
		t.Errorf("a round on loop-runtime-tenant-operator waited for the round on loop-runtime-api:\n%s", second)
	}
}

// With a deploy, a validate or a rebuild waiting for the platform lock, a new round does not
// take it shared, although a shared holder runs, so the waiter is next.
func TestADevRoundLetsAWaitingExclusiveHolderGoFirst(t *testing.T) {
	h := newDevLoopHost(t)
	h.flock("-s")
	h.flock("-x")
	time.Sleep(500 * time.Millisecond) // the exclusive request reaches the kernel's wait list
	round, out := h.round("api", 2)
	if code := exitCode(t, round, 15*time.Second); code != 75 || strings.Contains(out.String(), "locks held") {
		t.Errorf("a round took the platform lock in front of a waiting exclusive holder (exit %d):\n%s", code, out)
	}
}
