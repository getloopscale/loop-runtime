// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package main

import (
	"log/slog"
	"net/http"

	"github.com/getloopscale/loop-runtime/api/internal/config"
	"github.com/getloopscale/loop-runtime/api/internal/planlimits"
	"github.com/getloopscale/loop-runtime/api/internal/workloadauth"
)

// planLimitsRoute builds the plan limits handler behind the workload authenticator, or nil
// when it must stay unregistered.
func planLimitsRoute(cfg config.Config, store planlimits.Store, reviewer workloadauth.Reviewer, logger *slog.Logger) http.Handler {
	return nil
}
