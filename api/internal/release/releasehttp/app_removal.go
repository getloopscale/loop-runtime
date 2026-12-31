// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package releasehttp

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/getloopscale/loop-runtime/api/internal/correlation"
	"github.com/getloopscale/loop-runtime/api/internal/httpio"
	auth "github.com/getloopscale/loop-runtime/api/internal/middleware/auth"
	"github.com/getloopscale/loop-runtime/api/internal/ports"
	"github.com/getloopscale/loop-runtime/api/internal/release"

	loopruntimeerrors "github.com/getloopscale/loop-runtime/pkg/errors"
)

// AppRemover removes the last app of an environment its cell's operator delivers
// (release.OperatorRemoveApp).
type AppRemover interface {
	RemoveApp(ctx context.Context, req release.RemoveAppRequest) (release.RemoveAppAnswer, error)
}

// AppRemovalProjects finds the project a removal names.
type AppRemovalProjects interface {
	GetByName(ctx context.Context, tenantID, name string) (*ports.ProjectResult, error)
}

// AppRemovalHandler serves DELETE /api/v1/projects/{name}/environments/{env}/apps/{app}
// (#1999).
type AppRemovalHandler struct {
	projects AppRemovalProjects
	remover  AppRemover
}

// NewAppRemovalHandler returns the handler of the removal of an environment's last app.
func NewAppRemovalHandler(projects AppRemovalProjects, remover AppRemover) *AppRemovalHandler {
	return &AppRemovalHandler{projects: projects, remover: remover}
}

// appRemovalAccepted is what the DELETE answers: the operation that removes the app, which
// the environment's events report the end of (remove_app.succeeded, failed or cancelled).
type appRemovalAccepted struct {
	OperationID string `json:"operation_id"`
	Project     string `json:"project"`
	Environment string `json:"environment"`
	App         string `json:"app"`
	ReleaseID   string `json:"release_id"`
	State       string `json:"state"`
}

// RemoveApp asks for the removal of the environment's last app and answers 202 with its
// operation. A refusal is the removal's own: 409 while another operation runs or when the
// environment changed, 404 for an app the active release does not run.
func (h *AppRemovalHandler) RemoveApp(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()

	uc := auth.GetUserContext(ctx)
	if uc == nil {
		httpio.WriteLoopRuntimeError(w, loopruntimeerrors.ErrUnauthorized)
		return
	}
	name, env, app := chi.URLParam(r, "name"), chi.URLParam(r, "env"), chi.URLParam(r, "app")
	if name == "" || env == "" || app == "" {
		httpio.WriteLoopRuntimeError(w, loopruntimeerrors.ErrMissingField.Wrap("project, environment and app are required"))
		return
	}
	project, err := h.projects.GetByName(ctx, uc.TenantID, name)
	if err != nil {
		slog.Error("remove app: project lookup failed", "project", name, "error", err)
		httpio.WriteLoopRuntimeError(w, loopruntimeerrors.ErrInternalError)
		return
	}
	if project == nil {
		httpio.WriteLoopRuntimeError(w, loopruntimeerrors.NewProjectNotFound(name))
		return
	}

	// The releases, environment targets and delivery rows name the project by its name.
	answer, err := h.remover.RemoveApp(ctx, release.RemoveAppRequest{
		TenantID: uc.TenantID, ProjectID: name, Environment: env, App: app,
		CorrelationID: correlation.Read(r),
	})
	if err != nil {
		var coded *loopruntimeerrors.LoopRuntimeError
		if errors.As(err, &coded) {
			httpio.WriteLoopRuntimeError(w, coded)
			return
		}
		slog.Error("remove app: the removal was not asked for", "project", name, "environment", env, "app", app, "error", err)
		httpio.WriteLoopRuntimeError(w, loopruntimeerrors.ErrInternalError)
		return
	}
	httpio.WriteJSON(w, http.StatusAccepted, appRemovalAccepted{
		OperationID: answer.OperationID, Project: name, Environment: env, App: app,
		ReleaseID: answer.ReleaseID, State: string(answer.State),
	})
}
