// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package ports

import "testing"

// Only an activation and a cancellation end an operation; every other outcome leaves it
// in flight for the activator to ask again or wait.
func TestOnlyActivationAndCancellationEndAnOperation(t *testing.T) {
	for outcome, terminal := range map[DeliveryDecisionOutcome]bool{
		DeliveryDecisionActivated:              true,
		DeliveryDecisionCancelled:              true,
		DeliveryDecisionExpired:                false,
		DeliveryDecisionSuperseded:             false,
		DeliveryDecisionNotReady:               false,
		DeliveryDecisionNegative:               false,
		DeliveryDecisionObservationUnavailable: false,
		DeliveryDecisionStale:                  false,
	} {
		if got := outcome.Terminal(); got != terminal {
			t.Errorf("%s.Terminal() = %v, want %v", outcome, got, terminal)
		}
	}
}
