// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package integration

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"testing"
	"time"

	"github.com/getloopscale/loop-runtime/api/internal/db"
	"github.com/getloopscale/loop-runtime/api/internal/db/store"
	"github.com/getloopscale/loop-runtime/api/internal/placement"
	"github.com/getloopscale/loop-runtime/api/internal/placement/placementadapter"
	"github.com/getloopscale/loop-runtime/api/internal/tenantprovisioning"
)

// The admission of deploys against the migrated schema, as main wires it: the
// placement lock, the tenants and environment_demands are real, on the worker
// pool; the cell's usage sample is fixed (#1027).
//
// Two engines stand for two API replicas. The preprod capacity run of
// 2026-12-20 had cell-0 reaching 2225m and two tenants of 1125m in one sample
// window: what one replica admits, the other sees in the database, and the
// second deploy is refused instead of overbooking the cell.
func TestCellCapacityAdmissionIsSharedAcrossReplicas(t *testing.T) {
	seed := openSeed(t)
	first := provisioningOwnerFixture(t, seed, "itcap-1")
	second := provisioningOwnerFixture(t, seed, "itcap-2")
	worker := &db.PgxAdapter{Pool: workerPool(t)}
	cells := &store.PostgresCellStore{DB: worker}

	router, err := placement.NewStaticRouter([]placement.CellConfig{{CellID: provisioningCellA}})
	if err != nil {
		t.Fatalf("static router: %v", err)
	}
	signups := tenantprovisioning.NewHandler(&store.PostgresTenantProvisioningStore{DB: worker},
		placement.NewRoundRobinEngine(router, cells, 0).WithSerializer(placement.NewAdvisoryLockSerializer(worker.Pool)),
		placement.IsUnavailable, slog.New(slog.NewTextHandler(io.Discard, nil)))
	for _, s := range []struct {
		owner    provisioningOwner
		id, slug string
	}{{first, "tn-itcap-1", "itcap-1"}, {second, "tn-itcap-2", "itcap-2"}} {
		if rec, _ := postTenant(t, signups, signupBody(s.owner, s.id, s.slug)); rec.Code != http.StatusCreated {
			t.Fatalf("signup %s = %d %s", s.id, rec.Code, rec.Body)
		}
	}

	usage := fixedCellUsage{provisioningCellA: {
		AllocatableCPUMillis: 2225, AllocatableMemoryBytes: 64 << 30, SampledAt: time.Now().Add(-20 * time.Second),
	}}
	replica := func() *placement.RoundRobinEngine {
		return placement.NewRoundRobinEngine(nil, cells, 0).
			WithUsage(usage, 3*time.Minute, time.Now).
			WithEnvironmentDemands(&placementadapter.EnvironmentDemandAdapter{Store: cells}).
			WithSerializer(placement.NewAdvisoryLockSerializer(worker.Pool))
	}
	tenantDemand := placement.Demand{CPUMillis: 1125, MemoryBytes: 1280 << 20}
	ctx := context.Background()

	if err := replica().AdmitDemand(ctx, placement.AdmitRequest{
		TenantID: "tn-itcap-1", ProjectID: "shop", Environment: "production", Demand: tenantDemand, Reason: placement.RefusalDeploy,
	}); err != nil {
		t.Fatalf("first deploy: AdmitDemand = %v; 1125m fits in 2225m", err)
	}
	err = replica().AdmitDemand(ctx, placement.AdmitRequest{
		TenantID: "tn-itcap-2", ProjectID: "shop", Environment: "production", Demand: tenantDemand, Reason: placement.RefusalDeploy,
	})

	var refusal *placement.CapacityError
	if !errors.As(err, &refusal) {
		t.Fatalf("second deploy on another replica: AdmitDemand = %v; want a *placement.CapacityError", err)
	}
	if refusal.CellID != provisioningCellA || refusal.Reachable.CPUMillis != 1100 {
		t.Fatalf("refusal = %+v; want %s reaching 1100m", refusal, provisioningCellA)
	}
	if _, recorded, err := cells.EnvironmentDemand(ctx, "tn-itcap-2", "shop", "production"); err != nil || recorded {
		t.Fatalf("the refused deploy recorded a demand (%v, %v)", recorded, err)
	}
}
