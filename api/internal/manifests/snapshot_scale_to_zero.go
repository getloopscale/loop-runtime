// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package manifests

import (
	"fmt"

	loopruntimeerrors "github.com/getloopscale/loop-runtime/pkg/errors"
)

// ScaleToZeroUnavailableCode is the code of a refused scale to zero: the build submit answers
// it on a cluster without KEDA, and every path to an operator cell answers it until that cell
// serves an app at zero (getloopscale/loop-runtime#2027). The api registers its status, 400.
const ScaleToZeroUnavailableCode = "SCALE_TO_ZERO_UNAVAILABLE"

// ScaleToZeroUnavailableOnOperatorCell refuses app's floor of 0 on an environment its cell's
// operator delivers. Its message names the app, the field and its value, and what to set
// instead, wherever the floor came from: the loopscale.yaml or a scale request.
func ScaleToZeroUnavailableOnOperatorCell(app string) *loopruntimeerrors.LoopRuntimeError {
	return loopruntimeerrors.NewLoopRuntimeError(ScaleToZeroUnavailableCode, fmt.Sprintf(
		"App '%s': min_replicas 0 (scale to zero) is not available on an operator cell yet (getloopscale/loop-runtime#2027). "+
			"Set min_replicas to 1 or more in loopscale.yaml or in the scale request.", app))
}

// refuseScaleToZero refuses the first app of input whose autoscaling floor is 0. An operator
// cell routes such a server to the KEDA HTTP interceptor, which it does not run yet, so the app
// would answer nothing; a worker at zero is refused with it, as one rule.
func refuseScaleToZero(input RenderInput) error {
	for _, app := range input.Apps {
		if app.Autoscaling != nil && app.Autoscaling.MinReplicas == 0 {
			return ScaleToZeroUnavailableOnOperatorCell(app.Name)
		}
	}
	return nil
}
