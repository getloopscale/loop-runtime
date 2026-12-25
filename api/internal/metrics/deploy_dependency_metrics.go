// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package metrics

import (
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
)

// DeployDependencyUp is 0 once a dependency of the deploy path (Argo CD, Gitea) failed the
// API's last three checks in a row and 1 again once it answers one, per replica (#1016,
// #1260). The pod stays Ready
// either way; deploys, rollbacks and promotions are refused while it is 0.
var DeployDependencyUp = promauto.NewGaugeVec(prometheus.GaugeOpts{
	Name: "loop_runtime_deploy_dependency_up",
	Help: "0 once a deploy path dependency failed the API's last three checks in a row, 1 once it answers again.",
}, []string{"dependency"})
