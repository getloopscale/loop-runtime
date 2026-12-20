// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package metrics

import (
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
)

// DeployDependencyUp is 1 while a dependency of the deploy path (Argo CD, Gitea) answered
// the API's last check and 0 while it did not, per replica (#1016). The pod stays Ready
// either way; deploys, rollbacks and promotions are refused while it is 0.
var DeployDependencyUp = promauto.NewGaugeVec(prometheus.GaugeOpts{
	Name: "loop_runtime_deploy_dependency_up",
	Help: "1 while a deploy path dependency answered the API's last check, 0 while it did not.",
}, []string{"dependency"})
