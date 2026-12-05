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

// Staging reads its charts from the OCI mirror on the company forge (#302), which needs a
// login. The platform task, which both the rebuild and every deploy run, logs helm in
// before its first helmfile sync, including the one infra/staging/openbao.sh runs.
func TestStagingPlatformLogsHelmInToTheChartMirrorBeforeAnySync(t *testing.T) {
	data, err := os.ReadFile(filepath.Join(repoRoot(), "taskfiles/staging.yml"))
	if err != nil {
		t.Fatal(err)
	}
	text := string(data)
	login := strings.Index(text, "bash infra/staging/chart-mirror.sh login")
	if login < 0 {
		t.Fatal("taskfiles/staging.yml never runs infra/staging/chart-mirror.sh login")
	}
	for _, first := range []string{"infra/staging/retry.sh helmfile", "infra/staging/openbao.sh"} {
		i := strings.Index(text, first)
		if i < 0 {
			t.Fatalf("taskfiles/staging.yml no longer runs %s: the pattern is stale", first)
		}
		if login > i {
			t.Errorf("chart-mirror.sh login runs after the first %s", first)
		}
	}
}

// chart-mirror.sh push ends with exit 0 once every chart is in the mirror. Its first run on
// the forge copied all of them and then failed in the EXIT trap, which read a variable local
// to the function that had already returned (set -u), so the job went red with the work done.
func TestChartMirrorPushSucceedsWhenThereIsNothingToCopy(t *testing.T) {
	bin := t.TempDir()
	stub := func(name, body string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(bin, name), []byte("#!/bin/sh\n"+body+"\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	// helmfile list prints no release; helm accepts the login.
	stub("helmfile", `case " $* " in *" list "*) echo "[]" ;; esac`)
	stub("helm", "cat >/dev/null; exit 0")
	cmd := exec.Command("bash", "infra/staging/chart-mirror.sh", "push")
	cmd.Dir = repoRoot()
	cmd.Env = append(os.Environ(), "PATH="+bin+":"+os.Getenv("PATH"), "FORGE_USERNAME=ci", "FORGE_TOKEN=unused")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("chart-mirror.sh push: %v\n%s", err, out)
	}
	if !strings.Contains(string(out), "0 copied, 0 already in") {
		t.Errorf("chart-mirror.sh push did not report its count:\n%s", out)
	}
}
