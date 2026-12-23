// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package barrier_test

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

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
	env := "platform-env"
	if err := adminStore().Open(context.Background(), env, 1, platformNamespace); !errors.Is(err, barrier.ErrOutsideEnvironment) {
		t.Fatalf("an environment was opened in the platform namespace: %v", err)
	}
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
	if rb := holdOf(t, env); slices.Contains(rb.Finalizers, barrier.HoldFinalizer) {
		t.Fatal("the environment ended and its namespace is still held")
	}
	if r := record(t, env); !slices.Equal(r.Released, []string{env}) || r.Phase != barrier.PhaseDeleted {
		t.Fatalf("the record is %s with %v released", r.Phase, r.Released)
	}
}

// A release on record whose finalizer removal was lost (the operator stopped in between) is
// completed by the next pass: the namespace is not left held for ever.
func TestReleaseOnRecordIsCompleted(t *testing.T) {
	ctx := context.Background()
	env := closedAndEmpty(t, "completed")
	if err := adminStore().MarkReleased(ctx, env, env); err != nil {
		t.Fatal(err)
	}
	if err := verifier(t).Finish(ctx, adminStore(), env); err != nil {
		t.Fatal(err)
	}
	if rb := holdOf(t, env); slices.Contains(rb.Finalizers, barrier.HoldFinalizer) {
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
	if err := admin.Delete(ctx, rb); err != nil {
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
