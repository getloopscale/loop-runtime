// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package healthhttp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/getloopscale/loop-runtime/api/internal/metrics"
)

func argoCDRefusingTheToken() *fakeServiceChecker {
	return &fakeServiceChecker{name: "argocd", err: fmt.Errorf("argocd: %w", ErrServiceAuthFailed)}
}

// Readiness covers what the pod needs to serve: its database. Argo CD refusing the API's
// token took every replica out of the Service on preprod and the whole API down, though only
// deploys need Argo CD (#1016).
func TestReadyStaysUpWhenArgoCDRefusesTheToken(t *testing.T) {
	h := NewHealthHandler(&fakeDBHealthChecker{}, argoCDRefusingTheToken())

	rec := httptest.NewRecorder()
	h.Ready(rec, httptest.NewRequest(http.MethodGet, "/api/v1/health/ready", nil))

	if rec.Code != http.StatusOK {
		t.Fatalf("ready = %d %s, want 200: a GitOps dependency does not make the pod unready", rec.Code, rec.Body.String())
	}
}

func TestReadyFailsWithoutTheDatabase(t *testing.T) {
	h := NewHealthHandler(&fakeDBHealthChecker{err: errors.New("connection refused")})

	rec := httptest.NewRecorder()
	h.Ready(rec, httptest.NewRequest(http.MethodGet, "/api/v1/health/ready", nil))

	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("ready = %d, want 503 without the database", rec.Code)
	}
}

// The monitor checks the deploy path's dependencies, keeps each one's state for the deep
// detail and the deploy routes, and publishes it as a metric.
func TestDependencyMonitorReportsEachDependency(t *testing.T) {
	m := NewDependencyMonitor(argoCDRefusingTheToken(), &fakeServiceChecker{name: "gitea"})

	runChecks(m, DependencyDownAfter)

	states := m.States()
	if states["argocd"] != "auth_failed" || states["gitea"] != "connected" {
		t.Errorf("states %v, want argocd auth_failed and gitea connected", states)
	}
	if got := testutil.ToFloat64(metrics.DeployDependencyUp.WithLabelValues("argocd")); got != 0 {
		t.Errorf("loop_runtime_deploy_dependency_up{dependency=argocd} = %v, want 0", got)
	}
	if got := testutil.ToFloat64(metrics.DeployDependencyUp.WithLabelValues("gitea")); got != 1 {
		t.Errorf("loop_runtime_deploy_dependency_up{dependency=gitea} = %v, want 1", got)
	}
}

// A deploy, rollback or promote fails fast with a typed 503 naming the dependency that is
// down, instead of failing halfway through (#1016).
func TestDeployPathRefusesWhileADependencyIsDown(t *testing.T) {
	m := NewDependencyMonitor(argoCDRefusingTheToken())
	runChecks(m, DependencyDownAfter)
	reached := false
	h := RequireDeployDependencies(m)(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { reached = true }))

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/v1/builds", nil))

	if reached {
		t.Fatal("the deploy reached its handler with Argo CD down")
	}
	var body struct{ Code, Message string }
	_ = json.Unmarshal(rec.Body.Bytes(), &body)
	if rec.Code != http.StatusServiceUnavailable || body.Code != "DEPLOY_DEPENDENCY_UNAVAILABLE" {
		t.Fatalf("deploy = %d %s, want 503 DEPLOY_DEPENDENCY_UNAVAILABLE", rec.Code, rec.Body.String())
	}
	if !contains(body.Message, "argocd") || !contains(body.Message, "auth_failed") {
		t.Errorf("message %q does not name the dependency and its state", body.Message)
	}
}

func TestDeployPathGoesOnWhenTheDependenciesAnswer(t *testing.T) {
	m := NewDependencyMonitor(&fakeServiceChecker{name: "argocd"})
	m.RunOnce(context.Background())
	reached := false
	h := RequireDeployDependencies(m)(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { reached = true }))

	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, "/api/v1/builds", nil))

	if !reached {
		t.Fatal("the deploy was refused with every dependency up")
	}
}

// Before the first check the state is unknown, and a deploy goes on: a refusal needs a
// failure that was seen.
func TestDeployPathGoesOnBeforeTheFirstCheck(t *testing.T) {
	m := NewDependencyMonitor(argoCDRefusingTheToken())
	reached := false
	RequireDeployDependencies(m)(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { reached = true })).
		ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, "/api/v1/builds", nil))
	if !reached {
		t.Fatal("refused before any check ran")
	}
}

func deployReached(m *DependencyMonitor) bool {
	reached := false
	RequireDeployDependencies(m)(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { reached = true })).
		ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, "/api/v1/builds", nil))
	return reached
}

func runChecks(m *DependencyMonitor, n int) {
	for i := 0; i < n; i++ {
		m.RunOnce(context.Background())
	}
}

// One slow answer is not an outage: on staging a Gitea token lookup that took 6.75s under
// load made one check time out, and that single sample refused every deploy on the replica
// for 30 seconds (#1260).
func TestOneFailedCheckDoesNotPauseDeploys(t *testing.T) {
	gitea := &fakeServiceChecker{name: "gitea"}
	m := NewDependencyMonitor(gitea)
	m.RunOnce(context.Background())

	gitea.err = errors.New("gitea: context deadline exceeded")
	runChecks(m, DependencyDownAfter-1)

	if !deployReached(m) {
		t.Fatalf("deploy refused after %d failed checks; it takes %d in a row", DependencyDownAfter-1, DependencyDownAfter)
	}
	if got := m.States()["gitea"]; got != stateConnected {
		t.Errorf("gitea state %q after %d failed checks, want it still connected", got, DependencyDownAfter-1)
	}
}

func TestConsecutiveFailedChecksPauseDeploys(t *testing.T) {
	gitea := &fakeServiceChecker{name: "gitea"}
	m := NewDependencyMonitor(gitea)
	m.RunOnce(context.Background())

	gitea.err = errors.New("gitea: connection refused")
	runChecks(m, DependencyDownAfter)

	if deployReached(m) {
		t.Fatalf("deploy reached its handler after %d failed checks in a row", DependencyDownAfter)
	}
	if got := testutil.ToFloat64(metrics.DeployDependencyUp.WithLabelValues("gitea")); got != 0 {
		t.Errorf("loop_runtime_deploy_dependency_up{dependency=gitea} = %v, want 0 once it is down", got)
	}
}

// A success ends the streak: failures that are not consecutive never pause deploys.
func TestASuccessfulCheckResetsTheStreak(t *testing.T) {
	gitea := &fakeServiceChecker{name: "gitea"}
	m := NewDependencyMonitor(gitea)
	for i := 0; i < 3; i++ {
		gitea.err = errors.New("gitea: context deadline exceeded")
		runChecks(m, DependencyDownAfter-1)
		gitea.err = nil
		m.RunOnce(context.Background())
	}
	gitea.err = errors.New("gitea: context deadline exceeded")
	runChecks(m, DependencyDownAfter-1)

	if !deployReached(m) {
		t.Fatal("deploy refused though no two streaks of failures were consecutive")
	}
}

// Down goes back to up on the first check that answers.
func TestOneSuccessfulCheckResumesDeploys(t *testing.T) {
	gitea := &fakeServiceChecker{name: "gitea", err: errors.New("gitea: connection refused")}
	m := NewDependencyMonitor(gitea)
	runChecks(m, DependencyDownAfter)
	if deployReached(m) {
		t.Fatal("precondition: deploy should be refused while gitea is down")
	}

	gitea.err = nil
	m.RunOnce(context.Background())

	if !deployReached(m) {
		t.Fatal("deploy still refused after gitea answered")
	}
}

// The cause of a pause is in the log: each failed check with its error, and each change of
// state. Before #1260 the monitor logged nothing and only a gauge showed why deploys stopped.
func TestDependencyMonitorLogsFailuresAndTransitions(t *testing.T) {
	var buf bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: slog.LevelWarn})))
	t.Cleanup(func() { slog.SetDefault(previous) })

	gitea := &fakeServiceChecker{name: "gitea"}
	m := NewDependencyMonitor(gitea)
	m.RunOnce(context.Background())
	gitea.err = errors.New("gitea: context deadline exceeded")
	runChecks(m, DependencyDownAfter)
	gitea.err = nil
	m.RunOnce(context.Background())

	type line struct {
		Level, Msg, Dependency, Error, From, To string
	}
	var failed, changes []line
	for _, raw := range bytes.Split(bytes.TrimSpace(buf.Bytes()), []byte("\n")) {
		var l line
		if err := json.Unmarshal(raw, &l); err != nil {
			t.Fatalf("log line %q: %v", raw, err)
		}
		switch l.Msg {
		case "deploy dependency check failed":
			failed = append(failed, l)
		case "deploy dependency state changed":
			changes = append(changes, l)
		}
	}
	if len(failed) != DependencyDownAfter {
		t.Fatalf("%d failed-check lines, want %d: %s", len(failed), DependencyDownAfter, buf.String())
	}
	for _, l := range failed {
		if l.Level != "WARN" || l.Dependency != "gitea" || !contains(l.Error, "deadline exceeded") {
			t.Errorf("failed-check line %+v, want WARN for gitea with the error", l)
		}
	}
	want := []line{{Level: "WARN", Msg: "deploy dependency state changed", Dependency: "gitea", From: "connected", To: "unreachable"},
		{Level: "WARN", Msg: "deploy dependency state changed", Dependency: "gitea", From: "unreachable", To: "connected"}}
	if len(changes) != len(want) || changes[0] != want[0] || changes[1] != want[1] {
		t.Errorf("state change lines %+v, want %+v", changes, want)
	}
}

func contains(s, sub string) bool { return strings.Contains(s, sub) }
