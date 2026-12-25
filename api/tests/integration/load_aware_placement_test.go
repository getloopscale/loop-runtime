// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package integration

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"testing"
	"time"

	"github.com/getloopscale/loop-runtime/api/internal/db"
	"github.com/getloopscale/loop-runtime/api/internal/db/store"
	"github.com/getloopscale/loop-runtime/api/internal/placement"
	"github.com/getloopscale/loop-runtime/api/internal/tenantprovisioning"
)

// Load-aware placement against the migrated schema, as main wires it: the placement lock,
// the cells table and the tenants the engine counts since each cell's sample are real;
// the usage samples are fixed, so the outcome does not depend on a cluster (#980).
type fixedCellUsage map[string]placement.CellUsage

func (f fixedCellUsage) CellUsage(context.Context) (map[string]placement.CellUsage, error) {
	return f, nil
}

func loadAwareHandler(t *testing.T, usage fixedCellUsage) *tenantprovisioning.Handler {
	t.Helper()
	worker := &db.PgxAdapter{Pool: workerPool(t)}
	router, err := placement.NewStaticRouter([]placement.CellConfig{{CellID: provisioningCellA, Delivery: placement.DeliveryGitOps}, {CellID: provisioningCellB, Delivery: placement.DeliveryGitOps}})
	if err != nil {
		t.Fatalf("static router: %v", err)
	}
	engine := placement.NewRoundRobinEngine(router, &store.PostgresCellStore{DB: worker}, 0).
		WithUsage(usage, 2*time.Minute, time.Now).
		WithEntryDemand(placement.Demand{CPUMillis: 500}).
		WithSerializer(placement.NewAdvisoryLockSerializer(worker.Pool))
	return tenantprovisioning.NewHandler(&store.PostgresTenantProvisioningStore{DB: worker}, engine,
		acceptedTenantCRs{}, nil, placement.IsUnavailable, slog.New(slog.NewTextHandler(io.Discard, nil)))
}

// One cell runs a tenant's ten apps and the other two empty tenants: signups go to the
// cell with free CPU. Then, since a sample cannot see tenants placed after it, each new
// tenant reserves CPU on its cell, and a burst spreads over both cells instead of landing
// whole on the one that looked freest.
func TestLoadAwarePlacementFollowsFreeCPUAndSpreadsABurst(t *testing.T) {
	seed := openSeed(t)
	sampledAt := time.Now().Add(-10 * time.Second)
	usage := fixedCellUsage{
		// 3860m on each cell; A has 3300m requested, B 1000m: 560m vs 2860m free.
		provisioningCellA: {AllocatableCPUMillis: 3860, RequestedCPUMillis: 3300, AllocatablePods: 58, ScheduledPods: 40, SampledAt: sampledAt},
		provisioningCellB: {AllocatableCPUMillis: 3860, RequestedCPUMillis: 1000, AllocatablePods: 58, ScheduledPods: 8, SampledAt: sampledAt},
	}
	h := loadAwareHandler(t, usage)

	var cells []string
	for i := 0; i < 6; i++ {
		owner := provisioningOwnerFixture(t, seed, fmt.Sprintf("itload-signup-%d", i))
		rec, got := postTenant(t, h, signupBody(owner, fmt.Sprintf("tn-itload-signup-%d", i), fmt.Sprintf("itload-signup-%d", i)))
		if rec.Code != http.StatusCreated {
			t.Fatalf("signup %d = %d %s", i, rec.Code, rec.Body)
		}
		cells = append(cells, got.CellID)
	}

	// B: 2860 free, minus 500 per tenant placed there; A: 560. B takes the first five
	// (2860, 2360, 1860, 1360, 860 > 560); the sixth sees B at 360 and goes to A.
	want := []string{provisioningCellB, provisioningCellB, provisioningCellB, provisioningCellB, provisioningCellB, provisioningCellA}
	for i := range want {
		if cells[i] != want[i] {
			t.Fatalf("signups landed on %v; want %v", cells, want)
		}
	}
}

// A stale sample is not trusted: placement falls back to the tenant count, and two
// signups with two empty cells land one per cell.
func TestLoadAwarePlacementFallsBackToTenantCountOnAStaleSample(t *testing.T) {
	seed := openSeed(t)
	old := time.Now().Add(-10 * time.Minute)
	usage := fixedCellUsage{
		provisioningCellA: {AllocatableCPUMillis: 3860, SampledAt: old},
		provisioningCellB: {AllocatableCPUMillis: 3860, RequestedCPUMillis: 3800, SampledAt: time.Now()},
	}
	h := loadAwareHandler(t, usage)
	first := provisioningOwnerFixture(t, seed, "itload-stale-1")
	second := provisioningOwnerFixture(t, seed, "itload-stale-2")

	_, a := postTenant(t, h, signupBody(first, "tn-itload-stale-1", "itload-stale-1"))
	_, b := postTenant(t, h, signupBody(second, "tn-itload-stale-2", "itload-stale-2"))

	if a.CellID == "" || a.CellID == b.CellID {
		t.Fatalf("signups landed on %q and %q; want one per cell by tenant count", a.CellID, b.CellID)
	}
}

// A cell marked draining in the cells table takes no new tenant (#784).
func TestPlacementSkipsADrainingCell(t *testing.T) {
	seed := openSeed(t)
	if err := execAsAccountsOwner(context.Background(),
		`INSERT INTO cells (cell_id, display_name, status) VALUES ($1, 'it', 'draining')`, provisioningCellA); err != nil {
		t.Fatalf("mark %s draining: %v", provisioningCellA, err)
	}
	t.Cleanup(func() {
		_ = execAsAccountsOwner(context.Background(), `DELETE FROM cells WHERE cell_id = $1`, provisioningCellA)
	})
	h := provisioningHandler(t)

	for i := 0; i < 3; i++ {
		owner := provisioningOwnerFixture(t, seed, fmt.Sprintf("itload-drain-%d", i))
		rec, got := postTenant(t, h, signupBody(owner, fmt.Sprintf("tn-itload-drain-%d", i), fmt.Sprintf("itload-drain-%d", i)))
		if rec.Code != http.StatusCreated || got.CellID != provisioningCellB {
			t.Fatalf("signup %d = %d on %q; want 201 on %s (%s is draining)", i, rec.Code, got.CellID, provisioningCellB, provisioningCellA)
		}
	}
}
