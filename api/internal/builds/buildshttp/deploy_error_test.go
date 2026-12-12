// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package buildshttp

import (
	"context"
	"errors"
	"net/http"
	"testing"

	"github.com/getloopscale/loop-runtime/api/internal/routestest"
)

type fakeDeployFailures struct {
	byBuild map[string]string
	err     error
	asked   []string
}

func (f *fakeDeployFailures) DeployFailureReason(_ context.Context, buildID string) (string, error) {
	f.asked = append(f.asked, buildID)
	return f.byBuild[buildID], f.err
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
