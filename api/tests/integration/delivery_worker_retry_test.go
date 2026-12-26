// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package integration

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/getloopscale/loop-runtime/api/internal/db/store"
)

// How a worker's delivery transaction runs and is repeated (#1615): alone, under READ
// COMMITTED whatever the session's default, committed once, and repeated whole a bounded
// number of times on 40001, 40P01 and the 23514 of
// delivery_environments_pending_behind_inflight only. The refusals come from a function the
// test creates, which raises a code on its first calls and counts every call in a sequence.

type workerRetryFixture struct {
	deliveryOutboxFixture
	name string // the test's function, sequence and table
}

func newWorkerRetryFixture(t *testing.T) workerRetryFixture {
	t.Helper()
	f := workerRetryFixture{deliveryOutboxFixture: newDeliveryOutboxFixture(t),
		name: "dwr_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:12]}
	ctx := context.Background()
	for _, q := range []string{
		`CREATE SEQUENCE ` + f.name + `_calls`,
		`CREATE TABLE ` + f.name + ` (attempt BIGINT, isolation TEXT)`,
		`GRANT INSERT, SELECT ON ` + f.name + ` TO loop_runtime_worker`,
	} {
		if _, err := f.admin.Exec(ctx, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	t.Cleanup(func() {
		for _, q := range []string{`DROP FUNCTION IF EXISTS ` + f.name + `()`, `DROP TABLE IF EXISTS ` + f.name,
			`DROP SEQUENCE IF EXISTS ` + f.name + `_calls`} {
			if _, err := f.admin.Exec(context.Background(), q); err != nil {
				t.Errorf("%s: %v", q, err)
			}
		}
	})
	return f
}

// refuse makes the test's function record each call in its table, then raise code (with
// constraint, when not empty) on its first times calls.
func (f workerRetryFixture) refuse(t *testing.T, code, constraint string, times int) {
	t.Helper()
	raise := fmt.Sprintf(`RAISE EXCEPTION 'refused by the test' USING ERRCODE = '%s'`, code)
	if constraint != "" {
		raise += fmt.Sprintf(`, CONSTRAINT = '%s'`, constraint)
	}
	// SECURITY DEFINER: the worker has no right on the test's sequence.
	q := fmt.Sprintf(`CREATE OR REPLACE FUNCTION %[1]s() RETURNS BIGINT LANGUAGE plpgsql SECURITY DEFINER
		SET search_path = pg_catalog, public AS $$
		DECLARE n BIGINT := nextval('%[1]s_calls');
		BEGIN
			INSERT INTO %[1]s VALUES (n, current_setting('transaction_isolation'));
			IF n <= %[2]d THEN %[3]s; END IF;
			RETURN n;
		END $$`, f.name, times, raise)
	if _, err := f.admin.Exec(context.Background(), q); err != nil {
		t.Fatalf("%s: %v", q, err)
	}
}

// run calls the test's function in one worker transaction and returns the attempt that
// answered.
func (f workerRetryFixture) run(ctx context.Context) (int64, error) {
	return store.InDeliveryWorkerTransaction(ctx, f.worker, func(tx pgx.Tx) (int64, error) {
		var n int64
		err := tx.QueryRow(ctx, `SELECT `+f.name+`()`).Scan(&n)
		return n, err
	})
}

// attempts is how many times the function ran; committed, the attempts whose row committed.
func (f workerRetryFixture) attempts(t *testing.T) (tried int64, committed []int64) {
	t.Helper()
	ctx := context.Background()
	var called bool
	if err := f.admin.QueryRow(ctx, `SELECT last_value, is_called FROM `+f.name+`_calls`).Scan(&tried, &called); err != nil {
		t.Fatal(err)
	}
	if !called {
		tried = 0
	}
	rows, err := f.admin.Query(ctx, `SELECT attempt FROM `+f.name+` ORDER BY attempt`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var a int64
		if err := rows.Scan(&a); err != nil {
			t.Fatal(err)
		}
		committed = append(committed, a)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return tried, committed
}

func TestADeliveryWorkerTransactionIsRepeatedOnTheTransientRefusals(t *testing.T) {
	for _, c := range []struct{ name, code, constraint string }{
		{"serialization failure", "40001", ""},
		{"deadlock", "40P01", ""},
		{"a pending operation behind the one in flight", "23514", "delivery_environments_pending_behind_inflight"},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newWorkerRetryFixture(t)
			f.refuse(t, c.code, c.constraint, 1)
			n, err := f.run(context.Background())
			if err != nil || n != 2 {
				t.Fatalf("run = %d, %v; want the second attempt to answer", n, err)
			}
			// The refused attempt rolled back; only the repetition committed.
			if tried, committed := f.attempts(t); tried != 2 || len(committed) != 1 || committed[0] != 2 {
				t.Fatalf("attempts tried %d, committed %v; want 2 tried and only the second committed", tried, committed)
			}
		})
	}
	t.Run("a refusal every time", func(t *testing.T) {
		f := newWorkerRetryFixture(t)
		f.refuse(t, "40001", "", 1000)
		_, err := f.run(context.Background())
		if pgCode(err) != "40001" {
			t.Fatalf("run = %v, want the serialization failure after the last attempt", err)
		}
		if tried, committed := f.attempts(t); tried != store.DeliveryWorkerAttempts || len(committed) != 0 {
			t.Fatalf("attempts tried %d, committed %v; want %d tried and none committed", tried, committed, store.DeliveryWorkerAttempts)
		}
	})
}

func TestADeliveryWorkerTransactionIsNotRepeatedOnAnyOtherError(t *testing.T) {
	for _, c := range []struct{ name, code, constraint string }{
		{"another check", "23514", "delivery_environments_other_check"},
		{"a check without a constraint", "23514", ""},
		{"a unique violation", "23505", ""},
		{"a lock not available", "55P03", ""},
		{"a raised error", "P0001", ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newWorkerRetryFixture(t)
			f.refuse(t, c.code, c.constraint, 1)
			_, err := f.run(context.Background())
			if pgCode(err) != c.code {
				t.Fatalf("run = %v, want the %s at once", err, c.code)
			}
			if tried, committed := f.attempts(t); tried != 1 || len(committed) != 0 {
				t.Fatalf("attempts tried %d, committed %v; want one, rolled back", tried, committed)
			}
		})
	}
}

// The transaction is READ COMMITTED even when the worker's sessions default to REPEATABLE
// READ, and it commits what the call wrote.
func TestADeliveryWorkerTransactionRunsUnderReadCommitted(t *testing.T) {
	f := newWorkerRetryFixture(t)
	f.refuse(t, "40001", "", 0)
	ctx := context.Background()
	if _, err := f.admin.Exec(ctx, `ALTER ROLE loop_runtime_worker SET default_transaction_isolation = 'repeatable read'`); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if _, err := f.admin.Exec(context.Background(), `ALTER ROLE loop_runtime_worker RESET default_transaction_isolation`); err != nil {
			t.Errorf("reset the worker's isolation: %v", err)
		}
	})
	// The connections opened before the role changed keep the old default.
	f.worker.Reset()
	var def string
	if err := f.worker.QueryRow(ctx, `SHOW default_transaction_isolation`).Scan(&def); err != nil || def != "repeatable read" {
		t.Fatalf("the worker's default isolation = %q, %v; want repeatable read", def, err)
	}
	if n, err := f.run(ctx); err != nil || n != 1 {
		t.Fatalf("run = %d, %v; want the first attempt", n, err)
	}
	var got string
	if err := f.admin.QueryRow(ctx, `SELECT isolation FROM `+f.name).Scan(&got); err != nil || got != "read committed" {
		t.Fatalf("the call ran under %q, %v; want read committed", got, err)
	}
}

// A cancelled context ends the transaction where it is: the call waiting on a lock is not
// committed, and nothing is repeated, even after the lock is let go.
func TestACancelledDeliveryWorkerTransactionCommitsNothing(t *testing.T) {
	f := newWorkerRetryFixture(t)
	f.refuse(t, "40001", "", 0)
	bg := context.Background()
	hold, err := f.admin.Begin(bg)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = hold.Rollback(bg) }()
	var holder int32
	if err := hold.QueryRow(bg, `SELECT pg_backend_pid()`).Scan(&holder); err != nil {
		t.Fatal(err)
	}
	if _, err := hold.Exec(bg, `LOCK TABLE `+f.name+` IN EXCLUSIVE MODE`); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(bg)
	done := make(chan error, 1)
	go func() {
		_, err := f.run(ctx)
		done <- err
	}()
	waiter := f.waitBehindPid(t, f.name+"()", holder)
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("run after the cancellation = %v, want the context's cancellation", err)
	}
	if err := hold.Rollback(bg); err != nil {
		t.Fatal(err)
	}
	// The waiting backend goes on once the lock is let go: wait until it has ended, so
	// whatever it would commit is committed before the check.
	f.waitBackendGone(t, waiter)
	if tried, committed := f.attempts(t); tried != 1 || len(committed) != 0 {
		t.Fatalf("attempts tried %d, committed %v; want one, not committed", tried, committed)
	}
}

// waitBehindPid waits until the one backend running call waits on a lock blocker holds,
// and returns its pid.
func (f workerRetryFixture) waitBehindPid(t *testing.T, call string, blocker int32) int32 {
	t.Helper()
	for {
		var pids []int32
		if err := f.admin.QueryRow(context.Background(), `SELECT COALESCE(array_agg(pid), '{}') FROM pg_stat_activity
			WHERE pid <> pg_backend_pid() AND strpos(query, $1) > 0 AND state = 'active'
			  AND $2::int = ANY (pg_blocking_pids(pid))`, call, blocker).Scan(&pids); err != nil {
			t.Fatalf("the wait of %s behind %d: %v", call, blocker, err)
		}
		switch len(pids) {
		case 0:
		case 1:
			return pids[0]
		default:
			t.Fatalf("%d backends run %s behind %d, want one", len(pids), call, blocker)
		}
	}
}

func (f workerRetryFixture) waitBackendGone(t *testing.T, pid int32) {
	t.Helper()
	for {
		var alive bool
		if err := f.admin.QueryRow(context.Background(), `SELECT EXISTS (SELECT 1 FROM pg_stat_activity WHERE pid = $1)`, pid).Scan(&alive); err != nil {
			t.Fatalf("the end of backend %d: %v", pid, err)
		}
		if !alive {
			return
		}
	}
}

// A call that wrote and then returned an error of its own, with no error from the
// database, leaves the transaction open and able to commit: it is rolled back, so no part
// of the call's writes survives.
func TestADeliveryWorkerCallThatFailsAfterAWriteCommitsNothing(t *testing.T) {
	f := newWorkerRetryFixture(t)
	f.refuse(t, "40001", "", 0)
	refused := errors.New("refused by the caller after the write")
	ctx := context.Background()
	_, err := store.InDeliveryWorkerTransaction(ctx, f.worker, func(tx pgx.Tx) (int64, error) {
		var n int64
		if err := tx.QueryRow(ctx, `SELECT `+f.name+`()`).Scan(&n); err != nil {
			return 0, err
		}
		return n, refused
	})
	if !errors.Is(err, refused) {
		t.Fatalf("run = %v, want the caller's error", err)
	}
	if tried, committed := f.attempts(t); tried != 1 || len(committed) != 0 {
		t.Fatalf("attempts tried %d, committed %v; want one, its write rolled back", tried, committed)
	}
}

// A worker transaction left open by a client that went silent between the call and the
// commit holds the environment's and the cell's rows: the server ends it after the idle
// timeout the transaction sets, so the cell's reports and the next leader do not wait on
// it for longer.
func TestADeliveryWorkerTransactionBoundsItsIdleTime(t *testing.T) {
	f := newWorkerRetryFixture(t)
	ctx := context.Background()
	got, err := store.InDeliveryWorkerTransaction(ctx, f.worker, func(tx pgx.Tx) (string, error) {
		var v string
		err := tx.QueryRow(ctx, `SELECT current_setting('idle_in_transaction_session_timeout')`).Scan(&v)
		return v, err
	})
	if err != nil || got != store.DeliveryWorkerIdleTimeout.String() {
		t.Fatalf("idle timeout in the transaction = %q, %v; want %s", got, err, store.DeliveryWorkerIdleTimeout)
	}
	// The session's own setting is back once the transaction ended.
	var after string
	if err := f.worker.QueryRow(ctx, `SELECT current_setting('idle_in_transaction_session_timeout')`).Scan(&after); err != nil || after == got {
		t.Fatalf("idle timeout after the transaction = %q, %v; want the session's own", after, err)
	}
}
