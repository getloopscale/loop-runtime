// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package charts

import (
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// loopmem runs on the core cluster of the environments that list it in dataPlane.services.
// The core Prometheus asks the blackbox exporter for its readiness (database and model
// provider), an alert fires when it is not ready, and the home dashboard shows it among the
// platform's components.

const (
	dataPlaneRulesFile    = "infra/helm/monitoring/manifests/prometheusrule-data-plane.yaml"
	loopmemReadinessURL   = "http://loopmem.loop-runtime-data-plane.svc:8080/v1/health/ready"
	loopmemProbeSelector  = `probe_success{job="data-plane-health",service="loopmem"}`
	blackboxExporterProbe = "blackbox-exporter-prometheus-blackbox-exporter.monitoring.svc:9115"
)

func dataPlaneHealthJob(t *testing.T, env string, extraEnv ...string) map[string]any {
	t.Helper()
	for _, j := range coreScrapeJobs(t, env, extraEnv...) {
		if j["job_name"] == "data-plane-health" {
			return j
		}
	}
	return nil
}

func TestStagingCorePrometheusProbesLoopmemReadiness(t *testing.T) {
	job := dataPlaneHealthJob(t, "staging", stagingOutputs...)
	if job == nil {
		t.Fatal("the staging core Prometheus has no data-plane-health job")
	}
	if job["metrics_path"] != "/probe" {
		t.Errorf("metrics_path = %v, want /probe (the blackbox exporter)", job["metrics_path"])
	}
	if module, _ := dig(job, "params", "module", 0).(string); module != "http_2xx" {
		t.Errorf("module = %q, want http_2xx", module)
	}
	found := false
	configs, _ := job["static_configs"].([]any)
	for _, c := range configs {
		targets, _ := dig(c, "targets").([]any)
		if len(targets) == 1 && targets[0] == loopmemReadinessURL {
			found = true
			if service := dig(c, "labels", "service"); service != "loopmem" {
				t.Errorf("the loopmem target is labelled service=%v, want loopmem", service)
			}
		}
	}
	if !found {
		t.Errorf("no static config targets %s alone: %v", loopmemReadinessURL, configs)
	}
	raw, err := yaml.Marshal(job["relabel_configs"])
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"__param_target", "target_label: instance", "replacement: " + blackboxExporterProbe} {
		if !strings.Contains(string(raw), want) {
			t.Errorf("the relabel chain lacks %q:\n%s", want, raw)
		}
	}
}

// The probe's address is the Service the data-plane-service chart renders for the loopmem
// release: the release name, in the data plane's namespace, on the port the values set.
func TestLoopmemProbeTargetsTheServiceTheChartRenders(t *testing.T) {
	values, err := os.ReadFile(filepath.Join(repoRoot(t), "infra/helmfile/values/staging/loopmem.yaml.gotmpl"))
	if err != nil {
		t.Fatal(err)
	}
	port := regexp.MustCompile(`(?m)^port: (\d+)$`).FindSubmatch(values)
	if port == nil {
		t.Fatal("loopmem's staging values set no port")
	}
	if !strings.Contains(loopmemReadinessURL, ":"+string(port[1])+"/") {
		t.Errorf("the probe targets %s, and loopmem listens on %s", loopmemReadinessURL, port[1])
	}
	service, err := os.ReadFile(filepath.Join(repoRoot(t), "infra/helm/data-plane-service/templates/service.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	if !regexp.MustCompile(`(?m)^  name: \{\{ \.Release\.Name \}\}$`).Match(service) {
		t.Error("the data-plane-service chart no longer names its Service after the release")
	}
}

func TestDevCorePrometheusHasNoDataPlaneHealthJob(t *testing.T) {
	if job := dataPlaneHealthJob(t, "dev"); job != nil {
		t.Errorf("dev probes data-plane services it does not install: %v", job)
	}
}

func dataPlaneAlerts(t *testing.T) map[string]alertRule {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(repoRoot(t), dataPlaneRulesFile))
	if err != nil {
		t.Fatalf("read the data-plane rules: %v", err)
	}
	var doc struct {
		Spec struct {
			Groups []struct {
				Rules []alertRule `yaml:"rules"`
			} `yaml:"groups"`
		} `yaml:"spec"`
	}
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("parse the data-plane rules: %v", err)
	}
	alerts := map[string]alertRule{}
	for _, g := range doc.Spec.Groups {
		for _, r := range g.Rules {
			alerts[r.Alert] = r
		}
	}
	return alerts
}

// The alert reads the series the probe job writes, and also fires when that series is gone,
// which is what a stopped blackbox exporter looks like.
func TestLoopmemNotReadyAlertReadsTheProbe(t *testing.T) {
	rule, ok := dataPlaneAlerts(t)["LoopRuntimeLoopmemNotReady"]
	if !ok {
		t.Fatal("no alert LoopRuntimeLoopmemNotReady")
	}
	if !strings.Contains(rule.Expr, loopmemProbeSelector+" == 0") {
		t.Errorf("the alert does not fire on a failed probe (%s == 0): %s", loopmemProbeSelector, rule.Expr)
	}
	if !strings.Contains(rule.Expr, "absent("+loopmemProbeSelector+")") {
		t.Errorf("the alert does not fire when the probe series is gone: %s", rule.Expr)
	}
	if s := rule.Labels["severity"]; s != "critical" && s != "warning" {
		t.Errorf("severity %q", s)
	}
	if rule.Annotations["summary"] == "" || rule.Annotations["runbook_url"] != "docs/runbooks.md#data-plane-service-alerts" {
		t.Errorf("the alert lacks a summary or the runbook section: %v", rule.Annotations)
	}
	runbooks, err := os.ReadFile(filepath.Join(repoRoot(t), "docs", "runbooks.md"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(runbooks), "\n## Data-plane service alerts\n") || !strings.Contains(string(runbooks), "`LoopRuntimeLoopmemNotReady`") {
		t.Error("docs/runbooks.md has no \"Data-plane service alerts\" section naming LoopRuntimeLoopmemNotReady")
	}
}

func TestStagingCorePrometheusLoadsTheDataPlaneAlerts(t *testing.T) {
	values := helmfileValues(t, "core.helmfile.yaml.gotmpl", "staging", "prometheus", stagingOutputs...)
	groups, _ := dig(values, "serverFiles", "alerting_rules.yml", "groups").([]any)
	loaded := map[string]bool{}
	for _, g := range groups {
		rules, _ := dig(g.(map[string]any), "rules").([]any)
		for _, r := range rules {
			name, _ := r.(map[string]any)["alert"].(string)
			loaded[name] = true
		}
	}
	for name := range dataPlaneAlerts(t) {
		if !loaded[name] {
			t.Errorf("the staging core Prometheus does not load %s", name)
		}
	}
}

// The home dashboard's component row is where an operator looks first; loopmem is one of the
// components, read from the same probe the alert reads.
func TestHomeDashboardShowsLoopmem(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join(repoRoot(t), "infra/helm/monitoring/dashboards/home.json"))
	if err != nil {
		t.Fatal(err)
	}
	var dashboard struct {
		Panels []struct {
			Title   string `json:"title"`
			Type    string `json:"type"`
			Targets []struct {
				Expr string `json:"expr"`
			} `json:"targets"`
		} `json:"panels"`
	}
	if err := json.Unmarshal(raw, &dashboard); err != nil {
		t.Fatalf("parse home.json: %v", err)
	}
	for _, p := range dashboard.Panels {
		if p.Title != "loopmem" {
			continue
		}
		if p.Type != "stat" || len(p.Targets) != 1 || strings.TrimSpace(p.Targets[0].Expr) != loopmemProbeSelector {
			t.Errorf("the loopmem panel is a %s reading %v, want a stat reading %s", p.Type, p.Targets, loopmemProbeSelector)
		}
		return
	}
	t.Error("home.json has no loopmem panel")
}
