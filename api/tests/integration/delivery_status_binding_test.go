// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package integration

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/getloopscale/loop-runtime/api/internal/db/generated"
	"github.com/getloopscale/loop-runtime/api/internal/ports"
)

// The API as the only authority of the status binding (migration 000098, #1094;
// formal/delivery/StatusBinding.tla). A status of a pair (resource UID, record UID) that
// is not bound issues a rebind of that pair when a pair is bound and nothing is pending
// (RequestRebind, CheckNoPending); the rebind is claimed and acknowledged like an apply,
// under its current attempt and in its own cell (AttemptGuarded, CellGuarded), and its
// acknowledgement binds what the agent read back and retires what it did not find live.
// Each test names the guard it holds.

// rebindRow is a rebind command as the outbox holds it.
type rebindRow struct {
	id, state                 string
	epoch, revision           int64
	targetUID, targetRecord   string
	snapshotDigest, revDigest string
}

// rebinds lists the environment's rebind commands, oldest first.
func (f deliveryOutboxFixture) rebinds(t *testing.T, env ports.DeliveryEnvironment) []rebindRow {
	t.Helper()
	rows, err := f.admin.Query(context.Background(), `SELECT c.id::text, c.state, c.placement_epoch, c.revision,
			c.target_resource_uid, c.target_record_uid, c.snapshot_digest, r.snapshot_digest
		FROM delivery_commands c JOIN delivery_revisions r ON r.environment_uid = c.environment_uid AND r.revision = c.revision
		WHERE c.environment_uid = $1 AND c.kind = 'rebind' ORDER BY c.created_at, c.id`, env.UID)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []rebindRow
	for rows.Next() {
		var r rebindRow
		if err := rows.Scan(&r.id, &r.state, &r.epoch, &r.revision, &r.targetUID, &r.targetRecord, &r.snapshotDigest, &r.revDigest); err != nil {
			t.Fatal(err)
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

func (f deliveryOutboxFixture) retiredOf(t *testing.T, table, column string, env ports.DeliveryEnvironment) []string {
	t.Helper()
	rows, err := f.admin.Query(context.Background(), `SELECT `+column+` FROM `+table+` WHERE environment_uid = $1 ORDER BY 1`, env.UID)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var v string
		if err := rows.Scan(&v); err != nil {
			t.Fatal(err)
		}
		out = append(out, v)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

func (f deliveryOutboxFixture) retiredUIDs(t *testing.T, env ports.DeliveryEnvironment) []string {
	return f.retiredOf(t, "delivery_retired_uids", "resource_uid", env)
}

func (f deliveryOutboxFixture) retiredRecords(t *testing.T, env ports.DeliveryEnvironment) []string {
	return f.retiredOf(t, "delivery_retired_records", "record_uid", env)
}

// statusPair is f.status from the pair named.
func (f deliveryOutboxFixture) statusPair(t *testing.T, env ports.DeliveryEnvironment, uid, record string, seq, revision int64) ports.DeliveryStatus {
	t.Helper()
	st := f.status(t, env, uid, seq, revision, true)
	st.RecordUID = record
	return st
}

func (f deliveryOutboxFixture) wantStatus(t *testing.T, st ports.DeliveryStatus, want error) {
	t.Helper()
	err := f.dispatch.ReportStatus(context.Background(), st)
	if (want == nil && err != nil) || !errors.Is(err, want) {
		t.Fatalf("status %d of (%s, %s) for revision %d: err = %v, want %v", st.Seq, st.ResourceUID, st.RecordUID, st.Revision, err, want)
	}
}

// boundEnvironment delivers revision 1, binds (uid-1, rec-1) and reports up to sequence 30
// under it; the environment admits its next operation.
func boundEnvironment(t *testing.T, name string) (deliveryOutboxFixture, ports.DeliveryEnvironment) {
	t.Helper()
	f := newDeliveryOutboxFixture(t)
	env := f.environment(t, doutTenant, name, "cell-0")
	op := uuid.NewString()
	f.acknowledge(t, ackOf(f.deliver(t, env, op, "a"), "uid-1", 1))
	f.report(t, f.status(t, env, "uid-1", 30, 1, true))
	f.settle(t, doutTenant, env, op)
	return f, env
}

// claimRebind claims the cell's one due command and checks that it is the rebind.
func (f deliveryOutboxFixture) claimRebind(t *testing.T, cell string) ports.ClaimedDeliveryCommand {
	t.Helper()
	got := f.claim(t, cell)
	if len(got) != 1 || got[0].Kind != ports.DeliveryCommandRebind {
		t.Fatalf("claimed %+v, want the rebind", got)
	}
	return got[0]
}

// RequestRebind: a status of a pair that is not bound, where neither UID is retired, is
// refused and issues a rebind of that pair in the same statement, for the key the cell
// last acknowledged. While it is pending, no other rebind is issued (CheckNoPending), and
// the cell state does not change.
func TestDeliveryStatusOfAnUnboundPairIssuesARebind(t *testing.T) {
	f, env := boundEnvironment(t, "rebind-issue")
	before := f.cellState(t, env)
	f.wantStatus(t, f.statusPair(t, env, "uid-1", "rec-2", 1, 1), ports.ErrDeliveryPairNotBound)
	got := f.rebinds(t, env)
	if len(got) != 1 {
		t.Fatalf("rebinds = %+v, want one", got)
	}
	r := got[0]
	if r.state != "pending" || r.epoch != 1 || r.revision != 1 || r.targetUID != "uid-1" || r.targetRecord != "rec-2" ||
		r.snapshotDigest != r.revDigest {
		t.Fatalf("rebind = %+v, want pending for key (1, 1) with its digest, naming (uid-1, rec-2)", r)
	}
	f.wantStatus(t, f.statusPair(t, env, "uid-1", "rec-2", 2, 1), ports.ErrDeliveryPairNotBound)
	f.wantStatus(t, f.statusPair(t, env, "uid-2", testRecord, 31, 1), ports.ErrDeliveryPairNotBound)
	if got := f.rebinds(t, env); len(got) != 1 {
		t.Fatalf("rebinds = %+v, want still one while it is pending", got)
	}
	if cs := f.cellState(t, env); cs.BoundUID != before.BoundUID || cs.BoundRecordUID != before.BoundRecordUID ||
		cs.BindingGeneration != before.BindingGeneration || cs.AcceptedSeq != before.AcceptedSeq || cs.Status == nil {
		t.Fatalf("cell state = %+v after refused statuses, want %+v", cs, before)
	}
}

// The pair is judged before the sequence: a new record counts from 1, far below what the
// bound record reached, and its status must still issue the rebind.
func TestDeliveryStatusIsJudgedOnItsPairBeforeItsSequence(t *testing.T) {
	f, env := boundEnvironment(t, "rebind-pair-first")
	f.wantStatus(t, f.statusPair(t, env, "uid-1", "rec-2", 1, 1), ports.ErrDeliveryPairNotBound)
	if got := f.rebinds(t, env); len(got) != 1 {
		t.Fatalf("rebinds = %+v, want the one a low sequence of a new record issues", got)
	}
	f.wantStatus(t, f.status(t, env, "uid-1", 30, 1, true), ports.ErrDeliveryStatusStale)
}

// Ack of a rebind: it binds the pair the agent read back at the next generation, retires
// the record it replaces, counts again from 1 under the new record and forgets the status
// of the old pair. Statuses of the new pair are accepted from sequence 1; the same reply
// sent again is recognised, and another reply under the same claim is not.
func TestDeliveryRebindAcknowledgementBindsWhatWasReadBack(t *testing.T) {
	f, env := boundEnvironment(t, "rebind-ack")
	f.wantStatus(t, f.statusPair(t, env, "uid-1", "rec-2", 1, 1), ports.ErrDeliveryPairNotBound)
	held := f.claimRebind(t, "cell-0")
	ack := ackPair(held, "uid-1", "rec-2", 1)
	f.acknowledge(t, ack)
	f.acknowledge(t, ack) // the response to the first was lost
	otherDigest := ack
	otherDigest.SnapshotDigest = f.statusPair(t, env, "uid-1", "rec-2", 1, 2).SnapshotDigest
	otherGeneration := ack
	otherGeneration.Generation = 2
	for name, other := range map[string]ports.DeliveryAck{
		"another record":     ackPair(held, "uid-1", "rec-3", 1),
		"another resource":   ackPair(held, "uid-9", "rec-2", 1),
		"another generation": otherGeneration,
		"another digest":     otherDigest,
	} {
		if err := f.dispatch.Acknowledge(context.Background(), other); !errors.Is(err, ports.ErrDeliveryClaimNotCurrent) {
			t.Fatalf("a reply with %s under the rebind's claim: err = %v, want ErrDeliveryClaimNotCurrent", name, err)
		}
	}
	cs := f.cellState(t, env)
	if cs.BoundUID != "uid-1" || cs.BoundRecordUID != "rec-2" || cs.BindingGeneration != 2 || cs.AcceptedSeq != 0 ||
		cs.Status != nil || cs.AckedEpoch != 1 || cs.AckedRevision != 1 {
		t.Fatalf("cell state = %+v, want (uid-1, rec-2) at generation 2, sequence 0, no status, key (1, 1)", cs)
	}
	if got := f.retiredRecords(t, env); len(got) != 1 || got[0] != testRecord {
		t.Fatalf("retired records = %v, want %s", got, testRecord)
	}
	if got := f.retiredUIDs(t, env); len(got) != 0 {
		t.Fatalf("retired UIDs = %v, want none: the resource stayed", got)
	}
	f.wantStatus(t, f.statusPair(t, env, "uid-1", "rec-2", 1, 1), nil)
	f.wantStatus(t, f.statusPair(t, env, "uid-1", testRecord, 31, 1), ports.ErrDeliveryStatusStale)
	if got := f.rebinds(t, env); len(got) != 1 || got[0].state != "acknowledged" {
		t.Fatalf("rebinds = %+v, want the one acknowledged and no other", got)
	}
}

// A rebind's acknowledgement retires whatever of the rebind's pair the agent did not find
// live: its read came after the status that named it, and a UID never comes back. A status
// of that pair is stale afterwards and issues nothing.
func TestDeliveryRebindRetiresWhatItDidNotFindLive(t *testing.T) {
	f, env := boundEnvironment(t, "rebind-gone")
	f.wantStatus(t, f.statusPair(t, env, "uid-2", "rec-2", 1, 1), ports.ErrDeliveryPairNotBound)
	held := f.claimRebind(t, "cell-0")
	// Between the status and the read-back, the release and the record were replaced again.
	f.acknowledge(t, ackPair(held, "uid-3", "rec-3", 1))
	if got := f.retiredUIDs(t, env); len(got) != 2 || got[0] != "uid-1" || got[1] != "uid-2" {
		t.Fatalf("retired UIDs = %v, want uid-1 (replaced) and uid-2 (not found live)", got)
	}
	if got := f.retiredRecords(t, env); len(got) != 2 || got[0] != testRecord || got[1] != "rec-2" {
		t.Fatalf("retired records = %v, want %s (replaced) and rec-2 (not found live)", got, testRecord)
	}
	f.wantStatus(t, f.statusPair(t, env, "uid-2", "rec-2", 2, 1), ports.ErrDeliveryStatusStale)
	f.wantStatus(t, f.statusPair(t, env, "uid-3", "rec-2", 2, 1), ports.ErrDeliveryStatusStale)
	f.wantStatus(t, f.statusPair(t, env, "uid-2", "rec-3", 2, 1), ports.ErrDeliveryStatusStale)
	if got := f.rebinds(t, env); len(got) != 1 {
		t.Fatalf("rebinds = %+v, want only the first: retired pairs issue nothing", got)
	}
	f.wantStatus(t, f.statusPair(t, env, "uid-3", "rec-3", 1, 1), nil)
}

// A status of a retired resource or record is stale and issues nothing.
func TestDeliveryStatusOfARetiredPairIssuesNothing(t *testing.T) {
	f, env := boundEnvironment(t, "rebind-retired")
	f.acknowledge(t, ackPair(f.deliver(t, env, uuid.NewString(), "b"), "uid-2", "rec-2", 1))
	for _, st := range []ports.DeliveryStatus{
		f.statusPair(t, env, "uid-1", "rec-2", 1, 2),
		f.statusPair(t, env, "uid-2", testRecord, 1, 2),
		f.statusPair(t, env, "uid-9", testRecord, 1, 2),
	} {
		f.wantStatus(t, st, ports.ErrDeliveryStatusStale)
	}
	if got := f.rebinds(t, env); len(got) != 0 {
		t.Fatalf("statuses of retired UIDs issued rebinds: %+v", got)
	}
}

// AttemptGuarded for the rebind: only its current, unexpired claim acknowledges it. The
// same cell claiming it again after the claim ran out makes the earlier claim's reply
// stale.
func TestDeliveryRebindNeedsItsCurrentAttempt(t *testing.T) {
	f, env := boundEnvironment(t, "rebind-attempt")
	f.wantStatus(t, f.statusPair(t, env, "uid-1", "rec-2", 1, 1), ports.ErrDeliveryPairNotBound)
	first := f.claimRebind(t, "cell-0")
	f.expire(t, first.ID)
	again := f.claimRebind(t, "cell-0")
	if err := f.dispatch.Acknowledge(context.Background(), ackPair(first, "uid-1", "rec-2", 1)); !errors.Is(err, ports.ErrDeliveryClaimNotCurrent) {
		t.Fatalf("acknowledgement under the expired attempt: err = %v, want ErrDeliveryClaimNotCurrent", err)
	}
	if cs := f.cellState(t, env); cs.BoundRecordUID != testRecord || cs.BindingGeneration != 1 {
		t.Fatalf("an expired attempt bound: %+v", cs)
	}
	f.acknowledge(t, ackPair(again, "uid-1", "rec-2", 1))
	if cs := f.cellState(t, env); cs.BoundRecordUID != "rec-2" || cs.BindingGeneration != 2 {
		t.Fatalf("cell state = %+v, want rec-2 at generation 2", cs)
	}
}

// CellGuarded for the rebind: another cell neither claims it nor acknowledges it, and its
// own status of the environment binds nothing and issues nothing.
func TestDeliveryRebindStaysInItsCell(t *testing.T) {
	f, env := boundEnvironment(t, "rebind-cell")
	f.wantStatus(t, f.statusPair(t, env, "uid-1", "rec-2", 1, 1), ports.ErrDeliveryPairNotBound)
	if got := f.claim(t, "cell-1"); len(got) != 0 {
		t.Fatalf("another cell claimed %+v", got)
	}
	held := f.claimRebind(t, "cell-0")
	foreign := ackPair(held, "uid-1", "rec-2", 1)
	foreign.Claim.CellID = "cell-1"
	if err := f.dispatch.Acknowledge(context.Background(), foreign); !errors.Is(err, ports.ErrDeliveryClaimNotCurrent) {
		t.Fatalf("another cell's acknowledgement: err = %v, want ErrDeliveryClaimNotCurrent", err)
	}
	other := f.statusPair(t, env, "uid-7", "rec-7", 1, 1)
	other.CellID = "cell-1"
	f.wantStatus(t, other, ports.ErrDeliveryPairNotBound)
	if got := f.rebinds(t, env); len(got) != 1 {
		t.Fatalf("rebinds = %+v, want only cell-0's", got)
	}
	if cs := f.cellState(t, env); cs.BoundRecordUID != testRecord {
		t.Fatalf("cell state = %+v after another cell's replies", cs)
	}
}

// A new revision supersedes a pending rebind (IssueApply), and its acknowledgement binds
// what the agent read back.
func TestDeliveryNewRevisionSupersedesARebind(t *testing.T) {
	f, env := boundEnvironment(t, "rebind-superseded")
	f.wantStatus(t, f.statusPair(t, env, "uid-1", "rec-2", 1, 1), ports.ErrDeliveryPairNotBound)
	held := f.deliver(t, env, uuid.NewString(), "b")
	if got := f.rebinds(t, env); len(got) != 1 || got[0].state != "superseded" {
		t.Fatalf("rebinds = %+v, want the one superseded by revision 2", got)
	}
	f.acknowledge(t, ackPair(held, "uid-1", "rec-2", 1))
	if cs := f.cellState(t, env); cs.BoundRecordUID != "rec-2" || cs.BindingGeneration != 2 || cs.AckedRevision != 2 {
		t.Fatalf("cell state = %+v, want rec-2 at generation 2, revision 2", cs)
	}
}

// Two records lost in one revision need two rebinds of the same key, one after the other.
func TestDeliveryTwoRebindsOfOneRevision(t *testing.T) {
	f, env := boundEnvironment(t, "rebind-twice")
	for i, record := range []string{"rec-2", "rec-3"} {
		f.wantStatus(t, f.statusPair(t, env, "uid-1", record, 1, 1), ports.ErrDeliveryPairNotBound)
		f.acknowledge(t, ackPair(f.claimRebind(t, "cell-0"), "uid-1", record, 1))
		if cs := f.cellState(t, env); cs.BoundRecordUID != record || cs.BindingGeneration != int64(i+2) {
			t.Fatalf("cell state = %+v, want %s at generation %d", cs, record, i+2)
		}
	}
	if got := f.rebinds(t, env); len(got) != 2 || got[0].revision != 1 || got[1].revision != 1 {
		t.Fatalf("rebinds = %+v, want two of revision 1", got)
	}
}

// A rebind binds identities: the release may hold a newer revision whose apply failed, and
// the acknowledgement binds it without blocking the rebind. A status of that revision is
// judged against its own command, which failed, so it is stale.
func TestDeliveryRebindBindsAReleaseOfAnotherRevision(t *testing.T) {
	f, env := boundEnvironment(t, "rebind-content")
	op := uuid.NewString()
	failed := f.deliver(t, env, op, "b")
	if err := f.dispatch.Fail(context.Background(), claimOf(failed), "the agent gave up"); err != nil {
		t.Fatal(err)
	}
	f.settle(t, doutTenant, env, op)
	f.wantStatus(t, f.statusPair(t, env, "uid-2", testRecord, 31, 2), ports.ErrDeliveryPairNotBound)
	held := f.claimRebind(t, "cell-0")
	if held.Revision != 1 {
		t.Fatalf("rebind of revision %d, want 1: the key the cell last acknowledged, not the status's", held.Revision)
	}
	ack := ackPair(held, "uid-2", testRecord, 1)
	ack.SnapshotDigest = f.statusPair(t, env, "uid-2", testRecord, 31, 2).SnapshotDigest
	if ack.SnapshotDigest == held.SnapshotDigest {
		t.Fatal("precondition: revisions 1 and 2 carry the same digest")
	}
	f.acknowledge(t, ack)
	f.acknowledge(t, ack)
	if cs := f.cellState(t, env); cs.BoundUID != "uid-2" || cs.AcceptedSeq != 30 {
		t.Fatalf("cell state = %+v, want uid-2 bound with sequence 30 kept", cs)
	}
	f.wantStatus(t, f.statusPair(t, env, "uid-2", testRecord, 31, 2), ports.ErrDeliveryStatusStale)
	f.wantStatus(t, f.statusPair(t, env, "uid-2", testRecord, 32, 1), nil)
}

// A rebind and a new revision at once, in both orders: the status takes the environment's
// row shared and the revision takes it for update, so the rebind is never issued next to
// an apply recorded at the same time (the one-pending index would refuse one of them). The
// party in the middle of its work is held open in a transaction.
func TestDeliveryRebindAndANewRevisionInBothOrders(t *testing.T) {
	t.Run("revision first", func(t *testing.T) {
		f, env := boundEnvironment(t, "rebind-order-rev")
		tx, pid := f.begin(t, doutTenant)
		if _, err := f.outbox.RecordRevision(asTenant(doutTenant), tx, deliveryRequest(doutTenant, env, uuid.NewString(), "b")); err != nil {
			t.Fatal(err)
		}
		done := make(chan struct{})
		var statusErr error
		go func() {
			defer close(done)
			statusErr = f.dispatch.ReportStatus(context.Background(), f.statusPair(t, env, "uid-1", "rec-2", 1, 1))
		}()
		waitAnyBlockedBehind(t, f.worker, pid, done)
		if err := tx.Tx.Commit(asTenant(doutTenant)); err != nil {
			t.Fatal(err)
		}
		<-done
		if !errors.Is(statusErr, ports.ErrDeliveryPairNotBound) {
			t.Fatalf("status behind the new revision: err = %v, want ErrDeliveryPairNotBound", statusErr)
		}
		if got := f.rebinds(t, env); len(got) != 0 {
			t.Fatalf("a rebind was issued next to the pending apply: %+v", got)
		}
	})
	t.Run("status first", func(t *testing.T) {
		f, env := boundEnvironment(t, "rebind-order-status")
		statusTx, statusPID := f.beginWorker(t)
		st := f.statusPair(t, env, "uid-1", "rec-2", 1, 1)
		var envUID pgtype.UUID
		if err := envUID.Scan(env.UID); err != nil {
			t.Fatal(err)
		}
		outcome, err := generated.New().ReportDeliveryStatus(context.Background(), statusTx, generated.ReportDeliveryStatusParams{
			CellID: st.CellID, EnvironmentUid: envUID, ResourceUid: st.ResourceUID, RecordUid: st.RecordUID, Seq: st.Seq,
			Epoch: st.PlacementEpoch, Revision: st.Revision, Generation: st.Generation,
			ObservedGeneration: st.ObservedGeneration, Ready: st.Ready, SnapshotDigest: st.SnapshotDigest,
		})
		if err != nil || outcome != "rebind_issued" {
			t.Fatalf("status in the held transaction: %q, %v, want rebind_issued", outcome, err)
		}
		done := make(chan struct{})
		var recordErr error
		go func() {
			defer close(done)
			_, recordErr = f.tryRecord(t, doutTenant, deliveryRequest(doutTenant, env, uuid.NewString(), "b"))
		}()
		waitAnyBlockedBehind(t, f.worker, statusPID, done)
		if err := statusTx.Commit(context.Background()); err != nil {
			t.Fatal(err)
		}
		<-done
		if recordErr != nil {
			t.Fatalf("revision behind the rebind: %v", recordErr)
		}
		if got := f.rebinds(t, env); len(got) != 1 || got[0].state != "superseded" {
			t.Fatalf("rebinds = %+v, want the one superseded by the revision", got)
		}
		if got := f.claim(t, "cell-0"); len(got) != 1 || got[0].Kind != ports.DeliveryCommandApply || got[0].Revision != 2 {
			t.Fatalf("claimed %+v, want revision 2's apply", got)
		}
	})
}

// A rebind keeps the pair it names, even for the owner: its acknowledgement retires what
// of that pair the agent did not find live, so the pair is part of the command's identity.
func TestDeliveryRebindKeepsItsPair(t *testing.T) {
	f, env := boundEnvironment(t, "rebind-identity")
	f.wantStatus(t, f.statusPair(t, env, "uid-1", "rec-2", 1, 1), ports.ErrDeliveryPairNotBound)
	for _, q := range []string{
		`UPDATE delivery_commands SET target_resource_uid = 'uid-9' WHERE environment_uid = $1 AND kind = 'rebind'`,
		`UPDATE delivery_commands SET target_record_uid = 'rec-9' WHERE environment_uid = $1 AND kind = 'rebind'`,
	} {
		if err := f.execAsOwnerRolledBack(t, q, env.UID); err == nil || !strings.Contains(err.Error(), "keeps its identity and key") {
			t.Errorf("%q: %v, want the identity refusal", q, err)
		}
	}
}

// Migration 000098 rolls back over the rows it introduced (a binding of a pair, a rebind,
// retired UIDs and records) to what 000093 holds: the bound UID, the acknowledged key and
// the accepted status stay, a retired UID stays retired, and 000093's functions go on from
// there. Applied again over those bindings, which name no record, 000098 refuses to run and
// says why.
func TestDeliveryStatusBindingMigrationRollsBackWithRows(t *testing.T) {
	f, env := boundEnvironment(t, "rebind-migration")
	op := uuid.NewString()
	f.acknowledge(t, ackOf(f.deliver(t, env, op, "b"), "uid-2", 1))
	f.settle(t, doutTenant, env, op)
	f.wantStatus(t, f.statusPair(t, env, "uid-2", "rec-2", 1, 2), ports.ErrDeliveryPairNotBound)
	f.acknowledge(t, ackPair(f.claimRebind(t, "cell-0"), "uid-2", "rec-2", 1))
	f.report(t, f.statusPair(t, env, "uid-2", "rec-2", 5, 2))
	f.wantStatus(t, f.statusPair(t, env, "uid-2", "rec-3", 1, 2), ports.ErrDeliveryPairNotBound)

	tx, _ := f.beginAdmin(t)
	ctx := context.Background()
	if _, err := tx.Exec(ctx, migrationStatements(t, "000098_delivery_status_binding.down.sql")); err != nil {
		t.Fatalf("roll back 000098 with rows: %v", err)
	}
	var bound string
	var accepted, acknowledged, rebinds, retired, claimedEnded int
	if err := tx.QueryRow(ctx, `SELECT s.bound_uid, s.accepted_seq,
			(SELECT count(*) FROM delivery_commands c WHERE c.environment_uid = $1 AND c.state = 'acknowledged'),
			(SELECT count(*) FROM delivery_commands c WHERE c.environment_uid = $1 AND c.kind NOT IN ('apply', 'retire')),
			(SELECT count(*) FROM delivery_retired_uids r WHERE r.environment_uid = $1 AND r.resource_uid = 'uid-1'),
			(SELECT count(*) FROM delivery_commands c WHERE c.environment_uid = $1 AND c.state IN ('failed', 'superseded') AND c.claim_id IS NOT NULL)
		FROM delivery_cell_states s WHERE s.environment_uid = $1`, env.UID).
		Scan(&bound, &accepted, &acknowledged, &rebinds, &retired, &claimedEnded); err != nil {
		t.Fatal(err)
	}
	if bound != "uid-2" || accepted != 5 || acknowledged != 2 || rebinds != 0 || retired != 1 || claimedEnded != 0 {
		t.Fatalf("after the rollback: bound %s at %d, %d acknowledged, %d rebinds, uid-1 retired %d times, %d ended commands with a claim; "+
			"want uid-2 at 5, 2, 0, 1, 0", bound, accepted, acknowledged, rebinds, retired, claimedEnded)
	}
	// 000093's status function, as the worker role, inside the same transaction.
	var worker string
	if err := f.worker.QueryRow(ctx, `SELECT session_user`).Scan(&worker); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `SELECT set_config('session_authorization', $1, true)`, worker); err != nil {
		t.Fatalf("act as %s: %v", worker, err)
	}
	digest := f.statusPair(t, env, "uid-2", "rec-2", 6, 2).SnapshotDigest
	report := `SELECT delivery_report_status('cell-0', $1::uuid, $2, $3, 1, 2, 1, 1, true, $4)`
	for _, c := range []struct {
		uid  string
		seq  int64
		want string
	}{{"uid-1", 6, "stale"}, {"uid-2", 5, "stale"}, {"uid-2", 6, "accepted"}} {
		var outcome string
		if err := tx.QueryRow(ctx, report, env.UID, c.uid, c.seq, digest).Scan(&outcome); err != nil || outcome != c.want {
			t.Fatalf("000093 status %d of %s after the rollback: %s, %v, want %s", c.seq, c.uid, outcome, err, c.want)
		}
	}
	if _, err := tx.Exec(ctx, `RESET SESSION AUTHORIZATION`); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, migrationStatements(t, "000098_delivery_status_binding.up.sql")); !isDeliverySQLState(err, "55000") ||
		!strings.Contains(err.Error(), "holds bindings recorded without one") {
		t.Fatalf("000098 over bindings it never recorded: %v, want it refused with its reason", err)
	}
}

// A rebind's acknowledgement and a new revision at once. The revision holds the
// environment's row for update and then supersedes the rebind; the acknowledgement takes
// that row before the command, so it waits for the revision and finds its command
// superseded, instead of locking the command first and waiting for the row in the foreign
// key of the record it retires, which would deadlock. The revision's transaction is held
// open between its two steps: first a replay of the settled operation, which locks the
// row and changes nothing, then the new revision.
func TestDeliveryRebindAcknowledgementWaitsForANewRevision(t *testing.T) {
	f := newDeliveryOutboxFixture(t)
	env := f.environment(t, doutTenant, "rebind-ack-revision", "cell-0")
	op := uuid.NewString()
	f.acknowledge(t, ackOf(f.deliver(t, env, op, "a"), "uid-1", 1))
	f.settle(t, doutTenant, env, op)
	f.wantStatus(t, f.statusPair(t, env, "uid-1", "rec-2", 1, 1), ports.ErrDeliveryPairNotBound)
	held := f.claimRebind(t, "cell-0")

	tx, pid := f.begin(t, doutTenant)
	if rev, err := f.outbox.RecordRevision(asTenant(doutTenant), tx, deliveryRequest(doutTenant, env, op, "a")); err != nil || !rev.Replayed {
		t.Fatalf("replay of the settled operation: %+v, %v", rev, err)
	}
	done := make(chan struct{})
	var ackErr error
	go func() {
		defer close(done)
		ackErr = f.dispatch.Acknowledge(context.Background(), ackPair(held, "uid-1", "rec-2", 1))
	}()
	waitAnyBlockedBehind(t, f.worker, pid, done)
	if _, err := f.outbox.RecordRevision(asTenant(doutTenant), tx, deliveryRequest(doutTenant, env, uuid.NewString(), "b")); err != nil {
		t.Fatalf("new revision while the rebind's acknowledgement waits: %v", err)
	}
	if err := tx.Tx.Commit(asTenant(doutTenant)); err != nil {
		t.Fatal(err)
	}
	<-done
	if !errors.Is(ackErr, ports.ErrDeliveryClaimNotCurrent) {
		t.Fatalf("the rebind's acknowledgement behind the new revision: %v, want ErrDeliveryClaimNotCurrent", ackErr)
	}
	if got := f.rebinds(t, env); len(got) != 1 || got[0].state != "superseded" {
		t.Fatalf("rebinds = %+v, want the one superseded", got)
	}
	if cs := f.cellState(t, env); cs.BoundRecordUID != testRecord || cs.BindingGeneration != 1 {
		t.Fatalf("cell state = %+v, want the first binding untouched", cs)
	}
}
