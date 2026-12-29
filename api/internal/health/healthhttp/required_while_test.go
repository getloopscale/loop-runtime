// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package healthhttp

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
)

// A dependency only some cells use (Argo CD and Gitea, for the cells with
// spec.scope.argocd) counts while one of them is connected, and stops counting when none is,
// on the next check and without a restart (#1921).

func deepHealth(t *testing.T, h *HealthHandler) (int, map[string]string) {
	t.Helper()
	rec := httptest.NewRecorder()
	h.DeepHealth(rec, httptest.NewRequest(http.MethodGet, "/api/v1/health/deep", nil))
	body := map[string]string{}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("deep health answered %q: %v", rec.Body.String(), err)
	}
	return rec.Code, body
}

func TestDeepHealthLeavesOutADependencyNoCellNeeds(t *testing.T) {
	var needed atomic.Bool
	argocd := RequiredWhile(needed.Load, &fakeServiceChecker{name: "argocd", err: errors.New("connection refused")})
	h := NewHealthHandler(&fakeDBHealthChecker{}, argocd)

	code, body := deepHealth(t, h)
	if code != http.StatusOK || body["argocd"] != StateNotRequired {
		t.Fatalf("deep health = %d %v, want 200 with argocd %q while no cell needs it", code, body, StateNotRequired)
	}

	needed.Store(true)
	code, body = deepHealth(t, h)
	if code != http.StatusServiceUnavailable || body["argocd"] != stateUnreachable {
		t.Fatalf("deep health = %d %v, want 503 with argocd unreachable once a cell needs it", code, body)
	}
}

func TestDeployRoutesIgnoreADependencyNoCellNeeds(t *testing.T) {
	var needed atomic.Bool
	needed.Store(true)
	m := NewDependencyMonitor(RequiredWhile(needed.Load, &fakeServiceChecker{name: "gitea", err: errors.New("connection refused")}))
	reached := func() bool {
		hit := false
		RequireDeployDependencies(m)(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { hit = true })).
			ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, "/api/v1/deploy", nil))
		return hit
	}

	runChecks(m, DependencyDownAfter)
	if reached() {
		t.Fatal("a deploy went through while a dependency a cell needs is down")
	}

	needed.Store(false)
	runChecks(m, 1)
	if !reached() {
		t.Fatalf("a deploy was refused for gitea once no cell needs it; states %v", m.States())
	}
	if _, known := m.States()["gitea"]; known {
		t.Errorf("states %v still name gitea, which no cell needs", m.States())
	}

	// Needed again, it counts from zero: one failure is not an outage (#1260).
	needed.Store(true)
	runChecks(m, 1)
	if !reached() {
		t.Error("one failed check after the dependency was needed again refused a deploy")
	}
}

func TestRequiredWhileKeepsTheCheckersName(t *testing.T) {
	c := RequiredWhile(func() bool { return true }, &fakeServiceChecker{name: "argocd-token"})
	if c.Name() != "argocd-token" {
		t.Errorf("Name() = %q, want argocd-token", c.Name())
	}
}
