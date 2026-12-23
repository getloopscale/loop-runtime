// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package deliveryadmission_test

import (
	"context"
	"testing"

	authorizationv1 "k8s.io/api/authorization/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	loopruntimev1 "github.com/getloopscale/loop-runtime/operators/api/v1"
	"github.com/getloopscale/loop-runtime/operators/internal/barrier"
	"github.com/getloopscale/loop-runtime/operators/internal/celltest"
)

// The barrier and the retirement of roots run in the cell operator: it keeps the write record in
// ConfigMaps of the platform namespace, reads the environments' namespaces, creates the
// AnalysisRuns of a promotion, reads and checks the scale of a paused Deployment and the
// registration of the guard that holds it, and proves a root has no dependent, or a namespace
// no object, from a listing of every resource of the namespace (barrier.Verifier), a namespace
// already gone included. The production RBAC grants
// that much: the listing reads nothing by name and writes nothing.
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

	delivery := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "shop-production-a", Labels: map[string]string{deliveryLabel: "true"}}}
	mustCreate(t, c.admin, delivery)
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
		{"", "delete", "", "namespaces", false},
		// The AnalysisRuns of a promotion: the operator creates them and sets their spec.
		{delivery.Name, "create", "argoproj.io", "analysisruns", true},
		{delivery.Name, "list", "argoproj.io", "analysisruns", true},
		{delivery.Name, "update", "argoproj.io", "analysisruns/status", false},
		// The scale of a paused Deployment.
		{delivery.Name, "get", "apps", "deployments/scale", true},
		{delivery.Name, "update", "apps", "deployments/scale", true},
		{"", "get", "admissionregistration.k8s.io", "validatingwebhookconfigurations", true},
		{"", "update", "admissionregistration.k8s.io", "validatingwebhookconfigurations", false},
		// The listing of every resource of a delivery namespace: the dependents cert-manager
		// derives (Secrets, CertificateRequests) and those of the workload controllers.
		{delivery.Name, "list", "", "secrets", true},
		{delivery.Name, "list", "cert-manager.io", "certificaterequests", true},
		{delivery.Name, "list", "apps", "controllerrevisions", true},
		{delivery.Name, "list", "", "serviceaccounts", true},
		// A namespace already gone: an object admitted before its deletion can still be
		// stored there, and no RoleBinding of its own is left to grant the listing.
		{"gone-namespace", "list", "", "secrets", true},
		{"gone-namespace", "list", "argoproj.io", "analysisruns", true},
		// The listing reads no object by name and writes none.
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

// The barrier's write record lives in ConfigMaps of the platform namespace, which carries no
// delivery label: the cell's admission lets the operator open and update a record there, and
// write nothing else outside the delivery namespaces.
func TestOperatorKeepsTheWriteRecordInThePlatformNamespace(t *testing.T) {
	c := startCell(t)
	c.waitForPolicies(t)
	ctx := context.Background()
	ns := c.namespace(t, "shop-production-a", tenantA, 1, loopruntimev1.NamespaceRoleApp)
	record := &barrier.Store{Client: c.operator, Namespace: platformNamespace}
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
