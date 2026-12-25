// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package placement

import (
	"context"
	"fmt"
	"testing"
	"time"
)

// The preprod capacity run 50612388797 (getloopscale/loop-runtime#988), after its first step:
//
//	cell-0: t3.large (system node group) + 2 x m6a.large (Karpenter, 4 of the pool's 6 vCPU)
//	        + c8i-flex.2xlarge (the sandbox node, tainted loopsandbox=firecracker:NoSchedule);
//	        13.7 cores allocatable, 5.365 requested
//	cell-1: t3.large; 1.93 allocatable, 1.765 requested; its pool of 6 vCPU unused
//
// Counting only the nodes a cell has now, cell-0 had 8.335 cores free and cell-1 0.165, so
// every tenant went to cell-0 and cell-1's pool never grew: the cell that already grew looks
// emptiest. What a cell can reach is its untainted nodes plus what its pool can still add.
// How much of cell-0's 5.365 cores the sandbox node's pods request was not recorded, so the
// test holds for every split up to 3.5 cores.
func TestReachableHeadroomPicksTheCellWhosePoolCanStillGrow(t *testing.T) {
	const (
		cell0Untainted = 3 * 1930 // t3.large + 2 x m6a.large
		cell0Requested = 5365
	)
	for _, onSandbox := range []int64{0, 1000, 2000, 3500} {
		t.Run(fmt.Sprintf("%dm requested on the sandbox node", onSandbox), func(t *testing.T) {
			q := &usageQuerier{counts: map[string]int{"cell-0": 2, "cell-1": 0}}
			usage := fixedUsage{
				"cell-0": {
					AllocatableCPUMillis:  cell0Untainted,
					RequestedCPUMillis:    cell0Requested - onSandbox,
					PoolCPUHeadroomMillis: 6000 - 4000,
					AllocatablePods:       35 + 2*29, ScheduledPods: 80,
					SampledAt: usageNow.Add(-30 * time.Second),
				},
				"cell-1": {
					AllocatableCPUMillis:  1930,
					RequestedCPUMillis:    1765,
					PoolCPUHeadroomMillis: 6000,
					AllocatablePods:       35, ScheduledPods: 32,
					SampledAt: usageNow.Add(-30 * time.Second),
				},
			}

			got, err := loadAware(q, usage, "cell-0", "cell-1").AssignCell(context.Background())

			if err != nil || got != "cell-1" {
				t.Fatalf("AssignCell = %q, %v; want cell-1, whose pool can still add 6 vCPU", got, err)
			}
		})
	}
}

// The free CPU a cell can reach: its untainted nodes and its pool's unprovisioned limit, less
// what its pods request and what waits for a node.
func TestCellUsageFreeCountsThePoolsUnprovisionedLimit(t *testing.T) {
	u := CellUsage{
		AllocatableCPUMillis: 1930, PoolCPUHeadroomMillis: 6000, RequestedCPUMillis: 1765, PendingCPUMillis: 200,
		AllocatableMemoryBytes: 8 << 30, PoolMemoryHeadroomBytes: 24 << 30, RequestedMemoryBytes: 3 << 30, PendingMemoryBytes: 1 << 30,
	}
	if got := u.FreeCPUMillis(); got != 1930+6000-1765-200 {
		t.Errorf("FreeCPUMillis = %d", got)
	}
	if got := u.FreeMemoryBytes(); got != (8+24-3-1)<<30 {
		t.Errorf("FreeMemoryBytes = %d", got)
	}
}

// With the same free CPU, the cell with more memory it can reach wins, then pod slots.
func TestReachableHeadroomBreaksACPUTieOnMemory(t *testing.T) {
	q := &usageQuerier{counts: map[string]int{"cell-0": 0, "cell-1": 0}}
	at := usageNow.Add(-10 * time.Second)
	usage := fixedUsage{
		"cell-0": {AllocatableCPUMillis: 1930, PoolCPUHeadroomMillis: 6000, AllocatableMemoryBytes: 8 << 30, PoolMemoryHeadroomBytes: 8 << 30, AllocatablePods: 100, SampledAt: at},
		"cell-1": {AllocatableCPUMillis: 1930, PoolCPUHeadroomMillis: 6000, AllocatableMemoryBytes: 8 << 30, PoolMemoryHeadroomBytes: 24 << 30, AllocatablePods: 35, SampledAt: at},
	}

	got, err := loadAware(q, usage, "cell-0", "cell-1").AssignCell(context.Background())

	if err != nil || got != "cell-1" {
		t.Fatalf("AssignCell = %q, %v; want cell-1, with 16 GiB more memory to reach", got, err)
	}
}

// A stale sample is not trusted however much room its pool showed: the decision falls back
// to the tenant count.
func TestReachableHeadroomFallsBackOnAStaleSample(t *testing.T) {
	q := &usageQuerier{counts: map[string]int{"cell-0": 0, "cell-1": 3}}
	usage := fixedUsage{
		"cell-0": {AllocatableCPUMillis: 1930, RequestedCPUMillis: 1900, SampledAt: usageNow.Add(-10 * time.Second)},
		"cell-1": {AllocatableCPUMillis: 1930, PoolCPUHeadroomMillis: 6000, SampledAt: usageNow.Add(-10 * time.Minute)},
	}
	engine := loadAware(q, usage, "cell-0", "cell-1")

	got, err := engine.AssignCell(context.Background())

	if err != nil || got != "cell-0" || engine.lastRule() != RuleTenantCountFallback {
		t.Fatalf("AssignCell = %q, %v, rule %q; want cell-0 by tenant count (fallback)", got, err, engine.lastRule())
	}
}
