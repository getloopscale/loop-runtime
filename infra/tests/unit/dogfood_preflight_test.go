// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package unit

import (
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// infra/tests/livetest/dogfood/preflight.sh runs with `set -euo pipefail`. A kubectl call
// that fails inside an `x=$(kubectl ... | ...)` assignment ended the whole script there: no
// later check ran and the report was never printed (#1723). These tests run the script
// against a stub kubectl and read its --json report.

type dogfoodPreflightResult struct {
	ID       string `json:"id"`
	Status   string `json:"status"`
	Evidence string `json:"evidence"`
}

type dogfoodPreflightReport struct {
	Results []dogfoodPreflightResult `json:"results"`
	Summary struct {
		Fail int `json:"fail"`
	} `json:"summary"`
}

// runDogfoodPreflight runs preflight.sh --json with kubectl replaced by kubectlBody (the
// body of a bash script), docker and curl failing, and a token that does not expire, so
// the seed script is never run. It returns the parsed report and the exit code.
func runDogfoodPreflight(t *testing.T, kubectlBody string) (dogfoodPreflightReport, int) {
	t.Helper()
	return runDogfoodPreflightWith(t, kubectlBody, "--json")
}

// runDogfoodPreflightWith is runDogfoodPreflight with the script's arguments. Without
// --json the script also writes its log to stderr, and prints the report indented.
func runDogfoodPreflightWith(t *testing.T, kubectlBody string, args ...string) (dogfoodPreflightReport, int) {
	t.Helper()
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("preflight.sh needs python3")
	}
	dir := t.TempDir()
	bin := filepath.Join(dir, "bin")
	home := filepath.Join(dir, "home")
	for _, d := range []string{bin, filepath.Join(home, ".loop-runtime")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	stubs := map[string]string{
		"kubectl": "#!/usr/bin/env bash\n" + kubectlBody,
		"docker":  "#!/usr/bin/env bash\nexit 1\n",
		"curl":    "#!/usr/bin/env bash\nexit 1\n",
	}
	for name, body := range stubs {
		if err := os.WriteFile(filepath.Join(bin, name), []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	// exp 4102444800 is 2100-01-01.
	token := "e30.eyJleHAiOjQxMDI0NDQ4MDB9.sig\n"
	if err := os.WriteFile(filepath.Join(home, ".loop-runtime", "local-dogfood-token.txt"), []byte(token), 0o600); err != nil {
		t.Fatal(err)
	}

	run := exec.Command("bash", append([]string{filepath.Join(repoRoot(), "infra/tests/livetest/dogfood/preflight.sh")}, args...)...)
	run.Env = append(os.Environ(), "PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"), "HOME="+home)
	var stderr strings.Builder
	run.Stderr = &stderr
	out, err := run.Output()
	t.Logf("preflight.sh stderr:\n%s", stderr.String())
	code := 0
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		code = exitErr.ExitCode()
	} else if err != nil {
		t.Fatal(err)
	}
	var report dogfoodPreflightReport
	if err := json.Unmarshal(out, &report); err != nil {
		t.Fatalf("stdout is not a JSON report (exit %d): %v\nstdout: %q", code, err, out)
	}
	return report, code
}

func dogfoodPreflightFind(t *testing.T, report dogfoodPreflightReport, id string) []dogfoodPreflightResult {
	t.Helper()
	var found []dogfoodPreflightResult
	for _, r := range report.Results {
		if r.ID == id {
			found = append(found, r)
		}
	}
	if len(found) == 0 {
		t.Fatalf("report has no %s entry: %+v", id, report.Results)
	}
	return found
}

func dogfoodPreflightExpectFailedReport(t *testing.T, report dogfoodPreflightReport, code int) {
	t.Helper()
	if code != 1 {
		t.Errorf("exit code = %d, want 1", code)
	}
	if report.Summary.Fail == 0 {
		t.Errorf("summary.fail = 0, want > 0")
	}
	// T0.11 is the last check: its entry shows the script ran to the end.
	dogfoodPreflightFind(t, report, "T0.11")
}

func TestPreflightFailsT010WhenNamespacesCannotBeListed(t *testing.T) {
	report, code := runDogfoodPreflight(t, "exit 1\n")
	dogfoodPreflightExpectFailedReport(t, report, code)
	r := dogfoodPreflightFind(t, report, "T0.10")[0]
	if r.Status != "FAIL" || !strings.Contains(r.Evidence, "could not list namespaces") {
		t.Errorf("T0.10 = %+v, want FAIL saying the namespaces could not be listed", r)
	}
}

func TestPreflightCountsTerminatingNamespaces(t *testing.T) {
	report, code := runDogfoodPreflight(t, `case "$*" in
  *"get ns --no-headers"*) printf 'default Active 1d\nold-a Terminating 1d\nold-b Terminating 1d\n' ;;
  *) exit 1 ;;
esac
`)
	dogfoodPreflightExpectFailedReport(t, report, code)
	r := dogfoodPreflightFind(t, report, "T0.10")[0]
	if r.Status != "FAIL" || !strings.HasPrefix(r.Evidence, "2 namespaces stuck in Terminating") {
		t.Errorf("T0.10 = %+v, want FAIL counting 2 Terminating namespaces", r)
	}
}

func TestPreflightPassesT010WithNoTerminatingNamespaces(t *testing.T) {
	report, code := runDogfoodPreflight(t, `case "$*" in
  *"get ns --no-headers"*) printf 'default Active 1d\nkube-system Active 1d\n' ;;
  *) exit 1 ;;
esac
`)
	dogfoodPreflightExpectFailedReport(t, report, code)
	r := dogfoodPreflightFind(t, report, "T0.10")[0]
	if r.Status != "PASS" {
		t.Errorf("T0.10 = %+v, want PASS", r)
	}
}

func TestPreflightFailsT01WhenPodsCannotBeListed(t *testing.T) {
	// Every context answers get nodes, then fails to list pods.
	report, code := runDogfoodPreflight(t, `case "$*" in
  *"get nodes"*) exit 0 ;;
  *) exit 1 ;;
esac
`)
	dogfoodPreflightExpectFailedReport(t, report, code)
	// T0.1 records one entry per context: T0.1.core, T0.1.build, T0.1.cell-0.
	var results []dogfoodPreflightResult
	for _, r := range report.Results {
		if strings.HasPrefix(r.ID, "T0.1.") {
			results = append(results, r)
		}
	}
	if len(results) != 3 {
		t.Fatalf("got %d T0.1 entries, want one per context: %+v", len(results), results)
	}
	for _, r := range results {
		if r.Status != "FAIL" || !strings.Contains(r.Evidence, "could not list pods") {
			t.Errorf("T0.1 = %+v, want FAIL saying the pods could not be listed", r)
		}
	}
}

func dogfoodPreflightStatus(t *testing.T, report dogfoodPreflightReport, id string) string {
	t.Helper()
	for _, r := range report.Results {
		if r.ID == id {
			return r.Status
		}
	}
	return ""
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
			report, code := runDogfoodPreflight(t, tc.kubectl)
			dogfoodPreflightExpectFailedReport(t, report, code)
			if got := dogfoodPreflightStatus(t, report, "T0.3.minio-credentials"); got != tc.want {
				t.Errorf("T0.3.minio-credentials = %q, want %q", got, tc.want)
			}
		})
	}
}

// The first five problem pods go to the log through head, which exits once it has them. When
// there were more than a pipe holds, printf got SIGPIPE and set -e ended the whole preflight
// there, with no report. The log is written only without --json.
func TestDogfoodPreflightReportsAClusterWithManyProblemPods(t *testing.T) {
	report, code := runDogfoodPreflightWith(t, `case "$*" in
  *"get nodes"*) exit 0 ;;
  *"get pods -A -o jsonpath"*) for i in $(seq 5000); do echo "team-$i/app-$i|Pending|ImagePullBackOff"; done ;;
  *) exit 1 ;;
esac
`)
	dogfoodPreflightExpectFailedReport(t, report, code)
	for _, id := range []string{"T0.1.core", "T0.1.build", "T0.1.cell-0"} {
		if got := dogfoodPreflightStatus(t, report, id); got != "FAIL" {
			t.Errorf("%s = %q, want FAIL: %+v", id, got, report.Results)
		}
	}
}
