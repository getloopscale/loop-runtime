// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package leader

import (
	"testing"
	"time"
)

// The renewal deadline is two thirds of StaleAfter, so a holder stops before
// another one may take the lease over, with a third of StaleAfter to spare
// (#831).
func TestRenewDeadlineIsTwoThirdsOfStaleAfter(t *testing.T) {
	for _, stale := range []time.Duration{30 * time.Second, 6 * time.Second, 3 * time.Second} {
		c := Config{StaleAfter: stale, HeartbeatInterval: stale / 6}
		if got, want := c.RenewDeadline(), stale*2/3; got != want {
			t.Errorf("StaleAfter %s: renew deadline %s, want %s", stale, got, want)
		}
	}
	d := DefaultConfig()
	if d.RenewDeadline() >= d.StaleAfter || d.RenewDeadline() <= d.HeartbeatInterval {
		t.Fatalf("default renew deadline %s is not between the heartbeat interval %s and StaleAfter %s", d.RenewDeadline(), d.HeartbeatInterval, d.StaleAfter)
	}
}
