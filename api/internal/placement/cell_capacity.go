// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package placement

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/getloopscale/loop-runtime/api/internal/metrics"
	loopruntimeerrors "github.com/getloopscale/loop-runtime/pkg/errors"
)

// Demand is CPU and memory that pods request from their cell.
type Demand struct {
	CPUMillis   int64
	MemoryBytes int64
}

// Plus is d and o together.
func (d Demand) Plus(o Demand) Demand {
	return Demand{CPUMillis: d.CPUMillis + o.CPUMillis, MemoryBytes: d.MemoryBytes + o.MemoryBytes}
}

// Minus is d without o, each dimension on its own, and may be negative.
func (d Demand) Minus(o Demand) Demand {
	return Demand{CPUMillis: d.CPUMillis - o.CPUMillis, MemoryBytes: d.MemoryBytes - o.MemoryBytes}
}

// Times is d n times.
func (d Demand) Times(n int64) Demand {
	return Demand{CPUMillis: d.CPUMillis * n, MemoryBytes: d.MemoryBytes * n}
}

// Growth is the part of d above zero in each dimension: what a change adds.
func (d Demand) Growth() Demand {
	return Demand{CPUMillis: max(d.CPUMillis, 0), MemoryBytes: max(d.MemoryBytes, 0)}
}

// IsZero reports a demand that adds nothing.
func (d Demand) IsZero() bool { return d.CPUMillis <= 0 && d.MemoryBytes <= 0 }

// FitsIn reports whether d fits in free, CPU and memory both.
func (d Demand) FitsIn(free Demand) bool {
	return d.CPUMillis <= free.CPUMillis && d.MemoryBytes <= free.MemoryBytes
}

// What a capacity refusal was for, the label of
// loop_runtime_placement_capacity_refusals_total.
const (
	RefusalSignup = "signup"
	RefusalDeploy = "deploy"
	RefusalScale  = "scale"
)

// CapacityRefusalReasons are every reason a capacity refusal is counted under.
var CapacityRefusalReasons = []string{RefusalSignup, RefusalDeploy, RefusalScale}

// A counter with labels has no series before its first increment, and
// LoopRuntimeCellCapacityRefusals reads this one: without a refusal yet the
// alert would read nothing at all. Every reason is exported at zero from boot.
func init() {
	for _, reason := range CapacityRefusalReasons {
		metrics.PlacementCapacityRefusals.WithLabelValues(reason)
	}
}

// CapacityRetryAfter is the wait a capacity refusal suggests: a usage sample
// and the settle time of the reservations it may be waiting for.
const CapacityRetryAfter = 2 * time.Minute

// Reservations. A deploy, a scale or a new tenant admitted on a cell reserves
// what it adds there until the cell's usage sample can see its pods. The pods
// exist some seconds after the GitOps write (the sync, then the controller), so
// a reservation keeps counting until a sample taken ReservationSettle after it,
// and never past ReservationTTL, so one that a failed delivery orphaned does not
// hold the cell. Both live in the database, where every API replica reads them
// under the placement lock.
const (
	ReservationSettle = 2 * time.Minute
	ReservationTTL    = 15 * time.Minute
)

// ErrCellCapacityExhausted is a request the tenant's cell cannot reach. The
// concrete error is a *CapacityError. Nothing was written.
var ErrCellCapacityExhausted = errors.New("placement: cell capacity exhausted")

// CapacityError is a refusal for lack of room on a cell: what the request adds
// and what the cell can still reach, after what earlier admissions reserved.
type CapacityError struct {
	// CellID is the tenant's cell, or the eligible cell that came closest for
	// a new tenant.
	CellID string
	// Demand is what the request adds to the cell.
	Demand Demand
	// Reachable is what the cell can still reach.
	Reachable Demand
}

func (e *CapacityError) Error() string {
	return fmt.Sprintf("placement: cell %s cannot reach %dm CPU and %s memory (it reaches %dm CPU and %s)",
		e.CellID, e.Demand.CPUMillis, formatBytes(e.Demand.MemoryBytes), e.Reachable.CPUMillis, formatBytes(e.Reachable.MemoryBytes))
}

// Is makes errors.Is(err, ErrCellCapacityExhausted) hold.
func (e *CapacityError) Is(target error) bool { return target == ErrCellCapacityExhausted }

// Shortfall is what the cell lacks, per dimension.
func (e *CapacityError) Shortfall() Demand { return e.Demand.Minus(e.Reachable).Growth() }

// Problem is the refusal a client reads: CELL_CAPACITY_EXHAUSTED (HTTP 503),
// with the cell, the shortfall and what to do.
func (e *CapacityError) Problem() *loopruntimeerrors.LoopRuntimeError {
	short := e.Shortfall()
	return loopruntimeerrors.NewLoopRuntimeError(loopruntimeerrors.ErrCellCapacityExhausted.Code, fmt.Sprintf(
		"Cell %s has no room for this right now: it needs %dm CPU and %s memory more, and the cell can reach %dm CPU and %s (short by %dm CPU and %s). "+
			"Retry in %d seconds, after running pods finish or the cell grows; if it keeps failing, contact support to add capacity.",
		e.CellID, e.Demand.CPUMillis, formatBytes(e.Demand.MemoryBytes), max(e.Reachable.CPUMillis, 0), formatBytes(max(e.Reachable.MemoryBytes, 0)),
		short.CPUMillis, formatBytes(short.MemoryBytes), int(CapacityRetryAfter.Seconds())))
}

func formatBytes(b int64) string {
	const mi = 1 << 20
	switch {
	case b >= 1<<30:
		return fmt.Sprintf("%.1f GiB", float64(b)/(1<<30))
	case b >= mi || b <= -mi:
		return fmt.Sprintf("%d MiB", b/mi)
	default:
		return fmt.Sprintf("%d B", b)
	}
}

// EnvironmentDemand is the demand admitted for the pods of one environment.
type EnvironmentDemand struct {
	CellID string
	// Demand is all the environment's pods, as last admitted.
	Demand Demand
	// Reserved is the part of Demand the cell's sample may not see yet.
	Reserved Demand
	// AdmittedAt is when it was admitted, on the API's clock.
	AdmittedAt time.Time
}

// EnvironmentDemandStore keeps the demand admitted per environment.
type EnvironmentDemandStore interface {
	// EnvironmentDemand returns the environment's last admitted demand, and
	// false when none was admitted.
	EnvironmentDemand(ctx context.Context, tenantID, projectID, environment string) (EnvironmentDemand, bool, error)
	// SaveEnvironmentDemand records the environment's admitted demand.
	SaveEnvironmentDemand(ctx context.Context, tenantID, projectID, environment string, d EnvironmentDemand) error
	// ReservedSince sums Reserved over the environments of cellID admitted
	// after since.
	ReservedSince(ctx context.Context, cellID string, since time.Time) (Demand, error)
}

// WithEntryDemand returns a copy of the engine that reserves entry on the cell
// of each tenant it places.
//
// The entry footprint is one app as the renderer deploys it by default
// (manifests.DefaultAppDemand: 2 replicas of the default requests), not the
// plan's ceiling. The ceiling of a pro tenant (10 apps per project, 5 replicas
// each) would refuse every pro tenant on today's cells, and it is not what a
// new tenant runs. What holds a cell's capacity is the admission of every
// deploy and scale with the exact demand of its render (AdmitDemand); the
// entry reserve only keeps a burst of signups in one sample window from
// landing whole on one cell.
func (e *RoundRobinEngine) WithEntryDemand(entry Demand) *RoundRobinEngine {
	cp := e.clone()
	cp.entryDemand = entry
	return cp
}

// WithEnvironmentDemands returns a copy of the engine that admits deploys and
// scales against the cells' reachable capacity, recording them in store.
func (e *RoundRobinEngine) WithEnvironmentDemands(store EnvironmentDemandStore) *RoundRobinEngine {
	cp := e.clone()
	cp.demands = store
	return cp
}

// AdmitRequest is a change to the pods of an environment.
type AdmitRequest struct {
	TenantID    string
	ProjectID   string
	Environment string
	// Demand is all the environment's pods once the change is delivered.
	Demand Demand
	// Reason is what the change is, RefusalDeploy or RefusalScale.
	Reason string
}

// AdmitDemand admits a change to an environment's pods on the tenant's cell
// and reserves what it adds there, or refuses it with a *CapacityError. Call
// it before the change is written to GitOps. Only growth is measured: a change
// that adds nothing (a redeploy of the same apps, a scale down) is admitted and
// recorded.
//
// The cell is measured as placement measures it: its reachable CPU and memory
// in the latest usage sample, less what the cell's reservations hold. Without
// a fresh sample the change is admitted and the reason logged, as placement
// falls back to the tenant count: an unreadable metrics store must not stop
// every deploy.
func (e *RoundRobinEngine) AdmitDemand(ctx context.Context, req AdmitRequest) error {
	return e.admit(ctx, req, true)
}

// CheckDemand is AdmitDemand without the reservation and the record: the
// early refusal of a deploy request, before its build. The build's admission
// is the one that reserves.
func (e *RoundRobinEngine) CheckDemand(ctx context.Context, req AdmitRequest) error {
	return e.admit(ctx, req, false)
}

func (e *RoundRobinEngine) admit(ctx context.Context, req AdmitRequest, record bool) error {
	if e.demands == nil {
		return nil
	}
	run := func(ctx context.Context) error { return e.admitLocked(ctx, req, record) }
	if record && e.serialize != nil {
		return e.serialize(ctx, run)
	}
	return run(ctx)
}

func (e *RoundRobinEngine) admitLocked(ctx context.Context, req AdmitRequest, record bool) error {
	cellID, err := e.querier.GetTenantCellID(ctx, req.TenantID)
	if err != nil {
		return fmt.Errorf("placement: cell of tenant %s: %w", req.TenantID, err)
	}
	prev, found, err := e.demands.EnvironmentDemand(ctx, req.TenantID, req.ProjectID, req.Environment)
	if err != nil {
		return fmt.Errorf("placement: admitted demand of %s/%s/%s: %w", req.TenantID, req.ProjectID, req.Environment, err)
	}
	if !found || prev.CellID != cellID {
		prev = EnvironmentDemand{} // its pods, if any, are on another cell now
	}
	growth := req.Demand.Minus(prev.Demand).Growth()

	free, sampledAt, reason, err := e.reachable(ctx, cellID)
	if err != nil {
		return err
	}
	if !growth.IsZero() {
		if reason != "" {
			if e.logger != nil {
				e.logger.Warn("placement: cell usage unavailable, admitting without a capacity check",
					"cell", cellID, "tenant", req.TenantID, "project", req.ProjectID, "environment", req.Environment, "reason", reason)
			}
		} else if !growth.FitsIn(free) {
			metrics.PlacementCapacityRefusals.WithLabelValues(req.Reason).Inc()
			refusal := &CapacityError{CellID: cellID, Demand: growth, Reachable: free}
			if e.logger != nil {
				e.logger.Warn("placement: capacity refused", "reason", req.Reason, "tenant", req.TenantID,
					"project", req.ProjectID, "environment", req.Environment, "error", refusal)
			}
			return refusal
		}
	}
	if !record {
		return nil
	}
	now := e.clock()
	// What the previous admission reserved still counts while no sample can
	// see its pods, and the new reserve adds to it.
	carried := Demand{}
	if !prev.AdmittedAt.IsZero() && prev.AdmittedAt.After(e.reservationSince(sampledAt, now)) {
		carried = prev.Reserved
	}
	reserved := carried.Plus(growth)
	reserved = Demand{CPUMillis: min(reserved.CPUMillis, req.Demand.CPUMillis), MemoryBytes: min(reserved.MemoryBytes, req.Demand.MemoryBytes)}.Growth()
	err = e.demands.SaveEnvironmentDemand(ctx, req.TenantID, req.ProjectID, req.Environment, EnvironmentDemand{
		CellID: cellID, Demand: req.Demand, Reserved: reserved, AdmittedAt: now,
	})
	if err != nil {
		return fmt.Errorf("placement: record admitted demand of %s/%s/%s: %w", req.TenantID, req.ProjectID, req.Environment, err)
	}
	return nil
}

// reachable is what cellID can still reach: its latest usage sample less the
// cell's reservations. A non-empty reason says there is no fresh sample.
func (e *RoundRobinEngine) reachable(ctx context.Context, cellID string) (Demand, time.Time, string, error) {
	if e.usage == nil {
		return Demand{}, time.Time{}, "placement has no usage source", nil
	}
	samples, err := e.usage.CellUsage(ctx)
	if err != nil {
		return Demand{}, time.Time{}, fmt.Sprintf("read usage: %v", err), nil
	}
	u, ok := samples[cellID]
	if !ok {
		return Demand{}, time.Time{}, fmt.Sprintf("no usage sample for %s", cellID), nil
	}
	if age := e.clock().Sub(u.SampledAt); age > e.usageMaxAge {
		return Demand{}, time.Time{}, fmt.Sprintf("usage sample of %s is %s old (bound %s)", cellID, age.Round(time.Second), e.usageMaxAge), nil
	}
	reserved, err := e.reserved(ctx, cellID, u.SampledAt)
	if err != nil {
		return Demand{}, time.Time{}, "", err
	}
	free := Demand{CPUMillis: u.FreeCPUMillis(), MemoryBytes: u.FreeMemoryBytes()}
	return free.Minus(reserved), u.SampledAt, "", nil
}

// reserved is what cellID's reservations hold against a sample taken at
// sampledAt: the entry footprint of each tenant placed after the sample (a new
// tenant has no pods until it deploys), and what the deploys and scales
// admitted within the settle time before the sample added.
func (e *RoundRobinEngine) reserved(ctx context.Context, cellID string, sampledAt time.Time) (Demand, error) {
	placed, err := e.querier.TenantsPlacedSince(ctx, cellID, sampledAt)
	if err != nil {
		return Demand{}, fmt.Errorf("placement: count tenants placed on %s since its sample: %w", cellID, err)
	}
	total := e.entryDemand.Times(int64(placed))
	if e.demands == nil {
		return total, nil
	}
	admitted, err := e.demands.ReservedSince(ctx, cellID, e.reservationSince(sampledAt, e.clock()))
	if err != nil {
		return Demand{}, fmt.Errorf("placement: read reservations of %s: %w", cellID, err)
	}
	return total.Plus(admitted), nil
}

// reservationSince is the oldest admission that still holds a reservation
// against a sample taken at sampledAt.
func (e *RoundRobinEngine) reservationSince(sampledAt, now time.Time) time.Time {
	since := sampledAt.Add(-ReservationSettle)
	if ttl := now.Add(-ReservationTTL); ttl.After(since) {
		since = ttl
	}
	return since
}

func (e *RoundRobinEngine) clock() time.Time {
	if e.now == nil {
		return time.Now()
	}
	return e.now()
}
