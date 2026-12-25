// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

// Package logshttp serves the build log endpoints: the paged read and the streaming
// tail.
//
// Twenty-second family to leave the flat `routes` package (B-080, slice-39),
// extracted alongside `status` — both are read surfaces over a build, and both
// come in a one-shot and a streaming variant.
package logshttp

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/getloopscale/loop-runtime/api/internal/db/dbtx"
	"github.com/getloopscale/loop-runtime/api/internal/httpio"
	"github.com/getloopscale/loop-runtime/api/internal/logs"

	"github.com/go-chi/chi/v5"

	auth "github.com/getloopscale/loop-runtime/api/internal/middleware/auth"
	loopruntimeerrors "github.com/getloopscale/loop-runtime/pkg/errors"
)

// parseSinceParam converts a `?since=<value>` query parameter into a
// number of seconds. Accepts:
//   - Pure integer ("3600") — interpreted as seconds.
//   - Go duration ("24h", "30m", "45s") — parsed via time.ParseDuration.
//   - Day shorthand ("7d", "30d") — normalized to 24h*N internally.
//
// Returns 0 on parse failure OR negative duration (caller treats 0 as
// "no override" and falls back to the default 7-day window).
//
// Beta Logs Gate Criterion 7 — the runbook documents this contract so
// operators can write `loopscale logs --since 7d` without learning Go's
// idiosyncratic duration syntax (which lacks "d").
var daySuffixRegex = regexp.MustCompile(`^(\d+)d$`)

func parseSinceParam(raw string) int64 {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return 0
	}
	// Pure integer → seconds
	if secs, err := strconv.ParseInt(raw, 10, 64); err == nil {
		if secs <= 0 {
			return 0
		}
		return secs
	}
	// Day shorthand: "Nd" → "N*24h"
	if m := daySuffixRegex.FindStringSubmatch(raw); m != nil {
		if days, err := strconv.ParseInt(m[1], 10, 64); err == nil {
			if days <= 0 {
				return 0
			}
			return days * 86400
		}
	}
	// Go duration syntax
	if d, err := time.ParseDuration(raw); err == nil {
		if d <= 0 {
			return 0
		}
		return int64(d.Seconds())
	}
	return 0
}

// T1.3 of deep-review-remediation-plan (closes find_arch_001 + find_dep_routes_type_hub partial):
// canonical types live in domain/. routes/ re-exports as type aliases for
// back-compat with handler-adjacent code in this package.
type (
	LogEntry         = logs.LogEntry
	LogQueryOpts     = logs.LogQueryOpts
	LogQuerier       = logs.LogQuerier
	StreamLogQuerier = logs.StreamLogQuerier
)

// _ keeps the context import used (the type aliases above don't reference it).
var _ context.Context = nil

// LogBuild is the minimal build info needed by the logs handler.
type LogBuild struct {
	ID       string
	TenantID string
	Status   string
}

// LogBuildStore abstracts build lookup for the logs handler (DIP).
//
// T0.4 of deep-review-2026-05-10-remediation-plan: GetByIDForTenant is the
// canonical scoping mechanism. GetByID is kept for backward compatibility
// of intermediate adapters but new HTTP handlers MUST use the scoped form.
type LogBuildStore interface {
	GetByID(ctx context.Context, buildID string) (*LogBuild, error)
	GetByIDForTenant(ctx context.Context, tenantID, buildID string) (*LogBuild, error)
}

// logsResponse is the JSON response for GET /api/v1/builds/{id}/logs.
type logsResponse struct {
	BuildID    string     `json:"build_id"`
	Status     string     `json:"status"`
	Entries    []LogEntry `json:"entries"`
	TotalLines int        `json:"total_lines"`
}

// errLogsUnavailable answers a read whose log backend could not be reached.
var errLogsUnavailable = loopruntimeerrors.NewLoopRuntimeError("LOGS_UNAVAILABLE",
	"Build logs are temporarily unavailable. Try again in a moment.")

// LogsHandler provides HTTP handlers for build log operations.
type LogsHandler struct {
	builds  LogBuildStore
	querier LogQuerier
}

// NewLogsHandler creates a new LogsHandler.
func NewLogsHandler(builds LogBuildStore, querier LogQuerier) *LogsHandler {
	return &LogsHandler{
		builds:  builds,
		querier: querier,
	}
}

// logQueryOpts reads tail, step and since from the query.
func logQueryOpts(r *http.Request) LogQueryOpts {
	opts := LogQueryOpts{}
	if tailStr := r.URL.Query().Get("tail"); tailStr != "" {
		if limit, parseErr := strconv.Atoi(tailStr); parseErr == nil && limit > 0 {
			opts.Limit = limit
		}
	}
	if step := r.URL.Query().Get("step"); step != "" {
		opts.Step = step
	}
	// Beta Logs Gate Criterion 7 — `since` query param. Accepts both
	// raw seconds ("3600") and Go duration syntax ("24h", "7d" via "168h").
	// "d" is normalized to "24h" before time.ParseDuration so the
	// operator runbook can document "--since 7d" without users having
	// to know Go's `time.ParseDuration` quirks (Go doesn't natively
	// support "d" — minutes/hours only).
	if sinceStr := r.URL.Query().Get("since"); sinceStr != "" {
		if secs := parseSinceParam(sinceStr); secs > 0 {
			opts.SinceSeconds = secs
		}
	}
	return opts
}

// AdminGet handles GET /api/v1/admin/tenants/{tenant}/builds/{id}/logs: a build's
// unfiltered output, every container line including the raw main-container stdout, for
// operators. The router puts it behind the admin service secret; apiEnabled is
// LOOP_RUNTIME_ADMIN_API. The lookup runs within the tenant's scope, because the admin
// route has no user context and the request pool's row security needs one.
func (h *LogsHandler) AdminGet(apiEnabled bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !apiEnabled {
			httpio.WriteCodeErrorJSON(w, http.StatusNotFound, "NOT_FOUND", "Endpoint not available.")
			return
		}
		tenantID, buildID := chi.URLParam(r, "tenant"), chi.URLParam(r, "id")
		if tenantID == "" || buildID == "" {
			httpio.WriteLoopRuntimeError(w, loopruntimeerrors.ErrMissingField.Wrap("tenant and build ID are required"))
			return
		}
		ctx := dbtx.WithTenantScope(r.Context(), tenantID)
		build, err := h.builds.GetByIDForTenant(ctx, tenantID, buildID)
		if errors.Is(err, loopruntimeerrors.ErrBuildNotFound) || (err == nil && build == nil) {
			httpio.WriteLoopRuntimeError(w, loopruntimeerrors.ErrBuildNotFound)
			return
		}
		if err != nil {
			httpio.WriteLoopRuntimeError(w, loopruntimeerrors.ErrInternalError)
			return
		}
		opts := logQueryOpts(r)
		opts.Debug = true
		entries, err := h.querier.QueryBuildLogs(ctx, buildID, opts)
		if err != nil {
			slog.ErrorContext(ctx, "admin build logs query failed", "build_id", buildID, "error", err)
			httpio.WriteLoopRuntimeError(w, errLogsUnavailable)
			return
		}
		if entries == nil {
			entries = []LogEntry{}
		}
		httpio.WriteJSON(w, http.StatusOK, logsResponse{
			BuildID: build.ID, Status: build.Status, Entries: entries, TotalLines: len(entries),
		})
	}
}

// Get handles GET /api/v1/builds/{id}/logs.
func (h *LogsHandler) Get(w http.ResponseWriter, r *http.Request) {
	uc := auth.GetUserContext(r.Context())
	if uc == nil {
		httpio.WriteLoopRuntimeError(w, loopruntimeerrors.ErrUnauthorized)
		return
	}

	buildID := chi.URLParam(r, "id")
	if buildID == "" {
		httpio.WriteLoopRuntimeError(w, loopruntimeerrors.ErrMissingField.Wrap("build ID is required"))
		return
	}

	// Verify build exists and enforce tenant isolation
	build, err := h.builds.GetByIDForTenant(r.Context(), uc.TenantID, buildID)
	if err != nil {
		httpio.WriteLoopRuntimeError(w, loopruntimeerrors.ErrInternalError)
		return
	}
	// T0.4: tenant filter is now at DB level — build==nil means NotFound
	// OR cross-tenant access (indistinguishable to the caller by design).
	if build == nil {
		httpio.WriteLoopRuntimeError(w, loopruntimeerrors.ErrBuildNotFound)
		return
	}

	// The unfiltered output (plan J-17 Layer 3) is for operators, on the admin route
	// (AdminGet), which the public edge refuses. This route refuses it to everyone, an
	// operator's secret included (#1014).
	if r.URL.Query().Get("mode") == "debug" {
		httpio.WriteLoopRuntimeError(w, loopruntimeerrors.ErrForbidden)
		return
	}
	opts := logQueryOpts(r)

	// Query logs from Loki
	entries, err := h.querier.QueryBuildLogs(r.Context(), buildID, opts)
	if err != nil {
		// The log backend is unreachable. That is not "no logs": answering
		// 200 with no entries would tell the caller the logs are gone.
		slog.ErrorContext(r.Context(), "build logs query failed", "build_id", buildID, "error", err)
		httpio.WriteLoopRuntimeError(w, errLogsUnavailable)
		return
	}

	if entries == nil {
		entries = []LogEntry{}
	}

	resp := logsResponse{
		BuildID:    build.ID,
		Status:     build.Status,
		Entries:    entries,
		TotalLines: len(entries),
	}

	httpio.WriteJSON(w, http.StatusOK, resp)
}
