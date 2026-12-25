// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package environment

import (
	"context"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	loopruntimev1 "github.com/getloopscale/loop-runtime/operators/api/v1"
	"github.com/getloopscale/loop-runtime/operators/internal/cellrouting"
	"github.com/getloopscale/loop-runtime/operators/internal/constants"
)

// A project deleted and created again under the same name within the time its
// namespace takes to terminate puts the (project, environment) tuple back on
// the Tenant while the old Environment CR is still being deleted. The deletion
// used to remove the tuple on its last pass, so it took the new deploy's entry:
// the Application was reaped and the deploy timed out waiting for a sync.
func TestAnEnvironmentAddedAgainWhileTheOldOneTerminatesKeepsItsTuple(t *testing.T) {
	ctx := context.Background()
	s := environmentTestScheme(t)
	terminatingNamespace := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{
		Name:       "loop-runtime-tn-shop-shop-staging",
		Labels:     map[string]string{constants.LabelTenant: "tn-shop", constants.LabelProject: "shop", constants.LabelEnvironment: "staging"},
		Finalizers: []string{"kubernetes"},
	}}
	cl := fake.NewClientBuilder().
		WithScheme(s).
		WithObjects(tenantWithTwoEnvironments(), environmentBeingDeleted(), terminatingNamespace).
		WithStatusSubresource(&loopruntimev1.Environment{}, &loopruntimev1.Tenant{}).
		Build()
	r := &EnvironmentReconciler{Client: cl, RuntimeFactory: cellrouting.NewStaticRuntimeClientFactory(cl), Scheme: s}
	request := ctrl.Request{NamespacedName: types.NamespacedName{Name: stagingCRName, Namespace: "default"}}
	tenantKey := types.NamespacedName{Name: "tn-shop", Namespace: "default"}

	// First pass: the namespace is still there, and the tuple leaves the Tenant.
	if _, err := r.Reconcile(ctx, request); err != nil {
		t.Fatalf("first Reconcile: %v", err)
	}
	var tn loopruntimev1.Tenant
	if err := cl.Get(ctx, tenantKey, &tn); err != nil {
		t.Fatalf("reading the Tenant: %v", err)
	}
	if len(tn.Spec.Environments) != 1 {
		t.Fatalf("Spec.Environments = %+v after the first pass; the (shop, staging) tuple had to leave "+
			"as soon as the deletion started", tn.Spec.Environments)
	}

	// A new deploy puts the tuple back, then the namespace finishes terminating.
	tn.Spec.Environments = append(tn.Spec.Environments,
		loopruntimev1.TenantEnvironmentEntry{Name: "staging", Cluster: "cell-0", Project: "shop"})
	if err := cl.Update(ctx, &tn); err != nil {
		t.Fatalf("adding the tuple again: %v", err)
	}
	var ns corev1.Namespace
	if err := cl.Get(ctx, types.NamespacedName{Name: terminatingNamespace.Name}, &ns); err != nil {
		t.Fatalf("reading the namespace: %v", err)
	}
	ns.Finalizers = nil
	if err := cl.Update(ctx, &ns); err != nil {
		t.Fatalf("letting the namespace go: %v", err)
	}

	if _, err := r.Reconcile(ctx, request); err != nil {
		t.Fatalf("second Reconcile: %v", err)
	}

	if err := cl.Get(ctx, tenantKey, &tn); err != nil {
		t.Fatalf("reading the Tenant: %v", err)
	}
	found := false
	for _, e := range tn.Spec.Environments {
		if e.Project == "shop" && e.Name == "staging" {
			found = true
		}
	}
	if !found {
		t.Errorf("Spec.Environments = %+v; the old Environment's deletion removed the tuple a new "+
			"deploy had added, so its Application is reaped", tn.Spec.Environments)
	}
	var env loopruntimev1.Environment
	if err := cl.Get(ctx, request.NamespacedName, &env); err == nil && len(env.Finalizers) > 0 {
		t.Errorf("finalizer %v is still on the old Environment after its namespace was gone", env.Finalizers)
	}
}
