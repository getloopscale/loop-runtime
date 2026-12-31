// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package server

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/getloopscale/loop-runtime/api/internal/builds/buildshttp"
	"github.com/getloopscale/loop-runtime/api/internal/environments/pausehttp"
	"github.com/getloopscale/loop-runtime/api/internal/health/healthhttp"
	"github.com/getloopscale/loop-runtime/api/internal/release/promotehttp"
	"github.com/getloopscale/loop-runtime/api/internal/release/releasehttp"
	"github.com/getloopscale/loop-runtime/api/internal/release/rollbackhttp"
)

// Deploy, rollback and promote answer 503 DEPLOY_DEPENDENCY_UNAVAILABLE while Argo CD
// refuses the API's token, before their handlers start work (#1016). The handlers here are
// empty: reaching one panics.
func TestDeployRoutesRefuseWhileArgoCDIsDown(t *testing.T) {
	monitor := healthhttp.NewDependencyMonitor(refusingArgoCD{})
	for i := 0; i < healthhttp.DependencyDownAfter; i++ {
		monitor.RunOnce(context.Background())
	}
	cfg := Config{
		DeployDependencies: monitor,
		BuildHandler:       &buildshttp.BuildHandler{},
		RollbackHandler:    &rollbackhttp.RollbackHandler{},
		PromoteHandler:     &promotehttp.PromoteHandler{},
		AppRemovalHandler:  &releasehttp.AppRemovalHandler{},
		PauseHandler:       &pausehttp.Handler{},
	}
	r := chi.NewRouter()
	ch := newRouteChains(cfg)
	registerBuildRoutes(r, cfg, ch)
	registerReleaseRoutes(r, cfg, ch)

	for _, path := range []string{"/api/v1/builds", "/api/v1/projects/web/rollback", "/api/v1/projects/web/promote"} {
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, path, nil))
		if rec.Code != http.StatusServiceUnavailable || !strings.Contains(rec.Body.String(), "DEPLOY_DEPENDENCY_UNAVAILABLE") {
			t.Errorf("POST %s = %d %s, want 503 DEPLOY_DEPENDENCY_UNAVAILABLE", path, rec.Code, rec.Body.String())
		}
	}
}
