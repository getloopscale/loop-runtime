// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package charts

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// Every environment keeps its series somewhere (#524). The Prometheus of core, of the
// build cluster and of each cell is an agent that writes, labelled with its cluster, to
// the environment's metrics store: the one it names outside the clusters (`metricsStore:`,
// staging), or else the metrics-store release on core. Before #524 an environment without
// `metricsStore:` installed no agent on build or the cells, and their series went nowhere.

const inClusterStoreWriteURL = "http://metrics-store.monitoring.svc.cluster.local:9090/api/v1/write"

// helmfileEnvironments lists the environments core, build and cell share.
func helmfileEnvironments(t *testing.T) []string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(repoRoot(t), "infra", "helmfile", "environments.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var decoded struct {
		Environments map[string]any `yaml:"environments"`
	}
	if err := yaml.Unmarshal(raw, &decoded); err != nil {
		t.Fatal(err)
	}
	var names []string
	for name := range decoded.Environments {
		names = append(names, name)
	}
	sort.Strings(names)
	if len(names) == 0 {
		t.Fatal("environments.yaml declares no environment")
	}
	return names
}

// deliveryEnvironments lists the environments that build and deliver apps: the ones the
// build and cell helmfiles install anything for. An environment without a delivery plane
// (profile.deliveryPlane false, prod-host) has no build cluster and no cell
// (TestAnEnvironmentWithoutADeliveryPlaneInstallsNoBuildClusterAndNoCell).
func deliveryEnvironments(t *testing.T) []string {
	t.Helper()
	var names []string
	for _, env := range helmfileEnvironments(t) {
		if hasDeliveryPlane(t, env) {
			names = append(names, env)
		}
	}
	return names
}

// hasDeliveryPlane reports an environment's profile.deliveryPlane, true where it does not say.
func hasDeliveryPlane(t *testing.T, env string) bool {
	t.Helper()
	profile, _ := environmentFile(t, env)["profile"].(map[string]any)
	delivers, ok := profile["deliveryPlane"].(bool)
	return !ok || delivers
}

// installsHelmfile reports whether an environment has the clusters a helmfile installs:
// core everywhere, build and the cells only where it delivers apps.
func installsHelmfile(t *testing.T, env, helmfile string) bool {
	t.Helper()
	if helmfile == "build.helmfile.yaml.gotmpl" || helmfile == "cell.helmfile.yaml.gotmpl" {
		return hasDeliveryPlane(t, env)
	}
	return true
}

func environmentFile(t *testing.T, env string) map[string]any {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(repoRoot(t), "infra", "helmfile", "environments", env+".yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var values map[string]any
	if err := yaml.Unmarshal(raw, &values); err != nil {
		t.Fatal(err)
	}
	return values
}

// environmentOutputs is what each environment's sync reads from the process environment
// besides its values files.
func environmentOutputs(env string) []string {
	if env == "staging" {
		return stagingOutputs
	}
	if env == "preprod" {
		return preprodOutputs
	}
	return []string{
		"LOOP_RUNTIME_CELL_CONTEXT=cell-0",
		// prod's cells call core's secret-fetch ALB (cell.helmfile loop-runtime-broker).
		"LOOP_RUNTIME_CORE_API_INTERNAL_URL=https://core-api.internal.example",
	}
}

// agentWrite returns where a cluster's Prometheus writes and the cluster it labels its
// series with, failing when it is not an agent.
func agentWrite(t *testing.T, values map[string]any) (url string, cluster any) {
	t.Helper()
	flags, _ := dig(values, "server", "defaultFlagsOverride").([]any)
	agent := false
	for _, f := range flags {
		agent = agent || fmt.Sprint(f) == "--enable-feature=agent"
	}
	if !agent {
		t.Errorf("server.defaultFlagsOverride = %v, want an agent (--enable-feature=agent)", flags)
	}
	writes, _ := dig(values, "server", "remoteWrite").([]any)
	if len(writes) != 1 {
		t.Fatalf("server.remoteWrite = %v, want exactly one destination", writes)
	}
	url, _ = dig(writes[0], "url").(string)
	return url, dig(values, "server", "global", "external_labels", "cluster")
}

func TestEveryEnvironmentResolvesAMetricsDestination(t *testing.T) {
	for _, env := range helmfileEnvironments(t) {
		t.Run(env, func(t *testing.T) {
			outputs := environmentOutputs(env)
			external := environmentFile(t, env)["metricsStore"] != nil

			core := helmfileValues(t, "core.helmfile.yaml.gotmpl", env, "prometheus", outputs...)
			coreURL, coreCluster := agentWrite(t, core)
			// F1.13: core's own series carry cluster="core" like every other cluster's.
			if coreCluster != "core" {
				t.Errorf("core: external label cluster = %v, want core", coreCluster)
			}
			if !external {
				if coreURL != inClusterStoreWriteURL {
					t.Errorf("core writes to %q, want the store release on core, %s", coreURL, inClusterStoreWriteURL)
				}
				store := helmfileValues(t, "core.helmfile.yaml.gotmpl", env, "metrics-store", outputs...)
				flags, _ := dig(store, "server", "extraFlags").([]any)
				if !containsAny(flags, "web.enable-remote-write-receiver") {
					t.Errorf("metrics-store: server.extraFlags = %v, want web.enable-remote-write-receiver", flags)
				}
				if got := dig(store, "server", "fullnameOverride"); got != "metrics-store" {
					t.Errorf("metrics-store: server.fullnameOverride = %v, want metrics-store, the Service consumers query", got)
				}
				if got := dig(store, "server", "service", "servicePort"); got != 9090 {
					t.Errorf("metrics-store: server.service.servicePort = %v, want 9090", got)
				}
			} else if !strings.HasPrefix(coreURL, "http://") {
				t.Errorf("core writes to %q, want the store the environment names", coreURL)
			}

			for _, c := range []struct{ helmfile, cluster string }{
				{"build.helmfile.yaml.gotmpl", "build"},
				{"cell.helmfile.yaml.gotmpl", "cell-0"},
			} {
				if !installsHelmfile(t, env, c.helmfile) {
					continue
				}
				values := helmfileValues(t, c.helmfile, env, "prometheus-agent", outputs...)
				url, cluster := agentWrite(t, values)
				if !strings.HasPrefix(url, "http://") || !strings.HasSuffix(url, "/api/v1/write") {
					t.Errorf("%s: the agent writes to %q, want an http remote_write address", c.cluster, url)
				}
				if cluster != c.cluster {
					t.Errorf("%s: external label cluster = %v, want %s", c.cluster, cluster, c.cluster)
				}
			}
		})
	}
}

// An AWS environment without a store outside the clusters, the pre-production one:
// staging's values with `metricsStore:` emptied and the alerting secret named. The other
// clusters write through core's internal ALB, and the store delivers its alerts.
func TestAWSEnvironmentWithoutExternalStorePublishesTheStoreAndItsAlertmanager(t *testing.T) {
	const alb = "internal-metrics-store-123.us-east-1.elb.amazonaws.com"
	outputs := append(append([]string{}, stagingOutputs...), "LOOP_RUNTIME_METRICS_STORE_ALB_DNS_NAME="+alb)
	state := []string{"--state-values-set", "metricsStore=", "--state-values-set", "aws.alertingSecret=loop-runtime/preprod/alerting"}

	values := func(helmfile, release string) map[string]any {
		t.Helper()
		dir := t.TempDir()
		args := append([]string{"-f", "infra/helmfile/" + helmfile, "-e", "staging"}, state...)
		args = append(args, "--selector", "name="+release,
			"--output-file-template", filepath.Join(dir, "{{ .Release.Name }}.yaml"), "write-values")
		helmfileRun(t, outputs, args...)
		b, err := os.ReadFile(filepath.Join(dir, release+".yaml"))
		if err != nil {
			t.Fatal(err)
		}
		var v map[string]any
		if err := yaml.Unmarshal(b, &v); err != nil {
			t.Fatal(err)
		}
		return v
	}

	for _, helmfile := range []string{"build.helmfile.yaml.gotmpl", "cell.helmfile.yaml.gotmpl"} {
		url, _ := agentWrite(t, values(helmfile, "prometheus-agent"))
		if want := "http://" + alb + "/api/v1/write"; url != want {
			t.Errorf("%s: the agent writes to %q, want core's store ALB %s", helmfile, url, want)
		}
	}

	store := values("core.helmfile.yaml.gotmpl", "metrics-store")
	if got := dig(store, "alertmanager", "enabled"); got != true {
		t.Errorf("alertmanager.enabled = %v, want true where the receivers' secrets are named", got)
	}
	if got := dig(store, "alertmanager", "config", "global", "smtp_auth_password_file"); got != "/etc/alertmanager/secrets/resend-api-key" {
		t.Errorf("the store's Alertmanager config is not alertmanager.yml (smtp_auth_password_file = %v)", got)
	}
	kinds := map[string]bool{}
	manifests, _ := store["extraManifests"].([]any)
	for _, m := range manifests {
		var object map[string]any
		if err := yaml.Unmarshal([]byte(fmt.Sprint(m)), &object); err != nil {
			t.Fatalf("decode extra manifest: %v\n%s", err, m)
		}
		kinds[fmt.Sprintf("%v/%v", object["kind"], dig(object, "metadata", "name"))] = true
	}
	for _, want := range []string{"Ingress/metrics-store-internal", "Service/metrics-store-internal", "ExternalSecret/alertmanager-receivers"} {
		if !kinds[want] {
			t.Errorf("the store release renders no %s (it renders %v)", want, kinds)
		}
	}
}

func containsAny(list []any, want string) bool {
	for _, v := range list {
		if fmt.Sprint(v) == want {
			return true
		}
	}
	return false
}
