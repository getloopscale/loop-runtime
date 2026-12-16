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

// infra/preprod/network-check.sh opens the paths between clusters that nothing else reports
// when they are shut: a Promtail that cannot push only logs it. The stand-in kubectl answers
// for each probe pod with what WORLD says the path does.
func runNetworkCheck(t *testing.T, env ...string) (string, error) {
	t.Helper()
	bin := t.TempDir()
	stub := `#!/usr/bin/env bash
case "$*" in
  *"get ingress loki-internal"*) printf loki.example.com ;;
  *"get ingress metrics-store-internal"*) printf store.example.com ;;
  *"get nodes"*) printf '10.50.140.7' ;;
  "--context secrets "*" run "*loki.example.com*) printf '%s' "${LOKI:-open}" ;;
  "--context secrets "*" run "*store.example.com*) printf '%s' "${STORE:-open}" ;;
  "--context core "*" run "*"openbao.secrets-system.svc.cluster.local 8200"*) printf '%s' "${CORE:-open}" ;;
  "--context cell-"*" run "*"10.50.140.7 30200"*) printf '%s' "${CELL-closed}" ;;
  *) echo "unexpected: kubectl $*" >&2; exit 2 ;;
esac
`
	if err := os.WriteFile(filepath.Join(bin, "kubectl"), []byte(stub), 0o755); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("bash", filepath.Join(repoRoot(), "infra", "preprod", "network-check.sh"))
	cmd.Env = append(os.Environ(), "PATH="+bin+":"+os.Getenv("PATH"), "NETWORK_CHECK_ATTEMPTS=2", "NETWORK_CHECK_PAUSE_SECONDS=0")
	cmd.Env = append(cmd.Env, env...)
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func TestPreprodNetworkCheckPassesWhenThePathsAreAsDesigned(t *testing.T) {
	if out, err := runNetworkCheck(t); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
}

func TestPreprodNetworkCheckNamesEveryWrongPath(t *testing.T) {
	for name, tc := range map[string]struct {
		env  []string
		says []string
	}{
		"the secrets cluster cannot push logs or metrics": {[]string{"LOKI=closed", "STORE=closed"}, []string{"secrets to Loki", "secrets to the metrics store"}},
		"core cannot reach OpenBao":                       {[]string{"CORE=closed"}, []string{"core to OpenBao"}},
		"a cell reaches OpenBao":                          {[]string{"CELL=open"}, []string{"cell-0 to OpenBao", "cell-1 to OpenBao"}},
		// A pod that never ran is not a path that is shut.
		"the cell's probe does not run": {[]string{"CELL="}, []string{"cell-0 to OpenBao"}},
	} {
		t.Run(name, func(t *testing.T) {
			out, err := runNetworkCheck(t, tc.env...)
			if err == nil {
				t.Fatalf("the check passed:\n%s", out)
			}
			for _, want := range tc.says {
				if !strings.Contains(out, want) {
					t.Errorf("the failure does not name %q:\n%s", want, out)
				}
			}
		})
	}
}

// The platform phase ends with the check: its last syncs are what uses those paths.
func TestPreprodSyncFailsWhenAClusterCannotReachAnother(t *testing.T) {
	if _, out, err := preprodSync(t, "platform", "role secret"); err != nil || !strings.Contains(out, "core to OpenBao: open") {
		t.Errorf("err = %v; the platform phase does not check the paths:\n%s", err, out)
	}
	t.Setenv("PROBE", "closed")
	if _, out, err := preprodSync(t, "platform", "role secret"); err == nil {
		t.Errorf("the platform phase passed with the paths shut:\n%s", out)
	}
}
