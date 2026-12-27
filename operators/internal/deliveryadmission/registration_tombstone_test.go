// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package deliveryadmission_test

import (
	"context"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apiequality "k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	loopruntimev1 "github.com/getloopscale/loop-runtime/operators/api/v1"
	"github.com/getloopscale/loop-runtime/operators/internal/environment"
)

// tombstoneNamespacesPolicy refuses a delivery namespace of an environment whose registration
// holds a tombstone that covers its epoch (vap-cell-registry.yaml).
const tombstoneNamespacesPolicy = "loop-runtime-delivery-namespace-tombstone"

// setDeliveryRecord replaces the delivery block of the environment's entry on the tenant.
func (tc *tenantController) setDeliveryRecord(t *testing.T, block *loopruntimev1.EnvironmentDelivery) {
	t.Helper()
	ctx := context.Background()
	var tenant loopruntimev1.Tenant
	if err := tc.mgmt.Get(ctx, client.ObjectKey{Name: deliveredTenant, Namespace: "default"}, &tenant); err != nil {
		t.Fatal(err)
	}
	tenant.Spec.Environments[0].Delivery = block
	if err := tc.mgmt.Update(ctx, &tenant); err != nil {
		t.Fatal(err)
	}
}

// deletedRecord is the delivery record at epoch with the API's deletion marker at that epoch.
func deletedRecord(epoch int64) *loopruntimev1.EnvironmentDelivery {
	block := deliveryRecord(deliveredCell, epoch)
	block.Deletion = &loopruntimev1.EnvironmentDeletion{Epoch: epoch, Revision: 7, Cells: []string{deliveredCell}}
	return block
}

// awaitNamespaceRefused returns once creating the namespace as the registry writer is refused
// by the tombstone policy: the API server reads registrations from an informer.
func (c *cell) awaitNamespaceRefused(t *testing.T, ns *corev1.Namespace) {
	t.Helper()
	deadline := time.Now().Add(propagationDeadline)
	for {
		err := c.registry.Create(context.Background(), ns.DeepCopy(), client.DryRunAll)
		if v := classify(err); v.cause == "admission" && v.policy == tombstoneNamespacesPolicy {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("creating %s under a tombstone: %v, want a refusal by %s", ns.Name, err, tombstoneNamespacesPolicy)
		}
		time.Sleep(200 * time.Millisecond)
	}
}

// A deletion recorded before the cell ever had the environment leaves a registration that
// holds only the tombstone, and nothing else: no namespace, policy or parameter.
func TestADeletionTombstonesACellThatNeverHadTheEnvironment(t *testing.T) {
	c := startCell(t)
	c.waitForPolicies(t)
	c.awaitRegistryPolicies(t)
	tc := newTenantController(t, c, c.ctrlRuntime(t), deletedRecord(2), loopruntimev1.CellDeliveryOperator)

	cond, err := tc.reconcile(t)
	expectReason(t, "a deleted environment", cond, err, environment.ReasonEnvironmentDeleted)

	reg, err := registrationOf(t, c)
	if err != nil {
		t.Fatalf("the registration: %v", err)
	}
	if reg.Spec.Tombstone == nil || reg.Spec.Tombstone.DeletedUpToEpoch != 2 || reg.Spec.Tombstone.DeletedAtRevision != 7 {
		t.Errorf("the registration's tombstone is %+v, want one up to epoch 2 at revision 7", reg.Spec.Tombstone)
	}
	if len(reg.Spec.Namespaces) != 0 || reg.Spec.Epoch != 2 || reg.Spec.Identity != deliveredIdentity || reg.Spec.CellID != deliveredCell {
		t.Errorf("the registration is %+v, want the identity and cell at epoch 2 with no namespace", reg.Spec)
	}
	if err := c.admin.Get(context.Background(), client.ObjectKey{Name: deliveredNamespace}, &corev1.Namespace{}); !apierrors.IsNotFound(err) {
		t.Errorf("the delivery namespace was read with %v, want it never created", err)
	}

	// A reconcile from a stale read of the record, before the deletion, creates nothing: the
	// controller reads the tombstone first, and the cell refuses the namespace anyway.
	tc.setDeliveryRecord(t, deliveryRecord(deliveredCell, 2))
	cond, err = tc.reconcile(t)
	expectReason(t, "a stale record under the tombstone", cond, err, environment.ReasonEnvironmentDeleted)
	if err := c.admin.Get(context.Background(), client.ObjectKey{Name: deliveredNamespace}, &corev1.Namespace{}); !apierrors.IsNotFound(err) {
		t.Errorf("after the stale reconcile the delivery namespace was read with %v, want it never created", err)
	}
	c.awaitNamespaceRefused(t, deliveryNamespace(deliveredNamespace, deliveredIdentity.EnvironmentUID))
	expectAllowed(t, "a delivery namespace of another environment", c.registry.Create(context.Background(),
		deliveryNamespace("registry-other-env", tenantA.EnvironmentUID), client.DryRunAll))
}

// A deletion of an environment the cell holds raises the tombstone on its registration and
// changes nothing else; the tombstone never goes back.
func TestADeletionTombstonesTheRegistrationTheCellHolds(t *testing.T) {
	c := startCell(t)
	c.waitForPolicies(t)
	c.awaitRegistryPolicies(t)
	ctx := context.Background()
	tc := newTenantController(t, c, c.ctrlRuntime(t), deliveryRecord(deliveredCell, 1), loopruntimev1.CellDeliveryOperator)
	if cond, err := tc.reconcile(t); err != nil || cond.Status != metav1.ConditionTrue {
		t.Fatalf("reconcile: %v, namespace condition %+v, want True", err, cond)
	}
	before, err := registrationOf(t, c)
	if err != nil {
		t.Fatal(err)
	}

	// The deletion's epoch is above the registration's: the API moved the environment, and the
	// deletion's retirement goes to the cell it left too.
	tc.setDeliveryRecord(t, deletedRecord(3))
	cond, err := tc.reconcile(t)
	expectReason(t, "a deleted environment", cond, err, environment.ReasonEnvironmentDeleted)
	reg, err := registrationOf(t, c)
	if err != nil {
		t.Fatal(err)
	}
	if reg.Spec.Tombstone == nil || reg.Spec.Tombstone.DeletedUpToEpoch != 3 || reg.Spec.Tombstone.DeletedAtRevision != 7 {
		t.Errorf("the registration's tombstone is %+v, want one up to epoch 3 at revision 7", reg.Spec.Tombstone)
	}
	want := before.Spec.DeepCopy()
	want.Tombstone = reg.Spec.Tombstone
	if !apiequality.Semantic.DeepEqual(*want, reg.Spec) {
		t.Errorf("the registration changed beyond its tombstone: %+v, want %+v", reg.Spec, *want)
	}

	// Lowered or removed, the tombstone is refused, the registry writer's own write included.
	lower := reg.DeepCopy()
	lower.Spec.Tombstone = &loopruntimev1.EnvironmentTombstone{DeletedUpToEpoch: 2}
	expectPolicy(t, "the registry writer lowers the tombstone", c.registry.Update(ctx, lower, client.DryRunAll),
		registryWritesPolicy, "keeps its tombstone")
	removed := reg.DeepCopy()
	removed.Spec.Tombstone = nil
	expectPolicy(t, "the registry writer removes the tombstone", c.registry.Update(ctx, removed, client.DryRunAll),
		registryWritesPolicy, "keeps its tombstone")
	earlier := reg.DeepCopy()
	earlier.Spec.Tombstone = &loopruntimev1.EnvironmentTombstone{DeletedUpToEpoch: 3, DeletedAtRevision: 6}
	expectPolicy(t, "the registry writer lowers the tombstone's revision", c.registry.Update(ctx, earlier, client.DryRunAll),
		registryWritesPolicy, "keeps its tombstone")
	higher := reg.DeepCopy()
	higher.Spec.Tombstone = &loopruntimev1.EnvironmentTombstone{DeletedUpToEpoch: 4}
	expectAllowed(t, "the registry writer raises the tombstone", c.registry.Update(ctx, higher, client.DryRunAll))

	// A second deletion marker at an older epoch does not take it back.
	tc.setDeliveryRecord(t, deletedRecord(2))
	if _, err := tc.reconcile(t); err != nil {
		t.Fatal(err)
	}
	if reg, err := registrationOf(t, c); err != nil || reg.Spec.Tombstone == nil || reg.Spec.Tombstone.DeletedUpToEpoch != 3 || reg.Spec.Tombstone.DeletedAtRevision != 7 {
		t.Errorf("after an older marker the tombstone is %+v (%v), want it still up to epoch 3", reg.Spec.Tombstone, err)
	}
}
