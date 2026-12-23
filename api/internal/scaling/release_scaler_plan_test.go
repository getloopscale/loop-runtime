// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package scaling

import (
	"context"
	"strings"
	"testing"

	"github.com/getloopscale/loop-runtime/api/internal/db/store"
	"github.com/getloopscale/loop-runtime/api/internal/manifests"
	"github.com/getloopscale/loop-runtime/pkg/naming"
)

type fixedPlan string

func (p fixedPlan) GetTenantPlan(context.Context, string) (string, error) { return string(p), nil }

// GetLimits answers 32 MiB for the body cap of every plan.
func (p fixedPlan) GetLimits(_ context.Context, _, metric string) (int, int, error) {
	if metric == manifests.AppRequestBodyMetric {
		return 32, 0, nil
	}
	return 0, 0, nil
}

// A deploy renders a paid tenant's pods with its plan's priority class. The scaler renders
// the same release again: with the plan resolved from the same source, the pod template is
// the deployed one and the scale restarts no pod (getloopscale/loop-runtime#682).
func TestScalerKeepsThePaidPlansPriorityClass(t *testing.T) {
	// Arrange
	scaler, gitops, _ := runningShop(&store.ScalingConfig{MinReplicas: 3, MaxReplicas: 3})
	scaler.Plans = fixedPlan("pro")
	deployed, err := manifests.Render(manifests.RenderInput{
		TenantID: "tn-1", ProjectID: "shop", Environment: "production", BuildID: "build-1",
		BaseDomain: "apps.example.test", ClusterIssuerName: "letsencrypt", ProgressiveDelivery: true,
		Plan: "pro", AppRequestBodyLimit: 32 << 20,
		Apps: []manifests.AppManifestInput{{
			Name: "api", Type: "server", Port: 8080, Replicas: 2,
			ImageRef: naming.ImageDigestRef("registry.example.test", "tn-1", "proj-0a1b2c3d", "api", "sha256:"+strings.Repeat("a", 64)),
		}},
	})
	if err != nil {
		t.Fatalf("render the deploy's manifests: %v", err)
	}

	// Act
	if _, err := scaler.Deliver(context.Background(), "tn-1", "shop", "production"); err != nil {
		t.Fatalf("Deliver: %v", err)
	}

	// Assert
	if len(gitops.pushes) != 1 {
		t.Fatalf("manifests pushed %d times, want 1", len(gitops.pushes))
	}
	got := templateOf(t, gitops.pushes[0].Manifests, "shop-api")
	if want := templateOf(t, deployed, "shop-api"); got != want {
		t.Errorf("the scaled pod template differs from the deployed one: the app would restart\ndeployed:\n%s\nscaled:\n%s", want, got)
	}
	if !strings.Contains(got, "priorityClassName: loop-runtime-tenant-growth") {
		t.Errorf("the scaled pod template has not the pro plan's class:\n%s", got)
	}
}

// The scaler renders the routes again, with the body cap of the tenant's plan from the same
// source a deploy reads (#678): a scale must not drop the cap a deploy put on the routes.
func TestScalerKeepsThePlansBodyCapOnTheRoutes(t *testing.T) {
	scaler, gitops, _ := runningShop(&store.ScalingConfig{MinReplicas: 3, MaxReplicas: 3})
	scaler.Plans = fixedPlan("pro")

	if _, err := scaler.Deliver(context.Background(), "tn-1", "shop", "production"); err != nil {
		t.Fatalf("Deliver: %v", err)
	}

	if len(gitops.pushes) != 1 {
		t.Fatalf("manifests pushed %d times, want 1", len(gitops.pushes))
	}
	pushed := gitops.pushes[0].Manifests
	if !strings.Contains(pushed, "name: shop-api-body-limit") || !strings.Contains(pushed, "maxRequestBodyBytes: 33554432") {
		t.Errorf("the scaled release has no body cap of 32 MiB on its routes:\n%s", pushed)
	}
}
