// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package builds

import (
	"context"
	"errors"
	"testing"

	"github.com/getloopscale/loop-runtime/api/internal/deploycontracts"
	loopruntimeerrors "github.com/getloopscale/loop-runtime/pkg/errors"
)

// Scale to zero needs the Pro plan, on the deploy as on the scale request: with KEDA on, a
// Starter deploy with min 0 inside its replica cap is refused with PLAN_UPGRADE_REQUIRED.
func TestEnforceScalingRefusesScaleToZeroBelowPro(t *testing.T) {
	apps := []deploycontracts.AppSpec{{Name: "web", Autoscaling: &deploycontracts.AppAutoscalingSpec{MinReplicas: 0, MaxReplicas: 2}}}
	err := enforceScaling(context.Background(), "demo", apps, &fakePlanCapChecker{planName: "starter", cap: 3}, "tn-starter", true, false)

	var lre *loopruntimeerrors.LoopRuntimeError
	if !errors.As(err, &lre) || lre.Code != "PLAN_UPGRADE_REQUIRED" {
		t.Fatalf("enforceScaling = %v, want PLAN_UPGRADE_REQUIRED", err)
	}
}

func TestEnforceScalingAcceptsScaleToZeroOnPro(t *testing.T) {
	apps := []deploycontracts.AppSpec{{Name: "web", Autoscaling: &deploycontracts.AppAutoscalingSpec{MinReplicas: 0, MaxReplicas: 2}}}
	if err := enforceScaling(context.Background(), "demo", apps, &fakePlanCapChecker{planName: "pro", cap: 5}, "tn-pro", true, false); err != nil {
		t.Fatalf("enforceScaling refused scale to zero on Pro: %v", err)
	}
}
