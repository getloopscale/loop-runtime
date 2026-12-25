// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

//go:build linux

package watchdog

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// waitBound fails a test whose child neither exits nor gets killed, instead of
// blocking it until the package timeout. A passing run never waits for it.
const waitBound = 30 * time.Second

func newToken(t *testing.T) string {
	t.Helper()
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	return hex.EncodeToString(b)
}

// startCat starts a cat that blocks on its stdin until the test closes it.
func startCat(t *testing.T, extraFiles []*os.File, extraEnv ...string) (*exec.Cmd, io.WriteCloser) {
	t.Helper()
	cmd := exec.Command("cat")
	cmd.Env = append(os.Environ(), extraEnv...)
	cmd.ExtraFiles = extraFiles
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
	return cmd, stdin
}

func waitBounded(t *testing.T, cmd *exec.Cmd) error {
	t.Helper()
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case err := <-done:
		return err
	case <-time.After(waitBound):
		t.Fatalf("process %d still running after %s", cmd.Process.Pid, waitBound)
		return nil
	}
}

func requireKilled(t *testing.T, name string, cmd *exec.Cmd) {
	t.Helper()
	err := waitBounded(t, cmd)
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) {
		t.Fatalf("%s: want killed, wait returned %v", name, err)
	}
	if ws := exitErr.Sys().(syscall.WaitStatus); !ws.Signaled() || ws.Signal() != syscall.SIGKILL {
		t.Fatalf("%s: want SIGKILL, got %v", name, exitErr)
	}
}

func requireAlive(t *testing.T, name string, cmd *exec.Cmd, stdin io.WriteCloser) {
	t.Helper()
	if err := stdin.Close(); err != nil {
		t.Fatal(err)
	}
	if err := waitBounded(t, cmd); err != nil {
		t.Fatalf("%s: want a clean exit, got %v", name, err)
	}
}

func TestKillRunKillsOnlyTheProcessesThatCarryTheRunMarker(t *testing.T) {
	token := newToken(t)
	marked, _ := startCat(t, nil, MarkerVar+"="+token)
	otherRun, otherStdin := startCat(t, nil, MarkerVar+"="+token+"0")
	unmarked, unmarkedStdin := startCat(t, nil)

	if err := KillRun(token); err != nil {
		t.Fatalf("KillRun: %v", err)
	}

	requireKilled(t, "marked", marked)
	requireAlive(t, "other run", otherRun, otherStdin)
	requireAlive(t, "unmarked", unmarked, unmarkedStdin)
}

// A process the test binary forked holds the run descriptor from its first
// instant, while its environment is still the test binary's (before exec) or
// empty (inside exec). It belongs to the run all the same.
func TestKillRunKillsAProcessThatOnlyInheritedTheRunDescriptor(t *testing.T) {
	token := newToken(t)
	// Close-on-exec here so that only the child given each one in ExtraFiles
	// holds it.
	fd, err := unix.MemfdCreate(DescriptorName(token), unix.MFD_CLOEXEC)
	if err != nil {
		t.Fatal(err)
	}
	descriptor := os.NewFile(uintptr(fd), "run-descriptor")
	defer descriptor.Close()
	otherFD, err := unix.MemfdCreate(DescriptorName(token+"0"), unix.MFD_CLOEXEC)
	if err != nil {
		t.Fatal(err)
	}
	otherDescriptor := os.NewFile(uintptr(otherFD), "other-run-descriptor")
	defer otherDescriptor.Close()

	holder, _ := startCat(t, []*os.File{descriptor})
	otherRun, otherStdin := startCat(t, []*os.File{otherDescriptor})

	if err := KillRun(token); err != nil {
		t.Fatalf("KillRun: %v", err)
	}

	requireKilled(t, "descriptor holder", holder)
	requireAlive(t, "other run", otherRun, otherStdin)
}

// TestNoop is what the hijack test below runs in a child.
func TestNoop(t *testing.T) {}

// A token variable inherited by accident must not turn a test binary into a
// watchdog: that takes the mode argument too.
func TestTokenWithoutTheModeArgumentLeavesTheBinaryAlone(t *testing.T) {
	cmd := exec.Command(os.Args[0], "-test.run=^TestNoop$", "-test.v")
	cmd.Env = append(os.Environ(), TokenVar+"="+newToken(t))
	out, err := cmd.CombinedOutput()
	if err != nil || !strings.Contains(string(out), "--- PASS: TestNoop") {
		t.Fatalf("want TestNoop to run and pass, err %v, output:\n%s", err, out)
	}
}
