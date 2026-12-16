// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package policy

import (
	"testing"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/getloopscale/loop-runtime/api/internal/metrics"
)

// LoopRuntimePGCircuitBreakerOpen reads the increase of this counter, and an increase needs
// a series that existed before the first refusal (#552).
func TestPGCircuitBreakerCountsFromZeroForEveryMutationMethod(t *testing.T) {
	metrics.PGCircuitBreakerTripped.Reset()
	NewPGCircuitBreaker(PGCircuitBreakerConfig{})
	if n := testutil.CollectAndCount(metrics.PGCircuitBreakerTripped); n != 4 {
		t.Errorf("%d series before any refusal, want POST, PUT, PATCH and DELETE", n)
	}
}
