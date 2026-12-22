// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package deliveryadmission_test

import (
	"context"
	"testing"

	authorizationv1 "k8s.io/api/authorization/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// routerNamespace is where the cell's Traefik runs.
const routerNamespace = "traefik"

// The cell operator reads the runtime configuration of every router replica, through the
// pods/proxy subresource, to tell whether a root is still routed. It may do that in the
// router namespace only, and may not change the router pods.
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
		{routerNamespace, "list", "pods", "", true},
		{routerNamespace, "get", "pods", "proxy", true},
		{routerNamespace, "create", "pods", "proxy", false},
		{routerNamespace, "delete", "pods", "", false},
		{routerNamespace, "create", "pods", "exec", false},
		{platformNamespace, "get", "pods", "proxy", false},
		{"shop-production-a", "get", "pods", "proxy", false},
	} {
		if got := can(want.namespace, want.verb, want.resource, want.subresource); got != want.allowed {
			t.Errorf("the cell operator %s %s/%s in %s: allowed %v, want %v", want.verb, want.resource, want.subresource, want.namespace, got, want.allowed)
		}
	}
}
