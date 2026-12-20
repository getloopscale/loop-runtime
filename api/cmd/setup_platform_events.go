// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package main

import (
	"log/slog"
	"maps"
	"net/http"
	"slices"

	"github.com/getloopscale/loop-runtime/api/internal/config"
	"github.com/getloopscale/loop-runtime/api/internal/db"
	"github.com/getloopscale/loop-runtime/api/internal/db/store"
	"github.com/getloopscale/loop-runtime/api/internal/platformevents"
	"github.com/getloopscale/loop-runtime/api/internal/workloadauth"
)

// newPlatformEvents builds POST /internal/v1/events: a platform service posts an event for a
// tenant (loopdatabases warns that a customer database nears or passed its size cap,
// getloopscale/loop-databases#18), and the console delivers it to the tenant's webhooks from
// platform_events. The event is written on the cross-tenant pool, and the caller is
// authenticated by TokenReview, as the plan limits route. Nil, the route stays unregistered.
func newPlatformEvents(cfg config.Config, crossTenant *db.PgxAdapter, logger *slog.Logger) http.Handler {
	sources, err := cfg.PlatformEventSources()
	if err != nil || len(sources) == 0 {
		// Validate refused a bad value at boot; empty is off.
		logger.Info("platform events route off: LOOP_RUNTIME_PLATFORM_EVENT_SOURCES is empty", "component", "platform-events")
		return nil
	}
	if crossTenant == nil {
		logger.Warn("platform events route off: no cross-tenant database pool", "component", "platform-events")
		return nil
	}
	reviewer, err := clusterTokenReviewer()
	if err != nil {
		logger.Error("platform events route off: cannot reach the cluster for token reviews", "component", "platform-events", "error", err)
		return nil
	}
	return platformEventsRoute(cfg, store.NewPlatformEventStore(crossTenant), reviewer, logger)
}

// platformEventsRoute puts the handler behind the workload authenticator, which admits the
// sources' accounts, or answers nil when no account may post.
func platformEventsRoute(cfg config.Config, events platformevents.Store, reviewer workloadauth.Reviewer, logger *slog.Logger) http.Handler {
	sources, err := cfg.PlatformEventSources()
	if err != nil || len(sources) == 0 {
		return nil
	}
	accounts := slices.Sorted(maps.Keys(sources))
	return workloadauth.Require(reviewer, accounts, logger)(platformevents.NewHandler(events, sources, logger))
}
