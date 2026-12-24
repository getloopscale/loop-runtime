// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package app

import (
	"errors"
	"fmt"

	loopruntimev1 "github.com/getloopscale/loop-runtime/operators/api/v1"
	"github.com/getloopscale/loop-runtime/pkg/naming"
)

// errApplicationNameUnknown is returned when a LoopRuntimeApplication carries neither
// spec.appName nor the runtime.getloopscale.com/app label and has no hostname yet: the routed
// hostname cannot be composed without the app name, and inventing one would
// publish a host no IngressRoute matches.
var errApplicationNameUnknown = errors.New("application name unknown: neither spec.appName nor the " + naming.LabelApp + " label is set")

// hostnameToAssign decides what the controller writes to spec.hostname. It
// returns assign=false when the stored value must be kept.
//
// An empty spec.hostname gets naming.AppHostname, the formula the IngressRoute
// renderer emits, so the ExposedRoute and status.url name a host Traefik routes
// (J-25). A stored hostname is kept: the CRD documents spec.hostname as set by the
// writer, and computed only when empty.
func hostnameToAssign(app *loopruntimev1.LoopRuntimeApplication, baseDomain string) (hostname string, assign bool, err error) {
	if app.Spec.Hostname != "" {
		return "", false, nil
	}
	appName := applicationName(app)
	if appName == "" {
		return "", false, fmt.Errorf("LoopRuntimeApplication %s/%s: %w", app.Namespace, app.Name, errApplicationNameUnknown)
	}
	return naming.AppHostname(app.Spec.TenantRef, app.Spec.Project, appName, app.Spec.Environment, baseDomain), true, nil
}

// applicationName is spec.appName, or, for CRs written before that field
// existed, the runtime.getloopscale.com/app label the api has always set.
func applicationName(app *loopruntimev1.LoopRuntimeApplication) string {
	if app.Spec.AppName != "" {
		return app.Spec.AppName
	}
	return app.Labels[naming.LabelApp]
}
