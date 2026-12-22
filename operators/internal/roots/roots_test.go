// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package roots_test

import (
	"context"
	"errors"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/getloopscale/loop-runtime/operators/internal/barrier"
	"github.com/getloopscale/loop-runtime/operators/internal/roots"
)

// A root of the confirmed revision is never retired.
func TestProtectedRootIsNeverRetired(t *testing.T) {
	env := environment(t, "protected")
	confirmed(t, env, 1, 1, component("srv", "a"), component("wrk", "x", "srv"))
	_, err := store().PlanRetire(context.Background(), env, 1, "srv-r1")
	refusedAs(t, err, roots.ErrProtected, env, "srv-r1", roots.StateRetained)
}

// Revision 0 means "none" in the record: confirming, preparing or abandoning it is refused,
// and the confirmed revision keeps its roots protected.
func TestRevisionZeroIsRefused(t *testing.T) {
	env := environment(t, "zero")
	ctx := context.Background()
	confirmed(t, env, 1, 1, component("srv", "a"))
	if err := store().Confirm(ctx, env, 1, 0); err == nil {
		t.Error("revision 0 was confirmed")
	}
	if err := store().Abandon(ctx, env, 1, 0); err == nil {
		t.Error("revision 0 was abandoned")
	}
	if _, _, err := store().Prepare(ctx, env, 1, 0, nil); err == nil {
		t.Error("revision 0 was prepared")
	}
	_, err := store().PlanRetire(ctx, env, 1, "srv-r1")
	refusedAs(t, err, roots.ErrProtected, env, "srv-r1", roots.StateRetained)
}

// The roots of revision 1 are unprotected once revision 2 is confirmed. The leader of
// generation 1 decides to retire srv-r1; generation 2 takes over and prepares revision 3,
// which reuses srv-r1. The old leader's commit is refused: it was decided on a record that no
// longer exists.
func TestStaleLeaderRetirementIsRefused(t *testing.T) {
	env := environment(t, "leader")
	ctx := context.Background()
	confirmed(t, env, 1, 1, component("srv", "a"), component("wrk", "x", "srv"))
	confirmed(t, env, 1, 2, component("srv", "b"), component("wrk", "y", "srv"))
	stale, err := store().PlanRetire(ctx, env, 1, "srv-r1")
	if err != nil {
		t.Fatal(err)
	}
	if err := writes().Advance(ctx, env, 2); err != nil {
		t.Fatal(err)
	}
	snapshot := revision(t, env, 2, 3, component("srv", "a"), component("wrk", "z", "srv"))
	if snapshot["srv"] != "srv-r1" {
		t.Fatalf("revision 3 should reuse srv-r1, snapshot %v", snapshot)
	}
	err = store().CommitRetire(ctx, stale)
	refusedAs(t, err, roots.ErrStaleDecision, env, "srv-r1", roots.StateRetained)
	r, err := store().Get(ctx, env)
	if err != nil {
		t.Fatal(err)
	}
	if b, err := writes().Get(ctx, env); err != nil || b.Generation != 2 || r.Candidate != 3 {
		t.Fatalf("the record lost the takeover or the candidate: generation %d, candidate %d (%v)", b.Generation, r.Candidate, err)
	}
	if _, err := store().PlanRetire(ctx, env, 1, "wrk-r1"); !errors.Is(err, roots.ErrStaleLeader) {
		t.Fatalf("the old leader planned again: %v", err)
	}
}

// A write to the environment is admitted at the barrier between a retirement's decision and
// its commit: the commit is refused, because the barrier and the roots share one record.
func TestAdmissionBetweenPlanAndCommitRefusesTheRetirement(t *testing.T) {
	env := environment(t, "admitted")
	ctx := context.Background()
	confirmed(t, env, 1, 1, component("srv", "a"))
	confirmed(t, env, 1, 2, component("srv", "b"))
	p, err := store().PlanRetire(ctx, env, 1, "srv-r1")
	if err != nil {
		t.Fatal(err)
	}
	if err := writes().Admit(ctx, env, pendingUpdate(t, env, "srv-r1")); err != nil {
		t.Fatal(err)
	}
	err = store().CommitRetire(ctx, p)
	refusedAs(t, err, roots.ErrStaleDecision, env, "srv-r1", roots.StateRetained)
}

// Revision 2 is abandoned and its server retired. Revision 3 has the same content as
// revision 2: it never reuses the retiring server, nor the worker of revision 2, which is
// Retained but references the retiring server. Revision 4 has the content of revision 1,
// whose roots are all Retained: it reuses them.
func TestReuseRequiresWholeClosureRetained(t *testing.T) {
	env := environment(t, "reuse")
	ctx := context.Background()
	confirmed(t, env, 1, 1, component("srv", "a"), component("wrk", "x", "srv"))
	revision(t, env, 1, 2, component("srv", "b"), component("wrk", "y", "srv"))
	if err := store().Abandon(ctx, env, 1, 2); err != nil {
		t.Fatal(err)
	}
	retire(t, env, 1, "srv-r2")
	if st := state(t, env, "wrk-r2"); st != roots.StateRetained {
		t.Fatalf("wrk-r2 is %s", st)
	}
	snapshot := confirmed(t, env, 1, 3, component("srv", "b"), component("wrk", "y", "srv"))
	if snapshot["srv"] != "srv-r3" || snapshot["wrk"] != "wrk-r3" {
		t.Fatalf("revision 3 reused a root whose closure is not all Retained: %v", snapshot)
	}
	snapshot = confirmed(t, env, 1, 4, component("srv", "a"), component("wrk", "x", "srv"))
	if snapshot["srv"] != "srv-r1" || snapshot["wrk"] != "wrk-r1" {
		t.Fatalf("revision 4 did not reuse the Retained roots of revision 1: %v", snapshot)
	}
}

// The gateway of revision 1 uses wrk-r1, which uses srv-r1. Once srv-r1 retires, a revision
// with the content of that gateway gets a gateway of its own: what makes a root reusable is
// the whole chain under it.
func TestReuseFollowsTheWholeChain(t *testing.T) {
	env := environment(t, "chain")
	confirmed(t, env, 1, 1, component("srv", "a"), component("wrk", "x", "srv"), component("gw", "g", "wrk"))
	confirmed(t, env, 1, 2, component("srv", "b"), component("wrk", "y", "srv"), component("gw", "h", "wrk"))
	retire(t, env, 1, "srv-r1")
	snapshot := confirmed(t, env, 1, 3, component("srv", "c"), component("wrk", "z", "srv"), component("gw", "g", "wrk"))
	if snapshot["gw"] != "gw-r3" {
		t.Fatalf("revision 3 reused a gateway whose chain reaches a retiring root: %v", snapshot)
	}
}

// Revision 3 is prepared and abandoned before revision 2 arrives with the same content:
// revision 2 never takes a root made for a later revision.
func TestReuseNeedsAnEarlierRevision(t *testing.T) {
	env := environment(t, "earlier")
	ctx := context.Background()
	confirmed(t, env, 1, 1, component("srv", "a"))
	revision(t, env, 1, 3, component("srv", "b"))
	if err := store().Abandon(ctx, env, 1, 3); err != nil {
		t.Fatal(err)
	}
	if snapshot := revision(t, env, 1, 2, component("srv", "b")); snapshot["srv"] != "srv-r2" {
		t.Fatalf("revision 2 reused a root of revision 3: %v", snapshot)
	}
}

// Revision 2 reuses the gateway of revision 1, which uses wrk-r1, which uses srv-r1. Both
// stay protected while revision 2 is confirmed, however far down the chain.
func TestRootReferencedByAProtectedRootIsProtected(t *testing.T) {
	env := environment(t, "closure")
	ctx := context.Background()
	confirmed(t, env, 1, 1, component("srv", "a"), component("wrk", "x", "srv"), component("gw", "g", "wrk"))
	snapshot := confirmed(t, env, 1, 2, component("srv", "b"), component("wrk", "y", "srv"), component("gw", "g", "wrk"))
	if snapshot["gw"] != "gw-r1" {
		t.Fatalf("revision 2 should reuse gw-r1: %v", snapshot)
	}
	for _, name := range []string{"wrk-r1", "srv-r1"} {
		_, err := store().PlanRetire(ctx, env, 1, name)
		refusedAs(t, err, roots.ErrProtected, env, name, roots.StateRetained)
	}
}

// A root with a write pending at the barrier is not retired until the write ends.
func TestRetirementWaitsForPendingWrites(t *testing.T) {
	env := environment(t, "pending")
	ctx := context.Background()
	confirmed(t, env, 1, 1, component("srv", "a"))
	confirmed(t, env, 1, 2, component("srv", "b"))
	a := pendingUpdate(t, env, "srv-r1")
	if err := writes().Admit(ctx, env, a); err != nil {
		t.Fatal(err)
	}
	_, err := store().PlanRetire(ctx, env, 1, "srv-r1")
	refusedAs(t, err, roots.ErrNotRetirable, env, "srv-r1", roots.StateRetained)
	ev, ok := barrier.FromAnswer(a.ID, nil)
	if !ok {
		t.Fatal("a 2xx answer is not evidence")
	}
	if err := writes().Resolve(ctx, env, ev); err != nil {
		t.Fatal(err)
	}
	retire(t, env, 1, "srv-r1")
}

// srv-r1 is retiring when another object of the same name replaces it. The deletion takes the
// root for gone and leaves the other object alone.
func TestDeleteHonorsTheIdentityThatWasRead(t *testing.T) {
	env := environment(t, "identity")
	ctx := context.Background()
	confirmed(t, env, 1, 1, component("srv", "a"))
	confirmed(t, env, 1, 2, component("srv", "b"))
	retire(t, env, 1, "srv-r1")
	if err := admin.Delete(ctx, object(t, env, "srv-r1")); err != nil {
		t.Fatal(err)
	}
	other := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: env, Name: "srv-r1"}}
	if err := admin.Create(ctx, other); err != nil {
		t.Fatal(err)
	}
	st, err := deleter().Delete(ctx, env, "srv-r1")
	if err != nil {
		t.Fatal(err)
	}
	if st != roots.StateGone {
		t.Fatalf("srv-r1 is %s", st)
	}
	if got := object(t, env, "srv-r1"); got == nil || got.UID != other.UID {
		t.Fatalf("the object that replaced srv-r1 was deleted: %v", got)
	}
}

// The root object changes between the read and the DELETE: the DELETE is refused and the
// object stays. The next call reads it again and deletes it.
func TestDeleteIsConditionalOnTheVersionRead(t *testing.T) {
	env := environment(t, "version")
	ctx := context.Background()
	confirmed(t, env, 1, 1, component("srv", "a"))
	confirmed(t, env, 1, 2, component("srv", "b"))
	retire(t, env, 1, "srv-r1")
	once := false
	d := deleter()
	d.Dynamic = hookedDynamic{dyn, func() {
		if once {
			return
		}
		once = true
		cm := object(t, env, "srv-r1")
		cm.Data = map[string]string{"changed": "after the read"}
		if err := admin.Update(ctx, cm); err != nil {
			t.Error(err)
		}
	}}
	st, err := d.Delete(ctx, env, "srv-r1")
	if !errors.Is(err, roots.ErrChanged) {
		t.Fatalf("the DELETE after the change was not refused: state %s, %v", st, err)
	}
	if cm := object(t, env, "srv-r1"); cm == nil || cm.DeletionTimestamp != nil {
		t.Fatalf("srv-r1 was deleted although it changed after the read: %v", cm)
	}
	if st, err := d.Delete(ctx, env, "srv-r1"); err != nil || st != roots.StateTerminating {
		t.Fatalf("the second deletion: state %s, %v", st, err)
	}
}

// The root's version stops being served while it retires: its object may still exist through
// the other version, so the 404 of the listing is not absence.
func TestUnservedVersionIsNotAbsence(t *testing.T) {
	env := environment(t, "unserved")
	ctx := context.Background()
	gadget := func(content string) roots.Component {
		return roots.Component{Name: "srv", Content: content, GVR: gadgetsV2}
	}
	confirmed(t, env, 1, 1, gadget("a"))
	confirmed(t, env, 1, 2, gadget("b"))
	retire(t, env, 1, "srv-r1")
	serveGadgets(t, "v2", false)
	t.Cleanup(func() { serveGadgets(t, "v2", true) })
	st, err := deleter().Delete(ctx, env, "srv-r1")
	if !errors.Is(err, roots.ErrUnknown) || st != roots.StateRetiring {
		t.Fatalf("an unserved version counted as absence: state %s, %v", st, err)
	}
	if got := state(t, env, "srv-r1"); got != roots.StateRetiring {
		t.Fatalf("srv-r1 is %s", got)
	}
}

// The root of revision 2 was created, but the operator stopped before its UID reached the
// record; revision 2 is abandoned and the root retired. Its deletion waits for the UID, and
// Ready records it on the retiring root.
func TestUnknownIdentityIsRecoveredBeforeDeletion(t *testing.T) {
	env := environment(t, "unknown")
	ctx := context.Background()
	confirmed(t, env, 1, 1, component("srv", "a"))
	_, fresh, err := store().Prepare(ctx, env, 1, 2, []roots.Component{component("srv", "b")})
	if err != nil {
		t.Fatal(err)
	}
	uid := create(t, env, fresh[0])
	if err := store().Abandon(ctx, env, 1, 2); err != nil {
		t.Fatal(err)
	}
	retire(t, env, 1, "srv-r2")
	st, err := deleter().Delete(ctx, env, "srv-r2")
	if !errors.Is(err, roots.ErrUnknown) {
		t.Fatalf("a root without a UID was deleted: state %s, %v", st, err)
	}
	if cm := object(t, env, "srv-r2"); cm == nil || cm.DeletionTimestamp != nil {
		t.Fatalf("srv-r2 was deleted by name: %v", cm)
	}
	if err := store().Ready(ctx, env, "srv-r2", uid); err != nil {
		t.Fatalf("the UID of the retiring root: %v", err)
	}
	if st, err := deleter().Delete(ctx, env, "srv-r2"); err != nil || st != roots.StateTerminating {
		t.Fatalf("the deletion with the UID: state %s, %v", st, err)
	}
}

// The root is deleted in the foreground and stays Terminating while its object has a
// dependent. When the object is gone but a dependent the garbage collector did not see is
// still there, the root stays Terminating; it is Gone only once nothing names it as owner.
func TestRootIsGoneOnlyAfterItsDependents(t *testing.T) {
	env := environment(t, "foreground")
	ctx := context.Background()
	confirmed(t, env, 1, 1, component("srv", "a"))
	confirmed(t, env, 1, 2, component("srv", "b"))
	retire(t, env, 1, "srv-r1")
	root := object(t, env, "srv-r1")
	block := true
	dependent := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: env, Name: "srv-r1-secret",
		OwnerReferences: []metav1.OwnerReference{{APIVersion: "v1", Kind: "ConfigMap", Name: root.Name, UID: root.UID, BlockOwnerDeletion: &block}}}}
	if err := admin.Create(ctx, dependent); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		st, err := deleter().Delete(ctx, env, "srv-r1")
		if err != nil {
			t.Fatal(err)
		}
		if st != roots.StateTerminating {
			t.Fatalf("srv-r1 is %s with its dependent still there", st)
		}
		if cm := object(t, env, "srv-r1"); cm == nil || cm.DeletionTimestamp == nil || !hasFinalizer(cm, metav1.FinalizerDeleteDependents) {
			t.Fatalf("srv-r1 was not deleted in the foreground: %+v", cm)
		}
	}
	// The root object goes while the dependent stays, as when the garbage collector's cache
	// missed it.
	cm := object(t, env, "srv-r1")
	if err := admin.Patch(ctx, cm, client.RawPatch(types.MergePatchType, []byte(`{"metadata":{"finalizers":null}}`))); err != nil {
		t.Fatal(err)
	}
	if st, err := deleter().Delete(ctx, env, "srv-r1"); err != nil || st != roots.StateTerminating {
		t.Fatalf("srv-r1 with its object gone and a dependent left: state %s, %v", st, err)
	}
	if err := admin.Delete(ctx, dependent); err != nil {
		t.Fatal(err)
	}
	if st, err := deleter().Delete(ctx, env, "srv-r1"); err != nil || st != roots.StateGone {
		t.Fatalf("srv-r1 after its dependent: state %s, %v", st, err)
	}
}

// pendingUpdate is an update of a root's object, as the barrier would admit it.
func pendingUpdate(t *testing.T, env, name string) barrier.Attempt {
	t.Helper()
	cm := object(t, env, name)
	return barrier.Attempt{ID: "update-" + name, Writer: "operator", Verb: barrier.VerbUpdate, Version: "v1", Resource: "configmaps",
		Namespace: env, Name: name, Generation: 1, UID: cm.UID, ResourceVersion: cm.ResourceVersion}
}

func hasFinalizer(cm *corev1.ConfigMap, f string) bool {
	for _, x := range cm.Finalizers {
		if x == f {
			return true
		}
	}
	return false
}
