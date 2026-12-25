// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package store

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/getloopscale/loop-runtime/api/internal/billing/standing"
	"github.com/getloopscale/loop-runtime/api/internal/db/dbtest"
)

// errRow is a Row whose Scan fails with err.
type errRow struct{ err error }

func (r errRow) Scan(...any) error { return r.err }

// testStanding is the standing policy the store tests read plans with: 14 days of grace.
var testStanding = func() standing.Policy {
	policy, err := standing.NewPolicy(14 * 24 * time.Hour)
	if err != nil {
		panic(err)
	}
	return policy
}()

// subscriptionRow is the row accountSubscriptionQuery returns: status, plan and
// delinquent_since (nil for NULL, and status and plan nil when the Account has no
// subscription), and the database's clock.
type subscriptionRow struct {
	status, plan *string
	since        *time.Time
	dbNow        time.Time
}

func (r subscriptionRow) Scan(dest ...any) error {
	*dest[0].(**string) = r.status
	*dest[1].(**string) = r.plan
	*dest[2].(**time.Time) = r.since
	*dest[3].(*time.Time) = r.dbNow
	return nil
}

func text(s string) *string { return &s }

// The plan every render and gate reads is the one the standing grants: a renewal in
// Stripe's retries keeps its plan, and the standing says when its grace period ends.
func TestPlanLimitsStoreReadsThePlanTheStandingGrants(t *testing.T) {
	since := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	limits := NewPlanLimitsStore(&dbtest.FakeDBTX{QueryRowResult: subscriptionRow{text("past_due"), text("pro"), &since, since.Add(24 * time.Hour)}}, testStanding)

	plan, err := limits.GetAccountPlanByTenant(context.Background(), "tn-x")
	if err != nil || plan != "pro" {
		t.Fatalf("account plan of a past_due pro subscription = %q, %v; want pro", plan, err)
	}
	st, err := limits.AccountStanding(context.Background(), "tn-x")
	if err != nil || st.State != standing.Grace || !st.GraceEndsAt.Equal(since.Add(14*24*time.Hour)) {
		t.Fatalf("standing = %+v, %v; want grace ending 14 days after delinquent_since", st, err)
	}
}

// A row the mirror never holds is an error, never a plan: a guess would suspend a paying
// customer or serve one who stopped paying.
func TestPlanLimitsStoreRefusesARowTheMirrorNeverHolds(t *testing.T) {
	limits := NewPlanLimitsStore(&dbtest.FakeDBTX{QueryRowResult: subscriptionRow{text("past_due"), text("pro"), nil, time.Now()}}, testStanding)

	if plan, err := limits.GetAccountPlanByTenant(context.Background(), "tn-x"); err == nil {
		t.Fatalf("a past_due row without delinquent_since read as plan %q; want an error", plan)
	}
}

// A store built without a policy answers no plan at all, even for an Account without a
// subscription, so a wiring that forgot the policy fails at the first read.
func TestPlanLimitsStoreWithoutAPolicyAnswersNoPlan(t *testing.T) {
	limits := &PlanLimitsStore{DB: &dbtest.FakeDBTX{QueryRowResult: subscriptionRow{dbNow: time.Now()}}}

	plan, err := limits.GetAccountPlanByTenant(context.Background(), "tn-new")
	if err == nil || !strings.Contains(err.Error(), "no grace period") {
		t.Fatalf("a store without a policy read plan %q, %v; want the policy's refusal", plan, err)
	}
}

// A tenant with no row in `subscriptions` is the NORMAL state of a tenant that
// just signed up — not a platform fault. Measured 2026-08-18 (B-140): the
// missing row surfaced as `503 PLATFORM_DEGRADED` on POST /api/v1/projects
// until the store answered ("", nil), which ResolvePlanTier maps to Starter.
// The query answers that tenant with a row of NULLs (accountSubscriptionQuery).
func TestPlanLimitsStoreTenantWithoutSubscriptionIsNotAnError(t *testing.T) {
	limits := NewPlanLimitsStore(&dbtest.FakeDBTX{QueryRowResult: subscriptionRow{dbNow: time.Now()}}, testStanding)

	plan, err := limits.GetTenantPlan(context.Background(), "tn-new")
	if err != nil || plan != "" {
		t.Fatalf("GetTenantPlan = %q, %v; want the empty plan and no error", plan, err)
	}
	st, err := limits.AccountStanding(context.Background(), "tn-new")
	if err != nil || st.State != standing.Good || st.Plan != "starter" {
		t.Fatalf("standing = %+v, %v; want good on starter", st, err)
	}
}

// The boundary of the rule above: a REAL database error stays an error, or a
// database outage would read as "new tenant" and every limit as Starter's.
func TestPlanLimitsStoreDatabaseErrorStaysAnError(t *testing.T) {
	boom := errors.New("connection refused")
	limits := NewPlanLimitsStore(&dbtest.FakeDBTX{QueryRowResult: errRow{boom}}, testStanding)

	for name, lookup := range map[string]func() error{
		"tenant plan":  func() error { _, err := limits.GetTenantPlan(context.Background(), "tn-x"); return err },
		"account plan": func() error { _, err := limits.GetAccountPlanByTenant(context.Background(), "tn-x"); return err },
		"limits": func() error {
			_, _, err := limits.GetLimits(context.Background(), "pro", "projects")
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			if err := lookup(); !errors.Is(err, boom) {
				t.Fatalf("error = %v; want it to wrap the database error", err)
			}
		})
	}
}

// A missing plan_limits row is the (0, 0, nil) sentinel PlanLimiter denies on,
// not an error that would turn a missing configuration into an outage.
func TestPlanLimitsStoreMissingLimitRowIsTheDenySentinel(t *testing.T) {
	limits := NewPlanLimitsStore(&dbtest.FakeDBTX{}, testStanding)

	hard, soft, err := limits.GetLimits(context.Background(), "starter", "unknown_metric")

	if err != nil || hard != 0 || soft != 0 {
		t.Fatalf("GetLimits = (%d, %d, %v); want (0, 0, nil)", hard, soft, err)
	}
}

// The grace period is measured on the database's clock, the one that set delinquent_since:
// two replicas whose clocks differ answer the same standing at the deadline. This row's
// grace period ended years ago by the process clock and has a day left by the database's.
func TestAccountStandingIsMeasuredOnTheDatabaseClock(t *testing.T) {
	since := time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)
	row := subscriptionRow{text("unpaid"), text("team"), &since, since.Add(13 * 24 * time.Hour)}
	limits := NewPlanLimitsStore(&dbtest.FakeDBTX{QueryRowResult: row}, testStanding)

	st, err := limits.AccountStanding(context.Background(), "tn-x")
	if err != nil || st.State != standing.Grace {
		t.Fatalf("standing = %+v, %v; want grace, by the database's clock", st, err)
	}
	tier, err := NewMeteringStore(nil, testStanding).planTier(row, "tn-x")
	if err != nil || tier != "team" {
		t.Fatalf("metered tier = %q, %v; want team", tier, err)
	}
}
