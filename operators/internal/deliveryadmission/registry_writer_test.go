// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package deliveryadmission_test

import (
	"context"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/kubernetes"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/yaml"

	loopruntimev1 "github.com/getloopscale/loop-runtime/operators/api/v1"
	"github.com/getloopscale/loop-runtime/operators/internal/celltest"
)

// The policies that hold the cell's registry to its writer (vap-cell-registry.yaml).
const (
	registryWritesPolicy     = "loop-runtime-cell-registry-writes"
	deliveryNamespacesPolicy = "loop-runtime-delivery-namespaces"
	// registryNetworkPoliciesPolicy holds the registry writer's NetworkPolicy writes to the
	// tenant policies of a delivery namespace.
	registryNetworkPoliciesPolicy = "loop-runtime-registry-writer-networkpolicies"
	// registryServiceAccountsPolicy holds the registry writer's ServiceAccount writes to the
	// one the pods of a delivery namespace run as.
	registryServiceAccountsPolicy = "loop-runtime-registry-writer-serviceaccounts"
	environmentLabel              = "runtime.getloopscale.com/environment"
	// ctrlRuntimeSA writes the namespaces of a cell that does not deliver by operator:
	// infra/helmfile/scripts/lib/scoped-kubeconfig.sh gives it to the tenant controller and
	// to Argo CD, with the namespace writes ctrlRuntimeRBAC grants.
	ctrlRuntimeSA = "loop-runtime-ctrl-runtime"
)

// deliveryNamespace is a delivery namespace as the registry writer creates it.
func deliveryNamespace(name, environmentUID string) *corev1.Namespace {
	return &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: map[string]string{
		deliveryLabel: "true", environmentLabel: environmentUID,
		"runtime.getloopscale.com/tenant": tenantA.TenantID, "policy.sigstore.dev/include": "true",
	}}}
}

// ctrlRuntimeRBAC is the namespace part of the ClusterRole scoped-kubeconfig.sh binds to
// the ctrl-runtime identity on every cell.
const ctrlRuntimeRBAC = `
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRole
metadata:
  name: test-ctrl-runtime-namespaces
rules:
  - apiGroups: [""]
    resources: ["namespaces"]
    verbs: ["get", "list", "watch", "create", "update", "patch"]
---
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRoleBinding
metadata:
  name: test-ctrl-runtime-namespaces
roleRef:
  apiGroup: rbac.authorization.k8s.io
  kind: ClusterRole
  name: test-ctrl-runtime-namespaces
subjects:
  - kind: ServiceAccount
    name: loop-runtime-ctrl-runtime
    namespace: loop-runtime-system
`

// ctrlRuntime grants the ctrl-runtime identity its namespace writes and returns a client
// that acts as it, once the authorizer answers from the grant.
func (c *cell) ctrlRuntime(t *testing.T) client.Client {
	t.Helper()
	var objs []*unstructured.Unstructured
	for _, doc := range splitDocuments(t, []byte(ctrlRuntimeRBAC)) {
		u := &unstructured.Unstructured{}
		if err := yaml.Unmarshal(doc, &u.Object); err != nil {
			t.Fatal(err)
		}
		mustCreate(t, c.admin, u)
		objs = append(objs, u)
	}
	celltest.AwaitBindings(t, c.cell, objs)
	return c.as(celltest.ServiceAccount(ctrlRuntimeSA))
}

// awaitRegistryPolicies returns once the API server applies both registry policies. Each is
// probed by dry-run writes that two of its validations refuse apart, so the wait ends under a
// change to any one validation too and the test reaches the assertion that change breaks.
func (c *cell) awaitRegistryPolicies(t *testing.T) {
	t.Helper()
	ctx := context.Background()
	withoutEnvironment := deliveryNamespace("registry-probe", "")
	delete(withoutEnvironment.Labels, environmentLabel)
	c.awaitAnyRefusal(t, "the delivery-namespaces policy", deliveryNamespacesPolicy,
		func() error {
			return c.admin.Create(ctx, deliveryNamespace("registry-probe", tenantA.EnvironmentUID), client.DryRunAll)
		},
		func() error { return c.registry.Create(ctx, withoutEnvironment, client.DryRunAll) })
	// A parameter the admin creates is refused by both validations of the registry-writes
	// policy: the first refuses its identity, the second anything but a finalizer removal.
	c.awaitAnyRefusal(t, "the registry-writes policy", registryWritesPolicy, func() error {
		return c.admin.Create(ctx, param("policy-probe", "uid", tenantA, 1, loopruntimev1.NamespaceRoleApp, nil), client.DryRunAll)
	})
}

// awaitAnyRefusal repeats the dry-run probes until the policy refuses one of them, and fails
// with the last answers at the deadline.
func (c *cell) awaitAnyRefusal(t *testing.T, state, policy string, probes ...func() error) {
	t.Helper()
	deadline := time.Now().Add(propagationDeadline)
	for {
		var last []string
		for _, probe := range probes {
			v := classify(probe())
			if v.cause == "admission" && v.policy == policy {
				return
			}
			last = append(last, v.String())
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s did not refuse its probes within %s; last answers: %v", state, propagationDeadline, last)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// The delivery namespace of an environment is created by the registry writer alone, with its
// labels. Another writer, the identity of the cell's namespaces before delivery by operator,
// the cell operator and a cluster admin included, cannot create a namespace under the
// environment's name that the cell operator would write into: refused, the name stays free
// for the registry writer.
func TestOnlyTheRegistryWriterCreatesADeliveryNamespace(t *testing.T) {
	c := startCell(t)
	c.waitForPolicies(t)
	c.awaitRegistryPolicies(t)
	ctx := context.Background()
	ctrlRuntime := c.ctrlRuntime(t)

	const name = "shop-production-taken"
	for _, other := range []struct {
		who    string
		client client.Client
	}{{"the ctrl-runtime identity", ctrlRuntime}, {"a cluster admin", c.admin}} {
		expectPolicy(t, other.who+" creates the delivery namespace", other.client.Create(ctx, deliveryNamespace(name, tenantA.EnvironmentUID)),
			deliveryNamespacesPolicy, "Only the cell's registry writer creates a delivery namespace")
		onlyDelivery := deliveryNamespace(name, "")
		delete(onlyDelivery.Labels, environmentLabel)
		expectPolicy(t, other.who+" creates the namespace with the delivery label alone", other.client.Create(ctx, onlyDelivery),
			deliveryNamespacesPolicy, "Only the cell's registry writer creates a delivery namespace")
	}
	expectRefusedBy(t, "the cell operator creates the delivery namespace", c.operator.Create(ctx, deliveryNamespace(name, tenantA.EnvironmentUID)),
		deliveryNamespacesPolicy, cleanupNamespacesPolicy)

	withoutEnvironment := deliveryNamespace(name, "")
	delete(withoutEnvironment.Labels, environmentLabel)
	expectPolicy(t, "the registry writer creates a delivery namespace without the environment's label", c.registry.Create(ctx, withoutEnvironment),
		deliveryNamespacesPolicy, "the environment's UID in the environment's label")
	expectPolicy(t, "the registry writer creates a delivery namespace with an empty environment's label", c.registry.Create(ctx, deliveryNamespace(name, "")),
		deliveryNamespacesPolicy, "the environment's UID in the environment's label")
	notTrue := deliveryNamespace(name, tenantA.EnvironmentUID)
	notTrue.Labels[deliveryLabel] = "false"
	expectPolicy(t, "the registry writer creates a namespace with the delivery label not \"true\"", c.registry.Create(ctx, notTrue),
		deliveryNamespacesPolicy, "set to \"true\"")
	expectAllowed(t, "the registry writer creates the delivery namespace", c.registry.Create(ctx, deliveryNamespace(name, tenantA.EnvironmentUID)))

	// A namespace another writer created first under a name is not made a delivery
	// namespace afterwards, by anyone.
	plain := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "shop-production-first", Labels: map[string]string{environmentLabel: tenantA.EnvironmentUID}}}
	expectAllowed(t, "the ctrl-runtime identity creates a namespace under the name first", ctrlRuntime.Create(ctx, plain))
	for _, other := range []struct {
		who    string
		client client.Client
	}{{"the ctrl-runtime identity", ctrlRuntime}, {"a cluster admin", c.admin}} {
		adopted := &corev1.Namespace{}
		if err := c.admin.Get(ctx, client.ObjectKeyFromObject(plain), adopted); err != nil {
			t.Fatal(err)
		}
		adopted.Labels[deliveryLabel] = "true"
		expectPolicy(t, other.who+" adds the delivery label to the namespace created first", other.client.Update(ctx, adopted),
			deliveryNamespacesPolicy, "No update adds, removes or changes the delivery label")
		adopted.Labels[deliveryLabel] = ""
		expectPolicy(t, other.who+" adds the delivery label, empty, to the namespace created first", other.client.Update(ctx, adopted),
			deliveryNamespacesPolicy, "No update adds, removes or changes the delivery label")
	}
	expectRBAC(t, "the registry writer updates a namespace", c.registry.Update(ctx, plain))
}

// The labels a delivery namespace was created with are the ones it keeps: no update, by
// anyone, removes or changes the delivery label or the environment's label. Its other labels
// stay anyone's to change who may update a namespace.
func TestADeliveryNamespaceKeepsItsLabels(t *testing.T) {
	c := startCell(t)
	c.waitForPolicies(t)
	c.awaitRegistryPolicies(t)
	ctx := context.Background()
	ctrlRuntime := c.ctrlRuntime(t)
	ns := deliveryNamespace("shop-production-labels", tenantA.EnvironmentUID)
	mustCreate(t, c.registry, ns)

	for _, tc := range []struct {
		change string
		edit   func(map[string]string)
	}{
		{"removes the delivery label", func(l map[string]string) { delete(l, deliveryLabel) }},
		{"sets the delivery label to \"false\"", func(l map[string]string) { l[deliveryLabel] = "false" }},
		{"removes the environment's label", func(l map[string]string) { delete(l, environmentLabel) }},
		{"changes the environment's label", func(l map[string]string) { l[environmentLabel] = tenantB.EnvironmentUID }},
		{"empties the environment's label", func(l map[string]string) { l[environmentLabel] = "" }},
	} {
		for _, writer := range []struct {
			who    string
			client client.Client
		}{{"a cluster admin", c.admin}, {"the ctrl-runtime identity", ctrlRuntime}} {
			current := &corev1.Namespace{}
			if err := c.admin.Get(ctx, client.ObjectKeyFromObject(ns), current); err != nil {
				t.Fatal(err)
			}
			tc.edit(current.Labels)
			expectPolicy(t, writer.who+" "+tc.change, writer.client.Update(ctx, current),
				deliveryNamespacesPolicy, "No update adds, removes or changes the delivery label")
		}
	}

	// Nor through the namespace's subresources: the status and the finalizers.
	kube := c.clientset.CoreV1().Namespaces()
	for _, sub := range []struct {
		name  string
		write func(*corev1.Namespace) error
	}{
		{"status", func(n *corev1.Namespace) error {
			_, err := kube.UpdateStatus(ctx, n, metav1.UpdateOptions{})
			return err
		}},
		{"finalize", func(n *corev1.Namespace) error { _, err := kube.Finalize(ctx, n, metav1.UpdateOptions{}); return err }},
	} {
		current := &corev1.Namespace{}
		if err := c.admin.Get(ctx, client.ObjectKeyFromObject(ns), current); err != nil {
			t.Fatal(err)
		}
		delete(current.Labels, deliveryLabel)
		expectPolicy(t, "a cluster admin takes the delivery label off through "+sub.name, sub.write(current),
			deliveryNamespacesPolicy, "No update adds, removes or changes the delivery label")
	}

	current := &corev1.Namespace{}
	if err := c.admin.Get(ctx, client.ObjectKeyFromObject(ns), current); err != nil {
		t.Fatal(err)
	}
	current.Labels["example.com/team"] = "shop"
	expectAllowed(t, "a cluster admin adds another label to the delivery namespace", c.admin.Update(ctx, current))
}

// A namespace without the delivery label is not the registry's: the cells that do not
// deliver by operator keep creating their namespaces as before, with the environment's
// label, and keep changing it.
func TestANamespaceWithoutTheDeliveryLabelStaysFree(t *testing.T) {
	c := startCell(t)
	c.waitForPolicies(t)
	c.awaitRegistryPolicies(t)
	ctx := context.Background()
	ctrlRuntime := c.ctrlRuntime(t)

	for _, writer := range []struct {
		who, namespace string
		client         client.Client
	}{{"the ctrl-runtime identity", "loop-runtime-tenant-a-shop-production", ctrlRuntime}, {"a cluster admin", "loop-runtime-tenant-a-shop-staging", c.admin}} {
		ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{
			Name:   writer.namespace,
			Labels: map[string]string{environmentLabel: "production"},
		}}
		expectAllowed(t, writer.who+" creates a namespace with the environment's label", writer.client.Create(ctx, ns))
		ns.Labels[environmentLabel] = "staging"
		ns.Labels["runtime.getloopscale.com/tenant"] = "tenant-a"
		expectAllowed(t, writer.who+" changes the environment's label of its namespace", writer.client.Update(ctx, ns))
		delete(ns.Labels, environmentLabel)
		expectAllowed(t, writer.who+" removes the environment's label of its namespace", writer.client.Update(ctx, ns))
	}
}

// The registration of an environment and its parameters are the registry writer's: no
// other identity, a cluster admin included, creates or changes one. The garbage collector
// may still remove a finalizer, and nothing else.
func TestOnlyTheRegistryWriterWritesTheRegistry(t *testing.T) {
	c := startCell(t)
	c.waitForPolicies(t)
	c.awaitRegistryPolicies(t)
	ctx := context.Background()
	ns := deliveryNamespace("shop-production-registry", tenantA.EnvironmentUID)
	mustCreate(t, c.registry, ns)

	registration := func() *loopruntimev1.EnvironmentRegistration {
		return &loopruntimev1.EnvironmentRegistration{
			ObjectMeta: metav1.ObjectMeta{Name: ns.Name, Namespace: platformNamespace},
			Spec: loopruntimev1.EnvironmentRegistrationSpec{Identity: tenantA, CellID: "cell-0", Epoch: 1,
				Namespaces:       []loopruntimev1.AuthorizedNamespace{{Name: ns.Name, UID: string(ns.UID), Role: loopruntimev1.NamespaceRoleApp}},
				ExecutionProfile: testProfile, Limits: testLimits, References: testReferences},
		}
	}
	expectPolicy(t, "a cluster admin creates a registration", c.admin.Create(ctx, registration()), registryWritesPolicy, "Only the cell's registry writer")
	expectPolicy(t, "a cluster admin creates a parameter", c.admin.Create(ctx, param(ns.Name, string(ns.UID), tenantA, 1, loopruntimev1.NamespaceRoleApp, nil)),
		registryWritesPolicy, "Only the cell's registry writer")

	const gcFinalizer = "orphan"
	reg := registration()
	reg.Finalizers = []string{gcFinalizer}
	expectAllowed(t, "the registry writer creates the registration", c.registry.Create(ctx, reg))
	p := param(ns.Name, string(ns.UID), tenantA, 1, loopruntimev1.NamespaceRoleApp, nil)
	p.Finalizers = []string{gcFinalizer}
	expectAllowed(t, "the registry writer creates the parameter", c.registry.Create(ctx, p))

	getReg := func() *loopruntimev1.EnvironmentRegistration {
		r := &loopruntimev1.EnvironmentRegistration{}
		if err := c.admin.Get(ctx, client.ObjectKeyFromObject(reg), r); err != nil {
			t.Fatal(err)
		}
		return r
	}
	getParam := func() *loopruntimev1.CellEnvironment {
		r := &loopruntimev1.CellEnvironment{}
		if err := c.admin.Get(ctx, client.ObjectKeyFromObject(p), r); err != nil {
			t.Fatal(err)
		}
		return r
	}

	r := getReg()
	r.Spec.Epoch = 2
	expectPolicy(t, "a cluster admin raises the registration's epoch", c.admin.Update(ctx, r), registryWritesPolicy, "Only the cell's registry writer")
	r = getReg()
	r.Labels = map[string]string{"example.com/team": "shop"}
	expectPolicy(t, "a cluster admin labels the registration", c.admin.Update(ctx, r), registryWritesPolicy, "Only the cell's registry writer")
	pp := getParam()
	pp.Spec.Epoch = 2
	expectPolicy(t, "a cluster admin raises the parameter's epoch", c.admin.Update(ctx, pp), registryWritesPolicy, "Only the cell's registry writer")
	r = getReg()
	r.Finalizers = nil
	expectPolicy(t, "a cluster admin removes the registration's finalizer", c.admin.Update(ctx, r), registryWritesPolicy, "Only the cell's registry writer")

	gc := c.as("system:serviceaccount:kube-system:generic-garbage-collector")
	// It removes a finalizer and changes nothing else.
	r = getReg()
	r.Spec.Epoch = 2
	r.Finalizers = nil
	expectPolicy(t, "the garbage collector removes the finalizer and raises the epoch", gc.Update(ctx, r), registryWritesPolicy, "only removes finalizers")
	r = getReg()
	r.Finalizers = nil
	r.Labels = map[string]string{"example.com/team": "shop"}
	expectPolicy(t, "the garbage collector removes the finalizer and labels the registration", gc.Update(ctx, r), registryWritesPolicy, "only removes finalizers")
	r = getReg()
	r.Finalizers = nil
	r.Annotations = map[string]string{"example.com/team": "shop"}
	expectPolicy(t, "the garbage collector removes the finalizer and annotates the registration", gc.Update(ctx, r), registryWritesPolicy, "only removes finalizers")
	r = getReg()
	r.Finalizers = nil
	r.OwnerReferences = []metav1.OwnerReference{{APIVersion: "v1", Kind: "Namespace", Name: ns.Name, UID: ns.UID}}
	expectPolicy(t, "the garbage collector removes the finalizer and gives the registration an owner", gc.Update(ctx, r), registryWritesPolicy, "only removes finalizers")
	r = getReg()
	r.Finalizers = nil
	expectAllowed(t, "the garbage collector removes the registration's finalizer", gc.Update(ctx, r))
	pp = getParam()
	pp.Finalizers = nil
	expectAllowed(t, "the garbage collector removes the parameter's finalizer", gc.Update(ctx, pp))

	r = getReg()
	r.Spec.Epoch = 2
	expectAllowed(t, "the registry writer raises the registration's epoch", c.registry.Update(ctx, r))
}

// The namespace controller still empties and deletes a delivery namespace: it deletes what is
// in it, writes the namespace's status and removes the kubernetes finalizer, and the labels it
// leaves as they are.
func TestTheNamespaceControllerStillDeletesADeliveryNamespace(t *testing.T) {
	c := startCell(t)
	c.waitForPolicies(t)
	c.awaitRegistryPolicies(t)
	ctx := context.Background()
	namespaceController := c.as("system:serviceaccount:kube-system:namespace-controller")
	asNamespaceController, err := kubernetes.NewForConfig(c.cell.ConfigAs("system:serviceaccount:kube-system:namespace-controller"))
	if err != nil {
		t.Fatal(err)
	}
	kube := asNamespaceController.CoreV1().Namespaces()

	ns := deliveryNamespace("shop-production-teardown", tenantA.EnvironmentUID)
	mustCreate(t, c.registry, ns)
	mustCreate(t, c.registry, param(ns.Name, string(ns.UID), tenantA, 1, loopruntimev1.NamespaceRoleApp, nil))
	if err := c.admin.Delete(ctx, ns); err != nil {
		t.Fatal(err)
	}
	expectAllowed(t, "the namespace controller deletes the parameter",
		namespaceController.Delete(ctx, &loopruntimev1.CellEnvironment{ObjectMeta: metav1.ObjectMeta{Namespace: ns.Name, Name: loopruntimev1.CellEnvironmentParameterName}}))
	current := &corev1.Namespace{}
	if err := c.admin.Get(ctx, client.ObjectKeyFromObject(ns), current); err != nil {
		t.Fatal(err)
	}
	current.Status.Conditions = append(current.Status.Conditions, corev1.NamespaceCondition{
		Type: corev1.NamespaceDeletionContentFailure, Status: corev1.ConditionFalse, Reason: "ContentDeleted", LastTransitionTime: metav1.Now(),
	})
	expectAllowed(t, "the namespace controller writes the namespace's status", namespaceController.Status().Update(ctx, current))
	if err := c.admin.Get(ctx, client.ObjectKeyFromObject(ns), current); err != nil {
		t.Fatal(err)
	}
	current.Spec.Finalizers = nil
	_, err = kube.Finalize(ctx, current, metav1.UpdateOptions{})
	expectAllowed(t, "the namespace controller removes the kubernetes finalizer", err)
	if err := c.admin.Get(ctx, client.ObjectKeyFromObject(ns), &corev1.Namespace{}); !apierrors.IsNotFound(err) {
		t.Errorf("the delivery namespace after its finalizer was removed: %v, want it gone", err)
	}
}
