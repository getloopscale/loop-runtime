// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package environment

import (
	"context"
	"errors"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	loopruntimev1 "github.com/getloopscale/loop-runtime/operators/api/v1"
	"github.com/getloopscale/loop-runtime/operators/internal/constants"
)

func ownershipEnvironment(project, env string) *loopruntimev1.Environment {
	return &loopruntimev1.Environment{
		ObjectMeta: metav1.ObjectMeta{Name: "env", Namespace: "default"},
		Spec: loopruntimev1.EnvironmentCRSpec{
			TenantRef:   loopruntimev1.TenantRef{Name: "tn-shop"},
			Project:     project,
			Environment: env,
		},
	}
}

func labelledNamespace(name, project, env string) *corev1.Namespace {
	return &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: map[string]string{
		constants.LabelTenant:      "tn-shop",
		constants.LabelProject:     project,
		constants.LabelEnvironment: env,
		constants.LabelManagedBy:   constants.ManagedByEnvironmentController,
	}}}
}

// previewNamespace is the namespace the preview controller made for PR 42 of shop. A
// permanent environment named preview-pr-42 carries the same tenant, project and
// environment, and only the controller label tells them apart.
func previewNamespace(name string) *corev1.Namespace {
	ns := labelledNamespace(name, "shop", "preview-pr-42")
	ns.Labels[constants.LabelManagedBy] = constants.ManagedByPreviewController
	return ns
}

// getloopscale/loop-runtime#1387: when two environments compose one namespace name,
// the second must not adopt and relabel the first one's namespace.
func TestReconcileNamespaceRefusesTheNamespaceOfAnotherEnvironment(t *testing.T) {
	s := environmentTestScheme(t)
	const shared = "loop-runtime-tn-shop-shop-staging-validate"
	cell := fake.NewClientBuilder().WithScheme(s).
		WithObjects(labelledNamespace(shared, "shop", "staging-validate")).Build()
	r := &EnvironmentReconciler{Scheme: s}

	err := r.reconcileNamespace(context.Background(), cell, ownershipEnvironment("shop-staging", "validate"), shared, "tn-shop")
	if !errors.Is(err, errNamespaceOfAnotherEnvironment) {
		t.Fatalf("reconcileNamespace err = %v, want errNamespaceOfAnotherEnvironment", err)
	}
	var ns corev1.Namespace
	if err := cell.Get(context.Background(), client.ObjectKey{Name: shared}, &ns); err != nil {
		t.Fatalf("get namespace: %v", err)
	}
	if ns.Labels[constants.LabelProject] != "shop" || ns.Labels[constants.LabelEnvironment] != "staging-validate" {
		t.Fatalf("the other environment's namespace was relabelled: %v", ns.Labels)
	}
}

func TestReconcileNamespaceLabelsANewNamespaceWithTheWholeTriple(t *testing.T) {
	s := environmentTestScheme(t)
	cell := fake.NewClientBuilder().WithScheme(s).Build()
	r := &EnvironmentReconciler{Scheme: s}

	if err := r.reconcileNamespace(context.Background(), cell, ownershipEnvironment("shop", "staging-validate"), "ns-new", "tn-shop"); err != nil {
		t.Fatalf("reconcileNamespace: %v", err)
	}
	var ns corev1.Namespace
	if err := cell.Get(context.Background(), client.ObjectKey{Name: "ns-new"}, &ns); err != nil {
		t.Fatalf("get namespace: %v", err)
	}
	if ns.Labels[constants.LabelTenant] != "tn-shop" || ns.Labels[constants.LabelProject] != "shop" || ns.Labels[constants.LabelEnvironment] != "staging-validate" {
		t.Fatalf("namespace labels = %v, want the tenant, project and environment", ns.Labels)
	}
	// A second pass adopts the namespace it made.
	if err := r.reconcileNamespace(context.Background(), cell, ownershipEnvironment("shop", "staging-validate"), "ns-new", "tn-shop"); err != nil {
		t.Fatalf("second reconcileNamespace: %v", err)
	}
}

func TestANamespaceIsDeletedOnlyForTheEnvironmentItWasMadeFor(t *testing.T) {
	labels := labelledNamespace("ns", "shop", "staging-validate").Labels
	if !namespaceMayBeDeletedFor(labels, ownershipEnvironment("shop", "staging-validate")) {
		t.Error("the environment the namespace was made for may not delete it")
	}
	if namespaceMayBeDeletedFor(labels, ownershipEnvironment("shop-staging", "validate")) {
		t.Error("(shop-staging, validate) may delete the namespace of (shop, staging-validate)")
	}
	if namespaceMayBeDeletedFor(map[string]string{constants.LabelTenant: "tn-shop"}, ownershipEnvironment("shop", "staging-validate")) {
		t.Error("a namespace without project and environment labels may be deleted")
	}
	if namespaceMayBeDeletedFor(previewNamespace("ns").Labels, ownershipEnvironment("shop", "preview-pr-42")) {
		t.Error("the environment preview-pr-42 may delete the namespace of the preview of PR 42")
	}
}

// An environment named like a preview must not adopt the preview controller's namespace.
func TestReconcileNamespaceRefusesThePreviewsNamespace(t *testing.T) {
	s := environmentTestScheme(t)
	cell := fake.NewClientBuilder().WithScheme(s).WithObjects(previewNamespace("ns-pr")).Build()
	r := &EnvironmentReconciler{Scheme: s}

	err := r.reconcileNamespace(context.Background(), cell, ownershipEnvironment("shop", "preview-pr-42"), "ns-pr", "tn-shop")
	if !errors.Is(err, errNamespaceOfAnotherEnvironment) {
		t.Fatalf("reconcileNamespace err = %v, want errNamespaceOfAnotherEnvironment", err)
	}
}

// The namespace is deleted under the UID it was read with: one deleted and made again
// for another environment between the read and the delete stays.
func TestDeletingTheNamespaceNamesTheUIDItWasReadWith(t *testing.T) {
	s := environmentTestScheme(t)
	mgmt := fake.NewClientBuilder().WithScheme(s).
		WithObjects(routedTenant("cell-1"), deletingRoutedEnvironment("cell-1", routedNamespace)).
		WithStatusSubresource(&loopruntimev1.Environment{}).Build()
	ns := tenantNamespace("tn-cell")
	ns.UID = "uid-read"
	var preconditions []*metav1.Preconditions
	cell1 := interceptor.NewClient(fake.NewClientBuilder().WithScheme(s).WithObjects(ns).Build(),
		interceptor.Funcs{Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
			if _, ok := obj.(*corev1.Namespace); ok {
				var del client.DeleteOptions
				del.ApplyOptions(opts)
				preconditions = append(preconditions, del.Preconditions)
			}
			return c.Delete(ctx, obj, opts...)
		}})
	r := &EnvironmentReconciler{Client: mgmt, Scheme: s,
		RuntimeFactory: cellFactory{cells: map[string]client.Client{"cell-1": cell1}}}

	if err := reconcileRouted(t, r); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	if len(preconditions) != 1 || preconditions[0] == nil || preconditions[0].UID == nil || *preconditions[0].UID != "uid-read" {
		t.Fatalf("namespace delete preconditions = %+v, want the UID uid-read", preconditions)
	}
}
