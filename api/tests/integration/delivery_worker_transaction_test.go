// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package integration

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/getloopscale/loop-runtime/api/internal/db"
	"github.com/getloopscale/loop-runtime/api/internal/db/generated"
	"github.com/getloopscale/loop-runtime/api/internal/ports"
)

// The worker role runs each delivery function in a transaction of its own: a transaction
// that already wrote or locked a row (it holds a transaction ID) is refused with LD007
// before the function locks anything (migration 000098). A worker that held a command or
// a cell state and then asked for the environment's row could close a cycle with a new
// revision, which locks that row and then waits for the command. The request role records
// a revision inside its business transaction and is not held to this.

// workerRefusal is the SQLSTATE of a worker's second delivery call in one transaction.
const workerRefusal = "LD007"

// heldCommand leaves the environment with R1 acknowledged and settled and R2's apply
// pending, so that a claim in a transaction holds R2's command.
func heldCommand(t *testing.T, name string) (deliveryOutboxFixture, ports.DeliveryEnvironment) {
	t.Helper()
	f := newDeliveryOutboxFixture(t)
	env := f.environment(t, doutTenant, name, "cell-0")
	op := uuid.NewString()
	f.acknowledge(t, ackOf(f.deliver(t, env, op, "a"), "uid-1", 1))
	f.settle(t, doutTenant, env, op)
	f.recordSettled(t, doutTenant, deliveryRequest(doutTenant, env, uuid.NewString(), "b"))
	return f, env
}

// After a claim that holds a command, every function the worker may execute refuses to run
// in the claim's transaction, before it reads its arguments.
func TestDeliveryWorkerCallsAfterAClaimInItsTransactionAreRefused(t *testing.T) {
	f, env := heldCommand(t, "worker-after-claim")
	ctx := context.Background()
	tx, _ := f.beginWorker(t)
	if held := claimInTx(t, tx, "cell-0", doutLease, 1); len(held) != 1 {
		t.Fatalf("claim = %+v, want R2's command", held)
	}
	id, op := uuid.NewString(), uuid.NewString()
	digest := fmt.Sprintf("%064d", 0)
	for name, call := range map[string]string{
		"register": `SELECT delivery_register_environment('` + doutTenant + `', 'p', 'e', 'cell-0')`,
		"record": `SELECT delivery_record_revision('` + doutTenant + `', '` + env.UID + `', '` + op + `', 'deploy', '` +
			digest + `', '\x00'::bytea)`,
		"settle": `SELECT delivery_settle_operation('` + doutTenant + `', '` + env.UID + `', '` + op + `')`,
		"request": `SELECT delivery_request_operation('` + doutTenant + `', '` + env.UID + `', '` + op + `', 'deploy', '` +
			digest + `', '{"roots":[]}'::bytea, 'rel', NULL, '', '{}'::jsonb, 0)`,
		"claim": `SELECT delivery_claim_commands('cell-0', 60, 1)`,
		"defer": `SELECT delivery_defer_command('cell-0', '` + id + `', '` + op + `', 0, 'x')`,
		"fail":  `SELECT delivery_fail_command('cell-0', '` + id + `', '` + op + `', 'x')`,
		"acknowledge": `SELECT delivery_acknowledge_command('cell-0', '` + id + `', '` + op + `', 'uid-1', 1, '` +
			digest + `')`,
		"status":   `SELECT delivery_report_status('cell-0', '` + env.UID + `', 1, 'uid-1', 1, 1, 1, 1, true, '` + digest + `', '` + fixtureObservationSession + `', 1, '[]')`,
		"versions": `SELECT delivery_status_versions('cell-0', ARRAY['` + env.UID + `'::uuid])`,
		"observe":  `SELECT delivery_observe_cell('cell-0', '` + fixtureObservationSession + `', 1, 30)`,
		"unobservable": `SELECT delivery_report_unobservable('cell-0', '` + env.UID + `', '` + fixtureObservationSession +
			`', 1, 'READ_FAILED')`,
		"request certification": `SELECT delivery_request_certification('` + env.UID + `', 30)`,
		"decide":                `SELECT delivery_decide('` + env.UID + `', '` + id + `')`,
		"cancel":                `SELECT delivery_cancel('` + doutTenant + `', '` + env.UID + `', '` + op + `')`,
		"record deletion": `SELECT * FROM delivery_record_deletion('` + doutTenant + `', '` + env.UID + `', '` + op + `', '` +
			digest + `')`,
		"confirm retirement": `SELECT delivery_confirm_retirement('cell-0', '` + id + `', '` + op + `')`,
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := tx.Exec(ctx, `SAVEPOINT second_call`); err != nil {
				t.Fatal(err)
			}
			if _, err := tx.Exec(ctx, call); !isDeliverySQLState(err, workerRefusal) {
				t.Errorf("%s in the claim's transaction: %v, want %s", name, err, workerRefusal)
			}
			if _, err := tx.Exec(ctx, `ROLLBACK TO SAVEPOINT second_call`); err != nil {
				t.Fatal(err)
			}
		})
	}
}

// 000092's cycle: a claim holds a command; a new revision locks the environment's row and
// waits for that command; a replay of a recorded operation in the claim's transaction
// then waited for the environment's row. Through the outbox the replay now gets
// ErrDeliveryWorkerCallNotAlone without waiting, and the revision goes on once the claim's
// transaction ends. Nobody gets 40P01.
func TestDeliveryReplayInTheClaimsTransactionIsRefusedBeforeItWaits(t *testing.T) {
	f := newDeliveryOutboxFixture(t)
	env := f.environment(t, doutTenant, "worker-claim-replay", "cell-0")
	op := uuid.NewString()
	f.recordSettled(t, doutTenant, deliveryRequest(doutTenant, env, op, "a"))
	ctx := context.Background()
	claimTx, claimPID := f.beginWorker(t)
	if held := claimInTx(t, claimTx, "cell-0", doutLease, 1); len(held) != 1 {
		t.Fatalf("claim = %+v, want R1's command", held)
	}
	recTx, recPID := f.begin(t, doutTenant)
	done := make(chan struct{})
	var recErr error
	go func() {
		defer close(done)
		if _, recErr = f.outbox.RecordRevision(asTenant(doutTenant), recTx, deliveryRequest(doutTenant, env, uuid.NewString(), "b")); recErr == nil {
			recErr = recTx.Tx.Commit(asTenant(doutTenant))
		}
	}()
	waitBlockedBehind(t, f.worker, recPID, claimPID, done)
	_, err := f.dispatch.RecordRevision(ctx, &db.PgxTxAdapter{Tx: claimTx}, deliveryRequest(doutTenant, env, op, "a"))
	if !errors.Is(err, ports.ErrDeliveryWorkerCallNotAlone) {
		t.Fatalf("replay in the claim's transaction while a revision waits: %v, want ErrDeliveryWorkerCallNotAlone", err)
	}
	_ = claimTx.Rollback(ctx)
	<-done
	if recErr != nil {
		t.Fatalf("the revision behind the claim: %v", recErr)
	}
	if got := f.commands(t, doutTenant, env); len(got) != 2 || got[1].Revision != 2 || got[1].State != ports.DeliveryCommandPending {
		t.Fatalf("commands = %+v, want revision 2's apply pending", got)
	}
}

// One acknowledgement and one revision, a call each: the acknowledgement holds its command
// and its rows take the environment's row FOR KEY SHARE through their foreign keys, and
// the revision holds the environment's row and then supersedes the command. The revision
// locks the row FOR NO KEY UPDATE, so the acknowledgement goes through without waiting,
// and the revision then finds the command acknowledged. The revision's transaction holds
// the row first with a replay of the settled operation (the request role may make several
// calls in its business transaction).
func TestDeliveryAcknowledgementGoesThroughARevisionHoldingTheEnvironment(t *testing.T) {
	f := newDeliveryOutboxFixture(t)
	env := f.environment(t, doutTenant, "ack-through-revision", "cell-0")
	op := uuid.NewString()
	f.recordSettled(t, doutTenant, deliveryRequest(doutTenant, env, op, "a"))
	held := f.claim(t, "cell-0")
	if len(held) != 1 {
		t.Fatalf("claim = %+v, want R1's command", held)
	}
	ctx := context.Background()
	tx, pid := f.begin(t, doutTenant)
	if rev, err := f.outbox.RecordRevision(asTenant(doutTenant), tx, deliveryRequest(doutTenant, env, op, "a")); err != nil || !rev.Replayed {
		t.Fatalf("replay of the settled operation: %+v, %v", rev, err)
	}
	ackTx, ackPID := f.beginWorker(t)
	done := make(chan struct{})
	var outcome string
	var ackErr error
	go func() {
		defer close(done)
		outcome, ackErr = generated.New().AcknowledgeDeliveryCommand(ctx, ackTx, generated.AcknowledgeDeliveryCommandParams{
			CellID: "cell-0", ID: pgUUID(t, held[0].ID), ClaimID: pgUUID(t, held[0].ClaimID), ResourceUid: "uid-1",
			Generation: 1, SnapshotDigest: held[0].SnapshotDigest,
		})
	}()
	if waitDoneOrBlocked(t, f.worker, ackPID, pid, done) {
		t.Fatal("the acknowledgement waits for the revision that holds the environment's row")
	}
	if ackErr != nil || outcome != "acknowledged" {
		t.Fatalf("the acknowledgement: %q, %v", outcome, ackErr)
	}
	if err := ackTx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := f.outbox.RecordRevision(asTenant(doutTenant), tx, deliveryRequest(doutTenant, env, uuid.NewString(), "b")); err != nil {
		t.Fatalf("the new revision after the acknowledgement: %v", err)
	}
	if err := tx.Tx.Commit(asTenant(doutTenant)); err != nil {
		t.Fatal(err)
	}
	if got := f.commands(t, doutTenant, env); len(got) != 2 || got[0].State != ports.DeliveryCommandAcknowledged || got[1].State != ports.DeliveryCommandPending {
		t.Fatalf("commands = %+v, want R1 acknowledged and R2 pending", got)
	}
}

// waitDoneOrBlocked waits until done closes, reporting false, or until the waiter waits
// for a lock the holder has, reporting true.
func waitDoneOrBlocked(t *testing.T, pool *pgxpool.Pool, waiter, holder int32, done <-chan struct{}) bool {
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
		if err := pool.QueryRow(ctx, `SELECT $2::int = ANY(pg_blocking_pids($1::int))`, waiter, holder).Scan(&blocked); err != nil {
			t.Fatalf("pg_blocking_pids(%d): %v", waiter, err)
		}
		if blocked {
			return true
		}
	}
}

// Before this guard, 000093 let two statuses share a transaction: the first held the cell
// state, an acknowledgement then held the next command and waited for that state, and the
// second status waited for the command. The second status is now refused.
func TestDeliveryTwoStatusesInOneTransactionAreRefused(t *testing.T) {
	f, env := heldCommand(t, "worker-two-statuses")
	tx, _ := f.beginWorker(t)
	report := func(version int64) error {
		_, err := reportInTx(t, tx, f.status(t, env, "uid-1", version, 1, true))
		return err
	}
	if err := report(1); err != nil {
		t.Fatalf("the first status: %v", err)
	}
	if err := report(2); !isDeliverySQLState(err, workerRefusal) {
		t.Fatalf("a second status in the same transaction: %v, want %s", err, workerRefusal)
	}
}

// A worker call in an explicit transaction still runs after reads alone, and after a call
// that locked nothing (an empty claim), since nothing is held to wait behind. The request
// role still records a revision and replays it in one business transaction. The worker's
// revision is followed in its transaction by neither a claim nor a settlement.
func TestDeliveryOneWorkerCallPerTransactionStillRuns(t *testing.T) {
	f, env := heldCommand(t, "worker-one-call")
	ctx := context.Background()
	tx, _ := f.beginWorker(t)
	var n int
	if err := tx.QueryRow(ctx, `SELECT count(*) FROM delivery_commands WHERE environment_uid = $1`, env.UID).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if held := claimInTx(t, tx, "cell-0", doutLease, 1); len(held) != 1 {
		t.Fatalf("a claim after a read: %+v, want R2's command", held)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}

	other := f.environment(t, doutTenant, "request-two-calls", "cell-0")
	op := uuid.NewString()
	reqTx, _ := f.begin(t, doutTenant)
	for i := 0; i < 2; i++ {
		if _, err := f.outbox.RecordRevision(asTenant(doutTenant), reqTx, deliveryRequest(doutTenant, other, op, "a")); err != nil {
			t.Fatalf("the request role's call %d in one transaction: %v", i+1, err)
		}
	}
	if err := reqTx.Tx.Commit(asTenant(doutTenant)); err != nil {
		t.Fatal(err)
	}

	empty, _ := f.beginWorker(t)
	if held := claimInTx(t, empty, "cell-9", doutLease, 1); len(held) != 0 {
		t.Fatalf("a claim with nothing due took %+v", held)
	}
	st := f.status(t, env, "uid-1", 1, 1, true)
	if _, err := reportInTx(t, empty, st); err != nil {
		t.Fatalf("a status after a claim that locked nothing: %v", err)
	}
	_ = empty.Rollback(ctx)

	write, _ := f.beginWorker(t)
	third := f.environment(t, doutTenant, "worker-write-then-claim", "cell-0")
	if _, err := f.dispatch.RecordRevision(ctx, &db.PgxTxAdapter{Tx: write}, deliveryRequest(doutTenant, third, uuid.NewString(), "a")); err != nil {
		t.Fatalf("the worker's revision: %v", err)
	}
	for name, call := range map[string]string{
		"claim":  `SELECT delivery_claim_commands('cell-0', 60, 1)`,
		"settle": `SELECT delivery_settle_operation('` + doutTenant + `', '` + third.UID + `', '` + uuid.NewString() + `')`,
	} {
		if _, err := write.Exec(ctx, `SAVEPOINT next_call`); err != nil {
			t.Fatal(err)
		}
		if _, err := write.Exec(ctx, call); !isDeliverySQLState(err, workerRefusal) {
			t.Errorf("a %s after the worker's revision in its transaction: %v, want %s", name, err, workerRefusal)
		}
		if _, err := write.Exec(ctx, `ROLLBACK TO SAVEPOINT next_call`); err != nil {
			t.Fatal(err)
		}
	}
}

func pgUUID(t *testing.T, s string) pgtype.UUID {
	t.Helper()
	var u pgtype.UUID
	if err := u.Scan(s); err != nil {
		t.Fatal(err)
	}
	return u
}
