// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package releaseapply_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	policyv1 "k8s.io/api/policy/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"

	loopruntimev1 "github.com/getloopscale/loop-runtime/operators/api/v1"
	"github.com/getloopscale/loop-runtime/operators/internal/celldelivery"
	"github.com/getloopscale/loop-runtime/operators/internal/releaseapply"
)

// Settle confirms and gives up a candidate through Applier.Confirm and Applier.Abandon, so a
// candidate that shares the confirmed revision's workload root leaves that root whole either
// way.

// A candidate the API ended leaves the confirmed revision's replicas on the root they share.
func TestASettledEndLeavesTheConfirmedReplicasOnASharedRoot(t *testing.T) {
	f := sharedFixture(t, 2, faults{})
	f.confirmFirst(t)
	f.deliver(t, 2, scaledSnapshot(t, f.release.Namespace, 3, false))
	f.pass(t, "the pass of revision 2")
	if got := f.replicas(t); got != 3 {
		t.Fatalf("the candidate runs %d replicas on the shared root, want its 3", got)
	}
	f.recordOutcome(t, loopruntimev1.CandidateFailed)
	if !f.settle(t) {
		t.Fatal("settle did not end the step after giving up the candidate")
	}
	if rec := f.record(t); rec.Confirmed != 1 || rec.Candidate != 0 {
		t.Fatalf("record confirms %d with candidate %d, want 1 and none", rec.Confirmed, rec.Candidate)
	}
	if got := f.replicas(t); got != 2 {
		t.Fatalf("after the candidate was given up the shared root runs %d replicas, want revision 1's 2", got)
	}
}

// A candidate the API activated gets the objects it deferred on the shared root written.
func TestASettledSuccessWritesTheDeferredObjects(t *testing.T) {
	f := sharedFixture(t, 2, faults{})
	f.confirmFirst(t)
	f.deliver(t, 2, scaledSnapshot(t, f.release.Namespace, 3, true))
	f.pass(t, "the pass of revision 2")
	if f.pdb(t) {
		t.Fatal("the candidate wrote the PodDisruptionBudget it defers on the shared root")
	}
	f.recordOutcome(t, loopruntimev1.CandidateSucceeded)
	if !f.settle(t) {
		t.Fatal("settle did not end the step after confirming the candidate")
	}
	if rec := f.record(t); rec.Confirmed != 2 || rec.Candidate != 0 {
		t.Fatalf("record confirms %d with candidate %d, want 2 and none", rec.Confirmed, rec.Candidate)
	}
	if got := f.replicas(t); got != 3 || !f.pdb(t) {
		t.Fatalf("after its confirmation revision 2 runs %d replicas with a PodDisruptionBudget %v, want its own 3 and one", got, f.pdb(t))
	}
}

// A confirmation the cell refuses ends the step with ErrConfirmRefused, which the controller
// retries with backoff, and Stalled says why; the candidate is never given up for it. Once
// the conflict is gone the next step confirms it.
func TestARefusedSettlementIsRetriedAndNeverGivesUpTheCandidate(t *testing.T) {
	f := sharedFixture(t, 2, faults{})
	ctx := context.Background()
	f.confirmFirst(t)
	foreign := &policyv1.PodDisruptionBudget{
		ObjectMeta: metav1.ObjectMeta{Namespace: f.release.Namespace, Name: celldelivery.InstanceName("web", workloadRoot)},
		Spec: policyv1.PodDisruptionBudgetSpec{MinAvailable: ptrTo(intstr.FromInt32(1)),
			Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": "other"}}},
	}
	if err := admin.Create(ctx, foreign); err != nil {
		t.Fatal(err)
	}
	f.deliver(t, 2, scaledSnapshot(t, f.release.Namespace, 3, true))
	f.pass(t, "the pass of revision 2")
	f.recordOutcome(t, loopruntimev1.CandidateSucceeded)
	for range 2 {
		_, done, err := f.applier.Settle(ctx, read(t, f.key()))
		if !errors.Is(err, releaseapply.ErrConfirmRefused) || !done {
			t.Fatalf("settle over another owner's PodDisruptionBudget: done %v, %v; want the step ended with %v", done, err, releaseapply.ErrConfirmRefused)
		}
		if rec := f.record(t); rec.Confirmed != 1 || rec.Candidate != 2 {
			t.Fatalf("after the refused settlement the record confirms %d with candidate %d, want 1 and 2", rec.Confirmed, rec.Candidate)
		}
		stalledWith(t, f, releaseapply.ReasonConfirmRefused)
	}
	if err := admin.Delete(ctx, foreign); err != nil {
		t.Fatal(err)
	}
	if !f.settle(t) {
		t.Fatal("settle did not end the step after confirming the candidate")
	}
	if rec := f.record(t); rec.Confirmed != 2 || rec.Candidate != 0 {
		t.Fatalf("once the PodDisruptionBudget is free the record confirms %d with candidate %d, want 2 and none", rec.Confirmed, rec.Candidate)
	}
	if c := meta.FindStatusCondition(read(t, f.key()).Status.Conditions, loopruntimev1.TypeStalled); c != nil && c.Status == metav1.ConditionTrue {
		t.Fatalf("Stalled after the settlement that went through = %+v, want none", c)
	}
	if got := f.replicas(t); got != 3 || !f.pdb(t) {
		t.Fatalf("after its confirmation revision 2 runs %d replicas with a PodDisruptionBudget %v, want its own 3 and one", got, f.pdb(t))
	}
}

// The certification sees, before the API activates a candidate, that the objects it would
// write on the root it shares with the confirmed revision have another owner: DeferredRefusal
// names the conflict and writes nothing, and it is empty once the conflict is gone.
func TestTheCertificationSeesADeferredObjectAnotherOwnerHolds(t *testing.T) {
	f := sharedFixture(t, 2, faults{})
	ctx := context.Background()
	f.confirmFirst(t)
	if refusal, err := f.applier.DeferredRefusal(ctx, read(t, f.key())); err != nil || refusal != "" {
		t.Fatalf("the refusal with no candidate = %q, %v; want none", refusal, err)
	}
	foreign := &policyv1.PodDisruptionBudget{
		ObjectMeta: metav1.ObjectMeta{Namespace: f.release.Namespace, Name: celldelivery.InstanceName("web", workloadRoot)},
		Spec: policyv1.PodDisruptionBudgetSpec{MinAvailable: ptrTo(intstr.FromInt32(1)),
			Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": "other"}}},
	}
	if err := admin.Create(ctx, foreign); err != nil {
		t.Fatal(err)
	}
	f.deliver(t, 2, scaledSnapshot(t, f.release.Namespace, 3, true))
	f.pass(t, "the pass of revision 2")
	refusal, err := f.applier.DeferredRefusal(ctx, read(t, f.key()))
	if err != nil || !strings.Contains(refusal, releaseapply.ReasonObjectNotOwned) || !strings.Contains(refusal, "PodDisruptionBudget") {
		t.Fatalf("the refusal over another owner's PodDisruptionBudget = %q, %v; want %s naming it", refusal, err, releaseapply.ReasonObjectNotOwned)
	}
	if got := f.replicas(t); got != 2 {
		t.Fatalf("after the dry run the shared root runs %d replicas, want revision 1's 2: nothing written", got)
	}
	if rec := f.record(t); rec.Confirmed != 1 || rec.Candidate != 2 {
		t.Fatalf("after the dry run the record confirms %d with candidate %d, want 1 and 2", rec.Confirmed, rec.Candidate)
	}
	if err := admin.Delete(ctx, foreign); err != nil {
		t.Fatal(err)
	}
	if refusal, err := f.applier.DeferredRefusal(ctx, read(t, f.key())); err != nil || refusal != "" {
		t.Fatalf("the refusal once the PodDisruptionBudget is free = %q, %v; want none", refusal, err)
	}
	if f.pdb(t) {
		t.Fatal("the dry run wrote the deferred PodDisruptionBudget")
	}
}
