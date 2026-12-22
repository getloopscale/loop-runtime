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

// preprodSync runs infra/preprod/sync.sh with a helmfile that writes down each call and the
// load balancer names it was given, and a kubectl that answers for the Ingresses and the
// OpenBao AppRole. approle is what core's loop-runtime-openbao-approle holds.
func preprodSync(t *testing.T, phase, approle string, unset ...string) (calls []string, output string, err error) {
	t.Helper()
	return preprodSyncWith(t, phase, approle, nil, unset...)
}

// preprodSyncWith is preprodSync with more variables in the environment of the run.
func preprodSyncWith(t *testing.T, phase, approle string, env []string, unset ...string) (calls []string, output string, err error) {
	t.Helper()
	bin, log := t.TempDir(), filepath.Join(t.TempDir(), "calls")
	write := func(name, body string) {
		if err := os.WriteFile(filepath.Join(bin, name), []byte("#!/usr/bin/env bash\n"+body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	write("helmfile", `file="" selector=""
args=("$@")
for ((i = 0; i < ${#args[@]}; i++)); do
  case "${args[i]}" in
    -f) file="$(basename "${args[i+1]}" .helmfile.yaml.gotmpl)" ;;
    --selector) selector+="${args[i+1]} " ;;
  esac
done
echo "$file|${LOOP_RUNTIME_CELL_CONTEXT:-}|${selector% }|metrics=${LOOP_RUNTIME_METRICS_STORE_ALB_DNS_NAME:-} loki=${LOOP_RUNTIME_LOKI_ALB_DNS_NAME:-}" >> "$CALLS"
[[ -z "${ORDER:-}" ]] || echo "helmfile $file" >> "$ORDER"
[[ -z "${CACHES:-}" ]] || echo "${HELMFILE_CACHE_HOME:-}" >> "$CACHES"
`)
	write("kubectl", networkProbeStub+`
world() { case "$*" in *" 30200"*) printf closed ;; *) printf '%s' "${PROBE:-open}" ;; esac; }
probe_pod "$@" && exit 0
case "$*" in
  *"get ingress loki-internal"*) printf loki.example.com ;;
  *"get ingress metrics-store-internal"*) printf store.example.com ;;
  *"get secret loop-runtime-openbao-approle"*) printf '%s' "$APPROLE" ;;
  *"get nodes"*) printf 10.50.140.7 ;;
  *"apply -f -"*) body=$(cat); [[ "$body" != *"name: loop-runtime-build-contract"* ]] || echo "contract-policy|" >> "$CALLS" ;;
  *"get secret cosign-signing-key"*) printf -- '-----BEGIN PUBLIC KEY-----' | base64 ;;
  *"get crd middlewares.traefik.io"*) printf boolean ;;
  *"get namespace argo"*) [[ -z "${ARGO:-}" ]] || { echo "$ARGO" >&2; exit 1; }; printf namespace/argo ;;
  *"get clusterworkflowtemplate "*) all="$*"; cwt="${all##*get clusterworkflowtemplate }"; cwt="${cwt%% *}"
    helm template loop-runtime-build-cwts charts/loop-runtime-build-cwts -n argo \
      --set-string "images.cloneRunner=$(bash infra/helmfile/scripts/clone-runner-image.sh infra/helmfile/environments/preprod.yaml)" \
      | yq -o json -I0 "select(.kind == \"ClusterWorkflowTemplate\" and .metadata.name == \"$cwt\")" \
      | jq -c --arg c "${CONTRACT:-}" 'if $c == "" then . elif $c == "none" then del(.metadata.labels["runtime.getloopscale.com/build-contract"])
          else .metadata.labels["runtime.getloopscale.com/build-contract"] = $c end' ;;
  *"create -f -"*) cat > "`+bin+`/job.yaml"; printf uid-1 ;;
  *"get jobs -l"*) ;;
  *"get job loop-runtime-clone-runner-check"*) [[ -z "${RUNNER_CHECKS:-}" ]] || echo check >> "$RUNNER_CHECKS"
    printf 'uid-1 %s %s' "$(yq -r '.spec.template.spec.containers[0].image' "`+bin+`/job.yaml")" "${RUNNER:-Complete}" ;;
esac
`)
	// helm writes down the cell it installs the Traefik CRDs on (infra/staging/traefik-crds.sh),
	// and every call in ORDER when a test asks for the order.
	realHelm, err := exec.LookPath("helm")
	if err != nil {
		t.Fatalf("helm is required: %v", err)
	}
	// The runner check renders the chart's hook Job with the real helm.
	write("helm", `args=" $* "
case "$args" in
  " template clone-runner-check "* | " template loop-runtime-build-cwts "*) exec `+realHelm+` "$@" ;;
  *" -n argo status loop-runtime-build-cwts -o json "*) printf '{"info":{"status":"%s"}}' "${CWTS:-deployed}"; exit 0 ;;
  *" -n argo get values loop-runtime-build-cwts -o json "*)
    printf '{"images":{"cloneRunner":"%s"}}' "$(bash infra/helmfile/scripts/clone-runner-image.sh infra/helmfile/environments/preprod.yaml)"; exit 0 ;;
  *" upgrade --install traefik-crds "*) ctx="${args##*--kube-context }"; echo "traefik-crds|${ctx%% *}" >> "$CALLS" ;;
esac
[[ -z "${ORDER:-}" ]] || echo "helm $*" >> "$ORDER"
`)
	cmd := exec.Command("bash", filepath.Join(repoRoot(), "infra", "preprod", "sync.sh"), phase)
	cmd.Env = append(os.Environ(), "PATH="+bin+":"+os.Getenv("PATH"), "CALLS="+log, "APPROLE="+approle,
		"RETRY_ATTEMPTS=1", "RETRY_PAUSE_SECONDS=0",
		"NETWORK_CHECK_ATTEMPTS=1", "NETWORK_CHECK_POD_POLLS=1", "PODS="+t.TempDir())
	for _, name := range []string{
		"LOOP_RUNTIME_DB_HOST", "LOOP_RUNTIME_DB_PORT", "LOOP_RUNTIME_DB_NAME", "LOOP_RUNTIME_DB_MASTER_SECRET",
		"LOOP_RUNTIME_CACHE_HOST", "LOOP_RUNTIME_CACHE_PORT", "LOOP_RUNTIME_CACHE_AUTH_SECRET", "LOOP_RUNTIME_VPC_ID",
		"LOOP_RUNTIME_EDGE_KVS_ARN", "LOOP_RUNTIME_CONSOLE_CERTIFICATE_ARN", "LOOP_RUNTIME_ORIGIN_CERTIFICATE_ARN",
		"LOOP_RUNTIME_CORE_API_INTERNAL_CERTIFICATE_ARN", "LOOP_RUNTIME_CORE_API_INTERNAL_URL", "LOOP_RUNTIME_CELL_ORIGINS",
		"LOOP_RUNTIME_GITHUB_APP_SLUG", "LOOP_RUNTIME_GITHUB_APP_CLIENT_ID", "LOOP_RUNTIME_SERVICE_AUTH_ED25519_PUBLIC_KEY",
		"LOOP_RUNTIME_SERVICE_AUTH_MCP_ED25519_PUBLIC_KEY", "OPENBAO_AWS_KMS_KEY_ID", "LOOP_RUNTIME_AUTOSCALING",
	} {
		if !slices.Contains(unset, name) {
			cmd.Env = append(cmd.Env, name+"=set")
		}
	}
	cmd.Env = append(cmd.Env, env...)
	out, err := cmd.CombinedOutput()
	if b, readErr := os.ReadFile(log); readErr == nil {
		calls = strings.Split(strings.TrimSpace(string(b)), "\n")
	}
	return calls, string(out), err
}

// Each cluster is synced once what it reads exists: the build cluster and the cells write
// their metrics to core's store, core, the cells and the secrets cluster send their logs to
// the build cluster's Loki, and both answer on load balancers a sync creates.
func TestPreprodSyncsEachClusterAfterTheLoadBalancersItReads(t *testing.T) {
	calls, out, err := preprodSync(t, "platform", "role secret")
	if err != nil {
		t.Fatalf("sync.sh platform: %v\n%s", err, out)
	}
	want := []string{
		"build||name=loop-runtime-build-cwts|metrics=store.example.com loki=",
		"traefik-crds|cell-0",
		"traefik-crds|cell-1",
		"core||name!=promtail,name!=loop-edge|metrics= loki=",
		"build|||metrics=store.example.com loki=",
		"cell|cell-0||metrics=store.example.com loki=loki.example.com",
		"cell|cell-1||metrics=store.example.com loki=loki.example.com",
		"build||name=loop-runtime-build-cwts|metrics=store.example.com loki=loki.example.com",
		"core||name=promtail name=loop-runtime-api name=grafana name=loop-edge|metrics=store.example.com loki=loki.example.com",
		"secrets||name=openbao-snapshot-agent name=promtail name=prometheus-agent|metrics=store.example.com loki=loki.example.com",
	}
	if !slices.Equal(calls, want) {
		t.Fatalf("syncs:\n  %s\nwant:\n  %s", strings.Join(calls, "\n  "), strings.Join(want, "\n  "))
	}
}

// The first phase installs OpenBao and what it needs to start, after the node autoscaler, so
// what does not fit on the node group waits for a node instead of for nothing. The other
// releases of its cluster need an initialised vault or addresses the platform phase creates.
func TestPreprodInstallsOpenBaoBeforeThePlatform(t *testing.T) {
	calls, out, err := preprodSync(t, "secrets", "")
	if err != nil {
		t.Fatalf("sync.sh secrets: %v\n%s", err, out)
	}
	if want := []string{"secrets||name=platform-priority-class name=karpenter-crd name=karpenter name=karpenter-nodes name=cert-manager name=cluster-issuer name=openbao-cert name=openbao|metrics= loki="}; !slices.Equal(calls, want) {
		t.Fatalf("syncs = %v, want %v", calls, want)
	}
}

func TestPreprodSyncRefusesBeforeTouchingACluster(t *testing.T) {
	for name, tc := range map[string]struct {
		phase, approle, unset, says string
	}{
		"OpenBao not initialised": {"platform", "role", "", "loop-runtime-openbao-approle"},
		"an output is missing":    {"platform", "role secret", "LOOP_RUNTIME_DB_HOST", "LOOP_RUNTIME_DB_HOST"},
		"unknown phase":           {"everything", "role secret", "", "usage"},
		"no node autoscaling":     {"platform", "role secret", "LOOP_RUNTIME_AUTOSCALING", "LOOP_RUNTIME_AUTOSCALING"},
		"no autoscaling for bao":  {"secrets", "", "LOOP_RUNTIME_AUTOSCALING", "LOOP_RUNTIME_AUTOSCALING"},
	} {
		t.Run(name, func(t *testing.T) {
			calls, out, err := preprodSync(t, tc.phase, tc.approle, tc.unset)
			if err == nil || len(calls) != 0 {
				t.Fatalf("err = %v, syncs = %v; want a refusal before the first sync", err, calls)
			}
			if !strings.Contains(out, tc.says) {
				t.Errorf("the refusal does not name %s:\n%s", tc.says, out)
			}
		})
	}
}

// Each stage of the platform sync runs alone, so a job per stage can retry only its own (B8):
// it reads the load balancer names from the environment, finds them in the clusters when they
// are not there, and writes the ones it creates to $INSTALL_OUTPUTS_FILE as KEY=value.
func TestPreprodSyncStagesRunAloneAndHandTheirLoadBalancersOn(t *testing.T) {
	outputs := filepath.Join(t.TempDir(), "outputs")
	for _, tc := range []struct {
		stage string
		env   []string
		want  []string
	}{
		{"core", nil, []string{"build||name=loop-runtime-build-cwts|metrics=store.example.com loki=",
			"traefik-crds|cell-0", "traefik-crds|cell-1", "core||name!=promtail,name!=loop-edge|metrics= loki="}},
		{"build", nil, []string{"build|||metrics=store.example.com loki="}},
		{"cell-1", []string{"LOOP_RUNTIME_METRICS_STORE_ALB_DNS_NAME=given-store", "LOOP_RUNTIME_LOKI_ALB_DNS_NAME=given-loki"},
			[]string{"cell|cell-1||metrics=given-store loki=given-loki"}},
		{"cell-0", nil, []string{"cell|cell-0||metrics=store.example.com loki=loki.example.com"}},
		{"middlewares", nil, []string{
			"build||name=loop-runtime-build-cwts|metrics=store.example.com loki=loki.example.com",
			"core||name=promtail name=loop-runtime-api name=grafana name=loop-edge|metrics=store.example.com loki=loki.example.com",
			"secrets||name=openbao-snapshot-agent name=promtail name=prometheus-agent|metrics=store.example.com loki=loki.example.com",
		}},
	} {
		calls, out, err := preprodSyncWith(t, tc.stage, "role secret", append([]string{"INSTALL_OUTPUTS_FILE=" + outputs}, tc.env...))
		if err != nil {
			t.Fatalf("sync.sh %s: %v\n%s", tc.stage, err, out)
		}
		if !slices.Equal(calls, tc.want) {
			t.Errorf("sync.sh %s:\n  %s\nwant:\n  %s", tc.stage, strings.Join(calls, "\n  "), strings.Join(tc.want, "\n  "))
		}
	}
	data, err := os.ReadFile(outputs)
	if err != nil {
		t.Fatalf("no outputs were written: %v", err)
	}
	want := "LOOP_RUNTIME_METRICS_STORE_ALB_DNS_NAME=store.example.com\nLOOP_RUNTIME_LOKI_ALB_DNS_NAME=loki.example.com\n"
	if string(data) != want {
		t.Errorf("outputs = %q, want %q", data, want)
	}
}

// A stage of the platform refuses, as the whole platform does, while OpenBao's AppRole is not there.
func TestPreprodSyncStageRefusesWithoutTheAppRole(t *testing.T) {
	calls, out, err := preprodSync(t, "cell-0", "role")
	if err == nil || len(calls) != 0 || !strings.Contains(out, "loop-runtime-openbao-approle") {
		t.Errorf("err = %v, syncs = %v; want a refusal naming the AppRole:\n%s", err, calls, out)
	}
}

// helmfile caches a pulled chart under its name and version, not its digest, and reuses it
// without asking the registry: a chart cached before would skip the digest pin (#664). Every run
// of sync.sh pulls into a cache of its own, removed when it ends.
func TestPreprodSyncPullsChartsIntoACacheOfItsOwn(t *testing.T) {
	stale, dir := t.TempDir(), t.TempDir()
	recorded := filepath.Join(t.TempDir(), "caches")
	_, out, err := preprodSyncWith(t, "core", "role secret", []string{"HELMFILE_CACHE_HOME=" + stale, "TMPDIR=" + dir, "CACHES=" + recorded})
	if err != nil {
		t.Fatalf("sync.sh core: %v\n%s", err, out)
	}
	b, _ := os.ReadFile(recorded)
	caches := strings.Split(strings.TrimSpace(string(b)), "\n")
	if len(caches) == 1 && caches[0] == "" {
		caches = nil
	}
	if len(caches) == 0 {
		t.Fatalf("no helmfile call recorded its cache:\n%s", out)
	}
	for _, cache := range caches {
		if cache == stale || !strings.HasPrefix(cache, dir) {
			t.Errorf("helmfile ran with the cache %q; want a new one under %s, never %s", cache, dir, stale)
		}
		if _, err := os.Stat(cache); err == nil {
			t.Errorf("the cache %s outlived the run", cache)
		}
	}
}

// A local chart's dependency names its repository by address, and `helm dependency build`,
// which helmfile runs before a sync, finds the repository by that address among the ones
// Helm knows. Staging's host had them from earlier runs; the preprod runner starts empty, and
// on 2026-12-18 the core sync stopped on velero: "no repository definition for
// https://vmware-tanzu.github.io/helm-charts" (#752). Every phase adds them before its first sync.
func TestPreprodSyncAddsTheRepositoriesOfLocalChartDependenciesFirst(t *testing.T) {
	order := filepath.Join(t.TempDir(), "order")
	_, out, err := preprodSyncWith(t, "core", "role secret", []string{"ORDER=" + order})
	if err != nil {
		t.Fatalf("sync.sh core: %v\n%s", err, out)
	}
	b, err := os.ReadFile(order)
	if err != nil {
		t.Fatalf("no helm or helmfile call was recorded: %v\n%s", err, out)
	}
	lines := strings.Split(strings.TrimSpace(string(b)), "\n")
	firstSync := slices.IndexFunc(lines, func(l string) bool { return strings.HasPrefix(l, "helmfile ") })
	if firstSync < 0 {
		t.Fatalf("no sync ran:\n%s", b)
	}
	for _, l := range lines {
		if f := strings.Fields(l); len(f) > 4 && f[1] == "repo" && f[2] == "add" && !strings.HasPrefix(f[4], "https://") {
			t.Errorf("a repository is added with an address that is not one: %s", l)
		}
	}
	for _, url := range []string{
		"https://vmware-tanzu.github.io/helm-charts",
		"https://opencost.github.io/opencost-helm-chart",
		"https://charts.chaos-mesh.org",
		"https://argoproj.github.io/argo-helm",
	} {
		added := slices.IndexFunc(lines, func(l string) bool {
			return strings.HasPrefix(l, "helm repo add ") && strings.Contains(l, " "+url+" ")
		})
		if added < 0 || added > firstSync {
			t.Errorf("%s is not added before the first sync:\n%s", url, b)
		}
	}
}

// Every sync that moves loop-runtime-api, the core stage and the middlewares stage, first
// runs the clone runner the build sync would select (clone-runner-check.sh): the API
// publishes sources only a runner with source-unpack opens. A runner that fails the check
// stops the stage before helmfile touches a cluster, whoever calls sync.sh.
func TestPreprodSyncChecksTheRunnerBeforeEverySyncOfTheAPI(t *testing.T) {
	for _, stage := range []string{"core", "middlewares", "platform"} {
		t.Run(stage, func(t *testing.T) {
			calls, out, err := preprodSyncWith(t, stage, "role secret", []string{"RUNNER=Failed"})
			if err == nil {
				t.Fatalf("sync.sh %s passed with a runner that cannot unpack sources:\n%s", stage, out)
			}
			for _, c := range calls {
				if strings.HasPrefix(c, "core|") {
					t.Fatalf("sync.sh %s synced core with a runner that cannot unpack sources: %v", stage, calls)
				}
			}
			if !strings.Contains(out, "cannot unpack sources") {
				t.Errorf("the refusal does not say the runner cannot unpack sources:\n%s", out)
			}
		})
	}
	for _, stage := range []string{"core", "middlewares"} {
		checks := filepath.Join(t.TempDir(), "checks")
		calls, out, err := preprodSyncWith(t, stage, "role secret", []string{"RUNNER_CHECKS=" + checks})
		if err != nil {
			t.Fatalf("sync.sh %s with a runner that passes: %v\n%s", stage, err, out)
		}
		if b, _ := os.ReadFile(checks); len(b) == 0 { //nolint:gosec // inside the test's directory
			t.Errorf("sync.sh %s synced %v without checking the runner", stage, calls)
		}
	}
}

// Every stage that moves loop-runtime-api syncs the clone templates alone first and
// proves them installed. A template release that did not deploy stops the stage before
// core is synced: the API never runs ahead of templates that cannot open its sources.
func TestPreprodSyncInstallsTheCloneTemplatesBeforeEverySyncOfTheAPI(t *testing.T) {
	for _, stage := range []string{"core", "middlewares", "platform"} {
		t.Run(stage, func(t *testing.T) {
			calls, out, err := preprodSyncWith(t, stage, "role secret", []string{"CWTS=failed"})
			if err == nil {
				t.Fatalf("sync.sh %s passed with a template release that failed:\n%s", stage, out)
			}
			if len(calls) == 0 || calls[0] != "build||name=loop-runtime-build-cwts|metrics=store.example.com loki=" &&
				calls[0] != "build||name=loop-runtime-build-cwts|metrics=store.example.com loki=loki.example.com" {
				t.Fatalf("sync.sh %s did not sync the clone templates first: %v", stage, calls)
			}
			for _, c := range calls {
				if strings.HasPrefix(c, "core|") {
					t.Fatalf("sync.sh %s synced core with templates that did not install: %v", stage, calls)
				}
			}
			if !strings.Contains(out, "loop-runtime-build-cwts") {
				t.Errorf("the refusal does not name the template release:\n%s", out)
			}
		})
	}
	t.Run("a build cluster with no release yet", func(t *testing.T) {
		calls, out, err := preprodSyncWith(t, "core", "role secret",
			[]string{`ARGO=Error from server (NotFound): namespaces "argo" not found`})
		if err != nil {
			t.Fatalf("sync.sh core on a new build cluster: %v\n%s", err, out)
		}
		for _, c := range calls {
			if strings.HasPrefix(c, "build|") {
				t.Fatalf("sync.sh core synced templates on a build cluster with no release: %v", calls)
			}
		}
	})
	t.Run("a build cluster that cannot be read", func(t *testing.T) {
		calls, out, err := preprodSyncWith(t, "core", "role secret", []string{"ARGO=Unable to connect to the server"})
		if err == nil {
			t.Fatalf("sync.sh core passed with a build cluster it could not read:\n%s", out)
		}
		for _, c := range calls {
			if strings.HasPrefix(c, "core|") {
				t.Fatalf("sync.sh core synced core with a build cluster it could not read: %v", calls)
			}
		}
	})
}

// Templates of another contract change only after the build-contract policy refuses new
// build workflows of the contract they replace: every stage that syncs them applies it
// first when the installed templates speak another contract, and never when they speak
// the chart's.
func TestPreprodSyncRefusesBuildsOfTheOldContractBeforeTheTemplatesChange(t *testing.T) {
	for _, stage := range []string{"core", "middlewares", "build"} {
		t.Run(stage, func(t *testing.T) {
			calls, out, err := preprodSyncWith(t, stage, "role secret", []string{"CONTRACT=none"})
			if err != nil {
				t.Fatalf("sync.sh %s: %v\n%s", stage, err, out)
			}
			policy, templates := -1, -1
			for i, c := range calls {
				if c == "contract-policy|" && policy < 0 {
					policy = i
				}
				if strings.HasPrefix(c, "build|") && templates < 0 {
					templates = i
				}
			}
			if policy < 0 || templates < 0 || policy > templates {
				t.Fatalf("sync.sh %s: the policy at %d, the first template sync at %d: %v", stage, policy, templates, calls)
			}
			calls, out, err = preprodSyncWith(t, stage, "role secret", nil)
			if err != nil {
				t.Fatalf("sync.sh %s: %v\n%s", stage, err, out)
			}
			for _, c := range calls {
				if c == "contract-policy|" {
					t.Fatalf("sync.sh %s applied the policy with templates of the chart's contract: %v", stage, calls)
				}
			}
		})
	}
}
