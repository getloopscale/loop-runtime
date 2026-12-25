// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package builds

import (
	"context"
	"strings"
	"testing"

	"github.com/getloopscale/loop-runtime/api/internal/db"
	"github.com/getloopscale/loop-runtime/pkg/statemachine"
)

// The first deploy of a build renders its pods with the tenant's plan, the plan every later
// render of the release reads too (getloopscale/loop-runtime#682).
func TestOnWorkflowSucceeded_RendersThePlansPriorityClass(t *testing.T) {
	// Arrange
	fakes := newReconcileLoopFakes()
	b := defaultBuild("bld-plan", string(statemachine.BuildRunning))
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
		t.Fatalf("OnBuildCompleted called %d times, want 1 (build %s: %s)", fakes.orch.onBuildCompletedCalls,
			fakes.buildStore.builds[b.ID].Status, fakes.buildStore.builds[b.ID].ErrorMessage)
	}
	if got := fakes.orch.completedResult.Manifests; !strings.Contains(got, "priorityClassName: loop-runtime-tenant-growth") {
		t.Errorf("the deploy's manifests do not carry the pro plan's class:\n%s", got)
	}
}

func TestRetryReleaseActivation_RendersThePlansPriorityClass(t *testing.T) {
	// Arrange
	fakes := newReconcileLoopFakes()
	b := defaultBuild("bld-plan-retry", string(statemachine.BuildReleasing))
	fakes.buildStore.builds[b.ID] = b
	fakes.buildStore.apps[b.ID] = []db.BuildAppSpec{{Name: "api", Type: "server", Port: 3000}}
	fakes.workflow.statusResult = succeededStatusWithDigests("api")
	loop := fakes.buildLoop(BuildReconcileLoopConfig{})
	loop.WithPlanLookup(&fakePlanLookup{plan: "enterprise"})

	// Act
	loop.reconcileBuild(context.Background(), b)

	// Assert
	fakes.orch.mu.Lock()
	defer fakes.orch.mu.Unlock()
	if fakes.orch.retryCalls != 1 {
		t.Fatalf("RetryReleaseActivation called %d times, want 1", fakes.orch.retryCalls)
	}
	if got := fakes.orch.retryResult.Manifests; !strings.Contains(got, "priorityClassName: loop-runtime-tenant-enterprise") {
		t.Errorf("the retried deploy's manifests do not carry the enterprise plan's class:\n%s", got)
	}
}

// A failed plan lookup fails the build instead of deploying the app at the starter priority,
// which a later render with the plan would change, restarting the app.
func TestOnWorkflowSucceeded_FailsTheBuildWhenThePlanCannotBeRead(t *testing.T) {
	// Arrange
	fakes := newReconcileLoopFakes()
	b := defaultBuild("bld-plan-err", string(statemachine.BuildRunning))
	fakes.buildStore.builds[b.ID] = b
	fakes.buildStore.apps[b.ID] = []db.BuildAppSpec{{Name: "api", Type: "server", Port: 3000}}
	loop := fakes.buildLoop(BuildReconcileLoopConfig{})
	loop.WithPlanLookup(&fakePlanLookup{err: context.DeadlineExceeded})

	// Act
	loop.onWorkflowSucceeded(context.Background(), b, succeededStatusWithDigests("api"))

	// Assert
	fakes.orch.mu.Lock()
	calls := fakes.orch.onBuildCompletedCalls
	fakes.orch.mu.Unlock()
	if calls != 0 {
		t.Errorf("OnBuildCompleted called %d times; a build whose plan cannot be read must not deploy", calls)
	}
	if got := fakes.buildStore.builds[b.ID].Status; got != string(statemachine.BuildFailed) {
		t.Errorf("build status = %q, want FAILED", got)
	}
}
