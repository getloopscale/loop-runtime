// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/getloopscale/loop-runtime/api/internal/config"
	"github.com/getloopscale/loop-runtime/api/internal/health/healthhttp"
)

// Argo CD and Gitea are checked, by the deep health and by the deploy routes (#1016), only
// while a connected cell has spec.scope.argocd: an install whose cells deliver without Argo
// CD read degraded and refused deploys for services it never uses (#1921).

type argoScope bool

func (s *argoScope) AnyCellUsesArgoCD() bool { return bool(*s) }

func deepHealthOf(services []healthhttp.ServiceHealthChecker) int {
	rec := httptest.NewRecorder()
	healthhttp.NewHealthHandler(okDB{}, services...).DeepHealth(rec, httptest.NewRequest(http.MethodGet, "/api/v1/health/deep", nil))
	return rec.Code
}

func deployGoesThrough(services []healthhttp.ServiceHealthChecker) bool {
	m := healthhttp.NewDependencyMonitor(services...)
	for i := 0; i < healthhttp.DependencyDownAfter; i++ {
		m.RunOnce(context.Background())
	}
	reached := false
	healthhttp.RequireDeployDependencies(m)(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { reached = true })).
		ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, "/api/v1/deploy", nil))
	return reached
}

type okDB struct{}

func (okDB) Ping() error { return nil }

// cellsWithDeadArgoAndGitea is an install with cells whose Argo CD and Gitea do not answer:
// nothing listens on port 1, so every check is refused at once.
func cellsWithDeadArgoAndGitea() config.Config {
	cfg := cellsConfig()
	cfg.ArgocdURL, cfg.GiteaURL = "http://127.0.0.1:1", "http://127.0.0.1:1"
	return cfg
}

func TestSetupHealthServices_NoCellUsesArgoCD(t *testing.T) {
	scope := argoScope(false)
	services := setupHealthServices(cellsWithDeadArgoAndGitea(), nil, &scope)

	if code := deepHealthOf(services); code != http.StatusOK {
		t.Errorf("deep health = %d, want 200: no connected cell uses Argo CD or Gitea", code)
	}
	if !deployGoesThrough(services) {
		t.Error("a deploy was refused for Argo CD or Gitea, which no connected cell uses")
	}
}

// One cell with Argo CD and one without: the one with it makes both dependencies count.
func TestSetupHealthServices_OneCellUsesArgoCD(t *testing.T) {
	scope := argoScope(true)
	services := setupHealthServices(cellsWithDeadArgoAndGitea(), nil, &scope)

	if code := deepHealthOf(services); code != http.StatusServiceUnavailable {
		t.Errorf("deep health = %d, want 503: a cell uses Argo CD and Gitea and neither answers", code)
	}
	if deployGoesThrough(services) {
		t.Error("a deploy went through while Argo CD and Gitea, which a cell uses, are down")
	}

	// The cell stops using Argo CD: the same services stop counting, without a restart.
	scope = false
	if code := deepHealthOf(services); code != http.StatusOK {
		t.Errorf("deep health = %d after the last cell left Argo CD, want 200", code)
	}
}

// prod-host (#1912): no delivery plane, no check, whatever a scope would say.
func TestSetupHealthServices_NoDeliveryPlaneIgnoresTheScope(t *testing.T) {
	cfg := noDeliveryConfig()
	cfg.ArgocdURL, cfg.GiteaURL = "http://127.0.0.1:1", "http://127.0.0.1:1"
	scope := argoScope(true)

	if got := setupHealthServices(cfg, nil, &scope); len(got) != 0 {
		t.Errorf("health services = %d, want none without a delivery plane", len(got))
	}
}
