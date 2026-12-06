// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package unit

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// `task staging:platform:verify` ends by asking loop-runtime-api whether it is ready. The
// pod it asks has just been restarted, and its readiness answer also covers ArgoCD and
// Gitea, whose credentials were seeded seconds before. On the rebuild of 9ad1ef3 the
// first answer was 503 after a 5 second timeout and the next ones were 200 from 20
// seconds later on; the single probe failed the whole rebuild.

// fakeKubectlNotReadyAtFirst answers `exec ... health/ready` as the API did on that
// rebuild: an error for the first FAKE_NOT_READY calls, then the ready body.
const fakeKubectlNotReadyAtFirst = `#!/usr/bin/env bash
set -euo pipefail
case " $* " in *" exec "*) ;; *) exit 0 ;; esac
count=0
[ -f "$FAKE_STATE/calls" ] && count=$(cat "$FAKE_STATE/calls")
count=$((count + 1))
printf '%s' "$count" >"$FAKE_STATE/calls"
if [ "$count" -le "$FAKE_NOT_READY" ]; then
  echo "wget: server returned error: HTTP/1.1 503 Service Unavailable" >&2
  exit 1
fi
printf '{"status":"ok"}'
`

func stagingVerifyReadyProbe(t *testing.T) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(repoRoot(), "taskfiles", "staging.yml"))
	if err != nil {
		t.Fatal(err)
	}
	var taskfile struct {
		Tasks map[string]struct {
			Cmds []any `yaml:"cmds"`
		} `yaml:"tasks"`
	}
	if err := yaml.Unmarshal(data, &taskfile); err != nil {
		t.Fatalf("parse taskfiles/staging.yml: %v", err)
	}
	for _, cmd := range taskfile.Tasks["platform:verify"].Cmds {
		if text, ok := cmd.(string); ok && strings.Contains(text, "/api/v1/health/ready") {
			return text
		}
	}
	t.Fatal("platform:verify does not ask loop-runtime-api for /api/v1/health/ready")
	return ""
}

func runReadyProbe(t *testing.T, notReady string) (string, error) {
	t.Helper()
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "kubectl"), []byte(fakeKubectlNotReadyAtFirst), 0o755); err != nil {
		t.Fatal(err)
	}
	// The wait between probes is real time on the host and none here.
	if err := os.WriteFile(filepath.Join(bin, "sleep"), []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	probe := exec.Command("bash", "-c", stagingVerifyReadyProbe(t))
	probe.Env = append(os.Environ(), "PATH="+bin+":"+os.Getenv("PATH"), "FAKE_STATE="+t.TempDir(), "FAKE_NOT_READY="+notReady)
	out, err := probe.CombinedOutput()
	return string(out), err
}

func TestTheVerifyReadyProbeWaitsForAnAPIThatIsNotReadyYet(t *testing.T) {
	out, err := runReadyProbe(t, "3")
	if err != nil {
		t.Fatalf("the probe gave up on an API that answered ready on its fourth call: %v\n%s", err, out)
	}
	if !strings.Contains(out, `"status":"ok"`) {
		t.Errorf("the probe does not print the ready answer:\n%s", out)
	}
}

func TestTheVerifyReadyProbeFailsWhenTheAPINeverBecomesReady(t *testing.T) {
	out, err := runReadyProbe(t, "100000")
	if err == nil {
		t.Fatalf("the probe passed although the API never answered ready:\n%s", out)
	}
}
