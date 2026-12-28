// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package metrics

import (
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"

	"github.com/getloopscale/loop-runtime/api/internal/deliveryrepair"
)

// The delivery repair sweep (slice 7 of #1094).
var (
	// DeliveryRepairsRedelivered counts the current revisions the sweep issued again, by
	// why: RELEASE_MISSING or UID_DIVERGED.
	DeliveryRepairsRedelivered = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "loop_runtime_delivery_repairs_redelivered_total",
		Help: "Current revisions the delivery repair sweep issued to their cell again, by why the cell lost them.",
	}, []string{"reason"})

	// DeliveryRepairsUnrepairable is how many environments the last full round found that
	// the sweep cannot repair: their command was given up for good (needs_new_revision) or
	// their operation ended without its content (needs_compensation). Above 0 is an alert.
	DeliveryRepairsUnrepairable = promauto.NewGaugeVec(prometheus.GaugeOpts{
		Name: "loop_runtime_delivery_repairs_unrepairable",
		Help: "Environments the last full round of the delivery repair sweep found needing a new revision or a compensation, by outcome and reason.",
	}, []string{"outcome", "reason"})

	// DeliveryRepairFailures counts repair calls and listings that failed.
	DeliveryRepairFailures = promauto.NewCounter(prometheus.CounterOpts{
		Name: "loop_runtime_delivery_repair_failures_total",
		Help: "Repair calls and listings of the delivery repair sweep that failed; the next pass tries again.",
	})
)

// DeliveryRepair records the sweep's passes on the series above.
type DeliveryRepair struct{}

var _ deliveryrepair.Metrics = DeliveryRepair{}

// Redelivered counts one redelivery.
func (DeliveryRepair) Redelivered(reason string) { DeliveryRepairsRedelivered.WithLabelValues(reason).Inc() }

// Unrepairable replaces the gauge with the round's counts, so a kind no longer found
// drops out instead of keeping its last value.
func (DeliveryRepair) Unrepairable(counts map[deliveryrepair.Unrepairable]int) {
	DeliveryRepairsUnrepairable.Reset()
	for k, n := range counts {
		DeliveryRepairsUnrepairable.WithLabelValues(string(k.Outcome), k.Reason).Set(float64(n))
	}
}

// Failed counts one failure.
func (DeliveryRepair) Failed() { DeliveryRepairFailures.Inc() }
