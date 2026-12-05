// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package stepwatch

import (
	"github.com/prometheus/client_golang/prometheus/testutil"

	cloudmetrics "github.com/getloopscale/loop-runtime/api/internal/metrics"
)

// readArgoWatcherCounter exposes the counter value for tests via the
// canonical promtest helper.
func readArgoWatcherCounter() float64 {
	return testutil.ToFloat64(cloudmetrics.ArgoWatcherTokenExpiredTotal)
}
