// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package integration

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/getloopscale/loop-runtime/api/internal/billing/standing"
)

// subscriptions mirrors the Stripe subscription of an Account. loop-console's webhook
// writes it; the runtime reads it to decide what the Account's workloads may do (#1388).

// seedSubscription gives a fresh tenant an Account with an active subscription row and
// returns the account id. The rows go when the test ends.
func seedSubscription(t *testing.T, super *pgxpool.Pool) string {
	t.Helper()
	ctx := context.Background()
	tenantID := fmt.Sprintf("tn-sub-%d", time.Now().UnixNano())
	seedTenantForBuild(t, super, tenantID)
	account := "acct-" + tenantID
	if _, err := super.Exec(ctx, `INSERT INTO subscriptions (id, tenant_id, account_id, plan, status)
		VALUES ($1, $2, $3, 'pro', 'active')`, "sub-"+tenantID, tenantID, account); err != nil {
		t.Fatalf("seed subscription: %v", err)
	}
	t.Cleanup(func() {
		if _, err := super.Exec(context.Background(), `DELETE FROM subscriptions WHERE account_id = $1`, account); err != nil {
			t.Errorf("delete the seeded subscription: %v", err)
		}
	})
	return account
}

// setStatus writes the status alone, as the webhook does.
func setStatus(t *testing.T, pool *pgxpool.Pool, account string, status standing.Status) error {
	t.Helper()
	_, err := pool.Exec(context.Background(), `UPDATE subscriptions SET status = $2 WHERE account_id = $1`, account, string(status))
	return err
}

// delinquentSince reads the row's delinquent_since; ok is false when it is NULL.
func delinquentSince(t *testing.T, pool *pgxpool.Pool, account string) (since time.Time, ok bool) {
	t.Helper()
	var v *time.Time
	if err := pool.QueryRow(context.Background(),
		`SELECT delinquent_since FROM subscriptions WHERE account_id = $1`, account).Scan(&v); err != nil {
		t.Fatalf("read delinquent_since: %v", err)
	}
	if v == nil {
		return time.Time{}, false
	}
	return *v, true
}

// Every status Stripe sends can be stored. A status the table refused would fail the
// webhook on every delivery and leave the previous status in place (#1398).
func TestSubscriptionMirror_StoresEveryStripeStatus(t *testing.T) {
	super := poolFor(t, dsnOrSkip(t, "LOOP_RUNTIME_RLS_AUDIT_SUPERUSER_URL"))
	account := seedSubscription(t, super)

	for _, status := range standing.StripeStatuses {
		t.Run(string(status), func(t *testing.T) {
			if err := setStatus(t, super, account, status); err != nil {
				t.Fatalf("status %s was refused: %v", status, err)
			}
		})
	}
}

// A status Stripe does not have is refused, so a typo in a writer fails loudly.
func TestSubscriptionMirror_RefusesAStatusStripeDoesNotHave(t *testing.T) {
	super := poolFor(t, dsnOrSkip(t, "LOOP_RUNTIME_RLS_AUDIT_SUPERUSER_URL"))
	account := seedSubscription(t, super)

	if err := setStatus(t, super, account, "overdue"); err == nil {
		t.Fatal("status overdue was stored; the mirror must hold Stripe's statuses only")
	}
}

// The database sets delinquent_since when the status becomes past_due or unpaid, keeps it
// while the subscription stays delinquent, and clears it when it leaves. The grace period
// is counted from it, so a move from past_due to unpaid must not restart it.
func TestSubscriptionMirror_DerivesDelinquentSinceFromTheStatus(t *testing.T) {
	super := poolFor(t, dsnOrSkip(t, "LOOP_RUNTIME_RLS_AUDIT_SUPERUSER_URL"))
	account := seedSubscription(t, super)

	if _, ok := delinquentSince(t, super, account); ok {
		t.Fatal("an active row has delinquent_since")
	}

	before := time.Now().Add(-time.Minute)
	if err := setStatus(t, super, account, standing.PastDue); err != nil {
		t.Fatal(err)
	}
	first, ok := delinquentSince(t, super, account)
	if !ok || first.Before(before) || first.After(time.Now().Add(time.Minute)) {
		t.Fatalf("after past_due: delinquent_since = %v (set=%t); want the time of the write", first, ok)
	}

	time.Sleep(10 * time.Millisecond)
	if err := setStatus(t, super, account, standing.Unpaid); err != nil {
		t.Fatal(err)
	}
	if again, ok := delinquentSince(t, super, account); !ok || !again.Equal(first) {
		t.Fatalf("after past_due to unpaid: delinquent_since = %v (set=%t); want it kept at %v", again, ok, first)
	}
	if _, err := super.Exec(context.Background(),
		`UPDATE subscriptions SET current_period_end = now() WHERE account_id = $1`, account); err != nil {
		t.Fatal(err)
	}
	if again, ok := delinquentSince(t, super, account); !ok || !again.Equal(first) {
		t.Fatalf("after a write of another column: delinquent_since = %v (set=%t); want it kept at %v", again, ok, first)
	}

	if err := setStatus(t, super, account, standing.Active); err != nil {
		t.Fatal(err)
	}
	if v, ok := delinquentSince(t, super, account); ok {
		t.Fatalf("after active: delinquent_since = %v; want it cleared", v)
	}

	if err := setStatus(t, super, account, standing.PastDue); err != nil {
		t.Fatal(err)
	}
	if next, ok := delinquentSince(t, super, account); !ok || !next.After(first) {
		t.Fatalf("a second delinquency: delinquent_since = %v (set=%t); want a new time after %v", next, ok, first)
	}

	if err := setStatus(t, super, account, standing.Canceled); err != nil {
		t.Fatal(err)
	}
	if v, ok := delinquentSince(t, super, account); ok {
		t.Fatalf("after past_due to canceled: delinquent_since = %v; want it cleared", v)
	}
}

// A row inserted already delinquent gets delinquent_since too.
func TestSubscriptionMirror_ARowInsertedDelinquentHasDelinquentSince(t *testing.T) {
	super := poolFor(t, dsnOrSkip(t, "LOOP_RUNTIME_RLS_AUDIT_SUPERUSER_URL"))
	ctx := context.Background()
	tenantID := fmt.Sprintf("tn-sub-ins-%d", time.Now().UnixNano())
	seedTenantForBuild(t, super, tenantID)
	account := "acct-" + tenantID
	if _, err := super.Exec(ctx, `INSERT INTO subscriptions (id, tenant_id, account_id, plan, status)
		VALUES ($1, $2, $3, 'pro', 'past_due')`, "sub-"+tenantID, tenantID, account); err != nil {
		t.Fatalf("insert a past_due row: %v", err)
	}
	t.Cleanup(func() {
		if _, err := super.Exec(context.Background(), `DELETE FROM subscriptions WHERE account_id = $1`, account); err != nil {
			t.Errorf("delete the inserted subscription: %v", err)
		}
	})

	if _, ok := delinquentSince(t, super, account); !ok {
		t.Fatal("a row inserted past_due has no delinquent_since")
	}
}

// delinquent_since belongs to the database. A writer that sets it, even to a plausible
// value, is refused, so a webhook cannot move the end of a grace period.
func TestSubscriptionMirror_RefusesAWriteOfDelinquentSince(t *testing.T) {
	super := poolFor(t, dsnOrSkip(t, "LOOP_RUNTIME_RLS_AUDIT_SUPERUSER_URL"))
	account := seedSubscription(t, super)
	ctx := context.Background()

	if _, err := super.Exec(ctx, `UPDATE subscriptions SET status = 'past_due', delinquent_since = now() - interval '30 days'
		WHERE account_id = $1`, account); err == nil {
		t.Fatal("a write of delinquent_since with past_due was stored")
	}
	if err := setStatus(t, super, account, standing.PastDue); err != nil {
		t.Fatal(err)
	}
	if _, err := super.Exec(ctx, `UPDATE subscriptions SET delinquent_since = delinquent_since - interval '30 days'
		WHERE account_id = $1`, account); err == nil {
		t.Fatal("moving delinquent_since back was stored")
	}
	if _, err := super.Exec(ctx, `UPDATE subscriptions SET status = 'active', delinquent_since = NULL
		WHERE account_id = $1`, account); err == nil {
		t.Fatal("clearing delinquent_since by hand was stored")
	}

	tenantID := fmt.Sprintf("tn-sub-w-%d", time.Now().UnixNano())
	seedTenantForBuild(t, super, tenantID)
	other := "acct-" + tenantID
	if _, err := super.Exec(ctx, `INSERT INTO subscriptions (id, tenant_id, account_id, plan, status, delinquent_since)
		VALUES ($1, $2, $3, 'pro', 'past_due', now())`, "sub-"+tenantID, tenantID, other); err == nil {
		if _, err := super.Exec(ctx, `DELETE FROM subscriptions WHERE account_id = $1`, other); err != nil {
			t.Errorf("delete the row that should not exist: %v", err)
		}
		t.Fatal("an insert that writes delinquent_since was stored")
	}
}

// nextStandingFor waits up to wait for the next notification about account, skipping any
// other account's, which a test running beside this one may send. It reports whether one
// arrived; any failure of the listener other than the wait running out fails the test.
func nextStandingFor(t *testing.T, conn *pgx.Conn, account string, wait time.Duration) bool {
	t.Helper()
	waitCtx, cancel := context.WithTimeout(context.Background(), wait)
	defer cancel()
	for {
		n, err := conn.WaitForNotification(waitCtx)
		if errors.Is(waitCtx.Err(), context.DeadlineExceeded) {
			return false
		}
		if err != nil {
			t.Fatalf("waiting on %s: %v", standing.ChangedChannel, err)
		}
		if n.Payload == account {
			return true
		}
	}
}

// A change of status or plan notifies the runtime on commit, with the account as the
// payload; a write that changes neither (the webhook records the period and the price on
// every event) sends nothing. The worker role listens, as the runtime's reconciler runs on
// the worker pool.
func TestSubscriptionMirror_ChangesThatMoveTheStandingNotifyAndNothingElse(t *testing.T) {
	super := poolFor(t, dsnOrSkip(t, "LOOP_RUNTIME_RLS_AUDIT_SUPERUSER_URL"))
	worker := poolFor(t, dsnOrSkip(t, "LOOP_RUNTIME_WORKER_DATABASE_URL"))
	ctx := context.Background()

	listener, err := worker.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	conn := listener.Hijack()
	t.Cleanup(func() { _ = conn.Close(context.Background()) })
	if _, err := conn.Exec(ctx, "LISTEN "+standing.ChangedChannel); err != nil {
		t.Fatal(err)
	}

	account := seedSubscription(t, super)
	if !nextStandingFor(t, conn, account, 10*time.Second) {
		t.Fatal("creating the subscription row sent no notification")
	}

	exec := func(sql string) {
		t.Helper()
		if _, err := super.Exec(ctx, sql, account); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}

	exec(`UPDATE subscriptions SET current_period_end = now(), updated_at = now(), status = 'active', plan = 'pro' WHERE account_id = $1`)
	if nextStandingFor(t, conn, account, 2*time.Second) {
		t.Fatal("a write that left status and plan as they were sent a notification")
	}

	for _, sql := range []string{
		`UPDATE subscriptions SET status = 'trialing' WHERE account_id = $1`,
		`UPDATE subscriptions SET status = 'past_due' WHERE account_id = $1`,
		`UPDATE subscriptions SET status = 'unpaid' WHERE account_id = $1`,
		`UPDATE subscriptions SET status = 'active' WHERE account_id = $1`,
		`UPDATE subscriptions SET plan = 'team' WHERE account_id = $1`,
	} {
		exec(sql)
		if !nextStandingFor(t, conn, account, 10*time.Second) {
			t.Fatalf("%s sent no notification", sql)
		}
	}
}

// migrationBody reads one direction of migration 000102 without its BEGIN and COMMIT, so a
// test can run it inside a transaction it rolls back.
func migrationBody(t *testing.T, direction string) string {
	t.Helper()
	_, here, _, _ := runtime.Caller(0)
	data, err := os.ReadFile(filepath.Join(filepath.Dir(here), "..", "..", "internal", "db", "migrations",
		"000102_subscription_standing."+direction+".sql"))
	if err != nil {
		t.Fatal(err)
	}
	var kept []string
	for _, line := range strings.Split(string(data), "\n") {
		if s := strings.TrimSpace(line); s == "BEGIN;" || s == "COMMIT;" {
			continue
		}
		kept = append(kept, line)
	}
	return strings.Join(kept, "\n")
}

// inRolledBackTx runs fn in a transaction of pool that is always rolled back, so the
// migration it runs changes nothing other tests see.
func inRolledBackTx(t *testing.T, pool *pgxpool.Pool, fn func(tx pgx.Tx)) {
	t.Helper()
	tx, err := pool.Begin(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	fn(tx)
}

// scopeTxToTenant scopes the rest of tx to tenantID, as the request path does, or to no tenant at
// all with "", as a migration runs.
func scopeTxToTenant(t *testing.T, tx pgx.Tx, tenantID string) {
	t.Helper()
	if _, err := tx.Exec(context.Background(), `SELECT set_config('app.tenant_id', $1, true)`, tenantID); err != nil {
		t.Fatal(err)
	}
}

// clearHeldStatuses moves, inside tx, every row the rollback refuses on to canceled, so a
// row another test or tenant left paused cannot make a rollback that must run refuse. tx
// is rolled back, so nothing is rewritten for good.
func clearHeldStatuses(t *testing.T, tx pgx.Tx) {
	t.Helper()
	for _, sql := range []string{
		`ALTER TABLE subscriptions NO FORCE ROW LEVEL SECURITY`,
		`UPDATE subscriptions SET status = 'canceled' WHERE status IN ('incomplete_expired', 'paused')`,
		`ALTER TABLE subscriptions FORCE ROW LEVEL SECURITY`,
	} {
		if _, err := tx.Exec(context.Background(), sql); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
}

// A row already past_due when 000102 runs gets delinquent_since from the migration, so
// adding the CHECK cannot fail on it. The migration runs as the owner, as golang-migrate
// does in production, with no tenant scope: subscriptions is under FORCE ROW LEVEL
// SECURITY, so a backfill that does not lift it sees no row.
func TestSubscriptionMirror_MigrationGivesARowAlreadyDelinquentItsStart(t *testing.T) {
	super := poolFor(t, dsnOrSkip(t, "LOOP_RUNTIME_RLS_AUDIT_SUPERUSER_URL"))
	owner := poolFor(t, dsnOrSkip(t, "DATABASE_URL"))
	account := seedSubscription(t, super)
	tenantID := strings.TrimPrefix(account, "acct-")
	ctx := context.Background()

	inRolledBackTx(t, owner, func(tx pgx.Tx) {
		clearHeldStatuses(t, tx)
		if _, err := tx.Exec(ctx, migrationBody(t, "down")); err != nil {
			t.Fatalf("000102 down: %v", err)
		}
		scopeTxToTenant(t, tx, tenantID)
		if tag, err := tx.Exec(ctx, `UPDATE subscriptions SET status = 'past_due' WHERE account_id = $1`, account); err != nil || tag.RowsAffected() != 1 {
			t.Fatalf("make the row past_due under 000101: %v (%d rows)", err, tag.RowsAffected())
		}
		scopeTxToTenant(t, tx, "")
		if _, err := tx.Exec(ctx, migrationBody(t, "up")); err != nil {
			t.Fatalf("000102 up over a past_due row: %v", err)
		}
		scopeTxToTenant(t, tx, tenantID)
		var set bool
		if err := tx.QueryRow(ctx, `SELECT delinquent_since IS NOT NULL FROM subscriptions WHERE account_id = $1`, account).Scan(&set); err != nil {
			t.Fatal(err)
		}
		if !set {
			t.Fatal("the past_due row has no delinquent_since after 000102")
		}
	})
}

// Rolling back 000102 with a paused or incomplete_expired row stops with its count instead
// of rewriting a status Stripe set; without one it runs. As the owner, with no tenant scope,
// as the migration runs.
func TestSubscriptionMirror_RollbackStopsOnAStatusTheOldCheckCannotHold(t *testing.T) {
	super := poolFor(t, dsnOrSkip(t, "LOOP_RUNTIME_RLS_AUDIT_SUPERUSER_URL"))
	owner := poolFor(t, dsnOrSkip(t, "DATABASE_URL"))
	account := seedSubscription(t, super)
	ctx := context.Background()

	for _, status := range []standing.Status{standing.Paused, standing.IncompleteExpired} {
		t.Run(string(status), func(t *testing.T) {
			if err := setStatus(t, super, account, status); err != nil {
				t.Fatal(err)
			}
			inRolledBackTx(t, owner, func(tx pgx.Tx) {
				scopeTxToTenant(t, tx, "")
				_, err := tx.Exec(ctx, migrationBody(t, "down"))
				if err == nil || !strings.Contains(err.Error(), "resolve them before rolling back 000102") {
					t.Fatalf("000102 down with a %s row: %v; want it refused with the count", status, err)
				}
			})
		})
	}
	if err := setStatus(t, super, account, standing.Active); err != nil {
		t.Fatal(err)
	}
	inRolledBackTx(t, owner, func(tx pgx.Tx) {
		clearHeldStatuses(t, tx)
		if _, err := tx.Exec(ctx, migrationBody(t, "down")); err != nil {
			t.Fatalf("000102 down without such rows: %v", err)
		}
	})
}

// The CHECK holds the derived column even with the trigger off: a delinquent row without
// delinquent_since, or a paid one with it, is refused.
func TestSubscriptionMirror_TheCheckHoldsWithoutTheTrigger(t *testing.T) {
	super := poolFor(t, dsnOrSkip(t, "LOOP_RUNTIME_RLS_AUDIT_SUPERUSER_URL"))
	account := seedSubscription(t, super)
	ctx := context.Background()

	for _, sql := range []string{
		`UPDATE subscriptions SET status = 'past_due' WHERE account_id = $1`,
		`UPDATE subscriptions SET delinquent_since = now() WHERE account_id = $1`,
	} {
		inRolledBackTx(t, super, func(tx pgx.Tx) {
			if _, err := tx.Exec(ctx, `ALTER TABLE subscriptions DISABLE TRIGGER subscriptions_derive_delinquent_since`); err != nil {
				t.Fatal(err)
			}
			if _, err := tx.Exec(ctx, sql, account); err == nil {
				t.Fatalf("with the trigger off, %s was stored", sql)
			}
		})
	}
}

// The migrations lift FORCE ROW LEVEL SECURITY only inside their own transaction: after
// them, and after a rollback of 000102, the table is forced again.
func TestSubscriptionMirror_RowLevelSecurityStaysForced(t *testing.T) {
	super := poolFor(t, dsnOrSkip(t, "LOOP_RUNTIME_RLS_AUDIT_SUPERUSER_URL"))
	owner := poolFor(t, dsnOrSkip(t, "DATABASE_URL"))
	ctx := context.Background()
	forced := func(q interface {
		QueryRow(context.Context, string, ...any) pgx.Row
	}) bool {
		t.Helper()
		var f bool
		if err := q.QueryRow(ctx, `SELECT relforcerowsecurity FROM pg_class WHERE oid = 'public.subscriptions'::regclass`).Scan(&f); err != nil {
			t.Fatal(err)
		}
		return f
	}

	if !forced(super) {
		t.Fatal("subscriptions is not under FORCE ROW LEVEL SECURITY after the migrations")
	}
	inRolledBackTx(t, owner, func(tx pgx.Tx) {
		clearHeldStatuses(t, tx)
		if _, err := tx.Exec(ctx, migrationBody(t, "down")); err != nil {
			t.Fatalf("000102 down: %v", err)
		}
		if !forced(tx) {
			t.Fatal("subscriptions is not under FORCE ROW LEVEL SECURITY after rolling back 000102")
		}
	})
}
