// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package deliveryadmission_test

import (
	"context"
	"slices"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	loopruntimev1 "github.com/getloopscale/loop-runtime/operators/api/v1"
)

// The delivery policies resolve their parameter in the request's namespace and deny without
// it, the namespace controller included (TestNamespaceTeardownNeedsTheParameterHeld). The
// tenant controller therefore writes every CellEnvironment with its finalizer, and puts it
// back on one written before the finalizer existed, so the parameter outlives everything the
// policies judge in a namespace that goes away (#2030).
func TestTheTenantControllerWritesTheParameterWithItsFinalizer(t *testing.T) {
	c := startCell(t)
	c.waitForPolicies(t)
	c.awaitRegistryPolicies(t)
	ctx := context.Background()
	tc := newTenantController(t, c, c.ctrlRuntime(t), deliveryRecord(deliveredCell, 1), loopruntimev1.CellDeliveryOperator)
	if cond, err := tc.reconcile(t); err != nil || cond == nil || cond.Status != metav1.ConditionTrue {
		t.Fatalf("reconcile: %v, namespace condition %+v, want True", err, cond)
	}
	key := client.ObjectKey{Namespace: deliveredNamespace, Name: loopruntimev1.CellEnvironmentParameterName}
	p := &loopruntimev1.CellEnvironment{}
	if err := c.admin.Get(ctx, key, p); err != nil {
		t.Fatalf("the parameter of the delivery namespace: %v", err)
	}
	if !slices.Equal(p.Finalizers, []string{loopruntimev1.CellEnvironmentFinalizer}) {
		t.Fatalf("the tenant controller created the parameter with the finalizers %v, want %s", p.Finalizers, loopruntimev1.CellEnvironmentFinalizer)
	}

	// A parameter the tenant controller wrote before it held one gets the finalizer at the
	// next reconcile.
	p.Finalizers = nil
	if err := c.registry.Update(ctx, p); err != nil {
		t.Fatalf("take the finalizer off the parameter as an older tenant controller left it: %v", err)
	}
	if cond, err := tc.reconcile(t); err != nil || cond.Status != metav1.ConditionTrue {
		t.Fatalf("reconcile over a parameter without the finalizer: %v, namespace condition %+v, want True", err, cond)
	}
	if err := c.admin.Get(ctx, key, p); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(p.Finalizers, []string{loopruntimev1.CellEnvironmentFinalizer}) {
		t.Fatalf("the parameter has the finalizers %v after the reconcile, want %s back", p.Finalizers, loopruntimev1.CellEnvironmentFinalizer)
	}
}

// The cell operator's retirement releases the parameter once it proved the namespace empty:
// it may remove the parameter's finalizer, and nothing else, from a parameter the namespace
// controller is deleting. A live parameter, and any other change, stay the registry writer's.
func TestTheCellOperatorOnlyReleasesAParameterBeingDeleted(t *testing.T) {
	c := startCell(t)
	c.waitForPolicies(t)
	c.awaitRegistryPolicies(t)
	ctx := context.Background()
	const name = "parameter-release"
	ns := deliveryNamespace(name, tenantA.EnvironmentUID)
	mustCreate(t, c.registry, ns)
	p := param(name, string(ns.UID), tenantA, 1, loopruntimev1.NamespaceRoleApp, nil)
	// Another component's finalizer next to the parameter's own: the operator may not touch it.
	const other = "example.com/other"
	p.Finalizers = []string{loopruntimev1.CellEnvironmentFinalizer, other}
	mustCreate(t, c.registry, p)
	c.awaitParameter(t, name, tenantA, 1)
	expectAllowed(t, "agent creates a release", c.agent.Create(ctx, release(name, "r1", tenantA, 1, 1)))
	key := client.ObjectKeyFromObject(p)
	read := func() *loopruntimev1.CellEnvironment {
		t.Helper()
		got := &loopruntimev1.CellEnvironment{}
		if err := c.operator.Get(ctx, key, got); err != nil {
			t.Fatal(err)
		}
		return got
	}

	// Each refused write starts from the same parameter: if a write the policy should refuse goes
	// through, the registry writer puts the finalizers back before the next one.
	both := []string{loopruntimev1.CellEnvironmentFinalizer, other}
	restore := func() {
		t.Helper()
		got := read()
		if slices.Equal(got.Finalizers, both) {
			return
		}
		got.Finalizers = both
		if err := c.registry.Update(ctx, got); err != nil {
			t.Fatalf("the registry writer puts the finalizers back: %v", err)
		}
	}
	// The API server lets anyone with update add a finalizer to a live object; the policy does
	// not let the operator, nor remove its own, nor swap its own for another.
	for _, live := range []struct {
		what       string
		finalizers []string
	}{
		{"removes the finalizer of a live parameter", []string{other}},
		{"adds a finalizer to a live parameter", []string{loopruntimev1.CellEnvironmentFinalizer, other, "example.com/new"}},
		{"swaps its finalizer for another on a live parameter", []string{other, "example.com/new"}},
	} {
		changed := read()
		changed.Finalizers = live.finalizers
		expectPolicy(t, "the operator "+live.what, c.operator.Update(ctx, changed), registryWritesPolicy, parameterReleaseMessage)
		restore()
	}

	// The operator holds no patch on parameters: RBAC refuses every patch before the policy.
	patched := read()
	patched.Finalizers = []string{other}
	expectRBAC(t, "the operator patches the finalizer off a live parameter", c.operator.Patch(ctx, patched, client.MergeFrom(read())))

	if err := c.admin.Delete(ctx, ns); err != nil {
		t.Fatal(err)
	}
	c.awaitNamespaceDeletionSeen(t, name, "r1")
	if err := c.as(namespaceControllerUser).Delete(ctx, &loopruntimev1.CellEnvironment{ObjectMeta: metav1.ObjectMeta{Namespace: name, Name: loopruntimev1.CellEnvironmentParameterName}}); err != nil {
		t.Fatalf("the namespace controller deletes the parameter: %v", err)
	}
	deleting := read()
	if deleting.DeletionTimestamp == nil {
		t.Fatal("the parameter is not being deleted after the namespace controller's DELETE")
	}

	// Along with the release of its own finalizer, or alone, the operator changes nothing else of
	// a parameter being deleted: the policy refuses each update, and RBAC each patch.
	owner := metav1.OwnerReference{APIVersion: "v1", Kind: "Namespace", Name: name, UID: ns.UID}
	for what, change := range map[string]func(*loopruntimev1.CellEnvironment){
		"changes the spec of": func(e *loopruntimev1.CellEnvironment) { e.Finalizers = []string{other}; e.Spec.Epoch = 2 },
		"labels": func(e *loopruntimev1.CellEnvironment) {
			e.Finalizers = []string{other}
			e.Labels = map[string]string{"extra": "true"}
		},
		"annotates": func(e *loopruntimev1.CellEnvironment) {
			e.Finalizers = []string{other}
			e.Annotations = map[string]string{"extra": "true"}
		},
		"gives an owner to": func(e *loopruntimev1.CellEnvironment) {
			e.Finalizers = []string{other}
			e.OwnerReferences = []metav1.OwnerReference{owner}
		},
		"removes another finalizer of": func(e *loopruntimev1.CellEnvironment) {
			e.Finalizers = []string{loopruntimev1.CellEnvironmentFinalizer}
		},
		"removes both finalizers of": func(e *loopruntimev1.CellEnvironment) { e.Finalizers = nil },
	} {
		updated := deleting.DeepCopy()
		change(updated)
		expectPolicy(t, "the operator "+what+" a parameter being deleted, by update", c.operator.Update(ctx, updated),
			registryWritesPolicy, parameterReleaseMessage)
		patched := read()
		change(patched)
		expectRBAC(t, "the operator "+what+" a parameter being deleted, by patch", c.operator.Patch(ctx, patched, client.MergeFrom(read())))
	}
	// No one adds a finalizer to an object being deleted: the API server refuses it before
	// admission, so the policy needs no rule of its own for it.
	added := deleting.DeepCopy()
	added.Finalizers = []string{other, "example.com/new"}
	if err := c.operator.Update(ctx, added); err == nil || !strings.Contains(err.Error(), "no new finalizers can be added if the object is being deleted") {
		t.Errorf("the operator adds a finalizer to a parameter being deleted: %v, want the API server's refusal", err)
	}

	released := read()
	released.Finalizers = []string{other}
	expectAllowed(t, "the operator removes its finalizer from a parameter being deleted", c.operator.Update(ctx, released))
	if got := read().Finalizers; !slices.Equal(got, []string{other}) {
		t.Fatalf("the parameter keeps the finalizers %v after the release, want only %s", got, other)
	}
}

// parameterReleaseMessage is how loop-runtime-cell-registry-writes refuses the cell operator.
const parameterReleaseMessage = "The cell operator only removes the parameter's finalizer from a parameter being deleted."
