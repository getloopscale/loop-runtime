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

// A cluster on another minor than the source fails the check. Right after version.conf moves
// to a new minor every cluster still runs the old one until it is rebuilt or upgraded, and
// that failure is expected: the message puts the two versions side by side, names the cluster,
// the setting of infra-live that made it, and says that it holds until the clusters are on the
// new minor, so nobody reads it as a broken deploy.
func TestClusterVersionCheckRefusesAClusterOnAnotherMinor(t *testing.T) {
	out, err := runClusterVersionCheck(t, "1.37", map[string]string{"core": "37", "build": "34+"}, "core", "build")
	if err == nil {
		t.Fatalf("a build cluster on 1.34 passed a check for 1.37:\n%s", out)
	}
	for _, want := range []string{
		"cluster build runs Kubernetes 1.34; infra/kubernetes/version.conf sets 1.37",
		"eks_kubernetes_version",
		"1 of 2 clusters are not on Kubernetes 1.37",
		"until the clusters are rebuilt or upgraded to 1.37",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("the failure must say %q, got:\n%s", want, out)
		}
	}
	if strings.Contains(out, "cluster core runs") {
		t.Errorf("the failure names core, which runs the source minor:\n%s", out)
	}
}

// A server version the check cannot read fails it and says what came back.
func TestClusterVersionCheckFailsOnAVersionItCannotRead(t *testing.T) {
	out, err := runClusterVersionCheck(t, "1.37", map[string]string{"core": `x"}}not json`}, "core")
	if err == nil {
		t.Fatalf("an unreadable version passed:\n%s", out)
	}
	if !strings.Contains(out, "cluster core reported a version the check cannot read") {
		t.Errorf("the failure must say the version could not be read, got:\n%s", out)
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
