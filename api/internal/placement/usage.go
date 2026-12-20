// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package placement

import (
	"context"
	"sort"
	"time"
)

// CellUsage is one sample of a cell's compute, read from the cell's own
// Kubernetes API: what its nodes can hold and what its pods ask for.
type CellUsage struct {
	// AllocatableCPUMillis is the CPU the cell's schedulable nodes offer.
	AllocatableCPUMillis int64
	// RequestedCPUMillis is the CPU requested by the pods scheduled on them.
	RequestedCPUMillis int64
	// PendingCPUMillis is the CPU requested by pods that wait for a node: demand
	// the cell already owes, which Karpenter may not be able to meet.
	PendingCPUMillis int64
	// AllocatablePods is the pod slots of the schedulable nodes.
	AllocatablePods int64
	// ScheduledPods is the pods bound to a node and not finished.
	ScheduledPods int64
	// SampledAt is when the sample was read.
	SampledAt time.Time
}

// FreeCPUMillis is the CPU left once scheduled and pending pods are served.
func (u CellUsage) FreeCPUMillis() int64 {
	return u.AllocatableCPUMillis - u.RequestedCPUMillis - u.PendingCPUMillis
}

// FreePodSlots is the pod slots left on the cell's nodes.
func (u CellUsage) FreePodSlots() int64 {
	return u.AllocatablePods - u.ScheduledPods
}

// CellUsageSource answers the latest usage sample of each cell it measured.
type CellUsageSource interface {
	CellUsage(ctx context.Context) (map[string]CellUsage, error)
}

// The rule a placement decision followed, the label of
// loop_runtime_placement_decisions_total.
const (
	// RuleUsage picked the eligible cell with the most free CPU.
	RuleUsage = "usage"
	// RuleTenantCount picked the eligible cell with the fewest tenants: the
	// engine has no usage source.
	RuleTenantCount = "tenant_count"
	// RuleTenantCountFallback is RuleTenantCount because a usage sample was
	// missing or older than the bound.
	RuleTenantCountFallback = "tenant_count_fallback"
)

// DefaultTenantReserveMillis is the CPU a tenant placed after a cell's usage
// sample is assumed to take there until the next sample sees its pods.
const DefaultTenantReserveMillis = 500

// WithUsage returns a copy of the engine that places by measured usage. A
// sample older than maxAge (or none) makes the decision fall back to the
// tenant count for every cell. now is the clock (time.Now in production).
func (e *RoundRobinEngine) WithUsage(source CellUsageSource, maxAge time.Duration, now func() time.Time) *RoundRobinEngine {
	cp := e.clone()
	cp.usage = source
	cp.usageMaxAge = maxAge
	cp.now = now
	if cp.tenantReserveMillis == 0 {
		cp.tenantReserveMillis = DefaultTenantReserveMillis
	}
	return cp
}

// WithTenantReserve returns a copy of the engine that reserves millis of CPU on
// a cell for each tenant placed there after the cell's usage sample.
func (e *RoundRobinEngine) WithTenantReserve(millis int64) *RoundRobinEngine {
	cp := e.clone()
	cp.tenantReserveMillis = millis
	return cp
}

// candidate is an eligible cell and what placement compares about it.
type candidate struct {
	cellID   string
	tenants  int
	freeCPU  int64
	freePods int64
}

// pickByUsage orders by free CPU, then free pod slots, then tenant count, then
// cell id, so the decision is the same whatever order the router lists cells in.
func pickByUsage(cands []candidate) string {
	sort.Slice(cands, func(i, j int) bool {
		a, b := cands[i], cands[j]
		if a.freeCPU != b.freeCPU {
			return a.freeCPU > b.freeCPU
		}
		if a.freePods != b.freePods {
			return a.freePods > b.freePods
		}
		if a.tenants != b.tenants {
			return a.tenants < b.tenants
		}
		return a.cellID < b.cellID
	})
	return cands[0].cellID
}

// pickByTenantCount is the fewest tenants, then the cell id.
func pickByTenantCount(cands []candidate) string {
	sort.Slice(cands, func(i, j int) bool {
		if cands[i].tenants != cands[j].tenants {
			return cands[i].tenants < cands[j].tenants
		}
		return cands[i].cellID < cands[j].cellID
	})
	return cands[0].cellID
}
