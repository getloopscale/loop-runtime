// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package store

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/getloopscale/loop-runtime/api/internal/db"
	"github.com/getloopscale/loop-runtime/api/internal/ports"
)

// The database tests of a tenant deletion against the Account's billing (#2002), as the
// worker's role with row level security enforced.

var testBlocker = ports.TenantDeletionBlocker{Kind: ports.TenantDeletionWaiting, Code: "TEST", Message: "released by a test"}

// seedSiblingTeam adds a second team to tenantID's Account, removed when the test ends.
func seedSiblingTeam(t *testing.T, ctx context.Context, pool *pgxpool.Pool, tenantID, sibling string) {
	t.Helper()
	cleanup := func() {
		for _, q := range []string{
			`DELETE FROM tenants_pending_deletion WHERE tenant_id=$1`,
			`DELETE FROM usage_records WHERE tenant_id=$1`,
			`DELETE FROM subscriptions WHERE tenant_id=$1`,
			`DELETE FROM tenants WHERE id=$1`,
		} {
			_, _ = pool.Exec(ctx, q, sibling)
		}
	}
	cleanup()
	t.Cleanup(cleanup)
	if _, err := pool.Exec(ctx, `INSERT INTO tenants (id, slug, owner_id, account_id, cell_id) VALUES ($1, $1, $2, $3, 'cell-0')`,
		sibling, "u-"+tenantID, "a-"+tenantID); err != nil {
		t.Fatalf("seed the sibling team: %v", err)
	}
}

func seedUsage(t *testing.T, ctx context.Context, pool *pgxpool.Pool, tenantID string, reported bool) {
	t.Helper()
	if _, err := pool.Exec(ctx, `INSERT INTO usage_records (id, tenant_id, metric, quantity, period_start, period_end, reported_to_stripe)
		VALUES ($1, $2, 'builds', 5, date_trunc('month', now()), date_trunc('month', now()) + interval '1 month', $3)`,
		"ur-"+tenantID, tenantID, reported); err != nil {
		t.Fatalf("seed usage: %v", err)
	}
}

// seedBillingTeam seeds a team with an owner and the Account's subscription, without a deletion
// request, and removes what is left of it when the test ends.
func seedBillingTeam(t *testing.T, ctx context.Context, pool *pgxpool.Pool, tenantID string) {
	t.Helper()
	seedGCTenant(t, ctx, pool, tenantID)
	cleanup := func() {
		for _, q := range []string{
			`DELETE FROM tenants_pending_deletion WHERE tenant_id=$1`,
			`DELETE FROM usage_records WHERE tenant_id=$1`,
			`DELETE FROM subscriptions WHERE tenant_id=$1`,
			`DELETE FROM tenant_tombstones WHERE tenant_id=$1`,
		} {
			_, _ = pool.Exec(ctx, q, tenantID)
		}
	}
	cleanup()
	t.Cleanup(cleanup)
	if _, err := pool.Exec(ctx, `INSERT INTO subscriptions (id, tenant_id, account_id) VALUES ($1, $2, $3)`,
		"sub-"+tenantID, tenantID, "a-"+tenantID); err != nil {
		t.Fatalf("seed the subscription: %v", err)
	}
}

func execOrFail(t *testing.T, ctx context.Context, pool *pgxpool.Pool, q string, args ...any) {
	t.Helper()
	if _, err := pool.Exec(ctx, q, args...); err != nil {
		t.Fatalf("%s: %v", q, err)
	}
}

func deletionRequest(id string) ports.DeletionRequest {
	grace := time.Now().Add(time.Hour)
	return ports.DeletionRequest{TenantID: id, RequestedBy: "owner@example.com", Reason: "user_request", GraceUntil: &grace}
}

// The scheduler refuses the request that would leave a subscription Stripe still bills, and
// will go on billing, with no team. The Account's other teams count unless they are being
// deleted too; a subscription cancelled at the end of its period is accepted, since it ends
// on its own; a request already recorded is returned as it is.
func TestTheSchedulerRefusesOnlyTheLastTeamOfASubscriptionThatGoesOn(t *testing.T) {
	ctx, pool := meteringPool(t)
	scheduler := NewTenantDeletionSchedulerSqlc(&db.PgxAdapter{Pool: pool})
	const id, sibling = "tn-sched", "tn-sched-sibling"
	seedBillingTeam(t, ctx, pool, id)
	pending := func() int {
		var n int
		_ = pool.QueryRow(ctx, `SELECT count(*) FROM tenants_pending_deletion WHERE tenant_id=$1`, id).Scan(&n)
		return n
	}
	schedule := func(when string, wantRefused bool) {
		t.Helper()
		execOrFail(t, ctx, pool, `DELETE FROM tenants_pending_deletion WHERE tenant_id=$1`, id)
		record, err := scheduler.ScheduleDeletion(ctx, deletionRequest(id))
		refused := errors.Is(err, ports.ErrLastTeamOfLiveSubscription)
		if refused != wantRefused || (!refused && (err != nil || record == nil)) {
			t.Fatalf("%s: ScheduleDeletion = %+v, %v; want refused %v", when, record, err, wantRefused)
		}
		if want := map[bool]int{true: 0, false: 1}[wantRefused]; pending() != want {
			t.Fatalf("%s: %d requests recorded, want %d", when, pending(), want)
		}
	}
	schedule("no Stripe subscription", false)
	execOrFail(t, ctx, pool, `UPDATE subscriptions SET stripe_subscription_id='sub_live' WHERE tenant_id=$1`, id)
	schedule("the only team of a live subscription", true)
	execOrFail(t, ctx, pool, `UPDATE subscriptions SET cancel_at_period_end=true WHERE tenant_id=$1`, id)
	schedule("a subscription cancelled at the end of its period", false)
	execOrFail(t, ctx, pool, `UPDATE subscriptions SET cancel_at_period_end=false WHERE tenant_id=$1`, id)
	seedSiblingTeam(t, ctx, pool, id, sibling)
	schedule("with another team", false)
	execOrFail(t, ctx, pool, `INSERT INTO tenants_pending_deletion (tenant_id, requested_by, reason, grace_until) VALUES ($1, 'o@example.com', 'user_request', now() + interval '1 hour')`, sibling)
	schedule("with another team being deleted", true)
	execOrFail(t, ctx, pool, `UPDATE subscriptions SET status='canceled' WHERE tenant_id=$1`, id)
	schedule("a cancelled subscription", false)

	execOrFail(t, ctx, pool, `UPDATE subscriptions SET status='active' WHERE tenant_id=$1`, id)
	first, err := scheduler.ScheduleDeletion(ctx, deletionRequest(id))
	if err != nil || first == nil {
		t.Fatalf("a request already recorded: %+v, %v; want it returned", first, err)
	}
}

// Two teams of one Account deleted at once, with a subscription that goes on: each request
// reads whether the other team is still there, so without a lock on the Account both can find
// it there and both be recorded, leaving the subscription billing with no team. Under the lock
// exactly one is recorded, every time.
func TestTwoTeamsOfOneAccountDeletedAtOnceAreNeverBothScheduled(t *testing.T) {
	ctx, pool := meteringPool(t)
	scheduler := NewTenantDeletionSchedulerSqlc(&db.PgxAdapter{Pool: pool})
	const a, b = "tn-race-a", "tn-race-b"
	seedBillingTeam(t, ctx, pool, a)
	seedSiblingTeam(t, ctx, pool, a, b)
	execOrFail(t, ctx, pool, `UPDATE subscriptions SET stripe_subscription_id='sub_live' WHERE tenant_id=$1`, a)
	const rounds = 200
	for round := range rounds {
		execOrFail(t, ctx, pool, `DELETE FROM tenants_pending_deletion WHERE tenant_id = ANY($1)`, []string{a, b})
		start := make(chan struct{})
		var wg sync.WaitGroup
		results := make([]error, 2)
		for i, id := range []string{a, b} {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				_, results[i] = scheduler.ScheduleDeletion(ctx, deletionRequest(id))
			}()
		}
		close(start)
		wg.Wait()
		scheduled := 0
		for i, err := range results {
			switch {
			case err == nil:
				scheduled++
			case !errors.Is(err, ports.ErrLastTeamOfLiveSubscription):
				t.Fatalf("round %d, team %d: %v", round, i, err)
			}
		}
		if scheduled != 1 {
			t.Fatalf("round %d: %d of the two teams were scheduled, want exactly one", round, scheduled)
		}
	}
}

// A last team whose subscription was cancelled at the end of its period waits for it to end:
// usage still billable is reported first, then the subscription ends, and usage left
// unreported after it ends, which nothing can bill, goes with the team.
func TestThePurgeOfALastTeamWaitsForItsCancelledSubscriptionToEnd(t *testing.T) {
	ctx, pool := meteringPool(t)
	q := &PostgresTenantDeletionQueue{DB: &db.PgxAdapter{Pool: pool}}
	const id = "tn-del-ending"
	seedDeletionTenant(t, ctx, pool, id, -time.Second, false)
	execOrFail(t, ctx, pool, `UPDATE subscriptions SET stripe_subscription_id='sub_live', stripe_subscription_item_id='si_live', cancel_at_period_end=true WHERE tenant_id=$1`, id)
	seedUsage(t, ctx, pool, id, false)
	c, found := claimFor(t, ctx, q, id, time.Minute)
	if !found {
		t.Fatal("not claimed")
	}
	if _, err := q.Purge(ctx, c); !errors.Is(err, ports.ErrTenantHasUnreportedUsage) {
		t.Fatalf("purge with billable usage: %v, want ErrTenantHasUnreportedUsage", err)
	}
	execOrFail(t, ctx, pool, `UPDATE usage_records SET reported_to_stripe=true WHERE tenant_id=$1`, id)
	if _, err := q.Purge(ctx, c); !errors.Is(err, ports.ErrTenantSubscriptionEnding) {
		t.Fatalf("purge before the subscription ended: %v, want ErrTenantSubscriptionEnding", err)
	}
	execOrFail(t, ctx, pool, `UPDATE subscriptions SET status='canceled' WHERE tenant_id=$1`, id)
	execOrFail(t, ctx, pool, `UPDATE usage_records SET reported_to_stripe=false WHERE tenant_id=$1`, id)
	counts, err := q.Purge(ctx, c)
	if err != nil {
		t.Fatalf("purge once the subscription ended: %v", err)
	}
	if counts["usage_records_unbilled"] != 1 {
		t.Fatalf("purge counted %v, want the usage nothing could bill", counts)
	}
}

// Usage the Account's subscription can still bill outlives the purge until the console's
// reporter sent it to Stripe: the reporter finds each record's subscription through its team.
// The purge waits, and changes nothing meanwhile.
func TestThePurgeWaitsForUsageTheSubscriptionCanStillBill(t *testing.T) {
	ctx, pool := meteringPool(t)
	q := &PostgresTenantDeletionQueue{DB: &db.PgxAdapter{Pool: pool}}
	const id, sibling = "tn-del-usage", "tn-del-usage-sibling"
	seedDeletionTenant(t, ctx, pool, id, -time.Second, false)
	seedSiblingTeam(t, ctx, pool, id, sibling)
	if _, err := pool.Exec(ctx, `UPDATE subscriptions SET stripe_subscription_id='sub_live', stripe_subscription_item_id='si_live' WHERE tenant_id=$1`, id); err != nil {
		t.Fatal(err)
	}
	seedUsage(t, ctx, pool, id, false)
	c, found := claimFor(t, ctx, q, id, time.Minute)
	if !found {
		t.Fatal("not claimed")
	}
	if _, err := q.Purge(ctx, c); !errors.Is(err, ports.ErrTenantHasUnreportedUsage) {
		t.Fatalf("purge with unreported usage: %v, want ErrTenantHasUnreportedUsage", err)
	}
	var tenants, owner int
	_ = pool.QueryRow(ctx, `SELECT count(*) FROM tenants WHERE id=$1`, id).Scan(&tenants)
	_ = pool.QueryRow(ctx, `SELECT count(*) FROM subscriptions WHERE tenant_id=$1`, id).Scan(&owner)
	if tenants != 1 || owner != 1 {
		t.Fatalf("a purge that waited changed the team: %d tenants, %d subscriptions under it", tenants, owner)
	}
	if _, err := pool.Exec(ctx, `UPDATE usage_records SET reported_to_stripe=true WHERE tenant_id=$1`, id); err != nil {
		t.Fatal(err)
	}
	if _, err := q.Purge(ctx, c); err != nil {
		t.Fatalf("purge once the usage was reported: %v", err)
	}
}

// Usage nothing can bill any more, with no Stripe subscription item or a cancelled
// subscription, is removed with the team and counted in its tombstone.
func TestThePurgeRemovesUsageNothingCanBillAndCountsIt(t *testing.T) {
	ctx, pool := meteringPool(t)
	q := &PostgresTenantDeletionQueue{DB: &db.PgxAdapter{Pool: pool}}
	const id = "tn-del-unbilled"
	seedDeletionTenant(t, ctx, pool, id, -time.Second, false)
	seedUsage(t, ctx, pool, id, false)
	c, found := claimFor(t, ctx, q, id, time.Minute)
	if !found {
		t.Fatal("not claimed")
	}
	counts, err := q.Purge(ctx, c)
	if err != nil {
		t.Fatalf("purge: %v", err)
	}
	if counts["usage_records_unbilled"] != 1 {
		t.Fatalf("purge counted %v, want one unbilled usage record", counts)
	}
}

// What an attempt stopped at is kept with the deletion and read back with it.
func TestADeferredDeletionKeepsWhatItStoppedAt(t *testing.T) {
	ctx, pool := meteringPool(t)
	adapter := &db.PgxAdapter{Pool: pool}
	q := &PostgresTenantDeletionQueue{DB: adapter}
	const id = "tn-del-blocker"
	seedDeletionTenant(t, ctx, pool, id, -time.Second, false)
	c, found := claimFor(t, ctx, q, id, time.Minute)
	if !found {
		t.Fatal("not claimed")
	}
	want := ports.TenantDeletionBlocker{Kind: ports.TenantDeletionFailed, Code: ports.DeletionBlockedLiveSubscription, Message: "cancel the subscription first"}
	if err := q.Defer(ctx, c, time.Now().Add(time.Minute), want); err != nil {
		t.Fatalf("defer: %v", err)
	}
	record, err := NewTenantDeletionStoreSqlc(adapter).GetPendingDeletion(ctx, id)
	if err != nil || record == nil || record.Blocker == nil {
		t.Fatalf("read back %+v, %v; want the blocker", record, err)
	}
	got := *record.Blocker
	if got.Kind != want.Kind || got.Code != want.Code || got.Message != want.Message || time.Since(got.At) > time.Minute {
		t.Fatalf("read back %+v, want %+v recorded now", got, want)
	}
}
