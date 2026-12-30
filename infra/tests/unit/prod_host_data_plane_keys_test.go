// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package unit

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// prod-host.sh data-plane-keys runs the seed Job of infra/prod-host/data-plane-keys.yaml
// afresh and reports its result.

func TestProdHostDataPlaneKeysRunsTheSeedJobAfreshAndPrintsItsResult(t *testing.T) {
	h := newProdHost(t, map[string]string{
		"job-conditions": "SuccessCriteriaMet Complete",
		"job-logs":       "PASS data-plane-admin-keys: loop-console holds a working admin key for looptrace",
	})
	out, err := h.run("data-plane-keys")
	if err != nil {
		t.Fatalf("data-plane-keys with a seed that completes: %v\n%s", err, out)
	}
	if !strings.Contains(out, "PASS data-plane-admin-keys") {
		t.Errorf("data-plane-keys does not print the seed's result:\n%s", out)
	}
	manifest, err := os.ReadFile(filepath.Join(repoRoot(), "infra", "prod-host", "data-plane-keys.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	if got := h.stub.file("applied"); got != string(manifest) {
		t.Errorf("data-plane-keys applied something other than data-plane-keys.yaml:\n%s", got)
	}
	calls := h.stub.calls()
	if !strings.Contains(calls, "k3s kubectl -n loop-runtime-system logs job/loop-runtime-data-plane-keys --all-containers=true") {
		t.Errorf("data-plane-keys must print the log of every seed the Job ran, not only its last:\n%s", calls)
	}
	del := strings.Index(calls, "k3s kubectl -n loop-runtime-system delete job loop-runtime-data-plane-keys --ignore-not-found --wait=true")
	apply := strings.Index(calls, "k3s kubectl apply -f -")
	if del < 0 || apply < 0 || del > apply {
		t.Errorf("data-plane-keys must remove the last run's Job before it applies a new one:\n%s", calls)
	}
}

func TestProdHostDataPlaneKeysFailsWithTheSeedsLogWhenTheSeedFails(t *testing.T) {
	h := newProdHost(t, map[string]string{
		"job-conditions": "FailureTarget Failed",
		"job-logs":       "FAIL data-plane-admin-keys: loopprompt refused the bootstrap token",
	})
	out, err := h.run("data-plane-keys")
	if err == nil {
		t.Fatalf("data-plane-keys passed with a seed that failed:\n%s", out)
	}
	if !strings.Contains(out, "loopprompt refused the bootstrap token") || !strings.Contains(out, "did not complete") {
		t.Errorf("data-plane-keys does not say the seed failed, with its log:\n%s", out)
	}
}

func TestProdHostDataPlaneKeysFailsWhenTheJobIsGone(t *testing.T) {
	h := newProdHost(t, nil)
	out, err := h.run("data-plane-keys")
	if err == nil || !strings.Contains(out, "loop-runtime-data-plane-keys") {
		t.Fatalf("data-plane-keys with no Job to read: err = %v, want a failure naming the Job:\n%s", err, out)
	}
}
