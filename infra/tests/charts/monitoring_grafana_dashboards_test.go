// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package charts

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// The Grafana the helmfiles install shows the repository's dashboards: the core helmfile
// installs charts/loop-runtime-monitoring, one ConfigMap per infra/helm/monitoring/dashboards
// file labelled grafana_dashboard=1, and Grafana's dashboard sidecar loads every ConfigMap
// with that label. Before this, values-grafana.yaml.gotmpl had no sidecar and no helmfile
// installed the chart, so staging's Grafana started with no dashboard at all.

func TestCoreHelmfileInstallsEveryRepositoryDashboard(t *testing.T) {
	files, err := filepath.Glob("../../helm/monitoring/dashboards/*.json")
	if err != nil || len(files) == 0 {
		t.Fatalf("no dashboards found: %v", err)
	}
	for _, env := range []string{"staging", "prod"} {
		rendered := helmfileTemplate(t, "core.helmfile.yaml.gotmpl", env, "loop-runtime-monitoring", "charts/loop-runtime-monitoring", stagingOutputs...)
		dashboards := map[string]bool{}
		decoder := yaml.NewDecoder(strings.NewReader(rendered))
		for {
			var doc map[string]any
			if decoder.Decode(&doc) != nil {
				break
			}
			switch doc["kind"] {
			case "ConfigMap":
				if dig(doc, "metadata", "labels", "grafana_dashboard") != "1" {
					continue
				}
				for key := range doc["data"].(map[string]any) {
					dashboards[key] = true
				}
			case "PrometheusRule":
				t.Errorf("%s: loop-runtime-monitoring renders a PrometheusRule; the helmfile Prometheus reads its rules from values-prometheus.yaml", env)
			}
		}
		for _, file := range files {
			if !dashboards[filepath.Base(file)] {
				t.Errorf("%s: no grafana_dashboard ConfigMap carries %s", env, filepath.Base(file))
			}
		}
	}
}

func TestGrafanaLoadsTheLabelledDashboardsWithTheirDatasources(t *testing.T) {
	// Grafana gets its Loki datasource once the build sync names the Loki ALB.
	withLoki := append(append([]string{}, stagingOutputs...), "LOOP_RUNTIME_LOKI_ALB_DNS_NAME=loki.example")
	values := helmfileValues(t, "core.helmfile.yaml.gotmpl", "staging", "grafana", withLoki...)
	if dig(values, "sidecar", "dashboards", "enabled") != true || dig(values, "sidecar", "dashboards", "label") != "grafana_dashboard" || dig(values, "sidecar", "dashboards", "labelValue") != "1" {
		t.Errorf("Grafana's dashboard sidecar does not load grafana_dashboard=1 ConfigMaps: %v", dig(values, "sidecar"))
	}
	// The dashboards name their datasources by uid, whichever provisioning file of the
	// chart's datasources holds each (Loki is in loki.yaml, from the core helmfile).
	uids := map[string]string{}
	files, _ := dig(values, "datasources").(map[string]any)
	for file := range files {
		list, _ := dig(values, "datasources", file, "datasources").([]any)
		for _, item := range list {
			ds := item.(map[string]any)
			uid, _ := ds["uid"].(string)
			uids[ds["type"].(string)] = uid
		}
	}
	for kind, want := range map[string]string{"prometheus": "prometheus", "loki": "loki", "tempo": "tempo"} {
		if uids[kind] != want {
			t.Errorf("the %s datasource has uid %q, want %q", kind, uids[kind], want)
		}
	}
}

// Provisioned dashboards get no import dialog, so a ${DS_X} reference resolves only through
// a datasource templating variable of that name; an export's __inputs block is ignored.
func TestEveryDatasourceVariableADashboardUsesIsDeclared(t *testing.T) {
	files, err := filepath.Glob("../../helm/monitoring/dashboards/*.json")
	if err != nil || len(files) == 0 {
		t.Fatalf("no dashboards found: %v", err)
	}
	for _, file := range files {
		data, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		var dashboard struct {
			Templating struct {
				List []struct {
					Name string `json:"name"`
					Type string `json:"type"`
				} `json:"list"`
			} `json:"templating"`
		}
		if err := json.Unmarshal(data, &dashboard); err != nil {
			t.Fatalf("%s: %v", file, err)
		}
		declared := map[string]bool{}
		for _, v := range dashboard.Templating.List {
			if v.Type == "datasource" {
				declared[v.Name] = true
			}
		}
		for _, name := range []string{"DS_PROMETHEUS", "DS_LOKI"} {
			if strings.Contains(string(data), "${"+name+"}") && !declared[name] {
				t.Errorf("%s uses ${%s} but declares no datasource variable %s", filepath.Base(file), name, name)
			}
		}
	}
}

type dashboardFile struct {
	UID        string `json:"uid"`
	Title      string `json:"title"`
	Templating struct {
		List []struct {
			Name       string `json:"name"`
			Type       string `json:"type"`
			Multi      bool   `json:"multi"`
			IncludeAll bool   `json:"includeAll"`
			Query      any    `json:"query"`
			Definition string `json:"definition"`
		} `json:"list"`
	} `json:"templating"`
	Panels []dashboardPanel `json:"panels"`
}

type dashboardPanel struct {
	Title       string `json:"title"`
	Type        string `json:"type"`
	FieldConfig struct {
		Defaults struct {
			NoValue string `json:"noValue"`
		} `json:"defaults"`
	} `json:"fieldConfig"`
	Targets []struct {
		Expr string `json:"expr"`
	} `json:"targets"`
	Panels []dashboardPanel `json:"panels"`
}

func readDashboard(t *testing.T, name string) dashboardFile {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("../../helm/monitoring/dashboards", name))
	if err != nil {
		t.Fatal(err)
	}
	var dashboard dashboardFile
	if err := json.Unmarshal(data, &dashboard); err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	return dashboard
}

// dashboardExprs returns every PromQL target of the dashboard, including those of panels
// nested in collapsed rows, keyed by panel title.
func dashboardExprs(panels []dashboardPanel) map[string][]string {
	exprs := map[string][]string{}
	for _, panel := range panels {
		for _, target := range panel.Targets {
			if target.Expr != "" {
				exprs[panel.Title] = append(exprs[panel.Title], target.Expr)
			}
		}
		for title, nested := range dashboardExprs(panel.Panels) {
			exprs[title] = append(exprs[title], nested...)
		}
	}
	return exprs
}

// The Grafana sidecar provisions dashboards by uid: two files with one uid make one of them
// vanish, and a file that does not parse is skipped without an error anyone sees.
func TestEveryDashboardParsesWithAUniqueUID(t *testing.T) {
	files, err := filepath.Glob("../../helm/monitoring/dashboards/*.json")
	if err != nil || len(files) == 0 {
		t.Fatalf("no dashboards found: %v", err)
	}
	owners := map[string]string{}
	for _, file := range files {
		dashboard := readDashboard(t, filepath.Base(file))
		if dashboard.UID == "" {
			t.Errorf("%s has no uid", filepath.Base(file))
			continue
		}
		if other, taken := owners[dashboard.UID]; taken {
			t.Errorf("%s and %s share the uid %q", other, filepath.Base(file), dashboard.UID)
		}
		owners[dashboard.UID] = filepath.Base(file)
	}
}

// Staging and production run four clusters that remote_write into one store, and every
// series carries a cluster label. The Clusters Overview dashboard is where an operator
// compares them, so it offers every cluster kube-state-metrics reports and every query
// honours the selection.
func TestClustersOverviewFiltersEveryQueryByCluster(t *testing.T) {
	dashboard := readDashboard(t, "clusters-overview.json")
	if dashboard.UID != "loop-runtime-clusters-overview" {
		t.Errorf("uid is %q, want loop-runtime-clusters-overview", dashboard.UID)
	}
	found := false
	for _, variable := range dashboard.Templating.List {
		if variable.Name != "cluster" {
			continue
		}
		found = true
		if variable.Type != "query" || !variable.Multi || !variable.IncludeAll {
			t.Errorf("cluster variable: type %q multi %v includeAll %v, want a multi-select query variable with All", variable.Type, variable.Multi, variable.IncludeAll)
		}
		query := variable.Definition
		if q, ok := variable.Query.(map[string]any); ok {
			query, _ = q["query"].(string)
		} else if q, ok := variable.Query.(string); ok {
			query = q
		}
		if strings.ReplaceAll(query, " ", "") != "label_values(kube_node_info,cluster)" {
			t.Errorf("cluster variable query is %q, want label_values(kube_node_info, cluster)", query)
		}
	}
	if !found {
		t.Fatal("clusters-overview.json declares no cluster variable")
	}
	exprs := dashboardExprs(dashboard.Panels)
	if len(exprs) == 0 {
		t.Fatal("clusters-overview.json has no queries")
	}
	for title, list := range exprs {
		for _, expr := range list {
			if !strings.Contains(expr, `cluster=~"$cluster"`) {
				t.Errorf("panel %q does not filter by the cluster variable: %s", title, expr)
			}
		}
	}
}

// A tenant's namespaces are loop-runtime-<tenant>-<project>-<environment>, composed by
// pkg/naming, so Tenant Health once matched none of them with namespace=~"$tenant.*" and
// listed its tenants from loop_runtime_cell_tenant_count, which has only cell_id (#1429).
// The pod panels now select the tenant's pods by their runtime.getloopscale.com/tenant label
// through the series the metrics store records (tenant-app-recording-rules.yml), and the
// variable lists the tenant label of the deploy counter.
func TestTenantHealthSelectsTenantPodsByLabelNotNamespaceName(t *testing.T) {
	dashboard := readDashboard(t, "tenant-health.json")
	exprs := dashboardExprs(dashboard.Panels)
	for title, list := range exprs {
		for _, expr := range list {
			if strings.Contains(expr, `namespace=~"$tenant`) {
				t.Errorf("panel %q matches tenant namespaces by name: %s", title, expr)
			}
		}
	}
	for title, series := range map[string]string{
		"App Pods Running": `loop_runtime_app:kube_pod_status_ready:sum{tenant_id="$tenant"}`,
		"Bad Pods":         `loop_runtime_pod:kube_pod_labels:max{tenant_id="$tenant"}`,
	} {
		list := exprs[title]
		if len(list) == 0 {
			t.Errorf("tenant-health.json has no panel %q", title)
			continue
		}
		for _, expr := range list {
			if !strings.Contains(expr, series) {
				t.Errorf("panel %q does not select the tenant's pods by label through %s: %s", title, series, expr)
			}
		}
	}
	found := false
	for _, variable := range dashboard.Templating.List {
		if variable.Name != "tenant" {
			continue
		}
		found = true
		query := variable.Definition
		if q, ok := variable.Query.(map[string]any); ok {
			query, _ = q["query"].(string)
		}
		if strings.ReplaceAll(query, " ", "") != "label_values(loop_runtime_deploys_total,tenant)" {
			t.Errorf("tenant variable query is %q, want label_values(loop_runtime_deploys_total, tenant)", query)
		}
	}
	if !found {
		t.Fatal("tenant-health.json declares no tenant variable")
	}
}

// System Home must only select scrape jobs the helmfile Prometheus or the staging metrics
// store declare. Its API, Gitea and Argo Workflows tiles once selected jobs that only the
// local k3d stack had, and its ArgoCD tile looked for the controller outside the argocd
// namespace, so all four showed "No data" on staging (#519).
func TestSystemHomeSelectsOnlyDeclaredScrapeJobs(t *testing.T) {
	declared := map[string]bool{}
	jobName := regexp.MustCompile(`(?m)^\s*-?\s*job_name:\s*([A-Za-z0-9_.-]+)\s*$`)
	for _, file := range []string{
		"../../helm/monitoring/values-prometheus.yaml",
		"../../helm/monitoring/values-prometheus-scrape-jobs.yaml",
		"../../staging/metrics-store/prometheus.yml",
	} {
		data, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		for _, match := range jobName.FindAllStringSubmatch(string(data), -1) {
			declared[match[1]] = true
		}
	}
	if !declared["loop-runtime-api-metrics"] || !declared["kubernetes-pods"] {
		t.Fatalf("scrape job names not found where expected: %v", declared)
	}

	jobSelector := regexp.MustCompile(`job(=~|=)"([^"]*)"`)
	dashboard := readDashboard(t, "home.json")
	for title, list := range dashboardExprs(dashboard.Panels) {
		for _, expr := range list {
			for _, match := range jobSelector.FindAllStringSubmatch(expr, -1) {
				operator, value := match[1], match[2]
				if operator == "=" {
					if !declared[value] {
						t.Errorf("panel %q selects job %q, which no scrape config declares: %s", title, value, expr)
					}
					continue
				}
				pattern, err := regexp.Compile("^(?:" + value + ")$")
				if err != nil {
					t.Errorf("panel %q: bad job regex %q: %v", title, value, err)
					continue
				}
				matched := false
				for job := range declared {
					matched = matched || pattern.MatchString(job)
				}
				if !matched {
					t.Errorf("panel %q selects job=~%q, which matches no declared scrape job: %s", title, value, expr)
				}
			}
			if strings.Contains(expr, `app="loop-runtime-api"`) {
				t.Errorf("panel %q selects app=\"loop-runtime-api\", a label no scrape job sets: %s", title, expr)
			}
			if strings.Contains(expr, "argocd-") && !strings.Contains(expr, `namespace="argocd"`) {
				t.Errorf("panel %q looks for Argo CD pods outside the argocd namespace: %s", title, expr)
			}
		}
	}
}

// histogram_quantile over a window with no observations returns NaN, which Grafana prints
// as "NaN", and `or vector(0)` does not replace it because the series exists. Where the
// buckets are missing, `or vector(0)` prints 0, a duration nobody measured. Every quantile
// query drops NaN with `>= 0` (a duration is never negative, and NaN fails every
// comparison), so an empty window returns no series and the panel shows its noValue text
// instead. System Home's Deploy Duration p95 printed NaN on staging whenever no build had
// finished in the last five minutes (#521).
func TestHistogramQuantilePanelsShowNoValueInsteadOfNaN(t *testing.T) {
	files, err := filepath.Glob("../../helm/monitoring/dashboards/*.json")
	if err != nil || len(files) == 0 {
		t.Fatalf("no dashboards found: %v", err)
	}
	dropsNaN := regexp.MustCompile(`>=\s*0\s*$`)
	var walk func(file string, panels []dashboardPanel)
	walk = func(file string, panels []dashboardPanel) {
		for _, panel := range panels {
			quantile := false
			for _, target := range panel.Targets {
				if !strings.Contains(target.Expr, "histogram_quantile") {
					continue
				}
				quantile = true
				if !dropsNaN.MatchString(target.Expr) {
					t.Errorf("%s, panel %q: the quantile does not drop NaN with a trailing >= 0: %s", file, panel.Title, target.Expr)
				}
				if strings.Contains(target.Expr, "vector(0)") {
					t.Errorf("%s, panel %q: the quantile falls back to vector(0), a duration nobody measured: %s", file, panel.Title, target.Expr)
				}
			}
			if quantile && strings.TrimSpace(panel.FieldConfig.Defaults.NoValue) == "" {
				t.Errorf("%s, panel %q: a quantile panel without a noValue text shows a bare \"No data\" for an empty window", file, panel.Title)
			}
			walk(file, panel.Panels)
		}
	}
	for _, file := range files {
		walk(filepath.Base(file), readDashboard(t, filepath.Base(file)).Panels)
	}

	for _, panel := range readDashboard(t, "home.json").Panels {
		if panel.Title == "Deploy Duration p95" {
			if got := panel.FieldConfig.Defaults.NoValue; !strings.Contains(strings.ToLower(got), "no builds") {
				t.Errorf("Deploy Duration p95 noValue is %q, want it to say there were no builds", got)
			}
			return
		}
	}
	t.Error("home.json has no Deploy Duration p95 panel")
}

// The two pod panels of Tenant Health, as the dashboard holds them, evaluated by promtool
// over series shaped like the metrics store's. They select the tenant's pods by the tenant
// label recorded in loop_runtime_pod:kube_pod_labels:max and loop_runtime_app:kube_pod_status_ready:sum
// (tenant-app-recording-rules.yml), not by namespace name (#1429). Bad Pods counts each of the
// tenant's waiting pods once per cluster, names core's unlabelled series "core", and shows a
// single 0 only when the tenant has no bad pod.
func TestTenantHealthPodPanelsSelectTheTenantsPods(t *testing.T) {
	promtool, err := exec.LookPath("promtool")
	if err != nil {
		// CI installs promtool; there a skip would leave the panels unevaluated.
		if os.Getenv("CI") != "" {
			t.Fatal("promtool is not on PATH, and CI must evaluate the Tenant Health panels")
		}
		t.Skip("promtool is not on PATH (https://prometheus.io/download)")
	}
	exprs := dashboardExprs(readDashboard(t, "tenant-health.json").Panels)
	panel := func(title string) string {
		list := exprs[title]
		if len(list) != 1 {
			t.Fatalf("panel %q has %d queries, want 1", title, len(list))
		}
		return strings.ReplaceAll(list[0], "$tenant", "tn-a")
	}
	badPods, appPods := panel("Bad Pods"), panel("App Pods Running")

	series := func(name, labels string) string {
		return fmt.Sprintf("      - series: '%s{%s}'\n        values: '1x5'\n", name, labels)
	}
	waiting := func(cluster, ns, pod, container, reason string) string {
		return series("kube_pod_container_status_waiting_reason", cluster+fmt.Sprintf(`namespace=%q,pod=%q,container=%q,reason=%q`, ns, pod, container, reason))
	}
	podLabels := func(cluster, ns, pod, tenant string) string {
		return series("loop_runtime_pod:kube_pod_labels:max", cluster+fmt.Sprintf(`namespace=%q,pod=%q,tenant_id=%q,project="shop",app="api",environment="production"`, ns, pod, tenant))
	}
	ready := func(cluster, tenant, app, env string) string {
		return series("loop_runtime_app:kube_pod_status_ready:sum", cluster+fmt.Sprintf(`tenant_id=%q,project="shop",app=%q,environment=%q`, tenant, app, env))
	}
	exprTest := func(expr, samples string) string {
		return fmt.Sprintf("    promql_expr_test:\n      - expr: %q\n        eval_time: 2m\n        exp_samples:%s\n", expr, samples)
	}
	sample := func(labels, value string) string {
		return fmt.Sprintf("\n          - labels: '%s'\n            value: %s", labels, value)
	}
	const cell0, cell1 = `cluster="cell-0",`, `cluster="cell-1",`
	nsA, nsB := "loop-runtime-tn-a-shop-production", "loop-runtime-tn-b-shop-production"

	cases := "rule_files: [rules.yml]\nevaluation_interval: 1m\ntests:\n" +
		// tn-a: one pod crash-looping in two containers on cell-0, one pulling on cell-1, one
		// in ErrImagePull (not counted) and one healthy. tn-b's bad pod on cell-0 is not tn-a's,
		// and neither is the pod of the same name in another cell's namespace of tn-b.
		"  - interval: 1m\n    input_series:\n" +
		waiting(cell0, nsA, "api-1", "app", "CrashLoopBackOff") + waiting(cell0, nsA, "api-1", "sidecar", "CrashLoopBackOff") +
		waiting(cell1, nsA, "api-2", "app", "ImagePullBackOff") + waiting(cell1, nsA, "api-3", "app", "ErrImagePull") +
		waiting(cell0, nsB, "api-9", "app", "CrashLoopBackOff") + waiting(cell1, nsB, "api-1", "app", "CrashLoopBackOff") +
		podLabels(cell0, nsA, "api-1", "tn-a") + podLabels(cell1, nsA, "api-2", "tn-a") + podLabels(cell1, nsA, "api-3", "tn-a") +
		podLabels(cell0, nsA, "api-4", "tn-a") + podLabels(cell0, nsB, "api-9", "tn-b") + podLabels(cell1, nsB, "api-1", "tn-b") +
		exprTest(badPods, sample(`{cluster="cell-0"}`, "1")+sample(`{cluster="cell-1"}`, "1")) +
		// tn-a has no bad pod, tn-b has one: the panel shows a single 0.
		"  - interval: 1m\n    input_series:\n" +
		waiting(cell0, nsB, "api-9", "app", "CrashLoopBackOff") + podLabels(cell0, nsB, "api-9", "tn-b") + podLabels(cell0, nsA, "api-4", "tn-a") +
		exprTest(badPods, sample(`{}`, "0")) +
		// Core's own series carry no cluster label: its bad pod is named core.
		"  - interval: 1m\n    input_series:\n" +
		waiting("", nsA, "api-1", "app", "CrashLoopBackOff") + podLabels("", nsA, "api-1", "tn-a") +
		exprTest(badPods, sample(`{cluster="core"}`, "1")) +
		// App Pods Running sums tn-a's ready pods per environment over apps and cells.
		"  - interval: 1m\n    input_series:\n" +
		ready(cell0, "tn-a", "api", "production") + ready(cell1, "tn-a", "web", "production") +
		ready(cell0, "tn-a", "api", "staging") + ready(cell0, "tn-b", "api", "production") +
		exprTest(appPods, sample(`{environment="production"}`, "2")+sample(`{environment="staging"}`, "1"))

	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "rules.yml"), []byte("groups: []\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "cases.yml"), []byte(cases), 0o600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(promtool, "test", "rules", "cases.yml")
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Errorf("promtool test rules: %v\n%s\ncases:\n%s", err, out, cases)
	}
}
