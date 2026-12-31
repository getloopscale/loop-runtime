// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package metrics

import (
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
)

// CellAgentProtocolRefusals counts the claims the cell gateway refused because the cell's
// delivery agent speaks an older protocol than cellapi.MinAgentProtocol (#1309). Such a cell
// gets no command until its agent is upgraded, so a rising count names a cell whose
// deliveries stopped. The cells are few and registered, so the label stays small.
var CellAgentProtocolRefusals = promauto.NewCounterVec(prometheus.CounterOpts{
	Name: "loop_runtime_cell_agent_protocol_refusals_total",
	Help: "Claims the cell gateway refused because the cell's delivery agent speaks an older protocol, by cell.",
}, []string{"cell_id"})

// CellAgentLegacyClaims counts the claims the cell gateway served to an agent that sends no
// protocol version (cellapi.LegacyAgentProtocol), which it does only while no restore is on
// record (#1309). Once it stops growing on every cell, no agent of that protocol is left and the
// gateway can stop serving it (#2000).
var CellAgentLegacyClaims = promauto.NewCounterVec(prometheus.CounterOpts{
	Name: "loop_runtime_cell_agent_legacy_claims_total",
	Help: "Claims the cell gateway served to a delivery agent that sends no protocol version, by cell.",
}, []string{"cell_id"})
