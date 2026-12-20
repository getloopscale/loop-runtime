// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package unit

import (
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// infra/staging/retry.sh runs a command again after a failure. A rebuild failed four
// times in a day because one chart repository did not answer once (#288).

// flaky writes a command that fails until it has run `succeedOn` times, counting its
// runs in a file. Each failure prints a transient error: a chart repository that timed out.
func flaky(t *testing.T, succeedOn int) (string, string) {
	t.Helper()
	return failing(t, succeedOn, `Error: looks like "https://charts.example" is not a valid chart repository or cannot be reached: context deadline exceeded`)
}

// failing is flaky with the error message each failure prints on stderr.
func failing(t *testing.T, succeedOn int, message string) (string, string) {
	t.Helper()
	dir := t.TempDir()
	count := filepath.Join(dir, "count")
	cmd := filepath.Join(dir, "flaky")
	messageFile := filepath.Join(dir, "message")
	if err := os.WriteFile(messageFile, []byte(message+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	script := "#!/usr/bin/env bash\nn=$(( $(cat " + count + " 2>/dev/null || echo 0) + 1 ))\necho $n > " + count +
		"\necho \"run $n\"\nif (( n < " + strconv.Itoa(succeedOn) + " )); then cat " + messageFile + " >&2; exit 1; fi\n"
	if err := os.WriteFile(cmd, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return cmd, count
}

func runs(t *testing.T, count string) string {
	t.Helper()
	data, _ := os.ReadFile(count)
	return strings.TrimSpace(string(data))
}

func retry(t *testing.T, cmd string) error {
	t.Helper()
	run := exec.Command("bash", filepath.Join(repoRoot(), "infra/staging/retry.sh"), cmd)
	run.Env = append(os.Environ(), "RETRY_ATTEMPTS=3", "RETRY_PAUSE_SECONDS=0")
	out, err := run.CombinedOutput()
	t.Logf("retry.sh:\n%s", out)
	return err
}

func TestRetryRunsACommandAgainUntilItSucceeds(t *testing.T) {
	cmd, count := flaky(t, 3)
	if err := retry(t, cmd); err != nil {
		t.Fatalf("a command that succeeds on its third run failed: %v", err)
	}
	if got := runs(t, count); got != "3" {
		t.Errorf("ran %s times, want 3", got)
	}
}

func TestRetryGivesUpAfterItsAttempts(t *testing.T) {
	cmd, count := flaky(t, 9)
	if err := retry(t, cmd); err == nil {
		t.Fatal("a command that always fails passed")
	}
	if got := runs(t, count); got != "3" {
		t.Errorf("ran %s times, want 3", got)
	}
}

// A failure a second run cannot change ends the step at once: three syncs that fail the same
// way only made a deterministic error take three times as long to surface (#659).
func TestRetryDoesNotRepeatAFailureThatIsNotTransient(t *testing.T) {
	for _, message := range []string{
		"Error: UPGRADE FAILED: values don't meet the specifications of the schema(s) in the following chart(s):",
		`Error: UPGRADE FAILED: failed to create patch: The order in patch list:`,
		`Error: failed to perform "FetchReference" on source: ghcr.io/getloopscale/charts/aws-ebs-csi-driver:2.70.0: not found`,
	} {
		cmd, count := failing(t, 9, message)
		if err := retry(t, cmd); err == nil {
			t.Fatalf("a command that always fails passed")
		}
		if got := runs(t, count); got != "1" {
			t.Errorf("%q: ran %s times, want 1", message, got)
		}
	}
}

// The failures staging's syncs recovered from on a second run, from the deploy and rebuild
// logs of 2026-12: timeouts, unreachable repositories, and CRDs another release was still
// installing.
func TestRetryRepeatsATransientFailure(t *testing.T) {
	for _, message := range []string{
		"Error: UPGRADE FAILED: context deadline exceeded",
		`Error: unable to build kubernetes objects from release manifest: [resource mapping not found for name: "x" namespace: "" from "": no matches for kind "IngressRouteTCP" in version "traefik.io/v1alpha1"`,
		"Error: failed to fetch https://github.com/grafana/helm-charts/releases/download/promtail-6.16.6/promtail-6.16.6.tgz : 502 Bad Gateway",
		`Error: Internal error occurred: failed calling webhook "webhook.cert-manager.io": dial tcp 10.0.0.1:443: connect: connection refused`,
		`unexpected status from GET request to https://mirror.example/v2/x: 429 Too Many Requests`,
	} {
		cmd, count := failing(t, 2, message)
		if err := retry(t, cmd); err != nil {
			t.Errorf("%q: a command that succeeds on its second run failed: %v", message, err)
		}
		if got := runs(t, count); got != "2" {
			t.Errorf("%q: ran %s times, want 2", message, got)
		}
	}
}

// What the command prints on stdout stays on stdout: callers read it.
func TestRetryKeepsTheCommandsStdout(t *testing.T) {
	cmd, _ := flaky(t, 1)
	run := exec.Command("bash", filepath.Join(repoRoot(), "infra/staging/retry.sh"), cmd)
	out, err := run.Output()
	if err != nil || strings.TrimSpace(string(out)) != "run 1" {
		t.Errorf("stdout = %q, err %v, want \"run 1\"", out, err)
	}
}

func TestEveryStagingHelmfileSyncIsRetried(t *testing.T) {
	data, err := os.ReadFile(filepath.Join(repoRoot(), "taskfiles/staging.yml"))
	if err != nil {
		t.Fatal(err)
	}
	var syncs []string
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "#") && strings.Contains(line, "helmfile ") && (strings.HasSuffix(line, " sync") || strings.HasSuffix(line, " sync --skip-refresh")) {
			syncs = append(syncs, line)
		}
	}
	if len(syncs) == 0 {
		t.Fatal("taskfiles/staging.yml runs no helmfile sync: the pattern is stale")
	}
	for _, sync := range syncs {
		if !strings.Contains(sync, "infra/staging/retry.sh helmfile") {
			t.Errorf("a helmfile sync is not run through infra/staging/retry.sh:\n%s", sync)
		}
	}
}
