// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package placement

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	loopruntimeerrors "github.com/getloopscale/loop-runtime/pkg/errors"
)

// reachSample is a cell that can reach reachMillis of CPU and plenty of memory.
func reachSample(reachMillis int64, age time.Duration) CellUsage {
	return CellUsage{
		AllocatableCPUMillis:   reachMillis,
		AllocatableMemoryBytes: 64 << 30,
		AllocatablePods:        110,
		SampledAt:              usageNow.Add(-age),
	}
}

// preprodCells is the preprod capacity run of 2026-12-20 at the 40 apps step:
// cell-0 could reach 2225m and cell-1 405m.
func preprodCells() fixedUsage {
	return fixedUsage{
		"cell-0": reachSample(2225, 20*time.Second),
		"cell-1": reachSample(405, 20*time.Second),
	}
}

// tenantDemand is one tenant of that run: five apps of two replicas, about
// 112.5m per pod as measured.
var tenantDemand = Demand{CPUMillis: 1125, MemoryBytes: 1280 << 20}

// Two tenants of 1125m arrived in one sample window and both went to cell-0;
// three pods never ran. The second tenant cannot be booked onto cell-0 beyond
// its reach, and no other cell can take it.
func TestPlacementRefusesATenantNoCellCanReach(t *testing.T) {
	q := &usageQuerier{
		counts:      map[string]int{"cell-0": 3, "cell-1": 3},
		placedSince: map[string]int{},
	}
	engine := loadAware(q, preprodCells(), "cell-0", "cell-1").WithEntryDemand(tenantDemand)

	first, err := engine.AssignCell(context.Background())
	if err != nil || first != "cell-0" {
		t.Fatalf("first tenant: AssignCell = %q, %v; want cell-0", first, err)
	}
	q.placedSince["cell-0"] = 1 // the first tenant, placed after cell-0's sample

	second, err := engine.AssignCell(context.Background())

	if err == nil {
		t.Fatalf("second tenant placed on %q; cell-0 reaches 1100m after the first tenant and cell-1 405m, neither 1125m", second)
	}
	if !IsUnavailable(err) {
		t.Fatalf("err = %v; want a capacity refusal the caller may retry", err)
	}
	var refusal *CapacityError
	if !errors.As(err, &refusal) {
		t.Fatalf("err = %v; want a *CapacityError", err)
	}
	if refusal.CellID != "cell-0" || refusal.Reachable.CPUMillis != 1100 || refusal.Demand != tenantDemand {
		t.Fatalf("refusal = %+v; want cell-0 reaching 1100m against 1125m", refusal)
	}
	if short := refusal.Shortfall(); short.CPUMillis != 25 || short.MemoryBytes != 0 {
		t.Fatalf("shortfall = %+v; want 25m CPU and no memory", short)
	}
}

// A tenant that already exists is not refused: the idempotent signup changes
// nothing, keeps the tenant's cell and reserves nothing.
func TestPlacementLetsAnExistingTenantThroughWhenNoCellCanReachANewOne(t *testing.T) {
	q := &usageQuerier{counts: map[string]int{"cell-0": 3, "cell-1": 3}}
	engine := loadAware(q, fixedUsage{
		"cell-0": reachSample(100, 20*time.Second),
		"cell-1": reachSample(50, 20*time.Second),
	}, "cell-0", "cell-1").WithEntryDemand(tenantDemand)

	called := false
	err := engine.AssignAndExecute(context.Background(), func(context.Context, string) error {
		called = true // the tenant exists: nothing is inserted
		return nil
	})

	if err != nil || !called {
		t.Fatalf("AssignAndExecute = %v (callback ran: %v); an existing tenant must pass", err, called)
	}
}

// A new tenant inserted on a cell that cannot reach it is refused, so the
// serializer's transaction rolls the insert back.
func TestPlacementRefusesANewTenantInsertedWhereItCannotFit(t *testing.T) {
	q := &usageQuerier{counts: map[string]int{"cell-0": 3, "cell-1": 3}}
	engine := loadAware(q, fixedUsage{
		"cell-0": reachSample(100, 20*time.Second),
		"cell-1": reachSample(50, 20*time.Second),
	}, "cell-0", "cell-1").WithEntryDemand(tenantDemand)

	err := engine.AssignAndExecute(context.Background(), func(_ context.Context, cellID string) error {
		q.counts = map[string]int{"cell-0": 3, "cell-1": 3, cellID: q.counts[cellID] + 1}
		return nil
	})

	if !errors.Is(err, ErrCellCapacityExhausted) {
		t.Fatalf("AssignAndExecute = %v; want ErrCellCapacityExhausted", err)
	}
}

// demandStore is an EnvironmentDemandStore in memory.
type demandStore struct {
	rows map[string]EnvironmentDemand
}

func envKey(tenant, project, env string) string { return tenant + "/" + project + "/" + env }

func (s *demandStore) EnvironmentDemand(_ context.Context, tenant, project, env string) (EnvironmentDemand, bool, error) {
	d, ok := s.rows[envKey(tenant, project, env)]
	return d, ok, nil
}

func (s *demandStore) SaveEnvironmentDemand(_ context.Context, tenant, project, env string, d EnvironmentDemand) error {
	if s.rows == nil {
		s.rows = map[string]EnvironmentDemand{}
	}
	s.rows[envKey(tenant, project, env)] = d
	return nil
}

func (s *demandStore) ReservedSince(_ context.Context, cellID string, since time.Time) (Demand, error) {
	var total Demand
	for _, d := range s.rows {
		if d.CellID == cellID && d.AdmittedAt.After(since) {
			total = total.Plus(d.Reserved)
		}
	}
	return total, nil
}

// tenantCells is a usageQuerier that also answers each tenant's cell.
type tenantCells struct {
	usageQuerier
	cells map[string]string
}

func (q *tenantCells) GetTenantCellID(_ context.Context, tenantID string) (string, error) {
	return q.cells[tenantID], nil
}

func admission(store *demandStore) *RoundRobinEngine {
	q := &tenantCells{cells: map[string]string{"tn-a": "cell-0", "tn-b": "cell-0"}}
	return NewRoundRobinEngine(newMultiCellRouter("cell-0", "cell-1"), q, 500).
		WithUsage(preprodCells(), 2*time.Minute, func() time.Time { return usageNow }).
		WithEnvironmentDemands(store)
}

// The same run seen from the deploys: tenant a's 1125m was admitted on cell-0
// after its sample, and tenant b's 1125m does not fit the 1100m left. It is
// refused with the capacity error instead of a sync timeout five minutes later.
func TestAdmissionRefusesADeployBeyondTheCellsReach(t *testing.T) {
	store := &demandStore{}
	engine := admission(store)
	ctx := context.Background()

	if err := engine.AdmitDemand(ctx, AdmitRequest{TenantID: "tn-a", ProjectID: "shop", Environment: "production", Demand: tenantDemand, Reason: RefusalDeploy}); err != nil {
		t.Fatalf("tenant a: AdmitDemand = %v; 1125m fits in 2225m", err)
	}

	err := engine.AdmitDemand(ctx, AdmitRequest{TenantID: "tn-b", ProjectID: "shop", Environment: "production", Demand: tenantDemand, Reason: RefusalDeploy})

	var refusal *CapacityError
	if !errors.As(err, &refusal) {
		t.Fatalf("tenant b: AdmitDemand = %v; want a *CapacityError (1100m left for 1125m)", err)
	}
	if refusal.CellID != "cell-0" || refusal.Reachable.CPUMillis != 1100 {
		t.Fatalf("refusal = %+v; want cell-0 reaching 1100m", refusal)
	}
	if _, recorded, _ := store.EnvironmentDemand(ctx, "tn-b", "shop", "production"); recorded {
		t.Fatal("a refused deploy recorded a demand")
	}
	problem := refusal.Problem()
	if problem.Code != loopruntimeerrors.ErrCellCapacityExhausted.Code ||
		!strings.Contains(problem.Message, "cell-0") || !strings.Contains(problem.Message, "short by 25m CPU") {
		t.Fatalf("problem = %+v; want CELL_CAPACITY_EXHAUSTED naming cell-0 and the 25m shortfall", problem)
	}
}

// Only growth is measured: a redeploy of the same apps on a full cell is
// admitted, and so is a scale down.
func TestAdmissionLetsAChangeThatAddsNothingThrough(t *testing.T) {
	store := &demandStore{rows: map[string]EnvironmentDemand{
		envKey("tn-a", "shop", "production"): {CellID: "cell-0", Demand: Demand{CPUMillis: 4000, MemoryBytes: 4 << 30}, AdmittedAt: usageNow.Add(-time.Hour)},
	}}
	engine := admission(store)

	for _, d := range []Demand{{CPUMillis: 4000, MemoryBytes: 4 << 30}, {CPUMillis: 2000, MemoryBytes: 2 << 30}} {
		if err := engine.AdmitDemand(context.Background(), AdmitRequest{TenantID: "tn-a", ProjectID: "shop", Environment: "production", Demand: d, Reason: RefusalScale}); err != nil {
			t.Fatalf("AdmitDemand(%+v) = %v; a change that adds nothing must pass", d, err)
		}
	}
}

// A reservation stops counting once a sample taken after its settle time sees
// the cell, and expires after the TTL in any case.
func TestReservationsDecayWithTheSampleAndExpire(t *testing.T) {
	cases := map[string]struct {
		admittedAt time.Time
		sampleAge  time.Duration
		wantFree   int64
	}{
		"admitted after the sample": {usageNow.Add(-10 * time.Second), 20 * time.Second, 2225 - 1125},
		"within the settle time":    {usageNow.Add(-time.Minute), 20 * time.Second, 2225 - 1125},
		"seen by the sample":        {usageNow.Add(-3 * time.Minute), 20 * time.Second, 2225},
		"past the TTL":              {usageNow.Add(-ReservationTTL - time.Second), 0, 2225},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			store := &demandStore{rows: map[string]EnvironmentDemand{
				envKey("tn-a", "shop", "production"): {CellID: "cell-0", Demand: tenantDemand, Reserved: tenantDemand, AdmittedAt: tc.admittedAt},
			}}
			engine := admission(store).WithUsage(fixedUsage{"cell-0": reachSample(2225, tc.sampleAge)}, 2*time.Minute, func() time.Time { return usageNow })

			free, _, reason, err := engine.reachable(context.Background(), "cell-0")

			if err != nil || reason != "" {
				t.Fatalf("reachable: %v %q", err, reason)
			}
			if free.CPUMillis != tc.wantFree {
				t.Fatalf("free CPU = %dm, want %dm", free.CPUMillis, tc.wantFree)
			}
		})
	}
}
