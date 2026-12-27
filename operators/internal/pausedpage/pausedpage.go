// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

// Package pausedpage answers every request to a paused environment's hosts. The routers send a
// paused app's routes here instead of to the app's Service or to the HTTP add-on's
// interceptor, so a request reaches nothing that could wake the workload.
package pausedpage

import (
	"net/http"
	"strconv"
)

// StateHeader names the state of the app a request was for.
const StateHeader = "X-Loopscale-State"

// RetryAfterSeconds is the retry hint: a pause lasts until someone resumes it, so the hint
// spaces the retries of a client that honors it instead of predicting the resume.
const RetryAfterSeconds = 60

const body = "This app is paused. Its owner can resume it from LoopScale.\n"

// Handler answers every request for a paused app with 503, the paused state, the retry hint
// and no caching. It reads nothing of the request, so its answer is the same for every client.
func Handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		h := w.Header()
		h.Set(StateHeader, "paused")
		h.Set("Retry-After", strconv.Itoa(RetryAfterSeconds))
		h.Set("Cache-Control", "no-store")
		h.Set("Content-Type", "text/plain; charset=utf-8")
		h.Set("X-Content-Type-Options", "nosniff")
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte(body))
	})
}
