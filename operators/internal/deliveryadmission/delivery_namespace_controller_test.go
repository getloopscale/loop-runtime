// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package deliveryadmission_test

import (
	"context"
	"fmt"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	loopruntimev1 "github.com/getloopscale/loop-runtime/operators/api/v1"
	"github.com/getloopscale/loop-runtime/operators/internal/conditions"
	"github.com/getloopscale/loop-runtime/operators/internal/constants"
	"github.com/getloopscale/loop-runtime/operators/internal/environment"
	"github.com/getloopscale/loop-runtime/operators/internal/tenantpolicy"
)

// The environment the tenant controller provisions on the delivery path, in the cell
// "cell-1".
const (
	deliveredTenant    = "tn-dout-c"
	deliveredProject   = "shop"
	deliveredEnv       = "production"
	deliveredNamespace = "loop-runtime-tn-dout-c-shop-production"
	deliveredCell      = "cell-1"
	tenantLabel        = "runtime.getloopscale.com/tenant"
	signatureLabel     = "policy.sigstore.dev/include"
)

var deliveredIdentity = loopruntimev1.EnvironmentIdentity{TenantID: deliveredTenant, ProjectID: deliveredProject, EnvironmentUID: "0c000000-0000-4000-8000-0000000000c1"}

// cellClients routes a cell to a client of it.
type cellClients map[string]client.Client

func (f cellClients) For(_ context.Context, cellID string) (client.Client, error) {
	return f.get(cellID)
}

func (f cellClients) RegistryWriterFor(_ context.Context, cellID string) (client.Client, error) {
	return f.get(cellID)
}

func (f cellClients) get(cellID string) (client.Client, error) {
	c, ok := f[cellID]
	if !ok {
		return nil, fmt.Errorf("no client for cell %q", cellID)
	}
	return c, nil
}

// deliveryRecord is the delivery block the API writes for the environment at an epoch.
func deliveryRecord(cellID string, epoch int64) *loopruntimev1.EnvironmentDelivery {
	return &loopruntimev1.EnvironmentDelivery{
		Identity: deliveredIdentity, CellID: cellID, PlacementEpoch: epoch,
		Hosts:            []string{"shop.apps.example"},
		ExecutionProfile: testProfile, Limits: testLimits, References: testReferences,
	}
}

// credential is the ClusterCredential the API places tenants in a cell by.
func credential(cellID string, delivery loopruntimev1.CellDelivery) *loopruntimev1.ClusterCredential {
	return &loopruntimev1.ClusterCredential{
		ObjectMeta: metav1.ObjectMeta{Name: cellID, Namespace: constants.NamespacePlatformSystem},
		Spec:       loopruntimev1.ClusterCredentialSpec{ClusterName: cellID, CellID: cellID, Delivery: delivery},
	}
}

// tenantController is the tenant controller's Environment reconciler against a management
// cluster holding the tenant, its environment and the cell's credential, and reaching the
// cell as the registry writer and, through ctrlRuntime, as the identity of the GitOps path.
type tenantController struct {
	r    *environment.EnvironmentReconciler
	mgmt client.Client
}

func newTenantController(t *testing.T, c *cell, ctrlRuntime client.Client, block *loopruntimev1.EnvironmentDelivery, delivery loopruntimev1.CellDelivery) *tenantController {
	t.Helper()
	tenant := &loopruntimev1.Tenant{
		ObjectMeta: metav1.ObjectMeta{Name: deliveredTenant, Namespace: "default"},
		Spec: loopruntimev1.TenantSpec{CellID: deliveredCell, Environments: []loopruntimev1.TenantEnvironmentEntry{{
			Name: deliveredEnv, Cluster: deliveredCell, Project: deliveredProject, Delivery: block,
		}}},
	}
	env := &loopruntimev1.Environment{
		ObjectMeta: metav1.ObjectMeta{Name: "shop-production", Namespace: "default"},
		Spec: loopruntimev1.EnvironmentCRSpec{
			TenantRef: loopruntimev1.TenantRef{Name: deliveredTenant}, Environment: deliveredEnv, Project: deliveredProject,
			Namespace: loopruntimev1.NamespaceSpec{Name: deliveredNamespace},
		},
	}
	mgmt := fake.NewClientBuilder().WithScheme(c.cell.Scheme).
		WithObjects(tenant, env, credential(deliveredCell, delivery)).
		WithStatusSubresource(&loopruntimev1.Environment{}).Build()
	return &tenantController{mgmt: mgmt, r: &environment.EnvironmentReconciler{
		Client: mgmt, Scheme: c.cell.Scheme,
		RuntimeFactory:  cellClients{deliveredCell: ctrlRuntime},
		RegistryWriters: cellClients{deliveredCell: c.registry},
		Egress:          tenantpolicy.EgressPolicy{},
	}}
}

// reconcile runs one reconcile of the environment and returns its namespace condition.
func (tc *tenantController) reconcile(t *testing.T) (*metav1.Condition, error) {
	t.Helper()
	_, err := tc.r.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Name: "shop-production", Namespace: "default"}})
	var env loopruntimev1.Environment
	if getErr := tc.mgmt.Get(context.Background(), client.ObjectKey{Name: "shop-production", Namespace: "default"}, &env); getErr != nil {
		t.Fatal(getErr)
	}
	return meta.FindStatusCondition(env.Status.Conditions, conditions.TypeEnvNamespaceReady), err
}

func expectReason(t *testing.T, what string, cond *metav1.Condition, err error, reason string) {
	t.Helper()
	if err != nil {
		t.Errorf("%s: reconcile returned %v, want the condition alone", what, err)
	}
	if cond == nil || cond.Status != metav1.ConditionFalse || cond.Reason != reason {
		t.Errorf("%s: namespace condition %+v, want False with reason %s", what, cond, reason)
	}
}

func registrationOf(t *testing.T, c *cell) (*loopruntimev1.EnvironmentRegistration, error) {
	t.Helper()
	reg := &loopruntimev1.EnvironmentRegistration{}
	err := c.admin.Get(context.Background(), client.ObjectKey{Namespace: platformNamespace, Name: deliveredNamespace}, reg)
	return reg, err
}

func expectNothingWritten(t *testing.T, c *cell, what string) {
	t.Helper()
	if err := c.admin.Get(context.Background(), client.ObjectKey{Name: deliveredNamespace}, &corev1.Namespace{}); !apierrors.IsNotFound(err) {
		t.Errorf("%s: the namespace was read with %v, want it never created", what, err)
	}
	if _, err := registrationOf(t, c); !apierrors.IsNotFound(err) {
		t.Errorf("%s: the registration was read with %v, want it never written", what, err)
	}
}

func TestTenantControllerCreatesTheDeliveryNamespaceAndRegistersIt(t *testing.T) {
	c := startCell(t)
	c.waitForPolicies(t)
	c.awaitRegistryPolicies(t)
	rt := c.ctrlRuntime(t)
	ctx := context.Background()
	tc := newTenantController(t, c, rt, deliveryRecord(deliveredCell, 1), loopruntimev1.CellDeliveryOperator)

	cond, err := tc.reconcile(t)
	if err != nil || cond == nil || cond.Status != metav1.ConditionTrue {
		t.Fatalf("reconcile: %v, namespace condition %+v, want True", err, cond)
	}

	ns := &corev1.Namespace{}
	if err := c.admin.Get(ctx, client.ObjectKey{Name: deliveredNamespace}, ns); err != nil {
		t.Fatalf("the delivery namespace: %v", err)
	}
	for key, want := range map[string]string{
		deliveryLabel: "true", environmentLabel: deliveredIdentity.EnvironmentUID, tenantLabel: deliveredTenant,
		signatureLabel: "true", "pod-security.kubernetes.io/enforce": "restricted",
	} {
		if got := ns.Labels[key]; got != want {
			t.Errorf("the delivery namespace has %s=%q, want %q", key, got, want)
		}
	}
	for _, name := range []string{constants.NetworkPolicyDenyAll, constants.NetworkPolicyAllowIngress, constants.NetworkPolicyAllowEgress} {
		if err := c.admin.Get(ctx, client.ObjectKey{Namespace: deliveredNamespace, Name: name}, &networkingv1.NetworkPolicy{}); err != nil {
			t.Errorf("NetworkPolicy %s in the delivery namespace: %v", name, err)
		}
	}

	reg, err := registrationOf(t, c)
	if err != nil {
		t.Fatalf("the registration: %v", err)
	}
	if want := []loopruntimev1.AuthorizedNamespace{{Name: deliveredNamespace, UID: string(ns.UID), Role: loopruntimev1.NamespaceRoleApp}}; fmt.Sprint(reg.Spec.Namespaces) != fmt.Sprint(want) {
		t.Errorf("the registration authorizes %v, want %v", reg.Spec.Namespaces, want)
	}
	if reg.Spec.Identity != deliveredIdentity || reg.Spec.Epoch != 1 || reg.Spec.CellID != deliveredCell {
		t.Errorf("the registration is %+v, want the identity, epoch 1 and cell of the delivery record", reg.Spec)
	}
	c.awaitParameter(t, deliveredNamespace, deliveredIdentity, 1)

	// The next reconcile finds what it wrote and writes nothing new.
	if cond, err := tc.reconcile(t); err != nil || cond.Status != metav1.ConditionTrue {
		t.Errorf("second reconcile: %v, namespace condition %+v, want True", err, cond)
	}

	// The name is the registry writer's: no other writer creates a delivery namespace under it.
	for _, other := range []struct {
		who    string
		client client.Client
	}{{"the ctrl-runtime identity", rt}, {"a cluster admin", c.admin}} {
		again := deliveryNamespace(deliveredNamespace, deliveredIdentity.EnvironmentUID)
		expectPolicy(t, other.who+" creates the environment's delivery namespace", other.client.Create(ctx, again),
			deliveryNamespacesPolicy, "Only the cell's registry writer creates a delivery namespace")
	}
}

func TestTenantControllerNeverAdoptsATakenNamespace(t *testing.T) {
	c := startCell(t)
	c.waitForPolicies(t)
	c.awaitRegistryPolicies(t)
	rt := c.ctrlRuntime(t)

	t.Run("a namespace another writer created without the delivery label", func(t *testing.T) {
		mustCreate(t, rt, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: deliveredNamespace,
			Labels: map[string]string{environmentLabel: deliveredIdentity.EnvironmentUID, tenantLabel: deliveredTenant}}})
		t.Cleanup(func() { c.removeNamespace(t, deliveredNamespace) })
		tc := newTenantController(t, c, rt, deliveryRecord(deliveredCell, 1), loopruntimev1.CellDeliveryOperator)
		cond, err := tc.reconcile(t)
		expectReason(t, "the name is taken", cond, err, environment.ReasonNamespaceTaken)
		if _, err := registrationOf(t, c); !apierrors.IsNotFound(err) {
			t.Errorf("the registration was read with %v, want it never written", err)
		}
	})

	for _, tt := range []struct {
		name   string
		labels func(map[string]string)
	}{
		{"a delivery namespace of another tenant", func(l map[string]string) { l[tenantLabel] = "tn-someone-else" }},
		{"a delivery namespace of another environment", func(l map[string]string) {
			l[tenantLabel] = deliveredTenant
			l[environmentLabel] = "0c000000-0000-4000-8000-0000000000c2"
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			taken := deliveryNamespace(deliveredNamespace, deliveredIdentity.EnvironmentUID)
			tt.labels(taken.Labels)
			mustCreate(t, c.registry, taken)
			t.Cleanup(func() { c.removeNamespace(t, deliveredNamespace) })
			tc := newTenantController(t, c, rt, deliveryRecord(deliveredCell, 1), loopruntimev1.CellDeliveryOperator)
			cond, err := tc.reconcile(t)
			expectReason(t, "the name is taken", cond, err, environment.ReasonNamespaceTaken)
			if _, err := registrationOf(t, c); !apierrors.IsNotFound(err) {
				t.Errorf("the registration was read with %v, want it never written", err)
			}
		})
	}

	t.Run("a namespace created again under a registration that pins another UID", func(t *testing.T) {
		reg := &loopruntimev1.EnvironmentRegistration{
			ObjectMeta: metav1.ObjectMeta{Namespace: platformNamespace, Name: deliveredNamespace},
			Spec: loopruntimev1.EnvironmentRegistrationSpec{
				Identity: deliveredIdentity, CellID: deliveredCell, Epoch: 1,
				Namespaces:       []loopruntimev1.AuthorizedNamespace{{Name: deliveredNamespace, UID: "11111111-1111-4111-8111-111111111111", Role: loopruntimev1.NamespaceRoleApp}},
				ExecutionProfile: testProfile, Limits: testLimits, References: testReferences,
			},
		}
		mustCreate(t, c.registry, reg)
		// The registration stays: only the namespace controller deletes one, and the
		// platform namespace it lives in is not going away. It ends with this test's cell.
		t.Cleanup(func() { c.removeNamespace(t, deliveredNamespace) })
		tc := newTenantController(t, c, rt, deliveryRecord(deliveredCell, 1), loopruntimev1.CellDeliveryOperator)
		cond, err := tc.reconcile(t)
		expectReason(t, "the namespace is another incarnation", cond, err, environment.ReasonNamespaceTaken)
		cond, err = tc.reconcile(t)
		expectReason(t, "the other incarnation, found on the next reconcile", cond, err, environment.ReasonNamespaceTaken)
		got, err := registrationOf(t, c)
		if err != nil || got.Spec.Namespaces[0].UID != "11111111-1111-4111-8111-111111111111" {
			t.Errorf("the registration was read as %+v (%v), want its pinned UID kept", got.Spec.Namespaces, err)
		}
	})
}

func TestDeliveryPathNeedsTheEntryAndTheCellToAgree(t *testing.T) {
	c := startCell(t)
	c.waitForPolicies(t)
	c.awaitRegistryPolicies(t)
	rt := c.ctrlRuntime(t)
	for _, tt := range []struct {
		name     string
		block    *loopruntimev1.EnvironmentDelivery
		delivery loopruntimev1.CellDelivery
	}{
		{"a delivery record for a cell that delivers through GitOps", deliveryRecord(deliveredCell, 1), loopruntimev1.CellDeliveryGitOps},
		{"no delivery record for a cell that delivers by operator", nil, loopruntimev1.CellDeliveryOperator},
		{"a delivery record naming another cell", deliveryRecord("cell-2", 1), loopruntimev1.CellDeliveryOperator},
	} {
		t.Run(tt.name, func(t *testing.T) {
			tc := newTenantController(t, c, rt, tt.block, tt.delivery)
			cond, err := tc.reconcile(t)
			expectReason(t, tt.name, cond, err, environment.ReasonDeliveryPathMismatch)
			expectNothingWritten(t, c, tt.name)
		})
	}
}

func TestTenantControllerUpdatesTheRegistrationItReads(t *testing.T) {
	c := startCell(t)
	c.waitForPolicies(t)
	c.awaitRegistryPolicies(t)
	rt := c.ctrlRuntime(t)
	ctx := context.Background()
	tc := newTenantController(t, c, rt, deliveryRecord(deliveredCell, 2), loopruntimev1.CellDeliveryOperator)
	if cond, err := tc.reconcile(t); err != nil || cond.Status != metav1.ConditionTrue {
		t.Fatalf("reconcile: %v, namespace condition %+v, want True", err, cond)
	}

	// A tombstone below the epoch and the restore generation are the registry's, not the
	// delivery record's: they stay.
	reg, err := registrationOf(t, c)
	if err != nil {
		t.Fatal(err)
	}
	reg.Spec.Tombstone = &loopruntimev1.EnvironmentTombstone{DeletedUpToEpoch: 1}
	reg.Spec.RestoreGeneration = 4
	if err := c.registry.Update(ctx, reg); err != nil {
		t.Fatalf("record a tombstone and a restore generation: %v", err)
	}

	setRecord := func(block *loopruntimev1.EnvironmentDelivery) {
		t.Helper()
		var tenant loopruntimev1.Tenant
		if err := tc.mgmt.Get(ctx, client.ObjectKey{Name: deliveredTenant, Namespace: "default"}, &tenant); err != nil {
			t.Fatal(err)
		}
		tenant.Spec.Environments[0].Delivery = block
		if err := tc.mgmt.Update(ctx, &tenant); err != nil {
			t.Fatal(err)
		}
	}

	moved := deliveryRecord(deliveredCell, 3)
	moved.Hosts = []string{"shop.apps.example", "www.shop.example"}
	setRecord(moved)
	if cond, err := tc.reconcile(t); err != nil || cond.Status != metav1.ConditionTrue {
		t.Fatalf("reconcile at epoch 3: %v, namespace condition %+v, want True", err, cond)
	}
	reg, err = registrationOf(t, c)
	if err != nil {
		t.Fatal(err)
	}
	if reg.Spec.Epoch != 3 || len(reg.Spec.Hosts) != 2 {
		t.Errorf("the registration is at epoch %d with hosts %v, want epoch 3 and the two hosts", reg.Spec.Epoch, reg.Spec.Hosts)
	}
	if reg.Spec.Tombstone == nil || reg.Spec.Tombstone.DeletedUpToEpoch != 1 {
		t.Errorf("the registration's tombstone is %+v, want the one recorded, up to epoch 1", reg.Spec.Tombstone)
	}
	if reg.Spec.RestoreGeneration != 4 {
		t.Errorf("the registration's restore generation is %d, want the one recorded, 4", reg.Spec.RestoreGeneration)
	}
	c.awaitParameter(t, deliveredNamespace, deliveredIdentity, 3)

	// A record behind the registration does not take it back.
	setRecord(deliveryRecord(deliveredCell, 2))
	cond, err := tc.reconcile(t)
	expectReason(t, "the record is behind the registration", cond, err, environment.ReasonDeliveryEpochBehind)
	if reg, err := registrationOf(t, c); err != nil || reg.Spec.Epoch != 3 {
		t.Errorf("the registration is at epoch %d (%v), want 3", reg.Spec.Epoch, err)
	}
}

func TestADeliveryNamespaceIsCreatedWithTheEnvironmentUIDTheTenantAndTheSignatureOptIn(t *testing.T) {
	c := startCell(t)
	c.waitForPolicies(t)
	c.awaitRegistryPolicies(t)
	ctx := context.Background()
	for _, tt := range []struct {
		name   string
		labels func(map[string]string)
	}{
		{"the environment's label is its name", func(l map[string]string) { l[environmentLabel] = "production" }},
		{"no tenant", func(l map[string]string) { delete(l, tenantLabel) }},
		{"an empty tenant", func(l map[string]string) { l[tenantLabel] = "" }},
		{"no image signature opt-in", func(l map[string]string) { delete(l, signatureLabel) }},
		{"the image signature opt-in off", func(l map[string]string) { l[signatureLabel] = "false" }},
	} {
		ns := deliveryNamespace("registry-labels", deliveredIdentity.EnvironmentUID)
		tt.labels(ns.Labels)
		expectPolicy(t, "the registry writer creates a delivery namespace with "+tt.name, c.registry.Create(ctx, ns, client.DryRunAll),
			deliveryNamespacesPolicy, "is created with the delivery label set to \"true\"")
	}
	expectAllowed(t, "the registry writer creates a delivery namespace with every label", c.registry.Create(ctx,
		deliveryNamespace("registry-labels", deliveredIdentity.EnvironmentUID), client.DryRunAll))
}

func TestTheRegistryWriterWritesOnlyTheTenantNetworkPolicies(t *testing.T) {
	c := startCell(t)
	c.waitForPolicies(t)
	c.awaitRegistryPolicies(t)
	ctx := context.Background()
	delivery := deliveryNamespace("registry-netpol", deliveredIdentity.EnvironmentUID)
	mustCreate(t, c.registry, delivery)
	plain := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "registry-netpol-plain"}}
	mustCreate(t, c.admin, plain)
	policy := func(ns, name string) *networkingv1.NetworkPolicy {
		return &networkingv1.NetworkPolicy{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name},
			Spec: networkingv1.NetworkPolicySpec{PolicyTypes: []networkingv1.PolicyType{networkingv1.PolicyTypeIngress}}}
	}
	c.awaitAnyRefusal(t, "the registry NetworkPolicy policy", registryNetworkPoliciesPolicy,
		func() error {
			return c.registry.Create(ctx, policy(plain.Name, constants.NetworkPolicyDenyAll), client.DryRunAll)
		},
		func() error {
			return c.registry.Create(ctx, policy(delivery.Name, "allow-everything"), client.DryRunAll)
		})

	for _, name := range []string{constants.NetworkPolicyDenyAll, constants.NetworkPolicyAllowIngress, constants.NetworkPolicyAllowEgress} {
		expectAllowed(t, "the registry writer creates "+name+" in a delivery namespace", c.registry.Create(ctx, policy(delivery.Name, name)))
		p := &networkingv1.NetworkPolicy{}
		if err := c.registry.Get(ctx, client.ObjectKey{Namespace: delivery.Name, Name: name}, p); err != nil {
			t.Fatal(err)
		}
		p.Spec.PolicyTypes = []networkingv1.PolicyType{networkingv1.PolicyTypeIngress, networkingv1.PolicyTypeEgress}
		expectAllowed(t, "the registry writer updates "+name+" in a delivery namespace", c.registry.Update(ctx, p))
		expectPolicy(t, "the registry writer creates "+name+" outside a delivery namespace", c.registry.Create(ctx, policy(plain.Name, name)),
			registryNetworkPoliciesPolicy, "only in a delivery namespace")
	}
	expectPolicy(t, "the registry writer creates another NetworkPolicy in a delivery namespace", c.registry.Create(ctx, policy(delivery.Name, "allow-everything")),
		registryNetworkPoliciesPolicy, "only the tenant NetworkPolicies")
}

// The snapshot's pods run as the ServiceAccount of the environment's execution profile, the
// cell operator's policy admits no other, and the API server refuses a pod whose
// ServiceAccount does not exist. So the tenant controller creates it, before the
// registration lets the cell operator write.
func TestTheTenantControllerCreatesTheServiceAccountThePodsRunAs(t *testing.T) {
	c := startCell(t)
	c.waitForPolicies(t)
	c.awaitRegistryPolicies(t)
	ctx := context.Background()
	tc := newTenantController(t, c, c.ctrlRuntime(t), deliveryRecord(deliveredCell, 1), loopruntimev1.CellDeliveryOperator)

	cond, err := tc.reconcile(t)
	if err != nil || cond == nil || cond.Status != metav1.ConditionTrue {
		t.Fatalf("reconcile: %v, namespace condition %+v, want True", err, cond)
	}
	sa := &corev1.ServiceAccount{}
	if err := c.admin.Get(ctx, client.ObjectKey{Namespace: deliveredNamespace, Name: testProfile.ServiceAccountName}, sa); err != nil {
		t.Fatalf("the ServiceAccount of the execution profile in the delivery namespace: %v", err)
	}
	if sa.AutomountServiceAccountToken == nil || *sa.AutomountServiceAccountToken || len(sa.Secrets) > 0 || len(sa.ImagePullSecrets) > 0 {
		t.Errorf("the ServiceAccount is %+v, want no token mounted and no Secret", sa)
	}
	if got := sa.Labels[constants.LabelManagedBy]; got != constants.ManagedByEnvironmentController {
		t.Errorf("the ServiceAccount is managed by %q, want %q", got, constants.ManagedByEnvironmentController)
	}

	// The next reconcile finds the ServiceAccount it created and writes nothing new.
	if cond, err := tc.reconcile(t); err != nil || cond.Status != metav1.ConditionTrue {
		t.Errorf("second reconcile: %v, namespace condition %+v, want True", err, cond)
	}
}

// A ServiceAccount under the profile's name that mounts a token is not the environment's:
// the tenant controller does not register the namespace over it. The registration it wrote
// before the namespace names none, and so authorizes nothing there.
func TestTheTenantControllerRegistersNoEnvironmentOverAServiceAccountThatMountsAToken(t *testing.T) {
	c := startCell(t)
	c.waitForPolicies(t)
	c.awaitRegistryPolicies(t)
	tc := newTenantController(t, c, c.ctrlRuntime(t), deliveryRecord(deliveredCell, 1), loopruntimev1.CellDeliveryOperator)
	ns := deliveryNamespace(deliveredNamespace, deliveredIdentity.EnvironmentUID)
	ns.Labels[tenantLabel] = deliveredTenant
	mustCreate(t, c.registry, ns)
	mustCreate(t, c.admin, &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Namespace: deliveredNamespace, Name: testProfile.ServiceAccountName}})

	if _, err := tc.reconcile(t); err == nil || !strings.Contains(err.Error(), "mounts a token or holds a Secret") {
		t.Errorf("reconcile over a ServiceAccount that mounts a token: %v, want it refused", err)
	}
	reg, err := registrationOf(t, c)
	if err != nil {
		t.Fatalf("the registration written before the namespace: %v", err)
	}
	if len(reg.Spec.Namespaces) != 0 {
		t.Errorf("the registration names %v over that ServiceAccount, want no namespace", reg.Spec.Namespaces)
	}
	// The cell's policies read what they authorize from the namespace's CellEnvironment, which
	// the tenant controller derives only from a registration that names the namespace.
	param := &loopruntimev1.CellEnvironment{}
	if err := c.admin.Get(context.Background(), client.ObjectKey{Namespace: deliveredNamespace, Name: loopruntimev1.CellEnvironmentParameterName}, param); !apierrors.IsNotFound(err) {
		t.Errorf("the CellEnvironment of the namespace was read with %v, want none over that ServiceAccount", err)
	}
}

func TestTheRegistryWriterWritesOnlyTheAppServiceAccount(t *testing.T) {
	c := startCell(t)
	c.waitForPolicies(t)
	c.awaitRegistryPolicies(t)
	ctx := context.Background()
	delivery := deliveryNamespace("registry-sa", deliveredIdentity.EnvironmentUID)
	mustCreate(t, c.registry, delivery)
	plain := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "registry-sa-plain"}}
	mustCreate(t, c.admin, plain)
	account := func(ns, name string, change func(*corev1.ServiceAccount)) *corev1.ServiceAccount {
		automount := false
		sa := &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name}, AutomountServiceAccountToken: &automount}
		if change != nil {
			change(sa)
		}
		return sa
	}
	app := testProfile.ServiceAccountName
	c.awaitAnyRefusal(t, "the registry ServiceAccount policy", registryServiceAccountsPolicy,
		func() error { return c.registry.Create(ctx, account(plain.Name, app, nil), client.DryRunAll) },
		func() error { return c.registry.Create(ctx, account(delivery.Name, "another", nil), client.DryRunAll) })

	for _, tt := range []struct {
		name   string
		sa     *corev1.ServiceAccount
		detail string
	}{
		{"outside a delivery namespace", account(plain.Name, app, nil), "only in a delivery namespace"},
		{"another ServiceAccount", account(delivery.Name, "another", nil), "only the ServiceAccount the environment's pods run as"},
		{"a ServiceAccount that mounts a token", account(delivery.Name, app, func(sa *corev1.ServiceAccount) { sa.AutomountServiceAccountToken = ptr(true) }), "mounts no token"},
		{"a ServiceAccount that leaves the token mount unset", account(delivery.Name, app, func(sa *corev1.ServiceAccount) { sa.AutomountServiceAccountToken = nil }), "mounts no token"},
		{"a ServiceAccount that holds a Secret", account(delivery.Name, app, func(sa *corev1.ServiceAccount) {
			sa.Secrets = []corev1.ObjectReference{{Name: "tenant-registry-token"}}
		}), "holds no Secret"},
		{"a ServiceAccount that holds an image pull Secret", account(delivery.Name, app, func(sa *corev1.ServiceAccount) {
			sa.ImagePullSecrets = []corev1.LocalObjectReference{{Name: "tenant-registry-token"}}
		}), "holds no Secret"},
	} {
		expectPolicy(t, "the registry writer creates "+tt.name, c.registry.Create(ctx, tt.sa, client.DryRunAll),
			registryServiceAccountsPolicy, tt.detail)
	}
	expectAllowed(t, "the registry writer creates the app ServiceAccount in a delivery namespace", c.registry.Create(ctx, account(delivery.Name, app, nil)))
	created := &corev1.ServiceAccount{}
	if err := c.registry.Get(ctx, client.ObjectKey{Namespace: delivery.Name, Name: app}, created); err != nil {
		t.Fatal(err)
	}
	created.ImagePullSecrets = []corev1.LocalObjectReference{{Name: "tenant-registry-token"}}
	expectRBAC(t, "the registry writer updates the app ServiceAccount", c.registry.Update(ctx, created))
}
