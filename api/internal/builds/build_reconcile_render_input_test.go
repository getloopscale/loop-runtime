// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package builds

import (
	"context"
	"testing"

	"github.com/getloopscale/loop-runtime/api/internal/db"
	"github.com/getloopscale/loop-runtime/api/internal/deploycontracts"
	"github.com/getloopscale/loop-runtime/api/internal/manifests"
	"github.com/getloopscale/loop-runtime/pkg/statemachine"
)

// requireRenderOfManifests fails unless result carries the input its manifests were
// rendered from: an environment registered for delivery renders its snapshot from it, so
// the cell runs what the release records.
func requireRenderOfManifests(t *testing.T, buildID string, result deploycontracts.BuildCallbackRequest) {
	t.Helper()
	source, ok := result.Snapshot.(manifests.SnapshotOf)
	if !ok {
		t.Fatalf("the result's snapshot source is %T, want the render input of its manifests", result.Snapshot)
	}
	if source.Input.BuildID != buildID {
		t.Fatalf("render input of build %q, want %q", source.Input.BuildID, buildID)
	}
	again, err := manifests.Render(source.Input)
	if err != nil {
		t.Fatalf("render the carried input: %v", err)
	}
	if again != result.Manifests {
		t.Fatalf("the carried input renders other manifests than the result's:\n%s\nwant:\n%s", again, result.Manifests)
	}
}

func TestOnWorkflowSucceeded_CarriesTheRenderInputOfItsManifests(t *testing.T) {
	// Arrange
	fakes := newReconcileLoopFakes()
	b := defaultBuild("bld-render", string(statemachine.BuildRunning))
	fakes.buildStore.builds[b.ID] = b
	fakes.buildStore.apps[b.ID] = []db.BuildAppSpec{{Name: "api", Type: "server", Port: 3000}}
	loop := fakes.buildLoop(BuildReconcileLoopConfig{})
	loop.WithPlanLookup(&fakePlanLookup{plan: "pro"})

	// Act
	loop.onWorkflowSucceeded(context.Background(), b, succeededStatusWithDigests("api"))

	// Assert
	fakes.orch.mu.Lock()
	defer fakes.orch.mu.Unlock()
	if fakes.orch.onBuildCompletedCalls != 1 {
		t.Fatalf("OnBuildCompleted called %d times, want 1", fakes.orch.onBuildCompletedCalls)
	}
	requireRenderOfManifests(t, b.ID, fakes.orch.completedResult)
}

func TestRetryReleaseActivation_CarriesTheRenderInputOfItsManifests(t *testing.T) {
	// Arrange
	fakes := newReconcileLoopFakes()
	b := defaultBuild("bld-render-retry", string(statemachine.BuildReleasing))
	fakes.buildStore.builds[b.ID] = b
	fakes.buildStore.apps[b.ID] = []db.BuildAppSpec{{Name: "api", Type: "server", Port: 3000}}
	fakes.workflow.statusResult = succeededStatusWithDigests("api")
	loop := fakes.buildLoop(BuildReconcileLoopConfig{})
	loop.WithPlanLookup(&fakePlanLookup{plan: "pro"})

	// Act
	loop.reconcileBuild(context.Background(), b)

	// Assert
	fakes.orch.mu.Lock()
	defer fakes.orch.mu.Unlock()
	if fakes.orch.retryCalls != 1 {
		t.Fatalf("RetryReleaseActivation called %d times, want 1", fakes.orch.retryCalls)
	}
	requireRenderOfManifests(t, b.ID, fakes.orch.retryResult)
}
