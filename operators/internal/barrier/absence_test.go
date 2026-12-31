// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package barrier_test

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/getloopscale/loop-runtime/operators/internal/barrier"
)

// closedAndEmpty closes an environment and deletes its empty namespace.
func closedAndEmpty(t *testing.T, prefix string) string {
	t.Helper()
	env := environment(t, prefix)
	ctx := context.Background()
	if err := adminStore().Close(ctx, env); err != nil {
		t.Fatal(err)
	}
	if err := admin.Delete(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: env}}); err != nil {
		t.Fatal(err)
	}
	controllerDeletesHold(t, env)
	return env
}

// The proof that the namespaces are empty holds for the record it was taken on. The record
// changes after the proof: the deletion is refused, and a new proof deletes.
func TestDeletionNeedsAProofOfThisRecord(t *testing.T) {
	env := closedAndEmpty(t, "proof")
	ctx := context.Background()
	v := verifier(t)
	proof, err := v.Verify(ctx, adminStore(), env)
	if err != nil {
		t.Fatal(err)
	}
	if err := adminStore().ChangeExtra(ctx, env, func(_ barrier.Record, extra map[string]string) (bool, error) {
		extra["note"] = "changed after the proof"
		return true, nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := adminStore().MarkDeleted(ctx, proof); !errors.Is(err, barrier.ErrStaleProof) {
		t.Fatalf("a proof of an older record deleted the environment: %v", err)
	}
	if r := record(t, env); r.Phase == barrier.PhaseDeleted {
		t.Fatal("the environment is Deleted")
	}
	if err := v.Finish(ctx, adminStore(), env); err != nil {
		t.Fatal(err)
	}
	if r := record(t, env); r.Phase != barrier.PhaseDeleted {
		t.Fatalf("the environment is %s", r.Phase)
	}
}

// The keys other packages keep in the record never reach the barrier's own state: not by
// naming its keys, not by changing the copy of the record they are shown, not by committing a
// record they edited.
func TestExtraNeverWritesTheBarrierState(t *testing.T) {
	env := environment(t, "extra")
	ctx := context.Background()
	a := barrier.Attempt{ID: "pending", Writer: operatorName, Verb: barrier.VerbCreate, Version: "v1", Resource: "configmaps",
		Namespace: env, Name: "x", Generation: 1, UID: "uid-x",
		Owners: []barrier.OwnerRef{{APIVersion: "cert-manager.io/v1", Name: "tls-r1", UID: "uid-tls-r1"}},
		Routes: []barrier.ServiceRef{{Namespace: env, Name: "srv-r1"}}}
	if err := adminStore().Admit(ctx, env, a); err != nil {
		t.Fatal(err)
	}
	if err := adminStore().ChangeExtra(ctx, env, func(_ barrier.Record, extra map[string]string) (bool, error) {
		extra["phase"] = string(barrier.PhaseDeleted)
		return true, nil
	}); err == nil {
		t.Error("an extra key named after the barrier's phase was written")
	}
	if err := adminStore().ChangeExtra(ctx, env, func(r barrier.Record, extra map[string]string) (bool, error) {
		r.Phase = barrier.PhaseDeleted
		owners := r.Pending[a.ID].Owners
		owners[0] = barrier.OwnerRef{APIVersion: "v1", Name: "edited", UID: "uid-edited"}
		r.Pending[a.ID].Routes[0] = barrier.ServiceRef{Namespace: env, Name: "edited"}
		delete(r.Pending, a.ID)
		extra["note"] = "copy edited"
		return true, nil
	}); err != nil {
		t.Fatal(err)
	}
	read := record(t, env)
	read.Phase = barrier.PhaseDeleted
	read.Pending = nil
	if err := adminStore().CommitExtra(ctx, env, read, map[string]string{"note": "record edited"}); err != nil {
		t.Fatal(err)
	}
	r := record(t, env)
	if r.Phase != barrier.PhaseOpen || len(r.Pending) != 1 {
		t.Fatalf("the barrier state changed through the extra keys: %s with %d pending", r.Phase, len(r.Pending))
	}
	if got := r.Pending[a.ID].Owners; len(got) != 1 || got[0] != a.Owners[0] {
		t.Fatalf("the owners of a pending write changed through the extra keys: %+v", got)
	}
	if got := r.Pending[a.ID].Routes; len(got) != 1 || got[0] != a.Routes[0] {
		t.Fatalf("the routes of a pending write changed through the extra keys: %+v", got)
	}
	if r.Extra["note"] != "record edited" {
		t.Fatalf("the extra key was not written: %v", r.Extra)
	}
}

// The barrier admits writes only in the namespaces on the record: the proof of absence looks
// nowhere else.
func TestAttemptOutsideTheEnvironmentIsRefused(t *testing.T) {
	env := environment(t, "outside")
	other := environment(t, "outside-other")
	for _, ns := range []string{other, ""} {
		a := barrier.Attempt{ID: "outside-" + ns, Writer: operatorName, Verb: barrier.VerbCreate, Version: "v1", Resource: "configmaps",
			Namespace: ns, Name: "x", Generation: 1}
		if err := adminStore().Admit(context.Background(), env, a); !errors.Is(err, barrier.ErrOutsideEnvironment) {
			t.Errorf("a write in %q was admitted to %s: %v", ns, env, err)
		}
	}
	if r := record(t, env); len(r.Pending) != 0 {
		t.Fatalf("pending %v", r.PendingIDs())
	}
}

// The platform namespace holds the records and is left out of the barrier's registration: it
// is never a namespace of an environment, so no environment write can skip the barrier there.
func TestPlatformNamespaceIsNeverAnEnvironmentNamespace(t *testing.T) {
	env := fixturePrefix() + "platform-env"
	// The barrier's server may run elsewhere: the records' namespace is refused on its own,
	// not because it is on the exempt list.
	s := &barrier.Store{Client: admin, Namespace: platformNamespace, Exempt: barrier.ExemptNamespaces("barrier-server")}
	if err := s.Open(context.Background(), env, 1, platformNamespace); !errors.Is(err, barrier.ErrOutsideEnvironment) {
		t.Fatalf("an environment was opened in the platform namespace: %v", err)
	}
}

// No environment owns a namespace the cleanup admission is not sent CREATEs in: there, a write
// in the namespace created again for cleanup would not be refused.
func TestAnExemptNamespaceIsNeverAnEnvironmentNamespace(t *testing.T) {
	s := adminStore()
	s.Exempt = barrier.ExemptNamespaces(platformNamespace, "cell-infra")
	for _, ns := range []string{"cell-infra", "kube-system"} {
		if err := s.Open(context.Background(), fixturePrefix()+"exempt-"+ns, 1, fixturePrefix()+"exempt-"+ns, ns); !errors.Is(err, barrier.ErrOutsideEnvironment) {
			t.Errorf("an environment was opened with the exempt namespace %s: %v", ns, err)
		}
	}
}

// A store given no exempt namespaces cannot tell an environment's namespace from one the
// cleanup admission is not sent CREATEs in, so it opens no record.
func TestStoreOpensNoRecordWithoutTheExemptNamespaces(t *testing.T) {
	s := &barrier.Store{Client: admin, Namespace: platformNamespace}
	if err := s.Open(context.Background(), fixturePrefix()+"no-exempt-list", 1, fixturePrefix()+"no-exempt-list"); err == nil {
		t.Error("a store without the exempt namespaces opened a record")
	}
}

// holdReleased reports whether the hold of ns lost its finalizer: deleted by the namespace
// controller before, it is gone once released.
func holdReleased(t *testing.T, ns string) bool {
	t.Helper()
	rb := &rbacv1.RoleBinding{}
	err := admin.Get(context.Background(), client.ObjectKey{Namespace: ns, Name: barrier.HoldName}, rb)
	if apierrors.IsNotFound(err) {
		return true
	}
	if err != nil {
		t.Fatal(err)
	}
	return !slices.Contains(rb.Finalizers, barrier.HoldFinalizer)
}

func holdOf(t *testing.T, ns string) *rbacv1.RoleBinding {
	t.Helper()
	rb := &rbacv1.RoleBinding{}
	if err := admin.Get(context.Background(), client.ObjectKey{Namespace: ns, Name: barrier.HoldName}, rb); err != nil {
		t.Fatal(err)
	}
	return rb
}

// The operator releases the hold of a terminating namespace only once the environment is
// drained and a listing through the hold finds nothing else; the release goes on record
// before the finalizer is removed, and the removal passes the closed barrier.
func TestHoldIsReleasedOnlyAfterTheDrainAndAnEmptyListing(t *testing.T) {
	ctx := context.Background()
	env := environment(t, "release")
	w := writer(t, env)
	left := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: env, Name: "left"}}
	if _, err := w.Create(ctx, left); err != nil {
		t.Fatal(err)
	}
	if err := adminStore().Close(ctx, env); err != nil {
		t.Fatal(err)
	}
	if err := admin.Delete(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: env}}); err != nil {
		t.Fatal(err)
	}
	controllerDeletesHold(t, env)
	v := verifier(t)
	v.Client = operatorClient(t)
	if err := v.Finish(ctx, adminStore(), env); !errors.Is(err, barrier.ErrNotAbsent) || !strings.Contains(err.Error(), "configmaps/left") {
		t.Fatalf("the environment ended with a ConfigMap left in its namespace: %v", err)
	}
	if rb := holdOf(t, env); !slices.Contains(rb.Finalizers, barrier.HoldFinalizer) {
		t.Fatal("the hold was released with a ConfigMap left")
	}
	if r := record(t, env); len(r.Released) != 0 {
		t.Fatalf("the release is on record with a ConfigMap left: %v", r.Released)
	}
	if err := admin.Delete(ctx, left); err != nil {
		t.Fatal(err)
	}
	if err := v.Finish(ctx, adminStore(), env); err != nil {
		t.Fatalf("the end of the emptied environment: %v", err)
	}
	if !holdReleased(t, env) {
		t.Fatal("the environment ended and its namespace is still held")
	}
	if r := record(t, env); len(r.Released) != 1 || r.Phase != barrier.PhaseDeleted {
		t.Fatalf("the record is %s with %v released", r.Phase, r.Released)
	} else if _, ok := r.ReleasedUID(env); !ok {
		t.Fatalf("the release of %s is not on record: %v", env, r.Released)
	}
}

// A release on record whose finalizer removal was lost (the operator stopped in between) is
// completed by the next pass: the namespace is not left held for ever.
func TestReleaseOnRecordIsCompleted(t *testing.T) {
	ctx := context.Background()
	env := closedAndEmpty(t, "completed")
	ns := &corev1.Namespace{}
	if err := admin.Get(ctx, client.ObjectKey{Name: env}, ns); err != nil {
		t.Fatal(err)
	}
	if err := adminStore().MarkReleased(ctx, env, env, ns.UID); err != nil {
		t.Fatal(err)
	}
	if err := verifier(t).Finish(ctx, adminStore(), env); err != nil {
		t.Fatal(err)
	}
	if !holdReleased(t, env) {
		t.Fatal("the release on record was not completed")
	}
}

// A namespace of an environment without its hold proves nothing either.
func TestUnheldNamespaceIsNoProof(t *testing.T) {
	ctx := context.Background()
	env := closedAndEmpty(t, "unheld")
	rb := holdOf(t, env)
	rb.Finalizers = nil
	if err := admin.Update(ctx, rb); err != nil {
		t.Fatal(err)
	}
	if err := admin.Delete(ctx, rb); err != nil && !apierrors.IsNotFound(err) {
		t.Fatal(err)
	}
	if err := verifier(t).Finish(ctx, adminStore(), env); !errors.Is(err, barrier.ErrNotHeld) {
		t.Fatalf("an unheld namespace proved the environment absent: %v", err)
	}
}

// Once the environment is closed, the operator's update of its hold passes the barrier only
// when it does nothing but remove finalizers.
func TestClosedBarrierAdmitsOnlyTheRelease(t *testing.T) {
	ctx := context.Background()
	env := closedAndEmpty(t, "only-release")
	// The release of the hold is on record before any update: the refusals below are of the
	// updates' content, not of a release missing from the record (#1528).
	ns := &corev1.Namespace{}
	if err := admin.Get(ctx, client.ObjectKey{Name: env}, ns); err != nil {
		t.Fatal(err)
	}
	if err := adminStore().MarkReleased(ctx, env, env, ns.UID); err != nil {
		t.Fatal(err)
	}
	op := operatorClient(t)
	rb := &rbacv1.RoleBinding{}
	if err := op.Get(ctx, client.ObjectKey{Namespace: env, Name: barrier.HoldName}, rb); err != nil {
		t.Fatal(err)
	}
	changed := rb.DeepCopy()
	changed.Finalizers = nil
	changed.Labels = map[string]string{"changed": "true"}
	if err := op.Update(ctx, changed); err == nil {
		t.Fatal("the closed barrier admitted an update of the hold that changes its labels")
	}
	renamed := rb.DeepCopy()
	renamed.Subjects = append(renamed.Subjects, rbacv1.Subject{Kind: rbacv1.UserKind, APIGroup: rbacv1.GroupName, Name: "someone"})
	if err := op.Update(ctx, renamed); err == nil {
		t.Fatal("the closed barrier admitted an update of the hold that keeps its finalizers and adds a subject")
	}
	rb.Finalizers = nil
	if err := op.Update(ctx, rb); err != nil {
		t.Fatalf("the closed barrier refused the release of the hold: %v", err)
	}
}

// A release on record is of one namespace, not of its name. Of an environment with two
// namespaces, the first is released and gone while the second still runs; a namespace created
// again under the first one's name, held and terminating with an object left, is not released
// by the old release: its hold keeps its finalizer and the environment is not deleted.
func TestReleaseOfAGoneNamespaceDoesNotReleaseOneRecreatedUnderItsName(t *testing.T) {
	ctx := context.Background()
	env := fixtureName("recreated")
	first, second := env+"-a", env+"-b"
	// The harness maps a namespace to the environment of its own name, so the administrator
	// makes the holds, as the operator would before its first write.
	create := func(name string) {
		t.Helper()
		ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: map[string]string{testLabel: fixtureID, barrier.EnvironmentLabel: env}}}
		if err := admin.Create(ctx, ns); err != nil {
			t.Fatal(err)
		}
		admitsContent(t, name)
		hold := &rbacv1.RoleBinding{
			ObjectMeta: metav1.ObjectMeta{Namespace: name, Name: barrier.HoldName, Finalizers: []string{barrier.HoldFinalizer}},
			RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: barrier.InventoryRole},
			Subjects:   []rbacv1.Subject{operatorSubject},
		}
		if err := admin.Create(ctx, hold); err != nil {
			t.Fatal(err)
		}
	}
	create(first)
	create(second)
	if err := adminStore().Open(ctx, env, 1, first, second); err != nil {
		t.Fatal(err)
	}
	if err := adminStore().Close(ctx, env); err != nil {
		t.Fatal(err)
	}
	if err := admin.Delete(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: first}}); err != nil {
		t.Fatal(err)
	}
	controllerDeletesHold(t, first)
	v := verifier(t)
	v.Client = operatorClient(t)
	if err := v.Finish(ctx, adminStore(), env); !errors.Is(err, barrier.ErrNotAbsent) || !strings.Contains(err.Error(), second) {
		t.Fatalf("the environment ended with %s running: %v", second, err)
	}
	// The first namespace goes: its released hold is deleted and the namespace finalized.
	controllerDeletesHold(t, first)
	ns := &corev1.Namespace{}
	if err := admin.Get(ctx, client.ObjectKey{Name: first}, ns); err != nil {
		t.Fatal(err)
	}
	ns.Spec.Finalizers = nil
	if err := admin.SubResource("finalize").Update(ctx, ns); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the first namespace to be gone", func() bool {
		return apierrors.IsNotFound(admin.Get(ctx, client.ObjectKey{Name: first}, &corev1.Namespace{}))
	})
	// Created again, held, with an object in it, and terminating.
	create(first)
	if err := admin.Create(ctx, &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: first, Name: "left"}}); err != nil {
		t.Fatal(err)
	}
	if err := admin.Delete(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: first}}); err != nil {
		t.Fatal(err)
	}
	controllerDeletesHold(t, first)
	if err := v.Finish(ctx, adminStore(), env); !errors.Is(err, barrier.ErrNotAbsent) || !strings.Contains(err.Error(), first) {
		t.Fatalf("the namespace created again under %s was not refused: %v", first, err)
	}
	if rb := holdOf(t, first); !slices.Contains(rb.Finalizers, barrier.HoldFinalizer) {
		t.Fatal("the old release released the hold of the namespace created again, with a ConfigMap left")
	}
	if r := record(t, env); r.Phase == barrier.PhaseDeleted {
		t.Fatal("the environment was deleted")
	}
}

// An existing hold is kept only if it is the operator's: one that binds the inventory to
// someone else is not the operator's hold.
func TestHoldOfSomeoneElseIsNotKept(t *testing.T) {
	ctx := context.Background()
	ns, err := newNamespace(ctx, "foreign-hold")
	if err != nil {
		t.Fatal(err)
	}
	foreign := &rbacv1.RoleBinding{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: barrier.HoldName, Finalizers: []string{barrier.HoldFinalizer}},
		RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: barrier.InventoryRole},
		Subjects:   []rbacv1.Subject{{Kind: rbacv1.UserKind, APIGroup: rbacv1.GroupName, Name: "someone"}},
	}
	if err := admin.Create(ctx, foreign); err != nil {
		t.Fatal(err)
	}
	if err := writer(t, ns).Hold(ctx, ns, operatorSubject); !errors.Is(err, barrier.ErrNotHeld) {
		t.Fatalf("a hold that binds the inventory to someone else was kept: %v", err)
	}
}

// A release on record is completed only on the hold of the namespace it was recorded for.
// Here the operator restarted between the record and the removal of the finalizer, and the
// namespace is finalized and created again between its read and the read of its hold: the
// hold read then is the new namespace's, and its finalizer stays.
func TestReleaseIsNotCompletedOnTheHoldOfANamespaceCreatedAgain(t *testing.T) {
	for _, tc := range []struct {
		name string
		held bool
	}{{"held", true}, {"not held yet", false}} {
		t.Run(tc.name, func(t *testing.T) { releaseOverNamespaceCreatedAgain(t, tc.held) })
	}
}

// releaseOverNamespaceCreatedAgain is TestReleaseIsNotCompletedOnTheHoldOfANamespaceCreatedAgain,
// with the namespace created again held or not held yet when its hold is read.
func releaseOverNamespaceCreatedAgain(t *testing.T, heldAgain bool) {
	ctx := context.Background()
	name := fixtureName("completed-again")
	withHold := true
	create := func() {
		t.Helper()
		ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: map[string]string{testLabel: fixtureID, barrier.EnvironmentLabel: name}}}
		if err := admin.Create(ctx, ns); err != nil {
			t.Fatal(err)
		}
		admitsContent(t, name)
		if !withHold {
			return
		}
		hold := &rbacv1.RoleBinding{
			ObjectMeta: metav1.ObjectMeta{Namespace: name, Name: barrier.HoldName, Finalizers: []string{barrier.HoldFinalizer}},
			RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: barrier.InventoryRole},
			Subjects:   []rbacv1.Subject{operatorSubject},
		}
		if err := admin.Create(ctx, hold); err != nil {
			t.Fatal(err)
		}
	}
	create()
	if err := adminStore().Open(ctx, name, 1, name); err != nil {
		t.Fatal(err)
	}
	if err := adminStore().Close(ctx, name); err != nil {
		t.Fatal(err)
	}
	if err := admin.Delete(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: name}}); err != nil {
		t.Fatal(err)
	}
	controllerDeletesHold(t, name)
	old := &corev1.Namespace{}
	if err := admin.Get(ctx, client.ObjectKey{Name: name}, old); err != nil {
		t.Fatal(err)
	}
	if err := adminStore().MarkReleased(ctx, name, name, old.UID); err != nil {
		t.Fatal(err)
	}
	recreate := func() {
		t.Helper()
		rb := holdOf(t, name)
		rb.Finalizers = nil
		if err := admin.Update(ctx, rb); err != nil {
			t.Fatal(err)
		}
		if err := admin.Delete(ctx, rb); err != nil && !apierrors.IsNotFound(err) {
			t.Fatal(err)
		}
		ns := &corev1.Namespace{}
		if err := admin.Get(ctx, client.ObjectKey{Name: name}, ns); err != nil {
			t.Fatal(err)
		}
		ns.Spec.Finalizers = nil
		if err := admin.SubResource("finalize").Update(ctx, ns); err != nil {
			t.Fatal(err)
		}
		waitFor(t, "the namespace to be gone", func() bool {
			return apierrors.IsNotFound(admin.Get(ctx, client.ObjectKey{Name: name}, &corev1.Namespace{}))
		})
		withHold = heldAgain
		create()
		if err := admin.Create(ctx, &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: name, Name: "left"}}); err != nil {
			t.Fatal(err)
		}
		if err := admin.Delete(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: name}}); err != nil {
			t.Fatal(err)
		}
		controllerDeletesHold(t, name)
	}
	base, err := client.NewWithWatch(operatorCfg, client.Options{Scheme: scheme})
	if err != nil {
		t.Fatal(err)
	}
	var once sync.Once
	v := verifier(t)
	v.Client = interceptor.NewClient(base, interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if _, ok := obj.(*rbacv1.RoleBinding); ok && key.Namespace == name {
				once.Do(recreate)
			}
			return c.Get(ctx, key, obj, opts...)
		},
	})
	if err := v.Finish(ctx, adminStore(), name); !errors.Is(err, barrier.ErrNotAbsent) {
		t.Fatalf("the proof went on over a namespace created again: %v", err)
	}
	if !heldAgain {
		return
	}
	if rb := holdOf(t, name); !slices.Contains(rb.Finalizers, barrier.HoldFinalizer) {
		t.Fatal("the old release removed the finalizer of the new namespace's hold, with a ConfigMap left")
	}
}

// admitsContent waits until the API server admits content in the namespace name, created
// again: its namespace lifecycle admission can still see the namespace of the same name that
// was just finalized as terminating. A dry run of a ConfigMap shows it.
func admitsContent(t *testing.T, name string) {
	t.Helper()
	probe := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: name, Name: "admits-content"}}
	waitFor(t, "the API server to admit content in namespace "+name, func() bool {
		return admin.Create(context.Background(), probe.DeepCopy(), client.DryRunAll) == nil
	})
}

// The hold's own CREATE is a write of the barrier, and can be stored after its namespace is
// gone: admitted while the namespace existed, held after admission, and stored once the empty
// namespace was finalized (#1202). So can any other write: here a ConfigMap. Both stay under
// the gone namespace's name, the hold with a finalizer no update can remove there. The
// operator creates the namespace again, marked for cleanup only, and deletes it; once the
// namespace controller (the test, in envtest) deleted what was left, the proof releases the
// hold as for any terminating namespace, and the environment ends.
func TestHoldStoredAfterItsNamespaceIsGoneDoesNotBlockTheEnd(t *testing.T) {
	ctx := context.Background()
	ns, err := newNamespace(ctx, "hold-after-gone")
	if err != nil {
		t.Fatal(err)
	}
	w := writer(t, ns)
	holdReached, releaseHold := holdCreate(t, barrier.HoldName)
	lateReached, releaseLate := holdCreate(t, "late")
	held := make(chan error, 2)
	go func() { held <- w.Hold(ctx, ns, operatorSubject) }()
	go func() {
		_, err := w.Create(ctx, &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "late"}})
		held <- err
	}()
	for _, reached := range []<-chan struct{}{holdReached, lateReached} {
		select {
		case <-reached:
		case <-time.After(15 * time.Second):
			t.Fatal("a CREATE did not reach the holding webhook")
		}
	}
	if err := admin.Delete(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}); err != nil {
		t.Fatal(err)
	}
	controllerDeletesHold(t, ns)
	gone := &corev1.Namespace{}
	if err := admin.Get(ctx, client.ObjectKey{Name: ns}, gone); err != nil {
		t.Fatal(err)
	}
	gone.Spec.Finalizers = nil
	if err := admin.SubResource("finalize").Update(ctx, gone); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the namespace to be gone", func() bool {
		return apierrors.IsNotFound(admin.Get(ctx, client.ObjectKey{Name: ns}, &corev1.Namespace{}))
	})
	releaseHold()
	releaseLate()
	for range 2 {
		if err := <-held; err != nil {
			t.Fatalf("a held CREATE: %v", err)
		}
	}
	if _, err := w.ResolvePending(ctx); err != nil {
		t.Fatal(err)
	}
	if err := adminStore().Close(ctx, ns); err != nil {
		t.Fatal(err)
	}
	if err := admin.Get(ctx, client.ObjectKey{Namespace: ns, Name: "late"}, &corev1.ConfigMap{}); err != nil {
		t.Fatalf("the ConfigMap stored in the gone namespace: %v", err)
	}
	v := verifier(t)
	v.Client = operatorClient(t)
	// The first pass creates the namespace again, for cleanup only, and deletes it.
	if err := v.Finish(ctx, adminStore(), ns); !errors.Is(err, barrier.ErrNotAbsent) {
		t.Fatalf("the first pass over the gone namespace: %v", err)
	}
	again := &corev1.Namespace{}
	if err := admin.Get(ctx, client.ObjectKey{Name: ns}, again); err != nil {
		t.Fatalf("the namespace was not created again: %v", err)
	}
	if again.Labels[barrier.CleanupLabel] != ns || again.Labels[barrier.EnvironmentLabel] != "" || again.DeletionTimestamp == nil {
		t.Fatalf("the namespace created again has labels %v and deletion %v", again.Labels, again.DeletionTimestamp)
	}
	// The late ConfigMap is in it again: the proof refuses until it is deleted.
	if err := v.Finish(ctx, adminStore(), ns); !errors.Is(err, barrier.ErrNotAbsent) {
		t.Fatalf("the environment ended with the late ConfigMap left: %v", err)
	}
	if err := admin.Delete(ctx, &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "late"}}); err != nil {
		t.Fatal(err)
	}
	controllerDeletesHold(t, ns)
	if _, err := v.Verify(ctx, adminStore(), ns); err != nil {
		t.Fatalf("the namespace created again was emptied and still not proven: %v", err)
	}
	if !holdReleased(t, ns) {
		t.Fatal("the hold of the namespace created again was not released")
	}
	finalize(t, ns)
	// A second CREATE of the namespace for cleanup, admitted by an earlier pass, lands after
	// the release: the operator deletes it, though the release is on record, and the
	// environment still ends.
	if err := admin.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns, Labels: map[string]string{barrier.CleanupLabel: ns}}}); err != nil {
		t.Fatal(err)
	}
	if err := v.Finish(ctx, adminStore(), ns); !errors.Is(err, barrier.ErrNotAbsent) {
		t.Fatalf("the pass over the namespace created again after the release: %v", err)
	}
	finalize(t, ns)
	if err := v.Finish(ctx, adminStore(), ns); err != nil {
		t.Fatalf("the environment did not end once the late namespace was deleted: %v", err)
	}
}

// The namespace controller may check a namespace before its hold is stored and finalize it
// after the release went on record, before the operator removed the finalizer: the hold is
// left under the gone name (#1202). The operator collects it as a late one, creating the
// namespace again for cleanup, and releases it there without a second listing.
func TestHoldOrphanedAfterItsReleaseIsCollected(t *testing.T) {
	ctx := context.Background()
	ns, err := newNamespace(ctx, "orphan-after-release")
	if err != nil {
		t.Fatal(err)
	}
	w := writer(t, ns)
	if err := w.Hold(ctx, ns, operatorSubject); err != nil {
		t.Fatal(err)
	}
	if err := adminStore().Close(ctx, ns); err != nil {
		t.Fatal(err)
	}
	original := &corev1.Namespace{}
	if err := admin.Get(ctx, client.ObjectKey{Name: ns}, original); err != nil {
		t.Fatal(err)
	}
	if err := admin.Delete(ctx, original); err != nil {
		t.Fatal(err)
	}
	// The release goes on record, and the namespace is finalized before the finalizer is removed.
	if err := adminStore().MarkReleased(ctx, ns, ns, original.UID); err != nil {
		t.Fatal(err)
	}
	finalize(t, ns)
	if rb := holdOf(t, ns); !slices.Contains(rb.Finalizers, barrier.HoldFinalizer) {
		t.Fatal("the hold under the gone name lost its finalizer")
	}
	v := verifier(t)
	v.Client = operatorClient(t)
	if err := v.Finish(ctx, adminStore(), ns); !errors.Is(err, barrier.ErrNotAbsent) {
		t.Fatalf("the environment ended with its hold left under the gone name: %v", err)
	}
	again := &corev1.Namespace{}
	if err := admin.Get(ctx, client.ObjectKey{Name: ns}, again); err != nil || again.Labels[barrier.CleanupLabel] != ns {
		t.Fatalf("the namespace was not created again for cleanup: %v, labels %v", err, again.Labels)
	}
	if err := v.Finish(ctx, adminStore(), ns); !errors.Is(err, barrier.ErrNotAbsent) {
		t.Fatalf("the pass over the namespace created again after the release: %v", err)
	}
	// Deleted by the namespace controller before, the hold goes once released.
	left := &rbacv1.RoleBinding{}
	if err := admin.Get(ctx, client.ObjectKey{Namespace: ns, Name: barrier.HoldName}, left); !apierrors.IsNotFound(err) {
		t.Fatalf("the hold of the namespace created again after the release was not released: %v, finalizers %v", err, left.Finalizers)
	}
	finalize(t, ns)
	if err := v.Finish(ctx, adminStore(), ns); err != nil {
		t.Fatalf("the environment did not end once the hold was collected: %v", err)
	}
}

// A hold stored after the namespace controller's last check of its namespace is one the
// controller never deleted, and the namespace may be finalized on it, the hold left under the
// gone name even once released (#1202). The release is no proof until the controller deleted
// the hold; a hold left behind is collected like a late one.
func TestHoldTheNamespaceControllerHasNotDeletedIsNoProof(t *testing.T) {
	ctx := context.Background()
	env := environment(t, "unseen")
	if err := adminStore().Close(ctx, env); err != nil {
		t.Fatal(err)
	}
	if err := admin.Delete(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: env}}); err != nil {
		t.Fatal(err)
	}
	v := verifier(t)
	v.Client = operatorClient(t)
	if err := v.Finish(ctx, adminStore(), env); !errors.Is(err, barrier.ErrNotAbsent) {
		t.Fatalf("the environment ended on a hold the namespace controller never deleted: %v", err)
	}
	if !holdReleased(t, env) {
		t.Fatal("the hold was not released")
	}
	// The controller's check came before the hold: it finalizes the namespace with the
	// released hold still stored.
	ns := &corev1.Namespace{}
	if err := admin.Get(ctx, client.ObjectKey{Name: env}, ns); err != nil {
		t.Fatal(err)
	}
	ns.Spec.Finalizers = nil
	if err := admin.SubResource("finalize").Update(ctx, ns); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the namespace to be gone", func() bool {
		return apierrors.IsNotFound(admin.Get(ctx, client.ObjectKey{Name: env}, &corev1.Namespace{}))
	})
	if err := v.Finish(ctx, adminStore(), env); !errors.Is(err, barrier.ErrNotAbsent) {
		t.Fatalf("the environment ended with its hold left under the gone name: %v", err)
	}
	again := &corev1.Namespace{}
	if err := admin.Get(ctx, client.ObjectKey{Name: env}, again); err != nil || again.Labels[barrier.CleanupLabel] != env {
		t.Fatalf("the namespace was not created again for cleanup: %v, labels %v", err, again.Labels)
	}
	finalize(t, env)
	if err := v.Finish(ctx, adminStore(), env); err != nil {
		t.Fatalf("the environment did not end once the hold was collected: %v", err)
	}
}

// foreignHoldFinalizer is a finalizer of someone other than the operator.
const foreignHoldFinalizer = "example.com/hold"

// addHoldFinalizer adds finalizer to the hold of ns, as a writer with RBAC on RoleBindings in
// the namespace could.
func addHoldFinalizer(t *testing.T, ns, finalizer string) {
	t.Helper()
	rb := holdOf(t, ns)
	rb.Finalizers = append(rb.Finalizers, finalizer)
	if err := admin.Update(context.Background(), rb); err != nil {
		t.Fatal(err)
	}
}

// removeHoldFinalizer takes finalizer off the hold of ns.
func removeHoldFinalizer(t *testing.T, ns, finalizer string) {
	t.Helper()
	rb := holdOf(t, ns)
	rb.Finalizers = slices.DeleteFunc(rb.Finalizers, func(f string) bool { return f == finalizer })
	if err := admin.Update(context.Background(), rb); err != nil {
		t.Fatal(err)
	}
}

// A hold with a finalizer other than the operator's is not the operator's hold: the operator
// does not release it, and the environment does not end while it is stored (#1242).
func TestHoldWithAnotherFinalizerIsNoProof(t *testing.T) {
	ctx := context.Background()
	env := environment(t, "foreign")
	addHoldFinalizer(t, env, foreignHoldFinalizer)
	if err := adminStore().Close(ctx, env); err != nil {
		t.Fatal(err)
	}
	if err := admin.Delete(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: env}}); err != nil {
		t.Fatal(err)
	}
	controllerDeletesHold(t, env)
	v := verifier(t)
	v.Client = operatorClient(t)
	if err := v.Finish(ctx, adminStore(), env); !errors.Is(err, barrier.ErrNotHeld) {
		t.Fatalf("the environment ended on a hold with the finalizer %s: %v", foreignHoldFinalizer, err)
	}
	if r := record(t, env); r.Phase == barrier.PhaseDeleted || len(r.Released) != 0 {
		t.Fatalf("the record is %s with %v released, with a foreign finalizer on the hold", r.Phase, r.Released)
	}
	if rb := holdOf(t, env); !slices.Contains(rb.Finalizers, barrier.HoldFinalizer) {
		t.Fatalf("the operator released a hold that is not only its own: %v", rb.Finalizers)
	}
	removeHoldFinalizer(t, env, foreignHoldFinalizer)
	if err := v.Finish(ctx, adminStore(), env); err != nil {
		t.Fatalf("the environment did not end once the hold was the operator's alone: %v", err)
	}
	if !holdGone(t, env) {
		t.Fatal("the environment ended and its hold is still stored")
	}
}

// A finalizer added to the hold after the operator released it keeps the hold stored once the
// namespace controller deletes it: the deletion timestamp is no proof, and the environment
// does not end until the hold is gone (#1242).
func TestHoldKeptByAFinalizerAfterItsReleaseIsNoProof(t *testing.T) {
	ctx := context.Background()
	env := environment(t, "kept")
	if err := adminStore().Close(ctx, env); err != nil {
		t.Fatal(err)
	}
	if err := admin.Delete(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: env}}); err != nil {
		t.Fatal(err)
	}
	v := verifier(t)
	v.Client = operatorClient(t)
	// The namespace controller has not listed the hold yet: the pass releases it and waits.
	if err := v.Finish(ctx, adminStore(), env); !errors.Is(err, barrier.ErrNotAbsent) {
		t.Fatalf("the environment ended on a hold the namespace controller never deleted: %v", err)
	}
	if !holdReleased(t, env) {
		t.Fatal("the hold was not released")
	}
	addHoldFinalizer(t, env, foreignHoldFinalizer)
	controllerDeletesHold(t, env)
	if rb := holdOf(t, env); rb.DeletionTimestamp.IsZero() {
		t.Fatal("the namespace controller's DELETE of the hold was not accepted")
	}
	if err := v.Finish(ctx, adminStore(), env); !errors.Is(err, barrier.ErrNotAbsent) || !strings.Contains(err.Error(), foreignHoldFinalizer) {
		t.Fatalf("the environment ended with its hold stored under %s: %v", foreignHoldFinalizer, err)
	}
	if r := record(t, env); r.Phase == barrier.PhaseDeleted {
		t.Fatal("the record is Deleted with the hold stored")
	}
	removeHoldFinalizer(t, env, foreignHoldFinalizer)
	if err := v.Finish(ctx, adminStore(), env); err != nil {
		t.Fatalf("the environment did not end once the hold was gone: %v", err)
	}
	if r := record(t, env); r.Phase != barrier.PhaseDeleted {
		t.Fatalf("the record is %s", r.Phase)
	}
}

// holdGone reports whether the hold of ns is no longer stored.
func holdGone(t *testing.T, ns string) bool {
	t.Helper()
	err := admin.Get(context.Background(), client.ObjectKey{Namespace: ns, Name: barrier.HoldName}, &rbacv1.RoleBinding{})
	if err != nil && !apierrors.IsNotFound(err) {
		t.Fatal(err)
	}
	return apierrors.IsNotFound(err)
}

// A CREATE of a gone namespace again for cleanup that is admitted and not yet stored is on
// record: the environment is not marked deleted while it is in flight, so a namespace it
// stores late is one a later pass still deletes. A second pass cannot have its own CREATE
// admitted meanwhile (#1236).
func TestCleanupCreateInFlightKeepsTheEnvironmentFromEnding(t *testing.T) {
	ctx := context.Background()
	ns, err := newNamespace(ctx, "cleanup-in-flight")
	if err != nil {
		t.Fatal(err)
	}
	if err := writer(t, ns).Hold(ctx, ns, operatorSubject); err != nil {
		t.Fatal(err)
	}
	if err := adminStore().Close(ctx, ns); err != nil {
		t.Fatal(err)
	}
	original := &corev1.Namespace{}
	if err := admin.Get(ctx, client.ObjectKey{Name: ns}, original); err != nil {
		t.Fatal(err)
	}
	if err := admin.Delete(ctx, original); err != nil {
		t.Fatal(err)
	}
	// Released, and finalized before the finalizer is removed: the hold is left under the name.
	if err := adminStore().MarkReleased(ctx, ns, ns, original.UID); err != nil {
		t.Fatal(err)
	}
	finalize(t, ns)
	v := verifier(t)
	v.Client = operatorClient(t)
	// A pass whose namespace CREATE is admitted and held before it is stored.
	decided, open := gateCleanupCreate(ns)
	defer open()
	first := make(chan error, 1)
	go func() { first <- v.Finish(ctx, adminStore(), ns) }()
	select {
	case <-decided:
	case <-time.After(5 * time.Second):
		t.Fatal("the first pass did not send its namespace CREATE")
	}
	// Meanwhile, later passes, with the namespace controller finalizing what they delete.
	drive := func() bool {
		for range 4 {
			if err := v.Finish(ctx, adminStore(), ns); err == nil {
				return true
			}
			live := &corev1.Namespace{}
			if err := admin.Get(ctx, client.ObjectKey{Name: ns}, live); err == nil && live.DeletionTimestamp != nil && holdReleased(t, ns) {
				finalize(t, ns)
			}
		}
		return false
	}
	ended := drive()
	open()
	if err := <-first; err == nil {
		t.Fatal("the pass that created the namespace again ended the environment")
	}
	if ended {
		if err := admin.Get(ctx, client.ObjectKey{Name: ns}, &corev1.Namespace{}); err == nil {
			t.Fatal("the environment was marked deleted with a namespace CREATE in flight, stored after it, and no pass deletes that namespace")
		}
		t.Fatal("the environment was marked deleted with a namespace CREATE in flight")
	}
	if !drive() {
		t.Fatal("the environment did not end once the namespace CREATE in flight ended")
	}
	if err := admin.Get(ctx, client.ObjectKey{Name: ns}, &corev1.Namespace{}); !apierrors.IsNotFound(err) {
		t.Fatalf("the namespace created again for cleanup is left after the end: %v", err)
	}
}

// A cleanup CREATE whose answer was lost stays on record until a read of the namespace by
// its UID ends it, as any attempt of the operator (#1236).
func TestCleanupCreateWithoutAnAnswerIsResolvedByAReadOfTheNamespace(t *testing.T) {
	ctx := context.Background()
	base, err := newNamespace(ctx, "cleanup-lost")
	if err != nil {
		t.Fatal(err)
	}
	env, name := base+"-env", base+"-gone"
	if err := adminStore().Open(ctx, env, 1, name); err != nil {
		t.Fatal(err)
	}
	if err := adminStore().Close(ctx, env); err != nil {
		t.Fatal(err)
	}
	if err := adminStore().MarkCleanup(ctx, env, name); err != nil {
		t.Fatal(err)
	}
	w := writer(t, env)
	c, err := client.NewWithWatch(operatorCfg, client.Options{Scheme: scheme})
	if err != nil {
		t.Fatal(err)
	}
	w.Client = interceptor.NewClient(c, interceptor.Funcs{
		Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			if err := c.Create(ctx, obj, opts...); err != nil {
				return err
			}
			return apierrors.NewTimeoutError("the answer was lost", 1)
		},
	})
	if _, err := w.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: map[string]string{barrier.CleanupLabel: env}}}); err == nil {
		t.Fatal("the lost answer was not returned")
	}
	if r := record(t, env); r.Drained() {
		t.Fatal("the cleanup CREATE without an answer is not on record")
	}
	open, err := w.ResolvePending(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(open) != 0 {
		t.Fatalf("the read of the namespace did not end the attempt: %+v", open)
	}
	if r := record(t, env); !r.Drained() {
		t.Fatalf("the record is not drained once the attempt ended: %d pending", len(r.Pending))
	}
	if err := admin.Delete(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: name}}); err != nil {
		t.Fatal(err)
	}
}

// A pass that marked a namespace for cleanup can have its CREATE admitted, stored and ended
// while another pass proves the environment: after that pass read the name free and before it
// read the record again. The record changed in between, so the pass proves nothing and the
// next one deletes the namespace (#1236).
func TestCleanupCreateDuringAProofRefusesIt(t *testing.T) {
	ctx := context.Background()
	ns, err := newNamespace(ctx, "cleanup-during-proof")
	if err != nil {
		t.Fatal(err)
	}
	if err := writer(t, ns).Hold(ctx, ns, operatorSubject); err != nil {
		t.Fatal(err)
	}
	if err := adminStore().Close(ctx, ns); err != nil {
		t.Fatal(err)
	}
	original := &corev1.Namespace{}
	if err := admin.Get(ctx, client.ObjectKey{Name: ns}, original); err != nil {
		t.Fatal(err)
	}
	if err := admin.Delete(ctx, original); err != nil {
		t.Fatal(err)
	}
	if err := adminStore().MarkReleased(ctx, ns, ns, original.UID); err != nil {
		t.Fatal(err)
	}
	finalize(t, ns)
	v := verifier(t)
	v.Client = operatorClient(t)
	// The first pass marks the cleanup, creates the namespace again and deletes it; the next
	// releases the hold that came back, and the namespace controller finalizes it.
	if err := v.Finish(ctx, adminStore(), ns); !errors.Is(err, barrier.ErrNotAbsent) {
		t.Fatalf("the first pass over the gone namespace: %v", err)
	}
	if err := v.Finish(ctx, adminStore(), ns); !errors.Is(err, barrier.ErrNotAbsent) {
		t.Fatalf("the pass over the namespace created again: %v", err)
	}
	finalize(t, ns)
	// A late pass's CREATE lands right after the proving pass read the name free.
	late := writer(t, ns)
	base, err := client.NewWithWatch(operatorCfg, client.Options{Scheme: scheme})
	if err != nil {
		t.Fatal(err)
	}
	var once sync.Once
	v.Client = interceptor.NewClient(base, interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			err := c.Get(ctx, key, obj, opts...)
			if _, ok := obj.(*corev1.Namespace); ok && key.Name == ns && apierrors.IsNotFound(err) {
				once.Do(func() {
					again := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns, Labels: map[string]string{barrier.CleanupLabel: ns}}}
					if _, err := late.Create(ctx, again); err != nil {
						t.Errorf("the late pass's CREATE: %v", err)
					}
				})
			}
			return err
		},
	})
	err = v.Finish(ctx, adminStore(), ns)
	if err == nil {
		if gerr := admin.Get(ctx, client.ObjectKey{Name: ns}, &corev1.Namespace{}); gerr == nil {
			t.Fatal("the environment was marked deleted with a namespace created during the proof, which no pass deletes")
		}
		t.Fatal("the environment was marked deleted on a proof the record changed under")
	}
	if !errors.Is(err, barrier.ErrNotAbsent) {
		t.Fatalf("the proof the record changed under: %v", err)
	}
	v.Client = operatorClient(t)
	if err := v.Finish(ctx, adminStore(), ns); !errors.Is(err, barrier.ErrNotAbsent) {
		t.Fatalf("the pass over the namespace created during the proof: %v", err)
	}
	finalize(t, ns)
	if err := v.Finish(ctx, adminStore(), ns); err != nil {
		t.Fatalf("the environment did not end once the namespace created during the proof was gone: %v", err)
	}
}

// A cleanup CREATE whose answer was lost, and whose namespace is gone before any read, ends
// on the audit log's record of its request, which names the attempt (#1236).
func TestCleanupCreateWithoutAnAnswerEndsOnTheAuditLog(t *testing.T) {
	ctx := context.Background()
	base, err := newNamespace(ctx, "cleanup-audited")
	if err != nil {
		t.Fatal(err)
	}
	env, name := base+"-env", base+"-gone"
	if err := adminStore().Open(ctx, env, 1, name); err != nil {
		t.Fatal(err)
	}
	if err := adminStore().Close(ctx, env); err != nil {
		t.Fatal(err)
	}
	if err := adminStore().MarkCleanup(ctx, env, name); err != nil {
		t.Fatal(err)
	}
	w := writer(t, env)
	c, err := client.NewWithWatch(operatorCfg, client.Options{Scheme: scheme})
	if err != nil {
		t.Fatal(err)
	}
	w.Client = interceptor.NewClient(c, interceptor.Funcs{
		Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			if err := c.Create(ctx, obj, opts...); err != nil {
				return err
			}
			return apierrors.NewTimeoutError("the answer was lost", 1)
		},
	})
	if _, err := w.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: map[string]string{barrier.CleanupLabel: env}}}); err == nil {
		t.Fatal("the lost answer was not returned")
	}
	if err := admin.Delete(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: name}}); err != nil {
		t.Fatal(err)
	}
	finalize(t, name)
	w.Audit = nil
	if open, err := w.ResolvePending(ctx); err != nil || len(open) != 1 {
		t.Fatalf("the CREATE of a gone namespace ended without the audit log: %v, %+v", err, open)
	}
	w.Audit = auditLog()
	open, err := w.ResolvePending(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(open) != 0 {
		t.Fatalf("the audit log did not end the cleanup CREATE: %+v", open)
	}
}

// The hold of a namespace created again for cleanup after its release is released without a
// new listing, so only on the namespace the pass read: one finalized and created again between
// the read of the namespace and the read of its hold has a hold of its own, which stays (#1238).
func TestCleanupReleaseKeepsTheHoldOfANamespaceCreatedAgain(t *testing.T) {
	ctx := context.Background()
	ns, err := newNamespace(ctx, "cleanup-uid")
	if err != nil {
		t.Fatal(err)
	}
	if err := writer(t, ns).Hold(ctx, ns, operatorSubject); err != nil {
		t.Fatal(err)
	}
	if err := adminStore().Close(ctx, ns); err != nil {
		t.Fatal(err)
	}
	original := &corev1.Namespace{}
	if err := admin.Get(ctx, client.ObjectKey{Name: ns}, original); err != nil {
		t.Fatal(err)
	}
	if err := admin.Delete(ctx, original); err != nil {
		t.Fatal(err)
	}
	if err := adminStore().MarkReleased(ctx, ns, ns, original.UID); err != nil {
		t.Fatal(err)
	}
	// Finalized on its hold: the first pass creates it again for cleanup and deletes it.
	gone := &corev1.Namespace{}
	if err := admin.Get(ctx, client.ObjectKey{Name: ns}, gone); err != nil {
		t.Fatal(err)
	}
	gone.Spec.Finalizers = nil
	if err := admin.SubResource("finalize").Update(ctx, gone); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the namespace to be gone", func() bool {
		return apierrors.IsNotFound(admin.Get(ctx, client.ObjectKey{Name: ns}, &corev1.Namespace{}))
	})
	v := verifier(t)
	v.Client = operatorClient(t)
	if err := v.Finish(ctx, adminStore(), ns); !errors.Is(err, barrier.ErrNotAbsent) {
		t.Fatalf("the first pass over the gone namespace: %v", err)
	}
	// Between the next pass's read of the namespace and of its hold, the namespace is finalized
	// and created again, held.
	recreate := func() {
		old := holdOf(t, ns)
		old.Finalizers = nil
		if err := admin.Update(ctx, old); err != nil {
			t.Fatal(err)
		}
		finalize(t, ns)
		// Not for cleanup: nothing can be created in a namespace marked for cleanup, its hold
		// included. Here the name went to another owner.
		again := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns, Labels: map[string]string{testLabel: fixtureID}}}
		if err := admin.Create(ctx, again); err != nil {
			t.Fatal(err)
		}
		if err := createInNamespaceCreatedAgain(ctx, admin, again, &rbacv1.RoleBinding{
			ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: barrier.HoldName, Finalizers: []string{barrier.HoldFinalizer}},
			RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: barrier.InventoryRole},
			Subjects:   []rbacv1.Subject{operatorSubject},
		}); err != nil {
			t.Fatal(err)
		}
	}
	base, err := client.NewWithWatch(operatorCfg, client.Options{Scheme: scheme})
	if err != nil {
		t.Fatal(err)
	}
	var once sync.Once
	v.Client = interceptor.NewClient(base, interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if _, ok := obj.(*rbacv1.RoleBinding); ok && key.Namespace == ns {
				once.Do(recreate)
			}
			return c.Get(ctx, key, obj, opts...)
		},
	})
	if err := v.Finish(ctx, adminStore(), ns); !errors.Is(err, barrier.ErrNotAbsent) {
		t.Fatalf("the proof went on over a namespace created again: %v", err)
	}
	if rb := holdOf(t, ns); !slices.Contains(rb.Finalizers, barrier.HoldFinalizer) {
		t.Fatal("the release of the namespace read removed the finalizer of the hold of the namespace created again")
	}
}

// createInNamespaceCreatedAgain creates obj in ns, a namespace just created again under the name
// of one that was finalized. The API server's NamespaceLifecycle admission reads namespaces
// from its own informer, and looks one up live only when that cache misses it or shows it
// Active after a DELETE. Until the informer sees the old namespace gone, it shows it
// Terminating and refuses a CREATE in the name as "being terminated", although the namespace
// stored is the new one, Active (k8s.io/apiserver v0.34.1,
// pkg/admission/plugin/namespace/lifecycle/admission.go:146-180). No client can observe that
// informer, so the create is sent again while that refusal, and only it, comes back over the
// new namespace. Any other error, or that refusal once the namespace stored is not the new
// one or is not Active, is returned (#1262).
func createInNamespaceCreatedAgain(ctx context.Context, c client.Client, ns *corev1.Namespace, obj client.Object) error {
	deadline := time.Now().Add(30 * time.Second)
	for {
		err := c.Create(ctx, obj.DeepCopyObject().(client.Object))
		if err == nil {
			return nil
		}
		if !apierrors.IsForbidden(err) || !apierrors.HasStatusCause(err, corev1.NamespaceTerminatingCause) {
			return fmt.Errorf("create %s in namespace %s, created again: %w", obj.GetName(), ns.Name, err)
		}
		stored := &corev1.Namespace{}
		if gerr := c.Get(ctx, client.ObjectKey{Name: ns.Name}, stored); gerr != nil {
			return fmt.Errorf("read namespace %s after a refusal of a create in it: %w", ns.Name, gerr)
		}
		if stored.UID != ns.UID || stored.Status.Phase != corev1.NamespaceActive {
			return fmt.Errorf("create in namespace %s refused as terminating, and the namespace stored is %s in phase %s, not the new %s Active: %w",
				ns.Name, stored.UID, stored.Status.Phase, ns.UID, err)
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("the API server's namespace cache still refuses a create in %s after 30s: %w", ns.Name, err)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// controllerDeletesHold plays the namespace controller's listing of a terminating namespace:
// it deletes the hold, which its finalizer keeps until the operator releases it.
func controllerDeletesHold(t *testing.T, namespace string) {
	t.Helper()
	if err := admin.Delete(context.Background(), &rbacv1.RoleBinding{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: barrier.HoldName}}); err != nil && !apierrors.IsNotFound(err) {
		t.Fatal(err)
	}
}

// finalize plays the namespace controller for a deleted namespace whose check found it empty:
// it deletes the hold, which a finalizer may keep, removes the namespace's finalizers and waits
// for it to be gone.
func finalize(t *testing.T, name string) {
	t.Helper()
	ctx := context.Background()
	if err := admin.Delete(ctx, &rbacv1.RoleBinding{ObjectMeta: metav1.ObjectMeta{Namespace: name, Name: barrier.HoldName}}); err != nil && !apierrors.IsNotFound(err) {
		t.Fatal(err)
	}
	ns := &corev1.Namespace{}
	if err := admin.Get(ctx, client.ObjectKey{Name: name}, ns); err != nil {
		t.Fatal(err)
	}
	if ns.DeletionTimestamp == nil {
		t.Fatalf("namespace %s is not being deleted", name)
	}
	ns.Spec.Finalizers = nil
	if err := admin.SubResource("finalize").Update(ctx, ns); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "namespace "+name+" to be gone", func() bool {
		return apierrors.IsNotFound(admin.Get(ctx, client.ObjectKey{Name: name}, &corev1.Namespace{}))
	})
}
