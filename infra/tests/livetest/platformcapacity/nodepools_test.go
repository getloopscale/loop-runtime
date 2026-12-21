// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package platformcapacity

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func pool(cpu, memory string, capacity ...string) []NodePool {
	return []NodePool{{Name: "default", CPULimit: cpu, MemoryLimit: memory, CapacityTypes: capacity}}
}

// What preprod ran on 2026-12-20: the cells and build at 24 vCPU on Spot.
func spotPools() []ClusterNodePools {
	return []ClusterNodePools{
		{Cluster: "core", Pools: pool("4", "16Gi", "on-demand")},
		{Cluster: "build", Pools: pool("24", "96Gi", "spot")},
		{Cluster: "cell-0", Pools: pool("24", "96Gi", "spot")},
		{Cluster: "cell-1", Pools: pool("24", "96Gi", "spot")},
		{Cluster: "secrets", Pools: pool("2", "8Gi", "on-demand")},
	}
}

func row(model []Limit, tier, limit string) Limit {
	for _, l := range model {
		if l.Tier == tier && l.Limit == limit {
			return l
		}
	}
	return Limit{}
}

func contains(t *testing.T, what, text string, wants ...string) {
	t.Helper()
	for _, want := range wants {
		if !strings.Contains(text, want) {
			t.Errorf("%s lacks %q: %q", what, want, text)
		}
	}
}

// The model printed with a run states the NodePools the run met, not the ones the code was
// written for: run 50695365009 had cells of 24 vCPU on Spot and printed 6 on demand (#1053).
func TestTheReportStatesTheNodePoolsTheRunRead(t *testing.T) {
	h := newHarness(t)
	h.sampler.pools = spotPools()
	report := h.run(context.Background())
	dir := t.TempDir()
	if err := WriteReport(dir, report); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join(dir, "capacity.json"))
	if err != nil {
		t.Fatal(err)
	}
	var back struct {
		NodePools []ClusterNodePools `json:"node_pools"`
		Model     []Limit            `json:"capacity_model"`
	}
	if err := json.Unmarshal(raw, &back); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(back.NodePools, spotPools()) {
		t.Errorf("capacity.json keeps the NodePools %+v, the clusters held %+v", back.NodePools, spotPools())
	}

	const read = "Observed (read from the cluster at run start)"
	nodes := row(back.Model, "compute", "nodes")
	contains(t, "the nodes row", nodes.Value,
		"cell-0: pool default, CPU limit 24, memory 96Gi, spot", "cell-1: pool default, CPU limit 24, memory 96Gi, spot",
		"build: pool default, CPU limit 24, memory 96Gi, spot", "core: pool default, CPU limit 4, memory 16Gi, on-demand")
	contains(t, "the nodes bound", nodes.Bound, "cell-0 grows by 24 vCPU", "cell-1 grows by 24 vCPU")
	if nodes.Label != read {
		t.Errorf("the nodes row is labelled %q, want %q", nodes.Label, read)
	}
	// 24 vCPU is 12 large nodes of 1930m less 250m of daemonsets: 20160m, 201 app pods at
	// 100m, 100 apps, and 17 more from the system node group.
	perCell := row(back.Model, "compute", "app pods per cell")
	contains(t, "the app pods per cell row", perCell.Value, "cell-0: a 24 vCPU limit is 12 large nodes", "20160m, 201 app pods at 100m")
	contains(t, "the app pods per cell bound", perCell.Bound, "cell-0 about 117", "cell-1 about 117", "about 234 on the cells")
	contains(t, "the app pods per cell label", perCell.Label, read)
	build := row(back.Model, "builds", "build pool")
	contains(t, "the build pool row", build.Value, "up to 24 vCPU")
	contains(t, "the build pool bound", build.Bound, "about 48 more build steps")
	contains(t, "the build pool label", build.Label, read)

	summary, err := os.ReadFile(filepath.Join(dir, "summary.md"))
	if err != nil {
		t.Fatal(err)
	}
	contains(t, "summary.md", string(summary), "| compute | nodes | "+nodes.Value+" | "+nodes.Bound)
	for _, l := range back.Model {
		if text := l.Value + " " + l.Bound; strings.Contains(text, "6 each") || strings.Contains(text, "6 vCPU") {
			t.Errorf("the %s / %s row still states the written-in 6 vCPU pools: %q", l.Tier, l.Limit, text)
		}
	}
}

// A cluster whose NodePools could not be read is named in the rows, with no number in its
// place (#1053).
func TestTheModelSaysWhichClustersNodePoolsWereNotRead(t *testing.T) {
	pools := spotPools()
	pools[3] = ClusterNodePools{Cluster: "cell-1", Error: "the API of cell-1 does not answer"}
	pools[1] = ClusterNodePools{Cluster: "build", Error: "forbidden"}
	model := CapacityModel(pools)

	nodes := row(model, "compute", "nodes")
	contains(t, "the nodes row", nodes.Value, "cell-1: NodePools not read (the API of cell-1 does not answer)", "cell-0: pool default, CPU limit 24")
	contains(t, "the nodes bound", nodes.Bound, "cell-1: unknown, its NodePools were not read")
	contains(t, "the nodes label", nodes.Label, "not read: build, cell-1")
	perCell := row(model, "compute", "app pods per cell")
	contains(t, "the app pods per cell bound", perCell.Bound, "cell-0 about 117", "cell-1 unknown, its NodePools were not read")
	build := row(model, "builds", "build pool")
	contains(t, "the build pool row", build.Value, "build: NodePools not read (forbidden)")
	for _, l := range model {
		if text := l.Value + " " + l.Bound; strings.Contains(text, "6 each") || strings.Contains(text, "up to 12 vCPU") {
			t.Errorf("the %s / %s row falls back to the written-in pools: %q", l.Tier, l.Limit, text)
		}
	}

	none := row(CapacityModel(nil), "compute", "nodes")
	contains(t, "the nodes row of a run that read no NodePools", none.Value, "the run did not read the NodePools")
}

const nodePoolsJSON = `{"items":[{"metadata":{"name":"default"},"spec":{
 "limits":{"cpu":"24","memory":"96Gi"},
 "template":{"spec":{"requirements":[
  {"key":"node.kubernetes.io/instance-type","operator":"In","values":["m7i.large"]},
  {"key":"karpenter.sh/capacity-type","operator":"In","values":["spot"]}]}}}}]}`

func TestClusterSamplerReadsEveryClustersNodePools(t *testing.T) {
	var asked []string
	kubectl := func(_ context.Context, args ...string) (string, error) {
		line := strings.Join(args, " ")
		asked = append(asked, line)
		if strings.Contains(line, "--context build ") {
			return "", fmt.Errorf("nodepools.karpenter.sh is forbidden")
		}
		return nodePoolsJSON, nil
	}
	got := ClusterSampler{Contexts: []string{"cell-0", "build"}, Kubectl: kubectl}.NodePools(context.Background())

	want := []ClusterNodePools{
		{Cluster: "cell-0", Pools: pool("24", "96Gi", "spot")},
		{Cluster: "build", Error: "nodepools.karpenter.sh is forbidden"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("read %+v, want %+v", got, want)
	}
	for _, line := range asked {
		if !strings.Contains(line, "get nodepools.karpenter.sh -o json") {
			t.Errorf("kubectl %s", line)
		}
	}
}
