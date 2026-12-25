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
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/getloopscale/loop-runtime/api/internal/db"
	"github.com/getloopscale/loop-runtime/api/internal/db/store"
	"github.com/getloopscale/loop-runtime/api/internal/ports"
)

// Verified acknowledgements of the delivery outbox (migrations 000093 and 000103, #1094)
// against a real PostgreSQL, on the roles production uses. The guards are the ones
// formal/delivery/AckAttempt.tla (Accept needs the current lease and the expected digest)
// and StatusVersion.tla (Ack) rely on; the statuses' tests are in
// delivery_status_version_test.go. The fixture is the outbox's (delivery_outbox_test.go).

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

func statusOf(env ports.DeliveryEnvironment, uid string, version, revision int64, ready bool) ports.DeliveryStatus {
	return ports.DeliveryStatus{
		CellID: env.CellID, EnvironmentUID: env.UID, Version: version, ResourceUID: uid,
		PlacementEpoch: env.PlacementEpoch, Revision: revision, Generation: revision, ObservedGeneration: revision,
		Ready: ready, SnapshotDigest: store.SnapshotDigest([]byte("status")),
		SessionID: fixtureObservationSession, ReportSeq: 1,
	}
}

// fixtureObservationSession is the session the tests' statuses name when they test the
// statuses alone: no report of it is open, so they count toward no deadline.
const fixtureObservationSession = "7f3c1d2e-0a4b-4c5d-8e6f-7a8b9c0d1e2f"

// status is statusOf with the digest the outbox recorded for the environment's revision,
// the digest the cell reads back when it holds that revision.
func (f deliveryOutboxFixture) status(t *testing.T, env ports.DeliveryEnvironment, uid string, version, revision int64, ready bool) ports.DeliveryStatus {
	t.Helper()
	st := statusOf(env, uid, version, revision, ready)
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

// report sends st and wants it accepted.
func (f deliveryOutboxFixture) report(t *testing.T, st ports.DeliveryStatus) {
	t.Helper()
	if changed, err := f.dispatch.ReportStatus(context.Background(), st); err != nil || !changed {
		t.Fatalf("status at version %d of %s: changed %v, %v, want accepted", st.Version, st.ResourceUID, changed, err)
	}
}

// reportErr sends st and returns the outbox's refusal, if any.
func (f deliveryOutboxFixture) reportErr(st ports.DeliveryStatus) error {
	_, err := f.dispatch.ReportStatus(context.Background(), st)
	return err
}

// version is the status version the outbox holds for the environment in its cell (0 when
// the cell never acknowledged it), as the agent gets it.
func (f deliveryOutboxFixture) version(t *testing.T, env ports.DeliveryEnvironment) int64 {
	t.Helper()
	versions, err := f.dispatch.StatusVersions(context.Background(), env.CellID, []string{env.UID})
	if err != nil || len(versions) != 1 {
		t.Fatalf("status versions of %s = %v, %v", env.UID, versions, err)
	}
	return versions[0]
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

// The first acknowledgement records the UID the agent read back and the key, at status
// version 1, with no status.
func TestDeliveryAcknowledgementRecordsTheResource(t *testing.T) {
	f := newDeliveryOutboxFixture(t)
	env := f.environment(t, doutTenant, "ack-bind", "cell-0")
	held := f.deliver(t, env, uuid.NewString(), "a")
	f.acknowledge(t, ackOf(held, "uid-1", 1))

	if c := f.commandState(t, env, held.ID); c.State != ports.DeliveryCommandAcknowledged {
		t.Fatalf("state = %s, want acknowledged", c.State)
	}
	cs := f.cellState(t, env)
	if cs.AckedResourceUID != "uid-1" || cs.StatusVersion != 1 ||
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
		"another generation": ackOf(held, "uid-1", 2),
		"another claim":      otherClaim,
		"another digest":     anotherDigest,
		"another cell":       anotherCell,
	} {
		if err := f.dispatch.Acknowledge(context.Background(), ack); !errors.Is(err, ports.ErrDeliveryClaimNotCurrent) {
			t.Errorf("%s under the acknowledging claim: err = %v, want ErrDeliveryClaimNotCurrent", name, err)
		}
	}
	if cs := f.cellState(t, env); cs.AckedResourceUID != "uid-1" || cs.StatusVersion != 1 {
		t.Fatalf("cell state = %+v after replies sent again, want uid-1 at version 1", cs)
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
	if _, err := inTx.ReportStatus(context.Background(), f.status(t, env, "uid-1", 1, 1, true)); err == nil || !strings.Contains(err.Error(), "only on the worker pool") {
		t.Errorf("status in a caller's transaction = %v, want a refusal", err)
	}
	if _, err := inTx.StatusVersions(context.Background(), env.CellID, []string{env.UID}); err == nil || !strings.Contains(err.Error(), "only on the worker pool") {
		t.Errorf("status versions in a caller's transaction = %v, want a refusal", err)
	}
	if c := f.commandState(t, env, held.ID); c.State != ports.DeliveryCommandPending {
		t.Fatalf("a refused acknowledgement changed the command: %s", c.State)
	}
}

// A read-back digest other than the command's blocks the command, records nothing, and the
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
		t.Fatalf("a divergent digest recorded a UID: %+v", states)
	}
	if got := f.claim(t, "cell-0"); len(got) != 0 {
		t.Fatalf("a blocked command was claimed: %+v", got)
	}
}

// Every acknowledgement records the UID it read back and moves the status version, and
// the status of the old key goes (StatusVersion Ack). The UID it replaces is retired.
func TestDeliveryAcknowledgementMovesTheVersionAndDropsTheStatus(t *testing.T) {
	f := newDeliveryOutboxFixture(t)
	env := f.environment(t, doutTenant, "ack-uid", "cell-0")
	first := uuid.NewString()
	f.acknowledge(t, ackOf(f.deliver(t, env, first, "a"), "uid-1", 1))
	f.report(t, f.status(t, env, "uid-1", 1, 1, true))
	f.settle(t, doutTenant, env, first)
	second := uuid.NewString()
	f.acknowledge(t, ackOf(f.deliver(t, env, second, "b"), "uid-2", 1))
	cs := f.cellState(t, env)
	if cs.AckedResourceUID != "uid-2" || cs.AckedRevision != 2 || cs.StatusVersion != 3 || cs.Status != nil {
		t.Fatalf("cell state = %+v, want uid-2, revision 2, version 3 and no status", cs)
	}
	if got := f.retiredUIDs(t, env); len(got) != 1 || got[0] != "uid-1" {
		t.Fatalf("retired UIDs = %v, want uid-1", got)
	}
	// The same UID acknowledged again still moves the version and drops the status.
	f.report(t, f.status(t, env, "uid-2", 3, 2, true))
	f.settle(t, doutTenant, env, second)
	f.acknowledge(t, ackOf(f.deliver(t, env, uuid.NewString(), "c"), "uid-2", 2))
	if cs := f.cellState(t, env); cs.StatusVersion != 5 || cs.Status != nil || cs.AckedRevision != 3 {
		t.Fatalf("cell state = %+v, want version 5, revision 3 and no status", cs)
	}
	if got := f.retiredUIDs(t, env); len(got) != 1 {
		t.Fatalf("retired UIDs = %v, want uid-1 only", got)
	}
}

// No acknowledgement names a UID an earlier one replaced; a UID never comes back, so only
// a cell that lies sends one.
func TestDeliveryAcknowledgementOfARetiredUIDIsRefused(t *testing.T) {
	f := newDeliveryOutboxFixture(t)
	env := f.environment(t, doutTenant, "ack-retired", "cell-0")
	op1 := uuid.NewString()
	f.acknowledge(t, ackOf(f.deliver(t, env, op1, "a"), "uid-1", 1))
	f.settle(t, doutTenant, env, op1)
	op2 := uuid.NewString()
	f.acknowledge(t, ackOf(f.deliver(t, env, op2, "b"), "uid-2", 1))
	f.settle(t, doutTenant, env, op2)

	held := f.deliver(t, env, uuid.NewString(), "c")
	if err := f.dispatch.Acknowledge(context.Background(), ackOf(held, "uid-1", 3)); !errors.Is(err, ports.ErrDeliveryUIDRetired) {
		t.Fatalf("acknowledging the replaced UID: err = %v, want ErrDeliveryUIDRetired", err)
	}
	if cs := f.cellState(t, env); cs.AckedResourceUID != "uid-2" || cs.StatusVersion != 2 {
		t.Fatalf("cell state = %+v, want uid-2 at version 2", cs)
	}
	if c := f.commandState(t, env, held.ID); c.State != ports.DeliveryCommandPending {
		t.Fatalf("a refused acknowledgement changed the command: %s", c.State)
	}
}

// inflightOperation reads the environment's operation in flight, empty when there is none.
func (f deliveryOutboxFixture) inflightOperation(t *testing.T, env ports.DeliveryEnvironment) string {
	t.Helper()
	var op string
	if err := f.admin.QueryRow(context.Background(), `SELECT COALESCE(inflight_operation_id::text, '') FROM delivery_environments WHERE environment_uid = $1`, env.UID).Scan(&op); err != nil {
		t.Fatal(err)
	}
	return op
}

// A retirement is confirmed by its cleanup, which the outbox does not carry yet.
func TestDeliveryAcknowledgementOfARetirementIsRefused(t *testing.T) {
	f := newDeliveryOutboxFixture(t)
	env := f.environment(t, doutTenant, "ack-retire", "cell-0")
	rev := f.record(t, doutTenant, deliveryRequest(doutTenant, env, uuid.NewString(), "a"))
	// No function records a retirement yet; the owner stores one, as part (d)'s will.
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
	// Nothing was acknowledged in the retirement's cell, so no status of it is taken.
	st := statusOf(env, "uid-1", 1, 1, true)
	st.CellID, st.SnapshotDigest = "cell-1", rev.SnapshotDigest
	if err := f.reportErr(st); !errors.Is(err, ports.ErrDeliveryStatusStale) {
		t.Fatalf("status of the retirement's key: err = %v, want ErrDeliveryStatusStale", err)
	}
}

// Another tenant sees none of the environment's cell states or retired UIDs.
func TestDeliveryCellStatesAreScopedToTheTenant(t *testing.T) {
	f := newDeliveryOutboxFixture(t)
	env := f.environment(t, doutTenant, "status-tenant", "cell-0")
	op1 := uuid.NewString()
	f.acknowledge(t, ackOf(f.deliver(t, env, op1, "a"), "uid-1", 1))
	f.settle(t, doutTenant, env, op1)
	f.acknowledge(t, ackOf(f.deliver(t, env, uuid.NewString(), "b"), "uid-2", 1))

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
	// Row security binds the tables' owner too.
	owner := poolFor(t, dsnOrSkip(t, "DATABASE_URL"))
	for _, table := range []string{"delivery_cell_states", "delivery_retired_uids"} {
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

// Neither serving role writes an acknowledgement or a status but through the
// migration's functions, and the request role cannot call them.
func TestDeliveryAcknowledgementsAreWrittenOnlyThroughTheFunctions(t *testing.T) {
	f := newDeliveryOutboxFixture(t)
	env := f.environment(t, doutTenant, "ack-immutable", "cell-0")
	op1 := uuid.NewString()
	f.acknowledge(t, ackOf(f.deliver(t, env, op1, "a"), "uid-1", 1))
	f.settle(t, doutTenant, env, op1)
	f.acknowledge(t, ackOf(f.deliver(t, env, uuid.NewString(), "b"), "uid-2", 1))

	statements := []string{
		`INSERT INTO delivery_cell_states (environment_uid, cell_id, tenant_id, acked_resource_uid, acked_epoch, acked_revision) VALUES ($1, 'cell-1', 'tn-dout-a', 'uid-x', 1, 1)`,
		`UPDATE delivery_cell_states SET status_version = 1 WHERE environment_uid = $1`,
		`UPDATE delivery_cell_states SET acked_resource_uid = 'uid-1' WHERE environment_uid = $1`,
		`UPDATE delivery_cell_states SET acked_revision = 99 WHERE environment_uid = $1`,
		`DELETE FROM delivery_cell_states WHERE environment_uid = $1`,
		`INSERT INTO delivery_retired_uids (environment_uid, cell_id, tenant_id, resource_uid) VALUES ($1, 'cell-0', 'tn-dout-a', 'uid-x')`,
		`UPDATE delivery_retired_uids SET resource_uid = 'uid-x' WHERE environment_uid = $1`,
		`DELETE FROM delivery_retired_uids WHERE environment_uid = $1`,
		`UPDATE delivery_commands SET acked_resource_uid = 'uid-x' WHERE environment_uid = $1`,
		`SELECT 1 FROM delivery_cell_states WHERE environment_uid = $1 FOR UPDATE`,
		`UPDATE delivery_cell_states SET progress_consumed = interval '0' WHERE environment_uid = $1`,
		`UPDATE delivery_cell_states SET unobservable_session = NULL, unobservable_seq = NULL, unobservable_reason = NULL WHERE environment_uid = $1`,
		`INSERT INTO delivery_cell_observations (cell_id, session_id, observation_session, report_seq, reported_at) VALUES ('cell-1', $1, 1, 1, now())`,
		`UPDATE delivery_cell_observations SET reported_at = now() WHERE $1::uuid IS NOT NULL`,
		`DELETE FROM delivery_cell_observations WHERE $1::uuid IS NOT NULL`,
		`INSERT INTO delivery_cell_observation_sessions (cell_id, session_id, observation_session) VALUES ('cell-1', $1, 1)`,
		`DELETE FROM delivery_cell_observation_sessions WHERE $1::uuid IS NOT NULL`,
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
		`SELECT delivery_acknowledge_command('cell-0', gen_random_uuid(), gen_random_uuid(), 'uid-x', 1, $1)`,
		`SELECT delivery_report_status('cell-0', gen_random_uuid(), 1, 'uid-x', 1, 1, 1, 1, true, $1, gen_random_uuid(), 1, '[]')`,
		`SELECT delivery_observe_cell('cell-0', gen_random_uuid(), 1, 30) WHERE $1 <> ''`,
		`SELECT delivery_report_unobservable('cell-0', gen_random_uuid(), gen_random_uuid(), 1, 'READ_FAILED') WHERE $1 <> ''`,
		`SELECT delivery_status_versions('cell-0', ARRAY[gen_random_uuid()]) WHERE $1 <> ''`,
	} {
		_, err := f.request.Exec(asTenant(doutTenant), q, strings.Repeat("a", 64))
		if err == nil || !strings.Contains(err.Error(), "permission denied for function") {
			t.Errorf("loop_runtime_api ran %q: %v, want permission denied for the function", q, err)
		}
	}
	if cs := f.cellState(t, env); cs.AckedResourceUID != "uid-2" || cs.AckedRevision != 2 || cs.StatusVersion != 2 {
		t.Fatalf("cell state = %+v after refused writes", cs)
	}
}

// The database holds what the store relies on: a cell state belongs to its environment's
// tenant, the status it holds is whole and of the acknowledged key, and an acknowledged
// command names what was read back under its claim.
func TestDeliveryCellStateConstraints(t *testing.T) {
	f := newDeliveryOutboxFixture(t)
	env := f.environment(t, doutTenant, "ack-constraints", "cell-0")
	held := f.deliver(t, env, uuid.NewString(), "a")
	f.acknowledge(t, ackOf(held, "uid-1", 1))

	status := `status_uid = 'uid-1', status_generation = 1, status_observed_generation = 1,
		status_digest = repeat('a', 64), status_received_at = now(), status_base_version = 1, status_version = 2`
	cases := map[string]struct {
		sql  string
		want string
	}{
		"a cell state of another tenant": {`INSERT INTO delivery_cell_states (environment_uid, cell_id, tenant_id, acked_resource_uid,
			acked_epoch, acked_revision) VALUES ($1, 'cell-1', 'tn-dout-b', 'uid-1', 1, 1)`, "delivery_cell_states_environment"},
		"a retired UID of another tenant": {`INSERT INTO delivery_retired_uids (environment_uid, cell_id, tenant_id, resource_uid)
			VALUES ($1, 'cell-0', 'tn-dout-b', 'uid-0')`, "delivery_retired_uids_environment"},
		"a status of another revision": {`UPDATE delivery_cell_states SET ` + status + `, status_epoch = 1, status_revision = 2
			WHERE environment_uid = $1`, "delivery_cell_states_status_of_acked_key"},
		"a status of another epoch": {`UPDATE delivery_cell_states SET ` + status + `, status_epoch = 2, status_revision = 1
			WHERE environment_uid = $1`, "delivery_cell_states_status_of_acked_key"},
		"half a status": {`UPDATE delivery_cell_states SET status_uid = 'uid-1', status_epoch = 1, status_revision = 1,
			status_received_at = now() WHERE environment_uid = $1`, "delivery_cell_states_status_whole"},
		"a status without its base version": {`UPDATE delivery_cell_states SET ` + strings.Replace(status, "status_base_version = 1", "status_base_version = NULL", 1) + `, status_epoch = 1, status_revision = 1
			WHERE environment_uid = $1`, "delivery_cell_states_status_whole"},
		"a base version at the version": {`UPDATE delivery_cell_states SET ` + strings.Replace(status, "status_base_version = 1", "status_base_version = 2", 1) + `, status_epoch = 1, status_revision = 1
			WHERE environment_uid = $1`, "delivery_cell_states_status_base_version"},
		"a version below 1": {`UPDATE delivery_cell_states SET status_version = 0 WHERE environment_uid = $1`, "delivery_cell_states_status_version_check"},
		"a rebind": {`INSERT INTO delivery_commands (tenant_id, environment_uid, cell_id, placement_epoch, revision,
			revision_cell_id, kind, snapshot_digest)
			SELECT tenant_id, environment_uid, cell_id, placement_epoch, revision, cell_id, 'rebind', snapshot_digest
			FROM delivery_revisions WHERE environment_uid = $1`, "delivery_commands_kind_check"},
		"a second apply of one key": {`INSERT INTO delivery_commands (tenant_id, environment_uid, cell_id, placement_epoch, revision,
			revision_cell_id, kind, snapshot_digest, state, completed_at)
			SELECT tenant_id, environment_uid, cell_id, placement_epoch, revision, cell_id, 'apply', snapshot_digest, 'failed', now()
			FROM delivery_revisions WHERE environment_uid = $1`, "delivery_commands_key"},
		"an acknowledgement without its read-back": {`INSERT INTO delivery_commands (tenant_id, environment_uid, cell_id, placement_epoch, revision,
			revision_cell_id, kind, snapshot_digest, state, completed_at, claim_id, claim_expires_at)
			SELECT tenant_id, environment_uid, 'cell-1', placement_epoch, revision, cell_id, 'retire', snapshot_digest,
			'acknowledged', now(), gen_random_uuid(), now() FROM delivery_revisions WHERE environment_uid = $1`, "delivery_commands_acked"},
		"an acknowledgement without its claim": {`INSERT INTO delivery_commands (tenant_id, environment_uid, cell_id, placement_epoch, revision,
			revision_cell_id, kind, snapshot_digest, state, completed_at, acked_resource_uid, acked_generation,
			acked_snapshot_digest)
			SELECT tenant_id, environment_uid, 'cell-1', placement_epoch, revision, cell_id, 'retire', snapshot_digest,
			'acknowledged', now(), 'uid-9', 1, snapshot_digest FROM delivery_revisions WHERE environment_uid = $1`, "delivery_commands_acked_by_claim"},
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
		"no cell":            func(s *ports.DeliveryStatus) { s.CellID = "" },
		"no UID":             func(s *ports.DeliveryStatus) { s.ResourceUID = "" },
		"a negative version": func(s *ports.DeliveryStatus) { s.Version = -1 },
		"no generation":      func(s *ports.DeliveryStatus) { s.Generation = 0 },
		"observed below 0":   func(s *ports.DeliveryStatus) { s.ObservedGeneration = -1 },
		"no epoch":           func(s *ports.DeliveryStatus) { s.PlacementEpoch = 0 },
		"no revision":        func(s *ports.DeliveryStatus) { s.Revision = 0 },
		"digest not hex":     func(s *ports.DeliveryStatus) { s.SnapshotDigest = "x" },
		"environment UUID":   func(s *ports.DeliveryStatus) { s.EnvironmentUID = "e" },
		"cell with a NUL":    func(s *ports.DeliveryStatus) { s.CellID = "cell-0\x00" },
		"UID not UTF-8":      func(s *ports.DeliveryStatus) { s.ResourceUID = "uid-\xff" },
	}
	for name, mutate := range statuses {
		st := f.status(t, env, "uid-1", 1, 1, true)
		mutate(&st)
		err := f.reportErr(st)
		var pgErr *pgconn.PgError
		if !errors.Is(err, ports.ErrDeliveryInvalidRequest) || errors.As(err, &pgErr) || errors.Is(err, ports.ErrDeliveryStatusStale) {
			t.Errorf("status with %s: err = %v, want a refusal before the cell state is read", name, err)
		}
	}
	for name, call := range map[string]func() error{
		"no cell": func() error {
			_, err := f.dispatch.StatusVersions(context.Background(), "", []string{env.UID})
			return err
		},
		"an environment that is not a UUID": func() error {
			_, err := f.dispatch.StatusVersions(context.Background(), env.CellID, []string{"e"})
			return err
		},
		"too many environments": func() error {
			_, err := f.dispatch.StatusVersions(context.Background(), env.CellID, make([]string, store.MaxStatusVersionsBatch+1))
			return err
		},
	} {
		var pgErr *pgconn.PgError
		if err := call(); !errors.Is(err, ports.ErrDeliveryInvalidRequest) || errors.As(err, &pgErr) {
			t.Errorf("status versions with %s: err = %v, want a refusal before any statement", name, err)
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
			{lit("uid-1"), "text"}, {"1", "bigint"}, {lit(digest), "text"}}},
		{"delivery_report_status", []arg{{lit("cell-0"), "text"}, {lit(env.UID), "uuid"}, {"1", "bigint"}, {lit("uid-1"), "text"},
			{"1", "bigint"}, {"1", "bigint"}, {"1", "bigint"}, {"1", "bigint"}, {"true", "boolean"}, {lit(digest), "text"},
			{lit(fixtureObservationSession), "uuid"}, {"1", "bigint"}, {lit("[]"), "jsonb"}}},
		{"delivery_observe_cell", []arg{{lit("cell-0"), "text"}, {lit(fixtureObservationSession), "uuid"}, {"1", "bigint"}, {"30", "float8"}}},
		{"delivery_report_unobservable", []arg{{lit("cell-0"), "text"}, {lit(env.UID), "uuid"}, {lit(fixtureObservationSession), "uuid"},
			{"1", "bigint"}, {lit("READ_FAILED"), "text"}}},
		{"delivery_status_versions", []arg{{lit("cell-0"), "text"}, {"ARRAY[" + lit(env.UID) + "::uuid]", "uuid[]"}}},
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

// Called directly, the functions refuse what the store refuses before any statement: an
// empty UID, one above 128 bytes, a version, generation, epoch or revision below 1, an
// observed generation below 0, a digest that is not a hex SHA-256, a NULL environment and
// more than 1000 environments. Nothing changes, and a malformed digest does not block the
// command.
func TestDeliveryAcknowledgementFunctionsRefuseInvalidArguments(t *testing.T) {
	f := newDeliveryOutboxFixture(t)
	env := f.environment(t, doutTenant, "ack-invalid", "cell-0")
	held := f.deliver(t, env, uuid.NewString(), "a")
	d := held.SnapshotDigest
	ack := `SELECT delivery_acknowledge_command('cell-0', $1::uuid, $2::uuid, $3, $4, $5)`
	long := strings.Repeat("u", 129)
	acks := []struct {
		name   string
		uid    string
		gen    int64
		digest string
	}{
		{"empty UID", "", 1, d},
		{"UID above 128 bytes", long, 1, d},
		{"generation 0", "uid-1", 0, d},
		{"malformed digest", "uid-1", 1, "x"},
		{"upper-case digest", "uid-1", 1, strings.ToUpper(d)},
	}
	status := `SELECT delivery_report_status('cell-0', $1::uuid, $2, $3, $4, $5, $6, $7, true, $8, $9::uuid, $10, $11::jsonb)`
	statuses := []struct {
		name                      string
		version                   int64
		uid                       string
		epoch, rev, gen, observed int64
		digest                    string
		seq                       int64
		components                string
	}{
		{"empty UID", 1, "", 1, 1, 1, 1, d, 1, "[]"},
		{"UID above 128 bytes", 1, long, 1, 1, 1, 1, d, 1, "[]"},
		{"version -1", -1, "uid-1", 1, 1, 1, 1, d, 1, "[]"},
		{"epoch 0", 1, "uid-1", 0, 1, 1, 1, d, 1, "[]"},
		{"revision 0", 1, "uid-1", 1, 0, 1, 1, d, 1, "[]"},
		{"generation 0", 1, "uid-1", 1, 1, 0, 0, d, 1, "[]"},
		{"observed generation -1", 1, "uid-1", 1, 1, 1, -1, d, 1, "[]"},
		{"malformed digest", 1, "uid-1", 1, 1, 1, 1, "x", 1, "[]"},
		{"report 0", 1, "uid-1", 1, 1, 1, 1, d, 0, "[]"},
		{"components not an array", 1, "uid-1", 1, 1, 1, 1, d, 1, "{}"},
		{"65 empty components", 1, "uid-1", 1, 1, 1, 1, d, 1, "[" + strings.TrimSuffix(strings.Repeat("{},", 65), ",") + "]"},
		{"65 whole components", 1, "uid-1", 1, 1, 1, 1, d, 1, wholeComponents(65)},
		{"a component name that is a number", 1, "uid-1", 1, 1, 1, 1, d, 1, componentJSON(`"name":1`)},
		{"a component role that is a number", 1, "uid-1", 1, 1, 1, 1, d, 1, componentJSON(`"role":1`)},
		{"seven component fields without the epoch", 1, "uid-1", 1, 1, 1, 1, d, 1,
			`[{"name":"web","role":"server-direct","era":1,"revision":1,"generation":1,"state":"Ready","reason":"Available"}]`},
		{"a component that is a string", 1, "uid-1", 1, 1, 1, 1, d, 1, `["web"]`},
		{"an empty component", 1, "uid-1", 1, 1, 1, 1, d, 1, `[{}]`},
		{"a component with a field more", 1, "uid-1", 1, 1, 1, 1, d, 1, componentJSON(`"extra":1`)},
		{"a component name the CRD refuses", 1, "uid-1", 1, 1, 1, 1, d, 1, componentJSON(`"name":"Web"`)},
		{"a component role the CRD refuses", 1, "uid-1", 1, 1, 1, 1, d, 1, componentJSON(`"role":""`)},
		{"a component state the CRD refuses", 1, "uid-1", 1, 1, 1, 1, d, 1, componentJSON(`"state":"Done"`)},
		{"a component reason the CRD refuses", 1, "uid-1", 1, 1, 1, 1, d, 1, componentJSON(`"reason":"not ready"`)},
		{"a component epoch 0", 1, "uid-1", 1, 1, 1, 1, d, 1, componentJSON(`"epoch":0`)},
		{"a component revision as text", 1, "uid-1", 1, 1, 1, 1, d, 1, componentJSON(`"revision":"1"`)},
		{"a component generation above a BIGINT", 1, "uid-1", 1, 1, 1, 1, d, 1, componentJSON(`"generation":9223372036854775808`)},
		{"a component generation that is not whole", 1, "uid-1", 1, 1, 1, 1, d, 1, componentJSON(`"generation":1.5`)},
		{"a repeated component name", 1, "uid-1", 1, 1, 1, 1, d, 1, "[" + componentJSON("")[1:len(componentJSON(""))-1] + "," + componentJSON("")[1:len(componentJSON(""))-1] + "]"},
	}
	before := f.deliveryTenantRows(t, doutTenant)
	for _, c := range acks {
		if _, err := f.worker.Exec(context.Background(), ack, held.ID, held.ClaimID, c.uid, c.gen, c.digest); !isDeliverySQLState(err, "LD006") {
			t.Errorf("acknowledgement with %s: %v, want LD006", c.name, err)
		}
	}
	for _, c := range statuses {
		if _, err := f.worker.Exec(context.Background(), status, env.UID, c.version, c.uid, c.epoch, c.rev, c.gen, c.observed, c.digest,
			fixtureObservationSession, c.seq, c.components); !isDeliverySQLState(err, "LD006") {
			t.Errorf("status with %s: %v, want LD006", c.name, err)
		}
	}
	for name, q := range map[string]string{
		"a NULL environment": `SELECT delivery_status_versions('cell-0', ARRAY[NULL::uuid])`,
		"1001 environments":  `SELECT delivery_status_versions('cell-0', array_fill(gen_random_uuid(), ARRAY[1001]))`,
	} {
		if _, err := f.worker.Exec(context.Background(), q); !isDeliverySQLState(err, "LD006") {
			t.Errorf("status versions with %s: %v, want LD006", name, err)
		}
	}
	sess := "'" + fixtureObservationSession + "'"
	for name, q := range map[string]string{
		"observation report 0":     `SELECT delivery_observe_cell('cell-0', ` + sess + `, 0, 30)`,
		"observation timeout 0":    `SELECT delivery_observe_cell('cell-0', ` + sess + `, 1, 0)`,
		"unobservable report 0":    `SELECT delivery_report_unobservable('cell-0', '` + env.UID + `', ` + sess + `, 0, 'READ_FAILED')`,
		"unobservable reason none": `SELECT delivery_report_unobservable('cell-0', '` + env.UID + `', ` + sess + `, 1, 'GONE')`,
	} {
		if _, err := f.worker.Exec(context.Background(), q); !isDeliverySQLState(err, "LD006") {
			t.Errorf("%s: %v, want LD006", name, err)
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

// componentJSON is one release component as JSON, with override replacing or adding one
// field.
func componentJSON(override string) string {
	fields := map[string]string{"name": `"web"`, "role": `"server-direct"`, "epoch": "1", "revision": "1",
		"generation": "1", "state": `"Ready"`, "reason": `"Available"`}
	extra := ""
	if override != "" {
		key, value, _ := strings.Cut(override, ":")
		key = strings.Trim(key, `"`)
		if _, ok := fields[key]; ok {
			fields[key] = value
		} else {
			extra = "," + override
		}
	}
	return `[{"name":` + fields["name"] + `,"role":` + fields["role"] + `,"epoch":` + fields["epoch"] + `,"revision":` + fields["revision"] +
		`,"generation":` + fields["generation"] + `,"state":` + fields["state"] + `,"reason":` + fields["reason"] + extra + `}]`
}

// wholeComponents is n release components, each whole and of its own name.
func wholeComponents(n int) string {
	var each []string
	for i := range n {
		each = append(each, fmt.Sprintf(`{"name":"c%d","role":"r","epoch":1,"revision":1,"generation":1,"state":"Ready","reason":"A"}`, i))
	}
	return "[" + strings.Join(each, ",") + "]"
}
