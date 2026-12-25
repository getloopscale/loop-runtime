// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package environment

import (
	"context"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	loopruntimev1 "github.com/getloopscale/loop-runtime/operators/api/v1"
	"github.com/getloopscale/loop-runtime/operators/internal/constants"
)

// The environment quota carries the workload bounds next to the requests the Tenant sets.
func TestReconcileQuotaBoundsPodsLimitsAndEphemeralStorage(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	c := fake.NewClientBuilder().WithScheme(scheme).Build()
	env := &loopruntimev1.Environment{Spec: loopruntimev1.EnvironmentCRSpec{
		ResourceQuota: &loopruntimev1.ResourceQuotaSpec{CPU: "4", Memory: "8Gi"},
	}}
	if err := (&EnvironmentReconciler{}).reconcileQuota(context.Background(), c, env, "ns"); err != nil {
		t.Fatal(err)
	}
	var quota corev1.ResourceQuota
	if err := c.Get(context.Background(), types.NamespacedName{Namespace: "ns", Name: constants.QuotaTenant}, &quota); err != nil {
		t.Fatal(err)
	}
	for _, name := range []corev1.ResourceName{
		corev1.ResourceRequestsCPU, corev1.ResourceRequestsMemory, corev1.ResourcePods,
		corev1.ResourceLimitsCPU, corev1.ResourceLimitsMemory,
		corev1.ResourceRequestsEphemeralStorage, corev1.ResourceLimitsEphemeralStorage,
	} {
		if _, ok := quota.Spec.Hard[name]; !ok {
			t.Errorf("environment quota has no %s", name)
		}
	}
}
