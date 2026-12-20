// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package placement_test

import (
	"testing"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/getloopscale/loop-runtime/api/internal/placement"
)

// LoopRuntimeCellCapacityRefusals reads loop_runtime_placement_capacity_refusals_total. A
// counter with labels has no series until its first increment, so an API that never
// refused anything exported nothing and the alert could not be told apart from a broken
// one (staging, 09ff36b). Every reason is exported at zero from boot.
func TestEveryCapacityRefusalReasonIsExportedBeforeTheFirstRefusal(t *testing.T) {
	families, err := prometheus.DefaultGatherer.Gather()
	if err != nil {
		t.Fatalf("gather the default registry: %v", err)
	}
	seen := map[string]bool{}
	for _, family := range families {
		if family.GetName() != "loop_runtime_placement_capacity_refusals_total" {
			continue
		}
		for _, m := range family.GetMetric() {
			for _, label := range m.GetLabel() {
				if label.GetName() == "reason" {
					seen[label.GetValue()] = true
				}
			}
		}
	}
	for _, reason := range placement.CapacityRefusalReasons {
		if !seen[reason] {
			t.Errorf("loop_runtime_placement_capacity_refusals_total{reason=%q} is not exported", reason)
		}
	}
	if len(placement.CapacityRefusalReasons) != 3 {
		t.Errorf("CapacityRefusalReasons = %v, want signup, deploy and scale", placement.CapacityRefusalReasons)
	}
}
