// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package auth

import (
	"context"
	"sync/atomic"
)

// authenticatedMarkerKey holds the marker a middleware mounted ahead of auth
// leaves in the request context, so it can learn after the handler ran whether
// auth accepted the request's credential.
type authenticatedMarkerKey struct{}

// WithAuthenticatedMarker returns a context carrying a fresh marker and a
// function that reports whether auth accepted a credential on a request built
// from that context. The pre-auth address limiter uses it: a credential header
// proves nothing until auth accepts it (#490).
func WithAuthenticatedMarker(ctx context.Context) (context.Context, func() bool) {
	var marker atomic.Bool
	return context.WithValue(ctx, authenticatedMarkerKey{}, &marker), marker.Load
}

// markAuthenticated records on the request's marker, when there is one, that
// auth accepted its credential.
func markAuthenticated(ctx context.Context) {
	if marker, ok := ctx.Value(authenticatedMarkerKey{}).(*atomic.Bool); ok {
		marker.Store(true)
	}
}
