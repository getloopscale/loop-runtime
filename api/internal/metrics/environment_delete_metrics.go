// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package metrics

import (
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
)

// EnvironmentDeleteWithoutProject counts DELETE /api/v1/environments/{name} requests that
// carry no ?project=, which loopscale 0.6.2 and older send when --project is not given
// (#1031). outcome is resolved (one project has the name), ambiguous (409) or not_found.
// When it stays at zero long enough, the route can require ?project=.
var EnvironmentDeleteWithoutProject = promauto.NewCounterVec(prometheus.CounterOpts{
	Name: "loop_runtime_environment_delete_without_project_total",
	Help: "Environment deletes without ?project=, a deprecated form, by outcome.",
}, []string{"outcome"})
