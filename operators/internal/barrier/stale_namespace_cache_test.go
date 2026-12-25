// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package barrier_test

import (
	"context"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// terminatingRefusal is the error NamespaceLifecycle admission returns for a create in a
// namespace its cache shows Terminating, built as k8s.io/apiserver v0.34.1 builds it
// (pkg/admission/plugin/namespace/lifecycle/admission.go:174-180).
func terminatingRefusal(namespace, name string) error {
	err := apierrors.NewForbidden(schema.GroupResource{Resource: "configmaps"}, name,
		fmt.Errorf("unable to create new content in namespace %s because it is being terminated", namespace))
	err.ErrStatus.Details.Causes = append(err.ErrStatus.Details.Causes, metav1.StatusCause{
		Type:    corev1.NamespaceTerminatingCause,
		Message: fmt.Sprintf("namespace %s is being terminated", namespace),
		Field:   "metadata.namespace",
	})
	return err
}

// staleCache refuses the first refusals creates in namespace as a stale NamespaceLifecycle
// cache does, and passes every other request to the API server.
type staleCache struct {
	client.Client
	namespace string
	refusals  int64
	// refusal, if set, is the error refused creates get in place of terminatingRefusal.
	refusal func(namespace, name string) error
	sent    atomic.Int64
}

func (c *staleCache) Create(ctx context.Context, obj client.Object, opts ...client.CreateOption) error {
	if obj.GetNamespace() == c.namespace && c.sent.Add(1) <= c.refusals {
		if c.refusal != nil {
			return c.refusal(c.namespace, obj.GetName())
		}
		return terminatingRefusal(c.namespace, obj.GetName())
	}
	return c.Client.Create(ctx, obj, opts...)
}

func content(namespace string) *corev1.ConfigMap {
	return &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: "content"}}
}

func activeNamespace(t *testing.T) *corev1.Namespace {
	t.Helper()
	ctx := context.Background()
	name, err := newNamespace(ctx, "stale-cache")
	if err != nil {
		t.Fatal(err)
	}
	ns := &corev1.Namespace{}
	if err := admin.Get(ctx, client.ObjectKey{Name: name}, ns); err != nil {
		t.Fatal(err)
	}
	return ns
}

// A create the stale cache refuses over the new namespace, Active, is stored once the cache
// catches up (#1262).
func TestACreateRefusedByAStaleNamespaceCacheIsStored(t *testing.T) {
	ctx := context.Background()
	ns := activeNamespace(t)
	c := &staleCache{Client: admin, namespace: ns.Name, refusals: 3}
	if err := createInNamespaceCreatedAgain(ctx, c, ns, content(ns.Name)); err != nil {
		t.Fatal(err)
	}
	if got := c.sent.Load(); got != 4 {
		t.Fatalf("sent %d creates, want 4: three refused, one stored", got)
	}
	if err := admin.Get(ctx, client.ObjectKeyFromObject(content(ns.Name)), &corev1.ConfigMap{}); err != nil {
		t.Fatalf("the create returned and the object is not stored: %v", err)
	}
}

// A refusal over a namespace that is really terminating is a delete of the new namespace,
// not a stale cache, and is returned.
func TestACreateRefusedOverATerminatingNamespaceFails(t *testing.T) {
	ctx := context.Background()
	ns := activeNamespace(t)
	if err := admin.Delete(ctx, ns); err != nil {
		t.Fatal(err)
	}
	c := &staleCache{Client: admin, namespace: ns.Name, refusals: 1}
	err := createInNamespaceCreatedAgain(ctx, c, ns, content(ns.Name))
	if err == nil || !strings.Contains(err.Error(), "in phase Terminating") {
		t.Fatalf("err = %v, want the refusal over a namespace in phase Terminating", err)
	}
	if got := c.sent.Load(); got != 1 {
		t.Fatalf("sent %d creates, want 1", got)
	}
}

// A refusal over a namespace stored under another UID, created again once more, is returned.
func TestACreateRefusedOverAnotherNamespaceOfTheNameFails(t *testing.T) {
	ctx := context.Background()
	ns := activeNamespace(t)
	old := ns.DeepCopy()
	old.UID = "an-earlier-incarnation"
	c := &staleCache{Client: admin, namespace: ns.Name, refusals: 1}
	err := createInNamespaceCreatedAgain(ctx, c, old, content(ns.Name))
	if err == nil || !strings.Contains(err.Error(), "not the new an-earlier-incarnation Active") {
		t.Fatalf("err = %v, want the refusal over a namespace of another UID", err)
	}
}

// Any other error is returned at once.
func TestAnotherCreateErrorFails(t *testing.T) {
	ctx := context.Background()
	ns := activeNamespace(t)
	if err := admin.Create(ctx, content(ns.Name)); err != nil {
		t.Fatal(err)
	}
	c := &staleCache{Client: admin, namespace: ns.Name, refusals: 0}
	err := createInNamespaceCreatedAgain(ctx, c, ns, content(ns.Name))
	if !apierrors.IsAlreadyExists(err) {
		t.Fatalf("err = %v, want AlreadyExists", err)
	}
	if got := c.sent.Load(); got != 1 {
		t.Fatalf("sent %d creates, want 1", got)
	}
}

// A Forbidden without the terminating cause, an authorization or webhook denial, is returned
// at once: only the stale cache's refusal is sent again.
func TestAForbiddenWithoutTheTerminatingCauseFails(t *testing.T) {
	ctx := context.Background()
	ns := activeNamespace(t)
	c := &staleCache{Client: admin, namespace: ns.Name, refusals: 1, refusal: func(namespace, name string) error {
		return apierrors.NewForbidden(schema.GroupResource{Resource: "configmaps"}, name, fmt.Errorf("denied by a webhook"))
	}}
	err := createInNamespaceCreatedAgain(ctx, c, ns, content(ns.Name))
	if !apierrors.IsForbidden(err) || !strings.Contains(err.Error(), "denied by a webhook") {
		t.Fatalf("err = %v, want the webhook's Forbidden", err)
	}
	if got := c.sent.Load(); got != 1 {
		t.Fatalf("sent %d creates, want 1", got)
	}
}
