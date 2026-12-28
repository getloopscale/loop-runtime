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

	"github.com/getloopscale/loop-runtime/api/internal/db"
	"github.com/getloopscale/loop-runtime/api/internal/db/store"
	"github.com/getloopscale/loop-runtime/api/internal/events"
	"github.com/getloopscale/loop-runtime/api/internal/ports"
)

// The delivery repair sweep (migration 000135, formal/delivery/RepairSweep.tla): the
// environment's current key goes to its cell again when the cell lost the release or
// holds it under another UID, and only then; what it cannot repair it names.

func (f decisionFixture) repairer() *store.PostgresDeliveryRepair {
	return &store.PostgresDeliveryRepair{DB: &db.PgxAdapter{Pool: f.worker}}
}

func (f decisionFixture) repair(t *testing.T, env ports.DeliveryEnvironment) ports.DeliveryRepair {
	t.Helper()
	r, err := f.repairer().Repair(context.Background(), env.UID)
	if err != nil {
		t.Fatalf("repair of %s: %v", env.UID, err)
	}
	return r
}

func (f decisionFixture) wantRepair(t *testing.T, env ports.DeliveryEnvironment, outcome ports.DeliveryRepairOutcome, reason string) ports.DeliveryRepair {
	t.Helper()
	r := f.repair(t, env)
	if r.Outcome != outcome || r.Reason != reason {
		t.Fatalf("repair of %s = %+v, want %s %q", env.UID, r, outcome, reason)
	}
	return r
}

// missing has the cell report, in report seq of session, that the environment's release
// is gone.
func (f decisionFixture) missing(t *testing.T, env ports.DeliveryEnvironment, session string, seq int64) {
	t.Helper()
	f.observe(t, env.CellID, session, seq)
	if err := f.unavailableFor(env, session, seq, ports.DeliveryObservationReleaseMissing); err != nil {
		t.Fatalf("report the release of %s missing in report %d: %v", env.UID, seq, err)
	}
}

// pendingOf returns the environment's pending commands.
func (f decisionFixture) pendingOf(t *testing.T, env ports.DeliveryEnvironment) []ports.DeliveryCommand {
	t.Helper()
	var out []ports.DeliveryCommand
	for _, c := range f.commands(t, doutTenant, env) {
		if c.State == ports.DeliveryCommandPending {
			out = append(out, c)
		}
	}
	return out
}

func (f decisionFixture) candidate(t *testing.T, env ports.DeliveryEnvironment) bool {
	t.Helper()
	after := ""
	for {
		got, err := f.repairer().RepairCandidates(context.Background(), after, 1000)
		if err != nil {
			t.Fatalf("repair candidates: %v", err)
		}
		for _, uid := range got {
			if uid == env.UID {
				return true
			}
		}
		if len(got) < 1000 {
			return false
		}
		after = got[len(got)-1]
	}
}

// settledEnv registers an environment in cell-0, records a revision with no operation,
// has the cell acknowledge it as uid-1 and settles it: nothing is in flight.
func (f decisionFixture) settledEnv(t *testing.T, name string) ports.DeliveryEnvironment {
	t.Helper()
	env := f.environment(t, doutTenant, name, "cell-0")
	op := uuid.NewString()
	f.record(t, doutTenant, deliveryRequest(doutTenant, env, op, name))
	f.acknowledged(t, env, "uid-1")
	f.settle(t, doutTenant, env, op)
	return env
}

func TestRepairSweepRedeliversAForgottenCommandAndResendsADivergentStatus(t *testing.T) {
	// Every case has a fixture of its own: a claim takes every pending command of the cell.
	ctx := context.Background()

	t.Run("a release the cell lost", func(t *testing.T) {
		f := newDecisionFixture(t)
		env := f.settledEnv(t, "repair-lost")
		s := uuid.NewString()
		f.missing(t, env, s, 1)
		if !f.candidate(t, env) {
			t.Fatal("an environment whose cell lost the release is no candidate")
		}
		r := f.wantRepair(t, env, ports.DeliveryRepairRedelivered, "RELEASE_MISSING")
		if r.PlacementEpoch != env.PlacementEpoch || r.Revision != 1 {
			t.Fatalf("redelivered key %d/%d, want the current %d/1", r.PlacementEpoch, r.Revision, env.PlacementEpoch)
		}
		// While the command waits, the environment is no candidate and a call issues nothing.
		if f.candidate(t, env) {
			t.Fatal("an environment with a pending redelivery is still a candidate")
		}
		f.wantRepair(t, env, ports.DeliveryRepairNothing, "")
		got := f.claim(t, env.CellID)
		if len(got) != 1 || got[0].Revision != 1 || got[0].PlacementEpoch != env.PlacementEpoch {
			t.Fatalf("claim after the repair = %+v, want the current revision", got)
		}
		f.acknowledge(t, ackOf(got[0], "uid-2", 1))
		if st := f.cellState(t, env); st.AckedResourceUID != "uid-2" || st.AckedRevision != 1 {
			t.Fatalf("cell state after the redelivery = %+v, want uid-2 at revision 1", st)
		}
		// The report the repair answered triggers nothing more.
		f.wantRepair(t, env, ports.DeliveryRepairNothing, "")
		if f.candidate(t, env) {
			t.Fatal("an environment repaired for its last report is still a candidate")
		}
		// A later report that the release is gone again does.
		f.missing(t, env, s, 2)
		f.wantRepair(t, env, ports.DeliveryRepairRedelivered, "RELEASE_MISSING")
		if p := f.pendingOf(t, env); len(p) != 1 || p[0].Revision != 1 {
			t.Fatalf("pending after the second repair = %+v, want one command of revision 1", p)
		}
	})

	t.Run("a release created again under another UID", func(t *testing.T) {
		f := newDecisionFixture(t)
		env := f.settledEnv(t, "repair-uid")
		s := uuid.NewString()
		f.observe(t, env.CellID, s, 1)
		f.statusIn(t, env, "uid-other", s, 1, false)
		if !f.candidate(t, env) {
			t.Fatal("an environment whose cell holds another UID is no candidate")
		}
		f.wantRepair(t, env, ports.DeliveryRepairRedelivered, "UID_DIVERGED")
		got := f.claim(t, env.CellID)
		if len(got) != 1 || got[0].Revision != 1 {
			t.Fatalf("claim after the repair = %+v, want revision 1", got)
		}
		f.acknowledge(t, ackOf(got[0], "uid-other", 1))
		if st := f.cellState(t, env); st.AckedResourceUID != "uid-other" {
			t.Fatalf("cell state after the redelivery = %+v, want the UID the cell holds", st)
		}
		// The acknowledgement cleared the old status: nothing diverges any more.
		f.wantRepair(t, env, ports.DeliveryRepairNothing, "")
	})

	t.Run("a retired UID that comes back", func(t *testing.T) {
		f := newDecisionFixture(t)
		env := f.settledEnv(t, "repair-retired")
		s := uuid.NewString()
		f.observe(t, env.CellID, s, 1)
		f.statusIn(t, env, "uid-2", s, 1, false)
		f.wantRepair(t, env, ports.DeliveryRepairRedelivered, "UID_DIVERGED")
		got := f.claim(t, env.CellID)
		f.acknowledge(t, ackOf(got[0], "uid-2", 1))
		// A restore of the cell brings back the release the acknowledgement of uid-2
		// retired, under its old UID and at the same key.
		if !f.statusIn(t, env, "uid-1", s, 2, false) {
			t.Fatal("the outbox refused a status of the retired UID, so the case cannot happen")
		}
		f.wantRepair(t, env, ports.DeliveryRepairNeedsCompensation, "UID_RETIRED")
		if n := len(f.pendingOf(t, env)); n != 0 {
			t.Fatalf("%d commands pending for a retired UID, want none: its acknowledgement would be refused", n)
		}
		if !f.candidate(t, env) {
			t.Fatal("an environment whose cell holds a retired UID is no candidate, so no round counts it")
		}
	})

	t.Run("a release lost after its deploy succeeded", func(t *testing.T) {
		f := newDecisionFixture(t)
		env, op, rev := f.newDeployed(t, "repair-succeeded", "web")
		s := uuid.NewString()
		f.observe(t, "cell-0", s, 1)
		r := f.request(t, env)
		f.ready(t, env, rev, s, 1, "web")
		f.wantDecision(t, env, r, ports.DeliveryDecisionActivated)
		f.ended(t, env, op, "succeeded", 1)
		f.missing(t, env, s, 2)
		got := f.wantRepair(t, env, ports.DeliveryRepairRedelivered, "RELEASE_MISSING")
		if got.Revision != rev {
			t.Fatalf("redelivered revision %d, want the deploy's %d", got.Revision, rev)
		}
	})

	t.Run("a redelivery the agent failed", func(t *testing.T) {
		f := newDecisionFixture(t)
		env := f.settledEnv(t, "repair-redelivery-failed")
		s := uuid.NewString()
		f.missing(t, env, s, 1)
		f.wantRepair(t, env, ports.DeliveryRepairRedelivered, "RELEASE_MISSING")
		got := f.claim(t, env.CellID)
		if len(got) != 1 {
			t.Fatalf("claim = %+v, want the redelivery", got)
		}
		if err := f.agent.Fail(ctx, claimOf(got[0]), "the cell holds a newer key"); err != nil {
			t.Fatal(err)
		}
		// The report the redelivery answered is spent: only the failure makes it a candidate.
		if !f.candidate(t, env) {
			t.Fatal("an environment whose redelivery was given up is no candidate")
		}
		f.missing(t, env, s, 2)
		f.wantRepair(t, env, ports.DeliveryRepairNeedsNewRevision, "COMMAND_FAILED")
	})

	t.Run("a redelivery a restore superseded", func(t *testing.T) {
		f := newDecisionFixture(t)
		env := f.settledEnv(t, "repair-restored")
		s := uuid.NewString()
		f.missing(t, env, s, 1)
		f.wantRepair(t, env, ports.DeliveryRepairRedelivered, "RELEASE_MISSING")
		// What delivery_begin_restore does to a pending command (000104), without the rest
		// of the restore.
		if _, err := f.admin.Exec(ctx, `UPDATE delivery_commands SET state = 'superseded',
			completed_at = clock_timestamp(), updated_at = clock_timestamp()
			WHERE environment_uid = $1 AND state = 'pending'`, env.UID); err != nil {
			t.Fatal(err)
		}
		f.missing(t, env, s, 2)
		f.wantRepair(t, env, ports.DeliveryRepairNeedsNewRevision, "COMMAND_SUPERSEDED")
		if n := len(f.pendingOf(t, env)); n != 0 {
			t.Fatalf("%d commands pending after a superseded redelivery, want none", n)
		}
	})

	t.Run("a transaction that already wrote", func(t *testing.T) {
		f := newDecisionFixture(t)
		env := f.settledEnv(t, "repair-alone")
		f.missing(t, env, uuid.NewString(), 1)
		tx, err := f.worker.BeginTx(ctx, pgx.TxOptions{})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = tx.Rollback(context.Background()) })
		// txid_current gives the transaction an ID, as a write would.
		if _, err := tx.Exec(ctx, `SELECT txid_current()`); err != nil {
			t.Fatal(err)
		}
		_, err = tx.Exec(ctx, `SELECT * FROM delivery_repair_environment($1)`, env.UID)
		var pgErr *pgconn.PgError
		if !errors.As(err, &pgErr) || pgErr.Code != "LD007" {
			t.Fatalf("repair after a write: %v, want LD007", err)
		}
	})

	t.Run("a NULL environment", func(t *testing.T) {
		f := newDecisionFixture(t)
		tx, err := f.worker.BeginTx(ctx, pgx.TxOptions{})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = tx.Rollback(context.Background()) })
		_, err = tx.Exec(ctx, `SELECT * FROM delivery_repair_environment(NULL)`)
		var pgErr *pgconn.PgError
		if !errors.As(err, &pgErr) || pgErr.Code != "LD006" {
			t.Fatalf("repair of NULL: %v, want LD006", err)
		}
	})

	t.Run("a report of an earlier observation session", func(t *testing.T) {
		f := newDecisionFixture(t)
		env := f.settledEnv(t, "repair-session")
		f.missing(t, env, uuid.NewString(), 1)
		f.elapse(t, env.CellID, observationTimeout+time.Second)
		f.observe(t, env.CellID, uuid.NewString(), 1)
		f.wantRepair(t, env, ports.DeliveryRepairNothing, "")
		if n := len(f.pendingOf(t, env)); n != 0 {
			t.Fatalf("%d commands pending after a report of an ended session, want none", n)
		}
	})

	t.Run("an operation in flight", func(t *testing.T) {
		f := newDecisionFixture(t)
		env, _, _ := f.newDeployed(t, "repair-inflight", "web")
		f.missing(t, env, uuid.NewString(), 1)
		f.wantRepair(t, env, ports.DeliveryRepairNothing, "")
		if n := len(f.pendingOf(t, env)); n != 0 {
			t.Fatalf("%d commands pending for an operation in flight, want none", n)
		}
	})

	t.Run("a newer revision still pending", func(t *testing.T) {
		f := newDecisionFixture(t)
		env := f.settledEnv(t, "repair-pending")
		f.missing(t, env, uuid.NewString(), 1)
		f.record(t, doutTenant, deliveryRequest(doutTenant, env, uuid.NewString(), "two"))
		if f.candidate(t, env) {
			t.Fatal("an environment with a pending command is a candidate")
		}
		f.wantRepair(t, env, ports.DeliveryRepairNothing, "")
		if p := f.pendingOf(t, env); len(p) != 1 || p[0].Revision != 2 {
			t.Fatalf("pending after the repair = %+v, want only revision 2", p)
		}
	})

	t.Run("a command the agent failed", func(t *testing.T) {
		f := newDecisionFixture(t)
		env := f.settledEnv(t, "repair-failed")
		f.record(t, doutTenant, deliveryRequest(doutTenant, env, uuid.NewString(), "two"))
		got := f.claim(t, env.CellID)
		if err := f.agent.Fail(ctx, claimOf(got[0]), "the cell holds a newer key"); err != nil {
			t.Fatal(err)
		}
		f.missing(t, env, uuid.NewString(), 1)
		r := f.wantRepair(t, env, ports.DeliveryRepairNeedsNewRevision, "COMMAND_FAILED")
		if r.Revision != 2 {
			t.Fatalf("repair named revision %d, want 2", r.Revision)
		}
		if !f.candidate(t, env) {
			t.Fatal("an environment whose command was given up is no candidate, so no round counts it")
		}
		if n := len(f.pendingOf(t, env)); n != 0 {
			t.Fatalf("%d commands pending for a failed command, want none", n)
		}
	})

	t.Run("a first command the agent blocked", func(t *testing.T) {
		f := newDecisionFixture(t)
		env := f.environment(t, doutTenant, "repair-blocked", "cell-0")
		f.record(t, doutTenant, deliveryRequest(doutTenant, env, uuid.NewString(), "one"))
		got := f.claim(t, env.CellID)
		ack := ackOf(got[0], "uid-1", 1)
		ack.SnapshotDigest = store.SnapshotDigest([]byte("another content"))
		if err := f.agent.Acknowledge(ctx, ack); !errors.Is(err, ports.ErrDeliveryDigestDiverged) {
			t.Fatalf("acknowledge another digest: %v, want the divergence", err)
		}
		// The cell never acknowledged anything, so it has no state yet: still a candidate.
		if !f.candidate(t, env) {
			t.Fatal("an environment whose first command was blocked is no candidate")
		}
		f.wantRepair(t, env, ports.DeliveryRepairNeedsNewRevision, "COMMAND_BLOCKED")
	})

	t.Run("an operation that failed", func(t *testing.T) {
		f := newDecisionFixture(t)
		env, op, rev := f.newDeployed(t, "repair-op-failed", "web")
		f.finish(t, env, op, rev, string(ports.DeliveryTransitionFailed), string(events.FailureDelivery))
		f.missing(t, env, uuid.NewString(), 1)
		r := f.wantRepair(t, env, ports.DeliveryRepairNeedsCompensation, "OPERATION_FAILED")
		if r.Revision != rev {
			t.Fatalf("repair named revision %d, want %d", r.Revision, rev)
		}
		if n := len(f.pendingOf(t, env)); n != 0 {
			t.Fatalf("%d commands pending for a failed operation's revision, want none", n)
		}
	})

	t.Run("an operation cancelled before its acknowledgement", func(t *testing.T) {
		f := newDecisionFixture(t)
		env := f.settledEnv(t, "repair-cancelled")
		op := uuid.NewString()
		f.beginOp(t, operationRequest(env, ports.DeliveryOperationDeploy, op, "two"))
		if _, err := f.reader.Cancel(asTenant(doutTenant), env.UID, op); err != nil {
			t.Fatalf("cancel: %v", err)
		}
		f.missing(t, env, uuid.NewString(), 1)
		f.wantRepair(t, env, ports.DeliveryRepairNeedsCompensation, "OPERATION_CANCELLED")
		if n := len(f.pendingOf(t, env)); n != 0 {
			t.Fatalf("%d commands pending for a cancelled operation's revision, want none", n)
		}
	})

	for _, c := range []struct{ name, sql string }{
		{"an environment recovering from a restore", `UPDATE delivery_environments SET recovery_mode = 'recovering' WHERE environment_uid = $1`},
		{"a deleted environment", `UPDATE delivery_environments SET deleted_at = now() WHERE environment_uid = $1`},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newDecisionFixture(t)
			env := f.settledEnv(t, "repair-"+strings.ReplaceAll(c.name, " ", "-")[:20])
			f.missing(t, env, uuid.NewString(), 1)
			if _, err := f.admin.Exec(ctx, c.sql, env.UID); err != nil {
				t.Fatal(err)
			}
			if f.candidate(t, env) {
				t.Fatalf("%s is a candidate", c.name)
			}
			f.wantRepair(t, env, ports.DeliveryRepairNothing, "")
		})
	}

	t.Run("a deploy that commits while the repair waits", func(t *testing.T) {
		f := newDecisionFixture(t)
		env := f.settledEnv(t, "repair-race")
		f.missing(t, env, uuid.NewString(), 1)
		// The deploy holds the environment's row until it commits.
		tx, pid := f.begin(t, doutTenant)
		if _, err := f.outbox.RecordRevision(asTenant(doutTenant), tx, deliveryRequest(doutTenant, env, uuid.NewString(), "two")); err != nil {
			t.Fatal(err)
		}
		type result struct {
			r   ports.DeliveryRepair
			err error
		}
		done := make(chan result, 1)
		go func() {
			r, err := f.repairer().Repair(context.Background(), env.UID)
			done <- result{r, err}
		}()
		f.waitBlockedCount(t, pid, 1)
		if err := tx.Tx.Commit(asTenant(doutTenant)); err != nil {
			t.Fatal(err)
		}
		got := <-done
		if got.err != nil || got.r.Outcome != ports.DeliveryRepairNothing {
			t.Fatalf("repair beside a deploy = %+v, %v; want nothing", got.r, got.err)
		}
		if p := f.pendingOf(t, env); len(p) != 1 || p[0].Revision != 2 {
			t.Fatalf("pending after the race = %+v, want only the deploy's revision 2", p)
		}
	})

	t.Run("a transaction under repeatable read", func(t *testing.T) {
		f := newDecisionFixture(t)
		env := f.settledEnv(t, "repair-isolation")
		f.missing(t, env, uuid.NewString(), 1)
		tx, err := f.worker.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = tx.Rollback(context.Background()) })
		_, err = tx.Exec(ctx, `SELECT * FROM delivery_repair_environment($1)`, env.UID)
		var pgErr *pgconn.PgError
		if !errors.As(err, &pgErr) || pgErr.Code != "LD035" {
			t.Fatalf("repair under repeatable read: %v, want LD035", err)
		}
	})
}
