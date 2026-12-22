// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package deliveryadmission_test

import (
	"context"
	"strings"
	"testing"

	authorizationv1 "k8s.io/api/authorization/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"

	loopruntimev1 "github.com/getloopscale/loop-runtime/operators/api/v1"
	"github.com/getloopscale/loop-runtime/operators/internal/celltest"
)

// The cell operator reads the runtime configuration of every router replica, and the requests in
// flight on the pods of a root, through a port forward, to tell whether a root is still routed.
// Authorization lets it forward a port of any pod; the connects policy holds it to the router
// namespace and the delivery namespaces. It may not proxy to, exec into, attach to or change
// a pod.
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
		{platformNamespace, "create", "pods", "portforward", true},
		{"shop-production-a", "create", "pods", "portforward", true},
		{"shop-production-a", "create", "pods", "exec", false},
		{"shop-production-a", "get", "pods", "proxy", false},
	} {
		if got := can(want.namespace, want.verb, want.resource, want.subresource); got != want.allowed {
			t.Errorf("the cell operator %s %s/%s in %s: allowed %v, want %v", want.verb, want.resource, want.subresource, want.namespace, got, want.allowed)
		}
	}
}

// The connects policy admits the cell operator's port forwards to the pods of the router
// namespace and of the delivery namespaces only. envtest has no kubelet, so an admitted forward
// fails after admission, on the pod's missing node; a refused one fails at the policy.
func TestOperatorForwardsOnlyToRoutersAndDeliveryPods(t *testing.T) {
	c := startCell(t)
	c.waitForPolicies(t)
	ctx := context.Background()
	c.namespace(t, "shop-forward", tenantA, 1, loopruntimev1.NamespaceRoleApp)
	mustCreate(t, c.admin, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "plain-forward"}})
	for _, ns := range []string{"shop-forward", "plain-forward", celltest.RouterNamespace, platformNamespace} {
		mustCreate(t, c.admin, &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "target"},
			Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "app", Image: digestImage}}},
		})
	}
	cfg := rest.CopyConfig(c.config)
	cfg.Impersonate = rest.ImpersonationConfig{
		UserName: celltest.ServiceAccount(operatorSA),
		Groups:   []string{"system:serviceaccounts", "system:serviceaccounts:" + platformNamespace, "system:authenticated"},
	}
	operator, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		t.Fatal(err)
	}
	forward := func(ns string) error {
		return operator.CoreV1().RESTClient().Post().Namespace(ns).Resource("pods").Name("target").
			SubResource("portforward").Param("ports", "9901").Do(ctx).Error()
	}
	c.awaitRefusal(t, "the connects policy", func() error { return forward(platformNamespace) }, connectsPolicy, "forwards ports only to the router pods and the delivery namespaces")
	for _, ns := range []string{"shop-forward", celltest.RouterNamespace} {
		if v := classify(forward(ns)); v.cause != "other" || !strings.Contains(v.detail, "does not have a host assigned") {
			t.Errorf("the cell operator forwards a port of a pod in %s: %s, want it past authorization and admission", ns, v)
		}
	}
	for _, ns := range []string{"plain-forward", platformNamespace} {
		expectPolicy(t, "the cell operator forwards a port of a pod in "+ns, forward(ns), connectsPolicy, "forwards ports only to the router pods and the delivery namespaces")
	}
}
