// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package celltest

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	authorizationv1 "k8s.io/api/authorization/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	k8sruntime "k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// BindingDeadline is how long AwaitBindings waits for the authorizer to see a binding.
const BindingDeadline = 30 * time.Second

// AwaitBindings waits until the API server's authorizer answers from every RoleBinding and
// ClusterRoleBinding in objs: for each, a SubjectAccessReview of its first subject for the
// first rule of its role is allowed. The authorizer reads bindings from an informer, so a
// review asked right after a binding is created can be answered without it (#1190). The
// review it waits on must be granted by that binding alone, which holds for the delivery
// contract's bindings: a grant from another binding would end the wait early.
func AwaitBindings(t testing.TB, c *Cell, objs []*unstructured.Unstructured) {
	t.Helper()
	AwaitBindingsObserved(t, c, objs, nil)
}

// AwaitBindingsObserved is AwaitBindings, calling refused (when set) after each review the
// authorizer refuses.
func AwaitBindingsObserved(t testing.TB, c *Cell, objs []*unstructured.Unstructured, refused func()) {
	t.Helper()
	kube, err := kubernetes.NewForConfig(c.Config)
	if err != nil {
		t.Fatal(err)
	}
	for _, obj := range objs {
		namespace, ref, subjects, ok := binding(t, obj)
		if !ok || len(subjects) == 0 {
			continue
		}
		ctx, cancel := context.WithTimeout(context.Background(), BindingDeadline)
		defer cancel()
		rules, err := rulesOf(ctx, c.Admin, namespace, ref)
		if err != nil {
			t.Fatalf("the role of %s %s: %v", obj.GetKind(), obj.GetName(), err)
		}
		if len(rules) == 0 || len(rules[0].Verbs) == 0 {
			continue
		}
		spec, ok := review(subjects[0], namespace, rules[0])
		if !ok {
			continue
		}
		started := time.Now()
		for {
			r, err := kube.AuthorizationV1().SubjectAccessReviews().Create(ctx, &authorizationv1.SubjectAccessReview{Spec: spec}, metav1.CreateOptions{})
			if err != nil {
				t.Fatalf("the review of %s %s/%s: %v", obj.GetKind(), namespace, obj.GetName(), err)
			}
			if r.Status.Allowed {
				if waited := time.Since(started); waited > time.Second {
					t.Logf("the authorizer answered from %s %s/%s after %s", obj.GetKind(), namespace, obj.GetName(), waited.Round(time.Millisecond))
				}
				break
			}
			if refused != nil {
				refused()
			}
			select {
			case <-ctx.Done():
				t.Fatalf("the authorizer did not answer from %s %s/%s within %s: %+v", obj.GetKind(), namespace, obj.GetName(), BindingDeadline, r.Status)
			case <-time.After(50 * time.Millisecond):
			}
		}
	}
}

func binding(t testing.TB, obj *unstructured.Unstructured) (namespace string, ref rbacv1.RoleRef, subjects []rbacv1.Subject, ok bool) {
	t.Helper()
	switch obj.GetKind() {
	case "RoleBinding":
		b := &rbacv1.RoleBinding{}
		if err := k8sruntime.DefaultUnstructuredConverter.FromUnstructured(obj.Object, b); err != nil {
			t.Fatal(err)
		}
		return b.Namespace, b.RoleRef, b.Subjects, true
	case "ClusterRoleBinding":
		b := &rbacv1.ClusterRoleBinding{}
		if err := k8sruntime.DefaultUnstructuredConverter.FromUnstructured(obj.Object, b); err != nil {
			t.Fatal(err)
		}
		return "", b.RoleRef, b.Subjects, true
	}
	return "", rbacv1.RoleRef{}, nil, false
}

func rulesOf(ctx context.Context, c client.Client, namespace string, ref rbacv1.RoleRef) ([]rbacv1.PolicyRule, error) {
	if ref.Kind == "ClusterRole" {
		role := &rbacv1.ClusterRole{}
		err := c.Get(ctx, client.ObjectKey{Name: ref.Name}, role)
		return role.Rules, err
	}
	role := &rbacv1.Role{}
	err := c.Get(ctx, client.ObjectKey{Namespace: namespace, Name: ref.Name}, role)
	return role.Rules, err
}

// review is the SubjectAccessReview of subject for one request rule grants in namespace.
func review(subject rbacv1.Subject, namespace string, rule rbacv1.PolicyRule) (authorizationv1.SubjectAccessReviewSpec, bool) {
	spec := authorizationv1.SubjectAccessReviewSpec{}
	switch subject.Kind {
	case rbacv1.ServiceAccountKind:
		// A RoleBinding's ServiceAccount without a namespace is of the binding's namespace.
		saNamespace := subject.Namespace
		if saNamespace == "" {
			saNamespace = namespace
		}
		spec.User = fmt.Sprintf("system:serviceaccount:%s:%s", saNamespace, subject.Name)
		spec.Groups = []string{"system:serviceaccounts", "system:serviceaccounts:" + saNamespace, "system:authenticated"}
	case rbacv1.UserKind:
		spec.User = subject.Name
	case rbacv1.GroupKind:
		spec.User, spec.Groups = "celltest-member", []string{subject.Name}
	default:
		return spec, false
	}
	if len(rule.NonResourceURLs) > 0 {
		spec.NonResourceAttributes = &authorizationv1.NonResourceAttributes{Path: rule.NonResourceURLs[0], Verb: rule.Verbs[0]}
		return spec, true
	}
	if len(rule.APIGroups) == 0 || len(rule.Resources) == 0 {
		return spec, false
	}
	attrs := &authorizationv1.ResourceAttributes{Namespace: namespace, Verb: rule.Verbs[0], Group: rule.APIGroups[0], Resource: rule.Resources[0]}
	if len(rule.ResourceNames) > 0 {
		attrs.Name = rule.ResourceNames[0]
	}
	if res, sub, found := strings.Cut(attrs.Resource, "/"); found {
		attrs.Resource, attrs.Subresource = res, sub
	}
	spec.ResourceAttributes = attrs
	return spec, true
}
