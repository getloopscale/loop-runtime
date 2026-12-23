// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package buildlimits

import (
	"testing"
	"time"
)

// The image step runs for at most 30 minutes, the cap the DB reaper is aligned with.
func TestTheImageStepDeadlineIsThirtyMinutes(t *testing.T) {
	if StepDeadline != 30*time.Minute {
		t.Errorf("StepDeadline = %s", StepDeadline)
	}
}
