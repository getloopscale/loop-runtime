// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package integration

// The deletion of an environment through the delivery outbox (migration delivery_environment_deletion;
// formal/delivery/DeliveryProtocol.tla Delete and ConfirmDeleted). The worker records the
// deletion and the cells confirm it, both on the worker pool, as the deletion step of a
// project and the cell gateway do. What the deletion writes is read back from the tables.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/getloopscale/loop-runtime/api/internal/db"
	"github.com/getloopscale/loop-runtime/api/internal/db/store"
	"github.com/getloopscale/loop-runtime/api/internal/events"
	"github.com/getloopscale/loop-runtime/api/internal/ports"
)

func deletionRequest(env ports.DeliveryEnvironment, operationID, content string) ports.DeliveryDeletionRequest {
	return ports.DeliveryDeletionRequest{
		TenantID: doutTenant, EnvironmentUID: env.UID, OperationID: operationID,
		RequestDigest: store.SnapshotDigest([]byte("delete " + content)),
	}
}

func (f deliveryOutboxFixture) deleteEnvironment(t *testing.T, in ports.DeliveryDeletionRequest) ports.DeliveryDeletion {
	t.Helper()
	del, err := f.dispatch.RecordDeletion(context.Background(), in)
	if err != nil {
		t.Fatalf("record the deletion %s: %v", in.OperationID, err)
	}
	return del
}

func (f deliveryOutboxFixture) deletionCells(t *testing.T, env ports.DeliveryEnvironment) []ports.DeliveryDeletionCell {
	t.Helper()
	cells, err := f.outbox.DeletionCells(asTenant(doutTenant), doutTenant, env.UID)
	if err != nil {
		t.Fatalf("deletion cells of %s: %v", env.UID, err)
	}
	return cells
}

// claimRetirement claims the cell's commands and wants the one retirement of the deletion
// among those of its environment.
func (f deliveryOutboxFixture) claimRetirement(t *testing.T, cell string, del ports.DeliveryDeletion) ports.ClaimedDeliveryCommand {
	t.Helper()
	var got []ports.ClaimedDeliveryCommand
	for _, c := range f.claim(t, cell) {
		if c.EnvironmentUID == del.EnvironmentUID {
			got = append(got, c)
		}
	}
	if len(got) != 1 || got[0].Kind != ports.DeliveryCommandRetire || got[0].Revision != del.Revision ||
		got[0].PlacementEpoch != del.PlacementEpoch {
		t.Fatalf("claim in %s = %+v, want the one retirement at revision %d", cell, got, del.Revision)
	}
	return got[0]
}

func (f deliveryOutboxFixture) deletedAt(t *testing.T, env ports.DeliveryEnvironment) bool {
	t.Helper()
	var deleted bool
	if err := f.admin.QueryRow(context.Background(), `SELECT deleted_at IS NOT NULL FROM delivery_environments
		WHERE environment_uid = $1`, env.UID).Scan(&deleted); err != nil {
		t.Fatal(err)
	}
	return deleted
}

// deletedEvents returns the environment.deleted events of the environment, oldest first.
func (f deliveryOutboxFixture) deletedEvents(t *testing.T, env ports.DeliveryEnvironment) []terminalEvent {
	t.Helper()
	rows, err := f.admin.Query(context.Background(), `SELECT id, idempotency_key, event_type, payload FROM platform_events
		WHERE event_type = 'environment.deleted' AND idempotency_key LIKE $1 ORDER BY id`, "delivery/"+env.UID+"/%")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []terminalEvent
	for rows.Next() {
		var e terminalEvent
		var raw []byte
		if err := rows.Scan(&e.ID, &e.Key, &e.Type, &raw); err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(raw, &e.Payload); err != nil {
			t.Fatal(err)
		}
		out = append(out, e)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

// retireLeftCell stores, as the owner, a retirement in cell-1 at the environment's first
// revision that a later revision superseded: the environment left cell-1, which may still
// hold it, and no command of it is pending there.
func (f deliveryOutboxFixture) retireLeftCell(t *testing.T, env ports.DeliveryEnvironment, rev ports.DeliveryRevision) {
	t.Helper()
	if _, err := f.admin.Exec(context.Background(), `INSERT INTO delivery_commands
		(tenant_id, environment_uid, cell_id, placement_epoch, revision, revision_cell_id, kind, snapshot_digest, state, completed_at)
		VALUES ($1, $2, 'cell-1', $3, $4, 'cell-0', 'retire', $5, 'superseded', now())`, doutTenant, env.UID, rev.PlacementEpoch, rev.Revision, rev.SnapshotDigest); err != nil {
		t.Fatal(err)
	}
}

// The deletion ends the operation in flight as cancelled, with ENVIRONMENT_DELETED and its
// terminal event, supersedes every pending command, the apply an agent holds included, and
// sends one retirement at its own key to each cell that may hold the environment: its cell
// and every cell that had a command of it. Until those cells confirm, the environment keeps
// its ACTIVE pointer and nothing says it is deleted.
func TestDeliveryDeletionCancelsTheOperationAndRetiresEveryCell(t *testing.T) {
	f := newDeliveryOutboxFixture(t)
	env := f.environment(t, doutTenant, "del-cells", "cell-0")
	first := uuid.NewString()
	rev1 := f.beginOp(t, operationRequest(env, ports.DeliveryOperationDeploy, first, "v1"))
	f.acknowledged(t, env, "uid-1")
	f.finish(t, finishing{env: env, operation: first, transition: ports.DeliveryTransitionSucceeded})
	f.retireLeftCell(t, env, rev1)

	inflight := uuid.NewString()
	f.beginOp(t, operationRequest(env, ports.DeliveryOperationDeploy, inflight, "v2"))
	held := f.claim(t, "cell-0")
	if len(held) != 1 || held[0].Kind != ports.DeliveryCommandApply {
		t.Fatalf("claim before the deletion = %+v, want the apply of revision 2", held)
	}

	op := uuid.NewString()
	del := f.deleteEnvironment(t, deletionRequest(env, op, "a"))
	if del.Replayed || del.Completed || del.Revision != 3 || del.OperationID != op || del.EnvironmentUID != env.UID {
		t.Fatalf("deletion = %+v, want the new revision 3 of operation %s, not completed", del, op)
	}

	if state, code := f.operationState(t, env, inflight); state != "cancelled" || code != string(events.FailureEnvironmentDeleted) {
		t.Fatalf("the operation in flight ended %s (%q), want cancelled with ENVIRONMENT_DELETED", state, code)
	}
	if got := f.inflightOperation(t, env); got != "" {
		t.Fatalf("operation %s still in flight after the deletion", got)
	}
	evs := f.events(t, env, inflight)
	if len(evs) != 1 || evs[0].Key != "delivery/"+env.UID+"/"+inflight+"/cancelled" || evs[0].Type != "deploy.cancelled" ||
		evs[0].Payload["reason_code"] != string(events.FailureEnvironmentDeleted) {
		t.Fatalf("events of the cancelled operation = %+v, want one deploy.cancelled with ENVIRONMENT_DELETED", evs)
	}
	// The release of the cancelled deploy ends with it, in the deletion's transaction.
	var releaseStatus string
	if err := f.admin.QueryRow(context.Background(), `SELECT status FROM releases WHERE id = $1`,
		releaseOf(env, "v2")).Scan(&releaseStatus); err != nil {
		t.Fatal(err)
	}
	if releaseStatus != "CANCELLED" {
		t.Fatalf("release of the cancelled deploy is %s, want CANCELLED", releaseStatus)
	}

	// The apply the agent held was superseded: writing it now changes nothing.
	if err := f.dispatch.Acknowledge(context.Background(), ackOf(held[0], "uid-2", 2)); !errors.Is(err, ports.ErrDeliveryClaimNotCurrent) {
		t.Fatalf("acknowledging the superseded apply: %v, want ErrDeliveryClaimNotCurrent", err)
	}
	for _, c := range f.commands(t, doutTenant, env) {
		atDeletion := c.Revision == del.Revision
		switch {
		case atDeletion && (c.Kind != ports.DeliveryCommandRetire || c.State != ports.DeliveryCommandPending):
			t.Errorf("command %+v at the deletion's key, want a pending retirement", c)
		case !atDeletion && c.State == ports.DeliveryCommandPending:
			t.Errorf("command %+v still pending after the deletion", c)
		}
	}
	cells := f.deletionCells(t, env)
	want := []ports.DeliveryDeletionCell{
		{CellID: "cell-0", PlacementEpoch: del.PlacementEpoch, Revision: del.Revision},
		{CellID: "cell-1", PlacementEpoch: del.PlacementEpoch, Revision: del.Revision},
	}
	if len(cells) != len(want) || cells[0] != want[0] || cells[1] != want[1] {
		t.Fatalf("deletion cells = %+v, want %+v", cells, want)
	}
	// Each cell gets its retirement and nothing else.
	f.claimRetirement(t, "cell-0", del)
	f.claimRetirement(t, "cell-1", del)
	if got := f.activeRevision(t, env); got == nil || *got != 1 {
		t.Fatalf("ACTIVE pointer %v before any cell confirmed, want revision 1", got)
	}
	if f.deletedAt(t, env) || len(f.deletedEvents(t, env)) != 0 {
		t.Fatal("the environment reads deleted before any cell confirmed")
	}
}

// The environment is deleted only when every cell confirmed: one cell that never answers
// keeps the pointer, the event unwritten and its pending deletion visible. The last
// confirmation clears the pointer, marks the environment deleted and writes
// environment.deleted once; the same confirmation sent again changes nothing.
func TestDeliveryDeletionEndsWhenEveryCellConfirmed(t *testing.T) {
	f := newDeliveryOutboxFixture(t)
	env := f.environment(t, doutTenant, "del-confirm", "cell-0")
	first := uuid.NewString()
	rev1 := f.beginOp(t, operationRequest(env, ports.DeliveryOperationDeploy, first, "v1"))
	f.acknowledged(t, env, "uid-1")
	f.finish(t, finishing{env: env, operation: first, transition: ports.DeliveryTransitionSucceeded})
	f.retireLeftCell(t, env, rev1)
	op := uuid.NewString()
	del := f.deleteEnvironment(t, deletionRequest(env, op, "a"))

	home := f.claimRetirement(t, "cell-0", del)
	if err := f.dispatch.ConfirmRetirement(context.Background(), claimOf(home)); err != nil {
		t.Fatalf("confirm the retirement of cell-0: %v", err)
	}
	cells := f.deletionCells(t, env)
	if len(cells) != 2 || !cells[0].Confirmed || cells[1].Confirmed {
		t.Fatalf("deletion cells = %+v, want cell-0 confirmed and cell-1 pending", cells)
	}
	if got := f.activeRevision(t, env); got == nil || *got != 1 {
		t.Fatalf("ACTIVE pointer %v with cell-1 pending, want revision 1", got)
	}
	if f.deletedAt(t, env) || len(f.deletedEvents(t, env)) != 0 {
		t.Fatal("the environment reads deleted with cell-1 pending")
	}
	if again := f.deleteEnvironment(t, deletionRequest(env, op, "a")); !again.Replayed || again.Completed {
		t.Fatalf("deletion asked again with cell-1 pending = %+v, want replayed, not completed", again)
	}

	left := f.claimRetirement(t, "cell-1", del)
	if err := f.dispatch.ConfirmRetirement(context.Background(), claimOf(left)); err != nil {
		t.Fatalf("confirm the retirement of cell-1: %v", err)
	}
	if got := f.activeRevision(t, env); got != nil {
		t.Fatalf("ACTIVE pointer %d after every cell confirmed, want none", *got)
	}
	if !f.deletedAt(t, env) {
		t.Fatal("the environment is not deleted after every cell confirmed")
	}
	evs := f.deletedEvents(t, env)
	if len(evs) != 1 || evs[0].Key != "delivery/"+env.UID+"/"+op+"/deleted" {
		t.Fatalf("environment.deleted events = %+v, want one under delivery/%s/%s/deleted", evs, env.UID, op)
	}
	for k, v := range map[string]any{
		"event": "environment.deleted", "operation_id": op, "project": "proj-del-confirm",
		"environment": "del-confirm", "environment_uid": env.UID, "revision": float64(del.Revision),
	} {
		if evs[0].Payload[k] != v {
			t.Errorf("payload %s = %v, want %v", k, evs[0].Payload[k], v)
		}
	}

	// The answer to the last confirmation was lost: the agent sends it again.
	if err := f.dispatch.ConfirmRetirement(context.Background(), claimOf(left)); err != nil {
		t.Fatalf("the same confirmation again: %v, want it accepted", err)
	}
	if evs := f.deletedEvents(t, env); len(evs) != 1 {
		t.Fatalf("environment.deleted events after the repeated confirmation = %+v, want one", evs)
	}
	done := f.deleteEnvironment(t, deletionRequest(env, op, "a"))
	if !done.Replayed || !done.Completed || done.Revision != del.Revision {
		t.Fatalf("deletion asked again after it ended = %+v, want replayed and completed at revision %d", done, del.Revision)
	}
}

// An environment has one deletion. Before it is recorded, an operation that recorded another
// revision cannot record it. Once recorded, the same operation gets it again and another
// operation gets the recorded one, under the recorded operation; the same operation with
// another request is refused.
func TestDeliveryDeletionIsRecordedOnce(t *testing.T) {
	f := newDeliveryOutboxFixture(t)
	env := f.environment(t, doutTenant, "del-once", "cell-0")
	deploy := uuid.NewString()
	f.recordSettled(t, doutTenant, deliveryRequest(doutTenant, env, deploy, "v1"))
	if _, err := f.dispatch.RecordDeletion(context.Background(), deletionRequest(env, deploy, "a")); !errors.Is(err, ports.ErrDeliveryOperationConflict) {
		t.Fatalf("a deletion under the operation of a deploy: %v, want ErrDeliveryOperationConflict", err)
	}
	op := uuid.NewString()
	del := f.deleteEnvironment(t, deletionRequest(env, op, "a"))
	before := len(f.commands(t, doutTenant, env))

	if again := f.deleteEnvironment(t, deletionRequest(env, op, "a")); !again.Replayed || again.Revision != del.Revision {
		t.Fatalf("the same deletion again = %+v, want replayed at revision %d", again, del.Revision)
	}
	other := f.deleteEnvironment(t, deletionRequest(env, uuid.NewString(), "b"))
	if !other.Replayed || other.OperationID != op || other.Revision != del.Revision {
		t.Fatalf("another operation's deletion = %+v, want the deletion of %s at revision %d", other, op, del.Revision)
	}
	if _, err := f.dispatch.RecordDeletion(context.Background(), deletionRequest(env, op, "b")); !errors.Is(err, ports.ErrDeliveryOperationConflict) {
		t.Fatalf("the same operation with another request: %v, want ErrDeliveryOperationConflict", err)
	}
	if got := len(f.commands(t, doutTenant, env)); got != before {
		t.Fatalf("the repeated deletions left %d commands, want %d", got, before)
	}
	if _, err := f.dispatch.RecordDeletion(context.Background(), deletionRequest(ports.DeliveryEnvironment{UID: uuid.NewString()}, uuid.NewString(), "c")); !errors.Is(err, ports.ErrDeliveryEnvironmentNotFound) {
		t.Fatalf("the deletion of an unknown environment: %v, want ErrDeliveryEnvironmentNotFound", err)
	}
}

// Nothing is delivered after the deletion: a new revision and a new operation are refused
// with ErrDeliveryEnvironmentDeleting.
func TestDeliveryDeletionRefusesEveryLaterRevision(t *testing.T) {
	f := newDeliveryOutboxFixture(t)
	env := f.environment(t, doutTenant, "del-after", "cell-0")
	f.recordSettled(t, doutTenant, deliveryRequest(doutTenant, env, uuid.NewString(), "v1"))
	f.deleteEnvironment(t, deletionRequest(env, uuid.NewString(), "a"))
	if _, err := f.tryRecord(t, doutTenant, deliveryRequest(doutTenant, env, uuid.NewString(), "v2")); !errors.Is(err, ports.ErrDeliveryEnvironmentDeleting) {
		t.Fatalf("a revision after the deletion: %v, want ErrDeliveryEnvironmentDeleting", err)
	}
	if _, err := f.tryBegin(t, operationRequest(env, ports.DeliveryOperationDeploy, uuid.NewString(), "v3")); !errors.Is(err, ports.ErrDeliveryEnvironmentDeleting) {
		t.Fatalf("an operation after the deletion: %v, want ErrDeliveryEnvironmentDeleting", err)
	}
	// A change of configuration records its operation before any revision: it is refused as
	// well, and leaves no operation starting that could never take a revision.
	changeID := uuid.NewString()
	if _, err := f.tryAsk(t, change(env, ports.DeliveryOperationScale, changeID, 2)); !errors.Is(err, ports.ErrDeliveryEnvironmentDeleting) {
		t.Fatalf("a change of configuration after the deletion: %v, want ErrDeliveryEnvironmentDeleting", err)
	}
	var rows int
	if err := f.admin.QueryRow(context.Background(), `SELECT count(*) FROM delivery_operations
		WHERE environment_uid = $1 AND operation_id = $2`, env.UID, changeID).Scan(&rows); err != nil {
		t.Fatal(err)
	}
	if rows != 0 {
		t.Fatalf("the refused change left %d operation rows, want none", rows)
	}
}

// A deletion and an operation's start take the environment's row in turn. The start that
// commits first is cancelled by the deletion; the start behind a committed deletion is
// refused.
func TestDeliveryDeletionAndAStartSerialize(t *testing.T) {
	f := newDeliveryOutboxFixture(t)

	t.Run("start first", func(t *testing.T) {
		env := f.environment(t, doutTenant, "del-race-a", "cell-0")
		op := uuid.NewString()
		tx, pid := f.begin(t, doutTenant)
		if _, err := f.outbox.BeginOperation(asTenant(doutTenant), tx, f.withRelease(t, operationRequest(env, ports.DeliveryOperationDeploy, op, "v1"))); err != nil {
			t.Fatal(err)
		}
		var delErr error
		done := make(chan struct{})
		go func() {
			defer close(done)
			_, delErr = f.dispatch.RecordDeletion(context.Background(), deletionRequest(env, uuid.NewString(), "a"))
		}()
		f.waitBlockedCount(t, pid, 1)
		if err := tx.Tx.Commit(asTenant(doutTenant)); err != nil {
			t.Fatal(err)
		}
		<-done
		if delErr != nil {
			t.Fatalf("the deletion behind a committed start: %v", delErr)
		}
		if state, code := f.operationState(t, env, op); state != "cancelled" || code != string(events.FailureEnvironmentDeleted) {
			t.Fatalf("the started operation ended %s (%q), want cancelled with ENVIRONMENT_DELETED", state, code)
		}
	})

	t.Run("deletion first", func(t *testing.T) {
		env := f.environment(t, doutTenant, "del-race-b", "cell-0")
		tx, pid := f.beginWorker(t)
		if _, err := tx.Exec(context.Background(), `SELECT * FROM delivery_record_deletion($1, $2::uuid, $3::uuid, $4)`,
			doutTenant, env.UID, uuid.NewString(), store.SnapshotDigest([]byte("delete b"))); err != nil {
			t.Fatal(err)
		}
		var startErr error
		done := make(chan struct{})
		go func() {
			defer close(done)
			_, startErr = f.tryBegin(t, operationRequest(env, ports.DeliveryOperationDeploy, uuid.NewString(), "v1"))
		}()
		f.waitBlockedCount(t, pid, 1)
		if err := tx.Commit(context.Background()); err != nil {
			t.Fatal(err)
		}
		<-done
		if !errors.Is(startErr, ports.ErrDeliveryEnvironmentDeleting) {
			t.Fatalf("a start behind a committed deletion: %v, want ErrDeliveryEnvironmentDeleting", startErr)
		}
	})
}

// An operation the deletion cancelled ends no other way: a decision that comes after it,
// success or failure, is refused and moves nothing.
func TestDeliveryDecisionAfterTheDeletionIsRefused(t *testing.T) {
	f := newDeliveryOutboxFixture(t)
	env := f.environment(t, doutTenant, "del-decide", "cell-0")
	op := uuid.NewString()
	f.beginOp(t, operationRequest(env, ports.DeliveryOperationDeploy, op, "v1"))
	f.acknowledged(t, env, "uid-1")
	f.deleteEnvironment(t, deletionRequest(env, uuid.NewString(), "a"))
	for _, fin := range []finishing{
		{env: env, operation: op, transition: ports.DeliveryTransitionSucceeded},
		{env: env, operation: op, transition: ports.DeliveryTransitionFailed, reasonCode: events.FailureDelivery},
	} {
		if _, _, err := f.tryFinish(t, fin); pgCode(err) != "LD031" {
			t.Fatalf("%s after the deletion: %v, want LD031", fin.transition, err)
		}
	}
	if got := f.activeRevision(t, env); got != nil {
		t.Fatalf("ACTIVE pointer %d after a refused decision, want none", *got)
	}
}

// A confirmation counts only under the current claim of a pending retirement of the cell:
// an expired claim, another cell and an apply are refused, and the retirement is handed out
// again under a new claim.
func TestDeliveryRetirementConfirmationNeedsTheCurrentClaim(t *testing.T) {
	f := newDeliveryOutboxFixture(t)
	env := f.environment(t, doutTenant, "del-claim", "cell-0")
	held := f.deliver(t, env, uuid.NewString(), "v1")
	if err := f.dispatch.ConfirmRetirement(context.Background(), claimOf(held)); !errors.Is(err, ports.ErrDeliveryOperationNotSupported) {
		t.Fatalf("confirming an apply as a retirement: %v, want ErrDeliveryOperationNotSupported", err)
	}
	del := f.deleteEnvironment(t, deletionRequest(env, uuid.NewString(), "a"))
	// The revision in flight had no operation of 000106 to end: the deletion still clears it.
	if got := f.inflightOperation(t, env); got != "" {
		t.Fatalf("operation %s still in flight after the deletion", got)
	}
	first := f.claimRetirement(t, "cell-0", del)

	elsewhere := claimOf(first)
	elsewhere.CellID = "cell-1"
	if err := f.dispatch.ConfirmRetirement(context.Background(), elsewhere); !errors.Is(err, ports.ErrDeliveryClaimNotCurrent) {
		t.Fatalf("a confirmation from another cell: %v, want ErrDeliveryClaimNotCurrent", err)
	}
	f.expire(t, first.ID)
	if err := f.dispatch.ConfirmRetirement(context.Background(), claimOf(first)); !errors.Is(err, ports.ErrDeliveryClaimNotCurrent) {
		t.Fatalf("a confirmation under an expired claim: %v, want ErrDeliveryClaimNotCurrent", err)
	}
	if cells := f.deletionCells(t, env); len(cells) != 1 || cells[0].Confirmed {
		t.Fatalf("deletion cells = %+v after refused confirmations, want cell-0 pending", cells)
	}
	f.makeDue(t, first.ID)
	second := f.claimRetirement(t, "cell-0", del)
	if second.ClaimID == first.ClaimID {
		t.Fatal("the retirement was handed out again under the same claim")
	}
	if err := f.dispatch.ConfirmRetirement(context.Background(), claimOf(second)); err != nil {
		t.Fatalf("a confirmation under the new claim: %v", err)
	}
	if !f.deletedAt(t, env) {
		t.Fatal("the environment is not deleted after its one cell confirmed")
	}
}

// The cell that confirmed holds nothing of the environment: a status it sends later is
// stale whatever its version, and its version reads 0, as before its first acknowledgement. Before it confirms,
// the cell still holds the release and its status is taken.
func TestDeliveryStatusAfterTheRetirementIsStale(t *testing.T) {
	f := newDeliveryOutboxFixture(t)
	env := f.environment(t, doutTenant, "del-status", "cell-0")
	op := uuid.NewString()
	held := f.deliver(t, env, op, "v1")
	f.acknowledge(t, ackOf(held, "uid-1", 1))
	f.settle(t, doutTenant, env, op)
	st := f.status(t, env, "uid-1", f.version(t, env), 1, true)
	del := f.deleteEnvironment(t, deletionRequest(env, uuid.NewString(), "a"))
	f.report(t, st)

	retire := f.claimRetirement(t, "cell-0", del)
	if err := f.dispatch.ConfirmRetirement(context.Background(), claimOf(retire)); err != nil {
		t.Fatal(err)
	}
	if got := f.version(t, env); got != 0 {
		t.Fatalf("status version after the retirement = %d, want 0", got)
	}
	// A status that was late, from before the confirmation, at a version above any the cell
	// state held, is refused too: no state of the cell is left to take it.
	for _, version := range []int64{0, st.Version, st.Version + 1, 7} {
		st.Version, st.Ready = version, false
		if err := f.reportErr(st); !errors.Is(err, ports.ErrDeliveryStatusStale) {
			t.Fatalf("status at version %d after the retirement: %v, want ErrDeliveryStatusStale", version, err)
		}
	}
}

// A restored database deletes nothing until recovery ends.
func TestDeliveryDeletionWaitsForRecovery(t *testing.T) {
	f := newDeliveryOutboxFixture(t)
	env := f.environment(t, doutTenant, "del-recovery", "cell-0")
	f.recordSettled(t, doutTenant, deliveryRequest(doutTenant, env, uuid.NewString(), "v1"))
	ctx := context.Background()
	tx, err := f.admin.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	// The recovery mode moves only through the restore procedure, for every environment;
	// the owner sets it on this one with the guards off.
	for _, q := range []string{
		`SET LOCAL session_replication_role = replica`,
		`UPDATE delivery_environments SET recovery_mode = 'recovering' WHERE environment_uid = '` + env.UID + `'`,
	} {
		if _, err := tx.Exec(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := f.dispatch.RecordDeletion(ctx, deletionRequest(env, uuid.NewString(), "a")); !errors.Is(err, ports.ErrDeliveryEnvironmentRecovering) {
		t.Fatalf("a deletion while recovering: %v, want ErrDeliveryEnvironmentRecovering", err)
	}
	if cells := f.deletionCells(t, env); len(cells) != 0 {
		t.Fatalf("deletion cells while recovering = %+v, want none", cells)
	}
}

// Only an apply is acknowledged with a read-back, and it still needs all of it; a retirement
// is acknowledged with none. The case of an apply runs with the triggers off, so the
// constraint itself decides.
func TestDeliveryAcknowledgementReadBackDependsOnTheKind(t *testing.T) {
	f := newDeliveryOutboxFixture(t)
	env := f.environment(t, doutTenant, "del-acked", "cell-0")
	rev := f.recordSettled(t, doutTenant, deliveryRequest(doutTenant, env, uuid.NewString(), "v1"))
	f.record(t, doutTenant, deliveryRequest(doutTenant, env, uuid.NewString(), "v2"))
	retire := `INSERT INTO delivery_commands (tenant_id, environment_uid, cell_id, placement_epoch, revision,
		revision_cell_id, kind, snapshot_digest, state, completed_at, claim_id, claim_expires_at%s)
		VALUES ('tn-dout-a', '` + env.UID + `', 'cell-1', ` + fmt.Sprint(rev.PlacementEpoch) + `, 1, 'cell-0', 'retire', '` + rev.SnapshotDigest + `',
		'acknowledged', now(), gen_random_uuid(), now()%s)`
	cases := []struct {
		name string
		sql  string
		want string // the constraint that refuses it; empty when it is stored
	}{
		{"an apply acknowledged without a resource UID", `UPDATE delivery_commands SET state = 'acknowledged', completed_at = now(),
			claim_id = gen_random_uuid(), claim_expires_at = now(), acked_generation = 2, acked_snapshot_digest = snapshot_digest
			WHERE environment_uid = '` + env.UID + `' AND revision = 2`, "delivery_commands_acked"},
		{"an apply acknowledged without anything read back", `UPDATE delivery_commands SET state = 'acknowledged', completed_at = now(),
			claim_id = gen_random_uuid(), claim_expires_at = now()
			WHERE environment_uid = '` + env.UID + `' AND revision = 2`, "delivery_commands_acked"},
		{"a pending apply with a read-back", `UPDATE delivery_commands SET acked_resource_uid = 'uid-2', acked_generation = 2,
			acked_snapshot_digest = snapshot_digest WHERE environment_uid = '` + env.UID + `' AND revision = 2`, "delivery_commands_acked"},
		{"a retirement acknowledged with a read-back", fmt.Sprintf(retire, ", acked_resource_uid, acked_generation, acked_snapshot_digest",
			", 'uid-9', 1, '"+rev.SnapshotDigest+"'"), "delivery_commands_acked"},
		{"a retirement acknowledged without a read-back", fmt.Sprintf(retire, "", ""), ""},
	}
	ctx := context.Background()
	for _, c := range cases {
		tx, err := f.admin.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := tx.Exec(ctx, `SET LOCAL session_replication_role = replica`); err != nil {
			t.Fatal(err)
		}
		_, err = tx.Exec(ctx, c.sql)
		_ = tx.Rollback(ctx)
		switch {
		case c.want == "" && err != nil:
			t.Errorf("%s was refused: %v", c.name, err)
		case c.want != "" && (err == nil || !strings.Contains(err.Error(), c.want+"\"")):
			t.Errorf("%s: %v, want it refused by %s", c.name, err, c.want)
		}
	}
}

// A retirement the deletion did not create cannot be pending: one older than the cell's
// pending deletion, or one of a deletion that already ended, means something else wrote the
// outbox. Its confirmation fails loudly and changes nothing. The owner stores each state
// with the triggers off.
func TestDeliveryRetirementConfirmationRefusesAnImpossibleOutbox(t *testing.T) {
	f := newDeliveryOutboxFixture(t)
	ctx := context.Background()
	impossible := func(t *testing.T, env ports.DeliveryEnvironment, revision int64) ports.DeliveryClaim {
		t.Helper()
		tx, err := f.admin.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx.Rollback(ctx) }()
		if _, err := tx.Exec(ctx, `SET LOCAL session_replication_role = replica`); err != nil {
			t.Fatal(err)
		}
		var claim ports.DeliveryClaim
		if err := tx.QueryRow(ctx, `INSERT INTO delivery_commands (tenant_id, environment_uid, cell_id, placement_epoch, revision,
			revision_cell_id, kind, snapshot_digest, claim_id, claim_expires_at)
			SELECT tenant_id, environment_uid, 'cell-0', placement_epoch, $2, cell_id, 'retire', snapshot_digest,
				gen_random_uuid(), now() + interval '1 hour'
			FROM delivery_revisions WHERE environment_uid = $1 AND revision = 1
			RETURNING cell_id, id::text, claim_id::text`, env.UID, revision).Scan(&claim.CellID, &claim.CommandID, &claim.ClaimID); err != nil {
			t.Fatal(err)
		}
		if err := tx.Commit(ctx); err != nil {
			t.Fatal(err)
		}
		return claim
	}

	t.Run("older than the pending deletion", func(t *testing.T) {
		env := f.environment(t, doutTenant, "del-imp-old", "cell-0")
		f.recordSettled(t, doutTenant, deliveryRequest(doutTenant, env, uuid.NewString(), "v1"))
		f.recordSettled(t, doutTenant, deliveryRequest(doutTenant, env, uuid.NewString(), "v2"))
		del := f.deleteEnvironment(t, deletionRequest(env, uuid.NewString(), "a"))
		// One command is pending per cell (uq_delivery_commands_pending): the deletion's
		// retirement ends without a confirmation first, as a failure of it would.
		tx, err := f.admin.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		for _, q := range []string{`SET LOCAL session_replication_role = replica`,
			`UPDATE delivery_commands SET state = 'failed', completed_at = now() WHERE environment_uid = '` + env.UID + `' AND revision = ` + fmt.Sprint(del.Revision)} {
			if _, err := tx.Exec(ctx, q); err != nil {
				_ = tx.Rollback(ctx)
				t.Fatal(err)
			}
		}
		if err := tx.Commit(ctx); err != nil {
			t.Fatal(err)
		}
		claim := impossible(t, env, 2)
		if err := f.dispatch.ConfirmRetirement(ctx, claim); pgCode(err) != "LD041" {
			t.Fatalf("confirming a retirement older than the deletion: %v, want LD041", err)
		}
		if cells := f.deletionCells(t, env); len(cells) != 1 || cells[0].Confirmed {
			t.Fatalf("deletion cells = %+v, want cell-0 still pending", cells)
		}
	})

	t.Run("after the deletion ended", func(t *testing.T) {
		env := f.environment(t, doutTenant, "del-imp-done", "cell-0")
		f.recordSettled(t, doutTenant, deliveryRequest(doutTenant, env, uuid.NewString(), "v1"))
		del := f.deleteEnvironment(t, deletionRequest(env, uuid.NewString(), "a"))
		if err := f.dispatch.ConfirmRetirement(ctx, claimOf(f.claimRetirement(t, "cell-0", del))); err != nil {
			t.Fatal(err)
		}
		claim := impossible(t, env, del.Revision+1)
		if err := f.dispatch.ConfirmRetirement(ctx, claim); pgCode(err) != "LD042" {
			t.Fatalf("confirming a retirement after the deletion ended: %v, want LD042", err)
		}
		if evs := f.deletedEvents(t, env); len(evs) != 1 {
			t.Fatalf("environment.deleted events = %+v, want the one of the deletion", evs)
		}
	})
}

// A retirement of the deletion is not failed: it ends only by its confirmation, so the
// agent defers it and it is handed out again.
func TestDeliveryDeletionRetirementIsNotFailed(t *testing.T) {
	f := newDeliveryOutboxFixture(t)
	env := f.environment(t, doutTenant, "del-fail", "cell-0")
	f.recordSettled(t, doutTenant, deliveryRequest(doutTenant, env, uuid.NewString(), "v1"))
	del := f.deleteEnvironment(t, deletionRequest(env, uuid.NewString(), "a"))
	held := f.claimRetirement(t, "cell-0", del)
	if err := f.dispatch.Fail(context.Background(), claimOf(held), "cell gone"); !errors.Is(err, ports.ErrDeliveryOperationNotSupported) {
		t.Fatalf("failing the deletion's retirement: %v, want ErrDeliveryOperationNotSupported", err)
	}
	if c := f.commandState(t, env, held.ID); c.State != ports.DeliveryCommandPending {
		t.Fatalf("the retirement is %s after a refused failure, want pending", c.State)
	}
	if err := f.dispatch.ConfirmRetirement(context.Background(), claimOf(held)); err != nil {
		t.Fatalf("confirming the retirement after the refused failure: %v", err)
	}
	if !f.deletedAt(t, env) {
		t.Fatal("the environment is not deleted after its one cell confirmed")
	}
}

// Two cells confirming at once see each other: the second waits for the environment's row,
// then reads the first one's confirmation, and the environment is deleted once.
func TestDeliveryConcurrentConfirmationsEndTheDeletionOnce(t *testing.T) {
	f := newDeliveryOutboxFixture(t)
	env := f.environment(t, doutTenant, "del-two", "cell-0")
	rev := f.recordSettled(t, doutTenant, deliveryRequest(doutTenant, env, uuid.NewString(), "v1"))
	f.retireLeftCell(t, env, rev)
	op := uuid.NewString()
	del := f.deleteEnvironment(t, deletionRequest(env, op, "a"))
	home := claimOf(f.claimRetirement(t, "cell-0", del))
	left := claimOf(f.claimRetirement(t, "cell-1", del))

	ctx := context.Background()
	tx, pid := f.beginWorker(t)
	var outcome string
	if err := tx.QueryRow(ctx, `SELECT delivery_confirm_retirement($1, $2::uuid, $3::uuid)`, home.CellID, home.CommandID, home.ClaimID).Scan(&outcome); err != nil || outcome != "acknowledged" {
		t.Fatalf("the first confirmation: %q, %v", outcome, err)
	}
	var secondErr error
	done := make(chan struct{})
	go func() {
		defer close(done)
		secondErr = f.dispatch.ConfirmRetirement(ctx, left)
	}()
	f.waitBlockedCount(t, pid, 1)
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	<-done
	if secondErr != nil {
		t.Fatalf("the second confirmation: %v", secondErr)
	}
	if !f.deletedAt(t, env) {
		t.Fatal("the environment is not deleted after both cells confirmed at once")
	}
	if evs := f.deletedEvents(t, env); len(evs) != 1 {
		t.Fatalf("environment.deleted events = %+v, want one", evs)
	}
}

// The deletion's functions run under READ COMMITTED only: under a snapshot of its own, the
// last of two confirmations would miss the other one and the deletion would never end.
func TestDeliveryDeletionRefusesAnotherIsolation(t *testing.T) {
	f := newDeliveryOutboxFixture(t)
	env := f.environment(t, doutTenant, "del-iso", "cell-0")
	f.recordSettled(t, doutTenant, deliveryRequest(doutTenant, env, uuid.NewString(), "v1"))
	ctx := context.Background()
	call := func(q string, args ...any) error {
		tx, err := f.worker.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead})
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx.Rollback(ctx) }()
		_, err = tx.Exec(ctx, q, args...)
		return err
	}
	if err := call(`SELECT * FROM delivery_record_deletion($1, $2::uuid, $3::uuid, $4)`, doutTenant, env.UID, uuid.NewString(),
		store.SnapshotDigest([]byte("delete iso"))); pgCode(err) != "LD006" {
		t.Fatalf("a deletion under REPEATABLE READ: %v, want LD006", err)
	}
	del := f.deleteEnvironment(t, deletionRequest(env, uuid.NewString(), "a"))
	held := claimOf(f.claimRetirement(t, "cell-0", del))
	if err := call(`SELECT delivery_confirm_retirement($1, $2::uuid, $3::uuid)`, held.CellID, held.CommandID, held.ClaimID); pgCode(err) != "LD006" {
		t.Fatalf("a confirmation under REPEATABLE READ: %v, want LD006", err)
	}
}

// The worker reads every tenant's deletions, with no tenant scope, as it reads their
// commands.
func TestDeliveryWorkerReadsTheDeletionCells(t *testing.T) {
	f := newDeliveryOutboxFixture(t)
	env := f.environment(t, doutTenant, "del-worker", "cell-0")
	f.recordSettled(t, doutTenant, deliveryRequest(doutTenant, env, uuid.NewString(), "v1"))
	f.deleteEnvironment(t, deletionRequest(env, uuid.NewString(), "a"))
	cells, err := f.dispatch.DeletionCells(context.Background(), doutTenant, env.UID)
	if err != nil || len(cells) != 1 || cells[0].CellID != "cell-0" {
		t.Fatalf("deletion cells read by the worker = %+v, %v, want cell-0", cells, err)
	}
	if other, err := f.outbox.DeletionCells(asTenant(doutOther), doutTenant, env.UID); err != nil || len(other) != 0 {
		t.Fatalf("deletion cells read under another tenant = %+v, %v, want none", other, err)
	}
}

// The rollback of the migration refuses while a deletion is recorded, run as the schema's
// owner, who sees no row of a tenant without setting the row security aside.
func TestDeliveryDeletionRollbackRefusesWhileADeletionIsRecorded(t *testing.T) {
	f := newDeliveryOutboxFixture(t)
	env := f.environment(t, doutTenant, "del-down", "cell-0")
	f.recordSettled(t, doutTenant, deliveryRequest(doutTenant, env, uuid.NewString(), "v1"))
	f.deleteEnvironment(t, deletionRequest(env, uuid.NewString(), "a"))
	ctx := context.Background()
	tx, err := f.owner(t).Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, migrationStatements(t, "000124_delivery_environment_deletion.down.sql")); pgCode(err) != "55000" {
		t.Fatalf("the rollback with a deletion recorded: %v, want 55000", err)
	}
}

// deleteWorkflowEnvironment records the deletion of a workflow fixture's environment.
func (f workflowRunFixture) deleteEnvironment(t *testing.T, env ports.DeliveryEnvironment) {
	t.Helper()
	outbox := &store.PostgresDeliveryOutbox{DB: &db.PgxAdapter{Pool: f.worker}}
	if _, err := outbox.RecordDeletion(context.Background(), ports.DeliveryDeletionRequest{
		TenantID: wfrTenant, EnvironmentUID: env.UID, OperationID: uuid.NewString(),
		RequestDigest: store.SnapshotDigest([]byte("delete " + env.UID)),
	}); err != nil {
		t.Fatalf("record the deletion of %s: %v", env.UID, err)
	}
}

// No workflow run is requested in an environment once its deletion is recorded: a start and
// a retry record no revision, and are refused as one is (LD040).
func TestDeliveryDeletionRefusesWorkflowRuns(t *testing.T) {
	f := newWorkflowRunFixture(t)
	env, rev := f.environment(t, wfrTenant, "del-wf-start")
	f.deleteEnvironment(t, env)
	if _, err := f.runs.Start(asTenant(wfrTenant), startRequest(wfrTenant, env, rev, "del-wf-start", "agent")); !errors.Is(err, ports.ErrDeliveryEnvironmentDeleting) {
		t.Fatalf("a workflow start after the deletion: %v, want ErrDeliveryEnvironmentDeleting", err)
	}

	retried, previous := f.failedAttempt(t, "del-wf-retry")
	f.deleteEnvironment(t, retried)
	if _, err := f.runs.Retry(asTenant(wfrTenant), retryOf(previous, "retry after the deletion")); !errors.Is(err, ports.ErrDeliveryEnvironmentDeleting) {
		t.Fatalf("a workflow retry after the deletion: %v, want ErrDeliveryEnvironmentDeleting", err)
	}
}

// An environment that was never delivered is still deleted in its own cell: the cell may
// have been handed it by a command a restore forgot, and only its confirmation ends the
// deletion.
func TestDeliveryDeletionOfAnUndeliveredEnvironmentRetiresItsCell(t *testing.T) {
	f := newDeliveryOutboxFixture(t)
	env := f.environment(t, doutTenant, "del-new", "cell-0")
	del := f.deleteEnvironment(t, deletionRequest(env, uuid.NewString(), "a"))
	if del.Revision != 1 {
		t.Fatalf("deletion of an undelivered environment = %+v, want revision 1", del)
	}
	if cells := f.deletionCells(t, env); len(cells) != 1 || cells[0].CellID != "cell-0" {
		t.Fatalf("deletion cells = %+v, want cell-0", cells)
	}
	f.claimRetirement(t, "cell-0", del)
}

// What the functions refuse before they write: an argument the store would refuse, called
// directly; and an environment marked deleted without a deletion of the outbox. The worker
// reads every tenant's deletions, as it reads their cells.
func TestDeliveryDeletionFunctionsRefuseWhatTheStoreWould(t *testing.T) {
	f := newDeliveryOutboxFixture(t)
	env := f.environment(t, doutTenant, "del-args", "cell-0")
	ctx := context.Background()
	for name, c := range map[string]struct {
		sql  string
		args []any
	}{
		"a NULL digest":    {`SELECT * FROM delivery_record_deletion($1, $2::uuid, $3::uuid, NULL)`, []any{doutTenant, env.UID, uuid.NewString()}},
		"a digest not hex": {`SELECT * FROM delivery_record_deletion($1, $2::uuid, $3::uuid, 'x')`, []any{doutTenant, env.UID, uuid.NewString()}},
		"a NULL claim":     {`SELECT delivery_confirm_retirement('cell-0', $1::uuid, NULL)`, []any{uuid.NewString()}},
	} {
		if _, err := f.worker.Exec(ctx, c.sql, c.args...); pgCode(err) != "LD006" {
			t.Errorf("%s: %v, want LD006", name, err)
		}
	}

	tx, err := f.admin.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{`SET LOCAL session_replication_role = replica`,
		`UPDATE delivery_environments SET deleted_at = now() WHERE environment_uid = '` + env.UID + `'`} {
		if _, err := tx.Exec(ctx, q); err != nil {
			_ = tx.Rollback(ctx)
			t.Fatal(err)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := f.dispatch.RecordDeletion(ctx, deletionRequest(env, uuid.NewString(), "a")); !errors.Is(err, ports.ErrDeliveryEnvironmentNotFound) {
		t.Fatalf("the deletion of an environment deleted outside the outbox: %v, want ErrDeliveryEnvironmentNotFound", err)
	}

	other := f.environment(t, doutTenant, "del-args-read", "cell-0")
	f.deleteEnvironment(t, deletionRequest(other, uuid.NewString(), "b"))
	var seen int
	if err := f.worker.QueryRow(ctx, `SELECT count(*) FROM delivery_deletions WHERE environment_uid = $1`, other.UID).Scan(&seen); err != nil || seen != 1 {
		t.Fatalf("the worker reads %d deletions of the environment (%v), want 1", seen, err)
	}
}

// A stage that succeeds after the deletion still ends: the report that ends it is taken and
// the next stage is inserted, with no operation, for the deletion's worker step to cancel.
// Refusing it would roll the report back and leave the stage running for good.
func TestDeliveryDeletionLetsARunningStageEnd(t *testing.T) {
	f := newWorkflowRunFixture(t)
	env, rev := f.environment(t, wfrTenant, "del-wf-chain")
	started := f.start(t, startRequest(wfrTenant, env, rev, "del-wf-chain", "plan", "act"))
	f.granted(t, started.RunID, "pod-a")
	f.report(t, complete(reportOf(started.RunID, 1)))
	f.record(t, outputOf(started.RunID, wfrJob, "pod-a", "the plan"))
	f.deleteEnvironment(t, env)
	f.report(t, complete(reportOf(started.RunID, 1), succeeded("pod-a")))
	runs := f.runsOfWorkflow(t, started.WorkflowID)
	if len(runs) != 2 || runs[0].State != ports.WorkflowRunSucceeded || runs[1].State != ports.WorkflowRunPending {
		t.Fatalf("runs after the deletion = %+v, want the first Succeeded and the second Pending", runs)
	}
}

// A deletion names its tenant: another tenant's request finds no environment and writes
// nothing, though the worker sees every tenant's rows.
func TestDeliveryDeletionOfAnotherTenantsEnvironmentIsRefused(t *testing.T) {
	f := newDeliveryOutboxFixture(t)
	env := f.environment(t, doutTenant, "del-tenant", "cell-0")
	in := deletionRequest(env, uuid.NewString(), "a")
	in.TenantID = doutOther
	if _, err := f.dispatch.RecordDeletion(context.Background(), in); !errors.Is(err, ports.ErrDeliveryEnvironmentNotFound) {
		t.Fatalf("a deletion under another tenant: %v, want ErrDeliveryEnvironmentNotFound", err)
	}
	if cells := f.deletionCells(t, env); len(cells) != 0 {
		t.Fatalf("deletion cells = %+v after another tenant's request, want none", cells)
	}
}

// The deletion ends every operation it finds, not only the one in flight: a pending deploy
// and the change of configuration folded into it, a change pending as a set of its own, and
// an operation still starting. None of them starts after the deletion, nothing is left in
// flight, and the deletion's revision is the last one: a terminal transition that handed
// the pending set on would start an operation the deletion can never end.
func TestDeliveryDeletionEndsEveryOperationPendingStartingOrInFlight(t *testing.T) {
	deleted := func(t *testing.T, f deliveryOutboxFixture, env ports.DeliveryEnvironment, ops ...string) {
		t.Helper()
		del := f.deleteEnvironment(t, deletionRequest(env, uuid.NewString(), "a"))
		for _, op := range ops {
			if row := f.op(t, env, op); row.State != "cancelled" || row.ReasonCode != string(events.FailureEnvironmentDeleted) {
				t.Errorf("operation %s after the deletion = %+v, want cancelled with ENVIRONMENT_DELETED", op, row)
			}
		}
		if got := f.inflightOperation(t, env); got != "" {
			t.Errorf("operation %s in flight after the deletion", got)
		}
		var open int
		if err := f.admin.QueryRow(context.Background(), `SELECT count(*) FROM delivery_operations
			WHERE environment_uid = $1 AND state IN ('pending', 'starting', 'in_flight')`, env.UID).Scan(&open); err != nil {
			t.Fatal(err)
		}
		if open != 0 {
			t.Errorf("%d operations pending, starting or in flight after the deletion, want none", open)
		}
		if last := f.lastRevision(t, env); last != del.Revision {
			t.Errorf("last revision %d after the deletion, want the deletion's %d", last, del.Revision)
		}
	}

	t.Run("a deploy in flight, a pending deploy and the change folded into it", func(t *testing.T) {
		f := newDeliveryOutboxFixture(t)
		env := f.environment(t, doutTenant, "del-sets", "cell-0")
		d1, d2, c2, d3 := uuid.NewString(), uuid.NewString(), uuid.NewString(), uuid.NewString()
		f.ask(t, operationRequest(env, ports.DeliveryOperationDeploy, d1, "v1"))
		f.succeed(t, env, d1)
		f.ask(t, operationRequest(env, ports.DeliveryOperationDeploy, d2, "v2"))
		f.ask(t, change(env, ports.DeliveryOperationScale, c2, 2))
		if got := f.ask(t, operationRequest(env, ports.DeliveryOperationDeploy, d3, "v3")); got.State != ports.DeliveryOperationPending {
			t.Fatalf("deploy 3 = %+v, want pending", got)
		}
		f.wantState(t, env, d2, "in_flight")
		deleted(t, f, env, d2, d3, c2)
	})

	t.Run("a deploy in flight and a change pending as a set of its own", func(t *testing.T) {
		f := newDeliveryOutboxFixture(t)
		env := f.environment(t, doutTenant, "del-change", "cell-0")
		d1, d2, c2 := uuid.NewString(), uuid.NewString(), uuid.NewString()
		f.ask(t, operationRequest(env, ports.DeliveryOperationDeploy, d1, "v1"))
		f.succeed(t, env, d1)
		f.ask(t, operationRequest(env, ports.DeliveryOperationDeploy, d2, "v2"))
		f.ask(t, change(env, ports.DeliveryOperationScale, c2, 2))
		f.wantState(t, env, c2, "pending")
		deleted(t, f, env, d2, c2)
	})

	// A change folded into the deploy that becomes the one in flight: the deploy starts (to be
	// rendered again with the change) or was rendered. The deletion ends the change as one of
	// the pending ones, before the deploy's terminal transition could hand it on and start it.
	for _, rendered := range []bool{false, true} {
		name := "a change folded into the deploy starting"
		if rendered {
			name = "a change folded into the deploy in flight"
		}
		t.Run(name, func(t *testing.T) {
			f := newDeliveryOutboxFixture(t)
			env := f.environment(t, doutTenant, "del-folded", "cell-0")
			d1, d2, c2, d3 := uuid.NewString(), uuid.NewString(), uuid.NewString(), uuid.NewString()
			f.ask(t, operationRequest(env, ports.DeliveryOperationDeploy, d1, "v1"))
			f.succeed(t, env, d1)
			f.ask(t, operationRequest(env, ports.DeliveryOperationDeploy, d2, "v2"))
			f.ask(t, change(env, ports.DeliveryOperationScale, c2, 2))
			f.ask(t, operationRequest(env, ports.DeliveryOperationDeploy, d3, "v3"))
			f.succeed(t, env, d2)
			f.wantState(t, env, d3, "starting")
			if row := f.wantState(t, env, c2, "pending"); row.FoldedInto == nil || *row.FoldedInto != d3 {
				t.Fatalf("change 2 = %+v, want folded into deploy 3, the operation in flight", row)
			}
			if rendered {
				f.rendered(t, env, "v3")
				f.wantState(t, env, d3, "in_flight")
			}
			deleted(t, f, env, d3, c2)
		})
	}

	t.Run("a change starting, with no revision yet", func(t *testing.T) {
		f := newDeliveryOutboxFixture(t)
		env := f.environment(t, doutTenant, "del-starting", "cell-0")
		d1, c2 := uuid.NewString(), uuid.NewString()
		f.ask(t, operationRequest(env, ports.DeliveryOperationDeploy, d1, "v1"))
		f.succeed(t, env, d1)
		f.ask(t, change(env, ports.DeliveryOperationScale, c2, 2))
		f.wantState(t, env, c2, "starting")
		deleted(t, f, env, c2)
	})
}

// The deletion may end two operations that move releases in one transaction, the pending one
// and the one in flight, and each end locks its release and the ACTIVE one (a deploy or a
// promote through delivery_end_release, a rollback through delivery_end_rollback). It locks
// all of them first, in id order, as the project-delete cascade does
// (LockReleaseStatusesByEnv): a cascade that holds the lowest release and then asks for the
// ACTIVE one waits for the deletion or lets it wait, and neither side ends in a deadlock.
// Release IDs sort by their content: the one in flight first, then the ACTIVE one, then the
// pending one.
func TestDeliveryDeletionLocksTheReleasesInIDOrder(t *testing.T) {
	t.Run("a deploy in flight", func(t *testing.T) {
		f := newDeliveryOutboxFixture(t)
		env := f.environment(t, doutTenant, "del-release-order", "cell-0")
		active, flight, pending := uuid.NewString(), uuid.NewString(), uuid.NewString()
		f.ask(t, operationRequest(env, ports.DeliveryOperationDeploy, active, "m-active"))
		f.succeed(t, env, active)
		f.ask(t, operationRequest(env, ports.DeliveryOperationDeploy, flight, "a-flight"))
		f.ask(t, operationRequest(env, ports.DeliveryOperationDeploy, pending, "z-pending"))
		f.wantState(t, env, pending, "pending")
		f.deleteBehindTheCascade(t, env, releaseOf(env, "a-flight"), releaseOf(env, "m-active"), flight, pending)
	})
	t.Run("a rollback in flight", func(t *testing.T) {
		f := newDecisionFixture(t)
		env := f.environment(t, doutTenant, "del-rollback-order", "cell-0")
		target, current := releaseOf(env, "a-target"), releaseOf(env, "m-active")
		f.seedRelease(t, env, target, "SUPERSEDED")
		f.seedRelease(t, env, current, "ACTIVE")
		rollback, _ := f.begunKind(t, env, ports.DeliveryOperationRollback, "a-target", "")
		f.recordRollback(t, env, rollback, current, target)
		pending := uuid.NewString()
		f.ask(t, operationRequest(env, ports.DeliveryOperationDeploy, pending, "z-pending"))
		f.wantState(t, env, pending, "pending")
		f.deleteBehindTheCascade(t, env, target, current, rollback, pending)
	})
}

// deleteBehindTheCascade holds the release lowest as the cascade does, records the deletion,
// and once it waits asks for the ACTIVE release active and commits. The deletion then ends
// every one of ops as cancelled.
func (f deliveryOutboxFixture) deleteBehindTheCascade(t *testing.T, env ports.DeliveryEnvironment, lowest, active string, ops ...string) {
	t.Helper()
	ctx := context.Background()
	cascade, err := f.admin.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cascade.Rollback(ctx) }()
	var pid int32
	if err := cascade.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&pid); err != nil {
		t.Fatal(err)
	}
	if _, err := cascade.Exec(ctx, `SELECT 1 FROM releases WHERE id = $1 FOR UPDATE`, lowest); err != nil {
		t.Fatal(err)
	}
	var delErr error
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, delErr = f.dispatch.RecordDeletion(context.Background(), deletionRequest(env, uuid.NewString(), "a"))
	}()
	f.waitBlockedCount(t, pid, 1)
	if _, err := cascade.Exec(ctx, `SELECT 1 FROM releases WHERE id = $1 FOR UPDATE`, active); err != nil {
		t.Fatalf("the cascade locks the ACTIVE release behind the deletion: %v", err)
	}
	if err := cascade.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	<-done
	if delErr != nil {
		t.Fatalf("the deletion behind the cascade: %v", delErr)
	}
	for _, op := range ops {
		if state, code := f.operationState(t, env, op); state != "cancelled" || code != string(events.FailureEnvironmentDeleted) {
			t.Fatalf("operation %s ended %s (%q), want cancelled with ENVIRONMENT_DELETED", op, state, code)
		}
	}
}

// unsettledRuns lists the environment's runs that have not settled, on the worker role, as
// the project deletion worker reads them.
func (f workflowRunFixture) unsettledRuns(t *testing.T, env ports.DeliveryEnvironment) map[string]ports.UnsettledRun {
	t.Helper()
	runs, err := f.cell.UnsettledInEnvironment(context.Background(), wfrTenant, env.UID)
	if err != nil {
		t.Fatalf("list the unsettled runs of %s: %v", env.UID, err)
	}
	out := map[string]ports.UnsettledRun{}
	for _, r := range runs {
		out[r.RunID] = r
	}
	return out
}

// The deletion of an environment marks it for its cells only once every run settled. A run
// open at the deletion is cancelled and stays unsettled while it is Cancelling; a run that
// failed is terminal but holds its reservation and is not reported stopped; each settles only
// with its cell's report of the stop, which releases the reservation.
func TestDeliveryDeletionWaitsForEveryRunToSettle(t *testing.T) {
	f := newWorkflowRunFixture(t)
	env, rev := f.environment(t, wfrTenant, "del-settle")
	open := f.start(t, startRequest(wfrTenant, env, rev, "del-settle-open", "agent"))
	f.running(t, open.RunID)
	failed := f.start(t, startRequest(wfrTenant, env, rev, "del-settle-failed", "agent"))
	f.running(t, failed.RunID)
	r := reportOf(failed.RunID, ports.RunCellCreate)
	r.JobCondition, r.ConditionOf = ports.JobConditionFailed, wfrJob
	f.report(t, r)
	f.deleteEnvironment(t, env)

	if _, err := f.cell.Cancel(asTenant(wfrTenant), wfrTenant, open.RunID); err != nil {
		t.Fatalf("cancel the open run on the worker role: %v", err)
	}
	unsettled := f.unsettledRuns(t, env)
	if run, ok := unsettled[open.RunID]; !ok || run.Terminal || run.State != string(ports.WorkflowRunCancelling) {
		t.Fatalf("the cancelled run reads %+v (listed %v), want it unsettled and Cancelling", run, ok)
	}
	if run, ok := unsettled[failed.RunID]; !ok || !run.Terminal {
		t.Fatalf("the failed run reads %+v (listed %v), want it unsettled and terminal", run, ok)
	}

	f.stopped(t, open.RunID)
	if got := f.get(t, open.RunID); got.State != ports.WorkflowRunCancelled || !got.ReservationReleased {
		t.Fatalf("after the stop the cancelled run is %s, released %v", got.State, got.ReservationReleased)
	}
	unsettled = f.unsettledRuns(t, env)
	if _, ok := unsettled[open.RunID]; ok || len(unsettled) != 1 {
		t.Fatalf("unsettled after the first stop: %v, want only the failed run", unsettled)
	}

	f.stopped(t, failed.RunID)
	if unsettled := f.unsettledRuns(t, env); len(unsettled) != 0 {
		t.Fatalf("unsettled after both stops: %v, want none", unsettled)
	}
}
