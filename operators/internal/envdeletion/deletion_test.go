// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package envdeletion_test

import (
	"context"
	"slices"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	loopruntimev1 "github.com/getloopscale/loop-runtime/operators/api/v1"
	"github.com/getloopscale/loop-runtime/operators/internal/barrier"
	"github.com/getloopscale/loop-runtime/operators/internal/envdeletion"
)

// A CREATE of the operator the barrier admitted before the environment closed, and that the
// API server has not stored yet, keeps the deletion pending: no namespace is deleted, the
// record does not reach Deleted, and the step says why (EvidenceUnavailable) and which attempt
// it waits for. Once the CREATE is stored, a read of its UID ends the attempt, and the
// deletion goes on to the end with nothing left in either namespace, the late object included.
func TestAdmittedCreateHeldDuringTheDeletionKeepsItPending(t *testing.T) {
	f := newFixture(t, fixtureOptions{})
	ctx := context.Background()
	reached, release := holdWrite(t, "late-config")
	stored := make(chan error, 1)
	go func() {
		_, err := f.writer.Create(ctx, &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: f.app.Name, Name: "late-config"}})
		stored <- err
	}()
	<-reached
	// The API server calls the validating webhooks in parallel: the CREATE is admitted once
	// the barrier has put it on record.
	f.awaitPending(t, "late-config")

	out := f.step(t, f.namespaces())
	if out.Phase != envdeletion.PhasePending || out.Reason != envdeletion.ReasonEvidenceUnavailable {
		t.Fatalf("the step with a CREATE admitted and not stored: %+v; want %s with %s", out, envdeletion.PhasePending, envdeletion.ReasonEvidenceUnavailable)
	}
	if len(out.Open) != 1 || out.Open[0].Name != "late-config" || out.Open[0].Verb != barrier.VerbCreate {
		t.Fatalf("the step waits for %+v; want the CREATE of late-config", out.Open)
	}
	for _, ns := range []*corev1.Namespace{f.app, f.run} {
		if deleting(t, ns) {
			t.Fatalf("namespace %s was deleted while a CREATE admitted in the environment may still be stored", ns.Name)
		}
	}
	if r := f.record(t); r.Phase != barrier.PhaseClosing || len(r.Pending) != 1 {
		t.Fatalf("the record is %s with %d pending; want Closing with the held CREATE", r.Phase, len(r.Pending))
	}

	release()
	if err := <-stored; err != nil {
		t.Fatalf("the held CREATE, admitted before the close: %v", err)
	}
	out = f.step(t, f.namespaces())
	if out.Phase != envdeletion.PhasePending || out.Reason != envdeletion.ReasonAbsenceNotProven {
		t.Fatalf("the step once the CREATE ended: %+v; want %s until the namespaces are empty", out, envdeletion.ReasonAbsenceNotProven)
	}
	collect(t, f.app)
	collect(t, f.run)
	if out = f.step(t, f.namespaces()); out.Phase != envdeletion.PhaseDeleted {
		t.Fatalf("the step once the namespace controller collected the namespaces: %+v", out)
	}
	if r := f.record(t); r.Phase != barrier.PhaseDeleted {
		t.Fatalf("the record is %s; want Deleted", r.Phase)
	}
	for _, ns := range []*corev1.Namespace{f.app, f.run} {
		if l := left(t, ns); len(l) > 0 {
			t.Fatalf("namespace %s still holds %v after the deletion", ns.Name, l)
		}
	}
}

// The releases of the environment go with the collection of their namespace, never by a
// DELETE of the operator: the step keeps the release's finalizer while the namespace
// controller has not deleted the release, and removes it, conditional on the version it
// read, once the namespace terminates and the release is being deleted.
func TestTerminatingNamespaceTakesTheReleases(t *testing.T) {
	f := newFixture(t, fixtureOptions{})
	mark := requests.mark()
	if out := f.step(t, f.namespaces()); out.Phase != envdeletion.PhasePending {
		t.Fatalf("the first step: %+v", out)
	}
	rel, ok := f.liveRelease(t)
	if !ok || !slices.Contains(rel.Finalizers, loopruntimev1.EnvironmentReleaseFinalizer) {
		t.Fatalf("the release lost its finalizer before the namespace controller deleted it: %+v", rel)
	}
	collect(t, f.app)
	collect(t, f.run)
	if rel, ok := f.liveRelease(t); !ok || rel.DeletionTimestamp == nil {
		t.Fatalf("the namespace controller's DELETE of the release did not wait on its finalizer: %+v", rel)
	}
	if out := f.step(t, f.namespaces()); out.Phase != envdeletion.PhaseDeleted {
		t.Fatalf("the step once the namespaces were collected: %+v", out)
	}
	if _, ok := f.liveRelease(t); ok {
		t.Fatal("the release is still stored after the deletion")
	}
	for _, p := range deletes(requests.since(mark)) {
		if strings.Contains(p, "/environmentreleases") {
			t.Fatalf("the operator sent DELETE %s; releases go only with their namespace", p)
		}
	}
}

// A namespace someone else deletes before the step reaches it still goes on record as
// deleting, by its UID, so the barrier admits the removal of the finalizer of its release and
// the deletion ends (#1528). Without the record's entry the removal, which names no attempt,
// is refused on every step and the namespace never terminates.
func TestNamespaceAnotherWriterDeletesStillTakesItsReleases(t *testing.T) {
	f := newFixture(t, fixtureOptions{})
	if err := admin.Delete(context.Background(), f.app); err != nil {
		t.Fatal(err)
	}
	mark := requests.mark()
	f.step(t, f.namespaces())
	for _, p := range deletes(requests.since(mark)) {
		if p == "/api/v1/namespaces/"+f.app.Name {
			t.Fatalf("the operator sent DELETE %s of a namespace already being deleted", p)
		}
	}
	collect(t, f.app)
	collect(t, f.run)
	if out := f.step(t, f.namespaces()); out.Phase != envdeletion.PhaseDeleted {
		t.Fatalf("the step once the namespaces were collected: %+v", out)
	}
	if uid, ok := f.record(t).DeletingUID(f.app.Name); !ok || uid != f.app.UID {
		t.Fatalf("the record holds the deletion of %s as %q, want its UID %s", f.app.Name, uid, f.app.UID)
	}
	if _, ok := f.liveRelease(t); ok {
		t.Fatal("the release is still stored after the deletion")
	}
}

// The application namespace is deleted before the execution namespace, whatever the order
// the registration lists them in.
func TestApplicationNamespaceIsDeletedFirst(t *testing.T) {
	f := newFixture(t, fixtureOptions{})
	mark := requests.mark()
	f.step(t, f.namespaces())
	var order []string
	for _, p := range deletes(requests.since(mark)) {
		if name, ok := strings.CutPrefix(p, "/api/v1/namespaces/"); ok && !strings.Contains(name, "/") {
			order = append(order, name)
		}
	}
	if want := []string{f.app.Name, f.run.Name}; !slices.Equal(order, want) {
		t.Fatalf("the namespaces were deleted in the order %v; want %v", order, want)
	}
}

// A namespace that is not the one the registration authorized (another UID under its name)
// is never deleted, and neither is the other namespace of the environment.
func TestNamespaceOfAnotherIdentityIsNotDeleted(t *testing.T) {
	f := newFixture(t, fixtureOptions{})
	ns := f.namespaces()
	for i := range ns {
		if ns[i].Role == loopruntimev1.NamespaceRoleApp {
			ns[i].UID = "00000000-0000-0000-0000-000000000000"
		}
	}
	out := f.step(t, ns)
	if out.Phase != envdeletion.PhasePending || out.Reason != envdeletion.ReasonNamespaceNotExclusive {
		t.Fatalf("the step on a namespace of another UID: %+v; want %s", out, envdeletion.ReasonNamespaceNotExclusive)
	}
	for _, n := range []*corev1.Namespace{f.app, f.run} {
		if deleting(t, n) {
			t.Fatalf("namespace %s was deleted though the application namespace is not the one authorized", n.Name)
		}
	}
}

// A namespace of the environment that the registration does not authorize, or one the
// registration authorizes and the record does not name, stops the deletion before any DELETE.
func TestNamespacesMustBeTheRecordsAndTheRegistrations(t *testing.T) {
	f := newFixture(t, fixtureOptions{})
	only := []loopruntimev1.AuthorizedNamespace{}
	for _, n := range f.namespaces() {
		if n.Role == loopruntimev1.NamespaceRoleApp {
			only = append(only, n)
		}
	}
	out := f.step(t, only)
	if out.Phase != envdeletion.PhasePending || out.Reason != envdeletion.ReasonNamespaceNotExclusive {
		t.Fatalf("the step with a namespace on record the registration leaves out: %+v; want %s", out, envdeletion.ReasonNamespaceNotExclusive)
	}
	if deleting(t, f.app) || deleting(t, f.run) {
		t.Fatal("a namespace was deleted though the record and the registration disagree")
	}
}

// A namespace without the operator's hold is never deleted: the operator could not list it
// as it terminates, and its absence could never be proved.
func TestNamespaceWithoutItsHoldIsNotDeleted(t *testing.T) {
	f := newFixture(t, fixtureOptions{unheld: []loopruntimev1.NamespaceRole{loopruntimev1.NamespaceRoleRun}})
	out := f.step(t, f.namespaces())
	if out.Phase != envdeletion.PhasePending || out.Reason != envdeletion.ReasonNamespaceNotExclusive {
		t.Fatalf("the step with an unheld namespace: %+v; want %s", out, envdeletion.ReasonNamespaceNotExclusive)
	}
	if deleting(t, f.app) || deleting(t, f.run) {
		t.Fatal("a namespace was deleted though the execution namespace has no hold")
	}
}
