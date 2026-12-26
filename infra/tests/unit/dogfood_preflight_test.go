// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package unit

import (
	"encoding/base64"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// dogfoodPreflight runs infra/tests/livetest/dogfood/preflight.sh against a kubectl that
// answers with kubectlBody and a docker and a curl that reach nothing, and returns the status
// of each check by id. The kubectl lists no namespace on its own: the namespace check counts
// them through a pipe, and a listing that fails stops the whole script there.
func dogfoodPreflight(t *testing.T, kubectlBody string) map[string]string {
	t.Helper()
	bin, home := t.TempDir(), t.TempDir()
	for name, body := range map[string]string{
		"kubectl": "[[ \"$*\" != *\"get ns --no-headers\"* ]] || exit 0\n" + kubectlBody,
		"docker":  "exit 1\n",
		"curl":    "exit 1\n",
	} {
		if err := os.WriteFile(filepath.Join(bin, name), []byte("#!/usr/bin/env bash\n"+body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	// A token that does not expire, so the script does not run the seed.
	payload := base64.RawURLEncoding.EncodeToString([]byte(`{"exp":4102444800}`))
	token := filepath.Join(home, ".loop-runtime", "local-dogfood-token.txt")
	if err := os.MkdirAll(filepath.Dir(token), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(token, []byte("e30."+payload+".sig"), 0o600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("bash", filepath.Join(repoRoot(), "infra/tests/livetest/dogfood/preflight.sh"))
	cmd.Env = append(os.Environ(), "PATH="+bin+":"+os.Getenv("PATH"), "HOME="+home)
	var stderr strings.Builder
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if exit, ok := err.(*exec.ExitError); err != nil && (!ok || exit.ExitCode() != 1) {
		t.Fatalf("preflight.sh: %v, want exit 1 for the checks that fail here\n%s", err, stderr.String())
	}
	var report struct {
		Results []struct{ ID, Status string }
	}
	if err := json.Unmarshal(out, &report); err != nil {
		t.Fatalf("preflight.sh printed no report: %v\n%s\n%s", err, out, stderr.String())
	}
	statuses := map[string]string{}
	for _, r := range report.Results {
		statuses[r.ID] = r.Status
	}
	return statuses
}

// Under pipefail, `kubectl ... | grep -q .` fails when grep exits at the first character while
// kubectl still writes: kubectl gets SIGPIPE and the pipeline returns 141, so a key that is
// there read as missing. The stand-in writes 200,000 lines after the value, more than a pipe
// holds, so it always has something left to write.
func TestDogfoodPreflightFindsTheMinIOKeysWhateverKubectlWritesAfterThem(t *testing.T) {
	for name, tc := range map[string]struct{ kubectl, want string }{
		"a value with more after it": {
			`[[ "$*" != *loop-runtime-minio-credentials* ]] && exit 1
printf 'dmFsdWU=\n'
exec seq 200000
`, "PASS"},
		"a read that fails after a value": {
			`[[ "$*" != *loop-runtime-minio-credentials* ]] && exit 1
printf 'dmFsdWU='
exit 1
`, "FAIL"},
		"an empty value": {
			`[[ "$*" != *loop-runtime-minio-credentials* ]] && exit 1
exit 0
`, "FAIL"},
	} {
		t.Run(name, func(t *testing.T) {
			if got := dogfoodPreflight(t, tc.kubectl)["T0.3.minio-credentials"]; got != tc.want {
				t.Errorf("T0.3.minio-credentials = %q, want %q", got, tc.want)
			}
		})
	}
}

// The first five problem pods go to the log through head, which exits once it has them. When
// there were more than a pipe holds, printf got SIGPIPE and set -e ended the whole preflight
// there, with no report.
func TestDogfoodPreflightReportsAClusterWithManyProblemPods(t *testing.T) {
	statuses := dogfoodPreflight(t, `case "$*" in
  *"get nodes"*) exit 0 ;;
  *"get pods -A -o jsonpath"*) for i in $(seq 5000); do echo "team-$i/app-$i|Pending|ImagePullBackOff"; done ;;
  *) exit 1 ;;
esac
`)
	for _, id := range []string{"T0.1.core", "T0.1.build", "T0.1.cell-0"} {
		if statuses[id] != "FAIL" {
			t.Errorf("%s = %q, want FAIL: %v", id, statuses[id], statuses)
		}
	}
}
