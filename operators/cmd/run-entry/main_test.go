// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package main

import (
	"bytes"
	"context"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/getloopscale/loop-runtime/operators/internal/rungate"
)

const testRunID = "5f0c9e3a-7a7e-4d4b-9a51-0c4f7c1f0d11"

// fakeGate is the run gate: it answers each admission with the next of answers, and
// records the token and path it was asked with.
type fakeGate struct {
	answers []func(http.ResponseWriter)
	asked   atomic.Int32
	token   atomic.Value
	path    atomic.Value
}

func (g *fakeGate) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	n := int(g.asked.Add(1)) - 1
	g.token.Store(r.Header.Get("Authorization"))
	g.path.Store(r.Method + " " + r.URL.Path)
	g.answers[min(n, len(g.answers)-1)](w)
}

func admitted(ok bool) func(http.ResponseWriter) {
	return func(w http.ResponseWriter) {
		if ok {
			_, _ = w.Write([]byte(`{"admitted":true}`))
		} else {
			_, _ = w.Write([]byte(`{"admitted":false}`))
		}
	}
}

func unavailable(w http.ResponseWriter) {
	http.Error(w, "the API is unavailable", http.StatusServiceUnavailable)
}

// pod starts the gate and writes the pod's token and CA as the renderer mounts them.
func pod(t *testing.T, g *fakeGate) map[string]string {
	t.Helper()
	srv := httptest.NewTLSServer(g)
	t.Cleanup(srv.Close)
	dir := t.TempDir()
	ca := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw})
	if err := os.WriteFile(filepath.Join(dir, "ca.crt"), ca, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "token"), []byte("pod-token\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return map[string]string{
		envRunID: testRunID, envGateURL: srv.URL, envGateToken: filepath.Join(dir, "token"), envGateCA: filepath.Join(dir, "ca.crt"),
		"MARKER": filepath.Join(dir, "ran"),
	}
}

func runEntry(t *testing.T, env map[string]string, args ...string) (int, string) {
	t.Helper()
	var stderr bytes.Buffer
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	code := run(ctx, args, func(k string) string { return env[k] }, &stderr)
	return code, stderr.String()
}

// Admit then Start: the program runs once the gate admitted the pod, and the wrapper exits
// with its code.
func TestTheProgramStartsOnlyOnceThePodIsAdmitted(t *testing.T) {
	g := &fakeGate{answers: []func(http.ResponseWriter){admitted(true)}}
	env := pod(t, g)
	code, stderr := runEntry(t, env, "exec", "--", "sh", "-c", `touch "$0"; exit 3`, env["MARKER"])
	if code != 3 {
		t.Fatalf("exit %d (%s), want the program's 3", code, stderr)
	}
	if _, err := os.Stat(env["MARKER"]); err != nil {
		t.Fatal("the admitted program did not run")
	}
	if g.token.Load() != "Bearer pod-token" || g.path.Load() != "POST "+rungate.AdmitPath(testRunID) {
		t.Fatalf("asked %v with %v, want the run's admission with the pod's token", g.path.Load(), g.token.Load())
	}
}

// A pod the gate does not admit never runs the program.
func TestAPodNotAdmittedNeverRunsTheProgram(t *testing.T) {
	g := &fakeGate{answers: []func(http.ResponseWriter){admitted(false)}}
	env := pod(t, g)
	code, stderr := runEntry(t, env, "exec", "--", "sh", "-c", `touch "$0"`, env["MARKER"])
	if code != rungate.ExitNotAdmitted || !strings.Contains(stderr, "did not admit") {
		t.Fatalf("exit %d (%s), want %d", code, stderr, rungate.ExitNotAdmitted)
	}
	if _, err := os.Stat(env["MARKER"]); err == nil {
		t.Fatal("the program ran without an admission")
	}
}

// While the gate cannot decide, the wrapper asks again; it never starts on an answer that
// is not an admission.
func TestTheWrapperAsksAgainWhileTheGateCannotDecide(t *testing.T) {
	g := &fakeGate{answers: []func(http.ResponseWriter){unavailable, unavailable, admitted(true)}}
	env := pod(t, g)
	code, stderr := runEntry(t, env, "exec", "--", "true")
	if code != 0 || g.asked.Load() != 3 {
		t.Fatalf("exit %d after %d asks (%s), want 0 after 3", code, g.asked.Load(), stderr)
	}

	refused := &fakeGate{answers: []func(http.ResponseWriter){func(w http.ResponseWriter) { http.Error(w, "no token", http.StatusUnauthorized) }}}
	env = pod(t, refused)
	code, _ = runEntry(t, env, "exec", "--", "sh", "-c", `touch "$0"`, env["MARKER"])
	if _, err := os.Stat(env["MARKER"]); code == 0 || err == nil {
		t.Fatalf("exit %d: the program ran after the gate refused the request", code)
	}
	if n := refused.asked.Load(); n != 1 {
		t.Fatalf("asked the gate %d times after it refused the request, want once", n)
	}
}

func TestAWrapperStartedWrongRunsNothing(t *testing.T) {
	g := &fakeGate{answers: []func(http.ResponseWriter){admitted(true)}}
	env := pod(t, g)
	delete(env, envGateCA)
	if code, _ := runEntry(t, env, "exec", "--", "true"); code != exitUsage || g.asked.Load() != 0 {
		t.Fatalf("exit %d after %d asks, want %d before any", code, g.asked.Load(), exitUsage)
	}
	if code, _ := runEntry(t, env, "true"); code != exitUsage {
		t.Fatalf("exit %d without exec --, want %d", code, exitUsage)
	}
}

func TestInstallCopiesTheWrapperExecutable(t *testing.T) {
	path := filepath.Join(t.TempDir(), "run-entry")
	if code, stderr := runEntry(t, nil, "install", path); code != 0 {
		t.Fatalf("install: %d %s", code, stderr)
	}
	info, err := os.Stat(path)
	if err != nil || info.Mode().Perm() != 0o555 || info.Size() == 0 {
		t.Fatalf("installed %v %v", info, err)
	}
}

// The wrapper forwards SIGTERM to the program (the kubelet's stop) and exits with the code
// of the signal that ended it. It runs as a process of its own, as in the pod.
func TestTheWrapperForwardsTheStopToTheProgram(t *testing.T) {
	if os.Getenv("RUN_ENTRY_AS_MAIN") == "1" {
		args := os.Args
		for i, a := range args {
			if a == "--" {
				args = args[i+1:]
				break
			}
		}
		os.Exit(run(context.Background(), args, os.Getenv, os.Stderr))
	}
	g := &fakeGate{answers: []func(http.ResponseWriter){admitted(true)}}
	env := pod(t, g)
	ready := filepath.Join(t.TempDir(), "ready")
	cmd := exec.Command(os.Args[0], "-test.run=^TestTheWrapperForwardsTheStopToTheProgram$", "--",
		"exec", "--", "sh", "-c", `trap 'exit 42' TERM; touch "$0"; while :; do sleep 0.05; done`, ready)
	cmd.Env = append(os.Environ(), "RUN_ENTRY_AS_MAIN=1")
	for k, v := range env {
		cmd.Env = append(cmd.Env, k+"="+v)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(20 * time.Second)
	for {
		if _, err := os.Stat(ready); err == nil {
			break
		}
		if time.Now().After(deadline) {
			_ = cmd.Process.Kill()
			t.Fatal("the program never started")
		}
		time.Sleep(20 * time.Millisecond)
	}
	if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	waited := make(chan error, 1)
	go func() { waited <- cmd.Wait() }()
	var err error
	select {
	case err = <-waited:
	case <-time.After(10 * time.Second):
		_ = cmd.Process.Kill()
		t.Fatal("the program did not stop: the wrapper did not forward SIGTERM")
	}
	var exit *exec.ExitError
	if !errorsAs(err, &exit) || exit.ExitCode() != 42 {
		t.Fatalf("the wrapper ended with %v, want the program's 42 from its TERM trap", err)
	}
}

func errorsAs(err error, target **exec.ExitError) bool {
	e, ok := err.(*exec.ExitError) //nolint:errorlint // cmd.Wait returns it unwrapped
	if ok {
		*target = e
	}
	return ok
}
