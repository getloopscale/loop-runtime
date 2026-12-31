// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package deliveryadmission_test

import (
	"context"
	"slices"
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
	p.Finalizers = []string{loopruntimev1.CellEnvironmentFinalizer}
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

	live := read()
	live.Finalizers = nil
	expectPolicy(t, "the operator removes the finalizer of a live parameter", c.operator.Update(ctx, live),
		registryWritesPolicy, parameterReleaseMessage)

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

	changed := deleting.DeepCopy()
	changed.Finalizers = nil
	changed.Spec.Epoch = 2
	expectPolicy(t, "the operator changes the spec of a parameter being deleted", c.operator.Update(ctx, changed),
		registryWritesPolicy, parameterReleaseMessage)
	labelled := deleting.DeepCopy()
	labelled.Finalizers = nil
	labelled.Labels = map[string]string{"extra": "true"}
	expectPolicy(t, "the operator labels a parameter being deleted", c.operator.Update(ctx, labelled),
		registryWritesPolicy, parameterReleaseMessage)

	released := deleting.DeepCopy()
	released.Finalizers = nil
	expectAllowed(t, "the operator removes the finalizer of a parameter being deleted", c.operator.Update(ctx, released))
}

// parameterReleaseMessage is how loop-runtime-cell-registry-writes refuses the cell operator.
const parameterReleaseMessage = "The cell operator only removes the parameter's finalizer from a parameter being deleted."
