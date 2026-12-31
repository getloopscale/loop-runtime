// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

// Package pausehttp serves the pause and the resume of an environment its cell's operator
// delivers: POST /api/v1/projects/{name}/pause and /resume (slice 3 of the operator plan).
//
// A pause is a revision of the environment, asked for through the delivery outbox: every
// workload is held at zero by its canonical ScaledObject and every route leads to the cell's
// paused responder, which answers 503 with X-Loopscale-State: paused. A resume is the revision
// that takes the pause off, and the workloads come back to the scale the environment keeps.
// Both answer 202 with the operation; the environment's events report its end.
package pausehttp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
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

// ConfigurationRequester asks the outbox for a change of configuration
// (release.OperatorConfiguration): it applies the pause rule and answers a request sent again
// with the same Idempotency-Key with the operation it asked for.
type ConfigurationRequester interface {
	Request(ctx context.Context, req release.ConfigurationRequest) (release.ConfigurationAnswer, error)
}

// Projects finds the project a request names.
type Projects interface {
	GetByName(ctx context.Context, tenantID, name string) (*ports.ProjectResult, error)
}

// Handler serves the pause and the resume.
type Handler struct {
	projects  Projects
	requester ConfigurationRequester
}

// NewHandler returns the handler of the pause and the resume.
func NewHandler(projects Projects, requester ConfigurationRequester) *Handler {
	return &Handler{projects: projects, requester: requester}
}

// maxBodyBytes bounds the body, which names one environment.
const maxBodyBytes = 4 << 10

// pauseBody is what a pause and a resume carry.
type pauseBody struct {
	Environment string `json:"environment"`
}

// Accepted is what a pause and a resume answer: the operation, and where it stands. Status is
// "pending" until the operation ends, and State is the operation's own state (pending,
// starting, in_flight, or the transition it ended in, for a request sent again later).
type Accepted struct {
	OperationID string `json:"operation_id"`
	Project     string `json:"project"`
	Environment string `json:"environment"`
	Status      string `json:"status"`
	State       string `json:"state"`
}

// statusPending is the Status of an operation that has not ended.
const statusPending = "pending"

// Pause asks for the pause of the environment the body names.
func (h *Handler) Pause(w http.ResponseWriter, r *http.Request) {
	h.serve(w, r, ports.DeliveryOperationPause)
}

// Resume asks for the resume of the environment the body names.
func (h *Handler) Resume(w http.ResponseWriter, r *http.Request) {
	h.serve(w, r, ports.DeliveryOperationResume)
}

func (h *Handler) serve(w http.ResponseWriter, r *http.Request, kind ports.DeliveryOperationKind) {
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()

	uc := auth.GetUserContext(ctx)
	if uc == nil {
		httpio.WriteLoopRuntimeError(w, loopruntimeerrors.ErrUnauthorized)
		return
	}
	key := r.Header.Get("Idempotency-Key")
	if key == "" {
		httpio.WriteLoopRuntimeError(w, loopruntimeerrors.ErrMissingField.Wrap(
			fmt.Sprintf("the Idempotency-Key header is required: a %s sent again with the same key answers the same operation", kind)))
		return
	}
	name := chi.URLParam(r, "name")
	body, refused := decodeBody(r)
	if refused != nil {
		httpio.WriteLoopRuntimeError(w, refused)
		return
	}
	project, err := h.projects.GetByName(ctx, uc.TenantID, name)
	if err != nil {
		slog.Error("pause: project lookup failed", "project", name, "kind", kind, "error", err)
		httpio.WriteLoopRuntimeError(w, loopruntimeerrors.ErrInternalError)
		return
	}
	if project == nil {
		httpio.WriteLoopRuntimeError(w, loopruntimeerrors.NewProjectNotFound(name))
		return
	}
	configuration, err := ports.CanonicalPauseConfiguration(kind)
	if err != nil {
		slog.Error("pause: no canonical configuration", "kind", kind, "error", err)
		httpio.WriteLoopRuntimeError(w, loopruntimeerrors.ErrInternalError)
		return
	}
	// The outbox and the environment targets name the project by its name.
	answer, err := h.requester.Request(ctx, release.ConfigurationRequest{
		TenantID: uc.TenantID, ProjectID: name, Environment: body.Environment,
		Kind: kind, Configuration: configuration, IdempotencyKey: key,
		CorrelationID: correlation.Read(r),
	})
	if err != nil {
		var coded *loopruntimeerrors.LoopRuntimeError
		if errors.As(err, &coded) {
			httpio.WriteLoopRuntimeError(w, coded)
			return
		}
		slog.Error("pause: the operation was not asked for", "project", name, "environment", body.Environment, "kind", kind, "error", err)
		httpio.WriteLoopRuntimeError(w, loopruntimeerrors.ErrInternalError)
		return
	}
	httpio.WriteJSON(w, http.StatusAccepted, Accepted{
		OperationID: answer.OperationID, Project: name, Environment: body.Environment,
		Status: statusPending, State: string(answer.State),
	})
}

// decodeBody reads the body: one object with the environment's name and nothing else.
func decodeBody(r *http.Request) (pauseBody, *loopruntimeerrors.LoopRuntimeError) {
	raw, err := io.ReadAll(io.LimitReader(r.Body, maxBodyBytes+1))
	if err != nil {
		return pauseBody{}, loopruntimeerrors.ErrInvalidRequest.Wrap("read the body: " + err.Error())
	}
	if len(raw) > maxBodyBytes {
		return pauseBody{}, loopruntimeerrors.ErrInvalidRequest.Wrap(fmt.Sprintf("the body is above %d bytes", maxBodyBytes))
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	var body pauseBody
	if err := dec.Decode(&body); err != nil {
		return pauseBody{}, loopruntimeerrors.ErrInvalidRequest.Wrap(`the body must be {"environment": "<name>"}: ` + err.Error())
	}
	if dec.More() {
		return pauseBody{}, loopruntimeerrors.ErrInvalidRequest.Wrap(`the body must be one {"environment": "<name>"} object`)
	}
	if body.Environment == "" {
		return pauseBody{}, loopruntimeerrors.ErrMissingField.Wrap("environment is required")
	}
	return body, nil
}
