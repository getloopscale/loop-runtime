// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package integration

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/getloopscale/loop-runtime/api/internal/db"
	"github.com/getloopscale/loop-runtime/api/internal/db/generated"
	"github.com/getloopscale/loop-runtime/api/internal/db/store"
	"github.com/getloopscale/loop-runtime/api/internal/ports"
)

// The delivery outbox (migration 000092, #1094) against a real PostgreSQL, on the roles
// production uses: loop_runtime_api for requests and loop_runtime_worker for the cells'
// agents. The guards here are the ones formal/delivery/AckAttempt.tla and
// DeliveryProtocol.tla rely on: one operation in flight per environment (Deploy needs
// Idle); a claim has its own identity, only the current one acts, and a claim found expired
// never acts again (AckAttempt Claim, Expire); a cell is only handed the newest command
// recorded for it (DeliveryProtocol WriteLatest); a revision, its snapshot and its command
// commit together. The database holds the order of commands and counters whoever writes.
//
// Concurrency barriers are deterministic: a transaction held open on a known backend, and
// pg_blocking_pids to see the other one wait behind it. Leases run on the database's clock;
// a test that needs a claim expired or a command due moves those times into the past
// through the superuser fixture connection, which is never a role the outbox runs as.
//
// Without the role URLs the tests skip, as the rest of the package does on a machine with
// no database; LOOP_RUNTIME_RLS_AUDIT_REQUIRE=1, set by the integration job, makes that a
// failure (dsnOrSkip).
//
//	LOOP_RUNTIME_RLS_AUDIT_REQUIRE=1 \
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
	admin := poolFor(t, dsnOrSkip(t, "LOOP_RUNTIME_RLS_AUDIT_SUPERUSER_URL"))
	cleanup := func() {
		ctx := context.Background()
		tx, err := admin.Begin(ctx)
		if err != nil {
			t.Errorf("cleanup: %v", err)
			return
		}
		defer func() { _ = tx.Rollback(ctx) }()
		// The ACTIVE pointer only grows and refers to a revision, and every revision to its
		// environment: the superuser drops the tenants' rows with the triggers off, foreign
		// keys included, and every row of the two tenants goes.
		if _, err := tx.Exec(ctx, `SET LOCAL session_replication_role = replica`); err != nil {
			t.Errorf("cleanup: %v", err)
			return
		}
		for _, q := range []string{
			`DELETE FROM platform_events WHERE tenant_id IN ($1, $2) AND idempotency_key LIKE 'delivery/%'`,
			`DELETE FROM delivery_activation_effects WHERE tenant_id IN ($1, $2)`,
			`DELETE FROM sse_events WHERE build_id IN (SELECT id FROM builds WHERE tenant_id IN ($1, $2) AND id LIKE 'bld-dout-%')`,
			`DELETE FROM environment_targets WHERE tenant_id IN ($1, $2) AND correlation_id LIKE 'corr-bld-dout-%'`,
			`DELETE FROM delivery_certification_requests WHERE tenant_id IN ($1, $2)`,
			`DELETE FROM delivery_deletion_cells WHERE tenant_id IN ($1, $2)`,
			`DELETE FROM delivery_deletions WHERE tenant_id IN ($1, $2)`,
			`DELETE FROM delivery_operations WHERE tenant_id IN ($1, $2)`,
			`DELETE FROM delivery_retired_uids WHERE tenant_id IN ($1, $2)`,
			`DELETE FROM delivery_cell_states WHERE tenant_id IN ($1, $2)`,
			`DELETE FROM delivery_commands WHERE tenant_id IN ($1, $2)`,
			`DELETE FROM delivery_revisions WHERE tenant_id IN ($1, $2)`,
			`DELETE FROM delivery_environments WHERE tenant_id IN ($1, $2)`,
			`DELETE FROM releases WHERE tenant_id IN ($1, $2) AND build_id LIKE 'bld-dout-%'`,
			`DELETE FROM builds WHERE tenant_id IN ($1, $2) AND id LIKE 'bld-dout-%'`,
			`DELETE FROM projects WHERE tenant_id IN ($1, $2) AND id LIKE 'prj-dout-%'`,
		} {
			if _, err := tx.Exec(ctx, q, doutTenant, doutOther); err != nil {
				t.Errorf("cleanup %q: %v", q, err)
				return
			}
		}
		if err := tx.Commit(ctx); err != nil {
			t.Errorf("cleanup: %v", err)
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

	request, err := db.NewPool(context.Background(), dsnOrSkip(t, "LOOP_RUNTIME_API_DATABASE_URL"), db.PoolConfig{
		MaxConns: 4, HealthCheckPeriod: time.Minute, MaxConnLifetime: time.Hour, MaxConnIdleTime: time.Hour,
		ConnectTimeout: 10 * time.Second, StatementTimeout: "30000", TenantScoped: true,
	})
	if err != nil {
		t.Fatalf("open request pool: %v", err)
	}
	t.Cleanup(request.Close)
	requireCurrentUser(t, request.Pool, "loop_runtime_api")
	worker := poolFor(t, dsnOrSkip(t, "LOOP_RUNTIME_WORKER_DATABASE_URL"))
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
		Snapshot:      snapshotOf("snapshot:" + content),
	}
}

// claimInTx runs the outbox's claim statement inside tx, which the test holds open: the
// outbox itself only claims in a transaction it commits, so this is how a test sees a
// dispatcher in the middle of its claim.
func claimInTx(t *testing.T, tx pgx.Tx, cell string, lease time.Duration, batch int32) []ports.ClaimedDeliveryCommand {
	t.Helper()
	rows, err := generated.New().ClaimDeliveryCommands(context.Background(), tx, generated.ClaimDeliveryCommandsParams{
		LeaseSeconds: lease.Seconds(), CellID: cell, Batch: batch,
	})
	if err != nil {
		t.Fatalf("claim in a held transaction: %v", err)
	}
	out := make([]ports.ClaimedDeliveryCommand, 0, len(rows))
	for _, r := range rows {
		c := ports.ClaimedDeliveryCommand{ClaimID: uuidText(r.ClaimID)}
		c.ID, c.CellID, c.Revision = uuidText(r.ID), r.CellID, r.Revision
		out = append(out, c)
	}
	return out
}

func uuidText(u pgtype.UUID) string {
	v, err := u.Value()
	if err != nil || v == nil {
		return ""
	}
	return v.(string)
}

// waitAnyBlockedBehind returns once some backend waits for a lock the holder has, for a
// waiter that runs on a pool whose backend the test does not know, and fails the test if
// done closes first.
func waitAnyBlockedBehind(t *testing.T, pool *pgxpool.Pool, holder int32, done <-chan struct{}) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	for {
		select {
		case <-done:
			t.Fatalf("the waiter finished without waiting for backend %d", holder)
		default:
		}
		var blocked bool
		if err := pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_stat_activity WHERE $1::int = ANY(pg_blocking_pids(pid)))`, holder).Scan(&blocked); err != nil {
			t.Fatalf("pg_blocking_pids behind %d: %v", holder, err)
		}
		if blocked {
			return
		}
	}
}

// claimIDOf reads the command's current claim, "" when it has none.
func (f deliveryOutboxFixture) claimIDOf(t *testing.T, commandID string) string {
	t.Helper()
	var claimID *string
	if err := f.admin.QueryRow(context.Background(), `SELECT claim_id::text FROM delivery_commands WHERE id = $1`, commandID).Scan(&claimID); err != nil {
		t.Fatal(err)
	}
	if claimID == nil {
		return ""
	}
	return *claimID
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

// beginAdmin opens a superuser transaction, the only connection in the test that can lock
// a row outside the outbox's functions, and returns it with its backend PID.
func (f deliveryOutboxFixture) beginAdmin(t *testing.T) (pgx.Tx, int32) {
	t.Helper()
	tx, err := f.admin.BeginTx(context.Background(), pgx.TxOptions{})
	if err != nil {
		t.Fatalf("begin admin: %v", err)
	}
	t.Cleanup(func() { _ = tx.Rollback(context.Background()) })
	var pid int32
	if err := tx.QueryRow(context.Background(), `SELECT pg_backend_pid()`).Scan(&pid); err != nil {
		t.Fatalf("backend pid: %v", err)
	}
	return tx, pid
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

// trySettle settles the operation on the worker, the only serving role that settles one
// (000113 took it from the request role), in a transaction of its own.
func (f deliveryOutboxFixture) trySettle(t *testing.T, tenant string, env ports.DeliveryEnvironment, operationID string) error {
	t.Helper()
	raw, err := f.worker.BeginTx(context.Background(), pgx.TxOptions{})
	if err != nil {
		t.Fatalf("begin the worker's transaction: %v", err)
	}
	t.Cleanup(func() { _ = raw.Rollback(context.Background()) })
	tx := &db.PgxTxAdapter{Tx: raw}
	if err := f.dispatch.SettleOperation(asTenant(tenant), tx, tenant, env.UID, operationID); err != nil {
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

// Revisions of one environment are numbered one after the other, also when the second
// operation is recorded while the first one's transaction is still open.
func TestDeliveryRevisionsOfAnEnvironmentAreNumberedInOrder(t *testing.T) {
	f := newDeliveryOutboxFixture(t)
	env := f.environment(t, doutTenant, "order", "cell-0")
	ctx := asTenant(doutTenant)

	firstIn := deliveryRequest(doutTenant, env, uuid.NewString(), "a")
	first, firstPID := f.beginSettler(t)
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
	if want := snapshotOf("snapshot:b"); string(got[0].Snapshot) != string(want) || got[0].SnapshotDigest != store.SnapshotDigest(want) {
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
			f.settle(t, doutTenant, env, first.OperationID)
			f.record(t, doutTenant, deliveryRequest(doutTenant, env, uuid.NewString(), "b"))
			if got := f.claimIDOf(t, held[0].ID); got != "" {
				t.Fatalf("the superseded command keeps claim %s", got)
			}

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
			bystander := f.environment(t, doutTenant, "drop-by-"+action, "cell-0")
			f.record(t, doutTenant, deliveryRequest(doutTenant, env, uuid.NewString(), "a"))
			held := f.claimBatch(t, "cell-0", 1)
			f.record(t, doutTenant, deliveryRequest(doutTenant, bystander, uuid.NewString(), "b"))
			other := f.claimBatch(t, "cell-0", 1)
			if len(held) != 1 || len(other) != 1 || other[0].ID == held[0].ID {
				t.Fatalf("claims = %+v and %+v, want two commands", held, other)
			}
			f.expire(t, held[0].ID)
			f.expire(t, other[0].ID)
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
			if got := f.claimIDOf(t, other[0].ID); got != other[0].ClaimID {
				t.Fatalf("dropping one claim dropped another command's claim: %q, want %s", got, other[0].ClaimID)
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
			held, err := f.dispatch.Claim(context.Background(), "cell-0", 3*time.Second, 1)
			if err != nil || len(held) != 1 {
				t.Fatalf("claim = %+v, %v", held, err)
			}

			holder, holderPID := f.beginAdmin(t)
			if _, err := holder.Exec(context.Background(), `SELECT 1 FROM delivery_commands WHERE id = $1 FOR UPDATE`, held[0].ID); err != nil {
				t.Fatal(err)
			}
			done := make(chan struct{})
			var actErr error
			go func() {
				defer close(done)
				if action == "defer" {
					actErr = f.dispatch.Defer(context.Background(), claimOf(held[0]), 0, "late")
				} else {
					actErr = f.dispatch.Fail(context.Background(), claimOf(held[0]), "late")
				}
			}()
			waitAnyBlockedBehind(t, f.worker, holderPID, done)
			// The claim was current when the waiter asked for the row. The barrier is then
			// the database's clock passing the claim's expiry, read by the holder, which
			// never changes the row: the waiter must judge the claim after the lock.
			var current bool
			if err := holder.QueryRow(context.Background(),
				`SELECT claim_expires_at > clock_timestamp() FROM delivery_commands WHERE id = $1`, held[0].ID).Scan(&current); err != nil || !current {
				t.Fatalf("precondition: the claim was not current while the waiter waited (%v, %v)", current, err)
			}
			for current {
				if err := holder.QueryRow(context.Background(),
					`SELECT claim_expires_at > clock_timestamp() FROM delivery_commands WHERE id = $1`, held[0].ID).Scan(&current); err != nil {
					t.Fatal(err)
				}
			}
			if err := holder.Commit(context.Background()); err != nil {
				t.Fatal(err)
			}
			<-done
			if !errors.Is(actErr, ports.ErrDeliveryClaimNotCurrent) {
				t.Fatalf("%s under a claim that expired during the wait = %v, want ErrDeliveryClaimNotCurrent", action, actErr)
			}
			if got := f.claimIDOf(t, held[0].ID); got != "" {
				t.Fatalf("the expired claim was not dropped: %s", got)
			}
		})
	}
}

// Defer, Fail and Claim act only in a transaction the outbox commits itself: a caller's
// transaction could roll back a dropped claim, and a clock that reads earlier would then
// make it current again (AckAttempt Expire is never undone).
func TestDeliveryClaimsAreActedOnOnlyInTheOutboxsOwnTransaction(t *testing.T) {
	f := newDeliveryOutboxFixture(t)
	env := f.environment(t, doutTenant, "own-tx", "cell-0")
	f.record(t, doutTenant, deliveryRequest(doutTenant, env, uuid.NewString(), "a"))
	held := f.claim(t, "cell-0")
	f.expire(t, held[0].ID)

	tx, _ := f.beginWorker(t)
	inTx := &store.PostgresDeliveryOutbox{DB: &db.PgxTxAdapter{Tx: tx}}
	for name, act := range map[string]func() error{
		"claim": func() error { _, err := inTx.Claim(context.Background(), "cell-0", doutLease, 1); return err },
		"defer": func() error { return inTx.Defer(context.Background(), claimOf(held[0]), 0, "x") },
		"fail":  func() error { return inTx.Fail(context.Background(), claimOf(held[0]), "x") },
	} {
		err := act()
		if err == nil || errors.Is(err, ports.ErrDeliveryClaimNotCurrent) || !strings.Contains(err.Error(), "only on the worker pool") {
			t.Errorf("%s in a caller's transaction = %v, want a refusal", name, err)
		}
	}
	_ = tx.Rollback(context.Background())

	// On the pool, the expired claim is dropped and the drop survives: moving the clock
	// back does not make it current.
	if err := f.dispatch.Fail(context.Background(), claimOf(held[0]), "late"); !errors.Is(err, ports.ErrDeliveryClaimNotCurrent) {
		t.Fatalf("fail under the expired claim = %v", err)
	}
	if _, err := f.admin.Exec(context.Background(),
		`UPDATE delivery_commands SET claim_expires_at = clock_timestamp() + interval '1 hour' WHERE id = $1 AND claim_id IS NOT NULL`, held[0].ID); err != nil {
		t.Fatal(err)
	}
	if err := f.dispatch.Fail(context.Background(), claimOf(held[0]), "late"); !errors.Is(err, ports.ErrDeliveryClaimNotCurrent) {
		t.Fatalf("fail after the clock went back = %v, want ErrDeliveryClaimNotCurrent", err)
	}
	if c := f.commands(t, doutTenant, env)[0]; c.State != ports.DeliveryCommandPending {
		t.Fatalf("the dropped claim failed the command: %s", c.State)
	}
}

// Two dispatchers claiming at once never share a command: the one that finds it held skips
// it at once, without waiting for the holder.
func TestDeliveryConcurrentDispatchersNeverShareACommand(t *testing.T) {
	f := newDeliveryOutboxFixture(t)
	env := f.environment(t, doutTenant, "dispatchers", "cell-0")
	f.record(t, doutTenant, deliveryRequest(doutTenant, env, uuid.NewString(), "a"))

	holder, holderPID := f.beginWorker(t)
	if held := claimInTx(t, holder, "cell-0", doutLease, 10); len(held) != 1 {
		t.Fatalf("holder claim = %+v", held)
	}
	other, otherPID := f.beginWorker(t)
	done := make(chan struct{})
	var got []ports.ClaimedDeliveryCommand
	var gotErr error
	go func() {
		defer close(done)
		var rows []generated.ClaimDeliveryCommandsRow
		rows, gotErr = generated.New().ClaimDeliveryCommands(context.Background(), other, generated.ClaimDeliveryCommandsParams{
			LeaseSeconds: doutLease.Seconds(), CellID: "cell-0", Batch: 10,
		})
		for range rows {
			got = append(got, ports.ClaimedDeliveryCommand{})
		}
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
	for _, name := range []string{"ident-a", "ident-b", "ident-c"} {
		env := f.environment(t, doutTenant, name, "cell-0")
		f.record(t, doutTenant, deliveryRequest(doutTenant, env, uuid.NewString(), name))
	}
	held := f.claim(t, "cell-0")
	if len(held) != 3 {
		t.Fatalf("claimed %+v, want three commands", held)
	}
	crossed := ports.DeliveryClaim{CellID: "cell-0", CommandID: held[0].ID, ClaimID: held[1].ClaimID}
	if err := f.dispatch.Fail(context.Background(), crossed, "x"); !errors.Is(err, ports.ErrDeliveryClaimNotCurrent) {
		t.Fatalf("fail with another command's claim = %v, want ErrDeliveryClaimNotCurrent", err)
	}
	if err := f.dispatch.Defer(context.Background(), crossed, 0, "x"); !errors.Is(err, ports.ErrDeliveryClaimNotCurrent) {
		t.Fatalf("defer with another command's claim = %v, want ErrDeliveryClaimNotCurrent", err)
	}
	if err := f.dispatch.Defer(context.Background(), claimOf(held[1]), time.Hour, "later"); err != nil {
		t.Fatal(err)
	}
	for _, other := range []ports.ClaimedDeliveryCommand{held[0], held[2]} {
		if got := f.claimIDOf(t, other.ID); got != other.ClaimID {
			t.Fatalf("deferring one command took another's claim: %q, want %s", got, other.ClaimID)
		}
	}
	if err := f.dispatch.Fail(context.Background(), claimOf(held[0]), "x"); err != nil {
		t.Fatal(err)
	}
	var state string
	if err := f.admin.QueryRow(context.Background(), `SELECT state FROM delivery_commands WHERE id = $1`, held[2].ID).Scan(&state); err != nil {
		t.Fatal(err)
	}
	if state != string(ports.DeliveryCommandPending) || f.claimIDOf(t, held[2].ID) != held[2].ClaimID {
		t.Fatalf("failing one command changed another: %s, claim %q", state, f.claimIDOf(t, held[2].ID))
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
	f.makeDue(t, held[0].ID) // due, so only its state keeps it from being claimed again
	if err := f.dispatch.Fail(context.Background(), claimOf(held[0]), "the cell refused the snapshot"); err != nil {
		t.Fatal(err)
	}
	if got := f.claimIDOf(t, held[0].ID); got != "" {
		t.Fatalf("the failed command keeps claim %s", got)
	}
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
		got := claimInTx(t, tx, "cell-0", doutLease, 1)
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
		held := claimInTx(t, claimTx, "cell-0", doutLease, 10)
		if len(held) != 1 {
			t.Fatalf("claim = %+v", held)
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

// The serving roles write nothing directly: they read the rows their policies show and
// reach the tables only through the functions granted to them. The request role cannot
// call the functions that act under a claim, and no serving role calls the claim judge on
// its own.
func TestDeliveryServingRolesWriteOnlyThroughTheFunctions(t *testing.T) {
	f := newDeliveryOutboxFixture(t)
	env := f.environment(t, doutTenant, "functions-only", "cell-0")
	rev := f.record(t, doutTenant, deliveryRequest(doutTenant, env, uuid.NewString(), "a"))
	statements := []string{
		`INSERT INTO delivery_environments (tenant_id, project_id, environment, cell_id) SELECT tenant_id, 'p', 'direct', cell_id FROM delivery_environments WHERE environment_uid = $1`,
		`UPDATE delivery_environments SET last_revision = last_revision + 1 WHERE environment_uid = $1`,
		`UPDATE delivery_environments SET inflight_operation_id = NULL, inflight_operation_kind = NULL WHERE environment_uid = $1`,
		`DELETE FROM delivery_environments WHERE environment_uid = $1`,
		`INSERT INTO delivery_revisions SELECT environment_uid, revision + 1, tenant_id, placement_epoch, cell_id, gen_random_uuid(), operation_kind, request_digest, snapshot, snapshot_digest, now() FROM delivery_revisions WHERE environment_uid = $1`,
		`UPDATE delivery_revisions SET snapshot = 'x' WHERE environment_uid = $1`,
		`DELETE FROM delivery_revisions WHERE environment_uid = $1`,
		`INSERT INTO delivery_commands (tenant_id, environment_uid, cell_id, placement_epoch, revision, revision_cell_id, kind, snapshot_digest, claim_id, claim_expires_at) SELECT tenant_id, environment_uid, 'cell-1', placement_epoch, revision, cell_id, 'retire', snapshot_digest, gen_random_uuid(), now() + interval '1 hour' FROM delivery_revisions WHERE environment_uid = $1`,
		`UPDATE delivery_commands SET state = 'failed' WHERE environment_uid = $1`,
		`UPDATE delivery_commands SET completed_at = now() WHERE environment_uid = $1`,
		`UPDATE delivery_commands SET next_attempt_at = now() WHERE environment_uid = $1`,
		`UPDATE delivery_commands SET claim_id = gen_random_uuid(), claim_expires_at = now() + interval '1 hour' WHERE environment_uid = $1`,
		`DELETE FROM delivery_commands WHERE environment_uid = $1`,
		`SELECT 1 FROM delivery_commands WHERE environment_uid = $1 FOR UPDATE`,
	}
	roles := map[string]func(string, ...any) error{
		"loop_runtime_api": func(q string, args ...any) error {
			_, err := f.request.Exec(asTenant(doutTenant), q, args...)
			return err
		},
		"loop_runtime_worker": func(q string, args ...any) error {
			_, err := f.worker.Exec(context.Background(), q, args...)
			return err
		},
	}
	for role, exec := range roles {
		for _, q := range statements {
			if err := exec(q, env.UID); err == nil || !strings.Contains(err.Error(), "permission denied") {
				t.Errorf("%s ran %q: %v, want permission denied", role, q, err)
			}
		}
		// Refused at the function itself, not only by the table privileges it would run under.
		if err := exec(`SELECT delivery_current_claim('cell-0', gen_random_uuid(), gen_random_uuid())`); err == nil || !strings.Contains(err.Error(), "permission denied for function delivery_current_claim") {
			t.Errorf("%s judged a claim on its own: %v, want permission denied for the function", role, err)
		}
	}
	for _, q := range []string{
		`SELECT * FROM delivery_claim_commands('cell-0', 30, 10)`,
		`SELECT delivery_defer_command('cell-0', gen_random_uuid(), gen_random_uuid(), 0, 'x')`,
		`SELECT delivery_fail_command('cell-0', gen_random_uuid(), gen_random_uuid(), 'x')`,
	} {
		if err := roles["loop_runtime_api"](q); err == nil || !strings.Contains(err.Error(), "permission denied") {
			t.Errorf("loop_runtime_api ran %q: %v, want permission denied", q, err)
		}
	}
	if got := f.commands(t, doutTenant, env); len(got) != 1 || got[0].State != ports.DeliveryCommandPending || got[0].Revision != rev.Revision {
		t.Fatalf("commands after the refused writes = %+v", got)
	}
}

// The functions hold their own rules whatever arguments a serving role passes: a direct
// call cannot record a kind the outbox does not carry, claim without a lease or batch, or
// defer with a negative delay.
func TestDeliveryFunctionsRefuseWhatTheOutboxRefuses(t *testing.T) {
	f := newDeliveryOutboxFixture(t)
	env := f.environment(t, doutTenant, "direct-call", "cell-0")
	for _, kind := range []string{"compensation", "move", "delete", "restart"} {
		// Each kind in a transaction of its own that rolls back, so no kind decides another.
		tx, _ := f.begin(t, doutTenant)
		_, err := tx.Tx.Exec(asTenant(doutTenant), `SELECT * FROM delivery_record_revision($1, $2, gen_random_uuid(), $3, $4, 'x'::bytea)`,
			doutTenant, env.UID, kind, store.SnapshotDigest([]byte("r")))
		_ = tx.Tx.Rollback(context.Background())
		if err == nil || !strings.Contains(err.Error(), "LD005") {
			t.Errorf("a direct call recorded a %s: %v, want LD005", kind, err)
		}
	}
	for name, q := range map[string]string{
		"no lease":       `SELECT * FROM delivery_claim_commands('cell-0', 0, 1)`,
		"no batch":       `SELECT * FROM delivery_claim_commands('cell-0', 30, 0)`,
		"negative delay": `SELECT delivery_defer_command('cell-0', gen_random_uuid(), gen_random_uuid(), -1, 'x')`,
	} {
		if _, err := f.worker.Exec(context.Background(), q); err == nil || !strings.Contains(err.Error(), "LD006") {
			t.Errorf("a direct call with %s: %v, want LD006", name, err)
		}
	}
	if got := f.commands(t, doutTenant, env); len(got) != 0 {
		t.Fatalf("refused calls left commands: %+v", got)
	}
}

// execAsOwnerRolledBack runs one statement as the superuser in a transaction of its own
// that rolls back, so no attempt in a list decides the next one.
func (f deliveryOutboxFixture) execAsOwnerRolledBack(t *testing.T, q string, args ...any) error {
	t.Helper()
	tx, err := f.admin.Begin(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	_, err = tx.Exec(context.Background(), q, args...)
	return err
}

// deliveryTenantRows is one fingerprint of every outbox row of the tenant, read as the
// superuser: equal fingerprints mean no row changed.
func (f deliveryOutboxFixture) deliveryTenantRows(t *testing.T, tenant string) string {
	t.Helper()
	var sum string
	if err := f.admin.QueryRow(context.Background(), `SELECT md5(coalesce(string_agg(x, ',' ORDER BY x), ''))
		FROM (SELECT e::text AS x FROM delivery_environments e WHERE tenant_id = $1
		      UNION ALL SELECT r::text FROM delivery_revisions r WHERE tenant_id = $1
		      UNION ALL SELECT c::text FROM delivery_commands c WHERE tenant_id = $1
		      UNION ALL SELECT s::text FROM delivery_cell_states s WHERE tenant_id = $1
		      UNION ALL SELECT u::text FROM delivery_retired_uids u WHERE tenant_id = $1) rows`, tenant).Scan(&sum); err != nil {
		t.Fatal(err)
	}
	return sum
}

// Every function the serving roles may call refuses a NULL in any argument before it reads
// anything: in SQL a comparison with NULL is neither true nor false, so a rule that only
// refuses on true would let it through.
func TestDeliveryFunctionsRefuseNullArguments(t *testing.T) {
	f := newDeliveryOutboxFixture(t)
	env := f.environment(t, doutTenant, "null-args", "cell-0")
	op := uuid.NewString()
	f.record(t, doutTenant, deliveryRequest(doutTenant, env, op, "a"))
	held := f.claim(t, "cell-0")
	if len(held) != 1 {
		t.Fatalf("claimed %+v, want one command", held)
	}
	lit := func(v string) string { return "'" + v + "'" }
	type arg struct{ value, sqlType string }
	calls := []struct {
		function string
		args     []arg
	}{
		{"delivery_register_environment", []arg{{lit(doutTenant), "text"}, {lit("p-null"), "text"}, {lit("null-args"), "text"}, {lit("cell-0"), "text"}}},
		{"delivery_record_revision", []arg{{lit(doutTenant), "text"}, {lit(env.UID), "uuid"}, {lit(op), "uuid"}, {lit("deploy"), "text"},
			{lit(store.SnapshotDigest([]byte("a"))), "text"}, {"'a'::bytea", "bytea"}}},
		{"delivery_settle_operation", []arg{{lit(doutTenant), "text"}, {lit(env.UID), "uuid"}, {lit(op), "uuid"}}},
		{"delivery_claim_commands", []arg{{lit("cell-0"), "text"}, {"30", "float8"}, {"1", "integer"}}},
		{"delivery_defer_command", []arg{{lit("cell-0"), "text"}, {lit(held[0].ID), "uuid"}, {lit(held[0].ClaimID), "uuid"}, {"0", "float8"}, {lit("x"), "text"}}},
		{"delivery_fail_command", []arg{{lit("cell-0"), "text"}, {lit(held[0].ID), "uuid"}, {lit(held[0].ClaimID), "uuid"}, {lit("x"), "text"}}},
	}
	before := f.deliveryTenantRows(t, doutTenant)
	for _, c := range calls {
		for i := range c.args {
			parts := make([]string, len(c.args))
			for j, a := range c.args {
				parts[j] = a.value + "::" + a.sqlType
				if j == i {
					parts[j] = "NULL::" + a.sqlType
				}
			}
			q := "SELECT * FROM " + c.function + "(" + strings.Join(parts, ", ") + ")"
			if _, err := f.worker.Exec(context.Background(), q); err == nil || !strings.Contains(err.Error(), "takes no NULL argument (SQLSTATE LD006)") {
				t.Errorf("%s with argument %d NULL: %v, want LD006", c.function, i+1, err)
			}
		}
	}
	if after := f.deliveryTenantRows(t, doutTenant); after != before {
		t.Fatal("a call with a NULL argument changed the outbox")
	}
	if got := f.claimIDOf(t, held[0].ID); got != held[0].ClaimID {
		t.Fatalf("claim = %q after the refused calls, want %s", got, held[0].ClaimID)
	}
}

// A command that holds no claim, given back or with its expired claim dropped, is not acted
// on by a NULL claim: the functions refuse it, and the claim judge fails closed whatever
// reaches it.
func TestDeliveryNullClaimHasNoAuthority(t *testing.T) {
	f := newDeliveryOutboxFixture(t)
	for _, name := range []string{"null-claim-a", "null-claim-b"} {
		env := f.environment(t, doutTenant, name, "cell-0")
		f.record(t, doutTenant, deliveryRequest(doutTenant, env, uuid.NewString(), name))
	}
	held := f.claimBatch(t, "cell-0", 1)
	if len(held) != 1 {
		t.Fatalf("claimed %+v, want one command", held)
	}
	if err := f.dispatch.Defer(context.Background(), claimOf(held[0]), 3600, "later"); err != nil {
		t.Fatal(err)
	}
	fresh := f.claimBatch(t, "cell-0", 1)
	if len(fresh) != 1 || fresh[0].ID == held[0].ID {
		t.Fatalf("claimed %+v, want the command never claimed", fresh)
	}
	f.expire(t, fresh[0].ID)
	if err := f.dispatch.Defer(context.Background(), claimOf(fresh[0]), 0, "x"); !errors.Is(err, ports.ErrDeliveryClaimNotCurrent) {
		t.Fatalf("defer under an expired claim = %v, want ErrDeliveryClaimNotCurrent", err)
	}
	for _, id := range []string{held[0].ID, fresh[0].ID} {
		if f.claimIDOf(t, id) != "" {
			t.Fatalf("command %s holds a claim, want none", id)
		}
		before := f.deliveryTenantRows(t, doutTenant)
		var judged *string
		if err := f.admin.QueryRow(context.Background(), `SELECT (delivery_current_claim('cell-0', $1, NULL)).id::text`, id).Scan(&judged); err != nil {
			t.Fatal(err)
		}
		if judged != nil {
			t.Errorf("the claim judge took a NULL claim as the current claim of command %s", id)
		}
		for _, q := range []string{
			`SELECT delivery_defer_command('cell-0', $1, NULL, 0, 'x')`,
			`SELECT delivery_fail_command('cell-0', $1, NULL, 'x')`,
		} {
			if _, err := f.worker.Exec(context.Background(), q, id); err == nil || !strings.Contains(err.Error(), "LD006") {
				t.Errorf("%q on command %s: %v, want LD006", q, id, err)
			}
		}
		if after := f.deliveryTenantRows(t, doutTenant); after != before {
			t.Errorf("a NULL claim changed the outbox through command %s", id)
		}
	}
}

// An operation sent again without its request digest is refused, not recognised.
func TestDeliveryReplayWithoutItsDigestIsRefused(t *testing.T) {
	f := newDeliveryOutboxFixture(t)
	env := f.environment(t, doutTenant, "replay-null", "cell-0")
	op := uuid.NewString()
	f.record(t, doutTenant, deliveryRequest(doutTenant, env, op, "a"))
	before := f.deliveryTenantRows(t, doutTenant)
	_, err := f.request.Exec(asTenant(doutTenant), `SELECT * FROM delivery_record_revision($1, $2, $3, 'deploy', NULL, 'a'::bytea)`,
		doutTenant, env.UID, op)
	if err == nil || !strings.Contains(err.Error(), "LD006") {
		t.Fatalf("replay without a digest: %v, want LD006", err)
	}
	if after := f.deliveryTenantRows(t, doutTenant); after != before {
		t.Fatal("a replay without a digest changed the outbox")
	}
}

// A claim is never replaced while it is current, even when its command is due: the claim
// statement takes only a command with no claim or an expired one.
func TestDeliveryCurrentClaimIsNeverReplaced(t *testing.T) {
	f := newDeliveryOutboxFixture(t)
	env := f.environment(t, doutTenant, "current-claim", "cell-0")
	f.record(t, doutTenant, deliveryRequest(doutTenant, env, uuid.NewString(), "a"))
	held := f.claim(t, "cell-0")
	f.makeDue(t, held[0].ID)
	if again := f.claim(t, "cell-0"); len(again) != 0 {
		t.Fatalf("a current claim was replaced: %+v", again)
	}
	if err := f.dispatch.Defer(context.Background(), claimOf(held[0]), 0, "retry"); err != nil {
		t.Fatalf("defer under the current claim: %v", err)
	}
}

// A command that left pending holding its claim (an acknowledgement keeps the claim it
// ended under) answers Defer and Fail as any claim that is not current, and keeps it.
func TestDeliveryFinishedCommandAnswersItsClaimAsNotCurrent(t *testing.T) {
	for _, expired := range []bool{false, true} {
		t.Run(fmt.Sprintf("expired=%v", expired), func(t *testing.T) {
			f := newDeliveryOutboxFixture(t)
			env := f.environment(t, doutTenant, fmt.Sprintf("finished-claim-%v", expired), "cell-0")
			f.record(t, doutTenant, deliveryRequest(doutTenant, env, uuid.NewString(), "a"))
			held := f.claim(t, "cell-0")
			if expired {
				f.expire(t, held[0].ID)
			}
			if _, err := f.admin.Exec(context.Background(),
				`UPDATE delivery_commands SET state = 'acknowledged', completed_at = now(),
					acked_resource_uid = 'uid-1', acked_generation = 1,
					acked_snapshot_digest = snapshot_digest WHERE id = $1`, held[0].ID); err != nil {
				t.Fatal(err)
			}
			if err := f.dispatch.Defer(context.Background(), claimOf(held[0]), 0, "x"); !errors.Is(err, ports.ErrDeliveryClaimNotCurrent) {
				t.Errorf("defer of an acknowledged command = %v, want ErrDeliveryClaimNotCurrent", err)
			}
			if err := f.dispatch.Fail(context.Background(), claimOf(held[0]), "x"); !errors.Is(err, ports.ErrDeliveryClaimNotCurrent) {
				t.Errorf("fail of an acknowledged command = %v, want ErrDeliveryClaimNotCurrent", err)
			}
			if got := f.claimIDOf(t, held[0].ID); got != held[0].ClaimID {
				t.Fatalf("the acknowledged command's claim became %q, want %s", got, held[0].ClaimID)
			}
		})
	}
}

// No identity the outbox hands out or takes is the nil UUID, whoever writes.
func TestDeliveryIdentitiesAreNeverTheNilUUID(t *testing.T) {
	f := newDeliveryOutboxFixture(t)
	env := f.environment(t, doutTenant, "nil-uuid", "cell-0")
	f.record(t, doutTenant, deliveryRequest(doutTenant, env, uuid.NewString(), "a"))
	nilID := uuid.Nil.String()
	for name, q := range map[string]string{
		"environment": `INSERT INTO delivery_environments (environment_uid, tenant_id, project_id, environment, cell_id) VALUES ($1, 'tn-dout-a', 'p-nil', 'nil', 'cell-0')`,
		"operation": `INSERT INTO delivery_revisions SELECT environment_uid, 7, tenant_id, placement_epoch, cell_id, $1, operation_kind, request_digest, snapshot, snapshot_digest, now()
			FROM delivery_revisions WHERE environment_uid = '` + env.UID + `'`,
		"command": `INSERT INTO delivery_commands (id, tenant_id, environment_uid, cell_id, placement_epoch, revision, revision_cell_id, kind, snapshot_digest, state, completed_at)
			SELECT $1, tenant_id, environment_uid, 'cell-1', placement_epoch, revision, cell_id, 'retire', snapshot_digest, 'superseded', now()
			FROM delivery_revisions WHERE environment_uid = '` + env.UID + `'`,
		"claim": `UPDATE delivery_commands SET claim_id = $1, claim_expires_at = now() WHERE environment_uid = '` + env.UID + `'`,
	} {
		if _, err := f.admin.Exec(context.Background(), q, nilID); err == nil || !strings.Contains(err.Error(), "check constraint") {
			t.Errorf("a nil %s ID was stored: %v", name, err)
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
	// Each case runs in a transaction of its own that rolls back, so one case's row never
	// decides another's.
	insert := func(args ...any) error {
		tx, err := f.admin.Begin(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx.Rollback(context.Background()) }()
		_, err = tx.Exec(context.Background(), `INSERT INTO delivery_commands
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
	_, err := f.admin.Exec(context.Background(), `INSERT INTO delivery_revisions (environment_uid, revision, tenant_id,
		placement_epoch, cell_id, operation_id, operation_kind, request_digest, snapshot, snapshot_digest)
		VALUES ($1, 9, $2, 1, 'cell-0', gen_random_uuid(), 'deploy', $3, '{}', $4)`,
		foreign.UID, doutTenant, store.SnapshotDigest([]byte("r")), store.SnapshotDigest([]byte("{}")))
	if err == nil || !strings.Contains(err.Error(), "foreign key") {
		t.Errorf("a revision of another tenant's environment was stored: %v", err)
	}
}

// The recorded digest is the digest of the recorded snapshot: the database refuses a pair
// that does not match.
func TestDeliveryRevisionDigestMatchesItsSnapshot(t *testing.T) {
	f := newDeliveryOutboxFixture(t)
	env := f.environment(t, doutTenant, "digest", "cell-0")
	_, err := f.admin.Exec(context.Background(), `INSERT INTO delivery_revisions (environment_uid, revision, tenant_id,
		placement_epoch, cell_id, operation_id, operation_kind, request_digest, snapshot, snapshot_digest)
		VALUES ($1, 1, $2, 1, 'cell-0', gen_random_uuid(), 'deploy', $3, '{}', $4)`,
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
	_, err := f.admin.Exec(context.Background(), `INSERT INTO delivery_revisions (environment_uid, revision, tenant_id,
		placement_epoch, cell_id, operation_id, operation_kind, request_digest, snapshot, snapshot_digest)
		VALUES ($1, 2, $2, 1, 'cell-0', $3, 'deploy', $4, '{}', $5)`,
		env.UID, doutTenant, in.OperationID, in.RequestDigest, store.SnapshotDigest([]byte("{}")))
	if err == nil || !strings.Contains(err.Error(), "delivery_revisions_operation") {
		t.Fatalf("a second revision of the same operation was stored: %v", err)
	}
}

// At most one command per environment and cell is pending, whatever writes the outbox.
func TestDeliveryAtMostOnePendingCommandPerEnvironmentAndCell(t *testing.T) {
	f := newDeliveryOutboxFixture(t)
	env := f.environment(t, doutTenant, "onepending", "cell-0")
	f.record(t, doutTenant, deliveryRequest(doutTenant, env, uuid.NewString(), "a"))
	f.insertRevision(t, env, 2)
	_, err := f.admin.Exec(context.Background(), `INSERT INTO delivery_commands
		(tenant_id, environment_uid, cell_id, placement_epoch, revision, revision_cell_id, kind, snapshot_digest)
		VALUES ($1, $2, 'cell-0', 1, 2, 'cell-0', 'apply', encode(sha256(convert_to('{"roots": []}', 'UTF8')), 'hex'))`, doutTenant, env.UID)
	if err == nil || !strings.Contains(err.Error(), "uq_delivery_commands_pending") {
		t.Fatalf("a second pending command for the same environment and cell was stored: %v", err)
	}
}

// insertRevision writes revision n of the environment directly, as the trusted owner can.
func (f deliveryOutboxFixture) insertRevision(t *testing.T, env ports.DeliveryEnvironment, n int64) {
	t.Helper()
	if _, err := f.admin.Exec(context.Background(), `INSERT INTO delivery_revisions
		(environment_uid, revision, tenant_id, placement_epoch, cell_id, operation_id, operation_kind,
		 request_digest, snapshot, snapshot_digest)
		VALUES ($1, $2, $3, 1, 'cell-0', gen_random_uuid(), 'deploy', encode(sha256('r'::bytea), 'hex'),
		 convert_to('{"roots": []}', 'UTF8'), encode(sha256(convert_to('{"roots": []}', 'UTF8')), 'hex'))`, env.UID, n, env.TenantID); err != nil {
		t.Fatalf("insert revision %d: %v", n, err)
	}
}

// A command that left pending never changes again, even for the owner: a superseded command
// whose successor failed cannot be put back in the queue, where its old claim would be
// current again.
func TestDeliveryCommandThatLeftPendingNeverChangesAgain(t *testing.T) {
	f := newDeliveryOutboxFixture(t)
	env := f.environment(t, doutTenant, "terminal", "cell-0")
	first := deliveryRequest(doutTenant, env, uuid.NewString(), "a")
	f.record(t, doutTenant, first)
	old := f.claim(t, "cell-0")[0]
	f.makeDue(t, old.ID)
	f.settle(t, doutTenant, env, first.OperationID)
	f.record(t, doutTenant, deliveryRequest(doutTenant, env, uuid.NewString(), "b"))
	newer := f.claim(t, "cell-0")[0]
	f.makeDue(t, newer.ID)
	if err := f.dispatch.Fail(context.Background(), claimOf(newer), "broken"); err != nil {
		t.Fatal(err)
	}

	// The serving roles cannot write the table at all; the trigger holds even the owner.
	for _, id := range []string{old.ID, newer.ID} {
		err := f.execAsOwnerRolledBack(t, `UPDATE delivery_commands SET state = 'pending', completed_at = NULL WHERE id = $1`, id)
		if err == nil || !strings.Contains(err.Error(), "never changes again") {
			t.Errorf("the owner reopened command %s: %v", id, err)
		}
	}
	if err := f.dispatch.Defer(context.Background(), claimOf(old), 0, "x"); !errors.Is(err, ports.ErrDeliveryClaimNotCurrent) {
		t.Fatalf("the superseded command's claim = %v, want ErrDeliveryClaimNotCurrent", err)
	}
	if got := f.claim(t, "cell-0"); len(got) != 0 {
		t.Fatalf("claimed %+v after every command left pending", got)
	}
}

// A command keeps its identity and key, and its attempts only grow, even for the owner.
func TestDeliveryCommandKeepsItsKeyAndCountsAttemptsUp(t *testing.T) {
	f := newDeliveryOutboxFixture(t)
	env := f.environment(t, doutTenant, "command-key", "cell-0")
	f.record(t, doutTenant, deliveryRequest(doutTenant, env, uuid.NewString(), "a"))
	f.claim(t, "cell-0")
	for q, want := range map[string]string{
		`UPDATE delivery_commands SET revision = 7 WHERE environment_uid = $1`:            "keeps its identity and key",
		`UPDATE delivery_commands SET cell_id = 'cell-1' WHERE environment_uid = $1`:      "keeps its identity and key",
		`UPDATE delivery_commands SET kind = 'retire' WHERE environment_uid = $1`:         "keeps its identity and key",
		`UPDATE delivery_commands SET attempts = attempts - 1 WHERE environment_uid = $1`: "attempts only grow",
	} {
		if err := f.execAsOwnerRolledBack(t, q, env.UID); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: %v, want %q", q, err, want)
		}
	}
}

// An environment's revision counter and placement epoch only grow, even for the owner: a new
// revision is always newer than every one recorded before it.
func TestDeliveryEnvironmentCountersOnlyGrow(t *testing.T) {
	f := newDeliveryOutboxFixture(t)
	env := f.environment(t, doutTenant, "counters", "cell-0")
	f.recordSettled(t, doutTenant, deliveryRequest(doutTenant, env, uuid.NewString(), "a"))
	if err := f.execAsOwnerRolledBack(t, `UPDATE delivery_environments SET last_revision = last_revision - 1 WHERE environment_uid = $1`, env.UID); err == nil || !strings.Contains(err.Error(), "revision counter only grows") {
		t.Errorf("the owner counted the revisions down: %v", err)
	}
	if _, err := f.admin.Exec(context.Background(), `UPDATE delivery_environments SET placement_epoch = 2 WHERE environment_uid = $1`, env.UID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.admin.Exec(context.Background(), `UPDATE delivery_environments SET placement_epoch = 1 WHERE environment_uid = $1`, env.UID); err == nil || !strings.Contains(err.Error(), "placement epoch only grows") {
		t.Errorf("the placement epoch went back: %v", err)
	}
}

// A new revision supersedes only an older pending command: one with a newer key, however
// it got there, stays pending, and the new revision is refused on the one-pending index.
func TestDeliveryNewRevisionNeverSupersedesANewerCommand(t *testing.T) {
	f := newDeliveryOutboxFixture(t)
	env := f.environment(t, doutTenant, "newer-pending", "cell-0")
	f.insertRevision(t, env, 10)
	if _, err := f.admin.Exec(context.Background(), `INSERT INTO delivery_commands
		(tenant_id, environment_uid, cell_id, placement_epoch, revision, revision_cell_id, kind, snapshot_digest)
		VALUES ($1, $2, 'cell-0', 1, 10, 'cell-0', 'apply', encode(sha256(convert_to('{"roots": []}', 'UTF8')), 'hex'))`, doutTenant, env.UID); err != nil {
		t.Fatal(err)
	}
	_, err := f.tryRecord(t, doutTenant, deliveryRequest(doutTenant, env, uuid.NewString(), "a"))
	if err == nil || !strings.Contains(err.Error(), "uq_delivery_commands_pending") {
		t.Fatalf("recording revision 1 under a pending revision 10 = %v, want the one-pending index", err)
	}
	cmds := f.commands(t, doutTenant, env)
	if len(cmds) != 1 || cmds[0].Revision != 10 || cmds[0].State != ports.DeliveryCommandPending {
		t.Fatalf("commands = %+v, want revision 10 still pending", cmds)
	}
}

// A claim expires exactly when its command is due again: both are one reading of the
// database's clock.
func TestDeliveryClaimExpiresWhenItsCommandIsDueAgain(t *testing.T) {
	f := newDeliveryOutboxFixture(t)
	env := f.environment(t, doutTenant, "one-clock", "cell-0")
	f.record(t, doutTenant, deliveryRequest(doutTenant, env, uuid.NewString(), "a"))
	held := f.claim(t, "cell-0")
	var same bool
	if err := f.admin.QueryRow(context.Background(),
		`SELECT claim_expires_at = next_attempt_at FROM delivery_commands WHERE id = $1`, held[0].ID).Scan(&same); err != nil {
		t.Fatal(err)
	}
	if !same {
		t.Fatal("the claim's expiry and the command's next attempt are two readings of the clock")
	}
}

// At most one live environment per tenant, project and name, whoever writes; a deleted
// one keeps its row and a new live one can take the name.
func TestDeliveryAtMostOneLiveEnvironmentPerName(t *testing.T) {
	f := newDeliveryOutboxFixture(t)
	insert := func() error {
		_, err := f.admin.Exec(context.Background(), `INSERT INTO delivery_environments (tenant_id, project_id, environment, cell_id)
			VALUES ($1, 'p-live', 'live', 'cell-0')`, doutTenant)
		return err
	}
	if err := insert(); err != nil {
		t.Fatal(err)
	}
	if err := insert(); err == nil || !strings.Contains(err.Error(), "uq_delivery_environments_live") {
		t.Fatalf("a second live environment with the same name: %v", err)
	}
	if _, err := f.admin.Exec(context.Background(), `UPDATE delivery_environments SET deleted_at = now()
		WHERE tenant_id = $1 AND project_id = 'p-live'`, doutTenant); err != nil {
		t.Fatal(err)
	}
	if err := insert(); err != nil {
		t.Fatalf("a live environment after the deleted one: %v", err)
	}
}

// Row security binds the tables' owner too: the migration role connected with a tenant
// sees no other tenant's rows.
func TestDeliveryOwnerSeesOnlyItsTenant(t *testing.T) {
	f := newDeliveryOutboxFixture(t)
	env := f.environment(t, doutTenant, "owner", "cell-0")
	f.record(t, doutTenant, deliveryRequest(doutTenant, env, uuid.NewString(), "a"))
	owner := poolFor(t, dsnOrSkip(t, "DATABASE_URL"))
	var owns bool
	if err := owner.QueryRow(context.Background(),
		`SELECT pg_get_userbyid(relowner) = current_user FROM pg_class WHERE relname = 'delivery_commands'`).Scan(&owns); err != nil || !owns {
		t.Fatalf("DATABASE_URL must connect as the owner of the delivery tables (owns = %v, %v)", owns, err)
	}
	for _, table := range []string{"delivery_environments", "delivery_revisions", "delivery_commands"} {
		tx, err := owner.Begin(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		var n int
		if _, err := tx.Exec(context.Background(), `SELECT set_config('app.tenant_id', $1, true)`, doutOther); err != nil {
			t.Fatal(err)
		}
		if err := tx.QueryRow(context.Background(), `SELECT count(*) FROM `+table+` WHERE environment_uid = $1`, env.UID).Scan(&n); err != nil {
			t.Fatal(err)
		}
		_ = tx.Rollback(context.Background())
		if n != 0 {
			t.Errorf("the owner, as %s, sees %d rows of %s", doutOther, n, table)
		}
	}
}

// Each kind the outbox carries records a revision whose claim reports that kind; deletion
// and moves, which need retirement commands, are refused and record nothing.
func TestDeliveryOperationKinds(t *testing.T) {
	f := newDeliveryOutboxFixture(t)
	env := f.environment(t, doutTenant, "kinds", "cell-0")
	// A compensation must restore what was ACTIVE before the operation it cancels; until
	// activation is recorded the outbox refuses it rather than deliver what the caller sent.
	for _, kind := range []ports.DeliveryOperationKind{ports.DeliveryOperationMove, ports.DeliveryOperationDelete, ports.DeliveryOperationCompensation} {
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
}

// Requests the outbox cannot record are refused before any statement runs.
func TestDeliveryInvalidRequestsAreRefused(t *testing.T) {
	f := newDeliveryOutboxFixture(t)
	env := f.environment(t, doutTenant, "invalid", "cell-0")
	valid := func() ports.DeliveryRevisionRequest { return deliveryRequest(doutTenant, env, uuid.NewString(), "a") }
	cases := map[string]func(*ports.DeliveryRevisionRequest){
		"no tenant":              func(in *ports.DeliveryRevisionRequest) { in.TenantID = "" },
		"environment not a UUID": func(in *ports.DeliveryRevisionRequest) { in.EnvironmentUID = "env" },
		"operation not a UUID":   func(in *ports.DeliveryRevisionRequest) { in.OperationID = "op" },
		"unknown kind":           func(in *ports.DeliveryRevisionRequest) { in.OperationKind = "restart" },
		"digest not hex":         func(in *ports.DeliveryRevisionRequest) { in.RequestDigest = strings.Repeat("Z", 64) },
		"empty snapshot":         func(in *ports.DeliveryRevisionRequest) { in.Snapshot = nil },
		"environment with another separator": func(in *ports.DeliveryRevisionRequest) {
			in.EnvironmentUID = strings.ReplaceAll(in.EnvironmentUID, "-", "x")
		},
		"environment without separators": func(in *ports.DeliveryRevisionRequest) {
			in.EnvironmentUID = strings.ReplaceAll(in.EnvironmentUID, "-", "")
		},
		"environment in upper case": func(in *ports.DeliveryRevisionRequest) { in.EnvironmentUID = strings.ToUpper(in.EnvironmentUID) },
		"nil operation":             func(in *ports.DeliveryRevisionRequest) { in.OperationID = uuid.Nil.String() },
		"operation in braces":       func(in *ports.DeliveryRevisionRequest) { in.OperationID = "{" + in.OperationID + "}" },
	}
	// Refused by the outbox's own checks, before any statement: the transaction they are
	// given is already closed, so a request that reached the database fails on it.
	var pgErr *pgconn.PgError
	for name, mutate := range cases {
		in := valid()
		mutate(&in)
		tx, _ := f.begin(t, doutTenant)
		if err := tx.Tx.Rollback(context.Background()); err != nil {
			t.Fatal(err)
		}
		_, err := f.outbox.RecordRevision(asTenant(doutTenant), tx, in)
		switch {
		case err == nil:
			t.Errorf("%s: recorded", name)
		case errors.Is(err, pgx.ErrTxClosed):
			t.Errorf("%s: refused past validation, it reached the database: %v", name, err)
		}
	}
	if cmds := f.commands(t, doutTenant, env); len(cmds) != 0 {
		t.Fatalf("invalid requests left commands: %+v", cmds)
	}
	for name, c := range map[string]struct {
		cell  string
		lease time.Duration
		batch int32
		want  string
	}{
		"no cell":  {"", doutLease, 1, "needs a cell"},
		"no lease": {"cell-0", 0, 1, "positive lease"},
		"no batch": {"cell-0", doutLease, 0, "positive batch"},
	} {
		if _, err := f.dispatch.Claim(context.Background(), c.cell, c.lease, c.batch); err == nil || errors.As(err, &pgErr) || !strings.Contains(err.Error(), c.want) {
			t.Errorf("claim with %s: %v, want the outbox's %q", name, err, c.want)
		}
	}
	unknown := ports.DeliveryClaim{CellID: "cell-0", CommandID: uuid.NewString(), ClaimID: uuid.NewString()}
	if err := f.dispatch.Defer(context.Background(), unknown, -time.Second, "x"); !errors.Is(err, ports.ErrDeliveryInvalidRequest) || errors.As(err, &pgErr) || !strings.Contains(err.Error(), "negative retry delay") {
		t.Errorf("defer with a negative delay: %v, want the outbox's refusal", err)
	}
	for name, mutate := range map[string]func(*ports.DeliveryClaim){
		"command with another separator": func(c *ports.DeliveryClaim) { c.CommandID = strings.ReplaceAll(c.CommandID, "-", "_") },
		"claim without separators":       func(c *ports.DeliveryClaim) { c.ClaimID = strings.ReplaceAll(c.ClaimID, "-", "") },
		"nil claim":                      func(c *ports.DeliveryClaim) { c.ClaimID = uuid.Nil.String() },
	} {
		c := unknown
		mutate(&c)
		if err := f.dispatch.Fail(context.Background(), c, "x"); !errors.Is(err, ports.ErrDeliveryInvalidRequest) || !strings.Contains(err.Error(), "canonical") {
			t.Errorf("fail with a %s: %v, want a refusal of the ID", name, err)
		}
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

// The worker role runs the outbox's whole write path with the privileges it is granted:
// registering an environment, recording and superseding revisions, and settling them, as
// the platform's own operations do across tenants. Each call runs in a transaction of its
// own, as every worker call does (migration 000098).
func TestDeliveryWorkerRoleRecordsAndSettles(t *testing.T) {
	f := newDeliveryOutboxFixture(t)
	env, err := f.dispatch.RegisterEnvironment(context.Background(), doutTenant, "p-worker", "worker", "cell-0")
	if err != nil {
		t.Fatal(err)
	}
	for _, content := range []string{"a", "b"} {
		in := deliveryRequest(doutTenant, env, uuid.NewString(), content)
		for step, call := range []func(*db.PgxTxAdapter) error{
			func(tx *db.PgxTxAdapter) error {
				_, err := f.dispatch.RecordRevision(context.Background(), tx, in)
				return err
			},
			func(tx *db.PgxTxAdapter) error {
				return f.dispatch.SettleOperation(context.Background(), tx, doutTenant, env.UID, in.OperationID)
			},
		} {
			tx, err := f.worker.Begin(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			if err := call(&db.PgxTxAdapter{Tx: tx}); err != nil {
				_ = tx.Rollback(context.Background())
				t.Fatalf("step %d of %s on the worker role: %v", step, content, err)
			}
			if err := tx.Commit(context.Background()); err != nil {
				t.Fatal(err)
			}
		}
	}
	cmds := f.commands(t, doutTenant, env)
	if len(cmds) != 2 || cmds[0].State != ports.DeliveryCommandSuperseded || cmds[1].State != ports.DeliveryCommandPending {
		t.Fatalf("commands = %+v, want revision 1 superseded and revision 2 pending", cmds)
	}
	// Across tenants, the request still names the environment's own tenant.
	tx, err := f.worker.Begin(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	if _, err := f.dispatch.RecordRevision(context.Background(), &db.PgxTxAdapter{Tx: tx}, deliveryRequest(doutOther, env, uuid.NewString(), "c")); !errors.Is(err, ports.ErrDeliveryEnvironmentNotFound) {
		t.Fatalf("the worker recorded naming another tenant: %v, want ErrDeliveryEnvironmentNotFound", err)
	}
}

// A revision of a deleted environment is refused: its counters stay as they were.
func TestDeliveryDeletedEnvironmentTakesNoRevision(t *testing.T) {
	f := newDeliveryOutboxFixture(t)
	env := f.environment(t, doutTenant, "deleted", "cell-0")
	if _, err := f.admin.Exec(context.Background(), `UPDATE delivery_environments SET deleted_at = now() WHERE environment_uid = $1`, env.UID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.tryRecord(t, doutTenant, deliveryRequest(doutTenant, env, uuid.NewString(), "a")); !errors.Is(err, ports.ErrDeliveryEnvironmentNotFound) {
		t.Fatalf("revision of a deleted environment: err = %v, want ErrDeliveryEnvironmentNotFound", err)
	}
	if cmds := f.commands(t, doutTenant, env); len(cmds) != 0 {
		t.Fatalf("a deleted environment got commands: %+v", cmds)
	}
}

// A new revision supersedes the pending command of its own cell only: a retirement
// pending in the cell the environment left stays pending.
func TestDeliverySupersessionStaysInsideTheCell(t *testing.T) {
	f := newDeliveryOutboxFixture(t)
	env := f.environment(t, doutTenant, "cell-scope", "cell-0")
	rev := f.recordSettled(t, doutTenant, deliveryRequest(doutTenant, env, uuid.NewString(), "a"))
	if _, err := f.admin.Exec(context.Background(), `INSERT INTO delivery_commands
		(tenant_id, environment_uid, cell_id, placement_epoch, revision, revision_cell_id, kind, snapshot_digest)
		VALUES ($1, $2, 'cell-1', $3, 1, 'cell-0', 'retire', $4)`, doutTenant, env.UID, rev.PlacementEpoch, rev.SnapshotDigest); err != nil {
		t.Fatal(err)
	}
	f.record(t, doutTenant, deliveryRequest(doutTenant, env, uuid.NewString(), "b"))
	for _, c := range f.commands(t, doutTenant, env) {
		if c.CellID == "cell-1" && c.State != ports.DeliveryCommandPending {
			t.Fatalf("the retirement in cell-1 is %s after a revision for cell-0", c.State)
		}
	}
}

// A new revision leaves commands that already finished as they are.
func TestDeliveryNewRevisionLeavesFinishedCommandsAlone(t *testing.T) {
	f := newDeliveryOutboxFixture(t)
	env := f.environment(t, doutTenant, "finished", "cell-0")
	first := deliveryRequest(doutTenant, env, uuid.NewString(), "a")
	f.record(t, doutTenant, first)
	if err := f.dispatch.Fail(context.Background(), claimOf(f.claim(t, "cell-0")[0]), "the cell refused it"); err != nil {
		t.Fatal(err)
	}
	f.settle(t, doutTenant, env, first.OperationID)
	f.record(t, doutTenant, deliveryRequest(doutTenant, env, uuid.NewString(), "b"))
	cmds := f.commands(t, doutTenant, env)
	if cmds[0].State != ports.DeliveryCommandFailed || cmds[0].LastError != "the cell refused it" {
		t.Fatalf("the failed command became %+v", cmds[0])
	}
}
