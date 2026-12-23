// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

//go:build linux

package envtestguard

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"sync"
	"syscall"

	"golang.org/x/sys/unix"

	"github.com/getloopscale/loop-runtime/operators/internal/envtestguard/watchdog"
)

var (
	armOnce sync.Once
	armErr  error

	// pipeWriter is the write end of the watchdog's pipe. It is never closed
	// and stays reachable for the life of the process: the os.File finalizer
	// would otherwise close it once unreferenced and the watchdog would tear
	// down a run that is still going. O_CLOEXEC (os.Pipe sets it) keeps it out
	// of every process this binary starts, kube-apiserver and etcd included,
	// so the test binary is the only holder.
	pipeWriter *os.File

	// runDescriptor is the run's memfd, held without close-on-exec so every
	// process this binary starts inherits it. A raw descriptor has no
	// finalizer; it stays open for the life of the process.
	runDescriptor int
)

func arm() error {
	armOnce.Do(func() { armErr = launch() })
	return armErr
}

func launch() error {
	tokenBytes := make([]byte, 16)
	if _, err := rand.Read(tokenBytes); err != nil {
		return fmt.Errorf("envtestguard: run token: %w", err)
	}
	token := hex.EncodeToString(tokenBytes)

	cmd, writer, err := startWatchdog(token)
	if err != nil {
		return err
	}
	pipeWriter = writer

	// Both marks go on after the watchdog started, so it carries neither,
	// and before any envtest process starts, so each one carries both.
	fd, err := unix.MemfdCreate(watchdog.DescriptorName(token), 0)
	if err != nil {
		return fmt.Errorf("envtestguard: run descriptor: %w", err)
	}
	runDescriptor = fd
	if err := os.Setenv(watchdog.MarkerVar, token); err != nil {
		return fmt.Errorf("envtestguard: set run marker: %w", err)
	}

	go func() {
		waitErr := cmd.Wait()
		// Nothing would clean up after this binary any more. Kill the run
		// from here, while the binary is still alive to do it, then fail
		// loudly. Holding ForkLock first stops every other goroutine from
		// starting a process after the scan: os/exec forks only while it
		// holds ForkLock for writing, a contract of package syscall. The
		// lock is never released; the panic ends the process.
		syscall.ForkLock.RLock()
		killErr := watchdog.KillRun(token)
		panic(fmt.Sprintf("envtestguard: watchdog exited while the test binary is running (%v); killed the run's processes (errors: %v)", waitErr, killErr))
	}()
	return nil
}

// startWatchdog starts the watchdog and waits until it reports that it can
// guard the run. It returns the write end of the pipe the watchdog waits on.
func startWatchdog(token string) (*exec.Cmd, *os.File, error) {
	pipeR, pipeW, err := os.Pipe()
	if err != nil {
		return nil, nil, fmt.Errorf("envtestguard: watchdog pipe: %w", err)
	}
	statusR, statusW, err := os.Pipe()
	if err != nil {
		_ = pipeR.Close()
		_ = pipeW.Close()
		return nil, nil, fmt.Errorf("envtestguard: watchdog status pipe: %w", err)
	}
	// The watchdog is this same test binary; the watchdog package's init
	// takes over on ModeArg. /proc/self/exe still resolves when go test has
	// already removed the binary's path.
	cmd := exec.Command("/proc/self/exe", watchdog.ModeArg)
	cmd.Env = append(os.Environ(), watchdog.TokenVar+"="+token)
	cmd.ExtraFiles = []*os.File{pipeR, statusW} // watchdog.PipeFD, watchdog.StatusFD
	// Its own process group keeps it out of reach of a signal sent to the
	// test binary's group, as GNU timeout and Ctrl+C do, so it is still there
	// to clean up after them.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	startErr := cmd.Start()
	closeErr := errors.Join(pipeR.Close(), statusW.Close())
	if startErr != nil {
		_ = statusR.Close()
		_ = pipeW.Close()
		return nil, nil, fmt.Errorf("envtestguard: start watchdog: %w", startErr)
	}
	// The watchdog closes its end once it has reported, or exits; either
	// way the read ends.
	status, readErr := io.ReadAll(statusR)
	_ = statusR.Close()
	report := strings.TrimSpace(string(status))
	err = errors.Join(closeErr, readErr)
	if err == nil && report != watchdog.ReadyLine {
		if report == "" {
			report = "exited before reporting"
		}
		err = errors.New(report)
	}
	if err != nil {
		_ = pipeW.Close() // a live watchdog reads EOF and exits
		waitErr := cmd.Wait()
		return nil, nil, fmt.Errorf("envtestguard: watchdog not ready (exit %v): %w", waitErr, err)
	}
	return cmd, pipeW, nil
}
