// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package charts

import (
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// The project Status tab and the readiness badges read four signals per tenant app:
// ready replicas, request rate, error rate and latency. A tenant app is an Argo Rollout
// that LoopScale does not instrument, so no series described it
// (getloopscale/loop-runtime#107). kube-state-metrics on each cell exports the
// runtime.getloopscale.com labels of pods and Services, and the metrics store records one
// series per app from pod readiness and from the ingress
// (infra/helm/monitoring/tenant-app-recording-rules.yml).

// tenantAppLabels are the labels every recorded series carries, and tenantKubeLabels the
// Kubernetes labels they come from.
var (
	tenantAppLabels  = []string{"tenant_id", "project", "app", "environment"}
	tenantKubeLabels = []string{"runtime.getloopscale.com/tenant", "runtime.getloopscale.com/project", "runtime.getloopscale.com/app-name", "runtime.getloopscale.com/environment"}
)

// tenantAppSeries are the series the API queries
// (api/internal/projectmetrics/projectmetricshttp/metrics_proxy.go).
var tenantAppSeries = []string{
	"loop_runtime_app:kube_pod_status_ready:sum",
	"loop_runtime_app:traefik_service_requests:rate5m",
	"loop_runtime_app_status_class:traefik_service_requests:rate5m",
	"loop_runtime_app_le:traefik_service_request_duration_seconds_bucket:rate5m",
	"loop_runtime_app:container_cpu_usage_seconds:rate5m",
	"loop_runtime_app:container_memory_working_set_bytes:sum",
	"loop_runtime_app_resource:kube_pod_container_resource_limits:sum",
	"loop_runtime_app:kube_pod_container_status_restarts:increase1h",
}

type recordingRule struct {
	Record string `yaml:"record"`
	Expr   string `yaml:"expr"`
}

// storeRecordingRules returns the recording rules file the metrics store loads, and the
// rules of its tenant app group. The file's cell group (loop-runtime-cells) records per
// cell, with no tenant labels.
func storeRecordingRules(t *testing.T) ([]byte, []recordingRule) {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(repoRoot(t), "infra", "helm", "monitoring", "tenant-app-recording-rules.yml"))
	if err != nil {
		t.Fatal(err)
	}
	var decoded struct {
		Groups []struct {
			Name  string          `yaml:"name"`
			Rules []recordingRule `yaml:"rules"`
		} `yaml:"groups"`
	}
	if err := yaml.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("decode tenant-app-recording-rules.yml: %v", err)
	}
	var rules []recordingRule
	for _, group := range decoded.Groups {
		if group.Name == "loop-runtime-tenant-apps" {
			rules = append(rules, group.Rules...)
		}
	}
	if len(rules) == 0 {
		t.Fatal("tenant-app-recording-rules.yml has no loop-runtime-tenant-apps group")
	}
	return raw, rules
}

func TestCellKubeStateMetricsExportsTheTenantLabelsOfPodsAndServices(t *testing.T) {
	values := helmfileValues(t, "cell.helmfile.yaml.gotmpl", "staging", "kube-state-metrics", stagingOutputs...)
	allowlist, _ := values["metricLabelsAllowlist"].([]any)
	for _, resource := range []string{"pods", "services"} {
		var entry string
		for _, item := range allowlist {
			if text, _ := item.(string); strings.HasPrefix(text, resource+"=[") {
				entry = text
			}
		}
		if entry == "" {
			t.Errorf("metricLabelsAllowlist has no entry for %s: %v", resource, allowlist)
			continue
		}
		listed := strings.Split(strings.TrimSuffix(strings.TrimPrefix(entry, resource+"=["), "]"), ",")
		for _, label := range tenantKubeLabels {
			found := false
			for _, l := range listed {
				found = found || l == label
			}
			if !found {
				t.Errorf("%s does not export the %s label: %s", resource, label, entry)
			}
		}
	}
}

var byClause = regexp.MustCompile(`by \(([^)]*)\)`)

// Every recorded series keeps the tenant labels the API selects on, and the cluster the
// store's agents label each series with, so two cells never merge into one series.
func TestMetricsStoreRecordsTheTenantAppSeries(t *testing.T) {
	_, rules := storeRecordingRules(t)
	byName := map[string]recordingRule{}
	for _, rule := range rules {
		byName[rule.Record] = rule
	}
	for _, name := range tenantAppSeries {
		if _, ok := byName[name]; !ok {
			t.Errorf("the metrics store does not record %s (records %d rules)", name, len(rules))
		}
	}
	for _, rule := range rules {
		clause := byClause.FindStringSubmatch(rule.Expr)
		if clause == nil {
			t.Errorf("%s: the expression aggregates by nothing, so its labels are not stable:\n%s", rule.Record, rule.Expr)
			continue
		}
		kept := map[string]bool{}
		for _, label := range strings.Split(clause[1], ",") {
			kept[strings.TrimSpace(label)] = true
		}
		for _, label := range append([]string{"cluster"}, tenantAppLabels...) {
			if !kept[label] {
				t.Errorf("%s: the outer aggregation drops %s: by (%s)", rule.Record, label, clause[1])
			}
		}
	}
}

// promtool loads the rules as Prometheus will, and evaluates them over synthetic series
// shaped like a cell's (testdata/tenant_app_recording_rules_promtool.yaml): the joins
// give each app its four labels, sum the stable and canary Services and the ingress
// replicas, leave out workloads that are not tenant apps, and keep two cells' pods of
// the same name apart.
func TestTenantAppRecordingRulesPassPromtool(t *testing.T) {
	promtool, err := exec.LookPath("promtool")
	if err != nil {
		// CI installs promtool; there a skip would hide the rules from every gate.
		if os.Getenv("CI") != "" {
			t.Fatal("promtool is not on PATH, and CI must evaluate the recording rules")
		}
		t.Skip("promtool is not on PATH (https://prometheus.io/download)")
	}
	rules, _ := storeRecordingRules(t)
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "rules.yml"), rules, 0o600); err != nil {
		t.Fatal(err)
	}
	cases, err := os.ReadFile("testdata/tenant_app_recording_rules_promtool.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "cases.yml"), cases, 0o600); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"check", "rules", "rules.yml"}, {"test", "rules", "cases.yml"}} {
		cmd := exec.Command(promtool, args...)
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Errorf("promtool %s: %v\n%s", strings.Join(args, " "), err, out)
		}
	}
}

// The cell usage placement reads (api/internal/cellusage), recorded by the metrics store
// from each cell's kube-state-metrics: what the ready, schedulable nodes offer, the CPU
// the active pods request split by whether a node took them, the scheduled pods, and the
// time of the cell's latest sample (testdata/cell_usage_recording_rules_promtool.yaml).
func TestCellUsageRecordingRulesPassPromtool(t *testing.T) {
	promtool, err := exec.LookPath("promtool")
	if err != nil {
		if os.Getenv("CI") != "" {
			t.Fatal("promtool is not on PATH, and CI must evaluate the recording rules")
		}
		t.Skip("promtool is not on PATH (https://prometheus.io/download)")
	}
	rules, _ := storeRecordingRules(t)
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "rules.yml"), rules, 0o600); err != nil {
		t.Fatal(err)
	}
	cases, err := os.ReadFile("testdata/cell_usage_recording_rules_promtool.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "cases.yml"), cases, 0o600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(promtool, "test", "rules", "cases.yml")
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Errorf("promtool test rules: %v\n%s", err, out)
	}
}
