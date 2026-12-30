// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package integration

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/getloopscale/loop-runtime/api/internal/events"
	"github.com/getloopscale/loop-runtime/api/internal/ports"
)

// Operations that wait for their turn (migration 000113, §3.1 of the operator plan) against a
// real PostgreSQL. A deploy, rollback or promote asked for while another runs waits as
// pending, with no revision; the newest request supersedes the one that waited; the terminal
// transition of the operation in flight starts the pending one. These tests call the request
// role's delivery_request_operation through the store, as the service does, with no caller in
// production yet (the delivery path is not on until the canary's single writer, #1456).

func (f deliveryOutboxFixture) tryRequest(t *testing.T, in ports.DeliveryOperationRequest) (ports.DeliveryRequestAnswer, error) {
	t.Helper()
	in = f.withRelease(t, in)
	tx, _ := f.begin(t, doutTenant)
	got, err := f.outbox.RequestOperation(asTenant(doutTenant), tx, in)
	if err != nil {
		_ = tx.Tx.Rollback(context.Background())
		return got, err
	}
	if err := tx.Tx.Commit(asTenant(doutTenant)); err != nil {
		t.Fatalf("commit the request: %v", err)
	}
	return got, nil
}

func (f deliveryOutboxFixture) requestOp(t *testing.T, in ports.DeliveryOperationRequest) ports.DeliveryRequestAnswer {
	t.Helper()
	got, err := f.tryRequest(t, in)
	if err != nil {
		t.Fatalf("request %s %s: %v", in.OperationKind, in.OperationID, err)
	}
	return got
}

// operationRow is what delivery_operations holds of one operation.
type operationRow struct {
	State, ReasonCode string
	Revision          *int64
	HasSnapshot       bool
	SupersededBy      *string
}

func (f deliveryOutboxFixture) operation(t *testing.T, env ports.DeliveryEnvironment, operationID string) operationRow {
	t.Helper()
	var r operationRow
	if err := f.admin.QueryRow(context.Background(), `SELECT state, reason_code, revision, pending_snapshot IS NOT NULL,
		superseded_by::text FROM delivery_operations WHERE environment_uid = $1 AND operation_id = $2`, env.UID, operationID).
		Scan(&r.State, &r.ReasonCode, &r.Revision, &r.HasSnapshot, &r.SupersededBy); err != nil {
		t.Fatal(err)
	}
	return r
}

// commandsOf counts the environment's commands, the pending ones apart.
func (f deliveryOutboxFixture) commandsOf(t *testing.T, env ports.DeliveryEnvironment) (all, pending int) {
	t.Helper()
	if err := f.admin.QueryRow(context.Background(), `SELECT count(*), count(*) FILTER (WHERE state = 'pending')
		FROM delivery_commands WHERE environment_uid = $1`, env.UID).Scan(&all, &pending); err != nil {
		t.Fatal(err)
	}
	return all, pending
}

func (f deliveryOutboxFixture) lastRevision(t *testing.T, env ports.DeliveryEnvironment) int64 {
	t.Helper()
	var last int64
	if err := f.admin.QueryRow(context.Background(), `SELECT last_revision FROM delivery_environments WHERE environment_uid = $1`, env.UID).Scan(&last); err != nil {
		t.Fatal(err)
	}
	return last
}

// failInFlight ends the environment's operation in flight as failed.
func (f deliveryOutboxFixture) failInFlight(t *testing.T, env ports.DeliveryEnvironment, op string) {
	t.Helper()
	f.finish(t, finishing{env: env, operation: op, transition: ports.DeliveryTransitionFailed, reasonCode: events.FailureDelivery})
}

// The service's three answers: an environment that runs nothing starts the operation at once;
// one that runs another keeps the request as pending, with no revision and no command; the
// end of the operation in flight starts it, with the next revision and its command.
func TestDeliveryRequestStartsOrWaitsForTheOperationInFlight(t *testing.T) {
	f := newDeliveryOutboxFixture(t)
	env := f.environment(t, doutTenant, "pending-basic", "cell-0")
	first, second := uuid.NewString(), uuid.NewString()

	got := f.requestOp(t, operationRequest(env, ports.DeliveryOperationDeploy, first, "v1"))
	if got.Outcome != ports.DeliveryRequestStarted || got.State != ports.DeliveryOperationInFlight || got.Revision != 1 {
		t.Fatalf("the first request = %+v, want started in flight at revision 1", got)
	}
	got = f.requestOp(t, operationRequest(env, ports.DeliveryOperationRollback, second, "v0"))
	if got.Outcome != ports.DeliveryRequestPending || got.State != ports.DeliveryOperationPending || got.Revision != 0 || len(got.SupersededOperationIDs) != 0 {
		t.Fatalf("the second request = %+v, want pending with no revision", got)
	}
	if row := f.operation(t, env, second); row.State != "pending" || row.Revision != nil || !row.HasSnapshot {
		t.Fatalf("the pending operation = %+v, want pending with its snapshot and no revision", row)
	}
	if all, _ := f.commandsOf(t, env); all != 1 || f.lastRevision(t, env) != 1 {
		t.Fatalf("commands %d and last revision %d while one waits, want 1 and 1", all, f.lastRevision(t, env))
	}

	f.failInFlight(t, env, first)
	if row := f.operation(t, env, second); row.State != "in_flight" || row.Revision == nil || *row.Revision != 2 || row.HasSnapshot {
		t.Fatalf("the waiting operation after the first ended = %+v, want in flight at revision 2 without its snapshot", row)
	}
	if got := f.inflightOperation(t, env); got != second {
		t.Fatalf("in flight %q, want %s", got, second)
	}
	if all, pending := f.commandsOf(t, env); all != 2 || pending != 1 {
		t.Fatalf("commands %d, pending %d after the start, want 2 and 1", all, pending)
	}
	if got := f.events(t, env, second); len(got) != 0 {
		t.Fatalf("events of the operation that started = %+v, want none until it ends", got)
	}
}

// The newest request wins: a third request supersedes the one that waited, which ends as
// superseded (SUPERSEDED) with one terminal event naming the operation that replaced it, and
// never records a revision. The operation in flight is not touched.
func TestDeliveryRequestSupersedesTheOperationThatWaited(t *testing.T) {
	f := newDeliveryOutboxFixture(t)
	env := f.environment(t, doutTenant, "pending-supersede", "cell-0")
	running, waiting, newest := uuid.NewString(), uuid.NewString(), uuid.NewString()
	f.requestOp(t, operationRequest(env, ports.DeliveryOperationDeploy, running, "v1"))
	f.requestOp(t, operationRequest(env, ports.DeliveryOperationRollback, waiting, "v0"))

	got := f.requestOp(t, operationRequest(env, ports.DeliveryOperationDeploy, newest, "v2"))
	if got.Outcome != ports.DeliveryRequestPending || !supersededOnly(got, waiting) {
		t.Fatalf("the newest request = %+v, want pending, superseding %s", got, waiting)
	}
	row := f.operation(t, env, waiting)
	if row.State != "superseded" || row.ReasonCode != "SUPERSEDED" || row.Revision != nil || row.HasSnapshot ||
		row.SupersededBy == nil || *row.SupersededBy != newest {
		t.Fatalf("the superseded operation = %+v, want superseded by %s with no revision or snapshot", row, newest)
	}
	evs := f.events(t, env, waiting)
	if len(evs) != 1 || evs[0].Type != "rollback.superseded" || evs[0].Key != "delivery/"+env.UID+"/"+waiting+"/superseded" ||
		evs[0].Payload["superseded_by"] != newest || evs[0].Payload["reason_code"] != "SUPERSEDED" {
		t.Fatalf("events of the superseded operation = %+v, want one rollback.superseded naming %s", evs, newest)
	}
	if _, ok := evs[0].Payload["revision"]; ok {
		t.Fatalf("the superseded event names a revision: %+v", evs[0].Payload)
	}
	if got := f.inflightOperation(t, env); got != running {
		t.Fatalf("in flight %q, want %s untouched", got, running)
	}
	// The answer lost and the request sent again: the replay names the one it superseded.
	if again := f.requestOp(t, operationRequest(env, ports.DeliveryOperationDeploy, newest, "v2")); again.Outcome != ports.DeliveryRequestReplayed || !supersededOnly(again, waiting) {
		t.Fatalf("the repetition of the newest request = %+v, want replayed, superseding %s", again, waiting)
	}

	f.failInFlight(t, env, running)
	if row := f.operation(t, env, newest); row.State != "in_flight" || row.Revision == nil || *row.Revision != 2 {
		t.Fatalf("the newest after the first ended = %+v, want in flight at revision 2", row)
	}
	if row := f.operation(t, env, waiting); row.State != "superseded" {
		t.Fatalf("the superseded operation after the end = %+v", row)
	}
}

// A repetition of a request answers where the operation stands now and changes nothing, in
// each state; the same operation ID with another request is a conflict (LD002), also for a
// pending or superseded one and for a revision recorded without an operation.
func TestDeliveryRequestRepeatsAnswerWhereTheOperationStands(t *testing.T) {
	f := newDeliveryOutboxFixture(t)
	env := f.environment(t, doutTenant, "pending-replay", "cell-0")
	running, waiting, newest := uuid.NewString(), uuid.NewString(), uuid.NewString()
	runningIn := operationRequest(env, ports.DeliveryOperationDeploy, running, "v1")
	waitingIn := operationRequest(env, ports.DeliveryOperationDeploy, waiting, "v2")
	f.requestOp(t, runningIn)
	f.requestOp(t, waitingIn)
	// The same release and kind with another digest is another request.
	otherDigest := runningIn
	otherDigest.RequestDigest = operationRequest(env, ports.DeliveryOperationDeploy, running, "other").RequestDigest
	if otherDigest.RequestDigest == runningIn.RequestDigest {
		t.Fatal("the fixture gave two contents one digest")
	}
	if _, err := f.tryRequest(t, otherDigest); !errors.Is(err, ports.ErrDeliveryOperationConflict) {
		t.Fatalf("the same request with another digest: %v, want ErrDeliveryOperationConflict", err)
	}
	otherRelease := runningIn
	otherRelease.ReleaseID = "rel-other"
	if _, err := f.tryRequest(t, otherRelease); !errors.Is(err, ports.ErrDeliveryOperationConflict) {
		t.Fatalf("the same request with another release: %v, want ErrDeliveryOperationConflict", err)
	}

	for name, c := range map[string]struct {
		in    ports.DeliveryOperationRequest
		state ports.DeliveryOperationState
		rev   int64
	}{
		"in flight": {runningIn, ports.DeliveryOperationInFlight, 1},
		"pending":   {waitingIn, ports.DeliveryOperationPending, 0},
	} {
		got := f.requestOp(t, c.in)
		if got.Outcome != ports.DeliveryRequestReplayed || got.State != c.state || got.Revision != c.rev {
			t.Fatalf("%s: the repetition = %+v, want replayed %s at %d", name, got, c.state, c.rev)
		}
	}
	if all, _ := f.commandsOf(t, env); all != 1 {
		t.Fatalf("commands after the repetitions = %d, want 1", all)
	}
	if row := f.operation(t, env, waiting); row.State != "pending" {
		t.Fatalf("the waiting operation after its repetition = %+v, want still pending, not superseded by itself", row)
	}

	f.requestOp(t, operationRequest(env, ports.DeliveryOperationDeploy, newest, "v3"))
	if got := f.requestOp(t, waitingIn); got.Outcome != ports.DeliveryRequestReplayed || got.State != ports.DeliveryOperationState(ports.DeliveryTransitionSuperseded) {
		t.Fatalf("the repetition of a superseded request = %+v, want replayed superseded", got)
	}

	for name, in := range map[string]ports.DeliveryOperationRequest{
		"in flight, another digest":  operationRequest(env, ports.DeliveryOperationDeploy, running, "other"),
		"pending, another kind":      operationRequest(env, ports.DeliveryOperationRollback, newest, "v3"),
		"superseded, another digest": operationRequest(env, ports.DeliveryOperationDeploy, waiting, "other"),
	} {
		if _, err := f.tryRequest(t, in); !errors.Is(err, ports.ErrDeliveryOperationConflict) {
			t.Fatalf("%s: %v, want ErrDeliveryOperationConflict", name, err)
		}
	}
	// A revision recorded under the ID without an operation is another request too.
	other := f.environment(t, doutTenant, "pending-replay-bare", "cell-0")
	bare := deliveryRequest(doutTenant, other, uuid.NewString(), "bare")
	f.record(t, doutTenant, bare)
	if _, err := f.tryRequest(t, operationRequest(other, ports.DeliveryOperationDeploy, bare.OperationID, "bare")); !errors.Is(err, ports.ErrDeliveryOperationConflict) {
		t.Fatalf("a bare revision's ID: %v, want ErrDeliveryOperationConflict", err)
	}
}

// A pending operation cancelled ends as cancelled (CANCELLED_BY_USER) with its event and no
// revision; the end of the operation in flight then starts nothing.
func TestDeliveryCancelOfAPendingOperationEndsIt(t *testing.T) {
	f := newDeliveryOutboxFixture(t)
	env := f.environment(t, doutTenant, "pending-cancel", "cell-0")
	running, waiting := uuid.NewString(), uuid.NewString()
	f.requestOp(t, operationRequest(env, ports.DeliveryOperationDeploy, running, "v1"))
	f.requestOp(t, operationRequest(env, ports.DeliveryOperationDeploy, waiting, "v2"))

	got, err := f.outbox.Cancel(asTenant(doutTenant), env.UID, waiting)
	if err != nil || got.Outcome != ports.DeliveryDecisionCancelled || got.Revision != 0 {
		t.Fatalf("cancel of the pending operation = %+v, %v; want cancelled with no revision", got, err)
	}
	if row := f.operation(t, env, waiting); row.State != "cancelled" || row.ReasonCode != "CANCELLED_BY_USER" || row.Revision != nil || row.HasSnapshot {
		t.Fatalf("the cancelled operation = %+v", row)
	}
	if evs := f.events(t, env, waiting); len(evs) != 1 || evs[0].Type != "deploy.cancelled" {
		t.Fatalf("events of the cancelled operation = %+v, want one deploy.cancelled", evs)
	}
	if got, err := f.outbox.Cancel(asTenant(doutTenant), env.UID, waiting); err != nil || got.Outcome != ports.DeliveryDecisionStale {
		t.Fatalf("a second cancel = %+v, %v; want it stale", got, err)
	}
	f.failInFlight(t, env, running)
	if got := f.inflightOperation(t, env); got != "" {
		t.Fatalf("in flight %q after the end, want none", got)
	}
	if f.lastRevision(t, env) != 1 {
		t.Fatalf("last revision %d, want 1: the cancelled operation never started", f.lastRevision(t, env))
	}
}

// A bare revision in flight (a scale, recorded by delivery_record_revision) holds a request
// back too, and its settlement starts it.
func TestDeliverySettlementStartsThePendingOperation(t *testing.T) {
	f := newDeliveryOutboxFixture(t)
	env := f.environment(t, doutTenant, "pending-settle", "cell-0")
	bare := deliveryRequest(doutTenant, env, uuid.NewString(), "scale")
	f.record(t, doutTenant, bare)
	op := uuid.NewString()
	if got := f.requestOp(t, operationRequest(env, ports.DeliveryOperationDeploy, op, "v1")); got.Outcome != ports.DeliveryRequestPending {
		t.Fatalf("a request behind a bare revision = %+v, want pending", got)
	}
	f.settle(t, doutTenant, env, bare.OperationID)
	if row := f.operation(t, env, op); row.State != "in_flight" || row.Revision == nil || *row.Revision != 2 {
		t.Fatalf("the waiting operation after the settlement = %+v, want in flight at revision 2", row)
	}
}

// The race between a request and the terminal transition, in both orders, by the
// environment's row lock: whichever commits first, the request ends started or pending and a
// pending one is started by the end. No interleaving leaves a pending operation behind an
// environment that runs nothing.
func TestDeliveryRequestAndTheTerminalTransitionInBothOrders(t *testing.T) {
	t.Run("the end holds the lock", func(t *testing.T) {
		f := newDeliveryOutboxFixture(t)
		env := f.environment(t, doutTenant, "pending-race-end", "cell-0")
		running, asked := uuid.NewString(), uuid.NewString()
		f.requestOp(t, operationRequest(env, ports.DeliveryOperationDeploy, running, "v1"))
		endTx, endPID := f.beginSettler(t)
		if _, _, err := finishIn(context.Background(), endTx.Tx, finishing{env: env, operation: running,
			transition: ports.DeliveryTransitionFailed, reasonCode: events.FailureDelivery}); err != nil {
			t.Fatal(err)
		}
		var got ports.DeliveryRequestAnswer
		var reqErr error
		done := make(chan struct{})
		go func() {
			defer close(done)
			got, reqErr = f.tryRequest(t, operationRequest(env, ports.DeliveryOperationDeploy, asked, "v2"))
		}()
		f.waitBlockedCount(t, endPID, 1)
		if err := endTx.Tx.Commit(context.Background()); err != nil {
			t.Fatal(err)
		}
		<-done
		if reqErr != nil || got.Outcome != ports.DeliveryRequestStarted || got.Revision != 2 {
			t.Fatalf("a request behind a committed end = %+v, %v; want started at revision 2", got, reqErr)
		}
	})
	t.Run("the request holds the lock", func(t *testing.T) {
		f := newDeliveryOutboxFixture(t)
		env := f.environment(t, doutTenant, "pending-race-req", "cell-0")
		running, asked := uuid.NewString(), uuid.NewString()
		f.requestOp(t, operationRequest(env, ports.DeliveryOperationDeploy, running, "v1"))
		reqTx, reqPID := f.begin(t, doutTenant)
		got, err := f.outbox.RequestOperation(asTenant(doutTenant), reqTx, f.withRelease(t, operationRequest(env, ports.DeliveryOperationDeploy, asked, "v2")))
		if err != nil || got.Outcome != ports.DeliveryRequestPending {
			t.Fatalf("the request = %+v, %v; want pending", got, err)
		}
		var endErr error
		done := make(chan struct{})
		go func() {
			defer close(done)
			_, _, endErr = f.tryFinish(t, finishing{env: env, operation: running,
				transition: ports.DeliveryTransitionFailed, reasonCode: events.FailureDelivery})
		}()
		f.waitBlockedCount(t, reqPID, 1)
		if err := reqTx.Tx.Commit(asTenant(doutTenant)); err != nil {
			t.Fatal(err)
		}
		<-done
		if endErr != nil {
			t.Fatalf("the end behind the request: %v", endErr)
		}
		if row := f.operation(t, env, asked); row.State != "in_flight" || row.Revision == nil || *row.Revision != 2 {
			t.Fatalf("the request after the end = %+v, want in flight at revision 2", row)
		}
	})
	t.Run("the settlement holds the lock", func(t *testing.T) {
		f := newDeliveryOutboxFixture(t)
		env := f.environment(t, doutTenant, "pending-race-settle", "cell-0")
		bare := deliveryRequest(doutTenant, env, uuid.NewString(), "scale")
		f.record(t, doutTenant, bare)
		setTx, setPID := f.beginSettler(t)
		if err := f.outbox.SettleOperation(asTenant(doutTenant), setTx, doutTenant, env.UID, bare.OperationID); err != nil {
			t.Fatal(err)
		}
		var got ports.DeliveryRequestAnswer
		var reqErr error
		done := make(chan struct{})
		go func() {
			defer close(done)
			got, reqErr = f.tryRequest(t, operationRequest(env, ports.DeliveryOperationDeploy, uuid.NewString(), "v1"))
		}()
		f.waitBlockedCount(t, setPID, 1)
		if err := setTx.Tx.Commit(context.Background()); err != nil {
			t.Fatal(err)
		}
		<-done
		if reqErr != nil || got.Outcome != ports.DeliveryRequestStarted || got.Revision != 2 {
			t.Fatalf("a request behind a committed settlement = %+v, %v; want started at revision 2", got, reqErr)
		}
	})
	t.Run("the request holds the lock before a settlement", func(t *testing.T) {
		f := newDeliveryOutboxFixture(t)
		env := f.environment(t, doutTenant, "pending-race-req-settle", "cell-0")
		bare := deliveryRequest(doutTenant, env, uuid.NewString(), "scale")
		f.record(t, doutTenant, bare)
		asked := uuid.NewString()
		reqTx, reqPID := f.begin(t, doutTenant)
		if got, err := f.outbox.RequestOperation(asTenant(doutTenant), reqTx, f.withRelease(t, operationRequest(env, ports.DeliveryOperationDeploy, asked, "v1"))); err != nil || got.Outcome != ports.DeliveryRequestPending {
			t.Fatalf("the request = %+v, %v; want pending", got, err)
		}
		var setErr error
		done := make(chan struct{})
		go func() {
			defer close(done)
			setErr = f.trySettle(t, doutTenant, env, bare.OperationID)
		}()
		f.waitBlockedCount(t, reqPID, 1)
		if err := reqTx.Tx.Commit(asTenant(doutTenant)); err != nil {
			t.Fatal(err)
		}
		<-done
		if setErr != nil {
			t.Fatalf("the settlement behind the request: %v", setErr)
		}
		if row := f.operation(t, env, asked); row.State != "in_flight" || row.Revision == nil || *row.Revision != 2 {
			t.Fatalf("the request after the settlement = %+v, want in flight at revision 2", row)
		}
	})
	t.Run("two requests", func(t *testing.T) {
		f := newDeliveryOutboxFixture(t)
		env := f.environment(t, doutTenant, "pending-race-two", "cell-0")
		running, older, newer := uuid.NewString(), uuid.NewString(), uuid.NewString()
		f.requestOp(t, operationRequest(env, ports.DeliveryOperationDeploy, running, "v1"))
		olderTx, olderPID := f.begin(t, doutTenant)
		if _, err := f.outbox.RequestOperation(asTenant(doutTenant), olderTx, f.withRelease(t, operationRequest(env, ports.DeliveryOperationDeploy, older, "v2"))); err != nil {
			t.Fatal(err)
		}
		var got ports.DeliveryRequestAnswer
		var reqErr error
		done := make(chan struct{})
		go func() {
			defer close(done)
			got, reqErr = f.tryRequest(t, operationRequest(env, ports.DeliveryOperationDeploy, newer, "v3"))
		}()
		f.waitBlockedCount(t, olderPID, 1)
		if err := olderTx.Tx.Commit(asTenant(doutTenant)); err != nil {
			t.Fatal(err)
		}
		<-done
		if reqErr != nil || got.Outcome != ports.DeliveryRequestPending || !supersededOnly(got, older) {
			t.Fatalf("the newer request = %+v, %v; want pending, superseding %s", got, reqErr, older)
		}
	})
	t.Run("two requests, the later one first", func(t *testing.T) {
		f := newDeliveryOutboxFixture(t)
		env := f.environment(t, doutTenant, "pending-race-two-rev", "cell-0")
		running, first, second := uuid.NewString(), uuid.NewString(), uuid.NewString()
		f.requestOp(t, operationRequest(env, ports.DeliveryOperationDeploy, running, "v1"))
		secondTx, secondPID := f.begin(t, doutTenant)
		if _, err := f.outbox.RequestOperation(asTenant(doutTenant), secondTx, f.withRelease(t, operationRequest(env, ports.DeliveryOperationDeploy, second, "v3"))); err != nil {
			t.Fatal(err)
		}
		var got ports.DeliveryRequestAnswer
		var reqErr error
		done := make(chan struct{})
		go func() {
			defer close(done)
			got, reqErr = f.tryRequest(t, operationRequest(env, ports.DeliveryOperationDeploy, first, "v2"))
		}()
		f.waitBlockedCount(t, secondPID, 1)
		if err := secondTx.Tx.Commit(asTenant(doutTenant)); err != nil {
			t.Fatal(err)
		}
		<-done
		if reqErr != nil || got.Outcome != ports.DeliveryRequestPending || !supersededOnly(got, second) {
			t.Fatalf("the request that waited = %+v, %v; want pending, superseding %s", got, reqErr, second)
		}
		if row := f.operation(t, env, second); row.State != "superseded" {
			t.Fatalf("the request that took the lock first = %+v, want superseded", row)
		}
	})
}

// A restored database takes no request until recovery ends (LD020), not even a repetition.
func TestDeliveryRequestWaitsForRecovery(t *testing.T) {
	f := newDeliveryOutboxFixture(t)
	env := f.environment(t, doutTenant, "pending-recovery", "cell-0")
	in := operationRequest(env, ports.DeliveryOperationDeploy, uuid.NewString(), "v1")
	f.requestOp(t, in)
	f.restore(t, true)
	if _, err := f.tryRequest(t, in); !errors.Is(err, ports.ErrDeliveryEnvironmentRecovering) {
		t.Fatalf("a repetition after the restore: %v, want ErrDeliveryEnvironmentRecovering", err)
	}
	if _, err := f.tryRequest(t, operationRequest(env, ports.DeliveryOperationDeploy, uuid.NewString(), "v2")); !errors.Is(err, ports.ErrDeliveryEnvironmentRecovering) {
		t.Fatalf("a new request after the restore: %v, want ErrDeliveryEnvironmentRecovering", err)
	}
}

// The request role asks for operations and settles none: 000113 took the settlement from it.
func TestTheRequestRoleSettlesNoOperation(t *testing.T) {
	f := newDeliveryOutboxFixture(t)
	env := f.environment(t, doutTenant, "pending-roles", "cell-0")
	bare := deliveryRequest(doutTenant, env, uuid.NewString(), "scale")
	f.record(t, doutTenant, bare)
	if _, err := f.request.Exec(asTenant(doutTenant), `SELECT delivery_settle_operation($1, $2::uuid, $3::uuid)`,
		doutTenant, env.UID, bare.OperationID); pgCode(err) != "42501" {
		t.Fatalf("the request role settling: %v, want 42501", err)
	}
	for _, fn := range []string{"delivery_append_revision(uuid, uuid, text, text, bytea)",
		"delivery_record_operation_end(text, uuid, uuid, text, text, text, uuid)",
		"delivery_start_pending_operation(uuid)"} {
		for _, role := range []string{"loop_runtime_api", "loop_runtime_worker"} {
			var can bool
			if err := f.admin.QueryRow(context.Background(), `SELECT has_function_privilege($1, $2, 'EXECUTE')`, role, fn).Scan(&can); err != nil || can {
				t.Fatalf("%s executes %s: %v, %v; want no", role, fn, can, err)
			}
		}
	}
}

// The rollback of 000113 refuses while an operation without a revision is recorded, and runs
// once none is.
func TestDeliveryPendingOperationsRollbackRefusesWhileOneWaits(t *testing.T) {
	f := newDeliveryOutboxFixture(t)
	env := f.environment(t, doutTenant, "pending-down", "cell-0")
	running, waiting := uuid.NewString(), uuid.NewString()
	f.requestOp(t, operationRequest(env, ports.DeliveryOperationDeploy, running, "v1"))
	f.requestOp(t, operationRequest(env, ports.DeliveryOperationDeploy, waiting, "v2"))

	ctx := context.Background()
	tx, err := f.owner(t).Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	_, err = tx.Exec(ctx, migrationStatements(t, "000113_delivery_pending_operations.down.sql"))
	_ = tx.Rollback(ctx)
	// The refusal names what it would lose, so another 55000 on the way does not pass for it.
	if pgCode(err) != "55000" || !strings.Contains(err.Error(), "without a revision") {
		t.Fatalf("the rollback with an operation pending: %v, want 55000 naming the operations without a revision", err)
	}
	if row := f.operation(t, env, waiting); row.State != "pending" {
		t.Fatalf("the pending operation after the refused rollback = %+v", row)
	}

	// An operation cancelled while it waited holds no revision either.
	if _, err := f.outbox.Cancel(asTenant(doutTenant), env.UID, waiting); err != nil {
		t.Fatal(err)
	}
	f.failInFlight(t, env, running)
	tx, err = f.owner(t).Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	_, err = tx.Exec(ctx, migrationStatements(t, "000113_delivery_pending_operations.down.sql"))
	_ = tx.Rollback(ctx)
	if pgCode(err) != "55000" || !strings.Contains(err.Error(), "without a revision") {
		t.Fatalf("the rollback with a cancelled operation without a revision: %v, want 55000", err)
	}
}

// A request that waits is held to a revision's component bound when it is asked for, so its
// start can never fail on it: 65 components are refused, pending or not, and 64 wait.
func TestDeliveryPendingRequestHoldsTheComponentBound(t *testing.T) {
	f := newDeliveryOutboxFixture(t)
	env := f.environment(t, doutTenant, "pending-bound", "cell-0")
	f.requestOp(t, operationRequest(env, ports.DeliveryOperationDeploy, uuid.NewString(), "v1"))
	names := func(n int) []string {
		out := make([]string, n)
		for i := range out {
			out[i] = fmt.Sprintf("app-%02d", i)
		}
		return out
	}
	in := operationRequest(env, ports.DeliveryOperationDeploy, uuid.NewString(), "bound")
	in.Snapshot = snapshotOf("bound", names(65)...)
	if _, err := f.tryRequest(t, in); !errors.Is(err, ports.ErrDeliveryInvalidRequest) {
		t.Fatalf("a pending request of 65 components: %v, want ErrDeliveryInvalidRequest", err)
	}
	in.Snapshot = snapshotOf("bound", names(64)...)
	if got := f.requestOp(t, in); got.Outcome != ports.DeliveryRequestPending {
		t.Fatalf("a pending request of 64 components = %+v, want pending", got)
	}
}

// A revision cannot take the ID of an operation that ended without one, cancelled or
// superseded while it waited: no settlement or finish could end such a revision, and the
// environment would run it forever.
func TestDeliveryRevisionCannotTakeTheIDOfAnOperationThatEndedWithoutOne(t *testing.T) {
	f := newDeliveryOutboxFixture(t)
	env := f.environment(t, doutTenant, "pending-id-reuse", "cell-0")
	running, cancelled, superseded, newest := uuid.NewString(), uuid.NewString(), uuid.NewString(), uuid.NewString()
	f.requestOp(t, operationRequest(env, ports.DeliveryOperationDeploy, running, "v1"))
	f.requestOp(t, operationRequest(env, ports.DeliveryOperationDeploy, cancelled, "v2"))
	if _, err := f.outbox.Cancel(asTenant(doutTenant), env.UID, cancelled); err != nil {
		t.Fatal(err)
	}
	f.requestOp(t, operationRequest(env, ports.DeliveryOperationDeploy, superseded, "v3"))
	f.requestOp(t, operationRequest(env, ports.DeliveryOperationDeploy, newest, "v4"))
	f.failInFlight(t, env, running)
	f.failInFlight(t, env, newest)
	before, _ := f.commandsOf(t, env)
	for _, id := range []string{cancelled, superseded} {
		if _, err := f.tryRecord(t, doutTenant, deliveryRequest(doutTenant, env, id, "scale")); !errors.Is(err, ports.ErrDeliveryOperationConflict) {
			t.Fatalf("a revision under the ID of %s: %v, want ErrDeliveryOperationConflict", id, err)
		}
	}
	if after, _ := f.commandsOf(t, env); after != before {
		t.Fatalf("commands %d after the refusals, want %d", after, before)
	}
	if got := f.inflightOperation(t, env); got != "" {
		t.Fatalf("in flight %q after the refusals, want none", got)
	}
}

// A terminal transition under REPEATABLE READ never ends the operation in flight without
// starting the one that waits. When its snapshot predates the request that left an operation
// pending, that request updated the environment's row, so the transition fails to serialize
// (40001) as it locks the row. When its snapshot sees the pending operation, the start
// refuses it anyway (LD035), so no older snapshot can be the one that decides. Under READ
// COMMITTED the same end starts it.
func TestDeliveryTerminalTransitionRunsUnderReadCommitted(t *testing.T) {
	f := newDeliveryOutboxFixture(t)
	env := f.environment(t, doutTenant, "pending-isolation", "cell-0")
	running, waiting := uuid.NewString(), uuid.NewString()
	f.requestOp(t, operationRequest(env, ports.DeliveryOperationDeploy, running, "v1"))
	ctx := context.Background()
	repeatable := func() pgx.Tx {
		tx, err := f.owner(t).BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = tx.Rollback(ctx) })
		if _, err := tx.Exec(ctx, `SELECT set_config('app.tenant_id', $1, true)`, doutTenant); err != nil {
			t.Fatal(err)
		}
		return tx
	}
	end := finishing{env: env, operation: running, revision: 1,
		transition: ports.DeliveryTransitionFailed, reasonCode: events.FailureDelivery}

	before := repeatable()
	f.requestOp(t, operationRequest(env, ports.DeliveryOperationDeploy, waiting, "v2"))
	if _, _, err := finishIn(ctx, before, end); pgCode(err) != "40001" {
		t.Fatalf("a finish under REPEATABLE READ from before the request: %v, want 40001", err)
	}
	_ = before.Rollback(ctx)

	after := repeatable()
	if _, _, err := finishIn(ctx, after, end); pgCode(err) != "LD035" {
		t.Fatalf("a finish under REPEATABLE READ that sees the request: %v, want LD035", err)
	}
	_ = after.Rollback(ctx)
	if got := f.inflightOperation(t, env); got != running {
		t.Fatalf("in flight %q after the refusals, want %s", got, running)
	}
	f.failInFlight(t, env, running)
	if row := f.operation(t, env, waiting); row.State != "in_flight" {
		t.Fatalf("the waiting operation after a finish under READ COMMITTED = %+v, want in flight", row)
	}
}

// The checks the store makes before the database hold on the function itself, which both
// serving roles may call: the zero operation ID, which no revision may take, never waits.
func TestDeliveryRequestRefusesTheZeroOperationID(t *testing.T) {
	f := newDeliveryOutboxFixture(t)
	env := f.environment(t, doutTenant, "pending-zero-id", "cell-0")
	f.requestOp(t, operationRequest(env, ports.DeliveryOperationDeploy, uuid.NewString(), "v1"))
	in := operationRequest(env, ports.DeliveryOperationDeploy, uuid.Nil.String(), "v2")
	_, err := f.request.Exec(asTenant(doutTenant), `SELECT * FROM delivery_request_operation($1, $2::uuid, $3::uuid, 'deploy', $4, $5, $6, NULL, '', '{}'::jsonb, 0)`,
		doutTenant, env.UID, in.OperationID, in.RequestDigest, in.Snapshot, in.ReleaseID)
	if pgCode(err) != "LD006" {
		t.Fatalf("a request under the zero ID: %v, want LD006", err)
	}
}

// What a pending operation will deliver is fixed when it is asked for: not even the schema's
// owner replaces its snapshot.
func TestDeliveryPendingSnapshotNeverChanges(t *testing.T) {
	f := newDeliveryOutboxFixture(t)
	env := f.environment(t, doutTenant, "pending-snapshot-fixed", "cell-0")
	waiting := uuid.NewString()
	f.requestOp(t, operationRequest(env, ports.DeliveryOperationDeploy, uuid.NewString(), "v1"))
	f.requestOp(t, operationRequest(env, ports.DeliveryOperationDeploy, waiting, "v2"))
	_, err := f.admin.Exec(context.Background(), `UPDATE delivery_operations SET pending_snapshot = convert_to('{"roots":[]}', 'UTF8')
		WHERE environment_uid = $1 AND operation_id = $2`, env.UID, waiting)
	if pgCode(err) != "23514" {
		t.Fatalf("a new snapshot for a pending operation: %v, want 23514", err)
	}
}

// An operation that ran was recorded by delivery_begin_operation before this migration, with
// its digest on the revision only: a request with the same ID and request replays it, and
// another release is a conflict.
func TestDeliveryRequestReplaysAnOperationTheStartRecorded(t *testing.T) {
	f := newDeliveryOutboxFixture(t)
	env := f.environment(t, doutTenant, "pending-legacy", "cell-0")
	in := operationRequest(env, ports.DeliveryOperationDeploy, uuid.NewString(), "v1")
	f.beginOp(t, in)
	var legacy int
	if err := f.admin.QueryRow(context.Background(), `SELECT count(*) FROM delivery_operations
		WHERE operation_id = $1 AND request_digest IS NULL`, in.OperationID).Scan(&legacy); err != nil || legacy != 1 {
		t.Fatalf("operations started without a digest of their own = %d, %v; want 1", legacy, err)
	}
	if got := f.requestOp(t, in); got.Outcome != ports.DeliveryRequestReplayed || got.State != ports.DeliveryOperationInFlight || got.Revision != 1 {
		t.Fatalf("a request of the started operation = %+v, want replayed in flight at 1", got)
	}
	other := in
	other.ReleaseID = "rel-other"
	if _, err := f.tryRequest(t, other); !errors.Is(err, ports.ErrDeliveryOperationConflict) {
		t.Fatalf("another release under the started operation's ID: %v, want ErrDeliveryOperationConflict", err)
	}
}

// A cancellation of the operation in flight starts the one that waits, once.
func TestDeliveryCancelOfTheOperationInFlightStartsTheOneThatWaits(t *testing.T) {
	f := newDeliveryOutboxFixture(t)
	env := f.environment(t, doutTenant, "pending-cancel-running", "cell-0")
	running, waiting := uuid.NewString(), uuid.NewString()
	f.requestOp(t, operationRequest(env, ports.DeliveryOperationDeploy, running, "v1"))
	f.requestOp(t, operationRequest(env, ports.DeliveryOperationDeploy, waiting, "v2"))
	if got, err := f.outbox.Cancel(asTenant(doutTenant), env.UID, running); err != nil || got.Outcome != ports.DeliveryDecisionCancelled {
		t.Fatalf("cancel of the operation in flight = %+v, %v", got, err)
	}
	if row := f.operation(t, env, waiting); row.State != "in_flight" || row.Revision == nil || *row.Revision != 2 {
		t.Fatalf("the waiting operation after the cancel = %+v, want in flight at revision 2", row)
	}
	if all, pending := f.commandsOf(t, env); all != 2 || pending != 1 || f.lastRevision(t, env) != 2 {
		t.Fatalf("commands %d, pending %d, last revision %d; want 2, 1 and 2", all, pending, f.lastRevision(t, env))
	}
}

// The cancel of a pending operation and the end of the one in flight, in both orders, by the
// environment's row lock. The cancel first: the end finds nothing waiting and the environment
// runs nothing. The end first: the pending operation starts, and the cancel ends it in flight.
func TestDeliveryCancelOfAPendingOperationAndTheEndInBothOrders(t *testing.T) {
	t.Run("the cancel holds the lock", func(t *testing.T) {
		f := newDeliveryOutboxFixture(t)
		env := f.environment(t, doutTenant, "pending-cancel-race-c", "cell-0")
		running, waiting := uuid.NewString(), uuid.NewString()
		f.requestOp(t, operationRequest(env, ports.DeliveryOperationDeploy, running, "v1"))
		f.requestOp(t, operationRequest(env, ports.DeliveryOperationDeploy, waiting, "v2"))
		cancelTx, cancelPID := f.begin(t, doutTenant)
		var outcome string
		if err := cancelTx.Tx.QueryRow(asTenant(doutTenant), `SELECT outcome FROM delivery_cancel($1, $2, $3)`,
			doutTenant, env.UID, waiting).Scan(&outcome); err != nil || outcome != "cancelled" {
			t.Fatalf("cancel of the pending operation = %q, %v; want cancelled", outcome, err)
		}
		var endErr error
		done := make(chan struct{})
		go func() {
			defer close(done)
			_, _, endErr = f.tryFinish(t, finishing{env: env, operation: running,
				transition: ports.DeliveryTransitionFailed, reasonCode: events.FailureDelivery})
		}()
		f.waitBlockedCount(t, cancelPID, 1)
		if err := cancelTx.Tx.Commit(asTenant(doutTenant)); err != nil {
			t.Fatal(err)
		}
		<-done
		if endErr != nil {
			t.Fatalf("the end behind the cancel: %v", endErr)
		}
		if row := f.operation(t, env, waiting); row.State != "cancelled" || row.Revision != nil {
			t.Fatalf("the cancelled operation after the end = %+v, want cancelled with no revision", row)
		}
		if got := f.inflightOperation(t, env); got != "" || f.lastRevision(t, env) != 1 {
			t.Fatalf("in flight %q, last revision %d; want none and 1", got, f.lastRevision(t, env))
		}
	})
	t.Run("the end holds the lock", func(t *testing.T) {
		f := newDeliveryOutboxFixture(t)
		env := f.environment(t, doutTenant, "pending-cancel-race-e", "cell-0")
		running, waiting := uuid.NewString(), uuid.NewString()
		f.requestOp(t, operationRequest(env, ports.DeliveryOperationDeploy, running, "v1"))
		f.requestOp(t, operationRequest(env, ports.DeliveryOperationDeploy, waiting, "v2"))
		endTx, endPID := f.beginSettler(t)
		if _, _, err := finishIn(context.Background(), endTx.Tx, finishing{env: env, operation: running,
			transition: ports.DeliveryTransitionFailed, reasonCode: events.FailureDelivery}); err != nil {
			t.Fatal(err)
		}
		var got ports.DeliveryDecision
		var cancelErr error
		done := make(chan struct{})
		go func() {
			defer close(done)
			got, cancelErr = f.outbox.Cancel(asTenant(doutTenant), env.UID, waiting)
		}()
		f.waitBlockedCount(t, endPID, 1)
		if err := endTx.Tx.Commit(context.Background()); err != nil {
			t.Fatal(err)
		}
		<-done
		if cancelErr != nil || got.Outcome != ports.DeliveryDecisionCancelled || got.Revision != 2 {
			t.Fatalf("the cancel behind the end = %+v, %v; want the operation it started cancelled at revision 2", got, cancelErr)
		}
		if row := f.operation(t, env, waiting); row.State != "cancelled" || row.Revision == nil || *row.Revision != 2 {
			t.Fatalf("the cancelled operation = %+v, want cancelled at revision 2", row)
		}
		var command string
		if err := f.admin.QueryRow(context.Background(), `SELECT state FROM delivery_commands
			WHERE environment_uid = $1 AND revision = 2`, env.UID).Scan(&command); err != nil || command != "superseded" {
			t.Fatalf("the command of revision 2 = %q, %v; want superseded", command, err)
		}
		if got := f.inflightOperation(t, env); got != "" {
			t.Fatalf("in flight %q after the cancel, want none", got)
		}
	})
}

// A superseded operation never ran, so it holds no revision either: the rollback refuses
// while it is the only operation without one.
func TestDeliveryPendingOperationsRollbackRefusesWhileASupersededOneIsRecorded(t *testing.T) {
	f := newDeliveryOutboxFixture(t)
	env := f.environment(t, doutTenant, "pending-down-superseded", "cell-0")
	running, superseded, newest := uuid.NewString(), uuid.NewString(), uuid.NewString()
	f.requestOp(t, operationRequest(env, ports.DeliveryOperationDeploy, running, "v1"))
	f.requestOp(t, operationRequest(env, ports.DeliveryOperationDeploy, superseded, "v2"))
	f.requestOp(t, operationRequest(env, ports.DeliveryOperationDeploy, newest, "v3"))
	f.failInFlight(t, env, running)
	if row := f.operation(t, env, newest); row.State != "in_flight" {
		t.Fatalf("the newest request after the end = %+v, want in flight", row)
	}
	if row := f.operation(t, env, superseded); row.State != "superseded" || row.Revision != nil {
		t.Fatalf("the superseded request = %+v, want superseded with no revision", row)
	}
	ctx := context.Background()
	tx, err := f.owner(t).Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	_, err = tx.Exec(ctx, migrationStatements(t, "000113_delivery_pending_operations.down.sql"))
	_ = tx.Rollback(ctx)
	if pgCode(err) != "55000" || !strings.Contains(err.Error(), "without a revision") {
		t.Fatalf("the rollback with a superseded operation: %v, want 55000 naming the operations without a revision", err)
	}
}

// 000113 and its rollback take the three delivery tables they change at once and never wait
// while they hold one of them: a transaction that holds delivery_operations or
// delivery_revisions and then reads the environments goes on while the migration waits,
// instead of closing a cycle with it. The up migration runs over the schema it already made,
// so past its locks it stops at its first new column.
func TestThePendingOperationsMigrationWaitsHoldingNothing(t *testing.T) {
	for _, step := range []struct {
		file string
		want string
	}{
		{"000113_delivery_pending_operations.up.sql", "42701"},
		{"000113_delivery_pending_operations.down.sql", ""},
	} {
		for _, held := range []string{"delivery_operations", "delivery_revisions"} {
			t.Run(step.file+"/"+held, func(t *testing.T) {
				migrationWaitsHoldingNothing(t, step.file, step.want, held)
			})
		}
	}
}

// migrationsDownTo rolls the schema back to migration n, each rollback committed, and puts
// the migrations above n back when the test ends.
func migrationsDownTo(t *testing.T, owner *pgxpool.Pool, n int) {
	t.Helper()
	ctx := context.Background()
	apply := func(file string) error {
		tx, err := owner.Begin(ctx)
		if err != nil {
			return err
		}
		defer func() { _ = tx.Rollback(ctx) }()
		if _, err := tx.Exec(ctx, migrationStatements(t, file)); err != nil {
			return err
		}
		return tx.Commit(ctx)
	}
	var rolledBack []string
	t.Cleanup(func() {
		for i := len(rolledBack) - 1; i >= 0; i-- {
			up := strings.TrimSuffix(rolledBack[i], ".down.sql") + ".up.sql"
			if err := apply(up); err != nil {
				t.Errorf("%s again: %v", up, err)
				return
			}
		}
	})
	for _, down := range migrationsDownAbove(t, n) {
		if err := apply(down); err != nil {
			t.Fatalf("%s: %v", down, err)
		}
		rolledBack = append(rolledBack, down)
	}
}

func migrationWaitsHoldingNothing(t *testing.T, file, want, held string) {
	f := newDeliveryOutboxFixture(t)
	ctx := context.Background()
	if want == "" {
		// The rollback runs on the schema 000113 made: a later migration may replace a
		// function it drops (delivery_configuration_operations drops the request it defines). The schema comes back
		// before the fixture's cleanup, which deletes from tables the later ones made.
		migrationsDownTo(t, f.owner(t), 113)
	}
	holder, err := f.owner(t).Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = holder.Rollback(ctx) }()
	if _, err := holder.Exec(ctx, `LOCK TABLE `+held+` IN ROW EXCLUSIVE MODE`); err != nil {
		t.Fatal(err)
	}
	migration, err := f.owner(t).Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = migration.Rollback(ctx) }()
	var pid int32
	if err := migration.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&pid); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		_, err := migration.Exec(ctx, migrationStatements(t, file))
		done <- err
	}()
	// The migration is waiting: asleep between two tries, or, holding part of the
	// tables, on the lock the holder has.
	waitCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	for {
		var waiting bool
		if err := f.owner(t).QueryRow(waitCtx, `SELECT EXISTS (SELECT 1 FROM pg_stat_activity
			WHERE pid = $1 AND (wait_event = 'PgSleep' OR wait_event_type = 'Lock'))`, pid).Scan(&waiting); err != nil {
			t.Fatalf("the migration's wait: %v", err)
		}
		if waiting {
			break
		}
	}
	if _, err := holder.Exec(ctx, `SELECT count(*) FROM delivery_environments`); err != nil {
		t.Fatalf("the holder reads the environments while %s waits: %v", file, err)
	}
	if err := holder.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	err = <-done
	if want == "" && err != nil || want != "" && !isDeliverySQLState(err, want) {
		t.Fatalf("%s after the holder: %v, want %q", file, err, want)
	}
}

// supersededOnly reports whether the answer superseded op alone.
func supersededOnly(got ports.DeliveryRequestAnswer, op string) bool {
	return len(got.SupersededOperationIDs) == 1 && got.SupersededOperationIDs[0] == op
}
