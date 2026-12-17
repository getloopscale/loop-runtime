// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package dogfood

import (
	"context"
	"crypto/tls"
	"errors"
	"net/http"
	"time"
)

// ProbeBodySize posts n bytes to the probe app's /size and returns how many reached it.
func ProbeBodySize(_ context.Context, _ *http.Client, _ string, _ int) (int, error) {
	return 0, errors.New("not implemented")
}

// ProbeOversizedBody announces a body of claimed bytes to appPath on the app's host, sends
// only its first bytes, and returns the status the edge answers. The edge refuses a body over
// its cap on the Content-Length, so a status comes back without the whole body being sent;
// the connection is closed after it. tlsConfig nil uses the system roots.
func ProbeOversizedBody(_ context.Context, _ string, _ string, _ int64, _ *tls.Config) (int, error) {
	return 0, errors.New("not implemented")
}

// StreamTiming is when the events of the probe app's /stream reached the client, counted from
// the request.
type StreamTiming struct {
	First  time.Duration
	Last   time.Duration
	Events int
}

// ProbeStream reads the probe app's /stream to its end.
func ProbeStream(_ context.Context, _ *http.Client, _ string, _ int, _ time.Duration) (StreamTiming, error) {
	return StreamTiming{}, errors.New("not implemented")
}
