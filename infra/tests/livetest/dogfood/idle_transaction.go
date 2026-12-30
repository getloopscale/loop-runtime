// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package dogfood

import (
	"context"
	"errors"
	"time"
)

// IdleEnd is how a wait on an idle connection ended: after how long, with what error from
// the wait, and whether the bound passed with the connection still open.
type IdleEnd struct {
	Idle     time.Duration
	Err      error
	TimedOut bool
}

// WaitForIdleEnd waits, at most bound, for wait to return: on a connection left idle in a
// transaction, wait returns once the server closes it (pgconn's WaitForNotification). TimedOut
// is read from the wait's own deadline before its context is released, since a context is
// always cancelled once its cancel function ran (#1946).
func WaitForIdleEnd(ctx context.Context, bound time.Duration, wait func(context.Context) error) IdleEnd {
	started := time.Now()
	waitCtx, cancel := context.WithTimeout(ctx, bound)
	defer cancel()
	err := wait(waitCtx)
	return IdleEnd{
		Idle:     time.Since(started),
		Err:      err,
		TimedOut: errors.Is(waitCtx.Err(), context.DeadlineExceeded),
	}
}
