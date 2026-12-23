// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package deliveryadmission_test

import (
	"context"
	"slices"
	"sync"
	"testing"
	"time"

	authorizationv1 "k8s.io/api/authorization/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	k8sruntime "k8s.io/apimachinery/pkg/runtime"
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

// A review asked before the authorizer sees a binding is refused, whatever the binding says:
// the router Role's binding is created again a second after the review is due, as a slow
// informer would deliver it. celltest.AwaitBindings returns only once the authorizer answers
// from it, and the review asked then is allowed (#1190).
func TestReviewsWaitForTheAuthorizerToSeeTheBinding(t *testing.T) {
	c := startCell(t)
	ctx := context.Background()
	rb := &rbacv1.RoleBinding{}
	key := client.ObjectKey{Namespace: celltest.RouterNamespace, Name: "loop-runtime-delivery-operator-routers"}
	if err := c.admin.Get(ctx, key, rb); err != nil {
		t.Fatal(err)
	}
	if err := c.admin.Delete(ctx, rb); err != nil {
		t.Fatal(err)
	}
	review := func() bool {
		r, err := c.clientset.AuthorizationV1().SubjectAccessReviews().Create(ctx, &authorizationv1.SubjectAccessReview{
			Spec: authorizationv1.SubjectAccessReviewSpec{
				User:   celltest.ServiceAccount(operatorSA),
				Groups: []string{"system:serviceaccounts", "system:serviceaccounts:" + platformNamespace, "system:authenticated"},
				ResourceAttributes: &authorizationv1.ResourceAttributes{
					Namespace: celltest.RouterNamespace, Verb: "create", Resource: "pods", Subresource: "portforward",
				},
			},
		}, metav1.CreateOptions{})
		if err != nil {
			t.Fatal(err)
		}
		return r.Status.Allowed
	}
	eventuallyRefused := time.Now().Add(celltest.BindingDeadline)
	for review() {
		if time.Now().After(eventuallyRefused) {
			t.Fatal("the authorizer still answers from the deleted binding")
		}
		time.Sleep(50 * time.Millisecond)
	}
	again := &rbacv1.RoleBinding{ObjectMeta: metav1.ObjectMeta{Namespace: rb.Namespace, Name: rb.Name}, RoleRef: rb.RoleRef, Subjects: rb.Subjects}
	obj, err := k8sruntime.DefaultUnstructuredConverter.ToUnstructured(again)
	if err != nil {
		t.Fatal(err)
	}
	u := &unstructured.Unstructured{Object: obj}
	u.SetKind("RoleBinding")
	if review() {
		t.Fatal("a review asked before the binding exists was allowed")
	}
	// The binding is created only once the wait has seen a refusal: the wait starts before
	// the authorizer can answer from it, whatever the scheduling.
	firstRefusal, created := make(chan struct{}), make(chan error, 1)
	var once sync.Once
	go func() {
		<-firstRefusal
		created <- c.admin.Create(ctx, again.DeepCopy())
	}()
	celltest.AwaitBindingsObserved(t, c.cell, []*unstructured.Unstructured{u}, func() { once.Do(func() { close(firstRefusal) }) })
	if !review() {
		t.Fatal("the review asked as soon as AwaitBindings returned was refused")
	}
	select {
	case err := <-created:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(celltest.BindingDeadline):
		t.Fatal("the binding was not created again")
	}
}
