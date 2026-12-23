// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

//go:build linux

package watchdog

import (
	"bytes"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"

	"golang.org/x/sys/unix"
)

func init() {
	if len(os.Args) < 2 || os.Args[1] != ModeArg {
		return
	}
	os.Exit(run(os.Getenv(TokenVar)))
}

// run checks that it can guard the run, reports ready, blocks until the test
// binary is gone and then kills the run. The kernel closes the pipe's write
// end when the test binary exits for any reason, including a SIGKILL and the
// panic of go test -timeout, so the read returns exactly then.
//
// stdout and stderr are /dev/null: holding the test binary's output pipes
// would keep go test, or Ginkgo's output interceptor, waiting on this
// process. A failure after the test binary is gone goes to a file in the
// temporary directory, the only place left to report it.
func run(token string) int {
	status := os.NewFile(StatusFD, "envtestguard-status")
	if err := ready(token); err != nil {
		_, _ = fmt.Fprintf(status, "envtestguard watchdog cannot guard this run: %v\n", err)
		return 2
	}
	if _, err := fmt.Fprintln(status, ReadyLine); err != nil {
		return 2
	}
	_ = status.Close()

	_, readErr := io.Copy(io.Discard, os.NewFile(PipeFD, "envtestguard-pipe"))
	// A read error means the pipe broke rather than closed: the test binary
	// is unreachable all the same, so the run is torn down either way.
	killErr := KillRun(token)
	if err := errors.Join(readErr, killErr); err != nil {
		logPath := filepath.Join(os.TempDir(), "envtestguard-watchdog-"+token+".log")
		_ = os.WriteFile(logPath, []byte(err.Error()+"\n"), 0o600)
		return 1
	}
	return 0
}

// ready fails unless the token is sound, both descriptors are pipes and this
// kernel lets the watchdog do to the test binary (its parent) what it will do
// to the run's processes: open a pidfd, read the environment, read the
// descriptor table.
func ready(token string) error {
	if raw, err := hex.DecodeString(token); err != nil || len(raw) != 16 {
		return fmt.Errorf("%s must be 32 hex digits", TokenVar)
	}
	for _, fd := range []int{PipeFD, StatusFD} {
		var st unix.Stat_t
		if err := unix.Fstat(fd, &st); err != nil {
			return fmt.Errorf("descriptor %d: %w", fd, err)
		}
		if st.Mode&unix.S_IFMT != unix.S_IFIFO {
			return fmt.Errorf("descriptor %d is not a pipe", fd)
		}
	}
	parent := os.Getppid()
	pidfd, err := unix.PidfdOpen(parent, 0)
	if err != nil {
		return fmt.Errorf("pidfd_open (Linux 5.3 or later): %w", err)
	}
	defer unix.Close(pidfd)
	if _, err := os.ReadFile(procPath(parent, "environ")); err != nil {
		return fmt.Errorf("read the test binary's environment: %w", err)
	}
	if _, err := readDescriptors(parent); err != nil {
		return fmt.Errorf("read the test binary's descriptors: %w", err)
	}
	return nil
}

// KillRun sends SIGKILL to every process, other than the caller, that belongs
// to the run: its initial environment holds MarkerVar=token, or it holds the
// run's memfd (DescriptorName). The second rule covers a process caught
// between fork and the end of exec, whose environment does not show the
// marker yet; the first covers a process that closed inherited descriptors.
//
// A process is identified by a pidfd opened before it is inspected, and
// signalled through that pidfd: if it exits and its PID is reused meanwhile,
// the signal fails with ESRCH instead of reaching the newcomer.
func KillRun(token string) error {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return fmt.Errorf("list processes: %w", err)
	}
	m := member{
		env:  []byte(MarkerVar + "=" + token),
		link: "/memfd:" + DescriptorName(token) + " (deleted)",
	}
	self := os.Getpid()
	var errs []error
	for _, e := range entries {
		pid, err := strconv.Atoi(e.Name())
		if err != nil || pid == self {
			continue
		}
		if err := m.killIfMember(pid); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

type member struct {
	env  []byte
	link string
}

func (m member) killIfMember(pid int) error {
	pidfd, err := unix.PidfdOpen(pid, 0)
	if err != nil {
		if errors.Is(err, unix.ESRCH) {
			return nil
		}
		return fmt.Errorf("pidfd_open %d: %w", pid, err)
	}
	defer unix.Close(pidfd)
	isMember, err := m.matches(pid)
	if err != nil {
		return err
	}
	if !isMember {
		return nil
	}
	if err := unix.PidfdSendSignal(pidfd, unix.SIGKILL, nil, 0); err != nil && !errors.Is(err, unix.ESRCH) {
		return fmt.Errorf("kill %d: %w", pid, err)
	}
	return nil
}

func (m member) matches(pid int) (bool, error) {
	environ, err := os.ReadFile(procPath(pid, "environ"))
	switch {
	case err == nil:
		if hasEntry(environ, m.env) {
			return true, nil
		}
	case outsideRun(err):
		return false, nil
	default:
		return false, fmt.Errorf("read environment of %d: %w", pid, err)
	}
	links, err := readDescriptors(pid)
	switch {
	case err == nil:
	case outsideRun(err):
		return false, nil
	default:
		return false, fmt.Errorf("read descriptors of %d: %w", pid, err)
	}
	for _, link := range links {
		if link == m.link {
			return true, nil
		}
	}
	return false, nil
}

// outsideRun reports the errors that mean the process is not one this run
// can own: it is gone, or it belongs to another user (a run's processes are
// the test binary's user and stay readable to it).
func outsideRun(err error) bool {
	return errors.Is(err, fs.ErrNotExist) || errors.Is(err, unix.ESRCH) ||
		errors.Is(err, fs.ErrPermission)
}

// readDescriptors returns the targets of the process's open descriptors. A
// descriptor closed while it is read is skipped.
func readDescriptors(pid int) ([]string, error) {
	dir := procPath(pid, "fd")
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	links := make([]string, 0, len(entries))
	for _, e := range entries {
		link, err := os.Readlink(filepath.Join(dir, e.Name()))
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				continue
			}
			return nil, err
		}
		links = append(links, link)
	}
	return links, nil
}

func procPath(pid int, name string) string {
	return "/proc/" + strconv.Itoa(pid) + "/" + name
}

// hasEntry reports whether the NUL-separated environment holds want exactly.
func hasEntry(environ, want []byte) bool {
	for _, entry := range bytes.Split(environ, []byte{0}) {
		if bytes.Equal(entry, want) {
			return true
		}
	}
	return false
}
