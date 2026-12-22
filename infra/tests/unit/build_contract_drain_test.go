// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopScale Authors

package unit

import (
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// drain runs build-contract-drain.sh against a build cluster whose clone template has the
// contract label installed ("" for none, "missing" for no template), whose argo namespace
// read answers argo ("" for present), and that still runs a build of another contract for
// the first running polls. It returns the kubectl calls in order.
func drain(t *testing.T, installed, argo string, running, polls int) (calls []string, out string, err error) {
	t.Helper()
	dir := t.TempDir()
	log := filepath.Join(dir, "calls")
	kubectl := `#!/usr/bin/env bash
all="$*"; echo "$all" >> "$CALLS"
case "$all" in
  *"get namespace argo"*) [[ -z "$ARGO" ]] || { echo "$ARGO" >&2; exit 1; }; echo namespace/argo ;;
  *"get clusterworkflowtemplate loop-runtime-clone"*)
    case "$INSTALLED" in
      missing) echo 'Error from server (NotFound): clusterworkflowtemplates.argoproj.io "loop-runtime-clone" not found' >&2; exit 1 ;;
      unreadable) echo 'Unable to connect to the server' >&2; exit 1 ;;
      "") echo '{"metadata":{"labels":{}}}' ;;
      *) printf '{"metadata":{"labels":{"runtime.getloopscale.com/build-contract":"%s"}}}' "$INSTALLED" ;;
    esac ;;
  *"apply -f -"*) cat > "$DIR/applied" ;;
  *"get workflows"*) n=$(wc -l < "$DIR/polls" 2>/dev/null || echo 0); echo poll >> "$DIR/polls"
    [[ "$n" -ge "$RUNNING" ]] || echo workflow.argoproj.io/old-build ;;
esac
`
	if err := os.WriteFile(filepath.Join(dir, "kubectl"), []byte(kubectl), 0o755); err != nil { //nolint:gosec // an executable stand-in
		t.Fatal(err)
	}
	cmd := exec.Command("bash", filepath.Join(repoRoot(), "infra", "helmfile", "scripts", "build-contract-drain.sh"), "build")
	cmd.Env = append(os.Environ(), "PATH="+dir+":"+os.Getenv("PATH"), "CALLS="+log, "DIR="+dir, "ARGO="+argo,
		"INSTALLED="+installed, "RUNNING="+itoa(running), "BUILD_CONTRACT_DRAIN_POLLS="+itoa(polls), "BUILD_CONTRACT_DRAIN_PAUSE_SECONDS=0")
	b, err := cmd.CombinedOutput()
	raw, _ := os.ReadFile(log) //nolint:gosec // inside the test's directory
	if s := strings.TrimSpace(string(raw)); s != "" {
		calls = strings.Split(s, "\n")
	}
	applied, _ := os.ReadFile(filepath.Join(dir, "applied")) //nolint:gosec // inside the test's directory
	if len(applied) > 0 && !strings.Contains(string(applied), "name: loop-runtime-build-contract") {
		t.Fatalf("the drain applied something else than the policy:\n%s", applied)
	}
	return calls, string(b), err
}

func itoa(n int) string { return strconv.Itoa(n) }

func indexOf(calls []string, part string) int {
	for i, c := range calls {
		if strings.Contains(c, part) {
			return i
		}
	}
	return -1
}

// With templates of the chart's contract nothing is applied and nothing waits; with
// templates of another one, or with none, the policy goes in first, then the drain waits
// until no build of another contract runs; and with builds that do not end it fails and
// leaves the policy in place.
func TestTheBuildContractDrain(t *testing.T) {
	t.Run("templates of the chart's contract", func(t *testing.T) {
		calls, out, err := drain(t, "2", "", 0, 3)
		if err != nil || indexOf(calls, "apply") >= 0 || indexOf(calls, "get workflows") >= 0 {
			t.Fatalf("err %v, calls %v\n%s", err, calls, out)
		}
	})
	t.Run("no build release", func(t *testing.T) {
		calls, out, err := drain(t, "1", `Error from server (NotFound): namespaces "argo" not found`, 0, 3)
		if err != nil || indexOf(calls, "apply") >= 0 {
			t.Fatalf("err %v, calls %v\n%s", err, calls, out)
		}
	})
	for name, installed := range map[string]string{"templates of contract 1": "1", "templates with no contract": "", "no clone template": "missing"} {
		t.Run(name, func(t *testing.T) {
			calls, out, err := drain(t, installed, "", 2, 5)
			if err != nil {
				t.Fatalf("the drain failed: %v\n%s", err, out)
			}
			apply, wait := indexOf(calls, "apply -f -"), indexOf(calls, "get workflows")
			if apply < 0 || wait < apply {
				t.Fatalf("the policy at %d, the first wait at %d: %v", apply, wait, calls)
			}
			if indexOf(calls, "meta.helm.sh/release-name=loop-runtime-build-cwts") < 0 {
				t.Fatalf("the policy was not handed to the release: %v", calls)
			}
			polls := 0
			for _, c := range calls {
				if strings.Contains(c, "get workflows") {
					polls++
					for _, want := range []string{"runtime.getloopscale.com/build-id", "runtime.getloopscale.com/build-contract!=2", "workflows.argoproj.io/completed!=true"} {
						if !strings.Contains(c, want) {
							t.Fatalf("the wait does not select %s: %s", want, c)
						}
					}
				}
			}
			if polls != 3 {
				t.Fatalf("the drain polled %d times, want until the two running builds ended (3): %v", polls, calls)
			}
		})
	}
	t.Run("builds that do not end", func(t *testing.T) {
		calls, out, err := drain(t, "1", "", 9, 3)
		if err == nil || !strings.Contains(out, "old-build") {
			t.Fatalf("the drain passed with builds still running: %v\n%s", err, out)
		}
		if indexOf(calls, "apply -f -") < 0 {
			t.Fatalf("the policy was not applied: %v", calls)
		}
	})
	t.Run("a cluster that cannot be read", func(t *testing.T) {
		if _, out, err := drain(t, "unreadable", "", 0, 3); err == nil {
			t.Fatalf("the drain passed without reading the templates:\n%s", out)
		}
	})
}
