// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package cellretirement_test

import (
	"context"
	"slices"
	"strings"
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"

	loopruntimev1 "github.com/getloopscale/loop-runtime/operators/api/v1"
	"github.com/getloopscale/loop-runtime/operators/internal/barrier"
	"github.com/getloopscale/loop-runtime/operators/internal/envdeletion"
)

// The namespace's CellEnvironment is the delivery policies' parameter, and they deny every
// write without it, the namespace controller's deletes and the release of the hold among
// them (#2030). The tenant controller holds it with a finalizer; the retirement proves the
// namespace empty with the parameter still there, and only then releases it, so the namespace
// controller can end the namespace.
func TestRetirementReleasesTheParameterOnlyAfterTheProofOfAbsence(t *testing.T) {
	f := newFixture(t, 2)
	ctx := context.Background()
	p, err := f.reg.ParameterFor(f.app.Name)
	if err != nil {
		t.Fatal(err)
	}
	p.Finalizers = []string{loopruntimev1.CellEnvironmentFinalizer}
	if err := admin.Create(ctx, p); err != nil {
		t.Fatalf("create the namespace's parameter as the registry writer does: %v", err)
	}
	key := client.ObjectKeyFromObject(p)
	finalizers := func() ([]string, bool) {
		t.Helper()
		got := &loopruntimev1.CellEnvironment{}
		err := admin.Get(ctx, key, got)
		if apierrors.IsNotFound(err) {
			return nil, false
		}
		if err != nil {
			t.Fatal(err)
		}
		return got.Finalizers, true
	}

	f.tombstone(t, 3, 7)
	if out := f.step(t); out.Phase != envdeletion.PhasePending {
		t.Fatalf("the first step is %+v, want it pending on the namespace's collection", out)
	}
	if !deleting(t, f.app) {
		t.Fatalf("namespace %s was not deleted", f.app.Name)
	}
	// The namespace controller empties the namespace, the parameter with it: the parameter
	// stays, being deleted, until its finalizer goes.
	collect(t, f.app)
	if err := admin.Delete(ctx, p); err != nil {
		t.Fatalf("delete the parameter as the namespace controller does: %v", err)
	}
	if got, ok := finalizers(); !ok || !slices.Equal(got, []string{loopruntimev1.CellEnvironmentFinalizer}) {
		t.Fatalf("the parameter has the finalizers %v (present %v) before the proof, want it held", got, ok)
	}

	// Before the proof the barrier refuses the operator's release of the parameter: only a
	// Deleted record admits it.
	early := &loopruntimev1.CellEnvironment{}
	if err := f.retirer.Client.Get(ctx, key, early); err != nil {
		t.Fatal(err)
	}
	early.Finalizers = nil
	if err := f.retirer.Client.Update(ctx, early); !apierrors.IsForbidden(err) || !strings.Contains(err.Error(), "released only once the environment is Deleted") {
		t.Fatalf("the operator's release of the parameter before the proof answered %v, want the barrier's refusal", err)
	}

	if out := f.step(t); out.Phase != envdeletion.PhaseDeleted {
		t.Fatalf("the step once the namespace was collected is %+v, want Deleted: the proof counts the parameter it must outlive", out)
	}
	if rec, _ := f.record(t); rec.Phase != barrier.PhaseDeleted {
		t.Fatalf("the record is %+v, want it Deleted", rec)
	}

	// The namespace still terminates, on the parameter alone: the retirement releases it.
	if out := f.step(t); out.Phase != envdeletion.PhasePending || out.Reason != envdeletion.ReasonNamespaceNotExclusive {
		t.Fatalf("a step after the end, the namespace still terminating, is %+v, want it pending", out)
	}
	if got, ok := finalizers(); ok {
		t.Fatalf("the parameter is still there with the finalizers %v after the proof, want it released and gone", got)
	}
	finalize(t, f.app)
	if out := f.step(t); out.Phase != envdeletion.PhaseDeleted {
		t.Fatalf("a step after the namespace went is %+v, want Deleted", out)
	}
}

// A parameter nobody is deleting keeps its finalizer: the retirement releases only one the
// namespace controller is deleting, in a namespace the Deleted record released.
func TestRetirementKeepsTheFinalizerOfAParameterNotBeingDeleted(t *testing.T) {
	f := newFixture(t, 2)
	ctx := context.Background()
	p, err := f.reg.ParameterFor(f.app.Name)
	if err != nil {
		t.Fatal(err)
	}
	p.Finalizers = []string{loopruntimev1.CellEnvironmentFinalizer}
	if err := admin.Create(ctx, p); err != nil {
		t.Fatal(err)
	}
	f.tombstone(t, 3, 7)
	f.step(t)
	collect(t, f.app)
	if out := f.step(t); out.Phase != envdeletion.PhaseDeleted {
		t.Fatalf("the step once the namespace was collected is %+v, want Deleted", out)
	}
	f.step(t)
	got := &loopruntimev1.CellEnvironment{}
	if err := admin.Get(ctx, client.ObjectKeyFromObject(p), got); err != nil {
		t.Fatalf("the parameter nobody deleted: %v", err)
	}
	if !slices.Equal(got.Finalizers, []string{loopruntimev1.CellEnvironmentFinalizer}) {
		t.Fatalf("the parameter nobody deleted has the finalizers %v, want it held", got.Finalizers)
	}
}
