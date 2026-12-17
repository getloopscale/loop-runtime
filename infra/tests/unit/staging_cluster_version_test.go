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

// runClusterVersionCheck runs infra/staging/cluster-version-check.sh with a kubectl that reports
// the given server minor for each context.
func runClusterVersionCheck(t *testing.T, declared string, minors map[string]string) (string, error) {
	t.Helper()
	bin := t.TempDir()
	var cases strings.Builder
	for ctx, minor := range minors {
		cases.WriteString("  " + ctx + `) echo '{"serverVersion":{"major":"1","minor":"` + minor + `"}}' ;;` + "\n")
	}
	writeStub(t, bin, "kubectl", `ctx=""
while [ $# -gt 0 ]; do case "$1" in --context) ctx=$2; shift ;; esac; shift; done
case "$ctx" in
`+cases.String()+`  *) echo "no context $ctx" >&2; exit 1 ;;
esac
`)
	cmd := exec.Command("bash", filepath.Join(repoRoot(), "infra", "staging", "cluster-version-check.sh"), declared, "core", "build")
	cmd.Env = append(os.Environ(), "PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	out, err := cmd.CombinedOutput()
	return string(out), err
}

// The staging deploy keeps kubectl off the lock while its clusters run an older minor (#658).
// The declared version is what that exception rests on, so the deploy refuses clusters that run
// another one.
func TestStagingClusterVersionCheckRefusesAClusterOnAnotherMinor(t *testing.T) {
	out, err := runClusterVersionCheck(t, "1.34", map[string]string{"core": "34", "build": "35+"})
	if err == nil {
		t.Fatalf("a build cluster on 1.35 passed a check for 1.34:\n%s", out)
	}
	if !strings.Contains(out, "build") || !strings.Contains(out, "1.35") || !strings.Contains(out, "STAGING_KUBERNETES_VERSION") {
		t.Errorf("the failure must name the cluster, its version and STAGING_KUBERNETES_VERSION, got:\n%s", out)
	}
}

func TestStagingClusterVersionCheckAcceptsClustersOnTheDeclaredMinor(t *testing.T) {
	out, err := runClusterVersionCheck(t, "1.34", map[string]string{"core": "34", "build": "34+"})
	if err != nil {
		t.Fatalf("clusters on 1.34 failed a check for 1.34: %v\n%s", err, out)
	}
}

func TestStagingClusterVersionCheckFailsWhenAClusterDoesNotAnswer(t *testing.T) {
	out, err := runClusterVersionCheck(t, "1.34", map[string]string{"core": "34"})
	if err == nil {
		t.Fatalf("a cluster that does not answer passed:\n%s", out)
	}
}
