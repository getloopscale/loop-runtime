// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package releaseapply_test

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	policyv1 "k8s.io/api/policy/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	loopruntimev1 "github.com/getloopscale/loop-runtime/operators/api/v1"
	"github.com/getloopscale/loop-runtime/operators/internal/barrier"
	"github.com/getloopscale/loop-runtime/operators/internal/celldelivery"
	"github.com/getloopscale/loop-runtime/operators/internal/releaseapply"
	"github.com/getloopscale/loop-runtime/operators/internal/roots"
	"github.com/getloopscale/loop-runtime/pkg/cellapi"
)

// The restore of a candidate that shares the confirmed revision's workload root (#1609,
// #1498; formal/delivery/ApplyDesign.tla Restore, RestoreDone and Abandon). The renderer
// leaves the replicas and the PodDisruptionBudget out of the workload digest, so a revision
// that changes only them keeps the digest and reuses the confirmed root.

// scaleContent is the content of the workload root web-workload in every revision here.
var scaleContent = strings.Repeat("e", 64)

// workloadRoot is the root the first revision's workload runs under, which the later ones
// reuse.
const workloadRoot = "web-workload-r1"

// scaledSnapshot is a snapshot of component web and its workload web-workload with
// scaleContent: the Deployment web with replicas, the floor the workload declares, and, when
// pdb, a PodDisruptionBudget web.
func scaledSnapshot(t *testing.T, namespace string, replicas int64, pdb bool) []byte {
	t.Helper()
	return scaledSnapshotOf(t, namespace, scaleContent, replicas, pdb)
}

// scaledSnapshotOf is scaledSnapshot with the workload's content, and so its image, of its own.
func scaledSnapshotOf(t *testing.T, namespace, scaleContent string, replicas int64, pdb bool) []byte {
	t.Helper()
	labels := map[string]any{"app": "web"}
	objects := []celldelivery.SnapshotObject{{Root: "web-workload", Manifest: map[string]any{
		"apiVersion": "apps/v1", "kind": "Deployment",
		"metadata": map[string]any{"name": "web", "namespace": namespace},
		"spec": map[string]any{
			"replicas": replicas,
			"selector": map[string]any{"matchLabels": labels},
			"template": map[string]any{
				"metadata": map[string]any{"labels": labels},
				"spec": map[string]any{"containers": []any{map[string]any{
					"name": "web", "image": "registry.example/web@sha256:" + scaleContent}}},
			},
		},
	}}}
	if pdb {
		objects = append(objects, celldelivery.SnapshotObject{Root: "web-workload", Manifest: map[string]any{
			"apiVersion": "policy/v1", "kind": "PodDisruptionBudget",
			"metadata": map[string]any{"name": "web", "namespace": namespace},
			"spec":     map[string]any{"minAvailable": int64(1), "selector": map[string]any{"matchLabels": labels}},
		}})
	}
	b, err := celldelivery.EncodeSnapshot(celldelivery.Snapshot{
		SchemaVersion: celldelivery.SnapshotSchemaVersion,
		Roots: []celldelivery.SnapshotRoot{
			{Name: "web", Unit: loopruntimev1.OwnershipUnitComponent, Content: strings.Repeat("c", 64), RefersTo: []string{}},
			{Name: "web-workload", Unit: loopruntimev1.OwnershipUnitWorkload, Content: scaleContent, RefersTo: []string{"web"},
				Role: celldelivery.RoleServer, MinReplicas: &replicas, Delivery: celldelivery.DeliveryDirect,
				DirectReason: celldelivery.DirectEnvironment},
		},
		Objects: objects,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := celldelivery.ParseSnapshot(b); err != nil {
		t.Fatalf("the snapshot with %d replicas: %v", replicas, err)
	}
	return b
}

// sharedFixture is an effects fixture whose first revision runs Deployment web with replicas.
func sharedFixture(t *testing.T, replicas int64, fault faults) *effectsFixture {
	t.Helper()
	fault.snapshot = func(ns string) []byte { return scaledSnapshot(t, ns, replicas, false) }
	return effectsFor(t, fault)
}

// pass runs one pass of the effects on a fresh read of the release.
func (f *effectsFixture) pass(t *testing.T, what string) {
	t.Helper()
	// Under the intent the reconciler records before the effects, which certify against it.
	if _, err := f.applier.Apply(context.Background(), intended(t, f.key())); err != nil {
		t.Fatalf("%s: %v", what, err)
	}
}

// confirmFirst applies revision 1 and confirms it.
func (f *effectsFixture) confirmFirst(t *testing.T) {
	t.Helper()
	f.pass(t, "the pass of revision 1")
	if err := f.applier.Confirm(context.Background(), read(t, f.key()), 1); err != nil {
		t.Fatalf("confirm revision 1: %v", err)
	}
}

// deployment reads the workload's Deployment, under the instance name of the shared root.
func (f *effectsFixture) deployment(t *testing.T) *appsv1.Deployment {
	t.Helper()
	d := &appsv1.Deployment{}
	name := celldelivery.InstanceName("web", workloadRoot)
	if err := admin.Get(context.Background(), client.ObjectKey{Namespace: f.release.Namespace, Name: name}, d); err != nil {
		t.Fatalf("read Deployment %s: %v", name, err)
	}
	return d
}

func (f *effectsFixture) replicas(t *testing.T) int32 {
	t.Helper()
	d := f.deployment(t)
	if d.Spec.Replicas == nil {
		t.Fatal("the Deployment has no replicas")
	}
	return *d.Spec.Replicas
}

// pdb reads the workload's PodDisruptionBudget, and says whether it exists.
func (f *effectsFixture) pdb(t *testing.T) bool {
	t.Helper()
	err := admin.Get(context.Background(), client.ObjectKey{Namespace: f.release.Namespace,
		Name: celldelivery.InstanceName("web", workloadRoot)}, &policyv1.PodDisruptionBudget{})
	if apierrors.IsNotFound(err) {
		return false
	}
	if err != nil {
		t.Fatal(err)
	}
	return true
}

// slots reads the environment's snapshot slots, by the revision each holds.
func (f *effectsFixture) slots(t *testing.T) map[int64][]byte {
	t.Helper()
	out := map[int64][]byte{}
	for _, name := range loopruntimev1.ReleaseSnapshotSlots {
		s := &loopruntimev1.ReleaseSnapshot{}
		err := admin.Get(context.Background(), client.ObjectKey{Namespace: f.release.Namespace, Name: name}, s)
		if apierrors.IsNotFound(err) {
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		out[s.Spec.Revision] = s.Spec.Snapshot
	}
	return out
}

// A revision that changes only the scale of a component reuses the confirmed revision's
// workload root, so its pass applies its replicas to the Deployment the confirmed revision
// runs. When that candidate is given up, the Deployment runs the confirmed revision's
// replicas again: Restore brings back the confirmed content on every root the abandoned
// candidate shared with the confirmed revision, before Abandon drops it.
func TestAnAbandonedCandidateLeavesTheConfirmedReplicasOnASharedRoot(t *testing.T) {
	f := sharedFixture(t, 2, faults{})
	f.confirmFirst(t)
	if got := f.replicas(t); got != 2 {
		t.Fatalf("revision 1 runs %d replicas, want 2", got)
	}

	f.deliver(t, 2, scaledSnapshot(t, f.release.Namespace, 5, false))
	f.pass(t, "the pass of revision 2")
	rec := f.record(t)
	if rec.Candidate != 2 || rec.Snapshots[2]["web-workload"] != workloadRoot {
		t.Fatalf("record candidate %d with snapshot %v, want revision 2 reusing %s", rec.Candidate, rec.Snapshots[2], workloadRoot)
	}
	if got := f.replicas(t); got != 5 {
		t.Fatalf("revision 2 runs %d replicas on the shared root, want 5", got)
	}

	if err := f.applier.Abandon(context.Background(), read(t, f.key()), 2); err != nil {
		t.Fatalf("abandon revision 2: %v", err)
	}
	if got := f.replicas(t); got != 2 {
		t.Fatalf("after revision 2 is abandoned the confirmed workload runs %d replicas, want revision 1's 2", got)
	}
	if rec := f.record(t); rec.Candidate != 0 || rec.Confirmed != 1 {
		t.Fatalf("record after the abandonment: candidate %d, confirmed %d; want none and 1", rec.Candidate, rec.Confirmed)
	}
}

// The record says which revision wrote a shared root last: the candidate's pass writes the
// workload root it shares with the confirmed revision, and the restore of its abandonment
// writes it back. A root of the confirmed revision whose objects another revision wrote last
// holds every retirement (roots.Store.PlanRetire), since what it leads to may be no protected
// revision's.
func TestTheRecordFollowsTheRevisionThatWroteASharedRootLast(t *testing.T) {
	f := sharedFixture(t, 2, faults{})
	f.confirmFirst(t)
	if by := f.record(t).Roots[workloadRoot].WrittenBy(); by != 1 {
		t.Fatalf("after the pass of revision 1 the record says revision %d wrote %s", by, workloadRoot)
	}
	f.deliver(t, 2, scaledSnapshot(t, f.release.Namespace, 5, false))
	f.pass(t, "the pass of revision 2")
	if by := f.record(t).Roots[workloadRoot].WrittenBy(); by != 2 {
		t.Fatalf("after the pass of revision 2 the record says revision %d wrote %s, which it shares with revision 1", by, workloadRoot)
	}
	// An Abandon that fails after the restore is recorded runs again in full, and recording
	// the same pass twice changes nothing (TestThePassOfARevisionIsRecordedOnlyForTheConfirmedOrTheCandidate).
	if err := f.applier.Abandon(context.Background(), read(t, f.key()), 2); err != nil {
		t.Fatalf("abandon revision 2: %v", err)
	}
	if by := f.record(t).Roots[workloadRoot].WrittenBy(); by != 1 {
		t.Fatalf("after the restore of revision 1 the record says revision %d wrote %s", by, workloadRoot)
	}
}

// ApplyDesign.tla, mutant without GAbandonAfterRestore: an Abandon taken while the restore
// has not written the confirmed content leaves the candidate's values for good, since no
// later step knows they are the candidate's. Here the restore's write of the Deployment is
// refused: the call fails, the candidate stays on record with the candidate's replicas, and
// the next call restores, then abandons.
func TestARestoreThatFailsLeavesTheCandidateOnRecord(t *testing.T) {
	var refuse atomic.Bool
	f := sharedFixture(t, 2, faults{refuse: func(req *http.Request) error {
		if refuse.Load() && req.Method == http.MethodPatch && strings.Contains(req.URL.Path, "/deployments/") {
			return errors.New("the restore's write of the Deployment was refused")
		}
		return nil
	}})
	f.confirmFirst(t)
	f.deliver(t, 2, scaledSnapshot(t, f.release.Namespace, 5, false))
	f.pass(t, "the pass of revision 2")

	refuse.Store(true)
	if err := f.applier.Abandon(context.Background(), read(t, f.key()), 2); err == nil {
		t.Fatal("abandon with the restore refused succeeded, want an error")
	}
	if rec := f.record(t); rec.Candidate != 2 {
		t.Fatalf("after a failed restore the record's candidate is %d, want revision 2 still", rec.Candidate)
	}
	refuse.Store(false)
	if err := f.applier.Abandon(context.Background(), read(t, f.key()), 2); err != nil {
		t.Fatalf("abandon again: %v", err)
	}
	if got := f.replicas(t); got != 2 {
		t.Fatalf("after the second abandonment the workload runs %d replicas, want 2", got)
	}
	if rec := f.record(t); rec.Candidate != 0 {
		t.Fatalf("after the restore the record's candidate is %d, want none", rec.Candidate)
	}
}

// The copy a slot keeps is written when the revision is prepared, from the release whose spec
// names it. The delivery agent writes the next revision right after it records the outcome
// of the one it replaces, so the confirmation of revision 2 can come with revision 3 in the
// spec already: the copy is still revision 2's, and a restore after revision 3 is abandoned
// brings back revision 2's replicas.
func TestTheConfirmedCopyIsTheRevisionsOwnAfterTheSpecMovedOn(t *testing.T) {
	f := sharedFixture(t, 2, faults{})
	ctx := context.Background()
	f.confirmFirst(t)
	second := scaledSnapshot(t, f.release.Namespace, 3, false)
	f.deliver(t, 2, second)
	f.pass(t, "the pass of revision 2")
	f.deliver(t, 3, scaledSnapshot(t, f.release.Namespace, 7, false))

	if err := f.applier.Confirm(ctx, read(t, f.key()), 2); err != nil {
		t.Fatalf("confirm revision 2 with revision 3 in the spec: %v", err)
	}
	if got := f.slots(t); string(got[2]) != string(second) {
		t.Fatalf("slots after the confirmation hold revisions %v; want revision 2's own snapshot", keys(got))
	}
	f.pass(t, "the pass of revision 3")
	if got := f.slots(t); len(got) != 2 || got[2] == nil || got[3] == nil {
		t.Fatalf("slots after revision 3 is prepared hold revisions %v, want 2 and 3", keys(got))
	}
	if got := f.replicas(t); got != 7 {
		t.Fatalf("revision 3 runs %d replicas, want 7", got)
	}
	if err := f.applier.Abandon(ctx, read(t, f.key()), 3); err != nil {
		t.Fatalf("abandon revision 3: %v", err)
	}
	if got := f.replicas(t); got != 3 {
		t.Fatalf("after revision 3 is abandoned the workload runs %d replicas, want revision 2's 3", got)
	}
}

// A revision is confirmed only once a slot holds its copy: one the cell could not restore is
// never recorded as confirmed.
func TestARevisionWithoutACopyIsNotConfirmed(t *testing.T) {
	f := sharedFixture(t, 2, faults{})
	ctx := context.Background()
	f.pass(t, "the pass of revision 1")
	for _, name := range loopruntimev1.ReleaseSnapshotSlots {
		s := &loopruntimev1.ReleaseSnapshot{ObjectMeta: metav1.ObjectMeta{Namespace: f.release.Namespace, Name: name}}
		if err := admin.Delete(ctx, s); err != nil && !apierrors.IsNotFound(err) {
			t.Fatal(err)
		}
	}
	if err := f.applier.Confirm(ctx, read(t, f.key()), 1); !errors.Is(err, releaseapply.ErrNoSnapshotCopy) {
		t.Fatalf("confirm without a copy = %v, want ErrNoSnapshotCopy", err)
	}
	if rec := f.record(t); rec.Confirmed != 0 || rec.Candidate != 1 {
		t.Fatalf("record: confirmed %d, candidate %d; want none and 1", rec.Confirmed, rec.Candidate)
	}
}

// An object of the candidate on the shared root that the cell cannot write when it is
// confirmed refuses the confirmation: the record keeps the candidate, and the release is
// Stalled with the refusal, which names the object. Once the object is free, the next Confirm
// goes through, writes it and removes the refusal.
func TestAConfirmationWhoseSharedObjectCannotBeWrittenIsRefused(t *testing.T) {
	// wrote counts the writes of the Deployment that are not dry runs, once armed.
	var armed atomic.Bool
	var wrote atomic.Int32
	f := sharedFixture(t, 2, faults{refuse: func(req *http.Request) error {
		if armed.Load() && req.Method != http.MethodGet && strings.Contains(req.URL.Path, "/deployments") && req.URL.Query().Get("dryRun") == "" {
			wrote.Add(1)
		}
		return nil
	}})
	ctx := context.Background()
	f.confirmFirst(t)
	f.deliver(t, 2, scaledSnapshot(t, f.release.Namespace, 3, true))
	f.pass(t, "the pass of revision 2")
	// Another owner's PodDisruptionBudget takes the place of the candidate's after its pass.
	name := celldelivery.InstanceName("web", workloadRoot)
	if err := admin.Delete(ctx, &policyv1.PodDisruptionBudget{ObjectMeta: metav1.ObjectMeta{Namespace: f.release.Namespace, Name: name}}); err != nil {
		t.Fatal(err)
	}
	foreign := &policyv1.PodDisruptionBudget{
		ObjectMeta: metav1.ObjectMeta{Namespace: f.release.Namespace, Name: name},
		Spec: policyv1.PodDisruptionBudgetSpec{MinAvailable: ptrTo(intstr.FromInt32(1)),
			Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": "other"}}},
	}
	if err := admin.Create(ctx, foreign); err != nil {
		t.Fatal(err)
	}
	armed.Store(true)
	err := f.applier.Confirm(ctx, read(t, f.key()), 2)
	armed.Store(false)
	if !errors.Is(err, releaseapply.ErrConfirmRefused) || !errors.Is(err, releaseapply.ErrNotOwned) {
		t.Fatalf("confirm revision 2 over another owner's PodDisruptionBudget: %v, want %v wrapping %v", err, releaseapply.ErrConfirmRefused, releaseapply.ErrNotOwned)
	}
	if rec := f.record(t); rec.Confirmed != 1 || rec.Candidate != 2 {
		t.Fatalf("after the refused confirmation the record confirms %d with candidate %d, want 1 and 2", rec.Confirmed, rec.Candidate)
	}
	// The dry run refused the root before any write: the Deployment ahead of the
	// PodDisruptionBudget is as the candidate's pass left it.
	if n := wrote.Load(); n != 0 {
		t.Fatalf("the refused confirmation sent %d writes of the Deployment: it wrote before the dry run refused", n)
	}
	c := meta.FindStatusCondition(read(t, f.key()).Status.Conditions, loopruntimev1.TypeStalled)
	if c == nil || c.Status != metav1.ConditionTrue || c.Reason != releaseapply.ReasonConfirmRefused ||
		!strings.Contains(c.Message, releaseapply.ReasonObjectNotOwned) || !strings.Contains(c.Message, "PodDisruptionBudget") {
		t.Fatalf("Stalled after the refused confirmation = %+v, want True, %s, naming %s and the PodDisruptionBudget", c, releaseapply.ReasonConfirmRefused, releaseapply.ReasonObjectNotOwned)
	}

	if err := admin.Delete(ctx, foreign); err != nil {
		t.Fatal(err)
	}
	if err := f.applier.Confirm(ctx, read(t, f.key()), 2); err != nil {
		t.Fatalf("confirm revision 2 once the PodDisruptionBudget is free: %v", err)
	}
	if rec := f.record(t); rec.Confirmed != 2 || rec.Candidate != 0 {
		t.Fatalf("after the second Confirm the record confirms %d with candidate %d, want 2 and none", rec.Confirmed, rec.Candidate)
	}
	if c := meta.FindStatusCondition(read(t, f.key()).Status.Conditions, loopruntimev1.TypeStalled); c != nil && c.Status == metav1.ConditionTrue {
		t.Fatalf("Stalled after the confirmation that went through = %+v, want none", c)
	}
	if got := f.replicas(t); got != 3 || !f.pdb(t) {
		t.Fatalf("after its confirmation revision 2 runs %d replicas with a PodDisruptionBudget %v, want its own 3 and one", got, f.pdb(t))
	}
}

// A conflict that shows up between the dry run and the write ends the write halfway: the
// Deployment is written and the PodDisruptionBudget is not. The Confirm fails, the record
// keeps the candidate, and the next Confirm writes the root whole and confirms.
func TestAConfirmationWrittenHalfwayIsWrittenWholeByTheNext(t *testing.T) {
	var armed, refused atomic.Bool
	f := sharedFixture(t, 2, faults{refuse: func(req *http.Request) error {
		if armed.Load() && req.Method != http.MethodGet && strings.Contains(req.URL.Path, "/poddisruptionbudgets") &&
			req.URL.Query().Get("dryRun") == "" && refused.CompareAndSwap(false, true) {
			return errors.New("the PodDisruptionBudget's write was refused after its dry run went")
		}
		return nil
	}})
	ctx := context.Background()
	f.confirmFirst(t)
	f.deliver(t, 2, scaledSnapshot(t, f.release.Namespace, 3, true))
	f.pass(t, "the pass of revision 2")
	// The candidate's own PodDisruptionBudget goes, so the Confirm has it to write again.
	if err := admin.Delete(ctx, &policyv1.PodDisruptionBudget{ObjectMeta: metav1.ObjectMeta{Namespace: f.release.Namespace, Name: celldelivery.InstanceName("web", workloadRoot)}}); err != nil {
		t.Fatal(err)
	}
	armed.Store(true)
	if err := f.applier.Confirm(ctx, read(t, f.key()), 2); err == nil || !refused.Load() {
		t.Fatalf("the Confirm whose write of the PodDisruptionBudget is refused: %v, refused %v; want its error", err, refused.Load())
	}
	if rec := f.record(t); rec.Confirmed != 1 || rec.Candidate != 2 {
		t.Fatalf("after the write halfway the record confirms %d with candidate %d, want 1 and 2", rec.Confirmed, rec.Candidate)
	}
	if got := f.replicas(t); got != 3 || f.pdb(t) {
		t.Fatalf("after the write halfway the shared root runs %d replicas with a PodDisruptionBudget %v, want revision 2's 3 and none yet", got, f.pdb(t))
	}
	if err := f.applier.Confirm(ctx, read(t, f.key()), 2); err != nil {
		t.Fatalf("confirm revision 2 again: %v", err)
	}
	if rec := f.record(t); rec.Confirmed != 2 || rec.Candidate != 0 {
		t.Fatalf("after the second Confirm the record confirms %d with candidate %d, want 2 and none", rec.Confirmed, rec.Candidate)
	}
	if got := f.replicas(t); got != 3 || !f.pdb(t) {
		t.Fatalf("after the second Confirm the shared root runs %d replicas with a PodDisruptionBudget %v, want revision 2's whole root", got, f.pdb(t))
	}
}

// A Confirm that ends after it wrote the deferred objects and before the record names the
// revision confirmed leaves the candidate on record with its objects. The next Confirm
// writes them again, which changes nothing, and confirms; an Abandon instead brings back
// the confirmed revision's values from its copy.
func TestAConfirmationThatEndsBeforeTheRecordConverges(t *testing.T) {
	for _, next := range []string{"confirm", "abandon"} {
		t.Run(next, func(t *testing.T) {
			var armed, written, crashed atomic.Bool
			var f *effectsFixture
			f = effectsFor(t, faults{
				snapshot: func(ns string) []byte { return scaledSnapshot(t, ns, 2, false) },
				refuse: func(req *http.Request) error {
					if armed.Load() && req.Method != http.MethodGet && strings.Contains(req.URL.Path, "/poddisruptionbudgets") && req.URL.Query().Get("dryRun") == "" {
						written.Store(true)
					}
					if written.Load() && f.isRecordWrite(req) && crashed.CompareAndSwap(false, true) {
						return errors.New("the operator stopped before the record was written")
					}
					return nil
				},
			})
			ctx := context.Background()
			f.confirmFirst(t)
			f.deliver(t, 2, scaledSnapshot(t, f.release.Namespace, 3, true))
			f.pass(t, "the pass of revision 2")
			// The Confirm writes the PodDisruptionBudget again, then stops before the record.
			if err := admin.Delete(ctx, &policyv1.PodDisruptionBudget{ObjectMeta: metav1.ObjectMeta{Namespace: f.release.Namespace, Name: celldelivery.InstanceName("web", workloadRoot)}}); err != nil {
				t.Fatal(err)
			}
			armed.Store(true)
			if err := f.applier.Confirm(ctx, read(t, f.key()), 2); err == nil || !crashed.Load() {
				t.Fatalf("the Confirm that stops before the record: %v, crashed %v; want its error", err, crashed.Load())
			}
			if rec := f.record(t); rec.Confirmed != 1 || rec.Candidate != 2 {
				t.Fatalf("after the stop the record confirms %d with candidate %d, want 1 and 2", rec.Confirmed, rec.Candidate)
			}
			if got := f.replicas(t); got != 3 || !f.pdb(t) {
				t.Fatalf("after the stop revision 2 runs %d replicas with a PodDisruptionBudget %v, want its own 3 and one", got, f.pdb(t))
			}
			generation := f.deployment(t).Generation
			switch next {
			case "confirm":
				if err := f.applier.Confirm(ctx, read(t, f.key()), 2); err != nil {
					t.Fatalf("confirm revision 2 again: %v", err)
				}
				if rec := f.record(t); rec.Confirmed != 2 || rec.Candidate != 0 {
					t.Fatalf("after the second Confirm the record confirms %d with candidate %d, want 2 and none", rec.Confirmed, rec.Candidate)
				}
				if got := f.deployment(t).Generation; got != generation || f.replicas(t) != 3 {
					t.Fatalf("the second Confirm moved the Deployment from generation %d to %d, %d replicas; want it unchanged at 3", generation, got, f.replicas(t))
				}
			case "abandon":
				// The PodDisruptionBudget only revision 2 has goes before the record drops it
				// (#1710). The core never abandons a revision it confirmed, so only a Confirm
				// that stopped reaches this state.
				if err := f.applier.Abandon(ctx, read(t, f.key()), 2); !errors.Is(err, releaseapply.ErrDependentsLeaving) {
					t.Fatalf("the first abandon of revision 2 = %v, want ErrDependentsLeaving", err)
				}
				if err := f.applier.Abandon(ctx, read(t, f.key()), 2); err != nil {
					t.Fatalf("abandon revision 2: %v", err)
				}
				if got := f.replicas(t); got != 2 || f.pdb(t) {
					t.Fatalf("after revision 2 is abandoned the workload runs %d replicas with a PodDisruptionBudget %v, want revision 1's 2 and none", got, f.pdb(t))
				}
				if rec := f.record(t); rec.Confirmed != 1 || rec.Candidate != 0 {
					t.Fatalf("after the abandon the record confirms %d with candidate %d, want 1 and none", rec.Confirmed, rec.Candidate)
				}
			}
		})
	}
}

// The delivery agent writes the next revision right after the outcome of the one it
// replaces, so the confirmation of a revision with objects on the shared root can come with a
// revision of another workload in the spec. Its pass prepares that revision beside the
// confirmed one: the confirmed revision's objects stay, since an abandon of the next revision
// restores nothing on a root it does not share.
func TestAConfirmationKeepsTheSharedRootWhenTheSpecMovedOn(t *testing.T) {
	f := sharedFixture(t, 2, faults{})
	ctx := context.Background()
	f.confirmFirst(t)
	f.deliver(t, 2, scaledSnapshot(t, f.release.Namespace, 3, true))
	f.pass(t, "the pass of revision 2")
	if got := f.replicas(t); got != 3 || !f.pdb(t) {
		t.Fatalf("before its confirmation revision 2 runs %d replicas with a PodDisruptionBudget %v, want its own 3 and one", got, f.pdb(t))
	}
	f.deliver(t, 3, scaledSnapshotOf(t, f.release.Namespace, strings.Repeat("f", 64), 7, false))
	if err := f.applier.Confirm(ctx, read(t, f.key()), 2); err != nil {
		t.Fatalf("confirm revision 2 with revision 3 in the spec: %v", err)
	}
	f.pass(t, "the first pass after the confirmation, of revision 3")
	if got := f.replicas(t); got != 3 || !f.pdb(t) {
		t.Fatalf("after its confirmation revision 2 runs %d replicas with a PodDisruptionBudget %v, want its own 3 and one", got, f.pdb(t))
	}
	// The caller may not know its Confirm went through: a new one, with revision 3 the
	// candidate now, changes nothing.
	if err := f.applier.Confirm(ctx, read(t, f.key()), 2); err != nil {
		t.Fatalf("confirm revision 2 again with revision 3 the candidate: %v", err)
	}
	if rec := f.record(t); rec.Confirmed != 2 || rec.Candidate != 3 {
		t.Fatalf("after the repeated Confirm the record confirms %d with candidate %d, want 2 and 3", rec.Confirmed, rec.Candidate)
	}
	if err := f.applier.Abandon(ctx, read(t, f.key()), 3); err != nil {
		t.Fatalf("abandon revision 3: %v", err)
	}
	if got := f.replicas(t); got != 3 || !f.pdb(t) {
		t.Fatalf("after revision 3 is abandoned revision 2 runs %d replicas with a PodDisruptionBudget %v, want its own 3 and one", got, f.pdb(t))
	}
}

// #1498: a candidate that stalls holds the record, so the next revision cannot be prepared.
// Once the candidate is given up, the next revision is prepared and its objects applied.
func TestAnAbandonedCandidateLetsTheNextRevisionPrepare(t *testing.T) {
	f := sharedFixture(t, 2, faults{})
	ctx := context.Background()
	f.confirmFirst(t)
	// Revision 2 adds a PodDisruptionBudget another owner holds: its pass stalls.
	foreign := &policyv1.PodDisruptionBudget{
		ObjectMeta: metav1.ObjectMeta{Namespace: f.release.Namespace, Name: "web-config-2", Labels: map[string]string{
			celldelivery.TenantIDLabel:       f.release.Spec.Identity.TenantID,
			celldelivery.ProjectIDLabel:      f.release.Spec.Identity.ProjectID,
			celldelivery.EnvironmentUIDLabel: f.release.Spec.Identity.EnvironmentUID,
		}},
		Spec: policyv1.PodDisruptionBudgetSpec{Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"a": "foreign"}}},
	}
	if err := admin.Create(ctx, foreign); err != nil {
		t.Fatal(err)
	}
	f.deliver(t, 2, snapshotWith(t, f.release.Namespace, strings.Repeat("f", 64), "web-config-2"))
	f.pass(t, "the pass of revision 2")
	if c := meta.FindStatusCondition(read(t, f.key()).Status.Conditions, loopruntimev1.TypeStalled); c == nil || c.Reason != releaseapply.ReasonObjectNotOwned {
		t.Fatalf("Stalled of revision 2 = %+v, want %s", c, releaseapply.ReasonObjectNotOwned)
	}

	f.deliver(t, 3, scaledSnapshot(t, f.release.Namespace, 4, false))
	if _, err := f.applier.Apply(ctx, read(t, f.key())); !errors.Is(err, roots.ErrPreparing) {
		t.Fatalf("the pass of revision 3 with revision 2 the candidate = %v, want ErrPreparing", err)
	}
	if err := f.applier.Abandon(ctx, read(t, f.key()), 2); err != nil {
		t.Fatalf("abandon revision 2: %v", err)
	}
	f.pass(t, "the pass of revision 3")
	if rec := f.record(t); rec.Candidate != 3 {
		t.Fatalf("record candidate %d after revision 2 is abandoned, want 3", rec.Candidate)
	}
	if got := f.replicas(t); got != 4 {
		t.Fatalf("revision 3 runs %d replicas, want 4", got)
	}
	// Revision 3 took the slot of revision 2, not the confirmed one: giving it up restores
	// revision 1's replicas.
	if err := f.applier.Abandon(ctx, read(t, f.key()), 3); err != nil {
		t.Fatalf("abandon revision 3: %v", err)
	}
	if got := f.replicas(t); got != 2 {
		t.Fatalf("after revision 3 is abandoned the workload runs %d replicas, want revision 1's 2", got)
	}
}

// The API server keeps a slot to about 512 KiB of snapshot, as the cell reads one
// (cellapi.MaxSnapshotBytes): the schema bounds the base64 text, so the first size it refuses
// is three bytes more, and the operator refuses the bytes between before it writes. Any bytes
// go in, those whose standard base64 holds a + or a / too, as a gzip snapshot does. The slot
// is written as the operator writes it, through the barrier; only the cell operator writes one.
func TestASnapshotSlotHoldsAtMostTheLargestSnapshot(t *testing.T) {
	f := sharedFixture(t, 2, faults{})
	ctx, env := context.Background(), releaseapply.Environment(f.release)
	f.pass(t, "the pass of revision 1")
	w := &barrier.Writer{Client: f.applier.Client, Dynamic: f.applier.Dynamic, Record: f.writes, Environment: env, Generation: f.applier.Generation}
	id := f.release.Spec.Identity
	for _, c := range []struct {
		name     string
		snapshot []byte
		ok       bool
	}{
		{"size-at-limit", []byte(strings.Repeat("x", cellapi.MaxSnapshotBytes)), true},
		{"size-above-limit", []byte(strings.Repeat("x", cellapi.MaxSnapshotBytes+3)), false},
		// Standard base64 "++//": URL-safe base64 refuses both characters.
		{"base64-plus-and-slash", []byte{0xfb, 0xef, 0xff}, true},
	} {
		s := &loopruntimev1.ReleaseSnapshot{
			ObjectMeta: metav1.ObjectMeta{Namespace: f.release.Namespace, Name: c.name, Labels: map[string]string{
				celldelivery.TenantIDLabel: id.TenantID, celldelivery.ProjectIDLabel: id.ProjectID, celldelivery.EnvironmentUIDLabel: env}},
			Spec: loopruntimev1.ReleaseSnapshotSpec{EnvironmentUID: env, Revision: 9, Snapshot: c.snapshot},
		}
		_, err := w.Create(ctx, s)
		if c.ok && err != nil {
			t.Fatalf("slot %s of %d bytes: %v", c.name, len(c.snapshot), err)
		}
		if !c.ok && !apierrors.IsInvalid(err) {
			t.Fatalf("slot %s of %d bytes = %v, want Invalid", c.name, len(c.snapshot), err)
		}
	}
	// That only the cell operator writes a slot is the admission policy's, which this API
	// server does not install: deliveryadmission's TestOnlyTheCellOperatorWritesAReleaseSnapshot.
}

// The slot's maxLength lets base64 of a snapshot one byte over MaxSnapshotBytes through, so
// the cell operator's own bound is what keeps it out of a slot: a snapshot of exactly
// MaxSnapshotBytes is kept, one byte more is refused before any slot is written.
func TestTheCellKeepsASnapshotOfAtMostMaxSnapshotBytes(t *testing.T) {
	f := sharedFixture(t, 2, faults{})
	ctx, env := context.Background(), releaseapply.Environment(f.release)
	f.pass(t, "the pass of revision 1")
	w := &barrier.Writer{Client: f.applier.Client, Dynamic: f.applier.Dynamic, Record: f.writes, Environment: env, Generation: f.applier.Generation}
	for _, c := range []struct {
		name     string
		revision int64
		size     int
		kept     bool
	}{
		{"one byte over the limit", 2, cellapi.MaxSnapshotBytes + 1, false},
		{"at the limit", 3, cellapi.MaxSnapshotBytes, true},
	} {
		release := read(t, f.key()).DeepCopy()
		release.Spec.Revision, release.Spec.Snapshot = c.revision, []byte(strings.Repeat("x", c.size))
		err := f.applier.KeepSnapshot(ctx, w, release, f.record(t))
		if c.kept && err != nil {
			t.Fatalf("%s: keep a snapshot of %d bytes: %v", c.name, c.size, err)
		}
		if !c.kept && !errors.Is(err, celldelivery.ErrSnapshotInvalid) {
			t.Fatalf("%s: keep a snapshot of %d bytes = %v, want ErrSnapshotInvalid", c.name, c.size, err)
		}
		var slots loopruntimev1.ReleaseSnapshotList
		if err := admin.List(ctx, &slots, client.InNamespace(f.release.Namespace)); err != nil {
			t.Fatal(err)
		}
		held := false
		for _, s := range slots.Items {
			held = held || (s.Spec.Revision == c.revision && len(s.Spec.Snapshot) == c.size)
		}
		if held != c.kept {
			t.Fatalf("%s: a slot holds the %d bytes of revision %d = %v, want %v", c.name, c.size, c.revision, held, c.kept)
		}
	}
}

func keys(m map[int64][]byte) []int64 {
	var out []int64
	for k := range m {
		out = append(out, k)
	}
	return out
}

func ptrTo[T any](v T) *T { return &v }

// A release holds its snapshot in the encoding it travelled in, and a slot keeps those very
// bytes: the restore of a candidate abandoned over a gzip snapshot reads the confirmed copy
// in gzip too.
func TestAnAbandonedCandidateIsRestoredFromAGzipCopy(t *testing.T) {
	gzipped := func(raw []byte) []byte {
		t.Helper()
		out, err := cellapi.EncodeSnapshotGzip(raw)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	f := effectsFor(t, faults{snapshot: func(ns string) []byte { return gzipped(scaledSnapshot(t, ns, 2, false)) }})
	f.confirmFirst(t)
	f.deliver(t, 2, gzipped(scaledSnapshot(t, f.release.Namespace, 5, false)))
	f.pass(t, "the pass of revision 2")
	if got := f.replicas(t); got != 5 {
		t.Fatalf("revision 2 runs %d replicas on the shared root, want 5", got)
	}
	if err := f.applier.Abandon(context.Background(), read(t, f.key()), 2); err != nil {
		t.Fatalf("abandon revision 2 over a gzip copy: %v", err)
	}
	if got := f.replicas(t); got != 2 {
		t.Fatalf("after revision 2 is abandoned the confirmed workload runs %d replicas, want revision 1's 2", got)
	}
}

// The restore writes the confirmed revision's objects back over the candidate's on the
// instance that serves. Another owner's PodDisruptionBudget in the way refuses the root by a
// dry run, before the Deployment goes back to the confirmed replicas without it.
func TestARestoreWhoseSharedObjectCannotBeWrittenWritesNothing(t *testing.T) {
	f := effectsFor(t, faults{snapshot: func(ns string) []byte { return scaledSnapshot(t, ns, 2, true) }})
	ctx := context.Background()
	f.confirmFirst(t)
	f.deliver(t, 2, scaledSnapshot(t, f.release.Namespace, 3, true))
	f.pass(t, "the pass of revision 2")
	if got := f.replicas(t); got != 3 {
		t.Fatalf("the pass of revision 2 left %d replicas, want 3", got)
	}
	name := celldelivery.InstanceName("web", workloadRoot)
	if err := admin.Delete(ctx, &policyv1.PodDisruptionBudget{ObjectMeta: metav1.ObjectMeta{Namespace: f.release.Namespace, Name: name}}); err != nil {
		t.Fatal(err)
	}
	foreign := &policyv1.PodDisruptionBudget{
		ObjectMeta: metav1.ObjectMeta{Namespace: f.release.Namespace, Name: name},
		Spec: policyv1.PodDisruptionBudgetSpec{MinAvailable: ptrTo(intstr.FromInt32(1)),
			Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": "other"}}},
	}
	if err := admin.Create(ctx, foreign); err != nil {
		t.Fatal(err)
	}
	err := f.applier.Abandon(ctx, read(t, f.key()), 2)
	if !errors.Is(err, releaseapply.ErrNotOwned) {
		t.Fatalf("abandon revision 2 over another owner's PodDisruptionBudget: %v, want %v", err, releaseapply.ErrNotOwned)
	}
	if got := f.replicas(t); got != 3 {
		t.Fatalf("the refused restore left %d replicas, want the candidate's 3: it wrote before the dry run refused", got)
	}
	if rec := f.record(t); rec.Confirmed != 1 || rec.Candidate != 2 {
		t.Fatalf("after the refused restore the record confirms %d with candidate %d, want 1 and 2", rec.Confirmed, rec.Candidate)
	}
}
