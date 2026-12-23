// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package integration

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/getloopscale/loop-runtime/api/internal/db"
	"github.com/getloopscale/loop-runtime/api/internal/db/generated"
	"github.com/getloopscale/loop-runtime/api/internal/ports"
)

// The worker role runs each delivery function in a transaction of its own: a transaction
// that already wrote or locked a row (it holds a transaction ID) is refused with LD007
// before the function locks anything. A worker that held a command or a cell state and
// then asked for the environment's row could close a cycle with a new revision, which
// locks that row and then waits for the command. The request role records a revision
// inside its business transaction and is not held to this.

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
		"claim":  `SELECT delivery_claim_commands('cell-0', 60, 1)`,
		"defer":  `SELECT delivery_defer_command('cell-0', '` + id + `', '` + op + `', 0, 'x')`,
		"fail":   `SELECT delivery_fail_command('cell-0', '` + id + `', '` + op + `', 'x')`,
		"acknowledge": `SELECT delivery_acknowledge_command('cell-0', '` + id + `', '` + op + `', 'uid-1', 1, '` +
			digest + `', NULL)`,
		"status": `SELECT delivery_report_status('cell-0', '` + env.UID + `', 'uid-1', 1, 1, 1, 1, 1, true, '` + digest + `')`,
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

// The cycle a status in the claim's transaction closed with a new revision that waits for
// the claimed command: the status is refused before it asks for the environment's row,
// and the revision goes on once the claim's transaction ends. Nobody gets 40P01.
func TestDeliveryStatusInTheClaimsTransactionIsRefusedBeforeItWaits(t *testing.T) {
	f, env := heldCommand(t, "worker-claim-status")
	ctx := context.Background()
	claimTx, claimPID := f.beginWorker(t)
	if held := claimInTx(t, claimTx, "cell-0", doutLease, 1); len(held) != 1 {
		t.Fatalf("claim = %+v, want R2's command", held)
	}
	recTx, recPID := f.begin(t, doutTenant)
	done := make(chan struct{})
	var recErr error
	go func() {
		defer close(done)
		if _, recErr = f.outbox.RecordRevision(asTenant(doutTenant), recTx, deliveryRequest(doutTenant, env, uuid.NewString(), "c")); recErr == nil {
			recErr = recTx.Tx.Commit(asTenant(doutTenant))
		}
	}()
	waitBlockedBehind(t, f.worker, recPID, claimPID, done)
	st := f.status(t, env, "uid-1", 31, 1, true)
	if _, err := claimTx.Exec(ctx, `SELECT delivery_report_status($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)`,
		st.CellID, env.UID, st.ResourceUID, st.Seq, st.PlacementEpoch, st.Revision, st.Generation,
		st.ObservedGeneration, st.Ready, st.SnapshotDigest); !isDeliverySQLState(err, workerRefusal) {
		t.Fatalf("status in the claim's transaction while a revision waits: %v, want %s", err, workerRefusal)
	}
	_ = claimTx.Rollback(ctx)
	<-done
	if recErr != nil {
		t.Fatalf("the revision behind the claim: %v", recErr)
	}
	if got := f.commands(t, doutTenant, env); got[len(got)-1].Revision != 3 || got[len(got)-1].State != ports.DeliveryCommandPending {
		t.Fatalf("commands = %+v, want revision 3's apply pending", got)
	}
}

// Before this guard, 000092 let a claim and a replay of a recorded operation share a
// transaction, and the replay waited for the environment's row a new revision held while
// that revision waited for the claimed command. Through the outbox the replay now gets
// ErrDeliveryWorkerCallNotAlone.
func TestDeliveryReplayInTheClaimsTransactionIsRefused(t *testing.T) {
	f := newDeliveryOutboxFixture(t)
	env := f.environment(t, doutTenant, "worker-claim-replay", "cell-0")
	op := uuid.NewString()
	f.recordSettled(t, doutTenant, deliveryRequest(doutTenant, env, op, "a"))
	tx, _ := f.beginWorker(t)
	if held := claimInTx(t, tx, "cell-0", doutLease, 1); len(held) != 1 {
		t.Fatalf("claim = %+v, want R1's command", held)
	}
	_, err := f.outbox.RecordRevision(context.Background(), &db.PgxTxAdapter{Tx: tx}, deliveryRequest(doutTenant, env, op, "a"))
	if !errors.Is(err, ports.ErrDeliveryWorkerCallNotAlone) {
		t.Fatalf("replay in the claim's transaction: %v, want ErrDeliveryWorkerCallNotAlone", err)
	}
}

// Before this guard, 000093 let two statuses share a transaction: the first held the cell
// state, an acknowledgement then held the next command and waited for that state, and the
// second status waited for the command. The second status is now refused.
func TestDeliveryTwoStatusesInOneTransactionAreRefused(t *testing.T) {
	f, env := heldCommand(t, "worker-two-statuses")
	ctx := context.Background()
	tx, _ := f.beginWorker(t)
	report := func(seq int64) error {
		st := f.status(t, env, "uid-1", seq, 1, true)
		_, err := tx.Exec(ctx, `SELECT delivery_report_status($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)`,
			st.CellID, env.UID, st.ResourceUID, st.Seq, st.PlacementEpoch, st.Revision, st.Generation,
			st.ObservedGeneration, st.Ready, st.SnapshotDigest)
		return err
	}
	if err := report(1); err != nil {
		t.Fatalf("the first status: %v", err)
	}
	if err := report(2); !isDeliverySQLState(err, workerRefusal) {
		t.Fatalf("a second status in the same transaction: %v, want %s", err, workerRefusal)
	}
}

// One cell call in an explicit transaction still runs after reads alone; the write path
// still runs as several calls in one business transaction, the request role's (a revision
// and its replay) as the worker's (TestDeliveryWorkerRoleRecordsAndSettles). Any second
// cell call is refused, even after a claim that locked nothing, and so is a cell call
// after the write path in the worker's transaction.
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
	if _, err := generated.New().ReportDeliveryStatus(ctx, empty, generated.ReportDeliveryStatusParams{
		CellID: st.CellID, EnvironmentUid: pgUUID(t, env.UID), ResourceUid: st.ResourceUID, Seq: st.Seq,
		Epoch: st.PlacementEpoch, Revision: st.Revision, Generation: st.Generation,
		ObservedGeneration: st.ObservedGeneration, Ready: st.Ready, SnapshotDigest: st.SnapshotDigest,
	}); !isDeliverySQLState(err, workerRefusal) {
		t.Fatalf("a status after a claim that locked nothing: %v, want %s", err, workerRefusal)
	}
	_ = empty.Rollback(ctx)

	write, _ := f.beginWorker(t)
	third := f.environment(t, doutTenant, "worker-write-then-claim", "cell-0")
	if _, err := f.dispatch.RecordRevision(ctx, &db.PgxTxAdapter{Tx: write}, deliveryRequest(doutTenant, third, uuid.NewString(), "a")); err != nil {
		t.Fatalf("the worker's revision: %v", err)
	}
	if _, err := write.Exec(ctx, `SELECT delivery_claim_commands('cell-0', 60, 1)`); !isDeliverySQLState(err, workerRefusal) {
		t.Fatalf("a claim after the worker's revision in its transaction: %v, want %s", err, workerRefusal)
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
