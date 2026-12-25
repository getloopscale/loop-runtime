// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package environment

import (
	"context"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	loopruntimev1 "github.com/getloopscale/loop-runtime/operators/api/v1"
	"github.com/getloopscale/loop-runtime/operators/internal/constants"
)

// policy-controller checks images only in namespaces that opt in, so a tenant namespace
// without the label would run unsigned images whatever the tenant policy says (#56).
func TestEnvironmentReconcile_OptsTheNamespaceIntoImageSignatureChecks(t *testing.T) {
	s := environmentTestScheme(t)
	mgmt := fake.NewClientBuilder().WithScheme(s).
		WithObjects(routedTenant("cell-1"), routedEnvironment(), gitOpsCredential("cell-1")).
		WithStatusSubresource(&loopruntimev1.Environment{}).Build()
	cell1 := fake.NewClientBuilder().WithScheme(s).Build()
	r := &EnvironmentReconciler{Client: mgmt, Scheme: s,
		RuntimeFactory: cellFactory{cells: map[string]client.Client{"cell-1": cell1}}}

	if err := reconcileRouted(t, r); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}

	var ns corev1.Namespace
	if err := cell1.Get(context.Background(), client.ObjectKey{Name: routedNamespace}, &ns); err != nil {
		t.Fatalf("get namespace: %v", err)
	}
	if got := ns.Labels[constants.LabelImageSignatureInclude]; got != "true" {
		t.Fatalf("namespace label %s = %q, want \"true\"", constants.LabelImageSignatureInclude, got)
	}
}
