// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package charts

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// Staging keeps its series in a metrics store on a host of its own
// (infra/staging/metrics-store), reached from the clusters through a WireGuard tunnel.
// The Prometheus of every cluster is an agent that writes there, nothing federates, and
// every consumer on core queries the store through monitoring/metrics-store.

const (
	stagingStoreAddress  = "10.77.0.1"
	stagingStorePort     = 9090
	stagingStoreWriteURL = "http://10.77.0.1:9090/api/v1/write"
	stagingStoreQueryURL = "http://metrics-store.monitoring.svc.cluster.local:9090"
)

func TestStagingEnvironmentNamesTheMetricsStore(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join(repoRoot(t), "infra", "helmfile", "environments", "staging.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var env map[string]any
	if err := yaml.Unmarshal(raw, &env); err != nil {
		t.Fatal(err)
	}
	if got := dig(env, "metricsStore", "address"); got != stagingStoreAddress {
		t.Errorf("metricsStore.address = %v, want %s", got, stagingStoreAddress)
	}
	if got := dig(env, "metricsStore", "port"); got != stagingStorePort {
		t.Errorf("metricsStore.port = %v, want %d", got, stagingStorePort)
	}
}

// Every cluster's Prometheus runs in agent mode: it scrapes and sends every sample to the
// store, labelled with its cluster, and keeps no TSDB, no rules and no Alertmanager.
func TestStagingEveryClusterPrometheusIsAnAgentWritingToTheStore(t *testing.T) {
	cases := []struct {
		helmfile, release, cluster string
		env                        []string
	}{
		{"core.helmfile.yaml.gotmpl", "prometheus", "core", stagingOutputs},
		{"build.helmfile.yaml.gotmpl", "prometheus-agent", "build", stagingOutputs},
		{"cell.helmfile.yaml.gotmpl", "prometheus-agent", "cell-0", stagingOutputs},
		{"cell.helmfile.yaml.gotmpl", "prometheus-agent", "cell-1", append(append([]string{}, stagingOutputs...), "LOOP_RUNTIME_CELL_CONTEXT=cell-1")},
	}
	for _, c := range cases {
		t.Run(c.cluster, func(t *testing.T) {
			values := helmfileValues(t, c.helmfile, "staging", c.release, c.env...)
			flags, _ := dig(values, "server", "defaultFlagsOverride").([]any)
			agent := false
			for _, f := range flags {
				flag := fmt.Sprint(f)
				agent = agent || flag == "--enable-feature=agent"
				if strings.HasPrefix(flag, "--storage.tsdb.") {
					t.Errorf("flag %s: agent mode refuses the TSDB flags", flag)
				}
			}
			if !agent {
				t.Errorf("server.defaultFlagsOverride = %v, want --enable-feature=agent", flags)
			}
			writes, _ := dig(values, "server", "remoteWrite").([]any)
			if len(writes) != 1 || dig(writes[0], "url") != stagingStoreWriteURL {
				t.Errorf("server.remoteWrite = %v, want one write to %s", writes, stagingStoreWriteURL)
			}
			if got := dig(values, "server", "global", "external_labels", "cluster"); got != c.cluster {
				t.Errorf("external label cluster = %v, want %s", got, c.cluster)
			}
			if got := dig(values, "server", "persistentVolume", "enabled"); got != false {
				t.Errorf("server.persistentVolume.enabled = %v, want false: an agent keeps a write-ahead log only", got)
			}
			if got := dig(values, "alertmanager", "enabled"); got != false {
				t.Errorf("alertmanager.enabled = %v, want false: agent mode refuses an alerting section", got)
			}
			for _, file := range []string{"alerting_rules.yml", "recording_rules.yml"} {
				if got := dig(values, "serverFiles", file); got != nil {
					t.Errorf("serverFiles.%s = %v, want it removed: the store evaluates the rules", file, got)
				}
			}
			if got := dig(values, "serverFiles", "prometheus.yml", "rule_files"); got != nil {
				t.Errorf("prometheus.yml rule_files = %v, want none: agent mode refuses rule_files", got)
			}
		})
	}
}

// The federation Prometheus of the build cluster and the cells is uninstalled, and the
// agent takes its place.
func TestStagingRemoteClustersReplaceTheFederationPrometheusWithAnAgent(t *testing.T) {
	for _, helmfile := range []string{"build.helmfile.yaml.gotmpl", "cell.helmfile.yaml.gotmpl"} {
		t.Run(helmfile, func(t *testing.T) {
			installed := stagingInstalledReleases(t, helmfile)
			if installed["monitoring/prometheus-federation"] {
				t.Error("monitoring/prometheus-federation is still installed")
			}
			if !installed["monitoring/prometheus-agent"] {
				t.Error("monitoring/prometheus-agent is not installed")
			}
		})
	}
}

// Core renders the Service consumers query the store through: no selector, one endpoint,
// the store's end of the tunnel.
func TestStagingCoreRendersTheMetricsStoreService(t *testing.T) {
	values := helmfileValues(t, "core.helmfile.yaml.gotmpl", "staging", "prometheus", stagingOutputs...)
	manifests, _ := values["extraManifests"].([]any)
	var service, slice map[string]any
	for _, m := range manifests {
		var object map[string]any
		if err := yaml.Unmarshal([]byte(fmt.Sprint(m)), &object); err != nil {
			t.Fatalf("decode extra manifest: %v\n%s", err, m)
		}
		if dig(object, "metadata", "name") != "metrics-store" {
			continue
		}
		switch object["kind"] {
		case "Service":
			service = object
		case "EndpointSlice":
			slice = object
		}
	}
	if service == nil || slice == nil {
		t.Fatalf("core renders no metrics-store Service and EndpointSlice: %v", manifests)
	}
	if got := dig(service, "spec", "selector"); got != nil {
		t.Errorf("Service selector = %v, want none: its endpoint is outside the cluster", got)
	}
	if got := dig(service, "spec", "ports", 0, "port"); got != stagingStorePort {
		t.Errorf("Service port = %v, want %d", got, stagingStorePort)
	}
	if got := dig(slice, "metadata", "labels", "kubernetes.io/service-name"); got != "metrics-store" {
		t.Errorf("EndpointSlice service-name label = %v, want metrics-store", got)
	}
	if got := dig(slice, "endpoints", 0, "addresses", 0); got != stagingStoreAddress {
		t.Errorf("EndpointSlice address = %v, want %s", got, stagingStoreAddress)
	}
}

// The consumers of the metrics on core query the store.
func TestStagingConsumersQueryTheMetricsStore(t *testing.T) {
	grafana := helmfileValues(t, "core.helmfile.yaml.gotmpl", "staging", "grafana", stagingOutputs...)
	datasources, _ := dig(grafana, "datasources", "datasources.yaml", "datasources").([]any)
	found := false
	for _, d := range datasources {
		if dig(d, "uid") == "prometheus" {
			found = true
			if got := dig(d, "url"); got != stagingStoreQueryURL {
				t.Errorf("Grafana's Prometheus datasource url = %v, want %s", got, stagingStoreQueryURL)
			}
		}
	}
	if !found {
		t.Errorf("Grafana has no datasource of uid prometheus: %v", datasources)
	}
	opencost := helmfileValues(t, "core.helmfile.yaml.gotmpl", "staging", "opencost", stagingOutputs...)
	if got := dig(opencost, "opencost", "opencost", "prometheus", "external", "url"); got != stagingStoreQueryURL {
		t.Errorf("OpenCost's Prometheus url = %v, want %s", got, stagingStoreQueryURL)
	}
	api := helmfileValues(t, "core.helmfile.yaml.gotmpl", "staging", "loop-runtime-api", stagingOutputs...)
	if got := dig(api, "dataPlanePoller", "enabled"); got != true {
		t.Errorf("dataPlanePoller.enabled = %v, want true", got)
	}
	if got := dig(api, "dataPlanePoller", "prometheusUrl"); got != stagingStoreQueryURL {
		t.Errorf("dataPlanePoller.prometheusUrl = %v, want %s", got, stagingStoreQueryURL)
	}
}

// dev, which names no store outside the clusters, points Grafana at the metrics-store
// release on core, through the same Service name and port as staging (#524).
func TestDevGrafanaQueriesTheMetricsStoreOnCore(t *testing.T) {
	grafana := helmfileValues(t, "core.helmfile.yaml.gotmpl", "dev", "grafana")
	datasources, _ := dig(grafana, "datasources", "datasources.yaml", "datasources").([]any)
	found := false
	for _, d := range datasources {
		if dig(d, "uid") != "prometheus" {
			continue
		}
		found = true
		if dig(d, "url") != stagingStoreQueryURL {
			t.Errorf("dev Grafana's Prometheus datasource url = %v, want the metrics store, %s", dig(d, "url"), stagingStoreQueryURL)
		}
	}
	if !found {
		t.Error("dev Grafana has no datasource with uid prometheus")
	}
}

// No release of any staging cluster still names the in-cluster Prometheus server, which
// is an agent now and answers no query.
func TestStagingNoReleaseQueriesTheInClusterPrometheus(t *testing.T) {
	inCluster := regexp.MustCompile(`prometheus-server\.monitoring(\.svc)?`)
	cases := []struct {
		helmfile string
		env      []string
	}{
		{"core.helmfile.yaml.gotmpl", stagingMonitoringOutputs()},
		{"build.helmfile.yaml.gotmpl", stagingOutputs},
		{"cell.helmfile.yaml.gotmpl", stagingMonitoringOutputs()},
	}
	for _, c := range cases {
		t.Run(c.helmfile, func(t *testing.T) {
			dir := t.TempDir()
			helmfileRun(t, c.env, "-f", "infra/helmfile/"+c.helmfile, "-e", "staging",
				"--output-file-template", filepath.Join(dir, "{{ .Release.Namespace }}-{{ .Release.Name }}.yaml"), "write-values")
			files, err := filepath.Glob(filepath.Join(dir, "*.yaml"))
			if err != nil || len(files) == 0 {
				t.Fatalf("helmfile wrote no values (%v)", err)
			}
			for _, file := range files {
				raw, err := os.ReadFile(file)
				if err != nil {
					t.Fatal(err)
				}
				if match := inCluster.Find(raw); match != nil {
					t.Errorf("%s names %s", filepath.Base(file), match)
				}
			}
		})
	}
}

// The store listens on the address the agents write to, on its end of the tunnel.
func TestMetricsStoreListensWhereTheAgentsWrite(t *testing.T) {
	dir := filepath.Join(repoRoot(t), "infra", "staging", "metrics-store")
	raw, err := os.ReadFile(filepath.Join(dir, "compose.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var compose map[string]any
	if err := yaml.Unmarshal(raw, &compose); err != nil {
		t.Fatal(err)
	}
	service := dig(compose, "services", "prometheus")
	if service == nil {
		t.Fatal("compose.yaml has no prometheus service")
	}
	image, _ := dig(service, "image").(string)
	if !regexp.MustCompile(`@sha256:[0-9a-f]{64}$`).MatchString(image) {
		t.Errorf("image %q is not pinned by digest", image)
	}
	args := map[string]bool{}
	command, _ := dig(service, "command").([]any)
	for _, a := range command {
		args[fmt.Sprint(a)] = true
	}
	for _, want := range []string{
		fmt.Sprintf("--web.listen-address=%s:%d", stagingStoreAddress, stagingStorePort),
		"--web.enable-remote-write-receiver",
	} {
		if !args[want] {
			t.Errorf("compose.yaml command %v lacks %s", command, want)
		}
	}
	script, err := os.ReadFile(filepath.Join(dir, "wireguard.sh"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(script), "\nSTORE_ADDRESS="+stagingStoreAddress+"\n") {
		t.Errorf("wireguard.sh does not give the store's end of the tunnel the address %s", stagingStoreAddress)
	}
}

type storeRuleGroup struct {
	Name  string `yaml:"name"`
	Rules []struct {
		Alert string `yaml:"alert"`
	} `yaml:"rules"`
}

// metricsStoreRules renders the rule files install.sh ships to the store and returns the
// files and their groups.
func metricsStoreRules(t *testing.T) ([]string, []storeRuleGroup) {
	t.Helper()
	if err := exec.Command("python3", "-c", "import yaml").Run(); err != nil {
		if os.Getenv("CI") != "" {
			t.Fatal("python3 with PyYAML is not available, and CI must render the store's rules")
		}
		t.Skip("python3 with PyYAML is not available")
	}
	out := t.TempDir()
	render := exec.Command("python3", "-I", filepath.Join(repoRoot(t), "infra", "staging", "metrics-store", "render_rules.py"), out)
	if b, err := render.CombinedOutput(); err != nil {
		t.Fatalf("render_rules.py: %v\n%s", err, b)
	}
	files, _ := filepath.Glob(filepath.Join(out, "*.yml"))
	var groups []storeRuleGroup
	for _, file := range files {
		raw, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		var decoded struct {
			Groups []storeRuleGroup `yaml:"groups"`
		}
		if err := yaml.Unmarshal(raw, &decoded); err != nil {
			t.Fatalf("decode %s: %v", file, err)
		}
		groups = append(groups, decoded.Groups...)
	}
	return files, groups
}

// metricsStoreAlerts returns the names of the alerts the store evaluates.
func metricsStoreAlerts(t *testing.T) map[string]bool {
	t.Helper()
	_, groups := metricsStoreRules(t)
	alerts := map[string]bool{}
	for _, g := range groups {
		for _, r := range g.Rules {
			if r.Alert != "" {
				alerts[r.Alert] = true
			}
		}
	}
	if len(alerts) == 0 {
		t.Fatal("the metrics store loads no alert rule")
	}
	return alerts
}

// The store loads the rules the clusters' Prometheus evaluated before it: the per-app
// recording rules of the cells and the alerts of core, and promtool accepts them.
func TestMetricsStoreLoadsTheRulesTheClustersRan(t *testing.T) {
	files, loaded := metricsStoreRules(t)
	groups := map[string]bool{}
	for _, g := range loaded {
		groups[g.Name] = true
	}
	for _, want := range []string{"loop-runtime-tenant-apps", "loop-runtime.platform-postgres", "loop-runtime.data-plane"} {
		if !groups[want] {
			t.Errorf("the store loads no rule group %s (groups %v)", want, groups)
		}
	}
	promtool, err := exec.LookPath("promtool")
	if err != nil {
		if os.Getenv("CI") != "" {
			t.Fatal("promtool is not on PATH, and CI must check the store's rules")
		}
		t.Skip("promtool is not on PATH (https://prometheus.io/download)")
	}
	if b, err := exec.Command(promtool, append([]string{"check", "rules"}, files...)...).CombinedOutput(); err != nil {
		t.Errorf("promtool check rules: %v\n%s", err, b)
	}
}
