// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package deliveryadmission_test

import (
	"context"
	"strings"
	"testing"

	authorizationv1 "k8s.io/api/authorization/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/getloopscale/loop-runtime/operators/internal/celltest"
)

// inventoryRole is the ClusterRole the tenant controller binds in each delivery namespace: the
// operator lists everything there, and nowhere else.
const inventoryRole = "loop-runtime-delivery-operator-inventory"

// The barrier and the retirement of roots run in the cell operator: it keeps the write record in
// ConfigMaps of the platform namespace, reads the environments' namespaces, creates the
// AnalysisRuns of a promotion, and proves a root has no dependent, or a namespace no object,
// from a listing of every resource of the namespace (barrier.Verifier). The production RBAC
// grants that much, and the listing only where the tenant controller bound it.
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
	other := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "another-team"}}
	mustCreate(t, c.admin, other)
	binding := func(ns, role string) *rbacv1.RoleBinding {
		return &rbacv1.RoleBinding{
			ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: inventoryRole},
			RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: role},
			Subjects:   []rbacv1.Subject{{Kind: rbacv1.ServiceAccountKind, Name: operatorSA, Namespace: platformNamespace}},
		}
	}
	// The tenant controller binds the listing in the namespace it creates, and binds nothing
	// else.
	expectAllowed(t, "the tenant controller binds the operator's listing in a delivery namespace", c.registry.Create(ctx, binding(delivery.Name, inventoryRole)))
	escalation := binding(delivery.Name, "cluster-admin")
	escalation.Name = "escalation"
	if err := c.registry.Create(ctx, escalation); !apierrors.IsForbidden(err) || !strings.Contains(err.Error(), "attempting to grant RBAC permissions not currently held") {
		t.Errorf("the tenant controller binds cluster-admin: %v, want the RBAC escalation refusal", err)
	}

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
		// The listing of every resource of a delivery namespace: the dependents cert-manager
		// derives (Secrets, CertificateRequests) and those of the workload controllers.
		{delivery.Name, "list", "", "secrets", true},
		{delivery.Name, "list", "cert-manager.io", "certificaterequests", true},
		{delivery.Name, "list", "apps", "controllerrevisions", true},
		{delivery.Name, "list", "", "serviceaccounts", true},
		// The listing reads no Secret by name and writes none.
		{delivery.Name, "get", "", "secrets", false},
		{delivery.Name, "create", "", "secrets", false},
		{delivery.Name, "update", "", "secrets", false},
		// Nowhere the tenant controller did not bind it.
		{platformNamespace, "list", "", "secrets", false},
		{other.Name, "list", "", "secrets", false},
		{"kube-system", "list", "", "secrets", false},
		{"", "list", "", "secrets", false},
	} {
		if got := can(want.namespace, want.verb, want.group, want.resource); got != want.allowed {
			t.Errorf("the cell operator %s %s.%s in %q: allowed %v, want %v", want.verb, want.resource, want.group, want.namespace, got, want.allowed)
		}
	}
}
