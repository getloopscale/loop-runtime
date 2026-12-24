// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package builds

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/getloopscale/loop-runtime/api/internal/deploycontracts"
	"github.com/getloopscale/loop-runtime/api/internal/events"
	"github.com/getloopscale/loop-runtime/pkg/statemachine"
)

func assertFailureCode(t *testing.T, eventType string, data json.RawMessage, want events.FailureReason) {
	t.Helper()
	var got struct {
		ReasonCode string `json:"reason_code"`
		Reason     string `json:"reason"`
	}
	if err := json.Unmarshal(data, &got); err != nil {
		t.Fatalf("decode %s: %v", eventType, err)
	}
	if got.ReasonCode != string(want) {
		t.Errorf("%s reason_code = %q, want %q", eventType, got.ReasonCode, want)
	}
	if got.Reason == "" {
		t.Errorf("%s carries no reason text", eventType)
	}
}

func TestAFailedWorkflowEndsTheBuildWithACode(t *testing.T) {
	fakes := newReconcileLoopFakes()
	b := defaultBuild("bld-wf-code", string(statemachine.BuildRunning))
	fakes.buildStore.builds[b.ID] = b
	fakes.workflow.statusResult = &deploycontracts.WorkflowStatus{Phase: "Failed", FinishedAt: time.Now().UTC().Format(time.RFC3339)}

	fakes.buildLoop(BuildReconcileLoopConfig{}).reconcileBuild(context.Background(), b)

	failed := fakes.eventStore.eventsByType("build.failed")
	if len(failed) != 1 {
		t.Fatalf("build.failed emitted %d times, want 1", len(failed))
	}
	assertFailureCode(t, "build.failed", failed[0].Data, events.FailureBuild)
}

func TestAWorkflowThatCannotBeSubmittedEndsTheBuildWithACode(t *testing.T) {
	es := &fakeEventStoreContainer{}
	orch := NewBuildOrchestrator(BuildOrchestratorDeps{
		Sources: everySourceRecorded{}, BuildStore: newFakeBuildStoreOrch(), Locker: &fakeLockerContainer{},
		Workflow: &fakeWorkflowSubmitterOrch{submitErr: fmt.Errorf("argo unreachable")}, EventStore: es,
	})

	if _, err := orch.SubmitBuild(context.Background(), deploycontracts.SubmitBuildRequest{
		TenantID: "tn-1", ProjectID: "proj-1", Environment: "production",
		Apps: []deploycontracts.AppSpec{{Name: "api", Type: "server", Port: 3000, Runtime: "node"}},
	}); err == nil {
		t.Fatal("SubmitBuild succeeded with a refused workflow")
	}

	failed := es.dataOf("build.failed")
	if len(failed) != 1 {
		t.Fatalf("build.failed emitted %d times, want 1", len(failed))
	}
	assertFailureCode(t, "build.failed", failed[0], events.FailureBuildSubmit)
}

// The event carried the code in reason, so a client that showed the reason showed
// "ACTIVATION_FAILED".
func TestAnActivationFailureCarriesItsCodeApartFromItsText(t *testing.T) {
	es := &fakeEventStoreContainer{}
	orch := NewBuildOrchestrator(BuildOrchestratorDeps{
		Sources: everySourceRecorded{}, BuildStore: newFakeBuildStoreOrch(), Locker: &fakeLockerContainer{},
		Workflow: &fakeWorkflowSubmitterOrch{}, EventStore: es,
	})

	orch.emitActivationFailure(context.Background(), "bld-1", fmt.Errorf("sync timeout"))

	failed := es.dataOf("deploy.sync_failed")
	if len(failed) != 1 {
		t.Fatalf("deploy.sync_failed emitted %d times, want 1", len(failed))
	}
	assertFailureCode(t, "deploy.sync_failed", failed[0], events.FailureActivation)
	var got struct {
		Reason string `json:"reason"`
	}
	if err := json.Unmarshal(failed[0], &got); err != nil {
		t.Fatalf("decode deploy.sync_failed: %v", err)
	}
	if got.Reason == string(events.FailureActivation) {
		t.Errorf("reason is the code %q, not a text for the user", got.Reason)
	}
}
