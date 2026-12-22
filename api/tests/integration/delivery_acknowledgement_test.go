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

	"github.com/getloopscale/loop-runtime/api/internal/db"
	"github.com/getloopscale/loop-runtime/api/internal/db/store"
	"github.com/getloopscale/loop-runtime/api/internal/ports"
)

// Verified acknowledgements and statuses of the delivery outbox (migration 000093, #1094)
// against a real PostgreSQL, on the roles production uses. The guards are the ones
// formal/delivery/AckAttempt.tla (Accept needs the current lease, the expected UID and the
// expected digest) and StatusBinding.tla (Bind, Rebind, Receive) rely on; the mutants of
// StatusBinding name the tests below. The fixture is the outbox's (delivery_outbox_test.go).

// deliver records a revision of the environment and claims it for the environment's cell.
func (f deliveryOutboxFixture) deliver(t *testing.T, env ports.DeliveryEnvironment, operationID, content string) ports.ClaimedDeliveryCommand {
	t.Helper()
	f.record(t, doutTenant, deliveryRequest(doutTenant, env, operationID, content))
	got := f.claim(t, env.CellID)
	if len(got) != 1 {
		t.Fatalf("claim after recording %s = %+v, want one command", content, got)
	}
	return got[0]
}

func ackOf(c ports.ClaimedDeliveryCommand, uid string, generation int64) ports.DeliveryAck {
	return ports.DeliveryAck{Claim: claimOf(c), ResourceUID: uid, Generation: generation, SnapshotDigest: c.SnapshotDigest}
}

func statusOf(env ports.DeliveryEnvironment, uid string, seq, revision int64, ready bool) ports.DeliveryStatus {
	return ports.DeliveryStatus{
		CellID: env.CellID, EnvironmentUID: env.UID, ResourceUID: uid, Seq: seq,
		PlacementEpoch: env.PlacementEpoch, Revision: revision, Generation: revision, ObservedGeneration: revision,
		Ready: ready, SnapshotDigest: store.SnapshotDigest([]byte("status")),
	}
}

func (f deliveryOutboxFixture) cellState(t *testing.T, env ports.DeliveryEnvironment) ports.DeliveryCellState {
	t.Helper()
	states, err := f.outbox.CellStates(asTenant(doutTenant), doutTenant, env.UID)
	if err != nil || len(states) != 1 {
		t.Fatalf("cell states = %+v, %v; want one", states, err)
	}
	return states[0]
}

func (f deliveryOutboxFixture) acknowledge(t *testing.T, ack ports.DeliveryAck) {
	t.Helper()
	if err := f.dispatch.Acknowledge(context.Background(), ack); err != nil {
		t.Fatalf("acknowledge %s as %s: %v", ack.Claim.CommandID, ack.ResourceUID, err)
	}
}

func (f deliveryOutboxFixture) report(t *testing.T, st ports.DeliveryStatus) {
	t.Helper()
	if err := f.dispatch.ReportStatus(context.Background(), st); err != nil {
		t.Fatalf("status %d of %s: %v", st.Seq, st.ResourceUID, err)
	}
}

func (f deliveryOutboxFixture) commandState(t *testing.T, env ports.DeliveryEnvironment, id string) ports.DeliveryCommand {
	t.Helper()
	for _, c := range f.commands(t, doutTenant, env) {
		if c.ID == id {
			return c
		}
	}
	t.Fatalf("command %s not found", id)
	return ports.DeliveryCommand{}
}

// The first acknowledgement binds the UID the agent read back and records the key.
func TestDeliveryAcknowledgementBindsTheResource(t *testing.T) {
	f := newDeliveryOutboxFixture(t)
	env := f.environment(t, doutTenant, "ack-bind", "cell-0")
	held := f.deliver(t, env, uuid.NewString(), "a")
	f.acknowledge(t, ackOf(held, "uid-1", 1))

	if c := f.commandState(t, env, held.ID); c.State != ports.DeliveryCommandAcknowledged {
		t.Fatalf("state = %s, want acknowledged", c.State)
	}
	cs := f.cellState(t, env)
	if cs.BoundUID != "uid-1" || cs.AckedEpoch != 1 || cs.AckedRevision != 1 || cs.Status != nil {
		t.Fatalf("cell state = %+v", cs)
	}
	if got := f.claim(t, "cell-0"); len(got) != 0 {
		t.Fatalf("an acknowledged command was claimed: %+v", got)
	}
}

// The same reply sent again after a lost response is recognised, even after the claim
// expired; another reply under the same claim is not.
func TestDeliveryAcknowledgementSentAgainIsRecognised(t *testing.T) {
	f := newDeliveryOutboxFixture(t)
	env := f.environment(t, doutTenant, "ack-again", "cell-0")
	held := f.deliver(t, env, uuid.NewString(), "a")
	f.acknowledge(t, ackOf(held, "uid-1", 1))
	f.acknowledge(t, ackOf(held, "uid-1", 1))
	f.expire(t, held.ID)
	f.acknowledge(t, ackOf(held, "uid-1", 1))

	for name, ack := range map[string]ports.DeliveryAck{
		"another UID":        ackOf(held, "uid-2", 1),
		"another generation": ackOf(held, "uid-1", 2),
	} {
		if err := f.dispatch.Acknowledge(context.Background(), ack); !errors.Is(err, ports.ErrDeliveryClaimNotCurrent) {
			t.Errorf("%s under the acknowledging claim: err = %v, want ErrDeliveryClaimNotCurrent", name, err)
		}
	}
	if cs := f.cellState(t, env); cs.BoundUID != "uid-1" {
		t.Fatalf("bound UID = %s after replies sent again", cs.BoundUID)
	}
}

// Two acknowledgements of the same command at once, the second sent because the first's
// response was late: the second waits for the first and agrees with it.
func TestDeliveryConcurrentAcknowledgementsOfACommandAgree(t *testing.T) {
	f := newDeliveryOutboxFixture(t)
	env := f.environment(t, doutTenant, "ack-race", "cell-0")
	held := f.deliver(t, env, uuid.NewString(), "a")

	firstTx, firstPID := f.beginWorker(t)
	first := &store.PostgresDeliveryOutbox{DB: &db.PgxTxAdapter{Tx: firstTx}}
	if err := first.Acknowledge(context.Background(), ackOf(held, "uid-1", 1)); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	var secondErr error
	secondTx, secondPID := f.beginWorker(t)
	go func() {
		defer close(done)
		secondErr = (&store.PostgresDeliveryOutbox{DB: &db.PgxTxAdapter{Tx: secondTx}}).Acknowledge(context.Background(), ackOf(held, "uid-1", 1))
	}()
	waitBlockedBehind(t, f.worker, secondPID, firstPID, done)
	if err := firstTx.Commit(context.Background()); err != nil {
		t.Fatal(err)
	}
	<-done
	if secondErr != nil {
		t.Fatalf("the second acknowledgement = %v, want it recognised", secondErr)
	}
	if err := secondTx.Commit(context.Background()); err != nil {
		t.Fatal(err)
	}
}

// Only the command's current, unexpired claim acknowledges it (AckAttempt Accept), and a
// claim that could not is dropped.
func TestDeliveryAcknowledgementNeedsTheCurrentClaim(t *testing.T) {
	t.Run("expired", func(t *testing.T) {
		f := newDeliveryOutboxFixture(t)
		env := f.environment(t, doutTenant, "ack-expired", "cell-0")
		held := f.deliver(t, env, uuid.NewString(), "a")
		f.expire(t, held.ID)
		if err := f.dispatch.Acknowledge(context.Background(), ackOf(held, "uid-1", 1)); !errors.Is(err, ports.ErrDeliveryClaimNotCurrent) {
			t.Fatalf("err = %v, want ErrDeliveryClaimNotCurrent", err)
		}
		var claimID *string
		if err := f.admin.QueryRow(context.Background(), `SELECT claim_id::text FROM delivery_commands WHERE id = $1`, held.ID).Scan(&claimID); err != nil {
			t.Fatal(err)
		}
		if c := f.commandState(t, env, held.ID); c.State != ports.DeliveryCommandPending || claimID != nil {
			t.Fatalf("after an expired acknowledgement: state %s, claim %v", c.State, claimID)
		}
		if states, _ := f.outbox.CellStates(asTenant(doutTenant), doutTenant, env.UID); len(states) != 0 {
			t.Fatalf("an expired claim bound a UID: %+v", states)
		}
	})
	t.Run("replaced", func(t *testing.T) {
		f := newDeliveryOutboxFixture(t)
		env := f.environment(t, doutTenant, "ack-replaced", "cell-0")
		held := f.deliver(t, env, uuid.NewString(), "a")
		f.expire(t, held.ID)
		again := f.claim(t, "cell-0")
		if err := f.dispatch.Acknowledge(context.Background(), ackOf(held, "uid-1", 1)); !errors.Is(err, ports.ErrDeliveryClaimNotCurrent) {
			t.Fatalf("err = %v, want ErrDeliveryClaimNotCurrent", err)
		}
		f.acknowledge(t, ackOf(again[0], "uid-1", 1))
	})
	t.Run("superseded", func(t *testing.T) {
		f := newDeliveryOutboxFixture(t)
		env := f.environment(t, doutTenant, "ack-superseded", "cell-0")
		first := deliveryRequest(doutTenant, env, uuid.NewString(), "a")
		f.record(t, doutTenant, first)
		held := f.claim(t, "cell-0")[0]
		f.record(t, doutTenant, compensationRequest(doutTenant, env, first.OperationID, "b"))
		if err := f.dispatch.Acknowledge(context.Background(), ackOf(held, "uid-1", 1)); !errors.Is(err, ports.ErrDeliveryClaimNotCurrent) {
			t.Fatalf("err = %v, want ErrDeliveryClaimNotCurrent", err)
		}
	})
	t.Run("another cell", func(t *testing.T) {
		f := newDeliveryOutboxFixture(t)
		env := f.environment(t, doutTenant, "ack-cell", "cell-0")
		held := f.deliver(t, env, uuid.NewString(), "a")
		ack := ackOf(held, "uid-1", 1)
		ack.Claim.CellID = "cell-1"
		if err := f.dispatch.Acknowledge(context.Background(), ack); !errors.Is(err, ports.ErrDeliveryClaimNotCurrent) {
			t.Fatalf("err = %v, want ErrDeliveryClaimNotCurrent", err)
		}
		if c := f.commandState(t, env, held.ID); c.State != ports.DeliveryCommandPending {
			t.Fatalf("another cell's acknowledgement changed the command: %s", c.State)
		}
	})
}

// A claim that expires while the acknowledgement waits for the command's row does not
// acknowledge it.
func TestDeliveryAcknowledgementThatExpiresWhileWaitingIsRefused(t *testing.T) {
	f := newDeliveryOutboxFixture(t)
	env := f.environment(t, doutTenant, "ack-wait", "cell-0")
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
	done := make(chan struct{})
	var ackErr error
	go func() {
		defer close(done)
		ackErr = (&store.PostgresDeliveryOutbox{DB: &db.PgxTxAdapter{Tx: waiterTx}}).Acknowledge(context.Background(), ackOf(held[0], "uid-1", 1))
	}()
	waitBlockedBehind(t, f.worker, waiterPID, holderPID, done)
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
	if !errors.Is(ackErr, ports.ErrDeliveryClaimNotCurrent) {
		t.Fatalf("acknowledgement under a claim that expired during the wait = %v, want ErrDeliveryClaimNotCurrent", ackErr)
	}
}

// A read-back digest other than the command's blocks the command, binds nothing, and the
// same reply sent again gets the same answer (AckAttempt Accept needs the expected digest).
func TestDeliveryDivergentDigestBlocksTheCommand(t *testing.T) {
	f := newDeliveryOutboxFixture(t)
	env := f.environment(t, doutTenant, "ack-digest", "cell-0")
	held := f.deliver(t, env, uuid.NewString(), "a")
	ack := ackOf(held, "uid-1", 1)
	ack.SnapshotDigest = store.SnapshotDigest([]byte("other manifests"))
	for i := 0; i < 2; i++ {
		if err := f.dispatch.Acknowledge(context.Background(), ack); !errors.Is(err, ports.ErrDeliveryDigestDiverged) {
			t.Fatalf("reply %d: err = %v, want ErrDeliveryDigestDiverged", i+1, err)
		}
	}
	if c := f.commandState(t, env, held.ID); c.State != ports.DeliveryCommandBlocked || !strings.Contains(c.LastError, "digest") {
		t.Fatalf("command = %+v, want blocked with the digests", c)
	}
	if states, _ := f.outbox.CellStates(asTenant(doutTenant), doutTenant, env.UID); len(states) != 0 {
		t.Fatalf("a divergent digest bound a UID: %+v", states)
	}
	f.makeDue(t, held.ID)
	if got := f.claim(t, "cell-0"); len(got) != 0 {
		t.Fatalf("a blocked command was claimed: %+v", got)
	}
}

// An acknowledgement naming a UID other than the bound one is refused unless it shows the
// bound one gone, and changes nothing (AckAttempt Accept needs the expected UID).
func TestDeliveryAcknowledgementOfAnotherUIDIsRefused(t *testing.T) {
	f := newDeliveryOutboxFixture(t)
	env := f.environment(t, doutTenant, "ack-uid", "cell-0")
	first := uuid.NewString()
	f.acknowledge(t, ackOf(f.deliver(t, env, first, "a"), "uid-1", 1))
	f.settle(t, doutTenant, env, first)
	held := f.deliver(t, env, uuid.NewString(), "b")

	wrongReplaces := ackOf(held, "uid-2", 1)
	wrongReplaces.ReplacesUID = "uid-9"
	for name, ack := range map[string]ports.DeliveryAck{"no replaced UID": ackOf(held, "uid-2", 1), "another replaced UID": wrongReplaces} {
		if err := f.dispatch.Acknowledge(context.Background(), ack); !errors.Is(err, ports.ErrDeliveryUIDNotBound) {
			t.Fatalf("%s: err = %v, want ErrDeliveryUIDNotBound", name, err)
		}
	}
	if c := f.commandState(t, env, held.ID); c.State != ports.DeliveryCommandPending {
		t.Fatalf("a refused acknowledgement changed the command: %s", c.State)
	}
	cs := f.cellState(t, env)
	if cs.BoundUID != "uid-1" || cs.AckedRevision != 1 {
		t.Fatalf("a refused acknowledgement changed the cell state: %+v", cs)
	}
	f.acknowledge(t, ackOf(held, "uid-1", 2))
	if cs := f.cellState(t, env); cs.AckedRevision != 2 {
		t.Fatalf("acknowledged revision = %d, want 2", cs.AckedRevision)
	}
}

// A rebinding never binds a UID an earlier rebinding replaced (StatusBinding Rebind needs
// the new UID not retired).
func TestDeliveryRebindingToAReplacedUIDIsRefused(t *testing.T) {
	f := newDeliveryOutboxFixture(t)
	env := f.environment(t, doutTenant, "rebind-retired", "cell-0")
	op1, op2 := uuid.NewString(), uuid.NewString()
	f.acknowledge(t, ackOf(f.deliver(t, env, op1, "a"), "uid-1", 1))
	f.settle(t, doutTenant, env, op1)
	rebind := ackOf(f.deliver(t, env, op2, "b"), "uid-2", 1)
	rebind.ReplacesUID = "uid-1"
	f.acknowledge(t, rebind)
	f.settle(t, doutTenant, env, op2)

	held := f.deliver(t, env, uuid.NewString(), "c")
	back := ackOf(held, "uid-1", 3)
	back.ReplacesUID = "uid-2"
	if err := f.dispatch.Acknowledge(context.Background(), back); !errors.Is(err, ports.ErrDeliveryUIDRetired) {
		t.Fatalf("rebinding the replaced UID: err = %v, want ErrDeliveryUIDRetired", err)
	}
	if cs := f.cellState(t, env); cs.BoundUID != "uid-2" {
		t.Fatalf("bound UID = %s, want uid-2", cs.BoundUID)
	}
}

// A status of a replaced UID is never accepted again, whatever its sequence
// (StatusBinding Receive needs the bound UID).
func TestDeliveryStatusOfAReplacedUIDIsRefused(t *testing.T) {
	f := newDeliveryOutboxFixture(t)
	env := f.environment(t, doutTenant, "status-replaced", "cell-0")
	op1 := uuid.NewString()
	f.acknowledge(t, ackOf(f.deliver(t, env, op1, "a"), "uid-1", 1))
	f.report(t, statusOf(env, "uid-1", 5, 1, true))
	f.settle(t, doutTenant, env, op1)
	rebind := ackOf(f.deliver(t, env, uuid.NewString(), "b"), "uid-2", 1)
	rebind.ReplacesUID = "uid-1"
	f.acknowledge(t, rebind)

	if err := f.dispatch.ReportStatus(context.Background(), statusOf(env, "uid-1", 6, 2, true)); !errors.Is(err, ports.ErrDeliveryStatusStale) {
		t.Fatalf("status of the replaced UID: err = %v, want ErrDeliveryStatusStale", err)
	}
	f.report(t, statusOf(env, "uid-2", 6, 2, false))
	if cs := f.cellState(t, env); cs.Status == nil || cs.Status.ResourceUID != "uid-2" || cs.AcceptedSeq != 6 {
		t.Fatalf("cell state = %+v, want uid-2's status 6", cs)
	}
}

// A rebinding forgets the status taken from the old UID and keeps the accepted sequence
// (StatusBinding Rebind invalidates what was accepted).
func TestDeliveryRebindingForgetsTheOldStatus(t *testing.T) {
	f := newDeliveryOutboxFixture(t)
	env := f.environment(t, doutTenant, "rebind-forget", "cell-0")
	op1 := uuid.NewString()
	f.acknowledge(t, ackOf(f.deliver(t, env, op1, "a"), "uid-1", 1))
	f.report(t, statusOf(env, "uid-1", 7, 1, true))
	f.settle(t, doutTenant, env, op1)
	rebind := ackOf(f.deliver(t, env, uuid.NewString(), "b"), "uid-2", 1)
	rebind.ReplacesUID = "uid-1"
	f.acknowledge(t, rebind)

	cs := f.cellState(t, env)
	if cs.Status != nil || cs.BoundUID != "uid-2" || cs.AcceptedSeq != 7 {
		t.Fatalf("after the rebinding: %+v, want no status, uid-2 bound, sequence 7 kept", cs)
	}
}

// The plan's decisive test for the status sequence (section 4.3): the cell reported up to
// 40, the resource is recreated with the same generation, and old and new statuses arrive
// out of order. Only the new binding, above 40, is heard. The rebinding's acknowledgement
// is sent again after a lost response, and a newer revision is delivered after a leader
// change, where the expired claim's acknowledgement is refused.
func TestStatusSequenceSurvivesResourceRecreation(t *testing.T) {
	f := newDeliveryOutboxFixture(t)
	env := f.environment(t, doutTenant, "status-recreate", "cell-0")
	op1, op2 := uuid.NewString(), uuid.NewString()
	f.acknowledge(t, ackOf(f.deliver(t, env, op1, "a"), "uid-1", 1))
	f.report(t, statusOf(env, "uid-1", 40, 1, true))
	f.settle(t, doutTenant, env, op1)

	rebind := ackOf(f.deliver(t, env, op2, "b"), "uid-2", 1)
	rebind.ReplacesUID = "uid-1"
	f.acknowledge(t, rebind)
	f.acknowledge(t, rebind) // the response to the first was lost

	for _, m := range []struct {
		uid  string
		seq  int64
		want error
	}{
		{"uid-1", 41, ports.ErrDeliveryStatusStale},
		{"uid-2", 39, ports.ErrDeliveryStatusStale},
		{"uid-2", 40, ports.ErrDeliveryStatusStale},
		{"uid-2", 42, nil},
		{"uid-1", 43, ports.ErrDeliveryStatusStale},
		{"uid-2", 41, ports.ErrDeliveryStatusStale},
		{"uid-2", 44, nil},
	} {
		err := f.dispatch.ReportStatus(context.Background(), statusOf(env, m.uid, m.seq, 2, true))
		if !errors.Is(err, m.want) || (m.want == nil && err != nil) {
			t.Fatalf("status %d of %s: err = %v, want %v", m.seq, m.uid, err, m.want)
		}
	}
	cs := f.cellState(t, env)
	if cs.AcceptedSeq != 44 || cs.Status == nil || cs.Status.ResourceUID != "uid-2" {
		t.Fatalf("cell state = %+v, want uid-2 at 44", cs)
	}

	// Leader change: the dispatcher that held the claim is gone, its lease passes, the new
	// leader's claim is the one that acknowledges.
	f.settle(t, doutTenant, env, op2)
	old := f.deliver(t, env, uuid.NewString(), "c")
	f.expire(t, old.ID)
	current := f.claim(t, "cell-0")
	if err := f.dispatch.Acknowledge(context.Background(), ackOf(old, "uid-2", 2)); !errors.Is(err, ports.ErrDeliveryClaimNotCurrent) {
		t.Fatalf("acknowledgement under the expired claim: err = %v, want ErrDeliveryClaimNotCurrent", err)
	}
	f.acknowledge(t, ackOf(current[0], "uid-2", 2))
	if cs := f.cellState(t, env); cs.AckedRevision != 3 || cs.BoundUID != "uid-2" {
		t.Fatalf("cell state = %+v, want revision 3 acknowledged on uid-2", cs)
	}
}

// A status of a key the cell has not acknowledged waits: refused as ahead, then accepted
// with the same sequence once the acknowledgement arrives. A status of an older epoch is
// stale.
func TestDeliveryStatusAheadOfTheAcknowledgementWaits(t *testing.T) {
	f := newDeliveryOutboxFixture(t)
	env := f.environment(t, doutTenant, "status-ahead", "cell-0")
	if err := f.dispatch.ReportStatus(context.Background(), statusOf(env, "uid-1", 1, 1, false)); !errors.Is(err, ports.ErrDeliveryStatusAheadOfAck) {
		t.Fatalf("status before any acknowledgement: err = %v, want ErrDeliveryStatusAheadOfAck", err)
	}
	op1 := uuid.NewString()
	f.acknowledge(t, ackOf(f.deliver(t, env, op1, "a"), "uid-1", 1))
	f.settle(t, doutTenant, env, op1)
	held := f.deliver(t, env, uuid.NewString(), "b")
	if err := f.dispatch.ReportStatus(context.Background(), statusOf(env, "uid-1", 2, 2, true)); !errors.Is(err, ports.ErrDeliveryStatusAheadOfAck) {
		t.Fatalf("status of revision 2 before its acknowledgement: err = %v, want ErrDeliveryStatusAheadOfAck", err)
	}
	newer := statusOf(env, "uid-1", 2, 1, true)
	newer.PlacementEpoch = 2
	if err := f.dispatch.ReportStatus(context.Background(), newer); !errors.Is(err, ports.ErrDeliveryStatusAheadOfAck) {
		t.Fatalf("status of an epoch not acknowledged: err = %v, want ErrDeliveryStatusAheadOfAck", err)
	}
	f.acknowledge(t, ackOf(held, "uid-1", 2))
	f.report(t, statusOf(env, "uid-1", 2, 2, true))
	if cs := f.cellState(t, env); cs.Status == nil || cs.Status.Revision != 2 || !cs.Status.Ready {
		t.Fatalf("cell state = %+v, want revision 2 ready", cs)
	}
}

// A status and a rebinding at once, in both orders: a status accepted first is forgotten by
// the rebinding; a status of the old UID that waits behind the rebinding is refused.
func TestDeliveryStatusAndRebindingInBothOrders(t *testing.T) {
	setup := func(t *testing.T, name string) (deliveryOutboxFixture, ports.DeliveryEnvironment, ports.DeliveryAck) {
		f := newDeliveryOutboxFixture(t)
		env := f.environment(t, doutTenant, name, "cell-0")
		op1 := uuid.NewString()
		f.acknowledge(t, ackOf(f.deliver(t, env, op1, "a"), "uid-1", 1))
		f.settle(t, doutTenant, env, op1)
		rebind := ackOf(f.deliver(t, env, uuid.NewString(), "b"), "uid-2", 1)
		rebind.ReplacesUID = "uid-1"
		return f, env, rebind
	}
	t.Run("status first", func(t *testing.T) {
		f, env, rebind := setup(t, "order-status")
		statusTx, statusPID := f.beginWorker(t)
		if err := (&store.PostgresDeliveryOutbox{DB: &db.PgxTxAdapter{Tx: statusTx}}).ReportStatus(context.Background(), statusOf(env, "uid-1", 9, 1, true)); err != nil {
			t.Fatal(err)
		}
		rebindTx, rebindPID := f.beginWorker(t)
		done := make(chan struct{})
		var rebindErr error
		go func() {
			defer close(done)
			rebindErr = (&store.PostgresDeliveryOutbox{DB: &db.PgxTxAdapter{Tx: rebindTx}}).Acknowledge(context.Background(), rebind)
		}()
		waitBlockedBehind(t, f.worker, rebindPID, statusPID, done)
		if err := statusTx.Commit(context.Background()); err != nil {
			t.Fatal(err)
		}
		<-done
		if rebindErr != nil {
			t.Fatal(rebindErr)
		}
		if err := rebindTx.Commit(context.Background()); err != nil {
			t.Fatal(err)
		}
		if cs := f.cellState(t, env); cs.Status != nil || cs.BoundUID != "uid-2" || cs.AcceptedSeq != 9 {
			t.Fatalf("cell state = %+v, want the status forgotten and sequence 9 kept", cs)
		}
	})
	t.Run("rebinding first", func(t *testing.T) {
		f, env, rebind := setup(t, "order-rebind")
		rebindTx, rebindPID := f.beginWorker(t)
		if err := (&store.PostgresDeliveryOutbox{DB: &db.PgxTxAdapter{Tx: rebindTx}}).Acknowledge(context.Background(), rebind); err != nil {
			t.Fatal(err)
		}
		statusTx, statusPID := f.beginWorker(t)
		done := make(chan struct{})
		var statusErr error
		go func() {
			defer close(done)
			statusErr = (&store.PostgresDeliveryOutbox{DB: &db.PgxTxAdapter{Tx: statusTx}}).ReportStatus(context.Background(), statusOf(env, "uid-1", 9, 1, true))
		}()
		waitBlockedBehind(t, f.worker, statusPID, rebindPID, done)
		if err := rebindTx.Commit(context.Background()); err != nil {
			t.Fatal(err)
		}
		<-done
		if !errors.Is(statusErr, ports.ErrDeliveryStatusStale) {
			t.Fatalf("status of the old UID behind the rebinding: err = %v, want ErrDeliveryStatusStale", statusErr)
		}
		_ = statusTx.Rollback(context.Background())
		if cs := f.cellState(t, env); cs.Status != nil || cs.AcceptedSeq != 0 {
			t.Fatalf("cell state = %+v, want nothing accepted", cs)
		}
	})
}

// A retirement is confirmed by its cleanup, which the outbox does not carry yet.
func TestDeliveryAcknowledgementOfARetirementIsRefused(t *testing.T) {
	f := newDeliveryOutboxFixture(t)
	env := f.environment(t, doutTenant, "ack-retire", "cell-0")
	rev := f.record(t, doutTenant, deliveryRequest(doutTenant, env, uuid.NewString(), "a"))
	if _, err := f.worker.Exec(context.Background(), `INSERT INTO delivery_commands
		(tenant_id, environment_uid, cell_id, placement_epoch, revision, revision_cell_id, kind, snapshot_digest)
		VALUES ($1, $2, 'cell-1', $3, 1, 'cell-0', 'retire', $4)`, doutTenant, env.UID, rev.PlacementEpoch, rev.SnapshotDigest); err != nil {
		t.Fatal(err)
	}
	held := f.claim(t, "cell-1")
	if len(held) != 1 || held[0].Kind != ports.DeliveryCommandRetire {
		t.Fatalf("claimed %+v, want the retirement", held)
	}
	if err := f.dispatch.Acknowledge(context.Background(), ackOf(held[0], "uid-1", 1)); !errors.Is(err, ports.ErrDeliveryOperationNotSupported) {
		t.Fatalf("err = %v, want ErrDeliveryOperationNotSupported", err)
	}
}

// Another tenant sees none of the environment's cell states or retired UIDs.
func TestDeliveryCellStatesAreScopedToTheTenant(t *testing.T) {
	f := newDeliveryOutboxFixture(t)
	env := f.environment(t, doutTenant, "status-tenant", "cell-0")
	op1 := uuid.NewString()
	f.acknowledge(t, ackOf(f.deliver(t, env, op1, "a"), "uid-1", 1))
	f.settle(t, doutTenant, env, op1)
	rebind := ackOf(f.deliver(t, env, uuid.NewString(), "b"), "uid-2", 1)
	rebind.ReplacesUID = "uid-1"
	f.acknowledge(t, rebind)

	for _, named := range []string{doutTenant, doutOther} {
		states, err := f.outbox.CellStates(asTenant(doutOther), named, env.UID)
		if err != nil || len(states) != 0 {
			t.Fatalf("cell states seen by %s naming %s = %+v, %v", doutOther, named, states, err)
		}
	}
	for _, table := range []string{"delivery_cell_states", "delivery_retired_uids"} {
		var n int
		if err := f.request.QueryRow(asTenant(doutOther), `SELECT count(*) FROM `+table+` WHERE environment_uid = $1`, env.UID).Scan(&n); err != nil {
			t.Fatal(err)
		}
		if n != 0 {
			t.Fatalf("%s sees %d rows of %s", doutOther, n, table)
		}
	}
}

// The request role only reads cell states and retired UIDs; the worker role never deletes
// them, never rewrites a retired UID, and never moves a cell state to another environment,
// cell or tenant.
func TestDeliveryAcknowledgementRecordsAreImmutable(t *testing.T) {
	f := newDeliveryOutboxFixture(t)
	env := f.environment(t, doutTenant, "ack-immutable", "cell-0")
	op1 := uuid.NewString()
	f.acknowledge(t, ackOf(f.deliver(t, env, op1, "a"), "uid-1", 1))
	f.settle(t, doutTenant, env, op1)
	rebind := ackOf(f.deliver(t, env, uuid.NewString(), "b"), "uid-2", 1)
	rebind.ReplacesUID = "uid-1"
	f.acknowledge(t, rebind)

	api := []string{
		`UPDATE delivery_cell_states SET accepted_seq = 0 WHERE environment_uid = $1`,
		`UPDATE delivery_cell_states SET bound_uid = 'uid-1' WHERE environment_uid = $1`,
		`INSERT INTO delivery_retired_uids (environment_uid, cell_id, tenant_id, resource_uid) VALUES ($1, 'cell-0', 'tn-dout-a', 'uid-x')`,
		`DELETE FROM delivery_retired_uids WHERE environment_uid = $1`,
		`UPDATE delivery_commands SET acked_resource_uid = 'uid-x' WHERE environment_uid = $1`,
	}
	worker := []string{
		`DELETE FROM delivery_cell_states WHERE environment_uid = $1`,
		`DELETE FROM delivery_retired_uids WHERE environment_uid = $1`,
		`UPDATE delivery_retired_uids SET resource_uid = 'uid-x' WHERE environment_uid = $1`,
		`UPDATE delivery_cell_states SET tenant_id = 'tn-x' WHERE environment_uid = $1`,
		`UPDATE delivery_cell_states SET cell_id = 'cell-1' WHERE environment_uid = $1`,
		`UPDATE delivery_cell_states SET environment_uid = gen_random_uuid() WHERE environment_uid = $1`,
	}
	for _, q := range api {
		if _, err := f.request.Exec(asTenant(doutTenant), q, env.UID); err == nil || !strings.Contains(err.Error(), "permission denied") {
			t.Errorf("loop_runtime_api ran %q: %v, want permission denied", q, err)
		}
	}
	for _, q := range worker {
		if _, err := f.worker.Exec(context.Background(), q, env.UID); err == nil || !strings.Contains(err.Error(), "permission denied") {
			t.Errorf("loop_runtime_worker ran %q: %v, want permission denied", q, err)
		}
	}
}

// The database holds what the store relies on: a cell state belongs to its environment's
// tenant, its last status comes from the bound UID, and an acknowledged command names what
// was read back under its claim.
func TestDeliveryCellStateConstraints(t *testing.T) {
	f := newDeliveryOutboxFixture(t)
	env := f.environment(t, doutTenant, "ack-constraints", "cell-0")
	held := f.deliver(t, env, uuid.NewString(), "a")
	f.acknowledge(t, ackOf(held, "uid-1", 1))

	cases := map[string]struct {
		sql  string
		want string
	}{
		"a cell state of another tenant": {`INSERT INTO delivery_cell_states (environment_uid, cell_id, tenant_id, bound_uid, acked_epoch, acked_revision)
			VALUES ($1, 'cell-1', 'tn-dout-b', 'uid-1', 1, 1)`, "delivery_cell_states_environment"},
		"a retired UID of another tenant": {`INSERT INTO delivery_retired_uids (environment_uid, cell_id, tenant_id, resource_uid)
			VALUES ($1, 'cell-0', 'tn-dout-b', 'uid-0')`, "delivery_retired_uids_environment"},
		"a status from another UID": {`UPDATE delivery_cell_states SET status_uid = 'uid-9', status_epoch = 1, status_revision = 1,
			status_received_at = now() WHERE environment_uid = $1`, "delivery_cell_states_status_from_bound"},
		"half a status": {`UPDATE delivery_cell_states SET status_uid = 'uid-1' WHERE environment_uid = $1`, "delivery_cell_states_status_whole"},
		"an acknowledgement without its read-back": {`UPDATE delivery_commands SET acked_resource_uid = NULL WHERE environment_uid = $1`, "delivery_commands_acked"},
		"an acknowledgement without its claim":     {`UPDATE delivery_commands SET claim_id = NULL, claim_expires_at = NULL WHERE environment_uid = $1`, "delivery_commands_acked_by_claim"},
	}
	for name, c := range cases {
		if _, err := f.worker.Exec(context.Background(), c.sql, env.UID); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s was stored: %v, want %s", name, err, c.want)
		}
	}
}

// Acknowledgements and statuses the outbox cannot take are refused before any statement.
func TestDeliveryInvalidAcknowledgementsAndStatusesAreRefused(t *testing.T) {
	f := newDeliveryOutboxFixture(t)
	env := f.environment(t, doutTenant, "ack-invalid", "cell-0")
	held := f.deliver(t, env, uuid.NewString(), "a")
	acks := map[string]func(*ports.DeliveryAck){
		"no UID":           func(a *ports.DeliveryAck) { a.ResourceUID = "" },
		"no generation":    func(a *ports.DeliveryAck) { a.Generation = 0 },
		"digest not hex":   func(a *ports.DeliveryAck) { a.SnapshotDigest = "x" },
		"replacing itself": func(a *ports.DeliveryAck) { a.ReplacesUID = a.ResourceUID },
		"claim not a UUID": func(a *ports.DeliveryAck) { a.Claim.ClaimID = "c" },
		"claim of no cell": func(a *ports.DeliveryAck) { a.Claim.CellID = "" },
		"command not UUID": func(a *ports.DeliveryAck) { a.Claim.CommandID = "c" },
	}
	for name, mutate := range acks {
		ack := ackOf(held, "uid-1", 1)
		mutate(&ack)
		err := f.dispatch.Acknowledge(context.Background(), ack)
		if err == nil || errors.Is(err, ports.ErrDeliveryClaimNotCurrent) || errors.Is(err, ports.ErrDeliveryDigestDiverged) {
			t.Errorf("%s: err = %v, want a refusal before the claim is read", name, err)
		}
	}
	if c := f.commandState(t, env, held.ID); c.State != ports.DeliveryCommandPending {
		t.Fatalf("invalid acknowledgements changed the command: %s", c.State)
	}
	statuses := map[string]func(*ports.DeliveryStatus){
		"no cell":          func(s *ports.DeliveryStatus) { s.CellID = "" },
		"no UID":           func(s *ports.DeliveryStatus) { s.ResourceUID = "" },
		"no sequence":      func(s *ports.DeliveryStatus) { s.Seq = 0 },
		"no epoch":         func(s *ports.DeliveryStatus) { s.PlacementEpoch = 0 },
		"no revision":      func(s *ports.DeliveryStatus) { s.Revision = 0 },
		"digest not hex":   func(s *ports.DeliveryStatus) { s.SnapshotDigest = "x" },
		"environment UUID": func(s *ports.DeliveryStatus) { s.EnvironmentUID = "e" },
	}
	for name, mutate := range statuses {
		st := statusOf(env, "uid-1", 1, 1, true)
		mutate(&st)
		err := f.dispatch.ReportStatus(context.Background(), st)
		if err == nil || errors.Is(err, ports.ErrDeliveryStatusStale) || errors.Is(err, ports.ErrDeliveryStatusAheadOfAck) {
			t.Errorf("status with %s: err = %v, want a refusal before the cell state is read", name, err)
		}
	}
}
