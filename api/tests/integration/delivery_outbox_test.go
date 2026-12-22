// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package integration

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/getloopscale/loop-runtime/api/internal/db"
	"github.com/getloopscale/loop-runtime/api/internal/db/store"
	"github.com/getloopscale/loop-runtime/api/internal/ports"
)

// The delivery outbox (migration 000092, #1094) against a real PostgreSQL. The guards here
// are the ones formal/delivery/AckAttempt.tla and DeliveryProtocol.tla rely on: a claim has
// its own identity and only the current one acts (AckAttempt Claim, Expire); a cell is only
// handed the newest command recorded for it (DeliveryProtocol WriteLatest); a revision, its
// snapshot and its command commit together.
//
// Concurrency barriers are deterministic: a transaction held open on a known backend, and
// pg_blocking_pids to see the other one wait behind it. Time is injected.
//
//	DATABASE_URL=<loop_runtime_api> LOOP_RUNTIME_WORKER_DATABASE_URL=<loop_runtime_worker> \
//	  go test ./tests/integration/ -run Delivery -v
const (
	doutOwner   = "dout-uid"
	doutAccount = "acct-dout"
	doutTenant  = "tn-dout-a"
	doutOther   = "tn-dout-b"
	doutLease   = 30 * time.Second
)

var doutT0 = time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)

type deliveryOutboxFixture struct {
	request  *db.PgxAdapter                // request pool, tenant scoped
	worker   *pgxpool.Pool                 // cross-tenant pool of the agents' dispatcher
	outbox   *store.PostgresDeliveryOutbox // on the request pool
	dispatch *store.PostgresDeliveryOutbox // on the worker pool
	seed     *sql.DB
}

func newDeliveryOutboxFixture(t *testing.T) deliveryOutboxFixture {
	t.Helper()
	_ = testPool(t)
	seed, err := sql.Open("pgx", seedDBURL())
	if err != nil {
		t.Fatalf("open seed DB: %v", err)
	}
	t.Cleanup(func() { _ = seed.Close() })
	cleanup := func() {
		for _, q := range []string{
			`DELETE FROM delivery_commands WHERE tenant_id IN ($1, $2)`,
			`DELETE FROM delivery_revisions WHERE tenant_id IN ($1, $2)`,
			`DELETE FROM delivery_environments WHERE tenant_id IN ($1, $2)`,
		} {
			if _, err := seed.Exec(q, doutTenant, doutOther); err != nil {
				t.Errorf("cleanup %q: %v", q, err)
			}
		}
	}
	cleanup()
	projectCapSeed(t, seed, doutOwner, doutAccount, doutTenant, doutOther, "pro")
	t.Cleanup(func() { cleanup(); projectCapCleanup(t, seed, doutOwner) })
	requireIsolatedRequestRole(t)
	request := tenantScopedRequestPool(t, 4)
	worker := workerPool(t)
	return deliveryOutboxFixture{
		request:  request,
		worker:   worker,
		outbox:   &store.PostgresDeliveryOutbox{DB: request},
		dispatch: &store.PostgresDeliveryOutbox{DB: &db.PgxAdapter{Pool: worker}},
		seed:     seed,
	}
}

func (f deliveryOutboxFixture) environment(t *testing.T, tenant, name, cell string) ports.DeliveryEnvironment {
	t.Helper()
	env, err := f.outbox.RegisterEnvironment(asTenant(tenant), tenant, "proj-"+name, name, cell)
	if err != nil {
		t.Fatalf("register environment %s: %v", name, err)
	}
	return env
}

func deliveryRequest(tenant string, env ports.DeliveryEnvironment, operationID, content string) ports.DeliveryRevisionRequest {
	return ports.DeliveryRevisionRequest{
		TenantID: tenant, EnvironmentUID: env.UID, OperationID: operationID,
		OperationKind: ports.DeliveryOperationDeploy,
		RequestDigest: store.SnapshotDigest([]byte("request:" + content)),
		Snapshot:      []byte("snapshot:" + content),
	}
}

// begin opens a transaction scoped to the tenant and returns it with its backend PID.
func (f deliveryOutboxFixture) begin(t *testing.T, tenant string) (*db.PgxTxAdapter, int32) {
	t.Helper()
	ctx := asTenant(tenant)
	tx, err := f.request.Pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	t.Cleanup(func() { _ = tx.Rollback(context.Background()) })
	var pid int32
	if err := tx.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&pid); err != nil {
		t.Fatalf("backend pid: %v", err)
	}
	return &db.PgxTxAdapter{Tx: tx}, pid
}

// beginWorker opens a transaction on the worker pool and returns it with its backend PID.
func (f deliveryOutboxFixture) beginWorker(t *testing.T) (pgx.Tx, int32) {
	t.Helper()
	tx, err := f.worker.BeginTx(context.Background(), pgx.TxOptions{})
	if err != nil {
		t.Fatalf("begin worker: %v", err)
	}
	t.Cleanup(func() { _ = tx.Rollback(context.Background()) })
	var pid int32
	if err := tx.QueryRow(context.Background(), `SELECT pg_backend_pid()`).Scan(&pid); err != nil {
		t.Fatalf("backend pid: %v", err)
	}
	return tx, pid
}

func (f deliveryOutboxFixture) record(t *testing.T, tenant string, in ports.DeliveryRevisionRequest, now time.Time) ports.DeliveryRevision {
	t.Helper()
	tx, _ := f.begin(t, tenant)
	rev, err := f.outbox.RecordRevision(asTenant(tenant), tx, in, now)
	if err != nil {
		t.Fatalf("record revision: %v", err)
	}
	if err := tx.Tx.Commit(asTenant(tenant)); err != nil {
		t.Fatalf("commit: %v", err)
	}
	return rev
}

func (f deliveryOutboxFixture) commands(t *testing.T, tenant string, env ports.DeliveryEnvironment) []ports.DeliveryCommand {
	t.Helper()
	cmds, err := f.outbox.CommandsOf(asTenant(tenant), tenant, env.UID)
	if err != nil {
		t.Fatalf("commands: %v", err)
	}
	return cmds
}

func (f deliveryOutboxFixture) claim(t *testing.T, cell string, now time.Time) []ports.ClaimedDeliveryCommand {
	t.Helper()
	got, err := f.dispatch.Claim(context.Background(), cell, now, doutLease, 10)
	if err != nil {
		t.Fatalf("claim for %s: %v", cell, err)
	}
	return got
}

func claimOf(c ports.ClaimedDeliveryCommand) ports.DeliveryClaim {
	return ports.DeliveryClaim{CellID: c.CellID, CommandID: c.ID, ClaimID: c.ClaimID}
}

// waitBlockedBehind returns once the backend waits for a lock the holder has, and fails the
// test if done closes first: the waiter finished without ever waiting.
func waitBlockedBehind(t *testing.T, pool *pgxpool.Pool, waiter, holder int32, done <-chan struct{}) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	for {
		select {
		case <-done:
			t.Fatalf("backend %d finished without waiting for backend %d", waiter, holder)
		default:
		}
		var blocked bool
		if err := pool.QueryRow(ctx, `SELECT $2::int = ANY(pg_blocking_pids($1::int))`, waiter, holder).Scan(&blocked); err != nil {
			t.Fatalf("pg_blocking_pids(%d): %v", waiter, err)
		}
		if blocked {
			return
		}
	}
}

// A revision, its snapshot and its command commit together: a transaction that rolls
// back leaves no revision, no command and no number used.
func TestDeliveryRevisionCommitsWithItsCommandOrNotAtAll(t *testing.T) {
	f := newDeliveryOutboxFixture(t)
	env := f.environment(t, doutTenant, "atomic", "cell-0")
	ctx := asTenant(doutTenant)

	tx, _ := f.begin(t, doutTenant)
	if _, err := f.outbox.RecordRevision(ctx, tx, deliveryRequest(doutTenant, env, uuid.NewString(), "a"), doutT0); err != nil {
		t.Fatal(err)
	}
	if err := tx.Tx.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	if cmds := f.commands(t, doutTenant, env); len(cmds) != 0 {
		t.Fatalf("a rolled back revision left commands: %+v", cmds)
	}
	if got := f.claim(t, "cell-0", doutT0); len(got) != 0 {
		t.Fatalf("a rolled back revision was claimed: %+v", got)
	}

	rev := f.record(t, doutTenant, deliveryRequest(doutTenant, env, uuid.NewString(), "b"), doutT0)
	if rev.Revision != 1 {
		t.Fatalf("revision after a rollback = %d, want 1", rev.Revision)
	}
}

// Two requests with the same operation, racing: the second waits for the first and gets
// its revision back. Without the environment lock it would number a second revision and
// fail on the operation's uniqueness.
func TestDeliveryConcurrentReplayOfAnOperationGetsTheSameRevision(t *testing.T) {
	f := newDeliveryOutboxFixture(t)
	env := f.environment(t, doutTenant, "replay", "cell-0")
	ctx := asTenant(doutTenant)
	in := deliveryRequest(doutTenant, env, uuid.NewString(), "a")

	first, firstPID := f.begin(t, doutTenant)
	if _, err := f.outbox.RecordRevision(ctx, first, in, doutT0); err != nil {
		t.Fatal(err)
	}
	second, secondPID := f.begin(t, doutTenant)
	done := make(chan struct{})
	var replay ports.DeliveryRevision
	var replayErr error
	go func() {
		defer close(done)
		replay, replayErr = f.outbox.RecordRevision(ctx, second, in, doutT0)
	}()
	waitBlockedBehind(t, f.worker, secondPID, firstPID, done)
	if err := first.Tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	<-done
	if replayErr != nil {
		t.Fatalf("the replay failed: %v", replayErr)
	}
	if err := second.Tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if !replay.Replayed || replay.Revision != 1 {
		t.Fatalf("replay = %+v, want revision 1 replayed", replay)
	}
	if cmds := f.commands(t, doutTenant, env); len(cmds) != 1 {
		t.Fatalf("commands after a replay = %d, want 1: %+v", len(cmds), cmds)
	}
}

// The same operation with another request is refused and records nothing.
func TestDeliveryOperationWithAnotherRequestIsRefused(t *testing.T) {
	f := newDeliveryOutboxFixture(t)
	env := f.environment(t, doutTenant, "conflict", "cell-0")
	op := uuid.NewString()
	f.record(t, doutTenant, deliveryRequest(doutTenant, env, op, "a"), doutT0)

	tx, _ := f.begin(t, doutTenant)
	_, err := f.outbox.RecordRevision(asTenant(doutTenant), tx, deliveryRequest(doutTenant, env, op, "b"), doutT0)
	if !errors.Is(err, ports.ErrDeliveryOperationConflict) {
		t.Fatalf("err = %v, want ErrDeliveryOperationConflict", err)
	}
	if cmds := f.commands(t, doutTenant, env); len(cmds) != 1 || cmds[0].Revision != 1 {
		t.Fatalf("commands after a refused request: %+v", cmds)
	}
}

// Revisions of one environment are numbered one after the other, also when recorded
// concurrently.
func TestDeliveryRevisionsOfAnEnvironmentAreNumberedInOrder(t *testing.T) {
	f := newDeliveryOutboxFixture(t)
	env := f.environment(t, doutTenant, "order", "cell-0")
	ctx := asTenant(doutTenant)

	first, firstPID := f.begin(t, doutTenant)
	if _, err := f.outbox.RecordRevision(ctx, first, deliveryRequest(doutTenant, env, uuid.NewString(), "a"), doutT0); err != nil {
		t.Fatal(err)
	}
	second, secondPID := f.begin(t, doutTenant)
	done := make(chan struct{})
	var rev ports.DeliveryRevision
	var revErr error
	go func() {
		defer close(done)
		rev, revErr = f.outbox.RecordRevision(ctx, second, deliveryRequest(doutTenant, env, uuid.NewString(), "b"), doutT0)
	}()
	waitBlockedBehind(t, f.worker, secondPID, firstPID, done)
	if err := first.Tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	<-done
	if revErr != nil {
		t.Fatal(revErr)
	}
	if err := second.Tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if rev.Revision != 2 || rev.Replayed {
		t.Fatalf("second revision = %+v, want revision 2", rev)
	}
}

// A new revision supersedes the pending command of the same environment and cell: a claim
// hands the cell only the newest one (DeliveryProtocol WriteLatest).
func TestDeliveryNewRevisionSupersedesThePendingCommand(t *testing.T) {
	f := newDeliveryOutboxFixture(t)
	env := f.environment(t, doutTenant, "supersede", "cell-0")
	f.record(t, doutTenant, deliveryRequest(doutTenant, env, uuid.NewString(), "a"), doutT0)
	f.record(t, doutTenant, deliveryRequest(doutTenant, env, uuid.NewString(), "b"), doutT0)

	cmds := f.commands(t, doutTenant, env)
	if len(cmds) != 2 || cmds[0].State != ports.DeliveryCommandSuperseded || cmds[1].State != ports.DeliveryCommandPending {
		t.Fatalf("commands = %+v, want revision 1 superseded and revision 2 pending", cmds)
	}
	got := f.claim(t, "cell-0", doutT0)
	if len(got) != 1 || got[0].Revision != 2 {
		t.Fatalf("claimed %+v, want revision 2 only", got)
	}
	if string(got[0].Snapshot) != "snapshot:b" || got[0].SnapshotDigest != store.SnapshotDigest([]byte("snapshot:b")) {
		t.Fatalf("claimed snapshot %q with digest %s", got[0].Snapshot, got[0].SnapshotDigest)
	}
}

// A command a newer revision superseded is never handed out again, and its claim loses its
// authority even before it expires: the revision a cell is given never goes back.
func TestDeliverySupersededCommandLosesItsClaim(t *testing.T) {
	f := newDeliveryOutboxFixture(t)
	env := f.environment(t, doutTenant, "lostclaim", "cell-0")
	f.record(t, doutTenant, deliveryRequest(doutTenant, env, uuid.NewString(), "a"), doutT0)
	held := f.claim(t, "cell-0", doutT0)
	if len(held) != 1 || held[0].Revision != 1 {
		t.Fatalf("claimed %+v, want revision 1", held)
	}
	f.record(t, doutTenant, deliveryRequest(doutTenant, env, uuid.NewString(), "b"), doutT0)

	within := doutT0.Add(doutLease / 2)
	if err := f.dispatch.Defer(context.Background(), claimOf(held[0]), within, within, "retry"); !errors.Is(err, ports.ErrDeliveryClaimNotCurrent) {
		t.Fatalf("defer of a superseded command = %v, want ErrDeliveryClaimNotCurrent", err)
	}
	if err := f.dispatch.Fail(context.Background(), claimOf(held[0]), within, "broken"); !errors.Is(err, ports.ErrDeliveryClaimNotCurrent) {
		t.Fatalf("fail of a superseded command = %v, want ErrDeliveryClaimNotCurrent", err)
	}
	after := doutT0.Add(2 * doutLease)
	for _, c := range f.claim(t, "cell-0", after) {
		if c.Revision != 2 {
			t.Fatalf("claimed revision %d after revision 2 was recorded", c.Revision)
		}
	}
	if cmds := f.commands(t, doutTenant, env); cmds[0].State != ports.DeliveryCommandSuperseded {
		t.Fatalf("revision 1 state = %s, want superseded", cmds[0].State)
	}
}

// A claim is exclusive until it expires; then the same command is claimed again under a
// new identity, and the expired claim has no authority left, whether or not the command was
// claimed again (AckAttempt Claim and Expire).
func TestDeliveryClaimIsExclusiveUntilItExpires(t *testing.T) {
	f := newDeliveryOutboxFixture(t)
	env := f.environment(t, doutTenant, "lease", "cell-0")
	f.record(t, doutTenant, deliveryRequest(doutTenant, env, uuid.NewString(), "a"), doutT0)

	first := f.claim(t, "cell-0", doutT0)
	if len(first) != 1 {
		t.Fatalf("first claim = %+v", first)
	}
	if again := f.claim(t, "cell-0", doutT0.Add(doutLease-time.Second)); len(again) != 0 {
		t.Fatalf("a live claim was claimed again: %+v", again)
	}
	expired := doutT0.Add(doutLease)
	if err := f.dispatch.Defer(context.Background(), claimOf(first[0]), expired, expired, "late"); !errors.Is(err, ports.ErrDeliveryClaimNotCurrent) {
		t.Fatalf("defer under an expired claim = %v, want ErrDeliveryClaimNotCurrent", err)
	}
	if err := f.dispatch.Fail(context.Background(), claimOf(first[0]), expired, "late"); !errors.Is(err, ports.ErrDeliveryClaimNotCurrent) {
		t.Fatalf("fail under an expired claim = %v, want ErrDeliveryClaimNotCurrent", err)
	}
	second := f.claim(t, "cell-0", expired)
	if len(second) != 1 || second[0].ID != first[0].ID || second[0].ClaimID == first[0].ClaimID {
		t.Fatalf("second claim = %+v, want the same command under a new claim", second)
	}
	if second[0].Attempts != 2 || second[0].Revision != 1 {
		t.Fatalf("second claim attempts %d, revision %d", second[0].Attempts, second[0].Revision)
	}
	if err := f.dispatch.Fail(context.Background(), claimOf(first[0]), expired, "late"); !errors.Is(err, ports.ErrDeliveryClaimNotCurrent) {
		t.Fatalf("fail under a replaced claim = %v, want ErrDeliveryClaimNotCurrent", err)
	}
	if err := f.dispatch.Defer(context.Background(), claimOf(first[0]), expired, expired, "late"); !errors.Is(err, ports.ErrDeliveryClaimNotCurrent) {
		t.Fatalf("defer under a replaced claim = %v, want ErrDeliveryClaimNotCurrent", err)
	}
	if err := f.dispatch.Defer(context.Background(), claimOf(second[0]), expired, expired, "retry"); err != nil {
		t.Fatalf("defer under the current claim: %v", err)
	}
}

// Two dispatchers claiming at once never share a command: the one that finds it held skips
// it at once, without waiting for the holder.
func TestDeliveryConcurrentDispatchersNeverShareACommand(t *testing.T) {
	f := newDeliveryOutboxFixture(t)
	env := f.environment(t, doutTenant, "dispatchers", "cell-0")
	f.record(t, doutTenant, deliveryRequest(doutTenant, env, uuid.NewString(), "a"), doutT0)

	holder, holderPID := f.beginWorker(t)
	held, err := (&store.PostgresDeliveryOutbox{DB: &db.PgxTxAdapter{Tx: holder}}).Claim(context.Background(), "cell-0", doutT0, doutLease, 10)
	if err != nil || len(held) != 1 {
		t.Fatalf("holder claim = %+v, %v", held, err)
	}
	other, otherPID := f.beginWorker(t)
	done := make(chan struct{})
	var got []ports.ClaimedDeliveryCommand
	var gotErr error
	go func() {
		defer close(done)
		got, gotErr = (&store.PostgresDeliveryOutbox{DB: &db.PgxTxAdapter{Tx: other}}).Claim(context.Background(), "cell-0", doutT0, doutLease, 10)
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	for waiting := true; waiting; {
		select {
		case <-done:
			waiting = false
		default:
			var blocked bool
			if err := f.worker.QueryRow(ctx, `SELECT $2::int = ANY(pg_blocking_pids($1::int))`, otherPID, holderPID).Scan(&blocked); err != nil {
				t.Fatal(err)
			}
			if blocked {
				_ = holder.Rollback(context.Background())
				<-done
				t.Fatal("the second dispatcher waited for the first one's claim")
			}
		}
	}
	if gotErr != nil || len(got) != 0 {
		t.Fatalf("second dispatcher claimed %+v, %v while the first held the command", got, gotErr)
	}
	if err := holder.Commit(context.Background()); err != nil {
		t.Fatal(err)
	}
}

// A cell is handed only its own commands, and cannot act on another cell's claim.
func TestDeliveryCommandsAreBoundToTheirCell(t *testing.T) {
	f := newDeliveryOutboxFixture(t)
	env := f.environment(t, doutTenant, "cells", "cell-0")
	f.record(t, doutTenant, deliveryRequest(doutTenant, env, uuid.NewString(), "a"), doutT0)

	if got := f.claim(t, "cell-1", doutT0); len(got) != 0 {
		t.Fatalf("cell-1 claimed cell-0's commands: %+v", got)
	}
	held := f.claim(t, "cell-0", doutT0)
	if len(held) != 1 {
		t.Fatalf("cell-0 claim = %+v", held)
	}
	foreign := claimOf(held[0])
	foreign.CellID = "cell-1"
	if err := f.dispatch.Defer(context.Background(), foreign, doutT0, doutT0, "x"); !errors.Is(err, ports.ErrDeliveryClaimNotCurrent) {
		t.Fatalf("cell-1 deferred cell-0's command: %v", err)
	}
	if err := f.dispatch.Fail(context.Background(), foreign, doutT0, "x"); !errors.Is(err, ports.ErrDeliveryClaimNotCurrent) {
		t.Fatalf("cell-1 failed cell-0's command: %v", err)
	}
}

// A deferred command is not handed out before it is due.
func TestDeliveryDeferredCommandWaitsUntilDue(t *testing.T) {
	f := newDeliveryOutboxFixture(t)
	env := f.environment(t, doutTenant, "deferred", "cell-0")
	f.record(t, doutTenant, deliveryRequest(doutTenant, env, uuid.NewString(), "a"), doutT0)
	held := f.claim(t, "cell-0", doutT0)
	retryAt := doutT0.Add(time.Minute)
	if err := f.dispatch.Defer(context.Background(), claimOf(held[0]), doutT0, retryAt, "cell API answered 503"); err != nil {
		t.Fatal(err)
	}
	if got := f.claim(t, "cell-0", retryAt.Add(-time.Second)); len(got) != 0 {
		t.Fatalf("claimed before it was due: %+v", got)
	}
	if got := f.claim(t, "cell-0", retryAt); len(got) != 1 || got[0].ID != held[0].ID {
		t.Fatalf("claim when due = %+v", got)
	}
	if cmds := f.commands(t, doutTenant, env); cmds[0].LastError != "cell API answered 503" {
		t.Fatalf("last error = %q", cmds[0].LastError)
	}
}

// Failing a command ends it: it is not handed out again.
func TestDeliveryFailedCommandIsNotHandedOutAgain(t *testing.T) {
	f := newDeliveryOutboxFixture(t)
	env := f.environment(t, doutTenant, "failed", "cell-0")
	f.record(t, doutTenant, deliveryRequest(doutTenant, env, uuid.NewString(), "a"), doutT0)
	held := f.claim(t, "cell-0", doutT0)
	if err := f.dispatch.Fail(context.Background(), claimOf(held[0]), doutT0, "the cell refused the snapshot"); err != nil {
		t.Fatal(err)
	}
	if got := f.claim(t, "cell-0", doutT0.Add(2*doutLease)); len(got) != 0 {
		t.Fatalf("a failed command was claimed: %+v", got)
	}
	if cmds := f.commands(t, doutTenant, env); cmds[0].State != ports.DeliveryCommandFailed {
		t.Fatalf("state = %s, want failed", cmds[0].State)
	}
}

// A new revision recorded while a dispatcher's claim is in flight, in both orders: the
// claim first (the revision waits for it, then supersedes the claimed command), and the
// revision first (the claim skips the command the revision is superseding, then takes the
// new one once it commits).
func TestDeliveryRevisionAndClaimInBothOrders(t *testing.T) {
	t.Run("claim first", func(t *testing.T) {
		f := newDeliveryOutboxFixture(t)
		env := f.environment(t, doutTenant, "claimfirst", "cell-0")
		f.record(t, doutTenant, deliveryRequest(doutTenant, env, uuid.NewString(), "a"), doutT0)

		claimTx, claimPID := f.beginWorker(t)
		held, err := (&store.PostgresDeliveryOutbox{DB: &db.PgxTxAdapter{Tx: claimTx}}).Claim(context.Background(), "cell-0", doutT0, doutLease, 10)
		if err != nil || len(held) != 1 {
			t.Fatalf("claim = %+v, %v", held, err)
		}
		recTx, recPID := f.begin(t, doutTenant)
		done := make(chan struct{})
		var recErr error
		go func() {
			defer close(done)
			_, recErr = f.outbox.RecordRevision(asTenant(doutTenant), recTx, deliveryRequest(doutTenant, env, uuid.NewString(), "b"), doutT0)
		}()
		waitBlockedBehind(t, f.worker, recPID, claimPID, done)
		if err := claimTx.Commit(context.Background()); err != nil {
			t.Fatal(err)
		}
		<-done
		if recErr != nil {
			t.Fatal(recErr)
		}
		if err := recTx.Tx.Commit(asTenant(doutTenant)); err != nil {
			t.Fatal(err)
		}
		if err := f.dispatch.Defer(context.Background(), claimOf(held[0]), doutT0, doutT0, "x"); !errors.Is(err, ports.ErrDeliveryClaimNotCurrent) {
			t.Fatalf("defer of the superseded claim = %v", err)
		}
		if got := f.claim(t, "cell-0", doutT0); len(got) != 1 || got[0].Revision != 2 {
			t.Fatalf("claim after the revision = %+v, want revision 2", got)
		}
	})
	t.Run("revision first", func(t *testing.T) {
		f := newDeliveryOutboxFixture(t)
		env := f.environment(t, doutTenant, "revfirst", "cell-0")
		f.record(t, doutTenant, deliveryRequest(doutTenant, env, uuid.NewString(), "a"), doutT0)

		recTx, _ := f.begin(t, doutTenant)
		if _, err := f.outbox.RecordRevision(asTenant(doutTenant), recTx, deliveryRequest(doutTenant, env, uuid.NewString(), "b"), doutT0); err != nil {
			t.Fatal(err)
		}
		if got := f.claim(t, "cell-0", doutT0); len(got) != 0 {
			t.Fatalf("claimed %+v while a newer revision was being recorded", got)
		}
		if err := recTx.Tx.Commit(asTenant(doutTenant)); err != nil {
			t.Fatal(err)
		}
		if got := f.claim(t, "cell-0", doutT0); len(got) != 1 || got[0].Revision != 2 {
			t.Fatalf("claim after commit = %+v, want revision 2", got)
		}
	})
}

// A tenant cannot record a revision of another tenant's environment, whether the request
// names its own tenant or the other one: the connection's tenant scope decides.
func TestDeliveryRevisionOfAnotherTenantsEnvironmentIsNotFound(t *testing.T) {
	f := newDeliveryOutboxFixture(t)
	env := f.environment(t, doutOther, "foreign", "cell-0")
	for _, named := range []string{doutTenant, doutOther} {
		tx, _ := f.begin(t, doutTenant)
		in := deliveryRequest(named, env, uuid.NewString(), "a")
		if _, err := f.outbox.RecordRevision(asTenant(doutTenant), tx, in, doutT0); !errors.Is(err, ports.ErrDeliveryEnvironmentNotFound) {
			t.Fatalf("request naming %s: err = %v, want ErrDeliveryEnvironmentNotFound", named, err)
		}
		_ = tx.Tx.Rollback(context.Background())
	}
}

// The recorded digest is the digest of the recorded snapshot: the database refuses a pair
// that does not match.
func TestDeliveryRevisionDigestMatchesItsSnapshot(t *testing.T) {
	f := newDeliveryOutboxFixture(t)
	env := f.environment(t, doutTenant, "digest", "cell-0")
	_, err := f.seed.Exec(`INSERT INTO delivery_revisions (environment_uid, revision, tenant_id, placement_epoch, cell_id,
		operation_id, operation_kind, request_digest, snapshot, snapshot_digest)
		VALUES ($1, 1, $2, 1, 'cell-0', gen_random_uuid(), 'deploy', $3, 'one', $4)`,
		env.UID, doutTenant, store.SnapshotDigest([]byte("r")), store.SnapshotDigest([]byte("two")))
	if err == nil || !strings.Contains(err.Error(), "check constraint") {
		t.Fatalf("a snapshot with another snapshot's digest was stored: %v", err)
	}
}

// At most one command per environment and cell is pending, whatever writes the outbox.
func TestDeliveryAtMostOnePendingCommandPerEnvironmentAndCell(t *testing.T) {
	f := newDeliveryOutboxFixture(t)
	env := f.environment(t, doutTenant, "onepending", "cell-0")
	f.record(t, doutTenant, deliveryRequest(doutTenant, env, uuid.NewString(), "a"), doutT0)
	f.record(t, doutTenant, deliveryRequest(doutTenant, env, uuid.NewString(), "b"), doutT0)
	_, err := f.seed.Exec(`UPDATE delivery_commands SET state = 'pending', completed_at = NULL
		WHERE environment_uid = $1 AND revision = 1`, env.UID)
	if err == nil || !strings.Contains(err.Error(), "uq_delivery_commands_pending") {
		t.Fatalf("a second pending command for the same environment and cell was stored: %v", err)
	}
}
