// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package buildshttp

import (
	"context"
	"errors"
	"net/http"
	"testing"

	"github.com/getloopscale/loop-runtime/api/internal/events"
	"github.com/getloopscale/loop-runtime/api/internal/routestest"
)

type fakeDeployFailures struct {
	byBuild map[string]string
	codes   map[string]string
	err     error
	asked   []string
}

func (f *fakeDeployFailures) DeployFailure(_ context.Context, buildID string) (events.DeployFailure, error) {
	f.asked = append(f.asked, buildID)
	return events.DeployFailure{Reason: f.byBuild[buildID], Code: f.codes[buildID]}, f.err
}

func failedDeployHandler(failures *fakeDeployFailures, releaseStatus string) *BuildHandler {
	orch := &fakeBuildOrch{
		tenantID:     routestest.DefaultUserContext().TenantID,
		statusResult: &BuildStatusResponse{BuildID: "bld-1", Status: "SUCCEEDED"},
	}
	return NewBuildHandler(orch, nil).
		WithReleaseStatuses(&fakeReleaseStatuses{byBuild: map[string]string{"bld-1": releaseStatus}}).
		WithDeployFailures(failures)
}

// get_build (MCP) and GET /builds/{id} said only `deploy_status: failed`; why
// the deploy failed was in the deploy.sync_failed event alone (#428).
func TestBuildGet_SaysWhyItsDeployFailed(t *testing.T) {
	reason := "Sync timeout: service did not become healthy within the time limit. web: readiness probe GET :3000/ready answered 404 (container web, 12 failures); set services.json healthcheck to a path your server answers with 200."
	h := failedDeployHandler(&fakeDeployFailures{byBuild: map[string]string{"bld-1": reason}}, "SYNC_FAILED")

	code, body := getBuild(h)

	if code != http.StatusOK {
		t.Fatalf("status = %d", code)
	}
	if body["deploy_status"] != "failed" || body["deploy_error"] != reason {
		t.Errorf("deploy_status = %v, deploy_error = %v", body["deploy_status"], body["deploy_error"])
	}
}

func TestBuildGet_HasNoDeployErrorWhenTheDeploySucceeded(t *testing.T) {
	failures := &fakeDeployFailures{byBuild: map[string]string{"bld-1": "an old failure"}}
	h := failedDeployHandler(failures, "ACTIVE")

	_, body := getBuild(h)

	if _, present := body["deploy_error"]; present {
		t.Errorf("deploy_error = %v for a deploy that succeeded", body["deploy_error"])
	}
	if len(failures.asked) != 0 {
		t.Errorf("looked up a failure reason for a deploy that succeeded: %v", failures.asked)
	}
}

func TestBuildGet_FailsWhenTheDeployFailureCannotBeRead(t *testing.T) {
	h := failedDeployHandler(&fakeDeployFailures{err: errors.New("db down")}, "SYNC_FAILED")

	code, _ := getBuild(h)

	if code != http.StatusInternalServerError {
		t.Errorf("status = %d, want 500", code)
	}
}

// A failed deploy names its typed code beside its text: deploy_error_code takes the values of
// events.FailureReason, as the failure events do, so a client branches on it.
func TestBuildGet_NamesTheCodeOfItsFailedDeploy(t *testing.T) {
	h := failedDeployHandler(&fakeDeployFailures{
		byBuild: map[string]string{"bld-1": "Sync timeout: web did not become healthy"},
		codes:   map[string]string{"bld-1": "SYNC_TIMEOUT"},
	}, "SYNC_FAILED")

	_, body := getBuild(h)

	if body["deploy_status"] != "failed" || body["deploy_error_code"] != "SYNC_TIMEOUT" ||
		body["deploy_error"] != "Sync timeout: web did not become healthy" {
		t.Errorf("deploy_status = %v, deploy_error_code = %v, deploy_error = %v",
			body["deploy_status"], body["deploy_error_code"], body["deploy_error"])
	}
}

// refusedBuildHandler serves a FAILED build that has no release: the delivery outbox refused
// its deploy, so nothing of the deploy was recorded but its failure.
func refusedBuildHandler(failures *fakeDeployFailures, buildStatus string) *BuildHandler {
	orch := &fakeBuildOrch{
		tenantID:     routestest.DefaultUserContext().TenantID,
		statusResult: &BuildStatusResponse{BuildID: "bld-1", Status: buildStatus},
	}
	return NewBuildHandler(orch, nil).
		WithReleaseStatuses(&fakeReleaseStatuses{}).
		WithDeployFailures(failures)
}

func TestBuildGet_ADeployTheOutboxRefusedIsAFailedDeployWithItsCode(t *testing.T) {
	refusals := map[string]string{
		"ENVIRONMENT_RECOVERING": "[ENVIRONMENT_RECOVERING] shop/production is recovering from a database restore; the deploy of build bld-1 was not asked for, send it again in a moment",
		"ENVIRONMENT_DELETED":    "[PROJECT_BEING_DELETED] shop/production is being deleted; the deploy of build bld-1 was not asked for",
	}
	for code, reason := range refusals {
		h := refusedBuildHandler(&fakeDeployFailures{
			byBuild: map[string]string{"bld-1": reason},
			codes:   map[string]string{"bld-1": code},
		}, "FAILED")

		_, body := getBuild(h)

		if body["deploy_status"] != "failed" || body["deploy_error_code"] != code || body["deploy_error"] != reason {
			t.Errorf("%s: deploy_status = %v, deploy_error_code = %v, deploy_error = %v",
				code, body["deploy_status"], body["deploy_error_code"], body["deploy_error"])
		}
	}
}

func TestBuildGet_AFailedBuildWithNoDeployFailureHasNoDeployOutcome(t *testing.T) {
	h := refusedBuildHandler(&fakeDeployFailures{}, "FAILED")

	_, body := getBuild(h)

	for _, field := range []string{"deploy_status", "deploy_error", "deploy_error_code"} {
		if _, present := body[field]; present {
			t.Errorf("%s = %v for a build whose deploy never failed", field, body[field])
		}
	}
}

func TestBuildGet_ABuildStillRunningLooksUpNoDeployFailure(t *testing.T) {
	failures := &fakeDeployFailures{}
	h := refusedBuildHandler(failures, "RUNNING")

	getBuild(h)

	if len(failures.asked) != 0 {
		t.Errorf("looked up a deploy failure for a build still running: %v", failures.asked)
	}
}

// A FAILED build with no release whose failure is not a refusal of the outbox (a transient
// activation error recorded before the build failed for another cause) has no deploy outcome:
// only a refusal fails a deploy that recorded no release.
func TestBuildGet_AFailedBuildWhoseLastFailureIsNotARefusalHasNoDeployOutcome(t *testing.T) {
	h := refusedBuildHandler(&fakeDeployFailures{
		byBuild: map[string]string{"bld-1": "The built release could not be activated."},
		codes:   map[string]string{"bld-1": "ACTIVATION_FAILED"},
	}, "FAILED")

	_, body := getBuild(h)

	for _, field := range []string{"deploy_status", "deploy_error", "deploy_error_code"} {
		if _, present := body[field]; present {
			t.Errorf("%s = %v for a build whose deploy was never refused", field, body[field])
		}
	}
}
