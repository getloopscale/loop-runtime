// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package integration

import (
	"context"
	"testing"
)

// Every plan caps the size of an image, enterprise included: a NULL row would let one
// image fill a node's disk (#681). The cap grows with the plan.
func TestEveryPlanCapsTheImageSize(t *testing.T) {
	_ = testPool(t) // skips when PostgreSQL is unreachable
	limits := planLimitsStoreOn(t, seedDBURL())
	previous := 0
	for _, plan := range []string{"starter", "pro", "team", "enterprise"} {
		hard, _, err := limits.GetLimits(context.Background(), plan, "image_size_mb")
		if err != nil {
			t.Fatalf("read the %s image size cap: %v", plan, err)
		}
		if hard <= 0 {
			t.Fatalf("%s image_size_mb = %d, want a finite cap above zero", plan, hard)
		}
		if hard < previous {
			t.Errorf("%s image_size_mb = %d, below the plan before it (%d)", plan, hard, previous)
		}
		previous = hard
	}
}
