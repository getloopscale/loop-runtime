// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package deliveryadmission_test

import (
	"context"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	loopruntimev1 "github.com/getloopscale/loop-runtime/operators/api/v1"
)

// retiredNamespacesPolicy holds the cell operator's DELETE of a delivery namespace to an
// environment whose registration carries a tombstone covering its epoch.
const retiredNamespacesPolicy = "loop-runtime-cell-operator-retired-namespaces"

// register writes, as the registry writer, the registration of a delivery namespace at epoch.
func (c *cell) register(t *testing.T, ns *corev1.Namespace, id loopruntimev1.EnvironmentIdentity, epoch int64) *loopruntimev1.EnvironmentRegistration {
	t.Helper()
	reg := &loopruntimev1.EnvironmentRegistration{
		ObjectMeta: metav1.ObjectMeta{Name: ns.Name, Namespace: platformNamespace},
		Spec: loopruntimev1.EnvironmentRegistrationSpec{Identity: id, CellID: "cell-0", Epoch: epoch,
			Namespaces:       []loopruntimev1.AuthorizedNamespace{{Name: ns.Name, UID: string(ns.UID), Role: loopruntimev1.NamespaceRoleApp}},
			ExecutionProfile: testProfile, Limits: testLimits, References: testReferences},
	}
	mustCreate(t, c.registry, reg)
	return reg
}

// tombstone raises, as the registry writer, the registration's tombstone to the key (epoch, revision).
func (c *cell) tombstone(t *testing.T, reg *loopruntimev1.EnvironmentRegistration, epoch, revision int64) {
	t.Helper()
	if err := c.registry.Get(context.Background(), client.ObjectKeyFromObject(reg), reg); err != nil {
		t.Fatal(err)
	}
	reg.Spec.Tombstone = &loopruntimev1.EnvironmentTombstone{DeletedUpToEpoch: epoch, DeletedAtRevision: revision}
	if err := c.registry.Update(context.Background(), reg); err != nil {
		t.Fatalf("write the tombstone at epoch %d revision %d: %v", epoch, revision, err)
	}
}

// awaitAllowed repeats a dry-run write until the API server admits it: the policies read the
// registrations from an informer, so a tombstone written a moment ago may not be seen yet.
func awaitAllowed(t *testing.T, what string, probe func() error) {
	t.Helper()
	deadline := time.Now().Add(propagationDeadline)
	for {
		v := classify(probe())
		if v.cause == "allowed" {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s was not admitted within %s; last answer: %s", what, propagationDeadline, v)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// The cell's retirement deletes an environment's delivery namespaces as the operator, and only
// once core recorded the deletion: the environment's registration carries a tombstone that
// covers its epoch. Every delivery namespace has a registration, written before the namespace,
// so the rule holds for each of them. A registration without a tombstone, or with one below its
// epoch, refuses the DELETE, and a tombstone of one environment never lets another go.
func TestOperatorDeletesADeliveryNamespaceOnlyUnderATombstoneCoveringItsEpoch(t *testing.T) {
	c := startCell(t)
	c.waitForPolicies(t)
	ctx := context.Background()

	a := c.namespace(t, "shop-production-a", tenantA, 2, loopruntimev1.NamespaceRoleApp)
	regA := c.register(t, a, tenantA, 2)
	b := deliveryNamespace("shop-production-b", tenantB.EnvironmentUID)
	b.Labels["runtime.getloopscale.com/tenant"] = tenantB.TenantID
	mustCreate(t, c.registry, b)
	c.register(t, b, tenantB, 1)

	deleteA := func() error { return c.operator.Delete(ctx, a.DeepCopy(), client.DryRunAll) }
	deleteB := func() error { return c.operator.Delete(ctx, b.DeepCopy(), client.DryRunAll) }

	c.awaitRefusal(t, "a registration without a tombstone", deleteA, retiredNamespacesPolicy, "no tombstone covering its epoch 2")

	c.tombstone(t, regA, 1, 4)
	c.awaitRefusal(t, "a tombstone below the registration's epoch", deleteA, retiredNamespacesPolicy, "no tombstone covering its epoch 2")

	c.tombstone(t, regA, 2, 5)
	awaitAllowed(t, "the operator's DELETE under a tombstone covering the epoch", deleteA)
	expectPolicy(t, "the operator deletes another environment's namespace", deleteB(), retiredNamespacesPolicy, "no tombstone covering its epoch 1")
	expectAllowed(t, "the operator deletes the namespace of the tombstoned environment", c.operator.Delete(ctx, a.DeepCopy()))
}
