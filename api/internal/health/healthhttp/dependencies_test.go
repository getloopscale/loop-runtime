// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package healthhttp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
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

	m.RunOnce(context.Background())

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
	m.RunOnce(context.Background())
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

func contains(s, sub string) bool { return strings.Contains(s, sub) }
