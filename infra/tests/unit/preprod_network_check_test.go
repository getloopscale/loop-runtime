// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package unit

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// infra/preprod/network-check.sh opens the paths between clusters that nothing else reports
// when they are shut: a Promtail that cannot push only logs it. The stand-in kubectl runs each
// probe pod with what WORLD says the path does, and ends it with exit code 0 for open and 1 for
// closed. An attached run (`run -i`) behaves as on preprod on 2026-12-16 (#648): the pod ends
// before the attach, kubectl falls back to streaming its logs and prints them twice.
func runNetworkCheck(t *testing.T, env ...string) (string, error) {
	out, _, err := runNetworkCheckWithPods(t, env...)
	return out, err
}

// runNetworkCheckWithPods also returns the probe pods created and those deleted.
func runNetworkCheckWithPods(t *testing.T, env ...string) (string, [2][]string, error) {
	t.Helper()
	bin, pods := t.TempDir(), t.TempDir()
	stub := networkProbeStub + `
world() {
  case "$*" in
    "--context secrets "*loki.example.com*) printf '%s' "${LOKI:-open}" ;;
    "--context secrets "*store.example.com*) printf '%s' "${STORE:-open}" ;;
    "--context core "*"openbao.secrets-system.svc.cluster.local 8200"*) printf '%s' "${CORE:-open}" ;;
    "--context cell-"*"10.50.140.7 30200"*) printf '%s' "${CELL-closed}" ;;
    *) echo "unexpected probe: kubectl $*" >&2; exit 2 ;;
  esac
}
case "$*" in
  *"get ingress loki-internal"*) printf loki.example.com ;;
  *"get ingress metrics-store-internal"*) printf store.example.com ;;
  *"get nodes"*) printf '10.50.140.7' ;;
  *) probe_pod "$@" || { echo "unexpected: kubectl $*" >&2; exit 2; } ;;
esac
`
	if err := os.WriteFile(filepath.Join(bin, "kubectl"), []byte(stub), 0o755); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("bash", filepath.Join(repoRoot(), "infra", "preprod", "network-check.sh"))
	cmd.Env = append(os.Environ(), "PATH="+bin+":"+os.Getenv("PATH"), "PODS="+pods, "NETWORK_CHECK_ATTEMPTS=2",
		"NETWORK_CHECK_PAUSE_SECONDS=0", "NETWORK_CHECK_POD_POLLS=2", "NETWORK_CHECK_POD_POLL_SECONDS=0")
	cmd.Env = append(cmd.Env, env...)
	out, err := cmd.CombinedOutput()
	var created [2][]string
	for i, name := range []string{"created", "deleted"} {
		if b, readErr := os.ReadFile(filepath.Join(pods, name)); readErr == nil {
			created[i] = strings.Fields(string(b))
		}
	}
	return string(out), created, err
}

// networkProbeStub is the part of a stand-in kubectl that runs probe pods. probe_pod answers
// for a probe pod's run, get and delete, and returns 1 for any other call; the stub defines
// world, which prints "open", "closed" or nothing (the pod never ends) for a run's arguments.
const networkProbeStub = `#!/usr/bin/env bash
pod_name() { local prev=""; for a in "$@"; do [[ "$prev" != run && "$prev" != pod ]] || { printf '%s' "$a"; return; }; prev="$a"; done; }
probe_pod() {
  local name; name="$(pod_name "$@")"
  [[ "$name" == network-check-* ]] || return 1
  case "$*" in
    *" run "*" -i"*|*" run "*" --rm"*)
      echo "warning: couldn't attach to pod/$name, falling back to streaming logs: unable to upgrade connection: container $name not found" >&2
      local said; said="$(world "$@")"; printf '%s%s' "$said" "$said" ;;
    *" run "*)
      echo "$name" >> "$PODS/created"
      case "$(world "$@")" in open) echo 0 ;; closed) echo 1 ;; *) echo ;; esac > "$PODS/$name"
      echo "pod/$name created" ;;
    *" get pod "*) cat "$PODS/$name" ;;
    *" delete pod "*) echo "$name" >> "$PODS/deleted" ;;
    *) return 1 ;;
  esac
}
`

func TestPreprodNetworkCheckPassesWhenThePathsAreAsDesigned(t *testing.T) {
	out, pods, err := runNetworkCheckWithPods(t)
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	// Each path reads the exit code of a pod of its own, and every pod is deleted after.
	if len(pods[0]) != 5 || !slices.Equal(pods[0], pods[1]) {
		t.Errorf("created %v, deleted %v: want five probe pods, each deleted\n%s", pods[0], pods[1], out)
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
