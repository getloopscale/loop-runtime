// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package store

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	planpkg "github.com/getloopscale/contracts/plan"

	"github.com/getloopscale/loop-runtime/api/internal/db"
)

// fakeLimitsStore satisfies enforcement.LimitsStore for PlanReader tests.
type fakeLimitsStore struct {
	plan string
	err  error
}

func (f *fakeLimitsStore) GetTenantPlan(_ context.Context, _ string) (string, error) {
	return f.plan, f.err
}

func (f *fakeLimitsStore) GetLimits(_ context.Context, _, _ string) (int, int, error) {
	return 0, 0, nil
}

// -----------------------------------------------------------------------------
// SQLCostStore nil-safety
// -----------------------------------------------------------------------------

func TestSQLCostStore_NilStore_ReturnsError(t *testing.T) {
	var s *SQLCostStore // nil
	_, found, err := s.GetCounter(context.Background(), "tn-1", planpkg.MetricEgressBytes)
	if err == nil {
		t.Error("nil store must return error (CapChecker treats as fail-open)")
	}
	if found {
		t.Error("nil store must return found=false")
	}
}

func TestSQLCostStore_NilDB_ReturnsError(t *testing.T) {
	s := NewSQLCostStore(nil)
	_, found, err := s.GetCounter(context.Background(), "tn-1", planpkg.MetricEgressBytes)
	if err == nil {
		t.Error("nil db must return error")
	}
	if found {
		t.Error("nil db must return found=false")
	}
}

// -----------------------------------------------------------------------------
// PlanReader adapter
// -----------------------------------------------------------------------------

func TestPlanReader_ReturnsStarterDefaultOnEmpty(t *testing.T) {
	store := &fakeLimitsStore{plan: ""}
	reader := NewPlanReader(store)
	plan, err := reader.GetTenantPlan(context.Background(), "tn-x")
	if err != nil {
		t.Errorf("empty plan should not return error, got %v", err)
	}
	if plan != planpkg.PlanStarter {
		t.Errorf("empty plan = %q, want starter (default)", plan)
	}
}

func TestPlanReader_ReturnsTypedPlan(t *testing.T) {
	store := &fakeLimitsStore{plan: "pro"}
	reader := NewPlanReader(store)
	plan, _ := reader.GetTenantPlan(context.Background(), "tn-x")
	if plan != planpkg.PlanPro {
		t.Errorf("want pro, got %q", plan)
	}
}

func TestPlanReader_StorePropagatesError(t *testing.T) {
	store := &fakeLimitsStore{err: errors.New("connection refused")}
	reader := NewPlanReader(store)
	plan, err := reader.GetTenantPlan(context.Background(), "tn-x")
	if err == nil {
		t.Error("expected store error to propagate")
	}
	// On error, returns conservative default (starter).
	if plan != planpkg.PlanStarter {
		t.Errorf("error path = %q, want starter (conservative default)", plan)
	}
}

func TestPlanReader_NilReader_ReturnsError(t *testing.T) {
	var p *PlanReader
	_, err := p.GetTenantPlan(context.Background(), "tn-x")
	if err == nil {
		t.Error("nil PlanReader must return error")
	}
}

func TestPlanReader_NilStore_ReturnsError(t *testing.T) {
	reader := NewPlanReader(nil)
	_, err := reader.GetTenantPlan(context.Background(), "tn-x")
	if err == nil {
		t.Error("nil store must return error")
	}
}

// GetCounter against PostgreSQL returns the counter whose period holds now(), and neither a
// past period's counter nor another tenant's (servicetest, LOOP_RUNTIME_E2E_DATABASE_URL).
func TestSQLCostStore_GetCounter_ReadsTheCounterOfTheCurrentPeriod(t *testing.T) {
	ctx, pool := meteringPool(t)
	const tenantID, other = "tn-cost-get", "tn-cost-get-other"
	seedMeteringFixtureCommitted(t, ctx, pool, tenantID, "cell-cost-get", "now()")
	seedMeteringFixtureCommitted(t, ctx, pool, other, "cell-cost-get-other", "now()")
	seed := func(tenant string, startAgo, endIn time.Duration, value int64) {
		t.Helper()
		if _, err := pool.Exec(ctx, `INSERT INTO cost_counters (tenant_id, plan_tier, metric, period_start, period_end, value)
			VALUES ($1, 'pro', 'egress_bytes', now() - $2::interval, now() + $3::interval, $4)`,
			tenant, fmt.Sprintf("%d seconds", int(startAgo.Seconds())), fmt.Sprintf("%d seconds", int(endIn.Seconds())), value); err != nil {
			t.Fatalf("seed counter: %v", err)
		}
	}
	seed(tenantID, 60*24*time.Hour, -30*24*time.Hour, 900) // last period, over
	seed(tenantID, time.Hour, 24*time.Hour, 42)            // this period
	seed(other, time.Hour, 24*time.Hour, 7)

	s := NewSQLCostStore(&db.PgxAdapter{Pool: pool})
	got, found, err := s.GetCounter(ctx, tenantID, planpkg.MetricEgressBytes)
	if err != nil || !found {
		t.Fatalf("GetCounter = %+v, %v, %v, want the current counter", got, found, err)
	}
	if got.Value != 42 || got.Plan != planpkg.PlanPro || got.TenantID != tenantID || got.PeriodEnd <= time.Now().Unix() {
		t.Errorf("GetCounter = %+v, want value 42 on plan pro in a period that has not ended", got)
	}

	if _, found, err := s.GetCounter(ctx, tenantID, planpkg.MetricBuildMinutes); err != nil || found {
		t.Errorf("a metric with no counter: found %v, err %v, want not found and no error", found, err)
	}
}
