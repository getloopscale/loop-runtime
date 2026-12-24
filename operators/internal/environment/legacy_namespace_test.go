// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package environment

import (
	"context"
	"testing"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	loopruntimev1 "github.com/getloopscale/loop-runtime/operators/api/v1"
	"github.com/getloopscale/loop-runtime/operators/internal/cellrouting"
	"github.com/getloopscale/loop-runtime/operators/internal/constants"
)

// An Environment without a project names its namespace itself (spec.namespace.name), and the
// controller provisions it on the tenant's cell. A cell's barrier exempts its platform
// namespaces by name (#1407), so an environment there would write past the barrier. The
// controller provisions only a name an environment's namespace can have,
// loop-runtime-<tenant>-<project>-<env>, which none of the platform's namespaces is.
func TestALegacyEnvironmentIsNotProvisionedInAPlatformNamespace(t *testing.T) {
	for _, name := range []string{"loop-runtime-sandbox", "loop-runtime-system", "loop-runtime-edge-canary", "traefik", "kube-system", "default", "cert-manager"} {
		t.Run(name, func(t *testing.T) {
			s := environmentTestScheme(t)
			env := &loopruntimev1.Environment{
				ObjectMeta: metav1.ObjectMeta{Name: "tn-legacy", Namespace: "default", Finalizers: []string{environmentFinalizer}, Generation: 3},
				Spec: loopruntimev1.EnvironmentCRSpec{
					TenantRef:   loopruntimev1.TenantRef{Name: "tn-acme"},
					Environment: "production",
					Namespace:   loopruntimev1.NamespaceSpec{Name: name},
					Plan:        loopruntimev1.PlanStarter,
				},
			}
			tenant := &loopruntimev1.Tenant{ObjectMeta: metav1.ObjectMeta{Name: "tn-acme", Namespace: "default"}}
			cl := fake.NewClientBuilder().WithScheme(s).WithObjects(env, tenant).WithStatusSubresource(&loopruntimev1.Environment{}).Build()
			r := &EnvironmentReconciler{Client: cl, RuntimeFactory: cellrouting.NewStaticRuntimeClientFactory(cl), Scheme: s}
			key := types.NamespacedName{Name: "tn-legacy", Namespace: "default"}
			_, _ = r.Reconcile(context.Background(), ctrl.Request{NamespacedName: key})

			got := &loopruntimev1.Environment{}
			if err := cl.Get(context.Background(), key, got); err != nil {
				t.Fatal(err)
			}
			var refused bool
			for _, c := range got.Status.Conditions {
				refused = refused || (c.Type == "NamespaceReady" && c.Status == metav1.ConditionFalse && c.Reason == "NotAnEnvironmentNamespace")
			}
			if !refused {
				t.Errorf("the controller took %q as an environment's namespace; conditions %+v", name, got.Status.Conditions)
			}
			// The fake starts with no namespace: one there now was provisioned for the
			// environment.
			if err := cl.Get(context.Background(), client.ObjectKey{Name: name}, &corev1.Namespace{}); !apierrors.IsNotFound(err) {
				t.Errorf("the namespace %s was provisioned for the environment: %v", name, err)
			}
		})
	}
}

// Deleting an Environment never deletes a namespace without an environment's shape, even one
// that carries the tenant's label (#1407): an Environment provisioned before the controller
// checked the name could have labelled a platform namespace of the cell.
func TestDeletingALegacyEnvironmentKeepsAPlatformNamespace(t *testing.T) {
	s := environmentTestScheme(t)
	now := metav1.Now()
	env := &loopruntimev1.Environment{
		ObjectMeta: metav1.ObjectMeta{Name: "tn-legacy", Namespace: "default", Finalizers: []string{environmentFinalizer}, DeletionTimestamp: &now},
		Spec: loopruntimev1.EnvironmentCRSpec{
			TenantRef:   loopruntimev1.TenantRef{Name: "tn-acme"},
			Environment: "production",
			Namespace:   loopruntimev1.NamespaceSpec{Name: "traefik"},
			Plan:        loopruntimev1.PlanStarter,
		},
	}
	tenant := &loopruntimev1.Tenant{ObjectMeta: metav1.ObjectMeta{Name: "tn-acme", Namespace: "default"}}
	platform := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "traefik", Labels: map[string]string{constants.LabelTenant: "tn-acme"}}}
	cl := fake.NewClientBuilder().WithScheme(s).WithObjects(env, tenant, platform).WithStatusSubresource(&loopruntimev1.Environment{}).Build()
	r := &EnvironmentReconciler{Client: cl, RuntimeFactory: cellrouting.NewStaticRuntimeClientFactory(cl), Scheme: s}
	if _, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Name: "tn-legacy", Namespace: "default"}}); err != nil {
		t.Fatal(err)
	}
	ns := &corev1.Namespace{}
	if err := cl.Get(context.Background(), client.ObjectKey{Name: "traefik"}, ns); err != nil || !ns.DeletionTimestamp.IsZero() {
		t.Errorf("deleting the Environment deleted the platform namespace traefik: %v, deletion %v", err, ns.DeletionTimestamp)
	}
}
