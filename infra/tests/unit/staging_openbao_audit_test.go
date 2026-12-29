// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors
//
// How staging turns OpenBao's audit trail on and proves it (#553): infra/staging/openbao.sh
// replaces the server's pod when the StatefulSet changed, and
// infra/staging/openbao-audit-check.sh looks for a marker's read in Loki.

package unit

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// clusterStub is a directory of files the stub `kubectl`, `helmfile` and `curl` read and write:
// `calls` records what ran, and the rest is the state each test sets.
type clusterStub struct {
	t   *testing.T
	dir string
}

func newClusterStub(t *testing.T, commands map[string]string, state map[string]string) clusterStub {
	t.Helper()
	s := clusterStub{t: t, dir: t.TempDir()}
	if err := os.MkdirAll(filepath.Join(s.dir, "bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	for name, body := range commands {
		if err := os.WriteFile(filepath.Join(s.dir, "bin", name), []byte("#!/usr/bin/env bash\nset -euo pipefail\n"+body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	state["init.json"] = `{"root_token":"root-token-of-the-test"}`
	for name, content := range state {
		if err := os.WriteFile(filepath.Join(s.dir, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return s
}

func (s clusterStub) run(script string, env ...string) (string, error) {
	s.t.Helper()
	cmd := exec.Command("bash", filepath.Join("infra", "staging", script))
	cmd.Dir = repoRoot()
	cmd.Env = append(os.Environ(), "PATH="+filepath.Join(s.dir, "bin")+":"+os.Getenv("PATH"), "STUB="+s.dir,
		"OPENBAO_INIT_FILE="+filepath.Join(s.dir, "init.json"))
	cmd.Env = append(cmd.Env, env...)
	out, err := cmd.CombinedOutput()
	if strings.Contains(string(out), "root-token-of-the-test") {
		s.t.Errorf("%s printed the root token:\n%s", script, out)
	}
	return string(out), err
}

func (s clusterStub) calls() string {
	b, _ := os.ReadFile(filepath.Join(s.dir, "calls"))
	return string(b)
}

// rollCommands: a secrets cluster whose StatefulSet is at $STUB/revision with the claims
// $STUB/claims, and whose pod runs $STUB/pod. A deleted pod comes back at the StatefulSet's
// revision, sealed when $STUB/stays-sealed exists.
var rollCommands = map[string]string{
	"helmfile": `echo "helmfile $*" >>"$STUB/calls"
if [[ "$*" == *"name=openbao-init template"* ]]; then cat "$STUB/init-render" 2>/dev/null || echo "kind: Job"; exit 0; fi
if [[ "$*" == *"name=openbao sync"* ]]; then
  if [[ -s "$STUB/claims" && "$(<"$STUB/claims")" != *audit* ]]; then
    echo "StatefulSet.apps \"openbao\" is invalid: spec: Forbidden" >&2; exit 1
  fi
  echo "data audit " >"$STUB/claims"
fi
`,
	"kubectl": `[[ "$*" == *" get "* ]] || echo "kubectl $*" >>"$STUB/calls"
case "$*" in
  *"get configmap openbao-init-input"*) [[ ! -e "$STUB/init-recorded" ]] || cat "$STUB/init-recorded" ;;
  *"create configmap openbao-init-input"*) digest="$*"; digest="${digest##*--from-literal=digest=}"; digest="${digest%% *}"
    printf 'apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: openbao-init-input\ndata:\n  digest: %s\n' "$digest" ;;
  *"apply -f -"*) input=$(cat); [[ "$input" != *"name: openbao-init-input"* ]] || sed -n 's/^  digest: //p' <<<"$input" >"$STUB/init-recorded" ;;
  *"get statefulset openbao"*volumeClaimTemplates*) cat "$STUB/claims" ;;
  *"get statefulset openbao"*updateRevision*) cat "$STUB/revision" ;;
  *"get statefulset openbao"*) echo 1 ;;
  *"delete statefulset openbao --cascade=orphan"*) : >"$STUB/claims" ;;
  *"get pod openbao-0"*controller-revision-hash*) cat "$STUB/pod" ;;
  *"get pod openbao-0"*uid*) echo "uid-$(<"$STUB/pod")" ;;
  *"delete pod openbao-0"*) cp "$STUB/revision" "$STUB/pod"; [[ ! -e "$STUB/stays-sealed" ]] || echo true >"$STUB/sealed" ;;
  *"bao status -format=json"*) printf '{\n  "initialized": true,\n  "sealed": %s\n}\n' "$(<"$STUB/sealed")" ;;
  *"get secret loop-runtime-openbao-approle"*) echo "role secret" ;;
  *"get nodes"*) echo 10.40.0.9 ;;
  *"create secret"*) echo "kind: Secret" ;;
esac
`,
	// helm status openbao-init: the release's state, $STUB/init-status (deployed by default).
	"helm": `[[ "$*" == *"status openbao-init"* ]] || exit 1
printf '{"info":{"status":"%s"}}' "$(cat "$STUB/init-status" 2>/dev/null || echo deployed)"
`,
}

func runOpenBaoScript(t *testing.T, state map[string]string) (clusterStub, string, error) {
	t.Helper()
	// The cells' delivery identity off: infra/staging/cell-identity.sh has tests of its own.
	state["environment.yaml"] = "cellIdentity:\n  enabled: false\n"
	s := newClusterStub(t, rollCommands, state)
	out, err := s.run("openbao.sh", "CELL_IDENTITY_ENVIRONMENT_FILE="+filepath.Join(s.dir, "environment.yaml"), "OPENBAO_AWS_KMS_KEY_ID=key", "OPENBAO_SEAL_ACCESS_KEY_ID=id",
		"OPENBAO_SEAL_SECRET_ACCESS_KEY=secret", "OPENBAO_ROLL_TIMEOUT_SECONDS=2", "OPENBAO_ROLL_POLL_SECONDS=0.1")
	return s, out, err
}

func TestOpenBaoIsReplacedWhenItsStatefulSetGainsTheAuditVolume(t *testing.T) {
	s, out, err := runOpenBaoScript(t, map[string]string{"claims": "data ", "revision": "new", "pod": "old", "sealed": "false"})
	if err != nil {
		t.Fatalf("openbao.sh: %v\n%s", err, out)
	}
	calls := s.calls()
	orphan := strings.Index(calls, "delete statefulset openbao --cascade=orphan")
	sync := strings.Index(calls, "name=openbao sync")
	restart := strings.Index(calls, "delete pod openbao-0")
	if orphan < 0 || sync < orphan || restart < sync {
		t.Errorf("want the StatefulSet recreated around its pod, the sync, then the pod replaced; ran:\n%s", calls)
	}
}

func TestOpenBaoIsLeftRunningWhenNothingChanged(t *testing.T) {
	s, out, err := runOpenBaoScript(t, map[string]string{"claims": "data audit ", "revision": "same", "pod": "same", "sealed": "false"})
	if err != nil {
		t.Fatalf("openbao.sh: %v\n%s", err, out)
	}
	if calls := s.calls(); strings.Contains(calls, "kubectl --context secrets -n secrets-system delete") {
		t.Errorf("a deploy that changes nothing interrupts OpenBao:\n%s", calls)
	}
}

// openbao-init runs on every deploy, not only on a fresh vault, so what it provisions follows
// the commit deployed. The keys of the JWT mounts it makes come after it (a new cell's mount
// exists only once it ran), and after core's endpoints, so a cell that does not answer never
// leaves core's loop-runtime-api at OpenBao's old addresses.
func TestOpenBaoProvisioningRunsOnARunningVaultBeforeTheCellIdentityKeys(t *testing.T) {
	commands := map[string]string{}
	for name, body := range rollCommands {
		commands[name] = body
	}
	commands["helmfile"] = "echo \"stub-helmfile $*\" >&2\n" + rollCommands["helmfile"]
	state := map[string]string{"claims": "data audit ", "revision": "same", "pod": "same", "sealed": "false",
		"environment.yaml": "cellIdentity:\n  enabled: false\n"}
	s := newClusterStub(t, commands, state)
	out, err := s.run("openbao.sh", "CELL_IDENTITY_ENVIRONMENT_FILE="+filepath.Join(s.dir, "environment.yaml"),
		"OPENBAO_AWS_KMS_KEY_ID=key", "OPENBAO_SEAL_ACCESS_KEY_ID=id", "OPENBAO_SEAL_SECRET_ACCESS_KEY=secret",
		"OPENBAO_ROLL_TIMEOUT_SECONDS=2", "OPENBAO_ROLL_POLL_SECONDS=0.1")
	if err != nil {
		t.Fatalf("openbao.sh: %v\n%s", err, out)
	}
	initSync := strings.Index(out, "--selector name=openbao-init sync")
	coreEndpoints := strings.Index(out, "core secrets-system/openbao points at")
	keys := strings.Index(out, "staging-cell-identity: cellIdentity is off")
	if initSync < 0 || coreEndpoints < 0 || keys < 0 {
		t.Fatalf("want openbao-init synced, core's endpoints written and cell-identity.sh run; got:\n%s", out)
	}
	if !(initSync < keys && coreEndpoints < keys) {
		t.Errorf("cell-identity.sh runs before openbao-init's sync or before core's endpoints:\n%s", out)
	}
}

func TestOpenBaoThatStaysSealedFailsTheDeployWithTheWayBack(t *testing.T) {
	_, out, err := runOpenBaoScript(t, map[string]string{
		"claims": "data audit ", "revision": "new", "pod": "old", "sealed": "false", "stays-sealed": "",
	})
	if err == nil {
		t.Fatalf("openbao.sh succeeded with a sealed vault:\n%s", out)
	}
	if !strings.Contains(out, "helm -n secrets-system rollback openbao") {
		t.Errorf("the failure does not say how to go back:\n%s", out)
	}
}

// auditCheckCommands: an OpenBao whose audit file is $STUB/file and a Loki that holds
// $STUB/loki. A read appends its entry to both, and the value too when $STUB/log-raw exists.
var auditCheckCommands = map[string]string{
	"kubectl": `case "$*" in
  *"bao kv put"*) value="${*: -1}"; printf '%s' "${value#value=}" >"$STUB/value" ;;
  *"bao kv get"*)
    entry='{"type":"response","request":{"operation":"read","path":"secret/data/audit-check/marker"},"response":{"value":"hmac-sha256:ab"}}'
    [[ ! -e "$STUB/log-raw" ]] || entry+=" $(<"$STUB/value")"
    echo "$entry" >>"$STUB/file"
    [[ -e "$STUB/not-shipped" ]] || echo "$entry" >>"$STUB/loki"
    cat "$STUB/value" ;;
  *"sh -c"*) grep -cF -- "${*: -1}" "$STUB/file" || true ;;
  *wget*)
    [[ ! -e "$STUB/loki-down" ]] || exit 1
    touch "$STUB/loki"
    if [[ "$*" == *"$(<"$STUB/value")"* ]]; then found=$(grep -F "$(<"$STUB/value")" "$STUB/loki" || true); else found=$(cat "$STUB/loki"); fi
    jq -n --arg line "$found" '{data: {result: (if $line == "" then [] else [{values: [["1", $line]]}] end)}}' ;;
esac
`,
	"curl": `if [[ -e "$STUB/no-metrics" ]]; then echo '{"data":{"result":[]}}'; else echo '{"data":{"result":[1]}}'; fi
`,
}

func TestOpenBaoAuditCheck(t *testing.T) {
	for name, tc := range map[string]struct {
		state string
		want  string // in the output of a failing run; empty for a passing one
	}{
		"the trail is in both places and the value in neither": {},
		"the value is logged in clear":                         {"log-raw", "is in Loki in clear"},
		"the trail does not reach Loki":                        {"not-shipped", "in Loki did not appear"},
		"Loki does not answer":                                 {"loki-down", "in Loki did not appear"},
		"the metrics store has no audit counters":              {"no-metrics", "in the metrics store did not appear"},
	} {
		t.Run(name, func(t *testing.T) {
			state := map[string]string{}
			if tc.state != "" {
				state[tc.state] = ""
			}
			s := newClusterStub(t, auditCheckCommands, state)
			out, err := s.run("openbao-audit-check.sh", "OPENBAO_AUDIT_CHECK_TIMEOUT_SECONDS=1", "OPENBAO_AUDIT_CHECK_POLL_SECONDS=0.2")
			if tc.want == "" && err != nil {
				t.Errorf("the check failed on a working trail: %v\n%s", err, out)
			}
			if tc.want != "" && (err == nil || !strings.Contains(out, tc.want)) {
				t.Errorf("want a failure saying %q, got %v:\n%s", tc.want, err, out)
			}
		})
	}
}

// openbao-init's Job is a post-upgrade hook, and a sync upgrades the release every time, so
// every staging deploy ran it and waited for it: 37 s on 88ce4e4 (2026-12-28) for a commit that
// changed nothing it renders. It runs when what the release renders differs from what its last
// good run rendered, or when that run did not leave the release deployed (#1856).
func runOpenBaoInit(t *testing.T, state map[string]string) (clusterStub, string) {
	t.Helper()
	state["claims"], state["revision"], state["pod"], state["sealed"] = "data audit ", "same", "same", "false"
	state["environment.yaml"] = "cellIdentity:\n  enabled: false\n"
	s := newClusterStub(t, rollCommands, state)
	out, err := s.run("openbao.sh", "CELL_IDENTITY_ENVIRONMENT_FILE="+filepath.Join(s.dir, "environment.yaml"), "OPENBAO_AWS_KMS_KEY_ID=key",
		"OPENBAO_SEAL_ACCESS_KEY_ID=id", "OPENBAO_SEAL_SECRET_ACCESS_KEY=secret", "OPENBAO_ROLL_TIMEOUT_SECONDS=2", "OPENBAO_ROLL_POLL_SECONDS=0.1")
	if err != nil {
		t.Fatalf("openbao.sh: %v\n%s", err, out)
	}
	return s, out
}

func recordedInit(t *testing.T, s clusterStub) string {
	t.Helper()
	b, _ := os.ReadFile(filepath.Join(s.dir, "init-recorded"))
	return strings.TrimSpace(string(b))
}

func TestOpenBaoInitRunsAndRecordsWhatItRenderedOnAFreshCluster(t *testing.T) {
	s, _ := runOpenBaoInit(t, map[string]string{"init-render": "kind: Job\nimage: openbao:2.5.4\n"})
	if !strings.Contains(s.calls(), "--selector name=openbao-init sync") {
		t.Fatalf("a cluster with no record of openbao-init did not run it:\n%s", s.calls())
	}
	if recordedInit(t, s) == "" {
		t.Error("openbao-init ran and nothing recorded what it rendered")
	}
}

func TestOpenBaoInitIsNotRunAgainWhenWhatItRendersDidNotChange(t *testing.T) {
	first, _ := runOpenBaoInit(t, map[string]string{"init-render": "kind: Job\nimage: openbao:2.5.4\n"})
	s, out := runOpenBaoInit(t, map[string]string{"init-render": "kind: Job\nimage: openbao:2.5.4\n", "init-recorded": recordedInit(t, first)})
	if strings.Contains(s.calls(), "--selector name=openbao-init sync") {
		t.Errorf("openbao-init ran again for the same rendered release:\n%s", s.calls())
	}
	if !strings.Contains(out, "openbao-init renders what its last run did") {
		t.Errorf("the skipped run is not said in the log:\n%s", out)
	}
}

func TestOpenBaoInitRunsWhenWhatItRendersChanged(t *testing.T) {
	first, _ := runOpenBaoInit(t, map[string]string{"init-render": "kind: Job\nimage: openbao:2.5.4\n"})
	before := recordedInit(t, first)
	s, _ := runOpenBaoInit(t, map[string]string{"init-render": "kind: Job\nimage: openbao:2.5.5\n", "init-recorded": before})
	if !strings.Contains(s.calls(), "--selector name=openbao-init sync") {
		t.Fatalf("openbao-init did not run for a changed release:\n%s", s.calls())
	}
	if after := recordedInit(t, s); after == before || after == "" {
		t.Errorf("the record still holds the previous render (%q), want the new one", after)
	}
}

func TestOpenBaoInitRunsAgainWhenItsLastRunDidNotEndDeployed(t *testing.T) {
	first, _ := runOpenBaoInit(t, map[string]string{"init-render": "kind: Job\n"})
	s, _ := runOpenBaoInit(t, map[string]string{"init-render": "kind: Job\n", "init-recorded": recordedInit(t, first), "init-status": "failed"})
	if !strings.Contains(s.calls(), "--selector name=openbao-init sync") {
		t.Errorf("a release left failed was not run again:\n%s", s.calls())
	}
}
