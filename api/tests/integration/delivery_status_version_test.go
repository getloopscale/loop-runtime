// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package integration

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/getloopscale/loop-runtime/api/internal/db/generated"
	"github.com/getloopscale/loop-runtime/api/internal/db/store"
	"github.com/getloopscale/loop-runtime/api/internal/ports"
)

// Statuses ordered by the status version the outbox keeps (migration 000103, #1094;
// formal/delivery/StatusVersion.tla) against a real PostgreSQL, on the roles production
// uses. The agent gets the version, reads the release, and sends the status with the
// version it got; the outbox takes it only at that version, for the acknowledged key and
// digest, and moves the version. The model's guards each have a test here that fails
// without them: the version (CheckVersion), the acknowledged revision (CheckRevision), the
// acknowledged epoch (CheckEpoch), and the acknowledgement moving the version
// (CheckReadAfter's counterpart in the outbox).

func (f deliveryOutboxFixture) retiredUIDs(t *testing.T, env ports.DeliveryEnvironment) []string {
	t.Helper()
	rows, err := f.admin.Query(context.Background(), `SELECT resource_uid FROM delivery_retired_uids WHERE environment_uid = $1 ORDER BY 1`, env.UID)
	if err != nil {
		t.Fatal(err)
	}
	out, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// wantStale sends st and wants it refused as stale, with the environment's cell states
// unchanged.
func (f deliveryOutboxFixture) wantStale(t *testing.T, env ports.DeliveryEnvironment, what string, st ports.DeliveryStatus) {
	t.Helper()
	before := f.cellStates(t, env)
	if err := f.reportErr(st); !errors.Is(err, ports.ErrDeliveryStatusStale) {
		t.Fatalf("%s: err = %v, want ErrDeliveryStatusStale", what, err)
	}
	if after := f.cellStates(t, env); !reflect.DeepEqual(after, before) {
		t.Fatalf("%s changed the cell states from %+v to %+v", what, before, after)
	}
}

func (f deliveryOutboxFixture) cellStates(t *testing.T, env ports.DeliveryEnvironment) []ports.DeliveryCellState {
	t.Helper()
	states, err := f.outbox.CellStates(asTenant(doutTenant), doutTenant, env.UID)
	if err != nil {
		t.Fatal(err)
	}
	return states
}

// reportInTx judges a status in the caller's transaction and returns the outcome the
// function gave.
func reportInTx(t *testing.T, tx pgx.Tx, st ports.DeliveryStatus) (string, error) {
	t.Helper()
	var envUID, session pgtype.UUID
	if err := envUID.Scan(st.EnvironmentUID); err != nil {
		t.Fatal(err)
	}
	if err := session.Scan(st.SessionID); err != nil {
		t.Fatal(err)
	}
	return generated.New().ReportDeliveryStatus(context.Background(), tx, generated.ReportDeliveryStatusParams{
		CellID: st.CellID, EnvironmentUid: envUID, Version: st.Version, ResourceUid: st.ResourceUID,
		Epoch: st.PlacementEpoch, Revision: st.Revision, Generation: st.Generation,
		ObservedGeneration: st.ObservedGeneration, Ready: st.Ready, SnapshotDigest: st.SnapshotDigest,
		SessionID: session, ReportSeq: st.ReportSeq, Components: []byte("[]"), ObservationTimeoutSeconds: 30,
	})
}

// acknowledgeInTx records an acknowledgement in the caller's transaction and returns the
// outcome the function gave.
func acknowledgeInTx(t *testing.T, tx pgx.Tx, ack ports.DeliveryAck) (string, error) {
	t.Helper()
	var id, claimID pgtype.UUID
	if err := id.Scan(ack.Claim.CommandID); err != nil {
		t.Fatal(err)
	}
	if err := claimID.Scan(ack.Claim.ClaimID); err != nil {
		t.Fatal(err)
	}
	return generated.New().AcknowledgeDeliveryCommand(context.Background(), tx, generated.AcknowledgeDeliveryCommandParams{
		CellID: ack.Claim.CellID, ID: id, ClaimID: claimID, ResourceUid: ack.ResourceUID,
		Generation: ack.Generation, SnapshotDigest: ack.SnapshotDigest,
	})
}

// A status is taken only at the version the outbox holds, and taking it moves the version
// (StatusVersion Receive, CheckVersion): the same status sent again with the old version
// is stale. The status held, sent at the current version, changes nothing; a change is
// taken and moves the version again.
func TestDeliveryStatusIsTakenOnlyAtTheCurrentVersion(t *testing.T) {
	f := newDeliveryOutboxFixture(t)
	env := f.environment(t, doutTenant, "status-version", "cell-0")
	if v := f.version(t, env); v != 0 {
		t.Fatalf("version before any acknowledgement = %d, want 0", v)
	}
	f.wantStale(t, env, "a status at version 0, before any acknowledgement", f.status(t, env, "uid-1", 0, 1, false))
	f.acknowledge(t, ackOf(f.deliver(t, env, uuid.NewString(), "a"), "uid-1", 1))
	v := f.version(t, env)
	if v != 1 {
		t.Fatalf("version after the acknowledgement = %d, want 1", v)
	}
	f.report(t, f.status(t, env, "uid-1", v, 1, false))
	f.wantStale(t, env, "a status at the version it moved", f.status(t, env, "uid-1", v, 1, true))
	if changed, err := f.dispatch.ReportStatus(context.Background(), f.status(t, env, "uid-1", v+1, 1, false)); err != nil || changed {
		t.Fatalf("the status held, at the current version: changed %v, %v, want unchanged", changed, err)
	}
	if got := f.version(t, env); got != v+1 {
		t.Fatalf("version after an unchanged status = %d, want %d", got, v+1)
	}
	f.report(t, f.status(t, env, "uid-1", v+1, 1, true))
	cs := f.cellState(t, env)
	if cs.StatusVersion != v+2 || cs.Status == nil || !cs.Status.Ready || cs.Status.Version != v+1 {
		t.Fatalf("cell state = %+v, want version %d holding the ready status taken at %d", cs, v+2, v+1)
	}
}

// Any change of what the status says is taken, each field alone: the release's UID, its
// generation, its observed generation and readiness (the digest is the acknowledged one,
// so it cannot change alone). A status that kept an older observedGeneration would hold
// the certification back (StatusVersion ActivatedEventually).
func TestDeliveryStatusTakesAChangeOfAnyField(t *testing.T) {
	f := newDeliveryOutboxFixture(t)
	env := f.environment(t, doutTenant, "status-fields", "cell-0")
	f.acknowledge(t, ackOf(f.deliver(t, env, uuid.NewString(), "a"), "uid-1", 1))
	base := f.status(t, env, "uid-1", 0, 1, false)
	base.Generation, base.ObservedGeneration = 2, 1
	steps := []struct {
		what   string
		change func(*ports.DeliveryStatus)
	}{
		{"the first status", func(*ports.DeliveryStatus) {}},
		{"the observed generation alone", func(s *ports.DeliveryStatus) { s.ObservedGeneration = 2 }},
		{"the generation alone", func(s *ports.DeliveryStatus) { s.Generation = 3 }},
		{"readiness alone", func(s *ports.DeliveryStatus) { s.Ready = true }},
		{"the UID alone", func(s *ports.DeliveryStatus) { s.ResourceUID = "uid-2" }},
	}
	st := base
	for _, step := range steps {
		step.change(&st)
		st.Version = f.version(t, env)
		if changed, err := f.dispatch.ReportStatus(context.Background(), st); err != nil || !changed {
			t.Fatalf("%s: changed %v, %v, want it taken", step.what, changed, err)
		}
		held := f.cellState(t, env).Status
		if held == nil || held.ResourceUID != st.ResourceUID || held.Generation != st.Generation ||
			held.ObservedGeneration != st.ObservedGeneration || held.Ready != st.Ready || held.Version != st.Version {
			t.Fatalf("%s: holds %+v, want %+v", step.what, held, st)
		}
	}
}

// A status read before an acknowledgement never lands after it (StatusVersion NeverOlder;
// the trace of the mutant without-read-after): the agent got the version while revision 1
// was acknowledged, the acknowledgement of revision 2 moved it, and the status it sends
// with the old version is stale even when it describes revision 2. After it gets the version
// again, its status of revision 2 is taken.
func TestDeliveryStatusReadBeforeAnAcknowledgementIsStale(t *testing.T) {
	f := newDeliveryOutboxFixture(t)
	env := f.environment(t, doutTenant, "status-before-ack", "cell-0")
	op1 := uuid.NewString()
	f.acknowledge(t, ackOf(f.deliver(t, env, op1, "a"), "uid-1", 1))
	f.report(t, f.status(t, env, "uid-1", 1, 1, true))
	got := f.version(t, env)
	f.settle(t, doutTenant, env, op1)
	f.acknowledge(t, ackOf(f.deliver(t, env, uuid.NewString(), "b"), "uid-1", 2))
	if cs := f.cellState(t, env); cs.Status != nil || cs.StatusVersion != got+1 {
		t.Fatalf("cell state after the acknowledgement = %+v, want no status at version %d", cs, got+1)
	}
	f.wantStale(t, env, "a status of revision 1 at the version before the acknowledgement", f.status(t, env, "uid-1", got, 1, true))
	f.wantStale(t, env, "a status of revision 2 at the version before the acknowledgement", f.status(t, env, "uid-1", got, 2, true))
	f.report(t, f.status(t, env, "uid-1", f.version(t, env), 2, true))
}

// A status of any key but the acknowledged one is stale at the current version too: an
// older revision the cell holds again (CheckRevision: the trace of the mutant
// without-revision), the acknowledged revision in another epoch, the pending revision
// before its acknowledgement, a revision the cell blocked, and the acknowledged key with
// other manifests. The outbox gives each revision of an environment one epoch (the primary
// key of delivery_revisions, which every command references), so the model's move back
// that keeps the revision (CheckEpoch) is a new revision here, and the epoch the status
// names is held by the lookup of the key's acknowledged command.
func TestDeliveryStatusOfAnotherKeyIsStale(t *testing.T) {
	f := newDeliveryOutboxFixture(t)
	env := f.environment(t, doutTenant, "status-key", "cell-0")
	op1 := uuid.NewString()
	blocked := f.deliver(t, env, op1, "a")
	diverged := ackOf(blocked, "uid-1", 1)
	diverged.SnapshotDigest = store.SnapshotDigest([]byte("other"))
	if err := f.dispatch.Acknowledge(context.Background(), diverged); !errors.Is(err, ports.ErrDeliveryDigestDiverged) {
		t.Fatalf("divergent read-back: err = %v, want ErrDeliveryDigestDiverged", err)
	}
	f.settle(t, doutTenant, env, op1)
	// Revision 2 carries the same snapshot as the blocked revision 1.
	op2 := uuid.NewString()
	f.acknowledge(t, ackOf(f.deliver(t, env, op2, "a"), "uid-1", 2))
	f.settle(t, doutTenant, env, op2)
	op3 := uuid.NewString()
	f.acknowledge(t, ackOf(f.deliver(t, env, op3, "c"), "uid-1", 3))
	f.settle(t, doutTenant, env, op3)
	f.deliver(t, env, uuid.NewString(), "d") // revision 4, pending
	v := f.version(t, env)

	f.wantStale(t, env, "the blocked revision 1", f.status(t, env, "uid-1", v, 1, true))
	f.wantStale(t, env, "the older revision 2", f.status(t, env, "uid-1", v, 2, true))
	f.wantStale(t, env, "the pending revision 4", f.status(t, env, "uid-1", v, 4, true))
	otherEpoch := f.status(t, env, "uid-1", v, 3, true)
	otherEpoch.PlacementEpoch = 2
	f.wantStale(t, env, "revision 3 in epoch 2", otherEpoch)
	otherDigest := f.status(t, env, "uid-1", v, 3, true)
	otherDigest.SnapshotDigest = store.SnapshotDigest([]byte("other"))
	f.wantStale(t, env, "revision 3 with other manifests", otherDigest)
	elsewhere := f.status(t, env, "uid-1", v, 3, true)
	elsewhere.CellID = "cell-1"
	if err := f.reportErr(elsewhere); !errors.Is(err, ports.ErrDeliveryStatusStale) {
		t.Fatalf("revision 3 reported by cell-1: err = %v, want ErrDeliveryStatusStale", err)
	}
	f.report(t, f.status(t, env, "uid-1", v, 3, true))
}

// The status is of the acknowledged key whatever the release's UID: a release deleted and
// created again from the same apply is reported under its new UID, and the outbox keeps the
// UID the acknowledgement read back next to it, for the activation to compare (part (d),
// StatusVersion ActivatedOnAckedUID).
func TestDeliveryStatusOfARecreatedReleaseKeepsItsUID(t *testing.T) {
	f := newDeliveryOutboxFixture(t)
	env := f.environment(t, doutTenant, "status-recreated", "cell-0")
	f.acknowledge(t, ackOf(f.deliver(t, env, uuid.NewString(), "a"), "uid-1", 1))
	f.report(t, f.status(t, env, "uid-2", f.version(t, env), 1, true))
	cs := f.cellState(t, env)
	if cs.AckedResourceUID != "uid-1" || cs.Status == nil || cs.Status.ResourceUID != "uid-2" {
		t.Fatalf("cell state = %+v, want uid-2's status next to the acknowledged uid-1", cs)
	}
}

// Two statuses sent with the same version at once, as two agents (the elected one and one
// that lost its lease) may: both wait for the cell state's row, one is taken and moves the
// version, and the other is stale. Which one wins is the order of the lock; the outcome is
// one change either way.
func TestDeliveryTwoStatusesAtOneVersionTakeOne(t *testing.T) {
	f := newDeliveryOutboxFixture(t)
	env := f.environment(t, doutTenant, "status-race", "cell-0")
	f.acknowledge(t, ackOf(f.deliver(t, env, uuid.NewString(), "a"), "uid-1", 1))
	v := f.version(t, env)

	holder, holderPID := f.beginAdmin(t)
	if _, err := holder.Exec(context.Background(), `SELECT 1 FROM delivery_cell_states WHERE environment_uid = $1 FOR UPDATE`, env.UID); err != nil {
		t.Fatal(err)
	}
	errs := make([]error, 2)
	changed := make([]bool, 2)
	done := make([]chan struct{}, 2)
	for i := range errs {
		done[i] = make(chan struct{})
		go func(i int) {
			defer close(done[i])
			changed[i], errs[i] = f.dispatch.ReportStatus(context.Background(), f.status(t, env, "uid-1", v, 1, i == 0))
		}(i)
	}
	f.waitBlockedCount(t, holderPID, 2)
	if err := holder.Commit(context.Background()); err != nil {
		t.Fatal(err)
	}
	for i := range done {
		<-done[i]
	}
	taken, stale := 0, 0
	for i := range errs {
		switch {
		case errs[i] == nil && changed[i]:
			taken++
		case errors.Is(errs[i], ports.ErrDeliveryStatusStale):
			stale++
		default:
			t.Fatalf("status %d: changed %v, %v", i, changed[i], errs[i])
		}
	}
	if taken != 1 || stale != 1 {
		t.Fatalf("%d statuses taken and %d stale, want one of each", taken, stale)
	}
	if cs := f.cellState(t, env); cs.StatusVersion != v+1 || cs.Status == nil {
		t.Fatalf("cell state = %+v, want one status at version %d", cs, v+1)
	}
}

// An acknowledgement and a status at once, in both orders (StatusVersion's Ack and Receive
// are each one step). A status that waits behind the acknowledgement is judged on the
// moved version and is stale. A status taken first is dropped by the acknowledgement that
// waited for it, which moves the version past it.
func TestDeliveryStatusAndAcknowledgementInBothOrders(t *testing.T) {
	setup := func(t *testing.T, name string) (deliveryOutboxFixture, ports.DeliveryEnvironment, ports.DeliveryAck, ports.DeliveryStatus) {
		f := newDeliveryOutboxFixture(t)
		env := f.environment(t, doutTenant, name, "cell-0")
		op1 := uuid.NewString()
		f.acknowledge(t, ackOf(f.deliver(t, env, op1, "a"), "uid-1", 1))
		st := f.status(t, env, "uid-1", f.version(t, env), 1, true)
		f.settle(t, doutTenant, env, op1)
		return f, env, ackOf(f.deliver(t, env, uuid.NewString(), "b"), "uid-1", 2), st
	}
	t.Run("acknowledgement first", func(t *testing.T) {
		f, env, ack, st := setup(t, "order-ack")
		ackTx, ackPID := f.beginWorker(t)
		if outcome, err := acknowledgeInTx(t, ackTx, ack); err != nil || outcome != "acknowledged" {
			t.Fatalf("acknowledgement in the held transaction: %q, %v", outcome, err)
		}
		done := make(chan struct{})
		var statusErr error
		go func() {
			defer close(done)
			statusErr = f.reportErr(st)
		}()
		waitAnyBlockedBehind(t, f.worker, ackPID, done)
		if err := ackTx.Commit(context.Background()); err != nil {
			t.Fatal(err)
		}
		<-done
		if !errors.Is(statusErr, ports.ErrDeliveryStatusStale) {
			t.Fatalf("status behind the acknowledgement: err = %v, want ErrDeliveryStatusStale", statusErr)
		}
		if cs := f.cellState(t, env); cs.Status != nil || cs.StatusVersion != st.Version+1 || cs.AckedRevision != 2 {
			t.Fatalf("cell state = %+v, want revision 2 at version %d and no status", cs, st.Version+1)
		}
	})
	t.Run("status first", func(t *testing.T) {
		f, env, ack, st := setup(t, "order-status")
		statusTx, statusPID := f.beginWorker(t)
		if outcome, err := reportInTx(t, statusTx, st); err != nil || outcome != "accepted" {
			t.Fatalf("status in the held transaction: %q, %v", outcome, err)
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
		if cs := f.cellState(t, env); cs.Status != nil || cs.StatusVersion != st.Version+2 || cs.AckedRevision != 2 {
			t.Fatalf("cell state = %+v, want revision 2 at version %d and no status", cs, st.Version+2)
		}
	})
}

// The versions of a cell's environments come back in the order asked: 0 for one the cell
// never acknowledged, and for an environment another cell acknowledged.
func TestDeliveryStatusVersionsAreTheCellsInOrder(t *testing.T) {
	f := newDeliveryOutboxFixture(t)
	acked := f.environment(t, doutTenant, "versions-acked", "cell-0")
	f.acknowledge(t, ackOf(f.deliver(t, acked, uuid.NewString(), "a"), "uid-1", 1))
	f.report(t, f.status(t, acked, "uid-1", 1, 1, true))
	never := f.environment(t, doutTenant, "versions-never", "cell-0")
	other := f.environment(t, doutTenant, "versions-other", "cell-1")
	f.acknowledge(t, ackOf(f.deliver(t, other, uuid.NewString(), "a"), "uid-9", 1))
	versions, err := f.dispatch.StatusVersions(context.Background(), "cell-0", []string{never.UID, acked.UID, other.UID, acked.UID})
	if err != nil || len(versions) != 4 || versions[0] != 0 || versions[1] != 2 || versions[2] != 0 || versions[3] != 2 {
		t.Fatalf("versions = %v, %v, want [0 2 0 2]", versions, err)
	}
	if versions, err := f.dispatch.StatusVersions(context.Background(), "cell-0", nil); err != nil || len(versions) != 0 {
		t.Fatalf("versions of no environment = %v, %v, want none", versions, err)
	}
}

// Migration 000103 rolls back only over a database where it recorded nothing, says why
// otherwise, and goes up again after its rollback. It carries over what 000099 recorded as
// the acknowledged applies say: a cell state takes the UID its apply read back, even when
// a rebind bound another one later, a state no apply acknowledged is dropped, the rebind
// goes, and so does every held status, which no version ordered.
func TestDeliveryStatusVersionMigrationRollsBackOnlyWithoutAcknowledgements(t *testing.T) {
	f := newDeliveryOutboxFixture(t)
	env := f.environment(t, doutTenant, "version-migration", "cell-0")
	f.acknowledge(t, ackOf(f.deliver(t, env, uuid.NewString(), "a"), "uid-1", 1))
	ctx := context.Background()

	tx, _ := f.beginAdmin(t)
	if _, err := tx.Exec(ctx, migrationStatements(t, "000103_delivery_status_version.down.sql")); !isDeliverySQLState(err, "55000") ||
		!strings.Contains(err.Error(), "000099 cannot express") {
		t.Fatalf("roll back 000103 over an acknowledgement: %v, want it refused with its reason", err)
	}
	_ = tx.Rollback(ctx)

	empty, _ := f.beginAdmin(t)
	for _, q := range []string{`DELETE FROM delivery_retired_uids`, `DELETE FROM delivery_cell_states`, `DELETE FROM delivery_commands`,
		`DELETE FROM delivery_restores`, `UPDATE delivery_environments SET recovery_mode = 'serving'`} {
		if _, err := empty.Exec(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	for _, down := range migrationsDownAbove(t, 103) {
		if _, err := empty.Exec(ctx, migrationStatements(t, down)); err != nil {
			t.Fatalf("roll back %s: %v", down, err)
		}
	}
	if _, err := empty.Exec(ctx, migrationStatements(t, "000103_delivery_status_version.down.sql")); err != nil {
		t.Fatalf("roll back 000103 with nothing recorded: %v", err)
	}
	// What 000099 recorded. In cell-0 the apply of revision 1 read back uid-1, and an
	// acknowledged rebind then bound uid-2 with the status it took; in cell-1 a binding
	// that no apply acknowledged; and the rebind command itself.
	for _, q := range []string{
		`INSERT INTO delivery_commands (tenant_id, environment_uid, cell_id, placement_epoch, revision, revision_cell_id, kind,
			snapshot_digest, state, completed_at, claim_id, claim_expires_at, acked_resource_uid, acked_record_uid,
			acked_generation, acked_snapshot_digest)
			SELECT tenant_id, environment_uid, cell_id, placement_epoch, revision, cell_id, 'apply', snapshot_digest,
			'acknowledged', now(), gen_random_uuid(), now(), 'uid-1', 'rec-1', 1, snapshot_digest
			FROM delivery_revisions WHERE environment_uid = $1`,
		`INSERT INTO delivery_commands (tenant_id, environment_uid, cell_id, placement_epoch, revision, revision_cell_id, kind,
			snapshot_digest, target_resource_uid, target_record_uid, state, completed_at, claim_id, claim_expires_at,
			acked_resource_uid, acked_record_uid, acked_generation, acked_snapshot_digest)
			SELECT tenant_id, environment_uid, cell_id, placement_epoch, revision, cell_id, 'rebind', snapshot_digest, 'uid-2', 'rec-1',
			'acknowledged', now(), gen_random_uuid(), now(), 'uid-2', 'rec-1', 1, snapshot_digest
			FROM delivery_revisions WHERE environment_uid = $1`,
		`INSERT INTO delivery_retired_uids (environment_uid, cell_id, tenant_id, resource_uid) VALUES ($1, 'cell-0', 'tn-dout-a', 'uid-1')`,
		`INSERT INTO delivery_cell_states (environment_uid, cell_id, tenant_id, bound_uid, bound_record_uid, binding_generation,
			acked_epoch, acked_revision, status_uid, status_record_uid, status_epoch, status_revision, status_generation,
			status_observed_generation, status_ready, status_digest, status_received_at)
			VALUES ($1, 'cell-0', 'tn-dout-a', 'uid-2', 'rec-1', 2, 1, 1, 'uid-2', 'rec-1', 1, 1, 1, 1, true, repeat('a', 64), now())`,
		`INSERT INTO delivery_cell_states (environment_uid, cell_id, tenant_id, bound_uid, bound_record_uid, binding_generation,
			acked_epoch, acked_revision) VALUES ($1, 'cell-1', 'tn-dout-a', 'uid-9', 'rec-9', 1, 1, 1)`,
	} {
		if _, err := empty.Exec(ctx, q, env.UID); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := empty.Exec(ctx, migrationStatements(t, "000103_delivery_status_version.up.sql")); err != nil {
		t.Fatalf("000103 again after its rollback: %v", err)
	}
	var commands, states, statuses, version, retired int
	var acked string
	if err := empty.QueryRow(ctx, `SELECT (SELECT count(*) FROM delivery_commands WHERE environment_uid = $1),
		(SELECT count(*) FROM delivery_cell_states WHERE environment_uid = $1),
		(SELECT count(*) FROM delivery_cell_states WHERE environment_uid = $1 AND status_uid IS NOT NULL),
		(SELECT status_version FROM delivery_cell_states WHERE environment_uid = $1 AND cell_id = 'cell-0'),
		(SELECT acked_resource_uid FROM delivery_cell_states WHERE environment_uid = $1 AND cell_id = 'cell-0'),
		(SELECT count(*) FROM delivery_retired_uids WHERE environment_uid = $1 AND resource_uid = 'uid-1')`,
		env.UID).Scan(&commands, &states, &statuses, &version, &acked, &retired); err != nil {
		t.Fatal(err)
	}
	if commands != 1 || states != 1 || statuses != 0 || version != 1 || acked != "uid-1" || retired != 1 {
		t.Fatalf("after 000103: %d commands, %d cell states, %d statuses, version %d, acknowledged %s, uid-1 retired %d times; "+
			"want the apply alone, cell-0's state at the UID its apply read back with no status at version 1, cell-1's dropped, "+
			"and uid-1 still retired", commands, states, statuses, version, acked, retired)
	}
	_ = empty.Rollback(ctx)
}

// The rollback of 000103 leaves every delivery function as 000099 installs it: the same
// signatures and the same bodies, compared as text with comments and spacing set aside.
func TestDeliveryStatusVersionRollbackRestoresTheFunctionsOf000099(t *testing.T) {
	f := newDeliveryOutboxFixture(t)
	ctx := context.Background()
	tx, _ := f.beginAdmin(t)
	defer func() { _ = tx.Rollback(ctx) }()
	exec := func(what, sql string) {
		t.Helper()
		if _, err := tx.Exec(ctx, sql); err != nil {
			t.Fatalf("%s: %v", what, err)
		}
	}
	for _, q := range []string{`DELETE FROM delivery_retired_uids`, `DELETE FROM delivery_cell_states`, `DELETE FROM delivery_commands`,
		`DELETE FROM delivery_restores`, `UPDATE delivery_environments SET recovery_mode = 'serving'`} {
		exec(q, q)
	}
	for _, down := range migrationsDownAbove(t, 103) {
		exec("roll back "+down, migrationStatements(t, down))
	}
	exec("roll back 000103", migrationStatements(t, "000103_delivery_status_version.down.sql"))
	restored := deliveryFunctions(t, tx)
	exec("roll back 000099", migrationStatements(t, "000099_delivery_status_binding.down.sql"))
	exec("000099 again", migrationStatements(t, "000099_delivery_status_binding.up.sql"))
	want := deliveryFunctions(t, tx)
	for name, body := range want {
		if got, ok := restored[name]; !ok {
			t.Errorf("the rollback of 000103 left no %s", name)
		} else if got != body {
			t.Errorf("the rollback of 000103 restored %s unlike 000099:\n got %s\nwant %s", name, got, body)
		}
	}
	for name := range restored {
		if _, ok := want[name]; !ok {
			t.Errorf("the rollback of 000103 left %s, which 000099 does not have", name)
		}
	}
	exec("000103 again after its rollback", migrationStatements(t, "000103_delivery_status_version.up.sql"))
}

// deliveryFunctions returns each delivery function of the schema by its signature, with
// its body as text: comments dropped and every run of spacing made one space.
func deliveryFunctions(t *testing.T, tx pgx.Tx) map[string]string {
	t.Helper()
	rows, err := tx.Query(context.Background(), `SELECT p.proname || '(' || pg_get_function_identity_arguments(p.oid) || ')',
		pg_get_function_result(p.oid), p.prosrc
		FROM pg_proc p JOIN pg_namespace n ON n.oid = p.pronamespace
		WHERE n.nspname = 'public' AND p.proname LIKE 'delivery\_%'`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var sig, result, src string
		if err := rows.Scan(&sig, &result, &src); err != nil {
			t.Fatal(err)
		}
		var kept []string
		for _, line := range strings.Split(src, "\n") {
			if i := strings.Index(line, "--"); i >= 0 {
				line = line[:i]
			}
			kept = append(kept, line)
		}
		out[sig] = "RETURNS " + result + " " + strings.Join(strings.Fields(strings.Join(kept, "\n")), " ")
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}
