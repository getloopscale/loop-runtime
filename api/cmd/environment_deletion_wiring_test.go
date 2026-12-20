// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/getloopscale/loop-runtime/api/internal/ports"
	"github.com/getloopscale/loop-runtime/api/internal/projects"
	"github.com/getloopscale/loop-runtime/api/internal/routestest"
)

type runningEnvironmentDeletion struct{}

func (runningEnvironmentDeletion) Request(context.Context, ports.ProjectDeletionRequest) (ports.ProjectDeletion, error) {
	return ports.ProjectDeletion{}, nil
}

func (runningEnvironmentDeletion) Get(context.Context, string, string) (*ports.ProjectDeletion, error) {
	return nil, nil
}

func (runningEnvironmentDeletion) ListActive(context.Context, string) ([]ports.ProjectDeletion, error) {
	return []ports.ProjectDeletion{{ID: "del-1", ProjectName: "web", Environment: "staging", State: ports.ProjectDeletionDeleting}}, nil
}

// The environments route reads the deletion scheduler the project routes use (#1031): a
// DELETE of an environment whose deletion is running answers that deletion with 202.
// Unwired, the route answers 500.
func TestTheEnvironmentDeleteRouteIsWiredToTheProjectDeletions(t *testing.T) {
	w := quietWiring(t)
	w.dbDeps = &DatabaseDeps{}
	w.orchDeps = &OrchestratorDeps{ProjectDeletions: projects.DeletionScheduler{Store: runningEnvironmentDeletion{}}}
	h := newEnvironmentHandler(w)

	req := httptest.NewRequest(http.MethodDelete, "/api/v1/environments/staging?project=web", nil)
	req = routestest.WithAuth(routestest.WithChiParam(req, "name", "staging"), routestest.DefaultUserContext())
	rec := httptest.NewRecorder()
	h.Delete(rec, req)

	if rec.Code != http.StatusAccepted || rec.Header().Get("Location") != "/api/v1/project-deletions/del-1" {
		t.Fatalf("DELETE = %d %s, want 202 with the running deletion", rec.Code, rec.Body.String())
	}
}
