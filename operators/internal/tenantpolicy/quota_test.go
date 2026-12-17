// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package tenantpolicy

import (
	"context"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/getloopscale/loop-runtime/operators/internal/constants"
)

func wantQuantity(t *testing.T, list corev1.ResourceList, name corev1.ResourceName, want string) {
	t.Helper()
	got, ok := list[name]
	if !ok {
		t.Errorf("%s is missing", name)
		return
	}
	if got.Cmp(resource.MustParse(want)) != 0 {
		t.Errorf("%s = %s, want %s", name, got.String(), want)
	}
}

// The workload quota of a namespace bounds what its requests quota left open: the number
// of pods, the sum of their limits, and their ephemeral storage, which the kubelet counts
// only for pods that declare it.
func TestWorkloadQuotaBoundsPodsLimitsAndEphemeralStorage(t *testing.T) {
	hard := WorkloadQuota(resource.MustParse("4"), resource.MustParse("8Gi"))

	// 4 CPU of requests at the 100m default request: 40 pods.
	wantQuantity(t, hard, corev1.ResourcePods, "40")
	// The LimitRange's limit is 5 times its CPU request and 4 times its memory request.
	wantQuantity(t, hard, corev1.ResourceLimitsCPU, "20")
	wantQuantity(t, hard, corev1.ResourceLimitsMemory, "32Gi")
	// 40 pods at 64Mi requested and 1Gi limit each.
	wantQuantity(t, hard, corev1.ResourceRequestsEphemeralStorage, "2560Mi")
	wantQuantity(t, hard, corev1.ResourceLimitsEphemeralStorage, "40Gi")
}

// Every container that does not declare ephemeral storage gets the default, so the quota
// above admits it and the kubelet bounds it.
func TestTenantLimitRangeDefaultsEphemeralStorage(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	c := fake.NewClientBuilder().WithScheme(scheme).Build()
	if err := ApplyTenantLimitRange(context.Background(), c, "ns", "limitrange"); err != nil {
		t.Fatal(err)
	}
	var lr corev1.LimitRange
	if err := c.Get(context.Background(), types.NamespacedName{Namespace: "ns", Name: constants.LimitRangeTenant}, &lr); err != nil {
		t.Fatal(err)
	}
	item := lr.Spec.Limits[0]
	wantQuantity(t, item.Default, corev1.ResourceEphemeralStorage, "1Gi")
	wantQuantity(t, item.DefaultRequest, corev1.ResourceEphemeralStorage, "64Mi")
}
