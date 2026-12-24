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

// preCoreRun runs pre-core against a kubectl that records each call and has no Secret
// unless present names it. It returns the recorded kubectl calls.
func preCoreRun(t *testing.T, present ...string) []string {
	t.Helper()
	root := t.TempDir()
	calls := filepath.Join(root, "calls.log")
	bin := filepath.Join(root, "bin")
	if err := os.MkdirAll(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	stub := "#!/usr/bin/env bash\necho \"$*\" >>" + calls + "\n" +
		"cat >/dev/null 2>&1 || true\n" +
		"case \"$*\" in\n"
	for _, name := range present {
		stub += "  *\"get secret " + name + "\"*) echo found; exit 0 ;;\n"
	}
	stub += "  *\"get secret\"*) echo 'Error from server (NotFound)' >&2; exit 1 ;;\n" +
		"  *\"--dry-run=client\"*) echo apiVersion: v1 ;;\n" +
		"esac\n"
	writeExec(t, filepath.Join(bin, "kubectl"), stub)

	script := filepath.Join(repoRoot(), "infra", "helmfile", "scripts", "bootstrap-aws-clusters.sh")
	cmd := exec.Command("bash", script, "pre-core")
	cmd.Env = append(os.Environ(), "PATH="+bin+":"+os.Getenv("PATH"), "ARGOCD_SECRET_FROM_STORE=false")
	cmd.Stdin = strings.NewReader("")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("bootstrap-aws-clusters.sh pre-core: %v\n%s", err, out)
	}
	data, err := os.ReadFile(calls)
	if err != nil {
		t.Fatal(err)
	}
	return strings.Split(strings.TrimSpace(string(data)), "\n")
}

// loop-runtime-api fails its startup without loop-runtime-api-tokens and may not create it
// (#1402), while the argocd-token seed that fills it runs only after the core sync, which
// waits for the API. pre-core therefore creates it empty.
func TestPreCoreCreatesTheEmptyArgoCDTokenSecretBeforeTheAPI(t *testing.T) {
	var created bool
	for _, call := range preCoreRun(t) {
		if strings.Contains(call, "-n loop-runtime-system create secret generic loop-runtime-api-tokens") {
			created = true
			if strings.Contains(call, "--from-literal") {
				t.Errorf("pre-core writes a value into loop-runtime-api-tokens: %q", call)
			}
		}
	}
	if !created {
		t.Error("pre-core did not create loop-runtime-api-tokens")
	}
}

// A Secret that is there holds the seed's token: pre-core leaves it alone.
func TestPreCoreKeepsAnExistingArgoCDTokenSecret(t *testing.T) {
	for _, call := range preCoreRun(t, "loop-runtime-api-tokens") {
		if strings.Contains(call, "loop-runtime-api-tokens") && !strings.Contains(call, "get secret") {
			t.Errorf("pre-core touched the existing loop-runtime-api-tokens: %q", call)
		}
	}
}
