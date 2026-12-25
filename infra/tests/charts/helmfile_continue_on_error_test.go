// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package charts

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The leaf releases set continueOnError (#659): helmfile must still sync the other releases, end
// with a non-zero exit and name the release that failed, or a failed leaf would pass as a green
// sync. This runs the installed helmfile against a helm that fails one release's upgrade;
// healthy-leaf comes in a later batch than broken-leaf, so it is synced only if the round goes on.
func TestASyncWithAFailedLeafReleaseFailsAndNamesIt(t *testing.T) {
	dir := t.TempDir()
	write := func(path, body string, mode os.FileMode) {
		t.Helper()
		full := filepath.Join(dir, path)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(body), mode); err != nil {
			t.Fatal(err)
		}
	}
	write("chart/Chart.yaml", "apiVersion: v2\nname: probe\nversion: 0.1.0\n", 0o644)
	write("chart/templates/cm.yaml", "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: {{ .Release.Name }}\n", 0o644)
	write("helmfile.yaml", `releases:
  - name: base
    namespace: probe
    chart: ./chart
  - name: broken-leaf
    namespace: probe
    chart: ./chart
    continueOnError: true
    needs: [probe/base]
  - name: middle
    namespace: probe
    chart: ./chart
    needs: [probe/base]
  - name: healthy-leaf
    namespace: probe
    chart: ./chart
    continueOnError: true
    needs: [probe/middle]
`, 0o644)
	calls := filepath.Join(dir, "helm.calls")
	write("bin/helm", `#!/usr/bin/env bash
echo "$*" >>"`+calls+`"
case "$1" in
  version) echo 'version.BuildInfo{Version:"v3.22.1", GitCommit:"", GitTreeState:"clean", GoVersion:"go1.26"}'; echo v3.22.1 ;;
  upgrade) [[ "$*" == *broken-leaf* ]] && { echo "Error: UPGRADE FAILED: probe failure of broken-leaf" >&2; exit 1; } ;;
  list) echo '[]' ;;
esac
exit 0
`, 0o755)
	// Through the gate's one helmfile helper, which adds --skip-deps: the stub helm answers
	// every call, so nothing reaches the network.
	stdout, stderr, err := helmfileRunResult(t, nil, "--helm-binary", filepath.Join(dir, "bin", "helm"), "-f", filepath.Join(dir, "helmfile.yaml"), "sync")
	out := stdout + stderr
	if err == nil {
		t.Fatalf("a sync whose leaf release failed exited 0:\n%s", out)
	}
	if !strings.Contains(string(out), "broken-leaf") {
		t.Errorf("the failed sync does not name broken-leaf:\n%s", out)
	}
	data, _ := os.ReadFile(calls)
	if !strings.Contains(string(data), "upgrade --install healthy-leaf") {
		t.Errorf("healthy-leaf was not synced after broken-leaf failed; helm calls:\n%s\nhelmfile:\n%s", data, out)
	}
}
