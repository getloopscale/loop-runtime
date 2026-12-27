// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package charts

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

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
