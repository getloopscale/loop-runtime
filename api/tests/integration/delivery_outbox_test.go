// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package integration

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/getloopscale/loop-runtime/api/internal/db"
	"github.com/getloopscale/loop-runtime/api/internal/db/store"
	"github.com/getloopscale/loop-runtime/api/internal/ports"
)

// The delivery outbox (migration 000092, #1094) against a real PostgreSQL, on the roles
// production uses: loop_runtime_api for requests and loop_runtime_worker for the cells'
// agents. The guards here are the ones formal/delivery/AckAttempt.tla and
// DeliveryProtocol.tla rely on: one operation in flight per environment, replaced only by
// its compensation (Deploy, CommitCancel); a claim has its own identity and only the
// current one acts (AckAttempt Claim, Expire); a cell is only handed the newest command
// recorded for it (DeliveryProtocol WriteLatest); a revision, its snapshot and its command
// commit together.
//
// Concurrency barriers are deterministic: a transaction held open on a known backend, and
// pg_blocking_pids to see the other one wait behind it. Leases run on the database's clock;
// a test that needs a claim expired or a command due moves those times into the past
// through the superuser fixture connection, which is never a role the outbox runs as.
//
//	LOOP_RUNTIME_API_DATABASE_URL=<loop_runtime_api> \
//	LOOP_RUNTIME_WORKER_DATABASE_URL=<loop_runtime_worker> \
//	LOOP_RUNTIME_RLS_AUDIT_SUPERUSER_URL=<superuser> \
//	  go test ./tests/integration/ -run Delivery -v
const (
	doutOwner   = "dout-uid"
	doutAccount = "acct-dout"
	doutTenant  = "tn-dout-a"
	doutOther   = "tn-dout-b"
	doutLease   = 30 * time.Second
)

type deliveryOutboxFixture struct {
	request  *db.PgxAdapter                // loop_runtime_api, tenant scoped
	worker   *pgxpool.Pool                 // loop_runtime_worker, across tenants
	outbox   *store.PostgresDeliveryOutbox // on the request pool
	dispatch *store.PostgresDeliveryOutbox // on the worker pool
	admin    *pgxpool.Pool                 // superuser: fixture cleanup and time travel only
}

// deliveryRoleURL returns the connection string in env, failing when it is unset and the
// run requires the audit, skipping otherwise.
func deliveryRoleURL(t *testing.T, env string) string {
	t.Helper()
	url := os.Getenv(env)
	if url == "" {
		if auditRequired() {
			t.Fatalf("%s is unset and LOOP_RUNTIME_RLS_AUDIT_REQUIRE=1 forbids skipping", env)
		}
		t.Skipf("%s is unset", env)
	}
	return url
}

func requireCurrentUser(t *testing.T, pool *pgxpool.Pool, want string) {
	t.Helper()
	var got string
	if err := pool.QueryRow(context.Background(), `SELECT current_user`).Scan(&got); err != nil {
		t.Fatalf("current_user: %v", err)
	}
	if got != want {
		t.Fatalf("connected as %s, want %s", got, want)
	}
}

func newDeliveryOutboxFixture(t *testing.T) deliveryOutboxFixture {
	t.Helper()
	_ = testPool(t)
	admin := poolFor(t, deliveryRoleURL(t, "LOOP_RUNTIME_RLS_AUDIT_SUPERUSER_URL"))
	cleanup := func() {
		for _, q := range []string{
			`DELETE FROM delivery_retired_uids WHERE tenant_id IN ($1, $2)`,
			`DELETE FROM delivery_cell_states WHERE tenant_id IN ($1, $2)`,
			`DELETE FROM delivery_commands WHERE tenant_id IN ($1, $2)`,
			`DELETE FROM delivery_revisions WHERE tenant_id IN ($1, $2)`,
			`DELETE FROM delivery_environments WHERE tenant_id IN ($1, $2)`,
		} {
			if _, err := admin.Exec(context.Background(), q, doutTenant, doutOther); err != nil {
				t.Errorf("cleanup %q: %v", q, err)
			}
		}
	}
	cleanup()
	seed, err := sql.Open("pgx", seedDBURL())
	if err != nil {
		t.Fatalf("open seed DB: %v", err)
	}
	t.Cleanup(func() { _ = seed.Close() })
	projectCapSeed(t, seed, doutOwner, doutAccount, doutTenant, doutOther, "pro")
	t.Cleanup(func() { cleanup(); projectCapCleanup(t, seed, doutOwner) })

	request, err := db.NewPool(context.Background(), deliveryRoleURL(t, "LOOP_RUNTIME_API_DATABASE_URL"), db.PoolConfig{
		MaxConns: 4, HealthCheckPeriod: time.Minute, MaxConnLifetime: time.Hour, MaxConnIdleTime: time.Hour,
		ConnectTimeout: 10 * time.Second, StatementTimeout: "30000", TenantScoped: true,
	})
	if err != nil {
		t.Fatalf("open request pool: %v", err)
	}
	t.Cleanup(request.Close)
	requireCurrentUser(t, request.Pool, "loop_runtime_api")
	worker := poolFor(t, deliveryRoleURL(t, "LOOP_RUNTIME_WORKER_DATABASE_URL"))
	requireCurrentUser(t, worker, "loop_runtime_worker")
	return deliveryOutboxFixture{
		request:  request,
		worker:   worker,
		outbox:   &store.PostgresDeliveryOutbox{DB: request},
		dispatch: &store.PostgresDeliveryOutbox{DB: &db.PgxAdapter{Pool: worker}},
		admin:    admin,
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

func compensationRequest(tenant string, env ports.DeliveryEnvironment, compensates, content string) ports.DeliveryRevisionRequest {
	in := deliveryRequest(tenant, env, uuid.NewString(), content)
	in.OperationKind = ports.DeliveryOperationCompensation
	in.Compensates = compensates
	return in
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

func (f deliveryOutboxFixture) tryRecord(t *testing.T, tenant string, in ports.DeliveryRevisionRequest) (ports.DeliveryRevision, error) {
	t.Helper()
	tx, _ := f.begin(t, tenant)
	rev, err := f.outbox.RecordRevision(asTenant(tenant), tx, in)
	if err != nil {
		_ = tx.Tx.Rollback(context.Background())
		return rev, err
	}
	if err := tx.Tx.Commit(asTenant(tenant)); err != nil {
		t.Fatalf("commit: %v", err)
	}
	return rev, nil
}

func (f deliveryOutboxFixture) record(t *testing.T, tenant string, in ports.DeliveryRevisionRequest) ports.DeliveryRevision {
	t.Helper()
	rev, err := f.tryRecord(t, tenant, in)
	if err != nil {
		t.Fatalf("record revision: %v", err)
	}
	return rev
}

func (f deliveryOutboxFixture) trySettle(t *testing.T, tenant string, env ports.DeliveryEnvironment, operationID string) error {
	t.Helper()
	tx, _ := f.begin(t, tenant)
	if err := f.outbox.SettleOperation(asTenant(tenant), tx, tenant, env.UID, operationID); err != nil {
		_ = tx.Tx.Rollback(context.Background())
		return err
	}
	if err := tx.Tx.Commit(asTenant(tenant)); err != nil {
		t.Fatalf("commit: %v", err)
	}
	return nil
}

func (f deliveryOutboxFixture) settle(t *testing.T, tenant string, env ports.DeliveryEnvironment, operationID string) {
	t.Helper()
	if err := f.trySettle(t, tenant, env, operationID); err != nil {
		t.Fatalf("settle operation %s: %v", operationID, err)
	}
}

// recordSettled records the operation and settles it, so the next one may start.
func (f deliveryOutboxFixture) recordSettled(t *testing.T, tenant string, in ports.DeliveryRevisionRequest) ports.DeliveryRevision {
	t.Helper()
	rev := f.record(t, tenant, in)
	f.settle(t, tenant, ports.DeliveryEnvironment{UID: in.EnvironmentUID}, in.OperationID)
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

func (f deliveryOutboxFixture) claimBatch(t *testing.T, cell string, batch int32) []ports.ClaimedDeliveryCommand {
	t.Helper()
	got, err := f.dispatch.Claim(context.Background(), cell, doutLease, batch)
	if err != nil {
		t.Fatalf("claim for %s: %v", cell, err)
	}
	return got
}

func (f deliveryOutboxFixture) claim(t *testing.T, cell string) []ports.ClaimedDeliveryCommand {
	t.Helper()
	return f.claimBatch(t, cell, 10)
}

// expire moves the command's claim into the past on the database's clock, as if its lease
// had run out: every time of the command shifts back by what was left of the lease.
func (f deliveryOutboxFixture) expire(t *testing.T, commandID string) {
	t.Helper()
	tag, err := f.admin.Exec(context.Background(), `UPDATE delivery_commands
		SET next_attempt_at = next_attempt_at - (claim_expires_at - clock_timestamp()) - interval '1 millisecond',
		    claim_expires_at = clock_timestamp() - interval '1 millisecond'
		WHERE id = $1 AND claim_id IS NOT NULL`, commandID)
	if err != nil || tag.RowsAffected() != 1 {
		t.Fatalf("expire the claim of %s: %v (%d rows)", commandID, err, tag.RowsAffected())
	}
}

// makeDue moves the moment the command is due into the past on the database's clock.
func (f deliveryOutboxFixture) makeDue(t *testing.T, commandID string) {
	t.Helper()
	tag, err := f.admin.Exec(context.Background(), `UPDATE delivery_commands
		SET next_attempt_at = clock_timestamp() - interval '1 millisecond' WHERE id = $1`, commandID)
	if err != nil || tag.RowsAffected() != 1 {
		t.Fatalf("make %s due: %v", commandID, err)
	}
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
// back leaves no revision, no command, no number used and no operation in flight.
func TestDeliveryRevisionCommitsWithItsCommandOrNotAtAll(t *testing.T) {
	f := newDeliveryOutboxFixture(t)
	env := f.environment(t, doutTenant, "atomic", "cell-0")
	ctx := asTenant(doutTenant)

	tx, _ := f.begin(t, doutTenant)
	if _, err := f.outbox.RecordRevision(ctx, tx, deliveryRequest(doutTenant, env, uuid.NewString(), "a")); err != nil {
		t.Fatal(err)
	}
	if err := tx.Tx.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	if cmds := f.commands(t, doutTenant, env); len(cmds) != 0 {
		t.Fatalf("a rolled back revision left commands: %+v", cmds)
	}
	if got := f.claim(t, "cell-0"); len(got) != 0 {
		t.Fatalf("a rolled back revision was claimed: %+v", got)
	}

	rev := f.record(t, doutTenant, deliveryRequest(doutTenant, env, uuid.NewString(), "b"))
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
	if _, err := f.outbox.RecordRevision(ctx, first, in); err != nil {
		t.Fatal(err)
	}
	second, secondPID := f.begin(t, doutTenant)
	done := make(chan struct{})
	var replay ports.DeliveryRevision
	var replayErr error
	go func() {
		defer close(done)
		replay, replayErr = f.outbox.RecordRevision(ctx, second, in)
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
	if !replay.Replayed || replay.Revision != 1 || replay.OperationKind != ports.DeliveryOperationDeploy {
		t.Fatalf("replay = %+v, want revision 1 replayed", replay)
	}
	if cmds := f.commands(t, doutTenant, env); len(cmds) != 1 {
		t.Fatalf("commands after a replay = %d, want 1: %+v", len(cmds), cmds)
	}
}

// The same operation with another request digest or another kind is refused and records
// nothing.
func TestDeliveryOperationWithAnotherRequestIsRefused(t *testing.T) {
	f := newDeliveryOutboxFixture(t)
	env := f.environment(t, doutTenant, "conflict", "cell-0")
	op := uuid.NewString()
	f.record(t, doutTenant, deliveryRequest(doutTenant, env, op, "a"))

	otherDigest := deliveryRequest(doutTenant, env, op, "b")
	otherKind := deliveryRequest(doutTenant, env, op, "a")
	otherKind.OperationKind = ports.DeliveryOperationScale
	for name, in := range map[string]ports.DeliveryRevisionRequest{"digest": otherDigest, "kind": otherKind} {
		if _, err := f.tryRecord(t, doutTenant, in); !errors.Is(err, ports.ErrDeliveryOperationConflict) {
			t.Fatalf("another %s: err = %v, want ErrDeliveryOperationConflict", name, err)
		}
	}
	if cmds := f.commands(t, doutTenant, env); len(cmds) != 1 || cmds[0].Revision != 1 {
		t.Fatalf("commands after a refused request: %+v", cmds)
	}
}

// A new operation does not start while another of the environment has no terminal
// decision; once that one settles, the next starts with the next revision (the model's
// Deploy needs Idle).
func TestDeliverySecondOperationWaitsForTheFirstToSettle(t *testing.T) {
	f := newDeliveryOutboxFixture(t)
	env := f.environment(t, doutTenant, "inflight", "cell-0")
	first := deliveryRequest(doutTenant, env, uuid.NewString(), "a")
	f.record(t, doutTenant, first)

	second := deliveryRequest(doutTenant, env, uuid.NewString(), "b")
	if _, err := f.tryRecord(t, doutTenant, second); !errors.Is(err, ports.ErrDeliveryOperationInFlight) {
		t.Fatalf("second operation while the first is in flight: err = %v, want ErrDeliveryOperationInFlight", err)
	}
	if cmds := f.commands(t, doutTenant, env); len(cmds) != 1 {
		t.Fatalf("a refused operation left commands: %+v", cmds)
	}
	if err := f.trySettle(t, doutTenant, env, second.OperationID); !errors.Is(err, ports.ErrDeliveryOperationNotInFlight) {
		t.Fatalf("settling an operation that is not in flight: err = %v, want ErrDeliveryOperationNotInFlight", err)
	}
	f.settle(t, doutTenant, env, first.OperationID)
	if rev := f.record(t, doutTenant, second); rev.Revision != 2 || rev.Replayed {
		t.Fatalf("second operation after the first settled = %+v, want revision 2", rev)
	}
}

// A compensation replaces the operation in flight, and only that one: never an operation
// that settled, another operation, or a compensation (the model's CommitCancel).
func TestDeliveryCompensationReplacesOnlyTheOperationInFlight(t *testing.T) {
	f := newDeliveryOutboxFixture(t)
	env := f.environment(t, doutTenant, "compensate", "cell-0")

	settled := deliveryRequest(doutTenant, env, uuid.NewString(), "a")
	f.recordSettled(t, doutTenant, settled)
	for _, compensates := range []string{settled.OperationID, uuid.Nil.String()} {
		if _, err := f.tryRecord(t, doutTenant, compensationRequest(doutTenant, env, compensates, "x")); !errors.Is(err, ports.ErrDeliveryOperationNotInFlight) {
			t.Fatalf("compensating %s with nothing in flight: err = %v, want ErrDeliveryOperationNotInFlight", compensates, err)
		}
	}

	inflight := deliveryRequest(doutTenant, env, uuid.NewString(), "b")
	f.record(t, doutTenant, inflight)
	if _, err := f.tryRecord(t, doutTenant, compensationRequest(doutTenant, env, uuid.NewString(), "y")); !errors.Is(err, ports.ErrDeliveryOperationNotInFlight) {
		t.Fatalf("compensating another operation: err = %v, want ErrDeliveryOperationNotInFlight", err)
	}
	comp := compensationRequest(doutTenant, env, inflight.OperationID, "a")
	rev := f.record(t, doutTenant, comp)
	if rev.Revision != 3 || rev.OperationKind != ports.DeliveryOperationCompensation {
		t.Fatalf("compensation = %+v, want revision 3", rev)
	}
	cmds := f.commands(t, doutTenant, env)
	if len(cmds) != 3 || cmds[1].State != ports.DeliveryCommandSuperseded || cmds[2].State != ports.DeliveryCommandPending {
		t.Fatalf("commands = %+v, want revision 2 superseded and revision 3 pending", cmds)
	}
	if _, err := f.tryRecord(t, doutTenant, compensationRequest(doutTenant, env, comp.OperationID, "z")); !errors.Is(err, ports.ErrDeliveryOperationInFlight) {
		t.Fatalf("compensating a compensation: err = %v, want ErrDeliveryOperationInFlight", err)
	}
	if _, err := f.tryRecord(t, doutTenant, deliveryRequest(doutTenant, env, uuid.NewString(), "c")); !errors.Is(err, ports.ErrDeliveryOperationInFlight) {
		t.Fatalf("a new operation during a compensation: err = %v, want ErrDeliveryOperationInFlight", err)
	}
}

// Revisions of one environment are numbered one after the other, also when the second
// operation is recorded while the first one's transaction is still open.
func TestDeliveryRevisionsOfAnEnvironmentAreNumberedInOrder(t *testing.T) {
	f := newDeliveryOutboxFixture(t)
	env := f.environment(t, doutTenant, "order", "cell-0")
	ctx := asTenant(doutTenant)

	firstIn := deliveryRequest(doutTenant, env, uuid.NewString(), "a")
	first, firstPID := f.begin(t, doutTenant)
	if _, err := f.outbox.RecordRevision(ctx, first, firstIn); err != nil {
		t.Fatal(err)
	}
	if err := f.outbox.SettleOperation(ctx, first, doutTenant, env.UID, firstIn.OperationID); err != nil {
		t.Fatal(err)
	}
	second, secondPID := f.begin(t, doutTenant)
	done := make(chan struct{})
	var rev ports.DeliveryRevision
	var revErr error
	go func() {
		defer close(done)
		rev, revErr = f.outbox.RecordRevision(ctx, second, deliveryRequest(doutTenant, env, uuid.NewString(), "b"))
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
// hands the cell only the newest one (DeliveryProtocol WriteLatest), with its operation and
// snapshot.
func TestDeliveryNewRevisionSupersedesThePendingCommand(t *testing.T) {
	f := newDeliveryOutboxFixture(t)
	env := f.environment(t, doutTenant, "supersede", "cell-0")
	f.recordSettled(t, doutTenant, deliveryRequest(doutTenant, env, uuid.NewString(), "a"))
	newest := deliveryRequest(doutTenant, env, uuid.NewString(), "b")
	f.record(t, doutTenant, newest)

	cmds := f.commands(t, doutTenant, env)
	if len(cmds) != 2 || cmds[0].State != ports.DeliveryCommandSuperseded || cmds[1].State != ports.DeliveryCommandPending {
		t.Fatalf("commands = %+v, want revision 1 superseded and revision 2 pending", cmds)
	}
	got := f.claim(t, "cell-0")
	if len(got) != 1 || got[0].Revision != 2 {
		t.Fatalf("claimed %+v, want revision 2 only", got)
	}
	if got[0].OperationID != newest.OperationID || got[0].OperationKind != ports.DeliveryOperationDeploy {
		t.Fatalf("claimed operation %s (%s), want %s", got[0].OperationID, got[0].OperationKind, newest.OperationID)
	}
	if string(got[0].Snapshot) != "snapshot:b" || got[0].SnapshotDigest != store.SnapshotDigest([]byte("snapshot:b")) {
		t.Fatalf("claimed snapshot %q with digest %s", got[0].Snapshot, got[0].SnapshotDigest)
	}
}

// Supersession is scoped to the environment: another environment's pending command, in the
// same cell, stays pending.
func TestDeliverySupersessionStaysInsideTheEnvironment(t *testing.T) {
	f := newDeliveryOutboxFixture(t)
	env := f.environment(t, doutTenant, "scope-a", "cell-0")
	other := f.environment(t, doutTenant, "scope-b", "cell-0")
	f.record(t, doutTenant, deliveryRequest(doutTenant, other, uuid.NewString(), "o"))
	f.recordSettled(t, doutTenant, deliveryRequest(doutTenant, env, uuid.NewString(), "a"))
	f.record(t, doutTenant, deliveryRequest(doutTenant, env, uuid.NewString(), "b"))

	if cmds := f.commands(t, doutTenant, other); len(cmds) != 1 || cmds[0].State != ports.DeliveryCommandPending {
		t.Fatalf("another environment's command = %+v, want it still pending", cmds)
	}
}

// A command a newer revision superseded is never handed out again, and its claim loses its
// authority even before it expires: the revision a cell is given never goes back.
func TestDeliverySupersededCommandLosesItsClaim(t *testing.T) {
	for _, action := range []string{"defer", "fail"} {
		t.Run(action, func(t *testing.T) {
			f := newDeliveryOutboxFixture(t)
			env := f.environment(t, doutTenant, "lostclaim-"+action, "cell-0")
			first := deliveryRequest(doutTenant, env, uuid.NewString(), "a")
			f.record(t, doutTenant, first)
			held := f.claim(t, "cell-0")
			if len(held) != 1 || held[0].Revision != 1 {
				t.Fatalf("claimed %+v, want revision 1", held)
			}
			f.record(t, doutTenant, compensationRequest(doutTenant, env, first.OperationID, "b"))

			var err error
			if action == "defer" {
				err = f.dispatch.Defer(context.Background(), claimOf(held[0]), 0, "retry")
			} else {
				err = f.dispatch.Fail(context.Background(), claimOf(held[0]), "broken")
			}
			if !errors.Is(err, ports.ErrDeliveryClaimNotCurrent) {
				t.Fatalf("%s of a superseded command = %v, want ErrDeliveryClaimNotCurrent", action, err)
			}
			for _, c := range f.claim(t, "cell-0") {
				if c.Revision != 2 {
					t.Fatalf("claimed revision %d after revision 2 was recorded", c.Revision)
				}
			}
			if cmds := f.commands(t, doutTenant, env); cmds[0].State != ports.DeliveryCommandSuperseded {
				t.Fatalf("revision 1 state = %s, want superseded", cmds[0].State)
			}
		})
	}
}

// A claim is exclusive until it expires; then the same command is claimed again under a
// new identity, and the expired claim has no authority left, whether or not the command was
// claimed again (AckAttempt Claim and Expire).
func TestDeliveryClaimIsExclusiveUntilItExpires(t *testing.T) {
	f := newDeliveryOutboxFixture(t)
	env := f.environment(t, doutTenant, "lease", "cell-0")
	f.record(t, doutTenant, deliveryRequest(doutTenant, env, uuid.NewString(), "a"))

	first := f.claim(t, "cell-0")
	if len(first) != 1 {
		t.Fatalf("first claim = %+v", first)
	}
	if again := f.claim(t, "cell-0"); len(again) != 0 {
		t.Fatalf("a live claim was claimed again: %+v", again)
	}
	f.expire(t, first[0].ID)
	second := f.claim(t, "cell-0")
	if len(second) != 1 || second[0].ID != first[0].ID || second[0].ClaimID == first[0].ClaimID {
		t.Fatalf("second claim = %+v, want the same command under a new claim", second)
	}
	if second[0].Attempts != 2 || second[0].Revision != 1 {
		t.Fatalf("second claim attempts %d, revision %d", second[0].Attempts, second[0].Revision)
	}
	if err := f.dispatch.Fail(context.Background(), claimOf(first[0]), "late"); !errors.Is(err, ports.ErrDeliveryClaimNotCurrent) {
		t.Fatalf("fail under a replaced claim = %v, want ErrDeliveryClaimNotCurrent", err)
	}
	if err := f.dispatch.Defer(context.Background(), claimOf(first[0]), 0, "late"); !errors.Is(err, ports.ErrDeliveryClaimNotCurrent) {
		t.Fatalf("defer under a replaced claim = %v, want ErrDeliveryClaimNotCurrent", err)
	}
	if err := f.dispatch.Defer(context.Background(), claimOf(second[0]), 0, "retry"); err != nil {
		t.Fatalf("defer under the current claim: %v", err)
	}
}

// A claim found expired loses its identity for good: nothing that later reads the clock
// differently can make it current again.
func TestDeliveryExpiredClaimLosesItsIdentityForGood(t *testing.T) {
	for _, action := range []string{"defer", "fail"} {
		t.Run(action, func(t *testing.T) {
			f := newDeliveryOutboxFixture(t)
			env := f.environment(t, doutTenant, "drop-"+action, "cell-0")
			f.record(t, doutTenant, deliveryRequest(doutTenant, env, uuid.NewString(), "a"))
			held := f.claim(t, "cell-0")
			f.expire(t, held[0].ID)
			var err error
			if action == "defer" {
				err = f.dispatch.Defer(context.Background(), claimOf(held[0]), 0, "late")
			} else {
				err = f.dispatch.Fail(context.Background(), claimOf(held[0]), "late")
			}
			if !errors.Is(err, ports.ErrDeliveryClaimNotCurrent) {
				t.Fatalf("%s under an expired claim = %v, want ErrDeliveryClaimNotCurrent", action, err)
			}
			var claimID *string
			var state string
			if err := f.admin.QueryRow(context.Background(),
				`SELECT claim_id::text, state FROM delivery_commands WHERE id = $1`, held[0].ID).Scan(&claimID, &state); err != nil {
				t.Fatal(err)
			}
			if claimID != nil || state != string(ports.DeliveryCommandPending) {
				t.Fatalf("after an expired %s: claim %v, state %s; want no claim and pending", action, claimID, state)
			}
		})
	}
}

// A claim that expires while Defer or Fail waits for the command's row has no authority
// when the row is free: the expiry is read on the database's clock after the lock.
func TestDeliveryClaimThatExpiresWhileWaitingForTheRowHasNoAuthority(t *testing.T) {
	for _, action := range []string{"defer", "fail"} {
		t.Run(action, func(t *testing.T) {
			f := newDeliveryOutboxFixture(t)
			env := f.environment(t, doutTenant, "wait-"+action, "cell-0")
			f.record(t, doutTenant, deliveryRequest(doutTenant, env, uuid.NewString(), "a"))
			held, err := f.dispatch.Claim(context.Background(), "cell-0", 300*time.Millisecond, 1)
			if err != nil || len(held) != 1 {
				t.Fatalf("claim = %+v, %v", held, err)
			}

			holder, holderPID := f.beginWorker(t)
			if _, err := holder.Exec(context.Background(), `SELECT 1 FROM delivery_commands WHERE id = $1 FOR UPDATE`, held[0].ID); err != nil {
				t.Fatal(err)
			}
			waiterTx, waiterPID := f.beginWorker(t)
			waiter := &store.PostgresDeliveryOutbox{DB: &db.PgxTxAdapter{Tx: waiterTx}}
			done := make(chan struct{})
			var actErr error
			go func() {
				defer close(done)
				if action == "defer" {
					actErr = waiter.Defer(context.Background(), claimOf(held[0]), 0, "late")
				} else {
					actErr = waiter.Fail(context.Background(), claimOf(held[0]), "late")
				}
			}()
			waitBlockedBehind(t, f.worker, waiterPID, holderPID, done)
			// The barrier is the database's clock passing the claim's expiry, read by the
			// transaction that holds the row without changing it.
			for {
				var expired bool
				if err := holder.QueryRow(context.Background(),
					`SELECT clock_timestamp() > claim_expires_at FROM delivery_commands WHERE id = $1`, held[0].ID).Scan(&expired); err != nil {
					t.Fatal(err)
				}
				if expired {
					break
				}
			}
			if err := holder.Commit(context.Background()); err != nil {
				t.Fatal(err)
			}
			<-done
			if !errors.Is(actErr, ports.ErrDeliveryClaimNotCurrent) {
				t.Fatalf("%s under a claim that expired during the wait = %v, want ErrDeliveryClaimNotCurrent", action, actErr)
			}
		})
	}
}

// Two dispatchers claiming at once never share a command: the one that finds it held skips
// it at once, without waiting for the holder.
func TestDeliveryConcurrentDispatchersNeverShareACommand(t *testing.T) {
	f := newDeliveryOutboxFixture(t)
	env := f.environment(t, doutTenant, "dispatchers", "cell-0")
	f.record(t, doutTenant, deliveryRequest(doutTenant, env, uuid.NewString(), "a"))

	holder, holderPID := f.beginWorker(t)
	held, err := (&store.PostgresDeliveryOutbox{DB: &db.PgxTxAdapter{Tx: holder}}).Claim(context.Background(), "cell-0", doutLease, 10)
	if err != nil || len(held) != 1 {
		t.Fatalf("holder claim = %+v, %v", held, err)
	}
	other, otherPID := f.beginWorker(t)
	done := make(chan struct{})
	var got []ports.ClaimedDeliveryCommand
	var gotErr error
	go func() {
		defer close(done)
		got, gotErr = (&store.PostgresDeliveryOutbox{DB: &db.PgxTxAdapter{Tx: other}}).Claim(context.Background(), "cell-0", doutLease, 10)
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
	f.record(t, doutTenant, deliveryRequest(doutTenant, env, uuid.NewString(), "a"))

	if got := f.claim(t, "cell-1"); len(got) != 0 {
		t.Fatalf("cell-1 claimed cell-0's commands: %+v", got)
	}
	held := f.claim(t, "cell-0")
	if len(held) != 1 {
		t.Fatalf("cell-0 claim = %+v", held)
	}
	foreign := claimOf(held[0])
	foreign.CellID = "cell-1"
	if err := f.dispatch.Defer(context.Background(), foreign, 0, "x"); !errors.Is(err, ports.ErrDeliveryClaimNotCurrent) {
		t.Fatalf("cell-1 deferred cell-0's command: %v", err)
	}
	if err := f.dispatch.Fail(context.Background(), foreign, "x"); !errors.Is(err, ports.ErrDeliveryClaimNotCurrent) {
		t.Fatalf("cell-1 failed cell-0's command: %v", err)
	}
	if cmds := f.commands(t, doutTenant, env); cmds[0].State != ports.DeliveryCommandPending || cmds[0].LastError != "" {
		t.Fatalf("another cell's claim changed the command: %+v", cmds[0])
	}
}

// Defer and Fail act on the command their claim names, and on no other.
func TestDeliveryClaimActsOnlyOnItsCommand(t *testing.T) {
	f := newDeliveryOutboxFixture(t)
	a := f.environment(t, doutTenant, "ident-a", "cell-0")
	b := f.environment(t, doutTenant, "ident-b", "cell-0")
	f.record(t, doutTenant, deliveryRequest(doutTenant, a, uuid.NewString(), "a"))
	f.record(t, doutTenant, deliveryRequest(doutTenant, b, uuid.NewString(), "b"))
	held := f.claim(t, "cell-0")
	if len(held) != 2 {
		t.Fatalf("claimed %+v, want two commands", held)
	}
	crossed := ports.DeliveryClaim{CellID: "cell-0", CommandID: held[0].ID, ClaimID: held[1].ClaimID}
	if err := f.dispatch.Fail(context.Background(), crossed, "x"); !errors.Is(err, ports.ErrDeliveryClaimNotCurrent) {
		t.Fatalf("fail with another command's claim = %v, want ErrDeliveryClaimNotCurrent", err)
	}
	if err := f.dispatch.Defer(context.Background(), crossed, 0, "x"); !errors.Is(err, ports.ErrDeliveryClaimNotCurrent) {
		t.Fatalf("defer with another command's claim = %v, want ErrDeliveryClaimNotCurrent", err)
	}
	if err := f.dispatch.Fail(context.Background(), claimOf(held[0]), "x"); err != nil {
		t.Fatal(err)
	}
	for _, env := range []ports.DeliveryEnvironment{a, b} {
		for _, c := range f.commands(t, doutTenant, env) {
			want := ports.DeliveryCommandPending
			if c.ID == held[0].ID {
				want = ports.DeliveryCommandFailed
			}
			if c.State != want {
				t.Fatalf("command %s state = %s, want %s", c.ID, c.State, want)
			}
		}
	}
}

// A deferred command is not handed out before it is due.
func TestDeliveryDeferredCommandWaitsUntilDue(t *testing.T) {
	f := newDeliveryOutboxFixture(t)
	env := f.environment(t, doutTenant, "deferred", "cell-0")
	f.record(t, doutTenant, deliveryRequest(doutTenant, env, uuid.NewString(), "a"))
	held := f.claim(t, "cell-0")
	if err := f.dispatch.Defer(context.Background(), claimOf(held[0]), time.Hour, "cell API answered 503"); err != nil {
		t.Fatal(err)
	}
	if got := f.claim(t, "cell-0"); len(got) != 0 {
		t.Fatalf("claimed before it was due: %+v", got)
	}
	f.makeDue(t, held[0].ID)
	if got := f.claim(t, "cell-0"); len(got) != 1 || got[0].ID != held[0].ID {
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
	f.record(t, doutTenant, deliveryRequest(doutTenant, env, uuid.NewString(), "a"))
	held := f.claim(t, "cell-0")
	if err := f.dispatch.Fail(context.Background(), claimOf(held[0]), "the cell refused the snapshot"); err != nil {
		t.Fatal(err)
	}
	f.makeDue(t, held[0].ID)
	if got := f.claim(t, "cell-0"); len(got) != 0 {
		t.Fatalf("a failed command was claimed: %+v", got)
	}
	if cmds := f.commands(t, doutTenant, env); cmds[0].State != ports.DeliveryCommandFailed {
		t.Fatalf("state = %s, want failed", cmds[0].State)
	}
}

// A command whose claims keep expiring goes behind the others: with a batch of one, the
// cell's next claim takes the command that waited, not the one claimed before.
func TestDeliveryCommandWhoseClaimExpiredGoesBehindTheOthers(t *testing.T) {
	f := newDeliveryOutboxFixture(t)
	a := f.environment(t, doutTenant, "fair-a", "cell-0")
	b := f.environment(t, doutTenant, "fair-b", "cell-0")
	f.record(t, doutTenant, deliveryRequest(doutTenant, a, uuid.NewString(), "a"))
	f.record(t, doutTenant, deliveryRequest(doutTenant, b, uuid.NewString(), "b"))
	first := f.claimBatch(t, "cell-0", 1)
	if len(first) != 1 || first[0].EnvironmentUID != a.UID {
		t.Fatalf("first claim = %+v, want environment a", first)
	}
	f.expire(t, first[0].ID)
	second := f.claimBatch(t, "cell-0", 1)
	if len(second) != 1 || second[0].EnvironmentUID != b.UID {
		t.Fatalf("second claim = %+v, want environment b, which waited", second)
	}
}

// A claim never takes more than its batch, whatever plan the planner picks, and the next
// claim takes the next commands. The planner settings below force the plan that runs the
// batch's subquery once per joined row: a statement that picked its batch there, rather
// than once, would take one command per row.
func TestDeliveryClaimTakesAtMostItsBatch(t *testing.T) {
	f := newDeliveryOutboxFixture(t)
	for _, name := range []string{"batch-a", "batch-b", "batch-c", "batch-d"} {
		env := f.environment(t, doutTenant, name, "cell-0")
		f.record(t, doutTenant, deliveryRequest(doutTenant, env, uuid.NewString(), name))
	}
	claimRound := func() []ports.ClaimedDeliveryCommand {
		tx, _ := f.beginWorker(t)
		for _, setting := range []string{"enable_hashjoin", "enable_mergejoin", "enable_material", "enable_hashagg", "enable_sort"} {
			if _, err := tx.Exec(context.Background(), "SET LOCAL "+setting+" = off"); err != nil {
				t.Fatal(err)
			}
		}
		got, err := (&store.PostgresDeliveryOutbox{DB: &db.PgxTxAdapter{Tx: tx}}).Claim(context.Background(), "cell-0", doutLease, 1)
		if err != nil {
			t.Fatal(err)
		}
		if err := tx.Commit(context.Background()); err != nil {
			t.Fatal(err)
		}
		return got
	}
	seen := map[string]bool{}
	for round := 1; round <= 4; round++ {
		got := claimRound()
		if len(got) != 1 {
			t.Fatalf("claim %d with a batch of one took %d commands", round, len(got))
		}
		if seen[got[0].ID] {
			t.Fatalf("claim %d took command %s again", round, got[0].ID)
		}
		seen[got[0].ID] = true
	}
	if got := claimRound(); len(got) != 0 {
		t.Fatalf("a fifth claim took %+v", got)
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
		f.recordSettled(t, doutTenant, deliveryRequest(doutTenant, env, uuid.NewString(), "a"))

		claimTx, claimPID := f.beginWorker(t)
		held, err := (&store.PostgresDeliveryOutbox{DB: &db.PgxTxAdapter{Tx: claimTx}}).Claim(context.Background(), "cell-0", doutLease, 10)
		if err != nil || len(held) != 1 {
			t.Fatalf("claim = %+v, %v", held, err)
		}
		recTx, recPID := f.begin(t, doutTenant)
		done := make(chan struct{})
		var recErr error
		go func() {
			defer close(done)
			_, recErr = f.outbox.RecordRevision(asTenant(doutTenant), recTx, deliveryRequest(doutTenant, env, uuid.NewString(), "b"))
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
		if err := f.dispatch.Defer(context.Background(), claimOf(held[0]), 0, "x"); !errors.Is(err, ports.ErrDeliveryClaimNotCurrent) {
			t.Fatalf("defer of the superseded claim = %v", err)
		}
		if got := f.claim(t, "cell-0"); len(got) != 1 || got[0].Revision != 2 {
			t.Fatalf("claim after the revision = %+v, want revision 2", got)
		}
	})
	t.Run("revision first", func(t *testing.T) {
		f := newDeliveryOutboxFixture(t)
		env := f.environment(t, doutTenant, "revfirst", "cell-0")
		f.recordSettled(t, doutTenant, deliveryRequest(doutTenant, env, uuid.NewString(), "a"))

		recTx, _ := f.begin(t, doutTenant)
		if _, err := f.outbox.RecordRevision(asTenant(doutTenant), recTx, deliveryRequest(doutTenant, env, uuid.NewString(), "b")); err != nil {
			t.Fatal(err)
		}
		if got := f.claim(t, "cell-0"); len(got) != 0 {
			t.Fatalf("claimed %+v while a newer revision was being recorded", got)
		}
		if err := recTx.Tx.Commit(asTenant(doutTenant)); err != nil {
			t.Fatal(err)
		}
		if got := f.claim(t, "cell-0"); len(got) != 1 || got[0].Revision != 2 {
			t.Fatalf("claim after commit = %+v, want revision 2", got)
		}
	})
}

// A tenant cannot record a revision of another tenant's environment, whether the request
// names its own tenant or the other one, nor read its revisions or commands: the
// connection's tenant scope decides.
func TestDeliveryAnotherTenantsEnvironmentIsInvisible(t *testing.T) {
	f := newDeliveryOutboxFixture(t)
	env := f.environment(t, doutOther, "foreign", "cell-0")
	f.record(t, doutOther, deliveryRequest(doutOther, env, uuid.NewString(), "a"))
	for _, named := range []string{doutTenant, doutOther} {
		tx, _ := f.begin(t, doutTenant)
		in := deliveryRequest(named, env, uuid.NewString(), "b")
		if _, err := f.outbox.RecordRevision(asTenant(doutTenant), tx, in); !errors.Is(err, ports.ErrDeliveryEnvironmentNotFound) {
			t.Fatalf("request naming %s: err = %v, want ErrDeliveryEnvironmentNotFound", named, err)
		}
		_ = tx.Tx.Rollback(context.Background())
		cmds, err := f.outbox.CommandsOf(asTenant(doutTenant), named, env.UID)
		if err != nil || len(cmds) != 0 {
			t.Fatalf("commands of another tenant's environment, naming %s = %+v, %v", named, cmds, err)
		}
	}
	for _, table := range []string{"delivery_environments", "delivery_revisions", "delivery_commands"} {
		var n int
		if err := f.request.QueryRow(asTenant(doutTenant),
			fmt.Sprintf(`SELECT count(*) FROM %s WHERE environment_uid = $1`, table), env.UID).Scan(&n); err != nil {
			t.Fatal(err)
		}
		if n != 0 {
			t.Fatalf("tenant %s sees %d rows of %s in another tenant's environment", doutTenant, n, table)
		}
	}
}

// The serving roles can neither rewrite nor delete what the outbox recorded: revisions are
// immutable, an environment keeps its identity, tenant, placement and counters, and a
// command keeps what it delivers.
func TestDeliveryRecordsAreImmutableToTheServingRoles(t *testing.T) {
	f := newDeliveryOutboxFixture(t)
	env := f.environment(t, doutTenant, "immutable", "cell-0")
	f.record(t, doutTenant, deliveryRequest(doutTenant, env, uuid.NewString(), "a"))
	statements := []string{
		`UPDATE delivery_revisions SET snapshot = 'x' WHERE environment_uid = $1`,
		`UPDATE delivery_revisions SET operation_kind = 'scale' WHERE environment_uid = $1`,
		`DELETE FROM delivery_revisions WHERE environment_uid = $1`,
		`UPDATE delivery_environments SET placement_epoch = 9 WHERE environment_uid = $1`,
		`UPDATE delivery_environments SET cell_id = 'cell-1' WHERE environment_uid = $1`,
		`UPDATE delivery_environments SET tenant_id = 'tn-x' WHERE environment_uid = $1`,
		`UPDATE delivery_environments SET deleted_at = now() WHERE environment_uid = $1`,
		`DELETE FROM delivery_environments WHERE environment_uid = $1`,
		`UPDATE delivery_commands SET revision = 9 WHERE environment_uid = $1`,
		`UPDATE delivery_commands SET snapshot_digest = 'x' WHERE environment_uid = $1`,
		`UPDATE delivery_commands SET cell_id = 'cell-1' WHERE environment_uid = $1`,
		`DELETE FROM delivery_commands WHERE environment_uid = $1`,
	}
	roles := map[string]func(string) error{
		"loop_runtime_api": func(q string) error {
			_, err := f.request.Exec(asTenant(doutTenant), q, env.UID)
			return err
		},
		"loop_runtime_worker": func(q string) error {
			_, err := f.worker.Exec(context.Background(), q, env.UID)
			return err
		},
	}
	for role, exec := range roles {
		for _, q := range statements {
			if err := exec(q); err == nil || !strings.Contains(err.Error(), "permission denied") {
				t.Errorf("%s ran %q: %v, want permission denied", role, q, err)
			}
		}
	}
}

// A command carries its revision as recorded: its tenant, epoch, digest and, for an
// apply, its cell must be the revision's; a revision belongs to its environment's tenant.
func TestDeliveryCommandMustMatchItsRevision(t *testing.T) {
	f := newDeliveryOutboxFixture(t)
	env := f.environment(t, doutTenant, "match", "cell-0")
	foreign := f.environment(t, doutOther, "match", "cell-0")
	rev := f.record(t, doutTenant, deliveryRequest(doutTenant, env, uuid.NewString(), "a"))
	// A retirement of revision 1 to cell-1 is a valid command; each case changes one field.
	insert := func(args ...any) error {
		_, err := f.worker.Exec(context.Background(), `INSERT INTO delivery_commands
			(tenant_id, environment_uid, cell_id, placement_epoch, revision, revision_cell_id, kind, snapshot_digest, state, completed_at)
			VALUES ($1, $2, $3, $4, 1, $5, $6, $7, 'superseded', now())`, args...)
		return err
	}
	cases := map[string][]any{
		"another tenant":           {doutOther, env.UID, "cell-1", rev.PlacementEpoch, "cell-0", "retire", rev.SnapshotDigest},
		"another epoch":            {doutTenant, env.UID, "cell-1", rev.PlacementEpoch + 1, "cell-0", "retire", rev.SnapshotDigest},
		"another digest":           {doutTenant, env.UID, "cell-1", rev.PlacementEpoch, "cell-0", "retire", store.SnapshotDigest([]byte("other"))},
		"another revision cell":    {doutTenant, env.UID, "cell-1", rev.PlacementEpoch, "cell-1", "retire", rev.SnapshotDigest},
		"an apply to another cell": {doutTenant, env.UID, "cell-1", rev.PlacementEpoch, "cell-0", "apply", rev.SnapshotDigest},
	}
	for name, args := range cases {
		if err := insert(args...); err == nil || !(strings.Contains(err.Error(), "foreign key") || strings.Contains(err.Error(), "check constraint")) {
			t.Errorf("a command with %s was stored: %v", name, err)
		}
	}
	if err := insert(doutTenant, env.UID, "cell-1", rev.PlacementEpoch, "cell-0", "retire", rev.SnapshotDigest); err != nil {
		t.Fatalf("the valid retirement was refused: %v", err)
	}
	_, err := f.worker.Exec(context.Background(), `INSERT INTO delivery_revisions (environment_uid, revision, tenant_id,
		placement_epoch, cell_id, operation_id, operation_kind, request_digest, snapshot, snapshot_digest)
		VALUES ($1, 9, $2, 1, 'cell-0', gen_random_uuid(), 'deploy', $3, 'one', $4)`,
		foreign.UID, doutTenant, store.SnapshotDigest([]byte("r")), store.SnapshotDigest([]byte("one")))
	if err == nil || !strings.Contains(err.Error(), "foreign key") {
		t.Errorf("a revision of another tenant's environment was stored: %v", err)
	}
}

// The recorded digest is the digest of the recorded snapshot: the database refuses a pair
// that does not match.
func TestDeliveryRevisionDigestMatchesItsSnapshot(t *testing.T) {
	f := newDeliveryOutboxFixture(t)
	env := f.environment(t, doutTenant, "digest", "cell-0")
	_, err := f.worker.Exec(context.Background(), `INSERT INTO delivery_revisions (environment_uid, revision, tenant_id,
		placement_epoch, cell_id, operation_id, operation_kind, request_digest, snapshot, snapshot_digest)
		VALUES ($1, 1, $2, 1, 'cell-0', gen_random_uuid(), 'deploy', $3, 'one', $4)`,
		env.UID, doutTenant, store.SnapshotDigest([]byte("r")), store.SnapshotDigest([]byte("two")))
	if err == nil || !strings.Contains(err.Error(), "delivery_revisions_snapshot_digest") {
		t.Fatalf("a snapshot with another snapshot's digest was stored: %v", err)
	}
}

// An operation records one revision of its environment, whatever writes the outbox.
func TestDeliveryOperationRecordsOneRevision(t *testing.T) {
	f := newDeliveryOutboxFixture(t)
	env := f.environment(t, doutTenant, "oneop", "cell-0")
	in := deliveryRequest(doutTenant, env, uuid.NewString(), "a")
	f.record(t, doutTenant, in)
	_, err := f.worker.Exec(context.Background(), `INSERT INTO delivery_revisions (environment_uid, revision, tenant_id,
		placement_epoch, cell_id, operation_id, operation_kind, request_digest, snapshot, snapshot_digest)
		VALUES ($1, 2, $2, 1, 'cell-0', $3, 'deploy', $4, 'one', $5)`,
		env.UID, doutTenant, in.OperationID, in.RequestDigest, store.SnapshotDigest([]byte("one")))
	if err == nil || !strings.Contains(err.Error(), "delivery_revisions_operation") {
		t.Fatalf("a second revision of the same operation was stored: %v", err)
	}
}

// At most one command per environment and cell is pending, whatever writes the outbox.
func TestDeliveryAtMostOnePendingCommandPerEnvironmentAndCell(t *testing.T) {
	f := newDeliveryOutboxFixture(t)
	env := f.environment(t, doutTenant, "onepending", "cell-0")
	f.recordSettled(t, doutTenant, deliveryRequest(doutTenant, env, uuid.NewString(), "a"))
	f.record(t, doutTenant, deliveryRequest(doutTenant, env, uuid.NewString(), "b"))
	_, err := f.worker.Exec(context.Background(), `UPDATE delivery_commands SET state = 'pending', completed_at = NULL
		WHERE environment_uid = $1 AND revision = 1`, env.UID)
	if err == nil || !strings.Contains(err.Error(), "uq_delivery_commands_pending") {
		t.Fatalf("a second pending command for the same environment and cell was stored: %v", err)
	}
}

// Each kind the outbox carries records a revision whose claim reports that kind; deletion
// and moves, which need retirement commands, are refused and record nothing.
func TestDeliveryOperationKinds(t *testing.T) {
	f := newDeliveryOutboxFixture(t)
	env := f.environment(t, doutTenant, "kinds", "cell-0")
	for _, kind := range []ports.DeliveryOperationKind{ports.DeliveryOperationMove, ports.DeliveryOperationDelete} {
		in := deliveryRequest(doutTenant, env, uuid.NewString(), string(kind))
		in.OperationKind = kind
		if _, err := f.tryRecord(t, doutTenant, in); !errors.Is(err, ports.ErrDeliveryOperationNotSupported) {
			t.Fatalf("%s: err = %v, want ErrDeliveryOperationNotSupported", kind, err)
		}
	}
	if cmds := f.commands(t, doutTenant, env); len(cmds) != 0 {
		t.Fatalf("refused kinds left commands: %+v", cmds)
	}
	supported := []ports.DeliveryOperationKind{
		ports.DeliveryOperationDeploy, ports.DeliveryOperationRollback, ports.DeliveryOperationPromote,
		ports.DeliveryOperationScale, ports.DeliveryOperationDomain, ports.DeliveryOperationPause,
		ports.DeliveryOperationResume, ports.DeliveryOperationRemoveApp, ports.DeliveryOperationRunDefinition,
	}
	for _, kind := range supported {
		in := deliveryRequest(doutTenant, env, uuid.NewString(), string(kind))
		in.OperationKind = kind
		f.record(t, doutTenant, in)
		got := f.claim(t, "cell-0")
		if len(got) != 1 || got[0].OperationKind != kind || got[0].Kind != ports.DeliveryCommandApply {
			t.Fatalf("%s: claimed %+v", kind, got)
		}
		if err := f.dispatch.Fail(context.Background(), claimOf(got[0]), "done"); err != nil {
			t.Fatal(err)
		}
		f.settle(t, doutTenant, env, in.OperationID)
	}
	inflight := deliveryRequest(doutTenant, env, uuid.NewString(), "d")
	f.record(t, doutTenant, inflight)
	f.record(t, doutTenant, compensationRequest(doutTenant, env, inflight.OperationID, "c"))
	if got := f.claim(t, "cell-0"); len(got) != 1 || got[0].OperationKind != ports.DeliveryOperationCompensation {
		t.Fatalf("compensation: claimed %+v", got)
	}
}

// Requests the outbox cannot record are refused before any statement runs.
func TestDeliveryInvalidRequestsAreRefused(t *testing.T) {
	f := newDeliveryOutboxFixture(t)
	env := f.environment(t, doutTenant, "invalid", "cell-0")
	valid := func() ports.DeliveryRevisionRequest { return deliveryRequest(doutTenant, env, uuid.NewString(), "a") }
	cases := map[string]func(*ports.DeliveryRevisionRequest){
		"no tenant":                   func(in *ports.DeliveryRevisionRequest) { in.TenantID = "" },
		"environment not a UUID":      func(in *ports.DeliveryRevisionRequest) { in.EnvironmentUID = "env" },
		"operation not a UUID":        func(in *ports.DeliveryRevisionRequest) { in.OperationID = "op" },
		"unknown kind":                func(in *ports.DeliveryRevisionRequest) { in.OperationKind = "restart" },
		"digest not hex":              func(in *ports.DeliveryRevisionRequest) { in.RequestDigest = strings.Repeat("Z", 64) },
		"empty snapshot":              func(in *ports.DeliveryRevisionRequest) { in.Snapshot = nil },
		"compensation naming nothing": func(in *ports.DeliveryRevisionRequest) { in.OperationKind = ports.DeliveryOperationCompensation },
		"compensation of no UUID": func(in *ports.DeliveryRevisionRequest) {
			in.OperationKind, in.Compensates = ports.DeliveryOperationCompensation, "op"
		},
		"deploy naming an operation": func(in *ports.DeliveryRevisionRequest) { in.Compensates = uuid.NewString() },
	}
	// Refused by the outbox's own checks: neither by the database nor by the in-flight rule.
	var pgErr *pgconn.PgError
	for name, mutate := range cases {
		in := valid()
		mutate(&in)
		_, err := f.tryRecord(t, doutTenant, in)
		switch {
		case err == nil:
			t.Errorf("%s: recorded", name)
		case errors.As(err, &pgErr), errors.Is(err, ports.ErrDeliveryEnvironmentNotFound),
			errors.Is(err, ports.ErrDeliveryOperationInFlight), errors.Is(err, ports.ErrDeliveryOperationNotInFlight):
			t.Errorf("%s: refused past validation: %v", name, err)
		}
	}
	if cmds := f.commands(t, doutTenant, env); len(cmds) != 0 {
		t.Fatalf("invalid requests left commands: %+v", cmds)
	}
	if _, err := f.dispatch.Claim(context.Background(), "", doutLease, 1); err == nil {
		t.Error("claim without a cell")
	}
	if _, err := f.dispatch.Claim(context.Background(), "cell-0", 0, 1); err == nil {
		t.Error("claim without a lease")
	}
	if _, err := f.dispatch.Claim(context.Background(), "cell-0", doutLease, 0); err == nil {
		t.Error("claim of no commands")
	}
	unknown := ports.DeliveryClaim{CellID: "cell-0", CommandID: uuid.NewString(), ClaimID: uuid.NewString()}
	if err := f.dispatch.Defer(context.Background(), unknown, -time.Second, "x"); err == nil || errors.Is(err, ports.ErrDeliveryClaimNotCurrent) {
		t.Errorf("defer with a negative delay: %v", err)
	}
}

// An environment's name keeps its UUID: registering it again returns the live one, in the
// cell it was placed in, and another tenant's environment with the same name is another.
func TestDeliveryEnvironmentKeepsItsIdentity(t *testing.T) {
	f := newDeliveryOutboxFixture(t)
	first := f.environment(t, doutTenant, "identity", "cell-0")
	again := f.environment(t, doutTenant, "identity", "cell-1")
	if again.UID != first.UID || again.CellID != "cell-0" {
		t.Fatalf("registered again = %+v, want %+v", again, first)
	}
	other := f.environment(t, doutOther, "identity", "cell-1")
	if other.UID == first.UID {
		t.Fatal("another tenant's environment with the same name shares the UUID")
	}
}
