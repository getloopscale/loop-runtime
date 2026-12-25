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

// runClusterVersionCheck runs infra/tools/cluster-version-check.sh from a tree whose
// infra/kubernetes/version.conf declares the given minor, with a kubectl that reports the given
// server minor for each context.
func runClusterVersionCheck(t *testing.T, declared string, minors map[string]string, contexts ...string) (string, error) {
	t.Helper()
	root, bin := t.TempDir(), t.TempDir()
	script, err := os.ReadFile(filepath.Join(repoRoot(), "infra", "tools", "cluster-version-check.sh"))
	if err != nil {
		t.Fatal(err)
	}
	for path, body := range map[string]string{
		"infra/tools/cluster-version-check.sh": string(script),
		"infra/kubernetes/version.conf":        "# fixture\nKUBERNETES_MINOR=" + declared + "\n",
	} {
		full := filepath.Join(root, filepath.FromSlash(path))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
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
	cmd := exec.Command("bash", append([]string{filepath.Join(root, "infra", "tools", "cluster-version-check.sh")}, contexts...)...)
	cmd.Env = append(os.Environ(), "PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	out, err := cmd.CombinedOutput()
	return string(out), err
}

// A cluster on another minor than the source fails the check, which names the cluster, its
// version, the source and the setting of infra-live that made it.
func TestClusterVersionCheckRefusesAClusterOnAnotherMinor(t *testing.T) {
	out, err := runClusterVersionCheck(t, "1.37", map[string]string{"core": "37", "build": "34+"}, "core", "build")
	if err == nil {
		t.Fatalf("a build cluster on 1.34 passed a check for 1.37:\n%s", out)
	}
	for _, want := range []string{"build", "1.34", "infra/kubernetes/version.conf", "eks_kubernetes_version"} {
		if !strings.Contains(out, want) {
			t.Errorf("the failure must name %q, got:\n%s", want, out)
		}
	}
}

func TestClusterVersionCheckAcceptsClustersOnTheSourceMinor(t *testing.T) {
	out, err := runClusterVersionCheck(t, "1.37", map[string]string{"core": "37", "build": "37+"}, "core", "build")
	if err != nil {
		t.Fatalf("clusters on 1.37 failed a check for 1.37: %v\n%s", err, out)
	}
}

func TestClusterVersionCheckFailsWhenAClusterDoesNotAnswer(t *testing.T) {
	out, err := runClusterVersionCheck(t, "1.37", map[string]string{"core": "37"}, "core", "build")
	if err == nil {
		t.Fatalf("a cluster that does not answer passed:\n%s", out)
	}
}

func TestClusterVersionCheckFailsWithoutAContext(t *testing.T) {
	out, err := runClusterVersionCheck(t, "1.37", nil)
	if err == nil {
		t.Fatalf("a check of no cluster passed:\n%s", out)
	}
}
