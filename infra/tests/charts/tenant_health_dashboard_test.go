// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package charts

import (
	"encoding/json"
	"os"
	"strings"
	"testing"
)

// The tenant-health dashboard picks a tenant and shows its pods. Its tenant variable read a
// `tenant` label from loop_runtime_cell_tenant_count, which has only cell_id, and its pod
// panels matched namespace=~"$tenant.*", which no loop-runtime-<tenant>-<project>-<env>-<hash>
// namespace matches (#1429). The variable and the panels use the tenant_id label the metrics
// store records from the runtime.getloopscale.com/tenant pod label.
func TestTenantHealthSelectsTheTenantByItsLabel(t *testing.T) {
	raw, err := os.ReadFile("../../helm/monitoring/dashboards/tenant-health.json")
	if err != nil {
		t.Fatal(err)
	}
	var dashboard struct {
		Panels []struct {
			Title   string `json:"title"`
			Targets []struct {
				Expr string `json:"expr"`
			} `json:"targets"`
		} `json:"panels"`
		Templating struct {
			List []struct {
				Name       string `json:"name"`
				Definition string `json:"definition"`
				Query      any    `json:"query"`
			} `json:"list"`
		} `json:"templating"`
	}
	if err := json.Unmarshal(raw, &dashboard); err != nil {
		t.Fatal(err)
	}

	rules, err := os.ReadFile("../../helm/monitoring/tenant-app-recording-rules.yml")
	if err != nil {
		t.Fatal(err)
	}
	const series = "loop_runtime_pod:kube_pod_labels:max"
	if !strings.Contains(string(rules), "record: "+series) || !strings.Contains(string(rules), "tenant_id") {
		t.Fatalf("tenant-app-recording-rules.yml no longer records %s with tenant_id", series)
	}

	found := false
	for _, v := range dashboard.Templating.List {
		if v.Name != "tenant" {
			continue
		}
		found = true
		want := "label_values(" + series + ", tenant_id)"
		query, _ := json.Marshal(v.Query)
		if v.Definition != want || !strings.Contains(string(query), want) {
			t.Errorf("tenant variable reads %q (query %s), want %q", v.Definition, query, want)
		}
	}
	if !found {
		t.Fatal("tenant-health.json declares no tenant variable")
	}

	podPanels := map[string]bool{"App Pods Running": false, "Bad Pods": false}
	for _, p := range dashboard.Panels {
		for _, target := range p.Targets {
			if strings.Contains(target.Expr, `namespace=~"$tenant`) {
				t.Errorf("panel %q matches a namespace by the tenant prefix: %s", p.Title, target.Expr)
			}
			if _, ok := podPanels[p.Title]; ok && strings.Contains(target.Expr, `tenant_id="$tenant"`) {
				podPanels[p.Title] = true
			}
		}
	}
	for title, ok := range podPanels {
		if !ok {
			t.Errorf("panel %q does not select the tenant by tenant_id=\"$tenant\"", title)
		}
	}
}
