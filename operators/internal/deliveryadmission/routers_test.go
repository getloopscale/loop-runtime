// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package deliveryadmission_test

import (
	"context"
	"slices"
	"testing"

	authorizationv1 "k8s.io/api/authorization/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/getloopscale/loop-runtime/operators/internal/celltest"
)

// The cell operator reads the runtime configuration of every router replica, through a port
// forward, to tell whether a root is still routed. It may do that in the router namespace only,
// and may not proxy to, exec into or change the router pods.
func TestOperatorReadsOnlyTheRouterReplicas(t *testing.T) {
	c := startCell(t)
	ctx := context.Background()
	user := "system:serviceaccount:" + platformNamespace + ":" + operatorSA
	can := func(namespace, verb, resource, subresource string) bool {
		review, err := c.clientset.AuthorizationV1().SubjectAccessReviews().Create(ctx, &authorizationv1.SubjectAccessReview{
			Spec: authorizationv1.SubjectAccessReviewSpec{
				User:   user,
				Groups: []string{"system:serviceaccounts", "system:serviceaccounts:" + platformNamespace, "system:authenticated"},
				ResourceAttributes: &authorizationv1.ResourceAttributes{
					Namespace: namespace, Verb: verb, Resource: resource, Subresource: subresource,
				},
			},
		}, metav1.CreateOptions{})
		if err != nil {
			t.Fatal(err)
		}
		return review.Status.Allowed
	}
	for _, want := range []struct {
		namespace, verb, resource, subresource string
		allowed                                bool
	}{
		{celltest.RouterNamespace, "list", "pods", "", true},
		{celltest.RouterNamespace, "create", "pods", "portforward", true},
		{celltest.RouterNamespace, "get", "pods", "proxy", false},
		{celltest.RouterNamespace, "create", "pods", "proxy", false},
		{celltest.RouterNamespace, "delete", "pods", "", false},
		{celltest.RouterNamespace, "create", "pods", "exec", false},
		{celltest.RouterNamespace, "create", "pods", "attach", false},
		{platformNamespace, "create", "pods", "portforward", false},
		{"shop-production-a", "create", "pods", "portforward", false},
	} {
		if got := can(want.namespace, want.verb, want.resource, want.subresource); got != want.allowed {
			t.Errorf("the cell operator %s %s/%s in %s: allowed %v, want %v", want.verb, want.resource, want.subresource, want.namespace, got, want.allowed)
		}
	}
}

// The cell operator's cluster-wide role never grants a port forward: a forward opens a tunnel to
// any port of a customer's pod. It reads the requests in flight on a root's pods over the pod
// network instead (routes.Routers.SidecarInFlight), and forwards ports only to the router pods,
// through the Role of the router namespace.
func TestOperatorClusterRoleGrantsNoPortForward(t *testing.T) {
	c := startCell(t)
	role := &rbacv1.ClusterRole{}
	if err := c.admin.Get(context.Background(), client.ObjectKey{Name: "loop-runtime-delivery-operator"}, role); err != nil {
		t.Fatal(err)
	}
	for _, rule := range role.Rules {
		if !slices.Contains(rule.APIGroups, "") && !slices.Contains(rule.APIGroups, "*") {
			continue
		}
		for _, r := range rule.Resources {
			if r == "pods/portforward" || r == "pods/*" || r == "*" || r == "*/portforward" {
				t.Errorf("the cell operator's ClusterRole grants %v on %s", rule.Verbs, r)
			}
		}
	}
}
