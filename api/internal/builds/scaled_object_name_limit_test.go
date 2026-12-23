// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package builds

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/getloopscale/loop-runtime/api/internal/deploycontracts"
	_ "github.com/getloopscale/loop-runtime/api/internal/httpio"
	loopruntimeerrors "github.com/getloopscale/loop-runtime/pkg/errors"
	errorshttp "github.com/getloopscale/loop-runtime/pkg/errors/http"
)

// A deploy that declares autoscaling for an app whose ScaledObject name would
// pass the 63 characters KEDA reconciles is refused at submit, in any delivery
// mode, with how much to shorten.
func TestEnforceScalingRefusesAScaledObjectNameKEDACannotReconcile(t *testing.T) {
	apps := []deploycontracts.AppSpec{{
		Name:        strings.Repeat("a", 46),
		Autoscaling: &deploycontracts.AppAutoscalingSpec{MinReplicas: 1, MaxReplicas: 3},
	}}
	err := enforceScaling(context.Background(), "shop", apps, nil, "tn-x", false)

	var lre *loopruntimeerrors.LoopRuntimeError
	if !errors.As(err, &lre) {
		t.Fatalf("enforceScaling = %v, want a LoopRuntimeError", err)
	}
	if lre.Code != "SCALED_OBJECT_NAME_TOO_LONG" || errorshttp.Status(lre) != 400 {
		t.Fatalf("code = %s (status %d), want SCALED_OBJECT_NAME_TOO_LONG answered 400", lre.Code, errorshttp.Status(lre))
	}
	if !strings.Contains(lre.Message, "by 1 character,") {
		t.Errorf("message does not say how much to shorten: %s", lre.Message)
	}
}

func TestEnforceScalingAcceptsNamesThatFitOrMakeNoScaledObject(t *testing.T) {
	apps := []deploycontracts.AppSpec{
		{Name: strings.Repeat("b", 45), Autoscaling: &deploycontracts.AppAutoscalingSpec{MinReplicas: 1, MaxReplicas: 3}},
		{Name: strings.Repeat("c", 58), Replicas: 2},
		{Name: strings.Repeat("d", 58)},
	}
	if err := enforceScaling(context.Background(), "shop", apps, nil, "tn-x", false); err != nil {
		t.Fatalf("enforceScaling refused names that fit or make no ScaledObject: %v", err)
	}
}
