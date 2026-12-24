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
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/getloopscale/loop-runtime/api/internal/db"
	"github.com/getloopscale/loop-runtime/api/internal/db/generated"
	"github.com/getloopscale/loop-runtime/api/internal/db/store"
	"github.com/getloopscale/loop-runtime/api/internal/ports"
)

// Verified acknowledgements and statuses of the delivery outbox (migrations 000093 and
// 000099, #1094) against a real PostgreSQL, on the roles production uses. The guards are the
// ones formal/delivery/AckAttempt.tla (Accept needs the current lease and the expected
// digest) and StatusBinding.tla (Ack, Receive, RequestRebind) rely on; the rebind's own
// tests are in delivery_status_binding_test.go. The fixture is the outbox's
// (delivery_outbox_test.go).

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

// testRecord is the status record the helpers read back, unless a test names another.
const testRecord = "rec-1"

func ackOf(c ports.ClaimedDeliveryCommand, uid string, generation int64) ports.DeliveryAck {
	return ackPair(c, uid, testRecord, generation)
}

// ackPair is ackOf with the record the agent read back named.
func ackPair(c ports.ClaimedDeliveryCommand, uid, record string, generation int64) ports.DeliveryAck {
	return ports.DeliveryAck{Claim: claimOf(c), ResourceUID: uid, RecordUID: record, Generation: generation, SnapshotDigest: c.SnapshotDigest}
}

func statusOf(env ports.DeliveryEnvironment, uid string, seq, revision int64, ready bool) ports.DeliveryStatus {
	return ports.DeliveryStatus{
		CellID: env.CellID, EnvironmentUID: env.UID, ResourceUID: uid, RecordUID: testRecord, Seq: seq,
		PlacementEpoch: env.PlacementEpoch, Revision: revision, Generation: revision, ObservedGeneration: revision,
		Ready: ready, SnapshotDigest: store.SnapshotDigest([]byte("status")),
	}
}

// status is statusOf with the digest the outbox recorded for the environment's revision,
// the digest the cell reads back when it holds that revision.
func (f deliveryOutboxFixture) status(t *testing.T, env ports.DeliveryEnvironment, uid string, seq, revision int64, ready bool) ports.DeliveryStatus {
	t.Helper()
	st := statusOf(env, uid, seq, revision, ready)
	if err := f.admin.QueryRow(context.Background(), `SELECT snapshot_digest FROM delivery_revisions
		WHERE environment_uid = $1 AND revision = $2`, env.UID, revision).Scan(&st.SnapshotDigest); err != nil && !errors.Is(err, pgx.ErrNoRows) {
		t.Fatal(err)
	}
	return st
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

// The first acknowledgement binds the pair the agent read back, at binding generation 1,
// and records the key.
func TestDeliveryAcknowledgementBindsTheResource(t *testing.T) {
	f := newDeliveryOutboxFixture(t)
	env := f.environment(t, doutTenant, "ack-bind", "cell-0")
	held := f.deliver(t, env, uuid.NewString(), "a")
	f.acknowledge(t, ackOf(held, "uid-1", 1))

	if c := f.commandState(t, env, held.ID); c.State != ports.DeliveryCommandAcknowledged {
		t.Fatalf("state = %s, want acknowledged", c.State)
	}
	cs := f.cellState(t, env)
	if cs.BoundUID != "uid-1" || cs.BoundRecordUID != testRecord || cs.BindingGeneration != 1 ||
		cs.AckedEpoch != 1 || cs.AckedRevision != 1 || cs.Status != nil {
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
	f.record(t, doutTenant, deliveryRequest(doutTenant, env, uuid.NewString(), "a"))
	claimed, err := f.dispatch.Claim(context.Background(), "cell-0", 2*time.Second, 1)
	if err != nil || len(claimed) != 1 {
		t.Fatalf("claim = %+v, %v", claimed, err)
	}
	held := claimed[0]
	f.acknowledge(t, ackOf(held, "uid-1", 1))
	f.acknowledge(t, ackOf(held, "uid-1", 1))
	// An acknowledged command never changes, so its claim expires only as the database's
	// clock passes it.
	for expired := false; !expired; {
		if err := f.admin.QueryRow(context.Background(),
			`SELECT clock_timestamp() > claim_expires_at FROM delivery_commands WHERE id = $1`, held.ID).Scan(&expired); err != nil {
			t.Fatal(err)
		}
	}
	f.acknowledge(t, ackOf(held, "uid-1", 1))

	otherClaim := ackOf(held, "uid-1", 1)
	otherClaim.Claim.ClaimID = uuid.NewString()
	anotherDigest := ackOf(held, "uid-1", 1)
	anotherDigest.SnapshotDigest = store.SnapshotDigest([]byte("other manifests"))
	anotherCell := ackOf(held, "uid-1", 1)
	anotherCell.Claim.CellID = "cell-1"
	for name, ack := range map[string]ports.DeliveryAck{
		"another UID":        ackOf(held, "uid-2", 1),
		"another record":     ackPair(held, "uid-1", "rec-2", 1),
		"another generation": ackOf(held, "uid-1", 2),
		"another claim":      otherClaim,
		"another digest":     anotherDigest,
		"another cell":       anotherCell,
	} {
		if err := f.dispatch.Acknowledge(context.Background(), ack); !errors.Is(err, ports.ErrDeliveryClaimNotCurrent) {
			t.Errorf("%s under the acknowledging claim: err = %v, want ErrDeliveryClaimNotCurrent", name, err)
		}
	}
	if cs := f.cellState(t, env); cs.BoundUID != "uid-1" || cs.BoundRecordUID != testRecord || cs.BindingGeneration != 1 {
		t.Fatalf("cell state = %+v after replies sent again, want uid-1 and %s at generation 1", cs, testRecord)
	}
}

// Two acknowledgements of the same command at once, the second sent because the first's
// response was late: both wait for the command's row, one acknowledges and the other
// recognises it.
func TestDeliveryConcurrentAcknowledgementsOfACommandAgree(t *testing.T) {
	f := newDeliveryOutboxFixture(t)
	env := f.environment(t, doutTenant, "ack-race", "cell-0")
	held := f.deliver(t, env, uuid.NewString(), "a")

	holder, holderPID := f.beginAdmin(t)
	if _, err := holder.Exec(context.Background(), `SELECT 1 FROM delivery_commands WHERE id = $1 FOR UPDATE`, held.ID); err != nil {
		t.Fatal(err)
	}
	errs := make([]error, 2)
	done := make([]chan struct{}, 2)
	for i := range errs {
		done[i] = make(chan struct{})
		go func(i int) {
			defer close(done[i])
			errs[i] = f.dispatch.Acknowledge(context.Background(), ackOf(held, "uid-1", 1))
		}(i)
	}
	f.waitBlockedCount(t, holderPID, 2)
	if err := holder.Commit(context.Background()); err != nil {
		t.Fatal(err)
	}
	for i := range errs {
		<-done[i]
		if errs[i] != nil {
			t.Fatalf("acknowledgement %d = %v, want both to agree", i+1, errs[i])
		}
	}
	if c := f.commandState(t, env, held.ID); c.State != ports.DeliveryCommandAcknowledged {
		t.Fatalf("state = %s, want acknowledged", c.State)
	}
}

// waitBlockedCount returns once n worker backends wait for a lock: the first behind the
// holder, the next ones behind the holder or in the row's queue behind the first.
func (f deliveryOutboxFixture) waitBlockedCount(t *testing.T, holder int32, n int) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	for {
		var got int
		// Only backends waiting behind the holder count: directly, or behind another backend
		// that waits for it.
		if err := f.worker.QueryRow(ctx, `SELECT count(*) FROM pg_stat_activity a
			WHERE $1::int = ANY(pg_blocking_pids(a.pid))
			   OR EXISTS (SELECT 1 FROM unnest(pg_blocking_pids(a.pid)) w(pid)
			              WHERE $1::int = ANY(pg_blocking_pids(w.pid)))`, holder).Scan(&got); err != nil {
			t.Fatalf("pg_blocking_pids behind %d: %v", holder, err)
		}
		if got >= n {
			return
		}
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
		f.settle(t, doutTenant, env, first.OperationID)
		f.record(t, doutTenant, deliveryRequest(doutTenant, env, uuid.NewString(), "b"))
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
// acknowledge it: the claim is judged after the lock, on the database's clock.
func TestDeliveryAcknowledgementThatExpiresWhileWaitingIsRefused(t *testing.T) {
	f := newDeliveryOutboxFixture(t)
	env := f.environment(t, doutTenant, "ack-wait", "cell-0")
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
	var ackErr error
	go func() {
		defer close(done)
		ackErr = f.dispatch.Acknowledge(context.Background(), ackOf(held[0], "uid-1", 1))
	}()
	waitAnyBlockedBehind(t, f.worker, holderPID, done)
	current := true
	if err := holder.QueryRow(context.Background(),
		`SELECT claim_expires_at > clock_timestamp() FROM delivery_commands WHERE id = $1`, held[0].ID).Scan(&current); err != nil || !current {
		t.Fatalf("precondition: the claim was not current while the acknowledgement waited (%v, %v)", current, err)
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
	if !errors.Is(ackErr, ports.ErrDeliveryClaimNotCurrent) {
		t.Fatalf("acknowledgement under a claim that expired during the wait = %v, want ErrDeliveryClaimNotCurrent", ackErr)
	}
	if states, _ := f.outbox.CellStates(asTenant(doutTenant), doutTenant, env.UID); len(states) != 0 {
		t.Fatalf("an expired claim bound a UID: %+v", states)
	}
}

// Acknowledge and ReportStatus refuse a caller's transaction: a rollback could undo an
// acknowledgement or a status the agent was told stood.
func TestDeliveryAcknowledgementsAndStatusesCommitThemselves(t *testing.T) {
	f := newDeliveryOutboxFixture(t)
	env := f.environment(t, doutTenant, "ack-own-tx", "cell-0")
	held := f.deliver(t, env, uuid.NewString(), "a")
	tx, _ := f.beginWorker(t)
	defer func() { _ = tx.Rollback(context.Background()) }()
	inTx := &store.PostgresDeliveryOutbox{DB: &db.PgxTxAdapter{Tx: tx}}
	if err := inTx.Acknowledge(context.Background(), ackOf(held, "uid-1", 1)); err == nil || !strings.Contains(err.Error(), "only on the worker pool") {
		t.Errorf("acknowledge in a caller's transaction = %v, want a refusal", err)
	}
	if err := inTx.ReportStatus(context.Background(), f.status(t, env, "uid-1", 1, 1, true)); err == nil || !strings.Contains(err.Error(), "only on the worker pool") {
		t.Errorf("status in a caller's transaction = %v, want a refusal", err)
	}
	if c := f.commandState(t, env, held.ID); c.State != ports.DeliveryCommandPending {
		t.Fatalf("a refused acknowledgement changed the command: %s", c.State)
	}
}

// A read-back digest other than the command's blocks the command, binds nothing, and the
// same reply sent again gets the same answer (AckAttempt Accept needs the expected digest).
func TestDeliveryDivergentDigestBlocksTheCommand(t *testing.T) {
	f := newDeliveryOutboxFixture(t)
	env := f.environment(t, doutTenant, "ack-digest", "cell-0")
	held := f.deliver(t, env, uuid.NewString(), "a")
	f.makeDue(t, held.ID) // due, so only its state keeps it from being claimed again
	ack := ackOf(held, "uid-1", 1)
	ack.SnapshotDigest = store.SnapshotDigest([]byte("other manifests"))
	for i := 0; i < 2; i++ {
		if err := f.dispatch.Acknowledge(context.Background(), ack); !errors.Is(err, ports.ErrDeliveryDigestDiverged) {
			t.Fatalf("reply %d: err = %v, want ErrDeliveryDigestDiverged", i+1, err)
		}
	}
	if err := f.dispatch.Acknowledge(context.Background(), ackOf(held, "uid-1", 1)); !errors.Is(err, ports.ErrDeliveryDigestDiverged) {
		t.Fatalf("the expected digest after the block: err = %v, want ErrDeliveryDigestDiverged", err)
	}
	if c := f.commandState(t, env, held.ID); c.State != ports.DeliveryCommandBlocked || !strings.Contains(c.LastError, "digest") {
		t.Fatalf("command = %+v, want blocked with the digests", c)
	}
	if states, _ := f.outbox.CellStates(asTenant(doutTenant), doutTenant, env.UID); len(states) != 0 {
		t.Fatalf("a divergent digest bound a UID: %+v", states)
	}
	if got := f.claim(t, "cell-0"); len(got) != 0 {
		t.Fatalf("a blocked command was claimed: %+v", got)
	}
}

// An acknowledgement of another pair binds the pair it read back (StatusBinding Ack): the
// bound UID it replaces is retired, the status taken from the old pair is forgotten, the
// binding generation grows, and a record that stays keeps the accepted sequence.
func TestDeliveryAcknowledgementBindsThePairItReadBack(t *testing.T) {
	f := newDeliveryOutboxFixture(t)
	env := f.environment(t, doutTenant, "ack-uid", "cell-0")
	first := uuid.NewString()
	f.acknowledge(t, ackOf(f.deliver(t, env, first, "a"), "uid-1", 1))
	f.report(t, f.status(t, env, "uid-1", 5, 1, true))
	f.settle(t, doutTenant, env, first)
	held := f.deliver(t, env, uuid.NewString(), "b")

	f.acknowledge(t, ackOf(held, "uid-2", 1))
	cs := f.cellState(t, env)
	if cs.BoundUID != "uid-2" || cs.BoundRecordUID != testRecord || cs.BindingGeneration != 2 ||
		cs.AckedRevision != 2 || cs.AcceptedSeq != 5 || cs.Status != nil {
		t.Fatalf("cell state = %+v, want uid-2 and %s at generation 2, revision 2, sequence 5 kept and no status", cs, testRecord)
	}
	if got := f.retiredUIDs(t, env); len(got) != 1 || got[0] != "uid-1" {
		t.Fatalf("retired UIDs = %v, want uid-1", got)
	}
	if got := f.retiredRecords(t, env); len(got) != 0 {
		t.Fatalf("retired records = %v, want none: the record stayed", got)
	}
}

// No acknowledgement binds a UID or a record an earlier binding replaced; nothing live is
// ever retired, so only a cell that lies sends one (a second line under StatusBinding's
// NoRetiredRebound).
func TestDeliveryAcknowledgementOfARetiredUIDIsRefused(t *testing.T) {
	f := newDeliveryOutboxFixture(t)
	env := f.environment(t, doutTenant, "rebind-retired", "cell-0")
	op1, op2 := uuid.NewString(), uuid.NewString()
	f.acknowledge(t, ackOf(f.deliver(t, env, op1, "a"), "uid-1", 1))
	f.settle(t, doutTenant, env, op1)
	f.acknowledge(t, ackPair(f.deliver(t, env, op2, "b"), "uid-2", "rec-2", 1))
	f.settle(t, doutTenant, env, op2)

	held := f.deliver(t, env, uuid.NewString(), "c")
	for name, back := range map[string]ports.DeliveryAck{
		"the replaced UID":    ackPair(held, "uid-1", "rec-2", 3),
		"the replaced record": ackPair(held, "uid-2", testRecord, 3),
	} {
		if err := f.dispatch.Acknowledge(context.Background(), back); !errors.Is(err, ports.ErrDeliveryUIDRetired) {
			t.Fatalf("binding %s: err = %v, want ErrDeliveryUIDRetired", name, err)
		}
	}
	if cs := f.cellState(t, env); cs.BoundUID != "uid-2" || cs.BoundRecordUID != "rec-2" {
		t.Fatalf("cell state = %+v, want uid-2 and rec-2", cs)
	}
	if c := f.commandState(t, env, held.ID); c.State != ports.DeliveryCommandPending {
		t.Fatalf("a refused acknowledgement changed the command: %s", c.State)
	}
}

// A status of a replaced UID is never accepted again, whatever its sequence
// (StatusBinding Receive needs the bound UID).
func TestDeliveryStatusOfAReplacedUIDIsRefused(t *testing.T) {
	f := newDeliveryOutboxFixture(t)
	env := f.environment(t, doutTenant, "status-replaced", "cell-0")
	op1 := uuid.NewString()
	f.acknowledge(t, ackOf(f.deliver(t, env, op1, "a"), "uid-1", 1))
	f.report(t, f.status(t, env, "uid-1", 5, 1, true))
	f.settle(t, doutTenant, env, op1)
	rebind := ackOf(f.deliver(t, env, uuid.NewString(), "b"), "uid-2", 1)
	f.acknowledge(t, rebind)

	if err := f.dispatch.ReportStatus(context.Background(), f.status(t, env, "uid-1", 6, 2, true)); !errors.Is(err, ports.ErrDeliveryStatusStale) {
		t.Fatalf("status of the replaced UID: err = %v, want ErrDeliveryStatusStale", err)
	}
	f.report(t, f.status(t, env, "uid-2", 6, 2, false))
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
	f.report(t, f.status(t, env, "uid-1", 7, 1, true))
	f.settle(t, doutTenant, env, op1)
	rebind := ackOf(f.deliver(t, env, uuid.NewString(), "b"), "uid-2", 1)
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
func TestDeliveryStatusSequenceSurvivesResourceRecreation(t *testing.T) {
	f := newDeliveryOutboxFixture(t)
	env := f.environment(t, doutTenant, "status-recreate", "cell-0")
	op1, op2 := uuid.NewString(), uuid.NewString()
	f.acknowledge(t, ackOf(f.deliver(t, env, op1, "a"), "uid-1", 1))
	f.report(t, f.status(t, env, "uid-1", 40, 1, true))
	f.settle(t, doutTenant, env, op1)

	rebind := ackOf(f.deliver(t, env, op2, "b"), "uid-2", 1)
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
		err := f.dispatch.ReportStatus(context.Background(), f.status(t, env, m.uid, m.seq, 2, true))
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
	before := f.cellState(t, env)
	f.acknowledge(t, ackOf(current[0], "uid-2", 2))
	// The same pair bound again: the generation grows, the sequence and the status stay.
	if cs := f.cellState(t, env); cs.AckedRevision != 3 || cs.BoundUID != "uid-2" ||
		cs.BindingGeneration != before.BindingGeneration+1 || cs.AcceptedSeq != 44 || cs.Status == nil || cs.Status.ResourceUID != "uid-2" {
		t.Fatalf("cell state = %+v, want revision 3 acknowledged on uid-2 at generation %d, with status 44 kept",
			cs, before.BindingGeneration+1)
	}
}

// Before the first acknowledgement no pair is bound, so every status is refused as not
// bound and issues nothing (StatusBinding RequestRebind needs a bound pair); the agent
// sends its newest status again later. Once bound, a status of a key the cell has not
// acknowledged waits: refused as ahead, then accepted with the same sequence once the
// acknowledgement arrives. A status of an older epoch is stale.
func TestDeliveryStatusAheadOfTheAcknowledgementWaits(t *testing.T) {
	f := newDeliveryOutboxFixture(t)
	env := f.environment(t, doutTenant, "status-ahead", "cell-0")
	if err := f.dispatch.ReportStatus(context.Background(), f.status(t, env, "uid-1", 1, 1, false)); !errors.Is(err, ports.ErrDeliveryPairNotBound) {
		t.Fatalf("status of a key with no command: err = %v, want ErrDeliveryPairNotBound", err)
	}
	op1 := uuid.NewString()
	first := f.deliver(t, env, op1, "a")
	for _, key := range []struct{ epoch, revision int64 }{{1, 7}, {3, 1}, {1, 1}} {
		st := f.status(t, env, "uid-1", 1, 1, false)
		st.PlacementEpoch, st.Revision = key.epoch, key.revision
		if err := f.dispatch.ReportStatus(context.Background(), st); !errors.Is(err, ports.ErrDeliveryPairNotBound) {
			t.Fatalf("status of key (%d, %d) before any acknowledgement: err = %v, want ErrDeliveryPairNotBound", key.epoch, key.revision, err)
		}
	}
	if got := f.rebinds(t, env); len(got) != 0 {
		t.Fatalf("a status before any binding issued rebinds: %+v", got)
	}
	f.acknowledge(t, ackOf(first, "uid-1", 1))
	// The only command is revision 1 of epoch 1: its digest under another key is no key.
	for _, key := range []struct{ epoch, revision int64 }{{1, 7}, {3, 1}} {
		st := f.status(t, env, "uid-1", 1, 1, false)
		st.PlacementEpoch, st.Revision = key.epoch, key.revision
		if err := f.dispatch.ReportStatus(context.Background(), st); !errors.Is(err, ports.ErrDeliveryStatusStale) {
			t.Fatalf("status of key (%d, %d) with the digest of key (1, 1): err = %v, want ErrDeliveryStatusStale", key.epoch, key.revision, err)
		}
	}
	f.settle(t, doutTenant, env, op1)
	held := f.deliver(t, env, uuid.NewString(), "b")
	if err := f.dispatch.ReportStatus(context.Background(), f.status(t, env, "uid-1", 2, 2, true)); !errors.Is(err, ports.ErrDeliveryStatusAheadOfAck) {
		t.Fatalf("status of revision 2 before its acknowledgement: err = %v, want ErrDeliveryStatusAheadOfAck", err)
	}
	// The pending command's digest names only its own key.
	elsewhere := f.status(t, env, "uid-1", 1, 2, true)
	elsewhere.Revision = 5
	if err := f.dispatch.ReportStatus(context.Background(), elsewhere); !errors.Is(err, ports.ErrDeliveryStatusStale) {
		t.Fatalf("status of revision 5 with the digest of the pending revision 2: err = %v, want ErrDeliveryStatusStale", err)
	}
	elsewhere = f.status(t, env, "uid-1", 1, 2, true)
	elsewhere.PlacementEpoch = 2
	if err := f.dispatch.ReportStatus(context.Background(), elsewhere); !errors.Is(err, ports.ErrDeliveryStatusStale) {
		t.Fatalf("status of the pending revision 2 in epoch 2: err = %v, want ErrDeliveryStatusStale", err)
	}
	newer := f.status(t, env, "uid-1", 2, 1, true)
	newer.PlacementEpoch = 2
	if err := f.dispatch.ReportStatus(context.Background(), newer); !errors.Is(err, ports.ErrDeliveryStatusStale) {
		t.Fatalf("status of an epoch with no command: err = %v, want ErrDeliveryStatusStale", err)
	}
	f.acknowledge(t, ackOf(held, "uid-1", 2))
	f.report(t, f.status(t, env, "uid-1", 2, 2, true))
	if cs := f.cellState(t, env); cs.Status == nil || cs.Status.Revision != 2 || !cs.Status.Ready {
		t.Fatalf("cell state = %+v, want revision 2 ready", cs)
	}

	// After the environment moves to epoch 2 and the cell acknowledges it, a status of
	// epoch 1 is stale, not waiting for anything.
	if _, err := f.admin.Exec(context.Background(), `UPDATE delivery_environments SET placement_epoch = 2 WHERE environment_uid = $1`, env.UID); err != nil {
		t.Fatal(err)
	}
	moved := env
	moved.PlacementEpoch = 2
	op3 := uuid.NewString()
	f.settle(t, doutTenant, env, f.inflightOperation(t, env))
	f.acknowledge(t, ackOf(f.deliver(t, moved, op3, "c"), "uid-1", 3))
	if err := f.dispatch.ReportStatus(context.Background(), f.status(t, env, "uid-1", 9, 2, true)); !errors.Is(err, ports.ErrDeliveryStatusStale) {
		t.Fatalf("status of epoch 1 after epoch 2 was acknowledged: err = %v, want ErrDeliveryStatusStale", err)
	}
	// Revision 2 was acknowledged in epoch 1: a status naming it in epoch 2 is not its key.
	if err := f.dispatch.ReportStatus(context.Background(), f.status(t, moved, "uid-1", 9, 2, true)); !errors.Is(err, ports.ErrDeliveryStatusStale) {
		t.Fatalf("status of revision 2 in epoch 2: err = %v, want ErrDeliveryStatusStale", err)
	}
}

// inflightOperation reads the environment's operation in flight.
func (f deliveryOutboxFixture) inflightOperation(t *testing.T, env ports.DeliveryEnvironment) string {
	t.Helper()
	var op string
	if err := f.admin.QueryRow(context.Background(), `SELECT inflight_operation_id::text FROM delivery_environments WHERE environment_uid = $1`, env.UID).Scan(&op); err != nil {
		t.Fatal(err)
	}
	return op
}

// A status and a rebinding (an acknowledgement of another UID) at once, in both orders. A
// status accepted first is forgotten by the rebinding that waited for it. A status of the
// old UID that waits behind the rebinding's write is judged on the rebound row and refused,
// and issues nothing: the old UID is retired. The party in the middle of
// its work is the statement the outbox runs, held open in a transaction.
func TestDeliveryStatusAndRebindingInBothOrders(t *testing.T) {
	setup := func(t *testing.T, name string) (deliveryOutboxFixture, ports.DeliveryEnvironment, ports.DeliveryAck) {
		f := newDeliveryOutboxFixture(t)
		env := f.environment(t, doutTenant, name, "cell-0")
		op1 := uuid.NewString()
		f.acknowledge(t, ackOf(f.deliver(t, env, op1, "a"), "uid-1", 1))
		f.settle(t, doutTenant, env, op1)
		rebind := ackOf(f.deliver(t, env, uuid.NewString(), "b"), "uid-2", 1)
		return f, env, rebind
	}
	commandAndClaim := func(t *testing.T, c ports.DeliveryClaim) (pgtype.UUID, pgtype.UUID) {
		var id, claimID pgtype.UUID
		if err := id.Scan(c.CommandID); err != nil {
			t.Fatal(err)
		}
		if err := claimID.Scan(c.ClaimID); err != nil {
			t.Fatal(err)
		}
		return id, claimID
	}
	envUID := func(t *testing.T, env ports.DeliveryEnvironment) pgtype.UUID {
		var u pgtype.UUID
		if err := u.Scan(env.UID); err != nil {
			t.Fatal(err)
		}
		return u
	}
	t.Run("status first", func(t *testing.T) {
		f, env, rebind := setup(t, "order-status")
		statusTx, statusPID := f.beginWorker(t)
		st := f.status(t, env, "uid-1", 9, 1, true)
		outcome, err := generated.New().ReportDeliveryStatus(context.Background(), statusTx, generated.ReportDeliveryStatusParams{
			Seq: st.Seq, ResourceUid: st.ResourceUID, RecordUid: st.RecordUID, Epoch: st.PlacementEpoch, Revision: st.Revision,
			Generation: st.Generation, ObservedGeneration: st.ObservedGeneration, Ready: st.Ready,
			SnapshotDigest: st.SnapshotDigest, EnvironmentUid: envUID(t, env), CellID: st.CellID,
		})
		if err != nil || outcome != "accepted" {
			t.Fatalf("status in the held transaction: %q, %v", outcome, err)
		}
		done := make(chan struct{})
		var rebindErr error
		go func() {
			defer close(done)
			rebindErr = f.dispatch.Acknowledge(context.Background(), rebind)
		}()
		waitAnyBlockedBehind(t, f.worker, statusPID, done)
		if err := statusTx.Commit(context.Background()); err != nil {
			t.Fatal(err)
		}
		<-done
		if rebindErr != nil {
			t.Fatal(rebindErr)
		}
		if cs := f.cellState(t, env); cs.Status != nil || cs.BoundUID != "uid-2" || cs.AcceptedSeq != 9 {
			t.Fatalf("cell state = %+v, want the status forgotten and sequence 9 kept", cs)
		}
	})
	t.Run("rebinding first", func(t *testing.T) {
		f, env, rebind := setup(t, "order-rebind")
		rebindTx, rebindPID := f.beginWorker(t)
		id, claimID := commandAndClaim(t, rebind.Claim)
		outcome, err := generated.New().AcknowledgeDeliveryCommand(context.Background(), rebindTx, generated.AcknowledgeDeliveryCommandParams{
			CellID: rebind.Claim.CellID, ID: id, ClaimID: claimID, ResourceUid: rebind.ResourceUID,
			RecordUid: rebind.RecordUID, Generation: rebind.Generation, SnapshotDigest: rebind.SnapshotDigest,
		})
		if err != nil || outcome != "acknowledged" {
			t.Fatalf("rebinding in the held transaction: %q, %v", outcome, err)
		}
		done := make(chan struct{})
		var statusErr error
		go func() {
			defer close(done)
			statusErr = f.dispatch.ReportStatus(context.Background(), f.status(t, env, "uid-1", 9, 1, true))
		}()
		waitAnyBlockedBehind(t, f.worker, rebindPID, done)
		if err := rebindTx.Commit(context.Background()); err != nil {
			t.Fatal(err)
		}
		<-done
		if !errors.Is(statusErr, ports.ErrDeliveryStatusStale) {
			t.Fatalf("status of the old UID behind the rebinding: err = %v, want ErrDeliveryStatusStale", statusErr)
		}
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
	// The owner stores a move's retirement, which no function records yet.
	if _, err := f.admin.Exec(context.Background(), `INSERT INTO delivery_commands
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
	// Nothing is bound in the retirement's cell, so its status binds nothing and issues
	// nothing.
	st := statusOf(env, "uid-1", 1, 1, true)
	st.CellID, st.SnapshotDigest = "cell-1", rev.SnapshotDigest
	if err := f.dispatch.ReportStatus(context.Background(), st); !errors.Is(err, ports.ErrDeliveryPairNotBound) {
		t.Fatalf("status of the retirement's key: err = %v, want ErrDeliveryPairNotBound", err)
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
	f.acknowledge(t, rebind)

	for _, named := range []string{doutTenant, doutOther} {
		states, err := f.outbox.CellStates(asTenant(doutOther), named, env.UID)
		if err != nil || len(states) != 0 {
			t.Fatalf("cell states seen by %s naming %s = %+v, %v", doutOther, named, states, err)
		}
	}
	for _, table := range []string{"delivery_cell_states", "delivery_retired_uids", "delivery_retired_records"} {
		var n int
		if err := f.request.QueryRow(asTenant(doutOther), `SELECT count(*) FROM `+table+` WHERE environment_uid = $1`, env.UID).Scan(&n); err != nil {
			t.Fatal(err)
		}
		if n != 0 {
			t.Fatalf("%s sees %d rows of %s", doutOther, n, table)
		}
	}
	// Row security binds the tables' owner too.
	owner := poolFor(t, dsnOrSkip(t, "DATABASE_URL"))
	for _, table := range []string{"delivery_cell_states", "delivery_retired_uids", "delivery_retired_records"} {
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

// Neither serving role writes an acknowledgement, a binding or a status but through the
// migration's functions, and the request role cannot call them.
func TestDeliveryAcknowledgementsAreWrittenOnlyThroughTheFunctions(t *testing.T) {
	f := newDeliveryOutboxFixture(t)
	env := f.environment(t, doutTenant, "ack-immutable", "cell-0")
	op1 := uuid.NewString()
	f.acknowledge(t, ackOf(f.deliver(t, env, op1, "a"), "uid-1", 1))
	f.settle(t, doutTenant, env, op1)
	rebind := ackOf(f.deliver(t, env, uuid.NewString(), "b"), "uid-2", 1)
	f.acknowledge(t, rebind)

	statements := []string{
		`INSERT INTO delivery_cell_states (environment_uid, cell_id, tenant_id, bound_uid, bound_record_uid, binding_generation, acked_epoch, acked_revision) VALUES ($1, 'cell-1', 'tn-dout-a', 'uid-x', 'rec-x', 1, 1, 1)`,
		`UPDATE delivery_cell_states SET bound_record_uid = 'rec-x' WHERE environment_uid = $1`,
		`UPDATE delivery_cell_states SET binding_generation = 1 WHERE environment_uid = $1`,
		`INSERT INTO delivery_retired_records (environment_uid, cell_id, tenant_id, record_uid) VALUES ($1, 'cell-0', 'tn-dout-a', 'rec-x')`,
		`DELETE FROM delivery_retired_records WHERE environment_uid = $1`,
		`INSERT INTO delivery_commands (tenant_id, environment_uid, cell_id, placement_epoch, revision, revision_cell_id, kind, snapshot_digest, target_resource_uid, target_record_uid) SELECT tenant_id, environment_uid, cell_id, placement_epoch, revision, cell_id, 'rebind', snapshot_digest, 'uid-x', 'rec-x' FROM delivery_revisions WHERE environment_uid = $1`,
		`UPDATE delivery_cell_states SET accepted_seq = 0 WHERE environment_uid = $1`,
		`UPDATE delivery_cell_states SET bound_uid = 'uid-1' WHERE environment_uid = $1`,
		`UPDATE delivery_cell_states SET acked_revision = 99 WHERE environment_uid = $1`,
		`DELETE FROM delivery_cell_states WHERE environment_uid = $1`,
		`INSERT INTO delivery_retired_uids (environment_uid, cell_id, tenant_id, resource_uid) VALUES ($1, 'cell-0', 'tn-dout-a', 'uid-x')`,
		`UPDATE delivery_retired_uids SET resource_uid = 'uid-x' WHERE environment_uid = $1`,
		`DELETE FROM delivery_retired_uids WHERE environment_uid = $1`,
		`UPDATE delivery_commands SET acked_resource_uid = 'uid-x' WHERE environment_uid = $1`,
		`SELECT 1 FROM delivery_cell_states WHERE environment_uid = $1 FOR UPDATE`,
	}
	for _, q := range statements {
		if _, err := f.request.Exec(asTenant(doutTenant), q, env.UID); err == nil || !strings.Contains(err.Error(), "permission denied") {
			t.Errorf("loop_runtime_api ran %q: %v, want permission denied", q, err)
		}
		if _, err := f.worker.Exec(context.Background(), q, env.UID); err == nil || !strings.Contains(err.Error(), "permission denied") {
			t.Errorf("loop_runtime_worker ran %q: %v, want permission denied", q, err)
		}
	}
	for _, q := range []string{
		`SELECT delivery_acknowledge_command('cell-0', gen_random_uuid(), gen_random_uuid(), 'uid-x', 'rec-x', 1, $1)`,
		`SELECT delivery_report_status('cell-0', gen_random_uuid(), 'uid-x', 'rec-x', 1, 1, 1, 1, 1, true, $1)`,
	} {
		_, err := f.request.Exec(asTenant(doutTenant), q, strings.Repeat("a", 64))
		if err == nil || !strings.Contains(err.Error(), "permission denied for function") {
			t.Errorf("loop_runtime_api ran %q: %v, want permission denied for the function", q, err)
		}
	}
	if cs := f.cellState(t, env); cs.BoundUID != "uid-2" || cs.AckedRevision != 2 {
		t.Fatalf("cell state = %+v after refused writes", cs)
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
		"a cell state of another tenant": {`INSERT INTO delivery_cell_states (environment_uid, cell_id, tenant_id, bound_uid, bound_record_uid,
			binding_generation, acked_epoch, acked_revision) VALUES ($1, 'cell-1', 'tn-dout-b', 'uid-1', 'rec-1', 1, 1, 1)`, "delivery_cell_states_environment"},
		"a retired UID of another tenant": {`INSERT INTO delivery_retired_uids (environment_uid, cell_id, tenant_id, resource_uid)
			VALUES ($1, 'cell-0', 'tn-dout-b', 'uid-0')`, "delivery_retired_uids_environment"},
		"a status from another UID": {`UPDATE delivery_cell_states SET status_uid = 'uid-9', status_record_uid = bound_record_uid,
			status_epoch = 1, status_revision = 1, status_received_at = now() WHERE environment_uid = $1`, "delivery_cell_states_status_from_bound_pair"},
		"a status from another record": {`UPDATE delivery_cell_states SET status_uid = bound_uid, status_record_uid = 'rec-9',
			status_epoch = 1, status_revision = 1, status_received_at = now() WHERE environment_uid = $1`, "delivery_cell_states_status_from_bound_pair"},
		"a retired record of another tenant": {`INSERT INTO delivery_retired_records (environment_uid, cell_id, tenant_id, record_uid)
			VALUES ($1, 'cell-0', 'tn-dout-b', 'rec-0')`, "delivery_retired_records_environment"},
		"a rebind without its pair": {`INSERT INTO delivery_commands (tenant_id, environment_uid, cell_id, placement_epoch, revision,
			revision_cell_id, kind, snapshot_digest)
			SELECT tenant_id, environment_uid, cell_id, placement_epoch, revision, cell_id, 'rebind', snapshot_digest
			FROM delivery_revisions WHERE environment_uid = $1`, "delivery_commands_rebind_target"},
		"an apply naming a pair": {`INSERT INTO delivery_commands (tenant_id, environment_uid, cell_id, placement_epoch, revision,
			revision_cell_id, kind, snapshot_digest, target_resource_uid, target_record_uid)
			SELECT tenant_id, environment_uid, 'cell-1', placement_epoch, revision, cell_id, 'retire', snapshot_digest, 'uid-1', 'rec-1'
			FROM delivery_revisions WHERE environment_uid = $1`, "delivery_commands_rebind_target"},
		"a rebind of another cell's revision": {`INSERT INTO delivery_commands (tenant_id, environment_uid, cell_id, placement_epoch, revision,
			revision_cell_id, kind, snapshot_digest, target_resource_uid, target_record_uid)
			SELECT tenant_id, environment_uid, 'cell-1', placement_epoch, revision, cell_id, 'rebind', snapshot_digest, 'uid-1', 'rec-1'
			FROM delivery_revisions WHERE environment_uid = $1`, "delivery_commands_apply_cell"},
		"half a status": {`UPDATE delivery_cell_states SET status_uid = 'uid-1', status_record_uid = bound_record_uid WHERE environment_uid = $1`, "delivery_cell_states_status_whole"},
		"an acknowledgement without its read-back": {`INSERT INTO delivery_commands (tenant_id, environment_uid, cell_id, placement_epoch, revision,
			revision_cell_id, kind, snapshot_digest, state, completed_at, claim_id, claim_expires_at)
			SELECT tenant_id, environment_uid, 'cell-1', placement_epoch, revision, cell_id, 'retire', snapshot_digest,
			'acknowledged', now(), gen_random_uuid(), now() FROM delivery_revisions WHERE environment_uid = $1`, "delivery_commands_acked"},
		"an acknowledgement without its record": {`INSERT INTO delivery_commands (tenant_id, environment_uid, cell_id, placement_epoch, revision,
			revision_cell_id, kind, snapshot_digest, state, completed_at, claim_id, claim_expires_at, acked_resource_uid, acked_generation)
			SELECT tenant_id, environment_uid, 'cell-1', placement_epoch, revision, cell_id, 'retire', snapshot_digest,
			'acknowledged', now(), gen_random_uuid(), now(), 'uid-9', 1 FROM delivery_revisions WHERE environment_uid = $1`, "delivery_commands_acked"},
		"an acknowledgement without its claim": {`INSERT INTO delivery_commands (tenant_id, environment_uid, cell_id, placement_epoch, revision,
			revision_cell_id, kind, snapshot_digest, state, completed_at, confirmed_deleted_up_to)
			SELECT tenant_id, environment_uid, 'cell-1', placement_epoch, revision, cell_id, 'retire', snapshot_digest,
			'acknowledged', now(), placement_epoch FROM delivery_revisions WHERE environment_uid = $1`, "delivery_commands_acked_by_claim"},
		"a confirmed retirement without its tomb": {`INSERT INTO delivery_commands (tenant_id, environment_uid, cell_id, placement_epoch, revision,
			revision_cell_id, kind, snapshot_digest, state, completed_at, claim_id, claim_expires_at)
			SELECT tenant_id, environment_uid, 'cell-1', placement_epoch, revision, cell_id, 'retire', snapshot_digest,
			'acknowledged', now(), gen_random_uuid(), now() FROM delivery_revisions WHERE environment_uid = $1`, "delivery_commands_acked"},
		"a tomb on a pending retirement": {`INSERT INTO delivery_commands (tenant_id, environment_uid, cell_id, placement_epoch, revision,
			revision_cell_id, kind, snapshot_digest, confirmed_deleted_up_to)
			SELECT tenant_id, environment_uid, 'cell-1', placement_epoch, revision, cell_id, 'retire', snapshot_digest,
			placement_epoch FROM delivery_revisions WHERE environment_uid = $1`, "delivery_commands_acked"},
		"a tomb below the retirement's epoch": {`INSERT INTO delivery_commands (tenant_id, environment_uid, cell_id, placement_epoch, revision,
			revision_cell_id, kind, snapshot_digest, state, completed_at, claim_id, claim_expires_at, confirmed_deleted_up_to)
			SELECT tenant_id, environment_uid, 'cell-1', placement_epoch, revision, cell_id, 'retire', snapshot_digest,
			'acknowledged', now(), gen_random_uuid(), now(), placement_epoch - 1 FROM delivery_revisions WHERE environment_uid = $1`, "delivery_commands_confirmed_covers"},
	}
	// As the owner, each case in a transaction of its own that rolls back, so no case
	// decides another; the serving roles cannot write these tables at all.
	for name, c := range cases {
		tx, err := f.admin.Begin(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if _, err := tx.Exec(context.Background(), c.sql, env.UID); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s was stored: %v, want %s", name, err, c.want)
		}
		_ = tx.Rollback(context.Background())
	}
}

// Acknowledgements and statuses the outbox cannot take are refused before any statement.
func TestDeliveryInvalidAcknowledgementsAndStatusesAreRefused(t *testing.T) {
	f := newDeliveryOutboxFixture(t)
	env := f.environment(t, doutTenant, "ack-invalid", "cell-0")
	held := f.deliver(t, env, uuid.NewString(), "a")
	acks := map[string]func(*ports.DeliveryAck){
		"no UID":           func(a *ports.DeliveryAck) { a.ResourceUID = "" },
		"no record":        func(a *ports.DeliveryAck) { a.RecordUID = "" },
		"record not UTF-8": func(a *ports.DeliveryAck) { a.RecordUID = "rec-\xff" },
		"no generation":    func(a *ports.DeliveryAck) { a.Generation = 0 },
		"digest not hex":   func(a *ports.DeliveryAck) { a.SnapshotDigest = "x" },
		"claim not a UUID": func(a *ports.DeliveryAck) { a.Claim.ClaimID = "c" },
		"claim of no cell": func(a *ports.DeliveryAck) { a.Claim.CellID = "" },
		"command not UUID": func(a *ports.DeliveryAck) { a.Claim.CommandID = "c" },
		"UID not UTF-8":    func(a *ports.DeliveryAck) { a.ResourceUID = "uid-\xff" },
		"cell with a NUL":  func(a *ports.DeliveryAck) { a.Claim.CellID = "cell-0\x00" },
	}
	for name, mutate := range acks {
		ack := ackOf(held, "uid-1", 1)
		mutate(&ack)
		err := f.dispatch.Acknowledge(context.Background(), ack)
		var pgErr *pgconn.PgError
		if !errors.Is(err, ports.ErrDeliveryInvalidRequest) || errors.As(err, &pgErr) || errors.Is(err, ports.ErrDeliveryClaimNotCurrent) || errors.Is(err, ports.ErrDeliveryDigestDiverged) {
			t.Errorf("%s: err = %v, want a refusal before the claim is read", name, err)
		}
	}
	if c := f.commandState(t, env, held.ID); c.State != ports.DeliveryCommandPending {
		t.Fatalf("invalid acknowledgements changed the command: %s", c.State)
	}
	statuses := map[string]func(*ports.DeliveryStatus){
		"no cell":          func(s *ports.DeliveryStatus) { s.CellID = "" },
		"no UID":           func(s *ports.DeliveryStatus) { s.ResourceUID = "" },
		"no record":        func(s *ports.DeliveryStatus) { s.RecordUID = "" },
		"record not UTF-8": func(s *ports.DeliveryStatus) { s.RecordUID = "rec-\xff" },
		"no sequence":      func(s *ports.DeliveryStatus) { s.Seq = 0 },
		"no epoch":         func(s *ports.DeliveryStatus) { s.PlacementEpoch = 0 },
		"no revision":      func(s *ports.DeliveryStatus) { s.Revision = 0 },
		"digest not hex":   func(s *ports.DeliveryStatus) { s.SnapshotDigest = "x" },
		"environment UUID": func(s *ports.DeliveryStatus) { s.EnvironmentUID = "e" },
		"cell with a NUL":  func(s *ports.DeliveryStatus) { s.CellID = "cell-0\x00" },
		"UID not UTF-8":    func(s *ports.DeliveryStatus) { s.ResourceUID = "uid-\xff" },
	}
	for name, mutate := range statuses {
		st := f.status(t, env, "uid-1", 1, 1, true)
		mutate(&st)
		err := f.dispatch.ReportStatus(context.Background(), st)
		var pgErr *pgconn.PgError
		if !errors.Is(err, ports.ErrDeliveryInvalidRequest) || errors.As(err, &pgErr) || errors.Is(err, ports.ErrDeliveryStatusStale) ||
			errors.Is(err, ports.ErrDeliveryStatusAheadOfAck) || errors.Is(err, ports.ErrDeliveryPairNotBound) {
			t.Errorf("status with %s: err = %v, want a refusal before the cell state is read", name, err)
		}
	}
}

// The acknowledgement and status functions refuse a NULL in any argument, before they read
// anything.
func TestDeliveryAcknowledgementFunctionsRefuseNullArguments(t *testing.T) {
	f := newDeliveryOutboxFixture(t)
	env := f.environment(t, doutTenant, "ack-null", "cell-0")
	held := f.deliver(t, env, uuid.NewString(), "a")
	digest := store.SnapshotDigest([]byte("a"))
	lit := func(v string) string { return "'" + v + "'" }
	type arg struct{ value, sqlType string }
	calls := []struct {
		function string
		args     []arg
	}{
		{"delivery_acknowledge_command", []arg{{lit("cell-0"), "text"}, {lit(held.ID), "uuid"}, {lit(held.ClaimID), "uuid"},
			{lit("uid-1"), "text"}, {lit(testRecord), "text"}, {"1", "bigint"}, {lit(digest), "text"}}},
		{"delivery_report_status", []arg{{lit("cell-0"), "text"}, {lit(env.UID), "uuid"}, {lit("uid-1"), "text"},
			{lit(testRecord), "text"}, {"1", "bigint"},
			{"1", "bigint"}, {"1", "bigint"}, {"1", "bigint"}, {"1", "bigint"}, {"true", "boolean"}, {lit(digest), "text"}}},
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
			q := "SELECT " + c.function + "(" + strings.Join(parts, ", ") + ")"
			if _, err := f.worker.Exec(context.Background(), q); err == nil || !strings.Contains(err.Error(), "takes no NULL argument") || !strings.Contains(err.Error(), "LD006") {
				t.Errorf("%s with argument %d NULL: %v, want LD006", c.function, i+1, err)
			}
		}
	}
	if after := f.deliveryTenantRows(t, doutTenant); after != before {
		t.Fatal("a call with a NULL argument changed the outbox")
	}
	f.acknowledge(t, ackOf(held, "uid-1", 1))
}

// An acknowledged command keeps the claim it ended under: a late Defer or Fail under that
// claim is refused and leaves it, so the same acknowledgement sent again is still
// recognised.
func TestDeliveryAcknowledgedCommandKeepsItsClaim(t *testing.T) {
	f := newDeliveryOutboxFixture(t)
	env := f.environment(t, doutTenant, "ack-keeps", "cell-0")
	held := f.deliver(t, env, uuid.NewString(), "a")
	f.acknowledge(t, ackOf(held, "uid-1", 1))
	if err := f.dispatch.Defer(context.Background(), claimOf(held), 0, "late"); !errors.Is(err, ports.ErrDeliveryClaimNotCurrent) {
		t.Fatalf("defer of an acknowledged command = %v, want ErrDeliveryClaimNotCurrent", err)
	}
	if err := f.dispatch.Fail(context.Background(), claimOf(held), "late"); !errors.Is(err, ports.ErrDeliveryClaimNotCurrent) {
		t.Fatalf("fail of an acknowledged command = %v, want ErrDeliveryClaimNotCurrent", err)
	}
	f.acknowledge(t, ackOf(held, "uid-1", 1))
}

// Called directly, both functions refuse what the store refuses before any statement: an
// empty UID or record, one above 128 bytes, a generation, sequence, epoch or revision below
// 1, and a digest that is not a hex SHA-256. Nothing changes, and a malformed digest does
// not block the command.
func TestDeliveryAcknowledgementFunctionsRefuseInvalidArguments(t *testing.T) {
	f := newDeliveryOutboxFixture(t)
	env := f.environment(t, doutTenant, "ack-invalid", "cell-0")
	held := f.deliver(t, env, uuid.NewString(), "a")
	d := held.SnapshotDigest
	ack := `SELECT delivery_acknowledge_command('cell-0', $1::uuid, $2::uuid, $3, $4, $5, $6)`
	long := strings.Repeat("u", 129)
	acks := []struct {
		name        string
		uid, record string
		gen         int64
		digest      string
	}{
		{"empty UID", "", testRecord, 1, d},
		{"empty record", "uid-1", "", 1, d},
		{"UID above 128 bytes", long, testRecord, 1, d},
		{"record above 128 bytes", "uid-1", long, 1, d},
		{"generation 0", "uid-1", testRecord, 0, d},
		{"malformed digest", "uid-1", testRecord, 1, "x"},
		{"upper-case digest", "uid-1", testRecord, 1, strings.ToUpper(d)},
	}
	status := `SELECT delivery_report_status('cell-0', $1::uuid, $2, $3, $4, $5, $6, 1, 1, true, $7)`
	statuses := []struct {
		name            string
		uid, record     string
		seq, epoch, rev int64
		digest          string
	}{
		{"empty UID", "", testRecord, 1, 1, 1, d},
		{"empty record", "uid-1", "", 1, 1, 1, d},
		{"UID above 128 bytes", long, testRecord, 1, 1, 1, d},
		{"record above 128 bytes", "uid-1", long, 1, 1, 1, d},
		{"sequence 0", "uid-1", testRecord, 0, 1, 1, d},
		{"epoch 0", "uid-1", testRecord, 1, 0, 1, d},
		{"revision 0", "uid-1", testRecord, 1, 1, 0, d},
		{"malformed digest", "uid-1", testRecord, 1, 1, 1, "x"},
	}
	before := f.deliveryTenantRows(t, doutTenant)
	for _, c := range acks {
		if _, err := f.worker.Exec(context.Background(), ack, held.ID, held.ClaimID, c.uid, c.record, c.gen, c.digest); !isDeliverySQLState(err, "LD006") {
			t.Errorf("acknowledgement with %s: %v, want LD006", c.name, err)
		}
	}
	for _, c := range statuses {
		if _, err := f.worker.Exec(context.Background(), status, env.UID, c.uid, c.record, c.seq, c.epoch, c.rev, c.digest); !isDeliverySQLState(err, "LD006") {
			t.Errorf("status with %s: %v, want LD006", c.name, err)
		}
	}
	if after := f.deliveryTenantRows(t, doutTenant); after != before {
		t.Fatal("a call with an invalid argument changed the outbox")
	}
	f.acknowledge(t, ackOf(held, "uid-1", 1))
}

func isDeliverySQLState(err error, code string) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == code
}

// A status is accepted only for a key whose apply command the cell acknowledged under the
// bound UID with the status's digest. A blocked revision below the acknowledged one never
// was, so its status does not consume the durable sequence.
func TestDeliveryStatusOfAKeyNeverAcknowledgedIsRefused(t *testing.T) {
	f := newDeliveryOutboxFixture(t)
	env := f.environment(t, doutTenant, "status-blocked", "cell-0")
	op1 := uuid.NewString()
	blocked := f.deliver(t, env, op1, "a")
	diverged := ackOf(blocked, "uid-1", 1)
	diverged.SnapshotDigest = store.SnapshotDigest([]byte("other"))
	if err := f.dispatch.Acknowledge(context.Background(), diverged); !errors.Is(err, ports.ErrDeliveryDigestDiverged) {
		t.Fatalf("divergent read-back: err = %v, want ErrDeliveryDigestDiverged", err)
	}
	f.settle(t, doutTenant, env, op1)
	// Revision 2 carries the same snapshot, so only the revision tells the two apart.
	f.acknowledge(t, ackOf(f.deliver(t, env, uuid.NewString(), "a"), "uid-1", 2))

	if err := f.dispatch.ReportStatus(context.Background(), f.status(t, env, "uid-1", 41, 1, true)); !errors.Is(err, ports.ErrDeliveryStatusStale) {
		t.Fatalf("status of the blocked revision: err = %v, want ErrDeliveryStatusStale", err)
	}
	other := f.status(t, env, "uid-1", 41, 2, true)
	other.SnapshotDigest = store.SnapshotDigest([]byte("other"))
	if err := f.dispatch.ReportStatus(context.Background(), other); !errors.Is(err, ports.ErrDeliveryStatusStale) {
		t.Fatalf("status of the acknowledged revision with another digest: err = %v, want ErrDeliveryStatusStale", err)
	}
	f.report(t, f.status(t, env, "uid-1", 40, 2, true))
	if cs := f.cellState(t, env); cs.AcceptedSeq != 40 || cs.Status == nil || cs.Status.Revision != 2 {
		t.Fatalf("cell state = %+v, want sequence 40 of revision 2", cs)
	}
}

// The resource was recreated and the cell reports the new UID while the next apply is
// pending: the status is refused as not bound and issues no rebind, since the apply's
// acknowledgement binds (StatusBinding CheckNoPending). The pair is judged before the
// sequence, so a low sequence from the new pair is refused the same way. After the
// acknowledgement the same status is accepted, from the bound pair, whichever UID
// acknowledged the status's revision.
func TestDeliveryStatusOfTheNextUIDWaitsForItsRebinding(t *testing.T) {
	f := newDeliveryOutboxFixture(t)
	env := f.environment(t, doutTenant, "status-next-uid", "cell-0")
	op1 := uuid.NewString()
	f.acknowledge(t, ackOf(f.deliver(t, env, op1, "a"), "uid-1", 1))
	f.report(t, f.status(t, env, "uid-1", 30, 1, true))
	f.settle(t, doutTenant, env, op1)
	next := f.deliver(t, env, uuid.NewString(), "b")
	early := f.status(t, env, "uid-2", 41, 2, true)
	for _, st := range []ports.DeliveryStatus{f.status(t, env, "uid-2", 20, 2, true), early} {
		if err := f.dispatch.ReportStatus(context.Background(), st); !errors.Is(err, ports.ErrDeliveryPairNotBound) {
			t.Fatalf("status %d of the new UID before the acknowledgement: err = %v, want ErrDeliveryPairNotBound", st.Seq, err)
		}
	}
	if got := f.rebinds(t, env); len(got) != 0 {
		t.Fatalf("a status issued rebinds while an apply was pending: %+v", got)
	}
	f.acknowledge(t, ackOf(next, "uid-2", 1))
	f.report(t, early)

	// uid-1 is retired, even for the revision it acknowledged.
	if err := f.dispatch.ReportStatus(context.Background(), f.status(t, env, "uid-1", 60, 1, true)); !errors.Is(err, ports.ErrDeliveryStatusStale) {
		t.Fatalf("status of the retired uid-1 for revision 1: err = %v, want ErrDeliveryStatusStale", err)
	}
	// Revision 1 was acknowledged under uid-1; the pair bound now is uid-2's, and its
	// statuses are ordered by their sequence.
	f.report(t, f.status(t, env, "uid-2", 50, 1, true))
	// A retired UID waits for nothing, even for a revision still pending.
	f.settle(t, doutTenant, env, f.inflightOperation(t, env))
	f.deliver(t, env, uuid.NewString(), "c")
	if err := f.dispatch.ReportStatus(context.Background(), f.status(t, env, "uid-1", 51, 3, true)); !errors.Is(err, ports.ErrDeliveryStatusStale) {
		t.Fatalf("status of the retired uid-1 for the pending revision 3: err = %v, want ErrDeliveryStatusStale", err)
	}
	if got := f.rebinds(t, env); len(got) != 0 {
		t.Fatalf("statuses of a retired UID issued rebinds: %+v", got)
	}
}

// The first acknowledgement of an environment in a cell creates its cell state, so no row
// lock of the cell state orders it with a status. The status locks the key's command, which
// the acknowledgement locks first: in either order the status is refused as not bound and
// then accepted, or accepted, never stale, and never issues a rebind (StatusBinding Receive
// is one step).
func TestDeliveryFirstAcknowledgementAndStatusInBothOrders(t *testing.T) {
	setup := func(t *testing.T, name string) (deliveryOutboxFixture, ports.DeliveryEnvironment, ports.DeliveryAck, ports.DeliveryStatus) {
		f := newDeliveryOutboxFixture(t)
		env := f.environment(t, doutTenant, name, "cell-0")
		ack := ackOf(f.deliver(t, env, uuid.NewString(), "a"), "uid-1", 1)
		return f, env, ack, f.status(t, env, "uid-1", 1, 1, true)
	}
	t.Run("acknowledgement first", func(t *testing.T) {
		f, env, ack, st := setup(t, "first-ack")
		ackTx, ackPID := f.beginWorker(t)
		var id, claimID pgtype.UUID
		if err := id.Scan(ack.Claim.CommandID); err != nil {
			t.Fatal(err)
		}
		if err := claimID.Scan(ack.Claim.ClaimID); err != nil {
			t.Fatal(err)
		}
		outcome, err := generated.New().AcknowledgeDeliveryCommand(context.Background(), ackTx, generated.AcknowledgeDeliveryCommandParams{
			CellID: ack.Claim.CellID, ID: id, ClaimID: claimID, ResourceUid: ack.ResourceUID,
			RecordUid: ack.RecordUID, Generation: ack.Generation, SnapshotDigest: ack.SnapshotDigest,
		})
		if err != nil || outcome != "acknowledged" {
			t.Fatalf("first acknowledgement in the held transaction: %q, %v", outcome, err)
		}
		done := make(chan struct{})
		var statusErr error
		go func() {
			defer close(done)
			statusErr = f.dispatch.ReportStatus(context.Background(), st)
		}()
		waitAnyBlockedBehind(t, f.worker, ackPID, done)
		if err := ackTx.Commit(context.Background()); err != nil {
			t.Fatal(err)
		}
		<-done
		if statusErr != nil {
			t.Fatalf("status behind the first acknowledgement: err = %v, want accepted", statusErr)
		}
		if cs := f.cellState(t, env); cs.AcceptedSeq != 1 || cs.Status == nil {
			t.Fatalf("cell state = %+v, want sequence 1 accepted", cs)
		}
	})
	t.Run("status first", func(t *testing.T) {
		f, env, ack, st := setup(t, "first-status")
		statusTx, statusPID := f.beginWorker(t)
		var envUID pgtype.UUID
		if err := envUID.Scan(env.UID); err != nil {
			t.Fatal(err)
		}
		outcome, err := generated.New().ReportDeliveryStatus(context.Background(), statusTx, generated.ReportDeliveryStatusParams{
			Seq: st.Seq, ResourceUid: st.ResourceUID, RecordUid: st.RecordUID, Epoch: st.PlacementEpoch, Revision: st.Revision,
			Generation: st.Generation, ObservedGeneration: st.ObservedGeneration, Ready: st.Ready,
			SnapshotDigest: st.SnapshotDigest, EnvironmentUid: envUID, CellID: st.CellID,
		})
		if err != nil || outcome != "not_bound" {
			t.Fatalf("status in the held transaction: %q, %v, want not_bound", outcome, err)
		}
		done := make(chan struct{})
		var ackErr error
		go func() {
			defer close(done)
			ackErr = f.dispatch.Acknowledge(context.Background(), ack)
		}()
		waitAnyBlockedBehind(t, f.worker, statusPID, done)
		if err := statusTx.Commit(context.Background()); err != nil {
			t.Fatal(err)
		}
		<-done
		if ackErr != nil {
			t.Fatal(ackErr)
		}
		f.report(t, st)
	})
}
