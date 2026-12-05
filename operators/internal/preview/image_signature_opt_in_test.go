// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package preview

import (
	"context"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	loopruntimev1 "github.com/getloopscale/loop-runtime/operators/api/v1"
	"github.com/getloopscale/loop-runtime/operators/internal/constants"
)

// A preview runs the pull request's image, so its namespace opts into the same signature
// check as an environment's (#56).
func TestPreviewReconcile_OptsTheNamespaceIntoImageSignatureChecks(t *testing.T) {
	s := previewCellScheme(t)
	mgmt := fake.NewClientBuilder().WithScheme(s).WithObjects(cellPreview("cell-1")).
		WithStatusSubresource(&loopruntimev1.PreviewEnvironment{}).Build()
	cell1 := fake.NewClientBuilder().WithScheme(s).Build()
	r := &PreviewReconciler{Client: mgmt, Scheme: s,
		RuntimeFactory: previewCells{cells: map[string]client.Client{"cell-1": cell1}}}

	if err := reconcileCellPreview(t, r); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}

	var ns corev1.Namespace
	if err := cell1.Get(context.Background(), client.ObjectKey{Name: cellPreviewNamespace}, &ns); err != nil {
		t.Fatalf("get namespace: %v", err)
	}
	if got := ns.Labels[constants.LabelImageSignatureInclude]; got != "true" {
		t.Fatalf("namespace label %s = %q, want \"true\"", constants.LabelImageSignatureInclude, got)
	}
}
