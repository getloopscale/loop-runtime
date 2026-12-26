// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package integration

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/getloopscale/loop-runtime/api/internal/ports"
)

// The restore fence of the delivery outbox (migration 000104, phase 8 of #1062) against a
// real PostgreSQL. The guards are the ones formal/delivery/RestoreRecovery.tla relies on
// at the database: a restore opens a generation above every one recorded; the restored
// database decides nothing while it recovers (the model's Acts("cur") needs Serving); a
// known gap in the history ends in RecoveryRequired without asking the cell; and no claim
// or command from before the restore reaches a cell after it.
//
// A restore is installation-wide, so it moves every live environment of the test
// database out of Serving. The fixtures of the other delivery tests register their
// environments again for each test, so none of them reads a mode a restore left.

// nextRestoreGeneration is the generation above every one the database recorded.
func (f deliveryOutboxFixture) nextRestoreGeneration(t *testing.T) int64 {
	t.Helper()
	var next int64
	if err := f.admin.QueryRow(context.Background(),
		`SELECT COALESCE(max(restore_generation), 1) + 1 FROM delivery_restores`).Scan(&next); err != nil {
		t.Fatalf("next restore generation: %v", err)
	}
	return next
}

// restoreOwner is a pool connected as the schema's owner, as the restore procedure is: not
// the superuser, so row security binds it as it does in production.
func restoreOwner(t *testing.T) *pgxpool.Pool {
	t.Helper()
	owner := poolFor(t, dsnOrSkip(t, "DATABASE_URL"))
	var owns bool
	if err := owner.QueryRow(context.Background(), `SELECT pg_get_userbyid(relowner) = current_user AND NOT
		(SELECT rolsuper OR rolbypassrls FROM pg_roles WHERE rolname = current_user)
		FROM pg_class WHERE relname = 'delivery_environments'`).Scan(&owns); err != nil {
		t.Fatal(err)
	}
	if !owns {
		t.Fatal("DATABASE_URL is not the schema's owner without superuser or BYPASSRLS")
	}
	return owner
}

// beginOwner opens a transaction as the schema's owner and returns it with its backend PID.
func beginOwner(t *testing.T, owner *pgxpool.Pool, opts pgx.TxOptions) (pgx.Tx, int32) {
	t.Helper()
	tx, err := owner.BeginTx(context.Background(), opts)
	if err != nil {
		t.Fatalf("begin owner: %v", err)
	}
	t.Cleanup(func() { _ = tx.Rollback(context.Background()) })
	var pid int32
	if err := tx.QueryRow(context.Background(), `SELECT pg_backend_pid()`).Scan(&pid); err != nil {
		t.Fatalf("backend pid: %v", err)
	}
	return tx, pid
}

// beginRestore runs the restore procedure's call.
func beginRestore(ctx context.Context, q interface {
	Exec(context.Context, string, ...any) (pgconn.CommandTag, error)
}, generation int64, historyComplete bool) error {
	_, err := q.Exec(ctx, `SELECT delivery_begin_restore($1, $2)`, generation, historyComplete)
	return err
}

// restore begins a restore as the schema's owner and returns its generation.
func (f deliveryOutboxFixture) restore(t *testing.T, historyComplete bool) int64 {
	t.Helper()
	g := f.nextRestoreGeneration(t)
	if err := beginRestore(context.Background(), restoreOwner(t), g, historyComplete); err != nil {
		t.Fatalf("begin restore %d: %v", g, err)
	}
	return g
}

func (f deliveryOutboxFixture) recoveryMode(t *testing.T, env ports.DeliveryEnvironment) string {
	t.Helper()
	var mode string
	if err := f.admin.QueryRow(context.Background(),
		`SELECT recovery_mode FROM delivery_environments WHERE environment_uid = $1`, env.UID).Scan(&mode); err != nil {
		t.Fatalf("recovery mode of %s: %v", env.UID, err)
	}
	return mode
}

func requireLD(t *testing.T, err error, code string) {
	t.Helper()
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != code {
		t.Fatalf("err = %v, want SQLSTATE %s", err, code)
	}
}

// After a restore with the history complete, the environment recovers: it records no
// revision, not even the replay of an operation, and settles no operation. The command
// the restored database had pending is superseded, so the claim an agent took before the
// restore has no authority and nothing is handed out again.
func TestRestoreStopsDecisionsAndCommandsOfTheRestoredDatabase(t *testing.T) {
	f := newDeliveryOutboxFixture(t)
	env := f.environment(t, doutTenant, "restored", "cell-0")
	settled := deliveryRequest(doutTenant, env, uuid.NewString(), "a")
	f.recordSettled(t, doutTenant, settled)
	inflight := deliveryRequest(doutTenant, env, uuid.NewString(), "b")
	f.record(t, doutTenant, inflight)
	held := f.claim(t, "cell-0")
	if len(held) != 1 || held[0].Revision != 2 {
		t.Fatalf("claim before the restore = %+v, want revision 2", held)
	}

	f.restore(t, true)

	if got := f.recoveryMode(t, env); got != "recovering" {
		t.Fatalf("recovery mode = %q, want recovering", got)
	}
	if _, err := f.tryRecord(t, doutTenant, deliveryRequest(doutTenant, env, uuid.NewString(), "c")); !errors.Is(err, ports.ErrDeliveryEnvironmentRecovering) {
		t.Fatalf("new revision while recovering = %v, want ErrDeliveryEnvironmentRecovering", err)
	}
	if _, err := f.tryRecord(t, doutTenant, settled); !errors.Is(err, ports.ErrDeliveryEnvironmentRecovering) {
		t.Fatalf("replay while recovering = %v, want ErrDeliveryEnvironmentRecovering", err)
	}
	if err := f.trySettle(t, doutTenant, env, inflight.OperationID); !errors.Is(err, ports.ErrDeliveryEnvironmentRecovering) {
		t.Fatalf("settlement while recovering = %v, want ErrDeliveryEnvironmentRecovering", err)
	}
	if err := f.dispatch.Defer(context.Background(), claimOf(held[0]), 0, "x"); !errors.Is(err, ports.ErrDeliveryClaimNotCurrent) {
		t.Fatalf("defer of a claim taken before the restore = %v, want ErrDeliveryClaimNotCurrent", err)
	}
	if got := f.claim(t, "cell-0"); len(got) != 0 {
		t.Fatalf("claimed %+v after the restore", got)
	}
	for _, c := range f.commands(t, doutTenant, env) {
		if c.State == ports.DeliveryCommandPending {
			t.Fatalf("command %+v still pending after the restore", c)
		}
	}
}

// A restore that knows its replay stopped short of the last confirmed commit puts the
// environment in RecoveryRequired at once: the gap needs no answer from the cell, which
// may never come back.
func TestRestoreWithAGapRequiresRecovery(t *testing.T) {
	f := newDeliveryOutboxFixture(t)
	env := f.environment(t, doutTenant, "gap", "cell-0")
	f.recordSettled(t, doutTenant, deliveryRequest(doutTenant, env, uuid.NewString(), "a"))
	inflight := deliveryRequest(doutTenant, env, uuid.NewString(), "b")
	f.record(t, doutTenant, inflight)

	f.restore(t, false)

	if got := f.recoveryMode(t, env); got != "recovery_required" {
		t.Fatalf("recovery mode = %q, want recovery_required", got)
	}
	if _, err := f.tryRecord(t, doutTenant, deliveryRequest(doutTenant, env, uuid.NewString(), "c")); !errors.Is(err, ports.ErrDeliveryEnvironmentRecovering) {
		t.Fatalf("new revision in RecoveryRequired = %v, want ErrDeliveryEnvironmentRecovering", err)
	}
	if err := f.trySettle(t, doutTenant, env, inflight.OperationID); !errors.Is(err, ports.ErrDeliveryEnvironmentRecovering) {
		t.Fatalf("settlement in RecoveryRequired = %v, want ErrDeliveryEnvironmentRecovering", err)
	}
}

// A restore generation is above every one recorded: the same generation again, or a
// lower one, is refused and changes nothing.
func TestRestoreGenerationOnlyGrows(t *testing.T) {
	f := newDeliveryOutboxFixture(t)
	g := f.restore(t, true)
	env := f.environment(t, doutTenant, "after-restore", "cell-0")
	for _, again := range []int64{g, g - 1} {
		requireLD(t, beginRestore(context.Background(), restoreOwner(t), again, true), "LD021")
	}
	if got := f.recoveryMode(t, env); got != "serving" {
		t.Fatalf("a refused restore moved the environment to %q", got)
	}
}

// An environment registered after the restore has a new UUID and no history the restore
// could have lost: it serves.
func TestEnvironmentRegisteredAfterRestoreServes(t *testing.T) {
	f := newDeliveryOutboxFixture(t)
	f.restore(t, true)
	env := f.environment(t, doutTenant, "registered-after", "cell-0")
	if got := f.recoveryMode(t, env); got != "serving" {
		t.Fatalf("recovery mode = %q, want serving", got)
	}
	f.recordSettled(t, doutTenant, deliveryRequest(doutTenant, env, uuid.NewString(), "a"))
	if got := f.claim(t, "cell-0"); len(got) != 1 || got[0].Revision != 1 {
		t.Fatalf("claim = %+v, want revision 1", got)
	}
}

// The restore and a revision in both orders. A revision that holds the environment's row
// when the restore starts commits first, and the restore then supersedes its command. A
// revision that starts while the restore holds the row waits and is refused.
func TestRestoreAndRevisionInBothOrders(t *testing.T) {
	t.Run("revision first", func(t *testing.T) {
		f := newDeliveryOutboxFixture(t)
		env := f.environment(t, doutTenant, "rev-then-restore", "cell-0")
		recTx, recPID := f.begin(t, doutTenant)
		if _, err := f.outbox.RecordRevision(asTenant(doutTenant), recTx, deliveryRequest(doutTenant, env, uuid.NewString(), "a")); err != nil {
			t.Fatal(err)
		}
		restoreTx, restorePID := beginOwner(t, restoreOwner(t), pgx.TxOptions{})
		g := f.nextRestoreGeneration(t)
		done := make(chan struct{})
		var restoreErr error
		go func() {
			defer close(done)
			restoreErr = beginRestore(context.Background(), restoreTx, g, true)
		}()
		waitRestoreWaiting(t, f.admin, restorePID, recPID, done)
		if err := recTx.Tx.Commit(asTenant(doutTenant)); err != nil {
			t.Fatal(err)
		}
		<-done
		if restoreErr != nil {
			t.Fatal(restoreErr)
		}
		if err := restoreTx.Commit(context.Background()); err != nil {
			t.Fatal(err)
		}
		cmds := f.commands(t, doutTenant, env)
		if len(cmds) != 1 || cmds[0].State != ports.DeliveryCommandSuperseded {
			t.Fatalf("commands = %+v, want the revision's command superseded by the restore", cmds)
		}
		if got := f.claim(t, "cell-0"); len(got) != 0 {
			t.Fatalf("claimed %+v after the restore", got)
		}
	})
	t.Run("restore first", func(t *testing.T) {
		f := newDeliveryOutboxFixture(t)
		env := f.environment(t, doutTenant, "restore-then-rev", "cell-0")
		restoreTx, restorePID := beginOwner(t, restoreOwner(t), pgx.TxOptions{})
		if err := beginRestore(context.Background(), restoreTx, f.nextRestoreGeneration(t), true); err != nil {
			t.Fatal(err)
		}
		recTx, recPID := f.begin(t, doutTenant)
		done := make(chan struct{})
		var recErr error
		go func() {
			defer close(done)
			_, recErr = f.outbox.RecordRevision(asTenant(doutTenant), recTx, deliveryRequest(doutTenant, env, uuid.NewString(), "a"))
		}()
		waitBlockedBehind(t, f.admin, recPID, restorePID, done)
		if err := restoreTx.Commit(context.Background()); err != nil {
			t.Fatal(err)
		}
		<-done
		if !errors.Is(recErr, ports.ErrDeliveryEnvironmentRecovering) {
			t.Fatalf("revision behind the restore = %v, want ErrDeliveryEnvironmentRecovering", recErr)
		}
		if cmds := f.commands(t, doutTenant, env); len(cmds) != 0 {
			t.Fatalf("commands = %+v, want none", cmds)
		}
	})
}

// The restore and a settlement in both orders, as for a revision.
func TestRestoreAndSettlementInBothOrders(t *testing.T) {
	t.Run("settlement first", func(t *testing.T) {
		f := newDeliveryOutboxFixture(t)
		env := f.environment(t, doutTenant, "settle-then-restore", "cell-0")
		in := deliveryRequest(doutTenant, env, uuid.NewString(), "a")
		f.record(t, doutTenant, in)
		setTx, setPID := f.begin(t, doutTenant)
		if err := f.outbox.SettleOperation(asTenant(doutTenant), setTx, doutTenant, env.UID, in.OperationID); err != nil {
			t.Fatal(err)
		}
		restoreTx, restorePID := beginOwner(t, restoreOwner(t), pgx.TxOptions{})
		g := f.nextRestoreGeneration(t)
		done := make(chan struct{})
		var restoreErr error
		go func() {
			defer close(done)
			restoreErr = beginRestore(context.Background(), restoreTx, g, true)
		}()
		waitRestoreWaiting(t, f.admin, restorePID, setPID, done)
		if err := setTx.Tx.Commit(asTenant(doutTenant)); err != nil {
			t.Fatal(err)
		}
		<-done
		if restoreErr != nil {
			t.Fatal(restoreErr)
		}
		if err := restoreTx.Commit(context.Background()); err != nil {
			t.Fatal(err)
		}
		if got := f.recoveryMode(t, env); got != "recovering" {
			t.Fatalf("recovery mode = %q, want recovering", got)
		}
	})
	t.Run("restore first", func(t *testing.T) {
		f := newDeliveryOutboxFixture(t)
		env := f.environment(t, doutTenant, "restore-then-settle", "cell-0")
		in := deliveryRequest(doutTenant, env, uuid.NewString(), "a")
		f.record(t, doutTenant, in)
		restoreTx, restorePID := beginOwner(t, restoreOwner(t), pgx.TxOptions{})
		if err := beginRestore(context.Background(), restoreTx, f.nextRestoreGeneration(t), true); err != nil {
			t.Fatal(err)
		}
		setTx, setPID := f.begin(t, doutTenant)
		done := make(chan struct{})
		var setErr error
		go func() {
			defer close(done)
			setErr = f.outbox.SettleOperation(asTenant(doutTenant), setTx, doutTenant, env.UID, in.OperationID)
		}()
		waitBlockedBehind(t, f.admin, setPID, restorePID, done)
		if err := restoreTx.Commit(context.Background()); err != nil {
			t.Fatal(err)
		}
		<-done
		if !errors.Is(setErr, ports.ErrDeliveryEnvironmentRecovering) {
			t.Fatalf("settlement behind the restore = %v, want ErrDeliveryEnvironmentRecovering", setErr)
		}
	})
}

// Only the restore procedure, as the schema's owner, begins a restore or reads the
// restores: neither serving role can.
func TestRestoreIsTheOwnersAlone(t *testing.T) {
	f := newDeliveryOutboxFixture(t)
	g := f.nextRestoreGeneration(t)
	for role, run := range map[string]func(string, ...any) error{
		"loop_runtime_api": func(q string, args ...any) error {
			_, err := f.request.Exec(asTenant(doutTenant), q, args...)
			return err
		},
		"loop_runtime_worker": func(q string, args ...any) error {
			_, err := f.worker.Exec(context.Background(), q, args...)
			return err
		},
	} {
		for _, q := range []string{
			`SELECT delivery_begin_restore($1, true)`,
			`SELECT count(*) FROM delivery_restores WHERE restore_generation < $1`,
			`INSERT INTO delivery_restores (restore_generation, history_complete) VALUES ($1, true)`,
		} {
			if err := run(q, g); err == nil || !strings.Contains(err.Error(), "permission denied") {
				t.Errorf("%s ran %q: %v, want permission denied", role, q, err)
			}
		}
		if err := run(`UPDATE delivery_environments SET recovery_mode = 'serving' WHERE tenant_id = $1`, doutTenant); err == nil || !strings.Contains(err.Error(), "permission denied") {
			t.Errorf("%s set the recovery mode directly: %v, want permission denied", role, err)
		}
	}
	for _, role := range []string{"public", "loop_runtime_api", "loop_runtime_worker"} {
		var can bool
		if err := f.admin.QueryRow(context.Background(),
			`SELECT has_function_privilege($1, 'delivery_begin_restore(bigint, boolean)', 'EXECUTE')`, role).Scan(&can); err != nil {
			t.Fatal(err)
		}
		if can {
			t.Errorf("%s may execute delivery_begin_restore", role)
		}
	}
	if next := f.nextRestoreGeneration(t); next != g {
		t.Fatalf("a refused call recorded a restore: next generation %d, want %d", next, g)
	}
}

// Migration 000104 goes down and up again, and the down leaves every delivery function as
// the migrations below it install it: the same signatures and bodies, compared as text
// with comments and spacing set aside. The database is emptied first, inside a transaction
// the test rolls back, since the down of 000099 refuses one with bindings.
func TestRestoreFenceRollbackRestoresTheDeliveryFunctions(t *testing.T) {
	f := newDeliveryOutboxFixture(t)
	ctx := context.Background()
	tx, _ := f.beginAdmin(t)
	exec := func(what, sql string) {
		t.Helper()
		if _, err := tx.Exec(ctx, sql); err != nil {
			t.Fatalf("%s: %v", what, err)
		}
	}
	for _, q := range []string{`DELETE FROM delivery_retired_uids`,
		`DELETE FROM delivery_cell_states`, `DELETE FROM delivery_commands`,
		`DELETE FROM delivery_restores`, `UPDATE delivery_environments SET recovery_mode = 'serving'`} {
		exec(q, q)
	}
	for _, down := range migrationsDownAbove(t, 104) {
		exec("roll back "+down, migrationStatements(t, down))
	}
	exec("roll back 000104", migrationStatements(t, "000104_delivery_restore_fence.down.sql"))
	restored := deliveryFunctions(t, tx)
	// Down to 000097 and up again through every migration below 000104: the functions
	// those migrations leave are what the down of 000104 must leave.
	var below []string
	for _, down := range migrationsDownAbove(t, 97) {
		if down < "000104" {
			below = append(below, down)
			exec("roll back "+down, migrationStatements(t, down))
		}
	}
	for i := len(below) - 1; i >= 0; i-- {
		up := strings.TrimSuffix(below[i], ".down.sql") + ".up.sql"
		exec(up, migrationStatements(t, up))
	}
	want := deliveryFunctions(t, tx)
	for name, body := range want {
		if got, ok := restored[name]; !ok {
			t.Errorf("the rollback of 000104 left no %s", name)
		} else if got != body {
			t.Errorf("the rollback of 000104 restored %s unlike the migrations below it:\n got %s\nwant %s", name, got, body)
		}
	}
	for name := range restored {
		if _, ok := want[name]; !ok {
			t.Errorf("the rollback of 000104 left %s, which the migrations below it do not have", name)
		}
	}
	exec("000104 again after its rollback", migrationStatements(t, "000104_delivery_restore_fence.up.sql"))
}

// The restore procedure connects as the schema's owner, which row security binds (FORCE):
// the restore still reaches the environments and commands of every tenant.
func TestRestoreReachesEveryTenantAsTheOwner(t *testing.T) {
	f := newDeliveryOutboxFixture(t)
	envs := []ports.DeliveryEnvironment{
		f.environment(t, doutTenant, "owner-a", "cell-0"),
		f.environment(t, doutOther, "owner-b", "cell-1"),
	}
	f.record(t, doutTenant, deliveryRequest(doutTenant, envs[0], uuid.NewString(), "a"))
	f.record(t, doutOther, deliveryRequest(doutOther, envs[1], uuid.NewString(), "b"))

	f.restore(t, true)

	for i, env := range envs {
		tenant := []string{doutTenant, doutOther}[i]
		if got := f.recoveryMode(t, env); got != "recovering" {
			t.Errorf("tenant %s: recovery mode = %q, want recovering", tenant, got)
		}
		for _, c := range f.commands(t, tenant, env) {
			if c.State != ports.DeliveryCommandSuperseded {
				t.Errorf("tenant %s: command %+v, want superseded by the restore", tenant, c)
			}
		}
	}
}

// Each restore records its generation and whether its replay was complete.
func TestRestoreRecordsWhetherItsHistoryWasComplete(t *testing.T) {
	f := newDeliveryOutboxFixture(t)
	for _, complete := range []bool{true, false} {
		g := f.restore(t, complete)
		var got bool
		if err := f.admin.QueryRow(context.Background(),
			`SELECT history_complete FROM delivery_restores WHERE restore_generation = $1`, g).Scan(&got); err != nil {
			t.Fatal(err)
		}
		if got != complete {
			t.Errorf("restore %d recorded history_complete = %v, want %v", g, got, complete)
		}
	}
}

// Out of Serving a status is still taken, as the evidence the recovery compares, and it
// issues nothing: no command is recorded for the environment and none is claimed.
func TestRestoreTakesAStatusAndIssuesNothing(t *testing.T) {
	f, env := acknowledgedEnvironment(t, "restore-status")
	before := len(f.commands(t, doutTenant, env))
	f.restore(t, false)
	f.report(t, f.status(t, env, "uid-1", f.version(t, env), 1, false))
	if got := f.commands(t, doutTenant, env); len(got) != before {
		t.Fatalf("commands after a status out of Serving = %+v, want the %d it had", got, before)
	}
	if got := f.claim(t, "cell-0"); len(got) != 0 {
		t.Fatalf("claimed %+v out of Serving", got)
	}
}

// The restore and the registration of a new environment in both orders. Registered first,
// the environment leaves Serving with the others; registered while the restore runs, it
// waits and then serves, a new UUID with no history the restore could have lost.
func TestRestoreAndRegistrationInBothOrders(t *testing.T) {
	t.Run("registration first", func(t *testing.T) {
		f := newDeliveryOutboxFixture(t)
		regTx, regPID := f.begin(t, doutTenant)
		var uid string
		if err := regTx.Tx.QueryRow(asTenant(doutTenant),
			`SELECT environment_uid::text FROM delivery_register_environment($1, 'proj-reg-first', 'reg-first', 'cell-0')`, doutTenant).Scan(&uid); err != nil {
			t.Fatal(err)
		}
		restoreTx, restorePID := beginOwner(t, restoreOwner(t), pgx.TxOptions{})
		g := f.nextRestoreGeneration(t)
		done := make(chan struct{})
		var restoreErr error
		go func() {
			defer close(done)
			restoreErr = beginRestore(context.Background(), restoreTx, g, true)
		}()
		waitRestoreWaiting(t, f.admin, restorePID, regPID, done)
		if err := regTx.Tx.Commit(asTenant(doutTenant)); err != nil {
			t.Fatal(err)
		}
		<-done
		if restoreErr != nil {
			t.Fatal(restoreErr)
		}
		if err := restoreTx.Commit(context.Background()); err != nil {
			t.Fatal(err)
		}
		if got := f.recoveryMode(t, ports.DeliveryEnvironment{UID: uid}); got != "recovering" {
			t.Fatalf("recovery mode = %q, want recovering", got)
		}
	})
	t.Run("restore first", func(t *testing.T) {
		f := newDeliveryOutboxFixture(t)
		restoreTx, restorePID := beginOwner(t, restoreOwner(t), pgx.TxOptions{})
		if err := beginRestore(context.Background(), restoreTx, f.nextRestoreGeneration(t), true); err != nil {
			t.Fatal(err)
		}
		regTx, regPID := f.begin(t, doutTenant)
		done := make(chan struct{})
		var uid string
		var regErr error
		go func() {
			defer close(done)
			regErr = regTx.Tx.QueryRow(asTenant(doutTenant),
				`SELECT environment_uid::text FROM delivery_register_environment($1, 'proj-restore-first', 'restore-first-reg', 'cell-0')`, doutTenant).Scan(&uid)
		}()
		waitBlockedBehind(t, f.admin, regPID, restorePID, done)
		if err := restoreTx.Commit(context.Background()); err != nil {
			t.Fatal(err)
		}
		<-done
		if regErr != nil {
			t.Fatal(regErr)
		}
		if err := regTx.Tx.Commit(asTenant(doutTenant)); err != nil {
			t.Fatal(err)
		}
		env := ports.DeliveryEnvironment{UID: uid}
		if got := f.recoveryMode(t, env); got != "serving" {
			t.Fatalf("recovery mode = %q, want serving", got)
		}
		f.recordSettled(t, doutTenant, deliveryRequest(doutTenant, env, uuid.NewString(), "a"))
		if cmds := f.commands(t, doutTenant, env); len(cmds) != 1 || cmds[0].State != ports.DeliveryCommandPending {
			t.Fatalf("commands = %+v, want one pending", cmds)
		}
	})
}

// One transaction of the request role may write several environments. The restore waits
// for it as a whole, before it locks any environment, so the transaction's next write does
// not close a cycle with the restore: both commit, the restore last.
func TestRestoreWaitsForATransactionThatWroteSeveralEnvironments(t *testing.T) {
	f := newDeliveryOutboxFixture(t)
	first := f.environment(t, doutTenant, "several-a", "cell-0")
	second := f.environment(t, doutTenant, "several-b", "cell-0")
	recTx, recPID := f.begin(t, doutTenant)
	if _, err := f.outbox.RecordRevision(asTenant(doutTenant), recTx, deliveryRequest(doutTenant, second, uuid.NewString(), "b")); err != nil {
		t.Fatal(err)
	}
	restoreTx, restorePID := beginOwner(t, restoreOwner(t), pgx.TxOptions{})
	g := f.nextRestoreGeneration(t)
	done := make(chan struct{})
	var restoreErr error
	go func() {
		defer close(done)
		restoreErr = beginRestore(context.Background(), restoreTx, g, true)
	}()
	waitRestoreWaiting(t, f.admin, restorePID, recPID, done)
	if _, err := f.outbox.RecordRevision(asTenant(doutTenant), recTx, deliveryRequest(doutTenant, first, uuid.NewString(), "a")); err != nil {
		t.Fatalf("second environment in the same transaction: %v", err)
	}
	if err := recTx.Tx.Commit(asTenant(doutTenant)); err != nil {
		t.Fatal(err)
	}
	<-done
	if restoreErr != nil {
		t.Fatal(restoreErr)
	}
	if err := restoreTx.Commit(context.Background()); err != nil {
		t.Fatal(err)
	}
	for _, env := range []ports.DeliveryEnvironment{first, second} {
		if got := f.recoveryMode(t, env); got != "recovering" {
			t.Errorf("recovery mode = %q, want recovering", got)
		}
		if cmds := f.commands(t, doutTenant, env); len(cmds) != 1 || cmds[0].State != ports.DeliveryCommandSuperseded {
			t.Errorf("commands = %+v, want one superseded", cmds)
		}
	}
}

// Two restores at once: the second waits for the first and is then judged against the
// generation the first recorded.
func TestRestoresRunOneAtATime(t *testing.T) {
	f := newDeliveryOutboxFixture(t)
	owner := restoreOwner(t)
	g := f.nextRestoreGeneration(t)
	firstTx, firstPID := beginOwner(t, owner, pgx.TxOptions{})
	if err := beginRestore(context.Background(), firstTx, g+1, true); err != nil {
		t.Fatal(err)
	}
	secondTx, secondPID := beginOwner(t, owner, pgx.TxOptions{})
	done := make(chan struct{})
	var secondErr error
	go func() {
		defer close(done)
		secondErr = beginRestore(context.Background(), secondTx, g, true)
	}()
	waitRestoreWaiting(t, f.admin, secondPID, firstPID, done)
	if err := firstTx.Commit(context.Background()); err != nil {
		t.Fatal(err)
	}
	<-done
	requireLD(t, secondErr, "LD021")
}

// The generation check reads the newest generation with a fresh snapshot: a restore in a
// transaction that took its snapshot earlier is refused before it reads anything.
func TestRestoreRunsUnderReadCommittedOnly(t *testing.T) {
	f := newDeliveryOutboxFixture(t)
	for _, iso := range []pgx.TxIsoLevel{pgx.RepeatableRead, pgx.Serializable} {
		tx, _ := beginOwner(t, restoreOwner(t), pgx.TxOptions{IsoLevel: iso})
		requireLD(t, beginRestore(context.Background(), tx, f.nextRestoreGeneration(t), true), "LD022")
		_ = tx.Rollback(context.Background())
	}
}

// The settlement judges the mode and the operation on the environment's row it locked
// first. An operation that was not in flight when the settlement read the row is refused,
// even when a revision records it and a restore follows before the settlement could write.
func TestSettlementJudgesTheRowItWrites(t *testing.T) {
	f := newDeliveryOutboxFixture(t)
	env := f.environment(t, doutTenant, "settle-row", "cell-0")
	owner := restoreOwner(t)
	holdTx, holdPID := beginOwner(t, owner, pgx.TxOptions{})
	if _, err := holdTx.Exec(context.Background(), `LOCK TABLE delivery_environments IN SHARE MODE`); err != nil {
		t.Fatal(err)
	}
	op := deliveryRequest(doutTenant, env, uuid.NewString(), "a")
	setTx, _ := f.begin(t, doutTenant)
	done := make(chan struct{})
	var setErr error
	go func() {
		defer close(done)
		setErr = f.outbox.SettleOperation(asTenant(doutTenant), setTx, doutTenant, env.UID, op.OperationID)
	}()
	waitDoneOrBlockedBehind(t, f.admin, holdPID, done)
	// The revision as the request role's function writes it, scoped to the tenant.
	if _, err := holdTx.Exec(context.Background(), `SELECT set_config('app.tenant_id', $1, true)`, doutTenant); err != nil {
		t.Fatal(err)
	}
	if _, err := holdTx.Exec(context.Background(), `SELECT * FROM delivery_record_revision($1, $2, $3, $4, $5, $6)`,
		doutTenant, env.UID, op.OperationID, string(op.OperationKind), op.RequestDigest, op.Snapshot); err != nil {
		t.Fatal(err)
	}
	if err := beginRestore(context.Background(), holdTx, f.nextRestoreGeneration(t), false); err != nil {
		t.Fatal(err)
	}
	if err := holdTx.Commit(context.Background()); err != nil {
		t.Fatal(err)
	}
	<-done
	if setErr == nil {
		_ = setTx.Tx.Commit(asTenant(doutTenant))
	}
	if !errors.Is(setErr, ports.ErrDeliveryOperationNotInFlight) {
		t.Fatalf("settlement of an operation not in flight when it read the row = %v, want ErrDeliveryOperationNotInFlight", setErr)
	}
	var inflight *string
	if err := f.admin.QueryRow(context.Background(),
		`SELECT inflight_operation_id::text FROM delivery_environments WHERE environment_uid = $1`, env.UID).Scan(&inflight); err != nil {
		t.Fatal(err)
	}
	if inflight == nil || *inflight != op.OperationID {
		t.Fatalf("operation in flight = %v, want %s still in flight", inflight, op.OperationID)
	}
}

// The rollback of 000104 is refused while the database holds a restore: 000098 would let
// the environment decide again without recovery.
func TestRestoreFenceRollbackIsRefusedWhileARestoreIsRecorded(t *testing.T) {
	f := newDeliveryOutboxFixture(t)
	f.noRestoreRecorded(t)
	env := f.environment(t, doutTenant, "rollback-refused", "cell-0")
	f.restore(t, false)
	tx, _ := beginOwner(t, restoreOwner(t), pgx.TxOptions{})
	requireLD(t, func() error {
		_, err := tx.Exec(context.Background(), migrationStatements(t, "000104_delivery_restore_fence.down.sql"))
		return err
	}(), "55000")
	_ = tx.Rollback(context.Background())
	if got := f.recoveryMode(t, env); got != "recovery_required" {
		t.Fatalf("recovery mode after the refused rollback = %q, want recovery_required", got)
	}
}

// The restore's policies open every tenant to the owner's own session while the restore
// runs, never to a serving role: the request role that sets the restore's variable still
// sees and writes only the tenant it is scoped to.
func TestRestoreVariableGivesAServingRoleNothing(t *testing.T) {
	f := newDeliveryOutboxFixture(t)
	other := f.environment(t, doutOther, "variable-other", "cell-0")
	tx, _ := f.begin(t, doutTenant)
	if _, err := tx.Tx.Exec(asTenant(doutTenant), `SELECT set_config('loop_runtime.delivery_restore', 'on', true)`); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := tx.Tx.QueryRow(asTenant(doutTenant), `SELECT count(*) FROM delivery_environments WHERE environment_uid = $1`, other.UID).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Fatalf("the request role with the restore's variable sees %d rows of another tenant", n)
	}
	_, err := f.outbox.RecordRevision(asTenant(doutTenant), tx, deliveryRequest(doutOther, other, uuid.NewString(), "a"))
	if !errors.Is(err, ports.ErrDeliveryEnvironmentNotFound) {
		t.Fatalf("revision of another tenant with the restore's variable = %v, want ErrDeliveryEnvironmentNotFound", err)
	}
}

// waitRestoreWaiting returns once the restore in backend restore waits for holder: blocked
// behind it, or sleeping between attempts to take its table locks while holder keeps them
// out of reach.
func waitRestoreWaiting(t *testing.T, pool *pgxpool.Pool, restore, holder int32, done <-chan struct{}) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	for {
		select {
		case <-done:
			t.Fatalf("restore %d finished without waiting for backend %d", restore, holder)
		default:
		}
		var waiting bool
		if err := pool.QueryRow(ctx, `SELECT $2::int = ANY(pg_blocking_pids($1::int)) OR EXISTS
			(SELECT 1 FROM pg_stat_activity WHERE pid = $1::int AND wait_event = 'PgSleep')`, restore, holder).Scan(&waiting); err != nil {
			t.Fatalf("restore %d waiting: %v", restore, err)
		}
		if waiting {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// runRestore begins a restore as the owner on another goroutine and returns its backend
// PID, the channel done closes on, and its error once done is closed. It commits when the
// call succeeds.
func (f deliveryOutboxFixture) runRestore(t *testing.T, historyComplete bool) (int32, <-chan struct{}, *error) {
	t.Helper()
	tx, pid := beginOwner(t, restoreOwner(t), pgx.TxOptions{})
	g := f.nextRestoreGeneration(t)
	done := make(chan struct{})
	var err error
	go func() {
		defer close(done)
		if err = beginRestore(context.Background(), tx, g, historyComplete); err == nil {
			err = tx.Commit(context.Background())
		}
	}()
	return pid, done, &err
}

// A replayed revision locks the environment's row and writes nothing. A restore that
// starts then must not hold anything the same transaction's next write needs: the
// settlement after the replay completes, and the restore follows it.
func TestRestoreBehindAReplayThatHoldsTheRow(t *testing.T) {
	f := newDeliveryOutboxFixture(t)
	env := f.environment(t, doutTenant, "replay-row", "cell-0")
	op := deliveryRequest(doutTenant, env, uuid.NewString(), "a")
	f.record(t, doutTenant, op)
	tx, pid := f.begin(t, doutTenant)
	got, err := f.outbox.RecordRevision(asTenant(doutTenant), tx, op)
	if err != nil || !got.Replayed {
		t.Fatalf("replay = %+v, %v; want a replay", got, err)
	}
	restorePID, done, restoreErr := f.runRestore(t, true)
	waitRestoreWaiting(t, f.admin, restorePID, pid, done)
	if err := f.outbox.SettleOperation(asTenant(doutTenant), tx, doutTenant, env.UID, op.OperationID); err != nil {
		t.Fatalf("settlement after the replay, with a restore waiting: %v", err)
	}
	if err := tx.Tx.Commit(asTenant(doutTenant)); err != nil {
		t.Fatal(err)
	}
	<-done
	if *restoreErr != nil {
		t.Fatalf("restore behind the replay: %v", *restoreErr)
	}
	if got := f.recoveryMode(t, env); got != "recovering" {
		t.Fatalf("recovery mode = %q, want recovering", got)
	}
}

// An acknowledgement locks its command and then waits for the cell's state. A restore that
// starts then must not hold anything the acknowledgement's later write needs: the
// acknowledgement completes once the cell's state is free, and the restore follows it.
func TestRestoreBehindAnAcknowledgementThatHoldsTheCommand(t *testing.T) {
	f, env := acknowledgedEnvironment(t, "restore-ack")
	c := f.deliver(t, env, uuid.NewString(), "b")
	holdTx, holdPID := beginOwner(t, f.admin, pgx.TxOptions{})
	if _, err := holdTx.Exec(context.Background(), `SELECT 1 FROM delivery_cell_states
		WHERE environment_uid = $1 AND cell_id = $2 FOR UPDATE`, env.UID, env.CellID); err != nil {
		t.Fatal(err)
	}
	ackDone := make(chan struct{})
	var ackErr error
	go func() {
		defer close(ackDone)
		ackErr = f.dispatch.Acknowledge(context.Background(), ackOf(c, "uid-1", 2))
	}()
	var ackPID int32
	deadline := time.Now().Add(20 * time.Second)
	for ackPID == 0 {
		if time.Now().After(deadline) {
			t.Fatal("the acknowledgement never waited for the cell's state")
		}
		_ = f.admin.QueryRow(context.Background(), `SELECT pid FROM pg_stat_activity WHERE $1::int = ANY(pg_blocking_pids(pid)) LIMIT 1`, holdPID).Scan(&ackPID)
		time.Sleep(10 * time.Millisecond)
	}
	restorePID, done, restoreErr := f.runRestore(t, true)
	waitRestoreWaiting(t, f.admin, restorePID, ackPID, done)
	if err := holdTx.Commit(context.Background()); err != nil {
		t.Fatal(err)
	}
	<-ackDone
	if ackErr != nil {
		t.Fatalf("acknowledgement with a restore waiting: %v", ackErr)
	}
	<-done
	if *restoreErr != nil {
		t.Fatalf("restore behind the acknowledgement: %v", *restoreErr)
	}
	if got := f.commandState(t, env, c.ID); got.State != ports.DeliveryCommandAcknowledged {
		t.Fatalf("command after the restore = %+v, want it acknowledged", got)
	}
}

// The rollback of 000104 and a restore in flight: the rollback waits for the restore and
// then sees its generation, and is refused, under any isolation level: under a snapshot
// taken before the restore committed, the rollback could not see the generation.
func TestRestoreFenceRollbackWaitsForARestoreInFlight(t *testing.T) {
	for _, iso := range []pgx.TxIsoLevel{pgx.ReadCommitted, pgx.RepeatableRead} {
		t.Run(string(iso), func(t *testing.T) { rollbackBehindARestoreInFlight(t, iso) })
	}
}

func rollbackBehindARestoreInFlight(t *testing.T, iso pgx.TxIsoLevel) {
	f := newDeliveryOutboxFixture(t)
	f.noRestoreRecorded(t)
	env := f.environment(t, doutTenant, "rollback-inflight", "cell-0")
	owner := restoreOwner(t)
	restoreTx, restorePID := beginOwner(t, owner, pgx.TxOptions{})
	if err := beginRestore(context.Background(), restoreTx, f.nextRestoreGeneration(t), false); err != nil {
		t.Fatal(err)
	}
	downTx, downPID := beginOwner(t, owner, pgx.TxOptions{IsoLevel: iso})
	done := make(chan struct{})
	var downErr error
	go func() {
		defer close(done)
		_, downErr = downTx.Exec(context.Background(), migrationStatements(t, "000104_delivery_restore_fence.down.sql"))
	}()
	waitBlockedBehind(t, f.admin, downPID, restorePID, done)
	if err := restoreTx.Commit(context.Background()); err != nil {
		t.Fatal(err)
	}
	<-done
	_ = downTx.Rollback(context.Background())
	requireLD(t, downErr, "55000")
	if got := f.recoveryMode(t, env); got != "recovery_required" {
		t.Fatalf("recovery mode = %q, want recovery_required", got)
	}
}

// noRestoreRecorded empties the restores, so a refusal of the rollback can only come from
// the restore the test itself records.
func (f deliveryOutboxFixture) noRestoreRecorded(t *testing.T) {
	t.Helper()
	if _, err := f.admin.Exec(context.Background(), `DELETE FROM delivery_restores`); err != nil {
		t.Fatal(err)
	}
}

// acknowledgedEnvironment delivers revision 1, acknowledges it as uid-1 and takes a ready
// status of it at the current version; the environment admits its next operation.
func acknowledgedEnvironment(t *testing.T, name string) (deliveryOutboxFixture, ports.DeliveryEnvironment) {
	t.Helper()
	f := newDeliveryOutboxFixture(t)
	env := f.environment(t, doutTenant, name, "cell-0")
	op := uuid.NewString()
	f.acknowledge(t, ackOf(f.deliver(t, env, op, "a"), "uid-1", 1))
	f.report(t, f.status(t, env, "uid-1", f.version(t, env), 1, true))
	f.settle(t, doutTenant, env, op)
	return f, env
}

// waitDoneOrBlockedBehind waits until done closes, reporting false, or until a backend
// waits for the holder's locks, reporting true.
func waitDoneOrBlockedBehind(t *testing.T, pool *pgxpool.Pool, holder int32, done <-chan struct{}) bool {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	for {
		select {
		case <-done:
			return false
		default:
		}
		var blocked bool
		if err := pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_stat_activity WHERE $1::int = ANY(pg_blocking_pids(pid)))`, holder).Scan(&blocked); err != nil {
			t.Fatalf("pg_blocking_pids behind %d: %v", holder, err)
		}
		if blocked {
			return true
		}
	}
}

// Each claimed command carries the restore generation of the database that hands it out
// (migration 000120, #1309): the newest generation a restore recorded, read when the claim
// is taken. The agent writes it into the release, so a command from before a restore is
// ordered below the restore's fence in the cell.
func TestClaimCarriesTheRestoreGenerationOfTheDatabase(t *testing.T) {
	f := newDeliveryOutboxFixture(t)
	before := f.nextRestoreGeneration(t) - 1
	old := f.environment(t, doutTenant, "claim-generation-before", "cell-0")
	f.record(t, doutTenant, deliveryRequest(doutTenant, old, uuid.NewString(), "a"))
	held := f.claim(t, "cell-0")
	if len(held) != 1 || held[0].RestoreGeneration != before {
		t.Fatalf("claim before the restore = %+v, want one command at restore generation %d", held, before)
	}

	generation := f.restore(t, true)

	// The environment serves again, as it does once the restore judged it complete.
	env := f.environment(t, doutTenant, "claim-generation-after", "cell-0")
	if _, err := f.admin.Exec(context.Background(),
		`UPDATE delivery_environments SET recovery_mode = 'serving' WHERE environment_uid = $1`, env.UID); err != nil {
		t.Fatal(err)
	}
	f.record(t, doutTenant, deliveryRequest(doutTenant, env, uuid.NewString(), "b"))
	after := f.claim(t, "cell-0")
	if len(after) != 1 || after[0].EnvironmentUID != env.UID || after[0].RestoreGeneration != generation {
		t.Fatalf("claim after the restore = %+v, want the new command at restore generation %d", after, generation)
	}
}
