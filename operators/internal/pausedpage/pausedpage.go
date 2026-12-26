// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

// Package pausedpage answers every request to a paused environment's hosts. The routers send a
// paused app's routes here instead of to the app's Service or to the HTTP add-on's
// interceptor, so a request reaches nothing that could wake the workload.
package pausedpage

import "net/http"

// StateHeader names the state of the app a request was for.
const StateHeader = "X-Loopscale-State"

// Handler answers every request for a paused app.
func Handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {})
}
