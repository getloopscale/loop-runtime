// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package cellretirement_test

import (
	"context"
	"slices"
	"testing"

	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/getloopscale/loop-runtime/operators/internal/barrier"
	"github.com/getloopscale/loop-runtime/operators/internal/cellretirement"
	"github.com/getloopscale/loop-runtime/operators/internal/deliveryagent"
	"github.com/getloopscale/loop-runtime/operators/internal/envdeletion"
)

// The retirement acts only on a tombstone that covers the registration's epoch and carries the
// deletion's revision. Without one it reads and writes nothing for the environment: no record,
// no hold, no DELETE. The cell's admission refuses the DELETE without it too; this is the
// controller's own refusal.
func TestRetirementDoesNothingWithoutATombstoneCoveringTheEpoch(t *testing.T) {
	f := newFixture(t, 2)
	for _, tomb := range []struct {
		what            string
		epoch, revision int64
	}{{"no tombstone", 0, 0}, {"a tombstone below the epoch", 1, 4}, {"a tombstone without the deletion's revision", 2, 0}} {
		if tomb.epoch > 0 {
			f.tombstone(t, tomb.epoch, tomb.revision)
		}
		out := f.step(t)
		if out.Phase != envdeletion.PhasePending || out.Reason != cellretirement.ReasonNoTombstone {
			t.Fatalf("%s: the step is %+v, want %s", tomb.what, out, cellretirement.ReasonNoTombstone)
		}
		if _, ok := f.record(t); ok {
			t.Fatalf("%s: the retirement opened a record", tomb.what)
		}
		if deleting(t, f.app) {
			t.Fatalf("%s: the retirement deleted %s", tomb.what, f.app.Name)
		}
	}
}

// A4 and A15 of the tombstone contract: an environment the release operator never wrote for
// has no record. The retirement opens it with the namespaces the label list finds, holds each
// one, records the deletion's key, and closes it before the first DELETE; it ends Deleted at
// that key once the namespaces are collected, which is what the agent confirms on.
func TestRetirementOfAnEnvironmentWithoutARecordEndsDeletedAtTheTombstonesKey(t *testing.T) {
	f := newFixture(t, 2)
	f.tombstone(t, 3, 7)
	if out := f.step(t); out.Phase != envdeletion.PhasePending {
		t.Fatalf("the first step is %+v, want it pending on the namespace's collection", out)
	}
	rec, ok := f.record(t)
	if !ok || rec.Phase != barrier.PhaseClosing || !slices.Equal(rec.Namespaces, []string{f.app.Name}) {
		t.Fatalf("the record is %+v (present %v), want it closing over %s", rec, ok, f.app.Name)
	}
	if rec.Extra[deliveryagent.RetireEpochKey] != "3" || rec.Extra[deliveryagent.RetireRevisionKey] != "7" || rec.Extra[deliveryagent.RetireRestoreGenerationKey] != "4" {
		t.Fatalf("the record holds the retirement %v, want epoch 3 revision 7 restore generation 4", rec.Extra)
	}
	hold := &rbacv1.RoleBinding{}
	if err := admin.Get(context.Background(), client.ObjectKey{Namespace: f.app.Name, Name: barrier.HoldName}, hold); err != nil {
		t.Fatalf("the namespace has no hold of the operator: %v", err)
	}
	if !slices.Equal(hold.Subjects, []rbacv1.Subject{f.operator}) {
		t.Fatalf("the hold binds %v, want the operator", hold.Subjects)
	}
	if !deleting(t, f.app) {
		t.Fatalf("namespace %s was not deleted", f.app.Name)
	}
	collect(t, f.app)
	if out := f.step(t); out.Phase != envdeletion.PhaseDeleted {
		t.Fatalf("the step once the namespace was collected is %+v, want Deleted", out)
	}
	if rec, _ := f.record(t); rec.Phase != barrier.PhaseDeleted || rec.Extra[deliveryagent.RetireRevisionKey] != "7" {
		t.Fatalf("the record is %+v, want it Deleted at revision 7", rec)
	}
	// The proof passes with the namespace still terminating under its labels, released on
	// record: the listing it took found that one namespace, and the record keeps the count.
	if rec, _ := f.record(t); rec.AbsenceListing == nil || rec.AbsenceListing.Namespaces != 1 || rec.AbsenceListing.ResourceVersion == "" {
		t.Fatalf("the Deleted record keeps the listing %+v, want one namespace and the list's resourceVersion", rec.AbsenceListing)
	}
	// The namespace still terminates with the environment's labels: the end is not reported
	// again until it is gone, as the agent confirms only on an empty label list.
	if out := f.step(t); out.Phase != envdeletion.PhasePending || out.Reason != envdeletion.ReasonNamespaceNotExclusive {
		t.Fatalf("a step after the end, the namespace still terminating, is %+v, want it pending", out)
	}
	finalize(t, f.app)
	if out := f.step(t); out.Phase != envdeletion.PhaseDeleted {
		t.Fatalf("a step after the end is %+v, want Deleted again", out)
	}
}

// A tombstone raised after the proof of absence is recorded on the Deleted record, so the
// agent confirms the newer retire too, once no namespace of the environment is left.
func TestRetirementRecordsATombstoneRaisedAfterTheEnd(t *testing.T) {
	f := newFixture(t, 1)
	f.tombstone(t, 1, 2)
	f.step(t)
	collect(t, f.app)
	if out := f.step(t); out.Phase != envdeletion.PhaseDeleted {
		t.Fatalf("the step once the namespace was collected is %+v, want Deleted", out)
	}
	finalize(t, f.app)
	f.tombstone(t, 2, 5)
	if out := f.step(t); out.Phase != envdeletion.PhaseDeleted {
		t.Fatalf("the step after the tombstone was raised is %+v, want Deleted", out)
	}
	if rec, _ := f.record(t); rec.Extra[deliveryagent.RetireEpochKey] != "2" || rec.Extra[deliveryagent.RetireRevisionKey] != "5" {
		t.Fatalf("the record holds the retirement %v, want epoch 2 revision 5", rec.Extra)
	}
}

// A15 of the tombstone contract: an environment whose record the release operator opened
// without a hold is held by the retirement before the close, and retired to absence.
func TestRetirementHoldsAnOpenRecordsNamespacesBeforeTheClose(t *testing.T) {
	f := newFixture(t, 1)
	if err := f.writes.Open(context.Background(), f.environment, 1, f.app.Name); err != nil {
		t.Fatal(err)
	}
	f.tombstone(t, 1, 2)
	f.step(t)
	hold := &rbacv1.RoleBinding{}
	if err := admin.Get(context.Background(), client.ObjectKey{Namespace: f.app.Name, Name: barrier.HoldName}, hold); err != nil {
		t.Fatalf("the namespace has no hold of the operator: %v", err)
	}
	collect(t, f.app)
	if out := f.step(t); out.Phase != envdeletion.PhaseDeleted {
		t.Fatalf("the step once the namespace was collected is %+v, want Deleted", out)
	}
}

// A5 of the tombstone contract: a namespace the label list finds that the record does not
// name, or one the record names that the label list does not find before the close, stops the
// retirement with nothing deleted, and the reason names both lists.
func TestRetirementDeletesNothingWhenTheLabelListAndTheRecordDisagree(t *testing.T) {
	f := newFixture(t, 1)
	if err := f.writes.Open(context.Background(), f.environment, 1, f.app.Name, f.app.Name+"-gone"); err != nil {
		t.Fatal(err)
	}
	f.tombstone(t, 1, 2)
	out := f.step(t)
	if out.Phase != envdeletion.PhasePending || out.Reason != envdeletion.ReasonNamespaceNotExclusive {
		t.Fatalf("the step is %+v, want %s", out, envdeletion.ReasonNamespaceNotExclusive)
	}
	if deleting(t, f.app) || deletes.has("/api/v1/namespaces/"+f.app.Name) {
		t.Fatalf("namespace %s was deleted though the record names another", f.app.Name)
	}
	if rec, _ := f.record(t); rec.Phase != barrier.PhaseOpen {
		t.Fatalf("the record is %s, want it left open", rec.Phase)
	}

	g := newFixture(t, 1)
	if err := g.writes.Open(context.Background(), g.environment, 1, "another-namespace"); err != nil {
		t.Fatal(err)
	}
	g.tombstone(t, 1, 2)
	if out := g.step(t); out.Reason != envdeletion.ReasonNamespaceNotExclusive {
		t.Fatalf("the step with a namespace off the record is %+v, want %s", out, envdeletion.ReasonNamespaceNotExclusive)
	}
	if deleting(t, g.app) {
		t.Fatalf("namespace %s was deleted though the record does not name it", g.app.Name)
	}

	// After the close, a namespace the label list finds that the record does not name stops
	// the retirement too, though every namespace the record names is held and could go.
	h := newFixture(t, 1)
	ctx := context.Background()
	if err := h.writes.Open(ctx, h.environment, 1, h.app.Name); err != nil {
		t.Fatal(err)
	}
	w := &barrier.Writer{Client: h.writes.Client, Dynamic: h.retirer.Dynamic, Record: h.writes, Environment: h.environment, Generation: 1}
	if err := w.Hold(ctx, h.app.Name, h.operator); err != nil {
		t.Fatal(err)
	}
	if err := h.writes.Close(ctx, h.environment); err != nil {
		t.Fatal(err)
	}
	stray := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: h.app.Name + "-stray", Labels: map[string]string{
		deliveryagent.DeliveryNamespaceLabel: "true", barrier.EnvironmentLabel: h.environment,
	}}}
	if err := admin.Create(ctx, stray); err != nil {
		t.Fatal(err)
	}
	h.tombstone(t, 1, 2)
	if out := h.step(t); out.Reason != envdeletion.ReasonNamespaceNotExclusive {
		t.Fatalf("the step after the close with a namespace off the record is %+v, want %s", out, envdeletion.ReasonNamespaceNotExclusive)
	}
	if deleting(t, h.app) {
		t.Fatalf("namespace %s was deleted though the label list finds %s off the record", h.app.Name, stray.Name)
	}
}

// An environment the cell never provisioned (its namespace never created, or gone before the
// release operator wrote for it) has no record and no labelled namespace. The retirement opens
// its record over no namespace, and the barrier proves it absent on a live list: it ends
// Deleted at the tombstone's key, which is what the agent confirms on.
func TestRetirementOfAnEnvironmentWithNoNamespaceEndsDeleted(t *testing.T) {
	f := newFixture(t, 2)
	ctx := context.Background()
	if err := admin.Delete(ctx, f.app); err != nil {
		t.Fatal(err)
	}
	finalize(t, f.app)
	f.tombstone(t, 2, 5)
	var out envdeletion.Outcome
	for range 3 {
		if out = f.step(t); out.Phase == envdeletion.PhaseDeleted {
			break
		}
	}
	if out.Phase != envdeletion.PhaseDeleted {
		t.Fatalf("the step is %+v, want Deleted", out)
	}
	rec, ok := f.record(t)
	if !ok || rec.Phase != barrier.PhaseDeleted || len(rec.Namespaces) != 0 || rec.Extra[deliveryagent.RetireRevisionKey] != "5" {
		t.Fatalf("the record is %+v (present %v), want it Deleted over no namespace at revision 5", rec, ok)
	}
}
