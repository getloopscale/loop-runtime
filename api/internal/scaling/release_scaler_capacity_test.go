// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package scaling

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/getloopscale/loop-runtime/api/internal/db/store"
	"github.com/getloopscale/loop-runtime/api/internal/placement"
)

// everyTenantOnCell0 answers cell-0 for every tenant; the rest of the querier
// is placement's and unused by the admission.
type everyTenantOnCell0 struct{}

func (everyTenantOnCell0) CountByCell(context.Context) (map[string]int, error) { return nil, nil }
func (everyTenantOnCell0) GetTenantCellID(context.Context, string) (string, error) {
	return "cell-0", nil
}
func (everyTenantOnCell0) CapacityByCell(context.Context) (map[string]int, error) { return nil, nil }
func (everyTenantOnCell0) ClosedCells(context.Context) (map[string]string, error) { return nil, nil }
func (everyTenantOnCell0) TenantsPlacedSince(context.Context, string, time.Time) (int, error) {
	return 0, nil
}

type usageOf map[string]placement.CellUsage

func (u usageOf) CellUsage(context.Context) (map[string]placement.CellUsage, error) { return u, nil }

type memoryDemands struct {
	mu   sync.Mutex
	rows map[string]placement.EnvironmentDemand
}

func (s *memoryDemands) EnvironmentDemand(_ context.Context, tenant, project, env string) (placement.EnvironmentDemand, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	d, ok := s.rows[tenant+"/"+project+"/"+env]
	return d, ok, nil
}

func (s *memoryDemands) SaveEnvironmentDemand(_ context.Context, tenant, project, env string, d placement.EnvironmentDemand) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.rows[tenant+"/"+project+"/"+env] = d
	return nil
}

func (s *memoryDemands) ReservedSince(_ context.Context, cellID string, since time.Time) (placement.Demand, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var total placement.Demand
	for _, d := range s.rows {
		if d.CellID == cellID && d.AdmittedAt.After(since) {
			total = total.Plus(d.Reserved)
		}
	}
	return total, nil
}

// cell0AfterAnotherTenant is cell-0 of the preprod capacity run of
// 2026-12-20, reaching 2225m, after another tenant's 1125m was admitted in the
// same sample window, and with shop's running 300m admitted long ago.
func cell0AfterAnotherTenant(t *testing.T) *placement.RoundRobinEngine {
	t.Helper()
	now := time.Now()
	demands := &memoryDemands{rows: map[string]placement.EnvironmentDemand{
		"tn-1/shop/production": {CellID: "cell-0", Demand: placement.Demand{CPUMillis: 300, MemoryBytes: 384 << 20}, AdmittedAt: now.Add(-time.Hour)},
	}}
	engine := placement.NewRoundRobinEngine(nil, everyTenantOnCell0{}, 500).
		WithUsage(usageOf{"cell-0": {AllocatableCPUMillis: 2225, AllocatableMemoryBytes: 64 << 30, SampledAt: now.Add(-20 * time.Second)}}, 3*time.Minute, time.Now).
		WithEnvironmentDemands(demands)
	err := engine.AdmitDemand(context.Background(), placement.AdmitRequest{
		TenantID: "tn-2", ProjectID: "web", Environment: "production",
		Demand: placement.Demand{CPUMillis: 1125, MemoryBytes: 1280 << 20}, Reason: placement.RefusalDeploy,
	})
	if err != nil {
		t.Fatalf("the other tenant's 1125m must fit in 2225m: %v", err)
	}
	return engine
}

// A scale the tenant's cell cannot reach is refused before the push: api to
// 20 replicas adds 1800m, and cell-0 has 1100m left. Nothing reaches GitOps or
// ArgoCD, so no pod waits for a node.
func TestScalerRefusesAScaleTheCellCannotReachBeforeThePush(t *testing.T) {
	scaler, gitops, sync := runningShop(&store.ScalingConfig{MinReplicas: 20, MaxReplicas: 20})
	scaler.Capacity = cell0AfterAnotherTenant(t)

	_, err := scaler.Deliver(context.Background(), "tn-1", "shop", "production")

	var refusal *placement.CapacityError
	if !errors.As(err, &refusal) {
		t.Fatalf("Deliver = %v; want a *placement.CapacityError", err)
	}
	if refusal.CellID != "cell-0" || refusal.Demand.CPUMillis != 1800 || refusal.Reachable.CPUMillis != 1100 {
		t.Fatalf("refusal = %+v; want cell-0, 1800m against 1100m", refusal)
	}
	if len(gitops.pushes) != 0 || sync.calls != 0 {
		t.Fatalf("pushed %d times and synced %d times; a refused scale must not reach GitOps", len(gitops.pushes), sync.calls)
	}
}

// A scale that fits is delivered.
func TestScalerDeliversAScaleTheCellReaches(t *testing.T) {
	scaler, gitops, _ := runningShop(&store.ScalingConfig{MinReplicas: 4, MaxReplicas: 4}) // adds 200m
	scaler.Capacity = cell0AfterAnotherTenant(t)

	delivery, err := scaler.Deliver(context.Background(), "tn-1", "shop", "production")

	if err != nil || delivery != DeliveryApplied || len(gitops.pushes) != 1 {
		t.Fatalf("Deliver = %v, %v with %d pushes; want DeliveryApplied and one push", delivery, err, len(gitops.pushes))
	}
}

// The scale a request proposes is admitted before it is saved: with nothing
// saved yet, api at 20 replicas is refused and nothing is reserved; api at 4
// replicas is admitted and reserved, so the delivery after the save admits no
// more (#1027).
func TestAdmitScaleMeasuresTheProposalBeforeItIsSaved(t *testing.T) {
	scaler, gitops, _ := runningShop(nil)
	engine := cell0AfterAnotherTenant(t)
	scaler.Capacity = engine
	proposal := ScaleProposal{TenantID: "tn-1", ProjectID: "shop", Environment: "production", AppName: "api", MinReplicas: 20, MaxReplicas: 20}

	err := scaler.AdmitScale(context.Background(), proposal)

	var refusal *placement.CapacityError
	if !errors.As(err, &refusal) || refusal.Demand.CPUMillis != 1800 {
		t.Fatalf("AdmitScale(20 replicas) = %v; want a refusal of 1800m", err)
	}

	proposal.MinReplicas, proposal.MaxReplicas = 4, 4
	if err := scaler.AdmitScale(context.Background(), proposal); err != nil {
		t.Fatalf("AdmitScale(4 replicas) = %v; 200m fits in 1100m", err)
	}
	// What the 4 replicas reserved leaves 900m: 20 replicas, now 1600m more, still do not fit.
	proposal.MinReplicas, proposal.MaxReplicas = 20, 20
	if err := scaler.AdmitScale(context.Background(), proposal); !errors.As(err, &refusal) || refusal.Reachable.CPUMillis != 900 {
		t.Fatalf("AdmitScale(20 replicas) after 4 = %v; want a refusal with 900m reachable", err)
	}
	if len(gitops.pushes) != 0 {
		t.Fatalf("AdmitScale pushed %d times; it only admits", len(gitops.pushes))
	}
}
