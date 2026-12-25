// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package builds

import (
	"context"
	"errors"
	"testing"

	"github.com/getloopscale/loop-runtime/api/internal/db"
	"github.com/getloopscale/loop-runtime/pkg/statemachine"
)

// fakeDeliveredReleases answers which releases a delivery operation names.
type fakeDeliveredReleases struct {
	named map[string]bool
	err   error
	asked []string
}

func (f *fakeDeliveredReleases) ReleaseHasDeliveryOperation(_ context.Context, tenantID, releaseID string) (bool, error) {
	f.asked = append(f.asked, tenantID+"/"+releaseID)
	return f.named[releaseID], f.err
}

func readyReleaseOfBuild(fakes *reconcileLoopFakes, buildID string) {
	fakes.orch.findReleaseResult = &db.Release{ID: "rel-ready", BuildID: buildID, TenantID: "tenant-1", Status: "READY"}
}

// A READY release that a delivery operation names was recorded with its operation in one
// transaction: the deploy was asked for, and the build is done even when the process died
// before it marked the build. Waiting would fail the build after the attempt cap while the
// cell runs the revision.
func TestRetryReleaseActivation_ReadyReleaseOfADeliveryOperationCompletesBuild(t *testing.T) {
	// Arrange
	fakes := newReconcileLoopFakes()
	b := defaultBuild("bld-delivered", string(statemachine.BuildReleasing))
	fakes.buildStore.builds[b.ID] = b
	readyReleaseOfBuild(fakes, b.ID)
	delivered := &fakeDeliveredReleases{named: map[string]bool{"rel-ready": true}}
	loop := fakes.buildLoop(BuildReconcileLoopConfig{})
	loop.WithDeliveredReleases(delivered)

	// Act
	loop.retryReleaseActivation(context.Background(), b)

	// Assert
	if got := fakes.buildStore.builds[b.ID].Status; got != string(statemachine.BuildSucceeded) {
		t.Fatalf("build = %s, want SUCCEEDED", got)
	}
	if len(delivered.asked) != 1 || delivered.asked[0] != "tenant-1/rel-ready" {
		t.Fatalf("asked = %v, want the release in its tenant", delivered.asked)
	}
	fakes.orch.mu.Lock()
	defer fakes.orch.mu.Unlock()
	if fakes.orch.retryCalls != 0 {
		t.Fatalf("activated again %d times, want none", fakes.orch.retryCalls)
	}
}

// A READY release no operation names is the GitOps path between its record and its push:
// the build waits, as before.
func TestRetryReleaseActivation_ReadyReleaseOfGitOpsWaits(t *testing.T) {
	// Arrange
	fakes := newReconcileLoopFakes()
	b := defaultBuild("bld-gitops-ready", string(statemachine.BuildReleasing))
	fakes.buildStore.builds[b.ID] = b
	readyReleaseOfBuild(fakes, b.ID)
	loop := fakes.buildLoop(BuildReconcileLoopConfig{})
	loop.WithDeliveredReleases(&fakeDeliveredReleases{})

	// Act
	loop.retryReleaseActivation(context.Background(), b)

	// Assert
	if got := fakes.buildStore.builds[b.ID].Status; got != string(statemachine.BuildReleasing) {
		t.Fatalf("build = %s, want RELEASING", got)
	}
}

// A lookup that fails decides nothing: the build stays for the next tick.
func TestRetryReleaseActivation_ReadyReleaseLookupFailureWaits(t *testing.T) {
	// Arrange
	fakes := newReconcileLoopFakes()
	b := defaultBuild("bld-lookup-fails", string(statemachine.BuildReleasing))
	fakes.buildStore.builds[b.ID] = b
	readyReleaseOfBuild(fakes, b.ID)
	loop := fakes.buildLoop(BuildReconcileLoopConfig{})
	loop.WithDeliveredReleases(&fakeDeliveredReleases{named: map[string]bool{"rel-ready": true}, err: errors.New("connection reset")})

	// Act
	loop.retryReleaseActivation(context.Background(), b)

	// Assert
	if got := fakes.buildStore.builds[b.ID].Status; got != string(statemachine.BuildReleasing) {
		t.Fatalf("build = %s, want RELEASING", got)
	}
}

// The attempt cap counts failed activations. A build whose delivered release committed on
// the last attempt, with the reply lost, is done: the cap must not fail it.
func TestRetryReleaseActivation_DeliveredReleaseCompletesBuildPastTheAttemptCap(t *testing.T) {
	// Arrange
	fakes := newReconcileLoopFakes()
	b := defaultBuild("bld-delivered-at-cap", string(statemachine.BuildReleasing))
	fakes.buildStore.builds[b.ID] = b
	readyReleaseOfBuild(fakes, b.ID)
	loop := fakes.buildLoop(BuildReconcileLoopConfig{})
	loop.WithDeliveredReleases(&fakeDeliveredReleases{named: map[string]bool{"rel-ready": true}})
	loop.activationAttempts.Store(b.ID, maxActivationAttempts)

	// Act
	loop.retryReleaseActivation(context.Background(), b)

	// Assert
	if got := fakes.buildStore.builds[b.ID].Status; got != string(statemachine.BuildSucceeded) {
		t.Fatalf("build = %s, want SUCCEEDED", got)
	}
}
