// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package placement

import (
	"context"
	"errors"
	"testing"
	"time"
)

// usageQuerier is a TenantCellQuerier with cell statuses and the tenants
// placed after a given instant, the state load-aware placement reads.
type usageQuerier struct {
	counts      map[string]int
	capacities  map[string]int
	closed      map[string]string
	placedSince map[string]int // tenants placed on a cell after its usage sample
}

func (q *usageQuerier) CountByCell(context.Context) (map[string]int, error) { return q.counts, nil }
func (q *usageQuerier) GetTenantCellID(context.Context, string) (string, error) {
	return "", errors.New("not used")
}
func (q *usageQuerier) CapacityByCell(context.Context) (map[string]int, error) {
	return q.capacities, nil
}
func (q *usageQuerier) ClosedCells(context.Context) (map[string]string, error) {
	return q.closed, nil
}
func (q *usageQuerier) TenantsPlacedSince(_ context.Context, cellID string, _ time.Time) (int, error) {
	return q.placedSince[cellID], nil
}

type fixedUsage map[string]CellUsage

func (f fixedUsage) CellUsage(context.Context) (map[string]CellUsage, error) { return f, nil }

var usageNow = time.Date(2026, 12, 20, 8, 0, 0, 0, time.UTC)

// sample is a cell with two m6a.large-sized nodes (2 x 1930m, 2 x 29 pods).
func sample(requestedMillis, pendingMillis, scheduledPods int64, age time.Duration) CellUsage {
	return CellUsage{
		AllocatableCPUMillis: 3860,
		RequestedCPUMillis:   requestedMillis,
		PendingCPUMillis:     pendingMillis,
		AllocatablePods:      58,
		ScheduledPods:        scheduledPods,
		SampledAt:            usageNow.Add(-age),
	}
}

func loadAware(q *usageQuerier, usage fixedUsage, cells ...string) *RoundRobinEngine {
	return NewRoundRobinEngine(newMultiCellRouter(cells...), q, 500).
		WithUsage(usage, 2*time.Minute, func() time.Time { return usageNow })
}

// The defect behind getloopscale/loop-runtime#980's capacity run: counting
// tenants sends the next tenant to the cell with fewer tenants even when that
// cell runs ten apps. Placement follows the requested CPU instead.
func TestLoadAwarePlacementPicksTheCellWithMoreFreeCPU(t *testing.T) {
	q := &usageQuerier{counts: map[string]int{"cell-0": 1, "cell-1": 2}}
	usage := fixedUsage{
		"cell-0": sample(3300, 0, 40, 10*time.Second), // one tenant, ten apps
		"cell-1": sample(400, 0, 8, 10*time.Second),   // two empty tenants
	}

	got, err := loadAware(q, usage, "cell-0", "cell-1").AssignCell(context.Background())

	if err != nil || got != "cell-1" {
		t.Fatalf("AssignCell = %q, %v; want cell-1, the cell with free CPU", got, err)
	}
}

// Pods Karpenter has not placed yet are demand the cell already owes: a cell
// whose apps wait for a node is not the free one.
func TestLoadAwarePlacementCountsPendingPodsAsDemand(t *testing.T) {
	q := &usageQuerier{counts: map[string]int{"cell-0": 1, "cell-1": 1}}
	usage := fixedUsage{
		"cell-0": sample(1000, 2500, 20, 10*time.Second),
		"cell-1": sample(2000, 0, 20, 10*time.Second),
	}

	got, err := loadAware(q, usage, "cell-0", "cell-1").AssignCell(context.Background())

	if err != nil || got != "cell-1" {
		t.Fatalf("AssignCell = %q, %v; want cell-1 (cell-0 owes 2500m of pending pods)", got, err)
	}
}

// A sample is minutes old while tenants arrive in a burst: each tenant placed
// on a cell after its sample reserves CPU there, so a burst spreads instead of
// landing whole on the cell that looked freest.
func TestLoadAwarePlacementReservesCPUForTenantsPlacedAfterTheSample(t *testing.T) {
	q := &usageQuerier{
		counts:      map[string]int{"cell-0": 4, "cell-1": 1},
		placedSince: map[string]int{"cell-0": 3},
	}
	usage := fixedUsage{
		"cell-0": sample(400, 0, 8, 30*time.Second),
		"cell-1": sample(1200, 0, 12, 30*time.Second),
	}
	engine := loadAware(q, usage, "cell-0", "cell-1").WithEntryDemand(Demand{CPUMillis: 500})

	got, err := engine.AssignCell(context.Background())

	// cell-0: 3860-400-3x500 = 1960 free; cell-1: 3860-1200 = 2660 free.
	if err != nil || got != "cell-1" {
		t.Fatalf("AssignCell = %q, %v; want cell-1 once cell-0's new tenants are reserved", got, err)
	}
}

// Free pod slots break a CPU tie, and the tenant count breaks a full tie.
func TestLoadAwarePlacementBreaksTiesByPodSlotsThenTenants(t *testing.T) {
	q := &usageQuerier{counts: map[string]int{"cell-0": 3, "cell-1": 2, "cell-2": 1}}
	usage := fixedUsage{
		"cell-0": sample(1000, 0, 10, time.Second),
		"cell-1": sample(1000, 0, 30, time.Second),
		"cell-2": sample(1000, 0, 30, time.Second),
	}

	got, err := loadAware(q, usage, "cell-1", "cell-2", "cell-0").AssignCell(context.Background())

	if err != nil || got != "cell-0" {
		t.Fatalf("AssignCell = %q, %v; want cell-0 (most free pod slots)", got, err)
	}
	usage["cell-0"] = sample(1000, 0, 30, time.Second)
	got, err = loadAware(q, usage, "cell-1", "cell-2", "cell-0").AssignCell(context.Background())
	if err != nil || got != "cell-2" {
		t.Fatalf("AssignCell = %q, %v; want cell-2 (fewest tenants)", got, err)
	}
}

// A usage sample older than the bound, or a cell with no sample, is not
// compared against fresh ones: the decision falls back to the tenant count for
// every cell, and says so.
func TestLoadAwarePlacementFallsBackToTenantCountOnStaleUsage(t *testing.T) {
	for name, usage := range map[string]fixedUsage{
		"stale": {
			"cell-0": sample(3300, 0, 40, 10*time.Second),
			"cell-1": sample(400, 0, 8, 3*time.Minute),
		},
		"missing": {
			"cell-0": sample(3300, 0, 40, 10*time.Second),
		},
	} {
		t.Run(name, func(t *testing.T) {
			q := &usageQuerier{counts: map[string]int{"cell-0": 1, "cell-1": 2}}
			engine := loadAware(q, usage, "cell-0", "cell-1")

			got, err := engine.AssignCell(context.Background())

			if err != nil || got != "cell-0" {
				t.Fatalf("AssignCell = %q, %v; want cell-0, the tenant-count pick", got, err)
			}
			if rule := engine.lastRule(); rule != RuleTenantCountFallback {
				t.Fatalf("rule = %q; want %q", rule, RuleTenantCountFallback)
			}
		})
	}
}

// A cell that is draining, in maintenance or retired takes no new tenant (#784),
// however free it is; a cell at its tenant capacity neither.
func TestLoadAwarePlacementSkipsIneligibleCells(t *testing.T) {
	for _, status := range []string{"draining", "maintenance", "retired"} {
		t.Run(status, func(t *testing.T) {
			q := &usageQuerier{
				counts:     map[string]int{"cell-0": 5, "cell-1": 0, "cell-2": 2},
				capacities: map[string]int{"cell-2": 2},
				closed:     map[string]string{"cell-1": status},
			}
			usage := fixedUsage{
				"cell-0": sample(3000, 0, 40, time.Second),
				"cell-1": sample(0, 0, 0, time.Second),
				"cell-2": sample(0, 0, 0, time.Second),
			}

			got, err := loadAware(q, usage, "cell-0", "cell-1", "cell-2").AssignCell(context.Background())

			if err != nil || got != "cell-0" {
				t.Fatalf("AssignCell = %q, %v; want cell-0, the only eligible cell", got, err)
			}
		})
	}
}

// The tenant-count rule (no usage source) skips closed cells too (#784).
func TestTenantCountPlacementSkipsClosedCells(t *testing.T) {
	q := &usageQuerier{
		counts: map[string]int{"cell-0": 5, "cell-1": 0},
		closed: map[string]string{"cell-1": "draining"},
	}

	got, err := NewRoundRobinEngine(newMultiCellRouter("cell-0", "cell-1"), q, 500).AssignCell(context.Background())

	if err != nil || got != "cell-0" {
		t.Fatalf("AssignCell = %q, %v; want cell-0 (cell-1 is draining)", got, err)
	}
}

// With every cell closed there is nothing to pick, and the caller may retry.
func TestPlacementWithEveryCellClosedIsUnavailable(t *testing.T) {
	q := &usageQuerier{closed: map[string]string{"cell-0": "maintenance"}}

	_, err := NewRoundRobinEngine(newMultiCellRouter("cell-0"), q, 500).AssignCell(context.Background())

	if !IsUnavailable(err) {
		t.Fatalf("err = %v; want ErrNoCellAvailable", err)
	}
}
