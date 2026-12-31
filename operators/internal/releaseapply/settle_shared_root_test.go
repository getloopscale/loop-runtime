// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package releaseapply_test

import (
	"cmp"
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	autoscalingv1 "k8s.io/api/autoscaling/v1"
	policyv1 "k8s.io/api/policy/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/intstr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	loopruntimev1 "github.com/getloopscale/loop-runtime/operators/api/v1"
	"github.com/getloopscale/loop-runtime/operators/internal/celldelivery"
	"github.com/getloopscale/loop-runtime/operators/internal/health"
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

// A candidate the API activated keeps the objects it wrote on the shared root.
func TestASettledSuccessKeepsTheCandidatesObjectsOnASharedRoot(t *testing.T) {
	f := sharedFixture(t, 2, faults{})
	f.confirmFirst(t)
	f.deliver(t, 2, scaledSnapshot(t, f.release.Namespace, 3, true))
	f.pass(t, "the pass of revision 2")
	if got := f.replicas(t); got != 3 || !f.pdb(t) {
		t.Fatalf("the candidate runs %d replicas with a PodDisruptionBudget %v on the shared root, want its own 3 and one", got, f.pdb(t))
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

// The certification sees, before the API activates a candidate, that an object it writes on
// the root it shares with the confirmed revision has another owner: DeferredRefusal names the
// conflict and writes nothing, and it is empty once the conflict is gone. The candidate's pass
// stalls on that object, as on one of any other root.
func TestTheCertificationSeesASharedObjectAnotherOwnerHolds(t *testing.T) {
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
	if c := meta.FindStatusCondition(read(t, f.key()).Status.Conditions, loopruntimev1.TypeStalled); c == nil || c.Reason != releaseapply.ReasonObjectNotOwned {
		t.Fatalf("Stalled of revision 2 over another owner's PodDisruptionBudget = %+v, want %s", c, releaseapply.ReasonObjectNotOwned)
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
		t.Fatal("the dry run wrote the PodDisruptionBudget")
	}
}

// A candidate's health on the root it shares with the confirmed revision is read from the
// objects that run there, which its pass wrote.
func TestACandidateOnASharedRootIsReadFromTheObjectsThatRun(t *testing.T) {
	f := sharedFixture(t, 2, faults{})
	f.confirmFirst(t)
	f.deliver(t, 2, scaledSnapshot(t, f.release.Namespace, 3, true))
	f.pass(t, "the pass of revision 2")
	st := read(t, f.key()).Status
	if len(st.Components) == 0 {
		t.Fatal("the pass of revision 2 recorded no component")
	}
	for _, c := range st.Components {
		if c.Revision != 2 {
			t.Fatalf("component %s is recorded for revision %d, want 2", c.Name, c.Revision)
		}
		if c.Reason == string(health.ReasonWorkloadNotFound) {
			t.Fatalf("component %s of the candidate is %s (%s), want it read from the confirmed revision's Deployment that runs on the shared root", c.Name, c.Reason, c.Message)
		}
	}
}

// autoscaledShared is scaledSnapshot at a floor of one with a ScaledObject that scales its
// Deployment, and, when pdb, a PodDisruptionBudget.
func autoscaledShared(t *testing.T, namespace string, pdb bool) []byte {
	t.Helper()
	snap, err := celldelivery.ParseSnapshot(scaledSnapshot(t, namespace, 1, pdb))
	if err != nil {
		t.Fatal(err)
	}
	snap.Objects = append(snap.Objects, celldelivery.SnapshotObject{Root: "web-workload", Manifest: map[string]any{
		"apiVersion": "keda.sh/v1alpha1", "kind": "ScaledObject", "metadata": map[string]any{"name": "web-scaledobject", "namespace": namespace},
		"spec": map[string]any{"scaleTargetRef": map[string]any{"name": "web"}, "minReplicaCount": int64(1), "maxReplicaCount": int64(4),
			"triggers": []any{map[string]any{"type": "cpu", "metricType": "Utilization", "metadata": map[string]any{"value": "70"}}}},
	}})
	// In the order the renderer writes: root, apiVersion, kind and name.
	slices.SortFunc(snap.Objects, func(a, b celldelivery.SnapshotObject) int {
		ua, ub := unstructured.Unstructured{Object: a.Manifest}, unstructured.Unstructured{Object: b.Manifest}
		return cmp.Or(cmp.Compare(a.Root, b.Root), cmp.Compare(ua.GetAPIVersion(), ub.GetAPIVersion()),
			cmp.Compare(ua.GetKind(), ub.GetKind()), cmp.Compare(ua.GetName(), ub.GetName()))
	})
	b, err := celldelivery.EncodeSnapshot(snap)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := celldelivery.ParseSnapshot(b); err != nil {
		t.Fatalf("the fixture's snapshot: %v", err)
	}
	return b
}

// The write of a candidate's objects on an autoscaled shared root, in its pass and again in
// its confirmation, and their dry run, leave the Deployment's replicas to its autoscaler: one
// that declared them would meet the HPA's field and refuse a confirmation the API already
// activated.
func TestAWriteOnAnAutoscaledSharedRootLeavesTheReplicasToTheAutoscaler(t *testing.T) {
	f := effectsFor(t, faults{snapshot: func(ns string) []byte { return autoscaledShared(t, ns, false) }})
	ctx := context.Background()
	f.confirmFirst(t)
	dep := f.deployment(t)
	// The HPA controller's write of /scale, under the manager the API server records for it.
	scale := &autoscalingv1.Scale{}
	if err := admin.SubResource("scale").Get(ctx, dep, scale); err != nil {
		t.Fatal(err)
	}
	scale.Spec.Replicas = 3
	if err := admin.SubResource("scale").Update(ctx, dep, client.WithSubResourceBody(scale), client.FieldOwner("kube-controller-manager")); err != nil {
		t.Fatal(err)
	}
	f.deliver(t, 2, autoscaledShared(t, f.release.Namespace, true))
	f.pass(t, "the pass of revision 2")
	if got := f.replicas(t); got != 3 || !f.pdb(t) {
		t.Fatalf("the candidate runs %d replicas with a PodDisruptionBudget %v on the autoscaled shared root, want the autoscaler's 3 and one", got, f.pdb(t))
	}
	f.recordOutcome(t, loopruntimev1.CandidateSucceeded)
	_, done, err := f.applier.Settle(ctx, read(t, f.key()))
	if err != nil || !done {
		t.Fatalf("settle of the activated candidate on the autoscaled root: done %v, %v; want it confirmed", done, err)
	}
	if rec := f.record(t); rec.Confirmed != 2 || rec.Candidate != 0 {
		t.Fatalf("record confirms %d with candidate %d, want 2 and none", rec.Confirmed, rec.Candidate)
	}
	if got := f.replicas(t); got != 3 || !f.pdb(t) {
		t.Fatalf("after its confirmation revision 2 runs %d replicas with a PodDisruptionBudget %v, want the autoscaler's 3 and one", got, f.pdb(t))
	}
}
