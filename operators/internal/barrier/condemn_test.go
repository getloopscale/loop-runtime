// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package barrier_test

import (
	"context"
	"errors"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/getloopscale/loop-runtime/operators/internal/barrier"
)

// The fenced DELETE of a root's dependent (#1710): the UID goes on record by a decision fenced
// on the generation, the DELETE follows on the read the owner was checked on, and no apply keeps
// a condemned UID.

// owner creates a ConfigMap that stands for the root a dependent hangs from. envtest runs no
// garbage collector, so a dependent stays whatever happens to it.
func owner(t *testing.T, env, name string) types.UID {
	t.Helper()
	cm := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: env, Name: name}}
	if err := admin.Create(context.Background(), cm); err != nil {
		t.Fatal(err)
	}
	return cm.UID
}

// dependent creates, through the barrier, a ConfigMap whose controller owner is ownerUID, with
// the finalizers given, and returns it as the API server stored it.
func dependent(t *testing.T, w *barrier.Writer, env, name string, ownerUID types.UID, finalizers ...string) *unstructured.Unstructured {
	t.Helper()
	ctx := context.Background()
	obj := desired(env, name, map[string]any{"a": "1"})
	obj.SetOwnerReferences([]metav1.OwnerReference{{APIVersion: "v1", Kind: "ConfigMap", Name: "root", UID: ownerUID, Controller: ptr.To(true)}})
	obj.SetFinalizers(finalizers)
	if _, err := w.Apply(ctx, obj, stableManager); err != nil {
		t.Fatal(err)
	}
	return liveConfigMap(t, env, name)
}

func condemned(t *testing.T, env string) map[types.UID]barrier.Condemned {
	t.Helper()
	return record(t, env).Condemned
}

// A DELETE of a dependent removes it, and its UID leaves the record once a listing proved it gone.
func TestDeleteRemovesADependentAndClearsItsUID(t *testing.T) {
	env := environment(t, "delete-dependent")
	w := writer(t, env)
	root := owner(t, env, "root")
	live := dependent(t, w, env, "dep", root)
	gone, err := w.Delete(context.Background(), live, root)
	if err != nil || !gone {
		t.Fatalf("delete of a dependent: gone %v, %v; want gone and no error", gone, err)
	}
	if exists(t, env, "dep") {
		t.Fatal("the dependent is still there")
	}
	if c := condemned(t, env); len(c) != 0 {
		t.Fatalf("condemned %v, want the UID cleared once proved gone", c)
	}
}

// A leader whose generation is no longer the current one condemns nothing and sends no DELETE:
// a newer leader may have decided to keep the object.
func TestDeleteOfAnOlderGenerationSendsNothing(t *testing.T) {
	env := environment(t, "delete-stale-generation")
	ctx := context.Background()
	w := writer(t, env)
	root := owner(t, env, "root")
	live := dependent(t, w, env, "dep", root)
	if err := adminStore().Advance(ctx, env, 2); err != nil {
		t.Fatal(err)
	}
	gone, err := w.Delete(ctx, live, root)
	if !errors.Is(err, barrier.ErrStaleGeneration) || gone {
		t.Fatalf("delete by generation 1 under generation 2: gone %v, %v; want ErrStaleGeneration", gone, err)
	}
	if !exists(t, env, "dep") {
		t.Fatal("a stale leader deleted the dependent")
	}
	if c := condemned(t, env); len(c) != 0 {
		t.Fatalf("condemned %v, want nothing on record", c)
	}
}

// An apply refuses an object whose UID is condemned, even one that would store nothing: its
// DELETE may land at any time, and a revision kept on it would lose it.
func TestApplyKeepsNoCondemnedObject(t *testing.T) {
	env := environment(t, "apply-condemned")
	ctx := context.Background()
	w := writer(t, env)
	root := owner(t, env, "root")
	live := dependent(t, w, env, "dep", root)
	if err := adminStore().Condemn(ctx, env, 1, condemnation(env, live, root)); err != nil {
		t.Fatal(err)
	}
	same := desired(env, "dep", map[string]any{"a": "1"})
	same.SetOwnerReferences(live.GetOwnerReferences())
	if id, err := w.Apply(ctx, same, stableManager); !errors.Is(err, barrier.ErrCondemned) || id != "" {
		t.Fatalf("apply of a condemned object that changes nothing: attempt %q, %v; want ErrCondemned and no attempt", id, err)
	}
	changed := desired(env, "dep", map[string]any{"a": "2"})
	changed.SetOwnerReferences(live.GetOwnerReferences())
	if id, err := w.Apply(ctx, changed, stableManager); !errors.Is(err, barrier.ErrCondemned) || id != "" {
		t.Fatalf("apply of a condemned object that changes it: attempt %q, %v; want ErrCondemned and no attempt", id, err)
	}
}

// The old leader condemns a dependent and stops before its DELETE. The new one finds the UID on
// record, cannot keep the object, finishes its deletion and only then creates it again.
func TestANewLeaderFinishesTheDeletionAnOldOneCondemned(t *testing.T) {
	env := environment(t, "delete-takeover")
	ctx := context.Background()
	old := writer(t, env)
	root := owner(t, env, "root")
	live := dependent(t, old, env, "dep", root)
	if err := old.Record.Condemn(ctx, env, old.Generation, condemnation(env, live, root)); err != nil {
		t.Fatal(err)
	}
	if err := adminStore().Advance(ctx, env, 2); err != nil {
		t.Fatal(err)
	}
	next := writer(t, env)
	next.Generation = 2
	again := desired(env, "dep", map[string]any{"a": "1"})
	again.SetOwnerReferences(live.GetOwnerReferences())
	if _, err := next.Apply(ctx, again, stableManager); !errors.Is(err, barrier.ErrCondemned) {
		t.Fatalf("the new leader's apply of the condemned object: %v, want ErrCondemned", err)
	}
	left, err := next.FinishCondemned(ctx)
	if err != nil || len(left) != 0 {
		t.Fatalf("finish: left %v, %v; want the deletion ended", left, err)
	}
	if exists(t, env, "dep") || len(condemned(t, env)) != 0 {
		t.Fatalf("after the finish: exists %v, condemned %v; want gone and cleared", exists(t, env, "dep"), condemned(t, env))
	}
	if _, err := next.Apply(ctx, again, stableManager); err != nil {
		t.Fatalf("the new leader creates the object again: %v", err)
	}
	if now := liveConfigMap(t, env, "dep"); now.GetUID() == live.GetUID() {
		t.Fatal("the object created again holds the condemned UID")
	}
}

// A DELETE is refused for an object that does not name the owner as its controller: the barrier
// deletes only a root's dependents, and condemns nothing else.
func TestDeleteRefusesAnObjectAnotherOwnerControls(t *testing.T) {
	env := environment(t, "delete-foreign")
	w := writer(t, env)
	root := owner(t, env, "root")
	other := owner(t, env, "other")
	live := dependent(t, w, env, "dep", other)
	gone, err := w.Delete(context.Background(), live, root)
	if !errors.Is(err, barrier.ErrNotDependent) || gone {
		t.Fatalf("delete of another owner's object: gone %v, %v; want ErrNotDependent", gone, err)
	}
	if !exists(t, env, "dep") || len(condemned(t, env)) != 0 {
		t.Fatalf("exists %v, condemned %v; want the object kept and nothing on record", exists(t, env, "dep"), condemned(t, env))
	}
}

// The DELETE is conditional on the read the owner was checked on: an object that moved to
// another owner after that read is not removed, neither by the DELETE nor by its retry.
func TestDeleteIsConditionalOnTheReadItChecked(t *testing.T) {
	env := environment(t, "delete-stale-read")
	ctx := context.Background()
	w := writer(t, env)
	root := owner(t, env, "root")
	other := owner(t, env, "other")
	read := dependent(t, w, env, "dep", root)
	moved := read.DeepCopy()
	moved.SetOwnerReferences([]metav1.OwnerReference{{APIVersion: "v1", Kind: "ConfigMap", Name: "other", UID: other, Controller: ptr.To(true)}})
	if err := admin.Update(ctx, moved); err != nil {
		t.Fatal(err)
	}
	gone, err := w.Delete(ctx, read, root)
	if !errors.Is(err, barrier.ErrNotDependent) || gone {
		t.Fatalf("delete on a read the object moved from: gone %v, %v; want ErrNotDependent on the next read", gone, err)
	}
	if !exists(t, env, "dep") {
		t.Fatal("a DELETE on a stale read removed an object another owner now controls")
	}
}

// A condemned object another actor takes over is released from the record: the DELETE of the
// read before cannot land on its resourceVersion, no apply keeps it, and a condemnation that
// waited for it would hold every write of the environment for good.
func TestACondemnedObjectAnotherOwnerTookIsReleased(t *testing.T) {
	env := environment(t, "condemned-taken")
	ctx := context.Background()
	w := writer(t, env)
	root := owner(t, env, "root")
	other := owner(t, env, "other")
	live := dependent(t, w, env, "dep", root)
	if err := adminStore().Condemn(ctx, env, 1, condemnation(env, live, root)); err != nil {
		t.Fatal(err)
	}
	taken := liveConfigMap(t, env, "dep")
	taken.SetOwnerReferences([]metav1.OwnerReference{{APIVersion: "v1", Kind: "ConfigMap", Name: "other", UID: other, Controller: ptr.To(true)}})
	if err := admin.Update(ctx, taken); err != nil {
		t.Fatal(err)
	}
	left, err := w.FinishCondemned(ctx)
	if err != nil || len(left) != 0 {
		t.Fatalf("finish of a condemned object another owner took: left %v, %v; want it released", left, err)
	}
	if c := condemned(t, env); len(c) != 0 {
		t.Fatalf("condemned %v, want the taken object released", c)
	}
	if !exists(t, env, "dep") {
		t.Fatal("the finish deleted an object another owner controls")
	}
}

// A condemnation goes on record only while the environment is open, and only for an object in
// one of its namespaces.
func TestACondemnationNeedsAnOpenRecordAndItsNamespace(t *testing.T) {
	env := environment(t, "condemn-closed")
	ctx := context.Background()
	w := writer(t, env)
	root := owner(t, env, "root")
	live := dependent(t, w, env, "dep", root)
	outside := condemnation(env, live, root)
	outside.Namespace = "default"
	if err := adminStore().Condemn(ctx, env, 1, outside); !errors.Is(err, barrier.ErrOutsideEnvironment) {
		t.Fatalf("condemnation outside the environment's namespaces: %v, want ErrOutsideEnvironment", err)
	}
	if err := adminStore().Close(ctx, env); err != nil {
		t.Fatal(err)
	}
	if err := adminStore().Condemn(ctx, env, 1, condemnation(env, live, root)); !errors.Is(err, barrier.ErrClosed) {
		t.Fatalf("condemnation on a closing record: %v, want ErrClosed", err)
	}
	if c := condemned(t, env); len(c) != 0 {
		t.Fatalf("condemned %v, want nothing on record", c)
	}
}

// The UID leaves the record only once a listing proves it gone: an object kept by a finalizer
// stays condemned, and the finish after the finalizer went clears it.
func TestACondemnedUIDLeavesTheRecordOnlyOnceGone(t *testing.T) {
	env := environment(t, "delete-terminating")
	ctx := context.Background()
	w := writer(t, env)
	root := owner(t, env, "root")
	live := dependent(t, w, env, "dep", root, "barrier-test.runtime.getloopscale.com/keep")
	gone, err := w.Delete(ctx, live, root)
	if err != nil || gone {
		t.Fatalf("delete of an object a finalizer keeps: gone %v, %v; want not gone yet", gone, err)
	}
	if _, ok := condemned(t, env)[live.GetUID()]; !ok {
		t.Fatal("the UID left the record while the object is still there")
	}
	if left, err := w.FinishCondemned(ctx); err != nil || len(left) != 1 {
		t.Fatalf("finish while terminating: left %v, %v; want the object still there", left, err)
	}
	kept := liveConfigMap(t, env, "dep")
	kept.SetFinalizers(nil)
	if err := admin.Update(ctx, kept); err != nil {
		t.Fatal(err)
	}
	if left, err := w.FinishCondemned(ctx); err != nil || len(left) != 0 {
		t.Fatalf("finish once the finalizer went: left %v, %v; want none", left, err)
	}
	if len(condemned(t, env)) != 0 {
		t.Fatalf("condemned %v, want the UID cleared", condemned(t, env))
	}
}

func condemnation(env string, live *unstructured.Unstructured, root types.UID) barrier.Condemned {
	return barrier.Condemned{Version: "v1", Resource: "configmaps", Namespace: env, Name: live.GetName(), UID: live.GetUID(), Owner: root}
}

// A leader of an operator from before condemnations (a rollback) leads between two that know
// them. It refuses no apply of a condemned UID and finishes no deletion, so it may have kept
// the object a revision of its own declares; it leaves the condemned keys as they were, as
// keys it does not know. The next leader that knows them releases them instead of finishing
// their deletions: a prune that still finds the object undeclared condemns it again, on a
// decision of its own.
func TestALeaderAfterARollbackReleasesTheCondemnationsItCannotTrust(t *testing.T) {
	env := environment(t, "condemned-rollback")
	ctx := context.Background()
	w := writer(t, env)
	root := owner(t, env, "root")
	live := dependent(t, w, env, "dep", root)
	if err := adminStore().Condemn(ctx, env, 1, condemnation(env, live, root)); err != nil {
		t.Fatal(err)
	}
	// The older operator takes over: it writes its generation and keeps every key it does not
	// know as it is.
	cm := &corev1.ConfigMap{}
	if err := admin.Get(ctx, client.ObjectKey{Namespace: platformNamespace, Name: barrier.Name(env)}, cm); err != nil {
		t.Fatal(err)
	}
	cm.Data["generation"] = "2"
	if err := admin.Update(ctx, cm); err != nil {
		t.Fatal(err)
	}
	// The operator that knows condemnations comes back as generation 3.
	if err := adminStore().Advance(ctx, env, 3); err != nil {
		t.Fatal(err)
	}
	w.Generation = 3
	left, err := w.FinishCondemned(ctx)
	if err != nil || len(left) != 0 {
		t.Fatalf("finish after a rollback: left %v, %v; want nothing left", left, err)
	}
	if !exists(t, env, "dep") {
		t.Fatal("the leader after the rollback deleted an object the older operator may have kept for its revision")
	}
	if c := condemned(t, env); len(c) != 0 {
		t.Fatalf("condemned %v, want the condemnations of before the rollback released", c)
	}
}

// A leader that takes over from one that knows condemnations finishes them: only a leader
// that ignores them makes them untrustworthy.
func TestALeaderAfterAnotherThatKnowsCondemnationsFinishesThem(t *testing.T) {
	env := environment(t, "condemned-takeover")
	ctx := context.Background()
	w := writer(t, env)
	root := owner(t, env, "root")
	live := dependent(t, w, env, "dep", root)
	if err := adminStore().Condemn(ctx, env, 1, condemnation(env, live, root)); err != nil {
		t.Fatal(err)
	}
	if err := adminStore().Advance(ctx, env, 2); err != nil {
		t.Fatal(err)
	}
	if err := adminStore().Advance(ctx, env, 3); err != nil {
		t.Fatal(err)
	}
	w.Generation = 3
	if left, err := w.FinishCondemned(ctx); err != nil || len(left) != 0 {
		t.Fatalf("finish after two takeovers: left %v, %v; want nothing left", left, err)
	}
	if exists(t, env, "dep") {
		t.Fatal("the condemned object is still there after two leaders that know condemnations")
	}
}

// A leader whose generation is no longer the current one finishes no condemnation: the leader
// after it may be an operator from before condemnations that kept the object.
func TestAStaleLeaderFinishesNoCondemnation(t *testing.T) {
	env := environment(t, "condemned-stale-finish")
	ctx := context.Background()
	w := writer(t, env)
	root := owner(t, env, "root")
	live := dependent(t, w, env, "dep", root)
	if err := adminStore().Condemn(ctx, env, 1, condemnation(env, live, root)); err != nil {
		t.Fatal(err)
	}
	if err := adminStore().Advance(ctx, env, 2); err != nil {
		t.Fatal(err)
	}
	if left, err := w.FinishCondemned(ctx); !errors.Is(err, barrier.ErrStaleGeneration) || len(left) != 0 {
		t.Fatalf("finish by generation 1 under generation 2: left %v, %v; want ErrStaleGeneration", left, err)
	}
	if !exists(t, env, "dep") {
		t.Fatal("a stale leader deleted a condemned object")
	}
}

// A deletion already under way when an operator from before condemnations took over is still
// waited for by the leader after it: the condemnation stays, untrusted, until the object is
// gone, and no apply keeps the object meanwhile.
func TestALeaderAfterARollbackWaitsForADeletionUnderWay(t *testing.T) {
	env := environment(t, "condemned-rollback-terminating")
	ctx := context.Background()
	w := writer(t, env)
	root := owner(t, env, "root")
	live := dependent(t, w, env, "dep", root, "barrier-test.runtime.getloopscale.com/keep")
	if gone, err := w.Delete(ctx, live, root); err != nil || gone {
		t.Fatalf("delete of an object a finalizer keeps: gone %v, %v; want not gone yet", gone, err)
	}
	cm := &corev1.ConfigMap{}
	if err := admin.Get(ctx, client.ObjectKey{Namespace: platformNamespace, Name: barrier.Name(env)}, cm); err != nil {
		t.Fatal(err)
	}
	cm.Data["generation"] = "2"
	if err := admin.Update(ctx, cm); err != nil {
		t.Fatal(err)
	}
	if err := adminStore().Advance(ctx, env, 3); err != nil {
		t.Fatal(err)
	}
	w.Generation = 3
	if left, err := w.FinishCondemned(ctx); err != nil || len(left) != 1 {
		t.Fatalf("finish after a rollback while the object terminates: left %v, %v; want it waited for", left, err)
	}
	again := desired(env, "dep", map[string]any{"a": "1"})
	again.SetOwnerReferences(live.GetOwnerReferences())
	if _, err := w.Apply(ctx, again, stableManager); !errors.Is(err, barrier.ErrCondemned) {
		t.Fatalf("apply of the terminating object after the rollback: %v, want ErrCondemned", err)
	}
	kept := liveConfigMap(t, env, "dep")
	kept.SetFinalizers(nil)
	if err := admin.Update(ctx, kept); err != nil {
		t.Fatal(err)
	}
	if left, err := w.FinishCondemned(ctx); err != nil || len(left) != 0 {
		t.Fatalf("finish once the object is gone: left %v, %v; want none", left, err)
	}
	if c := condemned(t, env); len(c) != 0 {
		t.Fatalf("condemned %v, want the UID cleared once gone", c)
	}
}
