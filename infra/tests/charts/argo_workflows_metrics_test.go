// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package charts

import (
	"bufio"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// The Argo Workflows controller serves its metrics on the port its metricsConfig names, and
// the chart puts them behind the argo-workflows-workflow-controller Service. Nothing scraped
// that Service, so the Argo Workflows dashboard had no data on staging (#522). The build
// cluster's Prometheus agent already runs the chart's kubernetes-service-endpoints job,
// which keeps every Service annotated prometheus.io/scrape=true, so the controller Service
// carries those annotations.
func TestArgoWorkflowsControllerServiceIsScraped(t *testing.T) {
	for _, env := range []string{"staging", "prod"} {
		t.Run(env, func(t *testing.T) {
			values := helmfileValues(t, "build.helmfile.yaml.gotmpl", env, "argo-workflows", stagingOutputs...)
			if dig(values, "controller", "metricsConfig", "enabled") != true {
				t.Fatalf("controller.metricsConfig.enabled is %v, want true", dig(values, "controller", "metricsConfig", "enabled"))
			}
			port := fmt.Sprint(dig(values, "controller", "metricsConfig", "port"))
			path := fmt.Sprint(dig(values, "controller", "metricsConfig", "path"))
			want := map[string]string{
				"prometheus.io/scrape": "true",
				"prometheus.io/port":   port,
				"prometheus.io/path":   path,
			}
			annotations, _ := dig(values, "controller", "serviceAnnotations").(map[string]any)
			for key, value := range want {
				if got := fmt.Sprint(annotations[key]); got != value {
					t.Errorf("controller.serviceAnnotations[%q] = %q, want %q", key, got, value)
				}
			}
		})
	}

	agent := helmfileValues(t, "build.helmfile.yaml.gotmpl", "staging", "prometheus-agent", stagingOutputs...)
	list, _ := dig(agent, "serverFiles", "prometheus.yml", "scrape_configs").([]any)
	for _, item := range list {
		job, _ := item.(map[string]any)
		if job["job_name"] != "kubernetes-service-endpoints" {
			continue
		}
		relabels, _ := job["relabel_configs"].([]any)
		for _, r := range relabels {
			sources, _ := dig(r, "source_labels").([]any)
			if len(sources) == 1 && sources[0] == "__meta_kubernetes_service_annotation_prometheus_io_scrape" &&
				dig(r, "action") == "keep" && dig(r, "regex") == true {
				return
			}
		}
		t.Fatal("the build agent's kubernetes-service-endpoints job does not keep Services annotated prometheus.io/scrape=true")
	}
	t.Fatal("the build cluster's Prometheus agent has no kubernetes-service-endpoints job")
}

// argoSeries reads testdata/argo_workflows_controller_series.txt: each line is one series
// the controller exported on staging, as name{label="value",...}.
func argoSeries(t *testing.T) (chart string, series map[string][]map[string]string) {
	t.Helper()
	file, err := os.Open(filepath.Join("testdata", "argo_workflows_controller_series.txt"))
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	series = map[string][]map[string]string{}
	pair := regexp.MustCompile(`([a-zA-Z_][a-zA-Z0-9_]*)="([^"]*)"`)
	scanner := bufio.NewScanner(file)
	for scanner.Scan() {
		line := scanner.Text()
		if rest, ok := strings.CutPrefix(line, "# chart: "); ok {
			chart = strings.TrimSpace(rest)
			continue
		}
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		name, labels, _ := strings.Cut(line, "{")
		set := map[string]string{}
		for _, m := range pair.FindAllStringSubmatch(labels, -1) {
			set[m[1]] = m[2]
		}
		series[name] = append(series[name], set)
	}
	if err := scanner.Err(); err != nil {
		t.Fatal(err)
	}
	return chart, series
}

// The series list was captured from the controller of one chart version. A chart bump can
// rename or drop metrics, so the helmfile must pin the version the list came from.
func TestArgoWorkflowsSeriesListMatchesThePinnedChart(t *testing.T) {
	chart, _ := argoSeries(t)
	data, err := os.ReadFile(filepath.Join(repoRoot(t), "infra/helmfile/build.helmfile.yaml.gotmpl"))
	if err != nil {
		t.Fatal(err)
	}
	pinned := regexp.MustCompile(`chart: (argo/argo-workflows)\s*\n\s*version: ([0-9.]+)`).FindStringSubmatch(string(data))
	if pinned == nil {
		t.Fatal("build.helmfile.yaml.gotmpl pins no argo/argo-workflows version")
	}
	if got := pinned[1] + " " + pinned[2]; got != chart {
		t.Errorf("the build helmfile installs %s, the series list was captured from %s: capture the controller's /metrics again", got, chart)
	}
}

// Every query of the Argo Workflows dashboard reads the build cluster's series and only
// selects metrics and label values the controller exports. It once asked for
// argo_workflows_pod_pending_count, which does not exist, and for
// workflow_condition{status="true"}, where the controller writes "True" (#522).
func TestArgoWorkflowsDashboardQueriesExportedSeries(t *testing.T) {
	_, series := argoSeries(t)
	dashboard := readDashboard(t, "argo-workflows.json")
	selector := regexp.MustCompile(`\b(argo_workflows_[a-z0-9_]+)(\{([^}]*)\})?`)
	matcher := regexp.MustCompile(`([a-zA-Z_][a-zA-Z0-9_]*)\s*(=~|!~|!=|=)\s*"([^"]*)"`)
	exprs := dashboardExprs(dashboard.Panels)
	if len(exprs) == 0 {
		t.Fatal("argo-workflows.json has no queries")
	}
	for title, list := range exprs {
		for _, expr := range list {
			selectors := selector.FindAllStringSubmatch(expr, -1)
			if len(selectors) == 0 {
				t.Errorf("panel %q reads no argo_workflows_ metric: %s", title, expr)
			}
			for _, s := range selectors {
				name, labels := s[1], s[3]
				known := series[name]
				if known == nil {
					t.Errorf("panel %q reads %s, which the controller does not export: %s", title, name, expr)
					continue
				}
				if !strings.Contains(labels, `cluster="build"`) {
					t.Errorf("panel %q reads %s without cluster=\"build\": %s", title, name, expr)
				}
				for _, m := range matcher.FindAllStringSubmatch(labels, -1) {
					label, operator, value := m[1], m[2], m[3]
					if label == "cluster" || operator != "=" {
						continue
					}
					found := false
					for _, set := range known {
						found = found || set[label] == value
					}
					if !found {
						t.Errorf("panel %q selects %s{%s=%q}, which the controller does not export: %s", title, name, label, value, expr)
					}
				}
			}
		}
	}
}
