// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package builds

import (
	"fmt"

	"github.com/getloopscale/loop-runtime/api/internal/deploycontracts"
	"github.com/getloopscale/loop-runtime/api/internal/manifests"
	loopruntimeerrors "github.com/getloopscale/loop-runtime/pkg/errors"
)

// checkAppObjectNames refuses a deploy with an app whose project and app names together make
// a rendered name longer than Kubernetes holds (manifests.LongestAppObjectName), with or
// without progressive delivery. SubmitBuild asks it before it stores anything, so the names
// are refused when they are given and not when the release renders (#1428).
func checkAppObjectNames(projectID string, apps []deploycontracts.AppSpec, progressive bool) error {
	for _, a := range apps {
		name := manifests.LongestAppObjectName(projectID, a.Name, a.Type, progressive)
		excess := len(name) - manifests.MaxAppObjectName
		if excess <= 0 {
			continue
		}
		unit := "characters"
		if excess == 1 {
			unit = "character"
		}
		return loopruntimeerrors.NewLoopRuntimeError("APP_NAME_TOO_LONG", fmt.Sprintf(
			"app '%s' of project '%s' cannot be deployed: its object %s has %d characters, and Kubernetes holds at most %d. Shorten the app or project name by %d %s.",
			a.Name, projectID, name, len(name), manifests.MaxAppObjectName, excess, unit))
	}
	return nil
}
