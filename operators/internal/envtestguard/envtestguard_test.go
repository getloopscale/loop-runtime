// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

//go:build linux

package envtestguard_test

import (
	"bufio"
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"
	"sigs.k8s.io/controller-runtime/pkg/envtest"

	"github.com/getloopscale/loop-runtime/operators/internal/envtestguard"
	"github.com/getloopscale/loop-runtime/operators/internal/envtestguard/watchdog"
)

// The test binary re-executes itself as the harness under test. These
// variables select that mode and mark every process the harness run starts,
// so the oracle can find them without trusting the guard's own bookkeeping.
const (
	harnessModeVar   = "ENVTESTGUARD_TEST_HARNESS"
	harnessMarkerVar = "ENVTESTGUARD_TEST_RUN"
)

// Bounds on how long a step may take before the test fails. They never delay
// a passing run: each wait returns as soon as its condition holds.
const (
	readyBound = 3 * time.Minute
	exitBound  = 30 * time.Second
)

func TestMain(m *testing.M) {
	if os.Getenv(harnessModeVar) != "" {
		os.Exit(runHarness(m))
	}
	os.Exit(m.Run())
}

// runHarness starts an envtest control plane through the guard, reports
// "ready" on stdout, waits for one line on stdin and then runs
// TestHarnessBody, which decides how the process dies. It never calls Stop:
// whatever survives the process is what the guard failed to clean up.
func runHarness(m *testing.M) int {
	assets := os.Getenv("KUBEBUILDER_ASSETS")
	if assets == "" {
		fmt.Fprintln(os.Stderr, "KUBEBUILDER_ASSETS is not set: install the envtest binaries with setup-envtest (see the operator-admission job in .github/workflows/ci.yml)")
		return 1
	}
	env := &envtest.Environment{BinaryAssetsDirectory: assets}
	if _, err := envtestguard.Start(env); err != nil {
		fmt.Fprintf(os.Stderr, "start envtest: %v\n", err)
		return 1
	}
	fmt.Println("ready")
	if _, err := bufio.NewReader(os.Stdin).ReadString('\n'); err != nil {
		fmt.Fprintf(os.Stderr, "read go line: %v\n", err)
		return 1
	}
	return m.Run()
}

// TestHarnessBody runs only inside the harness process.
func TestHarnessBody(t *testing.T) {
	switch os.Getenv(harnessModeVar) {
	case "":
		t.Log("runs only as the harness subprocess of TestEnvtestProcessesDieWithTheTestBinary")
	case "exit":
		os.Exit(3)
	default:
		// Block until the test binary is killed or times out.
		_, _ = io.Copy(io.Discard, os.Stdin)
	}
}

// TestEnvtestProcessesDieWithTheTestBinary kills a test binary that started
// envtest through the guard, in each way a test binary dies without running
// its deferred cleanup, and asserts that no process of that run survives it.
func TestEnvtestProcessesDieWithTheTestBinary(t *testing.T) {
	cases := []struct {
		name    string
		mode    string
		timeout string
		kill    func(t *testing.T, harness *exec.Cmd, stdin io.Writer, run []pidfd)
		died    func(state *os.ProcessState, stderr string) bool
	}{
		{
			name:    "go test timeout",
			mode:    "block",
			timeout: "1s",
			kill:    func(t *testing.T, _ *exec.Cmd, stdin io.Writer, _ []pidfd) { writeLine(t, stdin) },
			died: func(state *os.ProcessState, stderr string) bool {
				return state.ExitCode() == 2 && strings.Contains(stderr, "panic: test timed out")
			},
		},
		{
			// GNU timeout signals the whole process group of its command.
			name:    "SIGTERM to the process group",
			mode:    "block",
			timeout: "0",
			kill: func(t *testing.T, harness *exec.Cmd, _ io.Writer, _ []pidfd) {
				signalGroup(t, harness, syscall.SIGTERM)
			},
			died: func(state *os.ProcessState, _ string) bool { return signaled(state, syscall.SIGTERM) },
		},
		{
			name:    "SIGKILL to the process group",
			mode:    "block",
			timeout: "0",
			kill: func(t *testing.T, harness *exec.Cmd, _ io.Writer, _ []pidfd) {
				signalGroup(t, harness, syscall.SIGKILL)
			},
			died: func(state *os.ProcessState, _ string) bool { return signaled(state, syscall.SIGKILL) },
		},
		{
			name:    "os.Exit inside a test",
			mode:    "exit",
			timeout: "0",
			kill:    func(t *testing.T, _ *exec.Cmd, stdin io.Writer, _ []pidfd) { writeLine(t, stdin) },
			died:    func(state *os.ProcessState, _ string) bool { return state.ExitCode() == 3 },
		},
		{
			// The OOM killer, say, picks the watchdog. The test binary must
			// not go on unguarded, nor leave the control plane behind.
			name:    "watchdog killed first",
			mode:    "block",
			timeout: "0",
			kill:    func(t *testing.T, _ *exec.Cmd, _ io.Writer, run []pidfd) { killWatchdog(t, run) },
			died: func(state *os.ProcessState, stderr string) bool {
				return state.ExitCode() == 2 && strings.Contains(stderr, "envtestguard: watchdog exited")
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			marker := randomHex(t)
			stderrPath := filepath.Join(t.TempDir(), "harness.stderr")
			stderrFile, err := os.Create(stderrPath)
			if err != nil {
				t.Fatal(err)
			}
			defer stderrFile.Close()

			harness := exec.Command(os.Args[0], "-test.run=^TestHarnessBody$", "-test.timeout="+tc.timeout)
			harness.Env = append(os.Environ(), harnessModeVar+"="+tc.mode, harnessMarkerVar+"="+marker)
			harness.Stderr = stderrFile
			harness.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
			stdin, err := harness.StdinPipe()
			if err != nil {
				t.Fatal(err)
			}
			// A pipe of our own rather than StdoutPipe, so Wait can run
			// while the reader is still draining it.
			stdout, stdoutW, err := os.Pipe()
			if err != nil {
				t.Fatal(err)
			}
			defer stdout.Close()
			harness.Stdout = stdoutW
			err = harness.Start()
			_ = stdoutW.Close()
			if err != nil {
				t.Fatal(err)
			}
			// Whatever happens below, nothing of this run outlives the test.
			defer killMarked(t, marker)
			waited := make(chan error, 1)
			go func() { waited <- harness.Wait() }()
			defer func() {
				_ = harness.Process.Kill()
				waited <- <-waited
			}()

			waitReady(t, stdout, stderrPath)

			pidfds := markedPidfds(t, marker)
			defer closePidfds(pidfds)
			before := processes(pidfds)
			requireControlPlane(t, before)
			t.Logf("processes of the run before it dies: %s", describeRSS(before))

			tc.kill(t, harness, stdin, pidfds)
			var waitErr error
			select {
			case waitErr = <-waited:
				waited <- waitErr // for the deferred cleanup
			case <-time.After(exitBound):
				t.Fatalf("harness still running %s after it was killed", exitBound)
			}
			stderrText := readFile(t, stderrPath)
			var exitErr *exec.ExitError
			if waitErr != nil && !errors.As(waitErr, &exitErr) {
				t.Fatalf("wait harness: %v", waitErr)
			}
			if !tc.died(harness.ProcessState, stderrText) {
				t.Fatalf("harness did not die the expected way: %v\nstderr:\n%s", harness.ProcessState, stderrText)
			}

			died := time.Now()
			if survivors := waitExited(t, pidfds, exitBound); len(survivors) > 0 {
				t.Fatalf("processes of the run alive %s after the test binary died: %s", exitBound, describe(survivors))
			}
			t.Logf("every process of the run exited within %s of the test binary", time.Since(died).Round(time.Millisecond))
			left := markedPidfds(t, marker)
			closePidfds(left)
			if len(left) > 0 {
				t.Fatalf("processes of the run started after the snapshot are alive: %s", describe(processes(left)))
			}
		})
	}
}

type process struct {
	pid   int
	comm  string
	argv1 string
}

type pidfd struct {
	process
	fd int
}

// markedPidfds returns a pidfd for each live process whose initial
// environment carries this run's marker. The pidfd is opened before the
// environment is read, so it names the process that was read even if the PID
// is reused afterwards. Processes of other users are unreadable and skipped.
func markedPidfds(t *testing.T, marker string) []pidfd {
	t.Helper()
	entries, err := os.ReadDir("/proc")
	if err != nil {
		t.Fatal(err)
	}
	want := []byte(harnessMarkerVar + "=" + marker)
	self := os.Getpid()
	var found []pidfd
	for _, e := range entries {
		pid, err := strconv.Atoi(e.Name())
		if err != nil || pid == self {
			continue
		}
		fd, err := unix.PidfdOpen(pid, 0)
		if err != nil {
			continue
		}
		environ, err := os.ReadFile(fmt.Sprintf("/proc/%d/environ", pid))
		if err != nil || !hasEntry(environ, want) {
			_ = unix.Close(fd)
			continue
		}
		found = append(found, pidfd{process: process{pid: pid, comm: comm(pid), argv1: argv1(pid)}, fd: fd})
	}
	return found
}

func hasEntry(environ, want []byte) bool {
	for _, entry := range bytes.Split(environ, []byte{0}) {
		if bytes.Equal(entry, want) {
			return true
		}
	}
	return false
}

func argv1(pid int) string {
	b, err := os.ReadFile(fmt.Sprintf("/proc/%d/cmdline", pid))
	if err != nil {
		return ""
	}
	if args := bytes.Split(b, []byte{0}); len(args) > 1 {
		return string(args[1])
	}
	return ""
}

func closePidfds(fds []pidfd) {
	for _, fd := range fds {
		_ = unix.Close(fd.fd)
	}
}

func processes(fds []pidfd) []process {
	procs := make([]process, 0, len(fds))
	for _, fd := range fds {
		procs = append(procs, fd.process)
	}
	return procs
}

func comm(pid int) string {
	b, err := os.ReadFile(fmt.Sprintf("/proc/%d/comm", pid))
	if err != nil {
		return "?"
	}
	return strings.TrimSpace(string(b))
}

// requireControlPlane fails unless the snapshot holds the API server and
// etcd, so the assertion that nothing survives cannot pass vacuously.
func requireControlPlane(t *testing.T, procs []process) {
	t.Helper()
	have := map[string]bool{}
	for _, p := range procs {
		have[p.comm] = true
	}
	if !have["kube-apiserver"] || !have["etcd"] {
		t.Fatalf("the harness run has no kube-apiserver and etcd to observe: %s", describe(procs))
	}
}

// waitExited blocks until every process exits or bound passes, and returns
// the ones still alive. A pidfd turns readable when its process exits.
func waitExited(t *testing.T, fds []pidfd, bound time.Duration) []process {
	t.Helper()
	deadline := time.Now().Add(bound)
	alive := append([]pidfd(nil), fds...)
	for len(alive) > 0 {
		remaining := time.Until(deadline)
		if remaining <= 0 {
			break
		}
		polls := make([]unix.PollFd, len(alive))
		for i, fd := range alive {
			polls[i] = unix.PollFd{Fd: int32(fd.fd), Events: unix.POLLIN}
		}
		if _, err := unix.Poll(polls, int(remaining.Milliseconds())+1); err != nil && !errors.Is(err, unix.EINTR) {
			t.Fatalf("poll pidfds: %v", err)
		}
		var next []pidfd
		for i, fd := range alive {
			if polls[i].Revents == 0 {
				next = append(next, fd)
			}
		}
		alive = next
	}
	var survivors []process
	for _, fd := range alive {
		survivors = append(survivors, fd.process)
	}
	return survivors
}

// killMarked removes what a failing run left behind, through pidfds, so a
// red run does not leak a control plane on the machine.
func killMarked(t *testing.T, marker string) {
	t.Helper()
	fds := markedPidfds(t, marker)
	defer closePidfds(fds)
	for _, fd := range fds {
		if err := unix.PidfdSendSignal(fd.fd, unix.SIGKILL, nil, 0); err != nil && !errors.Is(err, unix.ESRCH) {
			t.Errorf("kill leftover %d (%s): %v", fd.pid, fd.comm, err)
		}
	}
}

// killWatchdog sends SIGKILL to the run's watchdog, found by its mode argument.
func killWatchdog(t *testing.T, run []pidfd) {
	t.Helper()
	for _, fd := range run {
		if fd.argv1 == watchdog.ModeArg {
			if err := unix.PidfdSendSignal(fd.fd, unix.SIGKILL, nil, 0); err != nil {
				t.Fatalf("kill watchdog %d: %v", fd.pid, err)
			}
			return
		}
	}
	t.Fatalf("no watchdog among the run's processes: %s", describe(processes(run)))
}

func waitReady(t *testing.T, stdout io.Reader, stderrPath string) {
	t.Helper()
	line := make(chan string, 1)
	go func() {
		s, _ := bufio.NewReader(stdout).ReadString('\n')
		line <- s
		_, _ = io.Copy(io.Discard, stdout)
	}()
	select {
	case s := <-line:
		if strings.TrimSpace(s) != "ready" {
			t.Fatalf("harness did not report ready (got %q)\nstderr:\n%s", s, readFile(t, stderrPath))
		}
	case <-time.After(readyBound):
		t.Fatalf("harness not ready after %s\nstderr:\n%s", readyBound, readFile(t, stderrPath))
	}
}

func writeLine(t *testing.T, w io.Writer) {
	t.Helper()
	if _, err := io.WriteString(w, "go\n"); err != nil {
		t.Fatalf("write to harness: %v", err)
	}
}

func signalGroup(t *testing.T, harness *exec.Cmd, sig syscall.Signal) {
	t.Helper()
	if err := syscall.Kill(-harness.Process.Pid, sig); err != nil {
		t.Fatalf("signal harness group: %v", err)
	}
}

func signaled(state *os.ProcessState, sig syscall.Signal) bool {
	ws, ok := state.Sys().(syscall.WaitStatus)
	return ok && ws.Signaled() && ws.Signal() == sig
}

func describe(procs []process) string {
	parts := make([]string, 0, len(procs))
	for _, p := range procs {
		parts = append(parts, fmt.Sprintf("%s(pid %d)", p.comm, p.pid))
	}
	return "[" + strings.Join(parts, " ") + "]"
}

// describeRSS is describe with each process's resident memory, so the log
// shows what the watchdog costs next to the control plane.
func describeRSS(procs []process) string {
	parts := make([]string, 0, len(procs))
	for _, p := range procs {
		rss := "?"
		if status, err := os.ReadFile(fmt.Sprintf("/proc/%d/status", p.pid)); err == nil {
			for _, line := range strings.Split(string(status), "\n") {
				if v, ok := strings.CutPrefix(line, "VmRSS:"); ok {
					rss = strings.Join(strings.Fields(v), " ")
				}
			}
		}
		parts = append(parts, fmt.Sprintf("%s(pid %d, rss %s)", p.comm, p.pid, rss))
	}
	return "[" + strings.Join(parts, " ") + "]"
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func randomHex(t *testing.T) string {
	t.Helper()
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	return hex.EncodeToString(b)
}
