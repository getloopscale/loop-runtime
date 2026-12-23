// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package scaling

import (
	"fmt"

	"github.com/getloopscale/loop-runtime/api/internal/db/store"
	"github.com/getloopscale/loop-runtime/api/internal/deploycontracts"
	"github.com/getloopscale/loop-runtime/api/internal/manifests"
	loopruntimeerrors "github.com/getloopscale/loop-runtime/pkg/errors"
)

// CheckScaledObjectName refuses the autoscaling as of an app when the renderer, with or without
// progressive delivery, would make a ScaledObject for it (manifests.RendersScaledObject) whose name is longer than KEDA
// reconciles. The deploy and the scale request ask it before they store anything. Autoscaling
// that makes no ScaledObject, and fixed replicas (a nil as), are not refused.
func CheckScaledObjectName(project, app string, progressive bool, as *manifests.AutoscalingConfig) *loopruntimeerrors.LoopRuntimeError {
	if !manifests.RendersScaledObject(progressive, as) {
		return nil
	}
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
		"app '%s' of project '%s' cannot scale this way: its ScaledObject %s has %d characters, and KEDA reconciles at most %d. Shorten the app or project name by %d %s, or use fixed replicas.",
		app, project, name, len(name), manifests.MaxScaledObjectName, excess, unit))
}

// StoredAutoscaling is the autoscaling a release renders for a saved scaling config, as
// applyScalingRow hands it to the renderer: nil when the bounds are equal, which renders fixed
// replicas.
func StoredAutoscaling(minReplicas, maxReplicas int32, scaleToZero bool) *manifests.AutoscalingConfig {
	app := applyScalingRow(deploycontracts.AppSpec{}, &store.ScalingConfig{
		MinReplicas: minReplicas, MaxReplicas: maxReplicas, ScaleToZero: scaleToZero,
	})
	if app.Autoscaling == nil {
		return nil
	}
	return &manifests.AutoscalingConfig{MinReplicas: app.Autoscaling.MinReplicas, MaxReplicas: app.Autoscaling.MaxReplicas}
}
