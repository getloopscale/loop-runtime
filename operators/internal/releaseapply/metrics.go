// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package releaseapply

import (
	"github.com/prometheus/client_golang/prometheus"
	ctrlmetrics "sigs.k8s.io/controller-runtime/pkg/metrics"
)

// newerStatusSchemaRefusals counts the reconciles refused because a newer operator wrote
// the release's status. Any increase means an operator was rolled back past the release
// that introduced a status field, and deliveries wait for a roll forward.
var newerStatusSchemaRefusals = prometheus.NewCounter(prometheus.CounterOpts{
	Name: "loop_runtime_cell_operator_newer_status_schema_refusals_total",
	Help: "Reconciles of an EnvironmentRelease refused because an operator with a newer status schema wrote its status.",
})

// effects counts the operator's writes to the API server by verb, resource and outcome
// (LoggedEffects).
var effects = prometheus.NewCounterVec(prometheus.CounterOpts{
	Name: "loop_runtime_cell_operator_effects_total",
	Help: "Mutating requests the cell operator sent to the API server, by verb, resource and outcome.",
}, []string{"verb", "resource", "outcome"})

func init() {
	ctrlmetrics.Registry.MustRegister(newerStatusSchemaRefusals, effects)
}
