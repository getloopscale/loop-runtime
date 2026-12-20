// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package buildsadapter

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/getloopscale/loop-runtime/api/internal/builds/buildshttp"
	"github.com/getloopscale/loop-runtime/api/internal/placement"
	"github.com/getloopscale/loop-runtime/api/internal/routestest"
)

type onCell0 struct{}

func (onCell0) CountByCell(context.Context) (map[string]int, error)                { return nil, nil }
func (onCell0) GetTenantCellID(context.Context, string) (string, error)            { return "cell-0", nil }
func (onCell0) CapacityByCell(context.Context) (map[string]int, error)             { return nil, nil }
func (onCell0) ClosedCells(context.Context) (map[string]string, error)             { return nil, nil }
func (onCell0) TenantsPlacedSince(context.Context, string, time.Time) (int, error) { return 0, nil }

type samples map[string]placement.CellUsage

func (s samples) CellUsage(context.Context) (map[string]placement.CellUsage, error) { return s, nil }

type demands map[string]placement.EnvironmentDemand

func (d demands) EnvironmentDemand(_ context.Context, tenant, project, env string) (placement.EnvironmentDemand, bool, error) {
	row, ok := d[tenant+"/"+project+"/"+env]
	return row, ok, nil
}

func (d demands) SaveEnvironmentDemand(_ context.Context, tenant, project, env string, row placement.EnvironmentDemand) error {
	d[tenant+"/"+project+"/"+env] = row
	return nil
}

func (d demands) ReservedSince(_ context.Context, cellID string, since time.Time) (placement.Demand, error) {
	var total placement.Demand
	for _, row := range d {
		if row.CellID == cellID && row.AdmittedAt.After(since) {
			total = total.Plus(row.Reserved)
		}
	}
	return total, nil
}

// countingOrch is a build orchestrator that counts submissions.
type countingOrch struct{ submits int }

func (o *countingOrch) SubmitBuild(context.Context, buildshttp.SubmitBuildInput) (*buildshttp.SubmitBuildResult, error) {
	o.submits++
	return &buildshttp.SubmitBuildResult{BuildID: "bld-1"}, nil
}
func (o *countingOrch) GetBuildStatus(context.Context, string) (*buildshttp.BuildStatusResponse, error) {
	return nil, nil
}
func (o *countingOrch) CancelBuild(context.Context, string) error                { return nil }
func (o *countingOrch) GetBuildTenantID(context.Context, string) (string, error) { return "", nil }
func (o *countingOrch) GetRedeploySource(context.Context, string, string) (*buildshttp.RedeploySource, error) {
	return nil, nil
}

// A deploy request whose apps the tenant's cell cannot reach is refused at
// once with 503, Retry-After and CELL_CAPACITY_EXHAUSTED, and no build starts.
// cell-0 reaches 2225m and another tenant's 1125m is admitted there; six
// default apps render 1200m against the 1100m left.
func TestDeployRequestTheCellCannotReachIsRefusedWith503(t *testing.T) {
	now := time.Now()
	engine := placement.NewRoundRobinEngine(nil, onCell0{}, 500).
		WithUsage(samples{"cell-0": {AllocatableCPUMillis: 2225, AllocatableMemoryBytes: 64 << 30, SampledAt: now.Add(-20 * time.Second)}}, 3*time.Minute, time.Now).
		WithEnvironmentDemands(demands{"tn-other/web/production": {
			CellID: "cell-0", Demand: placement.Demand{CPUMillis: 1125}, Reserved: placement.Demand{CPUMillis: 1125}, AdmittedAt: now,
		}})
	orch := &countingOrch{}
	h := buildshttp.NewBuildHandler(orch, slog.Default()).WithCapacityCheck(&DeployCapacityCheck{Capacity: engine})
	var apps []string
	for _, name := range []string{"a", "b", "c", "d", "e", "f"} {
		apps = append(apps, `{"name":"`+name+`","path":"apps/`+name+`"}`)
	}
	body := `{"project_id":"shop","environment":"production","apps":[` + strings.Join(apps, ",") + `]}`
	req := routestest.WithAuth(httptest.NewRequest(http.MethodPost, "/api/v1/builds", bytes.NewBufferString(body)), routestest.DefaultUserContext())
	w := httptest.NewRecorder()

	h.Create(w, req)

	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503 (%s)", w.Code, w.Body.String())
	}
	if got := w.Header().Get("Retry-After"); got != "120" {
		t.Errorf("Retry-After = %q, want 120", got)
	}
	if ct := w.Header().Get("Content-Type"); ct != "application/problem+json" {
		t.Errorf("Content-Type = %q, want application/problem+json", ct)
	}
	var problem struct {
		Type, Code, Detail string
		Status             int
	}
	if err := json.Unmarshal(w.Body.Bytes(), &problem); err != nil {
		t.Fatalf("decode problem: %v", err)
	}
	if problem.Code != "CELL_CAPACITY_EXHAUSTED" || problem.Type != "https://getloopscale.com/errors/cell-capacity-exhausted" || problem.Status != 503 {
		t.Errorf("problem = %+v, want CELL_CAPACITY_EXHAUSTED 503", problem)
	}
	for _, want := range []string{"Cell cell-0", "needs 1200m CPU", "can reach 1100m CPU", "short by 100m CPU", "Retry in 120 seconds"} {
		if !strings.Contains(problem.Detail, want) {
			t.Errorf("detail = %q, want it to say %q", problem.Detail, want)
		}
	}
	if orch.submits != 0 {
		t.Errorf("a build was submitted %d times; a refused deploy starts none", orch.submits)
	}
}
