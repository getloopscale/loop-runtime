// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package unit

import (
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// infra/tests/livetest/dogfood/preflight.sh check T0.6 reads the allow-ingress-traefik
// NetworkPolicy of the e2e tenant's namespaces. It once probed the namespace
// loop-runtime-tn-e2etest-production, a name no deploy creates (pkg/naming composes
// loop-runtime-<tenant>-<project>-<environment>), so it skipped on every run (#1429). It must
// find the tenant's namespaces by the runtime.getloopscale.com/tenant label the operators set.

// preflightFunction returns the shell source of one function of preflight.sh. The script runs
// its checks at the top level, so the test runs the function on its own.
func preflightFunction(t *testing.T, name string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(repoRoot(), "infra/tests/livetest/dogfood/preflight.sh"))
	if err != nil {
		t.Fatal(err)
	}
	body := regexp.MustCompile(`(?ms)^` + regexp.QuoteMeta(name) + `\(\) \{\n.*?^\}\n`).FindString(string(data))
	if body == "" {
		t.Fatalf("preflight.sh defines no function %s", name)
	}
	return body
}

// runNetworkPolicyCheck runs check_networkpolicy_traefik_target against a fake kubectl. The
// fake lists `namespaces` for the e2e tenant's label selector, answers any other namespace
// query with an error, and returns `target` as the policy's ingress namespace. It returns
// what the check recorded and every kubectl call.
func runNetworkPolicyCheck(t *testing.T, namespaces, target string) (string, string) {
	t.Helper()
	dir := t.TempDir()
	calls := filepath.Join(dir, "calls")
	kubectl := `#!/usr/bin/env bash
echo "$*" >> ` + calls + `
case "$*" in
  *"get ns -l runtime.getloopscale.com/tenant=tn-e2etest -o name"*) printf '%s' "$FAKE_NAMESPACES"; exit 0 ;;
  *"get networkpolicy allow-ingress-traefik"*) printf '%s' "$FAKE_TARGET"; exit 0 ;;
esac
echo "Error from server (NotFound)" >&2
exit 1
`
	if err := os.WriteFile(filepath.Join(dir, "kubectl"), []byte(kubectl), 0o755); err != nil {
		t.Fatal(err)
	}
	script := "set -euo pipefail\nWORKLOAD_CTX=k3d-loop-runtime-cell-0\n" +
		"record() { echo \"$1 $2 $3\"; }\n" +
		preflightFunction(t, "check_networkpolicy_traefik_target") +
		"check_networkpolicy_traefik_target\n"
	cmd := exec.Command("bash", "-c", script)
	cmd.Env = append(os.Environ(), "PATH="+dir+":"+os.Getenv("PATH"), "FAKE_NAMESPACES="+namespaces, "FAKE_TARGET="+target)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("check_networkpolicy_traefik_target: %v\n%s", err, out)
	}
	log, _ := os.ReadFile(calls)
	return strings.TrimSpace(string(out)), string(log)
}

func TestPreflightNetworkPolicyCheckFindsTenantNamespacesByLabel(t *testing.T) {
	recorded, calls := runNetworkPolicyCheck(t, "namespace/loop-runtime-tn-e2etest-demo-production\n", "traefik")
	if !strings.HasPrefix(recorded, "T0.6 PASS") {
		t.Fatalf("a namespace labelled for tn-e2etest with a policy on traefik: recorded %q, want T0.6 PASS\nkubectl calls:\n%s", recorded, calls)
	}
	if !strings.Contains(calls, "-n loop-runtime-tn-e2etest-demo-production get networkpolicy allow-ingress-traefik") {
		t.Errorf("the check did not read the policy of the labelled namespace:\n%s", calls)
	}
	if strings.Contains(calls, "loop-runtime-tn-e2etest-production") {
		t.Errorf("the check still spells the namespace loop-runtime-tn-e2etest-production by hand:\n%s", calls)
	}
}

func TestPreflightNetworkPolicyCheckFailsOnAPolicyThatTargetsAnotherNamespace(t *testing.T) {
	recorded, calls := runNetworkPolicyCheck(t, "namespace/loop-runtime-tn-e2etest-demo-production\n", "loop-runtime-system")
	if !strings.HasPrefix(recorded, "T0.6 FAIL") {
		t.Fatalf("a policy on loop-runtime-system: recorded %q, want T0.6 FAIL\nkubectl calls:\n%s", recorded, calls)
	}
}

// Every namespace of the tenant is checked: one regressed policy among several fails the check.
func TestPreflightNetworkPolicyCheckReadsEveryTenantNamespace(t *testing.T) {
	recorded, calls := runNetworkPolicyCheck(t, "namespace/loop-runtime-tn-e2etest-a-production\nnamespace/loop-runtime-tn-e2etest-b-staging\n", "traefik")
	if !strings.HasPrefix(recorded, "T0.6 PASS") {
		t.Fatalf("recorded %q, want T0.6 PASS\nkubectl calls:\n%s", recorded, calls)
	}
	for _, ns := range []string{"loop-runtime-tn-e2etest-a-production", "loop-runtime-tn-e2etest-b-staging"} {
		if !strings.Contains(calls, "-n "+ns+" get networkpolicy") {
			t.Errorf("the check did not read the policy of %s:\n%s", ns, calls)
		}
	}
}

func TestPreflightNetworkPolicyCheckSkipsWithoutATenantNamespace(t *testing.T) {
	recorded, calls := runNetworkPolicyCheck(t, "", "traefik")
	if !strings.HasPrefix(recorded, "T0.6 SKIP") {
		t.Fatalf("no namespace labelled for tn-e2etest: recorded %q, want T0.6 SKIP\nkubectl calls:\n%s", recorded, calls)
	}
}
