// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package integration

import (
	"context"
	"testing"

	"github.com/getloopscale/loop-runtime/api/internal/db"
	"github.com/getloopscale/loop-runtime/api/internal/db/store"
)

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
	limits := store.NewPlanLimitsStore(&db.PgxAdapter{Pool: workerPool(t)})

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
	metering := store.NewMeteringStore(workerPool(t))

	tier, err := metering.GetPlanTierForTenant(context.Background(), tn2)

	if err != nil || tier != "pro" {
		t.Fatalf("metered tier of a trialing pro subscription = %q, %v; want pro", tier, err)
	}
}
