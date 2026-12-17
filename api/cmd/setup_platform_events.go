// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package main

import (
	"log/slog"
	"net/http"

	"github.com/getloopscale/loop-runtime/api/internal/config"
	"github.com/getloopscale/loop-runtime/api/internal/platformevents"
	"github.com/getloopscale/loop-runtime/api/internal/workloadauth"
)

func platformEventsRoute(config.Config, platformevents.Store, workloadauth.Reviewer, *slog.Logger) http.Handler {
	return nil
}
