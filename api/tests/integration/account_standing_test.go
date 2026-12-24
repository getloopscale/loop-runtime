// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package integration

import (
	"context"
	"testing"
	"time"

	"github.com/getloopscale/loop-runtime/api/internal/billing/standing"
	"github.com/getloopscale/loop-runtime/api/internal/db"
	"github.com/getloopscale/loop-runtime/api/internal/db/store"
)

// testGrace is the grace period the stores of these tests evaluate with.
const testGrace = 14 * 24 * time.Hour

// testStanding is the standing policy the stores of the integration tests read plans with.
var testStanding = func() standing.Policy {
	policy, err := standing.NewPolicy(testGrace)
	if err != nil {
		panic(err)
	}
	return policy
}()

// Every reader of an Account's plan (the renders, the gates, metering) reads it through the
// standing of its subscription (#1388), so a subscription in one status means one plan
// everywhere.

// standingSeed seeds an Account with a subscription on plan, moves it to status the way
// the webhook does, and returns the two tenants of the Account.
func standingSeed(t *testing.T, prefix, plan, status string) (tn1, tn2 string) {
	t.Helper()
	owner, acct := prefix+"-uid", "acct-"+prefix
	tn1, tn2 = "tn-"+prefix+"-a", "tn-"+prefix+"-b"
	planLimitsSeed(t, owner, acct, tn1, tn2, plan)
	super := poolFor(t, dsnOrSkip(t, "LOOP_RUNTIME_RLS_AUDIT_SUPERUSER_URL"))
	if _, err := super.Exec(context.Background(),
		`UPDATE subscriptions SET status = $2 WHERE account_id = $1`, acct, status); err != nil {
		t.Fatalf("move the subscription to %s: %v", status, err)
	}
	return tn1, tn2
}

// A renewal in Stripe's retries keeps the paid plan: rendering it as Starter would move
// every pod to Starter's PriorityClass and restart it (#1400).
func TestAccountStanding_APastDueSubscriptionKeepsItsPlanForTheRender(t *testing.T) {
	tn1, tn2 := standingSeed(t, "stand-pastdue", "pro", "past_due")
	limits := store.NewPlanLimitsStore(&db.PgxAdapter{Pool: workerPool(t)}, testStanding)

	for _, tenant := range []string{tn1, tn2} {
		plan, err := limits.GetTenantPlan(context.Background(), tenant)
		if err != nil || plan != "pro" {
			t.Errorf("plan of tenant %s with a past_due pro subscription = %q, %v; want pro", tenant, plan, err)
		}
	}
}

// A trialing subscription is metered at the plan the renders and the gates give it (#1399).
func TestAccountStanding_ATrialingSubscriptionIsMeteredAtItsPlan(t *testing.T) {
	_, tn2 := standingSeed(t, "stand-trial", "pro", "trialing")
	metering := store.NewMeteringStore(workerPool(t), testStanding)

	tier, err := metering.GetPlanTierForTenant(context.Background(), tn2)

	if err != nil || tier != "pro" {
		t.Fatalf("metered tier of a trialing pro subscription = %q, %v; want pro", tier, err)
	}
}

// The grace period is counted from delinquent_since, the time the database set: at its end
// the Account is suspended and keeps its plan, so nothing renders differently.
func TestAccountStanding_ADelinquentAccountIsSuspendedWhenItsGracePeriodEnds(t *testing.T) {
	tn1, tn2 := standingSeed(t, "stand-grace", "team", "unpaid")
	super := poolFor(t, dsnOrSkip(t, "LOOP_RUNTIME_RLS_AUDIT_SUPERUSER_URL"))
	var since time.Time
	if err := super.QueryRow(context.Background(),
		`SELECT delinquent_since FROM subscriptions WHERE account_id = 'acct-stand-grace'`).Scan(&since); err != nil {
		t.Fatalf("read delinquent_since: %v", err)
	}
	end := since.Add(testGrace)
	limits := store.NewPlanLimitsStore(&db.PgxAdapter{Pool: workerPool(t)}, testStanding)

	for _, c := range []struct {
		at   time.Time
		want standing.State
	}{
		{end.Add(-time.Microsecond), standing.Grace},
		{end, standing.Suspended},
	} {
		limits.Now = func() time.Time { return c.at }
		for _, tenant := range []string{tn1, tn2} {
			st, err := limits.AccountStanding(context.Background(), tenant)
			if err != nil {
				t.Fatalf("standing of %s at %s: %v", tenant, c.at, err)
			}
			if st.State != c.want || st.Plan != "team" || !st.GraceEndsAt.Equal(end) {
				t.Errorf("standing of %s at %s = %+v; want %s on team, grace ending %s", tenant, c.at, st, c.want, end)
			}
		}
	}
}

// A canceled subscription ends the paid plan: the Account reads Starter everywhere.
func TestAccountStanding_ACanceledSubscriptionIsStarter(t *testing.T) {
	tn1, _ := standingSeed(t, "stand-cancel", "pro", "canceled")
	limits := store.NewPlanLimitsStore(&db.PgxAdapter{Pool: workerPool(t)}, testStanding)

	st, err := limits.AccountStanding(context.Background(), tn1)
	if err != nil || st.State != standing.Lapsed || st.Plan != "starter" {
		t.Fatalf("standing of a canceled pro subscription = %+v, %v; want lapsed on starter", st, err)
	}
	plan, err := limits.GetTenantPlan(context.Background(), tn1)
	if err != nil || plan != "starter" {
		t.Fatalf("plan of a canceled pro subscription = %q, %v; want starter", plan, err)
	}
	tier, err := store.NewMeteringStore(workerPool(t), testStanding).GetPlanTierForTenant(context.Background(), tn1)
	if err != nil || tier != "starter" {
		t.Fatalf("metered tier of a canceled pro subscription = %q, %v; want starter", tier, err)
	}
}

// An Account that never subscribed is Starter in good standing, and its plan read stays
// the onboarding answer ("") every plan tier resolver maps to Starter.
func TestAccountStanding_AnAccountWithoutASubscriptionIsStarterInGoodStanding(t *testing.T) {
	tn1, _ := standingSeed(t, "stand-none", "pro", "active")
	super := poolFor(t, dsnOrSkip(t, "LOOP_RUNTIME_RLS_AUDIT_SUPERUSER_URL"))
	if _, err := super.Exec(context.Background(), `DELETE FROM subscriptions WHERE account_id = 'acct-stand-none'`); err != nil {
		t.Fatalf("delete the subscription: %v", err)
	}
	limits := store.NewPlanLimitsStore(&db.PgxAdapter{Pool: workerPool(t)}, testStanding)

	st, err := limits.AccountStanding(context.Background(), tn1)
	if err != nil || st.State != standing.Good || st.Plan != "starter" {
		t.Fatalf("standing without a subscription = %+v, %v; want good on starter", st, err)
	}
	plan, err := limits.GetTenantPlan(context.Background(), tn1)
	if err != nil || plan != "" {
		t.Fatalf("plan without a subscription = %q, %v; want \"\"", plan, err)
	}
}
