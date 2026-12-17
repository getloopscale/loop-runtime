// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package preview

import (
	"context"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/getloopscale/loop-runtime/operators/internal/constants"
)

// A preview namespace has the same workload bounds as an environment, from its own requests.
func TestPreviewQuotaBoundsPodsLimitsAndEphemeralStorage(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	c := fake.NewClientBuilder().WithScheme(scheme).Build()
	if err := (&PreviewReconciler{}).reconcilePreviewQuota(context.Background(), c, "ns"); err != nil {
		t.Fatal(err)
	}
	var quota corev1.ResourceQuota
	if err := c.Get(context.Background(), types.NamespacedName{Namespace: "ns", Name: constants.QuotaTenant}, &quota); err != nil {
		t.Fatal(err)
	}
	for _, name := range []corev1.ResourceName{
		corev1.ResourcePods, corev1.ResourceLimitsCPU, corev1.ResourceLimitsMemory,
		corev1.ResourceRequestsEphemeralStorage, corev1.ResourceLimitsEphemeralStorage,
	} {
		if _, ok := quota.Spec.Hard[name]; !ok {
			t.Errorf("preview quota has no %s", name)
		}
	}
}
