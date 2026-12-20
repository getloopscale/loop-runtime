// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package tenant

import (
	"context"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	loopruntimev1 "github.com/getloopscale/loop-runtime/operators/api/v1"
	k "github.com/getloopscale/loop-runtime/operators/internal/constants"
)

// A build that writes without end fills the build node. The build namespace bounds the
// ephemeral storage its pods may ask for, and every container without a declaration gets
// the default, so the kubelet bounds it.
func TestBuildNamespaceBoundsEphemeralStorage(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	c := fake.NewClientBuilder().WithScheme(scheme).Build()
	r := &TenantReconciler{BuildClient: c}
	tenant := &loopruntimev1.Tenant{}
	tenant.Spec.Limits.MaxBuildConcurrency = 3
	ctx := context.Background()
	if err := r.ensureBuildQuota(ctx, "build-ns", tenant); err != nil {
		t.Fatal(err)
	}
	if err := r.ensureBuildLimitRange(ctx, "build-ns"); err != nil {
		t.Fatal(err)
	}

	var quota corev1.ResourceQuota
	if err := c.Get(ctx, types.NamespacedName{Namespace: "build-ns", Name: k.QuotaBuild}, &quota); err != nil {
		t.Fatal(err)
	}
	for name, want := range map[corev1.ResourceName]string{
		corev1.ResourceRequestsEphemeralStorage: k.BuildQuotaRequestsEphemeralStorage,
		corev1.ResourceLimitsEphemeralStorage:   k.BuildQuotaLimitsEphemeralStorage,
	} {
		got, ok := quota.Spec.Hard[name]
		if !ok || got.Cmp(resource.MustParse(want)) != 0 {
			t.Errorf("build quota %s = %v (present %v), want %s", name, got.String(), ok, want)
		}
	}

	var lr corev1.LimitRange
	if err := c.Get(ctx, types.NamespacedName{Namespace: "build-ns", Name: k.LimitRangeBuild}, &lr); err != nil {
		t.Fatal(err)
	}
	if _, ok := lr.Spec.Limits[0].Default[corev1.ResourceEphemeralStorage]; !ok {
		t.Error("build LimitRange has no default ephemeral-storage limit")
	}
	if _, ok := lr.Spec.Limits[0].DefaultRequest[corev1.ResourceEphemeralStorage]; !ok {
		t.Error("build LimitRange has no default ephemeral-storage request")
	}
}
