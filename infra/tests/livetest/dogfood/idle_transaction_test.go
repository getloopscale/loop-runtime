// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package dogfood

import (
	"context"
	"errors"
	"testing"
	"time"
)

// The server closed the connection before the bound: the wait did not time out.
func TestWaitForIdleEndIsNotATimeoutWhenTheServerClosesFirst(t *testing.T) {
	closed := errors.New("unexpected EOF")
	end := WaitForIdleEnd(context.Background(), time.Second, func(context.Context) error { return closed })
	if end.TimedOut {
		t.Fatal("a close before the bound was reported as the bound passing")
	}
	if !errors.Is(end.Err, closed) {
		t.Fatalf("Err = %v, want the close", end.Err)
	}
}

// The connection stayed open past the bound: the wait timed out.
func TestWaitForIdleEndIsATimeoutWhenTheBoundPasses(t *testing.T) {
	end := WaitForIdleEnd(context.Background(), 20*time.Millisecond, func(ctx context.Context) error {
		<-ctx.Done()
		return ctx.Err()
	})
	if !end.TimedOut {
		t.Fatal("a wait that reached the bound was not reported as timed out")
	}
	if end.Idle < 20*time.Millisecond {
		t.Fatalf("Idle = %s, under the bound", end.Idle)
	}
}
