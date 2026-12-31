// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package builds

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/getloopscale/loop-runtime/api/internal/db"
	"github.com/getloopscale/loop-runtime/api/internal/deploycontracts"
	"github.com/getloopscale/loop-runtime/api/internal/events"
	"github.com/getloopscale/loop-runtime/api/internal/ports"
	loopruntimeerrors "github.com/getloopscale/loop-runtime/pkg/errors"
	"github.com/getloopscale/loop-runtime/pkg/statemachine"
)

// refusingDelivery refuses every activation the way the outbox's deploy does
// (release.OperatorDeploy): a typed error with the outbox's cause in its chain.
type refusingDelivery struct {
	deploycontracts.DeliveryActivator
	refusal     error
	activations int
}

func (d *refusingDelivery) Activate(context.Context, deploycontracts.ActivationBuild, deploycontracts.BuildCallbackRequest) error {
	d.activations++
	return d.refusal
}

var (
	recoveringRefusal = &loopruntimeerrors.LoopRuntimeError{
		Code:    loopruntimeerrors.ErrEnvironmentRecovering.Code,
		Message: "proj-1/production is recovering from a database restore; the deploy of build bld-1 was not asked for, send it again in a moment",
		Cause:   ports.ErrDeliveryEnvironmentRecovering,
	}
	conflictRefusal = &loopruntimeerrors.LoopRuntimeError{
		Code:    loopruntimeerrors.ErrDeliveryOperationConflict.Code,
		Message: "the deploy of build bld-1 already asked for another release of proj-1/production",
		Cause:   ports.ErrDeliveryOperationConflict,
	}
	deletingRefusal = &loopruntimeerrors.LoopRuntimeError{
		Code:    loopruntimeerrors.ErrProjectBeingDeleted.Code,
		Message: "proj-1/production is being deleted; the deploy of build bld-1 was not asked for",
		Cause:   ports.ErrDeliveryEnvironmentDeleting,
	}
)

func refusingOrchestrator(status string, refusal error) (*BuildOrchestrator, *fakeBuildStoreOrch, *fakeEventStoreContainer, *refusingDelivery) {
	builds := newFakeBuildStoreOrch()
	builds.builds["bld-1"] = &db.Build{
		ID: "bld-1", TenantID: "tn-1", ProjectID: "proj-1", Environment: "production", Status: status,
	}
	eventStore := &fakeEventStoreContainer{}
	delivery := &refusingDelivery{refusal: refusal}
	return NewBuildOrchestrator(BuildOrchestratorDeps{
		Sources:    everySourceRecorded{},
		BuildStore: builds, ReleaseStore: newFakeReleaseStoreContainer(),
		EnvTargetStore: newFakeEnvTargetStoreContainer(), Locker: &fakeLockerContainer{},
		Workflow: &fakeWorkflowSubmitterOrch{}, EventStore: eventStore,
		Sync: &fakeSyncContainer{}, GitOps: &fakeGitOpsContainer{}, Delivery: delivery,
	}), builds, eventStore, delivery
}

// assertFailedOnceWithCode checks the build ended FAILED with the refusal's code and message
// in its error, as GET /builds/{id} returns it, and that the stream got one build.failed with
// the code and no deploy.sync_failed: a refusal that a retry gets again is not transient.
func assertFailedOnceWithCode(t *testing.T, builds *fakeBuildStoreOrch, eventStore *fakeEventStoreContainer, refusal *loopruntimeerrors.LoopRuntimeError, code events.FailureReason) {
	t.Helper()
	if got := builds.builds["bld-1"].Status; got != string(statemachine.BuildFailed) {
		t.Fatalf("build status = %s, want FAILED", got)
	}
	message := builds.errorMessages["bld-1"]
	if !strings.Contains(message, "["+refusal.Code+"]") || !strings.Contains(message, refusal.Message) {
		t.Errorf("build error = %q, want the code %s and the message %q", message, refusal.Code, refusal.Message)
	}
	failed, syncFailed := 0, 0
	for _, event := range eventStore.events {
		switch event.EventType {
		case "build.failed":
			failed++
			var payload map[string]string
			if err := json.Unmarshal(event.Data, &payload); err != nil {
				t.Fatalf("build.failed payload: %v", err)
			}
			if payload["reason_code"] != string(code) {
				t.Errorf("build.failed reason_code = %q, want %s", payload["reason_code"], code)
			}
		case "deploy.sync_failed":
			syncFailed++
		}
	}
	if failed != 1 || syncFailed != 0 {
		t.Errorf("%d build.failed and %d deploy.sync_failed event(s), want 1 and 0", failed, syncFailed)
	}
}

func TestOnBuildCompleted_RecoveringEnvironmentFailsTheBuildOnceWithItsCode(t *testing.T) {
	orch, builds, eventStore, delivery := refusingOrchestrator("RUNNING", recoveringRefusal)

	if err := orch.OnBuildCompleted(context.Background(), "bld-1", succeededCallback); err != nil {
		t.Fatalf("OnBuildCompleted: %v", err)
	}

	assertFailedOnceWithCode(t, builds, eventStore, recoveringRefusal, events.FailureEnvironmentRecovering)
	if delivery.activations != 1 {
		t.Errorf("%d activation(s), want 1", delivery.activations)
	}
}

func TestRetryReleaseActivation_RecoveringEnvironmentFailsTheBuildOnceWithItsCode(t *testing.T) {
	orch, builds, eventStore, _ := refusingOrchestrator("RELEASING", recoveringRefusal)

	if err := orch.RetryReleaseActivation(context.Background(), builds.builds["bld-1"], succeededCallback); err == nil {
		t.Fatal("the retry reported success for a deploy the outbox refused")
	}

	assertFailedOnceWithCode(t, builds, eventStore, recoveringRefusal, events.FailureEnvironmentRecovering)
}

func TestOnBuildCompleted_OperationConflictFailsTheBuildOnceWithItsCode(t *testing.T) {
	orch, builds, eventStore, _ := refusingOrchestrator("RUNNING", conflictRefusal)

	if err := orch.OnBuildCompleted(context.Background(), "bld-1", succeededCallback); err != nil {
		t.Fatalf("OnBuildCompleted: %v", err)
	}

	assertFailedOnceWithCode(t, builds, eventStore, conflictRefusal, events.FailureDeliveryConflict)
}

func TestRetryReleaseActivation_OperationConflictFailsTheBuildOnceWithItsCode(t *testing.T) {
	orch, builds, eventStore, _ := refusingOrchestrator("RELEASING", conflictRefusal)

	if err := orch.RetryReleaseActivation(context.Background(), builds.builds["bld-1"], succeededCallback); err == nil {
		t.Fatal("the retry reported success for a deploy the outbox refused")
	}

	assertFailedOnceWithCode(t, builds, eventStore, conflictRefusal, events.FailureDeliveryConflict)
}

// An environment whose deletion was recorded takes no deploy until it is gone, and then it
// takes none either: the build fails once with ENVIRONMENT_DELETED and is never retried.
func TestOnBuildCompleted_EnvironmentBeingDeletedFailsTheBuildOnceWithItsCode(t *testing.T) {
	orch, builds, eventStore, delivery := refusingOrchestrator("RUNNING", deletingRefusal)

	if err := orch.OnBuildCompleted(context.Background(), "bld-1", succeededCallback); err != nil {
		t.Fatalf("OnBuildCompleted: %v", err)
	}

	assertFailedOnceWithCode(t, builds, eventStore, deletingRefusal, events.FailureEnvironmentDeleted)
	if delivery.activations != 1 {
		t.Errorf("%d activation(s), want 1", delivery.activations)
	}
}

func TestRetryReleaseActivation_EnvironmentBeingDeletedFailsTheBuildOnceWithItsCode(t *testing.T) {
	orch, builds, eventStore, _ := refusingOrchestrator("RELEASING", deletingRefusal)

	if err := orch.RetryReleaseActivation(context.Background(), builds.builds["bld-1"], succeededCallback); err == nil {
		t.Fatal("the retry reported success for a deploy the outbox refused")
	}

	assertFailedOnceWithCode(t, builds, eventStore, deletingRefusal, events.FailureEnvironmentDeleted)
}

// deliveredRefusal is a delivery that refuses and reads delivered releases, as
// release.DeliveryRouter does.
type deliveredRefusal struct {
	*refusingDelivery
	*fakeDeliveredReleases
}

// releaseOfBuild is a release store whose build has one recorded release.
type releaseOfBuild struct {
	*fakeReleaseStoreContainer
	release *db.Release
}

func (r releaseOfBuild) GetLatestByBuildID(context.Context, string) (*db.Release, error) {
	return r.release, nil
}

// A conflict means an earlier activation of the same build committed its release and
// operation. When a delivery operation names that release, the deploy runs: the build is
// completed, with no failure event.
func TestRetryReleaseActivation_ConflictOfADeliveredBuildCompletesIt(t *testing.T) {
	builds := newFakeBuildStoreOrch()
	builds.builds["bld-1"] = &db.Build{ID: "bld-1", TenantID: "tn-1", ProjectID: "proj-1", Environment: "production", Status: "RELEASING"}
	eventStore := &fakeEventStoreContainer{}
	delivered := &fakeDeliveredReleases{named: map[string]bool{"rel-first": true}}
	orch := NewBuildOrchestrator(BuildOrchestratorDeps{
		Sources:    everySourceRecorded{},
		BuildStore: builds,
		ReleaseStore: releaseOfBuild{newFakeReleaseStoreContainer(),
			&db.Release{ID: "rel-first", BuildID: "bld-1", TenantID: "tn-1", Status: "READY"}},
		EnvTargetStore: newFakeEnvTargetStoreContainer(), Locker: &fakeLockerContainer{},
		Workflow: &fakeWorkflowSubmitterOrch{}, EventStore: eventStore,
		Sync: &fakeSyncContainer{}, GitOps: &fakeGitOpsContainer{},
		Delivery: deliveredRefusal{&refusingDelivery{refusal: conflictRefusal}, delivered},
	})

	if err := orch.RetryReleaseActivation(context.Background(), builds.builds["bld-1"], succeededCallback); err != nil {
		t.Fatalf("RetryReleaseActivation: %v", err)
	}

	if got := builds.builds["bld-1"].Status; got != string(statemachine.BuildSucceeded) {
		t.Fatalf("build status = %s, want SUCCEEDED", got)
	}
	for _, event := range eventStore.events {
		if event.EventType == "build.failed" || event.EventType == "deploy.sync_failed" {
			t.Errorf("emitted %s for a build whose deploy committed", event.EventType)
		}
	}
	if len(delivered.asked) != 1 || delivered.asked[0] != "tn-1/rel-first" {
		t.Errorf("asked = %v, want the build's release in its tenant", delivered.asked)
	}
}
