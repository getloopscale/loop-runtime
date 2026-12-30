// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package cellapi_test

import (
	"slices"
	"testing"

	"github.com/getloopscale/loop-runtime/pkg/cellapi"
)

// The preview entry point is the router's private one, which only the cell's twin of a route
// names (#1967). It is not one a tenant IngressRoute of a snapshot may name, so the snapshot
// check, which reads IsIngressEntryPoint, keeps refusing it.
func TestThePreviewEntryPointIsNoTenantEntryPoint(t *testing.T) {
	if cellapi.PreviewEntryPoint != "preview" {
		t.Errorf("PreviewEntryPoint = %q, want preview: the router chart serves that name", cellapi.PreviewEntryPoint)
	}
	if cellapi.IsIngressEntryPoint(cellapi.PreviewEntryPoint) {
		t.Errorf("IsIngressEntryPoint(%q) = true, want false", cellapi.PreviewEntryPoint)
	}
	if slices.Contains(cellapi.IngressEntryPoints(), cellapi.PreviewEntryPoint) {
		t.Errorf("IngressEntryPoints() = %q holds %q", cellapi.IngressEntryPoints(), cellapi.PreviewEntryPoint)
	}
	if cellapi.InstanceHeader != "X-Loopscale-Instance" {
		t.Errorf("InstanceHeader = %q, want X-Loopscale-Instance", cellapi.InstanceHeader)
	}
}
