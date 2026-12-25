// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package builds

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/getloopscale/loop-runtime/api/internal/db"
	"github.com/getloopscale/loop-runtime/api/internal/placement"
	"github.com/getloopscale/loop-runtime/pkg/statemachine"
)

// cellOfEveryTenant answers cell-0 for every tenant; the rest of the querier is
// placement's and unused by the admission.
type cellOfEveryTenant struct{}

func (cellOfEveryTenant) CountByCell(context.Context) (map[string]int, error) { return nil, nil }
func (cellOfEveryTenant) GetTenantCellID(context.Context, string) (string, error) {
	return "cell-0", nil
}
func (cellOfEveryTenant) CapacityByCell(context.Context) (map[string]int, error) { return nil, nil }
func (cellOfEveryTenant) ClosedCells(context.Context) (map[string]string, error) { return nil, nil }
func (cellOfEveryTenant) TenantsPlacedSince(context.Context, string, time.Time) (int, error) {
	return 0, nil
}

type cellSamples map[string]placement.CellUsage

func (c cellSamples) CellUsage(context.Context) (map[string]placement.CellUsage, error) {
	return c, nil
}

// admittedDemands is a placement.EnvironmentDemandStore in memory.
type admittedDemands struct {
	mu   sync.Mutex
	rows map[string]placement.EnvironmentDemand
}

func (s *admittedDemands) EnvironmentDemand(_ context.Context, tenant, project, env string) (placement.EnvironmentDemand, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	d, ok := s.rows[tenant+"/"+project+"/"+env]
	return d, ok, nil
}

func (s *admittedDemands) SaveEnvironmentDemand(_ context.Context, tenant, project, env string, d placement.EnvironmentDemand) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.rows[tenant+"/"+project+"/"+env] = d
	return nil
}

func (s *admittedDemands) ReservedSince(_ context.Context, cellID string, since time.Time) (placement.Demand, error) {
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

// preprodCapacity is cell-0 of the preprod capacity run of 2026-12-20, which
// could reach 2225m, after another tenant's 1125m was admitted there in the
// same sample window: 1100m left.
func preprodCapacity(t *testing.T) *placement.RoundRobinEngine {
	t.Helper()
	now := time.Now()
	engine := placement.NewRoundRobinEngine(nil, cellOfEveryTenant{}, 500).
		WithUsage(cellSamples{"cell-0": {
			AllocatableCPUMillis:   2225,
			AllocatableMemoryBytes: 64 << 30,
			SampledAt:              now.Add(-20 * time.Second),
		}}, 3*time.Minute, time.Now).
		WithEnvironmentDemands(&admittedDemands{rows: map[string]placement.EnvironmentDemand{}})
	err := engine.AdmitDemand(context.Background(), placement.AdmitRequest{
		TenantID: "tenant-2", ProjectID: "shop", Environment: "production",
		Demand: placement.Demand{CPUMillis: 1125, MemoryBytes: 1280 << 20}, Reason: placement.RefusalDeploy,
	})
	if err != nil {
		t.Fatalf("the other tenant's 1125m must fit in 2225m: %v", err)
	}
	return engine
}

func defaultApps(n int) []db.BuildAppSpec {
	apps := make([]db.BuildAppSpec, n)
	for i := range apps {
		apps[i] = db.BuildAppSpec{Name: fmt.Sprintf("app-%d", i), Type: "server", Port: 3000}
	}
	return apps
}

func appNames(apps []db.BuildAppSpec) []string {
	names := make([]string, len(apps))
	for i, a := range apps {
		names[i] = a.Name
	}
	return names
}

// A release whose pods the tenant's cell cannot reach fails the build with
// the capacity refusal before OnBuildCompleted, which writes to GitOps: six
// default apps render 1200m, and cell-0 has 1100m left. Before #1027 it was
// released, three pods never ran and the deploy failed five minutes later on
// the sync timeout.
func TestOnWorkflowSucceeded_AReleaseTheCellCannotReachFailsBeforeGitOps(t *testing.T) {
	apps := defaultApps(6)
	fakes, b := imageSizeBuild(t, "bld-capacity", apps...)
	loop := fakes.buildLoop(BuildReconcileLoopConfig{})
	loop.WithCapacity(preprodCapacity(t))

	loop.onWorkflowSucceeded(context.Background(), b, succeededStatusWithDigests(appNames(apps)...))

	fakes.orch.mu.Lock()
	calls := fakes.orch.onBuildCompletedCalls
	fakes.orch.mu.Unlock()
	if calls != 0 {
		t.Fatalf("OnBuildCompleted called %d times; a release the cell cannot reach must not reach GitOps", calls)
	}
	got := fakes.buildStore.builds[b.ID]
	if got.Status != string(statemachine.BuildFailed) {
		t.Fatalf("build status = %q, want FAILED", got.Status)
	}
	for _, want := range []string{"Cell cell-0", "needs 1200m CPU", "can reach 1100m CPU", "short by 100m CPU"} {
		if !strings.Contains(got.ErrorMessage, want) {
			t.Errorf("build error = %q, want it to say %q", got.ErrorMessage, want)
		}
	}
}

// A release that fits is released, and its demand is what the next change of
// the environment is measured against.
func TestOnWorkflowSucceeded_AReleaseTheCellReachesIsReleased(t *testing.T) {
	apps := defaultApps(5) // 1000m of the 1100m left
	fakes, b := imageSizeBuild(t, "bld-capacity-ok", apps...)
	loop := fakes.buildLoop(BuildReconcileLoopConfig{})
	loop.WithCapacity(preprodCapacity(t))

	loop.onWorkflowSucceeded(context.Background(), b, succeededStatusWithDigests(appNames(apps)...))

	fakes.orch.mu.Lock()
	defer fakes.orch.mu.Unlock()
	if fakes.orch.onBuildCompletedCalls != 1 {
		t.Fatalf("OnBuildCompleted called %d times, want 1 (build: %s)", fakes.orch.onBuildCompletedCalls, fakes.buildStore.builds[b.ID].ErrorMessage)
	}
}
