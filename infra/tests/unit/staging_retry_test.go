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
// runs in a file.
func flaky(t *testing.T, succeedOn int) (string, string) {
	t.Helper()
	dir := t.TempDir()
	count := filepath.Join(dir, "count")
	cmd := filepath.Join(dir, "flaky")
	script := "#!/usr/bin/env bash\nn=$(( $(cat " + count + " 2>/dev/null || echo 0) + 1 ))\necho $n > " + count +
		"\n(( n >= " + strconv.Itoa(succeedOn) + " ))\n"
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
