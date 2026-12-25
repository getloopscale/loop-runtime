// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package integration

import (
	"context"
	"testing"
)

// Every plan caps the size of a customer database, enterprise included: loopdatabases makes
// a database read only past it, and a NULL row would let one database fill the tenant
// cluster's volume (getloopscale/loop-databases#18). The cap grows with the plan.
func TestEveryPlanCapsTheDatabaseSize(t *testing.T) {
	_ = testPool(t) // skips when PostgreSQL is unreachable
	limits := planLimitsStoreOn(t, seedDBURL())
	var previous int64
	for _, plan := range []string{"starter", "pro", "team", "enterprise"} {
		all, err := limits.ListLimits(context.Background(), plan)
		if err != nil {
			t.Fatalf("list the %s limits: %v", plan, err)
		}
		limit, ok := all["database_size_mb"]
		if !ok || limit.Hard == nil || *limit.Hard <= 0 {
			t.Fatalf("%s database_size_mb = %+v, want a finite cap above zero", plan, limit)
		}
		if *limit.Hard < previous {
			t.Errorf("%s database_size_mb = %d, below the plan before it (%d)", plan, *limit.Hard, previous)
		}
		previous = *limit.Hard
	}
}

// ListLimits reads every row of a plan, with NULL as no limit, the same rows GetLimits reads
// one at a time.
func TestPlanLimitsStoreListsEveryLimitOfAPlan(t *testing.T) {
	_ = testPool(t) // skips when PostgreSQL is unreachable
	limits := planLimitsStoreOn(t, seedDBURL())
	all, err := limits.ListLimits(context.Background(), "team")
	if err != nil {
		t.Fatal(err)
	}
	for _, metric := range []string{"projects", "builds_per_month", "seats"} {
		hard, soft, err := limits.GetLimits(context.Background(), "team", metric)
		if err != nil {
			t.Fatal(err)
		}
		got, ok := all[metric]
		if !ok {
			t.Fatalf("ListLimits has no %s", metric)
		}
		if (hard < 0) != (got.Hard == nil) || (got.Hard != nil && int(*got.Hard) != hard) {
			t.Errorf("%s hard = %v, GetLimits says %d", metric, got.Hard, hard)
		}
		if (soft == 0) != (got.Soft == nil) || (got.Soft != nil && int(*got.Soft) != soft) {
			t.Errorf("%s soft = %v, GetLimits says %d", metric, got.Soft, soft)
		}
	}
}

func TestPlanLimitsStoreKnowsWhichTenantsExist(t *testing.T) {
	const owner, acct, tn1, tn2 = "exists-uid", "acct-exists", "tn-exists-a", "tn-exists-b"
	planLimitsSeed(t, owner, acct, tn1, tn2, "pro")
	limits := planLimitsStoreOn(t, seedDBURL())
	for tenant, want := range map[string]bool{tn1: true, "tn-never-created": false} {
		got, err := limits.TenantExists(context.Background(), tenant)
		if err != nil || got != want {
			t.Errorf("TenantExists(%s) = %v, %v; want %v", tenant, got, err, want)
		}
	}
}
