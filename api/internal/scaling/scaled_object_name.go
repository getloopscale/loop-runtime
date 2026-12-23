// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package scaling

import (
	"fmt"

	"github.com/getloopscale/loop-runtime/api/internal/manifests"
	loopruntimeerrors "github.com/getloopscale/loop-runtime/pkg/errors"
)

// CheckScaledObjectName refuses autoscaling for an app whose ScaledObject name would be longer
// than KEDA reconciles. Every path that accepts autoscaling (the deploy and the scale request)
// asks it before anything is saved, so the renderer, promotion, rollback and domain removal
// never meet such a name. Fixed replicas make no ScaledObject and need no check.
func CheckScaledObjectName(project, app string) *loopruntimeerrors.LoopRuntimeError {
	name := manifests.ScaledObjectName(project, app)
	excess := len(name) - manifests.MaxScaledObjectName
	if excess <= 0 {
		return nil
	}
	unit := "characters"
	if excess == 1 {
		unit = "character"
	}
	return loopruntimeerrors.NewLoopRuntimeError("SCALED_OBJECT_NAME_TOO_LONG", fmt.Sprintf(
		"app '%s' of project '%s' cannot autoscale: its ScaledObject %s has %d characters, and KEDA reconciles at most %d. Shorten the app or project name by %d %s, or use fixed replicas.",
		app, project, name, len(name), manifests.MaxScaledObjectName, excess, unit))
}
