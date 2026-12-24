// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package metrics

import (
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
)

// The delivery outbox as each cell sees it (#1395), set by the delivery signals collector
// (internal/deliverysignals) for every cell the cell gateway serves. Only the process that
// runs the background loops sets them, and it removes its series when the loops stop, so a
// process that lost the lead exports none. The alerts in
// infra/helm/monitoring/manifests/prometheusrule-delivery.yaml read them.
var (
	DeliveryPendingCommands = promauto.NewGaugeVec(prometheus.GaugeOpts{
		Name: "loop_runtime_delivery_pending_commands",
		Help: "Pending delivery commands of the cell, claimed or not.",
	}, []string{"cell"})

	// DeliveryOverdueSeconds is 0 while no command of the cell is due. A deferral or a live
	// claim makes a command due later, so a command deferred for an hour adds nothing to it
	// until the hour is over.
	DeliveryOverdueSeconds = promauto.NewGaugeVec(prometheus.GaugeOpts{
		Name: "loop_runtime_delivery_overdue_seconds",
		Help: "How long the longest waiting due delivery command of the cell has been due without a claim.",
	}, []string{"cell"})

	// DeliveryOldestPendingSeconds is how long the oldest pending command of each served cell
	// has been in the outbox, claimed or not: a command claimed again and again and never
	// finished is never due for long, and grows here. 0 when nothing is pending.
	DeliveryOldestPendingSeconds = promauto.NewGaugeVec(prometheus.GaugeOpts{
		Name: "loop_runtime_delivery_oldest_pending_seconds",
		Help: "Seconds since the cell's oldest pending delivery command was recorded, 0 when none is pending.",
	}, []string{"cell"})

	// DeliveryLastClaimAgeSeconds has no series for a cell whose agent never claimed.
	DeliveryLastClaimAgeSeconds = promauto.NewGaugeVec(prometheus.GaugeOpts{
		Name: "loop_runtime_delivery_last_claim_age_seconds",
		Help: "Seconds since the cell's delivery agent last claimed, whether or not the claim took a command.",
	}, []string{"cell"})

	// DeliverySignalReadFailures counts the collector's reads that failed. The collector keeps
	// its last values through failed reads for deliverysignals.KeepFor and then removes them,
	// until a read succeeds.
	DeliverySignalReadFailures = promauto.NewCounter(prometheus.CounterOpts{
		Name: "loop_runtime_delivery_signal_read_failures_total",
		Help: "Reads of the cells' delivery signals from the outbox that failed.",
	})

	// CellGatewayRequests counts the cell gateway's answers by route pattern, HTTP status and
	// cell. A request that matched no route has the route "unmatched". The cell is the one a
	// verified certificate of the cell CA names, or "unverified": only the cell CA adds
	// label values.
	CellGatewayRequests = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "loop_runtime_cell_gateway_requests_total",
		Help: "Requests the cell gateway answered, by route, HTTP status and verified cell.",
	}, []string{"route", "code", "cell"})
)
