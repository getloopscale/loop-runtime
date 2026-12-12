// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package unit

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// infra/staging/rollout-check.sh fails a staging deploy whose Deployments did not become
// ready. On 2026-12-10 the loopprompt pod of f10c138 sat in ImagePullBackOff for about
// 40 minutes while staging/deploy and staging/validate were green: its release does not
// wait, and nothing else looked at the rollout (#431).

// fakeRolloutKubectl answers as kubectl would for the clusters described under dir:
//
//	<dir>/<context>/deployments.json  what `get deployments -A -o json` prints
//	<dir>/<context>/stuck/<ns>.<name> present: `rollout status` of that Deployment times out
//	<dir>/<context>/pods/<ns>.json    what `get pods -n <ns> ... -o json` prints
//	<dir>/<context>/now/<ns>.<name>   what `get deployment <name> -n <ns> -o json` prints;
//	                                  without it, the Deployment as deployments.json lists it
//
// Every call is appended, one line of arguments each, to <dir>/calls.
const fakeRolloutKubectl = `#!/usr/bin/env bash
echo "$*" >> "$FAKE_KUBE_DIR/calls"
ctx="" ns=""
args=("$@")
for (( i = 0; i < ${#args[@]}; i++ )); do
  case "${args[i]}" in
    --context) ctx="${args[i+1]}" ;;
    -n) ns="${args[i+1]}" ;;
  esac
done
dir="$FAKE_KUBE_DIR/$ctx"
case " $* " in
  *" get deployments -A -o json "*) cat "$dir/deployments.json" ;;
  *" rollout status deployment/"*)
    name=$(sed -E 's|.*deployment/([^ ]+).*|\1|' <<<"$*")
    if [[ -e "$dir/stuck/$ns.$name" ]]; then
      echo "error: timed out waiting for the condition" >&2
      exit 1
    fi
    echo "deployment \"$name\" successfully rolled out" ;;
  *" get pods "*) cat "$dir/pods/$ns.json" 2>/dev/null || echo '{"items":[]}' ;;
  *" get deployment "*)
    name=$(sed -E 's|.* get deployment ([^ ]+).*|\1|' <<<"$*")
    if [[ -e "$dir/now/$ns.$name" ]]; then cat "$dir/now/$ns.$name"
    else jq -c --arg ns "$ns" --arg name "$name" '.items[] | select(.metadata.namespace == $ns and .metadata.name == $name)' "$dir/deployments.json"; fi ;;
  *) echo "fake kubectl: unexpected $*" >&2; exit 2 ;;
esac
`

type rolloutHarness struct {
	t   *testing.T
	dir string
}

func newRolloutHarness(t *testing.T, contexts ...string) *rolloutHarness {
	t.Helper()
	if _, err := exec.LookPath("jq"); err != nil {
		t.Fatalf("infra/staging/rollout-check.sh needs jq on PATH: %v", err)
	}
	h := &rolloutHarness{t: t, dir: t.TempDir()}
	bin := filepath.Join(h.dir, "bin")
	if err := os.MkdirAll(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bin, "kubectl"), []byte(fakeRolloutKubectl), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, ctx := range contexts {
		h.write(ctx+"/deployments.json", `{"items":[]}`)
	}
	return h
}

func (h *rolloutHarness) write(path, content string) {
	h.t.Helper()
	full := filepath.Join(h.dir, path)
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		h.t.Fatal(err)
	}
	if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
		h.t.Fatal(err)
	}
}

// deployment is one Deployment as `get deployments -o json` lists it. helmRelease empty:
// no Helm release owns it (an operator or Argo CD made it).
func deployment(ns, name, helmRelease string) string {
	annotations := `{}`
	if helmRelease != "" {
		annotations = fmt.Sprintf(`{"meta.helm.sh/release-name":%q,"meta.helm.sh/release-namespace":%q}`, helmRelease, ns)
	}
	return fmt.Sprintf(`{"metadata":{"namespace":%q,"name":%q,"annotations":%s},
  "spec":{"replicas":1,"selector":{"matchLabels":{"app.kubernetes.io/name":%q}}},
  "status":{"conditions":[{"type":"Progressing","status":"False","reason":"ProgressDeadlineExceeded","message":"ReplicaSet has timed out progressing."}]}}`,
		ns, name, annotations, name)
}

func (h *rolloutHarness) deployments(ctx string, items ...string) {
	h.write(ctx+"/deployments.json", `{"items":[`+strings.Join(items, ",")+`]}`)
}

func (h *rolloutHarness) stuck(ctx, ns, name string) {
	h.write(ctx+"/stuck/"+ns+"."+name, "")
}

// readyNow makes `get deployment` answer that the Deployment has every replica updated and
// available, whatever its Progressing condition still says.
func (h *rolloutHarness) readyNow(ctx, ns, name string) {
	h.write(ctx+"/now/"+ns+"."+name, fmt.Sprintf(`{"metadata":{"namespace":%q,"name":%q,"generation":2},
  "spec":{"replicas":2},
  "status":{"observedGeneration":2,"replicas":2,"updatedReplicas":2,"readyReplicas":2,"availableReplicas":2,
    "conditions":[{"type":"Progressing","status":"False","reason":"ProgressDeadlineExceeded"}]}}`, ns, name))
}

func (h *rolloutHarness) run(timeout string, contexts ...string) (string, error) {
	h.t.Helper()
	cmd := exec.Command("bash", append([]string{filepath.Join(repoRoot(), "infra/staging/rollout-check.sh")}, contexts...)...)
	cmd.Env = append(os.Environ(),
		"PATH="+filepath.Join(h.dir, "bin")+":"+os.Getenv("PATH"),
		"FAKE_KUBE_DIR="+h.dir,
		"ROLLOUT_CHECK_TIMEOUT_SECONDS="+timeout,
		"ROLLOUT_CHECK_POLL_SECONDS=1",
	)
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func (h *rolloutHarness) calls() []string {
	h.t.Helper()
	data, err := os.ReadFile(filepath.Join(h.dir, "calls"))
	if err != nil {
		h.t.Fatal(err)
	}
	return strings.Split(strings.TrimSpace(string(data)), "\n")
}

func (h *rolloutHarness) rolloutCalls() []string {
	var rollouts []string
	for _, call := range h.calls() {
		if strings.Contains(call, " rollout status ") {
			rollouts = append(rollouts, call)
		}
	}
	return rollouts
}

func TestRolloutCheckNamesTheStuckDeploymentAndItsPodReason(t *testing.T) {
	h := newRolloutHarness(t, "core")
	h.deployments("core",
		deployment("loop-runtime-system", "loop-runtime-api", "loop-runtime-api"),
		deployment("loop-runtime-data-plane", "loopprompt", "loopprompt"))
	h.stuck("core", "loop-runtime-data-plane", "loopprompt")
	// The new pod waits on its image; the old one still serves the previous build.
	h.write("core/pods/loop-runtime-data-plane.json", `{"items":[
  {"metadata":{"name":"loopprompt-74d9ffd67d-f5dw7"},"status":{"phase":"Pending",
    "conditions":[{"type":"Ready","status":"False"}],
    "containerStatuses":[{"name":"loopprompt","ready":false,"state":{"waiting":{"reason":"ImagePullBackOff","message":"Back-off pulling image \"ghcr.io/getloopscale/loopprompt:develop-b95139a\""}}}]}},
  {"metadata":{"name":"loopprompt-5c9f8d7b6-old"},"status":{"phase":"Running",
    "conditions":[{"type":"Ready","status":"True"}],
    "containerStatuses":[{"name":"loopprompt","ready":true,"state":{"running":{}}}]}}]}`)

	out, err := h.run("2", "core")

	if err == nil {
		t.Fatalf("a Deployment stuck on ImagePullBackOff passed the check:\n%s", out)
	}
	want := "rollout-check: core/loop-runtime-data-plane/loopprompt not ready: pod loopprompt-74d9ffd67d-f5dw7 ImagePullBackOff"
	if !strings.Contains(out, want) {
		t.Errorf("the failure does not name the Deployment and the pod reason; want a line with\n%s\ngot:\n%s", want, out)
	}
	if strings.Contains(out, "loopprompt-5c9f8d7b6-old") {
		t.Errorf("the ready pod of the previous ReplicaSet was reported as a reason:\n%s", out)
	}
	if strings.Contains(out, "loop-runtime-api not ready") {
		t.Errorf("a Deployment that rolled out was reported:\n%s", out)
	}
	var askedBySelector bool
	for _, call := range h.calls() {
		if strings.Contains(call, "get pods") && strings.Contains(call, "-l app.kubernetes.io/name=loopprompt") {
			askedBySelector = true
		}
	}
	if !askedBySelector {
		t.Errorf("the pods were not listed by the Deployment's selector: %v", h.calls())
	}
}

// A Deployment with no pod at all (a quota, a missing ServiceAccount) still names a reason:
// the Deployment's own failing condition.
// On a cluster built from nothing the operators' pods wait more than ten minutes for the
// loop-runtime-cluster-kubeconfigs Secret the bootstrap writes near the end of the task.
// The Deployment is marked ProgressDeadlineExceeded, `rollout status` gives up at once,
// and the pods become ready a minute later. The rebuild of 2026-12-11 failed on exactly
// that (#435), so the check judges the replicas, not the condition.
func TestRolloutCheckPassesADeploymentWhoseReplicasBecameReadyAfterItsProgressDeadline(t *testing.T) {
	h := newRolloutHarness(t, "core")
	h.deployments("core", deployment("loop-runtime-system", "loop-runtime-app-operator", "loop-runtime-app-operator"))
	h.stuck("core", "loop-runtime-system", "loop-runtime-app-operator")
	h.readyNow("core", "loop-runtime-system", "loop-runtime-app-operator")

	out, err := h.run("30", "core")

	if err != nil {
		t.Fatalf("a Deployment with every replica available failed the check: %v\n%s", err, out)
	}
}

func TestRolloutCheckFallsBackToTheDeploymentConditionWhenNoPodExists(t *testing.T) {
	h := newRolloutHarness(t, "cell-0")
	h.deployments("cell-0", deployment("loop-runtime-system", "loop-runtime-broker", "loop-runtime-broker"))
	h.stuck("cell-0", "loop-runtime-system", "loop-runtime-broker")

	out, err := h.run("2", "cell-0")

	if err == nil {
		t.Fatalf("a stuck Deployment passed the check:\n%s", out)
	}
	if !strings.Contains(out, "rollout-check: cell-0/loop-runtime-system/loop-runtime-broker not ready: ProgressDeadlineExceeded") {
		t.Errorf("the failure does not carry the Deployment's condition:\n%s", out)
	}
}

func TestRolloutCheckPassesWhenEveryHelmDeploymentRolledOutOnEveryCluster(t *testing.T) {
	contexts := []string{"core", "build", "cell-0", "cell-1"}
	h := newRolloutHarness(t, contexts...)
	for _, ctx := range contexts {
		h.deployments(ctx,
			deployment("loop-runtime-system", "svc-"+ctx, "svc-"+ctx),
			// A tenant app Argo CD made, and anything an operator owns, is not a release
			// of this deploy: its rollout is the tenant's, not the platform's.
			deployment("tenant-acme", "app-"+ctx, ""))
	}

	out, err := h.run("60", contexts...)

	if err != nil {
		t.Fatalf("every rollout completed and the check failed: %v\n%s", err, out)
	}
	rollouts := strings.Join(h.rolloutCalls(), "\n")
	for _, ctx := range contexts {
		if !strings.Contains(rollouts, "--context "+ctx+" -n loop-runtime-system rollout status deployment/svc-"+ctx) {
			t.Errorf("the release Deployment of %s was not waited for:\n%s", ctx, rollouts)
		}
		if strings.Contains(rollouts, "deployment/app-"+ctx) {
			t.Errorf("a Deployment no Helm release owns was waited for on %s:\n%s", ctx, rollouts)
		}
	}
}

// One deadline for the whole pass, not one per Deployment: the deploy unit stops at 60
// minutes, and deploy plus validation already take about 45.
func TestRolloutCheckWaitsNoLongerThanItsTimeoutInTotal(t *testing.T) {
	h := newRolloutHarness(t, "core")
	h.deployments("core",
		deployment("a", "one", "one"),
		deployment("a", "two", "two"),
		deployment("a", "three", "three"))

	if out, err := h.run("90", "core"); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}

	rollouts := h.rolloutCalls()
	if len(rollouts) != 3 {
		t.Fatalf("rollout status ran %d times, want 3: %v", len(rollouts), rollouts)
	}
	for _, call := range rollouts {
		var seconds int
		idx := strings.Index(call, "--timeout=")
		if idx < 0 {
			t.Fatalf("rollout status without --timeout waits forever: %s", call)
		}
		if _, err := fmt.Sscanf(call[idx:], "--timeout=%ds", &seconds); err != nil {
			t.Fatalf("unreadable timeout in %q: %v", call, err)
		}
		if seconds < 1 || seconds > 90 {
			t.Errorf("rollout status waits %ds, want between 1 and the 90s deadline: %s", seconds, call)
		}
	}
}

func TestRolloutCheckRefusesToRunWithoutAContext(t *testing.T) {
	h := newRolloutHarness(t)
	if out, err := h.run("60"); err == nil {
		t.Fatalf("the check passed with no cluster to look at:\n%s", out)
	}
}

// The guard on the task itself: the check runs on the four clusters the deploy syncs,
// after every step of staging:platform that installs or restarts a Deployment.
func TestStagingPlatformChecksTheRolloutsOfEveryClusterLast(t *testing.T) {
	data, err := os.ReadFile(filepath.Join(repoRoot(), "taskfiles", "staging.yml"))
	if err != nil {
		t.Fatal(err)
	}
	var taskfile struct {
		Tasks map[string]struct {
			Cmds []yaml.Node `yaml:"cmds"`
		} `yaml:"tasks"`
	}
	if err := yaml.Unmarshal(data, &taskfile); err != nil {
		t.Fatal(err)
	}
	cmds := taskfile.Tasks["platform"].Cmds
	if len(cmds) == 0 {
		t.Fatal("taskfiles/staging.yml has no platform task with cmds: the pattern is stale")
	}
	last := cmds[len(cmds)-1]
	if last.Kind != yaml.ScalarNode {
		t.Fatalf("the last command of staging:platform is not a shell line (kind %d)", last.Kind)
	}
	fields := strings.Fields(last.Value)
	want := []string{"bash", "infra/staging/rollout-check.sh", "core", "build", "cell-0", "cell-1"}
	if strings.Join(fields, " ") != strings.Join(want, " ") {
		t.Errorf("the last command of staging:platform is %q, want %q", last.Value, strings.Join(want, " "))
	}
}

// The commit status is where a stuck rollout is seen first, so it names the Deployment,
// not only the exit code of the task.
func TestStagingDeployNamesTheStuckRolloutInItsStatus(t *testing.T) {
	h := newDeployHarness(t)
	h.commit(stagingPins + "# change\n")
	h.artifactsRun("completed", "success")
	h.exitCode = "1"
	h.platformOutput = "rollout-check: core/loop-runtime-data-plane/loopprompt not ready: pod loopprompt-74d9ffd67d-f5dw7 ImagePullBackOff"

	out, err := h.deploy()

	if err == nil {
		t.Fatalf("a failed rollout check exited 0\n%s", out)
	}
	h.github.mu.Lock()
	defer h.github.mu.Unlock()
	last := h.github.statuses[len(h.github.statuses)-1]
	if last["state"] != "failure" {
		t.Fatalf("last status %v, want failure", last)
	}
	if !strings.Contains(last["description"], "core/loop-runtime-data-plane/loopprompt") || !strings.Contains(last["description"], "ImagePullBackOff") {
		t.Errorf("the failure status does not name the Deployment and its reason: %q", last["description"])
	}
	if len(last["description"]) > 140 {
		t.Errorf("the description is %d characters; GitHub refuses more than 140", len(last["description"]))
	}
	if !strings.Contains(out, "core/loop-runtime-data-plane/loopprompt") {
		t.Errorf("the deploy's own error does not name the Deployment:\n%s", out)
	}
}

// readyDeployment is a release Deployment that `get deployments -o json` already lists with
// every replica of its current generation updated and available.
func readyDeployment(ns, name string) string {
	return fmt.Sprintf(`{"metadata":{"namespace":%q,"name":%q,"generation":3,
    "annotations":{"meta.helm.sh/release-name":%q,"meta.helm.sh/release-namespace":%q}},
  "spec":{"replicas":2,"selector":{"matchLabels":{"app.kubernetes.io/name":%q}}},
  "status":{"observedGeneration":3,"replicas":2,"updatedReplicas":2,"readyReplicas":2,"availableReplicas":2}}`,
		ns, name, name, ns, name)
}

// A deploy leaves about a hundred release Deployments, and nearly all of them were rolled out
// before the check runs. One `rollout status` each took 57 s on 77f3c2b; the listing the check
// already made says which are done, and only the others are waited for.
func TestRolloutCheckWaitsOnlyForDeploymentsTheListingShowsUnfinished(t *testing.T) {
	h := newRolloutHarness(t, "core")
	h.deployments("core",
		readyDeployment("loop-runtime-system", "done"),
		deployment("loop-runtime-system", "rolling", "rolling"))

	out, err := h.run("60", "core")

	if err != nil {
		t.Fatalf("the check failed: %v\n%s", err, out)
	}
	rollouts := strings.Join(h.rolloutCalls(), "\n")
	if strings.Contains(rollouts, "deployment/done") {
		t.Errorf("a Deployment the listing shows rolled out was waited for:\n%s", rollouts)
	}
	if !strings.Contains(rollouts, "deployment/rolling") {
		t.Errorf("an unfinished Deployment was not waited for:\n%s", rollouts)
	}
}

// A Deployment whose spec changed after its pods became ready (generation ahead of the
// observed one) is not done yet, whatever its replica counts say.
func TestRolloutCheckWaitsForADeploymentWhoseNewGenerationWasNotObserved(t *testing.T) {
	h := newRolloutHarness(t, "core")
	h.deployments("core", strings.Replace(readyDeployment("loop-runtime-system", "changed"), `"generation":3`, `"generation":4`, 1))

	if out, err := h.run("60", "core"); err != nil {
		t.Fatalf("the check failed: %v\n%s", err, out)
	}
	if rollouts := strings.Join(h.rolloutCalls(), "\n"); !strings.Contains(rollouts, "deployment/changed") {
		t.Errorf("a Deployment with an unobserved generation was not waited for:\n%s", rollouts)
	}
}
