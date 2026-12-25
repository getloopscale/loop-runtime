// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package platformcapacity

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
)

func runTenants(ids ...string) []Tenant {
	out := make([]Tenant, 0, len(ids))
	for i, id := range ids {
		out = append(out, Tenant{Index: i, TenantID: id})
	}
	return out
}

func cellClusters(free map[string]float64) []ClusterSample {
	var out []ClusterSample
	for _, name := range []string{"core", "build", "cell-0", "cell-1"} {
		f, ok := free[name]
		if !ok {
			f = 1
		}
		out = append(out, ClusterSample{Name: name, CPUAllocatable: 6, CPURequested: 6 - f})
	}
	return out
}

// Each cell's line counts the run's tenants that have app pods there and those pods,
// next to the cell's free CPU. Tenants outside the run and non-cell clusters do not count.
func TestCellPlacementsCountTheRunsTenantsAndAppPodsPerCell(t *testing.T) {
	pods := TenantPods{
		"tn-a":     {"cell-0": 4},
		"tn-b":     {"cell-1": 2},
		"tn-c":     {"cell-0": 2},
		"tn-other": {"cell-1": 10},
	}
	got := CellPlacements(runTenants("tn-a", "tn-b", "tn-c", "tn-d"), pods, cellClusters(map[string]float64{"cell-0": 1.5, "cell-1": 3}))

	want := []CellPlacement{
		{Cell: "cell-0", Tenants: 2, AppPods: 6, CPUFree: 1.5, CPUReachable: 1.5},
		{Cell: "cell-1", Tenants: 1, AppPods: 2, CPUFree: 3, CPUReachable: 3},
	}
	if !slices.Equal(got, want) {
		t.Fatalf("cells = %+v\nwant    %+v", got, want)
	}
}

// The defect of #980: every new tenant on cell-0 while cell-1 was empty. The guard names
// it when every tenant of the run sits on one cell and another cell had more free CPU at
// the start of the run and still has at the end of the step.
func TestPlacementImbalanceNamesEveryTenantOnOneCellWhileAFreerCellWaits(t *testing.T) {
	cells := []CellPlacement{
		{Cell: "cell-0", Tenants: 4, AppPods: 40, CPUReachable: 0.5},
		{Cell: "cell-1", Tenants: 0, AppPods: 0, CPUReachable: 4},
	}
	baseline := cellClusters(map[string]float64{"cell-0": 4, "cell-1": 4.5})

	reason := PlacementImbalance(cells, baseline)

	if !strings.HasPrefix(reason, StopPlacementImbalance) || !strings.Contains(reason, "cell-0") || !strings.Contains(reason, "cell-1") {
		t.Fatalf("reason = %q, want the imbalance naming cell-0 and cell-1", reason)
	}
}

func TestPlacementImbalanceAcceptsWhatLoadAwarePlacementDoes(t *testing.T) {
	cases := map[string]struct {
		cells    []CellPlacement
		baseline []ClusterSample
	}{
		"tenants on both cells": {
			[]CellPlacement{{Cell: "cell-0", Tenants: 3, CPUReachable: 1}, {Cell: "cell-1", Tenants: 1, CPUReachable: 2}},
			cellClusters(map[string]float64{"cell-0": 4, "cell-1": 4}),
		},
		"one tenant": {
			[]CellPlacement{{Cell: "cell-0", Tenants: 1, CPUReachable: 1}, {Cell: "cell-1", CPUReachable: 4}},
			cellClusters(map[string]float64{"cell-0": 4, "cell-1": 4}),
		},
		// cell-0 was the freer cell when the run began: filling it first is the rule.
		"the chosen cell was the freer one at the start": {
			[]CellPlacement{{Cell: "cell-0", Tenants: 3, CPUReachable: 1}, {Cell: "cell-1", CPUReachable: 2}},
			cellClusters(map[string]float64{"cell-0": 5, "cell-1": 2}),
		},
		// Placement chose well, then the cell's nodes grew; the other is no freer now.
		"the other cell is not freer at the end": {
			[]CellPlacement{{Cell: "cell-0", Tenants: 3, CPUReachable: 3}, {Cell: "cell-1", CPUReachable: 2}},
			cellClusters(map[string]float64{"cell-0": 2, "cell-1": 4}),
		},
		"one cell": {
			[]CellPlacement{{Cell: "cell-0", Tenants: 3, CPUReachable: 1}},
			cellClusters(map[string]float64{"cell-0": 4}),
		},
	}
	for name, c := range cases {
		if reason := PlacementImbalance(c.cells, c.baseline); reason != "" {
			t.Errorf("%s: reason %q, want none", name, reason)
		}
	}
}

// The preprod run of #988: cell-0 had grown to four nodes, one of them the tainted sandbox
// node, and had 8.335 cores free on them; cell-1 had 0.165 free on its one node and its whole
// 6 vCPU pool unused. Placement sends tenants to cell-1, the cell that can reach more CPU,
// and the guard measures the same thing: it does not stop that run.
func TestPlacementImbalanceComparesTheCPUACellCanReach(t *testing.T) {
	reach := func(v float64) *float64 { return &v }
	baseline := []ClusterSample{
		{Name: "cell-0", CPUAllocatable: 13.7, CPURequested: 5.365, CPUReachableFree: reach(2.425)},
		{Name: "cell-1", CPUAllocatable: 1.93, CPURequested: 1.765, CPUReachableFree: reach(6.165)},
	}
	pods := TenantPods{"tn-a": {"cell-1": 8}, "tn-b": {"cell-1": 8}}
	after := []ClusterSample{
		{Name: "cell-0", CPUAllocatable: 13.7, CPURequested: 5.365, CPUReachableFree: reach(2.425)},
		{Name: "cell-1", CPUAllocatable: 5.79, CPURequested: 3.365, CPUReachableFree: reach(4.565)},
	}
	cells := CellPlacements(runTenants("tn-a", "tn-b"), pods, after)

	if reason := PlacementImbalance(cells, baseline); reason != "" {
		t.Fatalf("reason %q, want none: cell-1 could reach more CPU at the start and still can", reason)
	}
	if cells[0].CPUFree != 8.335 || cells[0].CPUReachable != 2.425 {
		t.Errorf("cell-0 %+v: want 8.335 cores free on its nodes and 2.425 it can reach", cells[0])
	}
}

// The store's recorded series give each cell the CPU it can reach: app nodes plus the pool's
// unprovisioned limit, less what its pods request and what waits for a node.
func TestMetricsStoreReadsTheCPUACellCanReach(t *testing.T) {
	store := promStub(t, map[string]map[string]float64{
		"kube_node_info":         {"cell-0": 4, "cell-1": 1},
		"kube_nodepool_headroom": {"cell-0": 2.425, "cell-1": 6.165},
	})
	got, err := (&MetricsStore{URL: store.URL, Client: store.Client(), ClusterLabel: "cluster"}).Clusters(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for cell, want := range map[string]float64{"cell-0": 2.425, "cell-1": 6.165} {
		if r := got[cell].CPUReachableFree; r == nil || *r != want {
			t.Errorf("%s reachable free CPU = %v, want %v", cell, r, want)
		}
	}
}

type placementSampler struct {
	*fakeSampler
	pods TenantPods
}

func (p *placementSampler) TenantPods(context.Context) (TenantPods, error) { return p.pods, nil }

// The run keeps each step's cells in capacity.json and stops on an imbalance, which the
// live test then fails on.
func TestRun_StopsWhenEveryTenantLandsOnOneCellWhileAnotherIsFreer(t *testing.T) {
	h := newHarness(t)
	sampler := &placementSampler{fakeSampler: h.sampler, pods: TenantPods{}}
	sampler.cells = map[string]float64{"cell-0": 2, "cell-1": 3}
	for i := range 3 {
		sampler.pods["tenant-"+string(rune('0'+i))] = map[string]int{"cell-0": 2}
	}

	report := Run(context.Background(), h.cfg, Deps{Tenants: h.tenants, Deployer: h.deployer, Sampler: sampler, Load: h.load,
		Clock: h.clock.Now, LedgerPath: h.ledger, Log: func(string, ...any) {}})

	if !strings.HasPrefix(report.StopReason, StopPlacementImbalance) {
		t.Fatalf("stop = %q, want %q", report.StopReason, StopPlacementImbalance)
	}
	first := report.Steps[0]
	if len(first.Cells) != 2 || first.Cells[0].Cell != "cell-0" || first.Cells[0].Tenants == 0 {
		t.Errorf("first step cells = %+v, want cell-0 and cell-1 with the run's tenants on cell-0", first.Cells)
	}
	if !report.Cleanup.Complete {
		t.Errorf("cleanup %+v", report.Cleanup)
	}
}

// The live sampler reads each tenant's active app pods per cell from kube-state-metrics in
// the metrics store: the pods the platform labels with their tenant, by the cell's label.
func TestClusterSamplerReadsTheTenantsPodsPerCellFromTheStore(t *testing.T) {
	var query string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		query = r.FormValue("query")
		result := []map[string]any{
			{"metric": map[string]string{"cluster": "cell-0", "label_runtime_getloopscale_com_tenant": "tn-a"}, "value": []any{1.0, "4"}},
			{"metric": map[string]string{"cluster": "cell-1", "label_runtime_getloopscale_com_tenant": "tn-a"}, "value": []any{1.0, "1"}},
			{"metric": map[string]string{"cluster": "cell-1", "label_runtime_getloopscale_com_tenant": "tn-b"}, "value": []any{1.0, "2"}},
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"status": "success", "data": map[string]any{"resultType": "vector", "result": result}})
	}))
	defer srv.Close()
	sampler := ClusterSampler{Metrics: &MetricsStore{URL: srv.URL, Client: srv.Client(), ClusterLabel: "cluster"}}

	got, err := sampler.TenantPods(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	want := TenantPods{"tn-a": {"cell-0": 4, "cell-1": 1}, "tn-b": {"cell-1": 2}}
	if len(got) != 2 || got["tn-a"]["cell-0"] != 4 || got["tn-a"]["cell-1"] != 1 || got["tn-b"]["cell-1"] != 2 {
		t.Fatalf("pods = %v, want %v", got, want)
	}
	for _, part := range []string{`kube_pod_labels{label_runtime_getloopscale_com_tenant!=""}`, `phase=~"Pending|Running"`, "cluster"} {
		if !strings.Contains(query, part) {
			t.Errorf("query %q lacks %q", query, part)
		}
	}
}

func TestClusterSamplerWithoutAStoreCannotTellTheTenantsCells(t *testing.T) {
	if _, err := (ClusterSampler{}).TenantPods(context.Background()); err == nil {
		t.Fatal("TenantPods without a metrics store = nil error")
	}
}

// A context named twice is one cell.
func TestCellContextsCountsEachCellOnce(t *testing.T) {
	if n := cellContexts([]string{"core", "cell-0", "cell-0", "cell-1", "build"}); n != 2 {
		t.Errorf("cells = %d, want 2", n)
	}
}
