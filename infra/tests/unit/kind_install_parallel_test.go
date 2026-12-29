// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package unit

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// install.sh installs the kind cell's controllers side by side (parallel.sh). A chart that fails
// must stop the script, name itself and show its log, and the others must still be waited for,
// never left running or lost behind a success.
func runParallel(t *testing.T, jobs string) (string, string, error) {
	t.Helper()
	work := t.TempDir()
	script := `set -euo pipefail
work=$1
phase() { echo "phase $1"; }
. "$2"
` + jobs + `
wait_background
echo "after the wait"
`
	cmd := exec.Command("bash", "-c", script, "parallel-test", work,
		filepath.Join(repoRoot(), "infra", "tests", "kind", "operator-apply", "parallel.sh"))
	var stdout, stderr strings.Builder
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err := cmd.Run()
	return stdout.String(), stderr.String(), err
}

func TestAFailedControllerInstallStopsTheKindCellByName(t *testing.T) {
	marker := filepath.Join(t.TempDir(), "slow-finished")
	stdout, stderr, err := runParallel(t, `
fails() { echo "helm: timed out waiting for the condition"; return 7; }
slow() { sleep 1; echo done >"`+marker+`"; echo "slow chart ready"; }
background keda fails
background traefik slow`)
	if err == nil {
		t.Fatalf("the script went on after a failed install:\n%s", stdout)
	}
	if strings.Contains(stdout, "after the wait") {
		t.Errorf("the script ran past wait_background:\n%s", stdout)
	}
	if !strings.Contains(stderr, "keda (exit 7) failed") {
		t.Errorf("stderr does not name the failed chart and its exit code:\n%s", stderr)
	}
	if strings.Contains(stderr, "traefik") {
		t.Errorf("stderr names the chart that passed:\n%s", stderr)
	}
	if !strings.Contains(stdout, "--- keda (exit 7)\nhelm: timed out waiting for the condition") {
		t.Errorf("the failed chart's log is not shown under its name:\n%s", stdout)
	}
	if _, statErr := os.Stat(marker); statErr != nil || !strings.Contains(stdout, "--- traefik (exit 0)\nslow chart ready") {
		t.Errorf("the slower chart was not waited for (%v):\n%s", statErr, stdout)
	}
}

func TestControllerInstallsThatAllPassLetTheKindCellGoOn(t *testing.T) {
	stdout, stderr, err := runParallel(t, `
ok() { echo "$1 ready"; }
background cert-manager ok cert-manager
background argo-rollouts ok argo-rollouts`)
	if err != nil {
		t.Fatalf("passing installs failed the script: %v\n%s\n%s", err, stdout, stderr)
	}
	for _, want := range []string{"--- cert-manager (exit 0)\ncert-manager ready", "--- argo-rollouts (exit 0)\nargo-rollouts ready", "after the wait"} {
		if !strings.Contains(stdout, want) {
			t.Errorf("stdout lacks %q:\n%s", want, stdout)
		}
	}
}
