// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package integration

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/getloopscale/loop-runtime/api/internal/ports"
)

// The restore fence of the delivery outbox (migration 000103, phase 8 of #1062) against a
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

// beginRestore runs the restore procedure's call, as the schema's owner would.
func beginRestore(ctx context.Context, q interface {
	Exec(context.Context, string, ...any) (pgconn.CommandTag, error)
}, generation int64, historyComplete bool) error {
	_, err := q.Exec(ctx, `SELECT delivery_begin_restore($1, $2)`, generation, historyComplete)
	return err
}

func (f deliveryOutboxFixture) restore(t *testing.T, historyComplete bool) int64 {
	t.Helper()
	g := f.nextRestoreGeneration(t)
	if err := beginRestore(context.Background(), f.admin, g, historyComplete); err != nil {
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

	f.restore(t, false)

	if got := f.recoveryMode(t, env); got != "recovery_required" {
		t.Fatalf("recovery mode = %q, want recovery_required", got)
	}
	if _, err := f.tryRecord(t, doutTenant, deliveryRequest(doutTenant, env, uuid.NewString(), "b")); !errors.Is(err, ports.ErrDeliveryEnvironmentRecovering) {
		t.Fatalf("new revision in RecoveryRequired = %v, want ErrDeliveryEnvironmentRecovering", err)
	}
}

// A restore generation is above every one recorded: the same generation again, or a
// lower one, is refused and changes nothing.
func TestRestoreGenerationOnlyGrows(t *testing.T) {
	f := newDeliveryOutboxFixture(t)
	g := f.restore(t, true)
	env := f.environment(t, doutTenant, "after-restore", "cell-0")
	for _, again := range []int64{g, g - 1} {
		requireLD(t, beginRestore(context.Background(), f.admin, again, true), "LD021")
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
		restoreTx, restorePID := f.beginAdmin(t)
		g := f.nextRestoreGeneration(t)
		done := make(chan struct{})
		var restoreErr error
		go func() {
			defer close(done)
			restoreErr = beginRestore(context.Background(), restoreTx, g, true)
		}()
		waitBlockedBehind(t, f.admin, restorePID, recPID, done)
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
		restoreTx, restorePID := f.beginAdmin(t)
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
		restoreTx, restorePID := f.beginAdmin(t)
		g := f.nextRestoreGeneration(t)
		done := make(chan struct{})
		var restoreErr error
		go func() {
			defer close(done)
			restoreErr = beginRestore(context.Background(), restoreTx, g, true)
		}()
		waitBlockedBehind(t, f.admin, restorePID, setPID, done)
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
		restoreTx, restorePID := f.beginAdmin(t)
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
	if next := f.nextRestoreGeneration(t); next != g {
		t.Fatalf("a refused call recorded a restore: next generation %d, want %d", next, g)
	}
}

// Migration 000103 goes down and up again, and the down leaves every delivery function as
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
	for _, q := range []string{`DELETE FROM delivery_retired_uids`, `DELETE FROM delivery_retired_records`,
		`DELETE FROM delivery_cell_states`, `DELETE FROM delivery_commands`} {
		exec(q, q)
	}
	for _, down := range migrationsDownAbove(t, 103) {
		exec("roll back "+down, migrationStatements(t, down))
	}
	exec("roll back 000103", migrationStatements(t, "000103_delivery_restore_fence.down.sql"))
	restored := deliveryFunctions(t, tx)
	// Down to 000097 and up again through every migration below 000103: the functions
	// those migrations leave are what the down of 000103 must leave.
	var below []string
	for _, down := range migrationsDownAbove(t, 97) {
		if down < "000103" {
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
			t.Errorf("the rollback of 000103 left no %s", name)
		} else if got != body {
			t.Errorf("the rollback of 000103 restored %s unlike the migrations below it:\n got %s\nwant %s", name, got, body)
		}
	}
	for name := range restored {
		if _, ok := want[name]; !ok {
			t.Errorf("the rollback of 000103 left %s, which the migrations below it do not have", name)
		}
	}
	exec("000103 again after its rollback", migrationStatements(t, "000103_delivery_restore_fence.up.sql"))
}
