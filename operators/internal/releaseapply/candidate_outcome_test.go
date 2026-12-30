// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package releaseapply_test

import (
	"context"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	loopruntimev1 "github.com/getloopscale/loop-runtime/operators/api/v1"
	"github.com/getloopscale/loop-runtime/operators/internal/releaseapply"
)

// The cell's side of Requery (formal/delivery/ApplyDesign.tla): the operator confirms or
// gives up its candidate on the outcome the delivery agent recorded for it.

// recordOutcome writes the outcome of the spec's revision on the release, as the delivery
// agent does.
func (f *effectsFixture) recordOutcome(t *testing.T, outcome loopruntimev1.CandidateOutcomeValue) {
	t.Helper()
	key := types.NamespacedName{Namespace: f.release.Namespace, Name: f.release.Name}
	r := read(t, key)
	patch := client.MergeFrom(r.DeepCopy())
	r.Status.CandidateOutcome = &loopruntimev1.CandidateOutcome{Epoch: r.Spec.Epoch, Revision: r.Spec.Revision, Outcome: outcome}
	if err := admin.Status().Patch(context.Background(), r, patch); err != nil {
		t.Fatalf("record outcome %s of revision %d: %v", outcome, r.Spec.Revision, err)
	}
}

// settle runs the operator's Settle on a fresh read and returns whether the step ended.
func (f *effectsFixture) settle(t *testing.T) bool {
	t.Helper()
	key := types.NamespacedName{Namespace: f.release.Namespace, Name: f.release.Name}
	_, done, err := f.applier.Settle(context.Background(), read(t, key))
	if err != nil {
		t.Fatalf("settle: %v", err)
	}
	return done
}

// applyRead admits the spec's revision and applies it, on fresh reads, as a pass of the
// reconciler does.
func (f *effectsFixture) applyRead(t *testing.T) {
	t.Helper()
	r := f.admitted(t, types.NamespacedName{Namespace: f.release.Namespace, Name: f.release.Name})
	if _, err := f.applier.Apply(context.Background(), r); err != nil {
		t.Fatalf("apply revision %d: %v", r.Spec.Revision, err)
	}
}

// admitted admits the spec's revision and returns a fresh read of the release, as a pass of
// the reconciler does before its effects: the intent is recorded through the barrier first,
// and the effects start only from a release whose status holds it.
func (f *effectsFixture) admitted(t *testing.T, key types.NamespacedName) *loopruntimev1.EnvironmentRelease {
	t.Helper()
	r := read(t, key)
	if d := releaseapply.Admit(r); d.Persist && !equality.Semantic.DeepEqual(d.Status, r.Status) {
		if err := f.applier.RecordStatus(context.Background(), r, d.Status); err != nil {
			t.Fatalf("admit revision %d: %v", r.Spec.Revision, err)
		}
		r = read(t, key)
	}
	if d := releaseapply.Admit(r); !d.Effects {
		t.Fatalf("revision %d is not admitted for its effects: status %+v", r.Spec.Revision, r.Status)
	}
	return r
}

// A candidate the API activated is confirmed, and the next revision's workload takes the
// stable route only once its own operation succeeded.
func TestASucceededCandidateIsConfirmedAndTakesTheTraffic(t *testing.T) {
	imageA, imageB := strings.Repeat("a", 64), strings.Repeat("b", 64)
	f := effectsFor(t, faults{snapshot: func(ns string) []byte { return imageSnapshot(t, ns, imageA) }})
	f.applyRead(t)
	if f.settle(t) {
		t.Fatal("settle ended the step of a candidate whose outcome is not recorded")
	}
	f.recordOutcome(t, loopruntimev1.CandidateSucceeded)
	if !f.settle(t) {
		t.Fatal("settle did not end the step after confirming the candidate")
	}
	if rec := f.record(t); rec.Confirmed != 1 || rec.Candidate != 0 {
		t.Fatalf("record confirmed %d candidate %d, want revision 1 confirmed and no candidate", rec.Confirmed, rec.Candidate)
	}
	confirmed := deploymentsByRoot(t, f.release.Namespace)["web-workload-r1"]

	f.deliver(t, 2, imageSnapshot(t, f.release.Namespace, imageB))
	f.applyRead(t)
	// The release still holds revision 1's outcome: it settles nothing of revision 2.
	f.settle(t)
	if rec := f.record(t); rec.Confirmed != 1 || rec.Candidate != 2 {
		t.Fatalf("record confirmed %d candidate %d: revision 2 settled on the outcome of revision 1", rec.Confirmed, rec.Candidate)
	}
	if got := stableBackend(t, f.release.Namespace); got != confirmed.Name {
		t.Fatalf("the stable route leads to %s while revision 2 is the candidate, want the confirmed %s", got, confirmed.Name)
	}
	f.recordOutcome(t, loopruntimev1.CandidateSucceeded)
	f.settle(t)
	if rec := f.record(t); rec.Confirmed != 2 || rec.Candidate != 0 {
		t.Fatalf("record confirmed %d candidate %d, want revision 2 confirmed and no candidate", rec.Confirmed, rec.Candidate)
	}
	f.applyRead(t)
	promoted := deploymentsByRoot(t, f.release.Namespace)["web-workload-r2"]
	if got := stableBackend(t, f.release.Namespace); promoted.Name == "" || got != promoted.Name {
		t.Fatalf("the stable route leads to %s after revision 2 was confirmed, want its instance %s", got, promoted.Name)
	}
}

// A candidate the API ended without activating it is given up, and its revision stalls:
// nothing of it is written again.
func TestAnEndedCandidateIsGivenUpAndItsRevisionStalls(t *testing.T) {
	for _, outcome := range []loopruntimev1.CandidateOutcomeValue{loopruntimev1.CandidateFailed, loopruntimev1.CandidateCancelled, loopruntimev1.CandidateSuperseded} {
		t.Run(string(outcome), func(t *testing.T) {
			f := effectsFor(t, faults{})
			f.applyRead(t)
			f.recordOutcome(t, outcome)
			f.settle(t)
			if rec := f.record(t); rec.Confirmed != 0 || rec.Candidate != 0 {
				t.Fatalf("record confirmed %d candidate %d, want nothing confirmed and no candidate", rec.Confirmed, rec.Candidate)
			}
			// The passes after the give up retire the roots of a first revision, which nothing
			// confirmed replaces (#1952); then the revision stalls and nothing is written again.
			for pass := 0; pass < 4; pass++ {
				f.applyRead(t)
			}
			stalledWith(t, f, releaseapply.ReasonRevisionEnded)
			before := f.objectWrites()
			f.applyRead(t)
			stalledWith(t, f, releaseapply.ReasonRevisionEnded)
			if got := f.objectWrites(); got != before {
				t.Fatalf("a pass after the roots of the given up candidate were retired wrote %d objects", got-before)
			}
		})
	}
}

// A revision the API ended before the operator prepared it is never prepared.
func TestARevisionEndedBeforeItWasPreparedIsNeverPrepared(t *testing.T) {
	f := effectsFor(t, faults{})
	f.recordOutcome(t, loopruntimev1.CandidateCancelled)
	f.applyRead(t)
	stalledWith(t, f, releaseapply.ReasonRevisionEnded)
	if rec := f.record(t); rec.Candidate != 0 || len(rec.Snapshots) != 0 {
		t.Fatalf("record candidate %d with snapshots %v, want nothing prepared", rec.Candidate, rec.Snapshots)
	}
}

// While the spec names a revision past a candidate whose outcome is not recorded, the step
// ends at Settle and the record does not move: the candidate holds it until its outcome
// comes.
func TestACandidateTheSpecMovedPastHoldsTheRecord(t *testing.T) {
	f := effectsFor(t, faults{})
	f.applyRead(t)
	f.deliverNext(t)
	if !f.settle(t) {
		t.Fatal("settle let a new revision go on past a candidate without its outcome")
	}
	if rec := f.record(t); rec.Candidate != 1 {
		t.Fatalf("record candidate %d, want revision 1 still", rec.Candidate)
	}
}

// The reconciler settles the candidate before it admits the next revision: an intent of
// revision 2 on the status means revision 1 no longer holds the record, which is what lets
// the agent replace revision 1's outcome.
func TestTheReconcilerSettlesBeforeItAdmitsTheNextRevision(t *testing.T) {
	f := effectsFor(t, faults{})
	r, err := releaseapply.New(releaseapply.Reconciler{Client: f.operator, Reader: admin, Effects: f.applier, Events: events.NewFakeRecorder(10)})
	if err != nil {
		t.Fatal(err)
	}
	key := types.NamespacedName{Namespace: f.release.Namespace, Name: f.release.Name}
	// Each pass of the reconciler, as the watch would run them: a pass that asks for no other
	// (the finalizer added) is woken by the update it wrote. Passes past the last step change
	// nothing.
	run := func() {
		t.Helper()
		for range 10 {
			if _, err := r.Reconcile(context.Background(), reconcile.Request{NamespacedName: key}); err != nil {
				t.Fatalf("reconcile: %v", err)
			}
		}
	}
	run()
	if rec := f.record(t); rec.Candidate != 1 {
		t.Fatalf("record candidate %d after the first passes, want revision 1", rec.Candidate)
	}
	f.recordOutcome(t, loopruntimev1.CandidateFailed)
	f.deliverNext(t)
	// The first pass on revision 2 gives revision 1 up and admits nothing yet.
	if _, err := r.Reconcile(context.Background(), reconcile.Request{NamespacedName: key}); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	if got, rec := read(t, key), f.record(t); rec.Candidate != 0 || got.Status.Intent == nil || got.Status.Intent.Revision != 1 {
		t.Fatalf("after the first pass on revision 2: record candidate %d, intent %+v; want revision 1 given up before revision 2 is admitted", rec.Candidate, got.Status.Intent)
	}
	run()
	got := read(t, key)
	if got.Status.Intent == nil || got.Status.Intent.Revision != 2 {
		t.Fatalf("intent %+v, want revision 2 admitted", got.Status.Intent)
	}
	if rec := f.record(t); rec.Candidate != 2 || rec.Confirmed != 0 {
		t.Fatalf("record candidate %d confirmed %d, want revision 1 given up and revision 2 the candidate", rec.Candidate, rec.Confirmed)
	}
}

// Confirm and Abandon change the roots' record alone, which no watch of the reconciler
// sees: the pass that settles the candidate asks for the next one itself, so the objects the
// record held back go out without waiting for another event or a resync.
func TestASettledCandidateQueuesItsReleaseAgain(t *testing.T) {
	for _, outcome := range []loopruntimev1.CandidateOutcomeValue{loopruntimev1.CandidateSucceeded, loopruntimev1.CandidateFailed} {
		t.Run(string(outcome), func(t *testing.T) {
			f := effectsFor(t, faults{})
			f.applyRead(t)
			f.recordOutcome(t, outcome)
			key := types.NamespacedName{Namespace: f.release.Namespace, Name: f.release.Name}
			res, done, err := f.applier.Settle(context.Background(), read(t, key))
			if err != nil || !done {
				t.Fatalf("settle on %s: done %v, %v; want the step ended", outcome, done, err)
			}
			if res.RequeueAfter <= 0 && !res.Requeue {
				t.Fatalf("settle on %s asked for no other pass (%+v): the release would wait for a resync", outcome, res)
			}
		})
	}
}
