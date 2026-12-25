// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package tenant

import (
	"context"
	"errors"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	loopruntimev1 "github.com/getloopscale/loop-runtime/operators/api/v1"
)

// getloopscale/loop-runtime#1387: when an entry composes the name of an Environment CR
// that already holds another entry, the reconcile fails loudly instead of rewriting
// the other entry's spec, which would move its namespace.
func TestReconcileEnvironmentCRsRefusesTheCROfAnotherEntry(t *testing.T) {
	s := cellScheme(t)
	tenant := &loopruntimev1.Tenant{
		ObjectMeta: metav1.ObjectMeta{Name: "tn-shop", Namespace: "default", UID: "tenant-uid"},
		Spec: loopruntimev1.TenantSpec{Environments: []loopruntimev1.TenantEnvironmentEntry{
			{Name: "staging-validate", Cluster: "workload", Project: "shop"},
		}},
	}
	name := testEnvironmentCR("tn-shop", "shop", "staging-validate")
	other := &loopruntimev1.Environment{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"},
		Spec: loopruntimev1.EnvironmentCRSpec{
			TenantRef:   loopruntimev1.TenantRef{Name: "tn-shop"},
			Project:     "shop-staging",
			Environment: "validate",
		},
	}
	cl := fake.NewClientBuilder().WithScheme(s).WithObjects(tenant, other).Build()
	r := &TenantReconciler{Client: cl, Scheme: s}

	err := r.reconcileEnvironmentCRs(context.Background(), tenant)
	if !errors.Is(err, errEnvironmentCROfAnotherEntry) {
		t.Fatalf("reconcileEnvironmentCRs err = %v, want errEnvironmentCROfAnotherEntry", err)
	}
	var got loopruntimev1.Environment
	if err := cl.Get(context.Background(), types.NamespacedName{Name: name, Namespace: "default"}, &got); err != nil {
		t.Fatalf("get Environment CR: %v", err)
	}
	if got.Spec.Project != "shop-staging" || got.Spec.Environment != "validate" {
		t.Fatalf("the other entry's CR was rewritten: project %q, environment %q", got.Spec.Project, got.Spec.Environment)
	}
}

// The CR an entry wrote itself is adopted and kept up to date.
func TestReconcileEnvironmentCRsUpdatesItsOwnCR(t *testing.T) {
	s := cellScheme(t)
	tenant := &loopruntimev1.Tenant{
		ObjectMeta: metav1.ObjectMeta{Name: "tn-shop", Namespace: "default", UID: "tenant-uid"},
		Spec: loopruntimev1.TenantSpec{Plan: loopruntimev1.PlanStarter, Environments: []loopruntimev1.TenantEnvironmentEntry{
			{Name: "staging-validate", Cluster: "workload", Project: "shop"},
		}},
	}
	cl := fake.NewClientBuilder().WithScheme(s).WithObjects(tenant).Build()
	r := &TenantReconciler{Client: cl, Scheme: s}

	for pass := 1; pass <= 2; pass++ {
		if err := r.reconcileEnvironmentCRs(context.Background(), tenant); err != nil {
			t.Fatalf("pass %d: reconcileEnvironmentCRs: %v", pass, err)
		}
	}
	var got loopruntimev1.Environment
	name := testEnvironmentCR("tn-shop", "shop", "staging-validate")
	if err := cl.Get(context.Background(), types.NamespacedName{Name: name, Namespace: "default"}, &got); err != nil {
		t.Fatalf("get Environment CR: %v", err)
	}
	if got.Spec.Namespace.Name != testNamespace("tn-shop", "shop", "staging-validate") {
		t.Fatalf("spec.namespace.name = %q, want the composed namespace", got.Spec.Namespace.Name)
	}
}
