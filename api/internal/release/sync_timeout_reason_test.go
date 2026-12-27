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
	"github.com/getloopscale/loop-runtime/pkg/statemachine"
)

// fakeWorkloadDiagnostics answers what kubelet reported for the release's pods.
type fakeWorkloadDiagnostics struct {
	failures  []deploycontracts.ProbeFailure
	err       error
	appName   string
	workloads []string
}

func (f *fakeWorkloadDiagnostics) ProbeFailures(_ context.Context, appName string, workloads []string) ([]deploycontracts.ProbeFailure, error) {
	f.appName = appName
	f.workloads = workloads
	return f.failures, f.err
}

// timeOutRelease runs one convergence pass over a release that is past its
// sync timeout, synced but never healthy, and returns the deploy.sync_failed
// reason the CLI, the console and the MCP read.
// fakeBuildApps answers the app specs a build was submitted with.
type fakeBuildApps struct {
	specs []db.BuildAppSpec
	err   error
}

func (f *fakeBuildApps) GetBuildApps(_ context.Context, _ string) ([]db.BuildAppSpec, error) {
	return f.specs, f.err
}

// releaseAppsOf is the release's apps in the shape the build callback writes them
// (deploycontracts.AppRelease): names and images, no port and no healthcheck.
func releaseAppsOf(specs []db.BuildAppSpec) string {
	apps := make([]deploycontracts.AppRelease, 0, len(specs))
	for _, s := range specs {
		apps = append(apps, deploycontracts.AppRelease{Name: s.Name, ImageDigest: "registry/" + s.Name + ":abc", Type: "server", Rendering: s.Rendering})
	}
	raw, _ := json.Marshal(apps)
	return string(raw)
}

func timeOutRelease(t *testing.T, specs []db.BuildAppSpec, diagnostics deploycontracts.WorkloadDiagnostics) string {
	t.Helper()
	return timeOutReleaseWith(t, releaseAppsOf(specs), &fakeBuildApps{specs: specs}, diagnostics)
}

func timeOutReleaseWith(t *testing.T, apps string, buildApps BuildAppsReader, diagnostics deploycontracts.WorkloadDiagnostics) string {
	t.Helper()
	var payload struct {
		Reason string `json:"reason"`
	}
	if err := json.Unmarshal(timeOutReleaseEvent(t, apps, buildApps, diagnostics), &payload); err != nil {
		t.Fatalf("decode deploy.sync_failed: %v", err)
	}
	return payload.Reason
}

// timeOutReleaseEvent runs the same pass as timeOutReleaseWith and returns the whole
// deploy.sync_failed payload.
func timeOutReleaseEvent(t *testing.T, apps string, buildApps BuildAppsReader, diagnostics deploycontracts.WorkloadDiagnostics) json.RawMessage {
	t.Helper()
	rs := newFakeConvergenceReleaseStore()
	rel := db.Release{
		ID: "rel-probe", BuildID: "build-probe", TenantID: "tn-1",
		ProjectID: "proj-1", Environment: "production",
		Status:    string(statemachine.ReleasePending),
		CreatedAt: time.Now().Add(-10 * time.Minute),
		Apps:      json.RawMessage(apps),
	}
	rs.pending = []db.Release{rel}
	rs.releases[rel.ID] = &rel
	es := &fakeConvergenceEventStore{}
	loop := NewReleaseConvergenceLoop(
		rs, newFakeConvergenceEnvTargetStore(), &fakeConvergenceSyncClient{synced: true}, &fakeConvergenceLocker{}, es,
		"dev.getloopscale.com", "", slog.Default(),
		ReleaseConvergenceLoopConfig{Interval: time.Second, SyncTimeout: 3 * time.Minute, MaxConcurrent: 1},
	)
	if diagnostics != nil {
		loop.WithDiagnostics(diagnostics)
	}
	if buildApps != nil {
		loop.WithBuildApps(buildApps)
	}

	loop.verifyRelease(context.Background(), &rs.pending[0])

	if got := rs.getStatus(rel.ID); got != string(statemachine.ReleaseSyncFailed_) {
		t.Fatalf("expected SYNC_FAILED, got %q", got)
	}
	data := es.eventData("deploy.sync_failed")
	if data == nil {
		t.Fatal("expected a deploy.sync_failed event")
	}
	return data
}

func assertReasonHas(t *testing.T, reason string, parts ...string) {
	t.Helper()
	for _, part := range parts {
		if !strings.Contains(reason, part) {
			t.Errorf("reason %q does not contain %q", reason, part)
		}
	}
}

// #404 and #428: the app answered 404 on its probe path and the user saw only
// "Sync timeout", with no way to tell a wrong health path from a crash.
func TestSyncTimeoutNamesTheProbeAndTheStatusItGot(t *testing.T) {
	diagnostics := &fakeWorkloadDiagnostics{failures: []deploycontracts.ProbeFailure{{
		Workload: "proj-1-web", Container: "web", Reason: "Unhealthy", Count: 12,
		Message: "Readiness probe failed: HTTP probe failed with statuscode: 404",
	}}}

	reason := timeOutRelease(t, []db.BuildAppSpec{{Name: "web", Port: 3000, HealthPath: "/ready"}}, diagnostics)

	assertReasonHas(t, reason,
		"readiness probe GET :3000/ready answered 404",
		"container web, 12 failures",
		"set services.json healthcheck to a path your server answers with 200")
	if diagnostics.appName != "tn-1-proj-1-production" {
		t.Errorf("diagnostics read application %q, want tn-1-proj-1-production", diagnostics.appName)
	}
	if len(diagnostics.workloads) != 1 || diagnostics.workloads[0] != "proj-1-web" {
		t.Errorf("diagnostics read workloads %v, want [proj-1-web]", diagnostics.workloads)
	}
}

func TestSyncTimeoutNamesARefusedConnectionOnTheDeclaredPort(t *testing.T) {
	diagnostics := &fakeWorkloadDiagnostics{failures: []deploycontracts.ProbeFailure{{
		Workload: "proj-1-api", Container: "api", Reason: "Unhealthy", Count: 30,
		Message: `Startup probe failed: Get "http://10.244.1.7:8080/healthz": dial tcp 10.244.1.7:8080: connect: connection refused`,
	}}}

	reason := timeOutRelease(t, []db.BuildAppSpec{{Name: "api", Port: 8080, HealthPath: "/healthz"}}, diagnostics)

	assertReasonHas(t, reason,
		"startup probe GET :8080/healthz refused the connection",
		"listen on port 8080")
}

func TestSyncTimeoutNamesAContainerThatKeepsRestarting(t *testing.T) {
	diagnostics := &fakeWorkloadDiagnostics{failures: []deploycontracts.ProbeFailure{{
		Workload: "proj-1-web", Container: "web", Reason: "BackOff", Count: 7,
		Message: "Back-off restarting failed container web in pod proj-1-web-7d9f_tn-1(abc)",
	}}}

	reason := timeOutRelease(t, []db.BuildAppSpec{{Name: "web"}}, diagnostics)

	assertReasonHas(t, reason, "container web keeps restarting", "loopscale logs")
}

// Without a probe result the message still says what the pods are probed on,
// which is the default when services.json declares neither port nor path.
func TestSyncTimeoutNamesTheDeclaredProbeWhenNoResultCanBeRead(t *testing.T) {
	diagnostics := &fakeWorkloadDiagnostics{err: errors.New("events unavailable")}

	reason := timeOutRelease(t, []db.BuildAppSpec{{Name: "web"}, {Name: "site", Rendering: "static"}}, diagnostics)

	assertReasonHas(t, reason, "did not become healthy", "web is probed with GET :3000/health")
	if strings.Contains(reason, "site") {
		t.Errorf("a static app has no probe, got %q", reason)
	}
}

func TestSyncTimeoutNamesAProbeThatGotNoAnswer(t *testing.T) {
	diagnostics := &fakeWorkloadDiagnostics{failures: []deploycontracts.ProbeFailure{{
		Workload: "proj-1-web", Container: "web", Reason: "Unhealthy", Count: 3,
		Message: `Readiness probe failed: Get "http://10.0.0.1:3000/health": context deadline exceeded (Client.Timeout exceeded while awaiting headers)`,
	}}}

	reason := timeOutRelease(t, []db.BuildAppSpec{{Name: "web"}}, diagnostics)

	assertReasonHas(t, reason, "readiness probe GET :3000/health got no answer within")
}

// The healthcheck the probes request is in the build's app specs, not in the
// release's apps. A release that cannot read them names no path rather than a
// wrong one.
func TestSyncTimeoutNamesNoPathWhenTheBuildAppsCannotBeRead(t *testing.T) {
	diagnostics := &fakeWorkloadDiagnostics{failures: []deploycontracts.ProbeFailure{{
		Workload: "proj-1-web", Container: "web", Reason: "Unhealthy", Count: 54,
		Message: "Startup probe failed: HTTP probe failed with statuscode: 404",
	}}}
	specs := []db.BuildAppSpec{{Name: "web", Port: 3000, HealthPath: "/ready"}}

	reason := timeOutReleaseWith(t, releaseAppsOf(specs), &fakeBuildApps{err: errors.New("db down")}, diagnostics)

	assertReasonHas(t, reason, "web: startup probe answered 404 (container web, 54 failures)")
	if strings.Contains(reason, "/health") {
		t.Errorf("the reason names a path the build did not declare: %q", reason)
	}
}

// A run runs no pod during a deploy, so the sync timeout probes none of it.
func TestServerAppsLeaveRunsOut(t *testing.T) {
	got := serverApps("agents", []db.BuildAppSpec{{Name: "web", Port: 8080}, {Name: "extract", Type: "run", TimeoutSeconds: 900}}, true)
	if len(got) != 1 || got[0].name != "web" {
		t.Errorf("probed apps = %+v, want web alone", got)
	}
}
