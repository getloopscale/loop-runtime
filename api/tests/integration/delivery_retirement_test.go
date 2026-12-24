// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package integration

import (
	"context"
	"errors"
	"testing"

	"github.com/google/uuid"

	"github.com/getloopscale/loop-runtime/api/internal/ports"
)

// Deletion of an environment across its cells (migration 000103). Each test names the
// action and the property of formal/delivery/DeliveryProtocol.tla it holds the outbox to,
// except the claim of a confirmation, which the model leaves out and only
// TestDeliveryConfirmationNeedsTheCurrentClaim covers. The fixture is the outbox's
// (delivery_outbox_test.go).

func deleteRequest(env ports.DeliveryEnvironment) ports.DeliveryRevisionRequest {
	in := deliveryRequest(doutTenant, env, uuid.NewString(), "delete")
	in.OperationKind = ports.DeliveryOperationDelete
	return in
}

// moveRetirement stores what a move leaves behind, which no function records yet: a
// pending retirement of the cell the environment left, at the environment's key.
func (f deliveryOutboxFixture) moveRetirement(t *testing.T, env ports.DeliveryEnvironment, rev ports.DeliveryRevision, cell string) {
	t.Helper()
	if _, err := f.admin.Exec(context.Background(), `INSERT INTO delivery_commands
		(tenant_id, environment_uid, cell_id, placement_epoch, revision, revision_cell_id, kind, snapshot_digest)
		VALUES ($1, $2, $3, $4, $5, $6, 'retire', $7)`,
		doutTenant, env.UID, cell, rev.PlacementEpoch, rev.Revision, env.CellID, rev.SnapshotDigest); err != nil {
		t.Fatal(err)
	}
}

// claimRetirement claims the cell's pending command and requires it to be the retirement.
func (f deliveryOutboxFixture) claimRetirement(t *testing.T, cell string) ports.ClaimedDeliveryCommand {
	t.Helper()
	got := f.claim(t, cell)
	if len(got) != 1 || got[0].Kind != ports.DeliveryCommandRetire {
		t.Fatalf("claimed in %s: %+v, want one retirement", cell, got)
	}
	return got[0]
}

func (f deliveryOutboxFixture) confirm(t *testing.T, c ports.ClaimedDeliveryCommand, deletedUpTo int64) (bool, error) {
	t.Helper()
	return f.dispatch.ConfirmRetirement(context.Background(), ports.DeliveryRetirement{Claim: claimOf(c), DeletedUpTo: deletedUpTo})
}

type deletionState struct {
	deletingRevision *int64
	deleted          bool
	inflight         *string
}

func (f deliveryOutboxFixture) deletion(t *testing.T, env ports.DeliveryEnvironment) deletionState {
	t.Helper()
	var st deletionState
	if err := f.admin.QueryRow(context.Background(), `SELECT deleting_revision, deleted_at IS NOT NULL,
		inflight_operation_id::text FROM delivery_environments WHERE environment_uid = $1`, env.UID).
		Scan(&st.deletingRevision, &st.deleted, &st.inflight); err != nil {
		t.Fatal(err)
	}
	return st
}

// Delete: a deletion supersedes every pending command of the environment, the apply in its
// cell and the retirement a move left in another, and records one retirement per cell at
// its own key (DeletionTracked, NoForgottenCell, OnePendingPerCell).
func TestDeliveryDeletionRetiresEveryCellThatMayHoldTheEnvironment(t *testing.T) {
	f := newDeliveryOutboxFixture(t)
	env := f.environment(t, doutTenant, "del-cells", "cell-0")
	first := f.recordSettled(t, doutTenant, deliveryRequest(doutTenant, env, uuid.NewString(), "a"))
	f.moveRetirement(t, env, first, "cell-1")
	f.record(t, doutTenant, deliveryRequest(doutTenant, env, uuid.NewString(), "b"))
	f.settle(t, doutTenant, env, f.inflightOperation(t, env))

	del := f.record(t, doutTenant, deleteRequest(env))

	pending := map[string]ports.DeliveryCommand{}
	for _, c := range f.commands(t, doutTenant, env) {
		if c.State == ports.DeliveryCommandPending {
			if _, twice := pending[c.CellID]; twice {
				t.Fatalf("two pending commands in %s", c.CellID)
			}
			pending[c.CellID] = c
		}
	}
	if len(pending) != 2 {
		t.Fatalf("pending commands = %+v, want a retirement in cell-0 and in cell-1", pending)
	}
	for cell, c := range pending {
		if c.Kind != ports.DeliveryCommandRetire || c.Revision != del.Revision || c.PlacementEpoch != del.PlacementEpoch {
			t.Errorf("%s: pending %+v, want the deletion's retirement at revision %d", cell, c, del.Revision)
		}
	}
	if st := f.deletion(t, env); st.deletingRevision == nil || *st.deletingRevision != del.Revision || st.deleted {
		t.Errorf("deletion = %+v, want deleting since %d and not yet deleted", st, del.Revision)
	}
}

// Every operation needs ~desired.deleting: a deletion is final, and only its own replay
// gets an answer.
func TestDeliveryDeletionIsFinal(t *testing.T) {
	f := newDeliveryOutboxFixture(t)
	env := f.environment(t, doutTenant, "del-final", "cell-0")
	in := deleteRequest(env)
	del := f.record(t, doutTenant, in)

	if again := f.record(t, doutTenant, in); !again.Replayed || again.Revision != del.Revision {
		t.Errorf("replay of the deletion = %+v, want revision %d replayed", again, del.Revision)
	}
	if _, err := f.tryRecord(t, doutTenant, deliveryRequest(doutTenant, env, uuid.NewString(), "after")); !errors.Is(err, ports.ErrDeliveryEnvironmentDeleting) {
		t.Fatalf("deploy after the deletion: err = %v, want ErrDeliveryEnvironmentDeleting", err)
	}
	// Only the cells end the deletion: the request role cannot settle it.
	if err := f.trySettle(t, doutTenant, env, in.OperationID); !errors.Is(err, ports.ErrDeliveryEnvironmentDeleting) {
		t.Fatalf("settle of the deletion: err = %v, want ErrDeliveryEnvironmentDeleting", err)
	}
	if st := f.deletion(t, env); st.inflight == nil {
		t.Fatal("the deletion left flight without a confirmation")
	}
}

// ConfirmDeleted with CheckAllCellsConfirmed: the environment is deleted, and its deletion
// leaves flight, only with the confirmation of the last pending retirement
// (DeletionTracked; mutant without-all-cells-confirmed). A cell that never confirms keeps
// the deletion pending: no deadline is there to end it.
func TestDeliveryEnvironmentIsDeletedOnlyWhenEveryCellConfirmed(t *testing.T) {
	f := newDeliveryOutboxFixture(t)
	env := f.environment(t, doutTenant, "del-all", "cell-0")
	first := f.recordSettled(t, doutTenant, deliveryRequest(doutTenant, env, uuid.NewString(), "a"))
	f.moveRetirement(t, env, first, "cell-1")
	f.record(t, doutTenant, deleteRequest(env))
	origin, current := f.claimRetirement(t, "cell-1"), f.claimRetirement(t, "cell-0")

	if deleted, err := f.confirm(t, origin, env.PlacementEpoch); err != nil || deleted {
		t.Fatalf("first confirmation = %v, %v; want confirmed, not deleted", deleted, err)
	}
	if st := f.deletion(t, env); st.deleted || st.inflight == nil {
		t.Fatalf("after one of two cells: %+v, want the deletion pending and in flight", st)
	}
	if deleted, err := f.confirm(t, current, env.PlacementEpoch); err != nil || !deleted {
		t.Fatalf("last confirmation = %v, %v; want deleted", deleted, err)
	}
	if st := f.deletion(t, env); !st.deleted || st.inflight != nil {
		t.Fatalf("after every cell: %+v, want deleted and out of flight", st)
	}
	// The name is free for a new environment, which gets another UID.
	again := f.environment(t, doutTenant, "del-all", "cell-0")
	if again.UID == env.UID {
		t.Errorf("a new environment of the name got the deleted UID %s", env.UID)
	}
}

// ConfirmDeleted with CheckConfirmCoversKey: a tomb below the command's epoch confirms
// nothing, and the command stays pending (NoLeftoverAfterDelete; mutant
// without-confirm-covers-key: the tomb of a cell's earlier retirement, sent again after
// the environment came back to it).
func TestDeliveryConfirmationNeedsATombThatCoversTheRetirement(t *testing.T) {
	f := newDeliveryOutboxFixture(t)
	env := f.environment(t, doutTenant, "del-covers", "cell-0")
	// The environment came back to its cell at epoch 2.
	if _, err := f.admin.Exec(context.Background(), `UPDATE delivery_environments SET placement_epoch = 2
		WHERE environment_uid = $1`, env.UID); err != nil {
		t.Fatal(err)
	}
	f.record(t, doutTenant, deleteRequest(env))
	c := f.claimRetirement(t, "cell-0")

	if _, err := f.confirm(t, c, 1); !errors.Is(err, ports.ErrDeliveryNotCleaned) {
		t.Fatalf("tomb of epoch 1: err = %v, want ErrDeliveryNotCleaned", err)
	}
	if got := f.commandState(t, env, c.ID); got.State != ports.DeliveryCommandPending {
		t.Fatalf("after a tomb that does not cover it: %s, want pending", got.State)
	}
	if st := f.deletion(t, env); st.deleted {
		t.Fatal("an older tomb deleted the environment")
	}
	if deleted, err := f.confirm(t, c, 2); err != nil || !deleted {
		t.Fatalf("tomb of epoch 2 = %v, %v; want deleted", deleted, err)
	}
}

// ReportDeleted again after a lost answer: the same tomb under the same claim is
// recognised and changes nothing; another one is not the claim's (DeletionTracked).
func TestDeliveryConfirmationSentAgainIsRecognised(t *testing.T) {
	f := newDeliveryOutboxFixture(t)
	env := f.environment(t, doutTenant, "del-again", "cell-0")
	f.record(t, doutTenant, deleteRequest(env))
	c := f.claimRetirement(t, "cell-0")
	if deleted, err := f.confirm(t, c, 1); err != nil || !deleted {
		t.Fatalf("confirmation = %v, %v; want deleted", deleted, err)
	}
	if _, err := f.confirm(t, c, 1); err != nil {
		t.Fatalf("the same confirmation again: %v", err)
	}
	if _, err := f.confirm(t, c, 2); !errors.Is(err, ports.ErrDeliveryClaimNotCurrent) {
		t.Fatalf("another tomb under the same claim: err = %v, want ErrDeliveryClaimNotCurrent", err)
	}
}

// Not in DeliveryProtocol, which confirms without claims; covered only here. A
// confirmation counts only under the command's current, unexpired claim: another claim, or
// one whose lease ran out, confirms nothing, and an expired claim is dropped for good.
func TestDeliveryConfirmationNeedsTheCurrentClaim(t *testing.T) {
	f := newDeliveryOutboxFixture(t)
	env := f.environment(t, doutTenant, "del-claim", "cell-0")
	f.record(t, doutTenant, deleteRequest(env))
	c := f.claimRetirement(t, "cell-0")

	forged := c
	forged.ClaimID = uuid.NewString()
	if _, err := f.confirm(t, forged, 1); !errors.Is(err, ports.ErrDeliveryClaimNotCurrent) {
		t.Fatalf("another claim: err = %v, want ErrDeliveryClaimNotCurrent", err)
	}
	f.expire(t, c.ID)
	if _, err := f.confirm(t, c, 1); !errors.Is(err, ports.ErrDeliveryClaimNotCurrent) {
		t.Fatalf("expired claim: err = %v, want ErrDeliveryClaimNotCurrent", err)
	}
	if got := f.commandState(t, env, c.ID); got.State != ports.DeliveryCommandPending {
		t.Fatalf("after refused confirmations: %s, want pending", got.State)
	}
	if st := f.deletion(t, env); st.deleted {
		t.Fatal("a confirmation without the current claim deleted the environment")
	}
	f.makeDue(t, c.ID)
	again := f.claimRetirement(t, "cell-0")
	if again.ClaimID == c.ClaimID {
		t.Fatal("the expired claim came back")
	}
	if _, err := f.confirm(t, c, 1); !errors.Is(err, ports.ErrDeliveryClaimNotCurrent) {
		t.Fatalf("expired claim after a new one: err = %v, want ErrDeliveryClaimNotCurrent", err)
	}
	if deleted, err := f.confirm(t, again, 1); err != nil || !deleted {
		t.Fatalf("confirmation under the new claim = %v, %v; want deleted", deleted, err)
	}
}

// An apply is confirmed by an acknowledgement of what the cell read back, never by a tomb.
func TestDeliveryConfirmationOfAnApplyIsRefused(t *testing.T) {
	f := newDeliveryOutboxFixture(t)
	env := f.environment(t, doutTenant, "del-apply", "cell-0")
	c := f.deliver(t, env, uuid.NewString(), "a")
	if _, err := f.confirm(t, c, 1); !errors.Is(err, ports.ErrDeliveryOperationNotSupported) {
		t.Fatalf("err = %v, want ErrDeliveryOperationNotSupported", err)
	}
	if got := f.commandState(t, env, c.ID); got.State != ports.DeliveryCommandPending {
		t.Fatalf("apply after a refused confirmation: %s, want pending", got.State)
	}
}

// No status of an environment being deleted counts, and none issues a rebind: the rebind's
// agent would create a record in a cell being cleaned.
func TestDeliveryStatusOfAnEnvironmentBeingDeletedIsStale(t *testing.T) {
	f := newDeliveryOutboxFixture(t)
	env := f.environment(t, doutTenant, "del-status", "cell-0")
	c := f.deliver(t, env, uuid.NewString(), "a")
	f.acknowledge(t, ackOf(c, "uid-1", 1))
	f.settle(t, doutTenant, env, f.inflightOperation(t, env))
	f.record(t, doutTenant, deleteRequest(env))
	retire := f.claimRetirement(t, "cell-0")
	if _, err := f.confirm(t, retire, env.PlacementEpoch); err != nil {
		t.Fatal(err)
	}

	for name, uid := range map[string]string{"the bound pair": "uid-1", "another pair": "uid-2"} {
		if err := f.dispatch.ReportStatus(context.Background(), f.status(t, env, uid, 9, 1, true)); !errors.Is(err, ports.ErrDeliveryStatusStale) {
			t.Errorf("status of %s: err = %v, want ErrDeliveryStatusStale", name, err)
		}
	}
	for _, cmd := range f.commands(t, doutTenant, env) {
		if cmd.Kind == ports.DeliveryCommandRebind {
			t.Errorf("a status issued a rebind into a deleted environment: %+v", cmd)
		}
	}
}

// The confirmation takes the environment's row before the command, the order of every
// other function that takes both: it waits behind a transaction that holds the row, and
// holds no lock on the command while it waits.
func TestDeliveryConfirmationWaitsForTheEnvironmentsRow(t *testing.T) {
	f := newDeliveryOutboxFixture(t)
	env := f.environment(t, doutTenant, "del-order", "cell-0")
	f.record(t, doutTenant, deleteRequest(env))
	c := f.claimRetirement(t, "cell-0")

	holder, holderPID := f.beginAdmin(t)
	if _, err := holder.Exec(context.Background(), `SELECT 1 FROM delivery_environments WHERE environment_uid = $1 FOR NO KEY UPDATE`, env.UID); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	var deleted bool
	var confirmErr error
	go func() {
		defer close(done)
		deleted, confirmErr = f.dispatch.ConfirmRetirement(context.Background(), ports.DeliveryRetirement{Claim: claimOf(c), DeletedUpTo: 1})
	}()
	f.waitBlockedCount(t, holderPID, 1)
	// While it waits it holds nothing of the command: a function that took the command
	// first would wait for the environment's row holding it, the order that deadlocks
	// against delivery_record_revision.
	probe, err := f.admin.Begin(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := probe.Exec(context.Background(), `SELECT 1 FROM delivery_commands WHERE id = $1 FOR UPDATE NOWAIT`, c.ID); err != nil {
		t.Errorf("the waiting confirmation holds the command: %v", err)
	}
	_ = probe.Rollback(context.Background())
	if err := holder.Commit(context.Background()); err != nil {
		t.Fatal(err)
	}
	<-done
	if confirmErr != nil || !deleted {
		t.Fatalf("confirmation after the row was released = %v, %v; want deleted", deleted, confirmErr)
	}
}
