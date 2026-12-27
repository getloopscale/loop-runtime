// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

// run-entry is the start gate's wrapper in a workflow run's pod (formal/runs/WorkflowRun.tla,
// Admit then Start). An init container installs it into a shared volume:
//
//	run-entry install /loopscale/bin/run-entry
//
// and the run's container starts the program through it:
//
//	/loopscale/bin/run-entry exec -- <command...>
//
// exec asks the cell's run gate to admit the pod, authenticated by the pod's projected
// token, and starts the program only once the API admitted it. A pod not admitted exits 75
// without running anything. The program runs as a child: the wrapper forwards SIGTERM and
// SIGINT to it and exits with its exit code, or 128 plus the signal that ended it.
package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/getloopscale/loop-runtime/operators/internal/rungate"
)

// The environment the renderer sets in the run's container (operators/internal/workflowrun).
const (
	envRunID     = "LOOPSCALE_RUN_ID"
	envGateURL   = "LOOPSCALE_RUN_GATE_URL"
	envGateToken = "LOOPSCALE_RUN_GATE_TOKEN"
	envGateCA    = "LOOPSCALE_RUN_GATE_CA"
)

// exitUsage is the exit code of a wrapper started wrong: the pod's spec is not the
// renderer's, and the program never ran.
const exitUsage = 64

func main() {
	os.Exit(run(context.Background(), os.Args[1:], os.Getenv, os.Stderr))
}

func run(ctx context.Context, args []string, getenv func(string) string, stderr io.Writer) int {
	switch {
	case len(args) == 2 && args[0] == "install":
		if err := install(args[1]); err != nil {
			fmt.Fprintf(stderr, "run-entry: %v\n", err)
			return 1
		}
		return 0
	case len(args) >= 3 && args[0] == "exec" && args[1] == "--":
		gate, err := gateFromEnv(getenv)
		if err != nil {
			fmt.Fprintf(stderr, "run-entry: %v\n", err)
			return exitUsage
		}
		admitted, err := gate.admit(ctx)
		if err != nil {
			fmt.Fprintf(stderr, "run-entry: %v\n", err)
			return 1
		}
		if !admitted {
			fmt.Fprintf(stderr, "run-entry: the run gate did not admit this pod into run %s; the program does not start\n", gate.runID)
			return rungate.ExitNotAdmitted
		}
		return start(ctx, args[2:], stderr)
	default:
		fmt.Fprintln(stderr, "usage: run-entry install <path> | run-entry exec -- <command...>")
		return exitUsage
	}
}

// install copies this binary to path, executable and read-only.
func install(path string) error {
	self, err := os.Executable()
	if err != nil {
		return fmt.Errorf("find this binary: %w", err)
	}
	src, err := os.Open(self) //nolint:gosec // G304: this process's own binary
	if err != nil {
		return fmt.Errorf("read this binary: %w", err)
	}
	defer src.Close() //nolint:errcheck // read only
	tmp, err := os.CreateTemp(filepath.Dir(path), ".run-entry-*")
	if err != nil {
		return fmt.Errorf("install into %s: %w", filepath.Dir(path), err)
	}
	if _, err := io.Copy(tmp, src); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("copy to %s: %w", tmp.Name(), err)
	}
	if err := tmp.Chmod(0o555); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("make %s executable: %w", tmp.Name(), err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("write %s: %w", tmp.Name(), err)
	}
	if err := os.Rename(tmp.Name(), path); err != nil {
		return fmt.Errorf("install %s: %w", path, err)
	}
	return nil
}

// gate is the cell's run gate as the pod sees it.
type gate struct {
	runID, url, tokenFile string
	client                *http.Client
	// backoff is the wait between two attempts, doubled up to maxBackoff.
	backoff, maxBackoff time.Duration
}

func gateFromEnv(getenv func(string) string) (*gate, error) {
	g := &gate{
		runID: getenv(envRunID), url: strings.TrimSuffix(getenv(envGateURL), "/"), tokenFile: getenv(envGateToken),
		backoff: 200 * time.Millisecond, maxBackoff: 5 * time.Second,
	}
	caFile := getenv(envGateCA)
	if g.runID == "" || !strings.HasPrefix(g.url, "https://") || g.tokenFile == "" || caFile == "" {
		return nil, fmt.Errorf("the pod names no run, https run gate, token or CA (%s, %s, %s, %s)", envRunID, envGateURL, envGateToken, envGateCA)
	}
	pem, err := os.ReadFile(caFile) //nolint:gosec // G304: the CA path the renderer mounts
	if err != nil {
		return nil, fmt.Errorf("read the run gate's CA: %w", err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(pem) {
		return nil, fmt.Errorf("the run gate's CA %s holds no certificate", caFile)
	}
	g.client = &http.Client{
		Timeout:   10 * time.Second,
		Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}},
	}
	return g, nil
}

// errRetry is an answer the gate gives while it cannot decide: unavailable, or the API
// behind it. The Job's deadline bounds the wait.
var errRetry = errors.New("the run gate cannot decide now")

// admit asks the gate until it decides. The token is read on every attempt: the kubelet
// renews it in place.
func (g *gate) admit(ctx context.Context) (bool, error) {
	wait := g.backoff
	for {
		admitted, err := g.ask(ctx)
		if !errors.Is(err, errRetry) {
			return admitted, err
		}
		select {
		case <-ctx.Done():
			return false, ctx.Err()
		case <-time.After(wait):
		}
		wait = min(2*wait, g.maxBackoff)
	}
}

func (g *gate) ask(ctx context.Context) (bool, error) {
	token, err := os.ReadFile(g.tokenFile)
	if err != nil {
		return false, fmt.Errorf("read the pod's token: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, g.url+rungate.AdmitPath(g.runID), http.NoBody)
	if err != nil {
		return false, fmt.Errorf("build the admission request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(string(token)))
	resp, err := g.client.Do(req)
	if err != nil {
		return false, fmt.Errorf("%w: %v", errRetry, err)
	}
	defer resp.Body.Close() //nolint:errcheck // read below
	body, err := io.ReadAll(io.LimitReader(resp.Body, 4<<10))
	if err != nil {
		return false, fmt.Errorf("%w: read the answer: %v", errRetry, err)
	}
	switch {
	case resp.StatusCode == http.StatusOK:
		var a rungate.Admission
		if err := json.Unmarshal(body, &a); err != nil {
			return false, fmt.Errorf("the run gate answered %q, not an admission: %w", body, err)
		}
		return a.Admitted, nil
	case resp.StatusCode == http.StatusServiceUnavailable || resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500:
		return false, fmt.Errorf("%w: %d %s", errRetry, resp.StatusCode, body)
	default:
		return false, fmt.Errorf("the run gate refused the request: %d %s", resp.StatusCode, body)
	}
}

// start runs the program as a child, forwards SIGTERM and SIGINT to it, and returns its
// exit code.
func start(ctx context.Context, command []string, stderr io.Writer) int {
	cmd := exec.CommandContext(ctx, command[0], command[1:]...) //nolint:gosec // G204: the run's own program
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
	signals := make(chan os.Signal, 2)
	signal.Notify(signals, syscall.SIGTERM, syscall.SIGINT)
	defer signal.Stop(signals)
	if err := cmd.Start(); err != nil {
		fmt.Fprintf(stderr, "run-entry: start %s: %v\n", command[0], err)
		return 127
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	for {
		select {
		case sig := <-signals:
			_ = cmd.Process.Signal(sig)
		case err := <-done:
			return exitCode(err, stderr)
		}
	}
}

func exitCode(err error, stderr io.Writer) int {
	if err == nil {
		return 0
	}
	var exit *exec.ExitError
	if !errors.As(err, &exit) {
		fmt.Fprintf(stderr, "run-entry: wait for the program: %v\n", err)
		return 1
	}
	if status, ok := exit.Sys().(syscall.WaitStatus); ok && status.Signaled() {
		return 128 + int(status.Signal())
	}
	return exit.ExitCode()
}
