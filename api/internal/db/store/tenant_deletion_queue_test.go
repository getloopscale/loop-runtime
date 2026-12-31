// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package store

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/getloopscale/loop-runtime/api/internal/db"
	"github.com/getloopscale/loop-runtime/api/internal/ports"
)

// The database tests of the tenant deletion worker (#874). They run as the worker's role,
// loop_runtime_worker, with row level security enforced, as in production: a statement the
// policies hide rows from changes nothing and reports no error, which is how a data
// migration of another service did nothing in production.

// seedDeletionTenant seeds a tenant with a member, a subscription and a pending deletion
// whose grace period ends graceIn from now (force: none). It removes what is left of it,
// tombstone included, when the test ends.
func seedDeletionTenant(t *testing.T, ctx context.Context, pool *pgxpool.Pool, tenantID string, graceIn time.Duration, force bool) {
	t.Helper()
	seedGCTenant(t, ctx, pool, tenantID)
	cleanup := func() {
		for _, q := range []string{
			`DELETE FROM custom_domains WHERE tenant_id=$1`,
			`DELETE FROM usage_records WHERE tenant_id=$1`,
			`DELETE FROM projects WHERE tenant_id=$1`,
			`DELETE FROM tenants_pending_deletion WHERE tenant_id=$1`,
			`DELETE FROM subscriptions WHERE tenant_id=$1`,
			`DELETE FROM tenant_members WHERE tenant_id=$1`,
			`DELETE FROM tenant_tombstones WHERE tenant_id=$1`,
		} {
			_, _ = pool.Exec(ctx, q, tenantID)
		}
	}
	cleanup()
	t.Cleanup(cleanup)
	for _, q := range []struct {
		sql  string
		args []any
	}{
		{`INSERT INTO tenant_members (tenant_id, user_id, role) VALUES ($1, $2, 'owner')`, []any{tenantID, "u-" + tenantID}},
		{`INSERT INTO subscriptions (id, tenant_id, account_id) VALUES ($1, $2, $3)`, []any{"sub-" + tenantID, tenantID, "a-" + tenantID}},
		{`INSERT INTO tenants_pending_deletion (tenant_id, requested_by, reason, grace_until, force)
		  VALUES ($1, 'owner@example.com', 'user_request', now() + make_interval(secs => $2), $3)`, []any{tenantID, graceIn.Seconds(), force}},
	} {
		if _, err := pool.Exec(ctx, q.sql, q.args...); err != nil {
			t.Fatalf("seed %q: %v", q.sql, err)
		}
	}
}

// claimFor claims until it gets the tenant's deletion, ignoring other tests' tenants it may
// take: their deletions are deferred back at once.
func claimFor(t *testing.T, ctx context.Context, q *PostgresTenantDeletionQueue, tenantID string, lease time.Duration) (ports.TenantDeletionClaim, bool) {
	t.Helper()
	claims, err := q.ClaimDue(ctx, 50, lease)
	if err != nil {
		t.Fatalf("claim: %v", err)
	}
	var mine ports.TenantDeletionClaim
	found := false
	for _, c := range claims {
		if c.TenantID == tenantID {
			mine, found = c, true
			continue
		}
		_ = q.Defer(ctx, c, time.Now(), testBlocker)
	}
	return mine, found
}

func TestATenantDeletionIsClaimedOnlyOnceItsGracePeriodEnded(t *testing.T) {
	ctx, pool := meteringPool(t)
	q := &PostgresTenantDeletionQueue{DB: &db.PgxAdapter{Pool: pool}}
	seedDeletionTenant(t, ctx, pool, "tn-del-grace", time.Hour, false)
	seedDeletionTenant(t, ctx, pool, "tn-del-ended", -time.Second, false)
	seedDeletionTenant(t, ctx, pool, "tn-del-force", time.Hour, true)

	if _, found := claimFor(t, ctx, q, "tn-del-grace", time.Minute); found {
		t.Fatal("a deletion still in its grace period was claimed")
	}
	for _, id := range []string{"tn-del-ended", "tn-del-force"} {
		c, found := claimFor(t, ctx, q, id, time.Minute)
		if !found {
			t.Fatalf("%s was not claimed", id)
		}
		// An earlier claimFor may have taken and released it already, which counts an attempt.
		if c.LeaseToken == "" || c.Attempts < 1 || c.StartedAt.IsZero() {
			t.Fatalf("%s claimed as %+v: want a token, a counted attempt and a start time", id, c)
		}
		var state string
		if err := pool.QueryRow(ctx, `SELECT state FROM tenants_pending_deletion WHERE tenant_id=$1`, id).Scan(&state); err != nil || state != ports.TenantDeletionDeleting {
			t.Fatalf("%s is %q (%v) after the claim, want deleting", id, state, err)
		}
	}
}

func TestARestoreAfterTheClaimRemovesNothingAndAClaimAfterARestoreFindsNothing(t *testing.T) {
	ctx, pool := meteringPool(t)
	q := &PostgresTenantDeletionQueue{DB: &db.PgxAdapter{Pool: pool}}
	deletions := NewTenantDeletionStoreSqlc(&db.PgxAdapter{Pool: pool})

	// Claimed first: the restore changes nothing, even with the grace period running.
	seedDeletionTenant(t, ctx, pool, "tn-del-claimed", time.Hour, true)
	if _, found := claimFor(t, ctx, q, "tn-del-claimed", time.Minute); !found {
		t.Fatal("not claimed")
	}
	if _, err := pool.Exec(ctx, `UPDATE tenants_pending_deletion SET force=false WHERE tenant_id='tn-del-claimed'`); err != nil {
		t.Fatal(err)
	}
	if restored, err := deletions.CancelDeletion(ctx, "tn-del-claimed"); err != nil || restored {
		t.Fatalf("restore after the claim: restored=%v err=%v, want nothing restored", restored, err)
	}

	// Restored first: nothing is left to claim.
	seedDeletionTenant(t, ctx, pool, "tn-del-restored", 300*time.Millisecond, false)
	if restored, err := deletions.CancelDeletion(ctx, "tn-del-restored"); err != nil || !restored {
		t.Fatalf("restore in the grace period: restored=%v err=%v", restored, err)
	}
	time.Sleep(400 * time.Millisecond)
	if _, found := claimFor(t, ctx, q, "tn-del-restored", time.Minute); found {
		t.Fatal("a restored deletion was claimed")
	}
}

func TestAWorkerWhoseLeaseWasTakenOverChangesNothing(t *testing.T) {
	ctx, pool := meteringPool(t)
	q := &PostgresTenantDeletionQueue{DB: &db.PgxAdapter{Pool: pool}}
	seedDeletionTenant(t, ctx, pool, "tn-del-lease", -time.Second, false)

	first, found := claimFor(t, ctx, q, "tn-del-lease", 200*time.Millisecond)
	if !found {
		t.Fatal("not claimed")
	}
	if _, found := claimFor(t, ctx, q, "tn-del-lease", time.Minute); found {
		t.Fatal("a deletion was claimed again while its lease ran")
	}
	time.Sleep(300 * time.Millisecond)
	second, found := claimFor(t, ctx, q, "tn-del-lease", time.Minute)
	if !found || second.LeaseToken == first.LeaseToken || second.Attempts != 2 {
		t.Fatalf("after the lease: %+v found=%v, want a second attempt under a new token", second, found)
	}
	for name, err := range map[string]error{
		"SetStep": q.SetStep(ctx, first, "projects"),
		"Defer":   q.Defer(ctx, first, time.Now(), testBlocker),
	} {
		if !errors.Is(err, ports.ErrTenantDeletionLeaseLost) {
			t.Errorf("%s by the first worker: %v, want ErrTenantDeletionLeaseLost", name, err)
		}
	}
	if _, err := q.Purge(ctx, first); !errors.Is(err, ports.ErrTenantDeletionLeaseLost) {
		t.Fatalf("purge by the first worker: %v, want ErrTenantDeletionLeaseLost", err)
	}
	var tenants int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM tenants WHERE id='tn-del-lease'`).Scan(&tenants); err != nil || tenants != 1 {
		t.Fatalf("the stale purge removed the tenant: %d rows (%v)", tenants, err)
	}
	if err := q.SetStep(ctx, second, "projects"); err != nil {
		t.Fatalf("the worker holding the lease: %v", err)
	}
}

func TestThePurgeRemovesTheTenantAndWritesItsTombstoneInOneStep(t *testing.T) {
	ctx, pool := meteringPool(t)
	q := &PostgresTenantDeletionQueue{DB: &db.PgxAdapter{Pool: pool}}
	deletions := NewTenantDeletionStoreSqlc(&db.PgxAdapter{Pool: pool})
	const id = "tn-del-purge"
	seedDeletionTenant(t, ctx, pool, id, -time.Second, false)
	c, found := claimFor(t, ctx, q, id, time.Minute)
	if !found {
		t.Fatal("not claimed")
	}

	counts, err := q.Purge(ctx, c)
	if err != nil {
		t.Fatalf("purge: %v", err)
	}
	if counts["tenants"] != 1 || counts["tenant_members"] != 1 || counts["subscriptions"] != 1 {
		t.Fatalf("purge removed %v: want the tenant, its member and its subscription", counts)
	}
	var left int
	if err := pool.QueryRow(ctx, `SELECT (SELECT count(*) FROM tenants WHERE id=$1) + (SELECT count(*) FROM tenants_pending_deletion WHERE tenant_id=$1)
		+ (SELECT count(*) FROM tenant_members WHERE tenant_id=$1)`, id).Scan(&left); err != nil || left != 0 {
		t.Fatalf("%d rows of the tenant left (%v)", left, err)
	}
	tomb, err := deletions.GetTombstone(ctx, id)
	if err != nil || tomb == nil || tomb.Reason != "user_request" {
		t.Fatalf("tombstone %+v (%v)", tomb, err)
	}
	if _, err := q.Purge(ctx, c); !errors.Is(err, ports.ErrTenantDeletionLeaseLost) {
		t.Fatalf("a second purge: %v, want ErrTenantDeletionLeaseLost", err)
	}
}

func TestThePurgeStopsAtAProjectOrACustomDomainLeftUnderTheTenant(t *testing.T) {
	ctx, pool := meteringPool(t)
	q := &PostgresTenantDeletionQueue{DB: &db.PgxAdapter{Pool: pool}}
	for _, tc := range []struct {
		id, seed string
		want     error
	}{
		{"tn-del-project", `INSERT INTO projects (id, tenant_id, name, created_by) VALUES ('p-' || $1, $1, 'web', 'u-' || $1)`, ports.ErrTenantStillHasProjects},
		{"tn-del-domain", `INSERT INTO custom_domains (id, tenant_id, project_name, app_name, environment, domain, verification_token)
			VALUES ('cd-' || $1, $1, 'web', 'api', 'production', $1 || '.example.com', 'tok')`, ports.ErrTenantStillHasDomains},
	} {
		seedDeletionTenant(t, ctx, pool, tc.id, -time.Second, false)
		if _, err := pool.Exec(ctx, tc.seed, tc.id); err != nil {
			t.Fatalf("seed %s: %v", tc.id, err)
		}
		c, found := claimFor(t, ctx, q, tc.id, time.Minute)
		if !found {
			t.Fatalf("%s not claimed", tc.id)
		}
		if _, err := q.Purge(ctx, c); !errors.Is(err, tc.want) {
			t.Fatalf("%s: purge %v, want %v", tc.id, err, tc.want)
		}
		var tenants int
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM tenants WHERE id=$1`, tc.id).Scan(&tenants); err != nil || tenants != 1 {
			t.Fatalf("%s: the refused purge removed the tenant (%d, %v)", tc.id, tenants, err)
		}
	}
}

// A local rehearsal of the deletion protocol, in the manner of a deterministic simulation
// workload (no Antithesis run: a local run has no fault injection, branching or replay).
// Restorers and workers race on tenants whose grace periods end while they run. The workers
// claim with a lease shorter than some of their attempts, so leases run out mid-attempt and
// another worker takes the deletion over while the first still works on it. Properties:
//
//   - a restored tenant is never purged, and a restore never cancels a deletion a worker
//     took: the restore and the claim each win alone;
//   - a tenant is purged once;
//   - only the worker holding the current lease purges: a worker whose lease was taken
//     over is fenced by its token;
//   - and, to show the workload reached the hard cases, some tenants end restored, some
//     purged, and some purge was refused to a worker whose lease was taken over.
//
// Planted defects it catches, run by hand when the queries change: a restore without its
// grace condition (a restore cancels a deletion a worker took), and a purge that does not
// check its lease token (a worker whose lease was taken over purges).
func TestRestoresAndWorkersRacingNeverRestoreAPurgedTenantNorPurgeTwice(t *testing.T) {
	ctx, pool := meteringPool(t)
	q := &PostgresTenantDeletionQueue{DB: &db.PgxAdapter{Pool: pool}}
	deletions := NewTenantDeletionStoreSqlc(&db.PgxAdapter{Pool: pool})
	const tenants, workers = 24, 4
	ids := make([]string, tenants)
	for i := range ids {
		ids[i] = fmt.Sprintf("tn-del-race-%02d", i)
		seedDeletionTenant(t, ctx, pool, ids[i], time.Duration(50+rand.IntN(400))*time.Millisecond, false)
	}

	var (
		mu       sync.Mutex
		restored = map[string]bool{}
		purged   = map[string]int{}
		latest   = map[string]string{}
		stale    []string
		fenced   atomic.Int64
		// cancelledTaken lists the tenants a restore cancelled after a worker took them.
		cancelledTaken []string
	)
	deadline := time.Now().Add(6 * time.Second)
	var wg sync.WaitGroup
	for _, id := range ids {
		wg.Add(1)
		go func() {
			defer wg.Done()
			time.Sleep(time.Duration(rand.IntN(500)) * time.Millisecond)
			// Under the lock the claims take, so a restore is ordered against every claim.
			mu.Lock()
			defer mu.Unlock()
			ok, err := deletions.CancelDeletion(ctx, id)
			if err != nil {
				t.Errorf("restore %s: %v", id, err)
				return
			}
			if ok {
				restored[id] = true
				if latest[id] != "" {
					cancelledTaken = append(cancelledTaken, id)
				}
			}
		}()
	}
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for time.Now().Before(deadline) {
				// The claim and the record of whose lease is current happen under one lock, so
				// the record follows the order the database granted the leases in.
				mu.Lock()
				claims, err := q.ClaimDue(ctx, 2, 150*time.Millisecond)
				for _, c := range claims {
					latest[c.TenantID] = c.LeaseToken
				}
				mu.Unlock()
				if err != nil {
					t.Errorf("claim: %v", err)
					return
				}
				for _, c := range claims {
					if !isRaceTenant(c.TenantID) {
						_ = q.Defer(ctx, c, time.Now(), testBlocker)
						continue
					}
					time.Sleep(time.Duration(rand.IntN(250)) * time.Millisecond)
					// Held under the lock, so no claim lands between the purge and the check
					// of whose lease it was.
					mu.Lock()
					_, err := q.Purge(ctx, c)
					switch {
					case err == nil:
						purged[c.TenantID]++
						if latest[c.TenantID] != c.LeaseToken {
							stale = append(stale, c.TenantID)
						}
					case errors.Is(err, ports.ErrTenantDeletionLeaseLost):
						if latest[c.TenantID] != c.LeaseToken {
							fenced.Add(1)
						}
					default:
						t.Errorf("purge %s: %v", c.TenantID, err)
					}
					mu.Unlock()
				}
				time.Sleep(10 * time.Millisecond)
			}
		}()
	}
	wg.Wait()

	for _, id := range ids {
		if restored[id] && purged[id] > 0 {
			t.Errorf("%s was restored and purged", id)
		}
		if purged[id] > 1 {
			t.Errorf("%s was purged %d times", id, purged[id])
		}
		if !restored[id] && purged[id] == 0 {
			t.Errorf("%s ended neither restored nor purged", id)
		}
	}
	if len(cancelledTaken) > 0 {
		t.Errorf("a restore cancelled a deletion a worker had taken: %v", cancelledTaken)
	}
	if len(stale) > 0 {
		t.Errorf("a worker whose lease was taken over purged: %v", stale)
	}
	nRestored, nPurged := len(restored), len(purged)
	t.Logf("restored %d, purged %d, purges refused to a worker whose lease was taken over %d", nRestored, nPurged, fenced.Load())
	if nRestored == 0 || nPurged == 0 || fenced.Load() == 0 {
		t.Fatalf("the workload did not reach the hard cases: restored %d, purged %d, stale purges refused %d", nRestored, nPurged, fenced.Load())
	}
}

func isRaceTenant(id string) bool {
	return len(id) > len("tn-del-race-") && id[:len("tn-del-race-")] == "tn-del-race-"
}

// A subscription is the Account's. Purging the team it was opened under keeps it for the
// Account's other teams, on the oldest of them; purging the Account's last team removes it.
func TestThePurgeKeepsTheAccountSubscriptionForItsOtherTeams(t *testing.T) {
	ctx, pool := meteringPool(t)
	q := &PostgresTenantDeletionQueue{DB: &db.PgxAdapter{Pool: pool}}
	const holder, sibling = "tn-del-subholder", "tn-del-subsibling"
	seedDeletionTenant(t, ctx, pool, holder, -time.Second, false)
	t.Cleanup(func() {
		for _, q := range []string{`DELETE FROM subscriptions WHERE tenant_id=$1`, `DELETE FROM tenants WHERE id=$1`} {
			_, _ = pool.Exec(ctx, q, sibling)
		}
	})
	if _, err := pool.Exec(ctx, `INSERT INTO tenants (id, slug, owner_id, account_id, cell_id) VALUES ($1, $1, $2, $3, 'cell-0')`,
		sibling, "u-"+holder, "a-"+holder); err != nil {
		t.Fatalf("seed the sibling team: %v", err)
	}
	c, found := claimFor(t, ctx, q, holder, time.Minute)
	if !found {
		t.Fatal("not claimed")
	}
	counts, err := q.Purge(ctx, c)
	if err != nil {
		t.Fatalf("purge: %v", err)
	}
	var owner string
	if err := pool.QueryRow(ctx, `SELECT tenant_id FROM subscriptions WHERE account_id=$1`, "a-"+holder).Scan(&owner); err != nil || owner != sibling {
		t.Fatalf("the Account's subscription is under %q (%v), want %s; purge removed %v", owner, err, sibling, counts)
	}
}

// The last team of an Account whose Stripe subscription still bills is not purged: the
// purge would remove the record of a subscription that keeps charging.
func TestThePurgeStopsAtTheLastTeamOfAnAccountStripeStillBills(t *testing.T) {
	ctx, pool := meteringPool(t)
	q := &PostgresTenantDeletionQueue{DB: &db.PgxAdapter{Pool: pool}}
	const id = "tn-del-stripe"
	seedDeletionTenant(t, ctx, pool, id, -time.Second, false)
	if _, err := pool.Exec(ctx, `UPDATE subscriptions SET stripe_subscription_id='sub_live' WHERE tenant_id=$1`, id); err != nil {
		t.Fatal(err)
	}
	c, found := claimFor(t, ctx, q, id, time.Minute)
	if !found {
		t.Fatal("not claimed")
	}
	if _, err := q.Purge(ctx, c); !errors.Is(err, ports.ErrTenantHoldsLiveSubscription) {
		t.Fatalf("purge: %v, want ErrTenantHoldsLiveSubscription", err)
	}
	if _, err := pool.Exec(ctx, `UPDATE subscriptions SET status='canceled' WHERE tenant_id=$1`, id); err != nil {
		t.Fatal(err)
	}
	if _, err := q.Purge(ctx, c); err != nil {
		t.Fatalf("purge once the subscription is cancelled: %v", err)
	}
}
