// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package builds

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/getloopscale/loop-runtime/api/internal/db"
	"github.com/getloopscale/loop-runtime/api/internal/deploycontracts"
	"github.com/getloopscale/loop-runtime/api/internal/events"
	"github.com/getloopscale/loop-runtime/api/internal/placement"
	loopruntimeerrors "github.com/getloopscale/loop-runtime/pkg/errors"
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
		BuildRegistry: allowingBuildRegistry{}, RegistryURL: "registry.test/tenants",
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
		BuildRegistry: allowingBuildRegistry{}, RegistryURL: "registry.test/tenants",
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

func codesOf(t *testing.T, eventType string, all []json.RawMessage) []string {
	t.Helper()
	codes := make([]string, 0, len(all))
	for _, data := range all {
		var got struct {
			ReasonCode string `json:"reason_code"`
		}
		if err := json.Unmarshal(data, &got); err != nil {
			t.Fatalf("decode %s: %v", eventType, err)
		}
		codes = append(codes, got.ReasonCode)
	}
	return codes
}

func retryOver(es *fakeEventStoreContainer, sync *fakeSyncContainer, gitops *fakeGitOpsContainer) (*BuildOrchestrator, *db.Build) {
	bs := newFakeBuildStoreOrch()
	rs := newFakeReleaseStoreContainer()
	ets := newFakeEnvTargetStoreContainer()
	build := &db.Build{ID: "bld-retry", TenantID: "tn-1", ProjectID: "proj-1", Environment: "production", Status: "RELEASING"}
	bs.builds[build.ID] = build
	return NewBuildOrchestrator(BuildOrchestratorDeps{
		BuildRegistry: allowingBuildRegistry{}, RegistryURL: "registry.test/tenants",
		Sources: everySourceRecorded{}, BuildStore: bs, ReleaseStore: rs, EnvTargetStore: ets,
		Locker: &fakeLockerContainer{}, Workflow: &fakeWorkflowSubmitterOrch{}, EventStore: es,
		Sync: sync, GitOps: gitops, Delivery: containerDeliveryFor(rs, ets, es, sync, gitops),
	}), build
}

// The activator ended the deploy with its own event, and the orchestrator ended it
// again as an activation failure: the later, generic event is the one deploy_error
// reads.
func TestADeliveryFailureEndsTheDeployOnce(t *testing.T) {
	for name, tc := range map[string]struct {
		sync   *fakeSyncContainer
		gitops *fakeGitOpsContainer
		event  string
	}{
		"refused sync": {&fakeSyncContainer{triggerErr: errors.New("argocd answered 500")}, &fakeGitOpsContainer{commitSHA: "sha"}, "deploy.sync_failed"},
		"failed push":  {&fakeSyncContainer{}, &fakeGitOpsContainer{pushErr: errors.New("gitea unreachable")}, "deploy.delivery_failed"},
	} {
		t.Run(name, func(t *testing.T) {
			es := &fakeEventStoreContainer{}
			orch, build := retryOver(es, tc.sync, tc.gitops)

			if err := orch.RetryReleaseActivation(context.Background(), build, deploycontracts.BuildCallbackRequest{
				Status: "succeeded", Apps: []deploycontracts.AppRelease{{Name: "api", Type: "server"}}, Manifests: "manifests",
			}); err == nil {
				t.Fatal("RetryReleaseActivation succeeded with a failed delivery")
			}

			if got := codesOf(t, tc.event, es.dataOf(tc.event)); len(got) != 1 || got[0] != string(events.FailureDelivery) {
				t.Errorf("%s codes = %v, want one %s", tc.event, got, events.FailureDelivery)
			}
			if tc.event != "deploy.sync_failed" && len(es.dataOf("deploy.sync_failed")) != 0 {
				t.Errorf("deploy.sync_failed follows %s: %v", tc.event, codesOf(t, "deploy.sync_failed", es.dataOf("deploy.sync_failed")))
			}
		})
	}
}

// A refusal helper returned only text, and the caller gave every text the limit's
// code: a registry that did not answer failed the build as an image over the cap.
func TestOnlyAConfirmedLimitIsReportedAsOne(t *testing.T) {
	for name, tc := range map[string]struct {
		sizeCap  *fakeImageSizeCap
		capacity CapacityAdmitter
		want     events.FailureReason
	}{
		"an image over the cap":            {sizeCap: &fakeImageSizeCap{refuse: map[string]string{"api": "over the cap"}}, want: events.FailureImageSize},
		"an image that cannot be measured": {sizeCap: &fakeImageSizeCap{err: errors.New("describe: connection refused")}, want: events.FailurePlatform},
		"a capacity that cannot be read":   {capacity: failingAdmitter{}, want: events.FailurePlatform},
	} {
		t.Run(name, func(t *testing.T) {
			fakes, b := imageSizeBuild(t, "bld-limit", db.BuildAppSpec{Name: "api", Type: "server", Port: 3000})
			loop := fakes.buildLoop(BuildReconcileLoopConfig{})
			if tc.sizeCap != nil {
				loop.WithImageSizeCap(tc.sizeCap)
			}
			if tc.capacity != nil {
				loop.WithCapacity(tc.capacity)
			}

			loop.onWorkflowSucceeded(context.Background(), b, succeededStatusWithDigests("api"))

			failed := fakes.eventStore.eventsByType("build.failed")
			if len(failed) != 1 {
				t.Fatalf("build.failed emitted %d times, want 1", len(failed))
			}
			assertFailureCode(t, "build.failed", failed[0].Data, tc.want)
		})
	}
}

func TestACapacityRefusalIsReportedAsOne(t *testing.T) {
	apps := defaultApps(6)
	fakes, b := imageSizeBuild(t, "bld-capacity-code", apps...)
	loop := fakes.buildLoop(BuildReconcileLoopConfig{})
	loop.WithCapacity(preprodCapacity(t))

	loop.onWorkflowSucceeded(context.Background(), b, succeededStatusWithDigests(appNames(apps)...))

	failed := fakes.eventStore.eventsByType("build.failed")
	if len(failed) != 1 {
		t.Fatalf("build.failed emitted %d times, want 1", len(failed))
	}
	assertFailureCode(t, "build.failed", failed[0].Data, events.FailureCellCapacity)
}

type failingAdmitter struct{}

func (failingAdmitter) AdmitDemand(context.Context, placement.AdmitRequest) error {
	return errors.New("capacity store: connection refused")
}

func TestAFailureWithoutTextStillTellsTheUserSomething(t *testing.T) {
	bs := newFakeBuildStoreOrch()
	bs.builds["b1"] = &db.Build{ID: "b1", Status: string(statemachine.BPhRunning)}
	es := &fakeEventStoreContainer{}

	if _, err := finalizerOver(bs, es).fail(context.Background(), bs.builds["b1"],
		buildFailure{code: events.FailureBuild, route: routeToFailed, stageDeployFailed: true}); err != nil {
		t.Fatalf("fail: %v", err)
	}
	failed := es.dataOf("build.failed")
	if len(failed) != 1 {
		t.Fatalf("build.failed emitted %d times, want 1", len(failed))
	}
	assertFailureCode(t, "build.failed", failed[0], events.FailureBuild)
}

// Only a source that changed or is gone is SOURCE_UNAVAILABLE; a failed read of the
// registry is the platform's.
func TestASourceThatCannotBeReadIsNotReportedAsChanged(t *testing.T) {
	for err, want := range map[error]events.FailureReason{
		loopruntimeerrors.ErrSourceChanged:                                 events.FailureSourceUnavailable,
		fmt.Errorf("wrapped: %w", loopruntimeerrors.ErrSourceNotFound):     events.FailureSourceUnavailable,
		errors.New("submit build: resolve source abc: connection refused"): events.FailurePlatform,
	} {
		if got := sourceFailureCode(err); got != want {
			t.Errorf("sourceFailureCode(%v) = %q, want %q", err, got, want)
		}
	}
}
