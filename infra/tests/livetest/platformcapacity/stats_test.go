// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package platformcapacity

import (
	"testing"
	"time"
)

func TestSummarize_NearestRankPercentiles(t *testing.T) {
	var samples []time.Duration
	for i := 100; i >= 1; i-- { // out of order on purpose
		samples = append(samples, time.Duration(i)*time.Millisecond)
	}
	got := Summarize(samples)
	if got.Count != 100 || got.P50 != 50*time.Millisecond || got.P95 != 95*time.Millisecond || got.P99 != 99*time.Millisecond || got.Max != 100*time.Millisecond {
		t.Errorf("Summarize = %+v", got)
	}
}

func TestSummarize_OneSampleAndNone(t *testing.T) {
	if got := Summarize([]time.Duration{7 * time.Second}); got.P50 != 7*time.Second || got.P99 != 7*time.Second {
		t.Errorf("one sample: %+v", got)
	}
	if got := Summarize(nil); got.Count != 0 || got.P99 != 0 {
		t.Errorf("no sample: %+v", got)
	}
}
