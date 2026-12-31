// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package deliveryadmission_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	admissionv1 "k8s.io/api/admission/v1"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	authorizationv1 "k8s.io/api/authorization/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	loopruntimev1 "github.com/getloopscale/loop-runtime/operators/api/v1"
	"github.com/getloopscale/loop-runtime/operators/internal/barrier"
	"github.com/getloopscale/loop-runtime/operators/internal/celltest"
	"github.com/getloopscale/loop-runtime/operators/internal/webhooktest"
)

// The barrier and the retirement of roots run in the cell operator: it keeps the write record in
// ConfigMaps of the platform namespace, reads the environments' namespaces, creates the
// AnalysisRuns of a promotion, reads and checks the scale of a paused Deployment and the
// registration of the guard that holds it, and proves a root has no dependent, or a namespace
// no object, from a listing of every resource of the namespace (barrier.Verifier). The listing
// is granted only where the operator holds a namespace (barrier.Writer.Hold), never
// cluster-wide: the operator reads no Secret of a namespace it does not hold (#1180).
func TestOperatorHoldsWhatTheBarrierAndTheRetirementNeed(t *testing.T) {
	c := startCell(t)
	ctx := context.Background()
	operator := celltest.ServiceAccount(operatorSA)
	can := func(namespace, verb, group, resource string) bool {
		review, err := c.clientset.AuthorizationV1().SubjectAccessReviews().Create(ctx, &authorizationv1.SubjectAccessReview{
			Spec: authorizationv1.SubjectAccessReviewSpec{
				User:   operator,
				Groups: []string{"system:serviceaccounts", "system:serviceaccounts:" + platformNamespace, "system:authenticated"},
				ResourceAttributes: &authorizationv1.ResourceAttributes{
					Namespace: namespace, Verb: verb, Group: group, Resource: resource,
				},
			},
		}, metav1.CreateOptions{})
		if err != nil {
			t.Fatal(err)
		}
		return review.Status.Allowed
	}

	delivery := deliveryNamespace("shop-production-a", tenantA.EnvironmentUID)
	mustCreate(t, c.registry, delivery)
	// The tenant controller grants nothing: it binds no role.
	escalation := &rbacv1.RoleBinding{
		ObjectMeta: metav1.ObjectMeta{Namespace: delivery.Name, Name: "escalation"},
		RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: "loop-runtime-delivery-operator-inventory"},
		Subjects:   []rbacv1.Subject{{Kind: rbacv1.ServiceAccountKind, Name: operatorSA, Namespace: platformNamespace}},
	}
	expectRBAC(t, "the tenant controller binds a role", c.registry.Create(ctx, escalation))

	for _, want := range []struct {
		namespace, verb, group, resource string
		allowed                          bool
	}{
		// The write record.
		{platformNamespace, "get", "", "configmaps", true},
		{platformNamespace, "create", "", "configmaps", true},
		{platformNamespace, "update", "", "configmaps", true},
		{delivery.Name, "create", "", "configmaps", false},
		// The environments' namespaces, by label and by name.
		{"", "list", "", "namespaces", true},
		{"", "get", "", "namespaces", true},
		{"", "update", "", "namespaces", false},
		// A gone namespace created again only for cleanup, and deleted (#1202): the policies
		// below and the barrier's cleanup webhook hold which.
		{"", "create", "", "namespaces", true},
		{"", "delete", "", "namespaces", true},
		// The AnalysisRuns of a promotion: the operator creates them and sets their spec.
		{delivery.Name, "create", "argoproj.io", "analysisruns", true},
		{delivery.Name, "list", "argoproj.io", "analysisruns", true},
		{delivery.Name, "update", "argoproj.io", "analysisruns/status", false},
		// The scale of a paused Deployment.
		{delivery.Name, "get", "apps", "deployments/scale", true},
		{delivery.Name, "update", "apps", "deployments/scale", true},
		{"", "get", "admissionregistration.k8s.io", "validatingwebhookconfigurations", true},
		{"", "update", "admissionregistration.k8s.io", "validatingwebhookconfigurations", false},
		// No listing of Secrets, nor of every resource, without a hold: not cluster-wide,
		// not in a namespace it does not hold.
		{"", "list", "", "secrets", false},
		{"", "watch", "", "secrets", false},
		{"", "get", "", "secrets", false},
		{delivery.Name, "list", "", "secrets", false},
		{"kube-system", "list", "", "secrets", false},
		{"gone-namespace", "list", "", "secrets", false},
		{delivery.Name, "list", "cert-manager.io", "certificaterequests", false},
		// The hold: the operator creates the RoleBinding of the inventory, reads it and
		// releases it, and may bind that one ClusterRole.
		{delivery.Name, "create", "rbac.authorization.k8s.io", "rolebindings", true},
		{delivery.Name, "delete", "rbac.authorization.k8s.io", "rolebindings", false},
		// Nothing read or written by name.
		{delivery.Name, "get", "", "secrets", false},
		{delivery.Name, "create", "", "secrets", false},
		{delivery.Name, "update", "", "secrets", false},
		{platformNamespace, "get", "", "secrets", false},
		{"kube-system", "get", "", "secrets", false},
		{"kube-system", "create", "", "configmaps", false},
		{delivery.Name, "delete", "", "persistentvolumeclaims", false},
	} {
		if got := can(want.namespace, want.verb, want.group, want.resource); got != want.allowed {
			t.Errorf("the cell operator %s %s.%s in %q: allowed %v, want %v", want.verb, want.resource, want.group, want.namespace, got, want.allowed)
		}
	}
}

// The operator holds a delivery namespace with the RoleBinding of the inventory, made by its
// own barrier write (barrier.Writer.Hold): there, and only there, it lists every resource,
// Secrets included, until it releases the hold. It cannot bind the inventory to anyone else,
// nor bind it outside the delivery namespaces.
func TestOperatorListsOnlyTheNamespacesItHolds(t *testing.T) {
	c := startCell(t)
	c.waitForPolicies(t)
	ctx := context.Background()
	held := c.namespace(t, "shop-production-a", tenantA, 1, loopruntimev1.NamespaceRoleApp)
	other := c.namespace(t, "shop-production-b", tenantA, 1, loopruntimev1.NamespaceRoleApp)
	self := rbacv1.Subject{Kind: rbacv1.ServiceAccountKind, Name: operatorSA, Namespace: platformNamespace}
	c.awaitRefusal(t, "the operator-holds policy", func() error {
		return c.operator.Create(ctx, hold(other.Name, self, "another"), client.DryRunAll)
	}, holdsPolicy, "binds only the inventory ClusterRole")
	rb := hold(held.Name, self, barrier.HoldName)
	expectAllowed(t, "the operator holds a delivery namespace", c.operator.Create(ctx, rb))
	deadline := time.Now().Add(propagationDeadline)
	for err := c.operator.List(ctx, &corev1.SecretList{}, client.InNamespace(held.Name)); err != nil; err = c.operator.List(ctx, &corev1.SecretList{}, client.InNamespace(held.Name)) {
		if time.Now().After(deadline) {
			t.Fatalf("the operator cannot list the namespace it holds: %v", err)
		}
		time.Sleep(100 * time.Millisecond)
	}
	expectRBAC(t, "the operator lists the Secrets of a namespace it does not hold", c.operator.List(ctx, &corev1.SecretList{}, client.InNamespace(other.Name)))
	expectRBAC(t, "the operator reads a Secret by name in the held namespace", c.operator.Get(ctx, client.ObjectKey{Namespace: held.Name, Name: "any"}, &corev1.Secret{}))
	expectPolicy(t, "the operator binds the inventory to another user", c.operator.Create(ctx, hold(other.Name, rbacv1.Subject{Kind: rbacv1.ServiceAccountKind, Name: "default", Namespace: other.Name}, barrier.HoldName)),
		holdsPolicy, "binds only the inventory ClusterRole")
	expectPolicy(t, "the operator holds a namespace under another name", c.operator.Create(ctx, hold(other.Name, self, "another")), holdsPolicy, "binds only the inventory ClusterRole")
	expectPolicy(t, "the operator holds a namespace outside the deliveries", c.operator.Create(ctx, hold("kube-system", self, barrier.HoldName)), namespacesPolicy, "writes only into the delivery namespaces")

	// The release: an update that removes the finalizer.
	if err := c.operator.Get(ctx, client.ObjectKeyFromObject(rb), rb); err != nil {
		t.Fatal(err)
	}
	rb.Finalizers = nil
	expectAllowed(t, "the operator releases its hold", c.operator.Update(ctx, rb))
	expectRBAC(t, "the operator deletes its hold", c.operator.Delete(ctx, rb))
}

// The barrier's write record lives in ConfigMaps of the platform namespace, which carries no
// delivery label: the cell's admission lets the operator open and update a record there, and
// write nothing else outside the delivery namespaces.
func TestOperatorKeepsTheWriteRecordInThePlatformNamespace(t *testing.T) {
	c := startCell(t)
	c.waitForPolicies(t)
	ctx := context.Background()
	ns := c.namespace(t, "shop-production-a", tenantA, 1, loopruntimev1.NamespaceRoleApp)
	record := &barrier.Store{Client: c.operator, Namespace: platformNamespace, Exempt: barrier.ExemptNamespaces(platformNamespace)}
	expectAllowed(t, "the operator opens the record of an environment", record.Open(ctx, "shop-production-a", 1, ns.Name))
	expectAllowed(t, "the operator closes the record of an environment", record.Close(ctx, "shop-production-a"))
	other := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: platformNamespace, Name: "operator-notes"}}
	expectPolicy(t, "the operator writes another ConfigMap in the platform namespace", c.operator.Create(ctx, other), namespacesPolicy, "writes only into the delivery namespaces")
	cm := &corev1.ConfigMap{}
	if err := c.admin.Get(ctx, client.ObjectKey{Namespace: platformNamespace, Name: barrier.Name("shop-production-a")}, cm); err != nil {
		t.Fatal(err)
	}
	expectRBAC(t, "the operator deletes a record", c.operator.Delete(ctx, cm))
}

// The cell's retirement of an environment that never had a record (A4 and A15 of the tombstone
// contract) runs as the operator: it opens the record with the namespaces the label list finds,
// holds each one, and closes the record before the first DELETE. The cell's policies admit each
// step for the operator. The delivery agent only reads the record and lists the environment's
// namespaces, to confirm the retirement, and writes neither.
func TestOperatorOpensHoldsAndClosesTheRecordOfARetirement(t *testing.T) {
	c := startCell(t)
	c.waitForPolicies(t)
	ctx := context.Background()
	ns := c.namespace(t, "shop-retired-a", tenantA, 1, loopruntimev1.NamespaceRoleApp)
	environment := tenantA.EnvironmentUID
	record := &barrier.Store{Client: c.operator, Namespace: platformNamespace, Exempt: barrier.ExemptNamespaces(platformNamespace)}
	expectAllowed(t, "the operator opens the record of a retirement", record.Open(ctx, environment, 3, ns.Name))
	self := rbacv1.Subject{Kind: rbacv1.ServiceAccountKind, Name: operatorSA, Namespace: platformNamespace}
	expectAllowed(t, "the operator holds the namespace of a retirement", c.operator.Create(ctx, hold(ns.Name, self, barrier.HoldName)))
	expectAllowed(t, "the operator closes the record of a retirement", record.Close(ctx, environment))
	got, err := (&barrier.Store{Client: c.admin, Namespace: platformNamespace}).Get(ctx, environment)
	if err != nil {
		t.Fatal(err)
	}
	if got.Phase != barrier.PhaseClosing || got.Generation != 3 || !slices.Equal(got.Namespaces, []string{ns.Name}) {
		t.Fatalf("the record is %+v, want it closing at generation 3 over %s", got, ns.Name)
	}

	cm := &corev1.ConfigMap{}
	expectAllowed(t, "the agent reads the record", c.agent.Get(ctx, client.ObjectKey{Namespace: platformNamespace, Name: barrier.Name(environment)}, cm))
	expectAllowed(t, "the agent lists the namespaces by label", c.agent.List(ctx, &corev1.NamespaceList{}, client.MatchingLabels{barrier.EnvironmentLabel: environment}))
	expectRBAC(t, "the agent writes the record", c.agent.Update(ctx, cm))
	expectRBAC(t, "the agent creates a record", c.agent.Create(ctx, &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: platformNamespace, Name: barrier.Name("other")}}))
	expectRBAC(t, "the agent deletes a namespace", c.agent.Delete(ctx, ns.DeepCopy()))
}

// A namespace of an environment gone with its hold left under its name is created again only
// to be deleted (#1202). The cell's policies let the operator create and delete only a
// namespace marked for cleanup, never a delivery namespace or one with the environment's
// label, let it release its hold there and write nothing else, and keep the delivery label
// off it for everyone.
func TestOperatorCreatesAndDeletesOnlyNamespacesMarkedForCleanup(t *testing.T) {
	c := startCell(t)
	c.waitForPolicies(t)
	ctx := context.Background()
	marked := func(name string, extra map[string]string) *corev1.Namespace {
		labels := map[string]string{barrier.CleanupLabel: "shop-production"}
		for k, v := range extra {
			labels[k] = v
		}
		return &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: labels}}
	}
	c.awaitRefusal(t, "the cleanup namespaces policy", func() error {
		return c.operator.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "cleanup-probe"}}, client.DryRunAll)
	}, cleanupNamespacesPolicy, "only namespaces marked for cleanup")
	// The two other cleanup policies this test asserts have bindings of their own, which the
	// API server loads on its own time: each is awaited like the first, or the writes it
	// refuses are admitted while its binding loads (#1895).
	probe := marked("cleanup-policies-probe", nil)
	expectAllowed(t, "the operator creates a namespace marked for cleanup to probe its policies", c.operator.Create(ctx, probe))
	c.awaitRefusal(t, "the cleanup namespaces take no objects policy", func() error {
		return c.admin.Create(ctx, &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: probe.Name, Name: "probe"}}, client.DryRunAll)
	}, cleanupTakesNoObjectsPolicy, "created again for cleanup only")
	c.awaitRefusal(t, "the cleanup namespaces stay closed policy", func() error {
		unmarked := &corev1.Namespace{}
		if err := c.admin.Get(ctx, client.ObjectKeyFromObject(probe), unmarked); err != nil {
			return err
		}
		delete(unmarked.Labels, barrier.CleanupLabel)
		return c.admin.Update(ctx, unmarked, client.DryRunAll)
	}, cleanupStaysClosedPolicy, "set only when the cell operator creates")
	// Since loop-runtime-cleanup-namespaces-stay-closed covers CREATE (#1528), it refuses this
	// namespace too, and the API server names whichever refusing policy it evaluated first.
	expectRefusedBy(t, "the operator creates a delivery namespace", c.operator.Create(ctx, marked("cleanup-delivery", map[string]string{deliveryLabel: "true"})),
		cleanupNamespacesPolicy, deliveryNamespacesPolicy, cleanupStaysClosedPolicy)
	expectPolicy(t, "the operator creates a namespace of an environment", c.operator.Create(ctx, marked("cleanup-environment", map[string]string{barrier.EnvironmentLabel: "shop-production"})),
		cleanupNamespacesPolicy, "only namespaces marked for cleanup")
	delivery := c.namespace(t, "shop-production-a", tenantA, 1, loopruntimev1.NamespaceRoleApp)
	c.register(t, delivery, tenantA, 1)
	c.awaitRefusal(t, "the retired namespaces policy", func() error { return c.operator.Delete(ctx, delivery.DeepCopy(), client.DryRunAll) },
		retiredNamespacesPolicy, "no tombstone covering its epoch 1")

	// A namespace marked for cleanup takes no object. Its name is new to the API server, so the
	// policy finds it whether or not the server's namespace cache has seen it yet: a cache miss
	// is read from the API server (#1249).
	expectAllowed(t, "the operator creates a namespace marked for cleanup", c.operator.Create(ctx, marked("shop-production-c", nil)))
	expectPolicy(t, "the admin creates a Deployment in a namespace marked for cleanup",
		c.admin.Create(ctx, deployment("shop-production-c", "other", tenantA, digestImage, nil)), cleanupTakesNoObjectsPolicy, "created again for cleanup only")
	expectPolicy(t, "the admin creates a ConfigMap in a namespace marked for cleanup",
		c.admin.Create(ctx, &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: "shop-production-c", Name: "late"}}), cleanupTakesNoObjectsPolicy, "created again for cleanup only")
	expectAllowed(t, "the operator deletes the namespace it created for cleanup", c.operator.Delete(ctx, marked("shop-production-c", nil)))

	// The way production gets there: a delivery namespace goes with its hold and a late
	// Deployment still stored under its name, and the operator creates it again for cleanup.
	// The API server's namespace cache may still show the namespace gone before, so what this
	// asserts holds for either: the operator releases its hold, and writes nothing else.
	ns := c.namespace(t, "shop-production-b", tenantA, 1, loopruntimev1.NamespaceRoleApp)
	rb := &rbacv1.RoleBinding{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns.Name, Name: barrier.HoldName, Finalizers: []string{barrier.HoldFinalizer}},
		RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: barrier.InventoryRole},
		Subjects:   []rbacv1.Subject{{Kind: rbacv1.ServiceAccountKind, Name: operatorSA, Namespace: platformNamespace}},
	}
	mustCreate(t, c.operator, rb)
	late := deployment(ns.Name, "late", tenantA, digestImage, nil)
	mustCreate(t, c.operator, late)
	c.leaveUnderName(t, ns, false)
	expectAllowed(t, "the operator creates the namespace gone with its hold again for cleanup", c.operator.Create(ctx, marked(ns.Name, nil)))
	if err := c.operator.Get(ctx, client.ObjectKeyFromObject(late), late); err != nil {
		t.Fatal(err)
	}
	late.Labels["changed"] = "true"
	expectRefusedBy(t, "the operator updates the late Deployment in the namespace created again for cleanup", c.operator.Update(ctx, late), namespacesPolicy, writesPolicy)
	if err := c.operator.Get(ctx, client.ObjectKeyFromObject(rb), rb); err != nil {
		t.Fatal(err)
	}
	rb.Finalizers = nil
	expectAllowed(t, "the operator releases its hold in the namespace created again for cleanup", c.operator.Update(ctx, rb))

	again := &corev1.Namespace{}
	if err := c.admin.Get(ctx, client.ObjectKeyFromObject(ns), again); err != nil {
		t.Fatal(err)
	}
	again.Labels[deliveryLabel] = "true"
	expectRefusedBy(t, "the admin gives a namespace marked for cleanup the delivery label", c.admin.Update(ctx, again), cleanupStaysClosedPolicy, deliveryNamespacesPolicy)
	if err := c.admin.Get(ctx, client.ObjectKeyFromObject(ns), again); err != nil {
		t.Fatal(err)
	}
	delete(again.Labels, barrier.CleanupLabel)
	expectPolicy(t, "the admin takes the cleanup label off a namespace marked for cleanup", c.admin.Update(ctx, again), cleanupStaysClosedPolicy, "set only when the cell operator creates")
	if err := c.admin.Get(ctx, client.ObjectKeyFromObject(ns), again); err != nil {
		t.Fatal(err)
	}
	again.Labels[barrier.CleanupLabel] = "other-environment"
	expectPolicy(t, "the admin changes the cleanup label of a namespace", c.admin.Update(ctx, again), cleanupStaysClosedPolicy, "set only when the cell operator creates")

	// The label is set only by the operator's CREATE: a namespace marked by an update would be
	// marked before the API server's namespace cache sees it (#1249).
	plain := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "cleanup-relabel"}}
	mustCreate(t, c.admin, plain)
	plain.Labels = map[string]string{barrier.CleanupLabel: "shop-production"}
	expectPolicy(t, "the admin marks an existing namespace for cleanup", c.admin.Update(ctx, plain), cleanupStaysClosedPolicy, "set only when the cell operator creates")
	// Nor does anyone but the operator create a namespace with it: the barrier lets a stale
	// leader release the hold of a namespace marked for cleanup (#1528).
	expectPolicy(t, "the admin creates a namespace marked for cleanup", c.admin.Create(ctx, marked("cleanup-by-admin", nil)), cleanupStaysClosedPolicy, "set only when the cell operator creates")
	expectAllowed(t, "the operator deletes the namespace it marked for cleanup", c.operator.Delete(ctx, marked("shop-production-b", nil)))
}

// What was stored under a gone namespace's name comes back when the operator creates it again
// for cleanup (#1202), without the CellEnvironment it was written under: the namespace
// controller deletes a release there all the same, and no one creates one there.
func TestNamespaceControllerDeletesALateReleaseInANamespaceMarkedForCleanup(t *testing.T) {
	c := startCell(t)
	c.waitForPolicies(t)
	ctx := context.Background()
	namespaceController := c.as("system:serviceaccount:kube-system:namespace-controller")
	const name = "late-release"
	creates := c.serveCleanupWrites(t)
	// The cells' policy refuses every CREATE in a namespace whose cleanup label the API
	// server's namespace cache shows, before any webhook is called. Without it, a refusal
	// here can only come from the cleanup admission, which this test serves with a client
	// that reads the namespace from the API server (#1298, #1322), and each refusal must come
	// with that client's read of the namespace created again, made while deciding that CREATE.
	// The test does not make the cache stale: that the registration is chosen whatever the
	// cache shows is TestCleanupCreatesAreSentByOneRegistrationWhateverTheCacheShows, in the
	// barrier package.
	c.turnOffPolicy(t, cleanupTakesNoObjectsPolicy)
	// An environment's namespace carries the environment's label from its creation.
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: map[string]string{barrier.EnvironmentLabel: name}}}
	mustCreate(t, c.admin, ns)
	p := param(name, string(ns.UID), tenantA, 1, loopruntimev1.NamespaceRoleApp, nil)
	mustCreate(t, c.registry, p)
	c.awaitParameter(t, name, tenantA, 1)
	expectAllowed(t, "the agent creates a release", c.agent.Create(ctx, release(name, "r1", tenantA, 1, 1)))
	// The release outlived its namespace and its parameter, and the operator creates the
	// namespace again for cleanup: a namespace carries the cleanup label only from that CREATE.
	if err := c.registry.Delete(ctx, p); err != nil {
		t.Fatal(err)
	}
	c.awaitNoParameter(t, name)
	c.leaveUnderName(t, ns, true)
	again := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: map[string]string{barrier.CleanupLabel: name}}}
	expectAllowed(t, "the operator creates the namespace again for cleanup", c.operator.Create(ctx, again))
	if again.UID == "" || again.UID == ns.UID {
		t.Fatalf("the namespace created again has UID %q, the one gone before %q", again.UID, ns.UID)
	}
	// The release binding leaves the namespace out once the API server's namespace cache shows
	// the cleanup label; until the namespace is deleted, only the deletion policy refuses the
	// namespace controller.
	deadline := time.Now().Add(propagationDeadline)
	for {
		v := classify(namespaceController.Delete(ctx, release(name, "r1", tenantA, 1, 1), client.DryRunAll))
		if v.policy == recordsDeletionPolicy && strings.Contains(v.detail, notBeingDeleted) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the namespace controller's DELETE in a namespace marked for cleanup is refused by another than the deletion policy: %s", v)
		}
		time.Sleep(100 * time.Millisecond)
	}
	expectCleanupRefusal(t, "the agent creates a release in a namespace marked for cleanup", c.agent.Create(ctx, release(name, "r2", tenantA, 1, 1)))
	expectCleanupRefusal(t, "the admin creates a ConfigMap in a namespace marked for cleanup", c.admin.Create(ctx, &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: name, Name: "late"}}))
	for _, key := range []string{name + "/r2", name + "/late"} {
		if !creates.sent(key) {
			t.Errorf("the API server did not send the cleanup admission the CREATE of %s", key)
		}
		if read := creates.readFor(key); !slices.Equal(read, []types.UID{again.UID}) {
			t.Errorf("deciding the CREATE of %s, the cleanup admission read the namespaces with UIDs %v from the API server, want only the one created again, %s (the one gone before: %s)", key, read, again.UID, ns.UID)
		}
	}
	// The operator deletes the namespace it created for cleanup, and the namespace controller
	// deletes the late release.
	if err := c.operator.Delete(ctx, again); err != nil {
		t.Fatal(err)
	}
	c.awaitNamespaceDeletionSeen(t, name, "r1")
	expectAllowed(t, "the namespace controller deletes the late release", namespaceController.Delete(ctx, release(name, "r1", tenantA, 1, 1)))
}

// cleanupRefusal is how the API server reports the cleanup admission's refusal of a write in
// a namespace created again for cleanup.
var cleanupRefusal = regexp.MustCompile(`admission webhook "creates\.` + regexp.QuoteMeta(barrier.CleanupWebhookName) + `" denied the request: namespace \S+ was created again for cleanup only`)

// expectCleanupRefusal wants the write refused by the barrier's cleanup admission because its
// namespace was created again for cleanup, and by nothing else.
func expectCleanupRefusal(t *testing.T, what string, err error) {
	t.Helper()
	if err == nil || !cleanupRefusal.MatchString(err.Error()) {
		t.Errorf("%s: %s, want the cleanup admission's refusal because the namespace was created again for cleanup only", what, classify(err))
	}
}

// turnOffPolicy deletes a policy's binding, and returns once the API server no longer applies
// it: when a CREATE it would refuse, in a namespace of its own, is admitted or refused by the
// cleanup admission.
func (c *cell) turnOffPolicy(t *testing.T, policy string) {
	t.Helper()
	ctx := context.Background()
	binding := &admissionregistrationv1.ValidatingAdmissionPolicyBinding{ObjectMeta: metav1.ObjectMeta{Name: policy}}
	if err := c.admin.Delete(ctx, binding); err != nil {
		t.Fatalf("delete the binding of %s: %v", policy, err)
	}
	const probe = "policy-off-probe"
	expectAllowed(t, "the operator creates a namespace for cleanup",
		c.operator.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: probe, Labels: map[string]string{barrier.CleanupLabel: probe}}}))
	deadline := time.Now().Add(propagationDeadline)
	for i := 0; ; i++ {
		err := c.admin.Create(ctx, &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: probe, Name: fmt.Sprintf("probe-%d", i)}})
		// Only an answer the policy did not give tells it is off: an error of the API server
		// or of the transport tells nothing.
		if err == nil || cleanupRefusal.MatchString(err.Error()) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("the API server still applied %s %s after its binding was deleted (last answer: %s)", policy, propagationDeadline, classify(err))
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// sentCreates is the namespace and name of every CREATE the API server sent the cleanup
// admission, with the UIDs of the namespaces the admission read from the API server while it
// decided each. The admission decides one request at a time (serial), so a read is the
// request's being decided.
type sentCreates struct {
	serial   sync.Mutex
	mu       sync.Mutex
	keys     map[string]bool
	reads    map[string][]types.UID
	deciding string
}

func (s *sentCreates) add(key string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.keys[key] = true
}

// decide runs the admission on one request, recording its reads under key ("" for none).
func (s *sentCreates) decide(key string, admit func()) {
	s.serial.Lock()
	defer s.serial.Unlock()
	s.mu.Lock()
	s.deciding = key
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		s.deciding = ""
		s.mu.Unlock()
	}()
	admit()
}

func (s *sentCreates) read(uid types.UID) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.deciding != "" {
		s.reads[s.deciding] = append(s.reads[s.deciding], uid)
	}
}

func (s *sentCreates) readFor(key string) []types.UID {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.reads[key])
}

// recordingReader reads from the API server through reader, and records the UID of every
// namespace it returns with the request being decided.
type recordingReader struct {
	client.Reader
	creates *sentCreates
}

func (r recordingReader) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	err := r.Reader.Get(ctx, key, obj, opts...)
	if ns, ok := obj.(*corev1.Namespace); ok && err == nil {
		r.creates.read(ns.UID)
	}
	return err
}

func (s *sentCreates) sent(key string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.keys[key]
}

// serveCleanupWrites serves the barrier's cleanup admission and registers it as a cell does for
// the writes in namespaces: every CREATE outside the exempt namespaces, and the UPDATEs in a
// namespace marked for cleanup. It returns once the API server sends the admission a CREATE in
// a namespace with the environment's label, with the CREATEs sent to the admission.
func (c *cell) serveCleanupWrites(t *testing.T) *sentCreates {
	t.Helper()
	ctx := context.Background()
	operator := celltest.ServiceAccount(operatorSA)
	creates := &sentCreates{keys: map[string]bool{}, reads: map[string][]types.UID{}}
	h, err := barrier.CleanupAdmission{Operator: operator, Record: &barrier.Store{Client: c.admin, Namespace: platformNamespace, Exempt: barrier.ExemptNamespaces(platformNamespace)},
		Namespaces: recordingReader{Reader: c.admin, creates: creates}}.Handler()
	if err != nil {
		t.Fatal(err)
	}
	const probeNamespace = "cleanup-probe"
	var probed atomic.Bool
	srv := webhooktest.Serve(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		var review admissionv1.AdmissionReview
		key := ""
		if json.Unmarshal(body, &review) == nil && review.Request != nil {
			if review.Request.Namespace == probeNamespace {
				probed.Store(true)
			}
			if review.Request.Operation == admissionv1.Create {
				key = review.Request.Namespace + "/" + review.Request.Name
				creates.add(key)
			}
		}
		r.Body = io.NopCloser(bytes.NewReader(body))
		creates.decide(key, func() { h.ServeHTTP(w, r) })
	}))
	cfg := &admissionregistrationv1.ValidatingWebhookConfiguration{ObjectMeta: metav1.ObjectMeta{Name: "cleanup-writes"}}
	for _, hook := range barrier.CleanupWebhooks(admissionregistrationv1.WebhookClientConfig{URL: &srv.Base, CABundle: srv.CA}, operator, barrier.ExemptNamespaces(platformNamespace)) {
		// The operator's CREATE and DELETE of namespaces are checked against the record,
		// which these tests do not keep.
		if hook.Name == "objects."+barrier.CleanupWebhookName || hook.Name == "creates."+barrier.CleanupWebhookName {
			cfg.Webhooks = append(cfg.Webhooks, hook)
		}
	}
	if len(cfg.Webhooks) != 2 {
		t.Fatalf("the cleanup admission registers %d of the writes' registrations, want 2", len(cfg.Webhooks))
	}
	mustCreate(t, c.admin, cfg)
	mustCreate(t, c.admin, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: probeNamespace, Labels: map[string]string{barrier.EnvironmentLabel: probeNamespace}}})
	deadline := time.Now().Add(propagationDeadline)
	for i := 0; !probed.Load(); i++ {
		err := c.admin.Create(ctx, &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: probeNamespace, Name: fmt.Sprintf("probe-%d", i)}})
		if time.Now().After(deadline) {
			t.Fatalf("the API server sent the cleanup admission no CREATE within %s (last answer: %v)", propagationDeadline, err)
		}
		time.Sleep(100 * time.Millisecond)
	}
	return creates
}

// leaveUnderName ends a namespace as the namespace controller does when something was stored
// after its last check: its parameter is deleted, and with it its releases unless one is left
// late (lateRelease); it is finalized, and the hold and whatever else is still there stay
// under its name.
func (c *cell) leaveUnderName(t *testing.T, ns *corev1.Namespace, lateRelease bool) {
	t.Helper()
	ctx := context.Background()
	if err := c.admin.Delete(ctx, ns); err != nil {
		t.Fatal(err)
	}
	// Only the namespace controller deletes a release, once the namespace is going away.
	if !lateRelease {
		c.emptyReleasesAsNamespaceController(t, ns.Name)
	}
	if err := c.admin.DeleteAllOf(ctx, &loopruntimev1.CellEnvironment{}, client.InNamespace(ns.Name)); err != nil {
		t.Fatalf("empty namespace %s: %v", ns.Name, err)
	}
	current := &corev1.Namespace{}
	if err := c.admin.Get(ctx, client.ObjectKeyFromObject(ns), current); err != nil {
		t.Fatal(err)
	}
	current.Spec.Finalizers = nil
	if _, err := c.clientset.CoreV1().Namespaces().Finalize(ctx, current, metav1.UpdateOptions{}); err != nil {
		t.Fatalf("finalize namespace %s: %v", ns.Name, err)
	}
	if err := c.admin.Get(ctx, client.ObjectKeyFromObject(ns), &corev1.Namespace{}); !apierrors.IsNotFound(err) {
		t.Fatalf("namespace %s after its finalization: %v, want not found", ns.Name, err)
	}
}

// expectRefusedBy wants the write refused by one of the named policies.
func expectRefusedBy(t *testing.T, what string, err error, policies ...string) {
	t.Helper()
	if v := classify(err); v.cause != "admission" || !slices.Contains(policies, v.policy) {
		t.Errorf("%s: %s, want a refusal by one of %v", what, v, policies)
	}
}

// hold is a RoleBinding named name in ns that binds the inventory ClusterRole to subject, with
// the hold's finalizer.
func hold(ns string, subject rbacv1.Subject, name string) *rbacv1.RoleBinding {
	return &rbacv1.RoleBinding{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name, Finalizers: []string{barrier.HoldFinalizer}},
		RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: barrier.InventoryRole},
		Subjects:   []rbacv1.Subject{subject},
	}
}
