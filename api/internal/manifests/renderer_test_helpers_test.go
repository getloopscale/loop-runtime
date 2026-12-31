// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors
//
// Plan v1.2 T3.1 — shared test helper. Render now returns (string, error);
// tests that previously passed the result inline (e.g.
// `parseDeployment(t, Render(input))`) use mustRender to keep the same
// single-value call shape while still failing the test on a real error.

package manifests

import "testing"

func mustRender(t *testing.T, input RenderInput) string {
	t.Helper()
	out, err := Render(input)
	if err != nil {
		t.Fatalf("Render: %v", err)
	}
	return out
}

// deploymentReplicaCount is the replica count a rendered Deployment carries; the render fails
// the test when it carries none.
func deploymentReplicaCount(t *testing.T, d k8sDeployment) int {
	t.Helper()
	if d.Spec.Replicas == nil {
		t.Fatalf("Deployment %s carries no replicas", d.Metadata.Name)
	}
	return *d.Spec.Replicas
}
