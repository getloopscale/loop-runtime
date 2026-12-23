// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package buildshttp

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/getloopscale/loop-runtime/api/internal/routestest"
	"github.com/getloopscale/loop-runtime/pkg/sourceupload"
)

// The load and capacity benches submit the apps pkg/sourceupload renders. The
// real handler must accept them with every field a build needs.
func TestTheSharedBuildAppsPassTheRealBuildHandler(t *testing.T) {
	orch := &fakeBuildOrch{submitResult: &SubmitBuildResult{BuildID: "bld-1", StreamURL: "/stream"}}
	h := NewBuildHandler(orch, slog.Default())
	body, err := json.Marshal(map[string]any{
		"project_id": "shop", "environment": "production", "commit_sha": "abc1234",
		"apps": sourceupload.BuildApps([]sourceupload.Service{
			{Name: "api", Runtime: "node", Port: 3000, Start: "node index.js"},
			{Name: "jobs", Runtime: "python", Type: "worker", Port: 8000, Start: "python worker.py"},
		}),
	})
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, "/api/v1/builds", bytes.NewReader(body))
	req = routestest.WithAuth(req, routestest.DefaultUserContext())
	w := httptest.NewRecorder()

	h.Create(w, req)

	if w.Code != http.StatusAccepted {
		t.Fatalf("want 202, got %d body=%s", w.Code, w.Body.String())
	}
	if len(orch.submitted) != 1 || len(orch.submitted[0].Apps) != 2 {
		t.Fatalf("submissions = %+v, want one with two apps", orch.submitted)
	}
	api := orch.submitted[0].Apps[0]
	if api.Runtime != "node" || api.Start != "node index.js" || api.Port != 3000 || api.HealthPath != "/health" {
		t.Fatalf("the api app reached the build as %+v", api)
	}
}

// Every field a bench service carries reaches the submission: the build
// mode, the monorepo path, the health path and the worker type.
func TestEveryFieldOfASharedBuildAppReachesTheSubmission(t *testing.T) {
	orch := &fakeBuildOrch{submitResult: &SubmitBuildResult{BuildID: "bld-1", StreamURL: "/stream"}}
	h := NewBuildHandler(orch, slog.Default())
	body, err := json.Marshal(map[string]any{
		"project_id": "shop", "environment": "production", "commit_sha": "abc1234",
		"apps": sourceupload.BuildApps([]sourceupload.Service{
			{Name: "api", Runtime: "node", Port: 3001, Start: "node dist/main.js", Path: "apps/api", Build: "dockerfile", Health: "/ready"},
			{Name: "jobs", Runtime: "python", Type: "worker", Port: 8000, Start: "python worker.py", Path: "apps/jobs"},
		}),
	})
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, "/api/v1/builds", bytes.NewReader(body))
	req = routestest.WithAuth(req, routestest.DefaultUserContext())
	w := httptest.NewRecorder()

	h.Create(w, req)

	if w.Code != http.StatusAccepted || len(orch.submitted) != 1 || len(orch.submitted[0].Apps) != 2 {
		t.Fatalf("want one accepted submission with two apps, got %d %+v", w.Code, orch.submitted)
	}
	api, jobs := orch.submitted[0].Apps[0], orch.submitted[0].Apps[1]
	if api.Port != 3001 || api.Start != "node dist/main.js" || api.Path != "apps/api" || api.Build != "dockerfile" || api.HealthPath != "/ready" {
		t.Errorf("the api app reached the build as %+v", api)
	}
	if jobs.Type != "worker" || jobs.Path != "apps/jobs" || jobs.Runtime != "python" {
		t.Errorf("the jobs app reached the build as %+v", jobs)
	}
}
