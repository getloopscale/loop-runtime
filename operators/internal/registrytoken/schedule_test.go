// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package registrytoken

import (
	"testing"
	"time"
)

// An ECR token lasts 12 hours. The minter renews it every 6 hours, or at half its lifetime
// when the registry hands out a shorter one, so a single missed refresh never leaves a
// namespace with an expired token.
func TestRefreshInterval_SixHoursOrHalfTheLifetime(t *testing.T) {
	minted := time.Date(2026, 12, 6, 0, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name     string
		lifetime time.Duration
		want     time.Duration
	}{
		{"ECR's 12 hours", 12 * time.Hour, 6 * time.Hour},
		{"a day", 24 * time.Hour, 6 * time.Hour},
		{"one hour", time.Hour, 30 * time.Minute},
		{"ten minutes", 10 * time.Minute, 5 * time.Minute},
		{"already expired", -time.Minute, MinRefreshInterval},
		{"a few seconds", 10 * time.Second, MinRefreshInterval},
	} {
		got := RefreshInterval(minted, minted.Add(tc.lifetime))
		if got != tc.want {
			t.Errorf("%s: RefreshInterval = %v, want %v", tc.name, got, tc.want)
		}
	}
}
