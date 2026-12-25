// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package release

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/getloopscale/loop-runtime/api/internal/db"
	"github.com/getloopscale/loop-runtime/api/internal/deploycontracts"
	"github.com/getloopscale/loop-runtime/api/internal/events"
	"github.com/getloopscale/loop-runtime/pkg/statemachine"
)

// terminalFailure is the part of a terminal failure event every client reads.
type terminalFailure struct {
	ReasonCode string `json:"reason_code"`
	Reason     string `json:"reason"`
}

func decodeTerminalFailure(t *testing.T, eventType string, data json.RawMessage) terminalFailure {
	t.Helper()
	if data == nil {
		t.Fatalf("no %s event", eventType)
	}
	var got terminalFailure
	if err := json.Unmarshal(data, &got); err != nil {
		t.Fatalf("decode %s: %v", eventType, err)
	}
	if !events.FailureReason(got.ReasonCode).Valid() {
		t.Fatalf("%s carries reason_code %q, which is not a FailureReason", eventType, got.ReasonCode)
	}
	if got.Reason == "" {
		t.Fatalf("%s carries no reason text", eventType)
	}
	return got
}

// The CLI branched on the reason text, which names the app and the probe and so never
// matched a known reason: every timed-out deploy printed the lowercased text. The code
// says which of the three causes the pods reported.
func TestATimedOutDeployNamesItsCauseByCode(t *testing.T) {
	specs := []db.BuildAppSpec{{Name: "web", Port: 3000, HealthPath: "/ready"}}
	for name, tc := range map[string]struct {
		failures []deploycontracts.ProbeFailure
		want     events.FailureReason
	}{
		"a probe that failed": {
			failures: []deploycontracts.ProbeFailure{{Workload: "proj-1-web", Container: "web", Reason: "Unhealthy", Count: 3,
				Message: "Readiness probe failed: HTTP probe failed with statuscode: 404"}},
			want: events.FailureHealthProbe,
		},
		"an image that cannot be pulled": {
			failures: []deploycontracts.ProbeFailure{{Workload: "proj-1-web", Container: "web", Reason: "BackOff", Count: 3,
				Message: "Back-off pulling image \"registry/web:abc\""}},
			want: events.FailureImagePull,
		},
		"no pod that reported anything": {want: events.FailureSyncTimeout},
	} {
		t.Run(name, func(t *testing.T) {
			data := timeOutReleaseEvent(t, releaseAppsOf(specs), &fakeBuildApps{specs: specs},
				&fakeWorkloadDiagnostics{failures: tc.failures})
			if got := decodeTerminalFailure(t, "deploy.sync_failed", data); got.ReasonCode != string(tc.want) {
				t.Errorf("reason_code = %q, want %q", got.ReasonCode, tc.want)
			}
		})
	}
}

// The loop knows nothing of the canary's step or weight. It wrote 0 for both, and the
// CLI printed "aborted at 0%" for a canary that may have reached 50%.
func TestATimedOutCanaryAbortsWithACodeAndNoInventedWeight(t *testing.T) {
	f := newVerifyFixture(&verifySyncClient{}, 10*time.Minute, nil)

	f.verify()

	data := f.events.eventData("rollout.aborted")
	if got := decodeTerminalFailure(t, "rollout.aborted", data); got.ReasonCode != string(events.FailurePodUnhealthy) {
		t.Errorf("reason_code = %q, want %q", got.ReasonCode, events.FailurePodUnhealthy)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil {
		t.Fatalf("decode rollout.aborted: %v", err)
	}
	for _, unknown := range []string{"step", "weight"} {
		if raw, present := fields[unknown]; present {
			t.Errorf("rollout.aborted carries %s = %s, which the loop never observed", unknown, raw)
		}
	}
	if got := decodeTerminalFailure(t, "deploy.sync_failed", f.events.eventData("deploy.sync_failed")); got.ReasonCode == "" {
		t.Error("deploy.sync_failed of the same release carries no reason_code")
	}
}

func TestEveryCanaryAbortReasonHasACode(t *testing.T) {
	for reason, want := range map[string]events.FailureReason{
		"analysis-failed":            events.FailureAnalysis,
		"pod-unhealthy":              events.FailurePodUnhealthy,
		"user-aborted":               events.FailureUserAborted,
		"progress-deadline-exceeded": events.FailureProgressDeadline,
	} {
		if got := canaryAbortCode(reason); got != want {
			t.Errorf("canaryAbortCode(%q) = %q, want %q", reason, got, want)
		}
	}
}

func TestAnOvertakenDeployEndsAsSuperseded(t *testing.T) {
	f := newVerifyFixture(&verifySyncClient{}, 2*time.Minute, nil)
	f.loop.WithLatestReleases(latestOfEnv{latest: &db.Release{
		ID: "rel-newer", BuildID: "build-newer", TenantID: "tn-1", ProjectID: "proj-1", Environment: "production",
		Status: string(statemachine.ReleasePending), CreatedAt: f.release.CreatedAt.Add(30 * time.Second),
	}})

	f.verify()

	if got := decodeTerminalFailure(t, "deploy.sync_failed", f.events.eventData("deploy.sync_failed")); got.ReasonCode != string(events.FailureSuperseded) {
		t.Errorf("reason_code = %q, want %q", got.ReasonCode, events.FailureSuperseded)
	}
}

// The reaper wrote its text under "error", and the CLI, which reads "reason", printed
// "Deploy failed: sync failed" for every reaped release.
func TestAReapedReleaseCarriesItsCodeAndItsText(t *testing.T) {
	for event, want := range map[statemachine.ReleasePhaseEvent]struct {
		eventType string
		code      events.FailureReason
	}{
		statemachine.RPEventSyncTimeout:    {"deploy.sync_failed", events.FailureSyncTimeout},
		statemachine.RPEventGitPushTimeout: {"deploy.git_push_failed", events.FailureDeliveryTimeout},
	} {
		t.Run(string(event), func(t *testing.T) {
			rs := newFakeReleaseStoreReaper()
			state := statemachine.RPhPending
			if event == statemachine.RPEventGitPushTimeout {
				state = statemachine.RPhReady
			}
			rs.releases["rel-1"] = &db.Release{ID: "rel-1", TenantID: "tn-1", ProjectID: "proj-1",
				Environment: "production", Status: string(state), BuildID: "build-1"}
			checker := &fakeStaleReleaseChecker{result: []StaleRelease{{ID: "rel-1", State: state,
				Event: event, TenantID: "tn-1", ProjectID: "proj-1", Environment: "production", BuildID: "build-1"}}}
			es := &fakeEventStoreReleaseReaper{}
			reaper := NewReleaseReaper(rs, checker, &fakeLockerReleaseReaper{}, es, slog.Default(), DefaultReleaseReaperConfig())

			if reaped := reaper.ReapOnce(context.Background()); reaped != 1 {
				t.Fatalf("reaped %d releases, want 1", reaped)
			}
			if len(es.events) != 1 || es.events[0].EventType != want.eventType {
				t.Fatalf("events = %+v, want one %s", es.events, want.eventType)
			}
			if got := decodeTerminalFailure(t, want.eventType, es.events[0].Data); got.ReasonCode != string(want.code) {
				t.Errorf("reason_code = %q, want %q", got.ReasonCode, want.code)
			}
		})
	}
}

// A sync the cell refused is not a service that did not become healthy: the event said
// it was, and sent the user to the app's logs for a failure the platform had.
func TestARefusedSyncEndsAsADeliveryFailure(t *testing.T) {
	es := &fakeEventStoreContainer{}
	rs := newFakeReleaseStoreContainer()
	activator := NewContainerDeliveryActivator(ContainerDeliveryDeps{
		ReleaseStore: rs, EnvTargetStore: newFakeEnvTargetStoreContainer(),
		EventStore: es, Sync: &fakeSyncContainer{triggerErr: errors.New("argocd answered 500")},
		Locker: &fakeLockerContainer{}, GitOps: &fakeGitOpsContainer{commitSHA: "sha"},
	})
	build := deploycontracts.ActivationBuild{ID: "build-3", TenantID: "tn-1", ProjectID: "proj-1",
		Environment: "production", CreatedBy: "user-1"}

	err := activator.Activate(context.Background(), build, deploycontracts.BuildCallbackRequest{
		Status: "succeeded", Apps: []deploycontracts.AppRelease{{Name: "api"}}, Manifests: "manifests-yaml",
	})
	if !errors.Is(err, deploycontracts.ErrActivationAlreadyHandled) {
		t.Fatalf("Activate = %v, want the failure already handled", err)
	}
	var data json.RawMessage
	for _, e := range es.events {
		if e.EventType == "deploy.sync_failed" {
			data = e.Data
		}
	}
	got := decodeTerminalFailure(t, "deploy.sync_failed", data)
	if got.ReasonCode != string(events.FailureDelivery) {
		t.Errorf("reason_code = %q, want %q", got.ReasonCode, events.FailureDelivery)
	}
	if strings.Contains(got.Reason, "healthy") || strings.Contains(got.Reason, "logs") {
		t.Errorf("reason %q blames the app for a sync the cell refused", got.Reason)
	}

	// The build reconcile loop fails the build later from the release alone; it
	// read an unannotated SYNC_FAILED as a timeout and sent the user to the logs.
	if len(rs.releases) != 1 {
		t.Fatalf("releases = %d, want 1", len(rs.releases))
	}
	for _, release := range rs.releases {
		if code := FailureReasonOf(release); code != events.FailureDelivery {
			t.Errorf("FailureReasonOf = %q, want %q", code, events.FailureDelivery)
		}
		if text := FormatBuildFailureReason(release); text != got.Reason {
			t.Errorf("FormatBuildFailureReason = %q, want the text of deploy.sync_failed %q", text, got.Reason)
		}
	}
}

func TestAFailedPushEndsAsADeliveryFailure(t *testing.T) {
	es := &fakeEventStoreContainer{}
	activator := NewContainerDeliveryActivator(ContainerDeliveryDeps{
		ReleaseStore: newFakeReleaseStoreContainer(), EnvTargetStore: newFakeEnvTargetStoreContainer(),
		EventStore: es, Sync: &fakeSyncContainer{}, Locker: &fakeLockerContainer{},
		GitOps: &fakeGitOpsContainer{pushErr: errors.New("gitea unreachable")},
	})
	build := deploycontracts.ActivationBuild{ID: "build-4", TenantID: "tn-1", ProjectID: "proj-1",
		Environment: "production", CreatedBy: "user-1"}

	if err := activator.Activate(context.Background(), build, deploycontracts.BuildCallbackRequest{
		Status: "succeeded", Apps: []deploycontracts.AppRelease{{Name: "api"}}, Manifests: "manifests-yaml",
	}); !errors.Is(err, deploycontracts.ErrActivationAlreadyHandled) {
		t.Fatalf("Activate = %v, want the failure already handled: the orchestrator would end the deploy a second time, as an activation failure", err)
	}
	var data json.RawMessage
	for _, e := range es.events {
		if e.EventType == "deploy.delivery_failed" {
			data = e.Data
		}
	}
	if got := decodeTerminalFailure(t, "deploy.delivery_failed", data); got.ReasonCode != string(events.FailureDelivery) {
		t.Errorf("reason_code = %q, want %q", got.ReasonCode, events.FailureDelivery)
	}
}

// An image that cannot be pulled never started: the text sent the user to the
// output of a container that had none.
func TestAnImageThatCannotBePulledIsNotDescribedAsARestart(t *testing.T) {
	specs := []db.BuildAppSpec{{Name: "web", Port: 3000}}
	data := timeOutReleaseEvent(t, releaseAppsOf(specs), &fakeBuildApps{specs: specs}, &fakeWorkloadDiagnostics{
		failures: []deploycontracts.ProbeFailure{{Workload: "proj-1-web", Container: "web", Reason: "BackOff", Count: 3,
			Message: "Back-off pulling image \"registry/web:abc\""}},
	})
	got := decodeTerminalFailure(t, "deploy.sync_failed", data)
	if strings.Contains(got.Reason, "restarting") || strings.Contains(got.Reason, "logs") {
		t.Errorf("reason %q describes a pull failure as a restart", got.Reason)
	}
	if !strings.Contains(got.Reason, "could not be pulled") {
		t.Errorf("reason %q does not say the image could not be pulled", got.Reason)
	}
}

// The canary's code came from searching the reason text, which names the app and
// its probe path: an app called "users" aborted as USER_ABORTED.
func TestTheCanaryCodeDoesNotDependOnTheAppOrItsPath(t *testing.T) {
	f := newVerifyFixture(&verifySyncClient{}, 10*time.Minute, func(r *db.Release) {
		r.Apps = json.RawMessage(`[{"name":"users-analysis-progress","rendering":"container"}]`)
	})

	f.verify()

	if got := decodeTerminalFailure(t, "rollout.aborted", f.events.eventData("rollout.aborted")); got.ReasonCode != string(events.FailurePodUnhealthy) {
		t.Errorf("reason_code = %q, want %q", got.ReasonCode, events.FailurePodUnhealthy)
	}
}

func TestAFailedReleaseNamesItsCauseForTheBuild(t *testing.T) {
	reaped := func(event statemachine.ReleasePhaseEvent) json.RawMessage {
		raw, _ := json.Marshal(map[string]string{"reaper_event": string(event), "reaper_reason": "text"})
		return raw
	}
	for name, tc := range map[string]struct {
		release db.Release
		want    events.FailureReason
	}{
		"push timed out":     {db.Release{Status: "GIT_MIRROR_FAILED", SideEffects: reaped(statemachine.RPEventGitPushTimeout)}, events.FailureDeliveryTimeout},
		"push failed":        {db.Release{Status: "GIT_MIRROR_FAILED"}, events.FailureDelivery},
		"sync timed out":     {db.Release{Status: "SYNC_FAILED", SideEffects: reaped(statemachine.RPEventSyncTimeout)}, events.FailureSyncTimeout},
		"never became ready": {db.Release{Status: "SYNC_FAILED"}, events.FailureSyncTimeout},
	} {
		t.Run(name, func(t *testing.T) {
			if got := FailureReasonOf(&tc.release); got != tc.want {
				t.Errorf("FailureReasonOf = %q, want %q", got, tc.want)
			}
		})
	}
}
