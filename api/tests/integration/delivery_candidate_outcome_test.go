// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package integration

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/google/uuid"

	"github.com/getloopscale/loop-runtime/api/internal/events"
	"github.com/getloopscale/loop-runtime/api/internal/ports"
)

// The outcome of a cell's candidate (delivery_candidate_outcomes; ApplyDesign.tla Requery):
// how the operation of the revision the cell holds stands, which the cell confirms or gives
// up its candidate on. Only a terminal answers; the ACTIVE pointer is beside it and decides
// nothing.

// activate certifies and activates the revision of the environment's operation in flight,
// in report seq of session: the decision that ends the operation succeeded.
func (f decisionFixture) activate(t *testing.T, env ports.DeliveryEnvironment, revision int64, session string, seq int64, components ...string) {
	t.Helper()
	f.observe(t, env.CellID, session, seq)
	r := f.request(t, env)
	f.ready(t, env, revision, session, seq, components...)
	f.wantDecision(t, env, r, ports.DeliveryDecisionActivated)
}

// outcomes asks, as cell, for the outcome of each candidate, and wants them.
func (f decisionFixture) wantOutcomes(t *testing.T, cell string, candidates []ports.DeliveryCandidate, want []ports.DeliveryCandidateOutcome) {
	t.Helper()
	got, err := f.agent.CandidateOutcomes(context.Background(), cell, candidates)
	if err != nil {
		t.Fatalf("candidate outcomes of %+v in %s: %v", candidates, cell, err)
	}
	if !slices.Equal(got, want) {
		t.Fatalf("candidate outcomes of %+v in %s = %+v, want %+v", candidates, cell, got, want)
	}
}

func candidateOf(env ports.DeliveryEnvironment, revision int64) ports.DeliveryCandidate {
	return ports.DeliveryCandidate{EnvironmentUID: env.UID, PlacementEpoch: env.PlacementEpoch, Revision: revision}
}

// A candidate whose operation is in flight is in flight, whatever revision is ACTIVE; once
// the decision activates it, it succeeded with itself ACTIVE, and it stays succeeded after
// the next operation starts and while that one is in flight.
func TestACandidateSucceedsOnlyByTheDecisionThatActivatesIt(t *testing.T) {
	f := newDecisionFixture(t)
	env, _, first := f.newDeployed(t, "outcome-activated", "web")
	f.wantOutcomes(t, "cell-0", []ports.DeliveryCandidate{candidateOf(env, first)},
		[]ports.DeliveryCandidateOutcome{{Outcome: ports.DeliveryCandidateInFlight}})
	s := uuid.NewString()
	f.activate(t, env, first, s, 1, "web")
	f.wantOutcomes(t, "cell-0", []ports.DeliveryCandidate{candidateOf(env, first)},
		[]ports.DeliveryCandidateOutcome{{Outcome: ports.DeliveryCandidateSucceeded, ActiveRevision: first}})

	_, second := f.deployed(t, env, "outcome-activated-2", "web")
	// The second revision is not ACTIVE and is not rejected: its operation is in flight.
	f.wantOutcomes(t, "cell-0", []ports.DeliveryCandidate{candidateOf(env, second), candidateOf(env, first)},
		[]ports.DeliveryCandidateOutcome{
			{Outcome: ports.DeliveryCandidateInFlight, ActiveRevision: first},
			{Outcome: ports.DeliveryCandidateSucceeded, ActiveRevision: first},
		})
	f.activate(t, env, second, s, 2, "web")
	f.wantOutcomes(t, "cell-0", []ports.DeliveryCandidate{candidateOf(env, second), candidateOf(env, first)},
		[]ports.DeliveryCandidateOutcome{
			{Outcome: ports.DeliveryCandidateSucceeded, ActiveRevision: second},
			{Outcome: ports.DeliveryCandidateSucceeded, ActiveRevision: second},
		})
}

// A cancelled operation and a failed one end their candidates as cancelled and failed, and
// the ACTIVE revision beside them stays the one that succeeded before.
func TestACandidateEndsAsItsOperationEnded(t *testing.T) {
	f := newDecisionFixture(t)
	env, _, first := f.newDeployed(t, "outcome-ended", "web")
	f.activate(t, env, first, uuid.NewString(), 1, "web")

	cancelled, second := f.deployed(t, env, "outcome-ended-2", "web")
	if d, err := f.reader.Cancel(asTenant(doutTenant), env.UID, cancelled); err != nil || d.Outcome != ports.DeliveryDecisionCancelled {
		t.Fatalf("cancel = %+v, %v", d, err)
	}
	failed, third := f.deployed(t, env, "outcome-ended-3", "web")
	f.finish(t, finishing{env: env, operation: failed, revision: third, transition: ports.DeliveryTransitionFailed,
		reasonCode: events.FailureDelivery, reason: "the test failed it"})
	f.wantOutcomes(t, "cell-0", []ports.DeliveryCandidate{candidateOf(env, second), candidateOf(env, third)},
		[]ports.DeliveryCandidateOutcome{
			{Outcome: ports.DeliveryCandidateCancelled, ActiveRevision: first},
			{Outcome: ports.DeliveryCandidateFailed, ActiveRevision: first},
		})
}

// A revision the API delivered to the cell under another epoch than the one named is
// superseded; a revision the API never recorded, and revision 0, are none.
func TestACandidateOfAnotherEpochIsSupersededAndAnUnknownOneIsNone(t *testing.T) {
	f := newDecisionFixture(t)
	env, _, rev := f.newDeployed(t, "outcome-epoch", "web")
	f.activate(t, env, rev, uuid.NewString(), 1, "web")
	f.wantOutcomes(t, "cell-0",
		[]ports.DeliveryCandidate{
			{EnvironmentUID: env.UID, PlacementEpoch: env.PlacementEpoch + 1, Revision: rev},
			{EnvironmentUID: env.UID, PlacementEpoch: env.PlacementEpoch, Revision: rev + 1},
			{EnvironmentUID: env.UID},
			{EnvironmentUID: uuid.NewString(), PlacementEpoch: 1, Revision: 1},
		},
		[]ports.DeliveryCandidateOutcome{
			{Outcome: ports.DeliveryCandidateSuperseded, ActiveRevision: rev},
			{Outcome: ports.DeliveryCandidateNone},
			{Outcome: ports.DeliveryCandidateNone},
			{Outcome: ports.DeliveryCandidateNone},
		})
}

// A cell learns nothing of a revision delivered to another cell: none, and no ACTIVE
// revision, even for one that succeeded.
func TestACellLearnsNothingOfAnotherCellsRevision(t *testing.T) {
	f := newDecisionFixture(t)
	env := f.environment(t, doutTenant, "outcome-other-cell", "cell-1")
	_, rev := f.deployed(t, env, "outcome-other-cell", "web")
	f.activate(t, env, rev, uuid.NewString(), 1, "web")
	f.wantOutcomes(t, "cell-1", []ports.DeliveryCandidate{candidateOf(env, rev)},
		[]ports.DeliveryCandidateOutcome{{Outcome: ports.DeliveryCandidateSucceeded, ActiveRevision: rev}})
	f.wantOutcomes(t, "cell-0", []ports.DeliveryCandidate{candidateOf(env, rev)},
		[]ports.DeliveryCandidateOutcome{{Outcome: ports.DeliveryCandidateNone}})
}

// A revision recorded without an operation is in flight until its settlement, which
// activates nothing, none after it, and superseded once a later revision is recorded.
func TestARevisionWithoutAnOperationIsInFlightUntilItSettles(t *testing.T) {
	f := newDecisionFixture(t)
	env := f.environment(t, doutTenant, "outcome-settled", "cell-0")
	op := uuid.NewString()
	rev := f.record(t, doutTenant, deliveryRequest(doutTenant, env, op, "outcome-settled"))
	f.wantOutcomes(t, "cell-0", []ports.DeliveryCandidate{candidateOf(env, rev.Revision)},
		[]ports.DeliveryCandidateOutcome{{Outcome: ports.DeliveryCandidateInFlight}})
	f.settle(t, doutTenant, env, op)
	f.wantOutcomes(t, "cell-0", []ports.DeliveryCandidate{candidateOf(env, rev.Revision)},
		[]ports.DeliveryCandidateOutcome{{Outcome: ports.DeliveryCandidateNone}})
	later := f.recordSettled(t, doutTenant, deliveryRequest(doutTenant, env, uuid.NewString(), "outcome-settled-2"))
	f.wantOutcomes(t, "cell-0", []ports.DeliveryCandidate{candidateOf(env, rev.Revision), candidateOf(env, later.Revision)},
		[]ports.DeliveryCandidateOutcome{{Outcome: ports.DeliveryCandidateSuperseded}, {Outcome: ports.DeliveryCandidateNone}})
}

// The store and the function refuse a call that names no cell, more than 1000 candidates,
// or a negative epoch or revision, and the function refuses arrays of different lengths
// and NULLs. The function runs alone in its transaction for the worker.
func TestCandidateOutcomesRefuseAMalformedCall(t *testing.T) {
	f := newDecisionFixture(t)
	ctx := context.Background()
	env := f.environment(t, doutTenant, "outcome-malformed", "cell-0")
	for _, tc := range []struct {
		name       string
		cell       string
		candidates []ports.DeliveryCandidate
	}{
		{"no cell", "", []ports.DeliveryCandidate{candidateOf(env, 1)}},
		{"1001 candidates", "cell-0", make([]ports.DeliveryCandidate, 1001)},
		{"a negative epoch", "cell-0", []ports.DeliveryCandidate{{EnvironmentUID: env.UID, PlacementEpoch: -1, Revision: 1}}},
		{"a negative revision", "cell-0", []ports.DeliveryCandidate{{EnvironmentUID: env.UID, PlacementEpoch: 1, Revision: -1}}},
	} {
		if _, err := f.agent.CandidateOutcomes(ctx, tc.cell, tc.candidates); !errors.Is(err, ports.ErrDeliveryInvalidRequest) {
			t.Errorf("%s: %v, want ErrDeliveryInvalidRequest", tc.name, err)
		}
	}
	for _, tc := range []struct{ name, call string }{
		{"one epoch for two environments", `SELECT * FROM delivery_candidate_outcomes('cell-0', ARRAY[$1::uuid, $1::uuid], ARRAY[1]::bigint[], ARRAY[1, 1]::bigint[])`},
		{"one revision for two environments", `SELECT * FROM delivery_candidate_outcomes('cell-0', ARRAY[$1::uuid, $1::uuid], ARRAY[1, 1]::bigint[], ARRAY[1]::bigint[])`},
		{"a NULL environment", `SELECT * FROM delivery_candidate_outcomes('cell-0', ARRAY[NULL::uuid], ARRAY[1]::bigint[], ARRAY[1]::bigint[]) WHERE $1::uuid IS NOT NULL`},
		{"a NULL revision", `SELECT * FROM delivery_candidate_outcomes('cell-0', ARRAY[$1::uuid], ARRAY[1]::bigint[], ARRAY[NULL]::bigint[])`},
		{"a NULL epoch", `SELECT * FROM delivery_candidate_outcomes('cell-0', ARRAY[$1::uuid], ARRAY[NULL]::bigint[], ARRAY[1]::bigint[])`},
		{"a NULL cell", `SELECT * FROM delivery_candidate_outcomes(NULL, ARRAY[$1::uuid], ARRAY[1]::bigint[], ARRAY[1]::bigint[])`},
		{"a negative epoch", `SELECT * FROM delivery_candidate_outcomes('cell-0', ARRAY[$1::uuid], ARRAY[-1]::bigint[], ARRAY[1]::bigint[])`},
		{"a negative revision", `SELECT * FROM delivery_candidate_outcomes('cell-0', ARRAY[$1::uuid], ARRAY[1]::bigint[], ARRAY[-1]::bigint[])`},
		{"1001 environments", `SELECT * FROM delivery_candidate_outcomes('cell-0', array_fill($1::uuid, ARRAY[1001]), array_fill(1::bigint, ARRAY[1001]), array_fill(1::bigint, ARRAY[1001]))`},
	} {
		rows, err := f.worker.Query(ctx, tc.call, env.UID)
		if err == nil {
			for rows.Next() {
			}
			err = rows.Err()
			rows.Close()
		}
		if code := pgCode(err); code != "LD006" {
			t.Errorf("%s: %v (code %q), want LD006", tc.name, err, code)
		}
	}
	tx, err := f.worker.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, `SELECT pg_current_xact_id()`); err != nil {
		t.Fatal(err)
	}
	rows, err := tx.Query(ctx, `SELECT * FROM delivery_candidate_outcomes('cell-0', ARRAY[$1::uuid], ARRAY[1]::bigint[], ARRAY[1]::bigint[])`, env.UID)
	if err == nil {
		for rows.Next() {
		}
		err = rows.Err()
		rows.Close()
	}
	if code := pgCode(err); code != "LD007" {
		t.Fatalf("a call in a transaction that wrote: %v (code %q), want LD007", err, code)
	}
}
