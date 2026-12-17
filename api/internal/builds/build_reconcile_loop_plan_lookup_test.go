// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

// T6.2 of deep-review-remediation-plan (closes find_code_006 / CODE-006 MEDIUM).

package builds

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"testing"
)

func newPlanTestLogger(_ *testing.T) *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

type fakePlanLookup struct {
	plan string
	err  error
}

func (f *fakePlanLookup) GetTenantPlan(_ context.Context, _ string) (string, error) {
	return f.plan, f.err
}

// GetLimits answers every plan limit, the 32 MiB body cap among them (#678), as 32.
func (f *fakePlanLookup) GetLimits(context.Context, string, string) (int, int, error) {
	return 32, 0, nil
}

func TestResolvePlan_NilLookup_IsAnError(t *testing.T) {
	r := &BuildReconcileLoop{}
	if got, err := r.resolvePlan(context.Background(), "tn-test"); err == nil {
		t.Errorf("a loop without a plan lookup resolved %+v; it must fail instead of rendering at the starter priority", got)
	}
}

func TestResolvePlan_HappyPath(t *testing.T) {
	r := &BuildReconcileLoop{
		planLookup: &fakePlanLookup{plan: "pro"},
		logger:     newPlanTestLogger(t),
	}
	got, err := r.resolvePlan(context.Background(), "tn-pro")
	if err != nil || got.Name != "pro" || got.AppRequestBodyLimit != 32<<20 {
		t.Errorf("want pro with a 32 MiB body cap, got %+v, %v", got, err)
	}
}

func TestResolvePlan_NoSubscription_IsStarter(t *testing.T) {
	r := &BuildReconcileLoop{planLookup: &fakePlanLookup{}, logger: newPlanTestLogger(t)}
	got, err := r.resolvePlan(context.Background(), "tn-new")
	if err != nil || got.Name != "starter" {
		t.Errorf("want starter, got %+v, %v", got, err)
	}
}

// A failed lookup is an error (#682): rendering it as starter would deploy a paid app at the
// starter priority, and the next render with the plan would restart it.
func TestResolvePlan_LookupError_IsAnError(t *testing.T) {
	lookupErr := errors.New("db unreachable")
	r := &BuildReconcileLoop{
		planLookup: &fakePlanLookup{err: lookupErr},
		logger:     newPlanTestLogger(t),
	}
	if got, err := r.resolvePlan(context.Background(), "tn-error"); !errors.Is(err, lookupErr) {
		t.Errorf("want the lookup error, got %+v, %v", got, err)
	}
}
