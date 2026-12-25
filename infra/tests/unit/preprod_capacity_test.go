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

const capacitySHA = "0123456789abcdef0123456789abcdef01234567"

// preprodCapacity runs infra/preprod/capacity.sh with kubectl, go and curl replaced: kubectl
// writes down what it is asked, go builds a suite that writes down its environment and the
// report, and curl answers every readiness check.
func preprodCapacity(t *testing.T, args []string, env ...string) (calls, suiteEnv, output string, evidence string, err error) {
	t.Helper()
	root, work := t.TempDir(), t.TempDir()
	write := func(path, body string, mode os.FileMode) {
		full := filepath.Join(root, path)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(body), mode); err != nil {
			t.Fatal(err)
		}
	}
	for _, path := range []string{"infra/preprod/capacity.sh", "infra/validate/environments/preprod.sh"} {
		raw, readErr := os.ReadFile(filepath.Join(repoRoot(), path))
		if readErr != nil {
			t.Fatal(readErr)
		}
		body := string(raw)
		// CLUSTER_CONTEXTS=<list> among env stands for a preprod with those contexts.
		for _, e := range env {
			if contexts, ok := strings.CutPrefix(e, "CLUSTER_CONTEXTS="); ok && strings.HasSuffix(path, "preprod.sh") {
				line := `CLUSTER_CONTEXTS="core build cell-0 cell-1 secrets"`
				if !strings.Contains(body, line) {
					t.Fatalf("%s no longer sets %s", path, line)
				}
				body = strings.Replace(body, line, `CLUSTER_CONTEXTS="`+contexts+`"`, 1)
			}
		}
		write(path, body, 0o755)
	}
	if err := os.MkdirAll(filepath.Join(root, "infra/tests/livetest/platformcapacity"), 0o755); err != nil {
		t.Fatal(err)
	}
	write("bin/kubectl", `#!/usr/bin/env bash
echo "kubectl $*" >> "$CALLS"
case "$*" in
  *"apply -f -"*) cat >/dev/null ;;
  *port-forward*) exec sleep 300 ;;
  *"-n argocd get pods"*) printf 'argocd-application-controller-0\nargocd-repo-server-7c9\nargocd-redis-1\n' ;;
  *"-n loop-runtime-system get pods"*) printf 'loop-runtime-api-6f8-a\nloop-console-5d-b\n' ;;
  *" logs pod/"*) echo "a line of $*" ;;
esac
`, 0o755)
	write("bin/curl", "#!/usr/bin/env bash\nexit 0\n", 0o755)
	write("bin/go", `#!/usr/bin/env bash
echo "go $*" >> "$CALLS"
while [[ $# -gt 0 && "$1" != -o ]]; do shift; done
cat > "$2" <<'SUITE'
#!/usr/bin/env bash
echo "suite $*" >> "$CALLS"
env | grep -E '^LOOP_RUNTIME_(CAPACITY|DOGFOOD)_' | sort > "$SUITE_ENV"
mkdir -p "$LOOP_RUNTIME_CAPACITY_OUT"
echo '{"steps":[]}' > "$LOOP_RUNTIME_CAPACITY_OUT/capacity.json"
echo '## Platform capacity summary' > "$LOOP_RUNTIME_CAPACITY_OUT/summary.md"
echo "the suite ran"
exit "${SUITE_EXIT:-0}"
SUITE
chmod +x "$2"
`, 0o755)
	for _, tool := range []string{"jq", "python3"} {
		write("bin/"+tool, "#!/usr/bin/env bash\nexit 0\n", 0o755)
	}
	cmd := exec.Command("bash", append([]string{filepath.Join(root, "infra/preprod/capacity.sh")}, args...)...)
	cmd.Dir = root
	cmd.Env = append(os.Environ(),
		"PATH="+filepath.Join(root, "bin")+":"+os.Getenv("PATH"),
		"CALLS="+filepath.Join(work, "calls"), "SUITE_ENV="+filepath.Join(work, "suite-env"),
		"RUNNER_TEMP="+work, "KUBECONFIG="+filepath.Join(work, "kubeconfig"),
		"CAPACITY_PORT_WAIT_SECONDS=1",
	)
	cmd.Env = append(cmd.Env, env...)
	out, runErr := cmd.CombinedOutput()
	read := func(name string) string { raw, _ := os.ReadFile(filepath.Join(work, name)); return string(raw) }
	return read("calls"), read("suite-env"), string(out), filepath.Join(work, "capacity-evidence"), runErr
}

func TestPreprodCapacity_RefusesAnythingButACommit(t *testing.T) {
	for _, args := range [][]string{nil, {"develop"}, {capacitySHA[:7]}} {
		if _, _, out, _, err := preprodCapacity(t, args); err == nil || !strings.Contains(out, "usage") {
			t.Errorf("capacity.sh %v: %v\n%s", args, err, out)
		}
	}
}

func TestPreprodCapacity_RunsTheSuiteAgainstPreprodWithWhatItNeeds(t *testing.T) {
	calls, suiteEnv, out, evidence, err := preprodCapacity(t, []string{capacitySHA}, "LOOP_RUNTIME_CAPACITY_STEPS=10,25", "LOOP_RUNTIME_CAPACITY_MAX_USD=9")
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	for _, want := range []string{
		"LOOP_RUNTIME_DOGFOOD_CLOUD_URL=https://cloud.preprod.getloopscale.com",
		"LOOP_RUNTIME_DOGFOOD_AUTH_URL=https://auth.preprod.getloopscale.com",
		"LOOP_RUNTIME_DOGFOOD_CORE_CONTEXT=core",
		"LOOP_RUNTIME_DOGFOOD_KRATOS_ADMIN_URL=http://127.0.0.1:",
		"LOOP_RUNTIME_CAPACITY_METRICS_URL=http://127.0.0.1:",
		"LOOP_RUNTIME_CAPACITY_CLUSTERS=core build cell-0 cell-1 secrets",
		"LOOP_RUNTIME_CAPACITY_SQL_POD=capacity-sql",
		"LOOP_RUNTIME_CAPACITY_OUT=" + evidence,
		"LOOP_RUNTIME_CAPACITY_RUN_ID=0123456-",
		// The results name the commit they measured, and steps per cell count the cells.
		"LOOP_RUNTIME_CAPACITY_COMMIT=" + capacitySHA + "\n",
		"LOOP_RUNTIME_CAPACITY_CELLS=2\n",
		// The run's parameters reach the suite as they were given.
		"LOOP_RUNTIME_CAPACITY_STEPS=10,25", "LOOP_RUNTIME_CAPACITY_MAX_USD=9",
	} {
		if !strings.Contains(suiteEnv, want) {
			t.Errorf("the suite's environment lacks %s:\n%s", want, suiteEnv)
		}
	}
	for _, want := range []string{
		"go test -c -tags=live", "./livetest/platformcapacity/",
		"suite -test.v -test.count=1 -test.timeout=0 -test.run ^TestPlatformCapacityLive$",
		"port-forward svc/ory-kratos-admin", "port-forward svc/metrics-store",
		"kubectl --context core -n loop-runtime-system delete pod capacity-sql",
	} {
		if !strings.Contains(calls, want) {
			t.Errorf("no %q in\n%s", want, calls)
		}
	}
	if !strings.Contains(out, "## Platform capacity summary") {
		t.Errorf("the summary is not printed:\n%s", out)
	}
	if _, err := os.Stat(filepath.Join(evidence, "capacity.log")); err != nil {
		t.Errorf("the suite's log is not in the evidence: %v", err)
	}
}

// Steps per cell multiply by the distinct cells: a context named twice is one cell.
func TestPreprodCapacity_CountsEachCellOnce(t *testing.T) {
	_, suiteEnv, out, _, err := preprodCapacity(t, []string{capacitySHA}, "CLUSTER_CONTEXTS=core cell-0 cell-0 cell-1 cell-1")
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if !strings.Contains(suiteEnv, "LOOP_RUNTIME_CAPACITY_CELLS=2\n") {
		t.Errorf("two distinct cells, named twice each, are not 2 cells:\n%s", suiteEnv)
	}
}

// A failed run keeps its exit code and still removes the database client.
// A failed deploy is explained by the deploy path's logs, which a restart loses: the run keeps
// them, failed or not, from when it started (#970).
func TestPreprodCapacity_KeepsTheDeployPathsLogsOfTheRun(t *testing.T) {
	for _, exit := range []string{"0", "1"} {
		calls, _, out, evidence, _ := preprodCapacity(t, []string{capacitySHA}, "SUITE_EXIT="+exit)
		for _, pod := range []string{"core.loop-runtime-system.loop-runtime-api-6f8-a", "core.argocd.argocd-application-controller-0", "core.argocd.argocd-repo-server-7c9"} {
			if _, err := os.Stat(filepath.Join(evidence, "services", pod+".log")); err != nil {
				t.Errorf("suite exit %s: no log of %s: %v\n%s", exit, pod, err, out)
			}
		}
		for _, pod := range []string{"core.loop-runtime-system.loop-console-5d-b", "core.argocd.argocd-redis-1"} {
			if _, err := os.Stat(filepath.Join(evidence, "services", pod+".log")); err == nil {
				t.Errorf("suite exit %s: kept the log of %s, which no deploy goes through", exit, pod)
			}
		}
		if !strings.Contains(calls, "logs pod/loop-runtime-api-6f8-a --all-containers --prefix --timestamps --since-time=") {
			t.Errorf("suite exit %s: the API's log is not read from the run's start:\n%s", exit, calls)
		}
	}
}

func TestPreprodCapacity_AFailedRunFailsAndCleansUp(t *testing.T) {
	calls, _, out, _, err := preprodCapacity(t, []string{capacitySHA}, "SUITE_EXIT=1")
	if err == nil {
		t.Fatalf("a failed suite passed:\n%s", out)
	}
	if !strings.Contains(calls, "delete pod capacity-sql") {
		t.Errorf("the SQL pod stays:\n%s", calls)
	}
}
