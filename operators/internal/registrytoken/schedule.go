// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package registrytoken

import "time"

const (
	// MaxRefreshInterval is how long a token is kept before it is renewed. An ECR token
	// lasts 12 hours, so a renewal that fails once still leaves a valid token.
	MaxRefreshInterval = 6 * time.Hour

	// MinRefreshInterval keeps a registry that hands out very short tokens from turning
	// the minter into a busy loop against STS.
	MinRefreshInterval = time.Minute
)

// RefreshInterval is how long after mintedAt a token expiring at expiresAt is renewed:
// MaxRefreshInterval, or half its lifetime when that is shorter, never less than
// MinRefreshInterval.
func RefreshInterval(mintedAt, expiresAt time.Time) time.Duration {
	interval := min(MaxRefreshInterval, expiresAt.Sub(mintedAt)/2)
	return max(interval, MinRefreshInterval)
}
