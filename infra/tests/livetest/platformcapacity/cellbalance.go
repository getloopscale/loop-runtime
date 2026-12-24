// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package platformcapacity

import (
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"sort"
	"strings"
)

// StopPlacementImbalance stops a run whose tenants all landed on one cell while another
// cell was freer (getloopscale/loop-runtime#980). The run's numbers then measure one cell
// and not the platform, and the live test fails on it.
const StopPlacementImbalance = "placement imbalance"

// TenantPods is the number of app pods of each tenant on each cell: tenant id, then cell.
type TenantPods map[string]map[string]int

// CellPlacement is one cell after a step: the run's tenants that have app pods there, those
// pods, and the CPU the cell has left (allocatable minus the requests of its active pods).
type CellPlacement struct {
	Cell    string  `json:"cell"`
	Tenants int     `json:"tenants"`
	AppPods int     `json:"app_pods"`
	CPUFree float64 `json:"cpu_free_cores"`
	// CPUReachable is the CPU the cell can reach (ClusterSample.CPUReachableFree), or CPUFree
	// where the sample has no such number. The imbalance guard compares it.
	CPUReachable float64 `json:"cpu_reachable_free_cores"`
}

// PlacementSampler reads where the tenants' app pods run. A Sampler may be one; the run then
// keeps each step's cells and checks their balance.
type PlacementSampler interface {
	TenantPods(ctx context.Context) (TenantPods, error)
}

func isCell(cluster string) bool { return strings.HasPrefix(cluster, "cell-") }

// cellContexts counts the distinct cells among the kubectl contexts of a run.
func cellContexts(contexts []string) int { return len(cellNames(contexts)) }

// cellNames is the distinct cells among the kubectl contexts of a run, sorted.
func cellNames(contexts []string) []string {
	var cells []string
	for _, c := range contexts {
		if isCell(c) && !slices.Contains(cells, c) {
			cells = append(cells, c)
		}
	}
	slices.Sort(cells)
	return cells
}

func cpuFree(c ClusterSample) float64 {
	return math.Round((c.CPUAllocatable-c.CPURequested)*1000) / 1000
}

// reachableFree is the CPU a cell can reach, or its free CPU where the sample has no reach.
func reachableFree(c ClusterSample) float64 {
	if c.CPUReachableFree != nil {
		return math.Round(*c.CPUReachableFree*1000) / 1000
	}
	return cpuFree(c)
}

// CellPlacements counts, for each cell of clusters, the run's tenants and their app pods.
// A tenant counts on the cell that runs most of its pods; tenants outside the run do not
// count.
func CellPlacements(tenants []Tenant, pods TenantPods, clusters []ClusterSample) []CellPlacement {
	byCell := map[string]*CellPlacement{}
	var order []string
	for _, c := range clusters {
		if !isCell(c.Name) {
			continue
		}
		byCell[c.Name] = &CellPlacement{Cell: c.Name, CPUFree: cpuFree(c), CPUReachable: reachableFree(c)}
		order = append(order, c.Name)
	}
	for _, t := range tenants {
		home, most := "", 0
		cells := make([]string, 0, len(pods[t.TenantID]))
		for cell := range pods[t.TenantID] {
			cells = append(cells, cell)
		}
		sort.Strings(cells)
		for _, cell := range cells {
			n := pods[t.TenantID][cell]
			if p, ok := byCell[cell]; ok {
				p.AppPods += n
			}
			if n > most {
				home, most = cell, n
			}
		}
		if p, ok := byCell[home]; ok {
			p.Tenants++
		}
	}
	sort.Strings(order)
	out := make([]CellPlacement, 0, len(order))
	for _, name := range order {
		out = append(out, *byCell[name])
	}
	return out
}

// PlacementImbalance returns why the run must stop, or "". It stops when at least two of the
// run's tenants are placed, all on one cell, and another cell could reach more CPU both when
// the run began (baseline) and at the end of the step. Load-aware placement sends the first
// tenant to the cell that can reach more (#988), so this is placement ignoring load, or
// falling back to the tenant count
// (loop_runtime_placement_decisions_total{rule="tenant_count_fallback"}).
func PlacementImbalance(cells []CellPlacement, baseline []ClusterSample) string {
	placed, home := 0, ""
	for _, c := range cells {
		if c.Tenants > 0 {
			placed += c.Tenants
			if home != "" {
				return "" // tenants on more than one cell
			}
			home = c.Cell
		}
	}
	if placed < 2 {
		return ""
	}
	before := map[string]float64{}
	for _, c := range baseline {
		before[c.Name] = reachableFree(c)
	}
	var chosen CellPlacement
	for _, c := range cells {
		if c.Cell == home {
			chosen = c
		}
	}
	for _, c := range cells {
		if c.Cell == home {
			continue
		}
		if c.CPUReachable > chosen.CPUReachable && before[c.Cell] > before[home] {
			return fmt.Sprintf("%s: the run's %d tenants are all on %s (%.2f cores it can reach, %.2f at the start) while %s can reach %.2f (%.2f at the start); check loop_runtime_placement_decisions_total by rule",
				StopPlacementImbalance, placed, home, chosen.CPUReachable, before[home], c.Cell, c.CPUReachable, before[c.Cell])
		}
	}
	return ""
}

// tenantLabel is the label kube-state-metrics exports for the platform's tenant label on a
// pod (infra/helm/monitoring/values-kube-state-metrics.yaml).
const tenantLabel = "label_runtime_getloopscale_com_tenant"

// TenantPods implements PlacementSampler from the metrics store: the active (Pending or
// Running) pods of each tenant, per cell.
func (s ClusterSampler) TenantPods(ctx context.Context) (TenantPods, error) {
	if s.Metrics == nil {
		return nil, errors.New("no metrics store: the tenants' cells come from kube-state-metrics there")
	}
	by := s.Metrics.ClusterLabel
	query := fmt.Sprintf(`count by (%[1]s, %[2]s) (kube_pod_labels{%[2]s!=""} * on (%[1]s, namespace, pod) group_left () max by (%[1]s, namespace, pod) (kube_pod_status_phase{phase=~"Pending|Running"} == 1))`, by, tenantLabel)
	samples, err := s.Metrics.vector(ctx, query)
	if err != nil {
		return nil, err
	}
	out := TenantPods{}
	for _, sm := range samples {
		tenant, cell := sm.Metric[tenantLabel], sm.Metric[by]
		if tenant == "" || cell == "" {
			continue
		}
		if out[tenant] == nil {
			out[tenant] = map[string]int{}
		}
		out[tenant][cell] += int(sm.Value)
	}
	return out, nil
}
