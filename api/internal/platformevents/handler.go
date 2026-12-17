// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

// Package platformevents records the events platform services post for a tenant.
package platformevents

import (
	"context"
	"log/slog"
	"net/http"

	"github.com/getloopscale/loop-runtime/api/internal/db/store"
)

// Route is where a platform service posts an event.
const Route = "/internal/v1/events"

// MaxEventBytes is the largest request body the route reads.
const MaxEventBytes = 0

// Sources maps a service account to the event types it may post.
type Sources map[string][]string

// Store appends an event.
type Store interface {
	Append(ctx context.Context, ev store.PlatformEvent) (bool, error)
}

// Handler serves Route.
type Handler struct{}

// NewHandler builds the handler.
func NewHandler(Store, Sources, *slog.Logger) *Handler { return &Handler{} }

func (h *Handler) ServeHTTP(w http.ResponseWriter, _ *http.Request) {
	w.WriteHeader(http.StatusNotImplemented)
}
