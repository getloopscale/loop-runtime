// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package enforcement

import (
	"context"
	"errors"
	"testing"
)

// overrideFake is a starter tenant whose account holds an override of one metric.
func overrideFake(metric string, planHard, override int) *fakeLimitsStore {
	return &fakeLimitsStore{
		plans:        map[string]string{"tn-wave": "starter"},
		accountPlans: map[string]string{"tn-wave": "starter"},
		limits:       map[[2]string][2]int{{"starter", metric}: {planHard, 0}},
		overrides:    map[[2]string]int{{"tn-wave", metric}: override},
	}
}

func TestCheckLimitAppliesAnAccountOverrideAboveThePlan(t *testing.T) {
	limiter := NewPlanLimiter(overrideFake("seats", 3, 5), testLogger())

	under, err := limiter.CheckLimit(context.Background(), "tn-wave", "seats", 4)
	requireNoLimitErr(t, err)
	if !under.Allowed || under.Limit != 5 {
		t.Fatalf("4 seats under an override of 5: %+v, want allowed with limit 5", under)
	}
	at, err := limiter.CheckLimit(context.Background(), "tn-wave", "seats", 5)
	requireNoLimitErr(t, err)
	if at.Allowed || at.Limit != 5 {
		t.Fatalf("5 seats at an override of 5: %+v, want denied with limit 5", at)
	}
}

func TestCheckLimitIgnoresAnOverrideBelowThePlan(t *testing.T) {
	limiter := NewPlanLimiter(overrideFake("seats", 3, 2), testLogger())

	got, err := limiter.CheckLimit(context.Background(), "tn-wave", "seats", 2)
	requireNoLimitErr(t, err)
	if !got.Allowed || got.Limit != 3 {
		t.Fatalf("an override of 2 under a plan of 3: %+v, want the plan's 3", got)
	}
}

func TestCheckLimitKeepsAnUnlimitedPlanUnlimitedUnderAnOverride(t *testing.T) {
	limiter := NewPlanLimiter(overrideFake("seats", -1, 5), testLogger())

	got, err := limiter.CheckLimit(context.Background(), "tn-wave", "seats", 9999)
	requireNoLimitErr(t, err)
	if !got.Allowed {
		t.Fatalf("an unlimited plan with an override: %+v, want allowed", got)
	}
}

func TestCheckLimitWithoutAnOverrideKeepsThePlan(t *testing.T) {
	store := overrideFake("seats", 3, 5)
	store.overrides = nil
	limiter := NewPlanLimiter(store, testLogger())

	got, err := limiter.CheckLimit(context.Background(), "tn-wave", "seats", 3)
	requireNoLimitErr(t, err)
	if got.Allowed || got.Limit != 3 {
		t.Fatalf("no override: %+v, want denied at the plan's 3", got)
	}
}

func TestCheckProjectsValueAppliesTheAccountOverride(t *testing.T) {
	limiter := NewPlanLimiter(overrideFake("projects", 1, 3), testLogger())

	under, err := limiter.CheckProjectsValue(context.Background(), "tn-wave", 2)
	requireNoLimitErr(t, err)
	if !under.Allowed || under.Limit != 3 {
		t.Fatalf("2 projects under an override of 3: %+v, want allowed with limit 3", under)
	}
	at, err := limiter.CheckProjectsValue(context.Background(), "tn-wave", 3)
	requireNoLimitErr(t, err)
	if at.Allowed || at.Limit != 3 {
		t.Fatalf("3 projects at an override of 3: %+v, want denied with limit 3", at)
	}
}

func TestCheckValueAppliesTheAccountOverride(t *testing.T) {
	limiter := NewPlanLimiter(overrideFake("environments", 1, 2), testLogger())

	got, err := limiter.CheckValue(context.Background(), "tn-wave", "environments", 2)
	requireNoLimitErr(t, err)
	if !got.Allowed || got.Limit != 2 {
		t.Fatalf("a value of 2 under an override of 2: %+v, want allowed with limit 2", got)
	}
}

func TestCheckLimitFailsClosedWhenTheOverrideCannotBeRead(t *testing.T) {
	bug := errors.New("connection reset")
	store := overrideFake("seats", 3, 5)
	store.overrideErr = bug
	limiter := NewPlanLimiter(store, testLogger())

	_, err := limiter.CheckLimit(context.Background(), "tn-wave", "seats", 0)
	requireDegraded(t, err, bug)
}
