// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package platformcapacity

import (
	"math"
	"testing"
	"time"
)

func TestHourlyRate_PricesEveryNodeAndEveryControlPlane(t *testing.T) {
	sample := Sample{Clusters: []ClusterSample{
		{Name: "core", InstanceTypes: map[string]int{"m7i.large": 2}},
		{Name: "build", InstanceTypes: map[string]int{"c7i.xlarge": 1, "mystery.large": 1}},
	}}
	rate, unknown := HourlyRate(sample, map[string]float64{"m7i.large": 0.1, "c7i.xlarge": 0.2}, 0.3, 0.1)
	// 2 x 0.1 + 0.2 + 0.3 for the type with no price + 2 control planes x 0.1
	if math.Abs(rate-0.9) > 1e-9 {
		t.Errorf("rate = %v", rate)
	}
	if len(unknown) != 1 || unknown[0] != "mystery.large" {
		t.Errorf("unknown = %v", unknown)
	}
}

func TestCostMeter_AccruesTheRateOfEachSampleUntilTheNext(t *testing.T) {
	prices := map[string]float64{"m7i.large": 1}
	meter := NewCostMeter(prices, 0, 0)
	start := time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)
	meter.Observe(Sample{At: start, Clusters: []ClusterSample{{Name: "cell-0", InstanceTypes: map[string]int{"m7i.large": 2}}}})
	meter.Observe(Sample{At: start.Add(30 * time.Minute), Clusters: []ClusterSample{{Name: "cell-0", InstanceTypes: map[string]int{"m7i.large": 4}}}})
	meter.Observe(Sample{At: start.Add(60 * time.Minute), Clusters: []ClusterSample{{Name: "cell-0", InstanceTypes: map[string]int{"m7i.large": 4}}}})
	// 2/h for half an hour, then 4/h for half an hour.
	if math.Abs(meter.Spent()-3) > 1e-9 {
		t.Errorf("spent = %v", meter.Spent())
	}
	if math.Abs(meter.Projected(30*time.Minute)-5) > 1e-9 {
		t.Errorf("projected = %v", meter.Projected(30*time.Minute))
	}
}
